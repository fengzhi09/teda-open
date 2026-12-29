// Package interactionmcp 提供面向模型与 MCP 工具调用方的受控动作发现、
// 结构化提案（确认前预览）与脱敏回执查询适配器。
//
// 本包复用 resourceapi.NewSuiteToolHook 与现有 MCP 注册通道（stdio 与 Streamable HTTP），
// 仅暴露三个只读/提案工具，绝不暴露授权、批准、执行、停止、核对或私有证据正文读取能力。
package interactionmcp

import (
	"context"
	"time"

	"teda/internal/interaction"
	"teda/internal/resourceapi"
)

// 协议版本与对外暴露的三个受控动作 MCP 工具名常量。
const (
	ProtocolVersion = "1"

	// ToolDiscover 用于发现受控动作说明、可用驱动与安装/权限缺口（只读）。
	ToolDiscover = "teda_interaction_discover"
	// ToolPropose 用于提交结构化动作提案并获取确认前预览（确认前绝不调用驱动）。
	ToolPropose = "teda_interaction_propose"
	// ToolReceipt 用于按回执编号查询当前绑定目标的脱敏执行回执（只读）。
	ToolReceipt = "teda_interaction_receipt"

	defaultClientID       = "teda-mcp"
	defaultMaxProposalTTL = 30 * time.Minute
)

// Backend 定义模型侧 MCP 通道对接统一受控动作后台的最小接口。
// 接口刻意不包含 Grant、Revoke、Approve、Reject、Execute、Stop、Reconcile 与 ReadEvidence，
// 从类型边界杜绝工具调用方触及授权、执行或私有证据正文。
type Backend interface {
	ListDrivers() []interaction.DriverStatus
	Propose(ctx context.Context, req interaction.ProposeRequest) (interaction.Proposal, error)
	GetModelReceipt(ctx context.Context, caller interaction.Caller, goalID, receiptID string) (interaction.ModelReceipt, error)
}

// TrustedContext 是由受信调用方/宿主在每次工具调用瞬间实时解析出的可信上下文。
// 所有目标、修订、工程、主体、run、step 与提案资格必须来自受信解析器，绝不信任 MCP 请求入参。
type TrustedContext struct {
	GoalID         string
	GoalRevision   string
	ProjectID      string
	Subject        string
	RunID          string
	StepID         string
	ClientID       string
	AllowPropose   bool      // 提案资格；默认 false，普通 resourceapi.Binding 读资源不授予动作提案。
	AllowReceipt   bool      // 可选：仅允许查回执而不可提案时可显式置 true；AllowPropose 为 true 时自动包含查回执资格。
	AllowedDrivers []string  // 可选：限定当前目标允许使用的驱动 ID 白名单；空切片表示不额外收窄。
	Revoked        bool      // 若为 true，当前受控动作上下文已撤销，必须拒绝。
	ExpiresAt      time.Time // 可选有效期；到达或超过时必须拒绝。
}

// ContextResolver 在每次受控动作工具调用时，根据经 resourceapi 认证的 Binding，
// 从受信来源实时解析当前调用的 TrustedContext。
type ContextResolver interface {
	Resolve(ctx context.Context, binding resourceapi.Binding) (TrustedContext, error)
}

// ContextResolverFunc 允许直接用函数实现 ContextResolver。
type ContextResolverFunc func(ctx context.Context, binding resourceapi.Binding) (TrustedContext, error)

// Resolve 实现 ContextResolver。
func (f ContextResolverFunc) Resolve(ctx context.Context, binding resourceapi.Binding) (TrustedContext, error) {
	return f(ctx, binding)
}

// Config 控制受控动作 MCP 适配器的最小后台与受信上下文装配。
type Config struct {
	// Backend 是对接统一动作引擎的最小后台接口（必填）。
	Backend Backend
	// Resolver 在每次工具调用时解析受信目标、修订、工程、主体、run、step 与提案资格（必填）。
	Resolver ContextResolver
	// GoalContexts 可选：接入宿主实时目标上下文（如 internal/goalbook），
	// 在解析 TrustedContext 后再次核验目标修订、归属与活跃状态，拒绝越界与陈旧上下文。
	GoalContexts interaction.GoalContextProvider
	// DefaultClientID 当 Resolver 未提供 ClientID 时填入 Caller.ClientID，默认 "teda-mcp"。
	DefaultClientID string
	// MaxProposalTTL 限制单次提案有效期上限，默认 30 分钟。
	MaxProposalTTL time.Duration
	// Source 与 PackageID 可选：透传给 resourceapi.NewSuiteToolHook 控制可见范围；
	// 留空时对所有已通过 resourceapi 鉴权的调用方可见，由本包按调用时受信上下文严控资格。
	Source    string
	PackageID string
	// AndroidDevices 可选：受信宿主提供的只读 Android 绑定查询器，仅在显式 driver_kind=android 发现时使用。
	// 生产装配保持 nil；nil 时 Android 筛选一律返回无匹配，且不返回设备视图。
	AndroidDevices AndroidDeviceProvider
	// Now 可选时钟注入，默认使用 time.Now。
	Now func() time.Time
}

// --- 工具 1：发现说明、可用性与缺口 ---

// DiscoverInput 是 teda_interaction_discover 的严格入参。
// 拒绝身份、工程、目标、修订、权限、脚本或任意未定义字段。
type DiscoverInput struct {
	DriverKind string `json:"driver_kind,omitempty" jsonschema:"可选，按驱动类别筛选：browser、desktop、synthetic，或 android（仅返回宿主核对的只读 Android 绑定）"`
	DriverID   string `json:"driver_id,omitempty" jsonschema:"可选，按指定驱动标识筛选"`
}

// ActionSpec 描述封闭动作集合中单个受控动作的能力说明与所需权限作用域。
type ActionSpec struct {
	Action          interaction.ActionKind      `json:"action"`
	RequiredScope   interaction.Scope           `json:"required_scope"`
	SideEffectLevel interaction.SideEffectLevel `json:"side_effect_level"`
	Description     string                      `json:"description"`
}

// DriverView 是面向工具调用方的脱敏驱动状态与可用性视图。
type DriverView struct {
	ID         string                   `json:"id"`
	Kind       interaction.DriverKind   `json:"kind"`
	Version    string                   `json:"version"`
	InstanceID string                   `json:"instance_id,omitempty"`
	Title      string                   `json:"title,omitempty"`
	Summary    string                   `json:"summary,omitempty"`
	Actions    []interaction.ActionKind `json:"actions"`
	Scopes     []interaction.Scope      `json:"scopes"`
	Enabled    bool                     `json:"enabled"`
	Available  bool                     `json:"available"`
	Ready      bool                     `json:"ready"`
	Gap        string                   `json:"gap,omitempty"`
}

// DiscoveryGap 描述阻碍或限制受控动作提案的明确缺口（如未装驱动、驱动停用、缺少提案资格）。
type DiscoveryGap struct {
	Code    string `json:"code"`
	Summary string `json:"summary"`
}

// AndroidBindingStatus 是 Android 只读发现视图允许的固定状态；它只表示宿主已核对绑定，不表示驱动就绪。
type AndroidBindingStatus string

// AndroidBindingStatusVerified 是当前唯一受支持的 Android 绑定显示状态。
const AndroidBindingStatusVerified AndroidBindingStatus = "verified_binding"

// AndroidBindingScope 是 Android 绑定核对与宿主只读查询共用的类型化范围。
// 必填身份字段来自已认证 Binding 与实时解析上下文。TaskID、TaskLinkGoalRevision 与
// GoalSpecRevision 在调用方查询约束中仅来自已认证调用方现有任务约束，可为空；
// 在宿主登记记录与当前证据中则是必需且独立取得的宿主任务证据（TaskID 须为
// validateID 认可的规范原始拼写，两个修订号均不得为零），且登记范围与当前证据范围必须一致。
type AndroidBindingScope struct {
	WorkspaceID          string `json:"workspace_id"`
	AuthSubjectID        string `json:"auth_subject_id"`
	Subject              string `json:"subject"`
	ProjectID            string `json:"project_id"`
	GoalID               string `json:"goal_id"`
	GoalRevision         string `json:"goal_revision"`
	RunID                string `json:"run_id"`
	StepID               string `json:"step_id"`
	TaskID               string `json:"task_id,omitempty"`
	TaskLinkGoalRevision uint64 `json:"task_link_goal_revision,omitempty"`
	GoalSpecRevision     uint64 `json:"goal_spec_revision,omitempty"`
}

// AndroidBindingRegistration 是宿主登记的 Android 绑定记录。
type AndroidBindingRegistration struct {
	Alias             string              `json:"alias"`
	Scope             AndroidBindingScope `json:"scope"`
	StartupGeneration string              `json:"startup_generation"`
	ExpiresAt         time.Time           `json:"expires_at"`
	Revoked           bool                `json:"revoked,omitempty"`
}

// AndroidBindingEvidence 是宿主在同一一致读取中独立取得的当前权威证据。
type AndroidBindingEvidence struct {
	Scope             AndroidBindingScope `json:"scope"`
	StartupGeneration string              `json:"startup_generation"`
	CheckedAt         time.Time           `json:"checked_at"`
	ValidUntil        time.Time           `json:"valid_until"`
	Revoked           bool                `json:"revoked,omitempty"`
}

// AndroidBindingRecord 配对一条已登记记录与其独立取得的当前证据。
type AndroidBindingRecord struct {
	Registration AndroidBindingRegistration `json:"registration"`
	Current      AndroidBindingEvidence     `json:"current"`
}

// AndroidBindingSnapshot 必须是宿主只读查询返回的一致快照：包含所有与查询范围匹配的
// 已登记记录及每条记录的当前证据；不采用首个或最新记录，匹配不唯一即视为无匹配。
type AndroidBindingSnapshot struct {
	Records []AndroidBindingRecord `json:"records"`
}

// AndroidDeviceProvider 是仅由受信宿主装配的可选只读 Android 绑定查询接口。
// 实现必须按查询范围返回一致快照，不得执行设备探测、启动、路由或任何写操作。
type AndroidDeviceProvider interface {
	LookupAndroidBindings(ctx context.Context, scope AndroidBindingScope) (AndroidBindingSnapshot, error)
}

// AndroidDeviceView 是 Android 绑定核对通过后的最小只读投影，仅含宿主生成的显示别名、
// 固定已核对状态与上次可信核对时间。
type AndroidDeviceView struct {
	Alias     string               `json:"alias"`
	Status    AndroidBindingStatus `json:"status"`
	CheckedAt time.Time            `json:"checked_at"`
}

// DiscoverOutput 是 teda_interaction_discover 的结构化输出，不含凭据、用户私密内容或私有证据。
type DiscoverOutput struct {
	ProtocolVersion       string                 `json:"protocol_version"`
	CallerRole            interaction.CallerRole `json:"caller_role"`
	GoalID                string                 `json:"goal_id,omitempty"`
	GoalRevision          string                 `json:"goal_revision,omitempty"`
	RunID                 string                 `json:"run_id,omitempty"`
	StepID                string                 `json:"step_id,omitempty"`
	ProposalEligible      bool                   `json:"proposal_eligible"`
	ReceiptEligible       bool                   `json:"receipt_eligible"`
	RequiresUserConfirm   bool                   `json:"requires_user_confirm"`
	Instructions          string                 `json:"instructions"`
	AllowedActions        []ActionSpec           `json:"allowed_actions"`
	Scopes                []interaction.Scope    `json:"scopes"`
	ForbiddenCapabilities []string               `json:"forbidden_capabilities"`
	TotalDrivers          int                    `json:"total_drivers"`
	ReadyDrivers          int                    `json:"ready_drivers"`
	Drivers               []DriverView           `json:"drivers"`
	Gaps                  []DiscoveryGap         `json:"gaps,omitempty"`
	AndroidDevice         *AndroidDeviceView     `json:"android_device,omitempty"`
}

// --- 工具 2：受控动作提案与确认前预览 ---

// ObservationRefInput 描述可选的前置只读观察修订引用。
type ObservationRefInput struct {
	ObservationID string `json:"observation_id,omitempty" jsonschema:"可选，前置只读观察标识"`
	Revision      string `json:"revision,omitempty" jsonschema:"可选，前置观察修订号"`
	Digest        string `json:"digest,omitempty" jsonschema:"可选，前置观察内容摘要"`
}

// TargetInput 指定受控操作的对象边界（站点或应用窗口），拒绝通配符与任意脚本。
type TargetInput struct {
	Kind           interaction.TargetKind `json:"kind" jsonschema:"必填，目标对象类型：site 或 window"`
	ContextID      string                 `json:"context_id,omitempty" jsonschema:"可选，目标隔离上下文标识"`
	SiteOrigin     string                 `json:"site_origin,omitempty" jsonschema:"站点目标来源，例如 https://example.com"`
	URL            string                 `json:"url,omitempty" jsonschema:"站点目标完整 http/https 地址（禁止凭据与敏感查询参数）"`
	AppID          string                 `json:"app_id,omitempty" jsonschema:"窗口目标的明确应用标识，禁止通配符"`
	ProcessID      int                    `json:"process_id,omitempty" jsonschema:"可选，窗口目标的进程号"`
	WindowID       string                 `json:"window_id,omitempty" jsonschema:"窗口目标的明确窗口标识，禁止通配符"`
	WindowTitle    string                 `json:"window_title,omitempty" jsonschema:"可选，窗口标题摘要"`
	ObservationRef *ObservationRefInput   `json:"observation_ref,omitempty" jsonschema:"可选，前置只读观察引用"`
}

// ControlInput 指定受控操作的定向控件身份（不接受敏感开关，密码或敏感控件一律拒绝）。
type ControlInput struct {
	ControlID string `json:"control_id,omitempty" jsonschema:"定向控件唯一标识（click 与 input 必填，禁止全局盲打）"`
	Role      string `json:"role,omitempty" jsonschema:"可选，控件语义角色（禁止 password/secret/otp/pin 等敏感控件）"`
	Locator   string `json:"locator,omitempty" jsonschema:"可选，结构化定位说明（禁止任意脚本）"`
	Label     string `json:"label,omitempty" jsonschema:"可选，控件可见标签（禁止密码/密钥等敏感标签）"`
}

// RegionInput 指定目标内部相对坐标的局部区域（不支持全屏）。
type RegionInput struct {
	X      int `json:"x" jsonschema:"局部区域左上角 X 坐标（非负整数）"`
	Y      int `json:"y" jsonschema:"局部区域左上角 Y 坐标（非负整数）"`
	Width  int `json:"width" jsonschema:"局部区域宽度（正整数）"`
	Height int `json:"height" jsonschema:"局部区域高度（正整数）"`
}

// ParamsInput 是封闭结构的受控动作参数，拒绝任意脚本、全屏截图与敏感明文。
type ParamsInput struct {
	Text       string       `json:"text,omitempty" jsonschema:"仅用于 input 动作的非敏感输入文本（严禁凭据、密码或密钥）"`
	ClearFirst bool         `json:"clear_first,omitempty" jsonschema:"仅用于 input 动作，输入前是否清空原内容"`
	URL        string       `json:"url,omitempty" jsonschema:"仅用于 navigate 动作的目标 http/https 地址"`
	Attribute  string       `json:"attribute,omitempty" jsonschema:"仅用于 read/verify 动作的控件属性名"`
	Region     *RegionInput `json:"region,omitempty" jsonschema:"可选，仅用于 screenshot/read 动作的局部区域"`
	MaxBytes   int          `json:"max_bytes,omitempty" jsonschema:"可选，读取返回字节上限"`
	TimeoutMS  int          `json:"timeout_ms,omitempty" jsonschema:"可选，单次动作超时毫秒数"`
}

// AssertionInput 描述执行后或核对时检验的单个结构化预期断言。
type AssertionInput struct {
	ID            string `json:"id,omitempty" jsonschema:"可选，断言标识"`
	Kind          string `json:"kind" jsonschema:"必填，结构化断言类型，如 url_prefix、control_text_equals、control_text_contains 或 control_state"`
	ControlID     string `json:"control_id,omitempty" jsonschema:"可选，断言对应的控件标识"`
	ExpectedValue string `json:"expected_value" jsonschema:"必填，预期值（禁止携带凭据或敏感明文）"`
}

// ExpectedInput 绑定提案的预期结果摘要与结构化断言。
type ExpectedInput struct {
	Summary    string           `json:"summary" jsonschema:"必填，动作预期结果摘要（禁止包含凭据或敏感内容）"`
	Assertions []AssertionInput `json:"assertions,omitempty" jsonschema:"可选，结构化结果核验断言"`
}

// ProposeInput 是 teda_interaction_propose 的严格入参。
// 严格禁止传入 caller、role、subject、project_id、goal_id、goal_revision、run_id、step_id、
// grant_id、scopes、approved、script、sensitive、full_screen 或其他未定义字段。
type ProposeInput struct {
	DriverID      string                 `json:"driver_id" jsonschema:"必填，通过发现工具确认就绪的驱动标识"`
	DriverVersion string                 `json:"driver_version" jsonschema:"必填，与发现结果一致的驱动版本号"`
	Action        interaction.ActionKind `json:"action" jsonschema:"必填，封闭动作类型：read、screenshot、click、input、navigate 或 verify"`
	Target        TargetInput            `json:"target" jsonschema:"必填，结构化站点或窗口目标对象"`
	Control       *ControlInput          `json:"control,omitempty" jsonschema:"定向控件引用（click 与 input 必填 control_id）"`
	Params        *ParamsInput           `json:"params,omitempty" jsonschema:"封闭结构化动作参数"`
	Expected      ExpectedInput          `json:"expected" jsonschema:"必填，动作预期结果与结构化断言"`
	TTLSeconds    int                    `json:"ttl_seconds,omitempty" jsonschema:"可选，提案有效期秒数（正整数，不超过上限，默认由后台决定）"`
}

// ProposeOutput 返回冻结后的受控动作确认前预览，不含用户输入明文，且在确认前绝不触发驱动调用。
type ProposeOutput struct {
	ProposalID          string                      `json:"proposal_id"`
	GoalID              string                      `json:"goal_id"`
	GoalRevision        string                      `json:"goal_revision"`
	RunID               string                      `json:"run_id"`
	StepID              string                      `json:"step_id"`
	DriverID            string                      `json:"driver_id"`
	DriverVersion       string                      `json:"driver_version"`
	DriverInstanceID    string                      `json:"driver_instance_id,omitempty"`
	Target              interaction.TargetRef       `json:"target"`
	Control             interaction.ControlRef      `json:"control,omitempty"`
	Action              interaction.ActionKind      `json:"action"`
	RequiredScope       interaction.Scope           `json:"required_scope"`
	NormalizedParams    interaction.ActionParams    `json:"normalized_params"`
	ParamsDigest        string                      `json:"params_digest"`
	ParamsSummary       string                      `json:"params_summary"`
	ImpactPreview       interaction.ImpactPreview   `json:"impact_preview"`
	Expected            interaction.ExpectedOutcome `json:"expected"`
	PresentationDigest  string                      `json:"presentation_digest"`
	Status              interaction.ProposalStatus  `json:"status"`
	RequiresUserConfirm bool                        `json:"requires_user_confirm"`
	DriverInvoked       bool                        `json:"driver_invoked"`
	Notice              string                      `json:"notice"`
	CreatedAt           time.Time                   `json:"created_at"`
	ExpiresAt           time.Time                   `json:"expires_at"`
}

// --- 工具 3：脱敏执行回执查询 ---

// ReceiptInput 是 teda_interaction_receipt 的严格入参。
// 仅接受回执编号，目标与主体完全由受信上下文解析并锁定，禁止跨目标或未定义字段。
type ReceiptInput struct {
	ReceiptID string `json:"receipt_id" jsonschema:"必填，待查询的受控动作执行回执编号"`
}

// ReceiptOutput 是供工具与模型调用方读取的脱敏执行回执，不含截图正文、私有路径或用户私密内容。
type ReceiptOutput struct {
	ReceiptID        string                        `json:"receipt_id"`
	ProposalID       string                        `json:"proposal_id"`
	GoalID           string                        `json:"goal_id"`
	GoalRevision     string                        `json:"goal_revision"`
	RunID            string                        `json:"run_id"`
	StepID           string                        `json:"step_id"`
	DriverID         string                        `json:"driver_id"`
	DriverVersion    string                        `json:"driver_version"`
	Action           interaction.ActionKind        `json:"action"`
	ParamsDigest     string                        `json:"params_digest"`
	ParamsSummary    string                        `json:"params_summary"`
	Status           interaction.ReceiptStatus     `json:"status"`
	EffectStatus     interaction.EffectStatus      `json:"effect_status"`
	StopState        interaction.StopState         `json:"stop_state"`
	StopReason       string                        `json:"stop_reason,omitempty"`
	NeedsReconcile   bool                          `json:"needs_reconcile"`
	RollbackPromised bool                          `json:"rollback_promised"`
	Summary          string                        `json:"summary"`
	ErrorCode        string                        `json:"error_code,omitempty"`
	Assertions       []interaction.AssertionResult `json:"assertions,omitempty"`
	EvidenceIDs      []string                      `json:"evidence_ids,omitempty"`
	StartedAt        time.Time                     `json:"started_at"`
	FinishedAt       *time.Time                    `json:"finished_at,omitempty"`
	Redacted         bool                          `json:"redacted"`
	Notice           string                        `json:"notice"`
}
