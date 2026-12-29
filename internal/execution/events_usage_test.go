package execution

import (
	"context"
	"github.com/caelis-labs/acp-go-sdk"
	"testing"

	"teda/internal/runmodel"
)

type usageCaptureObserver struct {
	events []runmodel.ProgressEvent
}

func (o *usageCaptureObserver) Emit(ev runmodel.ProgressEvent) error {
	o.events = append(o.events, ev)
	return nil
}

func (o *usageCaptureObserver) Permission(_ context.Context, req runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	return runmodel.PermissionDecision{Run: req.Run, GrantEpoch: req.GrantEpoch, Command: req.Command, Allow: false}, nil
}

func TestProjectorUsageUpdateEmitsNonReceiptEvidence(t *testing.T) {
	obs := &usageCaptureObserver{}
	subagents := newSubagentIndex(4)
	spec := runmodel.RunSpec{
		Task:       "task-1",
		Run:        "run-1",
		Attempt:    1,
		GrantEpoch: 1,
		Spec: runmodel.TaskSpec{
			Runtime: runmodel.RuntimeProfile{Model: "req-model"},
		},
	}
	proj := &projector{
		spec:       spec,
		obs:        obs,
		redact:     func(s string) string { return s },
		textLimit:  1024,
		totalLimit: 4096,
		phase:      "execute",
		subagents:  subagents,
	}
	proj.publishRoot("root-sess")
	proj.sessionUpdate(acp.SessionNotification{
		SessionId: "root-sess",
		Update: acp.SessionUpdate{
			UsageUpdate: &acp.SessionUsageUpdate{
				SessionUpdate: "usage_update",
				Used:          1200,
				Size:          32000,
			},
		},
	})

	if len(obs.events) != 1 {
		t.Fatalf("want 1 event, got %d: %+v", len(obs.events), obs.events)
	}
	ev := obs.events[0]
	if ev.Kind != runmodel.EventUsage || ev.Usage == nil {
		t.Fatalf("want EventUsage with UsageEvidence, got %+v", ev)
	}
	if err := ev.Usage.Validate(); err != nil {
		t.Fatalf("UsageEvidence.Validate: %v", err)
	}
	if ev.Usage.HasReceipt() || ev.Usage.Input.Kind != runmodel.UsageTokenContext || ev.Usage.Input.Count != 0 {
		t.Fatalf("usage_update must never be treated as receipt: %+v", ev.Usage)
	}
	if ev.Usage.Output.Kind != runmodel.UsageTokenUnknown || ev.Usage.Output.Count != 0 {
		t.Fatalf("usage_update output must remain unknown: %+v", ev.Usage.Output)
	}
	if ev.Usage.ContextTokens == nil || *ev.Usage.ContextTokens != 1200 || ev.Usage.WindowTokens == nil || *ev.Usage.WindowTokens != 32000 {
		t.Fatalf("unexpected context/window tokens: %+v", ev.Usage)
	}
	if ev.Usage.ReceiptID != "" {
		t.Fatalf("usage_update has no stable receipt identity and must not fabricate one: %+v", ev.Usage)
	}

	// 相同 usage_update 重复投射：证据保持等价（仅时间戳不同），不会伪造回执身份
	proj.sessionUpdate(acp.SessionNotification{
		SessionId: "root-sess",
		Update: acp.SessionUpdate{
			UsageUpdate: &acp.SessionUsageUpdate{
				SessionUpdate: "usage_update",
				Used:          1200,
				Size:          32000,
			},
		},
	})
	if len(obs.events) != 2 {
		t.Fatalf("want 2 events, got %d", len(obs.events))
	}
	again := obs.events[1].Usage
	if again.ReceiptID != "" || again.HasReceipt() || again.ContextTokens == nil || *again.ContextTokens != 1200 {
		t.Fatalf("repeated usage_update must stay non-receipt context evidence: %+v", again)
	}
}

func TestProjectorSubagentUsageUpdateEmitsScopedNonReceiptEvidence(t *testing.T) {
	obs := &usageCaptureObserver{}
	subagents := newSubagentIndex(4)
	spec := runmodel.RunSpec{
		Task:       "task-1",
		Run:        "run-1",
		Attempt:    1,
		GrantEpoch: 1,
		Spec: runmodel.TaskSpec{
			GoalID:  "goal-1",
			Runtime: runmodel.RuntimeProfile{Model: "req-model"},
		},
	}
	proj := &projector{
		spec:       spec,
		obs:        obs,
		redact:     func(s string) string { return s },
		textLimit:  1024,
		totalLimit: 4096,
		phase:      "execute",
		subagents:  subagents,
	}
	proj.publishRoot("root-sess")
	// 公告已证实子会话
	proj.sessionUpdate(acp.SessionNotification{
		SessionId: "root-sess",
		Update: acp.SessionUpdate{
			SubagentUpdate: &acp.SessionSubagentUpdate{
				SessionUpdate: "subagent_update",
				SessionId:     "child-1",
			},
		},
	})
	// 子会话发来 usage_update：必须投射为带 SubagentSession 的非回执证据，不能覆盖根上下文或伪造回执
	proj.sessionUpdate(acp.SessionNotification{
		SessionId: "child-1",
		Update: acp.SessionUpdate{
			UsageUpdate: &acp.SessionUsageUpdate{
				SessionUpdate: "usage_update",
				Used:          500,
				Size:          16000,
			},
		},
	})
	// 未公告外来会话发来 usage_update：绝不得产生 EventUsage
	proj.sessionUpdate(acp.SessionNotification{
		SessionId: "rogue-1",
		Update: acp.SessionUpdate{
			UsageUpdate: &acp.SessionUsageUpdate{
				SessionUpdate: "usage_update",
				Used:          999,
				Size:          16000,
			},
		},
	})

	var usageEvs []*runmodel.UsageEvidence
	for _, ev := range obs.events {
		if ev.Kind == runmodel.EventUsage && ev.Usage != nil {
			usageEvs = append(usageEvs, ev.Usage)
		}
	}
	if len(usageEvs) != 1 {
		t.Fatalf("want exactly 1 subagent EventUsage (foreign must be dropped), got %d: %+v", len(usageEvs), usageEvs)
	}
	u := usageEvs[0]
	if err := u.Validate(); err != nil {
		t.Fatalf("subagent usage evidence invalid: %v", err)
	}
	if u.SubagentSession != "child-1" || u.HasReceipt() || u.Input.Kind != runmodel.UsageTokenContext || u.Output.Kind != runmodel.UsageTokenUnknown {
		t.Fatalf("unexpected subagent usage evidence: %+v", u)
	}
	if u.ContextTokens == nil || *u.ContextTokens != 500 || u.WindowTokens == nil || *u.WindowTokens != 16000 {
		t.Fatalf("unexpected subagent context/window tokens: %+v", u)
	}
}
