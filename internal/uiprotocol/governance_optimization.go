package uiprotocol

import "time"

const (
	FuncGovernanceOpportunities = "ui.governance.opportunities"
	FuncGovernanceSelect        = "ui.governance.select"
)

type OptimizationScope struct {
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	WorkspaceID               string `json:"workspace_id"`
	GoalID                    string `json:"goal_id"`
}

type GovernanceOpportunitiesArgs struct {
	RequestID  string `json:"request_id"`
	APIVersion string `json:"api_version"`
	OptimizationScope
}

type GovernanceOpportunitiesOut struct {
	Base
	WorkspaceID   string                    `json:"workspace_id"`
	GoalID        string                    `json:"goal_id"`
	GoalRevision  uint64                    `json:"goal_revision"`
	Opportunities []OptimizationOpportunity `json:"opportunities"`
	Comparisons   []OptimizationComparison  `json:"comparisons"`
}

type OptimizationOpportunity struct {
	ID             string `json:"id"`
	Layer          string `json:"layer"`
	Kind           string `json:"kind"`
	Summary        string `json:"summary"`
	Step           string `json:"step,omitempty"`
	TaskID         string `json:"task_id"`
	RunID          string `json:"run_id"`
	SuiteID        string `json:"suite_id"`
	SuiteRevision  string `json:"suite_revision"`
	EvidenceDigest string `json:"evidence_digest"`
	VersionPinned  bool   `json:"version_pinned"`
}

type GovernanceSelectArgs struct {
	RequestID  string `json:"request_id"`
	APIVersion string `json:"api_version"`
	OptimizationScope
	ExpectedGoalRevision uint64 `json:"expected_goal_revision"`
	CommandID            string `json:"command_id"`
	OpportunityID        string `json:"opportunity_id"`
	EvidenceDigest       string `json:"evidence_digest"`
	Approved             bool   `json:"approved"`
}

type GovernanceSelectOut struct {
	Base
	Selection OptimizationSelection `json:"selection"`
}

type OptimizationSelection struct {
	ID           string                  `json:"id"`
	Opportunity  OptimizationOpportunity `json:"opportunity"`
	GoalRevision uint64                  `json:"goal_revision"`
	SelectedAt   time.Time               `json:"selected_at"`
}

// OptimizationComparison reports the independent results for one selected example.
type OptimizationComparison struct {
	SelectionID   string                  `json:"selection_id"`
	OpportunityID string                  `json:"opportunity_id"`
	GoalRevision  uint64                  `json:"goal_revision"`
	Opportunity   OptimizationOpportunity `json:"opportunity"`
	Status        string                  `json:"status"`
	Reason        string                  `json:"reason"`
	Attribution   string                  `json:"attribution"`
	Source        OptimizationSample      `json:"source"`
	Candidate     *OptimizationSample     `json:"candidate,omitempty"`
	Version       *OptimizationVersion    `json:"version,omitempty"`
}

// OptimizationSample contains only identifiers and a read-only evidence summary.
type OptimizationSample struct {
	TaskID             string `json:"task_id"`
	RunID              string `json:"run_id"`
	SuiteID            string `json:"suite_id"`
	SuiteRevision      string `json:"suite_revision"`
	VersionPinned      bool   `json:"version_pinned"`
	State              string `json:"state"`
	VerificationStatus string `json:"verification_status"`
	EvidenceDigest     string `json:"evidence_digest,omitempty"`
}
