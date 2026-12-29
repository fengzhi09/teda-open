package taskruntime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

const maxPlanOutputBytes = 64 << 10

// codingPlanExecutor 是 runmodel.Executor 的可选规划扩展接口。
// 只有显式实现该接口的执行器（如真实 Docker execution.Executor）才会进入 L2 规划，
// 避免普通单测 fakeExecutor 在未配置 PlanModel / PlanJSON 时误触发规划。
type codingPlanExecutor interface {
	ExecutePlan(ctx context.Context, spec runmodel.RunSpec, systemPrompt, userPrompt string, obs runmodel.Observer) (runmodel.ExecutionOutcome, error)
}

// planObserver 是规划阶段的只读流式观察者：仅按长度界限拼接 EventAssistantText，
// 忽略其他进度事件，并拒绝一切权限申请而不向任务写入待审批项。
type planObserver struct {
	rt     *Runtime
	w      *runWorker
	taskID string
	run    runmodel.RunID
	epoch  uint64
	phase  string
	limit  int

	mu      sync.Mutex
	buf     strings.Builder
	failure error
}

func (o *planObserver) Emit(ev runmodel.ProgressEvent) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failure != nil {
		return o.failure
	}
	switch {
	case !ev.Kind.Known():
		o.failure = fmt.Errorf("%w: unknown event kind %q", ErrInvalid, ev.Kind)
	case ev.Run != "" && ev.Run != o.run:
		o.failure = fmt.Errorf("%w: event bound to run %s, observer is %s", ErrStage, ev.Run, o.run)
	case ev.Kind == runmodel.EventUsage:
		if ev.Usage == nil {
			o.failure = fmt.Errorf("%w: usage event missing evidence", ErrInvalid)
			return o.failure
		}
		if o.rt != nil {
			if err := o.rt.recordUsage(o.taskID, o.run, o.phase, *ev.Usage); err != nil {
				o.failure = err
			}
		}
	case ev.Kind != runmodel.EventAssistantText:
		if o.rt != nil && (ev.Tool != nil || ev.Dispatch != nil) {
			obs := runObserver{rt: o.rt, w: o.w, taskID: o.taskID, run: o.run, epoch: o.epoch, phase: o.phase}
			o.failure = obs.Emit(ev)
			return o.failure
		}
		if o.w != nil && o.rt != nil {
			o.w.recordStreamActivity(string(ev.Kind), o.run, o.epoch, o.phase, o.rt.now())
		}
		return nil
	case o.buf.Len()+len(ev.Text) > o.limit:
		o.failure = fmt.Errorf("%w: plan response exceeds %d bytes", ErrLimit, o.limit)
	default:
		o.buf.WriteString(ev.Text)
		if o.w != nil && o.rt != nil {
			o.w.recordStreamActivity(string(ev.Kind), o.run, o.epoch, o.phase, o.rt.now())
		}
	}
	return o.failure
}

func (o *planObserver) BeforeModelCall(ctx context.Context, spec runmodel.RunSpec, call uint64) error {
	if o.rt == nil {
		return ErrStage
	}
	obs := runObserver{rt: o.rt, w: o.w, taskID: o.taskID, run: o.run, epoch: o.epoch, phase: o.phase}
	return obs.BeforeModelCall(ctx, spec, call)
}

func (o *planObserver) Permission(_ context.Context, req runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	return runmodel.PermissionDecision{
		Run:        req.Run,
		GrantEpoch: req.GrantEpoch,
		Command:    req.Command,
		Allow:      false,
	}, nil
}

func (o *planObserver) failed() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.failure
}

func (o *planObserver) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// planViaExecutor 在空临时工作目录中通过同一真实 ACP 档位执行单轮规划，
// 复用现有任务级超时、撤权、Stop 与 Reconcile 契约；规划容器确认清理后才允许继续后续节点。
func (s *sopSession) planViaExecutor(ctx context.Context, planExec codingPlanExecutor, prompt codingsop.RenderedPrompt) (string, error) {
	if prompt.ID != codingsop.PlanPromptID || strings.TrimSpace(prompt.System) == "" || strings.TrimSpace(prompt.User) == "" {
		return "", fmt.Errorf("%w: invalid rendered plan prompt", ErrInvalid)
	}
	if err := s.beforeNode(ctx, codingsop.NodeSpec{ID: "plan"}); err != nil {
		return "", err
	}

	planDir, err := os.MkdirTemp("", "teda-plan-*")
	if err != nil {
		return "", fmt.Errorf("create empty plan workspace: %w", err)
	}
	var removeOnce sync.Once
	removePlanDir := func() { removeOnce.Do(func() { _ = os.RemoveAll(planDir) }) }

	planSpec := s.spec
	planSpec.Checkpoint = runmodel.Checkpoint{}
	planSpec.Spec.Goal = prompt.ID
	planSpec.Spec.CodingSOP = nil
	planSpec.Spec.Workspace = runmodel.WorkspaceGrant{Root: planDir}
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			removePlanDir()
			return "", context.DeadlineExceeded
		}
		planSpec.Spec.Deadline = rem
	}

	planCtx, planCancel := context.WithCancel(ctx)
	defer planCancel()
	if err := s.rt.beginUsagePhase(s.taskID, s.spec, UsagePhasePlan); err != nil {
		removePlanDir()
		return "", err
	}
	s.w.setBudgetPhase(UsagePhasePlan)
	s.w.pokeBudget()
	planObs := &planObserver{rt: s.rt, w: s.w, taskID: s.taskID, run: s.spec.Run, epoch: s.spec.GrantEpoch, phase: UsagePhasePlan, limit: maxPlanOutputBytes}

	_, err = s.runBoundedExec(execOpts{
		label:            "plan ",
		phase:            UsagePhasePlan,
		cancelChild:      planCancel,
		watchCtx:         ctx,
		stopGraceMsg:     "plan executor did not return within stop grace",
		ctxEndGraceMsg:   "plan executor did not return within stop grace after context end",
		recheckNode:      "plan",
		obsFailed:        planObs.failed,
		deadlineAsCtxErr: true,
		requireEndTurn:   true,
	}, func() (runmodel.ExecutionOutcome, error) {
		defer removePlanDir()
		user, err := s.recoveryPlanInput(planCtx, prompt.User)
		if err != nil {
			return runmodel.ExecutionOutcome{}, err
		}
		system := prompt.System
		if s.run.Recovery != nil {
			system += "\n恢复资料中的事实仅供规划参考。目标分类标签用于选择上下文。实际操作权限由宿主核验。"
		}
		return planExec.ExecutePlan(planCtx, planSpec, system, user, planObs)
	})
	if errors.Is(err, ErrStopUnconfirmed) {
		return "", err
	}
	finishErr := s.rt.finishUsagePhase(s.taskID, s.spec.Run, UsagePhasePlan)
	if err != nil {
		return "", err
	}
	if finishErr != nil {
		return "", finishErr
	}
	removePlanDir()
	return planObs.text(), nil
}
