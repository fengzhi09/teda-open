package taskruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

func makeSubagentForSpec(spec runmodel.RunSpec, goalID, rootSess, parentSess, childSess string, depth int, cancelable bool, lc runmodel.SubagentLifecycle) runmodel.SubagentState {
	now := time.Now().UTC()
	mode := runmodel.SubagentControlObservedOnly
	scope := runmodel.SubagentCancelScopeRunContainerOnly
	if cancelable {
		mode = runmodel.SubagentControlCancelable
		scope = runmodel.SubagentCancelScopeSessionAndContainer
	}
	return runmodel.SubagentState{
		GoalID:          goalID,
		Task:            spec.Task,
		ParentRun:       spec.Run,
		GrantEpoch:      spec.GrantEpoch,
		LaunchIdentity:  ContainerPrefix + string(spec.Run),
		RootSession:     rootSess,
		SessionID:       childSess,
		ParentSessionID: parentSess,
		Depth:           depth,
		Title:           "子运行-" + childSess,
		Lifecycle:       lc,
		Observable:      true,
		Cancelable:      cancelable,
		ControlMode:     mode,
		CancelScope:     scope,
		CancelState:     runmodel.SubagentCancelNotRequested,
		ReconcileState:  runmodel.SubagentReconcileActive,
		FirstSeenAt:     now,
		UpdatedAt:       now,
	}
}

func waitSubagentStage(t *testing.T, rt *Runtime, taskID string, want Stage) TaskView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, err := rt.Get(context.Background(), taskID)
		if err == nil && v.Stage == want {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	v, _ := rt.Get(context.Background(), taskID)
	t.Fatalf("task %s stage=%s, want %s (failure=%+v)", taskID, v.Stage, want, v.Failure)
	return TaskView{}
}

func TestSubagentPersistenceUnconfirmedStopRestartAndReconcileBlocksRedispatch(t *testing.T) {
	dir := stateDir(t)
	root := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	announced := make(chan struct{})
	ex := &fakeExecutor{
		block:     make(chan struct{}),
		stopOK:    false,
		reconcile: runmodel.ObservedRunning,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			sa1 := makeSubagentForSpec(spec, "goal-rec", "root-r", "root-r", "child-cancel", 1, true, runmodel.SubagentStateRunning)
			sa2 := makeSubagentForSpec(spec, "goal-rec", "root-r", "root-r", "child-obs", 1, false, runmodel.SubagentStateRunning)
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventNativeSubagent, Text: "subagent=child-cancel", Subagent: &sa1, At: time.Now()}); err != nil {
				t.Errorf("emit sa1: %v", err)
			}
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventNativeSubagent, Text: "subagent=child-obs", Subagent: &sa2, At: time.Now()}); err != nil {
				t.Errorf("emit sa2: %v", err)
			}
			close(announced)
		},
	}

	rt, err := New(Config{Dir: dir, Executor: ex, Preparer: fakePrep{root: root}, Verifier: &fakeVer{verdict: runmodel.VerdictVerified}, StopGrace: 150 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	spec := testSpec(root)
	spec.GoalID = "goal-rec"
	v, err := rt.Submit(context.Background(), "cmd-sub-1", spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	<-announced

	// 检查运行期结构化子运行已持久且继承父时间预算与目标预算引用
	live, err := rt.Get(context.Background(), v.ID)
	if err != nil || live.ActiveRun == nil || len(live.ActiveRun.Subagents) != 2 {
		t.Fatalf("live active subagents = %+v, err=%v", live.ActiveRun, err)
	}
	for _, sa := range live.ActiveRun.Subagents {
		if sa.InheritedDeadlineAt == nil || sa.InheritedBudgetRef != "goal-rec" || sa.GoalID != "goal-rec" {
			t.Fatalf("subagent missing inherited deadline or goal budget ref: %+v", sa)
		}
	}

	// 用户请求取消，但底层容器未确认停止 -> 进入 reconciling，保留 unconfirmed 阻止 Retry
	if _, err := rt.Cancel(context.Background(), "cmd-cancel-1", v.ID, live.Revision); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	recView := waitSubagentStage(t, rt, v.ID, StageReconciling)
	if recView.ActiveRun == nil || len(recView.ActiveRun.Subagents) != 2 {
		t.Fatalf("reconciling must keep subagents: %+v", recView.ActiveRun)
	}
	for _, sa := range recView.ActiveRun.Subagents {
		if sa.ReconcileState != runmodel.SubagentReconcileUnconfirmed {
			t.Fatalf("unconfirmed stop must keep subagent %s unconfirmed, got %+v", sa.SessionID, sa)
		}
	}
	if _, err := rt.Retry(context.Background(), "cmd-retry-blocked", v.ID, recView.Revision); !errors.Is(err, ErrStage) {
		t.Fatalf("Retry while reconciling must fail with ErrStage, got %v", err)
	}

	// 关闭并模拟进程重启（此时容器依然 unknown/running，绝不自动重派）
	close(ex.block)
	ctxClose, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelClose()
	if err := rt.Close(ctxClose); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ex2 := &fakeExecutor{stopOK: false, reconcile: runmodel.ObservedUnknown}
	rt2, err := New(Config{Dir: dir, Executor: ex2, Preparer: fakePrep{root: root}, Verifier: &fakeVer{verdict: runmodel.VerdictVerified}, StopGrace: 150 * time.Millisecond})
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	defer func() {
		c, cc := context.WithTimeout(context.Background(), 5*time.Second)
		defer cc()
		_ = rt2.Close(c)
	}()

	time.Sleep(100 * time.Millisecond)
	afterRestart, err := rt2.Get(context.Background(), v.ID)
	if err != nil || afterRestart.Stage != StageReconciling || afterRestart.ActiveRun == nil || len(afterRestart.ActiveRun.Subagents) != 2 {
		t.Fatalf("after restart with unknown container must remain reconciling with subagents: %+v (err=%v)", afterRestart, err)
	}
	for _, sa := range afterRestart.ActiveRun.Subagents {
		if sa.ReconcileState != runmodel.SubagentReconcileUnconfirmed || sa.ContainerState != runmodel.ObservedUnknown {
			t.Fatalf("restart unconfirmed subagent mismatch: %+v", sa)
		}
	}
	if execs, _ := ex2.counts(); execs != 0 {
		t.Fatalf("restart must never re-dispatch Execute, got %d", execs)
	}
	if _, err := rt2.Retry(context.Background(), "cmd-retry-blocked-2", v.ID, afterRestart.Revision); !errors.Is(err, ErrStage) {
		t.Fatalf("Retry after restart while unconfirmed must remain blocked, got %v", err)
	}

	// 容器最终确认不存在 -> 对账收敛子运行为 terminated，任务进入可重试的 failed
	ex2.mu.Lock()
	ex2.reconcile = runmodel.ObservedMissing
	ex2.mu.Unlock()
	resolved, err := rt2.Reconcile(context.Background(), v.ID)
	if err != nil || resolved.Stage != StageFailed || resolved.LastRun == nil || len(resolved.LastRun.Subagents) != 2 {
		t.Fatalf("Reconcile after container gone = (%+v, %v)", resolved, err)
	}
	for _, sa := range resolved.LastRun.Subagents {
		if sa.ReconcileState != runmodel.SubagentReconcileTerminated || sa.ContainerState != runmodel.ObservedMissing {
			t.Fatalf("reconciled subagent must become terminated/missing: %+v", sa)
		}
	}
}

func TestSubagentRejectsForeignEpochAndTamperedOwnershipEvents(t *testing.T) {
	dir := stateDir(t)
	root := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	var (
		mu   sync.Mutex
		errs []error
	)
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			record := func(err error) {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
			// 合法子运行先登记，不触发 observer 失败
			good := makeSubagentForSpec(spec, "goal-own", "root-1", "root-1", "child-ok", 1, true, runmodel.SubagentStateRunning)
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventNativeSubagent, Text: "ok", Subagent: &good, At: time.Now()}); err != nil {
				t.Errorf("valid subagent rejected: %v", err)
			}
			// 尝试篡改父会话归属：触发 observer 拒绝（并且不污染已存数据）
			tampered := good.Clone()
			tampered.ParentSessionID = "other-parent"
			tampered.Depth = 2
			record(obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventNativeSubagent, Text: "tampered", Subagent: &tampered, At: time.Now()}))
		},
	}
	rt := newTestRuntime(t, ex, fakePrep{root: root}, &fakeVer{verdict: runmodel.VerdictVerified}, dir)
	spec := testSpec(root)
	spec.GoalID = "goal-own"
	v, err := rt.Submit(context.Background(), "cmd-own-1", spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	final := waitTerminal(t, rt, v.ID)
	mu.Lock()
	gotErrs := append([]error(nil), errs...)
	mu.Unlock()
	if len(gotErrs) != 1 || gotErrs[0] == nil {
		t.Fatalf("tampered ownership must fail Emit, got %v", gotErrs)
	}
	if final.LastRun == nil || len(final.LastRun.Subagents) != 1 || final.LastRun.Subagents[0].ParentSessionID != "root-1" {
		t.Fatalf("tampered event must not corrupt persisted subagent ownership: %+v", final.LastRun)
	}

	// 旧代次事件单独验证：runObserver 绑定旧 epoch 时，即使伪造旧代次 SubagentState 也会被拒绝
	for name, mutate := range map[string]func(*runmodel.SubagentState){
		"stale epoch":     func(s *runmodel.SubagentState) { s.GrantEpoch = 99 },
		"wrong task":      func(s *runmodel.SubagentState) { s.Task = "t-ffffffffffffffff" },
		"wrong container": func(s *runmodel.SubagentState) { s.LaunchIdentity = "teda-l2-other" },
		"orphan depth 2": func(s *runmodel.SubagentState) {
			s.SessionID = "child-orphan"
			s.ParentSessionID = "ghost"
			s.Depth = 2
		},
	} {
		dir2 := stateDir(t)
		var emitErr error
		exCase := &fakeExecutor{
			stopOK: true,
			onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
				bad := makeSubagentForSpec(spec, "goal-own", "root-1", "root-1", "child-bad", 1, true, runmodel.SubagentStateRunning)
				mutate(&bad)
				emitErr = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventNativeSubagent, Text: "bad", Subagent: &bad, At: time.Now()})
			},
		}
		rtCase := newTestRuntime(t, exCase, fakePrep{root: root}, &fakeVer{verdict: runmodel.VerdictVerified}, dir2)
		vc, err := rtCase.Submit(context.Background(), "cmd-bad-"+name[:3], spec)
		if err != nil {
			t.Fatalf("%s submit: %v", name, err)
		}
		fin := waitTerminal(t, rtCase, vc.ID)
		if emitErr == nil {
			t.Fatalf("%s: bad subagent must be rejected", name)
		}
		if fin.LastRun != nil && len(fin.LastRun.Subagents) != 0 {
			t.Fatalf("%s: rejected subagent leaked into persisted state: %+v", name, fin.LastRun.Subagents)
		}
	}
}
