package uiprotocol

// GoalCoverageStatus describes applicability independently of execution readiness.
type GoalCoverageStatus string

const (
	GoalCoverageCovered               GoalCoverageStatus = "covered"
	GoalCoverageUnclassified          GoalCoverageStatus = "unclassified"
	GoalCoverageInsufficient          GoalCoverageStatus = "insufficient"
	GoalCoverageNeedsAuthorization    GoalCoverageStatus = "needs_authorization"
	GoalCoverageMissing               GoalCoverageStatus = "missing"
	GoalCoverageDependencyUnavailable GoalCoverageStatus = "dependency_unavailable"
	GoalCoverageConflict              GoalCoverageStatus = "conflict"
)

// GoalCoverageOut reports the result of checking the current goal against live contracts.
type GoalCoverageOut struct {
	Status        GoalCoverageStatus `json:"status"`
	Reason        string             `json:"reason"`
	Dependency    string             `json:"dependency,omitempty"`
	SuiteID       string             `json:"suite_id,omitempty"`
	SuiteRevision string             `json:"suite_revision,omitempty"`
	Proof         string             `json:"proof,omitempty"`
	ExpiresAt     string             `json:"expires_at,omitempty"`
}

// GoalMaintenanceArgs authorizes recording the reviewed gap in the current project.
type GoalMaintenanceArgs struct {
	Approved bool   `json:"approved"`
	Proof    string `json:"proof"`
}

// GoalMaintenanceOut identifies the draft that was created or linked.
type GoalMaintenanceOut struct {
	GoalID  string `json:"goal_id"`
	TopicID string `json:"topic_id"`
	Created bool   `json:"created"`
}
