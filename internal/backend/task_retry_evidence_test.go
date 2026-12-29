package backend

import (
	"context"
	"testing"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
)

func TestTaskDetailConfirmsOnlyReportedPriorDelegations(t *testing.T) {
	const epoch = 2
	retry := taskruntime.PriorRunEvidence{
		Run: "r-0000000000000001", Attempt: 1, GrantEpoch: epoch, DispatchStatus: runmodel.DispatchReported, Reason: "coding_retry",
	}
	handoff := taskruntime.PriorRunEvidence{
		Run: "r-0000000000000002", Attempt: 2, GrantEpoch: epoch, DispatchStatus: runmodel.DispatchReported, Reason: "safe_point_steer_handoff",
	}
	unreported := retry
	unreported.DispatchStatus = runmodel.DispatchUnknown
	stale := retry
	stale.GrantEpoch--
	conflicting := retry
	conflicting.Run = "r-0000000000000004"
	reusedRun := retry
	reusedRun.Attempt = handoff.Attempt

	current := taskruntime.RunView{Run: "r-0000000000000003", Attempt: 3, GrantEpoch: epoch}
	root := t.TempDir()
	svc := &Service{tasks: newTaskService(&TasksConfig{
		Runtime: &taskruntime.Runtime{}, Workspaces: []TaskWorkspace{{Ref: "fixture", Root: root}},
	})}
	for _, tc := range []struct {
		name  string
		prior []taskruntime.PriorRunEvidence
		want  bool
	}{
		{name: "ordinary retry plus handoff", prior: []taskruntime.PriorRunEvidence{retry, handoff}, want: true},
		{name: "duplicates of one confirmed run", prior: []taskruntime.PriorRunEvidence{retry, retry, handoff}, want: true},
		{name: "missing attempt", prior: []taskruntime.PriorRunEvidence{handoff}},
		{name: "unreported dispatch", prior: []taskruntime.PriorRunEvidence{unreported, handoff}},
		{name: "revoked epoch", prior: []taskruntime.PriorRunEvidence{stale, handoff}},
		{name: "two runs claim an attempt", prior: []taskruntime.PriorRunEvidence{retry, conflicting, handoff}},
		{name: "one run claims two attempts", prior: []taskruntime.PriorRunEvidence{retry, reusedRun}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := taskruntime.TaskView{
				SourceRoot: root, IsCodingSOP: true, Stage: taskruntime.StageSucceeded, GrantEpoch: epoch, Attempts: current.Attempt,
				LastRun: &current, Steer: &taskruntime.SteerView{PriorEvidence: tc.prior},
			}
			out := svc.enrichTaskDetail(context.Background(), view, false)
			if len(out.Runs) != 1 || out.Runs[0].Run != string(current.Run) || out.Runs[0].PriorDelegationsReported != tc.want {
				t.Fatalf("current task detail reported the wrong prior delegation status: %+v", out.Runs)
			}
			if out.Steer == nil {
				t.Fatal("task detail is missing intervention state")
			}
			for _, row := range out.Steer.PriorEvidence {
				if row.Run == string(retry.Run) || row.Run == string(conflicting.Run) {
					t.Fatalf("task detail exposed the private retry record: %+v", row)
				}
			}
			if tc.want && (len(out.Steer.PriorEvidence) != 1 || out.Steer.PriorEvidence[0].Run != string(handoff.Run)) {
				t.Fatalf("task detail lost the explicit handoff record: %+v", out.Steer.PriorEvidence)
			}
			legacy := svc.enrichTaskDetail(withResponseView(context.Background(), viewLegacy), view, false)
			if legacy.Runs[0].PriorDelegationsReported {
				t.Fatal("legacy detail exposed the current revision field")
			}
		})
	}
}
