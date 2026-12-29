package backend

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// newRichCodingGoalsEnv 在现有编码测试夹具基础上按显式工作空间与工程-验收器双向绑定模式，
// 补充第二套已登记档位/工程/验收器、同工程备用验收器、未绑定验收器、不可用档位与只读目录，
// 以便真实覆盖“不自动选第一个”“多引用切换冲突”“错配/未绑定组合拒绝”“未登记/不可用档位拒绝”等场景。
func newRichCodingGoalsEnv(t *testing.T, onExecute func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error) *codingTaskEnv {
	t.Helper()
	env := newCodingTaskEnv(t, onExecute)
	base := t.TempDir()
	docsDir := filepath.Join(base, "docs")
	altWsDir := filepath.Join(base, "alt-repo")
	mainChecks2Dir := filepath.Join(base, "main-checks-2")
	altChecksDir := filepath.Join(base, "alt-checks")
	unboundChecksDir := filepath.Join(base, "unbound-checks")
	for _, d := range []string{docsDir, altWsDir, mainChecks2Dir, altChecksDir, unboundChecksDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(docsDir, "spec.md"), []byte("# 规格\n库存小于 5 返回 low。\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(altWsDir, "main.go"), []byte(codingMainBaseline), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainChecks2Dir, "check.txt"), []byte("main checks 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(altChecksDir, "check.txt"), []byte("alt checks\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unboundChecksDir, "check.txt"), []byte("unbound checks\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env.cfg.WorkspaceID = workspaceIDForPath(env.wsDir)
	env.cfg.WorkspaceMode = WorkspaceModeExplicit
	env.cfg.Tasks.Profiles = append(env.cfg.Tasks.Profiles,
		TaskProfile{
			Ref: "p-coding-2", Label: "备用编码档位", Agent: "mcode", Model: "synthetic-model-2",
			Available: true,
			Runtime:   runmodel.RuntimeProfile{Ref: "p-coding-2", Digest: "prof-dig-2", Image: "img@sha256:2222", Argv: []string{"fake2"}, Model: "synthetic-model-2"},
		},
		TaskProfile{
			Ref: "p-unavailable", Label: "不可用档位", Agent: "codex", Model: "missing-model",
			Available: false, UnavailableReason: "该档位所需执行器未安装。",
			Runtime: runmodel.RuntimeProfile{Ref: "p-unavailable", Digest: "prof-dig-3", Image: "img@sha256:3333", Argv: []string{"fake3"}, Model: "missing-model"},
		},
	)
	env.cfg.Tasks.Workspaces[0].ReadOnly = []TaskReadRoot{
		{Ref: "docs", Label: "规格说明", Path: docsDir},
	}
	env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding", "v-coding-main-2"}
	env.cfg.Tasks.Workspaces = append(env.cfg.Tasks.Workspaces, TaskWorkspace{
		Ref: "ws-alt", Label: "备用仓库", Root: altWsDir,
		VerifierRefs: []string{"v-coding-2"},
	})
	env.cfg.Tasks.Verifiers[0].WorkspaceRefs = []string{"ws-main"}
	env.cfg.Tasks.Verifiers = append(env.cfg.Tasks.Verifiers,
		TaskVerifier{
			Ref: "v-coding-main-2", Label: "主仓备用验收器",
			WorkspaceRefs: []string{"ws-main"},
			Profile: runmodel.VerifierProfile{
				Ref: "v-coding-main-2", Digest: "ver-dig-main-2", Argv: []string{"go", "test"},
				ReadRoot:     mainChecks2Dir,
				AllowedPaths: []string{"main.go"},
				Checks:       []runmodel.VerifierCheck{{Name: "unit-main-2"}},
			},
		},
		TaskVerifier{
			Ref: "v-coding-2", Label: "备用验收器",
			WorkspaceRefs: []string{"ws-alt"},
			Profile: runmodel.VerifierProfile{
				Ref: "v-coding-2", Digest: "ver-dig-2", Argv: []string{"go", "test"},
				ReadRoot:     altChecksDir,
				AllowedPaths: []string{"main.go"},
				Checks:       []runmodel.VerifierCheck{{Name: "unit-alt"}},
			},
		},
		TaskVerifier{
			Ref: "v-unbound", Label: "未绑定验收器",
			Profile: runmodel.VerifierProfile{
				Ref: "v-unbound", Digest: "ver-dig-unbound", Argv: []string{"go", "test"},
				ReadRoot:     unboundChecksDir,
				AllowedPaths: []string{"main.go"},
				Checks:       []runmodel.VerifierCheck{{Name: "unit-unbound"}},
			},
		},
	)
	return env
}

func baseCodingStartArgs(instanceID, cmdID string) uiprotocol.GoalsStartArgs {
	return uiprotocol.GoalsStartArgs{
		CommandID:                 cmdID,
		ExpectedBackendInstanceID: instanceID,
		Confirmed:                 true,
		TopicTitle:                "库存边界议题",
		TopicSummary:              "修正库存阈值逻辑并完成独立验收",
		Draft: uiprotocol.GoalStartDraft{
			Title:       "修复库存告警边界",
			Objective:   "当库存数量 n < 5 时返回 low，其余返回 ok",
			Constraints: []string{"仅修改 main.go", "不修改源工程目录"},
			Acceptance:  []string{"独立行为、规格与规范检查均通过"},
		},
		SuiteID:         uiprotocol.SuiteCodingID,
		SuiteRevision:   uiprotocol.SuiteCodingRevision,
		ProfileRef:      "p-coding",
		WorkspaceRef:    "ws-main",
		VerifierRef:     "v-coding",
		ReadRefs:        []string{"docs"},
		DeadlineSeconds: 120,
	}
}

func listTasksCount(t *testing.T, cli *uiclient.Client) int {
	t.Helper()
	var list uiprotocol.TasksListOut
	if err := cli.Call(context.Background(), uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{}, &list); err != nil {
		t.Fatalf("ui.tasks.list: %v", err)
	}
	return len(list.Tasks)
}

func assertNoBoardOrTaskSideEffects(t *testing.T, svc *Service, cli *uiclient.Client, exec *syntheticCodingExecutor) {
	t.Helper()
	board := getBoardOut(t, cli)
	if len(board.Topics) != 0 || len(board.Goals) != 0 {
		t.Fatalf("被拒绝的 ui.goals.start 不得产生议题或目标：topics=%d goals=%d", len(board.Topics), len(board.Goals))
	}
	if n := listTasksCount(t, cli); n != 0 {
		t.Fatalf("被拒绝的 ui.goals.start 不得创建任务：count=%d", n)
	}
	if execs, _ := exec.counts(); execs != 0 {
		t.Fatalf("被拒绝的 ui.goals.start 不得触发执行器：execs=%d", execs)
	}
	receiptPath := filepath.Join(svc.goalStartReceiptDir(), goalStartReceiptFileName)
	if _, err := os.Stat(receiptPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("副作用前拒绝不得落盘启动回执文件：stat err=%v", err)
	}
}

// assertCodingSOPDeliveredWithReceipts 核对成功交付的编码任务具备真实 13 个编码 SOP 节点轨迹、
// 三项独立验收（behavior/spec/standards）通过且摘要绑定一致，以及完整的目标启动回执与目标簿链接回执。
func assertCodingSOPDeliveredWithReceipts(
	t *testing.T,
	svc *Service,
	cli *uiclient.Client,
	cmdID, topicID, goalID, taskID, wantWorkspaceRef, wantVerifierRef string,
	wantTopicReceipt, wantGoalReceipt bool,
) {
	t.Helper()
	var detail uiprotocol.TaskDetailOut
	if err := cli.Call(context.Background(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &detail); err != nil {
		t.Fatalf("ui.tasks.get: %v", err)
	}
	if detail.WorkspaceRef != wantWorkspaceRef || detail.VerifierRef != wantVerifierRef {
		t.Fatalf("任务详情工程或验收器引用不符：got ws=%q ver=%q want ws=%q ver=%q",
			detail.WorkspaceRef, detail.VerifierRef, wantWorkspaceRef, wantVerifierRef)
	}
	if detail.CodingSOP == nil || !detail.CodingSOP.Deliverable || detail.CodingSOP.AutoMerged {
		t.Fatalf("编码套件 DAG 结论异常：%+v", detail.CodingSOP)
	}
	sop := detail.CodingSOP
	if sop.ReleaseRef != codingReleaseRef || sop.GoalID != goalID || sop.Status != string(codingsop.StatusPassed) {
		t.Fatalf("编码套件元数据异常：%+v", sop)
	}
	if sop.PlanDigest == "" || sop.GrantID == "" || sop.SnapshotDigest == "" || sop.PatchDigest == "" {
		t.Fatalf("编码套件缺少计划/授权/快照/补丁摘要：%+v", sop)
	}

	// 核对真实 13 个编码 SOP 节点（8 执行 + 5 验收）全部按定义执行并通过。
	wantNodes := codingsop.AllStepSpecs()
	if len(wantNodes) != 13 {
		t.Fatalf("编码 SOP 真实节点定义应为 13 个，实际 %d", len(wantNodes))
	}
	if len(sop.Nodes) != len(wantNodes) {
		t.Fatalf("编码图节点数应为 %d，实际 %d：%+v", len(wantNodes), len(sop.Nodes), sop.Nodes)
	}
	for i, want := range wantNodes {
		got := sop.Nodes[i]
		if got.ID != want.ID || got.Kind != want.Kind || got.Ref != want.Ref || got.Status != string(codingsop.NodeStatusPassed) {
			t.Fatalf("第 %d 个编码图节点不符：got=%+v want={ID:%s Kind:%s Ref:%s Status:%s}",
				i+1, got, want.ID, want.Kind, want.Ref, codingsop.NodeStatusPassed)
		}
	}

	// 核对三项独立验收（behavior/spec/standards）全部通过且绑定同一快照与补丁摘要。
	if len(sop.Checks) != len(codingRequiredChecks) {
		t.Fatalf("三项独立验收数量不符：got=%d want=%d (%+v)", len(sop.Checks), len(codingRequiredChecks), sop.Checks)
	}
	seenChecks := make(map[string]bool, len(sop.Checks))
	for _, chk := range sop.Checks {
		seenChecks[chk.Kind] = true
		if chk.Status != string(codingsop.CheckStatusPass) {
			t.Fatalf("独立验收检查 %s 未通过：%+v", chk.Kind, chk)
		}
		if chk.SnapshotDigest != sop.SnapshotDigest || chk.PatchDigest != sop.PatchDigest {
			t.Fatalf("独立验收检查 %s 摘要绑定不一致：chk=%+v sop_snap=%s sop_patch=%s",
				chk.Kind, chk, sop.SnapshotDigest, sop.PatchDigest)
		}
	}
	for _, kind := range codingRequiredChecks {
		if !seenChecks[kind] {
			t.Fatalf("缺少独立验收检查 %q：got=%+v", kind, sop.Checks)
		}
	}

	// 核对持久化的目标启动回执与目标簿任务链接/实体创建回执。
	rec, hasRec, prob := svc.loadGoalStartReceipt(cmdID)
	if prob != nil || !hasRec || !rec.Completed {
		t.Fatalf("目标启动回执未完整落盘：has=%v prob=%+v rec=%+v", hasRec, prob, rec)
	}
	if rec.CommandID != cmdID || rec.TopicID != topicID || rec.GoalID != goalID || rec.TaskID != taskID ||
		rec.SuiteID != uiprotocol.SuiteCodingID || rec.SuiteRevision != uiprotocol.SuiteCodingRevision {
		t.Fatalf("目标启动回执字段不符：%+v", rec)
	}
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	linkRec, err := st.GetReceipt("coding-link:" + cmdID)
	if err != nil || linkRec.Operation != "link_task" || linkRec.TargetID != goalID || linkRec.ResultID != taskID {
		t.Fatalf("目标簿任务链接回执异常：rec=%+v err=%v", linkRec, err)
	}
	if wantTopicReceipt {
		topRec, err := st.GetReceipt(goalStartTopicCmdID(cmdID))
		if err != nil || topRec.TargetID != topicID {
			t.Fatalf("目标簿议题创建回执异常：rec=%+v err=%v", topRec, err)
		}
	}
	if wantGoalReceipt {
		goalRec, err := st.GetReceipt(goalStartGoalCmdID(cmdID))
		if err != nil || goalRec.TargetID != goalID {
			t.Fatalf("目标簿目标创建回执异常：rec=%+v err=%v", goalRec, err)
		}
	}
}

// TestGoalsStartEmptyBoardToCodingDAGDelivery 验证真实本地 HTTP 下的完整主链路：
// 空看板 -> ui.goals.start 创建持久 Topic/Goal 并绑定 teda/coding@1 -> 复用 s.submitTask 进入编码 DAG ->
// 未批准前零执行 -> 人工单次批准 -> 假 L2 在副本改代码 + 三类独立检查通过 -> 交付同步到看板目标且原工程不变。
func TestGoalsStartEmptyBoardToCodingDAGDelivery(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	initialBoard := getBoardOut(t, cli)
	if len(initialBoard.Topics) != 0 || len(initialBoard.Goals) != 0 {
		t.Fatalf("初始看板应为空：%+v", initialBoard)
	}
	if initialBoard.Workspace == nil || initialBoard.Workspace.WorkspaceID != env.cfg.WorkspaceID || initialBoard.Workspace.ReadOnly {
		t.Fatalf("初始看板应绑定显式可写工作空间：%+v", initialBoard.Workspace)
	}

	args := baseCodingStartArgs(svc.InstanceID(), "cmd-gs-e2e-1")
	out := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)

	if out.CommandID != args.CommandID || out.Replayed {
		t.Fatalf("首次启动回执字段异常：%+v", out)
	}
	if out.TopicID == "" || !out.TopicCreated || out.GoalID == "" || !out.GoalCreated {
		t.Fatalf("应返回新建的持久 topic_id 与 goal_id：%+v", out)
	}
	if out.GoalRevision != 2 || out.GoalSpecRevision != 1 {
		t.Fatalf("新建目标并链接任务后修订应为 rev=2 spec=1，实际 rev=%d spec=%d", out.GoalRevision, out.GoalSpecRevision)
	}
	if out.SuiteID != uiprotocol.SuiteCodingID || out.SuiteRevision != uiprotocol.SuiteCodingRevision {
		t.Fatalf("输出套件信息不符：%+v", out)
	}
	if out.TaskID == "" || out.Task == nil || out.Task.TaskID != out.TaskID {
		t.Fatalf("应返回任务编号与任务详情：%+v", out)
	}
	if out.Task.ProfileRef != "p-coding" || out.Task.WorkspaceRef != "ws-main" || out.Task.VerifierRef != "v-coding" || out.Task.Goal != args.Draft.Objective {
		t.Fatalf("任务详情未沿用确认参数：%+v", out.Task)
	}

	// 等待编码 DAG 停在人工权限审批节点，确认绝无自动批准。
	openPerm := waitOpenCodingPermission(t, svc, out.TaskID)
	if execs, _ := env.exec.counts(); execs != 0 {
		t.Fatalf("未经独立审批不得执行假 L2，实际 execs=%d", execs)
	}

	// 核对看板已完整持久化议题、目标草稿、套件绑定与当前任务审批引用。
	midBoard := getBoardOut(t, cli)
	if len(midBoard.Topics) != 1 || midBoard.Topics[0].ID != out.TopicID || midBoard.Topics[0].Title != args.TopicTitle {
		t.Fatalf("看板议题未正确落盘：%+v", midBoard.Topics)
	}
	bg := findBoardGoal(t, midBoard.Goals, out.GoalID)
	if bg.TopicID != out.TopicID ||
		bg.Title != args.Draft.Title ||
		bg.Objective != args.Draft.Objective ||
		!slices.Equal(bg.Constraints, args.Draft.Constraints) ||
		!slices.Equal(bg.Acceptance, args.Draft.Acceptance) {
		t.Fatalf("看板目标草稿与确认内容不一致：%+v", bg)
	}
	if bg.Suite == nil || bg.Suite.SuiteID != uiprotocol.SuiteCodingID || bg.Suite.SuiteRevision != uiprotocol.SuiteCodingRevision || bg.Suite.SelectionReason == "" {
		t.Fatalf("看板目标未正确绑定授权编码套件：%+v", bg.Suite)
	}
	if bg.CurrentTask == nil || bg.CurrentTask.TaskID != out.TaskID || bg.CurrentTask.Status != "pending_approval" || bg.CurrentTask.PendingApproval == nil {
		t.Fatalf("看板当前任务应处于待批准状态：%+v", bg.CurrentTask)
	}
	if *bg.CurrentTask.PendingApproval != openPerm {
		t.Fatalf("看板待批准引用与运行时不符：got=%+v want=%+v", bg.CurrentTask.PendingApproval, openPerm)
	}

	// 经既有 ui.tasks.respond 人工放行一次。
	approveCodingPermission(t, cli, svc, out.TaskID, "cmd-gs-e2e-approve", openPerm)
	waitCodingTaskListStage(t, cli, out.TaskID, string(taskruntime.StageSucceeded))

	// 验证编码图真实 13 个节点、三类独立检查全部通过、目标任务回执完整且未自动合入原工程。
	assertCodingSOPDeliveredWithReceipts(t, svc, cli, args.CommandID, out.TopicID, out.GoalID, out.TaskID, "ws-main", "v-coding", true, true)
	if execs, _ := env.exec.counts(); execs != 1 {
		t.Fatalf("假 L2 执行次数应为 1，实际 %d", execs)
	}
	origMain, err := os.ReadFile(filepath.Join(env.wsDir, "main.go"))
	if err != nil || string(origMain) != codingMainBaseline {
		t.Fatalf("源工程目录不得被直接改写：err=%v content=%q", err, string(origMain))
	}

	finalBoard := getBoardOut(t, cli)
	requireCodingDelivered(t, finalBoard, out.GoalID, out.TaskID, 1)
}

// TestGoalsStartExistingGoalStrictValidationAndRun 验证复用已有目标时的严格核对：
// 修订不符、串议题、草稿正文/题名/约束/验收不符、未绑/错绑套件、暂停/取消/待答、撤权均在副作用前拒绝；
// 完全匹配时复用该目标启动编码图并交付回原目标。
func TestGoalsStartExistingGoalStrictValidationAndRun(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	top1 := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-eg-top1",
		Action:                    uiprotocol.BoardActionCreateTopic,
		Title:                     "议题一",
	}).Topics[0]
	top2 := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-eg-top2",
		Action:                    uiprotocol.BoardActionCreateTopic,
		Title:                     "议题二",
	}).Topics[1]

	createBoardGoal := func(cmdID, topicID, title, obj, suiteID, suiteRev string, constraints, acceptance []string) uiprotocol.BoardGoal {
		t.Helper()
		out := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
			ExpectedBackendInstanceID: svc.InstanceID(),
			CommandID:                 cmdID,
			Action:                    uiprotocol.BoardActionCreateGoal,
			TopicID:                   topicID,
			Title:                     title,
			Objective:                 obj,
			Constraints:               constraints,
			Acceptance:                acceptance,
			SuiteID:                   suiteID,
			SuiteRevision:             suiteRev,
		})
		return findBoardGoal(t, out.Goals, out.Receipt.TargetID)
	}

	gCoding := createBoardGoal("cmd-eg-g1", top1.ID, "既有编码目标", "修复库存小于 5 返回 low",
		uiprotocol.SuiteCodingID, uiprotocol.SuiteCodingRevision,
		[]string{"仅修改 main.go"}, []string{"单元测试通过"})
	gNoSuite := createBoardGoal("cmd-eg-g2", top1.ID, "未选套件目标", "尚未绑定套件", "", "", nil, nil)
	gPresales := createBoardGoal("cmd-eg-g3", top1.ID, "客服套件目标", "推荐春季连衣裙",
		uiprotocol.SuiteCustomerServiceID, uiprotocol.SuiteCustomerServiceRev, nil, nil)
	gOther := createBoardGoal("cmd-eg-g4", top2.ID, "其他目标", "无关需求正文",
		uiprotocol.SuiteCodingID, uiprotocol.SuiteCodingRevision, nil, nil)

	validExisting := func(cmdID string) uiprotocol.GoalsStartArgs {
		return uiprotocol.GoalsStartArgs{
			CommandID:                 cmdID,
			ExpectedBackendInstanceID: svc.InstanceID(),
			Confirmed:                 true,
			TopicID:                   top1.ID,
			GoalID:                    gCoding.ID,
			ExpectedGoalRevision:      gCoding.Revision,
			Draft: uiprotocol.GoalStartDraft{
				Title:       gCoding.Title,
				Objective:   gCoding.Objective,
				Constraints: slices.Clone(gCoding.Constraints),
				Acceptance:  slices.Clone(gCoding.Acceptance),
			},
			SuiteID:         uiprotocol.SuiteCodingID,
			SuiteRevision:   uiprotocol.SuiteCodingRevision,
			ProfileRef:      "p-coding",
			WorkspaceRef:    "ws-main",
			VerifierRef:     "v-coding",
			DeadlineSeconds: 90,
		}
	}

	cases := []struct {
		name     string
		mutate   func(*uiprotocol.GoalsStartArgs)
		wantCode string
	}{
		{
			name:     "修订不符",
			mutate:   func(a *uiprotocol.GoalsStartArgs) { a.ExpectedGoalRevision = gCoding.Revision + 9 },
			wantCode: uiprotocol.CodeRevisionMismatch,
		},
		{
			name:     "串议题",
			mutate:   func(a *uiprotocol.GoalsStartArgs) { a.TopicID = top2.ID },
			wantCode: uiprotocol.CodeInvalidArgument,
		},
		{
			name:     "题名不一致",
			mutate:   func(a *uiprotocol.GoalsStartArgs) { a.Draft.Title = gOther.Title },
			wantCode: uiprotocol.CodeInvalidArgument,
		},
		{
			name:     "正文串目标",
			mutate:   func(a *uiprotocol.GoalsStartArgs) { a.Draft.Objective = gOther.Objective },
			wantCode: uiprotocol.CodeInvalidArgument,
		},
		{
			name:     "约束不一致",
			mutate:   func(a *uiprotocol.GoalsStartArgs) { a.Draft.Constraints = []string{"允许改所有文件"} },
			wantCode: uiprotocol.CodeInvalidArgument,
		},
		{
			name:     "验收不一致",
			mutate:   func(a *uiprotocol.GoalsStartArgs) { a.Draft.Acceptance = []string{"跳过检查"} },
			wantCode: uiprotocol.CodeInvalidArgument,
		},
		{
			name:     "既有目标附带备注",
			mutate:   func(a *uiprotocol.GoalsStartArgs) { a.Draft.Note = "顺手加一条" },
			wantCode: uiprotocol.CodeInvalidArgument,
		},
		{
			name: "既有目标未绑定套件",
			mutate: func(a *uiprotocol.GoalsStartArgs) {
				a.GoalID = gNoSuite.ID
				a.ExpectedGoalRevision = gNoSuite.Revision
				a.Draft = uiprotocol.GoalStartDraft{Title: gNoSuite.Title, Objective: gNoSuite.Objective}
			},
			wantCode: uiprotocol.CodeInvalidState,
		},
		{
			name: "既有目标绑定客服套件却按编程启动",
			mutate: func(a *uiprotocol.GoalsStartArgs) {
				a.GoalID = gPresales.ID
				a.ExpectedGoalRevision = gPresales.Revision
				a.Draft = uiprotocol.GoalStartDraft{Title: gPresales.Title, Objective: gPresales.Objective}
			},
			wantCode: uiprotocol.CodeInvalidState,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validExisting("cmd-eg-reject-" + string(rune('a'+i)))
			tc.mutate(&a)
			if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, a); ue.Code != tc.wantCode {
				t.Fatalf("%s: got code %s want %s", tc.name, ue.Code, tc.wantCode)
			}
		})
	}

	// 暂停、待答、撤权分别拒绝。
	paused := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-eg-pause",
		Action:                    uiprotocol.BoardActionPauseGoal,
		GoalID:                    gCoding.ID,
		ExpectedRevision:          gCoding.Revision,
		Reason:                    "临时暂停",
	})
	gPaused := findBoardGoal(t, paused.Goals, gCoding.ID)
	aPaused := validExisting("cmd-eg-when-paused")
	aPaused.ExpectedGoalRevision = gPaused.Revision
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, aPaused); ue.Code != uiprotocol.CodeInvalidState {
		t.Fatalf("暂停状态应报 InvalidState，实际 %s", ue.Code)
	}

	resumed := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-eg-resume",
		Action:                    uiprotocol.BoardActionResumeGoal,
		GoalID:                    gCoding.ID,
		ExpectedRevision:          gPaused.Revision,
	})
	gResumed := findBoardGoal(t, resumed.Goals, gCoding.ID)

	asked := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-eg-ask",
		Action:                    uiprotocol.BoardActionAskQuestion,
		GoalID:                    gCoding.ID,
		ExpectedRevision:          gResumed.Revision,
		QuestionKind:              "text",
		Prompt:                    "确认是否继续",
	})
	gAsked := findBoardGoal(t, asked.Goals, gCoding.ID)
	aAsked := validExisting("cmd-eg-when-pending-q")
	aAsked.ExpectedGoalRevision = gAsked.Revision
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, aAsked); ue.Code != uiprotocol.CodeInvalidState {
		t.Fatalf("存在待答问题应报 InvalidState，实际 %s", ue.Code)
	}

	canceledQ := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-eg-cancel-q",
		Action:                    uiprotocol.BoardActionCancelQuestion,
		GoalID:                    gCoding.ID,
		ExpectedRevision:          gAsked.Revision,
		QuestionID:                gAsked.PendingQuestion.ID,
		Reason:                    "已明确",
	})
	gReady := findBoardGoal(t, canceledQ.Goals, gCoding.ID)

	// 编码套件撤权后拒绝。
	setCodingAccess(t, svc, false)
	aRevoked := validExisting("cmd-eg-revoked")
	aRevoked.ExpectedGoalRevision = gReady.Revision
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, aRevoked); ue.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("编码套件撤权后应报 AccessDenied，实际 %s", ue.Code)
	}
	setCodingAccess(t, svc, true)

	if listTasksCount(t, cli) != 0 {
		t.Fatalf("前述拒绝场景不得创建任何任务")
	}

	// 校验通过并成功复用既有目标启动。
	okArgs := validExisting("cmd-eg-ok")
	okArgs.TopicID = "" // 允许省略 topic_id，由目标自身归属确定
	okArgs.ExpectedGoalRevision = gReady.Revision
	started := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, okArgs)
	if started.TopicCreated || started.GoalCreated || started.TopicID != top1.ID || started.GoalID != gCoding.ID {
		t.Fatalf("应复用既有目标与议题：%+v", started)
	}
	if started.GoalRevision != gReady.Revision+1 {
		t.Fatalf("链接任务后修订应递增 1：got=%d want=%d", started.GoalRevision, gReady.Revision+1)
	}

	open := waitOpenCodingPermission(t, svc, started.TaskID)
	approveCodingPermission(t, cli, svc, started.TaskID, "cmd-eg-approve", open)
	waitCodingTaskListStage(t, cli, started.TaskID, string(taskruntime.StageSucceeded))
	assertCodingSOPDeliveredWithReceipts(t, svc, cli, "cmd-eg-ok", top1.ID, gCoding.ID, started.TaskID, "ws-main", "v-coding", false, false)
	requireCodingDelivered(t, getBoardOut(t, cli), gCoding.ID, started.TaskID, 1)
}

// TestGoalsStartPreflightRejectionsWithoutSideEffects 集中覆盖所有副作用前拒绝条件：
// 缺执行器/临时后台、未确认、过期实例、错套件/错修订、客服草稿未开放、缺引用不自动选第一个、未登记与不可用档位、
// 归属冲突、不完整草稿、严格解码拒绝宿主路径/命令/自动批准、已有活跃任务时 Busy 不建孤儿。
func TestGoalsStartPreflightRejectionsWithoutSideEffects(t *testing.T) {
	t.Run("临时后台缺任务运行时在副作用前拒绝并如实声明能力", func(t *testing.T) {
		ws := t.TempDir()
		svc, err := New(Config{Workspace: ws, StateDir: t.TempDir(), Token: "token-0123456789"})
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Close()
		ts := httptest.NewServer(svc.Handler(HandlerOptions{}))
		defer ts.Close()
		cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: "token-0123456789", InstanceID: svc.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}

		caps := callOK[uiprotocol.CapabilitiesOut](t, cli, uiprotocol.FuncCapabilitiesGet, nil)
		if !slices.Contains(caps.Functions, uiprotocol.FuncGoalsStart) {
			t.Fatalf("capabilities.functions 应登记 %s", uiprotocol.FuncGoalsStart)
		}
		foundUnavail := slices.ContainsFunc(caps.Unavailable, func(u uiprotocol.UnavailableCapability) bool {
			return u.FuncName == uiprotocol.FuncGoalsStart
		})
		if !foundUnavail {
			t.Fatalf("无 L2 运行时时 capabilities.unavailable 应如实声明 %s 不可用：%+v", uiprotocol.FuncGoalsStart, caps.Unavailable)
		}

		args := baseCodingStartArgs(svc.InstanceID(), "cmd-no-runtime")
		if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeCapabilityUnavailable {
			t.Fatalf("缺少任务运行时应报 CapabilityUnavailable，实际 %s", ue.Code)
		}
		board := getBoardOut(t, cli)
		if len(board.Topics) != 0 || len(board.Goals) != 0 {
			t.Fatalf("缺少任务运行时拒绝后不得建孤儿议题或目标：%+v", board)
		}
	})

	t.Run("参数确认实例套件档位与严格解码全量拒绝零副作用", func(t *testing.T) {
		env := newRichCodingGoalsEnv(t, writeFixedMain)
		b := env.start(t, env.rtDir)
		svc, cli := b.svc, b.cli

		rejectCases := []struct {
			name     string
			mutate   func(*uiprotocol.GoalsStartArgs)
			wantCode string
		}{
			{"未确认", func(a *uiprotocol.GoalsStartArgs) { a.Confirmed = false }, uiprotocol.CodeConsentRequired},
			{"空实例", func(a *uiprotocol.GoalsStartArgs) { a.ExpectedBackendInstanceID = "" }, uiprotocol.CodeBackendChanged},
			{"过期实例", func(a *uiprotocol.GoalsStartArgs) { a.ExpectedBackendInstanceID = "b-stale-old" }, uiprotocol.CodeBackendChanged},
			{"空命令键", func(a *uiprotocol.GoalsStartArgs) { a.CommandID = "" }, uiprotocol.CodeInvalidArgument},
			{"非法命令键", func(a *uiprotocol.GoalsStartArgs) { a.CommandID = "../bad cmd" }, uiprotocol.CodeInvalidArgument},
			{"缺套件", func(a *uiprotocol.GoalsStartArgs) { a.SuiteID = "" }, uiprotocol.CodeInvalidArgument},
			{"缺套件修订不自动补默认", func(a *uiprotocol.GoalsStartArgs) { a.SuiteRevision = "" }, uiprotocol.CodeInvalidArgument},
			{"错误套件修订", func(a *uiprotocol.GoalsStartArgs) { a.SuiteRevision = "99" }, uiprotocol.CodeInvalidArgument},
			{"未知套件", func(a *uiprotocol.GoalsStartArgs) { a.SuiteID = "teda/unknown" }, uiprotocol.CodeInvalidArgument},
			{"客服套件携编程引用拒绝", func(a *uiprotocol.GoalsStartArgs) {
				a.SuiteID = uiprotocol.SuiteCustomerServiceID
				a.SuiteRevision = uiprotocol.SuiteCustomerServiceRev
			}, uiprotocol.CodeInvalidArgument},
			{"客服套件越权店铺在副作用前拒绝", func(a *uiprotocol.GoalsStartArgs) {
				a.SuiteID = uiprotocol.SuiteCustomerServiceID
				a.SuiteRevision = uiprotocol.SuiteCustomerServiceRev
				a.ProfileRef, a.WorkspaceRef, a.VerifierRef, a.ReadRefs, a.DeadlineSeconds = "", "", "", nil, 0
				a.Draft.Objective = "为 C店通勤纯色裙起草推荐"
			}, uiprotocol.CodeAccessDenied},
			{"缺profile_ref不自动选第一个", func(a *uiprotocol.GoalsStartArgs) { a.ProfileRef = "" }, uiprotocol.CodeInvalidArgument},
			{"未登记profile_ref", func(a *uiprotocol.GoalsStartArgs) { a.ProfileRef = "p-ghost" }, uiprotocol.CodeInvalidArgument},
			{"不可用档位", func(a *uiprotocol.GoalsStartArgs) { a.ProfileRef = "p-unavailable" }, uiprotocol.CodeCapabilityUnavailable},
			{"缺workspace_ref不自动选第一个", func(a *uiprotocol.GoalsStartArgs) { a.WorkspaceRef = "" }, uiprotocol.CodeInvalidArgument},
			{"塞宿主路径当workspace_ref", func(a *uiprotocol.GoalsStartArgs) { a.WorkspaceRef = env.wsDir }, uiprotocol.CodeInvalidArgument},
			{"缺verifier_ref不自动选第一个", func(a *uiprotocol.GoalsStartArgs) { a.VerifierRef = "" }, uiprotocol.CodeInvalidArgument},
			{"未登记verifier_ref", func(a *uiprotocol.GoalsStartArgs) { a.VerifierRef = "v-ghost" }, uiprotocol.CodeInvalidArgument},
			{"未登记read_refs", func(a *uiprotocol.GoalsStartArgs) { a.ReadRefs = []string{"/etc/passwd"} }, uiprotocol.CodeInvalidArgument},
			{"跨工程read_refs", func(a *uiprotocol.GoalsStartArgs) {
				a.WorkspaceRef = "ws-alt"
				a.VerifierRef = "v-coding-2"
				a.ReadRefs = []string{"docs"}
			}, uiprotocol.CodeInvalidArgument},
			{"重复read_refs", func(a *uiprotocol.GoalsStartArgs) { a.ReadRefs = []string{"docs", "docs"} }, uiprotocol.CodeInvalidArgument},
			{"负数deadline", func(a *uiprotocol.GoalsStartArgs) { a.DeadlineSeconds = -1 }, uiprotocol.CodeInvalidArgument},
			{"溢出deadline", func(a *uiprotocol.GoalsStartArgs) { a.DeadlineSeconds = math.MaxInt }, uiprotocol.CodeInvalidArgument},
			{"超上限deadline", func(a *uiprotocol.GoalsStartArgs) { a.DeadlineSeconds = 9999 }, uiprotocol.CodeInvalidArgument},
			{"归属全空不自动选议题", func(a *uiprotocol.GoalsStartArgs) { a.TopicTitle, a.TopicSummary = "", "" }, uiprotocol.CodeInvalidArgument},
			{"同时指定topic_id和topic_title", func(a *uiprotocol.GoalsStartArgs) { a.TopicID = "top_1" }, uiprotocol.CodeInvalidArgument},
			{"同时指定goal_id和topic_title", func(a *uiprotocol.GoalsStartArgs) { a.GoalID, a.ExpectedGoalRevision = "goal_1", 1 }, uiprotocol.CodeInvalidArgument},
			{"只给goal_id缺修订", func(a *uiprotocol.GoalsStartArgs) {
				a.TopicTitle, a.TopicSummary = "", ""
				a.GoalID = "goal_1"
			}, uiprotocol.CodeInvalidArgument},
			{"只给修订缺goal_id", func(a *uiprotocol.GoalsStartArgs) {
				a.TopicTitle, a.TopicSummary = "", ""
				a.ExpectedGoalRevision = 1
			}, uiprotocol.CodeInvalidArgument},
			{"只有topic_summary缺标题", func(a *uiprotocol.GoalsStartArgs) { a.TopicTitle = "" }, uiprotocol.CodeInvalidArgument},
			{"不存在的topic_id", func(a *uiprotocol.GoalsStartArgs) {
				a.TopicTitle, a.TopicSummary = "", ""
				a.TopicID = "top_missing"
			}, uiprotocol.CodeNotFound},
			{"不存在的goal_id", func(a *uiprotocol.GoalsStartArgs) {
				a.TopicTitle, a.TopicSummary = "", ""
				a.GoalID, a.ExpectedGoalRevision = "goal_missing", 1
			}, uiprotocol.CodeNotFound},
			{"缺草稿题名", func(a *uiprotocol.GoalsStartArgs) { a.Draft.Title = "   " }, uiprotocol.CodeInvalidArgument},
			{"新建目标缺正文", func(a *uiprotocol.GoalsStartArgs) { a.Draft.Objective = "   " }, uiprotocol.CodeInvalidArgument},
			{"正文超长", func(a *uiprotocol.GoalsStartArgs) {
				a.Draft.Objective = strings.Repeat("a", uiprotocol.TaskGoalMaxBytes+1)
			}, uiprotocol.CodeBudgetExceeded},
		}

		for i, tc := range rejectCases {
			a := baseCodingStartArgs(svc.InstanceID(), "cmd-rej-"+string(rune('a'+(i%26)))+string(rune('0'+(i/26))))
			tc.mutate(&a)
			if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, a); ue.Code != tc.wantCode {
				t.Fatalf("%s: got code %s want %s (msg=%s)", tc.name, ue.Code, tc.wantCode, ue.Message)
			}
		}

		// 经真实 HTTP 发送非法未知字段（任意宿主路径、命令、镜像、自动批准），必须被严格解码拒绝。
		rawInjections := map[string]string{
			"workspace_path": `{"api_version":"1","request_id":"r-inj-1","command_id":"c-inj-1","expected_backend_instance_id":"` + svc.InstanceID() + `","confirmed":true,"topic_title":"T","draft":{"title":"t","objective":"o"},"suite_id":"teda/coding","suite_revision":"1","profile_ref":"p-coding","workspace_ref":"ws-main","verifier_ref":"v-coding","workspace_path":"` + env.wsDir + `"}`,
			"argv":           `{"api_version":"1","request_id":"r-inj-2","command_id":"c-inj-2","expected_backend_instance_id":"` + svc.InstanceID() + `","confirmed":true,"topic_title":"T","draft":{"title":"t","objective":"o"},"suite_id":"teda/coding","suite_revision":"1","profile_ref":"p-coding","workspace_ref":"ws-main","verifier_ref":"v-coding","argv":["/bin/sh"]}`,
			"auto_approve":   `{"api_version":"1","request_id":"r-inj-3","command_id":"c-inj-3","expected_backend_instance_id":"` + svc.InstanceID() + `","confirmed":true,"topic_title":"T","draft":{"title":"t","objective":"o"},"suite_id":"teda/coding","suite_revision":"1","profile_ref":"p-coding","workspace_ref":"ws-main","verifier_ref":"v-coding","auto_approve":true}`,
		}
		for name, rawArgs := range rawInjections {
			status, rawResp := postRawRevision(t, b.ts.URL, uiprotocol.FuncGoalsStart, rawArgs, "token-0123456789", uiprotocol.UIRevisionCurrent)
			if status != http.StatusBadRequest || rawProblemCode(t, rawResp) != uiprotocol.CodeInvalidArgument {
				t.Fatalf("注入字段 %s 应被严格解码拒绝：status=%d body=%s", name, status, rawResp)
			}
		}

		assertNoBoardOrTaskSideEffects(t, svc, cli, env.exec)
	})

	t.Run("已有活跃任务时返回Busy且不创建孤儿目标", func(t *testing.T) {
		env := newRichCodingGoalsEnv(t, writeFixedMain)
		b := env.start(t, env.rtDir)
		svc, cli := b.svc, b.cli

		first := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, baseCodingStartArgs(svc.InstanceID(), "cmd-busy-1"))
		waitOpenCodingPermission(t, svc, first.TaskID)

		secondArgs := baseCodingStartArgs(svc.InstanceID(), "cmd-busy-2")
		secondArgs.TopicTitle = "不应建成的孤儿议题"
		secondArgs.Draft.Title = "不应建成的孤儿目标"
		if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, secondArgs); ue.Code != uiprotocol.CodeBusy {
			t.Fatalf("已有活跃任务时应报 Busy，实际 %s", ue.Code)
		}

		board := getBoardOut(t, cli)
		if len(board.Topics) != 1 || len(board.Goals) != 1 {
			t.Fatalf("Busy 拒绝时不得提前创建孤儿议题或目标：topics=%d goals=%d", len(board.Topics), len(board.Goals))
		}
	})
}

// TestGoalsStartReplayAndTamperConflict 验证同 command_id 原样重放不重复派发，
// 复用同键修改草稿内容、归属或任何执行引用一律报 Conflict 且零副作用，
// 且目标后续在看板更新标题后原样重放仍安全返回原任务。
func TestGoalsStartReplayAndTamperConflict(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	args := baseCodingStartArgs(svc.InstanceID(), "cmd-replay-1")
	first := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
	waitOpenCodingPermission(t, svc, first.TaskID)

	// 原样重放两次：均返回同一目标与任务，replayed=true，不重复派发。
	for i := 0; i < 2; i++ {
		again := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
		if !again.Replayed || again.TopicID != first.TopicID || again.GoalID != first.GoalID || again.TaskID != first.TaskID {
			t.Fatalf("第 %d 次原样重放结果不符：got=%+v want=%+v", i+1, again, first)
		}
	}

	// 复用同一 command_id 修改任何业务字段或执行引用，必须全部返回 Conflict。
	tamperCases := []struct {
		name   string
		mutate func(*uiprotocol.GoalsStartArgs)
	}{
		{"改议题标题", func(a *uiprotocol.GoalsStartArgs) { a.TopicTitle = "篡改议题" }},
		{"改草稿题名", func(a *uiprotocol.GoalsStartArgs) { a.Draft.Title = "篡改题名" }},
		{"改草稿正文", func(a *uiprotocol.GoalsStartArgs) { a.Draft.Objective = "篡改正文" }},
		{"改草稿约束", func(a *uiprotocol.GoalsStartArgs) { a.Draft.Constraints = []string{"篡改约束"} }},
		{"改草稿验收", func(a *uiprotocol.GoalsStartArgs) { a.Draft.Acceptance = []string{"篡改验收"} }},
		{"改串目标模式", func(a *uiprotocol.GoalsStartArgs) {
			a.TopicTitle, a.TopicSummary = "", ""
			a.GoalID, a.ExpectedGoalRevision = first.GoalID, 1
		}},
		{"改profile_ref", func(a *uiprotocol.GoalsStartArgs) { a.ProfileRef = "p-coding-2" }},
		{"改workspace_ref", func(a *uiprotocol.GoalsStartArgs) {
			a.WorkspaceRef = "ws-alt"
			a.VerifierRef = "v-coding-2"
			a.ReadRefs = nil
		}},
		{"改verifier_ref", func(a *uiprotocol.GoalsStartArgs) { a.VerifierRef = "v-coding-main-2" }},
		{"改read_refs", func(a *uiprotocol.GoalsStartArgs) { a.ReadRefs = nil }},
		{"改deadline_seconds", func(a *uiprotocol.GoalsStartArgs) { a.DeadlineSeconds = 180 }},
	}
	for _, tc := range tamperCases {
		t.Run(tc.name, func(t *testing.T) {
			mod := args
			mod.Draft = args.Draft
			mod.Draft.Constraints = slices.Clone(args.Draft.Constraints)
			mod.Draft.Acceptance = slices.Clone(args.Draft.Acceptance)
			mod.ReadRefs = slices.Clone(args.ReadRefs)
			tc.mutate(&mod)
			if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, mod); ue.Code != uiprotocol.CodeConflict {
				t.Fatalf("复用同 command_id %s 应报 Conflict，实际 %s", tc.name, ue.Code)
			}
		})
	}

	// 即使看板后续修订了目标题名，原样重放已完成的 command_id 仍应安全返回原回执。
	callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-rename-later",
		Action:                    uiprotocol.BoardActionUpdateGoal,
		GoalID:                    first.GoalID,
		ExpectedRevision:          first.GoalRevision,
		Title:                     "事后改名的新标题",
	})
	replayedAfterRename := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
	if !replayedAfterRename.Replayed || replayedAfterRename.GoalID != first.GoalID || replayedAfterRename.TaskID != first.TaskID {
		t.Fatalf("目标事后更新后重放已完成命令失败：%+v", replayedAfterRename)
	}

	board := getBoardOut(t, cli)
	if len(board.Topics) != 1 || len(board.Goals) != 1 || listTasksCount(t, cli) != 1 {
		t.Fatalf("重放与篡改拒绝后只应保留 1 议题 1 目标 1 任务：topics=%d goals=%d tasks=%d",
			len(board.Topics), len(board.Goals), listTasksCount(t, cli))
	}
	if execs, _ := env.exec.counts(); execs != 0 {
		t.Fatalf("未经批准执行次数应仍为 0，实际 %d", execs)
	}
}

// TestGoalsStartInterruptionRecoveryAndRestartNoOrphan 验证跨请求中断与后台重启后的恢复：
// 1) 创建议题后中断 -> 改草稿报 Conflict，原样重试复用已建议题，零孤儿；
// 2) 创建目标后中断 -> 改执行引用报 Conflict，原样重试复用已建目标，零孤儿；
// 3) 提交并链接任务后写回执前中断 -> 原样重试返回原任务且 Replayed=true，不重复派发；
// 4) 后台重启后旧实例拒绝、新实例原样重放精确定位已建目标与任务，零孤儿零重复派发。
func TestGoalsStartInterruptionRecoveryAndRestartNoOrphan(t *testing.T) {
	t.Run("建议题后中断恢复且防篡改", func(t *testing.T) {
		env := newRichCodingGoalsEnv(t, writeFixedMain)
		b := env.start(t, env.rtDir)
		svc, cli := b.svc, b.cli
		defer setTestGoalStartHook(nil)

		setTestGoalStartHook(&goalStartTestHook{
			beforeGoalCreate: func(_, _ string) error { return context.Canceled },
		})
		args := baseCodingStartArgs(svc.InstanceID(), "cmd-int-topic")
		if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeCanceled {
			t.Fatalf("注入中断应返回 Canceled，实际 %s", ue.Code)
		}
		mid := getBoardOut(t, cli)
		if len(mid.Topics) != 1 || len(mid.Goals) != 0 {
			t.Fatalf("中断点应在建完 1 个议题、未建目标时：topics=%d goals=%d", len(mid.Topics), len(mid.Goals))
		}
		createdTopicID := mid.Topics[0].ID

		// 移除中断钩子；先尝试同键篡改草稿，必须拒绝且不建目标。
		setTestGoalStartHook(nil)
		tampered := args
		tampered.Draft.Objective = "中断后试图偷换正文"
		if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, tampered); ue.Code != uiprotocol.CodeConflict {
			t.Fatalf("中断后同键改草稿应报 Conflict，实际 %s", ue.Code)
		}

		// 原样重试必须定位已有议题，绝不再建第二个孤儿议题。
		resumed := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
		if resumed.Replayed || resumed.TopicID != createdTopicID || !resumed.TopicCreated || !resumed.GoalCreated {
			t.Fatalf("中断恢复应复用已建议题并完成首次提交：%+v", resumed)
		}
		after := getBoardOut(t, cli)
		if len(after.Topics) != 1 || len(after.Goals) != 1 || listTasksCount(t, cli) != 1 {
			t.Fatalf("恢复后不得产生孤儿议题或重复任务：topics=%d goals=%d tasks=%d",
				len(after.Topics), len(after.Goals), listTasksCount(t, cli))
		}
	})

	t.Run("建目标后中断恢复且防换执行引用", func(t *testing.T) {
		env := newRichCodingGoalsEnv(t, writeFixedMain)
		b := env.start(t, env.rtDir)
		svc, cli := b.svc, b.cli
		defer setTestGoalStartHook(nil)

		setTestGoalStartHook(&goalStartTestHook{
			beforeTaskSubmit: func(_, _, _ string) error { return context.Canceled },
		})
		args := baseCodingStartArgs(svc.InstanceID(), "cmd-int-goal")
		if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeCanceled {
			t.Fatalf("注入中断应返回 Canceled，实际 %s", ue.Code)
		}
		mid := getBoardOut(t, cli)
		if len(mid.Topics) != 1 || len(mid.Goals) != 1 || listTasksCount(t, cli) != 0 {
			t.Fatalf("中断点应停在已建 1 目标、未派发任务：topics=%d goals=%d tasks=%d",
				len(mid.Topics), len(mid.Goals), listTasksCount(t, cli))
		}
		createdTopicID, createdGoalID := mid.Topics[0].ID, mid.Goals[0].ID

		setTestGoalStartHook(nil)
		tampered := args
		tampered.ProfileRef = "p-coding-2"
		if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, tampered); ue.Code != uiprotocol.CodeConflict {
			t.Fatalf("中断后同键换执行档位应报 Conflict，实际 %s", ue.Code)
		}

		resumed := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
		if resumed.Replayed || resumed.TopicID != createdTopicID || resumed.GoalID != createdGoalID {
			t.Fatalf("中断恢复应精确定位已建目标：got=%+v want topic=%s goal=%s", resumed, createdTopicID, createdGoalID)
		}
		after := getBoardOut(t, cli)
		if len(after.Topics) != 1 || len(after.Goals) != 1 || listTasksCount(t, cli) != 1 {
			t.Fatalf("恢复后不得产生孤儿目标或重复任务：topics=%d goals=%d tasks=%d",
				len(after.Topics), len(after.Goals), listTasksCount(t, cli))
		}
	})

	t.Run("提交链接任务后落盘回执前中断不重复派发", func(t *testing.T) {
		env := newRichCodingGoalsEnv(t, writeFixedMain)
		b := env.start(t, env.rtDir)
		svc, cli := b.svc, b.cli
		defer setTestGoalStartHook(nil)

		var capturedTaskID string
		setTestGoalStartHook(&goalStartTestHook{
			beforeReceiptComplete: func(_, _, _, taskID string) error {
				capturedTaskID = taskID
				return context.Canceled
			},
		})
		args := baseCodingStartArgs(svc.InstanceID(), "cmd-int-after-submit")
		if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeCanceled {
			t.Fatalf("注入中断应返回 Canceled，实际 %s", ue.Code)
		}
		if capturedTaskID == "" {
			t.Fatal("中断前应已完成任务提交")
		}

		setTestGoalStartHook(nil)
		recovered := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
		if !recovered.Replayed || recovered.TaskID != capturedTaskID {
			t.Fatalf("提交后中断的重试应识别已有链接回执且不重复派发：got=%+v want task=%s", recovered, capturedTaskID)
		}
		if listTasksCount(t, cli) != 1 {
			t.Fatalf("任务总数必须保持为 1，实际 %d", listTasksCount(t, cli))
		}
	})

	t.Run("后台重启后旧实例拒绝且新实例重放定位原目标与原任务", func(t *testing.T) {
		env := newRichCodingGoalsEnv(t, writeFixedMain)
		b1 := env.start(t, env.rtDir)
		oldInstanceID := b1.svc.InstanceID()

		args := baseCodingStartArgs(oldInstanceID, "cmd-restart-replay")
		first := callOK[uiprotocol.GoalsStartOut](t, b1.cli, uiprotocol.FuncGoalsStart, args)
		open := waitOpenCodingPermission(t, b1.svc, first.TaskID)
		approveCodingPermission(t, b1.cli, b1.svc, first.TaskID, "cmd-restart-approve", open)
		waitCodingTaskListStage(t, b1.cli, first.TaskID, string(taskruntime.StageSucceeded))
		b1.stop()

		// 在同一状态目录上启动新后台实例。
		b2 := env.start(t, env.rtDir)
		if b2.svc.InstanceID() == oldInstanceID {
			t.Fatal("重启后的后台实例编号应变化")
		}

		// 仍携带旧实例编号的重放必须被拒绝。
		if ue := callErr(t, b2.cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeBackendChanged {
			t.Fatalf("重启后携带旧实例编号应报 BackendChanged，实际 %s", ue.Code)
		}

		// 刷新为新实例编号并原样重放，应定位到原目标与原已交付任务，且零新增副作用。
		replayedArgs := args
		replayedArgs.ExpectedBackendInstanceID = b2.svc.InstanceID()
		replayed := callOK[uiprotocol.GoalsStartOut](t, b2.cli, uiprotocol.FuncGoalsStart, replayedArgs)
		if !replayed.Replayed || replayed.TopicID != first.TopicID || replayed.GoalID != first.GoalID || replayed.TaskID != first.TaskID {
			t.Fatalf("重启后重放未定位到原目标与原任务：got=%+v first=%+v", replayed, first)
		}
		if replayed.Task == nil || replayed.Task.Stage != string(taskruntime.StageSucceeded) {
			t.Fatalf("重启后重放应返回原任务的最新状态：%+v", replayed.Task)
		}
		assertCodingSOPDeliveredWithReceipts(t, b2.svc, b2.cli, args.CommandID, first.TopicID, first.GoalID, first.TaskID, "ws-main", "v-coding", true, true)
		board := getBoardOut(t, b2.cli)
		if len(board.Topics) != 1 || len(board.Goals) != 1 || listTasksCount(t, b2.cli) != 1 {
			t.Fatalf("重启后重放不得产生孤儿目标或新任务：topics=%d goals=%d tasks=%d",
				len(board.Topics), len(board.Goals), listTasksCount(t, b2.cli))
		}
		if execs, _ := env.exec.counts(); execs != 1 {
			t.Fatalf("重启后重放不得再次调用执行器，实际 %d", execs)
		}
	})
}

// goalsTestGatedPreparer 在 Prepare 调用处阻塞，直到测试放行；放行后可再次 block，
// 用来分别固定“首次运行摘要未生成”和“重试清空摘要”两个确定性窗口。
type goalsTestGatedPreparer struct {
	runmodel.Preparer
	mu      sync.Mutex
	gate    chan struct{}
	entered chan struct{}
}

func newGoalsTestGatedPreparer(inner runmodel.Preparer) *goalsTestGatedPreparer {
	return &goalsTestGatedPreparer{
		Preparer: inner,
		gate:     make(chan struct{}),
		entered:  make(chan struct{}, 8),
	}
}

func (p *goalsTestGatedPreparer) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	p.mu.Lock()
	gate := p.gate
	p.mu.Unlock()
	if gate != nil {
		select {
		case p.entered <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return runmodel.Preparation{}, ctx.Err()
		}
	}
	return p.Preparer.Prepare(ctx, spec)
}

func (p *goalsTestGatedPreparer) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-p.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("等待运行时进入 Prepare 超时")
	}
}

func (p *goalsTestGatedPreparer) block() {
	p.mu.Lock()
	if p.gate == nil {
		p.gate = make(chan struct{})
	}
	p.mu.Unlock()
}

func (p *goalsTestGatedPreparer) release() {
	p.mu.Lock()
	if p.gate != nil {
		close(p.gate)
		p.gate = nil
	}
	p.mu.Unlock()
}

// startGoalsTestBackend 用受控 Preparer 启动后台，其余配置与 codingTaskEnv.start 保持一致。
func startGoalsTestBackend(t *testing.T, env *codingTaskEnv, preparer runmodel.Preparer) *codingTaskBackend {
	t.Helper()
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:      env.rtDir,
		Executor: env.exec,
		Preparer: preparer,
		Verifier: env.verify,
		CodingSOP: &taskruntime.CodingSOPConfig{
			PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
				b, _ := json.Marshal(codingsop.PlanResponse{
					PromptVersion: codingsop.PlanPromptID,
					Summary:       "修复 main.go 库存边界校验",
					TargetFiles:   []string{"main.go"},
					Steps: []codingsop.PlanStep{{
						ID:           "s1",
						Summary:      "在 main.go 中补充 n < 5 返回 low",
						TargetFiles:  []string{"main.go"},
						Verification: "go test ./...",
					}},
				})
				return string(b), nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	tasks := *env.cfg.Tasks
	tasks.Runtime = rt
	cfg := env.cfg
	cfg.Tasks = &tasks
	svc, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: "token-0123456789", InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	b := &codingTaskBackend{svc: svc, cli: cli, rt: rt, ts: ts}
	t.Cleanup(b.stop)
	return b
}

// TestGoalsStartCodingTaskGoalOwnership 验证回执恢复的归属判定以稳定的任务规格为准：
// 摘要尚未生成或被重试清空时仍认可同一目标，摘要与规格矛盾、其他目标或非编码任务必须拒绝。
func TestGoalsStartCodingTaskGoalOwnership(t *testing.T) {
	const goal = "goal-1"
	cases := []struct {
		name   string
		view   taskruntime.TaskView
		goalID string
		want   bool
	}{
		{name: "摘要尚未生成", view: taskruntime.TaskView{IsCodingSOP: true, CodingGoalID: goal}, goalID: goal, want: true},
		{name: "重试清空摘要", view: taskruntime.TaskView{IsCodingSOP: true, CodingGoalID: goal}, goalID: goal, want: true},
		{
			name:   "摘要与规格一致",
			view:   taskruntime.TaskView{IsCodingSOP: true, CodingGoalID: goal, CodingSOP: &taskruntime.CodingSOPSummary{GoalID: goal}},
			goalID: goal, want: true,
		},
		{
			name:   "摘要与规格矛盾",
			view:   taskruntime.TaskView{IsCodingSOP: true, CodingGoalID: goal, CodingSOP: &taskruntime.CodingSOPSummary{GoalID: "goal-2"}},
			goalID: goal, want: false,
		},
		{name: "任务属于其他目标", view: taskruntime.TaskView{IsCodingSOP: true, CodingGoalID: "goal-2"}, goalID: goal, want: false},
		{name: "非编码任务", view: taskruntime.TaskView{GoalID: goal}, goalID: goal, want: false},
		{name: "空目标", view: taskruntime.TaskView{IsCodingSOP: true, CodingGoalID: goal}, goalID: "", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := codingReceiptTaskMatchesGoal(tc.view, tc.goalID); got != tc.want {
				t.Fatalf("codingReceiptTaskMatchesGoal=%v，期望 %v", got, tc.want)
			}
		})
	}
}

// TestGoalsStartReplayBeforeCodingSOPSummaryPersisted 验证提交链接任务后、CodingSOP 摘要
// 尚未生成时，原样重放必须定位同一任务且不产生孤儿、不重复派发。
func TestGoalsStartReplayBeforeCodingSOPSummaryPersisted(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	prep := newGoalsTestGatedPreparer(env.verify)
	b := startGoalsTestBackend(t, env, prep)
	defer prep.release()
	svc, cli := b.svc, b.cli
	defer setTestGoalStartHook(nil)

	var capturedTaskID string
	setTestGoalStartHook(&goalStartTestHook{
		beforeReceiptComplete: func(_, _, _, taskID string) error {
			capturedTaskID = taskID
			return context.Canceled
		},
	})
	args := baseCodingStartArgs(svc.InstanceID(), "cmd-summary-window")
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeCanceled {
		t.Fatalf("注入中断应返回 Canceled，实际 %s", ue.Code)
	}
	if capturedTaskID == "" {
		t.Fatal("中断前应已完成任务提交")
	}
	setTestGoalStartHook(nil)

	prep.waitEntered(t)
	view, err := svc.tasks.cfg.Runtime.Get(context.Background(), capturedTaskID)
	if err != nil {
		t.Fatalf("读取任务视图失败：%v", err)
	}
	if view.CodingSOP != nil {
		t.Fatalf("前置条件不成立：摘要应尚未生成，实际 %+v", view.CodingSOP)
	}
	if !view.IsCodingSOP || strings.TrimSpace(view.CodingGoalID) == "" {
		t.Fatalf("任务规格应已稳定标记编码归属：is_coding_sop=%v coding_goal_id=%q", view.IsCodingSOP, view.CodingGoalID)
	}

	recovered := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
	if !recovered.Replayed || recovered.TaskID != capturedTaskID {
		t.Fatalf("摘要未生成时重放应定位原任务：got=%+v want task=%s", recovered, capturedTaskID)
	}
	if recovered.GoalID != strings.TrimSpace(view.CodingGoalID) {
		t.Fatalf("重放应返回原目标：goal=%q want=%q", recovered.GoalID, view.CodingGoalID)
	}
	if execs, _ := env.exec.counts(); execs != 0 {
		t.Fatalf("重放不得触发新派发，实际执行 %d 次", execs)
	}
	board := getBoardOut(t, cli)
	if len(board.Topics) != 1 || len(board.Goals) != 1 || listTasksCount(t, cli) != 1 {
		t.Fatalf("重放不得产生孤儿或重复任务：topics=%d goals=%d tasks=%d",
			len(board.Topics), len(board.Goals), listTasksCount(t, cli))
	}
	rec, ok, prob := svc.loadGoalStartReceipt(args.CommandID)
	if prob != nil || !ok || !rec.Completed || rec.TaskID != capturedTaskID {
		t.Fatalf("重放后启动回执应标记完成并指向原任务：rec=%+v ok=%v prob=%+v", rec, ok, prob)
	}
}

// TestGoalsStartReplayRejectsTaskFromOtherGoal 验证回执记录的目标与任务实际归属不一致时明确拒绝。
func TestGoalsStartReplayRejectsTaskFromOtherGoal(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	defer setTestGoalStartHook(nil)

	var capturedTaskID string
	setTestGoalStartHook(&goalStartTestHook{
		beforeReceiptComplete: func(_, _, _, taskID string) error {
			capturedTaskID = taskID
			return context.Canceled
		},
	})
	args := baseCodingStartArgs(svc.InstanceID(), "cmd-owner-check")
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeCanceled {
		t.Fatalf("注入中断应返回 Canceled，实际 %s", ue.Code)
	}
	setTestGoalStartHook(nil)
	if capturedTaskID == "" {
		t.Fatal("中断前应已完成任务提交")
	}

	_, otherGoal := createCodingBoardGoal(t, svc, "回执归属校验目标", "仅用于构造不匹配的回执目标")
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	rec := goalStartReceipt{
		CommandID:   args.CommandID,
		WorkspaceID: svc.boardWorkspaceID(),
		GoalID:      otherGoal.ID,
		TaskID:      capturedTaskID,
		Completed:   true,
	}
	req := &preparedGoalStart{
		workspaceID:  svc.boardWorkspaceID(),
		workspaceRef: "ws-main",
		verifierRef:  "v-coding",
	}
	_, replayProb := svc.replayCompletedGoalStart(context.Background(), st, req, rec)
	if replayProb == nil || replayProb.Code != uiprotocol.CodeConflict ||
		!strings.Contains(replayProb.Message, "目标归属不一致") {
		t.Fatalf("任务属于其他目标时应明确拒绝重放，实际 %+v", replayProb)
	}
}

// TestGoalsStartRejectsReusedCommandIDFromOtherEndpoints 验证已被 ui.board.apply 或 ui.tasks.submit
// 占用过的 command_id 不能在 ui.goals.start 复用并串改目标。
func TestGoalsStartRejectsReusedCommandIDFromOtherEndpoints(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	// 1. 被 ui.board.apply 占用过的 command_id。
	callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-used-board",
		Action:                    uiprotocol.BoardActionCreateTopic,
		Title:                     "看板先占用的议题",
	})
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, baseCodingStartArgs(svc.InstanceID(), "cmd-used-board")); ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("复用 board.apply 已占用的 command_id 应报 Conflict，实际 %s", ue.Code)
	}

	// 2. 被 ui.tasks.submit（绑定目标板）占用过的 command_id。
	_, g := createCodingBoardGoal(t, svc, "独立提交的目标", "通过 tasks.submit 提交")
	taskID := submitBoundCoding(t, cli, svc, g, "cmd-used-submit")
	open := waitOpenCodingPermission(t, svc, taskID)
	approveCodingPermission(t, cli, svc, taskID, "cmd-used-submit-ok", open)
	waitCodingTaskListStage(t, cli, taskID, string(taskruntime.StageSucceeded))

	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, baseCodingStartArgs(svc.InstanceID(), "cmd-used-submit")); ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("复用 tasks.submit 已占用的 command_id 应报 Conflict，实际 %s", ue.Code)
	}

	// 核对未被冲突调用新增多余目标或任务。
	if listTasksCount(t, cli) != 1 {
		t.Fatalf("冲突拒绝后任务数应仍为 1，实际 %d", listTasksCount(t, cli))
	}
}

// TestGoalsStartConcurrentSameAndDistinctCommands 验证并发请求下的严格幂等与防孤儿：
// 同一 command_id 并发重放只建 1 议题 1 目标 1 任务；不同 command_id 并发只放行 1 个，其余报 Busy 且无孤儿。
func TestGoalsStartConcurrentSameAndDistinctCommands(t *testing.T) {
	t.Run("同command_id并发只创建并派发一次", func(t *testing.T) {
		env := newRichCodingGoalsEnv(t, writeFixedMain)
		b := env.start(t, env.rtDir)
		svc, cli := b.svc, b.cli

		const workers = 4
		args := baseCodingStartArgs(svc.InstanceID(), "cmd-conc-same")
		start := make(chan struct{})
		type res struct {
			out uiprotocol.GoalsStartOut
			err error
		}
		ch := make(chan res, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				var out uiprotocol.GoalsStartOut
				err := cli.Call(context.Background(), uiprotocol.FuncGoalsStart, args, &out)
				ch <- res{out: out, err: err}
			}()
		}
		close(start)
		wg.Wait()
		close(ch)

		var first uiprotocol.GoalsStartOut
		freshCount := 0
		for r := range ch {
			if r.err != nil {
				t.Fatalf("并发重放同一 command_id 不应失败：%v", r.err)
			}
			if !r.out.Replayed {
				freshCount++
			}
			if first.GoalID == "" {
				first = r.out
			} else if r.out.TopicID != first.TopicID || r.out.GoalID != first.GoalID || r.out.TaskID != first.TaskID {
				t.Fatalf("并发重放返回了不同实体：first=%+v got=%+v", first, r.out)
			}
		}
		if freshCount != 1 {
			t.Fatalf("首次非重放计数应为 1，实际 %d", freshCount)
		}
		board := getBoardOut(t, cli)
		if len(board.Topics) != 1 || len(board.Goals) != 1 || listTasksCount(t, cli) != 1 {
			t.Fatalf("并发重放不得产生重复实体：topics=%d goals=%d tasks=%d",
				len(board.Topics), len(board.Goals), listTasksCount(t, cli))
		}
	})

	t.Run("不同command_id并发仅放行一个其余报Busy且无孤儿", func(t *testing.T) {
		env := newRichCodingGoalsEnv(t, writeFixedMain)
		b := env.start(t, env.rtDir)
		svc, cli := b.svc, b.cli

		start := make(chan struct{})
		type res struct {
			out uiprotocol.GoalsStartOut
			err error
		}
		ch := make(chan res, 2)
		var wg sync.WaitGroup
		for i, cmdID := range []string{"cmd-conc-diff-1", "cmd-conc-diff-2"} {
			wg.Add(1)
			go func(idx int, cid string) {
				defer wg.Done()
				a := baseCodingStartArgs(svc.InstanceID(), cid)
				a.TopicTitle = "并发议题-" + string(rune('A'+idx))
				<-start
				var out uiprotocol.GoalsStartOut
				err := cli.Call(context.Background(), uiprotocol.FuncGoalsStart, a, &out)
				ch <- res{out: out, err: err}
			}(i, cmdID)
		}
		close(start)
		wg.Wait()
		close(ch)

		succeeded, busy := 0, 0
		for r := range ch {
			if r.err == nil {
				succeeded++
				continue
			}
			var ue *uiclient.Error
			if errors.As(r.err, &ue) && ue.Code == uiprotocol.CodeBusy {
				busy++
				continue
			}
			t.Fatalf("并发不同 command_id 出现意外错误：%v", r.err)
		}
		if succeeded != 1 || busy != 1 {
			t.Fatalf("并发不同 command_id 应 1 成功 1 Busy，实际 succeeded=%d busy=%d", succeeded, busy)
		}
		board := getBoardOut(t, cli)
		if len(board.Topics) != 1 || len(board.Goals) != 1 || listTasksCount(t, cli) != 1 {
			t.Fatalf("Busy 失败侧不得留下孤儿议题或目标：topics=%d goals=%d tasks=%d",
				len(board.Topics), len(board.Goals), listTasksCount(t, cli))
		}
	})
}
