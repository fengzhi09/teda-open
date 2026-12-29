package taskruntime

import (
	"context"
	"sync"
	"testing"
	"time"

	"teda/internal/budget"
	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

type f065Clock struct {
	mu  sync.Mutex
	cur time.Time
}

func (c *f065Clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *f065Clock) advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

func newF065Clock() *f065Clock {
	return &f065Clock{cur: time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC)}
}

// TestBudgetTimingPolicyActivationKeepsRealInFlightEvidence 锁定 F065 核心语义：
// 显式策略即时生效不得把在途 L2 调用和无进展计时的真实起点改成策略设置时刻。
func TestBudgetTimingPolicyActivationKeepsRealInFlightEvidence(t *testing.T) {
	ctx := context.Background()
	clock := newF065Clock()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			entered <- struct{}{}
			<-release
		},
	}
	rt := newUsageTestRuntime(t, ex, nil, stateDir(t), clock.now)

	v, err := rt.Submit(ctx, "f065-policy-live-sub", budgetSpecWithModel(t.TempDir(), nil))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	<-entered
	waitStage(t, rt, v.ID, StageRunning)

	clock.advance(20 * time.Second)
	before, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.CallElapsed != 20*time.Second || before.IdleElapsed != 20*time.Second ||
		before.CallScope != CallTimingScopeL2Call || before.CallPhase != UsagePhaseExecute {
		t.Fatalf("in-flight timing before policy want 20s/20s l2_call/execute, got %+v", before)
	}

	cur, err := rt.Get(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.UpdateBudgetPolicy(ctx, "f065-policy-live", v.ID, cur.Revision, BudgetPolicyUpdate{
		Bind:   runmodel.BudgetBindTask,
		Policy: runmodel.BudgetPolicy{Enabled: true, CallTimeout: 30 * time.Minute, IdleTimeout: 40 * time.Minute},
	}); err != nil {
		t.Fatalf("update policy: %v", err)
	}

	clock.advance(time.Second)
	after, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.CallElapsed != before.CallElapsed+time.Second {
		t.Errorf("policy activation reset in-flight call elapsed: %v -> %v", before.CallElapsed, after.CallElapsed)
	}
	if after.IdleElapsed != before.IdleElapsed+time.Second {
		t.Errorf("policy activation reset idle elapsed: %v -> %v", before.IdleElapsed, after.IdleElapsed)
	}
	if !after.LastProgressAt.Equal(before.LastProgressAt) {
		t.Errorf("policy activation moved last real progress: %v -> %v", before.LastProgressAt, after.LastProgressAt)
	}
	if after.CallScope != CallTimingScopeL2Call || after.CallPhase != UsagePhaseExecute {
		t.Errorf("policy activation changed call scope/phase: %+v", after)
	}
	close(release)
	waitStage(t, rt, v.ID, StageSucceeded)
}

// TestBudgetTimingPolicyDisableKeepsRealInFlightEvidence 验证关闭策略同样只影响提醒，
// 不得把真实在途调用与无进展时长重置。
func TestBudgetTimingPolicyDisableKeepsRealInFlightEvidence(t *testing.T) {
	ctx := context.Background()
	clock := newF065Clock()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			entered <- struct{}{}
			<-release
		},
	}
	rt := newUsageTestRuntime(t, ex, nil, stateDir(t), clock.now)

	v, err := rt.Submit(ctx, "f065-policy-disable-sub", budgetSpecWithModel(t.TempDir(), nil))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	<-entered
	waitStage(t, rt, v.ID, StageRunning)
	cur, err := rt.Get(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.UpdateBudgetPolicy(ctx, "f065-policy-enable", v.ID, cur.Revision, BudgetPolicyUpdate{
		Bind:   runmodel.BudgetBindTask,
		Policy: runmodel.BudgetPolicy{Enabled: true, IdleTimeout: 40 * time.Minute},
	}); err != nil {
		t.Fatalf("enable policy: %v", err)
	}

	clock.advance(15 * time.Second)
	before, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.CallElapsed != 15*time.Second || before.IdleElapsed != 15*time.Second {
		t.Fatalf("in-flight timing before disable want 15s/15s, got %+v", before)
	}
	cur, err = rt.Get(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.UpdateBudgetPolicy(ctx, "f065-policy-off", v.ID, cur.Revision, BudgetPolicyUpdate{
		Bind:   runmodel.BudgetBindTask,
		Policy: runmodel.BudgetPolicy{Enabled: false},
	}); err != nil {
		t.Fatalf("disable policy: %v", err)
	}
	clock.advance(2 * time.Second)
	after, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.CallElapsed != 17*time.Second || after.IdleElapsed != 17*time.Second {
		t.Fatalf("disabling policy must keep real in-flight timing, got %+v", after)
	}
	if !after.LastProgressAt.Equal(before.LastProgressAt) {
		t.Fatalf("disabling policy moved last real progress: %v -> %v", before.LastProgressAt, after.LastProgressAt)
	}
	close(release)
	waitStage(t, rt, v.ID, StageSucceeded)
}

// TestBudgetTimingHostApprovalWaitIsNotActivity 验证宿主审批器等待期间：
// 人工等待不是受管在途调用，也不是无进展；只读投影必须保持 WaitingUser 且 idle/call 归零。
func TestBudgetTimingHostApprovalWaitIsNotActivity(t *testing.T) {
	ctx := context.Background()
	clock := newF065Clock()
	approveEntered := make(chan struct{}, 1)
	releaseApprove := make(chan struct{})
	planJSON := `{"prompt_version":"coding.plan@1","summary":"update stock","target_files":["stock.js"],"steps":[{"id":"s1","summary":"set low","target_files":["stock.js"],"verification":"test"}]}`
	ex := &fakePlanBudgetExecutor{planJSON: planJSON}
	rt, err := New(Config{
		Dir: stateDir(t), Executor: ex, Preparer: sopBudgetPrep{root: t.TempDir()}, Verifier: sopBudgetVer{},
		PermissionTimeout: time.Second, StopGrace: time.Second, VerifyTimeout: 2 * time.Second, Now: clock.now,
		ResolvePricing: func(runmodel.RunSpec) (UsagePricing, error) { return testPriceRevision(), nil },
		CodingSOP: &CodingSOPConfig{
			PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) { return planJSON, nil },
			Approve: func(actx context.Context, _ codingsop.ApprovalRequest, _ runmodel.RunSpec) (codingsop.ApprovalDecision, error) {
				approveEntered <- struct{}{}
				select {
				case <-releaseApprove:
				case <-actx.Done():
				}
				return codingsop.ApprovalDecision{Approved: true, Approver: "test", TTL: time.Minute}, nil
			},
			CheckBaseline: func(_ context.Context, _ runmodel.RunSpec, _ codingsop.BaselineSnapshot, _ codingsop.ChangeGrant) (codingsop.BaselineEvidence, error) {
				return codingsop.BaselineEvidence{Status: codingsop.BaselineFailedAsExpected, FailureMatch: true, Summary: "ok"}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)

	spec := budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{Enabled: true, IdleTimeout: 5 * time.Second})
	spec.CodingSOP = &runmodel.CodingSOPSpec{
		Enabled: true, GoalID: "goal-host-approve-wait", GoalRevision: "goal-host-approve-wait-r1", AllowedPaths: []string{"stock.js"},
	}
	v, err := rt.Submit(ctx, "f065-host-approve-wait", spec)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	<-approveEntered
	planDoneAt := clock.now()

	clock.advance(10 * time.Second)
	bv, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("host approval wait: waiting=%v idle=%v call=%v scope=%q phase=%q last=%v",
		bv.WaitingUser, bv.IdleElapsed, bv.CallElapsed, bv.CallScope, bv.CallPhase, bv.LastProgressAt)
	if !bv.WaitingUser || bv.IdleElapsed != 0 || bv.CallElapsed != 0 || bv.CallScope != CallTimingScopeNone {
		t.Fatalf("host approval wait must not count as in-flight call or idle: %+v", bv)
	}
	if !bv.LastProgressAt.Equal(planDoneAt) {
		t.Fatalf("host approval wait must keep last real progress at plan completion %v, got %v", planDoneAt, bv.LastProgressAt)
	}

	checked, err := rt.CheckBudget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if checked.Budget.PendingAlert != nil {
		t.Fatalf("host approval wait must not trigger idle alert: %+v", checked.Budget.PendingAlert)
	}

	close(releaseApprove)
	waitStage(t, rt, v.ID, StageSucceeded)
}

// TestBudgetTimingContinueAndExtendKeepRealProjection 验证继续/续期只重置提醒参考时点：
// 同一证据不立即重复提醒，但只读投影始终按真实在途调用与无进展时长计量，并在超过新阈值后可再次提醒。
func TestBudgetTimingContinueAndExtendKeepRealProjection(t *testing.T) {
	ctx := context.Background()
	clock := newF065Clock()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			entered <- struct{}{}
			<-release
		},
	}
	rt := newUsageTestRuntime(t, ex, nil, stateDir(t), clock.now)

	v, err := rt.Submit(ctx, "f065-continue-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
		Enabled: true, CallTimeout: 10 * time.Second, IdleTimeout: 10 * time.Second,
	}))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	<-entered
	waitStage(t, rt, v.ID, StageRunning)

	clock.advance(10 * time.Second)
	checked, err := rt.CheckBudget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	alert := checked.Budget.PendingAlert
	if alert == nil || !alertHasTrigger(alert, budget.TriggerCallTimeout) || !alertHasTrigger(alert, budget.TriggerIdle) {
		t.Fatalf("10s in-flight must trigger call+idle alert, got %+v", checked.Budget.PendingAlert)
	}

	if _, err := rt.ResolveBudgetAlert(ctx, "f065-continue", v.ID, checked.Revision, BudgetDecision{
		AlertID: alert.ID, Run: alert.Run, GrantEpoch: alert.GrantEpoch, PolicyRevision: alert.PolicyRevision,
		Action: runmodel.BudgetActionContinue,
	}); err != nil {
		t.Fatalf("continue: %v", err)
	}

	clock.advance(2 * time.Second)
	afterContinue, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterContinue.PendingAlert != nil {
		t.Fatalf("continue must dedup same evidence: %+v", afterContinue.PendingAlert)
	}
	if afterContinue.CallElapsed != 12*time.Second || afterContinue.IdleElapsed != 12*time.Second {
		t.Fatalf("continue must keep real call/idle projection, got %+v", afterContinue)
	}
	if recheck, err := rt.CheckBudget(ctx, v.ID); err != nil {
		t.Fatal(err)
	} else if recheck.Budget.PendingAlert != nil {
		t.Fatalf("continue must prevent immediate re-alert: %+v", recheck.Budget.PendingAlert)
	}

	clock.advance(9 * time.Second)
	recheck, err := rt.CheckBudget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	realert := recheck.Budget.PendingAlert
	if realert == nil || !alertHasTrigger(realert, budget.TriggerCallTimeout) {
		t.Fatalf("exceeding new threshold after continue must re-alert, got %+v", realert)
	}

	if _, err := rt.ResolveBudgetAlert(ctx, "f065-extend", v.ID, recheck.Revision, BudgetDecision{
		AlertID: realert.ID, Run: realert.Run, GrantEpoch: realert.GrantEpoch, PolicyRevision: realert.PolicyRevision,
		Action: runmodel.BudgetActionExtend,
		Policy: &runmodel.BudgetPolicy{Enabled: true, CallTimeout: time.Minute, IdleTimeout: time.Minute},
	}); err != nil {
		t.Fatalf("extend: %v", err)
	}
	clock.advance(2 * time.Second)
	afterExtend, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterExtend.PendingAlert != nil {
		t.Fatalf("extend must clear pending alert: %+v", afterExtend.PendingAlert)
	}
	if afterExtend.CallElapsed != 23*time.Second || afterExtend.IdleElapsed != 23*time.Second {
		t.Fatalf("extend must keep real call/idle projection, got %+v", afterExtend)
	}

	close(release)
	waitStage(t, rt, v.ID, StageSucceeded)
}

type f065BlockingVerifier struct {
	fakeVer
	entered chan struct{}
	release chan struct{}
}

func (v *f065BlockingVerifier) Check(ctx context.Context, spec runmodel.RunSpec, c runmodel.Candidate) (runmodel.VerificationResult, error) {
	v.entered <- struct{}{}
	<-v.release
	return v.fakeVer.Check(ctx, spec, c)
}

// TestBudgetTimingNextStepPromotionKeepsRealStepTiming 验证暂存策略在安全边界晋升时：
// 不重置当前步骤的真实计时，不继承旧 run/旧步骤起点，也不伪造新的进展。
func TestBudgetTimingNextStepPromotionKeepsRealStepTiming(t *testing.T) {
	ctx := context.Background()
	clock := newF065Clock()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			entered <- struct{}{}
			<-release
		},
	}
	ver := &f065BlockingVerifier{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}, entered: make(chan struct{}, 1), release: make(chan struct{})}
	var releaseEx, releaseVer sync.Once
	unblockEx := func() { releaseEx.Do(func() { close(release) }) }
	unblockVer := func() { releaseVer.Do(func() { close(ver.release) }) }
	defer unblockVer()
	rt := newUsageTestRuntime(t, ex, ver, stateDir(t), clock.now)

	v, err := rt.Submit(ctx, "f065-next-step-sub", budgetSpecWithModel(t.TempDir(), nil))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	<-entered
	waitStage(t, rt, v.ID, StageRunning)

	clock.advance(5 * time.Second)
	cur, err := rt.Get(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.UpdateBudgetPolicy(ctx, "f065-next-step-stage", v.ID, cur.Revision, BudgetPolicyUpdate{
		Bind:   runmodel.BudgetBindNextStep,
		Policy: runmodel.BudgetPolicy{Enabled: true, CallTimeout: 10 * time.Second, IdleTimeout: 10 * time.Second},
	}); err != nil {
		t.Fatalf("stage next-step policy: %v", err)
	}
	clock.advance(2 * time.Second)
	staged, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if staged.CallElapsed != 7*time.Second || staged.IdleElapsed != 7*time.Second || staged.CallScope != CallTimingScopeL2Call {
		t.Fatalf("staging next-step policy must not reset in-flight timing: %+v", staged)
	}

	unblockEx()
	<-ver.entered
	verifyStart := clock.now()
	clock.advance(3 * time.Second)
	promoted, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if promoted.PolicyRevision == 0 || promoted.NextPolicy != nil || promoted.Policy == nil || !promoted.Policy.Enabled {
		t.Fatalf("next-step policy must be promoted at verify boundary: %+v", promoted)
	}
	if promoted.CallElapsed != 3*time.Second || promoted.IdleElapsed != 3*time.Second ||
		promoted.CallScope != CallTimingScopeStep || promoted.CallPhase != "verify" {
		t.Fatalf("promotion must keep real verify-step timing, got %+v", promoted)
	}
	if promoted.PendingAlert != nil {
		t.Fatalf("promotion grace must not immediately alert: %+v", promoted.PendingAlert)
	}
	if !promoted.LastProgressAt.Equal(verifyStart) {
		t.Fatalf("promotion must not fabricate progress: want %v, got %v", verifyStart, promoted.LastProgressAt)
	}

	unblockVer()
	waitStage(t, rt, v.ID, StageSucceeded)
}

// TestBudgetTimingUsageReceiptIsRealProgressAfterPolicyReset 验证用量回执属于真实进展：
// 即使策略刚刚重置提醒基线，只读投影也必须按回执时刻计量无进展时长。
func TestBudgetTimingUsageReceiptIsRealProgressAfterPolicyReset(t *testing.T) {
	ctx := context.Background()
	clock := newF065Clock()
	obsCh := make(chan runmodel.Observer, 1)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			obsCh <- obs
			entered <- struct{}{}
			<-release
		},
	}
	rt := newUsageTestRuntime(t, ex, nil, stateDir(t), clock.now)

	v, err := rt.Submit(ctx, "f065-receipt-progress-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
		Enabled: true, MaxCumulative: time.Hour,
	}))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	obs := <-obsCh
	<-entered
	waitStage(t, rt, v.ID, StageRunning)

	clock.advance(5 * time.Second)
	cur, err := rt.Get(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 策略更新把提醒基线重置到 5s；随后到达的真实用量回执才是进展证据。
	if _, err := rt.UpdateBudgetPolicy(ctx, "f065-receipt-policy", v.ID, cur.Revision, BudgetPolicyUpdate{
		Bind:   runmodel.BudgetBindTask,
		Policy: runmodel.BudgetPolicy{Enabled: true, MaxCumulative: 2 * time.Hour},
	}); err != nil {
		t.Fatalf("update policy: %v", err)
	}
	if err := obs.Emit(runmodel.ProgressEvent{
		Run: runmodel.RunID(v.ActiveRun.Run), Kind: runmodel.EventUsage, At: clock.now(),
		Usage: &runmodel.UsageEvidence{
			Run: runmodel.RunID(v.ActiveRun.Run), Phase: UsagePhaseExecute, ReceiptID: "f065-receipt-1",
			Input: runmodel.ReceiptTokens(1000, "sdk"), Output: runmodel.ReceiptTokens(500, "sdk"), At: clock.now(),
		},
	}); err != nil {
		t.Fatalf("emit usage: %v", err)
	}

	clock.advance(3 * time.Second)
	bv, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bv.IdleElapsed != 3*time.Second {
		t.Fatalf("usage receipt must count as real progress after policy reset, idle=%v", bv.IdleElapsed)
	}
	if bv.CallElapsed != 8*time.Second || bv.CallScope != CallTimingScopeL2Call {
		t.Fatalf("usage receipt must not reset in-flight call timing: %+v", bv)
	}
	close(release)
	waitStage(t, rt, v.ID, StageSucceeded)
}
