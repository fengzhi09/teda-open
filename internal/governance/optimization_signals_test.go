package governance

import (
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

func TestWatchOptimizationRemindersIgnoreOrdinaryDecisionsAndHistoricalRuns(t *testing.T) {
	at := time.Now()
	failure := uiprotocol.ObservationEvent{
		Seq: 1, OccurredAt: at, Action: "failed", State: "failed", Reason: "run_failed", Revision: 1, TaskID: "task-1", RunID: "run-1",
	}
	repeated := failure
	repeated.Seq = 2
	waiting := failure
	waiting.Seq, waiting.RunID, waiting.Action, waiting.State, waiting.Reason, waiting.WaitingApproval = 3, "run-2", "approval_requested", "running", "", true
	ordinaryRejection := failure
	ordinaryRejection.Seq, ordinaryRejection.RunID, ordinaryRejection.Action, ordinaryRejection.State, ordinaryRejection.Reason = 4, "run-3", "approval_resolved", "running", "approval_denied"
	canceled := failure
	canceled.Seq, canceled.RunID, canceled.Action, canceled.State, canceled.Reason = 5, "run-4", "canceled", "canceled", ""
	beforeCancel := failure
	beforeCancel.RunID = canceled.RunID
	old := failure
	old.RunID = "run-5"
	watch := &WatchStatus{Tasks: map[string]*WatchTask{
		"task-1/run-5": {Completion: uiprotocol.TaskCompletionOut{SupersededAt: at.Format(time.RFC3339Nano)}},
	}}
	state := &WatchLifecycle{State: "current", Recent: []uiprotocol.ObservationEvent{failure, repeated, waiting, ordinaryRejection, beforeCancel, canceled, old}}
	got := watchOptimizationReminders(watch, state)
	if len(got) != 1 || got[0].RunID != "run-1" || got[0].Signal.Sequence != 1 || got[0].Signal.Layer != "L2" {
		t.Fatalf("wanted just the first authorized failure receipt, got %+v", got)
	}
	state.State = "not_authorized"
	if got := watchOptimizationReminders(watch, state); len(got) != 0 {
		t.Fatalf("revoked observation still produces reminders: %+v", got)
	}
}

func TestWatchOptimizationRemindersDeduplicateIndependentRejection(t *testing.T) {
	at := time.Now()
	actual := uiprotocol.ObservationEvent{
		Seq: 1, OccurredAt: at, Action: "failed", State: "verification_failed", Reason: "verification_rejected", Revision: 1,
		TaskID: "task-1", RunID: "run-1",
	}
	duplicate := actual
	duplicate.Seq = 2
	missing := actual
	missing.Seq, missing.RunID, missing.Reason = 3, "run-2", ""
	wrongState := actual
	wrongState.Seq, wrongState.RunID, wrongState.State = 4, "run-3", "failed"
	lifecycle := &WatchLifecycle{State: "current", Recent: []uiprotocol.ObservationEvent{actual, duplicate, missing, wrongState}}
	got := watchOptimizationReminders(&WatchStatus{}, lifecycle)
	if len(got) != 1 || got[0].Signal.Sequence != actual.Seq || got[0].Signal.Kind != "verification_rejected" || got[0].Signal.Layer != "L3" {
		t.Fatalf("expected one reminder from a bound independent rejection, got %+v", got)
	}
}
