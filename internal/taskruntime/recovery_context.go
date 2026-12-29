package taskruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"teda/internal/recall"
	"teda/internal/roleprompt"
	"teda/internal/runmodel"
)

// RecoveryContext records the provenance of the inputs for a new coding session.
type RecoveryContext struct {
	GoalID       string              `json:"goal_id"`
	GoalRevision string              `json:"goal_revision"`
	SourceRun    runmodel.RunID      `json:"source_run"`
	Run          runmodel.RunID      `json:"run"`
	GrantEpoch   uint64              `json:"grant_epoch"`
	Status       string              `json:"status"`
	Entries      []RecoveryEntry     `json:"entries"`
	Dispatch     runmodel.DispatchID `json:"dispatch_id,omitempty"`
}

type RecoveryEntry struct {
	Kind     string `json:"kind"`
	Ref      string `json:"ref,omitempty"`
	Revision string `json:"revision,omitempty"`
	Source   string `json:"source"`
	Reason   string `json:"reason"`
	Status   string `json:"status"`
}

// RecoveryInput stays in memory. Only Entry is retained in the run's audit.
type RecoveryInput struct {
	Entry RecoveryEntry
	Facet recall.W5H
	Text  string
}

type RecoveryResolver func(context.Context, TaskView) ([]RecoveryInput, error)

func (rt *Runtime) SetRecoveryResolver(resolve RecoveryResolver) {
	rt.steerHookMu.Lock()
	defer rt.steerHookMu.Unlock()
	rt.resolveRecovery = resolve
}

func cloneRecovery(ctx *RecoveryContext) *RecoveryContext {
	if ctx == nil {
		return nil
	}
	copy := *ctx
	copy.Entries = slices.Clone(ctx.Entries)
	return &copy
}

func (t *taskRecord) startCodingRecovery(previous *runRecord, checkpoint *runmodel.Checkpoint, steer *steerRecord) error {
	if !isCodingSOPTask(t) || codingGoalIDOf(t) == "" {
		return nil
	}
	if previous == nil || previous.Spec.Run == "" || previous.Spec.Run == t.Active.Spec.Run ||
		previous.Spec.Task != t.Active.Spec.Task || previous.Identity.Task != previous.Spec.Task ||
		previous.Identity.Run != previous.Spec.Run || previous.Identity.GrantEpoch != previous.Spec.GrantEpoch ||
		previous.Identity.Container != ContainerPrefix+string(previous.Spec.Run) ||
		previous.Spec.Spec.CodingSOP == nil || previous.Spec.Spec.CodingSOP.GoalID != codingGoalIDOf(t) {
		return fmt.Errorf("%w: recovery source run is not bound to the coding goal", ErrRevision)
	}
	if hasUnconfirmedDispatch(previous) {
		return ErrDispatchUnknown
	}
	if previous.CodingPrompts == nil {
		return roleprompt.ErrCodingSnapshotUnavailable
	}
	binding := *previous.CodingPrompts
	t.Active.CodingPrompts = &binding
	current := t.Active.Spec
	audit := &RecoveryContext{
		GoalID: codingGoalIDOf(t), GoalRevision: codingGoalRevOf(t),
		SourceRun: previous.Spec.Run, Run: current.Run, GrantEpoch: current.GrantEpoch, Status: "pending",
		Entries: []RecoveryEntry{
			{Kind: "goal", Ref: codingGoalIDOf(t), Revision: codingGoalRevOf(t), Source: "goalbook", Reason: "current_goal_and_scope", Status: "selected"},
			{Kind: "coding_plan_guide", Ref: binding.Plan.SHA256, Revision: binding.Plan.Version, Source: "role_prompt_store", Reason: "original_role_snapshot", Status: "selected"},
			{Kind: "coding_execute_guide", Ref: binding.Execute.SHA256, Revision: binding.Execute.Version, Source: "role_prompt_store", Reason: "original_role_snapshot", Status: "retained"},
		},
	}
	checkpointEntry := RecoveryEntry{Kind: "checkpoint", Source: "verification_store", Reason: "checkpoint_unavailable", Status: "missing"}
	if checkpoint != nil && checkpoint.ID != "" && checkpoint.Task == current.Task && checkpoint.Run == previous.Spec.Run &&
		checkpoint.Baseline == previous.Spec.Baseline && checkpoint.TreeDigest != "" {
		checkpointEntry.Ref = string(checkpoint.ID)
		checkpointEntry.Revision = checkpoint.TreeDigest
		checkpointEntry.Reason, checkpointEntry.Status = "prior_checkpoint_reference", "reference_only"
		if current.Checkpoint == *checkpoint {
			t.Active.CheckpointInputs = slices.Clone(previous.CheckpointInputs)
			checkpointEntry.Reason, checkpointEntry.Status = "restored_worktree", "selected"
		}
	}
	receipt := RecoveryEntry{Kind: "delegation_receipt", Source: "task_runtime", Reason: "reported_result_unavailable", Status: "missing"}
	if previous.DispatchStatus == runmodel.DispatchReported &&
		(previous.Identity.Dispatch == runmodel.DispatchFor(current.Task, previous.Spec.Run, UsagePhasePlan) ||
			previous.Identity.Dispatch == runmodel.DispatchFor(current.Task, previous.Spec.Run, UsagePhaseExecute)) {
		receipt.Ref = string(previous.Identity.Dispatch)
		receipt.Revision = fmt.Sprint(previous.Spec.GrantEpoch)
		receipt.Reason, receipt.Status = "reported_prior_delegation_do_not_replay", "selected"
	}
	intervention := RecoveryEntry{Kind: "intervention", Source: "task_runtime", Reason: "no_new_confirmed_intervention", Status: "missing"}
	if steer != nil && steer.Status == runmodel.SteerStatusApplied && steer.AppliedRun == current.Run &&
		steer.AppliedGrantEpoch == current.GrantEpoch && steer.AppliedGoalRevision == audit.GoalRevision {
		intervention.Ref = steer.ID
		intervention.Revision = audit.GoalRevision
		intervention.Reason, intervention.Status = "confirmed_in_current_goal", "selected"
	}
	audit.Entries = append(audit.Entries, checkpointEntry, receipt, intervention)
	t.Active.Recovery = audit
	return nil
}

type recoveryPromptFact struct {
	Facet  recall.W5H      `json:"facet"`
	Status string          `json:"status"`
	Values json.RawMessage `json:"values,omitempty"`
}

type recoveryPromptInput struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
	Text string `json:"text"`
}

// recoveryPlanInput uses the current confirmed Goal already in the rendered
// plan and reads authorized inputs without loading session history.
func (s *sopSession) recoveryPlanInput(ctx context.Context, user string) (string, error) {
	if s.run.Recovery == nil {
		return user, nil
	}
	rt := s.rt
	rt.steerHookMu.RLock()
	resolve := rt.resolveRecovery
	rt.steerHookMu.RUnlock()

	audit := cloneRecovery(s.run.Recovery)
	view, err := rt.Get(ctx, s.taskID)
	if err != nil {
		return "", err
	}
	var inputs []RecoveryInput
	if resolve != nil {
		inputs, err = resolve(ctx, view)
		if err != nil {
			return "", err
		}
	} else {
		for _, kind := range []string{"verified_tags", "knowledge", "experience"} {
			inputs = append(inputs, RecoveryInput{Entry: RecoveryEntry{
				Kind: kind, Source: "backend", Reason: "source_unavailable", Status: "missing",
			}})
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	var contextData struct {
		Context *RecoveryContext      `json:"provenance"`
		Inputs  []recoveryPromptInput `json:"authorized_inputs"`
		Facts   []recoveryPromptFact  `json:"context_facts,omitempty"`
	}
	for _, input := range inputs {
		audit.Entries = append(audit.Entries, input.Entry)
		if input.Facet != "" {
			contextData.Facts = append(contextData.Facts, recoveryPromptFact{input.Facet, input.Entry.Status, json.RawMessage(input.Text)})
			continue
		}
		if input.Text != "" {
			contextData.Inputs = append(contextData.Inputs, recoveryPromptInput{input.Entry.Kind, input.Entry.Ref, input.Text})
		}
	}
	if !checkpointInputsAllowed(s.run.CheckpointInputs, audit.Entries) {
		audit.Status = "unavailable"
		audit.Entries = append(audit.Entries, RecoveryEntry{
			Kind: "checkpoint_access", Source: "task_runtime", Reason: "checkpoint_inputs_no_longer_authorized", Status: "missing",
		})
		if err := s.recordRecoveryAudit(audit); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: 原检查点可能包含当前已不可读取的资料，请从当前授权范围重新规划", ErrStage)
	}
	audit.Status = "prepared"
	audit.Dispatch = runmodel.DispatchFor(s.spec.Task, s.spec.Run, UsagePhasePlan)
	contextData.Context = audit
	heading, body, found := strings.Cut(user, "\n")
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &payload); !found || err != nil || payload == nil {
		return "", fmt.Errorf("%w: coding plan input is not a JSON object", ErrInvalid)
	}
	payload["fresh_session_context"], err = json.Marshal(contextData)
	if err != nil {
		return "", err
	}
	rendered, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if err := s.recordRecoveryAudit(audit); err != nil {
		return "", err
	}
	return heading + "\n" + string(rendered), nil
}

func (s *sopSession) recordRecoveryAudit(audit *RecoveryContext) error {
	rt := s.rt
	return rt.mutate(func(st *persisted) error {
		t, err := activeTaskForRun(st, s.taskID, s.spec.Run)
		if err != nil {
			return err
		}
		if t.GrantEpoch != audit.GrantEpoch || t.Active.Recovery == nil || t.Active.Recovery.Status != "pending" {
			return ErrRevision
		}
		if t.Stage == StagePauseRequested || t.Stage == StageCancelRequested || t.Stage == StageReconciling {
			return errStopIntent
		}
		t.Active.Recovery = audit
		return rt.appendEvent(st, t, s.spec.Run, audit.GrantEpoch, "recovery_context_"+audit.Status, "新会话恢复输入："+audit.Status)
	})
}

func markRecoveryUsed(run *runRecord, receipt runmodel.DispatchReceipt) {
	if c := run.Recovery; c != nil && c.Status == "prepared" && c.Dispatch == receipt.ID && receipt.Status == runmodel.DispatchReported {
		c.Status = "used"
	}
}

// The approved plan can influence workspace edits. If a later run restores that
// worktree, its recipient must still be allowed to read the same evidence.
func (r *runRecord) retainCheckpointInputs() {
	if r.Recovery == nil || r.Recovery.Status != "used" {
		return
	}
	for _, e := range r.Recovery.Entries {
		if e.Status == "selected" && (e.Kind == "knowledge" || e.Kind == "experience") && !slices.Contains(r.CheckpointInputs, e.Ref) {
			r.CheckpointInputs = append(r.CheckpointInputs, e.Ref)
		}
	}
}

func checkpointInputsAllowed(previous []string, current []RecoveryEntry) bool {
	for _, ref := range previous {
		if !slices.ContainsFunc(current, func(entry RecoveryEntry) bool {
			return entry.Ref == ref && entry.Status == "selected"
		}) {
			return false
		}
	}
	return true
}
