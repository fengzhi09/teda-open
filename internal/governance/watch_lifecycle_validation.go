package governance

import (
	"regexp"

	"teda/internal/uiprotocol"
)

var observationID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$`)

const (
	runtimeActions    = "created goal_revised prepared executing run_started run_ended approval_requested approval_resolved budget_alert budget_resolved budget_policy_updated pause_requested paused intervention_staged intervention_edited intervention_canceled intervention_applied intervention_blocked sop_step review_requested review_resolved freezing verifying awaiting_review failed blocked timed_out reconciling recovery_activity recovery_checked resumed retried replanned completed cancel_requested canceled"
	runtimeStates     = "starting running cancel_requested pause_requested paused freezing verifying pending_review reconciling succeeded failed verification_failed canceled"
	runtimeReasons    = "approval_allowed approval_denied approval_timeout approval_canceled dispatch_accepted dispatch_reported dispatch_unknown prepare_error run_error run_failed run_stopped deadline_exceeded interrupted_by_restart coding_prompt_snapshot_unavailable stop_unconfirmed event_budget_exhausted stale_outcome confirmed_requirement_missing recall_changed required_check_skipped freeze_error check_error verification_inconclusive verification_rejected checkpoint_error capability_unavailable sop_denied sop_blocked no_change_needed budget_time_limit human_review_rejected storage_unavailable"
	goalActions       = "goal_created goal_changed task_linked run_changed delivery_changed question_changed approval_changed"
	goalStates        = "draft active paused completed canceled"
	questionStates    = "pending answered canceled expired superseded"
	approvalDecisions = "pending approved rejected canceled expired"
	deliveryDecisions = "accepted returned"
)

func validLifecycleEvent(source uiprotocol.ObservationSource, snapshot bool, event uiprotocol.ObservationEvent) bool {
	if event.OccurredAt.IsZero() || len(event.Signals) > 16 || len(event.Changes) > 64 ||
		snapshot != (event.Seq == 0) {
		return false
	}
	for _, id := range []string{event.TaskID, event.RunID, event.GoalID, event.ApprovalID, event.QuestionID, event.DeliveryID} {
		if id != "" && !observationID.MatchString(id) {
			return false
		}
	}
	switch source {
	case uiprotocol.ObservationTaskRuntime:
		if event.TaskID == "" || event.GoalID != "" || event.DeliveryID != "" || event.ApprovalID != "" ||
			event.QuestionID != "" || event.DeliveryDecision != "" || event.ApprovalDecision != "" ||
			event.QuestionState != "" || len(event.Signals) != 0 || len(event.Changes) != 0 ||
			event.Revision == 0 || !lifecycleValue(event.State, runtimeStates) ||
			event.Reason != "" && !lifecycleValue(event.Reason, runtimeReasons) {
			return false
		}
		if snapshot {
			return event.Action == "observed" && !lifecycleValue(event.State, "succeeded failed verification_failed canceled")
		}
		return lifecycleValue(event.Action, runtimeActions)
	case uiprotocol.ObservationGoalbook:
		return validGoalObservation(event)
	case uiprotocol.ObservationFeedback:
		return validFeedbackObservation(event)
	}
	return false
}

func validGoalObservation(event uiprotocol.ObservationEvent) bool {
	if event.GoalID == "" || event.Revision == 0 || !lifecycleValue(event.Action, goalActions) ||
		!lifecycleValue(event.State, goalStates) || event.Reason != "" || event.WaitingApproval || event.WaitingBudget ||
		event.QuestionState != "" && (event.QuestionID == "" || !lifecycleValue(event.QuestionState, questionStates)) ||
		event.ApprovalDecision != "" && (event.ApprovalID == "" || !lifecycleValue(event.ApprovalDecision, approvalDecisions)) ||
		event.DeliveryDecision != "" && (event.DeliveryID == "" || !lifecycleValue(event.DeliveryDecision, deliveryDecisions)) {
		return false
	}
	seen := make(map[string]bool, len(event.Signals))
	for _, signal := range event.Signals {
		if seen[signal] || !lifecycleValue(signal, goalActions) && signal != "goal_"+event.State &&
			(event.QuestionState == "" || signal != "question_"+event.QuestionState) &&
			(event.ApprovalDecision == "" || signal != "approval_"+event.ApprovalDecision) &&
			(event.DeliveryDecision == "" || signal != "delivery_"+event.DeliveryDecision) {
			return false
		}
		seen[signal] = true
	}
	for _, ref := range event.Changes {
		if !observationID.MatchString(ref.ID) || ref.Revision == 0 || ref.Revision > event.Revision {
			return false
		}
		switch ref.Kind {
		case "delivery":
			if !lifecycleValue(ref.State, deliveryDecisions+" draft ready superseded withdrawn") {
				return false
			}
		case "question":
			if !lifecycleValue(ref.State, questionStates) {
				return false
			}
		case "approval":
			if !lifecycleValue(ref.State, approvalDecisions) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validFeedbackObservation(event uiprotocol.ObservationEvent) bool {
	if event.GoalID != "" || event.DeliveryID != "" || event.ApprovalID != "" || event.QuestionID != "" ||
		event.DeliveryDecision != "" || event.ApprovalDecision != "" || event.QuestionState != "" ||
		event.Reason != "" || len(event.Signals) != 0 || len(event.Changes) != 0 ||
		event.WaitingApproval || event.WaitingBudget {
		return false
	}
	switch event.Action {
	case "handling", "decision", "transfer", "delegation":
		return event.State == ""
	case "ask":
		return lifecycleValue(event.State, "entry sent answered declined denied timeout intervention")
	case "disposition":
		return lifecycleValue(event.State, "direct assisted failed")
	}
	return false
}
