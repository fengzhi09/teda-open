package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/governance"
	"teda/internal/l2config"
	"teda/internal/uiprotocol"
)

func TestGovernancePrivateCandidateAndIndependentReview(t *testing.T) {
	root := t.TempDir()
	promptDir := filepath.Join(root, "prompts")
	if err := os.Mkdir(promptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	markdown := func(marker string) string {
		return "# " + marker + "\n\n角色正文。\n\n## 优化方向\n\n- 方向。\n\n## 检测重点\n\n- 核对。\n"
	}
	guide := func(role, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(promptDir, role+".md"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"l5", "l4-route", "l3-debug", "l3-adviser", "l3-fix", "l3-verify", "coding-execute"} {
		guide(role, markdown(role+"-original"))
	}
	original := markdown("coding-execute-original")
	candidate := markdown("coding-execute-candidate")
	var roleCalls, retestCalls atomic.Int32
	var extraReviewRevision atomic.Uint64
	var archived atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
			t.Error("invalid role request")
			http.Error(w, "bad request", 400)
			return
		}
		next := roleCalls.Add(1)
		roles := []string{"l5", "l4-route", "l3-debug", "l3-adviser", "l3-fix", "l3-verify"}
		if int(next) > len(roles) {
			t.Errorf("duplicate role model request %d", next)
			http.Error(w, "duplicate", 400)
			return
		}
		system, input := body.Messages[0].Content, body.Messages[1].Content
		if !strings.Contains(system, roles[next-1]+"-original") ||
			strings.Contains(input, "PRIVATE-TASK-TEXT") || strings.Contains(input, "t-affected") ||
			strings.Contains(input, "t-control") || strings.Contains(input, "t-review") {
			t.Errorf("role revision or evidence confinement failed for role %s", roles[next-1])
		}
		reply := map[string]any{"status": "ok", "summary": "基于受控证据", "evidence": []string{"T1"}}
		switch next {
		case 4:
			reply["validation"], reply["rollback"] = "用不同任务独立复测", "保留原角色修订"
			reply["edit"] = governance.Edit{Before: "coding-execute-original", After: "coding-execute-candidate"}
		case 5:
			reply["markdown"] = candidate
		case 6:
			reply["evidence"] = []string{"V1"}
			if strings.Contains(input, `"reports"`) || !strings.Contains(input, "independent_receipt_V1") {
				t.Error("verifier received self-assessments or missed its independent receipt")
			}
		}
		raw, _ := json.Marshal(reply)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]string{"content": string(raw)}, "finish_reason": "stop",
		}}})
	}))
	defer model.Close()
	const token = "local-governance-token"
	const verifier = "registered-verifier"
	const patch = "registered-patch"
	const candidateID = "c-frozen"
	const apply = "apply-frozen"
	newBackend := func(instance, workspace string, independent bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req uiprotocol.Request
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.FuncAuth != token {
				http.Error(w, "auth", http.StatusUnauthorized)
				return
			}
			var args struct {
				RequestID  string `json:"request_id"`
				TaskID     string `json:"task_id"`
				LookupOnly bool   `json:"lookup_only"`
			}
			if err := json.Unmarshal(req.FuncArgs, &args); err != nil {
				t.Error(err)
				return
			}
			base := uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: args.RequestID, InstanceID: instance}
			var res any
			switch req.FuncName {
			case uiprotocol.FuncCapabilitiesGet:
				res = uiprotocol.CapabilitiesOut{
					Base: base, Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: workspace},
					Tasks:     uiprotocol.TasksCapabilities{ExecutionAvailable: true},
					Resources: []string{}, Functions: []string{}, InitialSourceRefs: []string{},
					Unavailable: []uiprotocol.UnavailableCapability{}, Notes: []string{},
				}
			case uiprotocol.FuncTasksGet:
				if independent != (args.TaskID == "t-review") {
					t.Error("task read crossed the selected backend boundary")
					http.Error(w, "wrong backend", http.StatusForbidden)
					return
				}
				stage, digest := "succeeded", governance.Digest([]byte(original))
				revision := uint64(3)
				if args.TaskID == "t-affected" {
					stage = "verification_failed"
				}
				if args.TaskID == "t-review" {
					digest = governance.Digest([]byte(candidate))
					revision += extraReviewRevision.Load()
				}
				detail := uiprotocol.TaskDetailOut{
					Base: base, TaskID: args.TaskID, Stage: stage, Goal: "PRIVATE-TASK-TEXT",
					WorkspaceRef: "project", Revision: revision, GrantEpoch: 1,
					Runs: []uiprotocol.TaskRunOut{{Run: "r-" + args.TaskID, VerifierDigest: verifier, StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
						CodingPrompts: uiprotocol.TaskCodingPromptsOut{
							Execute: uiprotocol.TaskPromptRevisionOut{Version: "markdown@1", SHA256: digest},
						}}},
					Pending: []uiprotocol.TaskPermissionOut{}, Artifacts: []uiprotocol.TaskArtifactOut{
						{Run: "r-" + args.TaskID, CandidateID: candidateID, PatchDigest: patch, VerifierDigest: verifier},
					},
				}
				res = detail
			case uiprotocol.FuncTasksEvents:
				page := uiprotocol.TasksEventsOut{
					Base: base, TaskID: args.TaskID, Revision: 3, Events: []uiprotocol.TaskEventOut{
						{Seq: 1, Kind: "run_ended", Text: "PRIVATE-TASK-TEXT"},
					},
				}
				if archived.Load() {
					page.ArchivedEvents = 1
				}
				res = page
			case uiprotocol.FuncTasksDeliveryRetest:
				retestCalls.Add(1)
				if !independent || !args.LookupOnly || args.TaskID != "t-review" {
					t.Error("governance attempted to dispatch a verification")
				}
				res = uiprotocol.TaskDeliveryRetestOut{
					Base: base, Binding: uiprotocol.TaskDeliveryBindingOut{
						TaskID: args.TaskID, Run: "r-t-review", ApplyID: apply, CandidateID: candidateID,
						PatchDigest: patch, VerifierDigest: verifier, WorkspaceRef: "project", ReadOnly: true,
					}, ChangedPaths: []string{}, ScopeOK: true, SourceUntouched: true, Verdict: "verified",
					ReportDigest: governance.Digest([]byte("independent-report")),
					Checks:       []uiprotocol.TaskDeliveryCheckOut{{Name: "fixed-case", OK: true}},
				}
			default:
				t.Errorf("unexpected function %q", req.FuncName)
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(res)
		}))
	}
	const instance = "governance-instance"
	const reviewInstance = "governance-verifier"
	backend := newBackend(instance, "governance-workspace", false)
	defer backend.Close()
	review := newBackend(reviewInstance, "governance-independent-workspace", true)
	defer review.Close()
	connection, reviewConnection := filepath.Join(root, "connection.json"), filepath.Join(root, "review-connection.json")
	for path, cfg := range map[string]l2config.Connection{
		connection:       {URL: backend.URL, Token: token, BackendInstanceID: instance},
		reviewConnection: {URL: review.URL, Token: token, BackendInstanceID: reviewInstance},
	} {
		if err := l2config.WriteConnection(path, cfg); err != nil {
			t.Fatal(err)
		}
	}
	modelConfig := filepath.Join(root, "model.json")
	modelJSON := fmt.Sprintf(`{"mode":"independent","model":{"base_url":%q,"model":"local-fixture"}}`, model.URL)
	if err := os.WriteFile(modelConfig, []byte(modelJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "private-governance")
	call := func(op string, extra ...string) error {
		return run(append([]string{"governance", op, "--dir", dir, "--id", "incident",
			"--backend-config", connection, "--model-config", modelConfig}, extra...))
	}
	must := func(op string, extra ...string) {
		t.Helper()
		if err := call(op, extra...); err != nil {
			t.Fatal(err)
		}
	}
	enqueue := []string{"--prompt-dir", promptDir, "--target", "coding-execute", "--task", "t-affected",
		"--control", "t-control", "--allow-model", "--feedback", "regression"}
	if err := call("enqueue", enqueue...); err == nil || roleCalls.Load() != 0 {
		t.Fatalf("cross-task consent was bypassed: %v", err)
	}
	must("enqueue", append(enqueue, "--allow-cross-task")...)
	guide("l3-debug", markdown("saved-after-enqueue"))
	store, err := governance.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	read := func(want governance.State) *governance.Job {
		t.Helper()
		j, err := store.Read("incident")
		if err != nil || j.State != want {
			t.Fatalf("want %s: %+v %v", want, j, err)
		}
		return j
	}
	read(governance.Queued)
	if roleCalls.Load() != 0 {
		t.Fatal("enqueue contacted a model")
	}
	must("work")
	job := read(governance.AwaitingReview)
	if err := call("work"); err == nil || roleCalls.Load() != 4 {
		t.Fatal("unapproved repair was dispatched")
	}
	if err := call("approve", "--proposal", strings.Repeat("0", 64)); err == nil {
		t.Fatal("different proposal accepted")
	}
	must("approve", "--proposal", job.Proposal)
	must("work")
	job = read(governance.AwaitingVerify)
	if raw, err := os.ReadFile(filepath.Join(dir, "incident.candidate.md")); err != nil || string(raw) != candidate {
		t.Fatalf("candidate was not isolated: %q, %v", raw, err)
	}
	if err := call("authorize-review", "--candidate", job.Candidate, "--review-task", "t-affected", "--review-backend-config", reviewConnection); err == nil {
		t.Fatal("original task accepted as independent verification")
	}
	if err := call("authorize-review", "--candidate", job.Candidate, "--review-task", "t-review", "--review-backend-config", connection); err == nil {
		t.Fatal("source backend accepted as independent verification")
	}
	candidatePath := filepath.Join(dir, "incident.candidate.md")
	if err := os.WriteFile(candidatePath, []byte(candidate+"\nchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := call("authorize-review", "--candidate", job.Candidate, "--review-task", "t-review", "--review-backend-config", reviewConnection); err == nil {
		t.Fatal("replaced candidate accepted for verification")
	}
	if err := os.WriteFile(candidatePath, []byte(candidate), 0o600); err != nil {
		t.Fatal(err)
	}
	must("authorize-review", "--candidate", job.Candidate, "--review-task", "t-review", "--review-backend-config", reviewConnection)
	if err := call("work", "--review-task", "t-review", "--review-run", "r-t-review", "--apply-id", apply, "--review-backend-config", connection); err == nil {
		t.Fatal("source backend substitution accepted after independent authorization")
	}
	if err := call("work", "--review-task", "t-review", "--review-run", "r-borrowed", "--apply-id", apply, "--review-backend-config", reviewConnection); err == nil ||
		retestCalls.Load() != 0 || roleCalls.Load() != 5 {
		t.Fatal("a different run bypassed the independent review grant")
	}

	extraReviewRevision.Add(1)
	if err := call("work", "--review-task", "t-review", "--review-run", "r-t-review", "--apply-id", apply, "--review-backend-config", reviewConnection); err == nil ||
		retestCalls.Load() != 0 || roleCalls.Load() != 5 {
		t.Fatal("a changed review revision bypassed the independent review grant")
	}
	read(governance.AwaitingVerify)
	must("authorize-review", "--candidate", job.Candidate, "--review-task", "t-review", "--review-backend-config", reviewConnection)

	must("work", "--review-task", "t-review", "--review-run", "r-t-review", "--apply-id", apply, "--review-backend-config", reviewConnection)
	job = read(governance.Completed)
	if roleCalls.Load() != 6 || retestCalls.Load() != 1 || job.Verification == nil ||
		job.Verification.Candidate != job.Candidate || len(job.Reports) != 6 {
		t.Fatalf("wrong role dispatches or evidence")
	}
	if raw, err := os.ReadFile(filepath.Join(promptDir, "coding-execute.md")); err != nil || string(raw) != original {
		t.Fatal("governance changed the running prompt directory")
	}
	archived.Store(true)
	archiveCommand := func(op string, extra ...string) {
		t.Helper()
		if err := run(append([]string{"governance", op, "--dir", dir, "--id", "archived-incident",
			"--backend-config", connection, "--model-config", modelConfig}, extra...)); err != nil {
			t.Fatal(err)
		}
	}
	archiveCommand("enqueue", append(enqueue, "--allow-cross-task")...)
	archiveCommand("work")
	gap, err := store.Read("archived-incident")
	if err != nil || gap.State != governance.Unknown || gap.Proposal != "" || roleCalls.Load() != 6 {
		t.Fatalf("archived event evidence resulted in causal model dispatch: %v, %v", gap, err)
	}

}
