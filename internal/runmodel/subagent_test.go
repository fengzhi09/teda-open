package runmodel

import (
	"errors"
	"strings"
	"testing"
)

func TestUsageEvidenceSubagentValidation(t *testing.T) {
	ev := validUsageEvidence()
	ev.SubagentSession = "child-B"
	ev.IncludedInParent = true
	if err := ev.Validate(); err != nil {
		t.Fatalf("valid subagent usage evidence rejected: %v", err)
	}
	badIncluded := validUsageEvidence()
	badIncluded.IncludedInParent = true
	if err := badIncluded.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("IncludedInParent without SubagentSession = %v, want ErrInvalid", err)
	}
	for _, bad := range []string{" child", "child ", "child\n1", strings.Repeat("c", 129)} {
		ev := validUsageEvidence()
		ev.SubagentSession = bad
		if err := ev.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("bad SubagentSession %q = %v, want ErrInvalid", bad, err)
		}
	}
}
