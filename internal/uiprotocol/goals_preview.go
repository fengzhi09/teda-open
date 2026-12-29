package uiprotocol

// FuncGoalsPreview 是只读的目标方案预览：以自然语言草稿与可选维度为输入，返回真实可用的套件候选、
// 来源、匹配理由、执行 Agent/模型/工程/验收组合或缺口。供独立 L3 顾问与 TUI 在用户确认前调用；
// 不创建 Topic/Goal/任务/授权/对话，不改变任何目标的套件绑定，也不触发审批或计费。
// 仅在响应视图修订 2（Teda-UI-Revision: 2）开放，且不得由模型直接调用。
const FuncGoalsPreview = "ui.goals.preview"

// GoalsPreviewArgs 是 ui.goals.preview 的严格入参。
// Review 显式请求预览同工程已有目标。旧草稿预览保持原有语义。
type GoalsPreviewArgs struct {
	baseArgs
	// ExpectedBackendInstanceID 绑定用户发起咨询时看到的后台实例；实例不符时拒绝，不返回任何候选。
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	// Draft 是待预览的目标草稿；题名与正文至少一项非空。
	Draft GoalStartDraft `json:"draft"`
	// Dimensions 为可选的已确认维度纠正，取值规则与 ui.board.get 的 dimensions 相同。
	Dimensions *BoardDimensions `json:"dimensions,omitempty"`
	// Presales 为可选的结构化顾客条件；传入时只读校验条件、跨店与缺项，不查询商品、不创建目标。
	Presales *PresalesDemandArgs `json:"presales,omitempty"`
	Review   *GoalReviewArgs     `json:"review,omitempty"`
}

// 预览候选与手选项的实际可用状态。
const (
	// GoalsPreviewReady 表示所需能力已由后台核实可用，可交用户确认后进入 ui.goals.start 或看板手选。
	GoalsPreviewReady = "ready"
	// GoalsPreviewNeedsConfig 表示本机缺少执行服务、档位、工程或验收器等配置。
	GoalsPreviewNeedsConfig = "needs_config"
	// GoalsPreviewNeedsAuthorization 表示套件当前未获授权或已停用。
	GoalsPreviewNeedsAuthorization = "needs_authorization"
	// GoalsPreviewNotOffered 表示套件当前授权目录内没有，不能作为候选提供。
	GoalsPreviewNotOffered = "not_offered"
)

// 候选资源/能力类别常量。
const (
	SuggestedResourceKindKnowledge  = "knowledge"
	SuggestedResourceKindExperience = "experience"
	SuggestedResourceKindTool       = "tool"
)

// 资源/能力候选及分组的稳定状态常量；与预置套件预览状态语义对齐，并细化不可用、未核验与无匹配状态。
const (
	ResourceCandidateReady              = GoalsPreviewReady
	ResourceCandidateNeedsConfig        = GoalsPreviewNeedsConfig
	ResourceCandidateNeedsAuthorization = GoalsPreviewNeedsAuthorization
	ResourceCandidateUnavailable        = "unavailable"
	ResourceCandidateUnverified         = "unverified"
	ResourceCandidateEmpty              = "empty"
)

// SuggestedResourceSource 描述候选的稳定来源与版本定位；绝不含宿主绝对路径或凭据。
type SuggestedResourceSource struct {
	// Service 标识来源通道（如 "knowledge-api"、"resource-api"、"backend-interaction"、"builtin-suite"）。
	Service string `json:"service"`
	// Ref 是来源内稳定引用（如 evidence_ref、resource:// URI、受控驱动或工具引用）。
	Ref string `json:"ref"`
	// ItemID 是逻辑对象标识（如 context_item_id、package_id、tool_id）。
	ItemID string `json:"item_id,omitempty"`
	// Version 是稳定版本或修订号（如 "r2"、驱动版本、套件修订）。
	Version string `json:"version"`
	// SnapshotRef、UpstreamVersion、Locator、Digest、ReleaseRef 与 IndexRevision 供核验与溯源。
	SnapshotRef     string `json:"snapshot_ref,omitempty"`
	UpstreamVersion string `json:"upstream_version,omitempty"`
	Locator         string `json:"locator,omitempty"`
	Digest          string `json:"digest,omitempty"`
	ReleaseRef      string `json:"release_ref,omitempty"`
	IndexRevision   string `json:"index_revision,omitempty"`
	EndpointHost    string `json:"endpoint_host,omitempty"`
}

// SuggestedResourceScope 描述候选的授权适用范围（脱敏，不含宿主路径、旧任务正文或跨用户隐私）。
type SuggestedResourceScope struct {
	// Kind 描述作用域级别（如 "workspace"、"task"、"suite"、"store"、"driver"）。
	Kind        string `json:"kind"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	TaskID      string `json:"task_id,omitempty"`
	Purpose     string `json:"purpose,omitempty"`
	SuiteID     string `json:"suite_id,omitempty"`
	Store       string `json:"store,omitempty"`
	// Actions 与 Scopes 仅用于工具/交互驱动声明封闭动作与权限范围。
	Actions []string `json:"actions,omitempty"`
	Scopes  []string `json:"scopes,omitempty"`
	// IsolationNote 明确告知跨任务、跨用户或单次授权隔离边界。
	IsolationNote string `json:"isolation_note,omitempty"`
}

// SuggestedResourceValidity 描述候选的有效性与验证记录（仅元数据，不含原文正文）。
type SuggestedResourceValidity struct {
	Eligibility           string               `json:"eligibility"`
	Verified              bool                 `json:"verified"`
	Validation            *KnowledgeValidation `json:"validation,omitempty"`
	CheckedAt             string               `json:"checked_at,omitempty"`
	AuthorizationRevision int                  `json:"authorization_revision,omitempty"`
	TaskBindingRevision   int                  `json:"task_binding_revision,omitempty"`
}

// SuggestedResourceCandidate 是终端与网页共用的单条结构化候选（已授权知识、已核验经验或工具）。
// 仅展示必要元数据与匹配依据，绝不携带原文正文、私密片段、宿主路径或凭据。
type SuggestedResourceCandidate struct {
	Kind          string                    `json:"kind"`
	Title         string                    `json:"title"`
	Source        SuggestedResourceSource   `json:"source"`
	Scope         SuggestedResourceScope    `json:"scope"`
	EvidenceTags  []string                  `json:"evidence_tags,omitempty"`
	RecallSources []string                  `json:"recall_sources,omitempty"`
	MatchLevel    string                    `json:"match_level,omitempty"`
	Validity      SuggestedResourceValidity `json:"validity"`
	Available     bool                      `json:"available"`
	Status        string                    `json:"status"`
	StatusLabel   string                    `json:"status_label"`
	Reason        string                    `json:"reason"`
	Requires      []string                  `json:"requires,omitempty"`
	Effects       []string                  `json:"effects,omitempty"`
}

// ResourceSuggestionGroup 描述单一类别（知识、已核验经验或工具）的召回状态、通道说明、缺口与候选列表。
type ResourceSuggestionGroup struct {
	Kind         string                       `json:"kind"`
	Configured   bool                         `json:"configured"`
	Available    bool                         `json:"available"`
	Status       string                       `json:"status"`
	StatusLabel  string                       `json:"status_label"`
	Degraded     bool                         `json:"degraded,omitempty"`
	Reason       string                       `json:"reason,omitempty"`
	Gaps         []string                     `json:"gaps,omitempty"`
	ChannelNotes []string                     `json:"channel_notes,omitempty"`
	Candidates   []SuggestedResourceCandidate `json:"candidates"`
}

// ResourceSuggestions 汇总按当前工作区、目标/草稿、维度树与上下文召回的已授权知识、已核验经验与工具建议。
// 全程只读、实时复核，未配置时明确标注缺口，不造假、不凑数、不泄露正文或旧任务数据。
type ResourceSuggestions struct {
	WorkspaceID string                  `json:"workspace_id,omitempty"`
	QueryScope  string                  `json:"query_scope,omitempty"`
	CheckedAt   string                  `json:"checked_at,omitempty"`
	Knowledge   ResourceSuggestionGroup `json:"knowledge"`
	Experiences ResourceSuggestionGroup `json:"experiences"`
	Tools       ResourceSuggestionGroup `json:"tools"`
}

// GoalsPreviewManualOption 是一条可手选的预置套件及其当前真实状态；不自动选用任何一项。
type GoalsPreviewManualOption struct {
	SuiteID       string `json:"suite_id"`
	SuiteRevision string `json:"suite_revision"`
	Name          string `json:"name"`
	Summary       string `json:"summary,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Status        string `json:"status"`
	StatusLabel   string `json:"status_label"`
	Reason        string `json:"reason"`
	// Required 列出该套件需要的能力与工具（来自已核实的套件清单）。
	Required []string `json:"required,omitempty"`
	// Effects 列出该套件确认后会产生的受控效果。
	Effects []string `json:"effects,omitempty"`
	// Entry 说明确认后进入的正式入口，由后续单元接入。
	Entry string `json:"entry,omitempty"`
	// Agents 是当前已登记且可用的执行 Agent 名称，仅用于展示，不代表已选定。
	Agents []string `json:"agents,omitempty"`
}

// GoalsPreviewExecutionOut 是编程套件当前可见的执行组合：复用 ui.tasks.options 的登记投影，
// 不含宿主路径、凭据或未登记资料。列表可以为空，此时 Gaps 给出缺口。
type GoalsPreviewExecutionOut struct {
	Available      bool                 `json:"available"`
	Reason         string               `json:"reason,omitempty"`
	ConfigRevision string               `json:"config_revision,omitempty"`
	Profiles       []TaskProfileOut     `json:"profiles"`
	Workspaces     []TaskWorkspaceOut   `json:"workspaces"`
	Verifiers      []TaskVerifierOut    `json:"verifiers"`
	Combinations   []TaskCombinationOut `json:"combinations"`
	// Gaps 是按当前登记状态得出的缺口说明，每条对应用户需要补齐的一项。
	Gaps []string `json:"gaps,omitempty"`
}

const (
	GoalsPreviewPlanningOnly  = "planning_only"
	GoalsPreviewContractMatch = "contract_match"

	GoalsPreviewVerificationUndefined = "conditions_missing"
	GoalsPreviewVerificationUnproven  = "awaiting_evidence"
)

// GoalsPreviewScopeOut 描述当前草稿的契约适用范围及尚待核对的验收条件。
// 登记配置与原始选择证据分别见 Execution 和 Suggestion。
type GoalsPreviewScopeOut struct {
	Status              string `json:"status"`
	Summary             string `json:"summary"`
	SuiteID             string `json:"suite_id,omitempty"`
	SuiteRevision       string `json:"suite_revision,omitempty"`
	ArtifactType        string `json:"artifact_type,omitempty"`
	VerificationStatus  string `json:"verification_status"`
	VerificationSummary string `json:"verification_summary"`
}

// GoalsPreviewOut 是 ui.goals.preview 的输出。所有字段均为只读快照，确认前不会产生任何持久对象。
type GoalsPreviewOut struct {
	Base
	Review *GoalReviewOut `json:"review,omitempty"`
	// Draft 是规范化（去空白）后的草稿回显，便于前端核对本次预览对应的输入。
	Draft      GoalStartDraft   `json:"draft"`
	Dimensions *BoardDimensions `json:"dimensions,omitempty"`
	// Workspace 是后台当前固定的工作空间身份，供界面显示工程归属状态。
	Workspace *WorkspaceIdentityOut `json:"workspace,omitempty"`
	// Suggestion 复用看板的只读套件推荐：候选、来源、匹配层级、版本与降级说明。
	// 草稿没有持久目标，因此 GoalID 为空、Revision 为 0；Recommended 仅为建议，不自动选用。
	Suggestion *SuiteSuggestion      `json:"suggestion,omitempty"`
	Scope      *GoalsPreviewScopeOut `json:"scope,omitempty"`
	// Resources 汇总按当前工作区、草稿、维度树与上下文召回的已授权知识、已核验经验与工具候选及缺口；
	// 即使所有套件未授权导致 Suggestion 为空，仍如实展示当前资源与工具的可用状态及缺口。
	Resources *ResourceSuggestions `json:"resources,omitempty"`
	// ManualOptions 列出当前可手选的预置套件及其实际状态与缺口，顺序固定，不按推荐排序。
	ManualOptions []GoalsPreviewManualOption `json:"manual_options"`
	// Execution 仅在编程套件可被选用时给出可见的执行组合。
	Execution *GoalsPreviewExecutionOut `json:"execution,omitempty"`
	// PresalesMaterials 仅在客服套件已授权时给出实时重检的资料来源与缺口摘要；绝不回退演示。
	PresalesMaterials *GoalsStartMaterialsOut `json:"presales_materials,omitempty"`
	// PresalesDemand 仅在预览传入结构化顾客条件（presales）且客服套件已授权时返回经校验的条件与缺项摘要。
	PresalesDemand *PresalesDemandOut `json:"presales_demand,omitempty"`
	// Notes 是给顾问与界面的只读说明（例如客服通道入口、未配置时的咨询建议）。
	Notes []string `json:"notes,omitempty"`
}
