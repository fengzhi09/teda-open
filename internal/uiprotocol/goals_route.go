package uiprotocol

const (
	FuncGoalsRoute        = "ui.goals.route"
	FuncGoalsRouteState   = "ui.goals.route.state"
	ProjectRouteRefHeader = "X-TEDA-Route-Ref"

	GoalRouteNew      = "new"
	GoalRouteExisting = "existing"
	GoalRouteAskUser  = "ask_user"
)

type GoalsRouteArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id"`
	CommandID                 string `json:"command_id"`
	Text                      string `json:"text"`
	AgentRef                  string `json:"agent_ref"`
	RouteWindowID             string `json:"route_window_id"`
	GoalID                    string `json:"goal_id,omitempty"`
	GoalRevision              uint64 `json:"goal_revision,omitempty"`
	// NewGoal 只接受用户显式选择的新目标，不参与自动判断或已有目标续接。
	NewGoal    bool   `json:"new_goal,omitempty"`
	QuestionID string `json:"question_id,omitempty"`
	OptionID   string `json:"option_id,omitempty"`
	AnswerText string `json:"answer_text,omitempty"`
	// Send 是 ui.goals.route.state 的窄发送状态查询信息；只核对原路由记录与原交谈绑定，不携带正文或授权。
	Send *GoalRouteSendQuery `json:"send,omitempty"`
}

// GoalRouteSendQuery 只提供核对原路由记录与最终目标所需的绑定事实。
type GoalRouteSendQuery struct {
	FinalGoalID       string `json:"final_goal_id"`
	FinalGoalRevision uint64 `json:"final_goal_revision"`
	ConversationRef   string `json:"conversation_ref,omitempty"`
	// GoalRouteRef 由宿主用冻结原发送内部核验，必须等于锁中原路由回执；不回传浏览器。
	GoalRouteRef string `json:"goal_route_ref"`
}

const (
	GoalRouteSendUnknown   = "unknown"
	GoalRouteSendAccepted  = "accepted"
	GoalRouteSendRetryable = "retryable"
)

// GoalRouteSendOut 只投影短期只读的命令与目标受理/待核对状态，不回传正文、授权引用或重复发起能力。
type GoalRouteSendOut struct {
	Status       string `json:"status"`
	CommandID    string `json:"command_id,omitempty"`
	GoalID       string `json:"goal_id,omitempty"`
	GoalRevision uint64 `json:"goal_revision,omitempty"`
	Retryable    bool   `json:"retryable,omitempty"`
}

type GoalRouteOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// GoalsRouteStateOut 只投影仍待补答的问题，不携带任何路由授权引用。
type GoalsRouteStateOut struct {
	Base
	WorkspaceID string            `json:"workspace_id"`
	CommandID   string            `json:"command_id"`
	Pending     bool              `json:"pending"`
	Accepted    bool              `json:"accepted,omitempty"`
	Action      string            `json:"action,omitempty"`
	QuestionID  string            `json:"question_id,omitempty"`
	Prompt      string            `json:"prompt,omitempty"`
	Options     []GoalRouteOption `json:"options,omitempty"`
	Send        *GoalRouteSendOut `json:"send,omitempty"`
}

type GoalsRouteOut struct {
	Base
	WorkspaceID  string            `json:"workspace_id"`
	CommandID    string            `json:"command_id"`
	Action       string            `json:"action"`
	GoalID       string            `json:"goal_id,omitempty"`
	GoalRevision uint64            `json:"goal_revision,omitempty"`
	GoalRouteRef string            `json:"goal_route_ref,omitempty"`
	QuestionID   string            `json:"question_id,omitempty"`
	Prompt       string            `json:"prompt,omitempty"`
	Options      []GoalRouteOption `json:"options,omitempty"`
}
