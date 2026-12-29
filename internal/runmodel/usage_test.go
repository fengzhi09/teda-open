package runmodel

import (
	"strings"
	"testing"
	"time"
)

func validUsageEvidence() UsageEvidence {
	ctx := int64(120)
	win := int64(200)
	return UsageEvidence{Run: "r-0123456789abcdef", Phase: "execute", Provider: "fake-agent 1.0",
		RequestedModel: "model-a", ActualModel: "model-a",
		Input:         UnknownUsageTokens("未取得输入回执"),
		Output:        UnknownUsageTokens("未取得输出回执"),
		ContextTokens: &ctx, WindowTokens: &win, Cumulative: true,
		Source: "acp:session/usage_update", At: time.Unix(100, 0)}
}

func TestUsageEvidenceValidateAcceptsReceiptAndNonReceipt(t *testing.T) {
	if err := validUsageEvidence().Validate(); err != nil {
		t.Fatalf("context evidence: %v", err)
	}
	ev := validUsageEvidence()
	ev.Input, ev.Output = ReceiptTokens(10, "acp:turn/usage"), ReceiptTokens(5, "acp:turn/usage")
	if err := ev.Validate(); err != nil {
		t.Fatalf("receipt evidence: %v", err)
	}
	if !ev.HasReceipt() {
		t.Fatal("receipt evidence must report HasReceipt")
	}
}

func TestUsageEvidenceValidateRejectsInvalid(t *testing.T) {
	cases := map[string]func(*UsageEvidence){
		"empty run":        func(e *UsageEvidence) { e.Run = "" },
		"empty phase":      func(e *UsageEvidence) { e.Phase = " " },
		"control in phase": func(e *UsageEvidence) { e.Phase = "exec\nute" },
		"zero time":        func(e *UsageEvidence) { e.At = time.Time{} },
		"negative context": func(e *UsageEvidence) { v := int64(-1); e.ContextTokens = &v },
		"context over window": func(e *UsageEvidence) {
			v, w := int64(300), int64(200)
			e.ContextTokens, e.WindowTokens = &v, &w
		},
		"receipt without source": func(e *UsageEvidence) {
			e.Input = ReceiptTokens(1, "")
		},
		"receipt with reason": func(e *UsageEvidence) {
			e.Input = UsageTokens{Kind: UsageTokenReceipt, Count: 1, Source: "s", Reason: "r"}
		},
		"non-receipt with count": func(e *UsageEvidence) {
			e.Output = UsageTokens{Kind: UsageTokenContext, Count: 9, Reason: "r"}
		},
		"unknown without reason": func(e *UsageEvidence) {
			e.Output = UnknownUsageTokens("  ")
		},
		"unknown kind": func(e *UsageEvidence) {
			e.Output = UsageTokens{Kind: "event_count", Reason: "r"}
		},
		"negative receipt": func(e *UsageEvidence) {
			e.Input = ReceiptTokens(-1, "s")
		},
	}
	for name, mutate := range cases {
		ev := validUsageEvidence()
		mutate(&ev)
		if err := ev.Validate(); err == nil {
			t.Fatalf("%s: want error", name)
		}
	}
}

func TestEventUsageKindIsKnownAndCarriesEvidence(t *testing.T) {
	if !EventUsage.Known() {
		t.Fatal("EventUsage must be a known event kind")
	}
	if EventKind("usage_update").Known() {
		t.Fatal("unknown event kind must stay rejected")
	}
	ev := validUsageEvidence()
	p := ProgressEvent{Run: ev.Run, Kind: EventUsage, Usage: &ev, At: ev.At}
	if p.Usage == nil || p.Usage.Phase != "execute" {
		t.Fatalf("usage evidence not carried: %+v", p)
	}
}

func TestUsageEvidenceReceiptIDValidation(t *testing.T) {
	ev := validUsageEvidence()
	ev.ReceiptID = "rcpt-001"
	if err := ev.Validate(); err != nil {
		t.Fatalf("valid receipt id: %v", err)
	}
	for name, bad := range map[string]string{
		"leading_space":  " rcpt-1",
		"trailing_space": "rcpt-1 ",
		"control_char":   "rcpt\n1",
		"too_long":       strings.Repeat("r", 129),
	} {
		ev.ReceiptID = bad
		if err := ev.Validate(); err == nil {
			t.Fatalf("%s: want error for invalid receipt id", name)
		}
	}
}
