package uiprotocol

import (
	"encoding/json"
	"slices"
)

// 长任务运行中/暂停期间补充要求与调整允许模型/执行档位的统一函数名（仅在响应视图修订 2 开放）。
// 客户端只传已登记的 profile_ref 与 command_id/preview_digest，绝不传镜像、argv、环境变量、模型猜测名或宿主路径。
const (
	FuncTasksSteerPreview = "ui.tasks.steer.preview"
	FuncTasksSteerConfirm = "ui.tasks.steer.confirm"
	FuncTasksSteerEdit    = "ui.tasks.steer.edit"
	FuncTasksSteerCancel  = "ui.tasks.steer.cancel"
	FuncTasksSteerReview  = "ui.tasks.steer.review"
)

// TaskSteerFunctions 是全部已开放的长任务补充要求与调整模型函数。
var TaskSteerFunctions = []string{
	FuncTasksSteerPreview,
	FuncTasksSteerConfirm,
	FuncTasksSteerEdit,
	FuncTasksSteerCancel,
	FuncTasksSteerReview,
}

// IsTaskSteerFunction 报告函数名是否属于长任务补充要求/调整模型函数。
func IsTaskSteerFunction(name string) bool {
	return slices.Contains(TaskSteerFunctions, name)
}

// 调整生命周期状态、提交模式、生效时机、派发语义与优先控制状态的封闭取值。
const (
	TaskSteerStatusPending     = "pending"
	TaskSteerStatusApplied     = "applied"
	TaskSteerStatusCanceled    = "canceled"
	TaskSteerStatusInterrupted = "interrupted"

	TaskSteerApplySafePoint      = "safe_point"
	TaskSteerApplyReplanDispatch = "replan_dispatch"

	TaskSteerTimingNextSafePoint = "next_safe_point"
	TaskSteerTimingOnResume      = "on_resume"
	TaskSteerTimingImmediate     = "immediate"
	TaskSteerTimingBlocked       = "blocked"

	// 派发语义明确区分检查点继续与重规划新派发，不得将重派发当作恢复。
	TaskSteerDispatchContinueFromCheckpoint = "continue_from_checkpoint"
	TaskSteerDispatchSafePointHandoff       = "safe_point_handoff"
	TaskSteerDispatchReplanNewRun           = "replan_new_run"

	// 优先控制状态：先暂停/停止/对账优先；非空时拒绝新增或编辑调整。
	TaskSteerPriorityNone         = ""
	TaskSteerPriorityReconcile    = "reconcile"
	TaskSteerPriorityStopPending  = "stop_pending"
	TaskSteerPriorityPausePending = "pause_pending"

	// 补充要求对应的验收绑定状态。
	TaskSteerAcceptanceNotRequired         = "not_required"
	TaskSteerAcceptanceBound               = "bound"
	TaskSteerAcceptancePendingVerification = "pending_verification"
	TaskSteerAcceptanceHumanApproved       = "human_approved"
	TaskSteerAcceptanceHumanRejected       = "human_rejected"

	// 待人工复核阶段允许对同一冻结候选执行的正式复核动作。
	TaskSteerReviewActionReverify = "reverify"
	TaskSteerReviewActionApprove  = "approve"
	TaskSteerReviewActionReject   = "reject"

	// 复核记录生命周期状态。
	TaskSteerReviewStatusPending      = "pending"
	TaskSteerReviewStatusApproved     = "approved"
	TaskSteerReviewStatusRejected     = "rejected"
	TaskSteerReviewStatusReverified   = "reverified"
	TaskSteerReviewStatusReverifyFail = "reverify_failed"
	TaskSteerReviewStatusExpired      = "expired"
	TaskSteerReviewStatusSuperseded   = "superseded"

	// 验收结论来源：严格区分机器结果与人工复核。
	TaskVerificationSourceMachine           = "machine"
	TaskVerificationSourceMachineReverified = "machine_reverified"
	TaskVerificationSourceHumanApproved     = "human_approved"
	TaskVerificationSourceHumanRejected     = "human_rejected"
	TaskVerificationSourcePendingReview     = "pending_human_review"
)

// TaskSteerAssertion 是一条经用户确认的声明式补充验收断言（纯数据，不含脚本或命令）。
type TaskSteerAssertion struct {
	Kind     string          `json:"kind"`
	Name     string          `json:"name,omitempty"`
	Path     string          `json:"path"`
	Text     string          `json:"text,omitempty"`
	JSONPath []string        `json:"json_path,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
}

// TaskSteerUnverifiedItemOut 描述一条尚未绑定可机器核验断言的已生效补充要求明细。
type TaskSteerUnverifiedItemOut struct {
	SteerID         string `json:"steer_id"`
	Addition        string `json:"addition"`
	GoalRevision    string `json:"goal_revision,omitempty"`
	AppliedRun      string `json:"applied_run,omitempty"`
	AppliedRevision uint64 `json:"applied_revision,omitempty"`
	AppliedAt       string `json:"applied_at,omitempty"`
}

// TaskSteerAssertionCheckOut 描述单条声明式补充断言在冻结候选上的机器复验明细。
type TaskSteerAssertionCheckOut struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}

// TaskSteerReviewOut 描述绑定到同一冻结候选的待人工复核/补断言复验完整明细与可执行动作，不含宿主路径。
type TaskSteerReviewOut struct {
	Status          string                       `json:"status"`
	Source          string                       `json:"source,omitempty"`
	PermissionRef   string                       `json:"permission_ref"`
	ReviewDigest    string                       `json:"review_digest"`
	TaskID          string                       `json:"task_id"`
	WorkspaceRef    string                       `json:"workspace_ref,omitempty"`
	GoalID          string                       `json:"goal_id,omitempty"`
	GoalRevision    string                       `json:"goal_revision,omitempty"`
	Run             string                       `json:"run"`
	GrantEpoch      uint64                       `json:"grant_epoch"`
	CandidateID     string                       `json:"candidate_id"`
	BaselineDigest  string                       `json:"baseline_digest,omitempty"`
	TreeDigest      string                       `json:"tree_digest,omitempty"`
	PatchDigest     string                       `json:"patch_digest"`
	SnapshotDigest  string                       `json:"snapshot_digest,omitempty"`
	VerifierDigest  string                       `json:"verifier_digest,omitempty"`
	MachinePassed   bool                         `json:"machine_passed"`
	MachineVerdict  string                       `json:"machine_verdict,omitempty"`
	MachineSummary  string                       `json:"machine_summary,omitempty"`
	UnverifiedItems []TaskSteerUnverifiedItemOut `json:"unverified_items,omitempty"`
	Decision        string                       `json:"decision,omitempty"`
	Approver        string                       `json:"approver,omitempty"`
	Reason          string                       `json:"reason,omitempty"`
	CommandID       string                       `json:"command_id,omitempty"`
	AddedAssertions []TaskSteerAssertion         `json:"added_assertions,omitempty"`
	AssertionDigest string                       `json:"assertion_digest,omitempty"`
	AssertionChecks []TaskSteerAssertionCheckOut `json:"assertion_checks,omitempty"`
	CreatedAt       string                       `json:"created_at,omitempty"`
	ExpiresAt       string                       `json:"expires_at,omitempty"`
	DecidedAt       string                       `json:"decided_at,omitempty"`
	Expired         bool                         `json:"expired,omitempty"`
	CanReverify     bool                         `json:"can_reverify"`
	CanApprove      bool                         `json:"can_approve"`
	CanReject       bool                         `json:"can_reject"`
	BlockedReason   string                       `json:"blocked_reason,omitempty"`
	ExpiredReason   string                       `json:"expired_reason,omitempty"`
	ContinueActions []string                     `json:"continue_actions,omitempty"`
}

// TaskSteerAcceptanceOut 描述补充要求的可机器核验断言、待核验明细与冻结候选复核状态。
type TaskSteerAcceptanceOut struct {
	Status          string                       `json:"status"`
	AssertionCount  int                          `json:"assertion_count,omitempty"`
	AssertionDigest string                       `json:"assertion_digest,omitempty"`
	Assertions      []TaskSteerAssertion         `json:"assertions,omitempty"`
	PendingSteerIDs []string                     `json:"pending_steer_ids,omitempty"`
	UnverifiedItems []TaskSteerUnverifiedItemOut `json:"unverified_items,omitempty"`
	Review          *TaskSteerReviewOut          `json:"review,omitempty"`
	Summary         string                       `json:"summary,omitempty"`
}

// TaskSteerProfileSummary 描述一个后台已登记执行档位的脱敏摘要，不含镜像、argv、凭据或宿主路径。
type TaskSteerProfileSummary struct {
	ProfileRef        string `json:"profile_ref"`
	ProfileLabel      string `json:"profile_label,omitempty"`
	ProfileDigest     string `json:"profile_digest,omitempty"`
	Agent             string `json:"agent,omitempty"`
	Model             string `json:"model,omitempty"`
	ModelRef          string `json:"model_ref,omitempty"`
	Network           bool   `json:"network"`
	NetworkMode       string `json:"network_mode,omitempty"`
	Destination       string `json:"destination,omitempty"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// TaskSteerProfileOption 是可供当前任务切换的后台已登记档位选项及其兼容性判定。
type TaskSteerProfileOption struct {
	TaskSteerProfileSummary
	Current            bool   `json:"current,omitempty"`
	Compatible         bool   `json:"compatible"`
	IncompatibleReason string `json:"incompatible_reason,omitempty"`
}

// TaskSteerGoalDiffOut 描述补充要求前后的目标文本差异。
type TaskSteerGoalDiffOut struct {
	Changed      bool   `json:"changed"`
	BeforeGoal   string `json:"before_goal"`
	Addition     string `json:"addition,omitempty"`
	AfterGoal    string `json:"after_goal"`
	BeforeBytes  int    `json:"before_bytes"`
	AfterBytes   int    `json:"after_bytes"`
	MaxGoalBytes int    `json:"max_goal_bytes"`
}

// TaskSteerProfileDiffOut 描述允许模型/执行档位调整前后的差异。
type TaskSteerProfileDiffOut struct {
	Changed bool                    `json:"changed"`
	Before  TaskSteerProfileSummary `json:"before"`
	After   TaskSteerProfileSummary `json:"after"`
}

// TaskSteerDiffOut 聚合结构化差异与不变边界，明确声明未扩大工作范围、未变更验收器，并附带补充验收状态。
type TaskSteerDiffOut struct {
	Goal              TaskSteerGoalDiffOut    `json:"goal"`
	Profile           TaskSteerProfileDiffOut `json:"profile"`
	Acceptance        TaskSteerAcceptanceOut  `json:"acceptance"`
	ScopeUnchanged    bool                    `json:"scope_unchanged"`
	VerifierUnchanged bool                    `json:"verifier_unchanged"`
	WorkspaceRef      string                  `json:"workspace_ref,omitempty"`
	VerifierRef       string                  `json:"verifier_ref,omitempty"`
	VerifierDigest    string                  `json:"verifier_digest,omitempty"`
	AllowedPaths      []string                `json:"allowed_paths,omitempty"`
}

// TaskSteerTimingOut 描述调整的生效时机、安全点、重规划/重派发语义与旧状态失效影响。
type TaskSteerTimingOut struct {
	ApplyMode               string   `json:"apply_mode"`
	EffectiveApplyMode      string   `json:"effective_apply_mode,omitempty"`
	EffectiveTiming         string   `json:"effective_timing"`
	SafePoint               string   `json:"safe_point"`
	SafePointSummary        string   `json:"safe_point_summary"`
	DispatchKind            string   `json:"dispatch_kind"`
	TreatedAsResume         bool     `json:"treated_as_resume"`
	RequiresReplan          bool     `json:"requires_replan"`
	StagedForReplanDispatch bool     `json:"staged_for_replan_dispatch,omitempty"`
	RequiresReapproval      bool     `json:"requires_reapproval"`
	RequiresFinalVerify     bool     `json:"requires_final_verify"`
	InvalidatesOldPlan      bool     `json:"invalidates_old_plan"`
	InvalidatesOldApprovals bool     `json:"invalidates_old_approvals"`
	InvalidatesStaleContext bool     `json:"invalidates_stale_context"`
	PreservesCheckpoint     bool     `json:"preserves_checkpoint"`
	PreservesPriorEvidence  bool     `json:"preserves_prior_evidence"`
	PreservesSpentUsage     bool     `json:"preserves_spent_usage"`
	NextActions             []string `json:"next_actions,omitempty"`
	FollowUpSummary         string   `json:"follow_up_summary,omitempty"`
	ReplanNodes             []string `json:"replan_nodes,omitempty"`
}

// TaskSteerBudgetImpactOut 描述下一步执行对按目标累计预算与时间提醒的影响，以及独立的预算调整入口。
// 全部金额均为参考估算，不是账单；未知用量与跨币种不按零元处理。
type TaskSteerBudgetImpactOut struct {
	ReferenceOnly        bool                   `json:"reference_only"`
	PolicyEnabled        bool                   `json:"policy_enabled,omitempty"`
	Currency             string                 `json:"currency,omitempty"`
	CostLimitMicros      int64                  `json:"cost_limit_micros,omitempty"`
	MaxCumulativeMs      int64                  `json:"max_cumulative_ms,omitempty"`
	Deadline             string                 `json:"deadline,omitempty"`
	CumulativeWallMs     int64                  `json:"cumulative_wall_ms,omitempty"`
	SpentByCurrency      []TaskUsageCurrencyOut `json:"spent_by_currency,omitempty"`
	GoalUsage            *TaskGoalUsageOut      `json:"goal_usage,omitempty"`
	UnknownReasons       []string               `json:"unknown_reasons,omitempty"`
	PendingAlert         *TaskBudgetAlertOut    `json:"pending_alert,omitempty"`
	AllowedActions       []string               `json:"allowed_actions,omitempty"`
	RequiresUserDecision bool                   `json:"requires_user_decision,omitempty"`
	BudgetExceeded       bool                   `json:"budget_exceeded,omitempty"`
	BudgetUnknown        bool                   `json:"budget_unknown,omitempty"`
	RemainingMicros      *int64                 `json:"remaining_micros,omitempty"`
	RemainingTimeMs      *int64                 `json:"remaining_time_ms,omitempty"`
	NextStepPriceKnown   bool                   `json:"next_step_price_known"`
	AdjustEntry          []string               `json:"adjust_entry,omitempty"`
	Notes                []string               `json:"notes,omitempty"`
}

// TaskSteerCostImpactOut 描述调整对参考费用与预算的影响；仅作参考估算，不自动扣费。
type TaskSteerCostImpactOut struct {
	ReferenceOnly        bool                      `json:"reference_only"`
	AutoCharge           bool                      `json:"auto_charge"`
	CurrentModel         string                    `json:"current_model,omitempty"`
	TargetModel          string                    `json:"target_model,omitempty"`
	PricingModel         string                    `json:"pricing_model,omitempty"`
	Pricing              *TaskUsagePriceOut        `json:"pricing,omitempty"`
	PricingModelMismatch bool                      `json:"pricing_model_mismatch,omitempty"`
	SpentByCurrency      []TaskUsageCurrencyOut    `json:"spent_by_currency,omitempty"`
	UnknownReasons       []string                  `json:"unknown_reasons,omitempty"`
	BudgetPolicyEnabled  bool                      `json:"budget_policy_enabled,omitempty"`
	Budget               *TaskSteerBudgetImpactOut `json:"budget,omitempty"`
	Notes                []string                  `json:"notes,omitempty"`
}

// TaskSteerRecordOut 描述一条待生效（pending）或已生效/已取消/已中断的调整记录。
type TaskSteerRecordOut struct {
	SteerID                 string           `json:"steer_id"`
	Status                  string           `json:"status"`
	EditCount               int              `json:"edit_count,omitempty"`
	SourceRun               string           `json:"source_run,omitempty"`
	AppliedRun              string           `json:"applied_run,omitempty"`
	BaseRevision            uint64           `json:"base_revision"`
	AppliedRevision         uint64           `json:"applied_revision,omitempty"`
	BaseGrantEpoch          uint64           `json:"base_grant_epoch"`
	AppliedGrantEpoch       uint64           `json:"applied_grant_epoch,omitempty"`
	BaseGoalRevision        string           `json:"base_goal_revision,omitempty"`
	AppliedGoalRevision     string           `json:"applied_goal_revision,omitempty"`
	ApplyMode               string           `json:"apply_mode,omitempty"`
	EffectiveApplyMode      string           `json:"effective_apply_mode,omitempty"`
	EffectiveTiming         string           `json:"effective_timing,omitempty"`
	SafePoint               string           `json:"safe_point,omitempty"`
	DispatchKind            string           `json:"dispatch_kind,omitempty"`
	RequiresReplan          bool             `json:"requires_replan,omitempty"`
	StagedForReplanDispatch bool             `json:"staged_for_replan_dispatch,omitempty"`
	InvalidatedOldPlan      bool             `json:"invalidated_old_plan,omitempty"`
	InvalidatedOldApprovals bool             `json:"invalidated_old_approvals,omitempty"`
	PreservedCheckpointID   string           `json:"preserved_checkpoint_id,omitempty"`
	Diff                    TaskSteerDiffOut `json:"diff"`
	Reason                  string           `json:"reason,omitempty"`
	CreatedAt               string           `json:"created_at"`
	UpdatedAt               string           `json:"updated_at"`
	AppliedAt               string           `json:"applied_at,omitempty"`
	ClosedAt                string           `json:"closed_at,omitempty"`
}

// TaskSteerEvidenceOut 描述重规划或切换前保留的交付与验收证据摘要，不含宿主路径。
type TaskSteerEvidenceOut struct {
	DispatchStatus  string                  `json:"dispatch_status,omitempty"`
	RecoveryContext *TaskRecoveryContextOut `json:"recovery_context,omitempty"`
	Run             string                  `json:"run"`
	Attempt         int                     `json:"attempt"`
	GrantEpoch      uint64                  `json:"grant_epoch"`
	ProfileRef      string                  `json:"profile_ref,omitempty"`
	Model           string                  `json:"model,omitempty"`
	GoalRevision    string                  `json:"goal_revision,omitempty"`
	PlanDigest      string                  `json:"plan_digest,omitempty"`
	GrantID         string                  `json:"grant_id,omitempty"`
	CheckpointID    string                  `json:"checkpoint_id,omitempty"`
	CandidateRef    string                  `json:"candidate_ref,omitempty"`
	ReportRef       string                  `json:"report_ref,omitempty"`
	Verdict         string                  `json:"verdict,omitempty"`
	CodingSOPStatus string                  `json:"coding_sop_status,omitempty"`
	SnapshotDigest  string                  `json:"snapshot_digest,omitempty"`
	PatchDigest     string                  `json:"patch_digest,omitempty"`
	ChangedPaths    []string                `json:"changed_paths,omitempty"`
	ArchivedAt      string                  `json:"archived_at"`
	Reason          string                  `json:"reason,omitempty"`
}

// TaskSteerStateOut 嵌入在 TaskDetailOut.Steer 中，供客户端读取待生效与已生效差异、可用动作与保留证据。
type TaskSteerStateOut struct {
	PriorityAction   string                  `json:"priority_action,omitempty"`
	CanSteer         bool                    `json:"can_steer"`
	CanEdit          bool                    `json:"can_edit"`
	CanCancel        bool                    `json:"can_cancel"`
	CanDispatch      bool                    `json:"can_dispatch,omitempty"`
	BlockedReason    string                  `json:"blocked_reason,omitempty"`
	EffectiveProfile TaskSteerProfileSummary `json:"effective_profile"`
	Acceptance       *TaskSteerAcceptanceOut `json:"acceptance,omitempty"`
	Pending          *TaskSteerRecordOut     `json:"pending,omitempty"`
	LastApplied      *TaskSteerRecordOut     `json:"last_applied,omitempty"`
	History          []TaskSteerRecordOut    `json:"history,omitempty"`
	HistoryOmitted   int                     `json:"history_omitted,omitempty"`
	PriorEvidence    []TaskSteerEvidenceOut  `json:"prior_evidence,omitempty"`
}

// TasksSteerPreviewArgs 是 ui.tasks.steer.preview 的只读入参。
// SteerID 非空时预览编辑已有待生效调整的差异；为空时预览新建或直接重派发调整。
type TasksSteerPreviewArgs struct {
	baseArgs
	TaskID               string               `json:"task_id"`
	ExpectedWorkspaceID  string               `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef string               `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID       string               `json:"expected_goal_id,omitempty"`
	ExpectedRun          string               `json:"expected_run,omitempty"`
	ExpectedRevision     uint64               `json:"expected_revision,omitempty"`
	SteerID              string               `json:"steer_id,omitempty"`
	Addition             string               `json:"addition,omitempty"`
	Assertions           []TaskSteerAssertion `json:"assertions,omitempty"`
	ProfileRef           string               `json:"profile_ref,omitempty"`
	ApplyMode            string               `json:"apply_mode,omitempty"`
}

// TasksSteerPreviewOut 是 ui.tasks.steer.preview 的结构化只读输出。
type TasksSteerPreviewOut struct {
	Base
	TaskID                  string                   `json:"task_id"`
	Revision                uint64                   `json:"revision"`
	Stage                   string                   `json:"stage"`
	GrantEpoch              uint64                   `json:"grant_epoch"`
	ActiveRun               string                   `json:"active_run,omitempty"`
	LastRun                 string                   `json:"last_run,omitempty"`
	GoalID                  string                   `json:"goal_id,omitempty"`
	WorkspaceID             string                   `json:"workspace_id,omitempty"`
	WorkspaceRef            string                   `json:"workspace_ref,omitempty"`
	ConfigRevision          string                   `json:"config_revision,omitempty"`
	PreviewDigest           string                   `json:"preview_digest"`
	PriorityAction          string                   `json:"priority_action,omitempty"`
	CanApply                bool                     `json:"can_apply"`
	CanEdit                 bool                     `json:"can_edit"`
	CanCancel               bool                     `json:"can_cancel"`
	CanDispatchAfterConfirm bool                     `json:"can_dispatch_after_confirm,omitempty"`
	BlockedReason           string                   `json:"blocked_reason,omitempty"`
	NextActions             []string                 `json:"next_actions,omitempty"`
	FollowUpSummary         string                   `json:"follow_up_summary,omitempty"`
	Diff                    TaskSteerDiffOut         `json:"diff"`
	Timing                  TaskSteerTimingOut       `json:"timing"`
	CostImpact              TaskSteerCostImpactOut   `json:"cost_impact"`
	AvailableProfiles       []TaskSteerProfileOption `json:"available_profiles"`
	CurrentPending          *TaskSteerRecordOut      `json:"current_pending,omitempty"`
	LastApplied             *TaskSteerRecordOut      `json:"last_applied,omitempty"`
	Capabilities            TasksCapabilities        `json:"capabilities"`
}

// TasksSteerConfirmArgs 是 ui.tasks.steer.confirm 的幂等确认入参。
// 严格绑定 backend_instance_id、workspace/goal/run/revision、config_revision 与 preview_digest。
// 当任务处于 paused 且 apply_mode 为 replan_dispatch 时，可按 steer_id 直接派发待生效的重规划调整，
// 或一次性确认并派发为新运行（绝不当作恢复）。
type TasksSteerConfirmArgs struct {
	baseArgs
	CommandID                 string               `json:"command_id"`
	TaskID                    string               `json:"task_id"`
	ExpectedRevision          uint64               `json:"expected_revision"`
	ExpectedBackendInstanceID string               `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string               `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef      string               `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string               `json:"expected_goal_id,omitempty"`
	ExpectedRun               string               `json:"expected_run,omitempty"`
	ExpectedConfigRevision    string               `json:"expected_config_revision,omitempty"`
	PreviewDigest             string               `json:"preview_digest"`
	SteerID                   string               `json:"steer_id,omitempty"`
	Addition                  string               `json:"addition,omitempty"`
	Assertions                []TaskSteerAssertion `json:"assertions,omitempty"`
	ProfileRef                string               `json:"profile_ref,omitempty"`
	ApplyMode                 string               `json:"apply_mode,omitempty"`
}

// TasksSteerEditArgs 是 ui.tasks.steer.edit 的幂等编辑入参，只允许修改尚未生效（pending）的调整。
type TasksSteerEditArgs struct {
	baseArgs
	CommandID                 string               `json:"command_id"`
	TaskID                    string               `json:"task_id"`
	SteerID                   string               `json:"steer_id"`
	ExpectedRevision          uint64               `json:"expected_revision"`
	ExpectedBackendInstanceID string               `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string               `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef      string               `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string               `json:"expected_goal_id,omitempty"`
	ExpectedRun               string               `json:"expected_run,omitempty"`
	ExpectedConfigRevision    string               `json:"expected_config_revision,omitempty"`
	PreviewDigest             string               `json:"preview_digest"`
	Addition                  string               `json:"addition,omitempty"`
	Assertions                []TaskSteerAssertion `json:"assertions,omitempty"`
	ProfileRef                string               `json:"profile_ref,omitempty"`
	ApplyMode                 string               `json:"apply_mode,omitempty"`
}

// TasksSteerCancelArgs 是 ui.tasks.steer.cancel 的幂等取消入参，只允许取消尚未生效（pending）的调整。
type TasksSteerCancelArgs struct {
	baseArgs
	CommandID                 string `json:"command_id"`
	TaskID                    string `json:"task_id"`
	SteerID                   string `json:"steer_id"`
	ExpectedRevision          uint64 `json:"expected_revision"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef      string `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string `json:"expected_goal_id,omitempty"`
	ExpectedRun               string `json:"expected_run,omitempty"`
}

// TasksSteerReviewArgs 是 ui.tasks.steer.review 的幂等复核入参。
// 绑定本任务、后台实例、工作区、运行、授权代次、目标修订、冻结候选/补丁摘要与具体未核验补充要求（review_digest），
// 支持在同一冻结候选上补充声明式断言复验（reverify）或显式人工核准（approve）/驳回（reject），绝不重复运行 L2。
type TasksSteerReviewArgs struct {
	baseArgs
	CommandID                 string               `json:"command_id"`
	TaskID                    string               `json:"task_id"`
	Action                    string               `json:"action"`
	ExpectedRevision          uint64               `json:"expected_revision"`
	ExpectedBackendInstanceID string               `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string               `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef      string               `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string               `json:"expected_goal_id,omitempty"`
	ExpectedGoalRevision      string               `json:"expected_goal_revision,omitempty"`
	ExpectedRun               string               `json:"expected_run,omitempty"`
	ExpectedGrantEpoch        uint64               `json:"expected_grant_epoch,omitempty"`
	ExpectedPatchDigest       string               `json:"expected_patch_digest,omitempty"`
	ExpectedCandidateID       string               `json:"expected_candidate_id,omitempty"`
	ExpectedSteerIDs          []string             `json:"expected_steer_ids,omitempty"`
	PermissionRef             string               `json:"permission_ref"`
	ReviewDigest              string               `json:"review_digest"`
	Assertions                []TaskSteerAssertion `json:"assertions,omitempty"`
	Reason                    string               `json:"reason,omitempty"`
}
