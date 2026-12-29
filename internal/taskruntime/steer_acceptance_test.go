package taskruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

func TestSteerAcceptanceReplayConflictAndRestartPersistence(t *testing.T) {
	ctx := context.Background()
	dir := stateDir(t)
	startedFirst := make(chan struct{})
	releaseFirst := make(chan struct{})

	var mu sync.Mutex
	calls := 0
	ex := &fakeExecutor{stopOK: true}
	ex.onExecute = func(spec runmodel.RunSpec, _ runmodel.Observer) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			close(startedFirst)
			<-releaseFirst
		}
	}
	ver := &fakeCkpt{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}}
	prep := &recPrep{fakePrep: fakePrep{root: t.TempDir()}, seen: map[runmodel.RunID]runmodel.ArtifactID{}}
	rt := newTestRuntime(t, ex, prep, ver, dir)

	spec := testSpec(prep.root)
	v, err := rt.Submit(ctx, "f043-replay-sub", spec)
	if err != nil {
		t.Fatal(err)
	}
	<-startedFirst
	cur, err := rt.Get(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}

	assertionsA := []runmodel.AcceptanceAssertion{{Kind: runmodel.AssertFileContains, Name: "售罄提示", Path: "product.js", Text: "已售罄"}}
	assertionsB := []runmodel.AcceptanceAssertion{{Kind: runmodel.AssertFileContains, Name: "售罄提示", Path: "product.js", Text: "其他文本"}}

	staged, err := rt.ConfirmSteer(ctx, "f043-replay-cmd", v.ID, cur.Revision, SteerConfirmInput{
		ExpectedRun: cur.ActiveRun.Run,
		Addition:    "页面增加售罄时的灰色提示",
		Assertions:  assertionsA,
	})
	if err != nil {
		t.Fatalf("ConfirmSteer: %v", err)
	}
	if staged.Steer == nil || staged.Steer.Pending == nil || staged.Steer.Pending.AssertionDigest == "" {
		t.Fatalf("expected bound assertion digest on pending steer, got %+v", staged.Steer)
	}

	// 同 command_id + 不同断言重放 -> 必须返回 ErrConflict
	if _, err := rt.ConfirmSteer(ctx, "f043-replay-cmd", v.ID, cur.Revision, SteerConfirmInput{
		ExpectedRun: cur.ActiveRun.Run,
		Addition:    "页面增加售罄时的灰色提示",
		Assertions:  assertionsB,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on replayed command_id with tampered assertions, got %v", err)
	}

	close(releaseFirst)
	_ = waitStage(t, rt, v.ID, StageSucceeded)
	if err := rt.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 重启 Runtime，验证 SteerAcceptance 持久化完整保留
	rt2 := newTestRuntime(t, ex, prep, ver, dir)

	reloaded, err := rt2.Get(ctx, v.ID)
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if reloaded.Steer == nil || reloaded.Steer.Acceptance == nil || reloaded.Steer.Acceptance.Status != runmodel.SteerAcceptanceBound {
		t.Fatalf("expected bound steer acceptance persisted across restart, got %+v", reloaded.Steer)
	}
	if len(reloaded.Steer.Acceptance.Assertions) != 1 || !strings.Contains(reloaded.Steer.Acceptance.AssertionDigest, "sha256:") {
		t.Fatalf("unexpected persisted assertions after restart: %+v", reloaded.Steer.Acceptance)
	}
}

func setupCodingSOPPendingReviewTask(
	t *testing.T,
	dir string,
	stockWrite string,
	nowFn func() time.Time,
	reviewTTL time.Duration,
) (*Runtime, *realStoreVerifier, *atomic.Int32, string) {
	t.Helper()
	ctx := context.Background()
	ver := newRealStoreVerifier(t)
	var implCalls atomic.Int32

	ex := &fakeExecutor{stopOK: true}
	ex.onExecute = func(spec runmodel.RunSpec, _ runmodel.Observer) {
		implCalls.Add(1)
		_ = os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(stockWrite), 0o600)
	}

	cfg := Config{
		Dir:               dir,
		Executor:          ex,
		Preparer:          ver,
		Verifier:          ver,
		StopGrace:         2 * time.Second,
		PermissionTimeout: 5 * time.Second,
		ReviewTTL:         reviewTTL,
		Now:               nowFn,
		CodingSOP: &CodingSOPConfig{
			PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
				return sopValidPlanJSON, nil
			},
		},
	}
	rt, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rt.SetSteerApplyHook(func(_ context.Context, _ SteerApplyContext) (SteerApplyResult, error) {
		return SteerApplyResult{GoalRevision: "r2:s2"}, nil
	})

	sourceDir, roDir, checksDir := setupSyntheticRepo(t, sopStockBaseline)
	spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
		Enabled:      true,
		GoalID:       "goal-f043-sop",
		GoalRevision: "r1:s1",
		AllowedPaths: []string{"stock.js"},
	})
	submitted, err := rt.Submit(ctx, "f043-sop-sub", spec)
	if err != nil {
		t.Fatal(err)
	}

	// 等第一轮进入计划审批，此时补充一条无声明式断言的要求
	var atApprove TaskView
	waitSteerCondition(t, 5*time.Second, "first approve", func() bool {
		cur, err := rt.Get(ctx, submitted.ID)
		if err != nil || len(cur.Pending) == 0 {
			return false
		}
		for _, p := range cur.Pending {
			if p.Decision == nil && p.Reason == "" && strings.HasPrefix(p.Ref, "codingsop-approve-") {
				atApprove = cur
				return true
			}
		}
		return false
	})

	if _, err := rt.ConfirmSteer(ctx, "f043-sop-steer", submitted.ID, atApprove.Revision, SteerConfirmInput{
		Addition: "页面增加售罄时的灰色提示",
	}); err != nil {
		t.Fatalf("ConfirmSteer: %v", err)
	}

	// 等重规划新 run 到达计划审批并放行
	var secondPerm PermissionView
	var atSecond TaskView
	waitSteerCondition(t, 5*time.Second, "second approve", func() bool {
		cur, err := rt.Get(ctx, submitted.ID)
		if err != nil || cur.Attempts < 2 || cur.ActiveRun == nil {
			return false
		}
		for _, p := range cur.Pending {
			if p.Decision == nil && p.Reason == "" && p.Run == cur.ActiveRun.Run && strings.HasPrefix(p.Ref, "codingsop-approve-") {
				secondPerm = p
				atSecond = cur
				return true
			}
		}
		return false
	})
	if _, err := rt.Respond(ctx, "f043-sop-ap2", submitted.ID, atSecond.Revision, runmodel.PermissionDecision{
		Run:        secondPerm.Run,
		GrantEpoch: secondPerm.GrantEpoch,
		Command:    runmodel.CommandID(secondPerm.Ref),
		Allow:      true,
	}); err != nil {
		t.Fatalf("approve replanned run: %v", err)
	}
	return rt, ver, &implCalls, submitted.ID
}

func TestSteerReviewMachineFailureCannotBeMaskedByManualApproval(t *testing.T) {
	ctx := context.Background()

	t.Run("legacy_behavior_rejected_cannot_enter_pending_review", func(t *testing.T) {
		// stock.js 未修复旧逻辑（<5 失败） -> 机器验收直接 rejected
		rt, _, _, taskID := setupCodingSOPPendingReviewTask(t, stateDir(t), sopStockBugEq4, nil, time.Hour)
		defer func() { _ = rt.Close(context.Background()) }()

		done := waitStage(t, rt, taskID, StageVerificationFail)
		if done.AcceptanceReview != nil {
			t.Fatalf("failed machine check must NOT produce AcceptanceReview: %+v", done.AcceptanceReview)
		}
		if _, err := rt.ResolveSteerReview(ctx, "cmd-try-mask-1", taskID, done.Revision, SteerReviewInput{
			Action:        SteerReviewActionApprove,
			PermissionRef: "steer-review-fake",
		}); !errors.Is(err, ErrStage) {
			t.Fatalf("expected ErrStage trying to manually approve failed machine check, got %v", err)
		}
	})

	t.Run("standards_check_failure_cannot_be_masked_by_pending_review", func(t *testing.T) {
		// 写入含冲突标记的 stock.js，即使旧 behavior 逻辑满足，standards 机器检查必失败
		badStandards := "<<<<<<< HEAD\n" + sopStockFixed + ">>>>>>> other\n"
		rt, _, _, taskID := setupCodingSOPPendingReviewTask(t, stateDir(t), badStandards, nil, time.Hour)
		defer func() { _ = rt.Close(context.Background()) }()

		done := waitStage(t, rt, taskID, StageVerificationFail)
		if done.AcceptanceReview != nil {
			t.Fatalf("standards failure must block pending_review, got %+v", done.AcceptanceReview)
		}
		if done.CodingSOP == nil || done.CodingSOP.Status != codingsop.StatusVerifyFailed || done.CodingSOP.Checks["standards"].Status != codingsop.CheckStatusFail {
			t.Fatalf("expected standards fail -> verify_failed, got %+v", done.CodingSOP)
		}
	})
}

func TestSteerReviewRealEnvErrorDoesNotEnterPendingReview(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	ex := &fakeExecutor{stopOK: true}
	ex.onExecute = func(_ runmodel.RunSpec, _ runmodel.Observer) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
	}
	ver := &customCheckVer{
		fakeCkpt: fakeCkpt{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}},
		onCheck: func(spec runmodel.RunSpec, c runmodel.Candidate) (runmodel.VerificationResult, error) {
			if spec.Attempt >= 2 {
				return runmodel.VerificationResult{
					Candidate: c.ID, Run: c.Run, VerifierDigest: spec.Spec.Verification.Digest,
					Verdict: runmodel.VerdictInconclusive, Report: "report/" + string(c.ID),
					Reason: "docker daemon unreachable",
				}, nil
			}
			return runmodel.VerificationResult{
				Candidate: c.ID, Run: c.Run, VerifierDigest: spec.Spec.Verification.Digest,
				Verdict: runmodel.VerdictVerified, Report: "report/" + string(c.ID),
			}, nil
		},
	}
	prep := &recPrep{fakePrep: fakePrep{root: t.TempDir()}, seen: map[runmodel.RunID]runmodel.ArtifactID{}}
	rt := newTestRuntime(t, ex, prep, ver, stateDir(t))
	v, err := rt.Submit(ctx, "env-err-sub", testSpec(prep.root))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	cur, _ := rt.Get(ctx, v.ID)
	if _, err := rt.ConfirmSteer(ctx, "env-err-steer", v.ID, cur.Revision, SteerConfirmInput{
		ExpectedRun: cur.ActiveRun.Run,
		Addition:    "追加无断言需求",
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	final := waitStage(t, rt, v.ID, StageFailed)
	if final.Failure == nil || final.Failure.Kind != FailureVerificationInconclusive || final.AcceptanceReview != nil {
		t.Fatalf("real env error must fail cleanly without entering pending_review, got stage=%s failure=%+v review=%+v", final.Stage, final.Failure, final.AcceptanceReview)
	}
}

type customCheckVer struct {
	fakeCkpt
	onCheck func(runmodel.RunSpec, runmodel.Candidate) (runmodel.VerificationResult, error)
}

func (c *customCheckVer) Check(ctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	if c.onCheck != nil {
		return c.onCheck(spec, cand)
	}
	return c.fakeCkpt.Check(ctx, spec, cand)
}

func TestSteerReviewBindingsExpiryTamperRestartAndReplay(t *testing.T) {
	ctx := context.Background()
	dir := stateDir(t)

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	setClock := func(ts time.Time) {
		clockMu.Lock()
		curTime = ts
		clockMu.Unlock()
	}

	stockWithSoldOut := "function stockStatus(availableStock) {\n  if (availableStock === 0) {\n    return '已售罄';\n  }\n  if (availableStock < 5) {\n    return 'low';\n  }\n  return 'ok';\n}\nmodule.exports = { stockStatus };\n"
	rt1, ver, implCalls, taskID := setupCodingSOPPendingReviewTask(t, dir, stockWithSoldOut, nowFn, 30*time.Minute)

	pr := waitStage(t, rt1, taskID, StagePendingReview)
	rev := pr.AcceptanceReview
	if rev == nil {
		t.Fatal("missing AcceptanceReview")
	}

	// 1. 错绑拒绝：逐项篡改绑定字段均必须被拒绝
	validIn := SteerReviewInput{
		Action:                SteerReviewActionApprove,
		PermissionRef:         rev.PermissionRef,
		ExpectedRun:           rev.Run,
		ExpectedGrantEpoch:    rev.GrantEpoch,
		ExpectedGoalRevision:  rev.GoalRevision,
		ExpectedPatchDigest:   rev.PatchDigest,
		ExpectedCandidateID:   rev.CandidateID,
		ExpectedBindingDigest: rev.BindingDigest,
		ExpectedSteerIDs:      []string{rev.UnverifiedItems[0].SteerID},
	}
	badCases := []struct {
		name string
		edit func(*SteerReviewInput)
	}{
		{"wrong_permission_ref", func(i *SteerReviewInput) { i.PermissionRef = "steer-review-wrong" }},
		{"wrong_run", func(i *SteerReviewInput) { i.ExpectedRun = "r-0000000000000000" }},
		{"wrong_epoch", func(i *SteerReviewInput) { i.ExpectedGrantEpoch = rev.GrantEpoch + 99 }},
		{"wrong_goal_revision", func(i *SteerReviewInput) { i.ExpectedGoalRevision = "r99:s99" }},
		{"wrong_patch_digest", func(i *SteerReviewInput) { i.ExpectedPatchDigest = "deadbeef" }},
		{"wrong_candidate_id", func(i *SteerReviewInput) { i.ExpectedCandidateID = "cand-0000000000000000" }},
		{"wrong_binding_digest", func(i *SteerReviewInput) { i.ExpectedBindingDigest = "sr-0000000000000000" }},
		{"wrong_steer_ids", func(i *SteerReviewInput) { i.ExpectedSteerIDs = []string{"st-0000000000000000"} }},
	}
	for _, tc := range badCases {
		bad := validIn
		tc.edit(&bad)
		if _, err := rt1.ResolveSteerReview(ctx, "cmd-bad-"+tc.name, taskID, pr.Revision, bad); !errors.Is(err, ErrRevision) {
			t.Fatalf("%s: expected ErrRevision, got %v", tc.name, err)
		}
	}

	// 2. 重启 Runtime：必须完整保留 StagePendingReview 与冻结候选，不进入 reconciling、不重跑 L2
	if err := rt1.Close(ctx); err != nil {
		t.Fatalf("close rt1: %v", err)
	}
	ex2 := &fakeExecutor{stopOK: true}
	ex2.onExecute = func(_ runmodel.RunSpec, _ runmodel.Observer) {
		implCalls.Add(1)
	}
	rt2, err := New(Config{
		Dir: dir, Executor: ex2, Preparer: ver, Verifier: ver,
		StopGrace: 2 * time.Second, PermissionTimeout: 5 * time.Second, ReviewTTL: 30 * time.Minute, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("reopen rt2: %v", err)
	}
	reloaded, err := rt2.Get(ctx, taskID)
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if reloaded.Stage != StagePendingReview || reloaded.AcceptanceReview == nil || reloaded.AcceptanceReview.BindingDigest != rev.BindingDigest {
		t.Fatalf("pending_review lost or altered after restart: %+v", reloaded)
	}
	if implCalls.Load() != 1 {
		t.Fatalf("restart must not re-run L2, got %d calls", implCalls.Load())
	}

	// 3. 旧审批过期：推进时钟超过 ExpiresAt 后，approve 与 Respond(allow) 必须被拒绝
	setClock(rev.ExpiresAt.Add(time.Second))
	expiredView, _ := rt2.Get(ctx, taskID)
	if !expiredView.ReviewExpired {
		t.Fatalf("expected ReviewExpired=true after ExpiresAt")
	}
	if _, err := rt2.ResolveSteerReview(ctx, "cmd-expired-approve", taskID, reloaded.Revision, validIn); !errors.Is(err, ErrPermission) {
		t.Fatalf("expected ErrPermission for expired review approve, got %v", err)
	}
	if _, err := rt2.Respond(ctx, "cmd-expired-respond", taskID, reloaded.Revision, runmodel.PermissionDecision{
		Run: rev.Run, GrantEpoch: rev.GrantEpoch, Command: rev.PermissionRef, Allow: true,
	}); !errors.Is(err, ErrPermission) {
		t.Fatalf("expected ErrPermission for expired Respond allow, got %v", err)
	}

	// 4. 在有效期内完成人工核准，并验证丢回执重放、重启后重放与参数篡改冲突保护
	setClock(rev.ExpiresAt.Add(-time.Minute))
	approved, err := rt2.ResolveSteerReview(ctx, "cmd-approve-idem", taskID, reloaded.Revision, validIn)
	if err != nil {
		t.Fatalf("ResolveSteerReview approve: %v", err)
	}
	if approved.Stage != StageSucceeded || implCalls.Load() != 1 {
		t.Fatalf("expected StageSucceeded without rerunning L2, stage=%s calls=%d", approved.Stage, implCalls.Load())
	}
	// 同实例丢回执重放（使用旧 revision）
	replayed, err := rt2.ResolveSteerReview(ctx, "cmd-approve-idem", taskID, reloaded.Revision, validIn)
	if err != nil || replayed.Revision != approved.Revision || replayed.Stage != StageSucceeded {
		t.Fatalf("expected idempotent replay, got view=%+v err=%v", replayed, err)
	}
	// 同 command_id 篡改动作重放 -> ErrConflict
	tamperedIn := validIn
	tamperedIn.Action = SteerReviewActionReject
	if _, err := rt2.ResolveSteerReview(ctx, "cmd-approve-idem", taskID, reloaded.Revision, tamperedIn); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on tampered replay, got %v", err)
	}
	// 重启后丢回执重放仍幂等成功，不重跑 L2
	if err := rt2.Close(ctx); err != nil {
		t.Fatal(err)
	}
	rt3, err := New(Config{
		Dir: dir, Executor: ex2, Preparer: ver, Verifier: ver,
		StopGrace: 2 * time.Second, PermissionTimeout: 5 * time.Second, ReviewTTL: 30 * time.Minute, Now: nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt3.Close(context.Background()) }()
	replayedAfterRestart, ok, err := rt3.ReplaySteerReview(ctx, "cmd-approve-idem", taskID, reloaded.Revision, validIn)
	if err != nil || !ok || replayedAfterRestart.Stage != StageSucceeded || implCalls.Load() != 1 {
		t.Fatalf("expected restart replay ok=true StageSucceeded calls=1, got ok=%v stage=%s calls=%d err=%v", ok, replayedAfterRestart.Stage, implCalls.Load(), err)
	}

	// 5. 冻结候选被篡改：人工核准与补断言复验都必须拒绝放行
	rtTamper, verTamper, _, tamperTaskID := setupCodingSOPPendingReviewTask(t, stateDir(t), stockWithSoldOut, nowFn, time.Hour)
	defer func() { _ = rtTamper.Close(context.Background()) }()
	prT := waitStage(t, rtTamper, tamperTaskID, StagePendingReview)
	revT := prT.AcceptanceReview
	candFile := filepath.Join(verTamper.root, "tasks", tamperTaskID, string(revT.Run), "candidate", "stock.js")
	if err := os.WriteFile(candFile, []byte("// tampered after freeze\n"), 0o600); err != nil {
		t.Fatalf("tamper candidate: %v", err)
	}
	resT, err := rtTamper.ResolveSteerReview(ctx, "cmd-tamper-reverify", tamperTaskID, prT.Revision, SteerReviewInput{
		Action:                SteerReviewActionReverify,
		PermissionRef:         revT.PermissionRef,
		ExpectedRun:           revT.Run,
		ExpectedGrantEpoch:    revT.GrantEpoch,
		ExpectedGoalRevision:  revT.GoalRevision,
		ExpectedPatchDigest:   revT.PatchDigest,
		ExpectedBindingDigest: revT.BindingDigest,
		Assertions:            []runmodel.AcceptanceAssertion{{Kind: runmodel.AssertFileContains, Path: "stock.js", Text: "tampered"}},
	})
	if err != nil {
		t.Fatalf("ResolveSteerReview on tampered candidate: %v", err)
	}
	if resT.Stage != StageFailed || resT.Failure == nil || resT.Failure.Kind != FailureVerificationInconclusive {
		t.Fatalf("tampered candidate MUST fail with FailureVerificationInconclusive, got stage=%s failure=%+v", resT.Stage, resT.Failure)
	}
}
