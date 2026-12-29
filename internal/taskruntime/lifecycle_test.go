package taskruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"teda/internal/runmodel"
)

func TestLifecycleProjectionRealTask(t *testing.T) {
	dir, root := stateDir(t), t.TempDir()
	ready, release := make(chan struct{}), make(chan struct{})
	ex := &fakeExecutor{stopOK: true, onExecute: func(_ runmodel.RunSpec, _ runmodel.Observer) {
		close(ready)
		<-release
	}}
	rt := newTestRuntime(t, ex, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, dir)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	spec := testSpec(root)
	spec.Goal = "private test material"
	view, err := rt.Submit(context.Background(), "lifecycle-submit", spec)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("executor did not start")
	}
	first, err := rt.LifecyclePage(root, 0, 0, 1)
	if err != nil || len(first.Events) != 1 || first.Events[0].Action != LifecycleCreated || !first.HasMore {
		t.Fatalf("initial page: %+v, %v", first, err)
	}
	snap, err := rt.LifecycleSnapshot(root)
	if err != nil || len(snap.Tasks) != 1 || snap.Tasks[0].TaskID != view.ID ||
		snap.Tasks[0].Phase != StageRunning || snap.Tasks[0].Run != first.Events[0].Run || snap.ThroughSeq != first.ThroughSeq {
		t.Fatalf("active snapshot: %+v, %v", snap, err)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if s, _ := rt.stageOf(view.ID); s.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("task did not settle")
		}
		time.Sleep(time.Millisecond)
	}
	bounded, err := rt.LifecyclePage(root, first.NextSeq, first.ThroughSeq, 100)
	if err != nil || bounded.NextSeq != first.ThroughSeq || bounded.HasMore {
		t.Fatalf("bounded page: %+v, %v", bounded, err)
	}
	next, err := rt.LifecyclePage(root, first.ThroughSeq, 0, 100)
	if err != nil || len(next.Events) == 0 || next.Events[len(next.Events)-1].Action != LifecycleCompleted {
		t.Fatalf("terminal evidence: %+v, %v", next, err)
	}
	for _, event := range append(bounded.Events, next.Events...) {
		raw, err := json.Marshal(event)
		if err != nil || strings.Contains(string(raw), root) || strings.Contains(string(raw), spec.Goal) {
			t.Fatalf("projection exposed private data: %s, %v", raw, err)
		}
	}
	if err := rt.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	reopened := newTestRuntime(t, &fakeExecutor{}, fakePrep{t.TempDir()}, &fakeVer{}, dir)
	replay, err := reopened.LifecyclePage(root, first.ThroughSeq, next.ThroughSeq, 100)
	if err != nil || !reflect.DeepEqual(next, replay) {
		t.Fatalf("durable replay: %+v, %v", replay, err)
	}
}

func TestLifecyclePaginationLegacyGapAndScope(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	rt := newTestRuntime(t, &fakeExecutor{}, fakePrep{t.TempDir()}, &fakeVer{}, stateDir(t))
	err := rt.mutate(func(st *persisted) error {
		for i := range 530 {
			id := fmt.Sprintf("t-%016x", i)
			task := &taskRecord{ID: id, Stage: StageFailed, Revision: 2, Spec: testSpec(root)}
			st.Tasks[id] = task
			if i == 0 {
				task.Events = append(task.Events, eventRecord{Seq: st.nextSeq(), Kind: EventStageChanged, Text: "legacy secret"})
			}
			if err := rt.appendEvent(st, task, "", 0, EventStageChanged, "irrelevant"); err != nil {
				return err
			}
		}
		id := "t-000000000000ffff"
		task := &taskRecord{ID: id, Stage: StageFailed, Revision: 1, Spec: testSpec(other)}
		st.Tasks[id] = task
		return rt.appendEvent(st, task, "", 0, EventStageChanged, "other project")
	})
	if err != nil {
		t.Fatal(err)
	}
	var cursor, through uint64
	var count int
	for {
		page, err := rt.LifecyclePage(root, cursor, through, 23)
		if err != nil || page.HistoryGap != (cursor == 0) || page.NextSeq <= cursor {
			t.Fatalf("page from %d: %+v, %v", cursor, page, err)
		}
		for _, event := range page.Events {
			if event.Seq <= cursor || event.TaskID == "t-000000000000ffff" || event.Phase != StageFailed {
				t.Fatalf("unexpected event: %+v", event)
			}
			cursor = event.Seq
			count++
		}
		cursor, through = page.NextSeq, page.ThroughSeq
		if !page.HasMore {
			break
		}
	}
	if count != 530 || cursor != through {
		t.Fatalf("reached %d events at %d, want 530 through %d", count, cursor, through)
	}
	for _, invalid := range []string{"", root + "/..", "relative"} {
		if _, err := rt.LifecyclePage(invalid, 0, 0, 1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid root %q: %v", invalid, err)
		}
	}
	if _, err := rt.LifecyclePage(root, 0, through+1, 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted future through: %v", err)
	}
	nested, err := rt.LifecyclePage(root+"/nested", 0, through, 1)
	if err != nil || len(nested.Events) != 0 || nested.HistoryGap || nested.NextSeq != through {
		t.Fatalf("exact scope: %+v, %v", nested, err)
	}
}
