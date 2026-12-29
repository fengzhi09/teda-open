package uiprotocol

// MessageTimeHeader 供原生客户端声明可接收消息时间，兼容严格解码的旧客户端。
const MessageTimeHeader = "Teda-Message-Time"

// 独立基础对话函数；不依赖任务运行时、历史会话或工程配置。
const (
	FuncChatSend   = "ui.chat.send"
	FuncChatGet    = "ui.chat.get"
	FuncChatCancel = "ui.chat.cancel"
	FuncChatClose  = "ui.chat.close"
)

// ChatFunctions 是四个聊天函数名，供界面与回归逐个核对。
var ChatFunctions = []string{FuncChatSend, FuncChatGet, FuncChatCancel, FuncChatClose}

// ChatSendArgs 是 ui.chat.send 的入参。conversation_ref 为空表示新建会话；
// agent_ref 只能是 Capabilities 公开的固定引用，不接受程序路径、argv 或凭据。
// command_id 是幂等键：同编号同文本返回原收据，同编号换文本报 Conflict。
type ChatSendArgs struct {
	baseArgs
	ConversationRef string `json:"conversation_ref"`
	AgentRef        string `json:"agent_ref"`
	CommandID       string `json:"command_id"`
	Text            string `json:"text"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	// BudgetApproval 是本次参考报价的确认号；重发时除该字段外必须保持原入参不变。
	BudgetApproval string `json:"budget_approval,omitempty"`
	// WorkOfferID 是对后台最近一次工作方案提议的确认号；仅在界面展示方案并由用户确认后回传，与预算确认独立。
	// 顾问提议模式下不接受该字段：正式目标提议只能经 ui.goals.start 由用户再次授权，聊天入口不开工。
	WorkOfferID string `json:"work_offer_id,omitempty"`
	// SupportsDraftQuestion 由对端显式声明支持草稿期结构化提问（ChatOut.DraftQuestion 与 DraftAnswer）。
	// 未声明或旧视图客户端不会收到 DraftQuestion，也不被要求结构化回答，继续自然语言对话。
	SupportsDraftQuestion bool `json:"supports_draft_question,omitempty"`
	// SupportsDataDisplay 由已验证展示能力的客户端按次声明，仅用于普通问答的展示格式。
	SupportsDataDisplay bool `json:"supports_data_display,omitempty"`
	// DraftAnswer 是对当前对话草稿待答问题的结构化答复或取消；不可与 Text 或 WorkOfferID 混用，
	// 且必须同时声明 SupportsDraftQuestion=true。
	DraftAnswer *ChatDraftAnswer `json:"draft_answer,omitempty"`
	// GoalID 是受信界面显式选定的当前活动目标标识（可选，仅当前视图接受）。
	// 后台据此绑定受控动作上下文与前置权限核验，绝不采信模型自报的目标标识。
	GoalID        string `json:"goal_id,omitempty"`
	GoalRouteRef  string `json:"goal_route_ref,omitempty"`
	RouteWindowID string `json:"route_window_id,omitempty"`
	// ProposeGoal asks the adviser for a reviewable proposal for the explicitly selected goal.
	ProposeGoal          bool   `json:"propose_goal,omitempty"`
	RetestSelectionID    string `json:"retest_selection_id,omitempty"`
	PlanningAction       string `json:"planning_action,omitempty"` // draft, repair, retest; the server composes the planning request.
	PlanInGoal           bool   `json:"plan_in_goal,omitempty"`
	ExpectedGoalRevision uint64 `json:"expected_goal_revision,omitempty"`
	// RecoveryRetry 只由宿主 /web/draft 显式原号重试设置，保持原 digest/预算；首次浏览器发送不携带。
	RecoveryRetry bool `json:"recovery_retry,omitempty"`
}

// ChatGetArgs 是 ui.chat.get 的入参；只读，不触发模型请求。
type ChatGetArgs struct {
	baseArgs
	// Restore 仅供网页恢复同目标的既有会话。GoalID 留空仅匹配无目标对话。
	Restore         bool   `json:"restore,omitempty"`
	ConversationRef string `json:"conversation_ref"`
	// SupportsDraftQuestion 由对端显式声明能解码并处理 ChatOut.DraftQuestion；未声明时响应省略该字段。
	SupportsDraftQuestion bool `json:"supports_draft_question,omitempty"`
	// GoalID 同 ChatSendArgs；仅当前视图接受，用于按指定活动目标核验当前动作提议前置条件。
	GoalID string `json:"goal_id,omitempty"`
}

// ChatCancelArgs 是 ui.chat.cancel 的入参：只中断 command_id 所指的当前在途轮次，不关闭对话。
// command_id 必须等于该对话的 last_command_id；该轮已结束或已被新的轮次替代时不发送任何取消。
type ChatCancelArgs struct {
	baseArgs
	ConversationRef string `json:"conversation_ref"`
	CommandID       string `json:"command_id"`
	// ExpectedBackendInstanceID 同 send；缺失或不符时不取消任何轮次。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	// SupportsDraftQuestion 同 ChatGetArgs；未声明时响应省略 DraftQuestion。
	SupportsDraftQuestion bool `json:"supports_draft_question,omitempty"`
	// GoalID 同 ChatGetArgs；仅当前视图接受。
	GoalID string `json:"goal_id,omitempty"`
}

// ChatCloseArgs 是 ui.chat.close 的入参；关闭该对话及其基础 Agent 进程。
type ChatCloseArgs struct {
	baseArgs
	ConversationRef string `json:"conversation_ref"`
	// ExpectedBackendInstanceID 同 send；缺失或不符时不关闭任何对话。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
}

// ChatAgentRef* 是受信任的基础聊天 Agent 引用；
// 会话、提议、命令与跨身份核对必须始终保留原始 agent_ref，绝不改写。
// 仅在对接正式 L2 执行档位时由 ChatAgentExecutionProfile 显式将 codex-acp 映射到 codex。
const (
	ChatAgentRefMcode    = "mcode"
	ChatAgentRefCodex    = "codex"
	ChatAgentRefCodexACP = "codex-acp"
	ChatAgentRefPi       = "pi"
	// ChatAgentRefL3Model 是 L3 独立通用推理模型的固定引用；与 L2 执行器明确独立，
	// 不可经 ChatAgentExecutionProfile 映射为 L2 执行档位。
	ChatAgentRefL3Model = "l3-model"
)

// ChatAgentExecutionProfile 将受信任的聊天 agent_ref 显式映射到对应的 L2 执行档位名称。
// 仅接受精确值：mcode -> mcode、codex -> codex、codex-acp -> codex、pi -> pi；
// 绝不扩大任意别名、不做大小写/空白/前缀模糊匹配，也不改写原聊天 agent_ref。
func ChatAgentExecutionProfile(agentRef string) (string, bool) {
	switch agentRef {
	case ChatAgentRefMcode:
		return ChatAgentRefMcode, true
	case ChatAgentRefCodex, ChatAgentRefCodexACP:
		return ChatAgentRefCodex, true
	case ChatAgentRefPi:
		return ChatAgentRefPi, true
	default:
		return "", false
	}
}

// ChatAgent 是一个登记的基础 Agent 及其当前可用状态，不含凭据或宿主路径。
type ChatAgent struct {
	Ref               string `json:"ref"`
	Label             string `json:"label"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	DefaultModel      string `json:"default_model"`
}

// ChatL3Mode* 是 Capabilities.Chat.L3.Mode 的公开模式取值。
const (
	ChatL3ModeDefault      = "default"
	ChatL3ModeIndependent  = "independent"
	ChatL3ModeFixedAdviser = "fixed_adviser"
	ChatL3ModeError        = "error"
)

// ChatL3Capability 是 Capabilities 中公开的 L3 配置摘要（不含凭据、令牌或宿主路径）。
type ChatL3Capability struct {
	Mode         string `json:"mode"`
	Source       string `json:"source,omitempty"`
	Model        string `json:"model,omitempty"`
	AdviserAgent string `json:"adviser_agent,omitempty"`
	Label        string `json:"label,omitempty"`
	Error        string `json:"error,omitempty"`
}

// ChatCapabilities 是 Capabilities 中的聊天能力。
type ChatCapabilities struct {
	GoalConversation *GoalConversationCapabilities `json:"goal_conversation,omitempty"`
	Agents           []ChatAgent                   `json:"agents"`
	L3               *ChatL3Capability             `json:"l3,omitempty"`
}

// ChatUsage 是最近一轮对话的耗时与 Token 用量摘要（仅当前视图返回）。
type ChatUsage struct {
	PromptTokens     int    `json:"prompt_tokens,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	TotalTokens      int    `json:"total_tokens,omitempty"`
	ElapsedMS        int64  `json:"elapsed_ms,omitempty"`
	Model            string `json:"model,omitempty"`
}

// ChatEntry 是对话转录中的一条记录；kind 取 user、assistant、status、error 或 detail。
// Detail 仅当前视图投影；旧视图按状态摘要兼容，绝不泄露英文原始日志。
type ChatEntry struct {
	CreatedAt      string           `json:"created_at,omitempty"` // 首次写入时的 UTC 时间。旧记录未知时省略。
	Seq            int              `json:"seq"`
	Kind           string           `json:"kind"`
	Text           string           `json:"text"`
	Detail         *ChatEntryDetail `json:"detail,omitempty"`
	PlanningAction string           `json:"planning_action,omitempty"`
}

// ChatEntryDetailKind 是独立详情块的类型。
const (
	ChatEntryDetailBoundary = "boundary"
	ChatEntryDetailModel    = "model"
)

// ChatEntryDetail 是正文之外可按需展开的中文事实详情：真实权限/隔离边界，或模型正文提及的换模。
// Summary 独立可读且保留敏感差异；Body 提供完整核对信息。模型详情只描述模型正文的自述，不代表真实路由。
type ChatEntryDetail struct {
	Kind           string              `json:"kind"`
	Level          string              `json:"level,omitempty"` // info | warning | danger
	Title          string              `json:"title"`
	Summary        string              `json:"summary"`
	Body           string              `json:"body"`
	RequestedModel string              `json:"requested_model,omitempty"`
	ServedModel    string              `json:"served_model,omitempty"`
	Boundary       *ChatBoundaryStatus `json:"boundary,omitempty"`
}

// ChatBoundaryStatus 是界面可见的真实边界事实；字段与对话核心一致，不含凭据或宿主路径。
type ChatBoundaryStatus struct {
	Level                string `json:"level"`
	OSSandboxVerified    bool   `json:"os_sandbox_verified"`
	OSSandboxBackend     string `json:"os_sandbox_backend,omitempty"`
	CLIToolBoundary      string `json:"cli_tool_boundary"`
	ProtocolPermRejected bool   `json:"protocol_perm_rejected"`
	EmptyWorkDir         bool   `json:"empty_work_dir"`
	RiskSummary          string `json:"risk_summary,omitempty"`
	RecommendIndependent bool   `json:"recommend_independent,omitempty"`
}

// BudgetQuote 是一次参考估算，不代表扣款。Known 为 false 时按未知价格处理并须确认，Amount 不作为报价；
// NeedsConfirmation 为 true 时不发送模型请求，确认后沿用原入参并填写 BudgetApproval。
type BudgetQuote struct {
	Model             string `json:"model"`
	Currency          string `json:"currency"`
	Reason            string `json:"reason"`
	ApprovalID        string `json:"approval_id"`
	InputTokens       int    `json:"input_tokens"`
	OutputTokens      int    `json:"output_tokens"`
	Amount            int64  `json:"amount"`
	Limit             int64  `json:"limit"`
	Known             bool   `json:"known"`
	NeedsConfirmation bool   `json:"needs_confirmation"`
}

// ChatActivityPhase 描述当前在途轮次的真实可观测阶段；工具执行与等待模型严格区分，绝不凭进程存活伪造推进。
const (
	ChatActivityStarting       = "starting"
	ChatActivityWaitingModel   = "waiting_model"
	ChatActivityReceivingModel = "receiving_model"
	ChatActivityRunningTool    = "running_tool"
	ChatActivityCancelling     = "cancelling"
)

// ChatActivityOp 描述受限工作循环中宿主执行的受限工具操作（结构化枚举，不依赖中文正文匹配）。
const (
	ChatActivityOpList  = "list"
	ChatActivityOpRead  = "read"
	ChatActivityOpWrite = "write"
)

// ChatActivityOutcome 描述最近一次结构化步骤动作的真实结果。
const (
	ChatActivityOutcomeOK            = "ok"
	ChatActivityOutcomeRejected      = "rejected"
	ChatActivityOutcomeInvalidOutput = "invalid_output"
)

// ChatActivityAction 是受限工作循环里最近一次可验证动作的结构化记录；只含枚举操作与相对路径，
// 绝不含文件正文、原始 JSON 协议、思维链或宿主路径。
type ChatActivityAction struct {
	Step    int    `json:"step,omitempty"`
	Op      string `json:"op,omitempty"`
	Target  string `json:"target,omitempty"`
	Outcome string `json:"outcome,omitempty"`
}

// ChatActivity 是当前在途轮次（普通对话或受限执行步骤）的可观测实时活动快照；
// 仅在 starting/responding 阶段由当前视图的 ui.chat.get/ui.chat.cancel 返回，终态必须为 nil。
// 不含思维链、模型原文、内部 JSON 协议、凭据或宿主路径，也不提供虚构百分比。
type ChatActivity struct {
	Phase            string              `json:"phase"`
	AgentRef         string              `json:"agent_ref,omitempty"`
	AgentName        string              `json:"agent_name,omitempty"`
	Step             int                 `json:"step,omitempty"`
	MaxSteps         int                 `json:"max_steps,omitempty"`
	ElapsedMS        int64               `json:"elapsed_ms"`
	SinceLastEventMS *int64              `json:"since_last_event_ms,omitempty"`
	ResponseBytes    int                 `json:"response_bytes"`
	ThinkingBytes    int                 `json:"thinking_bytes,omitempty"`
	ToolOp           string              `json:"tool_op,omitempty"`
	ToolTarget       string              `json:"tool_target,omitempty"`
	LastAction       *ChatActivityAction `json:"last_action,omitempty"`
}

// ChatOut 是 ui.chat.send、ui.chat.get 与 ui.chat.cancel 的输出：按 seq 排序的有界全量快照。
// stage 取 starting、responding、idle、cancelled、failed、closed；cancelled 表示本轮被用户中断且
// 基础 Agent 已确认停止，转录保留，可用同一 conversation_ref 继续下一轮。
// 仅首次预算提示返回 Budget；正常发送与确认后的成功响应均省略该字段。
// 仅当前视图在途轮次返回 Activity；旧视图与终态均省略该字段。
// 仅顾问提议模式的当前视图返回 GoalOffer；它只是只读提议，旧视图省略该字段，任何提议都不代表已开工。
// 仅顾问提议模式下且对端显式声明 supports_draft_question=true 的当前视图返回 DraftQuestion；
// 旧视图或未声明支持的客户端省略该字段并继续自然语言对话。
// 仅顾问提议模式的当前视图返回 ActionOffer；它是经后台核验前置条件与权限后的结构化受控动作只读提议，
// 供受信界面展示并提交 ui.interaction.propose，绝不代表自动批准、授权或执行；旧视图省略该字段。
type ChatOut struct {
	Profession   *ProfessionVersion `json:"profession,omitempty"`
	GoalRouteRef string             `json:"goal_route_ref,omitempty"`
	Base
	ConversationRef string           `json:"conversation_ref,omitempty"`
	AgentRef        string           `json:"agent_ref,omitempty"`
	Stage           string           `json:"stage,omitempty"`
	LastCommandID   string           `json:"last_command_id,omitempty"`
	WorkOfferID     string           `json:"work_offer_id,omitempty"`
	Entries         []ChatEntry      `json:"entries,omitempty"`
	Error           string           `json:"error,omitempty"`
	Budget          *BudgetQuote     `json:"budget,omitempty"`
	Activity        *ChatActivity    `json:"activity,omitempty"`
	Usage           *ChatUsage       `json:"usage,omitempty"`
	GoalOffer       *ChatGoalOffer   `json:"goal_offer,omitempty"`
	DraftQuestion   *BoardQuestion   `json:"draft_question,omitempty"`
	ActionOffer     *ChatActionOffer `json:"action_offer,omitempty"`
}

// ChatCloseOut 是 ui.chat.close 的输出。
type ChatCloseOut struct {
	Base
	ConversationRef string `json:"conversation_ref"`
	Status          string `json:"status"`
}
