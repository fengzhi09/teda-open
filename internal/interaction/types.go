package interaction

import "time"

// SchemaVersion 是本地 SQLite 存储结构版本。
const SchemaVersion = 1

// Scope 表示三个互相独立的受控能力作用域：读取/观察、截图与交互。
type Scope string

const (
	ScopeObserve    Scope = "observe"
	ScopeScreenshot Scope = "screenshot"
	ScopeInteract   Scope = "interact"
)

// Known 报告作用域是否属于封闭集合。
func (s Scope) Known() bool {
	return s == ScopeObserve || s == ScopeScreenshot || s == ScopeInteract
}

// ActionKind 表示受控动作引擎允许的封闭动作集合，不开放任意脚本或全局透传。
type ActionKind string

const (
	ActionRead       ActionKind = "read"
	ActionScreenshot ActionKind = "screenshot"
	ActionClick      ActionKind = "click"
	ActionInput      ActionKind = "input"
	ActionNavigate   ActionKind = "navigate"
	ActionVerify     ActionKind = "verify"
)

// Known 报告动作类型是否属于封闭集合。
func (a ActionKind) Known() bool {
	switch a {
	case ActionRead, ActionScreenshot, ActionClick, ActionInput, ActionNavigate, ActionVerify:
		return true
	default:
		return false
	}
}

// RequiredScope 返回执行该动作所需的独立权限作用域。
func (a ActionKind) RequiredScope() (Scope, bool) {
	switch a {
	case ActionRead, ActionVerify:
		return ScopeObserve, true
	case ActionScreenshot:
		return ScopeScreenshot, true
	case ActionClick, ActionInput, ActionNavigate:
		return ScopeInteract, true
	default:
		return "", false
	}
}

// SideEffectLevel 表示动作对外部目标的预期副作用级别。
type SideEffectLevel string

const (
	SideEffectReadOnly    SideEffectLevel = "read_only"
	SideEffectStateChange SideEffectLevel = "state_change"
)

// DefaultSideEffectLevel 返回动作类型的默认副作用级别。
func (a ActionKind) DefaultSideEffectLevel() SideEffectLevel {
	switch a {
	case ActionRead, ActionScreenshot, ActionVerify:
		return SideEffectReadOnly
	default:
		return SideEffectStateChange
	}
}

// DriverKind 表示驱动类别。
type DriverKind string

const (
	DriverBrowser   DriverKind = "browser"
	DriverDesktop   DriverKind = "desktop"
	DriverSynthetic DriverKind = "synthetic"
)

// Known 报告驱动类别是否有效。
func (k DriverKind) Known() bool {
	return k == DriverBrowser || k == DriverDesktop || k == DriverSynthetic
}

// TargetKind 表示操作对象所属宿主边界：站点或应用窗口。
type TargetKind string

const (
	TargetSite   TargetKind = "site"
	TargetWindow TargetKind = "window"
)

// Known 报告目标对象类型是否有效。
func (k TargetKind) Known() bool {
	return k == TargetSite || k == TargetWindow
}

// DeliveryMode 表示受控动作与套件交付的显式核验关联模式。
type DeliveryMode string

const (
	// DeliveryModeCodingPreview 表示编程交付独立副本中商品卡预览与冻结补丁的只读核验。
	DeliveryModeCodingPreview DeliveryMode = "coding_preview"
	// DeliveryModePresalesPractice 表示获准单店有效客服草稿定向填入指定已绑定练习窗口（仅填充、不发送、证据不记正文）。
	DeliveryModePresalesPractice DeliveryMode = "presales_practice"
)

// Known 报告交付核验模式是否属于封闭集合。
func (m DeliveryMode) Known() bool {
	return m == DeliveryModeCodingPreview || m == DeliveryModePresalesPractice
}

// DeliveryBinding 是服务端从真实目标解析并持久冻结的交付关联信息。
// 绝不包含客服对客草稿正文、内部依据、宿主文件路径或任何凭据。
type DeliveryBinding struct {
	Mode            DeliveryMode `json:"mode"`
	DeliveryID      string       `json:"delivery_id"`
	DeliveryVersion int          `json:"delivery_version"`
	DeliveryKind    string       `json:"delivery_kind"`
	SuiteID         string       `json:"suite_id,omitempty"`
	SuiteRevision   string       `json:"suite_revision,omitempty"`
	GoalID          string       `json:"goal_id"`
	WorkspaceID     string       `json:"workspace_id"`
	TaskID          string       `json:"task_id,omitempty"`
	SourceRunID     string       `json:"source_run_id,omitempty"`
	CandidateID     string       `json:"candidate_id,omitempty"`
	ApplyID         string       `json:"apply_id,omitempty"`
	ContentDigest   string       `json:"content_digest"`
	PatchDigest     string       `json:"patch_digest,omitempty"`
	VerifierDigest  string       `json:"verifier_digest,omitempty"`
	PreviewDigest   string       `json:"preview_digest,omitempty"`
	PreviewPath     string       `json:"preview_path,omitempty"`
	PreviewURL      string       `json:"preview_url,omitempty"`
	SourceRevision  string       `json:"source_revision,omitempty"`
	Store           string       `json:"store,omitempty"`
	PracticeWindow  bool         `json:"practice_window,omitempty"`
	Summary         string       `json:"summary,omitempty"`
}

// CallerRole 表示请求调用方信任边界。
type CallerRole string

const (
	// CallerTool 表示 MCP 工具调用方、套件或模型，仅能提案与查询结果，严禁代批或授权。
	CallerTool CallerRole = "tool"
	// CallerUser 表示经受信 UI（如 TUI 或 Web）认证的用户操作。
	CallerUser CallerRole = "user"
	// CallerHost 表示受信任的后台宿主协调器，可领取已批准动作并执行，不可代批。
	CallerHost CallerRole = "host"
)

// Known 报告调用方角色是否属于封闭集合。
func (r CallerRole) Known() bool {
	return r == CallerTool || r == CallerUser || r == CallerHost
}

// Caller 标识调用方身份、信任角色与客户端来源（如 tui、web、mcp-stdio、mcp-http）。
type Caller struct {
	Role     CallerRole `json:"role"`
	Subject  string     `json:"subject"`
	ClientID string     `json:"client_id,omitempty"`
}

// GrantStatus 表示目标权限授权状态。
type GrantStatus string

const (
	GrantActive  GrantStatus = "active"
	GrantRevoked GrantStatus = "revoked"
	GrantExpired GrantStatus = "expired"
)

// ProposalStatus 表示单次动作提案的生命周期状态。
type ProposalStatus string

const (
	ProposalPending  ProposalStatus = "pending"
	ProposalApproved ProposalStatus = "approved"
	ProposalRejected ProposalStatus = "rejected"
	ProposalExpired  ProposalStatus = "expired"
	ProposalCanceled ProposalStatus = "canceled"
	ProposalClaimed  ProposalStatus = "claimed"
	ProposalExecuted ProposalStatus = "executed"
)

// DecisionKind 表示用户对提案的明确决定。
type DecisionKind string

const (
	DecisionApproved DecisionKind = "approved"
	DecisionRejected DecisionKind = "rejected"
)

// ReceiptStatus 表示单次执行回执的运行生命周期状态。
type ReceiptStatus string

const (
	ReceiptRunning      ReceiptStatus = "running"
	ReceiptSucceeded    ReceiptStatus = "succeeded"
	ReceiptFailed       ReceiptStatus = "failed"
	ReceiptCanceled     ReceiptStatus = "canceled"
	ReceiptTimedOut     ReceiptStatus = "timed_out"
	ReceiptDisconnected ReceiptStatus = "disconnected"
	ReceiptRevoked      ReceiptStatus = "revoked"
	ReceiptInterrupted  ReceiptStatus = "interrupted"
	ReceiptUnknown      ReceiptStatus = "unknown"
)

// EffectStatus 表示外部对象受影响的核验状态。
type EffectStatus string

const (
	EffectNotApplied           EffectStatus = "not_applied"
	EffectConfirmed            EffectStatus = "confirmed"
	EffectUnknown              EffectStatus = "unknown"
	EffectReconciledApplied    EffectStatus = "reconciled_applied"
	EffectReconciledNotApplied EffectStatus = "reconciled_not_applied"
	EffectVerificationMismatch EffectStatus = "verification_mismatch"
)

// StopState 严格区分未停止、仅请求停止与已确认停止。
type StopState string

const (
	StopNone      StopState = "none"
	StopRequested StopState = "stop_requested"
	StopStopped   StopState = "stopped"
)

// EvidenceKind 表示私有证据类别。
type EvidenceKind string

const (
	EvidenceObservation EvidenceKind = "observation"
	EvidenceScreenshot  EvidenceKind = "screenshot"
)

// Known 报告证据类别是否有效。
func (k EvidenceKind) Known() bool {
	return k == EvidenceObservation || k == EvidenceScreenshot
}

// ObservationRef 绑定动作提案或前后证据对应的观察修订。
type ObservationRef struct {
	ObservationID string    `json:"observation_id,omitempty"`
	Revision      string    `json:"revision,omitempty"`
	Digest        string    `json:"digest,omitempty"`
	ObservedAt    time.Time `json:"observed_at,omitempty"`
}

// TargetRef 绑定具体站点或应用窗口身份、隔离上下文及前置观察引用。
type TargetRef struct {
	Kind           TargetKind     `json:"kind"`
	ContextID      string         `json:"context_id,omitempty"`
	SiteOrigin     string         `json:"site_origin,omitempty"`
	URL            string         `json:"url,omitempty"`
	AppID          string         `json:"app_id,omitempty"`
	ProcessID      int            `json:"process_id,omitempty"`
	WindowID       string         `json:"window_id,omitempty"`
	WindowTitle    string         `json:"window_title,omitempty"`
	ObservationRef ObservationRef `json:"observation_ref,omitempty"`
}

// TargetScopeRule 定义授权允许访问的精确站点或应用窗口范围，拒绝空通配符。
type TargetScopeRule struct {
	Kind              TargetKind `json:"kind"`
	SiteOrigin        string     `json:"site_origin,omitempty"`
	PathPrefix        string     `json:"path_prefix,omitempty"`
	AppID             string     `json:"app_id,omitempty"`
	ProcessID         int        `json:"process_id,omitempty"`
	WindowID          string     `json:"window_id,omitempty"`
	WindowTitlePrefix string     `json:"window_title_prefix,omitempty"`
	// PracticeWindow 仅用于 TargetWindow：为 true 时标识该已绑定窗口已显式获准作为客服草稿练习窗口。
	PracticeWindow bool `json:"practice_window,omitempty"`
}

// ControlRef 绑定受控操作的定向控件身份。
type ControlRef struct {
	ControlID string `json:"control_id,omitempty"`
	Role      string `json:"role,omitempty"`
	Locator   string `json:"locator,omitempty"`
	Label     string `json:"label,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

// Region 表示局部读取或局部截图区域，坐标均为目标内部相对坐标。
type Region struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// ActionParams 是封闭结构的受控动作参数，拒绝任意脚本与任意命令。
type ActionParams struct {
	// Text 仅用于 ActionInput；提案持久化时明文与公开 DTO/审计隔离，执行终结后清理。
	Text string `json:"text,omitempty"`
	// Sensitive 若为 true，表示参数包含敏感信息，引擎直接拒绝走通用明文交互通道。
	Sensitive bool `json:"sensitive,omitempty"`
	// ClearFirst 仅用于 ActionInput，表示输入前是否先清空控件原内容。
	ClearFirst bool `json:"clear_first,omitempty"`
	// URL 仅用于 ActionNavigate，必须为合法 http/https 且落入获准站点范围。
	URL string `json:"url,omitempty"`
	// Attribute 仅用于 ActionRead/ActionVerify，限定读取控件的特定属性名。
	Attribute string `json:"attribute,omitempty"`
	// Region 可选，用于 ActionScreenshot/ActionRead 指定局部区域。
	Region *Region `json:"region,omitempty"`
	// FullScreen 若为 true，引擎一律拒绝（禁止全屏截图）。
	FullScreen bool `json:"full_screen,omitempty"`
	// MaxBytes 限定读取返回字节上限。
	MaxBytes int `json:"max_bytes,omitempty"`
	// TimeoutMS 限定单次动作执行超时毫秒数（受引擎上限约束）。
	TimeoutMS int `json:"timeout_ms,omitempty"`
}

// OutcomeAssertion 描述执行后或事后只读核对时验证的单个结构化预期断言。
type OutcomeAssertion struct {
	ID            string `json:"id,omitempty"`
	Kind          string `json:"kind"` // 如 "url_prefix" | "control_text_equals" | "control_text_contains" | "control_state"
	ControlID     string `json:"control_id,omitempty"`
	ExpectedValue string `json:"expected_value"`
}

// ExpectedOutcome 绑定提案的预期结果与结构化断言。
type ExpectedOutcome struct {
	Summary    string             `json:"summary"`
	Assertions []OutcomeAssertion `json:"assertions,omitempty"`
}

// AssertionResult 记录单个预期断言的实际核验结论，不含敏感原文。
type AssertionResult struct {
	ID          string    `json:"id,omitempty"`
	Kind        string    `json:"kind"`
	ControlID   string    `json:"control_id,omitempty"`
	Passed      bool      `json:"passed"`
	Summary     string    `json:"summary,omitempty"`
	ActualHash  string    `json:"actual_hash,omitempty"`
	EvaluatedAt time.Time `json:"evaluated_at"`
}

// ImpactPreview 是冻结后展示给受信用户确认的影响预览，批准必须绑定其摘要。
type ImpactPreview struct {
	Title            string          `json:"title"`
	Summary          string          `json:"summary"`
	TargetLabel      string          `json:"target_label"`
	ControlLabel     string          `json:"control_label,omitempty"`
	ActionSummary    string          `json:"action_summary"`
	InputPreview     string          `json:"input_preview,omitempty"`
	SideEffectLevel  SideEffectLevel `json:"side_effect_level"`
	IrreversibleNote string          `json:"irreversible_note"`
}

// Grant 表示绑定到单一目标的细粒度能力授权，默认不可跨目标继承。
type Grant struct {
	GrantID        string            `json:"grant_id"`
	GoalID         string            `json:"goal_id"`
	GoalRevision   string            `json:"goal_revision"`
	ProjectID      string            `json:"project_id"`
	Subject        string            `json:"subject"`
	DriverID       string            `json:"driver_id"`
	DriverVersion  string            `json:"driver_version,omitempty"`
	Scopes         []Scope           `json:"scopes"`
	AllowedTargets []TargetScopeRule `json:"allowed_targets"`
	Status         GrantStatus       `json:"status"`
	GrantedBy      Caller            `json:"granted_by"`
	CreatedAt      time.Time         `json:"created_at"`
	ExpiresAt      time.Time         `json:"expires_at"`
	RevokedAt      *time.Time        `json:"revoked_at,omitempty"`
	RevokedBy      *Caller           `json:"revoked_by,omitempty"`
	RevokedReason  string            `json:"revoked_reason,omitempty"`
}

// Proposal 是经宿主校验并冻结的单次动作提案；任何参数变化都必须生成新提案。
// 对外 DTO 不含用户输入原始明文。
type Proposal struct {
	ProposalID         string          `json:"proposal_id"`
	GoalID             string          `json:"goal_id"`
	GoalRevision       string          `json:"goal_revision"`
	Subject            string          `json:"subject"`
	ProjectID          string          `json:"project_id"`
	RunID              string          `json:"run_id"`
	StepID             string          `json:"step_id"`
	DriverID           string          `json:"driver_id"`
	DriverVersion      string          `json:"driver_version"`
	DriverInstanceID   string          `json:"driver_instance_id"`
	Target             TargetRef       `json:"target"`
	Control            ControlRef      `json:"control,omitempty"`
	Action             ActionKind      `json:"action"`
	RequiredScope      Scope           `json:"required_scope"`
	NormalizedParams   ActionParams    `json:"normalized_params"`
	ParamsDigest       string          `json:"params_digest"`
	ParamsSummary      string          `json:"params_summary"`
	ImpactPreview      ImpactPreview    `json:"impact_preview"`
	Expected           ExpectedOutcome  `json:"expected"`
	Delivery           *DeliveryBinding `json:"delivery,omitempty"`
	PresentationDigest string           `json:"presentation_digest"`
	Status             ProposalStatus   `json:"status"`
	ProposedBy         Caller           `json:"proposed_by"`
	CreatedAt          time.Time        `json:"created_at"`
	ExpiresAt          time.Time        `json:"expires_at"`
	DecidedAt          *time.Time       `json:"decided_at,omitempty"`
}

// ApprovalReceipt 记录用户对提案的一次性批准或拒绝收据。
type ApprovalReceipt struct {
	ApprovalID         string           `json:"approval_id"`
	ProposalID         string           `json:"proposal_id"`
	GoalID             string           `json:"goal_id"`
	GoalRevision       string           `json:"goal_revision"`
	Subject            string           `json:"subject"`
	GrantID            string           `json:"grant_id,omitempty"`
	Decision           DecisionKind     `json:"decision"`
	PresentationDigest string           `json:"presentation_digest"`
	Delivery           *DeliveryBinding `json:"delivery,omitempty"`
	AllowedScope       Scope            `json:"allowed_scope"`
	Reason             string       `json:"reason,omitempty"`
	DecidedBy          Caller       `json:"decided_by"`
	DecidedAt          time.Time    `json:"decided_at"`
	ClaimID            string       `json:"claim_id,omitempty"`
	ClaimedAt          *time.Time   `json:"claimed_at,omitempty"`
}

// Claim 表示持久化后的一次性动作领取记录。
type Claim struct {
	ClaimID       string    `json:"claim_id"`
	ProposalID    string    `json:"proposal_id"`
	ApprovalID    string    `json:"approval_id"`
	GrantID       string    `json:"grant_id"`
	GoalID        string    `json:"goal_id"`
	GoalRevision  string    `json:"goal_revision"`
	DriverID      string    `json:"driver_id"`
	DriverVersion string    `json:"driver_version"`
	ClaimedBy     Caller    `json:"claimed_by"`
	ClaimedAt     time.Time `json:"claimed_at"`
}

// EvidenceRef 是私有证据的公开引用元数据，绝不含凭据、私钥、截图原始字节或本机文件路径。
type EvidenceRef struct {
	EvidenceID     string         `json:"evidence_id"`
	GoalID         string         `json:"goal_id"`
	ProposalID     string         `json:"proposal_id,omitempty"`
	ReceiptID      string         `json:"receipt_id,omitempty"`
	Kind           EvidenceKind   `json:"kind"`
	MediaType      string         `json:"media_type"`
	ByteSize       int64          `json:"byte_size"`
	SHA256         string         `json:"sha256"`
	Summary        string         `json:"summary"`
	ObservationRef ObservationRef `json:"observation_ref,omitempty"`
	CapturedAt     time.Time      `json:"captured_at"`
}

// ReconciliationRecord 记录中断、断线、超时或重启后执行的一次只读核对。
type ReconciliationRecord struct {
	ReconcileID      string            `json:"reconcile_id"`
	ReceiptID        string            `json:"receipt_id"`
	GoalID           string            `json:"goal_id"`
	CheckedBy        Caller            `json:"checked_by"`
	CheckedAt        time.Time         `json:"checked_at"`
	EffectStatus     EffectStatus      `json:"effect_status"`
	Summary          string            `json:"summary"`
	Evidence         *EvidenceRef      `json:"evidence,omitempty"`
	Assertions       []AssertionResult `json:"assertions,omitempty"`
	RollbackPromised bool              `json:"rollback_promised"`
}

// Receipt 是受控动作执行的完整脱敏回执，不含用户输入明文、凭据或截图字节。
type Receipt struct {
	ReceiptID            string                 `json:"receipt_id"`
	ProposalID           string                 `json:"proposal_id"`
	ApprovalID           string                 `json:"approval_id,omitempty"`
	ClaimID              string                 `json:"claim_id,omitempty"`
	GrantID              string                 `json:"grant_id,omitempty"`
	DriverReceiptID      string                 `json:"driver_receipt_id,omitempty"`
	GoalID               string                 `json:"goal_id"`
	GoalRevision         string                 `json:"goal_revision"`
	Subject              string                 `json:"subject"`
	ProjectID            string                 `json:"project_id"`
	RunID                string                 `json:"run_id"`
	StepID               string                 `json:"step_id"`
	DriverID             string                 `json:"driver_id"`
	DriverVersion        string                 `json:"driver_version"`
	DriverInstanceID     string                 `json:"driver_instance_id"`
	Action               ActionKind             `json:"action"`
	RequiredScope        Scope                  `json:"required_scope"`
	ParamsDigest         string                 `json:"params_digest"`
	ParamsSummary        string                 `json:"params_summary"`
	Delivery             *DeliveryBinding       `json:"delivery,omitempty"`
	Status               ReceiptStatus          `json:"status"`
	EffectStatus         EffectStatus           `json:"effect_status"`
	StopState            StopState              `json:"stop_state"`
	StopReason           string                 `json:"stop_reason,omitempty"`
	NeedsReconcile       bool                   `json:"needs_reconcile"`
	RollbackPromised     bool                   `json:"rollback_promised"`
	Summary              string                 `json:"summary"`
	ErrorCode            string                 `json:"error_code,omitempty"`
	ErrorMessage         string                 `json:"error_message,omitempty"`
	BeforeEvidence       []EvidenceRef          `json:"before_evidence,omitempty"`
	AfterEvidence        []EvidenceRef          `json:"after_evidence,omitempty"`
	Assertions           []AssertionResult      `json:"assertions,omitempty"`
	Reconciliations      []ReconciliationRecord `json:"reconciliations,omitempty"`
	ApprovalToDispatchMS int64                  `json:"approval_to_dispatch_ms"`
	DuplicateReceiptHits int                    `json:"duplicate_receipt_hits"`
	StartedAt            time.Time              `json:"started_at"`
	FinishedAt           *time.Time             `json:"finished_at,omitempty"`
}

// ModelReceipt 是专供模型或 MCP 工具调用方读取的最小安全回执视图：
// 绝不包含截图二进制、私有路径、用户敏感明文或凭据。
type ModelReceipt struct {
	ReceiptID        string            `json:"receipt_id"`
	ProposalID       string            `json:"proposal_id"`
	GoalID           string            `json:"goal_id"`
	GoalRevision     string            `json:"goal_revision"`
	RunID            string            `json:"run_id"`
	StepID           string            `json:"step_id"`
	DriverID         string            `json:"driver_id"`
	DriverVersion    string            `json:"driver_version"`
	Action           ActionKind        `json:"action"`
	ParamsDigest     string            `json:"params_digest"`
	ParamsSummary    string            `json:"params_summary"`
	Delivery         *DeliveryBinding  `json:"delivery,omitempty"`
	Status           ReceiptStatus     `json:"status"`
	EffectStatus     EffectStatus      `json:"effect_status"`
	StopState        StopState         `json:"stop_state"`
	StopReason       string            `json:"stop_reason,omitempty"`
	NeedsReconcile   bool              `json:"needs_reconcile"`
	RollbackPromised bool              `json:"rollback_promised"`
	Summary          string            `json:"summary"`
	ErrorCode        string            `json:"error_code,omitempty"`
	Assertions       []AssertionResult `json:"assertions,omitempty"`
	EvidenceIDs      []string          `json:"evidence_ids,omitempty"`
	StartedAt        time.Time         `json:"started_at"`
	FinishedAt       *time.Time        `json:"finished_at,omitempty"`
}

// AuditEvent 记录按目标隔离的脱敏审计轨迹，绝不保存截图正文、凭据或用户输入明文。
type AuditEvent struct {
	EventID    string     `json:"event_id"`
	GoalID     string     `json:"goal_id"`
	ProposalID string     `json:"proposal_id,omitempty"`
	ReceiptID  string     `json:"receipt_id,omitempty"`
	GrantID    string     `json:"grant_id,omitempty"`
	Kind       string     `json:"kind"`
	ActorRole  CallerRole `json:"actor_role"`
	ActorID    string     `json:"actor_id"`
	ClientID   string     `json:"client_id,omitempty"`
	Action     ActionKind `json:"action,omitempty"`
	Status     string     `json:"status,omitempty"`
	Summary    string     `json:"summary"`
	CreatedAt  time.Time  `json:"created_at"`
}

// EngineMetrics 汇总动作引擎关键安全与性能观测指标。
type EngineMetrics struct {
	TotalProposals           int64 `json:"total_proposals"`
	TotalApproved            int64 `json:"total_approved"`
	TotalRejected            int64 `json:"total_rejected"`
	TotalDispatched          int64 `json:"total_dispatched"`
	LastApprovalToDispatchMS int64 `json:"last_approval_to_dispatch_ms"`
	MaxApprovalToDispatchMS  int64 `json:"max_approval_to_dispatch_ms"`
	DispatchesAfterStop      int64 `json:"dispatches_after_stop"`
	BlockedAfterStop         int64 `json:"blocked_after_stop"`
	DuplicateExecutions      int64 `json:"duplicate_executions"`
	DuplicateClaimsBlocked   int64 `json:"duplicate_claims_blocked"`
	DuplicateReceiptsIgnored int64 `json:"duplicate_receipts_ignored"`
}

// --- 服务请求与响应 DTO ---

// GrantRequest 申请为单一目标授予独立能力作用域，仅 CallerUser 可调用。
type GrantRequest struct {
	Caller         Caller            `json:"caller"`
	GoalID         string            `json:"goal_id"`
	GoalRevision   string            `json:"goal_revision"`
	ProjectID      string            `json:"project_id"`
	Subject        string            `json:"subject"`
	DriverID       string            `json:"driver_id"`
	DriverVersion  string            `json:"driver_version,omitempty"`
	Scopes         []Scope           `json:"scopes"`
	AllowedTargets []TargetScopeRule `json:"allowed_targets"`
	TTL            time.Duration     `json:"ttl"`
}

// RevokeGrantRequest 撤销目标授权，仅 CallerUser 可调用；撤销时会联动请求停止受该授权约束的在途动作。
type RevokeGrantRequest struct {
	Caller  Caller `json:"caller"`
	GoalID  string `json:"goal_id"`
	GrantID string `json:"grant_id"`
	Reason  string `json:"reason,omitempty"`
}

// ProposeRequest 提交一次受控动作提案，工具调用方、套件、模型或用户均可提交，但绝不直接执行。
type ProposeRequest struct {
	Caller        Caller          `json:"caller"`
	GoalID        string          `json:"goal_id"`
	GoalRevision  string          `json:"goal_revision"`
	Subject       string          `json:"subject"`
	ProjectID     string          `json:"project_id"`
	RunID         string          `json:"run_id"`
	StepID        string          `json:"step_id"`
	DriverID      string          `json:"driver_id"`
	DriverVersion string          `json:"driver_version"`
	Target        TargetRef       `json:"target"`
	Control       ControlRef      `json:"control,omitempty"`
	Action        ActionKind       `json:"action"`
	Params        ActionParams     `json:"params"`
	Expected      ExpectedOutcome  `json:"expected"`
	Delivery      *DeliveryBinding `json:"delivery,omitempty"`
	TTL           time.Duration    `json:"ttl"`
}

// ApproveRequest 由受信用户确认已冻结的动作提案，必须精确绑定展示摘要与目标修订。
type ApproveRequest struct {
	Caller             Caller `json:"caller"`
	GoalID             string `json:"goal_id"`
	ProposalID         string `json:"proposal_id"`
	GoalRevision       string `json:"goal_revision"`
	PresentationDigest string `json:"presentation_digest"`
	Reason             string `json:"reason,omitempty"`
}

// RejectRequest 由受信用户拒绝提案，拒绝后绝不调用驱动且另一端不可再批准。
type RejectRequest struct {
	Caller     Caller `json:"caller"`
	GoalID     string `json:"goal_id"`
	ProposalID string `json:"proposal_id"`
	Reason     string `json:"reason,omitempty"`
}

// ExecuteApprovedRequest 触发宿主对已批准提案的复核、单次持久化领取与驱动执行。
type ExecuteApprovedRequest struct {
	Caller     Caller `json:"caller"`
	GoalID     string `json:"goal_id"`
	ProposalID string `json:"proposal_id"`
}

// StopRequest 请求停止单一提案/领取，或停止整个目标下的所有未执行与在途受控动作。
type StopRequest struct {
	Caller     Caller `json:"caller"`
	GoalID     string `json:"goal_id"`
	ProposalID string `json:"proposal_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// StopResult 如实回报停止请求与实际停止状态，不伪造未确认的已停止状态。
type StopResult struct {
	GoalID            string    `json:"goal_id"`
	ProposalID        string    `json:"proposal_id,omitempty"`
	StopState         StopState `json:"stop_state"`
	CanceledProposals []string  `json:"canceled_proposals,omitempty"`
	StoppedClaims     []string  `json:"stopped_claims,omitempty"`
	PendingStopClaims []string  `json:"pending_stop_claims,omitempty"`
	Reason            string    `json:"reason,omitempty"`
}

// ReconcileRequest 对处于未知或中断状态的回执发起只读核对，绝不重放动作。
type ReconcileRequest struct {
	Caller    Caller `json:"caller"`
	GoalID    string `json:"goal_id"`
	ReceiptID string `json:"receipt_id"`
}

// ReadEvidenceRequest 按目标隔离读取私有证据正文；截图需实时校验有效截图权限。
type ReadEvidenceRequest struct {
	Caller     Caller `json:"caller"`
	GoalID     string `json:"goal_id"`
	EvidenceID string `json:"evidence_id"`
}

// ReadEvidenceResult 返回经鉴权通过的私有证据引用与正文。
type ReadEvidenceResult struct {
	Ref     EvidenceRef `json:"ref"`
	Payload []byte      `json:"payload"`
}

// ListReceiptsFilter 按目标查询回执列表的筛选条件。
type ListReceiptsFilter struct {
	GoalID          string `json:"goal_id"`
	ProposalID      string `json:"proposal_id,omitempty"`
	RunID           string `json:"run_id,omitempty"`
	DeliveryID      string `json:"delivery_id,omitempty"`
	DeliveryVersion int    `json:"delivery_version,omitempty"`
	Limit           int    `json:"limit,omitempty"`
}

// ListAuditFilter 按目标查询脱敏审计事件的筛选条件。
type ListAuditFilter struct {
	GoalID     string `json:"goal_id"`
	ProposalID string `json:"proposal_id,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}
