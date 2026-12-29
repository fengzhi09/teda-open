package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const (
	reviewTestGoalID = "goal-project-delivery"
	reviewSource     = "module.exports = function stockStatus(n) { return 'ok'; };\n"
)

func newBoardReviewFixture(t *testing.T, opts ...func(*Config)) *deliveryBackendFixture {
	t.Helper()
	return newDeliveryBackendFixture(t, "stock.js", map[string]string{"stock.js": reviewSource},
		"n < 5", []runmodel.VerifierCheck{{Name: "stock-4", Args: []string{"4"}}},
		func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
			return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"),
				[]byte("module.exports = function stockStatus(n) { return n < 5 ? 'low' : 'ok'; };\n"), 0o600)
		}, opts...)
}

func startBoardReviewFixture(t *testing.T, fx *deliveryBackendFixture) (uiprotocol.BoardGoal, uiprotocol.TaskDetailOut) {
	t.Helper()
	st, prob := fx.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "编程交付"})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := st.CreateGoal(goalbook.CreateGoalInput{
		ID: reviewTestGoalID, TopicID: topic.ID, Title: "测试同名工程", Objective: "核对库存提示阈值",
		Suite:       &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision},
		Constraints: []string{"保留原始工程"},
		Acceptance:  []string{"库存 4 件时提示低库存", "由用户核对所有环境中的显示效果"},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := submitAndApproveDeliveryCodingGoal(t, fx, g, "p-agent-a", "apply", taskruntime.StageSucceeded)
	board := reviewTestGoal(t, fx.cli)
	if len(board.Deliveries) != 1 || board.Status != string(goalbook.GoalActive) ||
		board.CurrentTask == nil || board.CurrentTask.Status != "succeeded" || board.Deliveries[0].Status != string(goalbook.DeliveryReady) {
		t.Fatalf("任务独立验收后目标应等待用户：%+v", board)
	}
	return board, done
}

func reviewTestGoal(t *testing.T, cli *uiclient.Client) uiprotocol.BoardGoal {
	t.Helper()
	out, err := cli.BoardGet(context.Background(), uiprotocol.BoardGetArgs{GoalID: reviewTestGoalID, IncludeClosed: true})
	if err != nil || len(out.Goals) != 1 {
		t.Fatalf("无法核对原目标：%+v, %v", out.Goals, err)
	}
	return out.Goals[0]
}

func boardReviewArgs(g uiprotocol.BoardGoal, command string) uiprotocol.BoardApplyArgs {
	d := g.Deliveries[len(g.Deliveries)-1]
	return uiprotocol.BoardApplyArgs{
		CommandID: command, Action: uiprotocol.BoardActionAcceptDelivery, GoalID: g.ID,
		ExpectedRevision: g.Revision, DeliveryID: d.ID, DeliveryVersion: d.Version, ReviewDigest: d.Review.ReviewDigest,
		CheckedCriteria: []int{0, 1},
	}
}

func requireBoardReviewError(t *testing.T, cli *uiclient.Client, args uiprotocol.BoardApplyArgs, code string) {
	t.Helper()
	_, err := cli.BoardApply(context.Background(), args)
	requireDeliveryClientErr(t, err, statusFor(code), code)
}

func TestBoardDeliveryReviewCommitAndReplay(t *testing.T) {
	ctx := context.Background()
	fx := newBoardReviewFixture(t)
	board, done := startBoardReviewFixture(t, fx)
	d := board.Deliveries[0]
	r := d.Review
	if r == nil || r.Status != uiprotocol.BoardDeliveryReviewPending || !r.CanAccept || !r.CanReturn ||
		r.Evidence.RunID != done.Runs[0].Run || r.Evidence.PatchDigest != done.Artifacts[0].PatchDigest ||
		r.Evidence.ReportDigest == r.Evidence.VerifierDigest || r.Evidence.ReportDigest == "" || len(r.Limitations) == 0 {
		t.Fatalf("目标核对应提供明确的版本、证据和覆盖范围：%+v", r)
	}
	status, raw := postRawRevision(t, fx.web.origin, uiprotocol.FuncBoardGet,
		`{"api_version":"1","request_id":"old-board","goal_id":"goal-project-delivery"}`, fx.token, uiprotocol.UIRevisionCurrent)
	if status != http.StatusOK || slices.ContainsFunc(readBoardDeliveries(t, raw), func(d map[string]any) bool { return d["review"] != nil }) {
		t.Fatalf("早期 rev2 的严格客户端应保留原契约：%d %s", status, raw)
	}
	fx.web.open()
	cookie, session, _, _ := fx.web.session(nil)
	webBoard := pairedReviewBoard(t, fx.web, cookie, session.CSRF, uiprotocol.FuncBoardGet, map[string]any{"goal_id": reviewTestGoalID})
	if len(webBoard.Goals) != 1 || webBoard.Goals[0].Deliveries[0].Review == nil ||
		webBoard.Goals[0].Deliveries[0].Review.ReviewDigest != r.ReviewDigest {
		t.Fatalf("网页读回的核对依据不一致：%+v", webBoard.Goals)
	}

	for _, tc := range []struct {
		name, code string
		edit       func(*uiprotocol.BoardApplyArgs)
	}{
		{"部分确认", uiprotocol.CodeInvalidArgument, func(a *uiprotocol.BoardApplyArgs) { a.CheckedCriteria = []int{0} }},
		{"重复确认", uiprotocol.CodeInvalidArgument, func(a *uiprotocol.BoardApplyArgs) { a.CheckedCriteria = []int{0, 0} }},
		{"旧修订", uiprotocol.CodeRevisionMismatch, func(a *uiprotocol.BoardApplyArgs) { a.ExpectedRevision-- }},
		{"旧版本", uiprotocol.CodeRevisionMismatch, func(a *uiprotocol.BoardApplyArgs) { a.DeliveryVersion++ }},
		{"假摘要", uiprotocol.CodeRevisionMismatch, func(a *uiprotocol.BoardApplyArgs) { a.ReviewDigest = r.Evidence.PatchDigest }},
		{"旧实例", uiprotocol.CodeBackendChanged, func(a *uiprotocol.BoardApplyArgs) { a.ExpectedBackendInstanceID = "old-instance" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := boardReviewArgs(board, "invalid-"+tc.name)
			tc.edit(&a)
			requireBoardReviewError(t, fx.cli, a, tc.code)
		})
	}
	if unchanged := reviewTestGoal(t, fx.cli); unchanged.Revision != board.Revision {
		t.Fatalf("失败的命令改变了修订：%d => %d", board.Revision, unchanged.Revision)
	}

	beforeChecks := fx.dockerRunCount(t)
	args := boardReviewArgs(board, "accept-review")
	type reply struct {
		out uiprotocol.BoardOut
		err error
	}
	results := make(chan reply, 2)
	for range 2 {
		go func() {
			out, err := fx.cli.BoardApply(ctx, args)
			results <- reply{out: out, err: err}
		}()
	}
	replays := 0
	for range 2 {
		r := <-results
		rec := r.out.Receipt
		if r.err != nil || rec == nil || rec.ResultID != d.ID || rec.TargetID != board.ID ||
			rec.Operation != goalbook.DeliveryReviewOperation || rec.Revision != board.Revision+1 {
			t.Fatalf("接收或回放回执有误：%+v, %v", rec, r.err)
		}
		if rec.Replayed {
			replays++
		}
	}
	accepted := reviewTestGoal(t, fx.cli)
	if replays != 1 || accepted.Status != string(goalbook.GoalCompleted) ||
		accepted.Deliveries[0].Review.Status != uiprotocol.BoardDeliveryReviewAccepted ||
		accepted.Deliveries[0].Review.ReviewedAt == nil || !slices.Equal(accepted.Deliveries[0].Review.Acceptance, board.Acceptance) {
		t.Fatalf("目标没有原子记账一次：%+v, replays=%d", accepted, replays)
	}
	st, prob := fx.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	returnAccepted := boardReviewArgs(accepted, "return-already-accepted")
	returnAccepted.Action, returnAccepted.Reason = uiprotocol.BoardActionReturnDelivery, "尝试改写已接受决定"
	requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, returnAccepted, uiprotocol.CodeInvalidState)
	if after := fx.dockerRunCount(t); beforeChecks != after {
		t.Fatalf("接受重新执行了验收器：%d => %d", beforeChecks, after)
	}
	source, err := os.ReadFile(filepath.Join(fx.wsDir, "stock.js"))
	if err != nil || string(source) != reviewSource {
		t.Fatalf("接受改变了原始工程：%q, %v", source, err)
	}
	if err := os.Remove(filepath.Join(fx.vroot, "tasks", done.TaskID, "artifacts", "report-"+r.Evidence.CandidateID+".json")); err != nil {
		t.Fatal(err)
	}
	cfg := fx.svc.cfg
	fx.web.close()
	reopened, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	ts := httptest.NewServer(reopened.Handler(HandlerOptions{}))
	defer ts.Close()
	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: fx.token, InstanceID: reopened.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	args.ExpectedBackendInstanceID = fx.svc.InstanceID()
	requireBoardReviewError(t, cli, args, uiprotocol.CodeBackendChanged)
	args.ExpectedBackendInstanceID = ""
	replay, err := cli.BoardApply(ctx, args)
	if err != nil || replay.Receipt == nil || !replay.Receipt.Replayed || replay.Receipt.Revision != accepted.Revision {
		t.Fatalf("重启后未读回已持久化决定：%+v, %v", replay.Receipt, err)
	}
	args.Reason = "替换旧决定"
	requireBoardReviewError(t, cli, args, uiprotocol.CodeConflict)
}

func TestBoardDeliveryReviewRejectsTamperingAndReturnsHistoricalEvidence(t *testing.T) {
	ctx := context.Background()
	fx := newBoardReviewFixture(t)
	board, done := startBoardReviewFixture(t, fx)
	st, prob := fx.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	g, rec, err := st.RequestApproval(goalbook.RequestApprovalInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "open-approval", ExpectedRevision: board.Revision},
		GoalID:      board.ID, Action: "额外的发布审批",
	})
	if err != nil {
		t.Fatal(err)
	}
	blocked := reviewTestGoal(t, fx.cli)
	if blocked.Deliveries[0].Review.Status != uiprotocol.BoardDeliveryReviewBlocked {
		t.Fatal("目标有待批准的动作时必须阻止接受")
	}
	requireBoardReviewError(t, fx.cli, boardReviewArgs(blocked, "accept-with-approval"), uiprotocol.CodeInvalidState)
	_, _, err = st.DecideApproval(goalbook.DecideApprovalInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "close-approval", ExpectedRevision: g.Revision},
		GoalID:      g.ID, ApprovalID: rec.ResultID, Decision: goalbook.ApprovalRejected, DecidedBy: "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	board = reviewTestGoal(t, fx.cli)
	d := board.Deliveries[0]
	artifacts := filepath.Join(fx.vroot, "tasks", done.TaskID, "artifacts")
	patchPath := filepath.Join(artifacts, "patch-"+d.Review.Evidence.CandidateID+".txt")
	patch, err := os.ReadFile(patchPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patchPath, append(patch, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	requireBoardReviewError(t, fx.cli, boardReviewArgs(board, "accept-changed-patch"), uiprotocol.CodeEvidenceUnavailable)
	if err := os.WriteFile(patchPath, patch, 0o600); err != nil {
		t.Fatal(err)
	}
	frozen := filepath.Join(fx.vroot, "tasks", done.TaskID, done.Runs[0].Run, "candidate", "stock.js")
	candidate, err := os.ReadFile(frozen)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(frozen, append(candidate, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	requireBoardReviewError(t, fx.cli, boardReviewArgs(board, "accept-changed-candidate"), uiprotocol.CodeEvidenceUnavailable)
	if err := os.WriteFile(frozen, candidate, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(artifacts, "report-"+d.Review.Evidence.CandidateID+".json")
	report, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	requireBoardReviewError(t, fx.cli, boardReviewArgs(board, "accept-missing-report"), uiprotocol.CodeNotFound)
	if err := os.WriteFile(path, append(report, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	// 报告内容仍符合原先的运行标头，但字节已变化。
	requireBoardReviewError(t, fx.cli, boardReviewArgs(board, "accept-changed-report"), uiprotocol.CodeEvidenceUnavailable)
	blocked = reviewTestGoal(t, fx.cli)
	if r := blocked.Deliveries[0].Review; r.CanAccept || !r.CanReturn || r.Reason == "" ||
		r.Status != uiprotocol.BoardDeliveryReviewBlocked || r.ReviewDigest != d.Review.ReviewDigest {
		t.Fatalf("原目标应显示内容不一致且允许退回：%+v", r)
	}
	ret := boardReviewArgs(blocked, "return-review")
	ret.Action, ret.CheckedCriteria = uiprotocol.BoardActionReturnDelivery, nil
	requireBoardReviewError(t, fx.cli, ret, uiprotocol.CodeInvalidArgument)
	ret.Reason = "验收报告内容已变化"
	fx.web.open()
	cookie, session, _, _ := fx.web.session(nil)
	webOut := pairedReviewBoard(t, fx.web, cookie, session.CSRF, uiprotocol.FuncBoardApply, map[string]any{
		"expected_backend_instance_id": fx.svc.InstanceID(), "goal_id": ret.GoalID, "command_id": ret.CommandID,
		"expected_revision": ret.ExpectedRevision, "delivery_id": ret.DeliveryID, "delivery_version": ret.DeliveryVersion,
		"action": ret.Action, "reason": ret.Reason, "review_digest": ret.ReviewDigest,
	})
	if webOut.Receipt == nil || webOut.Receipt.ResultID != d.ID {
		t.Fatalf("网页退回回执不完整：%+v", webOut.Receipt)
	}
	returned := reviewTestGoal(t, fx.cli)
	if returned.Status != string(goalbook.GoalActive) || len(returned.Deliveries) != 1 ||
		returned.Deliveries[0].Status != string(goalbook.DeliveryWithdrawn) ||
		returned.Deliveries[0].Review.Status != uiprotocol.BoardDeliveryReviewReturned ||
		returned.Deliveries[0].Review.Reason != ret.Reason ||
		returned.CurrentTask.Status != "succeeded" || len(returned.Runs) != len(board.Runs) {
		t.Fatalf("退回应保留独立验收与运行历史：%+v", returned)
	}
	update := uiprotocol.BoardApplyArgs{
		GoalID: board.ID, ExpectedRevision: returned.Revision, CommandID: "update-after-return",
		Action: uiprotocol.BoardActionUpdateGoal, Acceptance: []string{"复核后续版本的验收报告"},
	}
	if _, err := fx.cli.BoardApply(ctx, update); err != nil {
		t.Fatal(err)
	}
	g, err = st.GetGoal(board.ID)
	if err != nil {
		t.Fatal(err)
	}
	submitAndApproveDeliveryCodingGoal(t, fx, g, "p-agent-a", "after-return", taskruntime.StageSucceeded)
	next := reviewTestGoal(t, fx.cli)
	if len(next.Deliveries) != 2 || next.Deliveries[1].Version != d.Version+1 ||
		next.Deliveries[1].Review.Status != uiprotocol.BoardDeliveryReviewPending ||
		!slices.Equal(next.Deliveries[0].Review.Acceptance, board.Acceptance) {
		t.Fatalf("应保留原决定上下文并记录独立新版本：%+v", next.Deliveries)
	}
	replay, err := fx.cli.BoardApply(ctx, ret)
	if err != nil || replay.Receipt == nil || !replay.Receipt.Replayed || replay.Receipt.Revision != returned.Revision {
		t.Fatalf("后续修订不应阻止原命令读取旧回执：%+v, %v", replay.Receipt, err)
	}
}

func TestBoardDeliveryReviewRejectsOutstandingEvidenceAndDecidedVersions(t *testing.T) {
	ctx := context.Background()
	fx := newBoardReviewFixture(t)
	board, _ := startBoardReviewFixture(t, fx)
	st, prob := fx.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}

	t.Run("原验收登记已变更", func(t *testing.T) {
		cfg := fx.svc.cfg
		taskCfg := *cfg.Tasks
		taskCfg.Verifiers = slices.Clone(taskCfg.Verifiers)
		profile := &taskCfg.Verifiers[0].Profile
		profile.Argv = append(slices.Clone(profile.Argv), "--updated-check")
		var err error
		profile.Digest, err = verification.ProfileDigest(*profile, profile.Image)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Tasks = &taskCfg
		reconfigured, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer reconfigured.Close()
		server := httptest.NewServer(reconfigured.Handler(HandlerOptions{}))
		defer server.Close()
		cli, err := uiclient.New(uiclient.Config{URL: server.URL, Token: fx.token, InstanceID: reconfigured.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}
		blocked := reviewTestGoal(t, cli)
		requireBlockedReview(t, blocked.Deliveries[0].Review, "原验收器已不在当前工程登记")
		requireBoardReviewRejectedWithoutWrite(t, st, cli, boardReviewArgs(blocked, "accept-new-verifier"), uiprotocol.CodeRegistrationChanged)
	})

	t.Run("目标仍有待答问题", func(t *testing.T) {
		ask := uiprotocol.BoardApplyArgs{
			GoalID: board.ID, ExpectedRevision: board.Revision, CommandID: "ask-before-review",
			Action: uiprotocol.BoardActionAskQuestion, QuestionKind: string(goalbook.QuestionText), Prompt: "还有哪些显示情形需要核对？",
		}
		if _, err := fx.cli.BoardApply(ctx, ask); err != nil {
			t.Fatal(err)
		}
		blocked := reviewTestGoal(t, fx.cli)
		requireBlockedReview(t, blocked.Deliveries[0].Review, "目标仍有待答问题")
		requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, boardReviewArgs(blocked, "accept-pending-question"), uiprotocol.CodeInvalidState)
		if _, err := fx.cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			GoalID: board.ID, ExpectedRevision: blocked.Revision, CommandID: "cancel-before-review",
			Action: uiprotocol.BoardActionCancelQuestion, QuestionID: blocked.PendingQuestion.ID,
		}); err != nil {
			t.Fatal(err)
		}
	})

	original, err := st.GetGoal(board.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, id string
		pending  []string
		conflict []string
	}{
		{name: "还有待验检查项", id: "pending-check", pending: []string{"显示环境尚未核对"}},
		{name: "交付证据有冲突", id: "evidence-conflict", conflict: []string{"测试结论互相矛盾"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 编程执行器只生成完整交付。通过目标簿接口为同一成功运行记录覆盖反例的新版本。
			current, err := st.GetGoal(board.ID)
			if err != nil {
				t.Fatal(err)
			}
			d := original.Deliveries[0]
			d.ID, d.PendingChecks, d.Conflicts = "dlv-"+tc.id, tc.pending, tc.conflict
			if _, _, err := st.RecordDelivery(goalbook.RecordDeliveryInput{
				CommandMeta: goalbook.CommandMeta{CommandID: "seed-" + tc.id, ExpectedRevision: current.Revision},
				GoalID:      board.ID, SupersedePrior: true, Delivery: d,
			}); err != nil {
				t.Fatal(err)
			}
			blocked := reviewTestGoal(t, fx.cli)
			requireBlockedReview(t, blocked.Deliveries[len(blocked.Deliveries)-1].Review, "交付仍有待检查项或证据冲突")
			requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, boardReviewArgs(blocked, "accept-"+tc.id), uiprotocol.CodeInvalidState)
		})
	}

	ret := boardReviewArgs(reviewTestGoal(t, fx.cli), "return-conflict")
	ret.Action, ret.Reason = uiprotocol.BoardActionReturnDelivery, "先处理证据冲突"
	if _, err := fx.cli.BoardApply(ctx, ret); err != nil {
		t.Fatal(err)
	}
	returned := reviewTestGoal(t, fx.cli)
	d := returned.Deliveries[len(returned.Deliveries)-1]
	if d.Status != string(goalbook.DeliveryWithdrawn) || d.Review.Status != uiprotocol.BoardDeliveryReviewReturned ||
		returned.Status != string(goalbook.GoalActive) {
		t.Fatalf("退回未留下可核对的决定：%+v", d)
	}
	requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, boardReviewArgs(returned, "accept-already-returned"), uiprotocol.CodeInvalidState)
	rewrite := boardReviewArgs(returned, "rewrite-already-returned")
	rewrite.Action, rewrite.Reason = uiprotocol.BoardActionReturnDelivery, "尝试覆盖原退回原因"
	requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, rewrite, uiprotocol.CodeInvalidState)
}

func requireBlockedReview(t *testing.T, review *uiprotocol.BoardDeliveryReview, message string) {
	t.Helper()
	if review == nil || review.Status != uiprotocol.BoardDeliveryReviewBlocked || review.CanAccept ||
		!review.CanReturn || !strings.Contains(review.Reason, message) {
		t.Fatalf("缺少对应的接受阻塞状态：%+v", review)
	}
}

func requireBoardReviewRejectedWithoutWrite(
	t *testing.T, st *goalbook.Store, cli *uiclient.Client, args uiprotocol.BoardApplyArgs, code string,
) {
	t.Helper()
	before, err := st.GetGoal(args.GoalID)
	if err != nil {
		t.Fatal(err)
	}
	requireBoardReviewError(t, cli, args, code)
	after, err := st.GetGoal(args.GoalID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("拒绝命令 %q 后仍改动目标或交付记录", args.CommandID)
	}
	if _, err := st.GetReceipt(args.CommandID); !errors.Is(err, goalbook.ErrNotFound) {
		t.Fatalf("拒绝命令 %q 后回执查询应无记录，实际 %v", args.CommandID, err)
	}
}

func TestBoardDeliveryReviewWorkspaceAndLegacyIsolation(t *testing.T) {
	a := newBoardReviewFixture(t)
	b := newBoardReviewFixture(t, func(cfg *Config) { cfg.Tasks.Artifacts = nil })
	ga, _ := startBoardReviewFixture(t, a)
	gb, _ := startBoardReviewFixture(t, b)
	if ga.ID != gb.ID || ga.Title != gb.Title {
		t.Fatal("测试工程应该使用同名、同 ID 的原目标")
	}
	cross := boardReviewArgs(ga, "foreign")
	requireBoardReviewError(t, b.cli, cross, uiprotocol.CodeNotFound)
	cross.DeliveryID = gb.Deliveries[0].ID
	requireBoardReviewError(t, b.cli, cross, uiprotocol.CodeRevisionMismatch)
	d := gb.Deliveries[0]
	if d.Review == nil || d.Review.Status != uiprotocol.BoardDeliveryReviewBlocked ||
		d.Review.CanAccept || !d.Review.CanReturn || d.Review.Evidence.ReportDigest != "" {
		t.Fatalf("旧交付缺少原始报告内容摘要时应可退回：%+v", d.Review)
	}
	requireBoardReviewError(t, b.cli, boardReviewArgs(gb, "accept-legacy"), uiprotocol.CodeEvidenceUnavailable)
	ret := boardReviewArgs(gb, "return-legacy")
	ret.Action, ret.Reason = uiprotocol.BoardActionReturnDelivery, "需要新的独立报告"
	if _, err := b.cli.BoardApply(context.Background(), ret); err != nil {
		t.Fatalf("旧版交付应能明确退回：%v", err)
	}
	if unaffected := reviewTestGoal(t, a.cli); unaffected.Revision != ga.Revision ||
		unaffected.Deliveries[0].Review.ReviewDigest != ga.Deliveries[0].Review.ReviewDigest {
		t.Fatalf("另一工程的决定改变了原工程：%+v", unaffected)
	}
}

func readBoardDeliveries(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var out struct {
		Goals []struct {
			Deliveries []map[string]any `json:"deliveries"`
		} `json:"goals"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Goals) != 1 || len(out.Goals[0].Deliveries) != 1 {
		t.Fatalf("检查旧版协议响应失败：%s, %v", raw, err)
	}
	return out.Goals[0].Deliveries
}

func pairedReviewBoard(
	t *testing.T, web *webTestServer, cookie *http.Cookie, csrf, function string, args map[string]any,
) uiprotocol.BoardOut {
	t.Helper()
	resp, raw := web.callWebAPI(cookie, csrf, function, args, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("网页交付核对失败：%d, %s", resp.StatusCode, raw)
	}
	var out uiprotocol.BoardOut
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		t.Fatalf("网页交付核对响应有误：%v, %s", err, raw)
	}
	return out
}
