package interaction

import (
	"context"
	"time"
)

// DriverDescriptor 描述已登记驱动的静态版本、运行实例与支持能力。
// 版本或实例变化会导致绑定旧版本/旧实例的未领取提案在复核时失效。
type DriverDescriptor struct {
	ID         string       `json:"id"`
	Kind       DriverKind   `json:"kind"`
	Version    string       `json:"version"`
	InstanceID string       `json:"instance_id"`
	Title      string       `json:"title,omitempty"`
	Summary    string       `json:"summary,omitempty"`
	Actions    []ActionKind `json:"actions"`
	Scopes     []Scope      `json:"scopes"`
}

// DriverStatus 面向前端、MCP 工具发现与运维的驱动状态视图。
type DriverStatus struct {
	Descriptor DriverDescriptor `json:"descriptor"`
	Enabled    bool             `json:"enabled"`
	Available  bool             `json:"available"`
}

// EvidencePayload 是驱动采集并返回给引擎私有落盘的原始证据载荷。
// 引擎保存后会将其转化为不含字节与凭据的 EvidenceRef。
type EvidencePayload struct {
	Kind           EvidenceKind   `json:"kind"`
	MediaType      string         `json:"media_type"`
	Data           []byte         `json:"data"`
	Summary        string         `json:"summary"`
	ObservationRef ObservationRef `json:"observation_ref,omitempty"`
	CapturedAt     time.Time      `json:"captured_at,omitempty"`
}

// ObserveRequest 请求驱动对目标对象执行无副作用的只读观察与身份定位。
type ObserveRequest struct {
	GoalID       string     `json:"goal_id"`
	GoalRevision string     `json:"goal_revision"`
	ProjectID    string     `json:"project_id"`
	Target       TargetRef  `json:"target"`
	Control      ControlRef `json:"control,omitempty"`
}

// ObserveResult 返回驱动对目标对象的实时定位与只读观察结果。
type ObserveResult struct {
	// TargetMatched 为 false 表示目标站点、窗口或隔离上下文不匹配或已重建。
	TargetMatched bool `json:"target_matched"`
	// ControlMatched 为 false 表示需要操作的定向控件缺失、失配或不可定位。
	ControlMatched bool `json:"control_matched"`
	// Focused 为 false 表示目标窗口当前失焦（桌面窗口交互前必须核实）。
	Focused bool `json:"focused"`
	// Obscured 为 true 表示目标窗口或控件被遮挡。
	Obscured bool `json:"obscured"`
	// ControlSensitive 为 true 表示实时识别到目标控件为密码框或敏感输入框。
	ControlSensitive bool `json:"control_sensitive"`
	// DriftReason 描述任何失配、重建、遮挡或漂移原因。
	DriftReason string `json:"drift_reason,omitempty"`
	// CurrentTarget 是驱动实际观察到的最新目标身份（含站点/窗口/观察修订）。
	CurrentTarget TargetRef `json:"current_target"`
	// CurrentControl 是驱动实际观察到的控件身份。
	CurrentControl ControlRef `json:"current_control,omitempty"`
	// Summary 是观察摘要（引擎落盘前仍会强制脱敏消毒）。
	Summary string `json:"summary,omitempty"`
	// Evidence 是可选的私有观察或证据载荷。
	Evidence *EvidencePayload `json:"evidence,omitempty"`
}

// ExecuteRequest 向驱动下发一次已批准且已持久化领取的受控动作。
type ExecuteRequest struct {
	ClaimID      string          `json:"claim_id"`
	ReceiptID    string          `json:"receipt_id"`
	ProposalID   string          `json:"proposal_id"`
	GoalID       string          `json:"goal_id"`
	GoalRevision string          `json:"goal_revision"`
	ProjectID    string          `json:"project_id"`
	RunID        string          `json:"run_id"`
	StepID       string          `json:"step_id"`
	Target       TargetRef       `json:"target"`
	Control      ControlRef      `json:"control,omitempty"`
	Action       ActionKind      `json:"action"`
	Params       ActionParams    `json:"params"`
	Expected     ExpectedOutcome `json:"expected"`
}

// ExecuteResult 返回驱动执行动作后的结果与可选私有证据载荷。
type ExecuteResult struct {
	// DriverReceiptID 是驱动侧生成的回执号，用于重复回执幂等去重。
	DriverReceiptID string `json:"driver_receipt_id,omitempty"`
	// Applied 表示驱动确认动作已送达并执行；NotApplied 仅在驱动明确证明未产生任何副作用时设为 true。
	Applied    bool `json:"applied"`
	NotApplied bool `json:"not_applied,omitempty"`
	// Summary 为动作结果摘要（引擎保存前会脱敏消毒）。
	Summary string `json:"summary,omitempty"`
	// Evidence 为动作直接产出的私有证据（例如 screenshot 字节或读取片段）。
	Evidence []EvidencePayload `json:"evidence,omitempty"`
}

// VerifyRequest 请求驱动执行只读结果核验，对照预期检查当前对象状态。
type VerifyRequest struct {
	GoalID       string          `json:"goal_id"`
	GoalRevision string          `json:"goal_revision"`
	ProjectID    string          `json:"project_id"`
	ReceiptID    string          `json:"receipt_id"`
	Target       TargetRef       `json:"target"`
	Control      ControlRef      `json:"control,omitempty"`
	Expected     ExpectedOutcome `json:"expected"`
}

// VerifyResult 返回驱动只读核验的断言结论与最新观察证据。
type VerifyResult struct {
	// Verified 为 true 表示能够明确核验出预期状态（Passed 取决于全部 Assertions）。
	Verified bool `json:"verified"`
	// AppliedObserved 表示通过只读核查明确观察到预期变化已发生。
	AppliedObserved bool `json:"applied_observed"`
	// NotAppliedObserved 表示通过只读核查明确观察到目标仍处于未变化状态。
	NotAppliedObserved bool `json:"not_applied_observed"`
	// Summary 为核验摘要（引擎保存前会脱敏消毒）。
	Summary    string            `json:"summary,omitempty"`
	Assertions []AssertionResult `json:"assertions,omitempty"`
	Evidence   *EvidencePayload  `json:"evidence,omitempty"`
}

// CancelRequest 请求驱动停止正在执行的指定领取动作。
type CancelRequest struct {
	ClaimID    string    `json:"claim_id"`
	ReceiptID  string    `json:"receipt_id"`
	ProposalID string    `json:"proposal_id"`
	GoalID     string    `json:"goal_id"`
	Target     TargetRef `json:"target"`
	Reason     string    `json:"reason,omitempty"`
}

// CancelResult 如实回报取消请求的受理与停止确认状态。
type CancelResult struct {
	// Acknowledged 表示驱动已收到停止请求。
	Acknowledged bool `json:"acknowledged"`
	// Stopped 表示驱动明确确认动作已完全停止且不会继续执行。
	Stopped bool `json:"stopped"`
	// Detail 说明当前停止细节。
	Detail string `json:"detail,omitempty"`
}

// Driver 是 BU、CU 及合成测试驱动共同实现的受控执行适配器接口。
// 所有方法均必须按 GoalID 与 Target.ContextID 隔离目标上下文，不得跨目标共享会话或证据。
type Driver interface {
	Descriptor() DriverDescriptor
	Observe(ctx context.Context, req ObserveRequest) (ObserveResult, error)
	Execute(ctx context.Context, req ExecuteRequest) (ExecuteResult, error)
	Verify(ctx context.Context, req VerifyRequest) (VerifyResult, error)
	Cancel(ctx context.Context, req CancelRequest) (CancelResult, error)
}

// GoalContext 表示宿主业务层提供的目标实时权威上下文，用于在审批与领取前核实目标修订与活跃状态。
type GoalContext struct {
	GoalID       string `json:"goal_id"`
	GoalRevision string `json:"goal_revision"`
	ProjectID    string `json:"project_id"`
	Subject      string `json:"subject,omitempty"`
	Active       bool   `json:"active"`
	Paused       bool   `json:"paused,omitempty"`
	Canceled     bool   `json:"canceled,omitempty"`
}

// GoalContextProvider 是可选的宿主目标上下文校验钩子（供 internal/goalbook 等上游接入）。
type GoalContextProvider interface {
	GetGoalContext(ctx context.Context, goalID string) (GoalContext, error)
}

// DeliveryValidator 是可选的宿主交付有效性复核钩子，在审批与执行派发前实时重查：
// 一旦关联交付被撤回、被新版本替代、内容/补丁/预览被篡改、店铺撤权或练习窗口失效，
// 必须返回明确错误，引擎立即阻断动作派发且驱动调用数为 0。
type DeliveryValidator interface {
	ValidateDelivery(ctx context.Context, proposal Proposal, inputText string) error
}

// Config 配置统一动作引擎的持久化目录、策略上限与可选钩子。
type Config struct {
	// RootDir 为动作引擎专用持久化根目录（存放 interaction.db 与私有 evidence/ 目录）。
	RootDir string
	// GoalContexts 为可选的目标最新上下文校验器；为 nil 时仅依据引擎自身持久化状态校验。
	GoalContexts GoalContextProvider
	// DeliveryValidator 为可选的交付绑定实时复核器；绑定交付的提案在审批与执行派发前必须通过其重查。
	DeliveryValidator DeliveryValidator
	// DefaultProposalTTL 为未指定 TTL 时的默认提案有效期（默认 5 分钟）。
	DefaultProposalTTL time.Duration
	// MaxProposalTTL 为提案有效期上限（默认 30 分钟）。
	MaxProposalTTL time.Duration
	// DefaultActionTimeout 为单次驱动执行默认超时（默认 30 秒）。
	DefaultActionTimeout time.Duration
	// MaxActionTimeout 为单次驱动执行超时上限（默认 2 分钟）。
	MaxActionTimeout time.Duration
	// Now 为可选时钟注入，默认使用 time.Now。
	Now func() time.Time
}
