package uiprotocol

import "slices"

// 受管后台任务预算控制统一函数名（TUI 与本机受限网页共用，仅在响应视图修订 2 开放）。
// 与单轮对话预算（ui.budget.get/set）严格分离，仅做参考费用与时间提醒，不自动收费，
// 也不得借用业务 Permission 审批入口。
const (
	FuncTaskBudgetPrefsGet = "ui.task_budget.prefs_get"
	FuncTaskBudgetPrefsSet = "ui.task_budget.prefs_set"
	FuncTaskBudgetGet      = "ui.task_budget.get"
	FuncTaskBudgetCheck    = "ui.task_budget.check"
	FuncTaskBudgetPolicy   = "ui.task_budget.policy"
	FuncTaskBudgetResolve  = "ui.task_budget.resolve"
)

// TaskBudgetFunctions 是全部已开放的受管任务预算控制函数。
var TaskBudgetFunctions = []string{
	FuncTaskBudgetPrefsGet,
	FuncTaskBudgetPrefsSet,
	FuncTaskBudgetGet,
	FuncTaskBudgetCheck,
	FuncTaskBudgetPolicy,
	FuncTaskBudgetResolve,
}

// TaskBudgetRuntimeFunctions 是依赖 L2 任务运行时的受管任务预算函数；
// 后台未启用任务运行时在 capabilities.unavailable 中如实声明。
var TaskBudgetRuntimeFunctions = []string{
	FuncTaskBudgetCheck,
	FuncTaskBudgetPolicy,
	FuncTaskBudgetResolve,
}

// IsTaskBudgetFunction 报告函数名是否属于受管任务预算控制函数。
func IsTaskBudgetFunction(name string) bool {
	return slices.Contains(TaskBudgetFunctions, name)
}

// 受管任务预算绑定范围、决定动作、告警状态、查询模式、策略来源与优先控制状态封闭取值。
const (
	TaskBudgetScopeTask     = "task"
	TaskBudgetScopeRun      = "run"
	TaskBudgetScopeNextStep = "next_step"

	TaskBudgetActionContinue = "continue"
	TaskBudgetActionExtend   = "extend"
	TaskBudgetActionPause    = "pause"
	TaskBudgetActionStop     = "stop"

	TaskBudgetAlertPending     = "pending"
	TaskBudgetAlertContinued   = "continued"
	TaskBudgetAlertExtended    = "extended"
	TaskBudgetAlertPaused      = "paused"
	TaskBudgetAlertStopped     = "stopped"
	TaskBudgetAlertInterrupted = "interrupted"

	TaskBudgetQueryModeTask     = "task"
	TaskBudgetQueryModePreStart = "pre_start"

	TaskBudgetPolicySourceNone           = "none"
	TaskBudgetPolicySourceInheritedPrefs = "inherited_prefs"
	TaskBudgetPolicySourceTask           = "task"
	TaskBudgetPolicySourceRun            = "run"
	TaskBudgetPolicySourceOverride       = "override"

	// 停止与对账优先状态；非空时优先走停止/对账流程，拒绝续额、继续或重派。
	TaskBudgetPriorityNone         = ""
	TaskBudgetPriorityReconcile    = "reconcile"
	TaskBudgetPriorityStopPending  = "stop_pending"
	TaskBudgetPriorityPausePending = "pause_pending"
)

// TaskBudgetPolicy 描述受管后台任务的 opt-in 参考费用与时间提醒策略。
// 默认 Enabled=false 不施加任何步数、金额或时间限制；金额以百万分之一货币单位计，
// 时长以毫秒计，Deadline 为 RFC3339/RFC3339Nano UTC 时间串。
type TaskBudgetPolicy struct {
	Enabled                 bool   `json:"enabled"`
	Scope                   string `json:"scope,omitempty"`
	CostEnabled             bool   `json:"cost_enabled,omitempty"`
	Currency                string `json:"currency,omitempty"`
	CostLimitMicros         int64  `json:"cost_limit_micros,omitempty"`
	CallTimeoutMs           int64  `json:"call_timeout_ms,omitempty"`
	IdleTimeoutMs           int64  `json:"idle_timeout_ms,omitempty"`
	MaxCumulativeMs         int64  `json:"max_cumulative_ms,omitempty"`
	Deadline                string `json:"deadline,omitempty"`
	StopInFlightOnTimeLimit bool   `json:"stop_in_flight_on_time_limit,omitempty"`
}

// TaskBudgetPrefs 是受管后台任务的全局默认偏好（含全局小额免提醒），与单轮对话预算（ui.budget.*）严格分清。
// 默认 Enabled=false，不给新任务施加任何步数、金额或时限；开启后仅在发起前未显式覆盖时继承。
type TaskBudgetPrefs struct {
	Enabled                 bool   `json:"enabled"`
	CostEnabled             bool   `json:"cost_enabled"`
	SmallAmountExempt       bool   `json:"small_amount_exempt"`
	Currency                string `json:"currency,omitempty"`
	SmallAmountLimitMicros  int64  `json:"small_amount_limit_micros,omitempty"`
	CallTimeoutMs           int64  `json:"call_timeout_ms,omitempty"`
	IdleTimeoutMs           int64  `json:"idle_timeout_ms,omitempty"`
	MaxCumulativeMs         int64  `json:"max_cumulative_ms,omitempty"`
	StopInFlightOnTimeLimit bool   `json:"stop_in_flight_on_time_limit,omitempty"`
	Revision                uint64 `json:"revision"`
}

// TaskBudgetTriggerOut 是一条脱敏后的预算提醒触发说明，区分费用、计时、无进展与超时。
type TaskBudgetTriggerOut struct {
	Kind     string `json:"kind"`
	Category string `json:"category"`
	Summary  string `json:"summary"`
}

// TaskBudgetAlertOut 是单条预算提醒及其解决回执的脱敏只读投影。
// 提交决定时必须严格按 ID + Run + GrantEpoch + PolicyRevision + TaskRevision 绑定，不借用业务 Permission 入口。
type TaskBudgetAlertOut struct {
	ID                string                 `json:"id"`
	Run               string                 `json:"run,omitempty"`
	Step              string                 `json:"step,omitempty"`
	GrantEpoch        uint64                 `json:"grant_epoch"`
	PolicyRevision    uint64                 `json:"policy_revision"`
	TaskRevision      uint64                 `json:"task_revision,omitempty"`
	Status            string                 `json:"status"`
	Blocking          bool                   `json:"blocking,omitempty"`
	Triggers          []TaskBudgetTriggerOut `json:"triggers"`
	ByCurrency        []TaskUsageCurrencyOut `json:"by_currency,omitempty"`
	ForeignCurrencies []TaskUsageCurrencyOut `json:"foreign_currencies,omitempty"`
	UnknownAttemptIDs []string               `json:"unknown_attempt_ids,omitempty"`
	UnknownReasons    []string               `json:"unknown_reasons,omitempty"`
	CumulativeWallMs  int64                  `json:"cumulative_wall_ms,omitempty"`
	IdleElapsedMs     int64                  `json:"idle_elapsed_ms,omitempty"`
	CallElapsedMs     int64                  `json:"call_elapsed_ms,omitempty"`
	CreatedAt         string                 `json:"created_at"`
	UpdatedAt         string                 `json:"updated_at"`
	ResolvedAt        string                 `json:"resolved_at,omitempty"`
	ResolvedAction    string                 `json:"resolved_action,omitempty"`
	ResolvedReason    string                 `json:"resolved_reason,omitempty"`
	AllowedActions    []string               `json:"allowed_actions,omitempty"`
}

// TaskBudgetOut 是 ui.tasks.get 与 ui.task_budget.* 共用的任务级预算策略、实时计时观测、
// 待处理告警、允许决定与历史回执的脱敏只读投影。
type TaskBudgetOut struct {
	ReferenceOnly       bool                 `json:"reference_only"`
	AutoCharge          bool                 `json:"auto_charge"`
	PolicyRevision      uint64               `json:"policy_revision"`
	Policy              *TaskBudgetPolicy    `json:"policy,omitempty"`
	PolicyScope         string               `json:"policy_scope,omitempty"`
	BoundRun            string               `json:"bound_run,omitempty"`
	PolicySetAt         string               `json:"policy_set_at,omitempty"`
	NextPolicy          *TaskBudgetPolicy    `json:"next_policy,omitempty"`
	NextPolicySetAt     string               `json:"next_policy_set_at,omitempty"`
	LastProgressAt      string               `json:"last_progress_at,omitempty"`
	IdleElapsedMs       int64                `json:"idle_elapsed_ms,omitempty"`
	CallElapsedMs       int64                `json:"call_elapsed_ms,omitempty"`
	CumulativeWallMs    int64                `json:"cumulative_wall_ms,omitempty"`
	WaitingUser         bool                 `json:"waiting_user,omitempty"`
	PriorityAction      string               `json:"priority_action,omitempty"`
	AllowedScopes       []string             `json:"allowed_scopes,omitempty"`
	AllowedActions      []string             `json:"allowed_actions,omitempty"`
	PendingAlert        *TaskBudgetAlertOut  `json:"pending_alert,omitempty"`
	AlertHistory        []TaskBudgetAlertOut `json:"alert_history,omitempty"`
	AlertHistoryOmitted int                  `json:"alert_history_omitted,omitempty"`
}

// TaskBudgetModelOut 展示任务或准备启动档位的运行模型、引用与可用性；前端不能借此任意指定程序。
type TaskBudgetModelOut struct {
	ProfileRef        string `json:"profile_ref,omitempty"`
	ProfileLabel      string `json:"profile_label,omitempty"`
	ProfileDigest     string `json:"profile_digest,omitempty"`
	Agent             string `json:"agent,omitempty"`
	Provider          string `json:"provider,omitempty"`
	RequestedModel    string `json:"requested_model,omitempty"`
	ActualModel       string `json:"actual_model,omitempty"`
	ModelRef          string `json:"model_ref,omitempty"`
	PricingModel      string `json:"pricing_model,omitempty"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// TaskBudgetRefsOut 展示任务或准备启动组合的脱敏归属引用，不含任何宿主路径。
type TaskBudgetRefsOut struct {
	WorkspaceID    string `json:"workspace_id,omitempty"`
	WorkspaceRef   string `json:"workspace_ref,omitempty"`
	WorkspaceLabel string `json:"workspace_label,omitempty"`
	VerifierRef    string `json:"verifier_ref,omitempty"`
	VerifierDigest string `json:"verifier_digest,omitempty"`
	GoalID         string `json:"goal_id,omitempty"`
	TaskID         string `json:"task_id,omitempty"`
	ActiveRun      string `json:"active_run,omitempty"`
	LastRun        string `json:"last_run,omitempty"`
	ConfigRevision string `json:"config_revision,omitempty"`
}

// TaskBudgetPrefsGetArgs 是 ui.task_budget.prefs_get 的只读入参。
type TaskBudgetPrefsGetArgs struct{ baseArgs }

// TaskBudgetPrefsSetArgs 是 ui.task_budget.prefs_set 的入参；
// ExpectedBackendInstanceID 与 Prefs.Revision 均须匹配当前值。
type TaskBudgetPrefsSetArgs struct {
	baseArgs
	ExpectedBackendInstanceID string          `json:"expected_backend_instance_id"`
	Prefs                     TaskBudgetPrefs `json:"prefs"`
}

// TaskBudgetPrefsOut 是 ui.task_budget.prefs_get 与 ui.task_budget.prefs_set 的输出。
type TaskBudgetPrefsOut struct {
	Base
	ReferenceOnly          bool               `json:"reference_only"`
	AutoCharge             bool               `json:"auto_charge"`
	SeparateFromSingleTurn bool               `json:"separate_from_single_turn"`
	Prefs                  TaskBudgetPrefs    `json:"prefs"`
	Pricing                *TaskUsagePriceOut `json:"pricing,omitempty"`
	PricingModel           string             `json:"pricing_model,omitempty"`
	Gaps                   []string           `json:"gaps,omitempty"`
}

// TaskBudgetGetArgs 查询在途/已有任务或准备启动任务的参考费用、可信用量、时间、事件、策略、告警与允许决定。
// TaskID 非空时查询已有任务（拒绝跨工作区与跨目标）；
// TaskID 为空时为发起前只读预览，只接受已登记引用与可选预算覆盖，绝不接受任意程序或宿主路径。
type TaskBudgetGetArgs struct {
	baseArgs
	TaskID               string            `json:"task_id,omitempty"`
	ExpectedWorkspaceID  string            `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef string            `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID       string            `json:"expected_goal_id,omitempty"`
	ProfileRef           string            `json:"profile_ref,omitempty"`
	WorkspaceRef         string            `json:"workspace_ref,omitempty"`
	VerifierRef          string            `json:"verifier_ref,omitempty"`
	GoalID               string            `json:"goal_id,omitempty"`
	PolicyOverride       *TaskBudgetPolicy `json:"policy_override,omitempty"`
}

// TaskBudgetCheckArgs 对活跃受管任务触发一次即时预算检查，不刷新无进展计时器，也不把超时当作已停。
type TaskBudgetCheckArgs struct {
	baseArgs
	TaskID               string `json:"task_id"`
	ExpectedWorkspaceID  string `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef string `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID       string `json:"expected_goal_id,omitempty"`
}

// TaskBudgetGetOut 是 ui.task_budget.get 与 ui.task_budget.check 的统一输出。
type TaskBudgetGetOut struct {
	Base
	Mode                   string             `json:"mode"`
	ReferenceOnly          bool               `json:"reference_only"`
	AutoCharge             bool               `json:"auto_charge"`
	SeparateFromSingleTurn bool               `json:"separate_from_single_turn"`
	TaskID                 string             `json:"task_id,omitempty"`
	Revision               uint64             `json:"revision,omitempty"`
	Stage                  string             `json:"stage,omitempty"`
	GrantEpoch             uint64             `json:"grant_epoch,omitempty"`
	PolicySource           string             `json:"policy_source"`
	EffectivePolicy        *TaskBudgetPolicy  `json:"effective_policy,omitempty"`
	Budget                 *TaskBudgetOut     `json:"budget,omitempty"`
	Usage                  *TaskUsageOut      `json:"usage,omitempty"`
	GoalUsage              *TaskGoalUsageOut  `json:"goal_usage,omitempty"`
	Model                  TaskBudgetModelOut `json:"model"`
	Refs                   TaskBudgetRefsOut  `json:"refs"`
	Pricing                *TaskUsagePriceOut `json:"pricing,omitempty"`
	GlobalPrefs            TaskBudgetPrefs    `json:"global_prefs"`
	PriorityAction         string             `json:"priority_action,omitempty"`
	AllowedScopes          []string           `json:"allowed_scopes,omitempty"`
	AllowedActions         []string           `json:"allowed_actions,omitempty"`
	Events                 []TaskEventOut     `json:"events,omitempty"`
	Gaps                   []string           `json:"gaps,omitempty"`
	Capabilities           TasksCapabilities  `json:"capabilities"`
}

// TaskBudgetPolicyArgs 按 command_id 幂等更新受管任务的预算策略覆盖（task / run / next_step）。
// 严格校验后台实例、工作区/目标归属与任务修订；绝不启动新运行、不改目标、不指定程序。
type TaskBudgetPolicyArgs struct {
	baseArgs
	CommandID                 string           `json:"command_id"`
	TaskID                    string           `json:"task_id"`
	ExpectedRevision          uint64           `json:"expected_revision"`
	ExpectedBackendInstanceID string           `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string           `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef      string           `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string           `json:"expected_goal_id,omitempty"`
	Bind                      string           `json:"bind,omitempty"`
	TargetRun                 string           `json:"target_run,omitempty"`
	Policy                    TaskBudgetPolicy `json:"policy"`
}

// TaskBudgetResolveArgs 按 command_id 幂等提交用户对当前待处理预算提醒的显式决定（continue / extend / pause / stop）。
// 严格按 AlertID + Run + GrantEpoch + PolicyRevision + ExpectedRevision 五元组绑定告警回执；
// 停止优先且绝不借用业务 Permission 审批入口。
type TaskBudgetResolveArgs struct {
	baseArgs
	CommandID                 string            `json:"command_id"`
	TaskID                    string            `json:"task_id"`
	ExpectedRevision          uint64            `json:"expected_revision"`
	ExpectedBackendInstanceID string            `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string            `json:"expected_workspace_id,omitempty"`
	ExpectedWorkspaceRef      string            `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string            `json:"expected_goal_id,omitempty"`
	AlertID                   string            `json:"alert_id"`
	Run                       string            `json:"run"`
	GrantEpoch                uint64            `json:"grant_epoch"`
	PolicyRevision            uint64            `json:"policy_revision"`
	Action                    string            `json:"action"`
	Policy                    *TaskBudgetPolicy `json:"policy,omitempty"`
}
