package uiprotocol

import "time"

// 议题与目标看板函数名。
const (
	FuncBoardGet   = "ui.board.get"
	FuncBoardApply = "ui.board.apply"
)

// ui.board.apply 允许的受限动作集合。
// 严禁通过本接口发起凭据提问、人工审批、外部调用或伪造交付物。
const (
	BoardActionCreateTopic    = "create_topic"
	BoardActionUpdateTopic    = "update_topic"
	BoardActionCreateGoal     = "create_goal"
	BoardActionDeleteGoal     = "delete_goal"
	BoardActionRestoreGoal    = "restore_goal"
	BoardActionUpdateGoal     = "update_goal"
	BoardActionAppendGoal     = "append_goal"
	BoardActionPauseGoal      = "pause_goal"
	BoardActionResumeGoal     = "resume_goal"
	BoardActionCancelGoal     = "cancel_goal"
	BoardActionSelectSuite    = "select_suite"
	BoardActionAskQuestion    = "ask_question"
	BoardActionAnswerQuestion = "answer_question"
	BoardActionCancelQuestion = "cancel_question"
	BoardActionStartWork      = "start_work"
	BoardActionReopenGoal     = "reopen_goal"
	BoardActionVerifyDelivery = "verify_delivery"
	BoardActionAcceptDelivery = "accept_delivery"
	BoardActionReturnDelivery = "return_delivery"
)

const BoardActionEnsureMaintenance = "ensure_maintenance"

// 0.5 预置套件标识与修订。
const (
	SuiteCodingID           = "teda/coding"
	SuiteCodingRevision     = "1"
	SuiteCustomerServiceID  = "teda/customer-service"
	SuiteCustomerServiceRev = "2"
)

// BoardTrustedSecretHostCapabilities 描述本机受信凭据宿主通道的脱敏状态摘要，
// 绝不暴露内部 sink_id、管道路径、文件描述符、进程标识或任何凭据明文。
type BoardTrustedSecretHostCapabilities struct {
	Enabled         bool     `json:"enabled"`
	Connected       bool     `json:"connected"`
	ReceiverService string   `json:"receiver_service,omitempty"`
	AllowedKinds    []string `json:"allowed_kinds,omitempty"`
	MaxTTLSeconds   int      `json:"max_ttl_seconds,omitempty"`
	WebHandoffOnly  bool     `json:"web_handoff_only,omitempty"`
}

// BoardCapabilities 描述议题目标看板能力。
type BoardCapabilities struct {
	Available         bool                                `json:"available"`
	Reason            string                              `json:"reason,omitempty"`
	Suites            []BoardSuiteInfo                    `json:"suites"`
	TrustedSecretHost *BoardTrustedSecretHostCapabilities `json:"trusted_secret_host,omitempty"`
}

// BoardSuiteInfo 描述可查看和选用的预置套件摘要。
type BoardSuiteInfo struct {
	SuiteID       string   `json:"suite_id"`
	SuiteRevision string   `json:"suite_revision"`
	Name          string   `json:"name"`
	Mode          string   `json:"mode"`
	Summary       string   `json:"summary"`
	StatusLabel   string   `json:"status_label"`
	ArtifactType  string   `json:"artifact_type,omitempty"`
	Effects       []string `json:"effects,omitempty"`
}

// BoardDocsQuery 描述目标绑定套件后的受控只读资料查询或正文精读请求。
type BoardDocsQuery struct {
	GoalRevision uint64 `json:"goal_revision,omitempty"`
	Query        string `json:"query,omitempty"`
	Ref          string `json:"ref,omitempty"`
}

// BoardDocItem 描述单条受控可查看的目标套件资料摘要。
type BoardDocItem struct {
	Ref    string `json:"ref,omitempty"`
	Title  string `json:"title,omitempty"`
	Source string `json:"source,omitempty"`
	Digest string `json:"digest,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// BoardDocsResult 描述受控资料列举或单条正文精读结果。
type BoardDocsResult struct {
	Items []BoardDocItem `json:"items,omitempty"`
	Body  string         `json:"body,omitempty"`
}

// BoardDimensions 描述目标维度纠正（交付物、意图、阶段与对象），仅人工显式确认后才随套件绑定持久化。
type BoardDimensions struct {
	Deliverable  string `json:"deliverable,omitempty"`
	Intent       string `json:"intent,omitempty"`
	Stage        string `json:"stage,omitempty"`
	DomainObject string `json:"domain_object,omitempty"`
}

// BoardGetArgs 是 ui.board.get 的入参。
type BoardGetArgs struct {
	Base
	TopicID       string           `json:"topic_id,omitempty"`
	GoalID        string           `json:"goal_id,omitempty"`
	Trash         bool             `json:"trash,omitempty"`
	CheckRemoval  bool             `json:"check_removal,omitempty"`
	IncludeClosed bool             `json:"include_closed,omitempty"`
	SuggestSuites bool             `json:"suggest_suites,omitempty"`
	Deliverable   string           `json:"deliverable,omitempty"`
	Intent        string           `json:"intent,omitempty"`
	Dimensions    *BoardDimensions `json:"dimensions,omitempty"`
	Docs          *BoardDocsQuery  `json:"docs,omitempty"`
}

// BoardOption 是单选/多选待答问题的候选项。
type BoardOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Exclusive   bool   `json:"exclusive,omitempty"`
}

// BoardScoreSpec 是评分题量表说明。
type BoardScoreSpec struct {
	Min             float64           `json:"min"`
	Max             float64           `json:"max"`
	Step            float64           `json:"step"`
	AllowSkip       bool              `json:"allow_skip,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	DeliveryID      string            `json:"delivery_id,omitempty"`
	DeliveryVersion int               `json:"delivery_version,omitempty"`
}

// SecretDeliveryState* 是凭据题公开 DTO 中的脱敏交付态枚举，绝不含明文。
const (
	SecretDeliveryStateUncertain = "uncertain"
	SecretDeliveryStateDelivered = "delivered"
)

// BoardSecretMeta 是凭据题的受信展示信息，绝不含任何密钥值。
type BoardSecretMeta struct {
	Kind            string     `json:"kind"`
	ReceiverService string     `json:"receiver_service"`
	Purpose         string     `json:"purpose"`
	TTLSeconds      int        `json:"ttl_seconds"`
	DeliveryState   string     `json:"delivery_state,omitempty"`
	DeliveryID      string     `json:"delivery_id,omitempty"`
	AttemptedAt     *time.Time `json:"attempted_at,omitempty"`
}

// BoardApplyArgs 是 ui.board.apply 的受限入参。
type BoardApplyArgs struct {
	SaveAsDraft           bool                  `json:"save_as_draft,omitempty"`
	ConfirmRequiredChecks bool                  `json:"confirm_required_checks,omitempty"`
	RequiredChecks        *[]BoardRequiredCheck `json:"required_checks,omitempty"`
	Base
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	CommandID                 string `json:"command_id"`
	Action                    string `json:"action"`
	Confirmed                 bool   `json:"confirmed,omitempty"`

	TopicID          string   `json:"topic_id,omitempty"`
	GoalID           string   `json:"goal_id,omitempty"`
	ExpectedRevision uint64   `json:"expected_revision,omitempty"`
	Title            string   `json:"title,omitempty"`
	Summary          string   `json:"summary,omitempty"`
	Objective        string   `json:"objective,omitempty"`
	Constraints      []string `json:"constraints,omitempty"`
	Acceptance       []string `json:"acceptance,omitempty"`
	Note             string   `json:"note,omitempty"`
	Reason           string   `json:"reason,omitempty"`

	SuiteID       string           `json:"suite_id,omitempty"`
	SuiteRevision string           `json:"suite_revision,omitempty"`
	Dimensions    *BoardDimensions `json:"dimensions,omitempty"`

	QuestionID       string          `json:"question_id,omitempty"`
	QuestionRevision uint64          `json:"question_revision,omitempty"`
	QuestionKind     string          `json:"question_kind,omitempty"`
	Prompt           string          `json:"prompt,omitempty"`
	Options          []BoardOption   `json:"options,omitempty"`
	AllowCustom      bool            `json:"allow_custom,omitempty"`
	AllowEmpty       bool            `json:"allow_empty,omitempty"`
	MinSelect        int             `json:"min_select,omitempty"`
	MaxSelect        int             `json:"max_select,omitempty"`
	MinLength        int             `json:"min_length,omitempty"`
	MaxLength        int             `json:"max_length,omitempty"`
	Purpose          string          `json:"purpose,omitempty"`
	ScoreSpec        *BoardScoreSpec `json:"score_spec,omitempty"`

	SelectedIDs  []string `json:"selected_ids,omitempty"`
	UseCustom    bool     `json:"use_custom,omitempty"`
	CustomText   string   `json:"custom_text,omitempty"`
	Text         string   `json:"text,omitempty"`
	Skipped      bool     `json:"skipped,omitempty"`
	ScoreValue   *float64 `json:"score_value,omitempty"`
	ScoreComment string   `json:"score_comment,omitempty"`
	SecretValue  string   `json:"secret_value,omitempty"`
	Canceled     bool     `json:"canceled,omitempty"`

	WorkKind    string               `json:"work_kind,omitempty"`
	Maintenance *GoalMaintenanceArgs `json:"maintenance,omitempty"`

	// Presales 为可选的结构化顾客条件（仅用于客服套件的 start_work / answer_question / reopen_goal）。
	Presales *PresalesDemandArgs `json:"presales,omitempty"`
	// ContinuePresales 仅用于 answer_question：回答客服澄清题后在同一原目标原地续跑；评分题或取消绝不触发重跑或外发。
	ContinuePresales bool `json:"continue_presales,omitempty"`
	// ReplaceConstraints 与 WithdrawActiveDraft 仅用于 reopen_goal。
	ReplaceConstraints  bool `json:"replace_constraints,omitempty"`
	WithdrawActiveDraft bool `json:"withdraw_active_draft,omitempty"`
	// DeliveryID 指定待复核的交付。verify_delivery 可省略此字段以核对最新客服草稿。
	DeliveryID      string `json:"delivery_id,omitempty"`
	DeliveryVersion int    `json:"delivery_version,omitempty"`
	ReviewDigest    string `json:"review_digest,omitempty"`
	CheckedCriteria []int  `json:"checked_criteria,omitempty"`
}

// BoardSummary 是看板顶部精简汇总。
type BoardSummary struct {
	TopicCount           int    `json:"topic_count"`
	GoalCount            int    `json:"goal_count"`
	ActiveGoalCount      int    `json:"active_goal_count"`
	PendingQuestionCount int    `json:"pending_question_count"`
	DeliveryCount        int    `json:"delivery_count"`
	HeldSuites           int    `json:"held_suites"`
	SuccessfulCalls      int    `json:"successful_calls"`
	SuiteUsageSource     string `json:"suite_usage_source,omitempty"`
}

// BoardTopic 是中文友好的议题投影。
type BoardTopic struct {
	ID        string    `json:"id"`
	Revision  uint64    `json:"revision"`
	Title     string    `json:"title"`
	Summary   string    `json:"summary,omitempty"`
	GoalCount int       `json:"goal_count"`
	UpdatedAt time.Time `json:"updated_at"`
}

// BoardSuiteBinding 是目标当前选用的套件投影。
type BoardSuiteBinding struct {
	SuiteID         string           `json:"suite_id"`
	SuiteRevision   string           `json:"suite_revision"`
	Name            string           `json:"name,omitempty"`
	Mode            string           `json:"mode,omitempty"`
	Dimensions      *BoardDimensions `json:"dimensions,omitempty"`
	SelectionReason string           `json:"selection_reason,omitempty"`
}

// BoardQuestion 是目标当前待答问题投影。
type BoardQuestion struct {
	ID               string           `json:"id"`
	GoalID           string           `json:"goal_id"`
	GoalRevision     uint64           `json:"goal_revision"`
	QuestionRevision uint64           `json:"question_revision"`
	Kind             string           `json:"kind"`
	KindLabel        string           `json:"kind_label"`
	Prompt           string           `json:"prompt"`
	Options          []BoardOption    `json:"options,omitempty"`
	AllowCustom      bool             `json:"allow_custom,omitempty"`
	AllowEmpty       bool             `json:"allow_empty,omitempty"`
	MinSelect        int              `json:"min_select,omitempty"`
	MaxSelect        int              `json:"max_select,omitempty"`
	MinLength        int              `json:"min_length,omitempty"`
	MaxLength        int              `json:"max_length,omitempty"`
	Purpose          string           `json:"purpose,omitempty"`
	Score            *BoardScoreSpec  `json:"score,omitempty"`
	Secret           *BoardSecretMeta `json:"secret,omitempty"`
	Status           string           `json:"status"`
	ExpiresAt        *time.Time       `json:"expires_at,omitempty"`
	PlanWait         *GoalPlanWait    `json:"plan_wait,omitempty"`
	ConsumedAt       *time.Time       `json:"consumed_at,omitempty"`
	ResumedAt        *time.Time       `json:"resumed_at,omitempty"`
}

// BoardEvidenceItem 是交付物附带的内部依据条目，与对客草稿分开展示。
type BoardEvidenceItem struct {
	Source   string `json:"source"`
	RefID    string `json:"ref_id,omitempty"`
	Revision string `json:"revision,omitempty"`
	Snippet  string `json:"snippet,omitempty"`
	Verified bool   `json:"verified"`
	Note     string `json:"note,omitempty"`
}

// BoardDelivery 是版本化交付物精简投影，不暴露宿主机文件路径。
type BoardDelivery struct {
	ID              string              `json:"id"`
	Version         int                 `json:"version"`
	Kind            string              `json:"kind"`
	Status          string              `json:"status"`
	StatusLabel     string              `json:"status_label"`
	RunID           string              `json:"run_id,omitempty"`
	TaskID          string              `json:"task_id,omitempty"`
	SourceRevision  string              `json:"source_revision,omitempty"`
	SourceDigest    string              `json:"source_digest,omitempty"`
	Summary         string              `json:"summary,omitempty"`
	Draft           string              `json:"draft,omitempty"`
	EvidenceCount   int                 `json:"evidence_count"`
	Evidence        []BoardEvidenceItem `json:"evidence,omitempty"`
	PendingChecks   []string            `json:"pending_checks,omitempty"`
	Conflicts       []string            `json:"conflicts,omitempty"`
	QuoteItems      []PresalesQuoteItem `json:"quote_items,omitempty"`
	SourceNote      string              `json:"source_note,omitempty"`
	WithdrawnReason string              `json:"withdrawn_reason,omitempty"`
	CreatedAt       time.Time           `json:"created_at"`

	InteractiveResource *InteractiveResourceRef `json:"interactive_resource,omitempty"`

	Review *BoardDeliveryReview `json:"review,omitempty"`
}

// BoardScore 是按产物版本记录的评分投影。
type BoardScore struct {
	ID              string    `json:"id"`
	DeliveryID      string    `json:"delivery_id,omitempty"`
	DeliveryVersion int       `json:"delivery_version,omitempty"`
	RaterKind       string    `json:"rater_kind"`
	RaterLabel      string    `json:"rater_label"`
	Skipped         bool      `json:"skipped"`
	Value           *float64  `json:"value,omitempty"`
	ScaleLabel      string    `json:"scale_label,omitempty"`
	Comment         string    `json:"comment,omitempty"`
	RecordedAt      time.Time `json:"recorded_at"`
}

// BoardRun 是目标内执行或复核运行的精简摘要。
type BoardRun struct {
	RunID         string     `json:"run_id"`
	TaskID        string     `json:"task_id,omitempty"`
	InvocationID  string     `json:"invocation_id,omitempty"`
	Agent         string     `json:"agent,omitempty"`
	Kind          string     `json:"kind,omitempty"`
	Status        string     `json:"status"`
	SuiteID       string     `json:"suite_id,omitempty"`
	SuiteRevision string     `json:"suite_revision,omitempty"`
	Summary       string     `json:"summary,omitempty"`
	StartedAt     time.Time  `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
}

// BoardTaskApprovalRef 是目标当前待批准权限的精简引用，无需先查任务详情即可定位审批。
type BoardTaskApprovalRef struct {
	Run           string `json:"run"`
	GrantEpoch    uint64 `json:"grant_epoch"`
	PermissionRef string `json:"permission_ref"`
	Purpose       string `json:"purpose,omitempty"`
	TaskRevision  uint64 `json:"task_revision"`
}

// BoardTaskRef 是目标当前有效任务关联的实时投影。
type BoardTaskRef struct {
	TaskID          string                  `json:"task_id"`
	RunID           string                  `json:"run_id,omitempty"`
	Agent           string                  `json:"agent,omitempty"`
	GoalRevision    uint64                  `json:"goal_revision"`
	SpecRevision    uint64                  `json:"spec_revision,omitempty"`
	SuiteID         string                  `json:"suite_id,omitempty"`
	SuiteRevision   string                  `json:"suite_revision,omitempty"`
	Stage           string                  `json:"stage,omitempty"`
	Status          string                  `json:"status"`
	StatusLabel     string                  `json:"status_label"`
	Summary         string                  `json:"summary,omitempty"`
	ReconcileReason string                  `json:"reconcile_reason,omitempty"`
	PendingApproval *BoardTaskApprovalRef   `json:"pending_approval,omitempty"`
	SubagentSummary *TaskSubagentSummaryOut `json:"subagent_summary,omitempty"`
	LinkedAt        time.Time               `json:"linked_at"`
	UpdatedAt       *time.Time              `json:"updated_at,omitempty"`
}

// BoardGoal 是中文友好的目标投影。
type BoardGoal struct {
	ID              string                    `json:"id"`
	TopicID         string                    `json:"topic_id"`
	Revision        uint64                    `json:"revision"`
	SpecRevision    uint64                    `json:"spec_revision"`
	Title           string                    `json:"title"`
	Objective       string                    `json:"objective,omitempty"`
	Status          string                    `json:"status"`
	StatusLabel     string                    `json:"status_label"`
	StatusReason    string                    `json:"status_reason,omitempty"`
	Suite           *BoardSuiteBinding        `json:"suite,omitempty"`
	Constraints     []string                  `json:"constraints,omitempty"`
	Acceptance      []string                  `json:"acceptance,omitempty"`
	Notes           []string                  `json:"notes,omitempty"`
	PendingQuestion *BoardQuestion            `json:"pending_question,omitempty"`
	PlanQuestion    *BoardQuestion            `json:"plan_question,omitempty"`
	CurrentTask     *BoardTaskRef             `json:"current_task,omitempty"`
	PresalesDemand  *PresalesDemandOut        `json:"presales_demand,omitempty"`
	PresalesCheck   *PresalesDeliveryCheckOut `json:"presales_check,omitempty"`
	Deliveries      []BoardDelivery           `json:"deliveries,omitempty"`
	Scores          []BoardScore              `json:"scores,omitempty"`
	Runs            []BoardRun                `json:"runs,omitempty"`
	UpdatedAt       time.Time                 `json:"updated_at"`

	RequiredCheckHistory []BoardRequiredCheckRevision `json:"required_check_history,omitempty"`
	RequiredChecks       []BoardRequiredCheck         `json:"required_checks,omitempty"`
}

// BoardReceipt 是 ui.board.apply 的幂等命令回执。
type BoardReceipt struct {
	CommandID string `json:"command_id"`
	Operation string `json:"operation"`
	TargetID  string `json:"target_id,omitempty"`
	ResultID  string `json:"result_id,omitempty"`
	Revision  uint64 `json:"revision,omitempty"`
	Replayed  bool   `json:"replayed"`
	Summary   string `json:"summary,omitempty"`
}

// SuiteCandidate 描述面向用户的单条可解释套件候选。
type SuiteCandidate struct {
	SuiteID       string   `json:"suite_id"`
	SuiteRevision string   `json:"suite_revision,omitempty"`
	Name          string   `json:"name,omitempty"`
	Sources       []string `json:"sources,omitempty"`
	MatchLevel    string   `json:"match_level,omitempty"`
	Reason        string   `json:"reason"`
}

// SuiteSuggestion 描述目标的只读套件推荐结果，不改变目标选用状态，也不触发审批或计费。
type SuiteSuggestion struct {
	GoalID         string           `json:"goal_id"`
	Revision       uint64           `json:"revision"`
	Recommended    string           `json:"recommended,omitempty"`
	RecommendedRev string           `json:"recommended_revision,omitempty"`
	Status         string           `json:"status,omitempty"`
	DecidedBy      string           `json:"decided_by,omitempty"`
	Reason         string           `json:"reason"`
	Deliverable    string           `json:"deliverable,omitempty"`
	Intent         string           `json:"intent,omitempty"`
	Dimensions     *BoardDimensions `json:"dimensions,omitempty"`
	Degraded       bool             `json:"degraded,omitempty"`
	NeedsClarify   bool             `json:"needs_clarify,omitempty"`
	Unavailable    bool             `json:"unavailable,omitempty"`
	ClarifyPrompt  string           `json:"clarify_prompt,omitempty"`
	ChannelNotes   []string         `json:"channel_notes,omitempty"`
	Candidates     []SuiteCandidate `json:"candidates"`
	// Resources 汇总按当前工作区、目标/草稿、维度树与上下文召回的已授权知识、已核验经验与工具建议及缺口。
	Resources *ResourceSuggestions `json:"resources,omitempty"`
}

// BoardOut 是 ui.board.get 与 ui.board.apply 的统一精简视图输出。
type BoardTrashedGoal struct {
	TopicTitle string    `json:"topic_title,omitempty"`
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Revision   uint64    `json:"revision"`
	DeletedAt  time.Time `json:"deleted_at"`
}

type BoardOut struct {
	Base
	WorkspaceLabel string                    `json:"workspace_label"`
	Workspace      *WorkspaceIdentityOut     `json:"workspace,omitempty"`
	Summary        BoardSummary              `json:"summary"`
	Topics         []BoardTopic              `json:"topics"`
	Goals          []BoardGoal               `json:"goals"`
	Suites         []BoardSuiteInfo          `json:"suites"`
	TrashedGoals   *[]BoardTrashedGoal       `json:"trashed_goals,omitempty"`
	Receipt        *BoardReceipt             `json:"receipt,omitempty"`
	Suggestion     *SuiteSuggestion          `json:"suggestion,omitempty"`
	Docs           *BoardDocsResult          `json:"docs,omitempty"`
	Presales       *GoalsStartPresalesOut    `json:"presales,omitempty"`
	DeliveryCheck  *PresalesDeliveryCheckOut `json:"delivery_check,omitempty"`

	Maintenance *GoalMaintenanceOut `json:"maintenance,omitempty"`
}
