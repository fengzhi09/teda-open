package uiprotocol

// L2 任务函数。入参只携带后台登记的引用与 command_id，不接受镜像、argv、环境变量或宿主路径。
const (
	FuncTasksOptions   = "ui.tasks.options"
	FuncTasksSubmit    = "ui.tasks.submit"
	FuncTasksList      = "ui.tasks.list"
	FuncTasksGet       = "ui.tasks.get"
	FuncTasksEvents    = "ui.tasks.events"
	FuncTasksRespond   = "ui.tasks.respond"
	FuncTasksCancel    = "ui.tasks.cancel"
	FuncTasksRetry     = "ui.tasks.retry"
	FuncTasksUpdate    = "ui.tasks.update"
	FuncTasksAppend    = "ui.tasks.append"
	FuncTasksReconcile = "ui.tasks.reconcile"
	FuncTasksPause     = "ui.tasks.pause"
	FuncTasksResume    = "ui.tasks.resume"
	FuncArtifactsGet   = "ui.artifacts.get"
)

// 任务函数共用的取值边界。
const (
	// TaskModePersistent 表示共享后台：界面退出后任务继续执行。
	TaskModePersistent = "persistent"
	// TaskModeEphemeral 表示随界面退出的临时后台，不提供 L2 执行。
	TaskModeEphemeral = "ephemeral"
	// TaskModeNone 表示后台没有任务运行时。
	TaskModeNone = "none"

	// TaskGoalHost 是当前唯一提供的 Goal 模式；native_required 没有已验证适配。
	TaskGoalHost = "host"

	// 权限选项是固定两项：只允许本次，或拒绝。
	TaskPermissionAllowOnce = "allow_once"
	TaskPermissionReject    = "reject"

	// TaskCommandIDMaxLen 是 command_id 的字节上限。
	TaskCommandIDMaxLen = 64
	// TaskGoalMaxBytes 是目标文本上限。
	TaskGoalMaxBytes = 8192
	// TaskQueryMaxLen 是列表与事件查询的文本上限。
	TaskQueryMaxLen = 200
)

// TasksCapabilities 说明后台真实的任务能力，界面按它显示可用或不可用的原因。
type TasksCapabilities struct {
	ExecutionAvailable bool   `json:"execution_available"`
	Mode               string `json:"mode"`
	Reason             string `json:"reason"`
	NativeGoal         bool   `json:"native_goal"`
	CheckpointPause    bool   `json:"checkpoint_pause"`
	// EventBudget 为可选的每任务显式事件次数上限；0 表示不设默认次数上限。
	EventBudget        int `json:"event_budget"`
	MaxDeadlineSeconds int `json:"max_deadline_seconds"`
	// PermissionMode 为 L2/L1 工具默认授权模式（默认 auto，仅黑名单拒绝；可选 ask）。
	PermissionMode string `json:"permission_mode,omitempty"`
	// PermissionBlacklistCount 为当前生效的 L2/L1 黑名单规则条数（内置 + 自定义）。
	PermissionBlacklistCount int `json:"permission_blacklist_count,omitempty"`
}

// WorkspaceStatus 描述后台当前工作空间身份的确定状态。
const (
	// WorkspaceStatusExplicit 表示工作空间由受信配置显式固定（或单工作区直接启动）。
	WorkspaceStatusExplicit = "explicit"
	// WorkspaceStatusSingleProject 表示旧单工程配置沿用该工程原有看板身份。
	WorkspaceStatusSingleProject = "single_project"
	// WorkspaceStatusDefaultIsolated 表示无编码工程或无旧记录的多工程配置使用后台独立固定空间。
	WorkspaceStatusDefaultIsolated = "default_isolated"
	// WorkspaceStatusAmbiguousLegacy 表示旧多工程配置未显式指定工作空间且检测到待核对旧数据（只读）。
	WorkspaceStatusAmbiguousLegacy = "ambiguous_legacy"
)

// LegacyWorkspaceRecord 描述未显式绑定工作空间时检测到的旧看板只读待核对项；不含宿主路径。
type LegacyWorkspaceRecord struct {
	WorkspaceID string `json:"workspace_id"`
	ProjectRef  string `json:"project_ref,omitempty"`
	Label       string `json:"label"`
	TopicCount  int    `json:"topic_count"`
	GoalCount   int    `json:"goal_count"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	Unreadable  bool   `json:"unreadable,omitempty"`
	ReadOnly    bool   `json:"read_only"`
}

// WorkspaceIdentityOut 描述后台固定的工作空间身份，与已登记编码工程分开；不含宿主路径。
type WorkspaceIdentityOut struct {
	WorkspaceID      string                  `json:"workspace_id"`
	Label            string                  `json:"label"`
	Status           string                  `json:"status"`
	ReadOnly         bool                    `json:"read_only,omitempty"`
	ConfigRevision   string                  `json:"config_revision,omitempty"`
	Reason           string                  `json:"reason,omitempty"`
	ProjectCount     int                     `json:"project_count"`
	LegacyCandidates []LegacyWorkspaceRecord `json:"legacy_candidates,omitempty"`
}

// TaskRefOut 是一个后台登记对象的引用与显示名，不含宿主路径。
type TaskRefOut struct {
	Ref   string `json:"ref"`
	Label string `json:"label"`
}

// TaskProfileOut 是可选的受信 Agent 档位。选择档位只记录引用，不启动任何模型。
type TaskProfileOut struct {
	Ref               string `json:"ref"`
	Label             string `json:"label"`
	Agent             string `json:"agent"`
	Model             string `json:"model"`
	ModelRef          string `json:"model_ref"`
	Digest            string `json:"digest"`
	Network           bool   `json:"network"`
	NetworkMode       string `json:"network_mode"`
	Destination       string `json:"destination"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// TaskWorkspaceOut 是一个可写工程及其可选的只读参考目录。模型写入的是执行副本，不回写原工程。
type TaskEvidenceVerifierOut struct {
	ToolVersion string            `json:"tool_version"`
	Ref         string            `json:"ref"`
	Checks      map[string]string `json:"checks"`
}

type TaskWorkspaceOut struct {
	RequiredEvidenceByVerifier map[string][]BoardRequiredCheck `json:"required_evidence_by_verifier,omitempty"`
	EvidenceVerifiers          []TaskEvidenceVerifierOut       `json:"evidence_verifiers,omitempty"`
	Ref                        string                          `json:"ref"`
	Label                      string                          `json:"label"`
	ReadOnly                   []TaskRefOut                    `json:"read_only"`
	VerifierRefs               []string                        `json:"verifier_refs,omitempty"`
}

// TaskVerifierOut 是固定的独立验收档位，只公开范围与检查名。
type TaskVerifierOut struct {
	Ref           string   `json:"ref"`
	Label         string   `json:"label"`
	Digest        string   `json:"digest"`
	AllowedPaths  []string `json:"allowed_paths"`
	Checks        []string `json:"checks"`
	WorkspaceRefs []string `json:"workspace_refs,omitempty"`
	Bound         bool     `json:"bound,omitempty"`
}

// TaskCombinationOut 描述后台确认合法的一组「编码工程 + 固定验收器 + 可选只读目录」组合，不含宿主路径。
type TaskCombinationOut struct {
	WorkspaceRef   string       `json:"workspace_ref"`
	WorkspaceLabel string       `json:"workspace_label"`
	VerifierRef    string       `json:"verifier_ref"`
	VerifierLabel  string       `json:"verifier_label"`
	VerifierDigest string       `json:"verifier_digest"`
	ReadOnly       []TaskRefOut `json:"read_only"`
	AllowedPaths   []string     `json:"allowed_paths"`
	Checks         []string     `json:"checks"`
}

// 时间字段沿用本包约定，使用 RFC3339 字符串：严格解码的形状检查只接受对象、数组与标量。
// 顶层输出都嵌入 Base：uiclient 以严格解码读取公共字段，缺少它会整份判为不合合同。
// TasksOptionsOut 是新建任务表单的全部可选项。
type TasksOptionsOut struct {
	Base
	Profiles             []TaskProfileOut      `json:"profiles"`
	Workspaces           []TaskWorkspaceOut    `json:"workspaces"`
	Verifiers            []TaskVerifierOut     `json:"verifiers"`
	GoalModes            []string              `json:"goal_modes"`
	Capabilities         TasksCapabilities     `json:"capabilities"`
	ConfigRevision       string                `json:"config_revision,omitempty"`
	SelectedWorkspaceRef string                `json:"selected_workspace_ref,omitempty"`
	Combinations         []TaskCombinationOut  `json:"combinations,omitempty"`
	Workspace            *WorkspaceIdentityOut `json:"workspace,omitempty"`
}

// TasksOptionsArgs 是 ui.tasks.options 的入参。
// WorkspaceRef 可选：给出时按该已登记工程筛选合法的只读目录与已绑定验收器组合。
type TasksOptionsArgs struct {
	baseArgs
	WorkspaceRef string `json:"workspace_ref,omitempty"`
}

// TasksSubmitArgs 是 ui.tasks.submit 的入参。command_id 是幂等键，与传输层 request_id 无关。
type TasksSubmitArgs struct {
	baseArgs
	CommandID       string   `json:"command_id"`
	Goal            string   `json:"goal"`
	GoalMode        string   `json:"goal_mode"`
	ProfileRef      string   `json:"profile_ref"`
	WorkspaceRef    string   `json:"workspace_ref"`
	ReadRefs        []string `json:"read_refs"`
	VerifierRef     string   `json:"verifier_ref"`
	DeadlineSeconds int      `json:"deadline_seconds"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	// ExpectedConfigRevision 可选：提交时校验受信配置修订未变化；为空时仍严格校验工程与验收器绑定。
	ExpectedConfigRevision string `json:"expected_config_revision,omitempty"`
	// BoardGoalID 与 BoardGoalRevision 绑定 F2 目标板中已选的编码套件目标。
	BoardGoalID       string `json:"board_goal_id,omitempty"`
	BoardGoalRevision uint64 `json:"board_goal_revision,omitempty"`
	// BudgetPolicy 为可选的发起前任务预算覆盖策略；为空时按需继承已开启的全局受管任务预算偏好。
	// 仅在响应视图修订 2 接受，默认无策略时不强加步数、金额或时限。
	BudgetPolicy *TaskBudgetPolicy `json:"budget_policy,omitempty"`
}

// TasksListArgs 是 ui.tasks.list 的入参。
type TasksListArgs struct {
	baseArgs
	Query            string `json:"query"`
	Cursor           string `json:"cursor"`
	Limit            int    `json:"limit"`
	WorkspaceRef     string `json:"workspace_ref,omitempty"`
	CompletedAfter   string `json:"completed_after,omitempty"`
	CompletedThrough string `json:"completed_through,omitempty"`
}

// TaskSummaryOut 是任务列表项。
type TaskSummaryOut struct {
	TaskID     string `json:"task_id"`
	Revision   uint64 `json:"revision"`
	Stage      string `json:"stage"`
	Goal       string `json:"goal"`
	Attempts   int    `json:"attempts"`
	ProfileRef string `json:"profile_ref"`
	UpdatedAt  string `json:"updated_at"`
}

// TasksListOut 是任务列表的一页。
type TasksListOut struct {
	Base
	Tasks          []TaskSummaryOut    `json:"tasks"`
	NextCursor     string              `json:"next_cursor"`
	HasMore        bool                `json:"has_more"`
	WorkspaceRef   string              `json:"workspace_ref,omitempty"`
	ProjectBinding string              `json:"project_binding,omitempty"`
	Completions    []TaskCompletionOut `json:"completions,omitempty"`
}

// TaskCompletionOut is the metadata projection for the scoped completion scan.
type TaskCompletionOut struct {
	TaskID        string `json:"task_id"`
	Run           string `json:"run"`
	Stage         string `json:"stage"`
	Revision      uint64 `json:"revision"`
	GrantEpoch    uint64 `json:"grant_epoch"`
	CompletedAt   string `json:"completed_at"`
	SupersededAt  string `json:"superseded_at,omitempty"`
	FirstEventSeq uint64 `json:"first_event_seq,omitempty"`
}

// TaskRunOut 是一次 run 的展示身份与摘要。
type TaskRunOut struct {
	Run             string                  `json:"run"`
	Attempt         int                     `json:"attempt"`
	GrantEpoch      uint64                  `json:"grant_epoch"`
	Command         string                  `json:"command"`
	Dispatch        string                  `json:"dispatch_id,omitempty"`
	DispatchStatus  string                  `json:"dispatch_status,omitempty"`
	Container       string                  `json:"container"`
	Session         string                  `json:"session,omitempty"`
	ProfileRef      string                  `json:"profile_ref"`
	ProfileDigest   string                  `json:"profile_digest"`
	VerifierDigest  string                  `json:"verifier_digest"`
	Baseline        string                  `json:"baseline"`
	Prepared        bool                    `json:"prepared"`
	FromCheckpoint  string                  `json:"from_checkpoint"`
	StartedAt       string                  `json:"started_at"`
	Subagents       []TaskSubagentOut       `json:"subagents,omitempty"`
	SubagentSummary *TaskSubagentSummaryOut `json:"subagent_summary,omitempty"`

	CodingPrompts            TaskCodingPromptsOut    `json:"coding_prompts,omitzero"`
	RetryExperience          *TaskRetryExperienceOut `json:"retry_experience,omitempty"`
	PriorDelegationsReported bool                    `json:"prior_delegations_reported,omitempty"`
}

type TaskRetryExperienceOut struct {
	Status string                   `json:"status"`
	Refs   []TaskRetryExperienceRef `json:"refs,omitempty"`
}

type TaskRetryExperienceRef struct {
	EvidenceRef string `json:"evidence_ref"`
	Revision    int    `json:"revision"`
	Digest      string `json:"digest"`
}

// TaskCodingPromptsOut 记录运行采用的两份提示词修订摘要。
type TaskCodingPromptsOut struct {
	Plan    TaskPromptRevisionOut `json:"coding-plan"`
	Execute TaskPromptRevisionOut `json:"coding-execute"`
}

// TaskPromptRevisionOut 公开提示词版本和摘要。
type TaskPromptRevisionOut struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// TaskPermissionOut 是一条待答复的权限请求。
type TaskPermissionOut struct {
	PermissionRef string              `json:"permission_ref"`
	Run           string              `json:"run"`
	GrantEpoch    uint64              `json:"grant_epoch"`
	Argv          []string            `json:"argv"`
	Purpose       string              `json:"purpose"`
	Tool          *TaskToolReceiptOut `json:"tool,omitempty"`
	Options       []string            `json:"options"`
	At            string              `json:"at"`
}

// TaskArtifactOut 是按不透明引用读取的冻结产物。
type TaskArtifactOut struct {
	Ref              string `json:"ref"`
	Kind             string `json:"kind"`
	Title            string `json:"title,omitempty"`
	CandidateID      string `json:"candidate_id,omitempty"`
	Run              string `json:"run,omitempty"`
	Baseline         string `json:"baseline,omitempty"`
	BaselineDigest   string `json:"baseline_digest"`
	TreeDigest       string `json:"tree_digest"`
	PatchDigest      string `json:"patch_digest"`
	VerifierDigest   string `json:"verifier_digest,omitempty"`
	SnapshotDigest   string `json:"snapshot_digest,omitempty"`
	AnchorEventSeq   uint64 `json:"anchor_event_seq,omitempty"`
	PlayableEntryRef string `json:"playable_entry_ref,omitempty"`
}

// TaskLinkedSubtaskOut 是 L2/L1 C1 右侧关联栏中的单条子任务进度项，可双向定位左侧命令流 event_seq。
type TaskLinkedSubtaskOut struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	Status         string `json:"status"`
	DurationMS     int64  `json:"duration_ms,omitempty"`
	AnchorEventSeq uint64 `json:"anchor_event_seq,omitempty"`
	RelPath        string `json:"rel_path,omitempty"`
}

// TaskVerificationOut 是独立验收结论。修订 2 可主动核对当前报告与持久化摘要。
// ReportDigestMatched 可用于已有通过或退回报告，验收结论仍由 Verdict 和 MachinePassed 表示。
type TaskVerificationOut struct {
	Verdict             string `json:"verdict"`
	VerifierDigest      string `json:"verifier_digest"`
	ReportRef           string `json:"report_ref"`
	ReportDigestMatched bool   `json:"report_digest_matched,omitempty"`
	Reason              string `json:"reason"`
	Source              string `json:"source,omitempty"`
	MachinePassed       *bool  `json:"machine_passed,omitempty"`
	MachineSummary      string `json:"machine_summary,omitempty"`
	HumanReviewed       bool   `json:"human_reviewed,omitempty"`
	HumanReviewStatus   string `json:"human_review_status,omitempty"`
}

// TaskFailureOut 是终态失败原因。
type TaskFailureOut struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Run    string `json:"run"`
}

// TaskCheckpointOut 是宿主停止后冻结的检查点；它只用于新建 run，不是原生会话恢复。
type TaskCheckpointOut struct {
	ID         string `json:"id"`
	Run        string `json:"run"`
	TreeDigest string `json:"tree_digest"`
}

// TaskCodingSOPNodeOut 是编码套件 DAG 的单个公开节点轨迹，不含内部路径或原始错误明文。
type TaskCodingSOPNodeOut struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Ref        string `json:"ref"`
	Status     string `json:"status"`
	Result     string `json:"result,omitempty"`
	Summary    string `json:"summary,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

// TaskCodingSOPCheckOut 是编码套件三项独立验收中的一项结论。
type TaskCodingSOPCheckOut struct {
	Kind           string   `json:"kind"`
	Status         string   `json:"status"`
	SnapshotDigest string   `json:"snapshot_digest,omitempty"`
	PatchDigest    string   `json:"patch_digest,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	Findings       []string `json:"findings,omitempty"`
}

// TaskCodingSOPOut 是编码套件 DAG 的公开展示摘要，不含宿主路径或原始明文。
type TaskCodingSOPOut struct {
	ReleaseRef     string                  `json:"release_ref"`
	GoalID         string                  `json:"goal_id,omitempty"`
	GoalRevision   string                  `json:"goal_revision,omitempty"`
	Status         string                  `json:"status"`
	Summary        string                  `json:"summary,omitempty"`
	PlanDigest     string                  `json:"plan_digest,omitempty"`
	GrantID        string                  `json:"grant_id,omitempty"`
	SnapshotDigest string                  `json:"snapshot_digest,omitempty"`
	PatchDigest    string                  `json:"patch_digest,omitempty"`
	ChangedPaths   []string                `json:"changed_paths,omitempty"`
	Nodes          []TaskCodingSOPNodeOut  `json:"nodes,omitempty"`
	Checks         []TaskCodingSOPCheckOut `json:"checks,omitempty"`
	TotalSteps     int                     `json:"total_steps,omitempty"`
	NextNodeID     string                  `json:"next_node_id,omitempty"`
	NextNodeRef    string                  `json:"next_node_ref,omitempty"`
	Deliverable    bool                    `json:"deliverable"`
	AutoMerged     bool                    `json:"auto_merged"`
}

// TaskDetailOut 是任务详情，只含展示用的引用、模型、授权、事件与摘要。
// TaskActivityOut 是绑定当前运行与授权代次的最近一次可见活动摘要（不含命令/参数/原文）。
type TaskActivityOut struct {
	Kind       string `json:"kind"`
	Label      string `json:"label"`
	Run        string `json:"run,omitempty"`
	GrantEpoch uint64 `json:"grant_epoch,omitempty"`
	Phase      string `json:"phase,omitempty"`
	At         string `json:"at"`
}

type TaskRecoveryEntryOut struct {
	Kind     string `json:"kind"`
	Ref      string `json:"ref,omitempty"`
	Revision string `json:"revision,omitempty"`
	Source   string `json:"source"`
	Reason   string `json:"reason"`
	Status   string `json:"status"`
}

type TaskRecoveryContextOut struct {
	GoalID       string                 `json:"goal_id"`
	GoalRevision string                 `json:"goal_revision"`
	SourceRun    string                 `json:"source_run"`
	Run          string                 `json:"run"`
	GrantEpoch   uint64                 `json:"grant_epoch"`
	Status       string                 `json:"status"`
	Dispatch     string                 `json:"dispatch_id,omitempty"`
	Entries      []TaskRecoveryEntryOut `json:"entries"`
}

type TaskDetailOut struct {
	Base
	TaskID          string                  `json:"task_id"`
	Revision        uint64                  `json:"revision"`
	Stage           string                  `json:"stage"`
	Goal            string                  `json:"goal"`
	GoalMode        string                  `json:"goal_mode"`
	GrantEpoch      uint64                  `json:"grant_epoch"`
	Attempts        int                     `json:"attempts"`
	ProfileRef      string                  `json:"profile_ref"`
	Model           string                  `json:"model"`
	WorkspaceRef    string                  `json:"workspace_ref"`
	WorkspaceLabel  string                  `json:"workspace_label"`
	VerifierRef     string                  `json:"verifier_ref"`
	VerifierDigest  string                  `json:"verifier_digest"`
	ProfileDigest   string                  `json:"profile_digest"`
	CreatedAt       string                  `json:"created_at"`
	UpdatedAt       string                  `json:"updated_at"`
	Runs            []TaskRunOut            `json:"runs"`
	Subagents       []TaskSubagentOut       `json:"subagents,omitempty"`
	SubagentSummary *TaskSubagentSummaryOut `json:"subagent_summary,omitempty"`
	Pending         []TaskPermissionOut     `json:"pending"`
	Subtasks        []TaskLinkedSubtaskOut  `json:"subtasks,omitempty"`
	Artifacts       []TaskArtifactOut       `json:"artifacts"`
	Verification    *TaskVerificationOut    `json:"verification,omitempty"`
	CodingSOP       *TaskCodingSOPOut       `json:"coding_sop,omitempty"`
	Failure         *TaskFailureOut         `json:"failure,omitempty"`
	Checkpoint      *TaskCheckpointOut      `json:"checkpoint,omitempty"`
	Usage           *TaskUsageOut           `json:"usage,omitempty"`
	Budget          *TaskBudgetOut          `json:"budget,omitempty"`
	Steer           *TaskSteerStateOut      `json:"steer,omitempty"`
	RecoveryContext *TaskRecoveryContextOut `json:"recovery_context,omitempty"`
	LatestActivity  *TaskActivityOut        `json:"latest_activity,omitempty"`
	Capabilities    TasksCapabilities       `json:"capabilities"`
}

// TasksGetArgs 是 ui.tasks.get 的入参。
type TasksGetArgs struct {
	baseArgs
	TaskID       string `json:"task_id"`
	VerifyReport bool   `json:"verify_report,omitempty"`
}

type TaskToolReceiptOut struct {
	Dispatch string `json:"dispatch_id"`
	Call     string `json:"call_id,omitempty"`
	Session  string `json:"session_ref"`
	Status   string `json:"status"`
}

type TaskDispatchReceiptOut struct {
	ID     string `json:"dispatch_id"`
	Status string `json:"status"`
}

// TaskEventOut 是一条持久事件。
type TaskEventOut struct {
	Command  string                  `json:"command,omitempty"`
	Tool     *TaskToolReceiptOut     `json:"tool,omitempty"`
	Dispatch *TaskDispatchReceiptOut `json:"dispatch,omitempty"`
	Seq      uint64                  `json:"seq"`
	Run      string                  `json:"run"`
	Epoch    uint64                  `json:"epoch"`
	Kind     string                  `json:"kind"`
	Text     string                  `json:"text"`
	At       string                  `json:"at"`
}

// TasksEventsOut 是事件的一页，附带最新状态，界面以它为准而不是从事件文本推断状态。
type TasksEventsOut struct {
	Base
	TaskID            string         `json:"task_id"`
	Events            []TaskEventOut `json:"events"`
	NextSeq           uint64         `json:"next_seq"`
	HasMore           bool           `json:"has_more"`
	ArchivedEvents    uint64         `json:"archived_events,omitempty"`
	ArchivedBeforeSeq uint64         `json:"archived_before_seq,omitempty"`
	Revision          uint64         `json:"revision"`
	Stage             string         `json:"stage"`
}

// TasksEventsArgs 是 ui.tasks.events 的入参。
type TasksEventsArgs struct {
	baseArgs
	TaskID   string `json:"task_id"`
	AfterSeq uint64 `json:"after_seq"`
	Limit    int    `json:"limit"`
}

// TasksRespondArgs 是 ui.tasks.respond 的入参。答复绑定 run、授权代次与期望修订。
type TasksRespondArgs struct {
	baseArgs
	CommandID        string `json:"command_id"`
	TaskID           string `json:"task_id"`
	Run              string `json:"run"`
	GrantEpoch       uint64 `json:"grant_epoch"`
	PermissionRef    string `json:"permission_ref"`
	OptionID         string `json:"option_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
}

// TasksCancelArgs 是 ui.tasks.cancel 的入参。
type TasksCancelArgs struct {
	baseArgs
	CommandID        string `json:"command_id"`
	TaskID           string `json:"task_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
}

// TasksRetryArgs 是 ui.tasks.retry 的入参。
type TasksRetryArgs struct {
	baseArgs
	CommandID        string `json:"command_id"`
	TaskID           string `json:"task_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
}

// TasksUpdateArgs 是 ui.tasks.update 的入参，替换目标并产生新修订。
type TasksUpdateArgs struct {
	baseArgs
	CommandID        string `json:"command_id"`
	TaskID           string `json:"task_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	Goal             string `json:"goal"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
}

// TasksAppendArgs 是 ui.tasks.append 的入参，追加目标并产生新修订。
type TasksAppendArgs struct {
	baseArgs
	CommandID        string `json:"command_id"`
	TaskID           string `json:"task_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	Addition         string `json:"addition"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
}

// TasksReconcileArgs 是 ui.tasks.reconcile 的入参。
type TasksReconcileArgs struct {
	baseArgs
	TaskID string `json:"task_id"`
}

// TasksPauseArgs 是 ui.tasks.pause 的入参；后台没有检查点能力时明确拒绝。
type TasksPauseArgs struct {
	baseArgs
	CommandID        string `json:"command_id"`
	TaskID           string `json:"task_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
}

// TasksResumeArgs 是 ui.tasks.resume 的入参；它基于检查点新建 run，不恢复原生会话。
type TasksResumeArgs struct {
	baseArgs
	CommandID        string `json:"command_id"`
	TaskID           string `json:"task_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	// ExpectedBackendInstanceID 绑定界面确认时看到的后台实例；服务端在任何副作用前核对它。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
}

// ArtifactsGetArgs 是 ui.artifacts.get 的入参。Ref 只能是任务详情给出的 patch/<cand> 或 report/<cand>。
// 绑定预期字段均为可选（保持 TUI 既有只传 task_id+ref 的只读调用兼容）；传入时后端严格核对运行、候选与摘要，
// 拒绝错绑、旧运行误挂或内容替换。
type ArtifactsGetArgs struct {
	baseArgs
	TaskID                 string `json:"task_id"`
	Ref                    string `json:"ref"`
	Offset                 uint64 `json:"offset"`
	ExpectedRun            string `json:"expected_run,omitempty"`
	ExpectedCandidateID    string `json:"expected_candidate_id,omitempty"`
	ExpectedPatchDigest    string `json:"expected_patch_digest,omitempty"`
	ExpectedVerifierDigest string `json:"expected_verifier_digest,omitempty"`
}

// ArtifactBindingOut 是后端对本页产物完成任务、运行、引用与实际内容核对后返回的确认绑定摘要，不含宿主路径。
type ArtifactBindingOut struct {
	TaskID         string `json:"task_id"`
	Ref            string `json:"ref"`
	Kind           string `json:"kind"`
	Run            string `json:"run"`
	CandidateID    string `json:"candidate_id"`
	Baseline       string `json:"baseline,omitempty"`
	BaselineDigest string `json:"baseline_digest,omitempty"`
	TreeDigest     string `json:"tree_digest,omitempty"`
	PatchDigest    string `json:"patch_digest"`
	VerifierDigest string `json:"verifier_digest,omitempty"`
	SnapshotDigest string `json:"snapshot_digest,omitempty"`
	ContentDigest  string `json:"content_digest,omitempty"`
	ReportVerdict  string `json:"report_verdict,omitempty"`
	CurrentRun     bool   `json:"current_run"`
	Verified       bool   `json:"verified"`
}

// ArtifactsGetOut 是产物的一页，最多 64KiB。
type ArtifactsGetOut struct {
	Base
	TaskID         string              `json:"task_id"`
	Ref            string              `json:"ref"`
	Data           string              `json:"data"`
	NextOffset     uint64              `json:"next_offset"`
	EOF            bool                `json:"eof"`
	Kind           string              `json:"kind,omitempty"`
	Run            string              `json:"run,omitempty"`
	CandidateID    string              `json:"candidate_id,omitempty"`
	BaselineDigest string              `json:"baseline_digest,omitempty"`
	TreeDigest     string              `json:"tree_digest,omitempty"`
	PatchDigest    string              `json:"patch_digest,omitempty"`
	VerifierDigest string              `json:"verifier_digest,omitempty"`
	SnapshotDigest string              `json:"snapshot_digest,omitempty"`
	Binding        *ArtifactBindingOut `json:"binding,omitempty"`
}
