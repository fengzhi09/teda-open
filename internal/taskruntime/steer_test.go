package taskruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

func steerAltProfile(network bool, image string) runmodel.RuntimeProfile {
	if image == "" {
		image = "img@sha256:1"
	}
	return runmodel.RuntimeProfile{
		Ref:     "prof-pro",
		Digest:  "d-prof-pro",
		Image:   image,
		Argv:    []string{"agent", "--tier=pro"},
		Model:   "model-pro",
		Network: network,
	}
}

func waitSteerCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s: %s", timeout, desc)
}

// TestSteerPausedRestartRecoveryCancelAndResume 验证暂停后补充要求/改模型：
// 重启后保持 paused、检查点、已花费与 pending steer；支持取消、重新确认与 Resume 实际执行新目标和新模型。
func TestSteerPausedRestartRecoveryCancelAndResume(t *testing.T) {
	ctx := context.Background()
	dir := stateDir(t)
	wsRoot := t.TempDir()

	ex1 := &fakeExecutor{block: make(chan struct{}), stopOK: true}
	ver := &fakeCkpt{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}}
	prep := &recPrep{fakePrep: fakePrep{root: wsRoot}, seen: map[runmodel.RunID]runmodel.ArtifactID{}}
	rt1 := newTestRuntime(t, ex1, prep, ver, dir)

	spec := testSpec(wsRoot)
	spec.Runtime.Ref = "prof-fast"
	spec.Runtime.Digest = "d-prof-fast"
	spec.Runtime.Model = "model-fast"
	v, err := rt1.Submit(ctx, "sub-p1", spec)
	if err != nil {
		t.Fatal(err)
	}
	waitStage(t, rt1, v.ID, StageRunning)
	cur, _ := rt1.Get(ctx, v.ID)
	if _, err := rt1.Pause(ctx, "pause-1", v.ID, cur.Revision); err != nil {
		t.Fatal(err)
	}
	paused := waitStage(t, rt1, v.ID, StagePaused)
	ckptID := paused.Checkpoint.ID

	targetProf := steerAltProfile(false, spec.Runtime.Image)
	staged, err := rt1.ConfirmSteer(ctx, "steer-p1", v.ID, paused.Revision, SteerConfirmInput{
		Addition:      "暂停期间补充日志要求",
		TargetRuntime: &targetProf,
	})
	if err != nil {
		t.Fatalf("ConfirmSteer on paused: %v", err)
	}
	steerID := staged.Steer.Pending.ID

	// 模拟后台重启：关闭 rt1，用新实例 rt2 重新打开同一 stateDir。
	if err := rt1.Close(ctx); err != nil {
		t.Fatal(err)
	}

	var gotSpec runmodel.RunSpec
	var mu sync.Mutex
	ex2 := &fakeExecutor{stopOK: true}
	ex2.onExecute = func(s runmodel.RunSpec, _ runmodel.Observer) {
		mu.Lock()
		gotSpec = s
		mu.Unlock()
	}
	rt2, err := New(Config{Dir: dir, Executor: ex2, Preparer: prep, Verifier: ver, StopGrace: time.Second, PermissionTimeout: time.Second})
	if err != nil {
		t.Fatalf("reopen runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt2.Close(context.Background()) })

	reloaded, err := rt2.Get(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Stage != StagePaused || reloaded.Checkpoint == nil || reloaded.Checkpoint.ID != ckptID {
		t.Fatalf("paused checkpoint lost after restart: %+v", reloaded)
	}
	if reloaded.Steer == nil || reloaded.Steer.Pending == nil || reloaded.Steer.Pending.ID != steerID {
		t.Fatalf("pending steer lost after restart: %+v", reloaded.Steer)
	}

	// 测试取消待生效调整。
	canceled, err := rt2.CancelSteer(ctx, "steer-cancel-1", v.ID, steerID, reloaded.Revision, "")
	if err != nil {
		t.Fatalf("CancelSteer: %v", err)
	}
	if canceled.Steer.Pending != nil || len(canceled.Steer.History) != 1 || canceled.Steer.History[0].Status != runmodel.SteerStatusCanceled {
		t.Fatalf("unexpected steer after cancel: %+v", canceled.Steer)
	}

	// 重新确认一次并 Resume，验证新 run 实际收到新目标、新模型与原检查点。
	staged2, err := rt2.ConfirmSteer(ctx, "steer-p2", v.ID, canceled.Revision, SteerConfirmInput{
		Addition:      "二次确认的新要求",
		Assertions:    []runmodel.AcceptanceAssertion{{Kind: runmodel.AssertFileContains, Name: "二次确认覆盖", Path: "stock.js", Text: "stock"}},
		TargetRuntime: &targetProf,
	})
	if err != nil {
		t.Fatalf("re-confirm steer: %v", err)
	}
	if _, err := rt2.Resume(ctx, "resume-1", v.ID, staged2.Revision); err != nil {
		t.Fatalf("Resume with pending steer: %v", err)
	}
	final := waitStage(t, rt2, v.ID, StageSucceeded)

	mu.Lock()
	defer mu.Unlock()
	if gotSpec.Checkpoint.ID != ckptID {
		t.Fatalf("expected checkpoint %s on resume, got %s", ckptID, gotSpec.Checkpoint.ID)
	}
	if gotSpec.Spec.Runtime.Ref != "prof-pro" || !strings.Contains(gotSpec.Spec.Goal, "二次确认的新要求") {
		t.Fatalf("resumed run did not receive steered spec: goal=%q runtime=%+v", gotSpec.Spec.Goal, gotSpec.Spec.Runtime)
	}
	if final.Steer == nil || final.Steer.Pending != nil || len(final.Steer.History) != 2 || final.Steer.History[1].Status != runmodel.SteerStatusApplied {
		t.Fatalf("unexpected steer history after resume: %+v", final.Steer)
	}
}

// TestSteerCodingSOPReplanInvalidatesOldApprovalAndPreservesEvidence 验证编码套件任务运行中等待旧计划审批时确认调整：
// 立即令旧审批失效（拒绝旧批准），保留此前计划与已花费证据，重派发全新 run 重走规划、审批、执行与三项独立验收，
// 且不把重派发当作恢复（FromCheckpoint 为空）。
func TestSteerCodingSOPReplanInvalidatesOldApprovalAndPreservesEvidence(t *testing.T) {
	ctx := context.Background()
	v := newRealStoreVerifier(t)

	var mu sync.Mutex
	var planGoals []string
	var execSpecs []runmodel.RunSpec

	ex := &fakeExecutor{stopOK: true}
	ex.onExecute = func(spec runmodel.RunSpec, obs runmodel.Observer) {
		mu.Lock()
		execSpecs = append(execSpecs, spec)
		mu.Unlock()
		stockContent := sopStockFixed
		if strings.Contains(spec.Spec.Goal, "stock=0") {
			stockContent = "function stockStatus(availableStock) {\n  if (availableStock <= 0) {\n    return 'low';\n  }\n  if (availableStock < 5) {\n    return 'low';\n  }\n  return 'ok';\n}\nmodule.exports = { stockStatus };\n"
		}
		_ = os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(stockContent), 0o600)
		_ = obs.Emit(runmodel.ProgressEvent{
			Run:  spec.Run,
			Kind: runmodel.EventUsage,
			At:   time.Now().UTC(),
			Usage: &runmodel.UsageEvidence{
				Run:            spec.Run,
				Phase:          UsagePhaseImplement,
				ReceiptID:      "rcpt-sop-" + string(spec.Run),
				Provider:       "synthetic",
				RequestedModel: spec.Spec.Runtime.Model,
				ActualModel:    spec.Spec.Runtime.Model,
				Input:          runmodel.ReceiptTokens(2000, "sdk.receipt"),
				Output:         runmodel.ReceiptTokens(800, "sdk.receipt"),
				At:             time.Now().UTC(),
			},
		})
	}

	rt, err := New(Config{
		Dir:               stateDir(t),
		Executor:          ex,
		Preparer:          v,
		Verifier:          v,
		StopGrace:         2 * time.Second,
		PermissionTimeout: 5 * time.Second,
		CodingSOP: &CodingSOPConfig{
			PlanModel: func(_ context.Context, prompt codingsop.RenderedPrompt) (string, error) {
				mu.Lock()
				planGoals = append(planGoals, prompt.User)
				mu.Unlock()
				return sopValidPlanJSON, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	var hookCalls []SteerApplyContext
	rt.SetSteerApplyHook(func(_ context.Context, ev SteerApplyContext) (SteerApplyResult, error) {
		mu.Lock()
		hookCalls = append(hookCalls, ev)
		mu.Unlock()
		return SteerApplyResult{GoalRevision: "r2:s2"}, nil
	})

	sourceDir, roDir, checksDir := setupSyntheticRepo(t, sopStockBaseline)
	spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
		Enabled:      true,
		GoalID:       "goal-stock-1",
		GoalRevision: "r1:s1",
		AllowedPaths: []string{"stock.js"},
	})
	spec.Runtime.Ref = "prof-fast"
	spec.Runtime.Digest = "d-prof-fast"
	spec.Runtime.Model = "model-fast"

	submitted, err := rt.Submit(ctx, "sop-sub-1", spec)
	if err != nil {
		t.Fatal(err)
	}

	// 等待第一轮到达 approve 节点并产生待审批项。
	var firstPerm PermissionView
	var atApprove TaskView
	waitSteerCondition(t, 5*time.Second, "first run reaches approve permission", func() bool {
		cur, err := rt.Get(ctx, submitted.ID)
		if err != nil || len(cur.Pending) == 0 {
			return false
		}
		for _, p := range cur.Pending {
			if p.Decision == nil && p.Reason == "" && strings.HasPrefix(p.Ref, "codingsop-approve-") {
				firstPerm = p
				atApprove = cur
				return true
			}
		}
		return false
	})

	// 在等待旧计划审批时确认补充要求与模型切换 -> 应立即令旧审批失效并触发重规划新 run。
	targetProf := steerAltProfile(false, spec.Runtime.Image)
	_, err = rt.ConfirmSteer(ctx, "sop-steer-1", submitted.ID, atApprove.Revision, SteerConfirmInput{
		Addition:      "必须同时覆盖 stock=0 边界",
		Assertions:    []runmodel.AcceptanceAssertion{{Kind: runmodel.AssertFileContains, Name: "stock=0边界", Path: "stock.js", Text: "0"}},
		TargetRuntime: &targetProf,
	})
	if err != nil {
		t.Fatalf("ConfirmSteer on coding sop: %v", err)
	}

	// 旧审批必须失效：尝试用旧 run / 旧 epoch 放行必须被拒绝。
	curAfterSteer, _ := rt.Get(ctx, submitted.ID)
	if _, err := rt.Respond(ctx, "stale-approve-1", submitted.ID, curAfterSteer.Revision, runmodel.PermissionDecision{
		Run:        firstPerm.Run,
		GrantEpoch: firstPerm.GrantEpoch,
		Command:    runmodel.CommandID(firstPerm.Ref),
		Allow:      true,
	}); err == nil {
		t.Fatal("stale approval from old run/epoch MUST be rejected")
	}

	// 等待重规划的新 run (attempt=2) 产生全新审批请求。
	var secondPerm PermissionView
	var atSecondApprove TaskView
	waitSteerCondition(t, 5*time.Second, "replanned run reaches fresh approve permission", func() bool {
		cur, err := rt.Get(ctx, submitted.ID)
		if err != nil || cur.Attempts < 2 || cur.ActiveRun == nil || cur.ActiveRun.Run == firstPerm.Run {
			return false
		}
		for _, p := range cur.Pending {
			if p.Decision == nil && p.Reason == "" && p.Run == cur.ActiveRun.Run && strings.HasPrefix(p.Ref, "codingsop-approve-") {
				secondPerm = p
				atSecondApprove = cur
				return true
			}
		}
		return false
	})

	// 重派发绝不能被当作检查点恢复。
	if atSecondApprove.ActiveRun.FromCheckpoint != "" {
		t.Fatalf("replan run must NOT be treated as checkpoint resume, got FromCheckpoint=%q", atSecondApprove.ActiveRun.FromCheckpoint)
	}
	if atSecondApprove.ActiveRun.ProfileRef != "prof-pro" {
		t.Fatalf("replan run expected prof-pro, got %q", atSecondApprove.ActiveRun.ProfileRef)
	}

	// 放行新计划审批，走完实现与三项独立验收。
	if _, err := rt.Respond(ctx, "fresh-approve-2", submitted.ID, atSecondApprove.Revision, runmodel.PermissionDecision{
		Run:        secondPerm.Run,
		GrantEpoch: secondPerm.GrantEpoch,
		Command:    runmodel.CommandID(secondPerm.Ref),
		Allow:      true,
	}); err != nil {
		t.Fatalf("Respond fresh approval: %v", err)
	}

	final := waitStage(t, rt, submitted.ID, StageSucceeded)

	mu.Lock()
	defer mu.Unlock()
	if len(planGoals) < 2 || !strings.Contains(planGoals[1], "必须同时覆盖 stock=0 边界") {
		t.Fatalf("expected fresh replan with supplemented goal, got %d plans: %v", len(planGoals), planGoals)
	}
	if len(execSpecs) != 1 {
		t.Fatalf("old run should NOT have executed implement; expected exactly 1 implement on replanned run, got %d", len(execSpecs))
	}
	if execSpecs[0].Spec.Runtime.Ref != "prof-pro" || !strings.Contains(execSpecs[0].Spec.Goal, "必须同时覆盖 stock=0 边界") {
		t.Fatalf("replanned implement did not use new profile & goal: %+v", execSpecs[0].Spec)
	}
	if len(hookCalls) != 1 || !hookCalls[0].RequiresReplan {
		t.Fatalf("expected 1 replan steer hook call, got %+v", hookCalls)
	}
	if final.CodingSOP == nil || !final.CodingSOP.Deliverable || final.CodingSOP.GoalRevision != "r2:s2" {
		t.Fatalf("unexpected final coding sop: %+v", final.CodingSOP)
	}
	if final.Steer == nil || len(final.Steer.PriorEvidence) == 0 || final.Steer.PriorEvidence[0].PlanDigest == "" {
		t.Fatalf("expected prior plan evidence preserved, got %+v", final.Steer)
	}
	if len(final.Steer.History) != 1 || !final.Steer.History[0].InvalidatedOldPlan || !final.Steer.History[0].InvalidatedOldApprovals ||
		final.Steer.History[0].DispatchKind != runmodel.SteerDispatchReplanNewRun {
		t.Fatalf("unexpected steer history: %+v", final.Steer.History)
	}
}

// TestSteerReviewMachineChecksPassedRequiresRealReport 验证 MachinePassed 必须由真实验收报告复核：
// 持久化布尔值为 true 但报告为 rejected/结论不一致时不得放行。
func TestSteerReviewMachineChecksPassedRequiresRealReport(t *testing.T) {
	rev := &runmodel.SteerAcceptanceReview{
		MachinePassed: true, MachineVerdict: runmodel.VerdictVerified, VerifierDigest: "vd-1",
	}
	pending := &runmodel.VerificationResult{
		Verdict: runmodel.VerdictInconclusive, Reason: steerPendingVerificationReason, VerifierDigest: "vd-1",
	}
	rejected := &runmodel.VerificationResult{
		Verdict: runmodel.VerdictRejected, Reason: "real machine failure", VerifierDigest: "vd-1",
	}
	if !steerReviewMachineChecksPassed(rev, pending, nil) {
		t.Fatal("verified report with pending supplement must pass")
	}
	if steerReviewMachineChecksPassed(rev, rejected, nil) {
		t.Fatal("rejected real report must not pass even when MachinePassed=true")
	}
	if !SteerReviewMachinePassed(TaskView{AcceptanceReview: rev, Verification: pending}) {
		t.Fatal("view with consistent report must pass")
	}
	if SteerReviewMachinePassed(TaskView{AcceptanceReview: rev, Verification: rejected}) {
		t.Fatal("view with rejected report must not pass")
	}
	badVerdict := &runmodel.SteerAcceptanceReview{
		MachinePassed: true, MachineVerdict: runmodel.VerdictRejected, VerifierDigest: "vd-1",
	}
	if steerReviewMachineChecksPassed(badVerdict, pending, nil) {
		t.Fatal("stored rejected machine verdict must not pass")
	}
	if steerReviewMachineChecksPassed(&runmodel.SteerAcceptanceReview{MachinePassed: false}, pending, nil) {
		t.Fatal("stored MachinePassed=false must not pass")
	}
}

type steerBlockedPreparation struct {
	fakePrep
	release <-chan struct{}
}

func (p steerBlockedPreparation) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	select {
	case <-p.release:
		return p.fakePrep.Prepare(ctx, spec)
	case <-ctx.Done():
		return runmodel.Preparation{}, ctx.Err()
	}
}
