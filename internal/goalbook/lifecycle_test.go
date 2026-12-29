package goalbook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLifecycleFixedWindowPrivacyReplayAndRestart(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	mustTopic(t, s, "topic", "PRIVATE topic")
	mustGoal(t, s, "goal", "topic", "PRIVATE goal")
	in := LinkTaskInput{CommandMeta: CommandMeta{CommandID: "link"}, GoalID: "goal", TaskID: "task"}
	if _, _, err := s.LinkTask(in); err != nil {
		t.Fatal(err)
	}
	page, err := s.LifecyclePage(0, 0, 1)
	if err != nil || page.ThroughSeq != 2 || !page.HasMore {
		t.Fatalf("%+v %v", page, err)
	}
	if _, _, err = s.LinkTask(in); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.PauseGoal(TransitionInput{GoalID: "goal", Reason: "PRIVATE reason"}); err != nil {
		t.Fatal(err)
	}
	next, err := s.LifecyclePage(page.NextSeq, page.ThroughSeq, 10)
	if err != nil || len(next.Events) != 1 || next.Events[0].TaskID != "task" || next.HasMore {
		t.Fatalf("%+v %v", next, err)
	}
	raw, _ := json.Marshal(next)
	if strings.Contains(string(raw), "PRIVATE") {
		t.Fatal(string(raw))
	}
	reopened := openStore(t, dir)
	all, err := reopened.LifecyclePage(0, 0, 100)
	if err != nil || len(all.Events) != 3 || all.Events[2].Status != GoalPaused {
		t.Fatalf("%+v %v", all, err)
	}
	other := openStore(t, t.TempDir())
	empty, _ := other.LifecyclePage(0, 0, 10)
	if len(empty.Events) != 0 {
		t.Fatal(empty)
	}
	if _, err := s.LifecyclePage(0, 999, 10); err == nil {
		t.Fatal("accepted future cursor")
	}
}

func TestLifecycleLegacyGapAndConcurrentSequence(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	mustTopic(t, s, "topic", "topic")
	mustGoal(t, s, "goal", "topic", "goal")
	p := filepath.Join(dir, stateFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err = json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	delete(st, "lifecycle_events")
	delete(st, "lifecycle_through")
	raw, _ = json.Marshal(st)
	if err = os.WriteFile(p, raw, 0600); err != nil {
		t.Fatal(err)
	}
	page, err := s.LifecyclePage(0, 0, 10)
	if err != nil || !page.HistoryGap || len(page.Events) != 0 {
		t.Fatalf("%+v %v", page, err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			text := "changed"
			if _, _, err := s.UpdateGoal(UpdateGoalInput{GoalID: "goal", Title: &text}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	page, err = s.LifecyclePage(0, 0, 100)
	if err != nil || !page.HistoryGap || len(page.Events) != 8 {
		t.Fatalf("%+v %v", page, err)
	}
	for i, e := range page.Events {
		if e.Seq != uint64(i+1) {
			t.Fatal(page)
		}
	}
}

func TestLifecycleQuestionReplacementKeepsBothFacts(t *testing.T) {
	s := openStore(t, t.TempDir())
	mustTopic(t, s, "topic", "topic")
	mustGoal(t, s, "goal", "topic", "goal")
	for i, id := range []string{"q1", "q2"} {
		_, _, err := s.Ask(AskInput{GoalID: "goal", QuestionID: id, ReplacePending: i > 0, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "PRIVATE prompt"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.LifecyclePage(2, 0, 10)
	if err != nil || len(p.Events) != 1 {
		t.Fatalf("%+v %v", p, err)
	}
	refs := p.Events[0].Changes
	if len(refs) != 2 || refs[0].ID != "q1" || refs[0].State != "superseded" || refs[1].ID != "q2" || refs[1].State != "pending" {
		t.Fatal(refs)
	}
}

func TestLifecycleDefaultCapacityPreservesBusinessAndCursor(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, WithClock(func() time.Time { return time.Unix(100, 0) }))
	mustTopic(t, s, "topic", "topic")
	mustGoal(t, s, "goal", "topic", "goal")
	before, err := s.LifecyclePage(0, 0, 10)
	if err != nil || before.ThroughSeq != 1 {
		t.Fatalf("initial page: %+v %v", before, err)
	}
	// Measure the same business mutation without observation metadata in the
	// old state layout, then fill the remaining space exactly.
	st, err := s.loadState()
	if err != nil {
		t.Fatal(err)
	}
	st.LifecycleEvents, st.LifecycleThrough, st.LifecycleGap = nil, 0, false
	st.StoreSeq++
	st.Goals["goal"].Revision++
	st.Goals["goal"].SpecRevision++
	st.Goals["goal"].Objective = "x"
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	objective := strings.Repeat("x", defaultMaxStateBytes-len(raw)+1)
	if _, _, err := s.UpdateGoal(UpdateGoalInput{GoalID: "goal", Objective: &objective}); err != nil {
		t.Fatal(err)
	}
	reopened := openStore(t, dir)
	g, err := reopened.GetGoal("goal")
	if err != nil || g.Objective != objective {
		t.Fatalf("goal after restart: objective length %d, err %v", len(g.Objective), err)
	}
	page, err := reopened.LifecyclePage(0, before.ThroughSeq, 10)
	if err != nil || !page.HistoryGap || len(page.Events) != 0 || page.NextSeq != before.ThroughSeq {
		t.Fatalf("trimmed fixed window: %+v %v", page, err)
	}
	short := "small again"
	if _, _, err := reopened.UpdateGoal(UpdateGoalInput{GoalID: "goal", Objective: &short}); err != nil {
		t.Fatal(err)
	}
	page, err = reopened.LifecyclePage(before.ThroughSeq, 0, 10)
	if err != nil || !page.HistoryGap || len(page.Events) != 1 || page.ThroughSeq != 3 || page.Events[0].Seq != 3 {
		t.Fatalf("history after capacity recovery: %+v %v", page, err)
	}
}

func TestLifecycleCorruptObservationDoesNotEscapeOrBlockWrites(t *testing.T) {
	for name, corrupt := range map[string]func(map[string]any){
		"shape":     func(st map[string]any) { st["lifecycle_events"] = "PRIVATE" },
		"watermark": func(st map[string]any) { st["lifecycle_through"] = "PRIVATE" },
		"sequence":  func(st map[string]any) { st["lifecycle_events"].([]any)[0].(map[string]any)["seq"] = 900 },
		"identifier": func(st map[string]any) {
			st["lifecycle_events"].([]any)[0].(map[string]any)["task_id"] = "PRIVATE_TOKEN"
		},
		"known but false status": func(st map[string]any) { st["lifecycle_events"].([]any)[0].(map[string]any)["status"] = "completed" },
		"free text": func(st map[string]any) {
			st["lifecycle_events"].([]any)[0].(map[string]any)["signals"] = []string{"goal_created", "PRIVATE"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := openStore(t, dir)
			mustTopic(t, s, "topic", "topic")
			mustGoal(t, s, "goal", "topic", "goal")
			path := filepath.Join(dir, stateFileName)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var disk map[string]any
			if err := json.Unmarshal(raw, &disk); err != nil {
				t.Fatal(err)
			}
			corrupt(disk)
			raw, err = json.Marshal(disk)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			reopened := openStore(t, dir)
			page, err := reopened.LifecyclePage(0, 0, 10)
			if err != nil || !page.HistoryGap || len(page.Events) != 0 {
				t.Fatalf("damaged projection exposed: %+v %v", page, err)
			}
			if _, _, err := reopened.PauseGoal(TransitionInput{GoalID: "goal"}); err != nil {
				t.Fatal(err)
			}
			page, err = reopened.LifecyclePage(0, 0, 10)
			if err != nil || !page.HistoryGap || len(page.Events) != 1 || page.Events[0].Status != GoalPaused {
				t.Fatalf("next persisted transition: %+v %v", page, err)
			}
		})
	}
}

func TestLifecycleFinishingEarlierRunRecordsActualRun(t *testing.T) {
	s := openStore(t, t.TempDir())
	mustTopic(t, s, "topic", "topic")
	mustGoal(t, s, "goal", "topic", "goal")
	for _, id := range []string{"first", "second"} {
		if _, _, err := s.StartRun(StartRunInput{GoalID: "goal", RunID: id, TaskID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.FinishRun(FinishRunInput{GoalID: "goal", RunID: "first", Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	page, err := s.LifecyclePage(0, 0, 10)
	if err != nil || page.HistoryGap || len(page.Events) != 4 || page.Events[3].RunID != "first" || page.Events[3].TaskID != "first" {
		t.Fatalf("run history: %+v %v", page, err)
	}
}

func TestLifecycleInvalidBusinessTaskReferenceKeepsOtherGoalHistory(t *testing.T) {
	dir := t.TempDir()
	store := openStore(t, dir)
	mustTopic(t, store, "topic", "topic")
	mustGoal(t, store, "goal-a", "topic", "first goal")
	mustGoal(t, store, "goal-b", "topic", "second goal")

	update := func(title string) {
		t.Helper()
		if _, _, err := store.UpdateGoal(UpdateGoalInput{GoalID: "goal-a", Title: &title}); err != nil {
			t.Fatal(err)
		}
	}
	for _, title := range []string{"revision two", "revision three", "revision four", "revision five"} {
		update(title)
	}
	before, err := store.LifecyclePage(0, 0, 100)
	if err != nil || len(before.Events) != 6 || before.HistoryGap {
		t.Fatalf("failed to establish initial event history: %+v %v", before, err)
	}
	linked, _, err := store.LinkTask(LinkTaskInput{GoalID: "goal-b", TaskID: "bad/id"})
	if err != nil || len(linked.TaskLinks) != 1 || linked.TaskLinks[0].TaskID != "bad/id" {
		t.Fatalf("business link was modified or rejected: %+v %v", linked.TaskLinks, err)
	}
	update("revision six")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStore(t, dir)
	var afterSeq, through uint64
	var events []LifecycleEvent
	for {
		page, err := reopened.LifecyclePage(afterSeq, through, 2)
		if err != nil || !page.HistoryGap {
			t.Fatalf("reopened page missing gap evidence: %+v %v", page, err)
		}
		events = append(events, page.Events...)
		afterSeq, through = page.NextSeq, page.ThroughSeq
		if !page.HasMore {
			break
		}
	}
	if len(events) != 7 || through != 7 {
		t.Fatalf("history was cleared or unsafe event accepted: %v", events)
	}
	var goalRevisions []uint64
	for _, event := range events {
		if event.TaskID != "" {
			t.Fatalf("unsafe task identifier leaked: %+v", event)
		}
		if event.GoalID == "goal-a" {
			goalRevisions = append(goalRevisions, event.GoalRevision)
		}
	}
	if !slices.Equal(goalRevisions, []uint64{1, 2, 3, 4, 5, 6}) {
		t.Fatalf("retained goal evidence: %v", goalRevisions)
	}
}
