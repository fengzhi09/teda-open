package taskruntime

import (
	"context"
	"errors"
	"fmt"

	"teda/internal/runmodel"
)

func sameReceipt[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func copyToolReceipt(tool *runmodel.ToolReceipt) *runmodel.ToolReceipt {
	if tool == nil {
		return nil
	}
	copy := *tool
	return &copy
}

func eventView(record eventRecord) EventView {
	view := EventView(record)
	view.Lifecycle = nil
	view.Tool = copyToolReceipt(view.Tool)
	if view.SupersededCodingRun != nil {
		copy := *view.SupersededCodingRun
		view.SupersededCodingRun = &copy
	}
	if view.Dispatch != nil {
		dispatch := *view.Dispatch
		view.Dispatch = &dispatch
	}
	return view
}

func (rt *Runtime) appendPermissionEvent(st *persisted, t *taskRecord, req runmodel.PermissionRequest, kind, text string, reason LifecycleReason) (string, error) {
	if err := rt.appendEvent(st, t, req.Run, req.GrantEpoch, kind, text); err != nil {
		return "", err
	}
	rec := &t.Events[len(t.Events)-1]
	rec.Command, rec.Tool = req.Command, copyToolReceipt(req.Tool)
	rec.Lifecycle.Reason = reason
	return t.ID, nil
}

func setRunDispatch(run *runRecord, phase string) {
	dispatch := runmodel.DispatchFor(run.Spec.Task, run.Spec.Run, phase)
	if run.Identity.Dispatch != dispatch {
		run.Identity.Dispatch = dispatch
		run.Identity.Session = ""
		run.Subagents = nil
		run.DispatchStatus = ""
	}
}

// ErrDispatchUnknown means a prior delegation may have acted without a conclusive receipt.
var ErrDispatchUnknown = errors.New("taskruntime: original delegation result is unknown")

func checkPreviousDispatch(t *taskRecord) error {
	if t == nil {
		return nil
	}
	if hasUnconfirmedDispatch(t.Active) || hasUnconfirmedDispatch(t.LastRun) {
		return ErrDispatchUnknown
	}
	return nil
}

func hasUnconfirmedDispatch(run *runRecord) bool {
	return run != nil && (run.DispatchStatus == runmodel.DispatchAccepted || run.DispatchStatus == runmodel.DispatchUnknown)
}

func (rt *Runtime) dispatchPending(taskID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return checkPreviousDispatch(rt.st.Tasks[taskID]) != nil
}

func (rt *Runtime) markDispatchUnknown(st *persisted, t *taskRecord) error {
	run := t.Active
	if run == nil || run.DispatchStatus != runmodel.DispatchAccepted {
		return nil
	}
	run.DispatchStatus = runmodel.DispatchUnknown
	if err := rt.appendEvent(st, t, run.Spec.Run, run.Spec.GrantEpoch, EventRecovered, "原委托结果待核对"); err != nil {
		return err
	}
	rec := &t.Events[len(t.Events)-1]
	rec.Command = run.Spec.Command
	rec.Dispatch = &runmodel.DispatchReceipt{ID: run.Identity.Dispatch, Status: run.DispatchStatus}
	rec.Lifecycle.Reason = LifecycleReasonDispatchUnknown
	return nil
}

func (rt *Runtime) confirmDispatchResult(st *persisted, t *taskRecord, run *runRecord, obs runmodel.Observation) error {
	receipt := obs.Dispatch
	if obs.State != runmodel.ObservedTerminated || receipt == nil ||
		receipt.Status != runmodel.DispatchReported || run.DispatchStatus == runmodel.DispatchReported {
		return nil
	}
	id := obs.Identity
	if receipt.ID == "" || receipt.ID != run.Identity.Dispatch || id.Dispatch != receipt.ID ||
		id.Task != run.Identity.Task || id.Run != run.Identity.Run ||
		id.GrantEpoch != run.Identity.GrantEpoch || id.Container != run.Identity.Container {
		return nil
	}
	if err := rt.appendEvent(st, t, run.Spec.Run, run.Spec.GrantEpoch, EventRecovered, "已从原执行记录核对委托回执", LifecycleRecoveryChecked); err != nil {
		return err
	}
	rec := &t.Events[len(t.Events)-1]
	rec.Command = run.Spec.Command
	cp := *receipt
	rec.Dispatch = &cp
	rec.Lifecycle.Reason = LifecycleReasonDispatchReported
	run.DispatchStatus = cp.Status
	markRecoveryUsed(run, cp)
	return nil
}

func (rt *Runtime) lookupSettledDispatch(ctx context.Context, taskID string, run runRecord) (TaskView, error) {
	obs, err := rt.exec.Reconcile(ctx, run.Identity)
	if err != nil {
		if ctx.Err() != nil {
			return TaskView{}, ctx.Err()
		}
		return rt.Get(ctx, taskID)
	}
	if !sameIdentity(obs.Identity, run.Spec) || (obs.Identity.Dispatch != "" && obs.Identity.Dispatch != run.Identity.Dispatch) {
		return TaskView{}, fmt.Errorf("%w: foreign dispatch lookup", ErrRevision)
	}
	if obs.Dispatch != nil {
		if err := rt.mutate(func(st *persisted) error {
			t := st.Tasks[taskID]
			if t == nil || t.Active != nil || t.LastRun == nil || t.LastRun.Identity != run.Identity {
				return ErrRevision
			}
			return rt.confirmDispatchResult(st, t, t.LastRun, obs)
		}); err != nil {
			return TaskView{}, err
		}
	}
	return rt.Get(ctx, taskID)
}
