package taskruntime

import (
	"cmp"
	"slices"
	"time"
)

type CodingCompletion struct {
	TaskID        string    `json:"task_id"`
	Run           string    `json:"run"`
	Stage         Stage     `json:"stage"`
	Revision      uint64    `json:"revision"`
	GrantEpoch    uint64    `json:"grant_epoch"`
	FirstEventSeq uint64    `json:"first_event_seq,omitempty"`
	At            time.Time `json:"at"`
	SupersededAt  time.Time `json:"superseded_at,omitzero"`
}

func (c CodingCompletion) scanTime() time.Time {
	if !c.SupersededAt.IsZero() {
		return c.SupersededAt
	}
	return c.At
}

func compareCodingCompletion(a, b CodingCompletion) int {
	return cmp.Or(a.scanTime().Compare(b.scanTime()), cmp.Compare(a.TaskID, b.TaskID), cmp.Compare(a.Run, b.Run))
}

// CodingCompletions lists current and superseded terminal coding runs in one registered root.
func (rt *Runtime) CodingCompletions(root string, after, through time.Time, afterTask, afterRun string, limit int) []CodingCompletion {
	rt.mu.Lock()
	var rows []CodingCompletion
	cursor := CodingCompletion{At: after, TaskID: afterTask, Run: afterRun}
	add := func(c *CodingCompletion) {
		if c != nil && compareCodingCompletion(*c, cursor) > 0 && !c.scanTime().After(through) {
			rows = append(rows, *c)
		}
	}
	for _, t := range rt.st.Tasks {
		if t.Spec.Workspace.Root != root || !isCodingSOPTask(t) {
			continue
		}
		add(terminalCodingCompletion(t))
		for _, event := range t.Events {
			add(event.SupersededCodingRun)
		}
	}
	rt.mu.Unlock()
	slices.SortFunc(rows, compareCodingCompletion)
	return rows[:min(limit, len(rows))]
}

func terminalCodingCompletion(t *taskRecord) *CodingCompletion {
	if !t.Stage.Terminal() || t.LastRun == nil {
		return nil
	}
	at := t.UpdatedAt
	var first uint64
	for _, event := range t.Events {
		if event.Kind == EventStageChanged {
			at = event.At
		}
		if event.Run == t.LastRun.Spec.Run && first == 0 {
			first = event.Seq
		}
	}
	return &CodingCompletion{TaskID: t.ID, Run: string(t.LastRun.Spec.Run), Stage: t.Stage, Revision: t.Revision,
		GrantEpoch: t.GrantEpoch, FirstEventSeq: first, At: at}
}
