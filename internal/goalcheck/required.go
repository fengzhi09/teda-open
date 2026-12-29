package goalcheck

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// RequiredCheck is a user-confirmed criterion tied to an independent verifier and its exact scope.
type RequiredCheck struct {
	ID          string `json:"id" yaml:"id"`
	Label       string `json:"label" yaml:"label"`
	Scope       string `json:"scope" yaml:"scope"`
	VerifierRef string `json:"verifier_ref" yaml:"verifier_ref"`
}

var requiredCheckID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func ValidRequiredCheckID(id string) bool {
	return requiredCheckID.MatchString(id)
}

func ValidateRequiredChecks(checks []RequiredCheck) error {
	if len(checks) > 32 {
		return fmt.Errorf("required_checks: at most 32 checks are allowed")
	}
	seen := make(map[string]bool, len(checks))
	for _, check := range checks {
		if !ValidRequiredCheckID(check.ID) || !ValidRequiredCheckID(check.VerifierRef) ||
			check.Label == "" || check.Scope == "" || strings.TrimSpace(check.Label) != check.Label ||
			strings.TrimSpace(check.Scope) != check.Scope || len(check.Label) > 512 || len(check.Scope) > 1024 {
			return fmt.Errorf("required_checks: invalid ID, label, scope or verifier reference")
		}
		if seen[check.ID] {
			return fmt.Errorf("required_checks: duplicate check ID %q", check.ID)
		}
		seen[check.ID] = true
	}
	return nil
}

// CanonicalRequiredChecks returns a copy ordered by the unique check ID.
func CanonicalRequiredChecks(checks []RequiredCheck) []RequiredCheck {
	ordered := slices.Clone(checks)
	slices.SortFunc(ordered, func(a, b RequiredCheck) int { return strings.Compare(a.ID, b.ID) })
	return ordered
}

// EqualRequiredChecks compares validated check lists regardless of their display order.
func EqualRequiredChecks(a, b []RequiredCheck) bool {
	return slices.Equal(CanonicalRequiredChecks(a), CanonicalRequiredChecks(b))
}

type CriterionBinding struct {
	ToolVersion     string `json:"tool_version"`
	WorkspaceID     string `json:"workspace_id"`
	ProjectRef      string `json:"project_ref"`
	GoalID          string `json:"goal_id"`
	SpecRevision    uint64 `json:"spec_revision"`
	CriterionID     string `json:"criterion_id"`
	Scope           string `json:"scope"`
	VerifierRef     string `json:"verifier_ref"`
	VerifierDigest  string `json:"verifier_digest"`
	TaskID          string `json:"task_id"`
	RunID           string `json:"run_id"`
	DeliveryID      string `json:"delivery_id"`
	DeliveryVersion int    `json:"delivery_version"`
	CandidateID     string `json:"candidate_id"`
	TreeDigest      string `json:"tree_digest"`
	PatchDigest     string `json:"patch_digest"`
	SnapshotDigest  string `json:"snapshot_digest"`
}
