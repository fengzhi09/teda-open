package taskruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/budget"
	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

func waitPendingBudgetAlert(t *testing.T, rt *Runtime, taskID string, requireBlocking bool) TaskView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, err := rt.Get(context.Background(), taskID)
		if err == nil && v.Budget != nil && v.Budget.PendingAlert != nil {
			if !requireBlocking || v.Budget.PendingAlert.Blocking {
				return v
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	v, _ := rt.Get(context.Background(), taskID)
	t.Fatalf("pending budget alert (blocking=%v) not observed for %s: stage=%s budget=%+v failure=%+v", requireBlocking, taskID, v.Stage, v.Budget, v.Failure)
	return v
}

func alertHasTrigger(a *BudgetAlertView, kind budget.TriggerKind) bool {
	if a == nil {
		return false
	}
	for _, tr := range a.Triggers {
		if tr.Kind == kind {
			return true
		}
	}
	return false
}

func budgetSpecWithModel(root string, pol *runmodel.BudgetPolicy) runmodel.TaskSpec {
	spec := testSpec(root)
	spec.Runtime.Model = "fixed-model-v1"
	spec.Runtime.CredentialEnvNames = []string{"TEDA_TEST_SECRET_KEY"}
	spec.Budget = pol
	return spec
}

// TestBudgetDefaultOptInNoExtraLimits 验证默认关闭不加额外步数、金额或时间限制，
// 仅在显式启用并选择具体阈值时生效。
func TestBudgetDefaultOptInNoExtraLimits(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "rcpt-huge-1",
				Input: runmodel.ReceiptTokens(50_000_000, "sdk"), Output: runmodel.ReceiptTokens(50_000_000, "sdk"),
				At: time.Now(),
			}
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		},
	}
	rt := newUsageTestRuntime(t, ex, nil, stateDir(t), time.Now)

	// 1. 不填 Budget（默认 nil）
	v1, err := rt.Submit(ctx, "def-1", budgetSpecWithModel(ws, nil))
	if err != nil {
		t.Fatalf("submit default: %v", err)
	}
	done1 := waitStage(t, rt, v1.ID, StageSucceeded)
	if done1.Budget != nil {
		t.Fatalf("default task without budget must keep TaskView.Budget nil, got %+v", done1.Budget)
	}

	// 2. 显式 Enabled=false：即使填写了很低限额也不触发
	v2, err := rt.Submit(ctx, "def-2", budgetSpecWithModel(ws, &runmodel.BudgetPolicy{
		Enabled: false, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1,
	}))
	if err != nil {
		t.Fatalf("submit disabled: %v", err)
	}
	done2 := waitStage(t, rt, v2.ID, StageSucceeded)
	if done2.Budget == nil || done2.Budget.PendingAlert != nil || len(done2.Budget.AlertHistory) != 0 {
		t.Fatalf("disabled budget must never alert: %+v", done2.Budget)
	}

	// 3. Enabled=true 但未勾选任何费用或时间项：不强加默认限制
	v3, err := rt.Submit(ctx, "def-3", budgetSpecWithModel(ws, &runmodel.BudgetPolicy{Enabled: true}))
	if err != nil {
		t.Fatalf("submit empty enabled: %v", err)
	}
	done3 := waitStage(t, rt, v3.ID, StageSucceeded)
	if done3.Budget == nil || done3.Budget.PendingAlert != nil || len(done3.Budget.AlertHistory) != 0 {
		t.Fatalf("enabled budget without limits must not impose defaults: %+v", done3.Budget)
	}
}

// hangingExecutor 模拟忽略 ctx.Done() 的卡死执行器，用于验证“禁止把超时当作已停”。
type hangingExecutor struct {
	mu             sync.Mutex
	execs          int
	stops          int
	reconciles     int
	release        chan struct{}
	stopConfirmed  atomic.Bool
	reconcileState atomic.Value // runmodel.ObservedState
	onExecute      func(runmodel.RunSpec, runmodel.Observer)
}

func (h *hangingExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	h.mu.Lock()
	h.execs++
	h.mu.Unlock()
	if h.onExecute != nil {
		h.onExecute(spec, obs)
	}
	// 故意忽略 ctx.Done()，只等待测试显式释放
	<-h.release
	return runmodel.ExecutionOutcome{
		Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)},
		Status:   runmodel.StatusStopped,
	}, nil
}

func (h *hangingExecutor) Stop(ctx context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	h.mu.Lock()
	h.stops++
	h.mu.Unlock()
	return runmodel.StopReceipt{Identity: id, Stopped: h.stopConfirmed.Load(), Reason: "hanging-fake", At: time.Now()}, nil
}

func (h *hangingExecutor) Reconcile(ctx context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	h.mu.Lock()
	h.reconciles++
	h.mu.Unlock()
	st, _ := h.reconcileState.Load().(runmodel.ObservedState)
	if st == "" {
		st = runmodel.ObservedRunning
	}
	return runmodel.Observation{Identity: id, State: st, At: time.Now()}, nil
}

type fakePlanBudgetExecutor struct {
	mu          sync.Mutex
	planCalls   int
	implCalls   int
	planBlock   chan struct{}
	planStarted chan struct{}
	onPlan      func(runmodel.RunSpec, runmodel.Observer)
	onImpl      func(runmodel.RunSpec, runmodel.Observer)
	planJSON    string
}

func (f *fakePlanBudgetExecutor) ExecutePlan(ctx context.Context, spec runmodel.RunSpec, _, _ string, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	f.mu.Lock()
	f.planCalls++
	f.mu.Unlock()
	if f.planStarted != nil {
		select {
		case f.planStarted <- struct{}{}:
		default:
		}
	}
	if f.onPlan != nil {
		f.onPlan(spec, obs)
	}
	if f.planBlock != nil {
		select {
		case <-f.planBlock:
		case <-ctx.Done():
			return runmodel.ExecutionOutcome{
				Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)},
				Status:   runmodel.StatusStopped,
			}, nil
		}
	}
	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: f.planJSON, At: time.Now()})
	return runmodel.ExecutionOutcome{
		Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)},
		Status:    runmodel.StatusClaimedComplete,
		EndReason: "end_turn",
	}, nil
}

func (f *fakePlanBudgetExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	f.mu.Lock()
	f.implCalls++
	f.mu.Unlock()
	if f.onImpl != nil {
		f.onImpl(spec, obs)
	}
	_ = os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte("export const low = true;\n"), 0o600)
	return runmodel.ExecutionOutcome{
		Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)},
		Status:    runmodel.StatusClaimedComplete,
		EndReason: "end_turn",
	}, nil
}

func (f *fakePlanBudgetExecutor) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, Reason: "fake", At: time.Now()}, nil
}

func (f *fakePlanBudgetExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated, At: time.Now()}, nil
}

type sopBudgetPrep struct{ root string }

func (p sopBudgetPrep) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	td := filepath.Join(p.root, string(spec.Run))
	src := filepath.Join(td, "source")
	ws := filepath.Join(td, "workspace")
	for _, d := range []string{src, ws} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return runmodel.Preparation{}, err
		}
		if err := os.WriteFile(filepath.Join(d, "stock.js"), []byte("export const low = false;\n"), 0o600); err != nil {
			return runmodel.Preparation{}, err
		}
	}
	return runmodel.Preparation{TaskDir: td, Workspace: ws, Baseline: "base-sop-1"}, nil
}

type sopBudgetVer struct{}

func (sopBudgetVer) Freeze(_ context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	baseFiles := map[string]string{"stock.js": "export const low = false;\n"}
	candBytes, err := os.ReadFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"))
	if err != nil {
		return runmodel.Candidate{}, err
	}
	candFiles := map[string]string{"stock.js": string(candBytes)}
	baseSnap, err := codingsop.BuildBaselineSnapshot(spec.Spec.Workspace.Root, baseFiles)
	if err != nil {
		return runmodel.Candidate{}, err
	}
	patchArt, err := codingsop.DefaultFreeze(context.Background(), codingsop.FreezeRequest{
		RunID:      string(spec.Run),
		ReleaseRef: defaultCodingReleaseRef,
		Goal: codingsop.GoalBrief{
			GoalRevision: spec.Spec.CodingSOP.GoalRevision,
			Title:        spec.Spec.Goal,
			Behavior:     spec.Spec.Goal,
			AllowedPaths: []string{"stock.js"},
		},
		Baseline:  baseSnap,
		Candidate: candFiles,
		SelfTest:  codingsop.SelfTestReport{Passed: true, Summary: "ok"},
		Grant: codingsop.ChangeGrant{
			GrantID:      "g-fake",
			RunID:        string(spec.Run),
			GoalRevision: spec.Spec.CodingSOP.GoalRevision,
			WorkspaceRef: spec.Spec.Workspace.Root,
			AllowedPaths: []string{"stock.js"},
		},
		Verifier: codingsop.VerifierRef{ID: spec.Spec.Verification.Ref, Version: spec.Spec.Verification.Digest, Trusted: true},
	})
	if err != nil {
		return runmodel.Candidate{}, err
	}
	return runmodel.Candidate{
		ID:             runmodel.ArtifactID("cand-" + string(spec.Run)),
		Task:           spec.Task,
		Run:            spec.Run,
		Baseline:       spec.Baseline,
		BaselineDigest: baseSnap.Digest,
		TreeDigest:     patchArt.ArtifactDigest,
		PatchDigest:    patchArt.PatchDigest,
	}, nil
}

func (sopBudgetVer) Check(_ context.Context, spec runmodel.RunSpec, c runmodel.Candidate) (runmodel.VerificationResult, error) {
	return runmodel.VerificationResult{
		Candidate:      c.ID,
		Run:            c.Run,
		VerifierDigest: spec.Spec.Verification.Digest,
		Verdict:        runmodel.VerdictVerified,
		Report:         "report/ok",
	}, nil
}

// TestBudgetCodingSOPStepBoundaryAndNeverAutoAnswersApproval 验证多步 Coding SOP DAG 中：
// 1) 在 plan 阶段暂存 next_step 策略不在当前步骤中途触发，而在下一个安全步骤边界激活并停发下游；
// 2) 确认预算继续绝不代答业务 approve 权限审批，approve 仍需独立经由 Runtime.Respond 确认；
// 3) Respond 与 ResolveBudgetAlert 严格隔离，不能互相冒充。
func TestBudgetCodingSOPStepBoundaryAndNeverAutoAnswersApproval(t *testing.T) {
	ctx := context.Background()
	planJSON := `{"prompt_version":"coding.plan@1","summary":"update stock flag","target_files":["stock.js"],"steps":[{"id":"s1","summary":"set low=true","target_files":["stock.js"],"verification":"unit test"}]}`
	planBlock := make(chan struct{})
	planStarted := make(chan struct{}, 1)
	ex := &fakePlanBudgetExecutor{
		planJSON:    planJSON,
		planBlock:   planBlock,
		planStarted: planStarted,
		onPlan: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: UsagePhasePlan, ReceiptID: "sop-plan-1",
				Input: runmodel.ReceiptTokens(1_500_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), // 1.5 CNY
				At: time.Now(),
			}
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		},
		onImpl: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: UsagePhaseImplement, ReceiptID: "sop-impl-1",
				Input: runmodel.ReceiptTokens(300_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), // +0.3 CNY -> 总计 1.8 CNY > 已确认 1.5 CNY
				At: time.Now(),
			}
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		},
	}

	rt, err := New(Config{
		Dir:               stateDir(t),
		Executor:          ex,
		Preparer:          sopBudgetPrep{root: t.TempDir()},
		Verifier:          sopBudgetVer{},
		PermissionTimeout: 5 * time.Second,
		StopGrace:         time.Second,
		VerifyTimeout:     2 * time.Second,
		ResolvePricing:    func(runmodel.RunSpec) (UsagePricing, error) { return testPriceRevision(), nil },
		CodingSOP: &CodingSOPConfig{
			CheckBaseline: func(_ context.Context, _ runmodel.RunSpec, _ codingsop.BaselineSnapshot, _ codingsop.ChangeGrant) (codingsop.BaselineEvidence, error) {
				return codingsop.BaselineEvidence{Status: codingsop.BaselineFailedAsExpected, FailureMatch: true, Summary: "reproduced"}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)

	spec := budgetSpecWithModel(t.TempDir(), nil)
	spec.CodingSOP = &runmodel.CodingSOPSpec{
		Enabled:      true,
		GoalID:       "goal-sop-budget",
		GoalRevision: "goal-sop-budget-r1",
		AllowedPaths: []string{"stock.js"},
	}

	v, err := rt.Submit(ctx, "sop-sub-1", spec)
	if err != nil {
		t.Fatalf("submit sop: %v", err)
	}
	<-planStarted

	// 在 plan 在途期间配置绑定到“下一个步骤”的预算策略（阈值 1.0 CNY < plan 已花 1.5 CNY）
	staged, err := rt.UpdateBudgetPolicy(ctx, "sop-next-step", v.ID, v.Revision, BudgetPolicyUpdate{
		Bind:      runmodel.BudgetBindNextStep,
		TargetRun: v.ActiveRun.Run,
		Policy: runmodel.BudgetPolicy{
			Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000,
		},
	})
	if err != nil {
		t.Fatalf("stage next_step policy: %v", err)
	}
	// 暂存策略在当前 plan 未结束时不立即触发提醒
	if staged.Budget.PendingAlert != nil || staged.Budget.NextPolicy == nil {
		t.Fatalf("next_step policy must stay staged during in-flight plan: %+v", staged.Budget)
	}

	// 放行 plan 结束 -> 下一个安全步骤边界（approve 之前）激活策略并命中 1.5 > 1.0 CNY，立即停止新派发
	close(planBlock)
	blocked := waitPendingBudgetAlert(t, rt, v.ID, true)
	alert := blocked.Budget.PendingAlert
	if alert.Step != "approve" {
		t.Fatalf("want budget gate before approve node, got step=%q", alert.Step)
	}
	if blocked.Budget.NextPolicy != nil || blocked.Budget.PolicyRevision != 1 {
		t.Fatalf("next_step policy should have promoted to active rev 1: %+v", blocked.Budget)
	}
	// approve 与 implement 均尚未进入执行或派发
	if len(blocked.Pending) != 0 {
		t.Fatalf("approve permission must not open while blocked at budget gate: %+v", blocked.Pending)
	}
	ex.mu.Lock()
	implBefore := ex.implCalls
	ex.mu.Unlock()
	if implBefore != 0 {
		t.Fatalf("implement must not be dispatched before budget decision, calls=%d", implBefore)
	}
	// 节点投影不能把尚未开始的 approve 伪标为 running
	if blocked.CodingSOP != nil {
		for _, n := range blocked.CodingSOP.Nodes {
			if n.ID == "approve" && n.Status == codingsop.NodeStatusRunning {
				t.Fatalf("blocked approve node must not be falsely shown as running: %+v", n)
			}
		}
	}

	// 交叉隔离检验：不能用业务 Respond 去解预算提醒
	if _, err := rt.Respond(ctx, "wrong-channel-1", v.ID, blocked.Revision, runmodel.PermissionDecision{
		Run: alert.Run, GrantEpoch: alert.GrantEpoch, Command: runmodel.CommandID(alert.ID), Allow: true,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Respond must not resolve budget alert, got %v", err)
	}

	// 确认预算继续 -> 进入 approve，但绝不代答业务审批！
	contView, err := rt.ResolveBudgetAlert(ctx, "sop-cont-1", v.ID, blocked.Revision, BudgetDecision{
		AlertID: alert.ID, Run: alert.Run, GrantEpoch: alert.GrantEpoch, PolicyRevision: alert.PolicyRevision,
		Action: runmodel.BudgetActionContinue,
	})
	if err != nil {
		t.Fatalf("continue sop budget: %v", err)
	}

	// 等待业务 approve 权限请求出现，且在人工回复之前 implement 仍不得启动
	var permView TaskView
	dlWait := time.Now().Add(3 * time.Second)
	for time.Now().Before(dlWait) {
		permView, _ = rt.Get(ctx, v.ID)
		if len(permView.Pending) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(permView.Pending) != 1 || !strings.HasPrefix(permView.Pending[0].Ref, "codingsop-approve-") {
		t.Fatalf("budget continue must NEVER auto-answer coding sop approval, pending=%+v", permView.Pending)
	}
	ex.mu.Lock()
	implDuringApprove := ex.implCalls
	ex.mu.Unlock()
	if implDuringApprove != 0 {
		t.Fatalf("implement must wait for explicit business approval, calls=%d", implDuringApprove)
	}

	// 人工独立审批 approve -> 执行 implement（+0.3 CNY，累计 1.8 CNY > 确认基线 1.5 CNY）-> 在 freeze 边界再次提醒，延长后完成三项验收
	p := permView.Pending[0]
	if _, err := rt.Respond(ctx, "sop-approve-1", v.ID, contView.Revision, runmodel.PermissionDecision{
		Run: p.Run, GrantEpoch: p.GrantEpoch, Command: runmodel.CommandID(p.Ref), Allow: true,
	}); err != nil {
		t.Fatalf("respond business approval: %v", err)
	}
	blockedFreeze := waitPendingBudgetAlert(t, rt, v.ID, true)
	aFreeze := blockedFreeze.Budget.PendingAlert
	if aFreeze.Step != "freeze" || !alertHasTrigger(aFreeze, budget.TriggerCostExceeded) {
		t.Fatalf("implement new cost should trigger second gate before freeze, got %+v", aFreeze)
	}
	if _, err := rt.ResolveBudgetAlert(ctx, "sop-extend-freeze", v.ID, blockedFreeze.Revision, BudgetDecision{
		AlertID: aFreeze.ID, Run: aFreeze.Run, GrantEpoch: aFreeze.GrantEpoch, PolicyRevision: aFreeze.PolicyRevision,
		Action: runmodel.BudgetActionExtend,
		Policy: &runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 5_000_000},
	}); err != nil {
		t.Fatalf("extend before freeze: %v", err)
	}
	done := waitStage(t, rt, v.ID, StageSucceeded)
	if done.CodingSOP == nil || !done.CodingSOP.Deliverable {
		t.Fatalf("want deliverable sop completion, got %+v", done.CodingSOP)
	}
}

// TestBudgetScopeBindingRunVsNextStepOnlyAffectsSelectedPolicy 验证“绑定同一运行”与“绑定下一个步骤”的生命周期隔离：
// run 绑定拒绝旧运行且运行结束后自动失效，不泄漏到 Retry；next_step 在暂停/终态配置不自动启动新运行。
func TestBudgetScopeBindingRunVsNextStepOnlyAffectsSelectedPolicy(t *testing.T) {
	ctx := context.Background()
	release1 := make(chan struct{})
	emitted1 := make(chan struct{}, 1)
	ex := &fakeExecutor{
		stopOK: true,
		block:  release1,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "scope-" + string(spec.Run),
				Input: runmodel.ReceiptTokens(2_000_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), // 2 CNY
				At: time.Now(),
			}
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
			select {
			case emitted1 <- struct{}{}:
			default:
			}
		},
	}
	rt := newUsageTestRuntime(t, ex, &fakeCkpt{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}}, stateDir(t), time.Now)

	v, err := rt.Submit(ctx, "scope-sub-1", budgetSpecWithModel(t.TempDir(), nil))
	if err != nil {
		t.Fatal(err)
	}
	running := waitStage(t, rt, v.ID, StageRunning)
	<-emitted1
	run1 := running.ActiveRun.Run

	// 1. 绑定错误 TargetRun 被拒绝
	if _, err := rt.UpdateBudgetPolicy(ctx, "bind-wrong-run", v.ID, running.Revision, BudgetPolicyUpdate{
		Bind:      runmodel.BudgetBindRun,
		TargetRun: "r-0000000000000000",
		Policy:    runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000},
	}); !errors.Is(err, ErrRevision) {
		t.Fatalf("wrong target_run must return ErrRevision, got %v", err)
	}

	// 2. 绑定同一活跃 Run 1 -> 已花 2 CNY > 1 CNY，立刻记录提醒；Run 1 暂停后该 run 绑定策略自动失效，不泄漏到 Resume/Retry
	u1, err := rt.UpdateBudgetPolicy(ctx, "bind-run-1", v.ID, running.Revision, BudgetPolicyUpdate{
		Bind:      runmodel.BudgetBindRun,
		TargetRun: run1,
		Policy:    runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000},
	})
	if err != nil {
		t.Fatalf("bind run1: %v", err)
	}
	if u1.Budget == nil || u1.Budget.PolicyScope != runmodel.BudgetBindRun || u1.Budget.BoundRun != run1 || u1.Budget.PendingAlert == nil {
		t.Fatalf("expected active run-bound alert on run1: %+v", u1.Budget)
	}
	// 暂停 Run 1
	if _, err := rt.Pause(ctx, "scope-pause-1", v.ID, u1.Revision); err != nil {
		t.Fatal(err)
	}
	close(release1)
	paused := waitStage(t, rt, v.ID, StagePaused)
	if paused.Budget.Policy != nil || paused.Budget.BoundRun != "" {
		t.Fatalf("run-bound policy must expire when run1 ends: %+v", paused.Budget)
	}

	// 3. 在暂停态不能创建 run 绑定策略
	if _, err := rt.UpdateBudgetPolicy(ctx, "bind-paused-run", v.ID, paused.Revision, BudgetPolicyUpdate{
		Bind:      runmodel.BudgetBindRun,
		TargetRun: run1,
		Policy:    runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000},
	}); !errors.Is(err, ErrStage) {
		t.Fatalf("run-bound policy on paused task must fail with ErrStage, got %v", err)
	}

	// 4. Resume 启动 Run 2：因为 Run 1 的 run-bound 策略已失效，Run 2 无旧限制直接完成！
	ex.block = nil
	if _, err := rt.Resume(ctx, "scope-resume-2", v.ID, paused.Revision); err != nil {
		t.Fatal(err)
	}
	done2 := waitStage(t, rt, v.ID, StageSucceeded)
	if done2.Budget.PendingAlert != nil {
		t.Fatalf("run2 must not inherit expired run1 policy: %+v", done2.Budget)
	}

	// 5. 在终态配置 next_step 策略：绝不自动启动新运行，等到显式 Retry 时在 Execute 前生效并拦截（已累计 4 CNY > 3 CNY）
	staged, err := rt.UpdateBudgetPolicy(ctx, "stage-term-next", v.ID, done2.Revision, BudgetPolicyUpdate{
		Bind:   runmodel.BudgetBindNextStep,
		Policy: runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 3_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if staged.Stage != StageSucceeded || staged.ActiveRun != nil {
		t.Fatalf("staging next_step policy on terminal task must not launch run: %s", staged.Stage)
	}
	execBefore, _ := ex.counts()
	if _, err := rt.Retry(ctx, "scope-retry-3", v.ID, staged.Revision); err != nil {
		t.Fatal(err)
	}
	blocked3 := waitPendingBudgetAlert(t, rt, v.ID, true)
	execAfter, _ := ex.counts()
	if execAfter != execBefore {
		t.Fatalf("next_step policy must stop Run 3 BEFORE calling Execute: before=%d after=%d", execBefore, execAfter)
	}
	if _, err := rt.Cancel(ctx, "scope-cancel-3", v.ID, blocked3.Revision); err != nil {
		t.Fatal(err)
	}
	waitStage(t, rt, v.ID, StageCanceled)
}

// TestBudgetConcurrencyStaleCommandsIdempotencyAndStopPriority 验证并发竞争决定、
// 过时命令、同命令幂等与冲突、停止优先、及持久化失败绝不误放行。
func TestBudgetConcurrencyStaleCommandsIdempotencyAndStopPriority(t *testing.T) {
	ctx := context.Background()
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "conc-1",
				Input: runmodel.ReceiptTokens(2_000_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), At: time.Now(),
			}
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		},
	}
	rt := newUsageTestRuntime(t, ex, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t), time.Now)
	v, err := rt.Submit(ctx, "conc-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
		Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000,
	}))
	if err != nil {
		t.Fatal(err)
	}
	blocked := waitPendingBudgetAlert(t, rt, v.ID, true)
	alert := blocked.Budget.PendingAlert

	// 1. 过时参数全部拒绝
	badDecisions := []struct {
		name string
		rev  uint64
		dec  BudgetDecision
		want error
	}{
		{"stale revision", blocked.Revision + 9, BudgetDecision{AlertID: alert.ID, Run: alert.Run, GrantEpoch: alert.GrantEpoch, Action: runmodel.BudgetActionContinue}, ErrRevision},
		{"wrong alert id", blocked.Revision, BudgetDecision{AlertID: "ba-0000000000000000", Run: alert.Run, GrantEpoch: alert.GrantEpoch, Action: runmodel.BudgetActionContinue}, ErrRevision},
		{"wrong run", blocked.Revision, BudgetDecision{AlertID: alert.ID, Run: "r-0000000000000000", GrantEpoch: alert.GrantEpoch, Action: runmodel.BudgetActionContinue}, ErrRevision},
		{"wrong grant epoch", blocked.Revision, BudgetDecision{AlertID: alert.ID, Run: alert.Run, GrantEpoch: alert.GrantEpoch + 1, Action: runmodel.BudgetActionContinue}, ErrRevision},
		{"wrong policy rev", blocked.Revision, BudgetDecision{AlertID: alert.ID, Run: alert.Run, GrantEpoch: alert.GrantEpoch, PolicyRevision: alert.PolicyRevision + 1, Action: runmodel.BudgetActionContinue}, ErrRevision},
	}
	for i, tc := range badDecisions {
		_, err := rt.ResolveBudgetAlert(ctx, "bad-dec-"+string(rune('a'+i)), v.ID, tc.rev, tc.dec)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: want %v, got %v", tc.name, tc.want, err)
		}
	}

	// 2. 待处理提醒期间，不能用任务级 UpdateBudgetPolicy 偷偷覆盖策略
	if _, err := rt.UpdateBudgetPolicy(ctx, "overwrite-active", v.ID, blocked.Revision, BudgetPolicyUpdate{
		Bind:   runmodel.BudgetBindTask,
		Policy: runmodel.BudgetPolicy{Enabled: false},
	}); !errors.Is(err, ErrStage) {
		t.Fatalf("overwriting active policy while alert pending must return ErrStage, got %v", err)
	}

	// 3. 并发竞争：同一 expectedRevision 下同时提交 Continue 与 Stop -> 恰有一个成功，另一个 ErrRevision
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, errs[0] = rt.ResolveBudgetAlert(ctx, "race-cont", v.ID, blocked.Revision, BudgetDecision{
			AlertID: alert.ID, Run: alert.Run, GrantEpoch: alert.GrantEpoch, Action: runmodel.BudgetActionContinue,
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[1] = rt.ResolveBudgetAlert(ctx, "race-stop", v.ID, blocked.Revision, BudgetDecision{
			AlertID: alert.ID, Run: alert.Run, GrantEpoch: alert.GrantEpoch, Action: runmodel.BudgetActionStop,
		})
	}()
	close(start)
	wg.Wait()

	okCount, revMismatch := 0, 0
	for _, e := range errs {
		switch {
		case e == nil:
			okCount++
		case errors.Is(e, ErrRevision):
			revMismatch++
		default:
			t.Fatalf("unexpected concurrent error: %v", e)
		}
	}
	if okCount != 1 || revMismatch != 1 {
		t.Fatalf("want exactly 1 winner and 1 ErrRevision, got errs=%v", errs)
	}

	// 4. 胜出命令用不同参数重放 -> ErrConflict
	winnerCmd := "race-cont"
	if errs[1] == nil {
		winnerCmd = "race-stop"
	}
	if _, err := rt.ResolveBudgetAlert(ctx, winnerCmd, v.ID, blocked.Revision, BudgetDecision{
		AlertID: alert.ID, Run: alert.Run, GrantEpoch: alert.GrantEpoch, Action: runmodel.BudgetActionExtend,
		Policy: &runmodel.BudgetPolicy{Enabled: false},
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("reusing command_id with different args must return ErrConflict, got %v", err)
	}
	waitTerminal(t, rt, v.ID)

	// 5. 停止优先 + 持久化失败绝不误唤醒
	t.Run("direct cancel supersedes alert and persist failure never unblocks", func(t *testing.T) {
		dir := stateDir(t)
		ver := &fakeVer{verdict: runmodel.VerdictVerified}
		rt2 := newUsageTestRuntime(t, ex, ver, dir, time.Now)
		v2, err := rt2.Submit(ctx, "pf-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
			Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000,
		}))
		if err != nil {
			t.Fatal(err)
		}
		b2 := waitPendingBudgetAlert(t, rt2, v2.ID, true)
		a2 := b2.Budget.PendingAlert

		// 制造 state.json.tmp 同名目录使 persist 失败
		tmp := filepath.Join(dir, stateFile+".tmp")
		if err := os.Mkdir(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := rt2.ResolveBudgetAlert(ctx, "pf-cont", v2.ID, b2.Revision, BudgetDecision{
			AlertID: a2.ID, Run: a2.Run, GrantEpoch: a2.GrantEpoch, Action: runmodel.BudgetActionContinue,
		}); err == nil {
			t.Fatal("expected persist failure")
		}
		time.Sleep(40 * time.Millisecond)
		if ver.calls != 0 {
			t.Fatalf("persist failure must NEVER wake budget gate, ver calls=%d", ver.calls)
		}
		_ = os.Remove(tmp)

		// 直接 Cancel 优先于待处理预算提醒，立即解除阻塞并收敛为 canceled
		if _, err := rt2.Cancel(ctx, "pf-cancel", v2.ID, b2.Revision); err != nil {
			t.Fatalf("direct cancel during budget alert: %v", err)
		}
		done := waitStage(t, rt2, v2.ID, StageCanceled)
		if ver.calls != 0 || done.Budget.PendingAlert != nil || done.Budget.AlertHistory[0].Status != BudgetAlertStopped {
			t.Fatalf("cancel must supersede pending alert without running verifier: ver=%d budget=%+v", ver.calls, done.Budget)
		}
	})
}

// TestBudgetRestartValidationIdempotencyAndNoCredentialLeak 验证跨重启对账不自动重派、
// 旧提醒失效拒绝旧回执、已提交命令跨重启幂等、任务策略与账本留存、损坏状态拒载以及绝不持久化凭据。
func TestBudgetRestartValidationIdempotencyAndNoCredentialLeak(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TEDA_TEST_SECRET_KEY", "SUPER_SECRET_CREDENTIAL_DO_NOT_LOG_999")

	dir := stateDir(t)
	ex1 := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "rst-1",
				Input: runmodel.ReceiptTokens(2_000_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), At: time.Now(),
			}
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		},
	}
	rt1 := newUsageTestRuntime(t, ex1, &fakeVer{verdict: runmodel.VerdictVerified}, dir, time.Now)
	v, err := rt1.Submit(ctx, "rst-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
		Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000,
	}))
	if err != nil {
		t.Fatal(err)
	}
	blocked := waitPendingBudgetAlert(t, rt1, v.ID, true)
	oldAlert := blocked.Budget.PendingAlert

	// 在等待提醒期间提交一条 next_step 策略更新（验证跨重启幂等与留存）
	nextPolUpdate := BudgetPolicyUpdate{
		Bind:   runmodel.BudgetBindNextStep,
		Policy: runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_500_000},
	}
	updated, err := rt1.UpdateBudgetPolicy(ctx, "rst-pol-cmd", v.ID, blocked.Revision, nextPolUpdate)
	if err != nil {
		t.Fatal(err)
	}

	// 读取磁盘 state.json 备份，模拟在阻塞于待处理提醒时进程突然崩溃（跳过优雅 Close）
	crashBytes, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	// 确认凭据值未进入 state.json
	if strings.Contains(string(crashBytes), "SUPER_SECRET_CREDENTIAL_DO_NOT_LOG_999") {
		t.Fatal("credential value leaked into persisted state.json")
	}
	// 先正常关闭 rt1 释放文件锁，再写回崩溃瞬间快照以模拟硬重启
	if err := rt1.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFile), crashBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 重启新实例：必须对账清理残留 run，将旧提醒标为 interrupted，且不自动重派模型
	ex2 := &fakeExecutor{
		stopOK:    true,
		reconcile: runmodel.ObservedTerminated,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "rst-2",
				Input: runmodel.ReceiptTokens(500_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), // +0.5 CNY，总计 2.5 CNY <= 5.0 CNY
				At: time.Now(),
			}
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		},
	}
	rt2 := newUsageTestRuntime(t, ex2, &fakeVer{verdict: runmodel.VerdictVerified}, dir, time.Now)

	recovered := waitStage(t, rt2, v.ID, StageFailed)
	if recovered.Failure == nil || recovered.Failure.Kind != FailureInterrupted {
		t.Fatalf("want failed/interrupted after restart reconcile, got %+v", recovered.Failure)
	}
	if execs, _ := ex2.counts(); execs != 0 {
		t.Fatalf("restart must never auto-dispatch executor, execs=%d", execs)
	}
	if recovered.Budget == nil || recovered.Budget.PendingAlert != nil {
		t.Fatalf("pending alert from crashed run must be closed on restart: %+v", recovered.Budget)
	}
	if len(recovered.Budget.AlertHistory) != 1 || recovered.Budget.AlertHistory[0].Status != BudgetAlertInterrupted {
		t.Fatalf("want interrupted alert in history, got %+v", recovered.Budget.AlertHistory)
	}
	if recovered.Budget.NextPolicy == nil || recovered.Budget.NextPolicy.CostLimitMicros != 1_500_000 {
		t.Fatalf("staged next_step policy must survive restart: %+v", recovered.Budget)
	}

	// 1. 跨重启重放已提交的 UpdateBudgetPolicy 命令 -> 幂等返回当前视图
	replayed, err := rt2.UpdateBudgetPolicy(ctx, "rst-pol-cmd", v.ID, blocked.Revision, nextPolUpdate)
	if err != nil || replayed.ID != v.ID || replayed.Revision != updated.Revision {
		t.Fatalf("replaying committed pre-restart command must stay idempotent: err=%v view=%+v", err, replayed)
	}
	// 2. 跨重启提交崩溃前旧提醒的 ResolveBudgetAlert -> 必须拒绝
	if _, err := rt2.ResolveBudgetAlert(ctx, "rst-stale-resolve", v.ID, recovered.Revision, BudgetDecision{
		AlertID: oldAlert.ID, Run: oldAlert.Run, GrantEpoch: oldAlert.GrantEpoch, Action: runmodel.BudgetActionContinue,
	}); !errors.Is(err, ErrStage) {
		t.Fatalf("stale pre-restart budget decision must be rejected, got %v", err)
	}

	// 3. 重启后显式 Retry -> Run 2 在派发 Execute 前激活 next_step 策略（1.5 CNY），因重启前已消耗 2.0 CNY -> 立即拦截！
	if _, err := rt2.Retry(ctx, "rst-retry-2", v.ID, recovered.Revision); err != nil {
		t.Fatalf("retry after restart: %v", err)
	}
	blocked2 := waitPendingBudgetAlert(t, rt2, v.ID, true)
	if execs, _ := ex2.counts(); execs != 0 {
		t.Fatalf("retry must stop BEFORE Execute when cumulative pre-restart cost exceeds policy, execs=%d", execs)
	}
	if _, err := rt2.ResolveBudgetAlert(ctx, "rst-extend-2", v.ID, blocked2.Revision, BudgetDecision{
		AlertID: blocked2.Budget.PendingAlert.ID, Run: blocked2.Budget.PendingAlert.Run,
		GrantEpoch: blocked2.Budget.PendingAlert.GrantEpoch, Action: runmodel.BudgetActionExtend,
		Policy: &runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 5_000_000},
	}); err != nil {
		t.Fatalf("extend after restart retry: %v", err)
	}
	waitStage(t, rt2, v.ID, StageSucceeded)

	// 检查事件流也不含凭据
	page, err := rt2.Events(ctx, v.ID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range page.Events {
		if strings.Contains(ev.Text, "SUPER_SECRET_CREDENTIAL_DO_NOT_LOG_999") {
			t.Fatalf("credential leaked into event: %+v", ev)
		}
	}

	// 4. 篡改 state.json 中的预算字段必须被 loadState 拒绝（ErrCorrupt）
	if err := rt2.Close(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	var stMap map[string]any
	if err := json.Unmarshal(raw, &stMap); err != nil {
		t.Fatal(err)
	}
	tasks := stMap["tasks"].(map[string]any)
	taskObj := tasks[v.ID].(map[string]any)
	taskObj["budget"].(map[string]any)["pending"] = map[string]any{
		"id": "ba-0123456789abcdef", "status": "pending",
		"triggers": []map[string]any{{"kind": "cost_exceeded", "category": "cost", "summary": "tampered"}},
	}
	tampered, _ := json.Marshal(stMap)
	if err := os.WriteFile(filepath.Join(dir, stateFile), tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Dir: dir, Executor: ex2, Preparer: fakePrep{root: t.TempDir()}, Verifier: &fakeVer{verdict: runmodel.VerdictVerified}}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered pending alert on terminal task must fail with ErrCorrupt, got %v", err)
	}
}

type blockingCheckVer struct {
	fakeVer
	checkEntered chan struct{}
	checkRelease chan struct{}
	ignoreCtx    bool
}

func (v *blockingCheckVer) Check(ctx context.Context, spec runmodel.RunSpec, c runmodel.Candidate) (runmodel.VerificationResult, error) {
	if v.checkEntered != nil {
		select {
		case v.checkEntered <- struct{}{}:
		default:
		}
	}
	if v.ignoreCtx {
		<-v.checkRelease
		return runmodel.VerificationResult{Candidate: c.ID, Run: c.Run, VerifierDigest: spec.Spec.Verification.Digest, Verdict: runmodel.VerdictVerified}, nil
	}
	select {
	case <-ctx.Done():
		return runmodel.VerificationResult{}, ctx.Err()
	case <-v.checkRelease:
		return runmodel.VerificationResult{Candidate: c.ID, Run: c.Run, VerifierDigest: spec.Spec.Verification.Digest, Verdict: runmodel.VerdictVerified}, nil
	}
}

type hangingPlanExecutor struct {
	mu             sync.Mutex
	planCalls      int
	implCalls      int
	entered        chan struct{}
	release        chan struct{}
	stopConfirmed  atomic.Bool
	reconcileState atomic.Value
}

func (h *hangingPlanExecutor) ExecutePlan(_ context.Context, spec runmodel.RunSpec, _, _ string, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	h.mu.Lock()
	h.planCalls++
	h.mu.Unlock()
	if h.entered != nil {
		select {
		case h.entered <- struct{}{}:
		default:
		}
	}
	<-h.release
	return runmodel.ExecutionOutcome{
		Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)},
		Status:   runmodel.StatusStopped,
	}, nil
}

func (h *hangingPlanExecutor) Execute(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	h.mu.Lock()
	h.implCalls++
	h.mu.Unlock()
	return runmodel.ExecutionOutcome{
		Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)},
		Status:   runmodel.StatusClaimedComplete,
	}, nil
}

func (h *hangingPlanExecutor) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: h.stopConfirmed.Load(), Reason: "hanging-plan", At: time.Now()}, nil
}

func (h *hangingPlanExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	st, _ := h.reconcileState.Load().(runmodel.ObservedState)
	if st == "" {
		st = runmodel.ObservedRunning
	}
	return runmodel.Observation{Identity: id, State: st, At: time.Now()}, nil
}

// TestBudgetStopInFlightOnTimeLimitAcrossAllStages 回归验证复核项 4：
// StopInFlightOnTimeLimit 不仅保护 engine Execute，还一致覆盖 Prepare、Coding SOP 非执行器节点、
// Coding SOP 验收/规划节点以及 engine Freeze/Verify 阶段；未核实停止必进 reconciling 且绝不自动启动新任务。
func TestBudgetStopInFlightOnTimeLimitAcrossAllStages(t *testing.T) {
	ctx := context.Background()

	t.Run("coding SOP CheckBaseline respects StopInFlightOnTimeLimit and never dispatches implement", func(t *testing.T) {
		planJSON := `{"prompt_version":"coding.plan@1","summary":"update stock","target_files":["stock.js"],"steps":[{"id":"s1","summary":"set low","target_files":["stock.js"],"verification":"test"}]}`
		ex := &fakePlanBudgetExecutor{planJSON: planJSON}
		baselineEntered := make(chan struct{}, 1)
		baselineCanceled := atomic.Bool{}

		rt, err := New(Config{
			Dir: stateDir(t), Executor: ex, Preparer: sopBudgetPrep{root: t.TempDir()}, Verifier: sopBudgetVer{},
			PermissionTimeout: 5 * time.Second, StopGrace: 200 * time.Millisecond, VerifyTimeout: 5 * time.Second,
			CodingSOP: &CodingSOPConfig{
				PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) { return planJSON, nil },
				Approve: func(_ context.Context, _ codingsop.ApprovalRequest, _ runmodel.RunSpec) (codingsop.ApprovalDecision, error) {
					return codingsop.ApprovalDecision{Approved: true, Approver: "test", TTL: time.Minute}, nil
				},
				CheckBaseline: func(bctx context.Context, _ runmodel.RunSpec, _ codingsop.BaselineSnapshot, _ codingsop.ChangeGrant) (codingsop.BaselineEvidence, error) {
					select {
					case baselineEntered <- struct{}{}:
					default:
					}
					<-bctx.Done()
					baselineCanceled.Store(true)
					return codingsop.BaselineEvidence{}, bctx.Err()
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close(ctx)

		spec := budgetSpecWithModel(t.TempDir(), nil)
		spec.CodingSOP = &runmodel.CodingSOPSpec{
			Enabled: true, GoalID: "goal-sop-stop-base", GoalRevision: "goal-sop-stop-base-r1", AllowedPaths: []string{"stock.js"},
		}
		v, err := rt.Submit(ctx, "sop-stop-base", spec)
		if err != nil {
			t.Fatal(err)
		}
		<-baselineEntered
		cur, err := rt.Get(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.UpdateBudgetPolicy(ctx, "sop-stop-base-pol", v.ID, cur.Revision, BudgetPolicyUpdate{
			Bind:      runmodel.BudgetBindRun,
			TargetRun: cur.ActiveRun.Run,
			Policy: runmodel.BudgetPolicy{
				Enabled:                 true,
				CallTimeout:             40 * time.Millisecond,
				StopInFlightOnTimeLimit: true,
			},
		}); err != nil {
			t.Fatal(err)
		}
		done := waitStage(t, rt, v.ID, StageFailed)
		if done.Failure == nil || done.Failure.Kind != FailureBudgetTimeLimit {
			t.Fatalf("want FailureBudgetTimeLimit on CheckBaseline timeout, got stage=%s failure=%+v", done.Stage, done.Failure)
		}
		if !baselineCanceled.Load() {
			t.Fatal("CheckBaseline ctx must be canceled by StopInFlightOnTimeLimit")
		}
		ex.mu.Lock()
		implCalls := ex.implCalls
		ex.mu.Unlock()
		if implCalls != 0 {
			t.Fatalf("implement must never start after CheckBaseline budget stop, calls=%d", implCalls)
		}
	})

	t.Run("coding SOP RunBehavior respects Deadline StopInFlightOnTimeLimit", func(t *testing.T) {
		planJSON := `{"prompt_version":"coding.plan@1","summary":"update stock","target_files":["stock.js"],"steps":[{"id":"s1","summary":"set low","target_files":["stock.js"],"verification":"test"}]}`
		ex := &fakePlanBudgetExecutor{planJSON: planJSON}
		behaviorEntered := make(chan struct{}, 1)
		behaviorCanceled := atomic.Bool{}

		rt, err := New(Config{
			Dir: stateDir(t), Executor: ex, Preparer: sopBudgetPrep{root: t.TempDir()}, Verifier: sopBudgetVer{},
			PermissionTimeout: 5 * time.Second, StopGrace: 200 * time.Millisecond, VerifyTimeout: 5 * time.Second,
			CodingSOP: &CodingSOPConfig{
				PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) { return planJSON, nil },
				Approve: func(_ context.Context, _ codingsop.ApprovalRequest, _ runmodel.RunSpec) (codingsop.ApprovalDecision, error) {
					return codingsop.ApprovalDecision{Approved: true, Approver: "test", TTL: time.Minute}, nil
				},
				CheckBaseline: func(_ context.Context, _ runmodel.RunSpec, _ codingsop.BaselineSnapshot, _ codingsop.ChangeGrant) (codingsop.BaselineEvidence, error) {
					return codingsop.BaselineEvidence{Status: codingsop.BaselineFailedAsExpected, FailureMatch: true, Summary: "ok"}, nil
				},
				RunBehavior: func(vctx context.Context, _ runmodel.RunSpec, _ runmodel.Candidate, _ codingsop.VerificationSnapshot) (codingsop.CheckReport, runmodel.VerificationResult, error) {
					select {
					case behaviorEntered <- struct{}{}:
					default:
					}
					<-vctx.Done()
					behaviorCanceled.Store(true)
					return codingsop.CheckReport{}, runmodel.VerificationResult{}, vctx.Err()
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close(ctx)

		spec := budgetSpecWithModel(t.TempDir(), nil)
		spec.CodingSOP = &runmodel.CodingSOPSpec{
			Enabled: true, GoalID: "goal-sop-stop-beh", GoalRevision: "goal-sop-stop-beh-r1", AllowedPaths: []string{"stock.js"},
		}
		v, err := rt.Submit(ctx, "sop-stop-beh", spec)
		if err != nil {
			t.Fatal(err)
		}
		<-behaviorEntered
		cur, err := rt.Get(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		dl := time.Now().Add(40 * time.Millisecond)
		if _, err := rt.UpdateBudgetPolicy(ctx, "sop-stop-beh-pol", v.ID, cur.Revision, BudgetPolicyUpdate{
			Bind:      runmodel.BudgetBindRun,
			TargetRun: cur.ActiveRun.Run,
			Policy: runmodel.BudgetPolicy{
				Enabled:                 true,
				Deadline:                &dl,
				StopInFlightOnTimeLimit: true,
			},
		}); err != nil {
			t.Fatal(err)
		}
		done := waitStage(t, rt, v.ID, StageFailed)
		if done.Failure == nil || done.Failure.Kind != FailureBudgetTimeLimit {
			t.Fatalf("want FailureBudgetTimeLimit during RunBehavior, got %+v", done.Failure)
		}
		if !behaviorCanceled.Load() {
			t.Fatal("RunBehavior ctx must be canceled by StopInFlightOnTimeLimit")
		}
	})

	t.Run("coding SOP hanging PlanViaExecutor enters reconciling keeps usage open and locks retry", func(t *testing.T) {
		hangPlan := &hangingPlanExecutor{
			entered: make(chan struct{}, 1),
			release: make(chan struct{}),
		}
		hangPlan.reconcileState.Store(runmodel.ObservedRunning)
		defer close(hangPlan.release)

		rt, err := New(Config{
			Dir: stateDir(t), Executor: hangPlan, Preparer: sopBudgetPrep{root: t.TempDir()}, Verifier: sopBudgetVer{},
			StopGrace: 80 * time.Millisecond, VerifyTimeout: time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close(context.Background())

		spec := budgetSpecWithModel(t.TempDir(), nil)
		spec.CodingSOP = &runmodel.CodingSOPSpec{
			Enabled: true, GoalID: "goal-sop-hang-plan", GoalRevision: "goal-sop-hang-plan-r1", AllowedPaths: []string{"stock.js"},
		}
		v, err := rt.Submit(ctx, "sop-hang-plan", spec)
		if err != nil {
			t.Fatal(err)
		}
		<-hangPlan.entered
		cur, err := rt.Get(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.UpdateBudgetPolicy(ctx, "sop-hang-plan-pol", v.ID, cur.Revision, BudgetPolicyUpdate{
			Bind:      runmodel.BudgetBindRun,
			TargetRun: cur.ActiveRun.Run,
			Policy: runmodel.BudgetPolicy{
				Enabled:                 true,
				CallTimeout:             40 * time.Millisecond,
				StopInFlightOnTimeLimit: true,
			},
		}); err != nil {
			t.Fatal(err)
		}
		rec := waitStage(t, rt, v.ID, StageReconciling)
		if rec.Failure == nil || rec.Failure.Kind != FailureStopUnconfirmed {
			t.Fatalf("unconfirmed plan stop must enter reconciling with FailureStopUnconfirmed, got %+v", rec.Failure)
		}
		// 未确认停止期间 plan usage 区间必须保持开放（EndedAt == nil）
		uv, err := rt.Usage(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(uv.Attempts) != 1 || uv.Attempts[0].Phase != UsagePhasePlan || uv.Attempts[0].EndedAt != nil {
			t.Fatalf("unconfirmed reconciling plan attempt must stay open until reconcile confirms stop: %+v", uv.Attempts)
		}
		// 禁止 Retry 或自动启动新任务
		if _, err := rt.Retry(ctx, "sop-hang-retry", v.ID, rec.Revision); !errors.Is(err, ErrStage) {
			t.Fatalf("retry while reconciling must be refused, got %v", err)
		}
		hangPlan.mu.Lock()
		pCalls, iCalls := hangPlan.planCalls, hangPlan.implCalls
		hangPlan.mu.Unlock()
		if pCalls != 1 || iCalls != 0 {
			t.Fatalf("must not auto-start new run or implement while reconciling: plan=%d impl=%d", pCalls, iCalls)
		}
	})

	t.Run("engine freezeAndVerify respects StopInFlightOnTimeLimit both confirmed and unconfirmed", func(t *testing.T) {
		// 1. Verifier.Check 遵守 ctx 取消 -> FailureBudgetTimeLimit
		verResp := &blockingCheckVer{
			fakeVer:      fakeVer{verdict: runmodel.VerdictVerified},
			checkEntered: make(chan struct{}, 1),
			checkRelease: make(chan struct{}),
		}
		defer close(verResp.checkRelease)
		rt1 := newUsageTestRuntime(t, &fakeExecutor{stopOK: true}, verResp, stateDir(t), time.Now)
		v1, err := rt1.Submit(ctx, "ver-stop-resp", budgetSpecWithModel(t.TempDir(), nil))
		if err != nil {
			t.Fatal(err)
		}
		<-verResp.checkEntered
		cur1, err := rt1.Get(ctx, v1.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt1.UpdateBudgetPolicy(ctx, "ver-stop-resp-pol", v1.ID, cur1.Revision, BudgetPolicyUpdate{
			Bind:      runmodel.BudgetBindRun,
			TargetRun: cur1.ActiveRun.Run,
			Policy: runmodel.BudgetPolicy{
				Enabled:                 true,
				CallTimeout:             40 * time.Millisecond,
				StopInFlightOnTimeLimit: true,
			},
		}); err != nil {
			t.Fatal(err)
		}
		done1 := waitStage(t, rt1, v1.ID, StageFailed)
		if done1.Failure == nil || done1.Failure.Kind != FailureBudgetTimeLimit {
			t.Fatalf("responsive verify timeout must settle FailureBudgetTimeLimit, got %+v", done1.Failure)
		}

		// 2. Verifier.Check 忽略 ctx 卡死 -> StageReconciling + 锁住 Retry
		verHang := &blockingCheckVer{
			fakeVer:      fakeVer{verdict: runmodel.VerdictVerified},
			checkEntered: make(chan struct{}, 1),
			checkRelease: make(chan struct{}),
			ignoreCtx:    true,
		}
		defer close(verHang.checkRelease)
		rt2, err := New(Config{
			Dir: stateDir(t), Executor: &fakeExecutor{stopOK: true}, Preparer: fakePrep{root: t.TempDir()}, Verifier: verHang,
			StopGrace: 80 * time.Millisecond, VerifyTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rt2.Close(context.Background())

		v2, err := rt2.Submit(ctx, "ver-stop-hang", budgetSpecWithModel(t.TempDir(), nil))
		if err != nil {
			t.Fatal(err)
		}
		<-verHang.checkEntered
		cur2, err := rt2.Get(ctx, v2.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt2.UpdateBudgetPolicy(ctx, "ver-stop-hang-pol", v2.ID, cur2.Revision, BudgetPolicyUpdate{
			Bind:      runmodel.BudgetBindRun,
			TargetRun: cur2.ActiveRun.Run,
			Policy: runmodel.BudgetPolicy{
				Enabled:                 true,
				CallTimeout:             40 * time.Millisecond,
				StopInFlightOnTimeLimit: true,
			},
		}); err != nil {
			t.Fatal(err)
		}
		rec2 := waitStage(t, rt2, v2.ID, StageReconciling)
		if rec2.Failure == nil || rec2.Failure.Kind != FailureStopUnconfirmed {
			t.Fatalf("hanging verifier check must enter reconciling with FailureStopUnconfirmed, got %+v", rec2.Failure)
		}
		if _, err := rt2.Retry(ctx, "ver-hang-retry", v2.ID, rec2.Revision); !errors.Is(err, ErrStage) {
			t.Fatalf("retry while reconciling must be refused, got %v", err)
		}
	})

	t.Run("engine Prepare respects StopInFlightOnTimeLimit without starting executor", func(t *testing.T) {
		prepEntered := make(chan struct{}, 1)
		prepCanceled := atomic.Bool{}
		prep := &budgetBlockingPrep{
			fakePrep: fakePrep{root: t.TempDir()},
			entered:  prepEntered,
			canceled: &prepCanceled,
		}
		ex := &fakeExecutor{stopOK: true}
		rt := newTestRuntime(t, ex, prep, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
		v, err := rt.Submit(ctx, "prep-stop-1", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
			Enabled:                 true,
			CallTimeout:             40 * time.Millisecond,
			StopInFlightOnTimeLimit: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		<-prepEntered
		done := waitStage(t, rt, v.ID, StageFailed)
		if done.Failure == nil || done.Failure.Kind != FailureBudgetTimeLimit {
			t.Fatalf("prepare budget time limit must settle FailureBudgetTimeLimit, got %+v", done.Failure)
		}
		if !prepCanceled.Load() {
			t.Fatal("Prepare ctx must be canceled by StopInFlightOnTimeLimit")
		}
		if execs, _ := ex.counts(); execs != 0 {
			t.Fatalf("executor must never start after Prepare budget stop, execs=%d", execs)
		}
	})
}

type budgetBlockingPrep struct {
	fakePrep
	entered  chan struct{}
	canceled *atomic.Bool
}

func (p *budgetBlockingPrep) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	select {
	case p.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	p.canceled.Store(true)
	return runmodel.Preparation{}, ctx.Err()
}

// TestBudgetRestartPauseStaleTriggerAndPolicyRevisionConcurrency 回归验证复核项 5：
// 1) 合并已有告警时剔除已过期触发，全部触发消除后自动收拢不误拦下一步；
// 2) PolicyRevision 更新（含 next_step 晋升）立即作废旧策略告警，旧决定绝不可作用于新策略；
// 3) PolicyRevision 更新与告警决定高并发竞争下严格一致；
// 4) 暂停切换（Pause->Update->Resume、PauseRequested->Cancel）与重启后 CallElapsed 清零及旧决定拒绝。
func TestBudgetRestartPauseStaleTriggerAndPolicyRevisionConcurrency(t *testing.T) {
	ctx := context.Background()

	t.Run("stale idle trigger removed on merge and cleared cleanly after progress resumes", func(t *testing.T) {
		var clockMu sync.Mutex
		curTime := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
		nowFn := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curTime
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			curTime = curTime.Add(d)
			clockMu.Unlock()
		}

		release := make(chan struct{})
		execStarted := make(chan struct{}, 1)
		emitProgress := make(chan struct{}, 2)
		progressDone := make(chan struct{}, 2)
		ex := &fakeExecutor{
			stopOK: true,
			block:  release,
			onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
				select {
				case execStarted <- struct{}{}:
				default:
				}
				go func() {
					for range emitProgress {
						_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "step alive", At: nowFn()})
						progressDone <- struct{}{}
					}
				}()
			},
		}
		rt := newUsageTestRuntime(t, ex, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t), nowFn)
		v, err := rt.Submit(ctx, "stale-idle-1", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
			Enabled:     true,
			IdleTimeout: 5 * time.Minute,
			CallTimeout: 10 * time.Minute,
		}))
		if err != nil {
			t.Fatal(err)
		}
		waitStage(t, rt, v.ID, StageRunning)
		<-execStarted

		// 1. 推进 6m -> 触发 idle_timeout
		advance(6 * time.Minute)
		v1, err := rt.CheckBudget(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if v1.Budget.PendingAlert == nil || !alertHasTrigger(v1.Budget.PendingAlert, budget.TriggerIdle) {
			t.Fatalf("want idle_timeout, got %+v", v1.Budget.PendingAlert)
		}
		origID := v1.Budget.PendingAlert.ID

		// 2. 推进 4m（总调用 10m >= CallTimeout）同时发出真实进展事件 -> IdleElapsed 归零，
		// 合并后的告警必须剔除已过期的 idle_timeout，只保留真实存在的 call_timeout！
		advance(4 * time.Minute)
		emitProgress <- struct{}{}
		<-progressDone
		v2, err := rt.CheckBudget(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if v2.Budget.PendingAlert == nil || v2.Budget.PendingAlert.ID != origID {
			t.Fatalf("expected updated alert with same ID %s, got %+v", origID, v2.Budget.PendingAlert)
		}
		if alertHasTrigger(v2.Budget.PendingAlert, budget.TriggerIdle) || !alertHasTrigger(v2.Budget.PendingAlert, budget.TriggerCallTimeout) {
			t.Fatalf("stale idle_timeout must be removed on merge leaving call_timeout only: %+v", v2.Budget.PendingAlert.Triggers)
		}

		// 3. 执行器结束：CallTimeout 随着调用结束消除，且 IdleElapsed=0 -> verify 边界必须收拢过期告警并直接成功！
		close(emitProgress)
		close(release)
		done := waitStage(t, rt, v.ID, StageSucceeded)
		if done.Budget.PendingAlert != nil {
			t.Fatalf("cleared alert must not remain pending: %+v", done.Budget.PendingAlert)
		}
	})

	t.Run("policy revision promotion closes old alert and rejects stale decisions", func(t *testing.T) {
		release := make(chan struct{})
		emitted := make(chan struct{}, 1)
		ex := &fakeExecutor{
			stopOK: true,
			block:  release,
			onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
				ev := runmodel.UsageEvidence{
					Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "polrev-1",
					Input: runmodel.ReceiptTokens(2_000_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), // 2.0 CNY
					At: time.Now(),
				}
				_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
				emitted <- struct{}{}
			},
		}
		rt := newUsageTestRuntime(t, ex, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t), time.Now)
		v, err := rt.Submit(ctx, "polrev-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
			Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000, // rev 1: 1.0 CNY
		}))
		if err != nil {
			t.Fatal(err)
		}
		<-emitted
		adv := waitPendingBudgetAlert(t, rt, v.ID, false)
		oldAlert := adv.Budget.PendingAlert
		if oldAlert.PolicyRevision != 1 {
			t.Fatalf("want old alert policy_rev 1, got %d", oldAlert.PolicyRevision)
		}

		// 暂存 next_step 新策略（1.5 CNY，仍低于已消耗 2.0 CNY），到达 verify 边界时将晋升为 rev 2
		staged, err := rt.UpdateBudgetPolicy(ctx, "polrev-stage-2", v.ID, adv.Revision, BudgetPolicyUpdate{
			Bind:   runmodel.BudgetBindNextStep,
			Policy: runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_500_000},
		})
		if err != nil {
			t.Fatal(err)
		}

		close(release)
		blocked := waitPendingBudgetAlert(t, rt, v.ID, true)
		newAlert := blocked.Budget.PendingAlert
		if blocked.Budget.PolicyRevision != 2 || newAlert.PolicyRevision != 2 || newAlert.ID == oldAlert.ID {
			t.Fatalf("policy promotion must supersede old rev-1 alert and mint new rev-2 alert: old=%+v new=%+v rev=%d", oldAlert, newAlert, blocked.Budget.PolicyRevision)
		}

		// 1) 使用旧 alert ID（即使带着最新 task Revision，且不传 PolicyRevision）-> 必须拒绝！
		if _, err := rt.ResolveBudgetAlert(ctx, "stale-old-id", v.ID, blocked.Revision, BudgetDecision{
			AlertID: oldAlert.ID, Run: oldAlert.Run, GrantEpoch: oldAlert.GrantEpoch, Action: runmodel.BudgetActionContinue,
		}); !errors.Is(err, ErrRevision) {
			t.Fatalf("stale alert ID from old policy revision must be rejected with ErrRevision, got %v", err)
		}
		// 2) 使用新 alert ID 但带着旧 PolicyRevision=1 -> 必须拒绝！
		if _, err := rt.ResolveBudgetAlert(ctx, "stale-old-polrev", v.ID, blocked.Revision, BudgetDecision{
			AlertID: newAlert.ID, Run: newAlert.Run, GrantEpoch: newAlert.GrantEpoch, PolicyRevision: 1,
			Action: runmodel.BudgetActionContinue,
		}); !errors.Is(err, ErrRevision) {
			t.Fatalf("decision with stale policy_revision=1 must be rejected with ErrRevision, got %v", err)
		}
		// 3) 历史中应有被取代的旧 alert1
		foundOld := false
		for _, h := range blocked.Budget.AlertHistory {
			if h.ID == oldAlert.ID && h.Status == BudgetAlertInterrupted {
				foundOld = true
			}
		}
		if !foundOld || staged.Revision != blocked.Revision {
			t.Fatalf("old rev-1 alert must be archived as interrupted on promotion: history=%+v", blocked.Budget.AlertHistory)
		}
		// 4) 用新 alert ID + PolicyRevision=2 才允许放行
		if _, err := rt.ResolveBudgetAlert(ctx, "valid-new-polrev", v.ID, blocked.Revision, BudgetDecision{
			AlertID: newAlert.ID, Run: newAlert.Run, GrantEpoch: newAlert.GrantEpoch, PolicyRevision: 2,
			Action: runmodel.BudgetActionContinue,
		}); err != nil {
			t.Fatalf("valid decision for rev 2 must succeed: %v", err)
		}
		waitStage(t, rt, v.ID, StageSucceeded)
	})

	t.Run("concurrent policy revision update and alert decisions never apply stale decision to new policy", func(t *testing.T) {
		release := make(chan struct{})
		emitted := make(chan struct{}, 1)
		ex := &fakeExecutor{
			stopOK: true,
			block:  release,
			onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
				ev := runmodel.UsageEvidence{
					Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "race-pol-1",
					Input: runmodel.ReceiptTokens(2_000_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), At: time.Now(),
				}
				_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
				emitted <- struct{}{}
			},
		}
		rt := newUsageTestRuntime(t, ex, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t), time.Now)
		v, err := rt.Submit(ctx, "race-pol-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
			Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000,
		}))
		if err != nil {
			t.Fatal(err)
		}
		<-emitted
		adv := waitPendingBudgetAlert(t, rt, v.ID, false)
		a1 := adv.Budget.PendingAlert

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			_, errs[0] = rt.ResolveBudgetAlert(ctx, "conc-pol-extend", v.ID, adv.Revision, BudgetDecision{
				AlertID: a1.ID, Run: a1.Run, GrantEpoch: a1.GrantEpoch, PolicyRevision: 1,
				Action: runmodel.BudgetActionExtend,
				Policy: &runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 5_000_000},
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, errs[1] = rt.ResolveBudgetAlert(ctx, "conc-pol-continue", v.ID, adv.Revision, BudgetDecision{
				AlertID: a1.ID, Run: a1.Run, GrantEpoch: a1.GrantEpoch, PolicyRevision: 1,
				Action: runmodel.BudgetActionContinue,
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, errs[2] = rt.UpdateBudgetPolicy(ctx, "conc-pol-next", v.ID, adv.Revision, BudgetPolicyUpdate{
				Bind:   runmodel.BudgetBindNextStep,
				Policy: runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_500_000},
			})
		}()
		close(start)
		wg.Wait()

		wins := 0
		for i, e := range errs {
			if e == nil {
				wins++
			} else if !errors.Is(e, ErrRevision) {
				t.Fatalf("goroutine %d unexpected error: %v", i, e)
			}
		}
		if wins != 1 {
			t.Fatalf("want exactly 1 winning mutation across concurrent policy/decision race, got wins=%d errs=%v", wins, errs)
		}

		// 若 next_step 获胜，释放后将晋升到 rev 2 并生成新 alert，原 a1 决策绝不可成功；
		// 若 extend 获胜（rev 2），原 a1 决策绝不可再次成功。
		cur, _ := rt.Get(ctx, v.ID)
		if _, err := rt.ResolveBudgetAlert(ctx, "after-race-stale", v.ID, cur.Revision, BudgetDecision{
			AlertID: a1.ID, Run: a1.Run, GrantEpoch: a1.GrantEpoch, PolicyRevision: 1,
			Action: runmodel.BudgetActionContinue,
		}); errs[2] != nil && err == nil {
			t.Fatalf("stale rev-1 alert decision must be rejected after rev-1 was already resolved/extended")
		}
		close(release)
		// 若因为 next_step 获胜而在 verify 阻塞，取消收尾
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			st, _ := rt.Get(ctx, v.ID)
			if st.Stage.Terminal() {
				break
			}
			if st.Budget != nil && st.Budget.PendingAlert != nil && st.Budget.PendingAlert.Blocking {
				_, _ = rt.Cancel(ctx, fmt.Sprintf("race-cleanup-%d", st.Revision), v.ID, st.Revision)
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		waitTerminal(t, rt, v.ID)
	})

	t.Run("pause switch update policy while paused and restart clears call baseline", func(t *testing.T) {
		release := make(chan struct{})
		ex := &fakeExecutor{
			stopOK: true,
			block:  release,
			onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
				ev := runmodel.UsageEvidence{
					Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "ps-" + string(spec.Run),
					Input: runmodel.ReceiptTokens(1_500_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), // 1.5 CNY
					At: time.Now(),
				}
				_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
			},
		}
		ver := &fakeCkpt{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}}
		rt := newUsageTestRuntime(t, ex, ver, stateDir(t), time.Now)

		v, err := rt.Submit(ctx, "ps-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
			Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000,
		}))
		if err != nil {
			t.Fatal(err)
		}
		adv := waitPendingBudgetAlert(t, rt, v.ID, false)
		// 直接 Pause（在途有未决提醒时暂停切换）
		if _, err := rt.Pause(ctx, "ps-pause", v.ID, adv.Revision); err != nil {
			t.Fatal(err)
		}
		close(release)
		paused := waitStage(t, rt, v.ID, StagePaused)
		if paused.Budget.PendingAlert != nil || len(paused.Budget.AlertHistory) != 1 || paused.Budget.AlertHistory[0].Status != BudgetAlertPaused {
			t.Fatalf("pause must close pending alert as paused: %+v", paused.Budget)
		}

		// 暂停态修改任务级策略（拉高到 5.0 CNY）：绝不自动启动新运行
		updated, err := rt.UpdateBudgetPolicy(ctx, "ps-update-paused", v.ID, paused.Revision, BudgetPolicyUpdate{
			Bind:   runmodel.BudgetBindTask,
			Policy: runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 5_000_000},
		})
		if err != nil {
			t.Fatal(err)
		}
		if updated.Stage != StagePaused || updated.ActiveRun != nil || updated.Budget.PolicyRevision != 2 {
			t.Fatalf("updating policy while paused must stay paused at policy_rev 2: %+v", updated)
		}
		// Resume 启动 Run 2（共 3.0 CNY <= 5.0 CNY）顺利完成
		ex.block = nil
		if _, err := rt.Resume(ctx, "ps-resume", v.ID, updated.Revision); err != nil {
			t.Fatal(err)
		}
		done := waitStage(t, rt, v.ID, StageSucceeded)
		if done.Budget.PendingAlert != nil {
			t.Fatalf("resumed run under updated 5 CNY limit must succeed without alert: %+v", done.Budget)
		}

		// 重启恢复时 CallElapsed 清零且在 reconciling 期间不误报
		dir2 := stateDir(t)
		relHang := make(chan struct{})
		defer close(relHang)
		exCrash := &fakeExecutor{stopOK: true, block: relHang}
		rtCrash := newUsageTestRuntime(t, exCrash, &fakeVer{verdict: runmodel.VerdictVerified}, dir2, time.Now)
		vc, err := rtCrash.Submit(ctx, "crash-call-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
			Enabled: true, CallTimeout: time.Hour,
		}))
		if err != nil {
			t.Fatal(err)
		}
		waitStage(t, rtCrash, vc.ID, StageRunning)
		time.Sleep(20 * time.Millisecond)
		crashSnap, err := os.ReadFile(filepath.Join(dir2, stateFile))
		if err != nil {
			t.Fatal(err)
		}
		_ = rtCrash.Close(ctx)
		if err := os.WriteFile(filepath.Join(dir2, stateFile), crashSnap, 0o600); err != nil {
			t.Fatal(err)
		}

		// 重启时模拟容器仍未知（停留在 StageReconciling），核对 CallElapsed 已被清零
		exRec := &hangingExecutor{release: make(chan struct{})}
		exRec.reconcileState.Store(runmodel.ObservedUnknown)
		defer close(exRec.release)
		rtRec, err := New(Config{
			Dir: dir2, Executor: exRec, Preparer: fakePrep{root: t.TempDir()}, Verifier: &fakeVer{verdict: runmodel.VerdictVerified},
			StopGrace: 100 * time.Millisecond, VerifyTimeout: time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer rtRec.Close(context.Background())
		waitStage(t, rtRec, vc.ID, StageReconciling)
		bvRec, err := rtRec.Budget(ctx, vc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if bvRec.CallElapsed != 0 {
			t.Fatalf("restarted reconciling task must clear stale CallBaselineAt, got CallElapsed=%v", bvRec.CallElapsed)
		}

		// PauseRequested 切换为 Cancel（优先终止，不生成检查点，旧提醒归档为 paused 后最终 canceled）
		relSwitch := make(chan struct{})
		exSwitch := &fakeExecutor{
			stopOK: true,
			block:  relSwitch,
			onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
				ev := runmodel.UsageEvidence{
					Run: spec.Run, Phase: UsagePhaseExecute, ReceiptID: "psw-1",
					Input: runmodel.ReceiptTokens(2_000_000, "sdk"), Output: runmodel.ReceiptTokens(0, "sdk"), At: time.Now(),
				}
				_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
			},
		}
		rtSw := newUsageTestRuntime(t, exSwitch, &fakeCkpt{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}}, stateDir(t), time.Now)
		vsw, err := rtSw.Submit(ctx, "psw-sub", budgetSpecWithModel(t.TempDir(), &runmodel.BudgetPolicy{
			Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 1_000_000,
		}))
		if err != nil {
			t.Fatal(err)
		}
		advSw := waitPendingBudgetAlert(t, rtSw, vsw.ID, false)
		pv, err := rtSw.ResolveBudgetAlert(ctx, "psw-pause", vsw.ID, advSw.Revision, BudgetDecision{
			AlertID: advSw.Budget.PendingAlert.ID, Run: advSw.Budget.PendingAlert.Run,
			GrantEpoch: advSw.Budget.PendingAlert.GrantEpoch, Action: runmodel.BudgetActionPause,
		})
		if err != nil || pv.Stage != StagePauseRequested {
			t.Fatalf("expected StagePauseRequested, err=%v stage=%s", err, pv.Stage)
		}
		if _, err := rtSw.Cancel(ctx, "psw-cancel-override", vsw.ID, pv.Revision); err != nil {
			t.Fatalf("cancel overriding pause_requested must succeed: %v", err)
		}
		close(relSwitch)
		doneSw := waitStage(t, rtSw, vsw.ID, StageCanceled)
		if doneSw.Checkpoint != nil || doneSw.Budget.PendingAlert != nil {
			t.Fatalf("cancel overriding pause_requested must end canceled without checkpoint or pending alert: %+v", doneSw)
		}
	})
}
