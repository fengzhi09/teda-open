package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"teda/internal/builtins"
	"teda/internal/decision"
	"teda/internal/resource"
	"teda/internal/runmodel"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// newPreviewCodingEnv 在编码夹具上补齐显式「工程 <-> 验收器」绑定、第二档位与不可用档位，
// 使预览能真实区分已就绪、备用与不可用的执行组合。
func newPreviewCodingEnv(t *testing.T) *codingTaskEnv {
	t.Helper()
	env := newCodingTaskEnv(t, writeFixedMain)
	base := t.TempDir()
	altWs := filepath.Join(base, "alt-repo")
	altChecks := filepath.Join(base, "alt-checks")
	for _, d := range []string{altWs, altChecks} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(altWs, "main.go"), []byte(codingMainBaseline), 0o600); err != nil {
		t.Fatal(err)
	}
	env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
	env.cfg.Tasks.Workspaces = append(env.cfg.Tasks.Workspaces, TaskWorkspace{
		Ref: "ws-alt", Label: "备用仓库", Root: altWs, VerifierRefs: []string{"v-coding-2"},
	})
	env.cfg.Tasks.Verifiers = append(env.cfg.Tasks.Verifiers, TaskVerifier{
		Ref: "v-coding-2", Label: "备用验收器", WorkspaceRefs: []string{"ws-alt"},
		Profile: runmodel.VerifierProfile{
			Ref: "v-coding-2", Digest: "ver-dig-2", Argv: []string{"go", "test"},
			ReadRoot: altChecks, AllowedPaths: []string{"main.go"},
			Checks: []runmodel.VerifierCheck{{Name: "unit-alt"}},
		},
	})
	env.cfg.Tasks.Profiles = append(env.cfg.Tasks.Profiles,
		TaskProfile{
			Ref: "p-coding-2", Label: "备用编码档位", Agent: "mcode", Model: "synthetic-model-2", Available: true,
			Runtime: runmodel.RuntimeProfile{Ref: "p-coding-2", Digest: "prof-dig-2", Image: "img@sha256:2222", Argv: []string{"fake2"}, Model: "synthetic-model-2"},
		},
		TaskProfile{
			Ref: "p-unavailable", Label: "不可用档位", Agent: "codex", Model: "missing-model",
			Available: false, UnavailableReason: "该档位所需执行器未安装。",
			Runtime: runmodel.RuntimeProfile{Ref: "p-unavailable", Digest: "prof-dig-3", Image: "img@sha256:3333", Argv: []string{"fake3"}, Model: "missing-model"},
		},
	)
	return env
}

// setupPreviewIsolation 把语义召回目录与决策模型都固定到测试替身，保证不读取用户本机模型数据、不调用任何模型。
func setupPreviewIsolation(t *testing.T, svc *Service) *stubDecisionEngine {
	t.Helper()
	q8Dir := t.TempDir()
	t.Setenv("TEDA_LOCALRECALL_DIR", q8Dir)
	stub := &stubDecisionEngine{proposeFn: func(context.Context, decision.Input) (decision.Result, error) {
		return decision.Result{}, decision.ErrUnavailable
	}}
	svc.decisionTestCaller = stub
	setBoardSuggestHook(t, svc, &boardSuggestHook{localRecallDir: q8Dir})
	return stub
}

func previewArgs(instanceID string, draft uiprotocol.GoalStartDraft, dims *uiprotocol.BoardDimensions) uiprotocol.GoalsPreviewArgs {
	return uiprotocol.GoalsPreviewArgs{ExpectedBackendInstanceID: instanceID, Draft: draft, Dimensions: dims}
}

var (
	codingPreviewDraft = uiprotocol.GoalStartDraft{
		Title:       "修改 stock.js 代码补丁",
		Objective:   "给商品卡加低库存提示，低于 5 件返回 low",
		Constraints: []string{"只改 stock.js"},
		Acceptance:  []string{"独立行为、规格与规范检查通过"},
	}
	presalesPreviewDraft = uiprotocol.GoalStartDraft{
		Title:     "女装通勤裙售前推荐草稿",
		Objective: "为顾客挑选两款通勤纯色裙并起草推荐草稿",
	}
	codingDims   = &uiprotocol.BoardDimensions{Deliverable: "code_patch", Intent: "modify_code"}
	presalesDims = &uiprotocol.BoardDimensions{Deliverable: "reviewable_reply", Intent: "pick_style"}
)

func callPreview(t *testing.T, cli *uiclient.Client, args uiprotocol.GoalsPreviewArgs) uiprotocol.GoalsPreviewOut {
	t.Helper()
	var out uiprotocol.GoalsPreviewOut
	if err := cli.Call(context.Background(), uiprotocol.FuncGoalsPreview, args, &out); err != nil {
		t.Fatalf("ui.goals.preview: %v", err)
	}
	return out
}

// assertPreviewNoPersistence 必须在任何看板读取之前调用：预览本身不得打开目标簿，
// 状态目录里只能有召回所需的预置套件目录，不得出现 goalbook 或其他数据。
func assertPreviewNoPersistence(t *testing.T, svc *Service, stateDir string) {
	t.Helper()
	svc.mu.Lock()
	opened := svc.board != nil
	svc.mu.Unlock()
	if opened {
		t.Fatalf("预览不得打开目标簿")
	}
	entries, err := os.ReadDir(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return // 请求在任何目录初始化前结束：什么都没写。
	}
	if err != nil {
		t.Fatalf("读取状态目录：%v", err)
	}
	for _, e := range entries {
		if e.Name() != "builtins-resources" {
			t.Fatalf("预览不得在状态目录写入目标簿或其他数据：%s", e.Name())
		}
	}
}

// assertPreviewReadOnly 核对预览后看板为空、任务为零、执行器未触发、未落盘启动回执。
func assertPreviewReadOnly(t *testing.T, svc *Service, cli *uiclient.Client, exec *syntheticCodingExecutor, stateDir string) {
	t.Helper()
	board := getBoardOut(t, cli)
	if len(board.Topics) != 0 || len(board.Goals) != 0 {
		t.Fatalf("预览不得产生议题或目标：topics=%d goals=%d", len(board.Topics), len(board.Goals))
	}
	if n := listTasksCount(t, cli); n != 0 {
		t.Fatalf("预览不得创建任务：count=%d", n)
	}
	if exec != nil {
		if execs, _ := exec.counts(); execs != 0 {
			t.Fatalf("预览不得触发执行器：execs=%d", execs)
		}
	}
	if _, err := os.Stat(filepath.Join(svc.goalStartReceiptDir(), goalStartReceiptFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("预览不得落盘启动回执：stat err=%v", err)
	}
}

func assertPreviewNoLeak(t *testing.T, out any, forbidden ...string) {
	t.Helper()
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, f := range append([]string{"suite:teda/", "token-0123456789"}, forbidden...) {
		if f != "" && strings.Contains(string(raw), f) {
			t.Fatalf("预览输出泄漏 %q：%s", f, raw)
		}
	}
}

func setSuiteEnabled(t *testing.T, ctx context.Context, svc *Service, pkg string, enabled bool) {
	t.Helper()
	cat, err := builtins.Open(ctx, svc.boardBuiltinsResourceDir(), svc.boardWorkspaceID())
	if err != nil {
		t.Fatalf("open builtins: %v", err)
	}
	defer func() { _ = cat.Close() }()
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: svc.boardWorkspaceID()}
	if _, err := cat.Service().SetEnabled(ctx, admin, builtins.SourceBuiltin, pkg, enabled); err != nil {
		t.Fatalf("set enabled %s=%v: %v", pkg, enabled, err)
	}
}

func manualOption(out uiprotocol.GoalsPreviewOut, suiteID string) *uiprotocol.GoalsPreviewManualOption {
	for i := range out.ManualOptions {
		if out.ManualOptions[i].SuiteID == suiteID {
			return &out.ManualOptions[i]
		}
	}
	return nil
}

// TestGoalsPreviewCodingDraftRealCandidatesAndExecution 覆盖编程草稿：真实候选、来源与版本、
// 已核实的档位/模型/工程/验收组合、不可用档位明确标注、两条手选项，且全程只读。
func TestGoalsPreviewCodingDraftRealCandidatesAndExecution(t *testing.T) {
	env := newPreviewCodingEnv(t)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	decStub := setupPreviewIsolation(t, svc)
	stateDir := svc.cfg.StateDir

	out := callPreview(t, cli, previewArgs(svc.InstanceID(), codingPreviewDraft, codingDims))
	assertPreviewNoPersistence(t, svc, stateDir)

	if out.Draft.Title != codingPreviewDraft.Title || out.Dimensions == nil || out.Dimensions.Deliverable != "code_patch" {
		t.Fatalf("草稿回显不符：%+v", out)
	}
	if out.Suggestion == nil || out.Suggestion.Recommended != uiprotocol.SuiteCodingID || out.Suggestion.RecommendedRev != uiprotocol.SuiteCodingRevision {
		t.Fatalf("编程草稿应推荐编程套件：%+v", out.Suggestion)
	}
	if out.Suggestion.GoalID != "" || out.Suggestion.Revision != 0 {
		t.Fatalf("草稿预览不得冒充持久目标：%+v", out.Suggestion)
	}
	if out.Suggestion.Status != "recommended" || out.Suggestion.Reason == "" {
		t.Fatalf("推荐状态与理由缺失：%+v", out.Suggestion)
	}
	codingCand := slices.DeleteFunc(slices.Clone(out.Suggestion.Candidates), func(c uiprotocol.SuiteCandidate) bool { return c.SuiteID != uiprotocol.SuiteCodingID })
	if len(codingCand) != 1 || codingCand[0].SuiteRevision != uiprotocol.SuiteCodingRevision || len(codingCand[0].Sources) == 0 || codingCand[0].MatchLevel == "" || codingCand[0].Reason == "" {
		t.Fatalf("候选应带来源、匹配层级、版本与理由：%+v", out.Suggestion.Candidates)
	}
	if calls, _, _, _, _ := decStub.stats(); calls != 0 {
		t.Fatalf("维度树定案不得调用决策模型，实际 %d 次", calls)
	}

	if out.Execution == nil || !out.Execution.Available || len(out.Execution.Gaps) != 0 {
		t.Fatalf("编程执行组合应可用且无缺口：%+v", out.Execution)
	}
	profileRefs := []string{}
	for _, p := range out.Execution.Profiles {
		profileRefs = append(profileRefs, p.Ref)
		if p.Ref == "p-unavailable" && (p.Available || p.UnavailableReason == "") {
			t.Fatalf("不可用档位不得报为可用：%+v", p)
		}
		if p.Ref == "p-coding" && (!p.Available || p.Agent == "" || p.Model == "") {
			t.Fatalf("可用档位应带 Agent/模型与引用：%+v", p)
		}
	}
	if !slices.Contains(profileRefs, "p-coding") || !slices.Contains(profileRefs, "p-coding-2") {
		t.Fatalf("应列出全部已登记档位供手选：%v", profileRefs)
	}
	if len(out.Execution.Workspaces) != 2 || len(out.Execution.Verifiers) != 2 || len(out.Execution.Combinations) != 2 {
		t.Fatalf("应列出工程、验收器及显式绑定组合：%+v", out.Execution)
	}
	if out.Execution.ConfigRevision == "" {
		t.Fatalf("执行组合应带受信配置修订")
	}

	if len(out.ManualOptions) != 2 {
		t.Fatalf("应固定列出两条手选项：%+v", out.ManualOptions)
	}
	codingOpt := manualOption(out, uiprotocol.SuiteCodingID)
	presalesOpt := manualOption(out, uiprotocol.SuiteCustomerServiceID)
	if codingOpt == nil || codingOpt.Status != uiprotocol.GoalsPreviewReady || codingOpt.SuiteRevision != uiprotocol.SuiteCodingRevision ||
		len(codingOpt.Required) == 0 || len(codingOpt.Effects) == 0 || codingOpt.Entry == "" {
		t.Fatalf("编程手选项应标为已就绪并列出所需能力：%+v", codingOpt)
	}
	if !slices.Contains(codingOpt.Agents, "codex") || !slices.Contains(codingOpt.Agents, "mcode") {
		t.Fatalf("应列出可用执行 Agent 供展示而非选定：%v", codingOpt.Agents)
	}
	if presalesOpt == nil || presalesOpt.SuiteRevision != uiprotocol.SuiteCustomerServiceRev || presalesOpt.Entry == "" {
		t.Fatalf("客服手选项应带版本与入口说明：%+v", presalesOpt)
	}
	if out.Workspace == nil || out.Workspace.WorkspaceID == "" || len(out.Workspace.LegacyCandidates) != 0 {
		t.Fatalf("应给出工作空间身份且不含旧记录：%+v", out.Workspace)
	}
	assertPreviewNoLeak(t, out, svc.cfg.Workspace, stateDir, env.rtDir)
	assertPreviewReadOnly(t, svc, cli, env.exec, stateDir)

	// 无维度时同一编程草稿仍应经召回给出编程候选，且同样只读。
	plain := callPreview(t, cli, previewArgs(svc.InstanceID(), codingPreviewDraft, nil))
	if plain.Suggestion == nil || plain.Suggestion.Recommended != uiprotocol.SuiteCodingID || plain.Dimensions != nil {
		t.Fatalf("无维度编程草稿预览异常：%+v", plain.Suggestion)
	}
	assertPreviewReadOnly(t, svc, cli, env.exec, stateDir)
}

// TestGoalsPreviewNoMatchDoesNotPad 覆盖无匹配：授权目录内没有匹配套件时明确说明，不凑数、不自动选第一项。
func TestGoalsPreviewNoMatchDoesNotPad(t *testing.T) {
	env := newPreviewCodingEnv(t)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	setupPreviewIsolation(t, svc)
	setSuiteEnabled(t, context.Background(), svc, builtins.PackageCustomerService, false)
	stateDir := svc.cfg.StateDir

	out := callPreview(t, cli, previewArgs(svc.InstanceID(), presalesPreviewDraft, presalesDims))
	assertPreviewNoPersistence(t, svc, stateDir)
	if out.Suggestion == nil || out.Suggestion.Status != "empty_no_match" || out.Suggestion.Recommended != "" || len(out.Suggestion.Candidates) != 0 {
		t.Fatalf("无匹配时不得凑数或自动选用：%+v", out.Suggestion)
	}
	if !out.Suggestion.NeedsClarify || out.Suggestion.ClarifyPrompt == "" {
		t.Fatalf("无匹配应提示补充条件或手选：%+v", out.Suggestion)
	}
	if len(out.ManualOptions) != 2 {
		t.Fatalf("无匹配时仍应提供手选项：%+v", out.ManualOptions)
	}
	assertPreviewReadOnly(t, svc, cli, env.exec, stateDir)
}

// TestGoalsPreviewUnconfiguredBackendStillAdvises 覆盖未配置执行服务：预览照常给出建议与手选项，
// 编程手选项标为待配置并列出缺口，不暗设执行者。
func TestGoalsPreviewUnconfiguredBackendStillAdvises(t *testing.T) {
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	setupPreviewIsolation(t, svc)

	var tasks uiprotocol.TasksOptionsOut
	if err := cli.Call(context.Background(), uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{}, &tasks); err != nil {
		t.Fatalf("tasks options: %v", err)
	}
	if tasks.Capabilities.ExecutionAvailable {
		t.Fatalf("前提：该后台不应有执行服务")
	}

	out := callPreview(t, cli, previewArgs(svc.InstanceID(), codingPreviewDraft, codingDims))
	if out.Suggestion == nil || out.Suggestion.Recommended != uiprotocol.SuiteCodingID {
		t.Fatalf("未配置执行服务时仍应给出套件建议：%+v", out.Suggestion)
	}
	if out.Execution == nil || out.Execution.Available || !slices.Contains(out.Execution.Gaps, "未连接执行服务") {
		t.Fatalf("未配置时应明确列出缺口：%+v", out.Execution)
	}
	if len(out.Execution.Profiles) != 0 || len(out.Execution.Workspaces) != 0 || len(out.Execution.Combinations) != 0 {
		t.Fatalf("未配置时不得虚构档位、工程或组合：%+v", out.Execution)
	}
	codingOpt := manualOption(out, uiprotocol.SuiteCodingID)
	if codingOpt == nil || codingOpt.Status != uiprotocol.GoalsPreviewNeedsConfig || len(codingOpt.Agents) != 0 || !strings.Contains(codingOpt.Reason, "未连接执行服务") {
		t.Fatalf("编程手选项应标为待配置且不暗设执行者：%+v", codingOpt)
	}
	if len(out.Notes) == 0 {
		t.Fatalf("未配置时应给出咨询说明")
	}
	assertPreviewNoPersistence(t, svc, stateDir)
	board := getBoardOut(t, cli)
	if len(board.Topics) != 0 || len(board.Goals) != 0 {
		t.Fatalf("未配置后台上的预览不得产生副作用")
	}
	assertPreviewNoLeak(t, out, wsDir, stateDir)
}

// TestGoalsPreviewCanceledReturnsCanceledWithoutEffect 覆盖取消：请求上下文取消时返回 Canceled，
// 不输出候选、不产生任何副作用。
func TestGoalsPreviewCanceledReturnsCanceledWithoutEffect(t *testing.T) {
	env := newPreviewCodingEnv(t)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	setupPreviewIsolation(t, svc)
	stateDir := svc.cfg.StateDir

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	var out uiprotocol.GoalsPreviewOut
	if err := cli.Call(canceled, uiprotocol.FuncGoalsPreview, previewArgs(svc.InstanceID(), codingPreviewDraft, codingDims), &out); err == nil {
		t.Fatalf("已取消的请求不应成功")
	}

	body := mustJSON(t, uiprotocol.Request{FuncName: uiprotocol.FuncGoalsPreview, FuncAuth: "token-0123456789", FuncArgs: mustJSON(t, map[string]any{
		"api_version": "1", "request_id": "r-cancel", "expected_backend_instance_id": svc.InstanceID(), "draft": codingPreviewDraft,
	})})
	req := httptest.NewRequest(http.MethodPost, "/api/func_routes", strings.NewReader(string(body))).WithContext(canceled)
	req.Host = "127.0.0.1"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
	rec := httptest.NewRecorder()
	svc.Handler(HandlerOptions{Address: "127.0.0.1"}).ServeHTTP(rec, req)
	if rec.Code != 499 || rawProblemCode(t, rec.Body.Bytes()) != uiprotocol.CodeCanceled {
		t.Fatalf("取消的预览应返回 499 Canceled：status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertPreviewNoPersistence(t, svc, stateDir)
	assertPreviewReadOnly(t, svc, cli, env.exec, stateDir)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
