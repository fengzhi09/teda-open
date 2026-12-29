package uiprotocol

// 任务参考用量状态取值；金额仅按参考单价核算，不预扣、不付费、不限制执行，缺失证据不得按零补齐。
const (
	TaskUsageStatusEmpty   = "empty"
	TaskUsageStatusKnown   = "known"
	TaskUsageStatusPartial = "partial"
	TaskUsageStatusUnknown = "unknown"
)

// TaskUsageModelOut 区分请求模型、真实使用模型与用户选定的计价参照模型。
type TaskUsageModelOut struct {
	Provider  string `json:"provider,omitempty"`
	Requested string `json:"requested,omitempty"`
	Actual    string `json:"actual,omitempty"`
	Pricing   string `json:"pricing,omitempty"`
}

// TaskUsagePriceOut 描述运行启动时固定的参考单价修订；单价以每百万 Token 的百万分之一货币单位计。
type TaskUsagePriceOut struct {
	ID          string `json:"id,omitempty"`
	Currency    string `json:"currency,omitempty"`
	InputRate   int64  `json:"input_rate,omitempty"`
	OutputRate  int64  `json:"output_rate,omitempty"`
	Source      string `json:"source,omitempty"`
	EffectiveAt string `json:"effective_at,omitempty"`
	Known       bool   `json:"known"`
}

// TaskUsageTokensOut 描述单侧（输入或输出）的用量与证据来源。
// 仅当 Known 为 true 且 Kind 为 "receipt" 时给出 Count；未知与非回执证据不输出零值，保留 Reason。
type TaskUsageTokensOut struct {
	Known  bool   `json:"known"`
	Kind   string `json:"kind"`
	Count  *int64 `json:"count,omitempty"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// TaskUsageAmountOut 描述单次阶段核算的参考金额；未知时不输出金额数值，保留未知原因。
type TaskUsageAmountOut struct {
	Known      bool   `json:"known"`
	Currency   string `json:"currency,omitempty"`
	Micros     *int64 `json:"micros,omitempty"`
	NanoMicros *int64 `json:"nano_micros,omitempty"`
	CeilMicros *int64 `json:"ceil_micros,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// TaskUsageCurrencyOut 描述单一币种的参考金额合计；不同币种分别列示，不擅自换汇。
// 全部未知（KnownAttempts == 0）时不输出金额与 Token 零值，通过 Complete=false 与 Reasons 标明缺口。
type TaskUsageCurrencyOut struct {
	Currency        string   `json:"currency,omitempty"`
	Attempts        int      `json:"attempts"`
	KnownAttempts   int      `json:"known_attempts"`
	UnknownAttempts int      `json:"unknown_attempts"`
	KnownMicros     *int64   `json:"known_micros,omitempty"`
	KnownNanoMicros *int64   `json:"known_nano_micros,omitempty"`
	CeilKnownMicros *int64   `json:"ceil_known_micros,omitempty"`
	InputTokens     *int64   `json:"input_tokens,omitempty"`
	OutputTokens    *int64   `json:"output_tokens,omitempty"`
	Complete        bool     `json:"complete"`
	Reasons         []string `json:"reasons,omitempty"`
}

// TaskUsageContextOut 描述最近一次非计费上下文窗口占用观察，绝不计入本次消耗与参考金额。
type TaskUsageContextOut struct {
	Run           string `json:"run,omitempty"`
	Phase         string `json:"phase,omitempty"`
	ContextTokens *int64 `json:"context_tokens,omitempty"`
	WindowTokens  *int64 `json:"window_tokens,omitempty"`
}

// TaskUsageAttemptOut 描述单个（运行、阶段）维度的聚合用量状态，不含原始回执明细。
type TaskUsageAttemptOut struct {
	Run           string             `json:"run"`
	Attempt       int                `json:"attempt"`
	Phase         string             `json:"phase"`
	Model         TaskUsageModelOut  `json:"model"`
	Price         *TaskUsagePriceOut `json:"price,omitempty"`
	Input         TaskUsageTokensOut `json:"input"`
	Output        TaskUsageTokensOut `json:"output"`
	ContextTokens *int64             `json:"context_tokens,omitempty"`
	WindowTokens  *int64             `json:"window_tokens,omitempty"`
	Reference     TaskUsageAmountOut `json:"reference"`
	StartedAt     string             `json:"started_at,omitempty"`
	EndedAt       string             `json:"ended_at,omitempty"`
	WallClockMs   int64              `json:"wall_clock_ms"`
}

// TaskGoalUsageOut 描述当前授权工程内同一所属目标的跨任务用量与墙钟汇总。
// 仅合计已知部分，跨工程与跨目标任务绝不混入。
type TaskGoalUsageOut struct {
	GoalID          string                 `json:"goal_id"`
	Status          string                 `json:"status"`
	TaskCount       int                    `json:"task_count"`
	TaskIDs         []string               `json:"task_ids,omitempty"`
	TasksOmitted    int                    `json:"tasks_omitted,omitempty"`
	Runs            int                    `json:"runs"`
	Phases          int                    `json:"phases"`
	UnknownPhases   int                    `json:"unknown_phases"`
	WallClockMs     int64                  `json:"wall_clock_ms"`
	BillableCount   int                    `json:"billable_count"`
	CoveredAttempts int                    `json:"covered_attempts,omitempty"`
	ByCurrency      []TaskUsageCurrencyOut `json:"by_currency,omitempty"`
	UnknownReasons  []string               `json:"unknown_reasons,omitempty"`
}

// TaskUsageOut 是 ui.tasks.get 的兼容可选参考用量投影，仅在当前视图修订且任务属于当前授权工作区时返回。
// 预算仅作参考，不预扣、不付费、不限制执行，且不向界面输出原始回执。
type TaskUsageOut struct {
	TaskID          string                 `json:"task_id"`
	GoalID          string                 `json:"goal_id"`
	Status          string                 `json:"status"`
	ReferenceOnly   bool                   `json:"reference_only"`
	Runs            int                    `json:"runs"`
	Phases          int                    `json:"phases"`
	UnknownPhases   int                    `json:"unknown_phases"`
	WallClockMs     int64                  `json:"wall_clock_ms"`
	BillableCount   int                    `json:"billable_count"`
	CoveredAttempts int                    `json:"covered_attempts,omitempty"`
	ByCurrency      []TaskUsageCurrencyOut `json:"by_currency,omitempty"`
	UnknownReasons  []string               `json:"unknown_reasons,omitempty"`
	Context         *TaskUsageContextOut   `json:"context,omitempty"`
	Attempts        []TaskUsageAttemptOut  `json:"attempts,omitempty"`
	AttemptsOmitted int                    `json:"attempts_omitted,omitempty"`
	Goal            *TaskGoalUsageOut      `json:"goal,omitempty"`
}
