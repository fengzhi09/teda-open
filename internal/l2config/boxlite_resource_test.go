package l2config

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/boxlite"
	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resourceapi"
	"teda/internal/runmodel"
)

func boxLiteResourceFixture(t *testing.T, agent string) (ResolvedWorkspace, runmodel.RunSpec, *goalbook.Store) {
	t.Helper()
	state := t.TempDir()
	t.Setenv("TEDA_STATE_DIR", state)
	workspace := ResolvedWorkspace{ID: "fixture-workspace", Root: t.TempDir()}
	store, err := goalbook.OpenWorkspace(state, workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	topic, _, err := store.CreateTopic(goalbook.CreateTopicInput{Title: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	goal, _, err := store.CreateGoal(goalbook.CreateGoalInput{
		TopicID: topic.ID, Title: "fixture",
		Suite: &goalbook.SuiteBinding{SuiteID: builtins.SuiteCodingID, SuiteRevision: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := runmodel.RunSpec{
		Task: "t-db7c639dce8a97a7", Run: "r-db7c639dce8a97a7", Command: "fixture-submit", GrantEpoch: 1, Attempt: 1,
		Spec: runmodel.TaskSpec{CodingSOP: &runmodel.CodingSOPSpec{
			Enabled: true, GoalID: goal.ID, InvocationID: "fixture-invocation", ReleaseRef: "teda/coding@1",
		}},
	}
	if _, _, err := store.LinkTask(goalbook.LinkTaskInput{GoalID: goal.ID, TaskID: string(spec.Task), Agent: agent, InvocationID: spec.Spec.CodingSOP.InvocationID}); err != nil {
		t.Fatal(err)
	}
	return workspace, spec, store
}

type mcpProbeObserver struct{}

func (mcpProbeObserver) Emit(runmodel.ProgressEvent) error { return nil }
func (mcpProbeObserver) Permission(context.Context, runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	return runmodel.PermissionDecision{}, errors.New("unexpected permission request")
}
func (mcpProbeObserver) CheckRunGrant(ctx context.Context, _ runmodel.RunSpec) error {
	return ctx.Err()
}

func TestBoxLiteProjectFileGatewayChecksRunBeforeReturningContent(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("project file gateway requires a Unix host")
	}
	workspace, spec, goals := boxLiteResourceFixture(t, AgentCodex)
	goal, err := goals.GetGoal(spec.Spec.CodingSOP.GoalID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	private, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("real file from the approved project")
	if err := os.WriteFile(filepath.Join(other, "fixture.txt"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	grant := resourceapi.ProjectFileGrant{
		ID: "read-file", Purpose: "read fixture", ExpiresAt: time.Now().Add(time.Minute).UTC(),
		Revision: "fixed", ReadGeneration: "read-1", SHA256: fmt.Sprintf("%x", resourceapi.HashToken(string(content))),
		Scope: resourceapi.ProjectFileScope{WorkspaceID: workspace.ID, SubjectID: "teda-suite-mcp",
			GoalID: goal.ID, TaskID: string(spec.Task), GoalRevision: goal.Revision},
		Source: resourceapi.ProjectFileLocation{WorkspaceID: "other-project", Root: other, Path: "fixture.txt"},
	}
	policy := filepath.Join(private, "grants.json")
	data, err := json.Marshal([]resourceapi.ProjectFileGrant{grant})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policy, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(resourceapi.ProjectFilePolicyEnv, policy)
	t.Setenv(resourceapi.ProjectFileStateEnv, "")
	if _, err := openBoxLiteResources(t.Context(), workspace, AgentCodex, spec, func(context.Context) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), resourceapi.ProjectFileStateEnv) {
		t.Fatalf("half-configured file gateway did not explain the missing setting: %v", err)
	}
	t.Setenv(resourceapi.ProjectFileStateEnv, filepath.Join(private, "records"))
	var revoked bool
	gate, err := openBoxLiteResources(t.Context(), workspace, AgentCodex, spec, func(context.Context) error {
		if revoked {
			return errors.New("fixture run revoked")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	tools, err := gate.ListTools(t.Context())
	if err != nil || !slices.ContainsFunc(tools, func(tool runmodel.MCPToolDescription) bool {
		return tool.Name == resourceapi.ToolProjectFileRead
	}) || slices.ContainsFunc(tools, func(tool runmodel.MCPToolDescription) bool {
		return tool.Name == resourceapi.ToolProjectFileCopy
	}) {
		t.Fatalf("project file tool list exceeded its read-only grant: %+v, %v", tools, err)
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      resourceapi.ToolProjectFileRead,
			"arguments": resourceapi.ProjectFileReadInput{GrantID: grant.ID, ExpectedSHA256: grant.SHA256, ExpectedReadGeneration: grant.ReadGeneration},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := boxlite.Call{Route: boxlite.MCP, Method: http.MethodPost, Body: body, Headers: map[string]string{
		"mcp-protocol-version": resourceapi.NativeProtocolVersion, "content-type": "application/json", "accept": "application/json, text/event-stream",
	}}
	encoded := base64.StdEncoding.EncodeToString(content)
	out, err := gate.Forward(t.Context(), call)
	if err != nil || out.Status != http.StatusOK || !strings.Contains(string(out.Body), encoded) {
		t.Fatalf("bound run failed to receive approved content: %+v %v", out, err)
	}
	revoked = true
	out, err = gate.Forward(t.Context(), call)
	if err != nil || strings.Contains(string(out.Body), encoded) || !strings.Contains(string(out.Body), "AccessDenied") {
		t.Fatalf("revoked run received project file content: %+v %v", out, err)
	}
	revoked = false
	writePolicy := func(grants ...resourceapi.ProjectFileGrant) {
		t.Helper()
		if grants == nil {
			grants = []resourceapi.ProjectFileGrant{}
		}
		data, err := json.Marshal(grants)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(policy, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	otherGrant := grant
	otherGrant.ID, otherGrant.Scope.WorkspaceID = "unrelated", "unrelated-workspace"
	writePolicy(grant, otherGrant)
	if err := gate.Check(t.Context()); err != nil {
		t.Fatalf("unrelated grant invalidated the guest: %v", err)
	}
	writePolicy()
	if err := gate.Check(t.Context()); err == nil {
		t.Fatal("withdrawal left the old guest forwarding enabled")
	}
	writePolicy(grant)
	if err := gate.Check(t.Context()); err == nil {
		t.Fatal("restoring a grant reenabled the old guest")
	}

	sourcePath := filepath.Join(other, "fixture.txt")
	for _, mutation := range []struct {
		name   string
		change func()
	}{
		{"read-generation", func() {
			rotated := grant
			rotated.ReadGeneration = "read-2"
			writePolicy(rotated)
		}},
		{"expiration", func() {
			expired := grant
			expired.ExpiresAt = time.Now().Add(-time.Second)
			writePolicy(expired)
		}},
		{"changed-content", func() {
			if err := os.WriteFile(sourcePath, []byte("changed"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"replaced-same-content", func() {
			if err := os.Rename(sourcePath, sourcePath+".previous"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sourcePath, content, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			writePolicy(grant)
			if err := os.WriteFile(sourcePath, content, 0o600); err != nil {
				t.Fatal(err)
			}
			fresh, err := openBoxLiteResources(t.Context(), workspace, AgentCodex, spec, func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			defer fresh.Close()
			out, err := fresh.Forward(t.Context(), call)
			if err != nil || !strings.Contains(string(out.Body), encoded) {
				t.Fatalf("new guest could not exercise current grant: %v", err)
			}
			mutation.change()
			if err := fresh.Check(t.Context()); err == nil {
				t.Fatal("guest retained outbound access after authorization or source changed")
			}
		})
	}

	rotated := grant
	rotated.ReadGeneration = "read-2"
	writePolicy(rotated)
	rotatedGate, err := openBoxLiteResources(t.Context(), workspace, AgentCodex, spec, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer rotatedGate.Close()
	out, err = rotatedGate.Forward(t.Context(), call)
	if err != nil || strings.Contains(string(out.Body), encoded) || !strings.Contains(string(out.Body), "RevisionConflict") {
		t.Fatalf("fresh guest accepted stale permissions: %s %v", out.Body, err)
	}
	rotatedCall := call
	rotatedCall.Body = []byte(strings.Replace(string(call.Body), grant.ReadGeneration, rotated.ReadGeneration, 1))
	out, err = rotatedGate.Forward(t.Context(), rotatedCall)
	if err != nil || !strings.Contains(string(out.Body), encoded) {
		t.Fatalf("fresh guest did not accept the new generation: %s %v", out.Body, err)
	}

	writable := grant
	destination := filepath.Join(workspace.Root, "copy.txt")
	writable.Write = &resourceapi.ProjectFileWriteGrant{
		Destination: resourceapi.ProjectFileLocation{WorkspaceID: workspace.ID, Root: workspace.Root, Path: "copy.txt"},
		Generation:  "write-1", ExpiresAt: time.Now().Add(time.Minute),
	}
	writePolicy(writable)
	fresh, err := openBoxLiteResources(t.Context(), workspace, AgentCodex, spec, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	out, err = fresh.Forward(t.Context(), call)
	if err != nil || !strings.Contains(string(out.Body), encoded) || !strings.Contains(string(out.Body), `"can_copy":false`) ||
		strings.Contains(string(out.Body), "write-1") || strings.Contains(string(out.Body), "target_workspace_id") {
		t.Fatalf("read leaked write eligibility or lost file access: %s %v", out.Body, err)
	}
	writeCall := call
	writeCall.Body = []byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"%s","arguments":{"grant_id":"%s","operation_id":"copy-fixture","expected_sha256":"%s","expected_read_generation":"%s","expected_write_generation":"write-1"}}}`,
		resourceapi.ToolProjectFileCopy, grant.ID, grant.SHA256, grant.ReadGeneration))
	if _, err := fresh.Forward(t.Context(), writeCall); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("guest could write the original project: %v", err)
	}
	writePolicy(grant)
	if err := fresh.Check(t.Context()); err == nil {
		t.Fatal("shrinking the known grant left the old guest alive")
	}

}
