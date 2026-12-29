package uiprotocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTasksOptionsArgsStrictDecode(t *testing.T) {
	var empty TasksOptionsArgs
	if err := DecodeStrict([]byte(`{"api_version":"1","request_id":"r1"}`), &empty); err != nil {
		t.Fatalf("不带 workspace_ref 的旧入参应可解码：%v", err)
	}
	if empty.WorkspaceRef != "" {
		t.Fatalf("默认 workspace_ref 应为空：%q", empty.WorkspaceRef)
	}

	var filtered TasksOptionsArgs
	if err := DecodeStrict([]byte(`{"api_version":"1","request_id":"r2","workspace_ref":"demo-a"}`), &filtered); err != nil {
		t.Fatalf("带 workspace_ref 的筛选入参应可解码：%v", err)
	}
	if filtered.WorkspaceRef != "demo-a" {
		t.Fatalf("workspace_ref = %q, want demo-a", filtered.WorkspaceRef)
	}

	var bad TasksOptionsArgs
	if err := DecodeStrict([]byte(`{"api_version":"1","request_id":"r3","path":"/tmp/x"}`), &bad); err == nil {
		t.Fatal("未知字段 path 必须被严格解码拒绝")
	}
}

func TestTasksSubmitArgsExpectedConfigRevisionStrictDecode(t *testing.T) {
	raw := `{"api_version":"1","request_id":"r1","command_id":"cmd-1","goal":"g","goal_mode":"host",` +
		`"profile_ref":"p1","workspace_ref":"demo-a","read_refs":["notes"],"verifier_ref":"ver-a",` +
		`"deadline_seconds":120,"expected_backend_instance_id":"b-1","expected_config_revision":"rev-abc"}`
	var args TasksSubmitArgs
	if err := DecodeStrict([]byte(raw), &args); err != nil {
		t.Fatalf("带 expected_config_revision 的提交入参应可解码：%v", err)
	}
	if args.ExpectedConfigRevision != "rev-abc" {
		t.Fatalf("expected_config_revision = %q, want rev-abc", args.ExpectedConfigRevision)
	}
}

func TestWorkspaceIdentityAndCombinationsRoundTrip(t *testing.T) {
	out := TasksOptionsOut{
		Base: Base{APIVersion: APIVersion, RequestID: "r-opt", InstanceID: "b-1"},
		Profiles: []TaskProfileOut{
			{Ref: "p1", Label: "P1", Agent: "mcode", Model: "m", ModelRef: "mr", Digest: "d", NetworkMode: "none", Available: true},
		},
		Workspaces: []TaskWorkspaceOut{
			{Ref: "demo-a", Label: "demo (demo-a)", ReadOnly: []TaskRefOut{{Ref: "notes", Label: "notes"}}, VerifierRefs: []string{"ver-a"}},
		},
		Verifiers: []TaskVerifierOut{
			{Ref: "ver-a", Label: "V-A", Digest: "vd", AllowedPaths: []string{"stock.js"}, Checks: []string{}, WorkspaceRefs: []string{"demo-a"}, Bound: true},
		},
		GoalModes:            []string{TaskGoalHost},
		Capabilities:         TasksCapabilities{ExecutionAvailable: true, Mode: TaskModePersistent},
		ConfigRevision:       "cfg-1234",
		SelectedWorkspaceRef: "demo-a",
		Combinations: []TaskCombinationOut{
			{
				WorkspaceRef:   "demo-a",
				WorkspaceLabel: "demo (demo-a)",
				VerifierRef:    "ver-a",
				VerifierLabel:  "V-A",
				VerifierDigest: "vd",
				ReadOnly:       []TaskRefOut{{Ref: "notes", Label: "notes"}},
				AllowedPaths:   []string{"stock.js"},
				Checks:         []string{},
			},
		},
		Workspace: &WorkspaceIdentityOut{
			WorkspaceID:    "ws-fixed-1",
			Label:          "team-space",
			Status:         WorkspaceStatusAmbiguousLegacy,
			ReadOnly:       true,
			ConfigRevision: "cfg-1234",
			Reason:         "待核对旧数据",
			ProjectCount:   2,
			LegacyCandidates: []LegacyWorkspaceRecord{
				{WorkspaceID: "ws-old-a", ProjectRef: "demo-a", Label: "demo (demo-a)", TopicCount: 1, GoalCount: 2, ReadOnly: true},
			},
		},
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got TasksOptionsOut
	if err := DecodeStrict(raw, &got); err != nil {
		t.Fatalf("strict decode: %v", err)
	}
	if got.ConfigRevision != "cfg-1234" || got.SelectedWorkspaceRef != "demo-a" || len(got.Combinations) != 1 || got.Workspace == nil || len(got.Workspace.LegacyCandidates) != 1 {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	// 旧视图（零值新字段）不得输出新增键，保证修订 1 严格解码兼容。
	legacy := TasksOptionsOut{
		Base:         Base{APIVersion: APIVersion, RequestID: "r-old", InstanceID: "b-1"},
		Profiles:     []TaskProfileOut{},
		Workspaces:   []TaskWorkspaceOut{{Ref: "demo", Label: "demo", ReadOnly: []TaskRefOut{}}},
		Verifiers:    []TaskVerifierOut{{Ref: "stock", Label: "stock", Digest: "d", AllowedPaths: []string{"a.js"}, Checks: []string{}}},
		GoalModes:    []string{TaskGoalHost},
		Capabilities: TasksCapabilities{ExecutionAvailable: true, Mode: TaskModePersistent},
	}
	legacyRaw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	for _, forbidden := range []string{`"config_revision"`, `"selected_workspace_ref"`, `"combinations"`, `"workspace"`, `"verifier_refs"`, `"workspace_refs"`, `"bound"`} {
		if strings.Contains(string(legacyRaw), forbidden) {
			t.Fatalf("旧视图零值不应包含新增键 %s：%s", forbidden, legacyRaw)
		}
	}
}

func TestTaskCodingSOPOutProgressJSON(t *testing.T) {
	withProgress := TaskCodingSOPOut{
		ReleaseRef:  "teda/coding@1",
		Status:      "running",
		TotalSteps:  13,
		NextNodeID:  "approve_plan",
		NextNodeRef: "teda.approval.plan@1",
	}
	raw, err := json.Marshal(withProgress)
	if err != nil {
		t.Fatalf("marshal with progress: %v", err)
	}
	var decoded TaskCodingSOPOut
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal with progress: %v", err)
	}
	if decoded.TotalSteps != 13 || decoded.NextNodeID != "approve_plan" || decoded.NextNodeRef != "teda.approval.plan@1" {
		t.Fatalf("progress round-trip mismatch: %+v", decoded)
	}

	legacy := TaskCodingSOPOut{
		ReleaseRef: "custom/dag@2",
		Status:     "running",
	}
	legacyRaw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	for _, forbidden := range []string{`"total_steps"`, `"next_node_id"`, `"next_node_ref"`} {
		if strings.Contains(string(legacyRaw), forbidden) {
			t.Fatalf("零值进度字段不应序列化 %s：%s", forbidden, legacyRaw)
		}
	}
}
