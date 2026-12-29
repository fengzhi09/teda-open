package backend

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

func aftersalesReviewArgs(svc *Service, g goalbook.Goal) uiprotocol.GoalsPreviewArgs {
	return uiprotocol.GoalsPreviewArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		Draft:                     uiprotocol.GoalStartDraft{Title: g.Title, Objective: g.Objective},
		Dimensions: &uiprotocol.BoardDimensions{
			Deliverable: "reviewable_reply", Intent: "aftersales_exchange", Stage: "aftersales", DomainObject: "dress",
		},
		Review: &uiprotocol.GoalReviewArgs{
			GoalID: g.ID, ExpectedGoalRevision: g.Revision, ExpectedWorkspaceID: svc.WorkspaceID(),
			Steps: []string{"整理换码条件和待人工审阅的回复"},
		},
	}
}

func newExchangeGoal(t *testing.T, s *Service) (*goalbook.Store, goalbook.Goal) {
	t.Helper()
	st, p := s.openBoardStore()
	if p != nil {
		t.Fatal(p)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "本工程客服咨询"})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := st.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "换码咨询", Objective: "顾客想换连衣裙尺码，请拟一份回复供客服审核。"})
	if err != nil {
		t.Fatal(err)
	}
	return st, g
}

func newMaintenanceArgs(in uiprotocol.GoalsPreviewArgs, out uiprotocol.GoalsPreviewOut, command string) uiprotocol.BoardApplyArgs {
	return uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: in.ExpectedBackendInstanceID,
		Action:                    uiprotocol.BoardActionEnsureMaintenance, CommandID: command,
		GoalID: in.Review.GoalID, ExpectedRevision: in.Review.ExpectedGoalRevision,
		Maintenance: &uiprotocol.GoalMaintenanceArgs{Approved: true, Proof: out.Review.Coverage.Proof},
	}
}

func TestReviewedGoalCoverageKeepsApplicableRoutes(t *testing.T) {
	b := newPreviewCodingEnv(t)
	srv := b.start(t, b.rtDir)
	_, g := newExchangeGoal(t, srv.svc)
	p := aftersalesReviewArgs(srv.svc, g)
	p.Draft.Objective = "客户问有什么适合通勤的连衣裙，可提供两款推荐供客服审核。"
	st, _ := srv.svc.openBoardStore()
	g, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{GoalID: g.ID, CommandMeta: goalbook.CommandMeta{ExpectedRevision: g.Revision}, Objective: &p.Draft.Objective})
	if err != nil {
		t.Fatal(err)
	}
	p = aftersalesReviewArgs(srv.svc, g)
	p.Dimensions = &uiprotocol.BoardDimensions{Deliverable: "reviewable_reply", Intent: "pick_style", Stage: "presales", DomainObject: "dress"}
	out := callPreview(t, srv.cli, p)
	if c := out.Review.Coverage; c.Status != uiprotocol.GoalCoverageCovered || c.SuiteID != uiprotocol.SuiteCustomerServiceID || c.Proof != "" || out.Execution != nil {
		t.Fatalf("售前流程未按已发布契约承接：%+v", c)
	}
	_, coding := createUnboundReviewGoal(t, srv.svc)
	out = callPreview(t, srv.cli, reviewedGoalPreviewArgs(srv.svc, coding))
	if c := out.Review.Coverage; c.Status != uiprotocol.GoalCoverageCovered || c.SuiteID != uiprotocol.SuiteCodingID || c.Proof != "" {
		t.Fatalf("编程未按已发布契约承接：%+v", c)
	}
	setSuiteEnabled(t, t.Context(), srv.svc, builtins.PackageCodingID, false)
	out = callPreview(t, srv.cli, reviewedGoalPreviewArgs(srv.svc, coding))
	if c := out.Review.Coverage; c.Status != uiprotocol.GoalCoverageNeedsAuthorization || c.Proof != "" {
		t.Fatalf("无权使用编程流程时状态有误：%+v", c)
	}
}

func TestGoalMaintenanceRejectsExpiredRevokedAndBrokenSnapshots(t *testing.T) {
	env := newPreviewCodingEnv(t)
	b := env.start(t, env.rtDir)
	st, original := newExchangeGoal(t, b.svc)
	in := aftersalesReviewArgs(b.svc, original)
	out := callPreview(t, b.cli, in)
	args := newMaintenanceArgs(in, out, "maintenance-stale")
	proof, ok := b.svc.readGoalReviewProof(args.Maintenance.Proof, goalMaintenancePurpose)
	if !ok {
		t.Fatal("找不到维护登记证明")
	}
	proof.Expires = stamp(time.Now().Add(-time.Minute))
	expired := args
	expired.Maintenance = &uiprotocol.GoalMaintenanceArgs{Approved: true, Proof: b.svc.issueGoalReviewProof(proof, false)}
	if e := callErr(t, b.cli, uiprotocol.FuncBoardApply, expired); e.Code != uiprotocol.CodeSnapshotExpired {
		t.Fatalf("过期证明未被拒绝：%+v", e)
	}
	setSuiteEnabled(t, t.Context(), b.svc, builtins.PackageCustomerService, false)
	if e := callErr(t, b.cli, uiprotocol.FuncBoardApply, args); e.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("撤权后仍可登记：%+v", e)
	}
	setSuiteEnabled(t, t.Context(), b.svc, builtins.PackageCustomerService, true)
	if e := callErr(t, b.cli, uiprotocol.FuncBoardApply, args); e.Code != uiprotocol.CodePlanMismatch {
		t.Fatalf("授权恢复后旧快照仍可登记：%+v", e)
	}
	if goals, err := st.ListGoals(goalbook.GoalFilter{}); len(goals) != 1 || err != nil {
		t.Fatalf("无效快照产生额外目标：%d %v", len(goals), err)
	}
	matches, err := filepath.Glob(filepath.Join(b.svc.boardBuiltinsResourceDir(), "packages", "builtin", "teda.customer-service", "*", "customer-service.md"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("未找到夹具预置文件：%v %v", matches, err)
	}
	if err := os.Remove(matches[0]); err != nil {
		t.Fatal(err)
	}
	in.Dimensions = &uiprotocol.BoardDimensions{Deliverable: "reviewable_reply", Intent: "pick_style", Stage: "presales", DomainObject: "dress"}
	if c := callPreview(t, b.cli, in).Review.Coverage; c.Status != uiprotocol.GoalCoverageDependencyUnavailable || c.Proof != "" {
		t.Fatalf("已发布售前资源异常被错误分类：%+v", c)
	}
}

func TestGoalMaintenanceApprovalsCannotCrossWorkspaceOrFollowChangedGoal(t *testing.T) {
	env := newPreviewCodingEnv(t)
	b := env.start(t, env.rtDir)
	st, g := newExchangeGoal(t, b.svc)
	in := aftersalesReviewArgs(b.svc, g)
	out := callPreview(t, b.cli, in)
	args := newMaintenanceArgs(in, out, "maintenance-bound")
	another := newPreviewCodingEnv(t)
	other := another.start(t, another.rtDir)
	args.ExpectedBackendInstanceID = other.svc.InstanceID()
	if e := callErr(t, other.cli, uiprotocol.FuncBoardApply, args); e.Code != uiprotocol.CodePlanMismatch {
		t.Fatalf("另一工程接受了本工程的维护证明：%+v", e)
	}
	if _, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{
		GoalID: g.ID, CommandMeta: goalbook.CommandMeta{ExpectedRevision: g.Revision}, AppendObjective: "另外需要人工核对换码政策。",
	}); err != nil {
		t.Fatal(err)
	}
	args.ExpectedBackendInstanceID = b.svc.InstanceID()
	if e := callErr(t, b.cli, uiprotocol.FuncBoardApply, args); e.Code != uiprotocol.CodeRevisionMismatch {
		t.Fatalf("修改原目标后仍可使用旧维护证明：%+v", e)
	}
}

func TestAftersalesPublishedReleaseStopsMissingCoverage(t *testing.T) {
	env := newPreviewCodingEnv(t)
	b := env.start(t, env.rtDir)
	_, g := newExchangeGoal(t, b.svc)
	in := aftersalesReviewArgs(b.svc, g)
	before := callPreview(t, b.cli, in)
	cat, err := builtins.Open(t.Context(), b.svc.boardBuiltinsResourceDir(), b.svc.WorkspaceID())
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	pkg := fstest.MapFS{
		"resource.yaml": {Data: []byte("id: service.exchange\nrevision: 1\ntitle: Exchange\nsuites: [suite.yaml]\n")},
		"suite.yaml": {Data: []byte(`publisher: local-customer-service
suite_id: exchange
suite_revision: "1"
entry: returns.exchange
applies_to:
  stage: aftersales
  intent: aftersales_exchange
  deliverable: reviewable_reply
  domain_object: womenswear
output: recommendation_draft@1
`)},
	}
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: b.svc.WorkspaceID()}
	if _, err := cat.Service().ImportFromFS(t.Context(), admin, resource.ImportRequest{
		Source: "local-suites", PublisherID: "local-customer-service", SuiteAccess: resource.SuiteAccessPublic,
	}, pkg, "."); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.Service().GrantAccess(t.Context(), admin, resource.GrantRequest{
		Source: "local-suites", PackageID: "service.exchange", WorkspaceID: b.svc.WorkspaceID(),
	}); err != nil {
		t.Fatal(err)
	}
	if e := callErr(t, b.cli, uiprotocol.FuncBoardApply, newMaintenanceArgs(in, before, "published-after-review")); e.Code != uiprotocol.CodeConflict {
		t.Fatalf("已有发布时仍创建首版维护草稿：%+v", e)
	}
	out := callPreview(t, b.cli, in)
	if c := out.Review.Coverage; c.Status != uiprotocol.GoalCoverageInsufficient || c.Proof != "" {
		t.Fatalf("有适用发布、缺工作区绑定却生成缺口：%+v", c)
	}
}

func TestReviewedGoalApprovalRestoresMissingExactBuiltin(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	_, g := createUnboundReviewGoal(t, b.svc)
	in := reviewedGoalPreviewArgs(b.svc, g)
	out := callPreview(t, b.cli, in)
	requireReadyReview(t, out)
	file := filepath.Join(b.svc.boardBuiltinsResourceDir(), "packages", "builtin", builtins.PackageCodingID, "1", "coding.verify.json")
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if c := callPreview(t, b.cli, in).Review.Coverage; c.Status != uiprotocol.GoalCoverageDependencyUnavailable || c.Proof != "" {
		t.Fatalf("缺少已登记内置文件时的覆盖状态错误：%+v", c)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("只读预览修复了文件：%v", err)
	}
	started := callOK[uiprotocol.GoalsStartOut](t, b.cli, uiprotocol.FuncGoalsStart, reviewedGoalStartArgs(in, out))
	restored, err := os.ReadFile(file)
	if err != nil || string(restored) != string(original) || started.TaskID == "" {
		t.Fatalf("确认后未恢复同一版文件或无法发起本目标：%+v %v", started, err)
	}
	waitCodingTaskListTerminal(t, b.cli, started.TaskID)
}
