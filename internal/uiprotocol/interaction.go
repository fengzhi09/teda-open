package uiprotocol

import (
	"slices"
	"time"
)

// 受控动作（BU/CU 与合成驱动）两端统一函数名。提案与审批严格拆分为不同函数。
const (
	FuncInteractionGet       = "ui.interaction.get"
	FuncInteractionGrant     = "ui.interaction.grant"
	FuncInteractionRevoke    = "ui.interaction.revoke"
	FuncInteractionPropose   = "ui.interaction.propose"
	FuncInteractionApprove   = "ui.interaction.approve"
	FuncInteractionReject    = "ui.interaction.reject"
	FuncInteractionStop      = "ui.interaction.stop"
	FuncInteractionReconcile = "ui.interaction.reconcile"
	FuncInteractionEvidence  = "ui.interaction.evidence"
)

// 受控动作协议共用的封闭枚举取值，供前端与客户端复用，不依赖业务包。
const (
	InteractionScopeObserve    = "observe"
	InteractionScopeScreenshot = "screenshot"
	InteractionScopeInteract   = "interact"

	InteractionActionRead       = "read"
	InteractionActionScreenshot = "screenshot"
	InteractionActionClick      = "click"
	InteractionActionInput      = "input"
	InteractionActionNavigate   = "navigate"
	InteractionActionVerify     = "verify"

	InteractionTargetSite   = "site"
	InteractionTargetWindow = "window"

	InteractionEvidenceEncodingUTF8   = "utf-8"
	InteractionEvidenceEncodingBase64 = "base64"
)

// InteractionFunctions 是全部受控动作统一入口函数。
var InteractionFunctions = []string{
	FuncInteractionGet,
	FuncInteractionGrant,
	FuncInteractionRevoke,
	FuncInteractionPropose,
	FuncInteractionApprove,
	FuncInteractionReject,
	FuncInteractionStop,
	FuncInteractionReconcile,
	FuncInteractionEvidence,
}

// IsInteractionFunction 报告函数名是否属于受控动作入口。
func IsInteractionFunction(name string) bool {
	return slices.Contains(InteractionFunctions, name)
}

// InteractionCommandMeta 是受控动作写命令共享的幂等键、实例绑定、工作区校验与目标归属字段。
type InteractionCommandMeta struct {
	CommandID                 string `json:"command_id"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id,omitempty"`
	GoalID                    string `json:"goal_id"`
}

// InteractionCaller 是脱敏后的调用方身份摘要。
type InteractionCaller struct {
	Role     string `json:"role"`
	Subject  string `json:"subject"`
	ClientID string `json:"client_id,omitempty"`
}

// InteractionDriverStatus 描述后台已登记驱动的版本、实例与启用状态。
type InteractionDriverStatus struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Version    string   `json:"version"`
	InstanceID string   `json:"instance_id"`
	Title      string   `json:"title,omitempty"`
	Summary    string   `json:"summary,omitempty"`
	Actions    []string `json:"actions"`
	Scopes     []string `json:"scopes"`
	Enabled    bool     `json:"enabled"`
	Available  bool     `json:"available"`
}

// InteractionCapabilities 说明受控动作宿主的真实可用能力与驱动清单，不含宿主路径。
type InteractionCapabilities struct {
	Available          bool                      `json:"available"`
	ExecutionAvailable bool                      `json:"execution_available"`
	DriverCount        int                       `json:"driver_count"`
	EnabledCount       int                       `json:"enabled_count"`
	Drivers            []InteractionDriverStatus `json:"drivers"`
	SupportedScopes    []string                  `json:"supported_scopes"`
	SupportedActions   []string                  `json:"supported_actions"`
	Reason             string                    `json:"reason,omitempty"`
}

// InteractionObservationRef 绑定动作提案或前后证据对应的只读观察修订。
type InteractionObservationRef struct {
	ObservationID string    `json:"observation_id,omitempty"`
	Revision      string    `json:"revision,omitempty"`
	Digest        string    `json:"digest,omitempty"`
	ObservedAt    time.Time `json:"observed_at,omitempty"`
}

// InteractionTargetRef 绑定站点或应用窗口的结构化目标引用。
type InteractionTargetRef struct {
	Kind           string                    `json:"kind"`
	ContextID      string                    `json:"context_id,omitempty"`
	SiteOrigin     string                    `json:"site_origin,omitempty"`
	URL            string                    `json:"url,omitempty"`
	AppID          string                    `json:"app_id,omitempty"`
	ProcessID      int                       `json:"process_id,omitempty"`
	WindowID       string                    `json:"window_id,omitempty"`
	WindowTitle    string                    `json:"window_title,omitempty"`
	ObservationRef InteractionObservationRef `json:"observation_ref,omitempty"`
}

// InteractionTargetScopeRule 定义单个站点或应用窗口的精确授权范围。
type InteractionTargetScopeRule struct {
	Kind              string `json:"kind"`
	SiteOrigin        string `json:"site_origin,omitempty"`
	PathPrefix        string `json:"path_prefix,omitempty"`
	AppID             string `json:"app_id,omitempty"`
	ProcessID         int    `json:"process_id,omitempty"`
	WindowID          string `json:"window_id,omitempty"`
	WindowTitlePrefix string `json:"window_title_prefix,omitempty"`
	// PracticeWindow 仅用于窗口授权规则：为 true 时标识该已绑定窗口已显式获准作为客服草稿练习窗口。
	PracticeWindow bool `json:"practice_window,omitempty"`
}

// InteractionControlRef 绑定定向控件身份。
type InteractionControlRef struct {
	ControlID string `json:"control_id,omitempty"`
	Role      string `json:"role,omitempty"`
	Locator   string `json:"locator,omitempty"`
	Label     string `json:"label,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

// InteractionRegion 表示目标内部相对坐标的局部区域。
type InteractionRegion struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// InteractionActionParams 是封闭结构的动作参数；对外提案回读中 Text 恒为空。
type InteractionActionParams struct {
	Text       string             `json:"text,omitempty"`
	Sensitive  bool               `json:"sensitive,omitempty"`
	ClearFirst bool               `json:"clear_first,omitempty"`
	URL        string             `json:"url,omitempty"`
	Attribute  string             `json:"attribute,omitempty"`
	Region     *InteractionRegion `json:"region,omitempty"`
	FullScreen bool               `json:"full_screen,omitempty"`
	MaxBytes   int                `json:"max_bytes,omitempty"`
	TimeoutMS  int                `json:"timeout_ms,omitempty"`
}

// InteractionOutcomeAssertion 描述结构化预期断言。
type InteractionOutcomeAssertion struct {
	ID            string `json:"id,omitempty"`
	Kind          string `json:"kind"`
	ControlID     string `json:"control_id,omitempty"`
	ExpectedValue string `json:"expected_value"`
}

// InteractionExpectedOutcome 绑定提案的预期结果与断言。
type InteractionExpectedOutcome struct {
	Summary    string                        `json:"summary"`
	Assertions []InteractionOutcomeAssertion `json:"assertions,omitempty"`
}

// InteractionAssertionResult 记录单个断言的脱敏核验结论。
type InteractionAssertionResult struct {
	ID          string    `json:"id,omitempty"`
	Kind        string    `json:"kind"`
	ControlID   string    `json:"control_id,omitempty"`
	Passed      bool      `json:"passed"`
	Summary     string    `json:"summary,omitempty"`
	ActualHash  string    `json:"actual_hash,omitempty"`
	EvaluatedAt time.Time `json:"evaluated_at"`
}

// InteractionImpactPreview 是冻结后供受信用户确认的影响预览。
type InteractionImpactPreview struct {
	Title            string `json:"title"`
	Summary          string `json:"summary"`
	TargetLabel      string `json:"target_label"`
	ControlLabel     string `json:"control_label,omitempty"`
	ActionSummary    string `json:"action_summary"`
	InputPreview     string `json:"input_preview,omitempty"`
	SideEffectLevel  string `json:"side_effect_level"`
	IrreversibleNote string `json:"irreversible_note"`
}

// InteractionGrant 描述单一目标下的独立作用域授权。
type InteractionGrant struct {
	GrantID        string                       `json:"grant_id"`
	GoalID         string                       `json:"goal_id"`
	GoalRevision   uint64                       `json:"goal_revision"`
	Subject        string                       `json:"subject"`
	DriverID       string                       `json:"driver_id"`
	DriverVersion  string                       `json:"driver_version,omitempty"`
	Scopes         []string                     `json:"scopes"`
	AllowedTargets []InteractionTargetScopeRule `json:"allowed_targets"`
	Status         string                       `json:"status"`
	GrantedBy      InteractionCaller            `json:"granted_by"`
	CreatedAt      time.Time                    `json:"created_at"`
	ExpiresAt      time.Time                    `json:"expires_at"`
	RevokedAt      *time.Time                   `json:"revoked_at,omitempty"`
	RevokedBy      *InteractionCaller           `json:"revoked_by,omitempty"`
	RevokedReason  string                       `json:"revoked_reason,omitempty"`
}

// InteractionProposal 是经宿主校验并冻结的单次动作提案（不含用户输入明文）。
type InteractionProposal struct {
	ProposalID         string                     `json:"proposal_id"`
	GoalID             string                     `json:"goal_id"`
	GoalRevision       uint64                     `json:"goal_revision"`
	Subject            string                     `json:"subject"`
	RunID              string                     `json:"run_id"`
	StepID             string                     `json:"step_id"`
	DriverID           string                     `json:"driver_id"`
	DriverVersion      string                     `json:"driver_version"`
	DriverInstanceID   string                     `json:"driver_instance_id"`
	Target             InteractionTargetRef       `json:"target"`
	Control            InteractionControlRef      `json:"control,omitempty"`
	Action             string                     `json:"action"`
	RequiredScope      string                     `json:"required_scope"`
	NormalizedParams   InteractionActionParams    `json:"normalized_params"`
	ParamsDigest       string                     `json:"params_digest"`
	ParamsSummary      string                     `json:"params_summary"`
	ImpactPreview      InteractionImpactPreview    `json:"impact_preview"`
	Expected           InteractionExpectedOutcome  `json:"expected"`
	Delivery           *InteractionDeliveryBinding `json:"delivery,omitempty"`
	PresentationDigest string                      `json:"presentation_digest"`
	Status             string                      `json:"status"`
	ProposedBy         InteractionCaller           `json:"proposed_by"`
	CreatedAt          time.Time                   `json:"created_at"`
	ExpiresAt          time.Time                   `json:"expires_at"`
	DecidedAt          *time.Time                  `json:"decided_at,omitempty"`
}

// InteractionApprovalReceipt 记录受信用户对提案的一次性批准或拒绝收据。
type InteractionApprovalReceipt struct {
	ApprovalID         string                      `json:"approval_id"`
	ProposalID         string                      `json:"proposal_id"`
	GoalID             string                      `json:"goal_id"`
	GoalRevision       uint64                      `json:"goal_revision"`
	Subject            string                      `json:"subject"`
	GrantID            string                      `json:"grant_id,omitempty"`
	Decision           string                      `json:"decision"`
	PresentationDigest string                      `json:"presentation_digest"`
	Delivery           *InteractionDeliveryBinding `json:"delivery,omitempty"`
	AllowedScope       string                      `json:"allowed_scope"`
	Reason             string            `json:"reason,omitempty"`
	DecidedBy          InteractionCaller `json:"decided_by"`
	DecidedAt          time.Time         `json:"decided_at"`
	ClaimID            string            `json:"claim_id,omitempty"`
	ClaimedAt          *time.Time        `json:"claimed_at,omitempty"`
}

// InteractionEvidenceRef 是私有证据的公开引用元数据，绝不含磁盘路径或截图字节。
type InteractionEvidenceRef struct {
	EvidenceID     string                    `json:"evidence_id"`
	GoalID         string                    `json:"goal_id"`
	ProposalID     string                    `json:"proposal_id,omitempty"`
	ReceiptID      string                    `json:"receipt_id,omitempty"`
	Kind           string                    `json:"kind"`
	MediaType      string                    `json:"media_type"`
	ByteSize       int64                     `json:"byte_size"`
	SHA256         string                    `json:"sha256"`
	Summary        string                    `json:"summary"`
	ObservationRef InteractionObservationRef `json:"observation_ref,omitempty"`
	CapturedAt     time.Time                 `json:"captured_at"`
}

// InteractionReconciliationRecord 记录中断、超时或重启后的一次只读核对结论。
type InteractionReconciliationRecord struct {
	ReconcileID      string                       `json:"reconcile_id"`
	ReceiptID        string                       `json:"receipt_id"`
	GoalID           string                       `json:"goal_id"`
	CheckedBy        InteractionCaller            `json:"checked_by"`
	CheckedAt        time.Time                    `json:"checked_at"`
	EffectStatus     string                       `json:"effect_status"`
	Summary          string                       `json:"summary"`
	Evidence         *InteractionEvidenceRef      `json:"evidence,omitempty"`
	Assertions       []InteractionAssertionResult `json:"assertions,omitempty"`
	RollbackPromised bool                         `json:"rollback_promised"`
}

// InteractionReceipt 是单次受控动作执行的脱敏回执，不含用户输入明文、凭据或本机路径。
type InteractionReceipt struct {
	ReceiptID            string                            `json:"receipt_id"`
	ProposalID           string                            `json:"proposal_id"`
	ApprovalID           string                            `json:"approval_id,omitempty"`
	ClaimID              string                            `json:"claim_id,omitempty"`
	DriverReceiptID      string                            `json:"driver_receipt_id,omitempty"`
	GoalID               string                            `json:"goal_id"`
	GoalRevision         uint64                            `json:"goal_revision"`
	Subject              string                            `json:"subject"`
	RunID                string                            `json:"run_id"`
	StepID               string                            `json:"step_id"`
	DriverID             string                            `json:"driver_id"`
	DriverVersion        string                            `json:"driver_version"`
	DriverInstanceID     string                            `json:"driver_instance_id"`
	Action               string                            `json:"action"`
	RequiredScope        string                            `json:"required_scope"`
	ParamsDigest         string                            `json:"params_digest"`
	ParamsSummary        string                            `json:"params_summary"`
	Delivery             *InteractionDeliveryBinding       `json:"delivery,omitempty"`
	Status               string                            `json:"status"`
	EffectStatus         string                            `json:"effect_status"`
	StopState            string                            `json:"stop_state"`
	StopReason           string                            `json:"stop_reason,omitempty"`
	NeedsReconcile       bool                              `json:"needs_reconcile"`
	RollbackPromised     bool                              `json:"rollback_promised"`
	Summary              string                            `json:"summary"`
	ErrorCode            string                            `json:"error_code,omitempty"`
	ErrorMessage         string                            `json:"error_message,omitempty"`
	BeforeEvidence       []InteractionEvidenceRef          `json:"before_evidence,omitempty"`
	AfterEvidence        []InteractionEvidenceRef          `json:"after_evidence,omitempty"`
	Assertions           []InteractionAssertionResult      `json:"assertions,omitempty"`
	Reconciliations      []InteractionReconciliationRecord `json:"reconciliations,omitempty"`
	ApprovalToDispatchMS int64                             `json:"approval_to_dispatch_ms"`
	DuplicateReceiptHits int                               `json:"duplicate_receipt_hits"`
	StartedAt            time.Time                         `json:"started_at"`
	FinishedAt           *time.Time                        `json:"finished_at,omitempty"`
}

// InteractionAuditEvent 是按目标隔离的脱敏审计事件。
type InteractionAuditEvent struct {
	EventID    string    `json:"event_id"`
	GoalID     string    `json:"goal_id"`
	ProposalID string    `json:"proposal_id,omitempty"`
	ReceiptID  string    `json:"receipt_id,omitempty"`
	GrantID    string    `json:"grant_id,omitempty"`
	Kind       string    `json:"kind"`
	ActorRole  string    `json:"actor_role"`
	ActorID    string    `json:"actor_id"`
	ClientID   string    `json:"client_id,omitempty"`
	Action     string    `json:"action,omitempty"`
	Status     string    `json:"status,omitempty"`
	Summary    string    `json:"summary"`
	CreatedAt  time.Time `json:"created_at"`
}

// InteractionStopResult 如实报告停止请求受理与已停止状态。
type InteractionStopResult struct {
	GoalID            string   `json:"goal_id"`
	ProposalID        string   `json:"proposal_id,omitempty"`
	StopState         string   `json:"stop_state"`
	CanceledProposals []string `json:"canceled_proposals,omitempty"`
	StoppedClaims     []string `json:"stopped_claims,omitempty"`
	PendingStopClaims []string `json:"pending_stop_claims,omitempty"`
	Reason            string   `json:"reason,omitempty"`
}

// --- 请求与响应 DTO ---

// InteractionGetArgs 是 ui.interaction.get 的入参。
// 省略 goal_id 时仅查询当前工作空间的动作能力与驱动状态；提供 goal_id 时同时返回目标许可、提案与回执。
type InteractionGetArgs struct {
	baseArgs
	ExpectedWorkspaceID          string   `json:"expected_workspace_id,omitempty"`
	GoalID                       string   `json:"goal_id,omitempty"`
	ExpectedGoalRevision         uint64   `json:"expected_goal_revision,omitempty"`
	ProposalID                   string   `json:"proposal_id,omitempty"`
	ReceiptID                    string   `json:"receipt_id,omitempty"`
	DeliveryID                   string   `json:"delivery_id,omitempty"`
	DeliveryVersion              int      `json:"delivery_version,omitempty"`
	IncludeDeliveryVerifications bool     `json:"include_delivery_verifications,omitempty"`
	ProposalStatuses             []string `json:"proposal_statuses,omitempty"`
	IncludeAudit                 bool     `json:"include_audit,omitempty"`
	Limit                        int      `json:"limit,omitempty"`
}

// InteractionGetOut 是 ui.interaction.get 的输出。
type InteractionGetOut struct {
	Base
	Workspace    *WorkspaceIdentityOut     `json:"workspace,omitempty"`
	Subject      string                    `json:"subject"`
	Capabilities InteractionCapabilities   `json:"capabilities"`
	GoalID       string                    `json:"goal_id,omitempty"`
	GoalRevision uint64                    `json:"goal_revision,omitempty"`
	GoalStatus   string                    `json:"goal_status,omitempty"`
	Drivers      []InteractionDriverStatus `json:"drivers"`
	// BoundTargets 返回当前后台实例中该目标已生效的受信原生窗口绑定引用（仅只读展示；撤权、过期、修订变更或重启后为空）。
	BoundTargets []InteractionTargetRef  `json:"bound_targets,omitempty"`
	Grants       []InteractionGrant      `json:"grants,omitempty"`
	Proposals    []InteractionProposal   `json:"proposals,omitempty"`
	Receipts     []InteractionReceipt    `json:"receipts,omitempty"`
	AuditEvents  []InteractionAuditEvent `json:"audit_events,omitempty"`
	// DeliveryVerifications 返回该目标各版本交付的独立外部验证视图（原交付态与外部验证态严格分离）。
	DeliveryVerifications []InteractionDeliveryVerification `json:"delivery_verifications,omitempty"`
}

// InteractionGrantArgs 是 ui.interaction.grant 的入参：为单一目标授予观察、截图或交互的具体范围。
type InteractionGrantArgs struct {
	baseArgs
	InteractionCommandMeta
	ExpectedGoalRevision uint64                            `json:"expected_goal_revision"`
	DriverID             string                            `json:"driver_id"`
	DriverVersion        string                            `json:"driver_version,omitempty"`
	Scopes               []string                          `json:"scopes"`
	AllowedTargets       []InteractionTargetScopeRule      `json:"allowed_targets"`
	TTLSeconds           int                               `json:"ttl_seconds"`
	DeliveryVerify       *InteractionDeliveryVerifyRequest `json:"delivery_verify,omitempty"`
}

// InteractionRevokeArgs 是 ui.interaction.revoke 的入参：撤销指定目标的授权并联动停止相关在途动作。
type InteractionRevokeArgs struct {
	baseArgs
	InteractionCommandMeta
	GrantID string `json:"grant_id"`
	Reason  string `json:"reason,omitempty"`
}

// InteractionGrantOut 是 ui.interaction.grant 与 ui.interaction.revoke 共享的输出。
type InteractionGrantOut struct {
	Base
	CommandID string           `json:"command_id"`
	Replayed  bool             `json:"replayed"`
	Grant     InteractionGrant `json:"grant"`
}

// InteractionProposeArgs 是 ui.interaction.propose 的入参：提出结构化动作提案，绝不直接执行。
type InteractionProposeArgs struct {
	baseArgs
	InteractionCommandMeta
	ExpectedGoalRevision uint64                     `json:"expected_goal_revision"`
	RunID                string                     `json:"run_id,omitempty"`
	StepID               string                     `json:"step_id,omitempty"`
	DriverID             string                     `json:"driver_id"`
	DriverVersion        string                     `json:"driver_version"`
	Target               InteractionTargetRef       `json:"target"`
	Control              InteractionControlRef      `json:"control,omitempty"`
	Action               string                     `json:"action"`
	Params               InteractionActionParams    `json:"params,omitempty"`
	Expected             InteractionExpectedOutcome `json:"expected"`
	TTLSeconds           int                        `json:"ttl_seconds,omitempty"`
	// ActionOffer 是可选的强类型对话动作提议绑定引用，由 ChatActionOffer.BuildInteractionProposeArgs 自动填入；
	// 提供时后台据此校验目标归属、参数一致性、提议修订与一次性消费语义；留空时保留正常手工提案路径。
	ActionOffer *ChatActionOfferRef `json:"action_offer,omitempty"`
	// DeliveryVerify 是显式的交付核验请求（coding_preview / presales_practice）；
	// 留空时允许无交付的独立 BU/CU；提供时由服务端从真实目标解析最新有效交付并冻结绑定，
	// 严禁前端伪造交付绑定或注入核验内容。
	DeliveryVerify *InteractionDeliveryVerifyRequest `json:"delivery_verify,omitempty"`
}

// InteractionProposeOut 是 ui.interaction.propose 的输出。
type InteractionProposeOut struct {
	Base
	CommandID string              `json:"command_id"`
	Replayed  bool                `json:"replayed"`
	Proposal  InteractionProposal `json:"proposal"`
}

// InteractionApproveArgs 是 ui.interaction.approve 的入参：受信用户按提案编号、展示摘要与目标修订批准单次提案。
type InteractionApproveArgs struct {
	baseArgs
	InteractionCommandMeta
	ProposalID           string `json:"proposal_id"`
	ExpectedGoalRevision uint64 `json:"expected_goal_revision"`
	PresentationDigest   string `json:"presentation_digest"`
	Reason               string `json:"reason,omitempty"`
}

// InteractionRejectArgs 是 ui.interaction.reject 的入参：受信用户拒绝提案，拒绝后另一端不可再批准。
type InteractionRejectArgs struct {
	baseArgs
	InteractionCommandMeta
	ProposalID string `json:"proposal_id"`
	Reason     string `json:"reason,omitempty"`
}

// InteractionDecisionOut 是 ui.interaction.approve 与 ui.interaction.reject 共享的输出。
type InteractionDecisionOut struct {
	Base
	CommandID  string                     `json:"command_id"`
	Replayed   bool                       `json:"replayed"`
	Approval   InteractionApprovalReceipt `json:"approval"`
	Dispatched bool                       `json:"dispatched,omitempty"`
}

// InteractionStopArgs 是 ui.interaction.stop 的入参：请求停止单一提案或整个目标下的受控动作。
type InteractionStopArgs struct {
	baseArgs
	InteractionCommandMeta
	ProposalID string `json:"proposal_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// InteractionStopOut 是 ui.interaction.stop 的输出。
type InteractionStopOut struct {
	Base
	CommandID string                `json:"command_id"`
	Replayed  bool                  `json:"replayed"`
	Stop      InteractionStopResult `json:"stop"`
}

// InteractionReconcileArgs 是 ui.interaction.reconcile 的入参：对未知或中断回执发起只读核对，绝不重放动作。
type InteractionReconcileArgs struct {
	baseArgs
	InteractionCommandMeta
	ReceiptID string `json:"receipt_id"`
}

// InteractionReconcileOut 是 ui.interaction.reconcile 的输出。
type InteractionReconcileOut struct {
	Base
	CommandID string             `json:"command_id"`
	Replayed  bool               `json:"replayed"`
	Receipt   InteractionReceipt `json:"receipt"`
}

// InteractionEvidenceArgs 是 ui.interaction.evidence 的入参：按目标与证据编号读取私有证据（不含路径）。
type InteractionEvidenceArgs struct {
	baseArgs
	ExpectedWorkspaceID string `json:"expected_workspace_id,omitempty"`
	GoalID              string `json:"goal_id"`
	EvidenceID          string `json:"evidence_id"`
}

// InteractionEvidenceOut 是 ui.interaction.evidence 的输出。
type InteractionEvidenceOut struct {
	Base
	Evidence      InteractionEvidenceRef `json:"evidence"`
	Encoding      string                 `json:"encoding"`
	Text          string                 `json:"text,omitempty"`
	ContentBase64 string                 `json:"content_base64,omitempty"`
	// SafeControls 为已获授权的只读观察证据中解析出的当前安全控件引用（绝不含密码框、终端或敏感控件）。
	SafeControls []InteractionControlRef `json:"safe_controls,omitempty"`
}
