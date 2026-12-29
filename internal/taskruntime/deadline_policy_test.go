package taskruntime

import (
	"context"
	"sync"
	"time"

	"teda/internal/runmodel"
)

type deadlineCaptureExecutor struct {
	mu           sync.Mutex
	seenSpecDL   []time.Duration
	seenCtxHasDL []bool
	seenCtxDL    []time.Time
	hangUnbound  bool
	blockCh      chan struct{}
	unblockOnce  sync.Once
	startedCh    chan struct{}
	stopCalls    int
	stopOK       bool
	reconcile    runmodel.ObservedState
	onRun        func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer)
}

func (e *deadlineCaptureExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)}
	dl, hasDL := ctx.Deadline()
	e.mu.Lock()
	e.seenSpecDL = append(e.seenSpecDL, spec.Spec.Deadline)
	e.seenCtxHasDL = append(e.seenCtxHasDL, hasDL)
	e.seenCtxDL = append(e.seenCtxDL, dl)
	started := e.startedCh
	block := e.blockCh
	hang := e.hangUnbound
	onRun := e.onRun
	e.mu.Unlock()

	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventRunStarted, Text: "started", At: time.Now()})
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if onRun != nil {
		onRun(ctx, spec, obs)
	}
	if block != nil {
		if hang {
			<-block
		} else {
			select {
			case <-block:
			case <-ctx.Done():
				return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusStopped, EndReason: "deadline"}, nil
			}
		}
	}
	return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}, nil
}

func (e *deadlineCaptureExecutor) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	e.mu.Lock()
	e.stopCalls++
	ok := e.stopOK
	e.mu.Unlock()
	return runmodel.StopReceipt{Identity: id, Stopped: ok, Reason: "capture", At: time.Now()}, nil
}

func (e *deadlineCaptureExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	e.mu.Lock()
	st := e.reconcile
	e.mu.Unlock()
	if st == "" {
		st = runmodel.ObservedTerminated
	}
	return runmodel.Observation{Identity: id, State: st, At: time.Now()}, nil
}

func (e *deadlineCaptureExecutor) release() {
	e.unblockOnce.Do(func() {
		if e.blockCh != nil {
			close(e.blockCh)
		}
	})
}
