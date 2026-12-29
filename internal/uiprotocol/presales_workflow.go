package uiprotocol

import "time"

type PresalesFitDemand struct {
	Styles            []string `json:"styles,omitempty"`
	ChestCM           int      `json:"chest_cm,omitempty"`
	WaistCM           int      `json:"waist_cm,omitempty"`
	PrimaryColor      string   `json:"primary_color,omitempty"`
	FallbackColors    []string `json:"fallback_colors,omitempty"`
	Quantity          int      `json:"quantity,omitempty"`
	EachStyleQuantity int      `json:"each_style_quantity,omitempty"`
	AskedSize         string   `json:"asked_size,omitempty"`
}

type PresalesFitBand struct {
	Chest []int `json:"chest"`
	Waist []int `json:"waist"`
}

type PresalesFitObservation struct {
	Style         string           `json:"style"`
	Color         string           `json:"color,omitempty"`
	Size          string           `json:"size,omitempty"`
	SKU           string           `json:"sku,omitempty"`
	Receipt       string           `json:"receipt,omitempty"`
	Guide         string           `json:"guide,omitempty"`
	GuideRevision string           `json:"guide_revision,omitempty"`
	Band          *PresalesFitBand `json:"band,omitempty"`
	State         string           `json:"state"`
}

type PresalesFitQueryEvidence struct {
	ID           string                   `json:"id"`
	Purpose      string                   `json:"purpose"`
	Revision     string                   `json:"revision"`
	AsOf         time.Time                `json:"as_of"`
	Observations []PresalesFitObservation `json:"observations"`
}

// PresalesDemandArgs 是客服套件结构化顾客条件与资料修订预期入参，供 ui.goals.preview、
// ui.goals.start 与 ui.board.apply（start_work / answer_question / reopen_goal）共用。
// 不含宿主机路径、外部发送指令、凭据或任意命令字段。
type PresalesDemandArgs struct {
	// InterpretObjective 将当前目标修订的正文交给已登记的本机模型。仅用于合成顾客原话。
	InterpretObjective *bool              `json:"interpret_objective,omitempty"`
	Fit                *PresalesFitDemand `json:"fit,omitempty"`
	// Operation 仅允许留空或 "recommend"；传入 "send" / "order" / "after_sales" 将零查货安全拒绝。
	Operation string `json:"operation,omitempty"`
	// RequestedStore 顾客显式提及的目标店铺；与当前授权店铺不一致时安全拒绝跨店。
	RequestedStore string `json:"requested_store,omitempty"`
	// Currency 3 位大写 ISO 币种代码（如 CNY、USD）。
	Currency string `json:"currency,omitempty"`
	// BudgetFen 单件最高预算（整数分，如 30000 表示 300 元，30001 表示 300.01 元）。
	BudgetFen *int64 `json:"budget_fen,omitempty"`
	// BudgetText 可选易读单件最高预算文本（如 "300"、"300.01"、"USD 50"）；若与 BudgetFen 同传必须一致。
	BudgetText string `json:"budget_text,omitempty"`
	// Limit 顾客期望推荐款数（最终交付仍受套件上限最多 2 款且不凑数约束）。
	Limit int `json:"limit,omitempty"`
	// Occasion 使用场合（如 通勤、约会、休闲、宴会）。
	Occasion string `json:"occasion,omitempty"`
	// Preferences 排序偏好标签（可选）。
	Preferences []string `json:"preferences,omitempty"`
	// Constraints 必须满足的硬性条件标签（按已核实商品标签核对）。
	Constraints []string `json:"constraints,omitempty"`
	// Explanation 结构化需求解释（不含承诺发货、合身、下单或收款等禁语）。
	Explanation string `json:"explanation,omitempty"`
	// AskPreferences 为 true 时，必要条件齐备后若尚未确认偏好，经 ask_user 多选题向客服确认（可跳过）。
	AskPreferences bool `json:"ask_preferences,omitempty"`
	// AskConstraints 为 true 时，必要条件齐备后若尚未确认硬性条件，经 ask_user 文本题向客服确认（可留空跳过）。
	AskConstraints bool `json:"ask_constraints,omitempty"`
	// ExpectedSourceRevision 可选：绑定用户预览时看到的单店资料修订；漂移时回到核实，不静默换版。
	ExpectedSourceRevision string `json:"expected_source_revision,omitempty"`
	// ExpectedSourceDigest 可选：绑定用户预览时看到的单店资料源摘要；漂移时回到核实。
	ExpectedSourceDigest string `json:"expected_source_digest,omitempty"`
}

// PresalesDemandOut 是经后端校验并归并后的顾客条件投影（不含凭据或未授权店铺信息）。
type PresalesDemandOut struct {
	InterpretObjective bool               `json:"interpret_objective,omitempty"`
	Fit                *PresalesFitDemand `json:"fit,omitempty"`
	Operation          string             `json:"operation,omitempty"`
	RequestedStore     string             `json:"requested_store,omitempty"`
	Currency           string             `json:"currency,omitempty"`
	BudgetFen          *int64             `json:"budget_fen,omitempty"`
	Limit              int                `json:"limit,omitempty"`
	Occasion           string             `json:"occasion,omitempty"`
	Preferences        []string           `json:"preferences,omitempty"`
	Constraints        []string           `json:"constraints,omitempty"`
	Explanation        string             `json:"explanation,omitempty"`
	Source             string             `json:"source,omitempty"`
	Missing            []string           `json:"missing,omitempty"`
}

// PresalesConflictOut 是交付前或复核时检出的单条资料/商品事实冲突记录。
type PresalesConflictOut struct {
	Kind    string `json:"kind"`
	SKU     string `json:"sku,omitempty"`
	Receipt string `json:"receipt,omitempty"`
	Detail  string `json:"detail"`
}

// PresalesDeliveryCheckOut 是待审草稿实时复核结果（变价、缺货、过期、版本漂移、跨店或撤权时自动撤回旧稿）。
type PresalesDeliveryCheckOut struct {
	GoalID          string                `json:"goal_id"`
	DeliveryID      string                `json:"delivery_id"`
	DeliveryVersion int                   `json:"delivery_version"`
	Valid           bool                  `json:"valid"`
	Withdrawn       bool                  `json:"withdrawn"`
	Reason          string                `json:"reason,omitempty"`
	Summary         string                `json:"summary,omitempty"`
	CurrentRevision string                `json:"current_revision,omitempty"`
	PriorRevision   string                `json:"prior_revision,omitempty"`
	Conflicts       []PresalesConflictOut `json:"conflicts,omitempty"`
	Revision        uint64                `json:"revision,omitempty"`
}
