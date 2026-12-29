package backend

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"teda/internal/builtins"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

func presalesStartArgs(instanceID, cmdID string) uiprotocol.GoalsStartArgs {
	return uiprotocol.GoalsStartArgs{
		CommandID:                 cmdID,
		ExpectedBackendInstanceID: instanceID,
		Confirmed:                 true,
		TopicTitle:                "女装售前接待",
		TopicSummary:              "A 店通勤纯色裙咨询",
		Draft: uiprotocol.GoalStartDraft{
			Title:     "通勤纯色裙推荐草稿",
			Objective: "为 A 店顾客挑选两款通勤纯色裙并起草推荐草稿",
		},
		SuiteID:       uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
	}
}

func requirePresalesOut(t *testing.T, out uiprotocol.GoalsStartOut) *uiprotocol.GoalsStartPresalesOut {
	t.Helper()
	if out.TaskID != "" || out.Task != nil {
		t.Fatalf("客服套件不得返回编程任务：task_id=%q task=%+v", out.TaskID, out.Task)
	}
	if out.Presales == nil {
		t.Fatalf("客服套件启动必须返回结构化 presales 结果：%+v", out)
	}
	return out.Presales
}

func requireDemoMaterials(t *testing.T, m uiprotocol.GoalsStartMaterialsOut) {
	t.Helper()
	if m.Kind != uiprotocol.GoalsStartMaterialsDemo || m.KindLabel == "" || !m.Synthetic || m.FormalImported {
		t.Fatalf("内置客服资料应标为合成演示且未接入正式导入：%+v", m)
	}
	if !slices.ContainsFunc(m.Gaps, func(s string) bool { return strings.Contains(s, "T61") }) {
		t.Fatalf("演示资料必须列出正式导入缺口：%+v", m)
	}
}

// TestGoalsStartPresalesRejectsBeforeSideEffects 覆盖客服开工的越权、错参、撤权与配置修订拒绝：
// 全部在创建议题/目标前拒绝，不产生任何持久对象。
func TestGoalsStartPresalesRejectsBeforeSideEffects(t *testing.T) {
	wsDir, stateDir := t.TempDir(), t.TempDir()
	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	ctx := context.Background()

	cases := []struct {
		name     string
		mutate   func(*uiprotocol.GoalsStartArgs)
		wantCode string
	}{
		{"未确认", func(a *uiprotocol.GoalsStartArgs) { a.Confirmed = false }, uiprotocol.CodeConsentRequired},
		{"错实例", func(a *uiprotocol.GoalsStartArgs) { a.ExpectedBackendInstanceID = "b-stale" }, uiprotocol.CodeBackendChanged},
		{"错套件修订", func(a *uiprotocol.GoalsStartArgs) { a.SuiteRevision = "99" }, uiprotocol.CodeInvalidArgument},
		{"携编程档位", func(a *uiprotocol.GoalsStartArgs) { a.ProfileRef = "p-coding" }, uiprotocol.CodeInvalidArgument},
		{"携编程工程", func(a *uiprotocol.GoalsStartArgs) { a.WorkspaceRef = "ws-main" }, uiprotocol.CodeInvalidArgument},
		{"携验收器", func(a *uiprotocol.GoalsStartArgs) { a.VerifierRef = "v-coding" }, uiprotocol.CodeInvalidArgument},
		{"携期限", func(a *uiprotocol.GoalsStartArgs) { a.DeadlineSeconds = 60 }, uiprotocol.CodeInvalidArgument},
		{"越权店铺", func(a *uiprotocol.GoalsStartArgs) { a.Draft.Objective = "为 C店通勤纯色裙起草推荐" }, uiprotocol.CodeAccessDenied},
		{"售后阶段不得选用售前套件", func(a *uiprotocol.GoalsStartArgs) { a.Dimensions = &uiprotocol.BoardDimensions{Stage: "aftersales"} }, uiprotocol.CodeAccessDenied},
		{"配置修订不符", func(a *uiprotocol.GoalsStartArgs) { a.ExpectedConfigRevision = "stale-config" }, uiprotocol.CodeRegistrationChanged},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := presalesStartArgs(svc.InstanceID(), "cmd-cs-reject-"+string(rune('a'+i)))
			tc.mutate(&a)
			if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, a); ue.Code != tc.wantCode {
				t.Fatalf("%s: got code %s want %s", tc.name, ue.Code, tc.wantCode)
			}
		})
	}
	board := getBoardOut(t, cli)
	if len(board.Topics) != 0 || len(board.Goals) != 0 {
		t.Fatalf("副作用前拒绝不得创建议题或目标：%+v", board)
	}

	// 撤权后新命令与旧命令重放都必须拒绝，且不重复交付。
	setSuiteEnabled(t, ctx, svc, builtins.PackageCustomerService, false)
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, presalesStartArgs(svc.InstanceID(), "cmd-cs-revoked-fresh")); ue.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("撤权后新命令应报 AccessDenied，实际 %s", ue.Code)
	}
	boardRevoked := getBoardOut(t, cli)
	if len(boardRevoked.Topics) != 0 || len(boardRevoked.Goals) != 0 {
		t.Fatalf("撤权后不得创建议题或目标：%+v", boardRevoked)
	}
	setSuiteEnabled(t, ctx, svc, builtins.PackageCustomerService, true)
}

// TestGoalsStartPresalesVersionChangeAndRevokedReplay 覆盖草稿交付后的版本变更与撤权重放：
// 旧命令不得沿变更后的目标或已撤权套件重放，也不得产生第二份交付。
func TestGoalsStartPresalesVersionChangeAndRevokedReplay(t *testing.T) {
	wsDir, stateDir := t.TempDir(), t.TempDir()
	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	enablePresalesDemoForTest(t, svc)
	ctx := context.Background()

	args := presalesStartArgs(svc.InstanceID(), "cmd-cs-v-start")
	out := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
	g := findBoardGoal(t, getBoardOut(t, cli).Goals, out.GoalID)
	answered := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-cs-v-answer",
		Action:                    uiprotocol.BoardActionAnswerQuestion,
		GoalID:                    out.GoalID,
		ExpectedRevision:          g.Revision,
		QuestionID:                g.PendingQuestion.ID,
		QuestionRevision:          g.PendingQuestion.QuestionRevision,
		Text:                      "300",
	})
	gAnswered := findBoardGoal(t, answered.Goals, out.GoalID)
	draftArgs := presalesStartArgs(svc.InstanceID(), "cmd-cs-v-draft")
	draftArgs.TopicTitle, draftArgs.TopicSummary = "", ""
	draftArgs.TopicID, draftArgs.GoalID, draftArgs.ExpectedGoalRevision = out.TopicID, out.GoalID, gAnswered.Revision
	draftOut := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, draftArgs)
	dp := requirePresalesOut(t, draftOut)
	if dp.Delivery == nil {
		t.Fatalf("前置草稿未生成：%+v", dp)
	}

	// 修改目标正文使规格修订变化，旧命令不得重放。
	gDraft := findBoardGoal(t, getBoardOut(t, cli).Goals, out.GoalID)
	if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		CommandID:                 "cmd-cs-v-edit",
		Action:                    uiprotocol.BoardActionUpdateGoal,
		GoalID:                    out.GoalID,
		ExpectedRevision:          gDraft.Revision,
		Objective:                 "为 A 店顾客挑选三款通勤纯色裙并起草推荐草稿",
	}); err != nil {
		t.Fatalf("update goal: %v", err)
	}
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, draftArgs); ue.Code != uiprotocol.CodeRevisionMismatch && ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("目标版本变更后旧命令重放应报 RevisionMismatch 或 Conflict，实际 %s", ue.Code)
	}
	boardAfterEdit := getBoardOut(t, cli)
	gAfterEdit := findBoardGoal(t, boardAfterEdit.Goals, out.GoalID)
	if len(gAfterEdit.Deliveries) != 1 || boardAfterEdit.Summary.SuccessfulCalls != 1 {
		t.Fatalf("版本变更拒绝不得产生新交付或计量：%+v", gAfterEdit)
	}

	// 撤权后旧命令重放必须 AccessDenied，且不恢复旧交付。
	setSuiteEnabled(t, ctx, svc, builtins.PackageCustomerService, false)
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, draftArgs); ue.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("撤权后旧命令重放应报 AccessDenied，实际 %s", ue.Code)
	}
	boardRevoked := getBoardOut(t, cli)
	gRevoked := findBoardGoal(t, boardRevoked.Goals, out.GoalID)
	if len(gRevoked.Deliveries) != 1 || boardRevoked.Summary.SuccessfulCalls != 1 {
		t.Fatalf("撤权重放不得改变交付或计量：%+v", gRevoked)
	}
}

type stubPresalesMaterialsInspector struct {
	out uiprotocol.GoalsStartMaterialsOut
}

func (s stubPresalesMaterialsInspector) Inspect(context.Context, presales.Deps) uiprotocol.GoalsStartMaterialsOut {
	return s.out
}

// TestGoalsStartPresalesMaterialsInspectorDistinguishesDemoNoneFormal 覆盖资料来源三态：
// 内置合成演示、无资料与后续 T61 正式导入接口；演示资料绝不标为正式资料。
func TestGoalsStartPresalesMaterialsInspectorDistinguishesDemoNoneFormal(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()
	deps := presales.Deps{
		Suite:          presales.SuiteRef{ID: uiprotocol.SuiteCustomerServiceID, Revision: uiprotocol.SuiteCustomerServiceRev},
		Source:         presales.NewDemoCatalog(),
		AllowSynthetic: true,
	}
	demo := svc.inspectPresalesMaterials(ctx, deps)
	requireDemoMaterials(t, demo)
	if demo.Source != builtins.SyntheticDemoSourceID || demo.Revision != uiprotocol.SuiteCustomerServiceRev {
		t.Fatalf("演示资料应标明合成来源与套件修订：%+v", demo)
	}

	none := svc.inspectPresalesMaterials(ctx, presales.Deps{})
	if none.Kind != uiprotocol.GoalsStartMaterialsNone || none.FormalImported || none.Synthetic {
		t.Fatalf("无资料时不得伪装为演示或正式资料：%+v", none)
	}

	SetPresalesMaterialsInspector(stubPresalesMaterialsInspector{out: uiprotocol.GoalsStartMaterialsOut{
		Kind: uiprotocol.GoalsStartMaterialsFormal, KindLabel: "正式资料",
		Source: "formal:test", Revision: "2026-12-14", FormalImported: true,
		Gaps: []string{"正式资料仍需人工审核。"},
	}})
	t.Cleanup(func() { SetPresalesMaterialsInspector(nil) })
	formal := svc.inspectPresalesMaterials(ctx, deps)
	if formal.Kind != uiprotocol.GoalsStartMaterialsFormal || !formal.FormalImported || formal.Synthetic {
		t.Fatalf("正式资料接口应原样返回正式来源：%+v", formal)
	}
}

// TestGoalsStartPresalesResumeAfterInterruptedBeforeRun 覆盖创建 Topic/Goal 后、
// 执行客服套件前中断：同命令重试必须复用已落盘目标并补齐执行，不重复创建议题或目标。
func TestGoalsStartPresalesResumeAfterInterruptedBeforeRun(t *testing.T) {
	wsDir, stateDir := t.TempDir(), t.TempDir()
	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	enablePresalesDemoForTest(t, svc)
	ctx := context.Background()

	setTestGoalStartHook(&goalStartTestHook{beforePresalesRun: func(cmdID, topicID, goalID string) error {
		return errors.New("synthetic interrupt before presales run")
	}})
	t.Cleanup(func() { setTestGoalStartHook(nil) })

	args := presalesStartArgs(svc.InstanceID(), "cmd-cs-resume")
	var interrupted uiprotocol.GoalsStartOut
	if err := cli.Call(ctx, uiprotocol.FuncGoalsStart, args, &interrupted); err == nil {
		t.Fatalf("客服执行前中断应返回错误，实际成功：%+v", interrupted)
	}
	board := getBoardOut(t, cli)
	if len(board.Topics) != 1 || len(board.Goals) != 1 {
		t.Fatalf("中断前应已创建一个议题与目标：%+v", board)
	}
	g := board.Goals[0]
	if g.PendingQuestion != nil || len(g.Runs) != 0 || len(g.Deliveries) != 0 {
		t.Fatalf("中断前不得执行客服套件：%+v", g)
	}

	setTestGoalStartHook(nil)
	resumed := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
	if resumed.TopicID != g.TopicID || resumed.GoalID != g.ID {
		t.Fatalf("同命令重试应复用已创建的议题与目标：got=%+v want topic=%s goal=%s", resumed, g.TopicID, g.ID)
	}
	rp := requirePresalesOut(t, resumed)
	if rp.Status != "ask_user" || rp.PendingQuestion == nil {
		t.Fatalf("重试应补齐客服执行并返回待答问题：%+v", rp)
	}
	boardAfter := getBoardOut(t, cli)
	if len(boardAfter.Topics) != 1 || len(boardAfter.Goals) != 1 {
		t.Fatalf("重试不得重复创建议题或目标：%+v", boardAfter)
	}
	rec, hasRec, prob := svc.loadGoalStartReceipt("cmd-cs-resume")
	if prob != nil || !hasRec || !rec.Completed {
		t.Fatalf("重试完成后应写回完整启动回执：has=%v prob=%+v rec=%+v", hasRec, prob, rec)
	}
}

// TestGoalsStartPresalesAcceptsPreviewConfigRevision 覆盖有 L2 运行时的后台：
// 客服开工沿用预览给出的工作空间与配置修订，且不需要编程档位、工程或验收器。
func TestGoalsStartPresalesAcceptsPreviewConfigRevision(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	enablePresalesDemoForTest(t, svc)

	preview := callPreview(t, cli, previewArgs(svc.InstanceID(), presalesPreviewDraft, presalesDims))
	if preview.Workspace == nil || preview.Workspace.ConfigRevision == "" {
		t.Fatalf("有 L2 运行时时预览应给出受信配置修订：%+v", preview.Workspace)
	}
	args := presalesStartArgs(svc.InstanceID(), "cmd-cs-cfg")
	args.ExpectedWorkspaceID = preview.Workspace.WorkspaceID
	args.ExpectedConfigRevision = preview.Workspace.ConfigRevision
	out := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args)
	if out.ConfigRevision != preview.Workspace.ConfigRevision {
		t.Fatalf("客服开工应沿用预览配置修订：got=%q want=%q", out.ConfigRevision, preview.Workspace.ConfigRevision)
	}
	p := requirePresalesOut(t, out)
	if p.Status != uiprotocol.GoalsStartPresalesStatusAskUser || p.PendingQuestion == nil {
		t.Fatalf("有 L2 运行时时客服开工仍应先补预算：%+v", p)
	}
}
