package uiprotocol

// FuncGoalsStart 是用户经受信界面确认后，创建或核对持久目标并启动获授权套件执行的统一入口。
// 供 TUI 自然语言开工、看板与网页共用；不得由模型直接调用。
const FuncGoalsStart = "ui.goals.start"

// GoalStartDraft 描述用户确认的完整目标草稿（题名、正文、约束、验收与可选备注）。
// 新建目标时持久化写入目标簿；启动已有目标时与既有目标逐项核对，不静默修改既有正文。
type GoalStartDraft struct {
	RequiredChecks []BoardRequiredCheck `json:"required_checks,omitempty"`
	Title          string               `json:"title"`
	Objective      string               `json:"objective"`
	Constraints    []string             `json:"constraints,omitempty"`
	Acceptance     []string             `json:"acceptance,omitempty"`
	Note           string               `json:"note,omitempty"`
}

// GoalsStartArgs 是 ui.goals.start 的严格入参。
// 只接受后台已登记的引用与用户确认后的目标草稿，不接受宿主路径、命令、镜像或自动批准后续步骤的权限。
type GoalsStartArgs struct {
	baseArgs
	// CommandID 是跨重试与断线恢复的幂等键，与单次传输层的 request_id 无关。
	CommandID string `json:"command_id"`
	// ExpectedBackendInstanceID 绑定用户确认时看到的后台实例；实例不符在任何副作用前拒绝。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	// ExpectedWorkspaceID 可选：绑定用户确认时看到的后台固定工作空间身份；不符时在任何副作用前拒绝。
	ExpectedWorkspaceID string `json:"expected_workspace_id,omitempty"`
	// ExpectedConfigRevision 可选：提交时校验受信配置修订未变化；为空时仍严格校验工程与验收器绑定。
	ExpectedConfigRevision string `json:"expected_config_revision,omitempty"`
	// Confirmed 表示用户已在受信前端审阅目标草稿、套件与执行范围并明确确认启动；
	// 该确认只覆盖本次目标启动，绝不授予后续步骤的自动批准权限。
	Confirmed           bool                  `json:"confirmed"`
	ConfirmedPlanDigest string                `json:"confirmed_plan_digest,omitempty"`
	ReviewedPlan        *GoalReviewedPlanArgs `json:"reviewed_plan,omitempty"`
	// LookupOnly 仅用于原已受审阅请求只查原命令回执；不写入原命令指纹、不派发新任务、不读取项目原件。
	LookupOnly bool `json:"lookup_only,omitempty"`

	// 目标归属三选一（严格互斥，服务端不猜测也不按标题合并）：
	// 1. 新建议题并新建目标：填写 TopicTitle（可选 TopicSummary），留空 TopicID、GoalID、ExpectedGoalRevision；
	// 2. 在已有议题下新建目标：填写 TopicID，留空 TopicTitle、TopicSummary、GoalID、ExpectedGoalRevision；
	// 3. 启动已有目标：同时填写 GoalID 与 ExpectedGoalRevision（若带 TopicID 则必须与该目标一致），留空 TopicTitle、TopicSummary。
	TopicID              string `json:"topic_id,omitempty"`
	TopicTitle           string `json:"topic_title,omitempty"`
	TopicSummary         string `json:"topic_summary,omitempty"`
	GoalID               string `json:"goal_id,omitempty"`
	ExpectedGoalRevision uint64 `json:"expected_goal_revision,omitempty"`

	// Draft 是用户确认的完整目标草稿。
	Draft GoalStartDraft `json:"draft"`

	// SuiteID 与 SuiteRevision 均须由用户显式指定，不自动回退默认套件或默认修订。
	// Dimensions 为可选的已确认维度纠正，便于编程与后续客服草稿等套件统一扩展。
	SuiteID       string           `json:"suite_id"`
	SuiteRevision string           `json:"suite_revision"`
	Dimensions    *BoardDimensions `json:"dimensions,omitempty"`

	// Presales 仅用于客服套件（teda/customer-service）的结构化顾客条件与预期资料修订；编程套件不得传入。
	Presales *PresalesDemandArgs `json:"presales,omitempty"`

	// Assertions 仅编码套件可用：来源是用户已确认的当前提议，且必须与本次明确批准的断言一致。
	// 只接受声明式断言数据，不接受宿主路径、脚本、argv、运行标记或摘要；客服套件不得传入。
	// 字段与 JSON 标签同后台 goalcheck.Assertion 完全一致，保持既有线上格式；后台与宿主在边界
	// 显式双向转换并继续经 goalcheck 校验，本包只承载协议 DTO。
	Assertions []ChatGoalAssertion `json:"assertions,omitempty"`

	// 以下为编程套件（teda/coding）所需的后台已登记执行引用，须由用户显式选择，不自动选第一个。
	// 后续扩展无需 L2 运行时的套件（如客服草稿）时可留空。
	ProfileRef      string            `json:"profile_ref,omitempty"`
	WorkspaceRef    string            `json:"workspace_ref,omitempty"`
	VerifierRef     string            `json:"verifier_ref,omitempty"`
	ReadRefs        []string          `json:"read_refs,omitempty"`
	DeadlineSeconds int               `json:"deadline_seconds,omitempty"`
	BudgetPolicy    *TaskBudgetPolicy `json:"budget_policy,omitempty"`
}

// 客服套件资料来源类型：合成演示、无可用资料或正式导入资料。
const (
	GoalsStartMaterialsDemo   = "demo"
	GoalsStartMaterialsNone   = "none"
	GoalsStartMaterialsFormal = "formal"
)

// 客服套件启动结果状态。
const (
	GoalsStartPresalesStatusDraft          = "draft"
	GoalsStartPresalesStatusAskUser        = "ask_user"
	GoalsStartPresalesStatusNeedsMaterials = "needs_materials"
	GoalsStartPresalesStatusNoMatch        = "no_match"
)

// GoalsStartMaterialsOut 描述客服套件当前可用于审核的资料来源、修订与真实缺口。
// 演示资料恒标 Synthetic=true，绝不冒充正式店铺事实；正式导入未接入时 FormalImported=false 并列出缺口。
type GoalsStartMaterialsOut struct {
	Kind           string   `json:"kind"`
	KindLabel      string   `json:"kind_label"`
	Source         string   `json:"source,omitempty"`
	Revision       string   `json:"revision,omitempty"`
	Synthetic      bool     `json:"synthetic"`
	FormalImported bool     `json:"formal_imported"`
	Store          string   `json:"store,omitempty"`
	Team           string   `json:"team,omitempty"`
	Brands         []string `json:"brands,omitempty"`
	SourceDigest   string   `json:"source_digest,omitempty"`
	Currency       string   `json:"currency,omitempty"`
	CollectedAt    string   `json:"collected_at,omitempty"`
	ExpiresAt      string   `json:"expires_at,omitempty"`
	Gaps           []string `json:"gaps,omitempty"`
}

// GoalsStartPresalesOut 是客服套件经 ui.goals.start 启动后的结构化结果。
// Draft 只交付待人工审核草稿；PendingQuestion 表示待补充条件；Delivery.Evidence 是审核证据。
// Sent 恒为 false：客服套件没有发送、建单或交易能力。
type GoalsStartPresalesOut struct {
	FitQueries  []PresalesFitQueryEvidence `json:"fit_queries,omitempty"`
	Status      string                     `json:"status"`
	StatusLabel string                     `json:"status_label"`
	Reason      string                     `json:"reason,omitempty"`
	Summary     string                     `json:"summary"`
	ResultID    string                     `json:"result_id,omitempty"`
	RunID       string                     `json:"run_id,omitempty"`
	Replayed    bool                       `json:"replayed"`
	// ReviewRequired 仅在存在待人工审核草稿时为 true；待补条件或无匹配时为 false。
	ReviewRequired  bool                      `json:"review_required"`
	Sent            bool                      `json:"sent"`
	SourceRevision  string                    `json:"source_revision,omitempty"`
	SourceDigest    string                    `json:"source_digest,omitempty"`
	Demand          *PresalesDemandOut        `json:"demand,omitempty"`
	PendingQuestion *BoardQuestion            `json:"pending_question,omitempty"`
	Delivery        *BoardDelivery            `json:"delivery,omitempty"`
	DeliveryCheck   *PresalesDeliveryCheckOut `json:"delivery_check,omitempty"`
	Evidence        []BoardEvidenceItem       `json:"evidence,omitempty"`
	PendingChecks   []string                  `json:"pending_checks,omitempty"`
	Conflicts       []PresalesConflictOut     `json:"conflicts,omitempty"`
	Materials       GoalsStartMaterialsOut    `json:"materials"`
	Gaps            []string                  `json:"gaps,omitempty"`
	NextActions     []string                  `json:"next_actions,omitempty"`
}

// GoalsStartOut 是 ui.goals.start 的统一输出，供 TUI、看板与网页按持久目标与任务继续追踪。
// 编程套件使用 Task/TaskID；客服套件使用 Presales，两者互斥，旧客户端忽略新增字段即可。
type GoalsStartOut struct {
	Base
	CommandID        string                `json:"command_id"`
	Replayed         bool                  `json:"replayed"`
	Workspace        *WorkspaceIdentityOut `json:"workspace,omitempty"`
	ConfigRevision   string                `json:"config_revision,omitempty"`
	TopicID          string                `json:"topic_id"`
	TopicCreated     bool                  `json:"topic_created"`
	GoalID           string                `json:"goal_id"`
	GoalRevision     uint64                `json:"goal_revision"`
	GoalSpecRevision uint64                `json:"goal_spec_revision"`
	GoalCreated      bool                  `json:"goal_created"`
	SuiteID          string                `json:"suite_id"`
	SuiteRevision    string                `json:"suite_revision"`
	TaskID           string                `json:"task_id,omitempty"`
	Task             *TaskDetailOut        `json:"task,omitempty"`
	// Presales 仅在客服套件启动时返回；编程套件保持 nil，旧视图不受影响。
	Presales *GoalsStartPresalesOut `json:"presales,omitempty"`
	// LookupPending 表示原命令尚无已链接任务，未派发任何任务；原页可显式继续原已批准的执行。
	LookupPending bool `json:"lookup_pending,omitempty"`
}
