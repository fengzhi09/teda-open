package backend

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// legacyV1TaskCodingSOPOut 是修订 1 客户端的严格解码 DTO，不含修订 2 新增的
// total_steps、next_node_id、next_node_ref 进度投影字段。
type legacyV1TaskCodingSOPOut struct {
	ReleaseRef     string                             `json:"release_ref"`
	GoalID         string                             `json:"goal_id,omitempty"`
	GoalRevision   string                             `json:"goal_revision,omitempty"`
	Status         string                             `json:"status"`
	Summary        string                             `json:"summary,omitempty"`
	PlanDigest     string                             `json:"plan_digest,omitempty"`
	GrantID        string                             `json:"grant_id,omitempty"`
	SnapshotDigest string                             `json:"snapshot_digest,omitempty"`
	PatchDigest    string                             `json:"patch_digest,omitempty"`
	ChangedPaths   []string                           `json:"changed_paths,omitempty"`
	Nodes          []uiprotocol.TaskCodingSOPNodeOut  `json:"nodes,omitempty"`
	Checks         []uiprotocol.TaskCodingSOPCheckOut `json:"checks,omitempty"`
	Deliverable    bool                               `json:"deliverable"`
	AutoMerged     bool                               `json:"auto_merged"`
}

// legacyV1TaskDetailOut 是修订 1 客户端的严格解码 DTO，不含修订 2 新增的 usage
// 以及 coding_sop 下的 total_steps、next_node_id、next_node_ref 字段。
type legacyV1TaskDetailOut struct {
	uiprotocol.Base
	TaskID         string                          `json:"task_id"`
	Revision       uint64                          `json:"revision"`
	Stage          string                          `json:"stage"`
	Goal           string                          `json:"goal"`
	GoalMode       string                          `json:"goal_mode"`
	GrantEpoch     uint64                          `json:"grant_epoch"`
	Attempts       int                             `json:"attempts"`
	ProfileRef     string                          `json:"profile_ref"`
	Model          string                          `json:"model"`
	WorkspaceRef   string                          `json:"workspace_ref"`
	WorkspaceLabel string                          `json:"workspace_label"`
	VerifierRef    string                          `json:"verifier_ref"`
	VerifierDigest string                          `json:"verifier_digest"`
	ProfileDigest  string                          `json:"profile_digest"`
	CreatedAt      string                          `json:"created_at"`
	UpdatedAt      string                          `json:"updated_at"`
	Runs           []uiprotocol.TaskRunOut         `json:"runs"`
	Pending        []uiprotocol.TaskPermissionOut  `json:"pending"`
	Artifacts      []uiprotocol.TaskArtifactOut    `json:"artifacts"`
	Verification   *uiprotocol.TaskVerificationOut `json:"verification,omitempty"`
	CodingSOP      *legacyV1TaskCodingSOPOut       `json:"coding_sop,omitempty"`
	Failure        *uiprotocol.TaskFailureOut      `json:"failure,omitempty"`
	Checkpoint     *uiprotocol.TaskCheckpointOut   `json:"checkpoint,omitempty"`
	Capabilities   uiprotocol.TasksCapabilities    `json:"capabilities"`
}

func assertLegacyTaskDetailJSONStrict(t *testing.T, label string, raw []byte) legacyV1TaskDetailOut {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("%s 响应不是合法 JSON：%v\n%s", label, err, raw)
	}
	if _, hasUsage := obj["usage"]; hasUsage {
		t.Fatalf("%s 旧视图不得泄漏 usage 键：%s", label, raw)
	}
	if sopRaw, ok := obj["coding_sop"]; ok && len(sopRaw) > 0 && string(sopRaw) != "null" {
		var sopObj map[string]json.RawMessage
		if err := json.Unmarshal(sopRaw, &sopObj); err != nil {
			t.Fatalf("%s coding_sop 不是合法 JSON 对象：%v\n%s", label, err, sopRaw)
		}
		for _, forbidden := range []string{"total_steps", "next_node_id", "next_node_ref"} {
			if _, leaked := sopObj[forbidden]; leaked {
				t.Fatalf("%s 旧视图 coding_sop 不得泄漏 %s 键：%s", label, forbidden, sopRaw)
			}
		}
	}
	var out legacyV1TaskDetailOut
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		t.Fatalf("%s 旧视图严格解码失败：%v\n%s", label, err, raw)
	}
	return out
}

func assertCurrentTaskDetailJSONStrict(t *testing.T, label string, raw []byte, wantTotal int, wantNextID, wantNextRef string, wantUsage bool) uiprotocol.TaskDetailOut {
	t.Helper()
	var stale legacyV1TaskDetailOut
	if err := uiprotocol.DecodeStrict(raw, &stale); err == nil {
		t.Fatalf("%s 当前视图含新增字段，不应被修订 1 严格解码接受：%s", label, raw)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("%s 响应不是合法 JSON：%v\n%s", label, err, raw)
	}
	if wantUsage {
		if _, ok := obj["usage"]; !ok {
			t.Fatalf("%s 当前视图应包含 usage 键：%s", label, raw)
		}
	}
	sopRaw, hasSOP := obj["coding_sop"]
	if !hasSOP {
		t.Fatalf("%s 当前视图应包含 coding_sop：%s", label, raw)
	}
	var sopObj map[string]json.RawMessage
	if err := json.Unmarshal(sopRaw, &sopObj); err != nil {
		t.Fatalf("%s coding_sop 解析失败：%v", label, err)
	}
	if wantTotal > 0 {
		if _, ok := sopObj["total_steps"]; !ok {
			t.Fatalf("%s 当前视图 coding_sop 应包含 total_steps：%s", label, sopRaw)
		}
	}
	if wantNextID != "" {
		if _, ok := sopObj["next_node_id"]; !ok {
			t.Fatalf("%s 当前视图 coding_sop 应包含 next_node_id：%s", label, sopRaw)
		}
	} else if _, leaked := sopObj["next_node_id"]; leaked {
		t.Fatalf("%s 当前视图 coding_sop 在下一步未就绪时不应输出 next_node_id：%s", label, sopRaw)
	}
	if wantNextRef != "" {
		if _, ok := sopObj["next_node_ref"]; !ok {
			t.Fatalf("%s 当前视图 coding_sop 应包含 next_node_ref：%s", label, sopRaw)
		}
	} else if _, leaked := sopObj["next_node_ref"]; leaked {
		t.Fatalf("%s 当前视图 coding_sop 在下一步未就绪时不应输出 next_node_ref：%s", label, sopRaw)
	}

	var cur uiprotocol.TaskDetailOut
	if err := uiprotocol.DecodeStrict(raw, &cur); err != nil {
		t.Fatalf("%s 当前视图严格解码为 TaskDetailOut 失败：%v\n%s", label, err, raw)
	}
	if cur.CodingSOP == nil {
		t.Fatalf("%s 当前视图 coding_sop 不得为空", label)
	}
	if cur.CodingSOP.TotalSteps != wantTotal || cur.CodingSOP.NextNodeID != wantNextID || cur.CodingSOP.NextNodeRef != wantNextRef {
		t.Fatalf("%s 当前视图进度投影不符：got=(%d,%q,%q) want=(%d,%q,%q)",
			label, cur.CodingSOP.TotalSteps, cur.CodingSOP.NextNodeID, cur.CodingSOP.NextNodeRef,
			wantTotal, wantNextID, wantNextRef)
	}
	if wantUsage && cur.Usage == nil {
		t.Fatalf("%s 当前视图 Usage 不得为空", label)
	}
	return cur
}

func isCodingSOPApprovalInProgress(specs []codingsop.NodeSpec, d uiprotocol.TaskDetailOut) bool {
	if len(d.Pending) != 1 || d.CodingSOP == nil || len(d.CodingSOP.Nodes) != 5 {
		return false
	}
	for i := 0; i < 4; i++ {
		n := d.CodingSOP.Nodes[i]
		if n.ID != specs[i].ID || n.Kind != specs[i].Kind || n.Ref != specs[i].Ref || n.Status != string(codingsop.NodeStatusPassed) {
			return false
		}
	}
	approve := d.CodingSOP.Nodes[4]
	return approve.ID == specs[4].ID &&
		approve.Kind == specs[4].Kind &&
		approve.Ref == specs[4].Ref &&
		approve.Status == string(codingsop.NodeStatusRunning)
}

func assertCodingSOPApprovalInProgressNodes(t *testing.T, label string, specs []codingsop.NodeSpec, nodes []uiprotocol.TaskCodingSOPNodeOut) {
	t.Helper()
	if len(nodes) != 5 {
		t.Fatalf("%s 审批进行中节点数应为 5（前 4 步 passed + 第 5 步 approve running），实际 %d：%+v", label, len(nodes), nodes)
	}
	for i := 0; i < 4; i++ {
		got, want := nodes[i], specs[i]
		if got.ID != want.ID || got.Kind != want.Kind || got.Ref != want.Ref || got.Status != string(codingsop.NodeStatusPassed) {
			t.Fatalf("%s 第 %d 步节点不符：got=(id=%q,kind=%q,ref=%q,status=%q) want=(id=%q,kind=%q,ref=%q,status=%q)",
				label, i+1, got.ID, got.Kind, got.Ref, got.Status, want.ID, want.Kind, want.Ref, codingsop.NodeStatusPassed)
		}
	}
	approve, wantApprove := nodes[4], specs[4]
	if approve.ID != wantApprove.ID || approve.Kind != wantApprove.Kind || approve.Ref != wantApprove.Ref || approve.Status != string(codingsop.NodeStatusRunning) {
		t.Fatalf("%s 第 5 步审批节点不符：got=(id=%q,kind=%q,ref=%q,status=%q) want=(id=%q,kind=%q,ref=%q,status=%q)",
			label, approve.ID, approve.Kind, approve.Ref, approve.Status, wantApprove.ID, wantApprove.Kind, wantApprove.Ref, codingsop.NodeStatusRunning)
	}
	if approve.StartedAt == "" {
		t.Fatalf("%s 第 5 步审批节点应记录真实开始时间：%+v", label, approve)
	}
}

func newCodingSOPViewTestServer(t *testing.T) (*Service, *httptest.Server, *uiclient.Client) {
	t.Helper()
	now := time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)
	planJSON, _ := json.Marshal(codingsop.PlanResponse{
		PromptVersion: codingsop.PlanPromptID,
		Summary:       "修复 main.go 库存小于 5 返回 low",
		TargetFiles:   []string{"main.go"},
		Steps:         []codingsop.PlanStep{{ID: "s1", Summary: "补充边界判断", TargetFiles: []string{"main.go"}, Verification: "go test ./..."}},
	})
	exec := &codingPlanUsageExecutor{
		syntheticCodingExecutor: &syntheticCodingExecutor{
			onExecute: func(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
				ev := runmodel.UsageEvidence{
					Run: spec.Run, Phase: taskruntime.UsagePhaseImplement, Provider: "codex",
					RequestedModel: "synthetic-model", ActualModel: "codex-impl-1",
					Input: runmodel.ReceiptTokens(2000, "codex.receipt"), Output: runmodel.ReceiptTokens(1000, "codex.receipt"),
					At: now.Add(2 * time.Second),
				}
				if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev}); err != nil {
					return err
				}
				return writeFixedMain(context.Background(), spec, obs)
			},
		},
		onPlan: func(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (string, error) {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: taskruntime.UsagePhasePlan, Provider: "codex",
				RequestedModel: "synthetic-model", ActualModel: "codex-plan-1",
				Input: runmodel.ReceiptTokens(1000, "codex.receipt"), Output: runmodel.ReceiptTokens(500, "codex.receipt"),
				At: now.Add(time.Second),
			}
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev}); err != nil {
				return "", err
			}
			return string(planJSON), nil
		},
	}

	env := newCodingTaskEnv(t, nil)
	budgetPath := filepath.Join(t.TempDir(), "budget.json")
	resolver, err := NewTaskUsagePricingResolverFromPath(budgetPath, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewTaskUsagePricingResolverFromPath: %v", err)
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:            env.rtDir,
		Executor:       exec,
		Preparer:       env.verify,
		Verifier:       env.verify,
		ResolvePricing: resolver,
		CodingSOP:      &taskruntime.CodingSOPConfig{},
	})
	if err != nil {
		t.Fatalf("taskruntime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	tasksCfg := *env.cfg.Tasks
	tasksCfg.Runtime = rt
	cfg := env.cfg
	cfg.Tasks = &tasksCfg
	cfg.BudgetSettingsPath = budgetPath
	svc, err := New(cfg)
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	ts := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(func() {
		ts.Close()
		svc.Close()
	})
	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: "token-0123456789", InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatalf("uiclient.New: %v", err)
	}
	callOK[uiprotocol.BudgetOut](t, cli, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		Settings: uiprotocol.BudgetSettings{
			Model: "ref-codex", Currency: "CNY", InputRate: 1_000_000, OutputRate: 2_000_000, OutputTokens: 1024,
		},
	})
	return svc, ts, cli
}

// TestInProcessContextViewIsolationForCodingSOPAndGoalsStart 使用真实 viewLegacy / viewCurrent / 缺省上下文
// 验证进程内 Dispatch、getTask 与 ui.goals.start 的响应视图隔离。
func TestInProcessContextViewIsolationForCodingSOPAndGoalsStart(t *testing.T) {
	specs := codingsop.AllStepSpecs()
	if len(specs) != 13 {
		t.Fatalf("前置核对：codingsop 图节点数应为 13，实际 %d", len(specs))
	}
	if specs[4].ID != "approve" || specs[4].Kind != "human" || specs[4].Ref != "permission.approve_change@1" {
		t.Fatalf("前置核对：第 5 步应为审批节点 approve，实际 %+v", specs[4])
	}
	svc, _, cli := newCodingSOPViewTestServer(t)

	// 先通过当前上下文调用 ui.goals.start 创建真实编码任务，确认嵌套 Task 正常返回。
	startArgs, err := json.Marshal(map[string]any{
		"api_version":                  uiprotocol.APIVersion,
		"request_id":                   "r-inproc-gs",
		"command_id":                   "cmd-inproc-gs-1",
		"expected_backend_instance_id": svc.InstanceID(),
		"confirmed":                    true,
		"topic_title":                  "进程内上下文验证议题",
		"draft": map[string]any{
			"title":     "进程内上下文验证目标",
			"objective": "修复 main.go 中库存小于 5 返回 low",
		},
		"suite_id":       codingSuiteID,
		"suite_revision": codingSuiteRevision,
		"profile_ref":    "p-coding",
		"workspace_ref":  "ws-main",
		"verifier_ref":   "v-coding",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 旧上下文调用 ui.goals.start 仍按修订 2 门禁拒绝。
	if _, prob, _ := svc.Dispatch(withResponseView(context.Background(), viewLegacy), uiprotocol.Request{
		FuncName: uiprotocol.FuncGoalsStart,
		FuncArgs: startArgs,
	}); prob == nil || prob.Code != uiprotocol.CodeVersionUnsupported {
		t.Fatalf("旧上下文 ui.goals.start 应返回 VersionUnsupported，实际 %+v", prob)
	}

	rawStart, prob, _ := svc.Dispatch(withResponseView(context.Background(), viewCurrent), uiprotocol.Request{
		FuncName: uiprotocol.FuncGoalsStart,
		FuncArgs: startArgs,
	})
	if prob != nil {
		t.Fatalf("当前上下文 ui.goals.start 失败：%+v", prob)
	}
	var started uiprotocol.GoalsStartOut
	if err := uiprotocol.DecodeStrict(rawStart, &started); err != nil || started.TaskID == "" || started.Task == nil {
		t.Fatalf("当前上下文 ui.goals.start 解码失败：err=%v out=%+v", err, started)
	}

	// 等待到达审批节点：前 4 步已 passed，第 5 步 approve 已进入 running，NextNodeID/NextNodeRef 为空。
	waiting := waitCodingTaskState(t, cli, started.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return isCodingSOPApprovalInProgress(specs, d)
	})
	assertCodingSOPApprovalInProgressNodes(t, "in-process waiting", specs, waiting.CodingSOP.Nodes)
	if waiting.CodingSOP.TotalSteps != 13 || waiting.CodingSOP.NextNodeID != "" || waiting.CodingSOP.NextNodeRef != "" {
		t.Fatalf("进程内审批进行中进度投影异常：%+v", waiting.CodingSOP)
	}

	getArgs := []byte(`{"api_version":"1","request_id":"r-inproc-get","task_id":"` + started.TaskID + `"}`)

	// 1. 进程内 viewLegacy 上下文 Dispatch：隔离进度三字段与 usage。
	rawLegacy, prob, _ := svc.Dispatch(withResponseView(context.Background(), viewLegacy), uiprotocol.Request{
		FuncName: uiprotocol.FuncTasksGet,
		FuncArgs: getArgs,
	})
	if prob != nil {
		t.Fatalf("viewLegacy Dispatch ui.tasks.get 失败：%+v", prob)
	}
	legacyDispatch := assertLegacyTaskDetailJSONStrict(t, "in-process viewLegacy Dispatch", rawLegacy)
	if legacyDispatch.CodingSOP == nil {
		t.Fatal("in-process viewLegacy Dispatch 应保留 coding_sop")
	}
	assertCodingSOPApprovalInProgressNodes(t, "in-process viewLegacy Dispatch", specs, legacyDispatch.CodingSOP.Nodes)

	// 2. 进程内直接调用 getTask(viewLegacy)：同样隔离进度三字段与 usage。
	directLegacy, prob := svc.getTask(withResponseView(context.Background(), viewLegacy), uiprotocol.TasksGetArgs{TaskID: started.TaskID})
	if prob != nil {
		t.Fatalf("viewLegacy getTask 失败：%+v", prob)
	}
	if directLegacy.Usage != nil || directLegacy.CodingSOP == nil ||
		directLegacy.CodingSOP.TotalSteps != 0 || directLegacy.CodingSOP.NextNodeID != "" || directLegacy.CodingSOP.NextNodeRef != "" {
		t.Fatalf("viewLegacy getTask 不得返回 usage 或进度三字段：usage=%+v sop=%+v", directLegacy.Usage, directLegacy.CodingSOP)
	}
	assertCodingSOPApprovalInProgressNodes(t, "viewLegacy getTask", specs, directLegacy.CodingSOP.Nodes)

	// 3. 随后用 viewCurrent 与缺省 context.Background() 只读查询，total_steps=13、审批节点运行态与 usage 均完整返回，
	// 且下一步尚不能判定，NextNodeID 与 NextNodeRef 为空。
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "viewCurrent", ctx: withResponseView(context.Background(), viewCurrent)},
		{name: "defaultBackground", ctx: context.Background()},
	} {
		rawCur, prob, _ := svc.Dispatch(tc.ctx, uiprotocol.Request{
			FuncName: uiprotocol.FuncTasksGet,
			FuncArgs: getArgs,
		})
		if prob != nil {
			t.Fatalf("%s Dispatch ui.tasks.get 失败：%+v", tc.name, prob)
		}
		cur := assertCurrentTaskDetailJSONStrict(t, tc.name+" Dispatch", rawCur, 13, "", "", true)
		assertCodingSOPApprovalInProgressNodes(t, tc.name+" Dispatch", specs, cur.CodingSOP.Nodes)
	}

	// 4. 清理等待中的任务，避免测试退出时残留后台运行。
	cur := getTask(t, cli, started.TaskID)
	callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-inproc-cancel-1",
		TaskID:                    started.TaskID,
		ExpectedRevision:          cur.Revision,
	})
}
