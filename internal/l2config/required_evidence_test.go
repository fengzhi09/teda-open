package l2config

import (
	"slices"
	"testing"

	"teda/internal/goalcheck"
)

func TestRequiredEvidencePolicyRegistrationIdentity(t *testing.T) {
	checks := []goalcheck.RequiredCheck{
		{ID: "a", Label: "第一验收", Scope: "登记范围甲", VerifierRef: "lab"},
		{ID: "b", Label: "第二验收", Scope: "登记范围乙", VerifierRef: "lab"},
	}
	root := t.TempDir()
	registry := func(checks []goalcheck.RequiredCheck) []string {
		return registryLines(&Config{Workspaces: []WorkspaceConfig{{
			Ref: "project", Path: root,
			RequiredEvidenceByVerifier: map[string][]goalcheck.RequiredCheck{"verifier": checks},
		}}})
	}

	initial := registry(checks)
	reordered := registry([]goalcheck.RequiredCheck{checks[1], checks[0]})
	if !slices.Equal(initial, reordered) {
		t.Fatalf("reordering changed registration: %v and %v", initial, reordered)
	}
	for _, tc := range []struct {
		name   string
		change func(*goalcheck.RequiredCheck)
	}{
		{"id", func(check *goalcheck.RequiredCheck) { check.ID += "-other" }},
		{"label", func(check *goalcheck.RequiredCheck) { check.Label += "（新）" }},
		{"scope", func(check *goalcheck.RequiredCheck) { check.Scope += "（新）" }},
		{"verifier", func(check *goalcheck.RequiredCheck) { check.VerifierRef += "-other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := slices.Clone(checks)
			tc.change(&changed[0])
			if slices.Equal(registry(changed), initial) {
				t.Fatal("changed requirement kept its registration identity")
			}
		})
	}
}
