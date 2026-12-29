package backend

import (
	"encoding/hex"
	"slices"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

var observationGoalActions = []string{
	"goal_created", "goal_changed", "task_linked", "run_changed", "delivery_changed", "question_changed", "approval_changed",
}

func projectGoalObservation(item goalbook.LifecycleEvent) (uiprotocol.ObservationEvent, bool) {
	if item.GoalID == "" || item.GoalRevision == 0 || !item.Status.Known() || !slices.Contains(observationGoalActions, item.Kind) {
		return uiprotocol.ObservationEvent{}, false
	}
	out := uiprotocol.ObservationEvent{
		Seq: item.Seq, OccurredAt: item.OccurredAt, Action: item.Kind, State: string(item.Status),
		Revision: item.GoalRevision, GoalID: observationGoalRef("goal", item.GoalID),
		DeliveryID:       observationGoalRef("dlv", item.DeliveryID),
		QuestionID:       observationGoalRef("q", item.QuestionID),
		ApprovalID:       observationGoalRef("apr", item.ApprovalID),
		QuestionState:    observationGoalState("question", string(item.QuestionStatus)),
		ApprovalDecision: observationGoalState("approval", string(item.ApprovalDecision)),
	}
	if item.DeliveryDecision == goalbook.DeliveryAccepted || item.DeliveryDecision == goalbook.DeliveryReturned {
		out.DeliveryDecision = item.DeliveryDecision
	}
	if strings.HasPrefix(item.RunID, "run_") {
		out.RunID = observationGoalRef("run", item.RunID)
	} else if taskRunIDPattern.MatchString(item.RunID) {
		out.RunID = item.RunID
	}
	for _, signal := range item.Signals {
		if slices.Contains(observationGoalActions, signal) || validObservationGoalSignal(signal) {
			out.Signals = append(out.Signals, signal)
		}
	}
	for _, ref := range item.Changes {
		state := observationGoalState(ref.Kind, ref.State)
		if ref.ID == "" || state == "" || ref.GoalRevision == 0 {
			continue
		}
		prefix := map[string]string{"question": "q", "delivery": "dlv", "approval": "apr"}[ref.Kind]
		out.Changes = append(out.Changes, uiprotocol.ObservationRef{
			Kind: ref.Kind, ID: observationGoalRef(prefix, ref.ID), Revision: ref.GoalRevision, State: state,
		})
	}
	return out, true
}

func validObservationGoalSignal(signal string) bool {
	kind, state, ok := strings.Cut(signal, "_")
	if !ok {
		return false
	}
	if kind == "delivery" {
		return state == goalbook.DeliveryAccepted || state == goalbook.DeliveryReturned
	}
	return observationGoalState(kind, state) != ""
}

func observationGoalState(kind, state string) string {
	switch kind {
	case "goal":
		if goalbook.GoalStatus(state).Known() {
			return state
		}
	case "question":
		switch goalbook.QuestionStatus(state) {
		case goalbook.QuestionPending, goalbook.QuestionAnswered, goalbook.QuestionCanceled, goalbook.QuestionExpired, goalbook.QuestionSuperseded:
			return state
		}
	case "approval":
		switch goalbook.ApprovalDecision(state) {
		case goalbook.ApprovalPending, goalbook.ApprovalApproved, goalbook.ApprovalRejected, goalbook.ApprovalCanceled, goalbook.ApprovalExpired:
			return state
		}
	case "delivery":
		switch state {
		case string(goalbook.DeliveryDraft), string(goalbook.DeliveryReady), string(goalbook.DeliverySuperseded), string(goalbook.DeliveryWithdrawn), goalbook.DeliveryAccepted, goalbook.DeliveryReturned:
			return state
		}
	}
	return ""
}

func observationGoalRef(prefix, id string) string {
	if id == "" {
		return ""
	}
	if suffix, ok := strings.CutPrefix(id, prefix+"_"); ok && len(suffix) == 16 && suffix == strings.ToLower(suffix) {
		if _, err := hex.DecodeString(suffix); err == nil {
			return id
		}
	}
	return shortHash(prefix+"-ref-", id, 16)
}
