package uiprotocol

import "strings"

// 顾问模式下受控动作直接提案协议（ChatOut.ActionOffer）：
// 用户在主对话以自然语言提出浏览器（BU）或桌面窗口（CU）操作需求时，顾问仅输出结构化业务意图
// （需求、页面/窗口提示、动作、控件与预期影响）；后台严格校验并基于真实工作空间、活动目标、
// 已登记驱动与当前授权生成只读 ChatActionOffer，供 TUI/Web 展示并提交 ui.interaction.propose。
// 任何 ChatActionOffer 均绝不代表自动授权、自动批准或已执行；旧视图（修订 1）省略该字段。

// ChatActionOfferReadiness 描述后台对受控动作提议前置条件与权限的实时核验状态。
const (
	// ChatActionOfferReady 表示目标、驱动、作用域权限与目标范围均满足前置条件，
	// 界面可直接展示并由用户确认提交 ui.interaction.propose（绝不自动批准）。
	ChatActionOfferReady = "ready"
	// ChatActionOfferNeedsGoal 表示空工程尚无活动目标，需先依据 goal_draft 与 run 信息
	// 建立持久议题与目标（无需绑定编程套件或预置演示客服），再授予范围权限并提交提案。
	ChatActionOfferNeedsGoal = "needs_goal"
	// ChatActionOfferNeedsGoalSelect 表示工作区存在多个活动目标且未显式选定 goal_id，
	// 需由用户在界面选定具体目标后再核验权限与提交提案，严禁跨目标借用授权。
	ChatActionOfferNeedsGoalSelect = "needs_goal_selection"
	// ChatActionOfferNeedsGrant 表示目标与驱动已就绪，但缺少该作用域或目标范围的有效授权，
	// 需由用户在受信界面经 ui.interaction.grant 显式授权后再提交提案。
	ChatActionOfferNeedsGrant = "needs_grant"
	// ChatActionOfferNeedsClarification 表示窗口或目标存在歧义、缺少可靠标识，须先发起澄清，
	// 严禁把模糊窗口标题当作原生窗口 ID。
	ChatActionOfferNeedsClarification = "needs_clarification"
	// ChatActionOfferDriverUnavailable 表示对应受控动作驱动未登记、已停用或不支持该动作/作用域。
	ChatActionOfferDriverUnavailable = "driver_unavailable"
	// ChatActionOfferBlocked 表示目标或操作违反安全边界或处于只读降级模式，已阻止。
	ChatActionOfferBlocked = "blocked"
	// ChatActionOfferStale 表示提议生成后目标修订、驱动版本/实例或授权状态已变化，旧提议不可复用。
	ChatActionOfferStale = "stale"
)

// ChatActionGoalDraftInfo 提供空工程尚无活动目标时 UI 可直接落盘的目标起草与运行信息。
// 无需绑定编程套件（teda/coding）或预置演示客服（teda/customer-service）即可承载受控动作。
type ChatActionGoalDraftInfo struct {
	TopicTitle           string         `json:"topic_title"`
	TopicSummary         string         `json:"topic_summary,omitempty"`
	Draft                GoalStartDraft `json:"draft"`
	RequiresSuiteBinding bool           `json:"requires_suite_binding"`
	SuggestedCreateFunc  string         `json:"suggested_create_func,omitempty"`
	SuggestedTopicAction string         `json:"suggested_topic_action,omitempty"`
	SuggestedGoalAction  string         `json:"suggested_goal_action,omitempty"`
	RunID                string         `json:"run_id,omitempty"`
	StepID               string         `json:"step_id,omitempty"`
	Guidance             string         `json:"guidance,omitempty"`
}

// ChatActionGoalCandidate 是存在多个活动目标时供界面选择的目标只读摘要。
type ChatActionGoalCandidate struct {
	GoalID       string `json:"goal_id"`
	GoalRevision uint64 `json:"goal_revision"`
	Title        string `json:"title"`
	Status       string `json:"status"`
}

// ChatActionGrantHint 是缺少有效授权时，宿主基于提议推导的只读授权参考范围（绝不自动授权）。
type ChatActionGrantHint struct {
	DriverID           string                       `json:"driver_id,omitempty"`
	DriverVersion      string                       `json:"driver_version,omitempty"`
	RequiredScope      string                       `json:"required_scope"`
	AllowedTargets     []InteractionTargetScopeRule `json:"allowed_targets,omitempty"`
	NeedsWindowBinding bool                         `json:"needs_window_binding,omitempty"`
}

// ChatActionPrecondition 描述单条前置条件的实时核验结论。
type ChatActionPrecondition struct {
	Code    string `json:"code"`
	Passed  bool   `json:"passed"`
	Summary string `json:"summary"`
}

// ChatActionOfferRef 是受控动作提议的可选强类型绑定引用，由 ChatActionOffer.BuildInteractionProposeArgs 自动填入。
// 用于在 ui.interaction.propose 中核验工作空间、后台实例、会话、轮次命令、提议修订与目标归属，
// 防止参数篡改、跨实例借用与同一提议重复创建提案；留空时保持正常手工提案路径。
// 后台绝不把前端提供的实例或权限当作可信授权，最终仍由真实目标、驱动、授权与单次批准裁决。
type ChatActionOfferRef struct {
	OfferID           string `json:"offer_id"`
	WorkspaceID       string `json:"workspace_id"`
	BackendInstanceID string `json:"backend_instance_id"`
	ConversationRef   string `json:"conversation_ref"`
	CommandID         string `json:"command_id"`
	OfferRevision     string `json:"offer_revision"`
	GoalID            string `json:"goal_id"`
}

// ChatActionOffer 是经后台严格校验并绑定实时工具/目标/权限状态后的受控动作只读提议。
// 所有宿主身份、目标修订、驱动版本/实例、作用域、时限与修订指纹均由后台填入，绝不采信模型自报值。
// 复用 InteractionTargetRef、InteractionControlRef、InteractionActionParams、
// InteractionExpectedOutcome 与 InteractionImpactPreview；不含任何自动批准或执行槽位。
type ChatActionOffer struct {
	OfferID           string `json:"offer_id"`
	CommandID         string `json:"command_id"`
	ConversationRef   string `json:"conversation_ref,omitempty"`
	AgentRef          string `json:"agent_ref,omitempty"`
	WorkspaceID       string `json:"workspace_id,omitempty"`
	BackendInstanceID string `json:"backend_instance_id,omitempty"`
	// OfferRevision 是本次核验时绑定工作空间、实例、目标修订、驱动版本/实例、授权状态与参数摘要的指纹；
	// 任一依赖修订变化都将使旧提议失效，不可复用。
	OfferRevision string `json:"offer_revision,omitempty"`

	// 宿主从真实 goalbook 解析的活动目标与运行归属（非空时已绑定；空工程时为空）。
	GoalID       string `json:"goal_id,omitempty"`
	GoalRevision uint64 `json:"goal_revision,omitempty"`
	RunID        string `json:"run_id,omitempty"`
	StepID       string `json:"step_id,omitempty"`

	// 宿主从真实已登记驱动与授权解析的工具绑定。
	DriverID         string `json:"driver_id,omitempty"`
	DriverKind       string `json:"driver_kind,omitempty"`
	DriverVersion    string `json:"driver_version,omitempty"`
	DriverInstanceID string `json:"driver_instance_id,omitempty"`
	RequiredScope    string `json:"required_scope"`
	MatchedGrantID   string `json:"matched_grant_id,omitempty"`
	TTLSeconds       int    `json:"ttl_seconds,omitempty"`

	// 模型合法提出并经宿主规范化与安全校验的动作内容。
	Requirement string                     `json:"requirement"`
	Target      InteractionTargetRef       `json:"target"`
	Control     InteractionControlRef      `json:"control,omitempty"`
	Action      string                     `json:"action"`
	Params      InteractionActionParams    `json:"params,omitempty"`
	Expected    InteractionExpectedOutcome `json:"expected"`

	// 宿主生成的参数摘要与影响预览，供界面直接展示。
	ParamsDigest  string                   `json:"params_digest,omitempty"`
	ParamsSummary string                   `json:"params_summary,omitempty"`
	ImpactPreview InteractionImpactPreview `json:"impact_preview"`

	// 后台前置条件与权限核验状态；仅在 Readiness=="ready" 且 ReadyToPropose==true 时
	// 允许界面交由用户确认提交 ui.interaction.propose（绝不能被当作自动批准）。
	Readiness      string                    `json:"readiness"`
	ReadyToPropose bool                      `json:"ready_to_propose"`
	SuggestedFunc  string                    `json:"suggested_func,omitempty"`
	Preconditions  []ChatActionPrecondition  `json:"preconditions,omitempty"`
	BlockReason    string                    `json:"block_reason,omitempty"`
	GrantHint      *ChatActionGrantHint      `json:"grant_hint,omitempty"`
	GoalCandidates []ChatActionGoalCandidate `json:"goal_candidates,omitempty"`
	GoalDraft      *ChatActionGoalDraftInfo  `json:"goal_draft,omitempty"`
}

// BuildInteractionProposeArgs 根据已通过后台前置核验（ReadyToPropose==true）的动作提议，
// 构造可直接提交给 ui.interaction.propose 的结构化入参，并自动填入强类型 ActionOffer 绑定引用。
// 必须由受信界面在用户显式确认后传入新的 command_id 与与提议所属实例一致的 expected_backend_instance_id；
// 未就绪、已失效、跨实例或缺少必要绑定字段时返回 false（跨进程预览→受管切换须在正式实例重新投影或手工重新确认）。
// 本方法仅构造提案入参，绝不批准或执行。
func (o ChatActionOffer) BuildInteractionProposeArgs(commandID, expectedBackendInstanceID string) (InteractionProposeArgs, bool) {
	cmdID := strings.TrimSpace(commandID)
	instID := strings.TrimSpace(expectedBackendInstanceID)
	if !o.ReadyToPropose || o.Readiness != ChatActionOfferReady || cmdID == "" || instID == "" {
		return InteractionProposeArgs{}, false
	}
	offerID := strings.TrimSpace(o.OfferID)
	offerCmdID := strings.TrimSpace(o.CommandID)
	convRef := strings.TrimSpace(o.ConversationRef)
	wsID := strings.TrimSpace(o.WorkspaceID)
	offerInstID := strings.TrimSpace(o.BackendInstanceID)
	offerRev := strings.TrimSpace(o.OfferRevision)
	goalID := strings.TrimSpace(o.GoalID)
	runID := strings.TrimSpace(o.RunID)
	stepID := strings.TrimSpace(o.StepID)
	if offerID == "" || offerCmdID == "" || convRef == "" || wsID == "" ||
		offerInstID == "" || offerInstID != instID || offerRev == "" ||
		goalID == "" || o.GoalRevision == 0 || runID == "" || stepID == "" ||
		strings.TrimSpace(o.DriverID) == "" || strings.TrimSpace(o.DriverVersion) == "" ||
		strings.TrimSpace(o.Action) == "" || strings.TrimSpace(o.Target.Kind) == "" ||
		strings.TrimSpace(o.Expected.Summary) == "" {
		return InteractionProposeArgs{}, false
	}
	if o.Target.Kind == InteractionTargetWindow &&
		(strings.TrimSpace(o.Target.AppID) == "" || strings.TrimSpace(o.Target.WindowID) == "") {
		return InteractionProposeArgs{}, false
	}
	if o.Target.Kind == InteractionTargetSite &&
		strings.TrimSpace(o.Target.SiteOrigin) == "" && strings.TrimSpace(o.Target.URL) == "" {
		return InteractionProposeArgs{}, false
	}

	params := o.Params
	if o.Params.Region != nil {
		r := *o.Params.Region
		params.Region = &r
	}
	expected := o.Expected
	if len(o.Expected.Assertions) > 0 {
		expected.Assertions = append([]InteractionOutcomeAssertion(nil), o.Expected.Assertions...)
	}

	return InteractionProposeArgs{
		InteractionCommandMeta: InteractionCommandMeta{
			CommandID:                 cmdID,
			ExpectedBackendInstanceID: instID,
			ExpectedWorkspaceID:       wsID,
			GoalID:                    goalID,
		},
		ExpectedGoalRevision: o.GoalRevision,
		RunID:                runID,
		StepID:               stepID,
		DriverID:             strings.TrimSpace(o.DriverID),
		DriverVersion:        strings.TrimSpace(o.DriverVersion),
		Target:               o.Target,
		Control:              o.Control,
		Action:               strings.TrimSpace(o.Action),
		Params:               params,
		Expected:             expected,
		TTLSeconds:           o.TTLSeconds,
		ActionOffer: &ChatActionOfferRef{
			OfferID:           offerID,
			WorkspaceID:       wsID,
			BackendInstanceID: offerInstID,
			ConversationRef:   convRef,
			CommandID:         offerCmdID,
			OfferRevision:     offerRev,
			GoalID:            goalID,
		},
	}, true
}
