package taskruntime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"teda/internal/roleprompt"
	"teda/internal/runmodel"
)

var errStaleRun = errors.New("taskruntime: stale run")

var errStopIntent = errors.New("taskruntime: stop intent supersedes run outcome")

func (rt *Runtime) launch(taskID string) {
	rt.launchWithPrompts(taskID, nil)
}

func (rt *Runtime) launchWithPrompts(taskID string, prompts *roleprompt.CodingSnapshot) {
	rt.launchWorker(taskID, prompts, nil)
}

func (rt *Runtime) launchWorker(taskID string, prompts *roleprompt.CodingSnapshot, resolve RetryExperienceResolver) {
	w := &runWorker{
		resolveRetryExperience: resolve,
		stopCh:                 make(chan struct{}),
		budgetCh:               make(chan struct{}, 1),
		budgetStopCh:           make(chan struct{}),
	}
	rt.mu.Lock()
	rt.workers[taskID] = w
	closing := rt.closing
	rt.mu.Unlock()
	if closing {
		rt.signalWorker(w)
	}
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		rt.runLifecycle(taskID, w, prompts)
		rt.mu.Lock()
		if rt.workers[taskID] == w {
			delete(rt.workers, taskID)
		}
		rt.mu.Unlock()
	}()
}

// launchReconcile 只对账清理残留 run，绝不进入 runLifecycle 或再次调用 Execute。
func (rt *Runtime) launchReconcile(taskID string) {
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), rt.cfg.StopGrace)
		defer cancel()
		_ = rt.reconcileTask(ctx, taskID, false)
	}()
}

func (rt *Runtime) signalStop(taskID string) {
	rt.mu.Lock()
	w := rt.workers[taskID]
	rt.mu.Unlock()
	if w != nil {
		rt.signalWorker(w)
	}
}

func (rt *Runtime) signalWorker(w *runWorker) {
	w.stopOnce.Do(func() { close(w.stopCh) })
}

// wake 假定调用方已持有 rt.mu。
func (rt *Runtime) wake(key string) {
	if ch, ok := rt.waiters[key]; ok {
		delete(rt.waiters, key)
		close(ch)
	}
}

func (rt *Runtime) snapshotRun(taskID string) (*runRecord, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil || t.Active == nil {
		return nil, false
	}
	c := *t.Active
	// worker 与重试只拿到运行副本：验收档位的嵌套值必须与任务记录隔离。
	c.Spec.Spec.Verification = cloneVerifierProfile(t.Active.Spec.Spec.Verification)
	return &c, true
}

func (rt *Runtime) stageOf(taskID string) (Stage, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		return "", false
	}
	return t.Stage, true
}

type execResult struct {
	outcome runmodel.ExecutionOutcome
	err     error
}

// runLifecycle 驱动一次 run：准备副本 → 持久身份 → Execute → 确认停止 → 冻结 → 验收。
// 所有推进都以 taskID+RunID 绑定，旧 run 不能推进。
func (rt *Runtime) runLifecycle(taskID string, w *runWorker, prompts *roleprompt.CodingSnapshot) {
	run, ok := rt.snapshotRun(taskID)
	if !ok {
		return
	}
	spec := run.Spec
	origSourceRoot := spec.Spec.Workspace.Root
	taskDir := run.TaskDir
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	if prompts == nil {
		resolved, err := roleprompt.RestoreCoding(run.CodingPrompts)
		if err != nil {
			rt.finishAfterPromptCheck(taskID, spec.Run, err, nil, "")
			return
		}
		prompts = &resolved
	}
	runCtx := prompts.Bind(base)
	if spec.Spec.Deadline > 0 {
		var dcancel context.CancelFunc
		runCtx, dcancel = context.WithTimeout(runCtx, spec.Spec.Deadline)
		defer dcancel()
		go func() {
			<-runCtx.Done()
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				w.deadlineHit.Store(true)
			}
		}()
	}

	if spec.Spec.GoalMode == runmodel.GoalNativeRequired {
		rt.settleUnstarted(taskID, spec, failure(FailureUnsupported, "goal mode native_required has no verified native Goal adapter; refused before prepare"), "unsupported goal mode")
		return
	}

	if !run.Prepared {
		w.setBudgetPhase("prepare")
		rt.setBudgetCallBaseline(taskID, spec.Run, true)
		prepWatchCtx, prepWatchCancel := context.WithCancel(runCtx)
		prepWatchDone := rt.startBudgetWatcher(prepWatchCtx, taskID, spec, "prepare", w)
		prepCtx, prepCancel := ctxWithBudgetStop(runCtx, w)
		prep, err, stopUnconfirmed := runWithBudgetStopGrace(prepCtx, prepCancel, w, rt.cfg.StopGrace, func() (runmodel.Preparation, error) {
			return rt.prep.Prepare(prepCtx, spec)
		})
		prepCancel()
		prepWatchCancel()
		<-prepWatchDone
		w.setBudgetPhase("")
		rt.setBudgetCallBaseline(taskID, spec.Run, false)
		if stopUnconfirmed {
			rt.finish(taskID, spec.Run, StageReconciling, failure(FailureStopUnconfirmed, "preparer did not return within stop grace after budget time limit"), "budget time limit stop unconfirmed during prepare; reconciling")
			return
		}
		if err != nil {
			if budgetStop := w.getBudgetStopReason(); budgetStop != "" {
				rt.settleUnstarted(taskID, spec, failure(FailureBudgetTimeLimit, budgetStop), "budget time limit reached during prepare")
				return
			}
			rt.settleUnstarted(taskID, spec, failure(FailurePrepareError, err.Error()), "prepare failed")
			return
		}
		if budgetStop := w.getBudgetStopReason(); budgetStop != "" {
			rt.settleUnstarted(taskID, spec, failure(FailureBudgetTimeLimit, budgetStop), "budget time limit reached during prepare")
			return
		}
		spec.Spec.Workspace.Root = prep.Workspace
		spec.Spec.Workspace.ReadOnly = append([]string(nil), prep.ReadOnly...)
		spec.Baseline = prep.Baseline
		taskDir = prep.TaskDir
		if err := spec.Validate(); err != nil {
			rt.settleUnstarted(taskID, spec, failure(FailurePrepareError, "prepared spec invalid: "+err.Error()), "prepared spec rejected")
			return
		}
		if err := rt.mutate(func(st *persisted) error {
			t := st.Tasks[taskID]
			if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
				return errStaleRun
			}
			now := rt.now()
			t.Active.Spec = spec
			t.Active.Prepared = true
			t.Active.TaskDir = taskDir
			touchBudgetProgress(t, now)
			t.UpdatedAt = now
			return rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventStageChanged, "prepared private copy; baseline "+string(spec.Baseline), LifecyclePrepared)
		}); err != nil {
			rt.settleUnstarted(taskID, spec, failure(FailurePrepareError, "persist prepared run: "+err.Error()), "persist failed")
			return
		}
	}

	if spec.Spec.CodingSOP != nil && spec.Spec.CodingSOP.Enabled {
		rt.runCodingSOPLifecycle(taskID, origSourceRoot, taskDir, run, spec, runCtx, cancel, w)
		return
	}

	// 启动执行器前的安全步骤边界：晋升暂存策略并核对 opt-in 预算提醒；触发时先记录待处理提醒并停止新派发。
	if err := rt.awaitBudgetGate(runCtx, taskID, spec, UsagePhaseExecute, w); err != nil {
		switch {
		case errors.Is(err, errStopIntent):
			rt.settleStop(taskID, spec)
		case errors.Is(err, context.DeadlineExceeded):
			rt.settleUnstarted(taskID, spec, failure(FailureDeadline, "deadline exceeded while waiting on budget alert"), "deadline exceeded")
		case errors.Is(err, ErrClosed), errors.Is(err, errStaleRun):
		default:
			rt.settleUnstarted(taskID, spec, failure(FailureRunError, err.Error()), "budget gate error")
		}
		return
	}

	// 启动执行器前的安全点：若有已确认待生效调整，立即应用到即将派发的 Execute 并递增授权代次。
	if rt.hasPendingSteer(taskID) {
		if err := rt.applyPendingSteerBeforeExecute(runCtx, taskID, &spec, run); err != nil {
			switch {
			case errors.Is(err, errStopIntent):
				rt.settleStop(taskID, spec)
			case errors.Is(err, ErrClosed), errors.Is(err, errStaleRun), errors.Is(err, ErrStopUnconfirmed):
			default:
				rt.settleUnstarted(taskID, spec, failure(FailureSOPBlocked, err.Error()), "steer apply blocked before execute")
			}
			return
		}
	}

	// 启动前在锁内检查停止意图；取消先于启动则直接确认取消，不调用 Execute。
	rt.mu.Lock()
	t := rt.st.Tasks[taskID]
	if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
		rt.mu.Unlock()
		return
	}
	if t.Stage == StageCancelRequested {
		rt.mu.Unlock()
		rt.finish(taskID, spec.Run, StageCanceled, nil, "canceled before executor start")
		return
	}
	if t.Stage == StagePauseRequested {
		rt.mu.Unlock()
		rt.pauseRun(taskID, spec)
		return
	}
	w.launched = true
	rt.mu.Unlock()
	rt.beginExecutionPhase(taskID, spec, UsagePhaseExecute, StageRunning, "executor launched in container "+run.Identity.Container)

	obs := &runObserver{rt: rt, w: w, taskID: taskID, run: spec.Run, epoch: spec.GrantEpoch, phase: UsagePhaseExecute}
	w.setBudgetPhase(UsagePhaseExecute)
	watchCtx, watchCancel := context.WithCancel(runCtx)
	watchDone := rt.startBudgetWatcher(watchCtx, taskID, spec, UsagePhaseExecute, w)
	resCh := make(chan execResult, 1)
	go func() {
		outcome, err := rt.exec.Execute(runCtx, spec, obs)
		resCh <- execResult{outcome: outcome, err: err}
	}()
	var res execResult
	select {
	case res = <-resCh:
	case <-w.stopCh:
		cancel()
		stopReceipt := rt.bestEffortStop(rt.activeIdentityOf(taskID, spec))
		got, ok := waitBounded(resCh, rt.cfg.StopGrace)
		if !ok {
			watchCancel()
			<-watchDone
			w.setBudgetPhase("")
			rt.syncRunSubagentsFromStop(taskID, spec, stopReceipt, false, "executor did not return within stop grace")
			rt.finish(taskID, spec.Run, StageReconciling, failure(FailureStopUnconfirmed, "executor did not return within stop grace"), "stop unconfirmed; reconciling")
			return
		}
		res = got
	case <-w.budgetStopCh:
		cancel()
		stopReceipt := rt.bestEffortStop(rt.activeIdentityOf(taskID, spec))
		got, ok := waitBounded(resCh, rt.cfg.StopGrace)
		if !ok {
			watchCancel()
			<-watchDone
			w.setBudgetPhase("")
			rt.syncRunSubagentsFromStop(taskID, spec, stopReceipt, false, "executor did not return within stop grace after budget time limit")
			rt.finish(taskID, spec.Run, StageReconciling, failure(FailureStopUnconfirmed, "executor did not return within stop grace after budget time limit"), "budget time limit stop unconfirmed; reconciling")
			return
		}
		res = got
	case <-runCtx.Done():
		stopReceipt := rt.bestEffortStop(rt.activeIdentityOf(taskID, spec))
		got, ok := waitBounded(resCh, rt.cfg.StopGrace)
		if !ok {
			watchCancel()
			<-watchDone
			w.setBudgetPhase("")
			rt.syncRunSubagentsFromStop(taskID, spec, stopReceipt, false, "executor did not return within stop grace after deadline")
			rt.finish(taskID, spec.Run, StageReconciling, failure(FailureStopUnconfirmed, "executor did not return within stop grace after deadline"), "deadline stop unconfirmed; reconciling")
			return
		}
		res = got
	}
	watchCancel()
	<-watchDone
	w.setBudgetPhase("")
	rt.syncRunSubagentsFromOutcome(taskID, spec, res.outcome)

	if f := obs.failed(); f != nil {
		if rt.confirmStopped(taskID, spec) {
			_ = rt.finishUsagePhase(taskID, spec.Run, UsagePhaseExecute)
			kind, msg := observerFailureKind(f)
			rt.settle(taskID, spec, StageFailed, failure(kind, f.Error()), msg, nil)
		}
		return
	}
	if !rt.confirmStopped(taskID, spec) {
		return
	}
	_ = rt.finishUsagePhase(taskID, spec.Run, UsagePhaseExecute)
	stage, _ := rt.stageOf(taskID)
	if stage == StageCancelRequested {
		rt.finish(taskID, spec.Run, StageCanceled, nil, "executor stopped and cleanup confirmed; canceled")
		return
	}
	if stage == StagePauseRequested {
		rt.pauseRun(taskID, spec)
		return
	}
	if budgetStop := w.getBudgetStopReason(); budgetStop != "" {
		rt.settle(taskID, spec, StageFailed, failure(FailureBudgetTimeLimit, budgetStop), "budget time limit reached; executor confirmed stopped", nil)
		return
	}
	switch {
	case res.err != nil:
		rt.settle(taskID, spec, StageFailed, failure(FailureRunError, res.err.Error()), "executor error", nil)
	case res.outcome.Identity.Run != "" && (res.outcome.Identity.Run != spec.Run || res.outcome.Identity.Task != spec.Task || res.outcome.Identity.GrantEpoch != spec.GrantEpoch):
		rt.settle(taskID, spec, StageFailed, failure(FailureStaleOutcome, fmt.Sprintf("outcome identity %+v does not match run", res.outcome.Identity)), "stale outcome ignored", nil)
	case res.outcome.Status == runmodel.StatusFailed:
		rt.settle(taskID, spec, StageFailed, failure(FailureRunFailed, outcomeDetail(res.outcome)), "run failed", nil)
	case res.outcome.Status == runmodel.StatusStopped:
		kind, text := FailureRunStopped, "run stopped"
		if w.deadlineHit.Load() || errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			kind, text = FailureDeadline, "deadline exceeded"
		}
		rt.settle(taskID, spec, StageFailed, failure(kind, outcomeDetail(res.outcome)), text, nil)
	case res.outcome.Status == runmodel.StatusClaimedComplete:
		// 写入者确认停机后的安全步骤边界：若有已确认待生效调整，优先冻结检查点并交接新 run 执行。
		if rt.handoffPendingSteerAfterRun(taskID, spec, nil, nil) {
			return
		}
		// 写入者确认停机后的安全步骤边界：若有未决或新触发预算提醒，在冻结验收前暂停等待用户决定。
		if err := rt.awaitBudgetGate(runCtx, taskID, spec, "verify", w); err != nil {
			switch {
			case errors.Is(err, errStopIntent):
				rt.settleStop(taskID, spec)
			case errors.Is(err, context.DeadlineExceeded):
				rt.settle(taskID, spec, StageFailed, failure(FailureDeadline, "deadline exceeded while waiting on budget alert"), "deadline exceeded", nil)
			case errors.Is(err, ErrClosed), errors.Is(err, errStaleRun):
			default:
				rt.settle(taskID, spec, StageFailed, failure(FailureRunError, err.Error()), "budget gate error", nil)
			}
			return
		}
		rt.freezeAndVerify(taskID, taskDir, spec, w)
	default:
		rt.settle(taskID, spec, StageFailed, failure(FailureRunError, "unknown execution status "+string(res.outcome.Status)), "unknown outcome", nil)
	}
}

func observerFailureKind(err error) (FailureKind, string) {
	switch {
	case errors.Is(err, ErrLimit):
		return FailureEventBudget, "event budget exhausted; executor stopped"
	case errors.Is(err, ErrStorage):
		return FailureStorageError, "event storage unavailable; executor stopped"
	default:
		return FailureRunError, "observer rejected; executor stopped"
	}
}

func failure(kind FailureKind, reason string) *Failure {
	return &Failure{Kind: kind, Reason: truncate(reason, 1024)}
}

func outcomeDetail(o runmodel.ExecutionOutcome) string {
	return fmt.Sprintf("status=%s exit=%d end_reason=%s %s", o.Status, o.ExitCode, o.EndReason, o.Detail)
}

func waitBounded(ch <-chan execResult, d time.Duration) (execResult, bool) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r, true
	case <-timer.C:
		return execResult{}, false
	}
}

func ctxWithWorkerStop(parent context.Context, w *runWorker, timeout time.Duration) (context.Context, context.CancelFunc) {
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, timeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	if w == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-w.stopCh:
			cancel()
		case <-w.budgetStopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func ctxWithBudgetStop(parent context.Context, w *runWorker) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if w == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-w.budgetStopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// runWithBudgetStopGrace 在非执行器阶段（Prepare / Freeze / Verify / SOP 非执行器节点）上执行显式时间硬停监督：
// 收到 budgetStopCh 后取消子上下文并在 stopGrace 内等待收拢；超时未返回时标为 stopUnconfirmed，
// 由调用方进入 reconciling，绝不把超时误判为已停，也不自动启动新任务。
func runWithBudgetStopGrace[T any](
	ctx context.Context,
	cancel context.CancelFunc,
	w *runWorker,
	stopGrace time.Duration,
	fn func() (T, error),
) (T, error, bool) {
	type callOut struct {
		val T
		err error
	}
	doneCh := make(chan callOut, 1)
	go func() {
		v, err := fn()
		doneCh <- callOut{val: v, err: err}
	}()
	var budgetStopCh <-chan struct{}
	if w != nil {
		budgetStopCh = w.budgetStopCh
	}
	select {
	case out := <-doneCh:
		return out.val, out.err, false
	case <-budgetStopCh:
		if cancel != nil {
			cancel()
		}
		timer := time.NewTimer(stopGrace)
		defer timer.Stop()
		select {
		case out := <-doneCh:
			return out.val, out.err, false
		case <-timer.C:
			var zero T
			return zero, ErrStopUnconfirmed, true
		}
	}
}

func (rt *Runtime) bestEffortStop(id runmodel.RunIdentity) runmodel.StopReceipt {
	ctx, cancel := context.WithTimeout(context.Background(), rt.cfg.StopGrace)
	defer cancel()
	receipt, _ := rt.exec.Stop(ctx, id)
	return receipt
}

func (rt *Runtime) activeIdentityOf(taskID string, spec runmodel.RunSpec) runmodel.RunIdentity {
	id := identityOf(spec)
	rt.mu.Lock()
	if t := rt.st.Tasks[taskID]; t != nil && t.Active != nil && t.Active.Spec.Run == spec.Run && t.Active.Spec.GrantEpoch == spec.GrantEpoch {
		id = t.Active.Identity
	}
	rt.mu.Unlock()
	return id
}

// confirmStopped 在 Execute 返回后再次以 Stop（必要时 Reconcile）确认写入者已停止；
// 未确认则任务进入 reconciling，保留所有未确认子运行状态并禁止重试。
func (rt *Runtime) confirmStopped(taskID string, spec runmodel.RunSpec) bool {
	ctx, cancel := context.WithTimeout(context.Background(), rt.cfg.StopGrace)
	defer cancel()
	id := rt.activeIdentityOf(taskID, spec)
	receipt, err := rt.exec.Stop(ctx, id)
	pending := rt.dispatchPending(taskID)
	if err == nil && receipt.Stopped && sameIdentity(receipt.Identity, spec) {
		rt.syncRunSubagentsFromStop(taskID, spec, receipt, true, receipt.Reason)
		return true
	}
	obs, oerr := rt.exec.Reconcile(ctx, id)
	bound := sameIdentity(obs.Identity, spec) && (obs.Identity.Dispatch == "" || obs.Identity.Dispatch == id.Dispatch)
	if oerr == nil && bound && (obs.State == runmodel.ObservedTerminated || !pending && obs.State == runmodel.ObservedMissing) {
		_ = rt.mutate(func(st *persisted) error {
			t := st.Tasks[taskID]
			if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run || t.Active.Spec.GrantEpoch != spec.GrantEpoch {
				return nil
			}
			if err := rt.confirmDispatchResult(st, t, t.Active, obs); err != nil {
				return err
			}
			mergeRunSubagentsLocked(t, t.Active, obs.Subagents)
			reconcileRunSubagentsLocked(t.Active, true, obs.State, obs.Detail, rt.now())
			t.UpdatedAt = rt.now()
			return nil
		})
		if err != nil {
			rt.note(taskID, spec.Run, "Stop error "+err.Error()+"; Reconcile confirmed terminated")
		}
		return true
	}
	reason := fmt.Sprintf("stop unconfirmed: stop=%v reconcile=%v state=%s", err, oerr, obs.State)
	_ = rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run || t.Active.Spec.GrantEpoch != spec.GrantEpoch {
			return nil
		}
		if receipt.Identity.Run == "" || sameIdentity(receipt.Identity, spec) {
			mergeRunSubagentsLocked(t, t.Active, receipt.Subagents)
		}
		if obs.Identity.Run == "" || sameIdentity(obs.Identity, spec) {
			mergeRunSubagentsLocked(t, t.Active, obs.Subagents)
		}
		cState := obs.State
		if !cState.Known() {
			cState = runmodel.ObservedUnknown
		}
		reconcileRunSubagentsLocked(t.Active, false, cState, reason, rt.now())
		t.UpdatedAt = rt.now()
		return nil
	})
	rt.finish(taskID, spec.Run, StageReconciling, failure(FailureStopUnconfirmed, reason), "stop unconfirmed; reconciling")
	return false
}

func identityOf(spec runmodel.RunSpec) runmodel.RunIdentity {
	return runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)}
}

func sameIdentity(id runmodel.RunIdentity, spec runmodel.RunSpec) bool {
	return (id.Run == "" || id.Run == spec.Run) &&
		(id.Task == "" || id.Task == spec.Task) &&
		(id.GrantEpoch == 0 || id.GrantEpoch == spec.GrantEpoch) &&
		(id.Container == "" || id.Container == ContainerPrefix+string(spec.Run))
}

func (rt *Runtime) note(taskID string, run runmodel.RunID, text string) {
	_ = rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != run {
			return nil
		}
		return rt.appendEvent(st, t, run, t.GrantEpoch, EventRecovered, text)
	})
}

// setStage 推进活跃阶段；cancel_requested 一旦持久化就不被后续阶段覆盖。
func (rt *Runtime) setStage(taskID string, run runmodel.RunID, stage Stage, text string) error {
	return rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != run {
			return errStaleRun
		}
		if (t.Stage == StageCancelRequested || t.Stage == StagePauseRequested) && stage != t.Stage && stage != StageCanceled && stage != StagePaused {
			return nil
		}
		t.Stage = stage
		t.UpdatedAt = rt.now()
		return rt.appendEvent(st, t, run, t.GrantEpoch, EventStageChanged, text)
	})
}

// finish 把当前 run 收敛到终态或 reconciling；只对匹配的 run 生效，不判断停止意图。
func (rt *Runtime) finish(taskID string, run runmodel.RunID, stage Stage, f *Failure, text string) error {
	err := rt.mutate(func(st *persisted) error { return rt.endRun(st, taskID, run, stage, f, text) })
	rt.recordError(err)
	rt.recordStorageFault(taskID, run, err)
	return err
}

// settleUnstarted 收敛执行器启动前的 run，停止意图在同一事务内裁决，迟到的 Prepare 结果不能覆盖它。
// 写入者从未启动，取消无需停止确认，直接归 canceled。暂停只有在准备副本已持久记录后才有可冻结的检查点；
// 这里没有，所以明确以 checkpoint_error 结束 run，不伪造 paused，也不释放未确认的清理责任。
func (rt *Runtime) settleUnstarted(taskID string, spec runmodel.RunSpec, f *Failure, text string) {
	err := rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
			return nil
		}
		switch t.Stage {
		case StageCancelRequested:
			return rt.endRun(st, taskID, spec.Run, StageCanceled, nil, "canceled before executor start; late outcome dropped: "+text)
		case StagePauseRequested:
			return rt.endRun(st, taskID, spec.Run, StageFailed,
				failure(FailureCheckpointError, "pause requested before the prepared work copy was recorded; nothing to checkpoint; Retry starts a new run"),
				"pause not possible before executor start; run ended without pause: "+text)
		}
		return rt.endRun(st, taskID, spec.Run, StageFailed, f, text)
	})
	rt.recordError(err)
	rt.recordStorageFault(taskID, spec.Run, err)
}

// settle 在写入者已停止后落盘 run 结论，停止意图优先：已持久化的 cancel_requested / pause_requested
// 不被迟到的成功或失败覆盖。before 在同一事务内写入附带证据（如 Verification），不会留下“已取消却带验收结论”的状态。
func (rt *Runtime) settle(taskID string, spec runmodel.RunSpec, stage Stage, f *Failure, text string, before func(*taskRecord)) {
	err := rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
			return nil
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
			return errStopIntent
		}
		if before != nil {
			before(t)
		}
		return rt.endRun(st, taskID, spec.Run, stage, f, text)
	})
	if errors.Is(err, errStopIntent) {
		rt.settleStop(taskID, spec)
		return
	}
	rt.recordError(err)
	rt.recordStorageFault(taskID, spec.Run, err)
}

// settleStop 按已持久化的停止意图收敛当前 run：cancel_requested → canceled；pause_requested → 检查点 paused。
func (rt *Runtime) settleStop(taskID string, spec runmodel.RunSpec) {
	if stage, _ := rt.stageOf(taskID); stage == StagePauseRequested {
		rt.pauseRun(taskID, spec)
		return
	}
	_ = rt.finish(taskID, spec.Run, StageCanceled, nil, "writer stopped and cleanup confirmed; canceled")
}

func (rt *Runtime) recordError(err error) {
	if err == nil {
		return
	}
	rt.mu.Lock()
	rt.lastError = err
	rt.mu.Unlock()
}

// endRun 是 finish 的事务体。
func (rt *Runtime) endRun(st *persisted, taskID string, run runmodel.RunID, stage Stage, f *Failure, text string) error {
	t := st.Tasks[taskID]
	if t == nil || t.Active == nil || t.Active.Spec.Run != run {
		return nil
	}
	t.Stage = stage
	t.UpdatedAt = rt.now()
	if f != nil {
		f.Run, f.At = run, rt.now()
		t.Failure = f
	} else {
		t.Failure = nil
	}
	now := rt.now()
	rt.resolvePending(t, run, t.Active.Spec.GrantEpoch, "run ended")
	rt.finishBudgetRun(t, run, stage, now)
	t.UpdatedAt = now
	if err := rt.appendEvent(st, t, run, t.GrantEpoch, EventStageChanged, text); err != nil {
		return err
	}
	if f != nil {
		if err := rt.appendEvent(st, t, run, t.GrantEpoch, EventFailed, string(f.Kind)+": "+f.Reason); err != nil {
			return err
		}
	}
	if stage != StageReconciling {
		if err := rt.markDispatchUnknown(st, t); err != nil {
			return err
		}
	}
	if stage == StageReconciling {
		// 停止未确认：保留 run 身份、活跃名额与待生效调整（不派发、不丢失），供 Reconcile 清理；禁止重试与新 run。
		return nil
	}
	if stage == StageCanceled {
		rt.closePendingSteer(t, runmodel.SteerStatusCanceled, "task canceled", now)
	} else {
		rt.closePendingSteer(t, runmodel.SteerStatusInterrupted, "run ended before steer safe point", now)
	}
	if err := rt.finishUsageRun(t, run); err != nil {
		return err
	}
	last := *t.Active
	t.LastRun = &last
	t.Active = nil
	if st.ActiveTask == taskID {
		st.ActiveTask = ""
	}
	return nil
}

// freezeAndVerify 依次冻结候选并验收。验证 ctx 同时绑定 worker 的停止信号与预算硬停信号：
// Cancel/Pause 或显式 StopInFlightOnTimeLimit 命中时，Freeze/Check 立即收到取消；
// 若未在 StopGrace 内确认返回则进入 reconciling。每个落盘点都经 settle，用户停止意图优先于预算硬停与迟到结果。
func (rt *Runtime) freezeAndVerify(taskID, taskDir string, spec runmodel.RunSpec, w *runWorker) {
	if rt.stopRequested(taskID) {
		rt.settleStop(taskID, spec)
		return
	}
	if budgetStop := w.getBudgetStopReason(); budgetStop != "" {
		rt.settle(taskID, spec, StageFailed, failure(FailureBudgetTimeLimit, budgetStop), "budget time limit reached before verification; stopped", nil)
		return
	}
	ctx, cancel := ctxWithWorkerStop(context.Background(), w, rt.cfg.VerifyTimeout)
	defer cancel()

	w.setBudgetPhase("freeze")
	rt.setBudgetCallBaseline(taskID, spec.Run, true)
	verifyWatchCtx, verifyWatchCancel := context.WithCancel(ctx)
	defer verifyWatchCancel()
	verifyWatchDone := rt.startBudgetWatcher(verifyWatchCtx, taskID, spec, "freeze", w)
	watchStopped := false
	stopVerifyWatch := func() {
		if !watchStopped {
			watchStopped = true
			verifyWatchCancel()
			<-verifyWatchDone
			w.setBudgetPhase("")
			rt.setBudgetCallBaseline(taskID, spec.Run, false)
		}
	}
	defer stopVerifyWatch()

	if err := rt.setStage(taskID, spec.Run, StageFreezing, "executor claimed complete; writer stopped; freezing candidate"); err != nil {
		return
	}
	cand, err, stopUnconfirmed := runWithBudgetStopGrace(ctx, cancel, w, rt.cfg.StopGrace, func() (runmodel.Candidate, error) {
		return rt.ver.Freeze(ctx, spec)
	})
	if stopUnconfirmed {
		stopVerifyWatch()
		rt.finish(taskID, spec.Run, StageReconciling, failure(FailureStopUnconfirmed, "verifier freeze did not return within stop grace after budget time limit"), "budget time limit stop unconfirmed during freeze; reconciling")
		return
	}
	if rt.stopRequested(taskID) {
		stopVerifyWatch()
		rt.settleStop(taskID, spec)
		return
	}
	if budgetStop := w.getBudgetStopReason(); budgetStop != "" {
		stopVerifyWatch()
		rt.settle(taskID, spec, StageFailed, failure(FailureBudgetTimeLimit, budgetStop), "budget time limit reached during freeze; verifier confirmed stopped", nil)
		return
	}
	switch {
	case err != nil:
		rt.settle(taskID, spec, StageFailed, failure(FailureFreezeError, err.Error()), "freeze failed", nil)
		return
	case !cand.BelongsTo(spec) || cand.ID == "" || cand.TreeDigest == "":
		rt.settle(taskID, spec, StageFailed, failure(FailureFreezeError, "candidate does not bind to this run/spec"), "candidate rejected", nil)
		return
	}
	var candContentDigest string
	if candDir, ok := frozenCandidateDir(taskDir, spec.Spec.Workspace.Root); ok {
		dig, digErr := computeFrozenDirDigest(ctx, candDir, rt.cfg.TreeBudget)
		if digErr != nil {
			rt.settle(taskID, spec, StageFailed, failure(FailureFreezeError, "hash frozen candidate: "+digErr.Error()), "hash frozen candidate failed", nil)
			return
		}
		candContentDigest = dig
	}
	err = rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
			return errStaleRun
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
			return errStopIntent
		}
		now := rt.now()
		t.Candidate = &cand
		t.CandidateContentDigest = candContentDigest
		t.Stage = StageVerifying
		if t.Budget != nil {
			t.Budget.CallBaselineAt = now
		}
		t.UpdatedAt = now
		return rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventStageChanged, "candidate "+string(cand.ID)+" frozen; verifying")
	})
	if errors.Is(err, errStopIntent) {
		stopVerifyWatch()
		rt.settleStop(taskID, spec)
		return
	}
	if err != nil {
		rt.settle(taskID, spec, StageFailed, failure(FailureFreezeError, "persist candidate: "+err.Error()), "persist failed", nil)
		return
	}
	w.setBudgetPhase("verify")
	w.pokeBudget()
	res, err, stopUnconfirmed := runWithBudgetStopGrace(ctx, cancel, w, rt.cfg.StopGrace, func() (runmodel.VerificationResult, error) {
		return rt.ver.Check(ctx, spec, cand)
	})
	if stopUnconfirmed {
		stopVerifyWatch()
		rt.finish(taskID, spec.Run, StageReconciling, failure(FailureStopUnconfirmed, "verifier check did not return within stop grace after budget time limit"), "budget time limit stop unconfirmed during verify; reconciling")
		return
	}
	stopVerifyWatch()
	if rt.stopRequested(taskID) {
		rt.settleStop(taskID, spec)
		return
	}
	if budgetStop := w.getBudgetStopReason(); budgetStop != "" {
		rt.settle(taskID, spec, StageFailed, failure(FailureBudgetTimeLimit, budgetStop), "budget time limit reached during verify; verifier confirmed stopped", nil)
		return
	}
	if err != nil {
		rt.settle(taskID, spec, StageFailed, failure(FailureCheckError, err.Error()), "check failed", nil)
		return
	}
	// 所有结论同样严格绑定 run/candidate/已登记摘要；不绑定的结果不落盘，但失败原因保留验收器的真实原因与实际/预期摘要。
	if !res.BelongsTo(cand) || !res.Verdict.Known() || (spec.Spec.Verification.Digest != "" && res.VerifierDigest != spec.Spec.Verification.Digest) {
		rt.settle(taskID, spec, StageFailed, failure(FailureCheckError, fmt.Sprintf("result not bound: candidate=%s run=%s verdict=%s digest=%s registered=%s: %s", res.Candidate, res.Run, res.Verdict, res.VerifierDigest, spec.Spec.Verification.Digest, res.Reason)), "unbound verification result", nil)
		return
	}
	if rt.handoffPendingSteerAfterRun(taskID, spec, &cand, &res) {
		return
	}
	res = enforceBoundSteerAssertions(ctx, taskDir, spec, res, rt.cfg.TreeBudget)
	if isPendingSteerVerificationResult(spec, res) {
		rt.settlePendingReview(taskID, spec, cand, res, nil, candContentDigest)
		return
	}
	res = enforceSteerAcceptancePending(spec, res)
	keep := func(t *taskRecord) { t.Verification = &res }
	switch res.Verdict {
	case runmodel.VerdictVerified:
		rt.settle(taskID, spec, StageSucceeded, nil, "verified", keep)
	case runmodel.VerdictRejected:
		rt.settle(taskID, spec, StageVerificationFail, failure(FailureVerificationRejected, res.Reason), "verification rejected", keep)
	default:
		rt.settle(taskID, spec, StageFailed, failure(FailureVerificationInconclusive, res.Reason), "verification inconclusive", keep)
	}
}

// reconcileTask 查询原委托，只有显式核对才可以清理仍在运行的写入者。
func (rt *Runtime) reconcileTask(ctx context.Context, taskID string, cleanup bool) error {
	run, ok := rt.snapshotRun(taskID)
	if !ok {
		return ErrStage
	}
	spec := run.Spec
	id := rt.activeIdentityOf(taskID, spec)
	if err := rt.setStage(taskID, spec.Run, StageReconciling, "reconciling residual run "+string(spec.Run)); err != nil {
		return err
	}
	obs, err := rt.exec.Reconcile(ctx, id)
	if err != nil {
		rt.markReconcileWithSubagents(taskID, spec, nil, runmodel.ObservedUnknown, "reconcile error: "+err.Error())
		return fmt.Errorf("%w: reconcile: %v", ErrStopUnconfirmed, err)
	}
	if !sameIdentity(obs.Identity, spec) || (obs.Identity.Dispatch != "" && obs.Identity.Dispatch != id.Dispatch) {
		rt.markReconcileWithSubagents(taskID, spec, nil, runmodel.ObservedUnknown, "reconcile returned foreign identity")
		return fmt.Errorf("%w: foreign identity", ErrStopUnconfirmed)
	}
	if obs.State == runmodel.ObservedMissing && hasUnconfirmedDispatch(run) {
		obs.State = runmodel.ObservedUnknown
		obs.Detail = "accepted delegation is missing its execution record; writer stop remains unconfirmed"
	}
	rt.mu.Lock()
	storageFaultErr := rt.storageFault
	storageFaultMatch := storageFaultErr != nil && rt.storageFaultTask == taskID
	rt.mu.Unlock()
	switch obs.State {
	case runmodel.ObservedTerminated, runmodel.ObservedMissing:
		if err := rt.mutate(func(st *persisted) error {
			t := st.Tasks[taskID]
			if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run || t.Active.Spec.GrantEpoch != spec.GrantEpoch {
				return nil
			}
			if err := rt.confirmDispatchResult(st, t, t.Active, obs); err != nil {
				return err
			}
			mergeRunSubagentsLocked(t, t.Active, obs.Subagents)
			reconcileRunSubagentsLocked(t.Active, true, obs.State, obs.Detail, rt.now())
			t.UpdatedAt = rt.now()
			return nil
		}); err != nil {
			return err
		}
		f := failure(FailureInterrupted, "run interrupted by restart; no residual container ("+string(obs.State)+")")
		msg := "residual run confirmed gone"
		if storageFaultMatch {
			f = failure(FailureStorageError, "storage unavailable during run settlement ("+storageFaultErr.Error()+"); no residual container ("+string(obs.State)+")")
			msg = "storage fault reconciled; residual run confirmed gone"
		}
		return rt.reconcileStoppedPrompts(taskID, run, f, msg)
	case runmodel.ObservedRunning:
		if !cleanup {
			rt.markReconcileWithSubagents(taskID, spec, obs.Subagents, runmodel.ObservedRunning, "reconcile observed the original run is still running")
			return nil
		}
		receipt, err := rt.exec.Stop(ctx, id)
		if err != nil || !receipt.Stopped || !sameIdentity(receipt.Identity, spec) {
			var subList []runmodel.SubagentState
			if receipt.Identity.Run == "" || sameIdentity(receipt.Identity, spec) {
				subList = receipt.Subagents
			}
			rt.markReconcileWithSubagents(taskID, spec, subList, runmodel.ObservedRunning, fmt.Sprintf("residual container still running; stop=%v receipt=%+v", err, receipt))
			return fmt.Errorf("%w: residual container not stopped", ErrStopUnconfirmed)
		}
		rt.syncRunSubagentsFromStop(taskID, spec, receipt, true, receipt.Reason)
		f := failure(FailureInterrupted, "run interrupted by restart; residual container stopped during reconcile")
		msg := "residual run stopped"
		if storageFaultMatch {
			f = failure(FailureStorageError, "storage unavailable during run settlement ("+storageFaultErr.Error()+"); residual container stopped during reconcile")
			msg = "storage fault reconciled; residual run stopped"
		}
		return rt.reconcileStoppedPrompts(taskID, run, f, msg)
	default:
		rt.markReconcileWithSubagents(taskID, spec, obs.Subagents, runmodel.ObservedUnknown, "reconcile state unknown: "+obs.Detail)
		return fmt.Errorf("%w: reconcile state unknown", ErrStopUnconfirmed)
	}
}

func (rt *Runtime) reconcileStoppedPrompts(taskID string, run *runRecord, f *Failure, msg string) error {
	_, err := roleprompt.RestoreCoding(run.CodingPrompts)
	return rt.finishAfterPromptCheck(taskID, run.Spec.Run, err, f, msg)
}

func (rt *Runtime) finishAfterPromptCheck(taskID string, run runmodel.RunID, promptErr error, f *Failure, msg string) error {
	if promptErr == nil {
		return rt.finish(taskID, run, StageFailed, f, msg)
	}
	err := rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != run {
			return nil
		}
		if t.Stage == StageCancelRequested {
			return rt.endRun(st, taskID, run, StageCanceled, nil, "已确认运行停止并取消")
		}
		reason := roleprompt.ErrCodingSnapshotUnavailable.Error()
		return rt.endRun(st, taskID, run, StageReconciling, failure(FailurePromptSnapshot, reason), reason)
	})
	rt.recordError(err)
	rt.recordStorageFault(taskID, run, err)
	return err
}

func (rt *Runtime) markReconcileWithSubagents(taskID string, spec runmodel.RunSpec, subagents []runmodel.SubagentState, containerState runmodel.ObservedState, text string) {
	_ = rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
			return nil
		}
		if t.Active.Spec.GrantEpoch == spec.GrantEpoch {
			mergeRunSubagentsLocked(t, t.Active, subagents)
			reconcileRunSubagentsLocked(t.Active, false, containerState, text, rt.now())
		}
		t.Failure = failure(FailureStopUnconfirmed, text)
		t.UpdatedAt = rt.now()
		return rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventRecovered, text)
	})
}

// runObserver 是绑定单个 run 与授权代次的 Observer 实现。
type runObserver struct {
	rt      *Runtime
	w       *runWorker
	taskID  string
	run     runmodel.RunID
	epoch   uint64
	phase   string
	fmu     sync.Mutex
	failure error
}

func (o *runObserver) failed() error {
	o.fmu.Lock()
	defer o.fmu.Unlock()
	return o.failure
}

func (o *runObserver) fail(err error) error {
	o.fmu.Lock()
	if o.failure == nil {
		o.failure = err
	}
	o.fmu.Unlock()
	return err
}

// Emit 持久化执行器事件。run 不匹配、预算耗尽或写失败都返回错误，Executor 必须停止。
func (o *runObserver) Emit(ev runmodel.ProgressEvent) error {
	if f := o.failed(); f != nil {
		return f
	}
	if !ev.Kind.Known() {
		return o.fail(fmt.Errorf("%w: unknown event kind %q", ErrInvalid, ev.Kind))
	}
	if ev.Run != "" && ev.Run != o.run {
		return o.fail(fmt.Errorf("%w: event bound to run %s, observer is %s", ErrStage, ev.Run, o.run))
	}
	if ev.Kind == runmodel.EventUsage {
		if ev.Usage == nil {
			return o.fail(fmt.Errorf("%w: usage event missing evidence", ErrInvalid))
		}
		if err := o.rt.recordUsage(o.taskID, o.run, o.phase, *ev.Usage); err != nil {
			return o.fail(err)
		}
		return nil
	}
	if ev.Tool != nil && !ev.Tool.ValidFor(runmodel.TaskID(o.taskID), o.run, o.phase) {
		return o.fail(fmt.Errorf("%w: tool event belongs to another delegation", ErrRevision))
	}
	if ev.Dispatch != nil {
		status := ev.Dispatch.Status
		if ev.Dispatch.ID != runmodel.DispatchFor(runmodel.TaskID(o.taskID), o.run, o.phase) ||
			!(ev.Kind == runmodel.EventRunStarted && status == runmodel.DispatchAccepted ||
				ev.Kind == runmodel.EventRunEnded && (status == runmodel.DispatchReported || status == runmodel.DispatchUnknown)) {
			return o.fail(fmt.Errorf("%w: invalid dispatch receipt", ErrInvalid))
		}
	}
	ev.Tool = copyToolReceipt(ev.Tool)
	if ev.Command != "" && validateCommandID(string(ev.Command)) != nil {
		return o.fail(fmt.Errorf("%w: invalid event command", ErrInvalid))
	}
	text := ev.Text
	switch ev.Kind {
	case runmodel.EventCommandFinished:
		text = fmt.Sprintf("exit=%d %s", ev.ExitCode, text)
	case runmodel.EventCommandStarted:
		text = "command started " + text
	}
	err := o.rt.emitExecutorEvent(o, ev, text)
	if err != nil {
		return o.fail(err)
	}
	return nil
}

// Permission 登记权限请求并等候有界回复。run/epoch 不匹配、取消、超时与关闭都解除阻塞并返回错误。
func (o *runObserver) Permission(ctx context.Context, req runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	if req.Run != o.run || req.Command == "" || (req.Tool != nil && !req.Tool.ValidFor(runmodel.TaskID(o.taskID), o.run, o.phase)) {
		return runmodel.PermissionDecision{}, fmt.Errorf("%w: permission request not bound to run %s", ErrRevision, o.run)
	}
	key := string(req.Command)
	ch := make(chan struct{})
	o.rt.mu.Lock()
	if o.rt.closing {
		o.rt.mu.Unlock()
		return runmodel.PermissionDecision{}, ErrClosed
	}
	if _, dup := o.rt.waiters[key]; dup {
		o.rt.mu.Unlock()
		return runmodel.PermissionDecision{}, fmt.Errorf("%w: permission ref %s reused", ErrConflict, req.Command)
	}
	o.rt.waiters[key] = ch
	o.rt.mu.Unlock()
	defer func() {
		o.rt.mu.Lock()
		o.rt.wake(key)
		o.rt.mu.Unlock()
	}()
	err := o.rt.mutate(func(st *persisted) error {
		t := st.Tasks[o.taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != o.run {
			return fmt.Errorf("%w: run %s is no longer active", ErrStage, o.run)
		}
		if t.Stage == StageCancelRequested {
			return fmt.Errorf("%w: run is being canceled", ErrStage)
		}
		if req.GrantEpoch == 0 || req.GrantEpoch != t.GrantEpoch || req.GrantEpoch != t.Active.Spec.GrantEpoch {
			return fmt.Errorf("%w: request epoch %d, current %d", ErrRevision, req.GrantEpoch, t.GrantEpoch)
		}
		if err := o.rt.checkReviewedPlanTime(t.Active.Spec); err != nil {
			return err
		}
		for _, used := range t.UsedPermissions {
			if used == key {
				return fmt.Errorf("%w: permission ref %s already used", ErrConflict, req.Command)
			}
		}
		if open, total := openPermissions(t); open >= o.rt.cfg.MaxPending || total >= maxPermissionHistory {
			return fmt.Errorf("%w: %d pending permissions of %d recorded", ErrLimit, open, total)
		}
		req.Tool = copyToolReceipt(req.Tool)
		t.Pending = append(t.Pending, pendingRecord{Request: req, At: o.rt.now()})
		if len(t.UsedPermissions) < 256 {
			t.UsedPermissions = append(t.UsedPermissions, key)
		}
		t.UpdatedAt = o.rt.now()
		_, err := o.rt.appendPermissionEvent(st, t, req, EventPermissionRequested, fmt.Sprintf("permission %s requested", req.Command), "")
		return err
	})
	if err != nil {
		return runmodel.PermissionDecision{}, err
	}
	timer := time.NewTimer(o.rt.cfg.PermissionTimeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		o.resolve(key, "timeout", LifecycleReasonApprovalTimeout)
		if dec, ok := o.decided(key, req); ok {
			return dec, nil
		}
		return runmodel.PermissionDecision{}, fmt.Errorf("%w: permission %s timed out", ErrPermission, req.Command)
	case <-ctx.Done():
		o.resolve(key, "canceled", LifecycleReasonApprovalCanceled)
		return runmodel.PermissionDecision{}, fmt.Errorf("%w: run context ended: %v", ErrPermission, ctx.Err())
	}
	if o.rt.beforeDecide != nil {
		o.rt.beforeDecide()
	}
	if dec, ok := o.decided(key, req); ok {
		return dec, nil
	}
	return runmodel.PermissionDecision{}, fmt.Errorf("%w: permission %s resolved without allow (%s)", ErrPermission, req.Command, o.reason(key))
}

func (o *runObserver) pending(key string) *pendingRecord {
	o.rt.mu.Lock()
	defer o.rt.mu.Unlock()
	t := o.rt.st.Tasks[o.taskID]
	if t == nil {
		return nil
	}
	for i := range t.Pending {
		if string(t.Pending[i].Request.Command) == key {
			return &t.Pending[i]
		}
	}
	return nil
}

// decided 在同一把锁内校验授权仍然有效：run 未被取代、授权代次未撤销、没有停止意图。
// 已提交的 allow 回执保留作审计，但撤销后不得再放行。
func (o *runObserver) decided(key string, req runmodel.PermissionRequest) (runmodel.PermissionDecision, bool) {
	o.rt.mu.Lock()
	defer o.rt.mu.Unlock()
	t := o.rt.st.Tasks[o.taskID]
	if t == nil || t.Active == nil || t.Active.Spec.Run != o.run || t.GrantEpoch != req.GrantEpoch || t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
		return runmodel.PermissionDecision{}, false
	}
	if o.rt.checkReviewedPlanTime(t.Active.Spec) != nil {
		return runmodel.PermissionDecision{}, false
	}
	for i := range t.Pending {
		if p := &t.Pending[i]; string(p.Request.Command) == key && p.Decision != nil && p.Decision.Matches(req) {
			return *p.Decision, true
		}
	}
	return runmodel.PermissionDecision{}, false
}

func (o *runObserver) reason(key string) string {
	if p := o.pending(key); p != nil && p.Reason != "" {
		return p.Reason
	}
	return "no decision"
}

func (o *runObserver) resolve(key, reason string, lifecycleReason LifecycleReason) {
	_ = o.rt.mutate(func(st *persisted) error {
		t := st.Tasks[o.taskID]
		if t == nil {
			return nil
		}
		for i := range t.Pending {
			p := &t.Pending[i]
			if string(p.Request.Command) == key && p.Decision == nil && p.Reason == "" {
				p.Reason = reason
				t.UpdatedAt = o.rt.now()
				_, err := o.rt.appendPermissionEvent(st, t, p.Request, EventPermissionResolved, reason, lifecycleReason)
				return err
			}
		}
		return nil
	})
}
