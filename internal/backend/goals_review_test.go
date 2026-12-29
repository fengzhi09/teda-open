package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/uiprotocol"
)

func createUnboundReviewGoal(t *testing.T, svc *Service) (*goalbook.Store, goalbook.Goal) {
	t.Helper()
	st, p := svc.openBoardStore()
	if p != nil {
		t.Fatal(p)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{CommandID: "review-topic", Title: "库存"})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := st.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "review-goal", TopicID: topic.ID, Title: "修复库存检查",
		Objective:   "修复 main.go 中库存低于 5 时没有返回 low 的行为，5 件及以上保持 ok。",
		Constraints: []string{"保留原函数入口"}, Acceptance: []string{"核对低库存和临界值"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, g
}

func reviewedGoalPreviewArgs(svc *Service, g goalbook.Goal) uiprotocol.GoalsPreviewArgs {
	return uiprotocol.GoalsPreviewArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		Draft: uiprotocol.GoalStartDraft{Title: g.Title, Objective: g.Objective,
			Constraints: []string{"只改 main.go"}, Acceptance: []string{"检查独立验收报告"}},
		Dimensions: codingDims,
		Review: &uiprotocol.GoalReviewArgs{
			GoalID: g.ID, ExpectedGoalRevision: g.Revision, ExpectedWorkspaceID: svc.WorkspaceID(),
			Steps: []string{"在 main.go 修复低库存行为", "核对低库存与临界值"},
			Assertions: []uiprotocol.ChatGoalAssertion{
				{Kind: uiprotocol.ChatGoalAssertionFileContains, Name: "低库存边界", Path: "main.go", Text: "n < 5"},
				{Kind: uiprotocol.ChatGoalAssertionFileContains, Name: "低库存提示", Path: "main.go", Text: `return "low"`},
			},
		},
	}
}

func reviewedGoalStartArgs(in uiprotocol.GoalsPreviewArgs, out uiprotocol.GoalsPreviewOut) uiprotocol.GoalsStartArgs {
	r := out.Review
	return uiprotocol.GoalsStartArgs{
		CommandID: "review-start", Confirmed: true,
		ExpectedBackendInstanceID: in.ExpectedBackendInstanceID, ExpectedWorkspaceID: in.Review.ExpectedWorkspaceID,
		ExpectedConfigRevision: r.ConfigRevision, GoalID: in.Review.GoalID, ExpectedGoalRevision: in.Review.ExpectedGoalRevision,
		Draft: out.Draft, Dimensions: out.Dimensions, Assertions: r.Assertions,
		SuiteID: r.SuiteID, SuiteRevision: r.SuiteRevision, ProfileRef: r.ProfileRef, WorkspaceRef: r.WorkspaceRef,
		VerifierRef: r.VerifierRef, DeadlineSeconds: in.Review.DeadlineSeconds, BudgetPolicy: in.Review.BudgetPolicy,
		ReviewedPlan: &uiprotocol.GoalReviewedPlanArgs{
			Digest: r.Digest, ExpiresAt: r.ExpiresAt, Authorization: r.Authorization,
			Steps: slices.Clone(in.Review.Steps), Approved: true,
		},
	}
}

func requireReadyReview(t *testing.T, out uiprotocol.GoalsPreviewOut) {
	t.Helper()
	if out.Review == nil || out.Review.Status != "ready" || out.Review.Authorization == "" {
		t.Fatalf("未取得可确认的原目标方案：%+v, 范围 %+v", out.Review, out.Scope)
	}
}

func TestReviewedGoalRevocationBeforeApprovalBlocksExecutor(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	setupPreviewIsolation(t, b.svc)
	_, g := createUnboundReviewGoal(t, b.svc)
	in := reviewedGoalPreviewArgs(b.svc, g)
	out := callPreview(t, b.cli, in)
	requireReadyReview(t, out)
	setTestBeforeCodingLink(func(goal, task string) {
		if goal == g.ID {
			setSuiteEnabled(t, t.Context(), b.svc, builtins.PackageCodingID, false)
		}
	})
	t.Cleanup(func() { setTestBeforeCodingLink(nil) })
	result := callOK[uiprotocol.GoalsStartOut](t, b.cli, uiprotocol.FuncGoalsStart, reviewedGoalStartArgs(in, out))
	waitCodingTaskListTerminal(t, b.cli, result.TaskID)
	view, err := b.rt.Get(t.Context(), result.TaskID)
	if n, _ := env.exec.counts(); err != nil || n != 0 || view.Verification != nil || view.Failure == nil ||
		!strings.Contains(view.Failure.Reason, "目标授权已失效") {
		t.Fatalf("已撤权目标通过运行时授权：执行次数=%d，失败=%+v，查询=%v", n, view.Failure, err)
	}
}

func TestReviewedGoalRejectsWritesOutsideDisplayedFiles(t *testing.T) {
	env := newManagedCodingEnv(t, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		if err := writeFixedMain(ctx, spec, obs); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "undisclosed.txt"), []byte("outside review"), 0o600)
	})
	b := env.start(t, env.rtDir)
	setupPreviewIsolation(t, b.svc)
	_, g := createUnboundReviewGoal(t, b.svc)
	in := reviewedGoalPreviewArgs(b.svc, g)
	out := callPreview(t, b.cli, in)
	requireReadyReview(t, out)
	result := callOK[uiprotocol.GoalsStartOut](t, b.cli, uiprotocol.FuncGoalsStart, reviewedGoalStartArgs(in, out))
	waitCodingTaskListTerminal(t, b.cli, result.TaskID)
	view, err := b.rt.Get(t.Context(), result.TaskID)
	if err != nil || view.Candidate != nil || view.Verification != nil || view.Failure == nil ||
		!strings.Contains(view.Failure.Reason, "undisclosed.txt") {
		t.Fatalf("越界写入生成交付或没有具体错误：candidate=%+v, verification=%+v, failure=%+v, err=%v", view.Candidate, view.Verification, view.Failure, err)
	}
	if _, err := os.Stat(filepath.Join(env.wsDir, "undisclosed.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("越界文件写到了真实工作树：%v", err)
	}
}

func TestReviewedGoalRecoversLostStartResponseOnce(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	setupPreviewIsolation(t, b.svc)
	_, g := createUnboundReviewGoal(t, b.svc)
	in := reviewedGoalPreviewArgs(b.svc, g)
	out := callPreview(t, b.cli, in)
	requireReadyReview(t, out)
	args := reviewedGoalStartArgs(in, out)
	setTestGoalStartHook(&goalStartTestHook{beforeReceiptComplete: func(_, _, _, _ string) error { return context.Canceled }})
	t.Cleanup(func() { setTestGoalStartHook(nil) })
	callErr(t, b.cli, uiprotocol.FuncGoalsStart, args)
	setTestGoalStartHook(nil)
	res := callOK[uiprotocol.GoalsStartOut](t, b.cli, uiprotocol.FuncGoalsStart, args)
	if !res.Replayed || res.GoalID != g.ID || res.TaskID == "" {
		t.Fatalf("回执中断后没有恢复原任务：%+v", res)
	}
	waitCodingTaskListTerminal(t, b.cli, res.TaskID)
	if execs, _ := env.exec.counts(); execs != 1 {
		t.Fatalf("重试产生了 %d 次执行", execs)
	}
}

func TestReviewedGoalKeepsExistingSuiteBindingWithoutDimensions(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	setupPreviewIsolation(t, b.svc)
	st, g := createCodingBoardGoal(t, b.svc, "原有绑定", "修复 main.go 的库存边界")
	in := reviewedGoalPreviewArgs(b.svc, g)
	out := callPreview(t, b.cli, in)
	requireReadyReview(t, out)
	if out.Dimensions != nil {
		t.Fatalf("预览替换了原套件维度：%+v", out.Dimensions)
	}
	result := callOK[uiprotocol.GoalsStartOut](t, b.cli, uiprotocol.FuncGoalsStart, reviewedGoalStartArgs(in, out))
	waitCodingTaskListTerminal(t, b.cli, result.TaskID)
	latest, err := st.GetGoal(g.ID)
	if err != nil || latest.Suite == nil || latest.Suite.Dimensions != nil || latest.Suite.GoalRevision != g.Suite.GoalRevision {
		t.Fatalf("执行更改了原有套件绑定：%+v %v", latest.Suite, err)
	}
	if latest.Suite.SelectionReason != g.Suite.SelectionReason {
		t.Fatalf("执行覆盖了原有选用依据：%q", latest.Suite.SelectionReason)
	}
}

func TestReviewedGoalPathBoundWorkspaceRejectsUnmatchedRegistration(t *testing.T) {
	root, other, private := t.TempDir(), t.TempDir(), t.TempDir()
	svc := &Service{
		cfg:   Config{Workspace: private, WorkspaceID: workspaceIDForPath(root), WorkspaceMode: WorkspaceModeExplicit},
		tasks: newTaskService(&TasksConfig{Workspaces: []TaskWorkspace{{Ref: "other", Root: other}}}),
	}
	if got := svc.reviewedGoalRoot(); got != "" {
		t.Fatalf("看板路径与登记不一致时选择了其他目录：%q", got)
	}
}
