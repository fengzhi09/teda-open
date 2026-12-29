package tui

import (
	"context"
	"errors"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// GoalHost 是 cmd 层提供给默认对话界面的正式目标宿主接口。
// Plan 只读核实顾问提议；Start 仅在用户审阅后明确自然语言确认时调用。
// 实际 HTTP 路由与本机执行服务准备均由 cmd 负责，TUI 不直接接触宿主路径或凭据。
type GoalHost interface {
	// Plan 只读调用后台预览并整理当前方案、套件、档位模型、工程、验收与缺口；
	// 不得创建持久目标、启动执行服务或产生副作用。
	Plan(ctx context.Context, offer uiprotocol.ChatGoalOffer) (GoalPlan, error)
	// Start 在用户明确确认后创建/核对持久目标并启动执行；
	// commandID 是运行命令幂等编号，断线重连与核对重放必须复用同一编号。
	Start(ctx context.Context, plan GoalPlan, commandID string) (GoalStarted, error)
}

// GoalExecutionCandidate 描述宿主核验通过、可供首次选择的一个非秘密执行模型候选。
type GoalExecutionCandidate struct {
	Provider        string
	ProviderLabel   string
	Model           string
	ModelLabel      string
	Destination     string
	CredentialStamp string
	MatchesDefault  bool
}

// GoalExecutionChoice 描述未登记工程首次 mcode 执行、无既有偏好且当前内置默认模型
// 不能直接隔离委派时，宿主随只读预览返回的非秘密候选快照与影响说明。
type GoalExecutionChoice struct {
	Agent        string
	DefaultModel string
	DefaultName  string
	ConfigDigest string
	Impact       string
	Candidates   []GoalExecutionCandidate
}

// GoalExecutionChoiceSelection 是人工明确回复“执行模型选 <provider>/<model>”后，
// 提交给宿主的受绑定首次执行模型选择请求。
type GoalExecutionChoiceSelection struct {
	ConversationRef string
	AgentRef        string
	OfferID         string
	CommandID       string
	PlanDigest      string
	ConfigDigest    string
	Provider        string
	Model           string
	CredentialStamp string
}

// GoalExecutionChooser 是 GoalHost 的可选扩展接口：
// 仅在人工明确选择后由宿主核验原会话、提议、候选与实时配置并原子落盘私有偏好，
// 随后自动重核原方案并返回更新后的 GoalPlan（仍需用户单独确认开工）。
type GoalExecutionChooser interface {
	ChooseExecutionModel(ctx context.Context, offer uiprotocol.ChatGoalOffer, selection GoalExecutionChoiceSelection) (GoalPlan, error)
}

// GoalExecutionAgentChooser 是 GoalHost 的可选扩展接口：
// 当 L3 由独立通用推理模型（l3-model）担任顾问时，用于独立选择 L2 编程执行器（mcode / codex / pi），
// 绝不把 L3 独立模型映射或偷改为 L2 执行器，也不改写原会话与提议的 L3 agent_ref / conversation_ref。
type GoalExecutionAgentChooser interface {
	SelectExecutionAgent(agent string) error
	SelectedExecutionAgent() string
}

// GoalPlan 是 GoalHost.Plan 返回的只读核实结果，用于在当前对话中原地展示并等待用户确认或继续修订。
type GoalPlan struct {
	Offer           uiprotocol.ChatGoalOffer
	Preview         uiprotocol.GoalsPreviewOut
	StartArgs       uiprotocol.GoalsStartArgs
	PlanDigest      string
	Summary         []string
	Gaps            []string
	Ready           bool
	ExecutionChoice *GoalExecutionChoice
}

// GoalStarted 是 GoalHost.Start 成功后的真实返回。
// 当目标执行位于新的或刚准备好的后台服务时，Client 与 Caps 提供后续轮询与审批使用的实例，
// 与原顾问对话客户端严格分离、不得混用。
type GoalStarted struct {
	Client *uiclient.Client
	Caps   uiprotocol.CapabilitiesOut
	Result uiprotocol.GoalsStartOut
}

// ActionOfferServiceBinding 描述宿主核实并返回的正式受管/工作区服务实例，
// 供主对话受控动作（BU/CU）建立持久目标、授权、提案与审批复用，绝不混用旧实例或只读预览实例。
type ActionOfferServiceBinding struct {
	Client *uiclient.Client
	Caps   uiprotocol.CapabilitiesOut
}

// ActionOfferGoalCreated 描述空工程经正式/受管服务与 ui.board.apply
// 持久化建立议题与目标的结果（无需绑定 coding 或预置演示客服，也不要求 Docker 或 L2 资料）。
type ActionOfferGoalCreated struct {
	Client       *uiclient.Client
	Caps         uiprotocol.CapabilitiesOut
	TopicID      string
	GoalID       string
	GoalRevision uint64
	GoalTitle    string
	WorkspaceID  string
	Replayed     bool
}

// ActionOfferProposalResult 描述经正式服务复核未漂移后提交真实 ui.interaction.propose 的结果；
// 提案仅进入 pending 待单次审批，绝不自动批准或直接执行。
type ActionOfferProposalResult struct {
	Client       *uiclient.Client
	Caps         uiprotocol.CapabilitiesOut
	Proposal     uiprotocol.InteractionProposal
	GoalID       string
	GoalRevision uint64
	WorkspaceID  string
	Replayed     bool
}

// ActionOfferHost 是 GoalHost 的可选扩展接口：
// 负责在主对话受控动作（BU/CU）流程中桥接正式后台实例、核验动作提议修订未漂移、
// 在空工程经 ui.board.apply 创建持久 Topic+Goal，以及确认提交真实 ui.interaction.propose。
type ActionOfferHost interface {
	ResolveActionService(ctx context.Context) (ActionOfferServiceBinding, error)
	CreateActionGoal(ctx context.Context, offer uiprotocol.ChatActionOffer, commandID string) (ActionOfferGoalCreated, error)
	ProposeAction(ctx context.Context, offer uiprotocol.ChatActionOffer, commandID string) (ActionOfferProposalResult, error)
}

// RunChatWithGoals 启动支持正式顾问提议到持久目标主线的默认自然语言对话界面。
// 保留 RunChat 以兼容不传入 GoalHost 的调用方；host 为 nil 时退化为普通对话行为。
func RunChatWithGoals(client *uiclient.Client, caps uiprotocol.CapabilitiesOut, host GoalHost) error {
	if client == nil {
		return errors.New("缺少后台客户端")
	}
	m := newChatModelWithGoals(client, caps, host)
	defer func() { m.cancelAll(); m.chat.owned.shutdown() }()
	_, err := tea.NewProgram(m).Run()
	return err
}
