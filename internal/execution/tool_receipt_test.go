package execution

import (
	"fmt"
	"testing"

	"teda/internal/runmodel"
)

type receiptObserver struct {
	runmodel.Observer
	events []runmodel.ProgressEvent
}

func (o *receiptObserver) Emit(event runmodel.ProgressEvent) error {
	o.events = append(o.events, event)
	return nil
}

func TestToolReferenceHasNoSharedOverflowID(t *testing.T) {
	obs := &receiptObserver{}
	p := &projector{spec: runmodel.RunSpec{Task: "task-1", Run: "run-1"}, obs: obs,
		redact: func(text string) string { return text }, textLimit: 200, totalLimit: 1 << 20}
	for n := 0; n < 4100; n++ {
		p.emitTool("session", &updateFrame{SessionUpdate: updateToolCall, ToolCallID: fmt.Sprint(n)}, false)
	}
	seen := map[runmodel.ToolCallID]bool{}
	for _, ev := range obs.events {
		if ev.Tool.Call == "" || seen[ev.Tool.Call] {
			t.Fatalf("missing or reused reference at %d: %+v", len(seen), ev.Tool)
		}
		seen[ev.Tool.Call] = true
	}
	if len(seen) != 4100 {
		t.Fatalf("observed %d calls", len(seen))
	}
}
