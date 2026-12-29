package runmodel

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestNormalizeAcceptanceAssertionsRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		a    AcceptanceAssertion
	}{
		{"abs_path", AcceptanceAssertion{Kind: AssertFileContains, Path: "/etc/passwd", Text: "root"}},
		{"dotdot", AcceptanceAssertion{Kind: AssertFileContains, Path: "../product.js", Text: "x"}},
		{"backslash", AcceptanceAssertion{Kind: AssertFileContains, Path: `a\b.js`, Text: "x"}},
		{"empty_text", AcceptanceAssertion{Kind: AssertFileContains, Path: "product.js", Text: ""}},
		{"bad_kind", AcceptanceAssertion{Kind: "exec_script", Path: "product.js", Text: "x"}},
		{"bad_json_value", AcceptanceAssertion{Kind: AssertJSONEquals, Path: "a.json", JSONPath: []string{"k"}, Value: json.RawMessage(`{bad`)}},
		{"empty_file_refs_path", AcceptanceAssertion{Kind: AssertFileRefs, Path: "a.json"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := NormalizeAcceptanceAssertions([]AcceptanceAssertion{tc.a}); !errors.Is(err, ErrInvalid) {
				t.Fatalf("expected ErrInvalid for %s, got %v", tc.name, err)
			}
		})
	}
}
