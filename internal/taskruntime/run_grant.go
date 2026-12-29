package taskruntime

import (
	"context"
	"fmt"

	"teda/internal/runmodel"
)

// CheckRunGrant 校验受控出站请求仍属于当前运行、委托和授权代次。
func (o *runObserver) CheckRunGrant(ctx context.Context, spec runmodel.RunSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if string(spec.Task) != o.taskID || spec.Run != o.run || spec.GrantEpoch == 0 || spec.GrantEpoch != o.epoch {
		return ErrRevision
	}
	o.rt.mu.Lock()
	defer o.rt.mu.Unlock()
	if o.rt.closing {
		return ErrClosed
	}
	t := o.rt.st.Tasks[o.taskID]
	if t == nil || t.Active == nil || t.Stage != StageRunning {
		return ErrStage
	}
	active := t.Active.Spec
	if active.Run != spec.Run || active.Command != spec.Command || active.GrantEpoch != spec.GrantEpoch || t.GrantEpoch != spec.GrantEpoch {
		return ErrRevision
	}
	lock, req := active.Spec.CodingSOP, spec.Spec.CodingSOP
	if lock == nil || req == nil || !lock.Enabled || !req.Enabled || lock.InvocationID != req.InvocationID ||
		lock.GoalID != req.GoalID || lock.GoalRevision != req.GoalRevision || lock.ReleaseRef != req.ReleaseRef {
		return ErrRevision
	}
	return o.rt.checkReviewedPlanTime(active)
}

func (o *runObserver) BeforeModelCall(ctx context.Context, spec runmodel.RunSpec, call uint64) error {
	if string(spec.Task) != o.taskID || spec.Run != o.run || spec.GrantEpoch != o.epoch || call == 0 {
		return ErrRevision
	}
	phase := "execute"
	if o.phase == UsagePhasePlan {
		phase = "plan"
	}
	dispatch := runmodel.DispatchFor(spec.Task, spec.Run, phase)
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		o.rt.mu.Lock()
		defer o.rt.mu.Unlock()
		t := o.rt.st.Tasks[o.taskID]
		if o.rt.closing || t == nil || t.Active == nil || !t.Stage.Active() ||
			t.Stage == StageReconciling || t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
			return ErrStage
		}
		a := t.Active
		if a.Identity.Dispatch != dispatch || a.DispatchStatus != runmodel.DispatchAccepted ||
			a.Spec.Command != spec.Command || a.Spec.GrantEpoch != spec.GrantEpoch || t.GrantEpoch != spec.GrantEpoch ||
			a.Spec.Spec.Runtime.Digest != spec.Spec.Runtime.Digest {
			return ErrRevision
		}
		return o.rt.checkReviewedPlanTime(a.Spec)
	}
	if err := check(); err != nil {
		return err
	}
	if err := o.rt.awaitBudgetGate(ctx, o.taskID, spec, fmt.Sprintf("%s_model_call_%d", o.phase, call), o.w); err != nil {
		return err
	}
	return check()
}
