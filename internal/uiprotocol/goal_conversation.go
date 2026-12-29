package uiprotocol

const (
	FuncGoalConversationSend = "ui.goals.conversation.send"
	FuncGoalConversationGet  = "ui.goals.conversation.get"
)

type GoalConversationCapabilities struct {
	AgentRefs []string `json:"agent_refs"`
}

const GoalConversationTextMaxBytes = 8192

type GoalConversationSendArgs struct {
	baseArgs
	ExpectedWorkspaceID       string    `json:"expected_workspace_id,omitempty"`
	ExpectedBackendInstanceID string    `json:"expected_backend_instance_id"`
	GoalID                    string    `json:"goal_id"`
	GoalRevision              uint64    `json:"goal_revision"`
	AgentRef                  string    `json:"agent_ref"`
	CommandID                 string    `json:"command_id"`
	Text                      string    `json:"text"`
	BudgetApproval            string    `json:"budget_approval,omitempty"`
	ContextCommandIDs         *[]string `json:"context_command_ids,omitempty"`
	// L3 多 Bot 会议流与动态上下文纠偏扩展字段（均为可选，向后兼容）。
	TopicID            string   `json:"topic_id,omitempty"`
	TopicTitle         string   `json:"topic_title,omitempty"`
	TargetAgentRef     string   `json:"target_agent_ref,omitempty"`
	PinContextRefs     []string `json:"pin_context_refs,omitempty"`
	ExcludeContextRefs []string `json:"exclude_context_refs,omitempty"`
}

type GoalConversationGetArgs struct {
	baseArgs
	ExpectedWorkspaceID       string `json:"expected_workspace_id,omitempty"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	GoalID                    string `json:"goal_id"`
	AgentRef                  string `json:"agent_ref"`
	CommandID                 string `json:"command_id,omitempty"`
	TopicID                   string `json:"topic_id,omitempty"`
	AfterSequence             uint64 `json:"after_sequence,omitempty"`
	Limit                     int    `json:"limit,omitempty"`
}

type GoalConversationSource struct {
	Kind     string `json:"kind"`
	Source   string `json:"source"`
	Ref      string `json:"ref"`
	Revision uint64 `json:"revision"`
	Reason   string `json:"reason"`
}

// GoalConversationExcludedSource 记录被动态上下文引擎裁剪或隔离排除的来源及原因，供前端解释与纠偏。
type GoalConversationExcludedSource struct {
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Ref    string `json:"ref"`
	Reason string `json:"reason"`
}

// GoalConversationCrossTopicRef 表示跨议题插话的原位引文指针（正文归档至目标议题，不污染当前议题上下文）。
type GoalConversationCrossTopicRef struct {
	TargetTopicID            string `json:"target_topic_id"`
	TargetTopicTitle         string `json:"target_topic_title"`
	TargetTurnSeq            uint64 `json:"target_turn_seq,omitempty"`
	IsolatedFromCurrentTopic bool   `json:"isolated_from_current_topic"`
}

// GoalConversationCompressedCard 是动态上下文引擎将一段 L2/L1 执行流压缩整理成的 L3 任务记录卡。
type GoalConversationCompressedCard struct {
	TaskID           string `json:"task_id"`
	RunID            string `json:"run_id"`
	BotRef           string `json:"bot_ref"`
	BotName          string `json:"bot_name,omitempty"`
	Status           string `json:"status"`
	DurationMS       int64  `json:"duration_ms,omitempty"`
	CommandCount     int    `json:"command_count,omitempty"`
	Summary          string `json:"summary"`
	AnchorEventSeq   uint64 `json:"anchor_event_seq,omitempty"`
	ArtifactCount    int    `json:"artifact_count,omitempty"`
	ChangedFileCount int    `json:"changed_file_count,omitempty"`
}

type GoalConversationRun struct {
	RunID            string `json:"run_id"`
	GuestBootID      string `json:"guest_boot_id,omitempty"`
	ModelCalls       int    `json:"model_calls"`
	BoundaryVerified bool   `json:"boundary_verified"`
	StopConfirmed    bool   `json:"stop_confirmed"`
}
type GoalConversationTurn struct {
	InputAt         string                           `json:"input_at,omitempty"`
	ReplyAt         string                           `json:"reply_at,omitempty"`
	Sequence        uint64                           `json:"sequence"`
	CommandID       string                           `json:"command_id"`
	Status          string                           `json:"status"`
	GoalRevision    uint64                           `json:"goal_revision"`
	Input           string                           `json:"input,omitempty"`
	Reply           string                           `json:"reply,omitempty"`
	ContextSources  []GoalConversationSource         `json:"context_sources,omitempty"`
	ExcludedSources []GoalConversationExcludedSource `json:"excluded_sources,omitempty"`
	Run             *GoalConversationRun             `json:"run,omitempty"`
	GoalOffer       *ChatGoalOffer                   `json:"goal_offer,omitempty"`
	// L3 多 Bot 会议流、话题折叠、跨议题引文与压缩记录卡扩展字段（可选，向后兼容）。
	TopicID        string                          `json:"topic_id,omitempty"`
	TopicTitle     string                          `json:"topic_title,omitempty"`
	SenderKind     string                          `json:"sender_kind,omitempty"`
	FromAgentRef   string                          `json:"from_agent_ref,omitempty"`
	ToAgentRef     string                          `json:"to_agent_ref,omitempty"`
	CrossTopicRef  *GoalConversationCrossTopicRef  `json:"cross_topic_ref,omitempty"`
	CompressedCard *GoalConversationCompressedCard `json:"compressed_card,omitempty"`
}

type GoalConversationOut struct {
	Base
	GoalID      string                 `json:"goal_id"`
	WorkspaceID string                 `json:"workspace_id"`
	AgentRef    string                 `json:"agent_ref"`
	Turns       []GoalConversationTurn `json:"turns"`
	Budget      *BudgetQuote           `json:"budget,omitempty"`
}
