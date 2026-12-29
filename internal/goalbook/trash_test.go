package goalbook

import (
	"errors"
	"sync"
	"testing"
)

func TestTrashGoalPreservesHistoryAndSerializesRevision(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	second, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	topic, _, err := st.CreateTopic(CreateTopicInput{Title: "Synthetic topic"})
	if err != nil {
		t.Fatal(err)
	}
	goal, _, err := st.CreateGoal(CreateGoalInput{ID: "goal-fixture", TopicID: topic.ID, Title: "Synthetic goal"})
	if err != nil {
		t.Fatal(err)
	}
	goal, _, err = st.StartRun(StartRunInput{GoalID: goal.ID, RunID: "fixture-run"})
	if err != nil {
		t.Fatal(err)
	}
	remove := TransitionInput{GoalID: goal.ID, CommandMeta: CommandMeta{CommandID: "remove", ExpectedRevision: goal.Revision}}
	if _, err := st.SetGoalDeleted(remove, true); !errors.Is(err, ErrGoalBusy) {
		t.Fatalf("archived a goal with an unfinished run: %v", err)
	}
	goal, _, err = st.FinishRun(FinishRunInput{GoalID: goal.ID, RunID: "fixture-run", Status: "succeeded"})
	if err != nil {
		t.Fatal(err)
	}
	remove.ExpectedRevision = goal.Revision
	results := make(chan error, 2)
	var group sync.WaitGroup
	for i, store := range []*Store{st, second} {
		group.Go(func() {
			in := remove
			if i == 1 {
				in.CommandID = "competing-remove"
			}
			_, err := store.SetGoalDeleted(in, true)
			results <- err
		})
	}
	group.Wait()
	close(results)
	success, conflicts := 0, 0
	for err := range results {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected archive result: %v", err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("expected one archive and one revision conflict, got %d and %d", success, conflicts)
	}
	if _, err := st.GetGoal(goal.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("archived goal available through active lookup: %v", err)
	}
	if _, _, err := st.CreateGoal(CreateGoalInput{ID: goal.ID, TopicID: topic.ID, Title: "Replacement"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("archived goal ID could be reused: %v", err)
	}
	trashed, err := second.ListTrashedGoals()
	if err != nil || len(trashed) != 1 || len(trashed[0].Runs) != 1 || trashed[0].Runs[0].FinishedAt == nil {
		t.Fatalf("archive did not retain history: %+v %v", trashed, err)
	}
	restore := TransitionInput{GoalID: goal.ID, CommandMeta: CommandMeta{CommandID: "restore", ExpectedRevision: trashed[0].Revision}}
	rec, err := second.SetGoalDeleted(restore, false)
	if err != nil || rec.Revision != goal.Revision+2 {
		t.Fatalf("restore: %+v %v", rec, err)
	}
	if replay, err := st.SetGoalDeleted(restore, false); err != nil || !replay.Replayed || replay.Revision != rec.Revision {
		t.Fatalf("restore replay: %+v %v", replay, err)
	}
	got, err := st.GetGoal(goal.ID)
	if err != nil || got.Title != goal.Title || len(got.Runs) != 1 || got.DeletedAt != nil {
		t.Fatalf("restore did not recover original goal: %+v %v", got, err)
	}
}
