package runmodel

import "time"

// ReviewedCodingPlan comes from the host's confirmation receipt for one exact plan.
// Only taskruntime.BindReviewedPlan can bind it to a submission. Its lifetime is
// limited to the initial run created by CommandID.
type ReviewedCodingPlan struct {
	ReviewRef      string   `json:"review_ref"`
	CommandID      string   `json:"command_id"`
	GoalID         string   `json:"goal_id"`
	GoalRevision   string   `json:"goal_revision"`
	WorkspaceRoot  string   `json:"workspace_root"`
	BaselineDigest string   `json:"baseline_digest"`
	PlanDigest     string   `json:"plan_digest"`
	VerifierRef    string   `json:"verifier_ref"`
	VerifierDigest string   `json:"verifier_digest"`
	AllowedPaths   []string `json:"allowed_paths"`
	PlanJSON       string   `json:"plan_json"`
	Approver       string   `json:"approver"`
	// ArtifactPlatforms 是本方案获准交付的平台实物集合；ArtifactPlatformsSet 区分历史缺字段与新版显式空集合。
	ArtifactPlatforms    []string `json:"artifact_platforms,omitempty"`
	ArtifactPlatformsSet bool     `json:"artifact_platforms_set,omitempty"`
	// ArtifactFactsDigest 绑定批准时的工具链登记身份、逐端模板事实与输入依据；BaselinePresetDigest 绑定沿用基线预设字节。
	ArtifactFactsDigest  string            `json:"artifact_facts_digest,omitempty"`
	BaselinePresetDigest string            `json:"baseline_preset_digest,omitempty"`
	ArtifactToolchains   map[string]string `json:"artifact_toolchains,omitempty"`
	ArtifactTemplates    map[string]string `json:"artifact_templates,omitempty"`
	IssuedAt             time.Time         `json:"issued_at"`
	ExpiresAt            time.Time         `json:"expires_at"`
	NoAdditionalDeadline bool              `json:"no_additional_deadline,omitempty"`

	// BoundSpecDigest is set by taskruntime after all trusted launch options
	// are applied. It is persisted for validation and command replay.
	BoundSpecDigest string `json:"bound_spec_digest"`
}
