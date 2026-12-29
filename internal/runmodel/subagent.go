package runmodel

import (
	"fmt"
	"strings"
	"time"
)

// SubagentLifecycle 表示 L2 通过标准 ACP subagent_update 声明的子运行生命周期状态。
// 绝不从模型自由文本、进程名或事件正文推断。
type SubagentLifecycle string

const (
	// SubagentStateUnset 表示尚未提供 state 或被 null 清空（未确认，不等同于 idle）。
	SubagentStateUnset SubagentLifecycle = "unset"
	// SubagentStateRunning 表示子运行正在执行前景工作。
	SubagentStateRunning SubagentLifecycle = "running"
	// SubagentStateRequiresAction 表示子运行等待进一步输入或动作。
	SubagentStateRequiresAction SubagentLifecycle = "requires_action"
	// SubagentStateIdle 表示当前无前景工作；StopReason 可补充结束原因。
	SubagentStateIdle SubagentLifecycle = "idle"
	// SubagentStateUnknown 表示执行器当前无法确定子运行的前景活动。
	SubagentStateUnknown SubagentLifecycle = "unknown"
	// SubagentStateOther 表示协议保留的其他自定义状态。
	SubagentStateOther SubagentLifecycle = "other"
)

// Known 报告生命周期状态是否属于封闭集合。
func (s SubagentLifecycle) Known() bool {
	return oneOf(s, SubagentStateUnset, SubagentStateRunning, SubagentStateRequiresAction, SubagentStateIdle, SubagentStateUnknown, SubagentStateOther)
}

// Terminated 报告协议声明状态是否已明确处于空闲/终止态（不再需要发送 session/cancel）。
func (s SubagentLifecycle) Terminated() bool {
	return s == SubagentStateIdle
}

// SubagentControlMode 明确区分可见观察与可控取消能力：可观察不代表可取消。
type SubagentControlMode string

const (
	// SubagentControlObservedOnly 表示仅观察：未声明 capabilities.cancel 或已被 null 清除，
	// 只能随父运行或执行容器整体回收，绝不对其发送 session/cancel。
	SubagentControlObservedOnly SubagentControlMode = "observed_only"
	// SubagentControlCancelable 表示已证实归属本运行且执行器声明了 capabilities.cancel，
	// 停止托管任务时可对其发送标准 ACP session/cancel 通知。
	SubagentControlCancelable SubagentControlMode = "cancelable"
)

// Known 报告控制模式是否属于封闭集合。
func (m SubagentControlMode) Known() bool {
	return oneOf(m, SubagentControlObservedOnly, SubagentControlCancelable)
}

// 子运行取消作用域常量：区分"支持子会话级取消 + 容器回收"与"仅执行容器级回收"。
const (
	SubagentCancelScopeSessionAndContainer = "subagent_session_and_run_container"
	SubagentCancelScopeRunContainerOnly    = "run_container_only"
)

// SubagentCancelState 表示对单个子运行执行协议层取消请求的轨迹。
type SubagentCancelState string

const (
	// SubagentCancelNotRequested 表示未发起取消。
	SubagentCancelNotRequested SubagentCancelState = "not_requested"
	// SubagentCancelSkippedUnsupported 表示停止父任务时该子运行仅观察/不支持取消，已明确跳过不乱发取消。
	SubagentCancelSkippedUnsupported SubagentCancelState = "skipped_unsupported"
	// SubagentCancelSkippedTerminated 表示停止父任务时该子运行已处于 idle/已终止状态，无需发送取消。
	SubagentCancelSkippedTerminated SubagentCancelState = "skipped_terminated"
	// SubagentCancelRequested 表示已向该受控子会话发出标准 session/cancel 通知，等待子状态或容器回收核对。
	SubagentCancelRequested SubagentCancelState = "requested"
	// SubagentCancelSendFailed 表示发送 session/cancel 通知失败，绝不推断远端已停。
	SubagentCancelSendFailed SubagentCancelState = "send_failed"
	// SubagentCancelConfirmed 表示已收到该子会话在取消后转为 idle 的协议状态确认。
	SubagentCancelConfirmed SubagentCancelState = "confirmed"
)

// Known 报告取消轨迹状态是否属于封闭集合。
func (s SubagentCancelState) Known() bool {
	return oneOf(s,
		SubagentCancelNotRequested,
		SubagentCancelSkippedUnsupported,
		SubagentCancelSkippedTerminated,
		SubagentCancelRequested,
		SubagentCancelSendFailed,
		SubagentCancelConfirmed,
	)
}

// SubagentReconcileState 表示结合协议状态与执行容器/沙箱回收核对后的综合结论。
type SubagentReconcileState string

const (
	// SubagentReconcileActive 表示子运行处于活跃运行期，尚未进入停机核对。
	SubagentReconcileActive SubagentReconcileState = "active"
	// SubagentReconcileTerminated 表示已证实终止（协议 idle 且运行已停，或所属执行容器/沙箱已确认回收）。
	SubagentReconcileTerminated SubagentReconcileState = "terminated"
	// SubagentReconcileUnconfirmed 表示停止或回收尚未确认，必须保留明确状态并阻止重发。
	SubagentReconcileUnconfirmed SubagentReconcileState = "unconfirmed"
)

// Known 报告核对状态是否属于封闭集合。
func (s SubagentReconcileState) Known() bool {
	return oneOf(s, SubagentReconcileActive, SubagentReconcileTerminated, SubagentReconcileUnconfirmed)
}

// SubagentState 是由 L2 通过标准 ACP subagent_update 声明并经宿主核对归属的结构化子运行状态。
//
// 归属按目标（GoalID）、任务（Task）、父运行（ParentRun）、授权代次（GrantEpoch）、
// 启动身份句柄（LaunchIdentity）与受控会话（RootSession/ParentSessionID/SessionID）六维核对。
// 记录绝不保存密钥、完整命令行或模型内部推理。
type SubagentState struct {
	GoalID          string `json:"goal_id,omitempty"`
	Task            TaskID `json:"task"`
	ParentRun       RunID  `json:"parent_run"`
	GrantEpoch      uint64 `json:"grant_epoch"`
	LaunchIdentity  string `json:"launch_identity"`
	RootSession     string `json:"root_session"`
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
	Depth           int    `json:"depth"`
	Title           string `json:"title,omitempty"`

	Lifecycle  SubagentLifecycle `json:"lifecycle"`
	StopReason string            `json:"stop_reason,omitempty"`

	Observable  bool                `json:"observable"`
	Cancelable  bool                `json:"cancelable"`
	ControlMode SubagentControlMode `json:"control_mode"`
	CancelScope string              `json:"cancel_scope"`

	// InheritedDeadlineAt 反映子运行继承自父运行的有效截止时间（只读证据，不新增独立定时截断）。
	InheritedDeadlineAt *time.Time `json:"inherited_deadline_at,omitempty"`
	// InheritedBudgetRef 指向所属目标预算归属标识（与父运行同一 GoalID，成本归同一目标不重复）。
	InheritedBudgetRef string `json:"inherited_budget_ref,omitempty"`

	CancelState       SubagentCancelState    `json:"cancel_state"`
	CancelAttempts    int                    `json:"cancel_attempts,omitempty"`
	CancelRequestedAt *time.Time             `json:"cancel_requested_at,omitempty"`
	ReconcileState    SubagentReconcileState `json:"reconcile_state"`
	ContainerState    ObservedState          `json:"container_state,omitempty"`
	ReconcileDetail   string                 `json:"reconcile_detail,omitempty"`

	FirstSeenAt time.Time `json:"first_seen_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Clone 深拷贝 SubagentState，避免指针时间字段在并发读取间共享。
func (s SubagentState) Clone() SubagentState {
	cp := s
	if s.InheritedDeadlineAt != nil {
		t := *s.InheritedDeadlineAt
		cp.InheritedDeadlineAt = &t
	}
	if s.CancelRequestedAt != nil {
		t := *s.CancelRequestedAt
		cp.CancelRequestedAt = &t
	}
	return cp
}

// CloneSubagents 深拷贝子运行状态切片。
func CloneSubagents(list []SubagentState) []SubagentState {
	if len(list) == 0 {
		return nil
	}
	out := make([]SubagentState, len(list))
	for i := range list {
		out[i] = list[i].Clone()
	}
	return out
}

// Validate 校验子运行结构化状态的所有封闭枚举、归属身份、可控能力一致性与有界标签。
func (s SubagentState) Validate() error {
	switch {
	case s.Task == "" || s.ParentRun == "" || s.GrantEpoch == 0:
		return fmt.Errorf("%w: subagent task, parent_run and grant_epoch must be set", ErrInvalid)
	case strings.TrimSpace(s.LaunchIdentity) == "" || !validUsageLabel(s.LaunchIdentity, 128):
		return fmt.Errorf("%w: subagent launch_identity is invalid", ErrInvalid)
	case strings.TrimSpace(s.RootSession) == "" || !validUsageLabel(s.RootSession, 128):
		return fmt.Errorf("%w: subagent root_session is invalid", ErrInvalid)
	case strings.TrimSpace(s.SessionID) == "" || !validUsageLabel(s.SessionID, 128):
		return fmt.Errorf("%w: subagent session_id is invalid", ErrInvalid)
	case strings.TrimSpace(s.ParentSessionID) == "" || !validUsageLabel(s.ParentSessionID, 128):
		return fmt.Errorf("%w: subagent parent_session_id is invalid", ErrInvalid)
	case s.SessionID == s.RootSession || s.SessionID == s.ParentSessionID:
		return fmt.Errorf("%w: subagent session_id must differ from root_session and parent_session_id", ErrInvalid)
	case s.Depth < 1 || s.Depth > 64:
		return fmt.Errorf("%w: subagent depth %d out of range", ErrInvalid, s.Depth)
	case s.Depth == 1 && s.ParentSessionID != s.RootSession:
		return fmt.Errorf("%w: direct child must have parent_session_id equal to root_session", ErrInvalid)
	case s.GoalID != "" && (strings.TrimSpace(s.GoalID) != s.GoalID || !validUsageLabel(s.GoalID, 128)):
		return fmt.Errorf("%w: subagent goal_id is invalid", ErrInvalid)
	case s.InheritedBudgetRef != "" && (strings.TrimSpace(s.InheritedBudgetRef) != s.InheritedBudgetRef || !validUsageLabel(s.InheritedBudgetRef, 128)):
		return fmt.Errorf("%w: subagent inherited_budget_ref is invalid", ErrInvalid)
	case !validUsageLabel(s.Title, 160):
		return fmt.Errorf("%w: subagent title is invalid", ErrInvalid)
	case !s.Lifecycle.Known():
		return fmt.Errorf("%w: unknown subagent lifecycle %q", ErrInvalid, s.Lifecycle)
	case !validUsageLabel(s.StopReason, 64):
		return fmt.Errorf("%w: subagent stop_reason is invalid", ErrInvalid)
	case !s.Observable:
		return fmt.Errorf("%w: subagent must be explicitly marked observable", ErrInvalid)
	case !s.ControlMode.Known():
		return fmt.Errorf("%w: unknown subagent control_mode %q", ErrInvalid, s.ControlMode)
	case s.Cancelable && s.ControlMode != SubagentControlCancelable:
		return fmt.Errorf("%w: cancelable subagent must use cancelable control_mode", ErrInvalid)
	case !s.Cancelable && s.ControlMode != SubagentControlObservedOnly:
		return fmt.Errorf("%w: non-cancelable subagent must use observed_only control_mode", ErrInvalid)
	case s.CancelScope != SubagentCancelScopeSessionAndContainer && s.CancelScope != SubagentCancelScopeRunContainerOnly:
		return fmt.Errorf("%w: unknown subagent cancel_scope %q", ErrInvalid, s.CancelScope)
	case s.Cancelable && s.CancelScope != SubagentCancelScopeSessionAndContainer:
		return fmt.Errorf("%w: cancelable subagent cancel_scope mismatch", ErrInvalid)
	case !s.Cancelable && s.CancelScope != SubagentCancelScopeRunContainerOnly:
		return fmt.Errorf("%w: observed_only subagent cancel_scope mismatch", ErrInvalid)
	case !s.CancelState.Known():
		return fmt.Errorf("%w: unknown subagent cancel_state %q", ErrInvalid, s.CancelState)
	case s.CancelAttempts < 0:
		return fmt.Errorf("%w: subagent cancel_attempts must not be negative", ErrInvalid)
	case !s.ReconcileState.Known():
		return fmt.Errorf("%w: unknown subagent reconcile_state %q", ErrInvalid, s.ReconcileState)
	case s.ContainerState != "" && !s.ContainerState.Known():
		return fmt.Errorf("%w: unknown subagent container_state %q", ErrInvalid, s.ContainerState)
	case !validUsageLabel(s.ReconcileDetail, 512):
		return fmt.Errorf("%w: subagent reconcile_detail is invalid", ErrInvalid)
	case s.FirstSeenAt.IsZero() || s.UpdatedAt.IsZero():
		return fmt.Errorf("%w: subagent timestamps must be set", ErrInvalid)
	}
	return nil
}

// BelongsTo 严格核对子运行是否归属于指定目标与运行身份（目标、任务、父运行、授权代次、启动身份、根会话）。
// 若 id.Session 非空，还要求 RootSession 精确匹配。
func (s SubagentState) BelongsTo(id RunIdentity, goalID string) bool {
	if s.Task == "" || s.ParentRun == "" || s.GrantEpoch == 0 || s.LaunchIdentity == "" || s.RootSession == "" || s.SessionID == "" {
		return false
	}
	if id.Task == "" || id.Run == "" || id.GrantEpoch == 0 || id.Container == "" {
		return false
	}
	if s.Task != id.Task || s.ParentRun != id.Run || s.GrantEpoch != id.GrantEpoch || s.LaunchIdentity != id.Container {
		return false
	}
	if id.Session != "" && s.RootSession != id.Session {
		return false
	}
	if goalID != "" && s.GoalID != "" && s.GoalID != goalID {
		return false
	}
	return true
}
