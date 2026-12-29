package uiprotocol

// GoalReviewOfferRef identifies the original adviser offer whose live state
// must be rechecked before a review can rely on its classification.
type GoalReviewOfferRef struct {
	ConversationRef string `json:"conversation_ref"`
	CommandID       string `json:"command_id"`
	OfferID         string `json:"offer_id"`
	AgentRef        string `json:"agent_ref,omitempty"`
}

// GoalReviewArgs requests a review of the selected, existing goal.
type GoalReviewArgs struct {
	RetestSelectionID    string              `json:"retest_selection_id,omitempty"`
	OfferRef             *GoalReviewOfferRef `json:"offer_ref,omitempty"`
	ConfirmCodeChange    bool                `json:"confirm_code_change,omitempty"`
	GoalID               string              `json:"goal_id"`
	ExpectedGoalRevision uint64              `json:"expected_goal_revision"`
	ExpectedWorkspaceID  string              `json:"expected_workspace_id"`
	Steps                []string            `json:"steps"`
	Assertions           []ChatGoalAssertion `json:"assertions,omitempty"`
	ProfileRef           string              `json:"profile_ref,omitempty"`
	WorkspaceRef         string              `json:"workspace_ref,omitempty"`
	VerifierRef          string              `json:"verifier_ref,omitempty"`
	DeadlineSeconds      int                 `json:"deadline_seconds,omitempty"`
	BudgetPolicy         *TaskBudgetPolicy   `json:"budget_policy,omitempty"`
	ManagedPreflight     string              `json:"managed_preflight,omitempty"`
	Authorization        string              `json:"authorization,omitempty"`
}

// GoalReviewStep states the scope and independent check for one displayed step.
type GoalReviewStep struct {
	ID           string   `json:"id"`
	Summary      string   `json:"summary"`
	TargetFiles  []string `json:"target_files"`
	Verification string   `json:"verification"`
}

// GoalReviewOut is a read-only projection. Authorization is a short-lived,
// host-issued confirmation input. A ready plan can still lack execution capacity.
type GoalReviewOut struct {
	RetestSelectionID string           `json:"retest_selection_id,omitempty"`
	RetestNotice      string           `json:"retest_notice,omitempty"`
	Coverage          *GoalCoverageOut `json:"coverage,omitempty"`
	Status            string           `json:"status"`
	Reason            string           `json:"reason,omitempty"`
	Code              string           `json:"code,omitempty"`
	CanConfirm        bool             `json:"can_confirm,omitempty"`
	SourceStatus      string           `json:"source_status,omitempty"`
	Digest            string           `json:"digest,omitempty"`
	BaselineDigest    string           `json:"baseline_digest,omitempty"`
	SuiteID           string           `json:"suite_id,omitempty"`
	SuiteRevision     string           `json:"suite_revision,omitempty"`
	Summary           string           `json:"summary,omitempty"`
	TargetFiles       []string         `json:"target_files,omitempty"`
	// ArtifactPlatforms 来自当前受审提议的封闭平台集合；Set 区分历史缺字段与显式空集合。
	ArtifactPlatforms       []string                `json:"artifact_platforms,omitempty"`
	ArtifactPlatformsSet    bool                    `json:"artifact_platforms_set,omitempty"`
	Artifacts               []GoalReviewArtifactOut `json:"artifacts,omitempty"`
	Steps                   []GoalReviewStep        `json:"steps,omitempty"`
	Assertions              []ChatGoalAssertion     `json:"assertions,omitempty"`
	ExpiresAt               string                  `json:"expires_at,omitempty"`
	Authorization           string                  `json:"authorization,omitempty"`
	ProfileRef              string                  `json:"profile_ref,omitempty"`
	WorkspaceRef            string                  `json:"workspace_ref,omitempty"`
	VerifierRef             string                  `json:"verifier_ref,omitempty"`
	VerifierDigest          string                  `json:"verifier_digest,omitempty"`
	ConfigRevision          string                  `json:"config_revision,omitempty"`
	Agent                   string                  `json:"agent,omitempty"`
	Model                   string                  `json:"model,omitempty"`
	ModelRef                string                  `json:"model_ref,omitempty"`
	Isolation               string                  `json:"isolation,omitempty"`
	DeadlineSeconds         int                     `json:"deadline_seconds,omitempty"`
	BudgetPolicy            *TaskBudgetPolicy       `json:"budget_policy,omitempty"`
	RunAuthorizationSeconds int                     `json:"run_authorization_seconds,omitempty"`
}

type GoalReviewArtifactOut struct {
	Platform          string `json:"platform"`
	Label             string `json:"label"`
	Status            string `json:"status"`
	InputBasis        string `json:"input_basis"`
	PresetDigest      string `json:"preset_digest,omitempty"`
	ToolchainIdentity string `json:"toolchain_identity,omitempty"`
	TemplateDigest    string `json:"template_digest,omitempty"`
	Responsibility    string `json:"responsibility,omitempty"`
	Detail            string `json:"detail,omitempty"`
}

// GoalReviewedPlanArgs returns the displayed plan and marks the user's approval.
// Only the host can issue Authorization or Preparation. Neither proves user approval.
type GoalReviewedPlanArgs struct {
	RetestSelectionID string   `json:"retest_selection_id,omitempty"`
	Digest            string   `json:"digest"`
	Steps             []string `json:"steps"`
	ExpiresAt         string   `json:"expires_at"`
	Authorization     string   `json:"authorization"`
	Preparation       string   `json:"preparation,omitempty"`
	Approved          bool     `json:"approved"`
}
