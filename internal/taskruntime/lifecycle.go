package taskruntime

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"teda/internal/runmodel"
	"teda/internal/verification"
)

// LifecycleAction 是运行时可证明的动作。
type LifecycleAction string

const (
	LifecycleObserved             LifecycleAction = "observed"
	LifecycleCreated              LifecycleAction = "created"
	LifecycleGoalRevised          LifecycleAction = "goal_revised"
	LifecyclePrepared             LifecycleAction = "prepared"
	LifecycleExecuting            LifecycleAction = "executing"
	LifecycleRunStarted           LifecycleAction = "run_started"
	LifecycleRunEnded             LifecycleAction = "run_ended"
	LifecycleApprovalRequested    LifecycleAction = "approval_requested"
	LifecycleApprovalResolved     LifecycleAction = "approval_resolved"
	LifecycleBudgetAlert          LifecycleAction = "budget_alert"
	LifecycleBudgetResolved       LifecycleAction = "budget_resolved"
	LifecycleBudgetPolicyUpdated  LifecycleAction = "budget_policy_updated"
	LifecyclePauseRequested       LifecycleAction = "pause_requested"
	LifecyclePaused               LifecycleAction = "paused"
	LifecycleInterventionStaged   LifecycleAction = "intervention_staged"
	LifecycleInterventionEdited   LifecycleAction = "intervention_edited"
	LifecycleInterventionCanceled LifecycleAction = "intervention_canceled"
	LifecycleInterventionApplied  LifecycleAction = "intervention_applied"
	LifecycleInterventionBlocked  LifecycleAction = "intervention_blocked"
	LifecycleSOPStep              LifecycleAction = "sop_step"
	LifecycleReviewRequested      LifecycleAction = "review_requested"
	LifecycleReviewResolved       LifecycleAction = "review_resolved"
	LifecycleFreezing             LifecycleAction = "freezing"
	LifecycleVerifying            LifecycleAction = "verifying"
	LifecycleAwaitingReview       LifecycleAction = "awaiting_review"
	LifecycleFailed               LifecycleAction = "failed"
	LifecycleBlocked              LifecycleAction = "blocked"
	LifecycleTimedOut             LifecycleAction = "timed_out"
	LifecycleReconciling          LifecycleAction = "reconciling"
	LifecycleRecoveryActivity     LifecycleAction = "recovery_activity"
	LifecycleRecoveryChecked      LifecycleAction = "recovery_checked"
	LifecycleResumed              LifecycleAction = "resumed"
	LifecycleRetried              LifecycleAction = "retried"
	LifecycleReplanned            LifecycleAction = "replanned"
	LifecycleCompleted            LifecycleAction = "completed"
	LifecycleCancelRequested      LifecycleAction = "cancel_requested"
	LifecycleCanceled             LifecycleAction = "canceled"
)

type LifecycleReason string

const (
	LifecycleReasonApprovalAllowed  LifecycleReason = "approval_allowed"
	LifecycleReasonApprovalDenied   LifecycleReason = "approval_denied"
	LifecycleReasonApprovalTimeout  LifecycleReason = "approval_timeout"
	LifecycleReasonApprovalCanceled LifecycleReason = "approval_canceled"
	LifecycleReasonDispatchAccepted LifecycleReason = "dispatch_accepted"
	LifecycleReasonDispatchReported LifecycleReason = "dispatch_reported"
	LifecycleReasonDispatchUnknown  LifecycleReason = "dispatch_unknown"
)

const lifecycleVersion = 1

type lifecycleMetadata struct {
	Version         uint16          `json:"version"`
	Revision        uint64          `json:"revision"`
	Phase           Stage           `json:"phase"`
	Action          LifecycleAction `json:"action"`
	Reason          LifecycleReason `json:"reason,omitempty"`
	WaitingApproval bool            `json:"waiting_approval,omitempty"`
	WaitingBudget   bool            `json:"waiting_budget,omitempty"`
}

// LifecycleEvent 是供治理读取的白名单视图。
type LifecycleEvent struct {
	Seq             uint64
	TaskID          string
	Run             runmodel.RunID
	At              time.Time
	Version         uint16
	Revision        uint64
	Phase           Stage
	Action          LifecycleAction
	Reason          LifecycleReason
	WaitingApproval bool
	WaitingBudget   bool
}

type LifecyclePage struct {
	Events     []LifecycleEvent
	NextSeq    uint64
	ThroughSeq uint64
	HasMore    bool
	HistoryGap bool
}

type LifecycleSnapshot struct {
	Tasks      []LifecycleEvent
	ThroughSeq uint64
}

var lifecycleKindActions = map[string]LifecycleAction{
	string(runmodel.EventRunStarted): LifecycleRunStarted,
	string(runmodel.EventRunEnded):   LifecycleRunEnded,
	EventPermissionRequested:         LifecycleApprovalRequested,
	EventPermissionResolved:          LifecycleApprovalResolved,
	EventBudgetAlert:                 LifecycleBudgetAlert,
	EventBudgetResolved:              LifecycleBudgetResolved,
	EventBudgetPolicyUpdated:         LifecycleBudgetPolicyUpdated,
	EventSteerStaged:                 LifecycleInterventionStaged,
	EventSteerEdited:                 LifecycleInterventionEdited,
	EventSteerCanceled:               LifecycleInterventionCanceled,
	EventSteerApplied:                LifecycleInterventionApplied,
	EventSteerInterrupted:            LifecycleInterventionBlocked,
	EventSteerReviewRequested:        LifecycleReviewRequested,
	EventSteerReviewResolved:         LifecycleReviewResolved,
	EventSOPStep:                     LifecycleSOPStep,
	EventRecovered:                   LifecycleRecoveryActivity,
}

var lifecycleStageActions = map[Stage]LifecycleAction{

	StageRunning:          LifecycleExecuting,
	StageFreezing:         LifecycleFreezing,
	StageVerifying:        LifecycleVerifying,
	StagePendingReview:    LifecycleAwaitingReview,
	StageReconciling:      LifecycleReconciling,
	StageCancelRequested:  LifecycleCancelRequested,
	StagePauseRequested:   LifecyclePauseRequested,
	StagePaused:           LifecyclePaused,
	StageSucceeded:        LifecycleCompleted,
	StageFailed:           LifecycleFailed,
	StageVerificationFail: LifecycleFailed,
	StageCanceled:         LifecycleCanceled,
}

func lifecycleFailure(t *taskRecord) LifecycleReason {
	if t.Failure == nil {
		return ""
	}
	if t.Failure.Kind == FailureVerificationRejected && !hasSealedLifecycleRejection(t) {
		return ""
	}
	return knownLifecycleFailure(t.Failure.Kind)
}

func hasSealedLifecycleRejection(t *taskRecord) bool {
	run, candidate, result := t.Active, t.Candidate, t.Verification
	return t.Stage == StageVerificationFail && run != nil && run.Spec.GrantEpoch == t.GrantEpoch &&
		candidate != nil && candidate.BelongsTo(run.Spec) &&
		result != nil && result.BelongsTo(*candidate) && result.Verdict == runmodel.VerdictRejected && !result.RequiredCheckSkipped &&
		result.VerifierDigest != "" && result.VerifierDigest == run.Spec.Spec.Verification.Digest &&
		result.Report == "report/"+string(candidate.ID) && verification.IsSHA256Hex(result.ReportDigest)
}

func knownLifecycleFailure(kind FailureKind) LifecycleReason {
	switch kind {
	case FailurePrepareError, FailureRunError, FailureRunFailed, FailureRunStopped,
		FailureDeadline, FailureInterrupted, FailurePromptSnapshot, FailureStopUnconfirmed,
		FailureEventBudget, FailureStaleOutcome, FailureFreezeError, FailureCheckError,
		FailureRequirementMissing, FailureRecallChanged, FailureRequiredCheckSkipped,
		FailureVerificationInconclusive, FailureVerificationRejected, FailureCheckpointError, FailureUnsupported,
		FailureSOPDenied, FailureSOPBlocked, FailureNoChangeNeeded, FailureBudgetTimeLimit,
		FailureHumanReviewRejected, FailureStorageError:
		return LifecycleReason(kind)
	default:
		return ""
	}
}

func newLifecycleMetadata(t *taskRecord, kind string, action LifecycleAction) *lifecycleMetadata {
	var reason LifecycleReason
	if kind == EventStageChanged || kind == EventRecovered {
		reason = lifecycleFailure(t)
	}
	if action == "" {
		action = lifecycleKindActions[kind]
		if kind == EventStageChanged {
			action = lifecycleStageActions[t.Stage]
			switch FailureKind(reason) {
			case FailureDeadline, FailureBudgetTimeLimit:
				action = LifecycleTimedOut
			case FailureSOPDenied, FailureSOPBlocked, FailurePromptSnapshot, FailureStopUnconfirmed, FailureUnsupported, FailureStorageError:
				action = LifecycleBlocked
			}
		}
	}
	if action == "" {
		return nil
	}
	return &lifecycleMetadata{
		Version: lifecycleVersion, Revision: t.Revision, Phase: t.Stage, Action: action, Reason: reason,
		WaitingApproval: hasOpenActivePermission(t) || (t.Stage.Active() && isCodingSOPApproveRunning(t)) || t.Stage == StagePendingReview,
		WaitingBudget:   hasActiveBlockingBudgetAlert(t),
	}
}

func (m lifecycleMetadata) valid() bool {
	if m.Version != lifecycleVersion || !m.Phase.Known() {
		return false
	}
	switch m.Reason {
	case "", LifecycleReasonApprovalAllowed, LifecycleReasonApprovalDenied, LifecycleReasonApprovalTimeout,
		LifecycleReasonApprovalCanceled, LifecycleReasonDispatchAccepted, LifecycleReasonDispatchReported, LifecycleReasonDispatchUnknown:
	default:
		if knownLifecycleFailure(FailureKind(m.Reason)) == "" {
			return false
		}
	}
	switch m.Action {
	case LifecycleCreated, LifecyclePrepared, LifecycleGoalRevised, LifecycleRecoveryChecked, LifecycleRetried, LifecycleResumed, LifecycleReplanned, LifecycleTimedOut, LifecycleBlocked:
		return true
	}
	for _, action := range lifecycleKindActions {
		if m.Action == action {
			return true
		}
	}
	for _, action := range lifecycleStageActions {
		if m.Action == action {
			return true
		}
	}
	return false
}

func lifecycleDispatchReason(status runmodel.DispatchStatus) LifecycleReason {
	switch status {
	case runmodel.DispatchAccepted:
		return LifecycleReasonDispatchAccepted
	case runmodel.DispatchReported:
		return LifecycleReasonDispatchReported
	case runmodel.DispatchUnknown:
		return LifecycleReasonDispatchUnknown
	default:
		return ""
	}
}

func lifecycleEvent(taskID string, seq uint64, run runmodel.RunID, at time.Time, m lifecycleMetadata) LifecycleEvent {
	return LifecycleEvent{
		TaskID: taskID, Seq: seq, Run: run, At: at.UTC(), Revision: m.Revision, Phase: m.Phase,
		Version: m.Version, Action: m.Action, Reason: m.Reason,
		WaitingApproval: m.WaitingApproval, WaitingBudget: m.WaitingBudget,
	}
}

func lifecycleWorkspace(root string) bool {
	return filepath.IsAbs(root) && filepath.Clean(root) == root
}

func validLifecycleRun(run runmodel.RunID) bool {
	return run == "" || (len(run) == 18 && run[0] == 'r' && idPattern.MatchString(string(run)))
}

// LifecyclePage 读取已授权工作区的生命周期。首次查询传入 throughSeq=0，后续页复用返回的水位。
func (rt *Runtime) LifecyclePage(workspaceRoot string, afterSeq, throughSeq uint64, limit int) (LifecyclePage, error) {
	if !lifecycleWorkspace(workspaceRoot) || limit < 1 {
		return LifecyclePage{}, fmt.Errorf("%w: invalid lifecycle scope or limit", ErrInvalid)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()

	high := rt.st.NextSeq - 1
	if throughSeq == 0 {
		throughSeq = high
	}
	if afterSeq > throughSeq || throughSeq > high {
		return LifecyclePage{}, fmt.Errorf("%w: invalid lifecycle cursor", ErrInvalid)
	}
	out := LifecyclePage{Events: []LifecycleEvent{}, NextSeq: throughSeq, ThroughSeq: throughSeq}
	var firstGap uint64
	for id, task := range rt.st.Tasks {
		if filepath.Clean(task.Spec.Workspace.Root) != workspaceRoot {
			continue
		}
		start := sort.Search(len(task.Events), func(i int) bool { return task.Events[i].Seq > afterSeq })
		for _, e := range task.Events[start:] {
			if e.Seq > throughSeq {
				break
			}
			if e.Lifecycle == nil {
				if e.Kind != EventStageChanged && lifecycleKindActions[e.Kind] == "" {
					continue
				}
			} else if e.Lifecycle.valid() && validLifecycleRun(e.Run) {
				out.Events = append(out.Events, lifecycleEvent(id, e.Seq, e.Run, e.At, *e.Lifecycle))
				continue
			}
			if firstGap == 0 || e.Seq < firstGap {
				firstGap = e.Seq
			}
		}
	}
	sort.Slice(out.Events, func(i, j int) bool { return out.Events[i].Seq < out.Events[j].Seq })
	if len(out.Events) > limit {
		out.Events = out.Events[:limit:limit]
		out.NextSeq = out.Events[limit-1].Seq
		out.HasMore = true
	}
	out.HistoryGap = firstGap != 0 && firstGap <= out.NextSeq
	return out, nil
}

// RunLifecycle returns recent lifecycle facts for a host-checked task and run grant.
func (rt *Runtime) RunLifecycle(workspaceRoot, taskID string, run runmodel.RunID, epoch uint64, limit int) ([]LifecycleEvent, error) {
	if !lifecycleWorkspace(workspaceRoot) || !idPattern.MatchString(taskID) || run == "" || !validLifecycleRun(run) || epoch == 0 || limit < 1 || limit > 200 {
		return nil, ErrInvalid
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	task := rt.st.Tasks[taskID]
	if task == nil || filepath.Clean(task.Spec.Workspace.Root) != workspaceRoot || task.GrantEpoch != epoch {
		return nil, ErrNotFound
	}
	var out []LifecycleEvent
	for i := len(task.Events) - 1; i >= 0 && len(out) < limit; i-- {
		e := task.Events[i]
		if e.Run == run && e.Epoch == epoch && e.Lifecycle != nil && e.Lifecycle.valid() {
			out = append(out, lifecycleEvent(taskID, e.Seq, e.Run, e.At, *e.Lifecycle))
		}
	}
	slices.Reverse(out)
	return out, nil
}

// LifecycleSnapshot 读取在途、暂停和待审核任务的当前事实及同一时点的事件水位。
func (rt *Runtime) LifecycleSnapshot(workspaceRoot string) (LifecycleSnapshot, error) {
	if !lifecycleWorkspace(workspaceRoot) {
		return LifecycleSnapshot{}, fmt.Errorf("%w: invalid lifecycle scope", ErrInvalid)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()

	out := LifecycleSnapshot{Tasks: []LifecycleEvent{}, ThroughSeq: rt.st.NextSeq - 1}
	for id, task := range rt.st.Tasks {
		if filepath.Clean(task.Spec.Workspace.Root) != workspaceRoot || task.Stage.Terminal() {
			continue
		}
		run := currentRunIDOf(task)
		if !validLifecycleRun(run) {
			continue
		}
		metadata := newLifecycleMetadata(task, EventStageChanged, LifecycleObserved)
		out.Tasks = append(out.Tasks, lifecycleEvent(id, 0, run, task.UpdatedAt, *metadata))
	}
	sort.Slice(out.Tasks, func(i, j int) bool { return out.Tasks[i].TaskID < out.Tasks[j].TaskID })
	return out, nil
}
