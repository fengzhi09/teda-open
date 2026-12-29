package backend

import (
	"strings"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/taskruntime"
)

func TestB12PausedRecoveryRetainsAgent(t *testing.T) {
	svc, cli, _, _ := newCodingTaskTestEnv(t, writeFixedMain)
	st, g := createCodingBoardGoal(t, svc, "暂停检查", "暂停写回")
	id := submitBoundCoding(t, cli, svc, g, "qa-pause-sub")
	op := waitOpenCodingPermission(t, svc, id)
	disableCodingBoardSync(svc)
	approveCodingPermission(t, cli, svc, id, "qa-pause-approve", op)
	waitCodingTaskListStage(t, cli, id, string(taskruntime.StageSucceeded))

	prev := storeGoal(t, svc, g.ID)
	if len(prev.TaskLinks) != 1 || prev.TaskLinks[0].Agent != "codex" {
		t.Fatalf("unexpected initial task links: %+v", prev.TaskLinks)
	}
	wantAgent := prev.TaskLinks[0].Agent

	if _, _, err := st.PauseGoal(goalbook.TransitionInput{GoalID: g.ID}); err != nil {
		t.Fatal(err)
	}
	paused := findBoardGoal(t, getBoardOut(t, cli).Goals, g.ID)
	if paused.CurrentTask == nil || !strings.Contains(paused.CurrentTask.ReconcileReason, "暂停") || len(paused.Deliveries) != 0 {
		t.Fatalf("paused state %+v, deliveries=%d", paused.CurrentTask, len(paused.Deliveries))
	}
	if paused.CurrentTask.Agent != wantAgent {
		t.Fatalf("paused current_task.agent = %q, want %q", paused.CurrentTask.Agent, wantAgent)
	}

	if _, _, err := st.ResumeGoal(goalbook.TransitionInput{GoalID: g.ID}); err != nil {
		t.Fatal(err)
	}
	board := getBoardOut(t, cli)
	requireCodingDelivered(t, board, g.ID, id, 1)

	delivered := findBoardGoal(t, board.Goals, g.ID)
	if delivered.CurrentTask == nil || delivered.CurrentTask.Agent != wantAgent {
		t.Fatalf("delivered current_task.agent = %+v, want %q", delivered.CurrentTask, wantAgent)
	}
	next := storeGoal(t, svc, g.ID)
	if len(next.TaskLinks) != 1 || next.TaskLinks[0].Agent != wantAgent {
		t.Fatalf("task_links after resume = %+v, want agent %q", next.TaskLinks, wantAgent)
	}
	if len(next.Runs) != 1 || next.Runs[0].Agent != wantAgent {
		t.Fatalf("runs after resume = %+v, want agent %q", next.Runs, wantAgent)
	}
}
