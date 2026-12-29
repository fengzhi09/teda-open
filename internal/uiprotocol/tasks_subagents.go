package uiprotocol

// 原生子运行结构化状态与核对常量（修订 2 原状态投影，供 TUI 与 Web 统一消费）。
const (
	// 子运行声明生命周期（来自 ACP subagent_update，不从自由文本推断）。
	SubagentLifecycleUnset          = "unset"
	SubagentLifecycleRunning        = "running"
	SubagentLifecycleRequiresAction = "requires_action"
	SubagentLifecycleIdle           = "idle"
	SubagentLifecycleUnknown        = "unknown"
	SubagentLifecycleOther          = "other"

	// 子运行可见/可控模式（可观察不代表可取消）。
	SubagentControlObservedOnly = "observed_only"
	SubagentControlCancelable   = "cancelable"

	// 子运行取消作用域。
	SubagentCancelScopeSessionAndContainer = "subagent_session_and_run_container"
	SubagentCancelScopeRunContainerOnly    = "run_container_only"

	// 协议层取消轨迹状态。
	SubagentCancelStateNotRequested       = "not_requested"
	SubagentCancelStateSkippedUnsupported = "skipped_unsupported"
	SubagentCancelStateSkippedTerminated  = "skipped_terminated"
	SubagentCancelStateRequested          = "requested"
	SubagentCancelStateSendFailed         = "send_failed"
	SubagentCancelStateConfirmed          = "confirmed"

	// 结合执行容器/沙箱回收后的综合核对状态。
	SubagentReconcileStateActive      = "active"
	SubagentReconcileStateTerminated  = "terminated"
	SubagentReconcileStateUnconfirmed = "unconfirmed"
)

// TaskSubagentOut 是单个 L2 原生子运行的结构化核对投影，不含密钥、完整命令行、模型推理或宿主路径。
type TaskSubagentOut struct {
	GoalID              string `json:"goal_id,omitempty"`
	TaskID              string `json:"task_id"`
	ParentRun           string `json:"parent_run"`
	GrantEpoch          uint64 `json:"grant_epoch"`
	LaunchIdentity      string `json:"launch_identity"`
	RootSession         string `json:"root_session"`
	SessionID           string `json:"session_id"`
	ParentSessionID     string `json:"parent_session_id"`
	Depth               int    `json:"depth"`
	Title               string `json:"title,omitempty"`
	Lifecycle           string `json:"lifecycle"`
	StopReason          string `json:"stop_reason,omitempty"`
	Observable          bool   `json:"observable"`
	Cancelable          bool   `json:"cancelable"`
	ControlMode         string `json:"control_mode"`
	CancelScope         string `json:"cancel_scope"`
	InheritedDeadlineAt string `json:"inherited_deadline_at,omitempty"`
	InheritedBudgetRef  string `json:"inherited_budget_ref,omitempty"`
	CancelState         string `json:"cancel_state"`
	CancelAttempts      int    `json:"cancel_attempts,omitempty"`
	CancelRequestedAt   string `json:"cancel_requested_at,omitempty"`
	ReconcileState      string `json:"reconcile_state"`
	ContainerState      string `json:"container_state,omitempty"`
	ReconcileDetail     string `json:"reconcile_detail,omitempty"`
	FirstSeenAt         string `json:"first_seen_at"`
	UpdatedAt           string `json:"updated_at"`
}

// TaskSubagentSummaryOut 汇总某次运行下已观察原生子运行的可控能力与回收核对结果，
// 供 TUI 与 Web 明确展示“仅观察/不可单独取消”以及“存在未确认子运行阻止重发”。
type TaskSubagentSummaryOut struct {
	Total            int    `json:"total"`
	Active           int    `json:"active"`
	Cancelable       int    `json:"cancelable"`
	ObservedOnly     int    `json:"observed_only"`
	CancelRequested  int    `json:"cancel_requested"`
	CancelConfirmed  int    `json:"cancel_confirmed"`
	CancelFailed     int    `json:"cancel_failed"`
	Terminated       int    `json:"terminated"`
	Unconfirmed      int    `json:"unconfirmed"`
	BlocksRedispatch bool   `json:"blocks_redispatch"`
	ControlNote      string `json:"control_note,omitempty"`
}
