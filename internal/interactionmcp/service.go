package interactionmcp

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/interaction"
	"teda/internal/resourceapi"
)

const discoveryInstructions = "TEDA 受控动作模型侧通道（只读发现、单次提案与脱敏回执）：调用方固定以 tool 角色运行，必须先调用 teda_interaction_discover 查看已登记驱动、固定版本、封闭动作清单与缺口，再通过 teda_interaction_propose 提交结构化动作提案获取确认前预览。目标、修订、工程、主体、run、step 与提案资格全部由受信调用方实时解析，不接受请求传入或覆盖；确认前绝不调用任何驱动，批准与执行仅限受信用户在 TUI 或网页端完成；执行后可通过 teda_interaction_receipt 查询脱敏回执。本通道绝不暴露授权、批准、执行、停止、核对、任意脚本、密码/敏感控件或私有证据正文。"

const androidDiscoveryInstructions = "TEDA 受控动作通道 Android 只读发现：仅展示当前受信宿主核对的唯一 Android 绑定（宿主生成的显示别名、固定已核对状态与上次可信核对时间）。本分支不提供驱动、动作、作用域、提案或回执资格，不枚举、不探测、不启动设备。"

const (
	androidDriverKind         = interaction.DriverKind("android")
	maxAndroidBindingValidity = 5 * time.Minute
	androidNoMatchSummary     = "no matching Android binding"
	androidNoMatchGapCode     = "no_matching_android_binding"
	androidAliasPrefix        = "android-"
	androidAliasMaxLen        = 32
	androidAliasSuffixMinLen  = 2
)

var closedActionCatalog = []ActionSpec{
	{
		Action:          interaction.ActionRead,
		RequiredScope:   interaction.ScopeObserve,
		SideEffectLevel: interaction.SideEffectReadOnly,
		Description:     "只读获取目标站点或窗口内指定控件/区域的结构化状态，不改写外部对象。",
	},
	{
		Action:          interaction.ActionVerify,
		RequiredScope:   interaction.ScopeObserve,
		SideEffectLevel: interaction.SideEffectReadOnly,
		Description:     "按结构化断言对目标对象执行只读核验，不产生副作用。",
	},
	{
		Action:          interaction.ActionScreenshot,
		RequiredScope:   interaction.ScopeScreenshot,
		SideEffectLevel: interaction.SideEffectReadOnly,
		Description:     "在独立截图授权下截取目标范围内局部区域（严禁全屏）；截图正文按目标私有保存，不向模型透传。",
	},
	{
		Action:          interaction.ActionClick,
		RequiredScope:   interaction.ScopeInteract,
		SideEffectLevel: interaction.SideEffectStateChange,
		Description:     "在独立交互授权与用户单次确认后点击明确绑定的定向控件。",
	},
	{
		Action:          interaction.ActionInput,
		RequiredScope:   interaction.ScopeInteract,
		SideEffectLevel: interaction.SideEffectStateChange,
		Description:     "在独立交互授权与用户单次确认后向非敏感定向控件输入非凭据文本，禁止全局盲打与密码框输入。",
	},
	{
		Action:          interaction.ActionNavigate,
		RequiredScope:   interaction.ScopeInteract,
		SideEffectLevel: interaction.SideEffectStateChange,
		Description:     "在独立交互授权与用户单次确认后将站点目标导航至获准范围内的 http/https 地址。",
	},
}

var closedScopes = []interaction.Scope{
	interaction.ScopeObserve,
	interaction.ScopeScreenshot,
	interaction.ScopeInteract,
}

var forbiddenCapabilities = []string{
	"grant",
	"revoke",
	"approve",
	"reject",
	"execute",
	"stop",
	"reconcile",
	"read_evidence",
	"arbitrary_script",
	"fullscreen_capture",
	"sensitive_input",
}

type callMode int

const (
	modeDiscover callMode = iota
	modePropose
	modeReceipt
)

type resolvedContext struct {
	TrustedContext
	caller           interaction.Caller
	completeForProp  bool
	completeForRcpt  bool
	hasAllowedFilter bool
}

// Service 是模型侧受控动作 MCP 适配核心，负责受信上下文实时解析、重核与三个受控工具处理。
type Service struct {
	backend         Backend
	resolver        ContextResolver
	goalContexts    interaction.GoalContextProvider
	androidDevices  AndroidDeviceProvider
	defaultClientID string
	maxProposalTTL  time.Duration
	source          string
	packageID       string
	now             func() time.Time
}

// New 校验最小依赖并构造受控动作 MCP 适配服务。
func New(cfg Config) (*Service, error) {
	if cfg.Backend == nil {
		return nil, resourceapi.NewProblem("DependencyUnavailable", "必须注入受控动作最小后台接口 Backend。")
	}
	if cfg.Resolver == nil {
		return nil, resourceapi.NewProblem("DependencyUnavailable", "必须注入受信上下文解析器 ContextResolver。")
	}
	clientID := strings.TrimSpace(cfg.DefaultClientID)
	if clientID == "" {
		clientID = defaultClientID
	} else {
		clean, err := validateID(clientID, "default_client_id")
		if err != nil {
			return nil, err
		}
		clientID = clean
	}
	maxTTL := cfg.MaxProposalTTL
	if maxTTL <= 0 {
		maxTTL = defaultMaxProposalTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		backend:         cfg.Backend,
		resolver:        cfg.Resolver,
		goalContexts:    cfg.GoalContexts,
		androidDevices:  cfg.AndroidDevices,
		defaultClientID: clientID,
		maxProposalTTL:  maxTTL,
		source:          strings.TrimSpace(cfg.Source),
		packageID:       strings.TrimSpace(cfg.PackageID),
		now:             nowFn,
	}, nil
}

// SuiteHooks 是便捷入口，等价于 New(cfg) 后调用 SuiteHooks()。
// 后续 CLI、suitemcp 或后台仅需将返回切片拼入 resourceapi.Config.SuiteHooks 即可完成接线。
func SuiteHooks(cfg Config) ([]resourceapi.SuiteToolHook, error) {
	svc, err := New(cfg)
	if err != nil {
		return nil, err
	}
	return svc.SuiteHooks(), nil
}

func boolPtr(v bool) *bool { return &v }

// ToolDefinitions 返回受控动作协议的静态工具定义。
func ToolDefinitions() ([]*mcp.Tool, error) {
	var service Service
	return resourceapi.SuiteHookDefinitions(service.SuiteHooks())
}

// SuiteHooks 返回通过 resourceapi.NewSuiteToolHook 构造的三个强类型受控动作 MCP 工具钩子。
// 复用现有 resourceapi.Dispatcher 注册通道，在 stdio 与 Streamable HTTP 两端保持完全一致的行为与约束。
func (s *Service) SuiteHooks() []resourceapi.SuiteToolHook {
	return []resourceapi.SuiteToolHook{
		resourceapi.NewSuiteToolHook(
			s.source,
			s.packageID,
			&mcp.Tool{
				Name:        ToolDiscover,
				Title:       "受控动作发现与可用性说明",
				Description: "【只读】发现受控动作协议说明、封闭动作清单、已登记驱动可用性与安装/权限缺口；未安装驱动时仍可发现说明与缺口。本工具不授予权限、不批准且不调用驱动。",
				Annotations: &mcp.ToolAnnotations{
					Title:          "受控动作发现与可用性说明",
					ReadOnlyHint:   true,
					IdempotentHint: true,
					OpenWorldHint:  boolPtr(false),
				},
			},
			func(ctx context.Context, binding resourceapi.Binding, in DiscoverInput) (any, error) {
				return s.Discover(ctx, binding, in)
			},
		),
		resourceapi.NewSuiteToolHook(
			s.source,
			s.packageID,
			&mcp.Tool{
				Name:        ToolPropose,
				Title:       "受控动作提案与确认前预览",
				Description: "提交结构化受控动作提案并返回冻结后的确认前预览与展示摘要。身份、工程、目标、修订、run、step 与提案资格全部由受信调用方注入；仅创建待确认提案，确认前绝不调用驱动，不接受任意脚本或敏感控件。",
				Annotations: &mcp.ToolAnnotations{
					Title:           "受控动作提案与确认前预览",
					ReadOnlyHint:    false,
					DestructiveHint: boolPtr(false),
					IdempotentHint:  false,
					OpenWorldHint:   boolPtr(false),
				},
			},
			func(ctx context.Context, binding resourceapi.Binding, in ProposeInput) (any, error) {
				return s.Propose(ctx, binding, in)
			},
		),
		resourceapi.NewSuiteToolHook(
			s.source,
			s.packageID,
			&mcp.Tool{
				Name:        ToolReceipt,
				Title:       "查询受控动作脱敏回执",
				Description: "【只读】按回执编号查询当前绑定目标的脱敏执行回执（含运行状态、影响状态、停止状态、摘要、断言结论与证据引用编号）。禁止跨目标查询，绝不返回截图正文、私有路径或用户私密内容。",
				Annotations: &mcp.ToolAnnotations{
					Title:          "查询受控动作脱敏回执",
					ReadOnlyHint:   true,
					IdempotentHint: true,
					OpenWorldHint:  boolPtr(false),
				},
			},
			func(ctx context.Context, binding resourceapi.Binding, in ReceiptInput) (any, error) {
				return s.Receipt(ctx, binding, in)
			},
		),
	}
}

func (s *Service) resolveAndVerify(ctx context.Context, binding resourceapi.Binding, mode callMode) (resolvedContext, error) {
	now := s.now()
	if err := binding.Validate(now); err != nil {
		return resolvedContext{}, err
	}
	raw, err := s.resolver.Resolve(ctx, binding.Clone())
	if err != nil {
		return resolvedContext{}, mapInteractionError(err)
	}
	if raw.Revoked {
		return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "当前受控动作上下文已撤销。")
	}
	if !raw.ExpiresAt.IsZero() && !now.Before(raw.ExpiresAt) {
		return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "当前受控动作上下文已过期。")
	}

	goalID, err := validateOptionalID(raw.GoalID, "trusted.goal_id")
	if err != nil {
		return resolvedContext{}, err
	}
	goalRev, err := validateOptionalID(raw.GoalRevision, "trusted.goal_revision")
	if err != nil {
		return resolvedContext{}, err
	}
	projectID, err := validateOptionalID(raw.ProjectID, "trusted.project_id")
	if err != nil {
		return resolvedContext{}, err
	}
	subject, err := validateOptionalID(raw.Subject, "trusted.subject")
	if err != nil {
		return resolvedContext{}, err
	}
	runID, err := validateOptionalID(raw.RunID, "trusted.run_id")
	if err != nil {
		return resolvedContext{}, err
	}
	stepID, err := validateOptionalID(raw.StepID, "trusted.step_id")
	if err != nil {
		return resolvedContext{}, err
	}
	clientID, err := validateOptionalID(raw.ClientID, "trusted.client_id")
	if err != nil {
		return resolvedContext{}, err
	}

	var allowedDrivers []string
	if len(raw.AllowedDrivers) > 0 {
		allowedDrivers = make([]string, 0, len(raw.AllowedDrivers))
		for _, id := range raw.AllowedDrivers {
			clean, dErr := validateID(id, "trusted.allowed_drivers")
			if dErr != nil {
				return resolvedContext{}, dErr
			}
			if !slices.Contains(allowedDrivers, clean) {
				allowedDrivers = append(allowedDrivers, clean)
			}
		}
	}

	// 核对受信解析结果与已认证 resourceapi.Binding 的一致性，拒绝越界或身份漂移。
	boundGoalID := strings.TrimSpace(binding.GoalID)
	if boundGoalID != "" && goalID != "" && goalID != boundGoalID {
		return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "受信动作上下文目标与当前认证绑定目标不一致，已拒绝越界访问。")
	}
	boundSubject := strings.TrimSpace(binding.SubjectID)
	if subject != "" && boundSubject != "" && subject != boundSubject {
		return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "受信动作上下文主体与当前认证主体不一致，已拒绝越界访问。")
	}

	// 若配置了宿主实时目标上下文校验器，则重核当前目标修订、归属与活跃状态。
	if s.goalContexts != nil && goalID != "" {
		live, gErr := s.goalContexts.GetGoalContext(ctx, goalID)
		if gErr != nil {
			return resolvedContext{}, mapInteractionError(gErr)
		}
		liveGoalID := strings.TrimSpace(live.GoalID)
		if liveGoalID != "" && liveGoalID != goalID {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "实时目标上下文标识与受信绑定不一致，已拒绝越界访问。")
		}
		if boundGoalID != "" && liveGoalID != "" && liveGoalID != boundGoalID {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "实时目标与当前认证绑定不一致，已拒绝越界访问。")
		}
		if liveProj := strings.TrimSpace(live.ProjectID); projectID != "" && liveProj != "" && liveProj != projectID {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "目标归属工程与当前受信动作上下文不一致，已拒绝越界访问。")
		}
		if liveSubj := strings.TrimSpace(live.Subject); subject != "" && liveSubj != "" && liveSubj != subject {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "目标归属主体与当前受信动作上下文不一致，已拒绝越界访问。")
		}
		if liveRev := strings.TrimSpace(live.GoalRevision); goalRev != "" && liveRev != "" && liveRev != goalRev {
			return resolvedContext{}, resourceapi.NewProblem("RevisionConflict", "目标修订已变更，当前受控动作上下文已失效。")
		}
		if live.Canceled || live.Paused || !live.Active {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "当前目标未激活、已暂停或已取消，已拒绝受控动作访问。")
		}
	}

	completeForProp := goalID != "" && goalRev != "" && projectID != "" && subject != "" && runID != "" && stepID != ""
	completeForRcpt := goalID != "" && goalRev != "" && projectID != "" && subject != ""

	switch mode {
	case modePropose:
		if !raw.AllowPropose {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "当前凭据未授予受控动作提案资格；普通资源读取绑定不授予动作提案权限。")
		}
		if !completeForProp {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "受信动作上下文缺少完整的目标、修订、工程、主体、run 或 step 绑定，已拒绝提案。")
		}
	case modeReceipt:
		if !raw.AllowPropose && !raw.AllowReceipt {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "当前凭据未授予受控动作回执查询资格；普通资源读取绑定不可查询动作回执。")
		}
		if !completeForRcpt {
			return resolvedContext{}, resourceapi.NewProblem("AccessDenied", "受信动作上下文缺少完整的目标、修订、工程或主体绑定，已拒绝查询回执。")
		}
	}

	if clientID == "" {
		clientID = s.defaultClientID
	}
	callerSubject := subject
	if callerSubject == "" {
		callerSubject = boundSubject
	}

	return resolvedContext{
		TrustedContext: TrustedContext{
			GoalID:         goalID,
			GoalRevision:   goalRev,
			ProjectID:      projectID,
			Subject:        subject,
			RunID:          runID,
			StepID:         stepID,
			ClientID:       clientID,
			AllowPropose:   raw.AllowPropose,
			AllowReceipt:   raw.AllowReceipt,
			AllowedDrivers: allowedDrivers,
			Revoked:        raw.Revoked,
			ExpiresAt:      raw.ExpiresAt,
		},
		caller: interaction.Caller{
			Role:     interaction.CallerTool, // 强制固定为 CallerTool，永不接受外部覆盖
			Subject:  callerSubject,
			ClientID: clientID,
		},
		completeForProp:  completeForProp,
		completeForRcpt:  completeForRcpt,
		hasAllowedFilter: len(allowedDrivers) > 0,
	}, nil
}

// Discover 返回受控动作协议说明、封闭动作集合、驱动可用性与缺口；未装驱动时仍可发现说明与缺口。
func (s *Service) Discover(ctx context.Context, binding resourceapi.Binding, in DiscoverInput) (*DiscoverOutput, error) {
	filterKind := interaction.DriverKind(strings.TrimSpace(in.DriverKind))
	if filterKind == androidDriverKind {
		return s.discoverAndroid(ctx, binding, in)
	}
	if filterKind != "" && !filterKind.Known() {
		return nil, resourceapi.NewProblem("InvalidQuery", "driver_kind 仅支持 browser、desktop、synthetic 或 android。")
	}
	filterDriverID, err := validateOptionalID(in.DriverID, "driver_id")
	if err != nil {
		return nil, err
	}
	rc, err := s.resolveAndVerify(ctx, binding, modeDiscover)
	if err != nil {
		return nil, err
	}

	allStatuses := s.backend.ListDrivers()
	allowedCount := 0
	drivers := make([]DriverView, 0, len(allStatuses))
	readyCount := 0

	for _, st := range allStatuses {
		id := strings.TrimSpace(st.Descriptor.ID)
		if id == "" {
			continue
		}
		if rc.hasAllowedFilter && !slices.Contains(rc.AllowedDrivers, id) {
			continue
		}
		allowedCount++
		if filterKind != "" && st.Descriptor.Kind != filterKind {
			continue
		}
		if filterDriverID != "" && id != filterDriverID {
			continue
		}

		ready := st.Enabled && st.Available
		if ready {
			readyCount++
		}
		var gap string
		switch {
		case !st.Enabled:
			gap = "驱动已停用，当前不可接收受控动作提案。"
		case !st.Available:
			gap = "驱动当前不可用，请先检查或安装对应适配器。"
		}

		actions := slices.Clone(st.Descriptor.Actions)
		if actions == nil {
			actions = []interaction.ActionKind{}
		}
		scopes := slices.Clone(st.Descriptor.Scopes)
		if scopes == nil {
			scopes = []interaction.Scope{}
		}

		drivers = append(drivers, DriverView{
			ID:         id,
			Kind:       st.Descriptor.Kind,
			Version:    strings.TrimSpace(st.Descriptor.Version),
			InstanceID: strings.TrimSpace(st.Descriptor.InstanceID),
			Title:      interaction.SanitizeSummary(st.Descriptor.Title),
			Summary:    interaction.SanitizeSummary(st.Descriptor.Summary),
			Actions:    actions,
			Scopes:     scopes,
			Enabled:    st.Enabled,
			Available:  st.Available,
			Ready:      ready,
			Gap:        gap,
		})
	}

	sort.Slice(drivers, func(i, j int) bool {
		if drivers[i].ID != drivers[j].ID {
			return drivers[i].ID < drivers[j].ID
		}
		return drivers[i].Version < drivers[j].Version
	})

	proposalEligible := rc.AllowPropose && rc.completeForProp
	receiptEligible := (rc.AllowPropose || rc.AllowReceipt) && rc.completeForRcpt

	var gaps []DiscoveryGap
	if !rc.AllowPropose {
		gaps = append(gaps, DiscoveryGap{
			Code:    "proposal_not_eligible",
			Summary: "当前凭据仅具备只读发现身份，未授予受控动作提案资格；普通资源读取绑定不授予动作提案权限。",
		})
	} else if !rc.completeForProp {
		gaps = append(gaps, DiscoveryGap{
			Code:    "incomplete_trusted_context",
			Summary: "当前受信上下文缺少完整的目标、修订、工程、主体、run 或 step 绑定，暂不可提交受控动作提案。",
		})
	}

	switch {
	case len(allStatuses) == 0:
		gaps = append(gaps, DiscoveryGap{
			Code:    "no_drivers_installed",
			Summary: "尚未登记任何受控动作驱动（BU/CU），当前仅可查看说明与缺口；安装并启用驱动后才可提交提案。",
		})
	case rc.hasAllowedFilter && allowedCount == 0:
		gaps = append(gaps, DiscoveryGap{
			Code:    "no_allowed_drivers",
			Summary: "当前目标允许使用的驱动白名单内暂无已登记驱动。",
		})
	case len(drivers) == 0:
		gaps = append(gaps, DiscoveryGap{
			Code:    "no_matching_drivers",
			Summary: "当前筛选条件下未找到已登记的受控动作驱动。",
		})
	case readyCount == 0:
		gaps = append(gaps, DiscoveryGap{
			Code:    "no_ready_drivers",
			Summary: "已登记的受控动作驱动当前均已停用或不可用，暂不可提交受控动作提案。",
		})
	}

	return &DiscoverOutput{
		ProtocolVersion:       ProtocolVersion,
		CallerRole:            interaction.CallerTool,
		GoalID:                rc.GoalID,
		GoalRevision:          rc.GoalRevision,
		RunID:                 rc.RunID,
		StepID:                rc.StepID,
		ProposalEligible:      proposalEligible,
		ReceiptEligible:       receiptEligible,
		RequiresUserConfirm:   true,
		Instructions:          discoveryInstructions,
		AllowedActions:        slices.Clone(closedActionCatalog),
		Scopes:                slices.Clone(closedScopes),
		ForbiddenCapabilities: slices.Clone(forbiddenCapabilities),
		TotalDrivers:          len(drivers),
		ReadyDrivers:          readyCount,
		Drivers:               drivers,
		Gaps:                  gaps,
	}, nil
}

func (s *Service) discoverAndroid(ctx context.Context, binding resourceapi.Binding, in DiscoverInput) (*DiscoverOutput, error) {
	if strings.TrimSpace(in.DriverID) != "" {
		return nil, resourceapi.NewProblem("InvalidQuery", "driver_kind=android 时不允许同时指定 driver_id。")
	}
	rc, err := s.resolveAndVerify(ctx, binding, modeDiscover)
	if err != nil {
		return nil, err
	}
	if s.androidDevices == nil {
		return androidDiscoverOutput(nil), nil
	}
	lookup, ok := buildAndroidLookupScope(binding, rc)
	if !ok {
		return androidDiscoverOutput(nil), nil
	}
	snapshot, err := s.androidDevices.LookupAndroidBindings(ctx, lookup)
	if err != nil {
		return androidDiscoverOutput(nil), nil
	}
	freshRC, err := s.resolveAndVerify(ctx, binding, modeDiscover)
	if err != nil {
		return nil, err
	}
	if !androidPermissionStateEqual(rc, freshRC) {
		return androidDiscoverOutput(nil), nil
	}
	freshLookup, ok := buildAndroidLookupScope(binding, freshRC)
	if !ok || freshLookup != lookup {
		return androidDiscoverOutput(nil), nil
	}
	now := s.now()
	if !rc.ExpiresAt.IsZero() && !now.Before(rc.ExpiresAt) {
		return androidDiscoverOutput(nil), nil
	}
	if !freshRC.ExpiresAt.IsZero() && !now.Before(freshRC.ExpiresAt) {
		return androidDiscoverOutput(nil), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, mapInteractionError(err)
	}
	rec, ok := selectAndroidBindingRecord(snapshot, freshLookup, binding, freshRC, now)
	if !ok {
		return androidDiscoverOutput(nil), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, mapInteractionError(err)
	}
	return androidDiscoverOutput(&AndroidDeviceView{
		Alias:     rec.Registration.Alias,
		Status:    AndroidBindingStatusVerified,
		CheckedAt: rec.Current.CheckedAt,
	}), nil
}

func buildAndroidLookupScope(binding resourceapi.Binding, rc resolvedContext) (AndroidBindingScope, bool) {
	workspaceID := strings.TrimSpace(binding.Caller.WorkspaceID)
	authSubjectID := strings.TrimSpace(binding.SubjectID)
	subject := strings.TrimSpace(rc.Subject)
	projectID := strings.TrimSpace(rc.ProjectID)
	goalID := strings.TrimSpace(rc.GoalID)
	goalRevision := strings.TrimSpace(rc.GoalRevision)
	runID := strings.TrimSpace(rc.RunID)
	stepID := strings.TrimSpace(rc.StepID)
	if workspaceID == "" || authSubjectID == "" || subject == "" || authSubjectID != subject ||
		projectID == "" || goalID == "" || goalRevision == "" || runID == "" || stepID == "" {
		return AndroidBindingScope{}, false
	}
	return AndroidBindingScope{
		WorkspaceID:          workspaceID,
		AuthSubjectID:        authSubjectID,
		Subject:              subject,
		ProjectID:            projectID,
		GoalID:               goalID,
		GoalRevision:         goalRevision,
		RunID:                runID,
		StepID:               stepID,
		TaskID:               strings.TrimSpace(binding.TaskID),
		TaskLinkGoalRevision: binding.TaskLinkGoalRevision,
		GoalSpecRevision:     binding.GoalSpecRevision,
	}, true
}

func selectAndroidBindingRecord(snapshot AndroidBindingSnapshot, lookup AndroidBindingScope, binding resourceapi.Binding, rc resolvedContext, now time.Time) (AndroidBindingRecord, bool) {
	var matched AndroidBindingRecord
	matches := 0
	for _, rec := range snapshot.Records {
		if !androidScopeIdentityEqual(rec.Registration.Scope, lookup) {
			continue
		}
		matches++
		if matches > 1 {
			return AndroidBindingRecord{}, false
		}
		matched = rec
	}
	if matches != 1 || !androidBindingRecordValid(matched, lookup, binding, rc, now) {
		return AndroidBindingRecord{}, false
	}
	return matched, true
}

func androidBindingRecordValid(rec AndroidBindingRecord, lookup AndroidBindingScope, binding resourceapi.Binding, rc resolvedContext, now time.Time) bool {
	reg := rec.Registration
	cur := rec.Current
	if reg.Revoked || cur.Revoked || rc.Revoked {
		return false
	}
	if !androidScopeIdentityEqual(reg.Scope, lookup) || reg.Scope != cur.Scope {
		return false
	}
	cleanTaskID, err := validateID(reg.Scope.TaskID, "task_id")
	if err != nil || cleanTaskID != reg.Scope.TaskID {
		return false
	}
	if reg.Scope.TaskLinkGoalRevision == 0 || reg.Scope.GoalSpecRevision == 0 {
		return false
	}
	if lookup.TaskID != "" && reg.Scope.TaskID != lookup.TaskID {
		return false
	}
	if lookup.TaskLinkGoalRevision != 0 && reg.Scope.TaskLinkGoalRevision != lookup.TaskLinkGoalRevision {
		return false
	}
	if lookup.GoalSpecRevision != 0 && reg.Scope.GoalSpecRevision != lookup.GoalSpecRevision {
		return false
	}
	if !androidGenerationValid(reg.StartupGeneration) || reg.StartupGeneration != cur.StartupGeneration {
		return false
	}
	if !androidAliasValid(reg.Alias) {
		return false
	}
	checkedAt := cur.CheckedAt
	validUntil := cur.ValidUntil
	if checkedAt.IsZero() || validUntil.IsZero() || reg.ExpiresAt.IsZero() {
		return false
	}
	if checkedAt.After(now) || now.Sub(checkedAt) > maxAndroidBindingValidity {
		return false
	}
	if !validUntil.After(checkedAt) || validUntil.Sub(checkedAt) > maxAndroidBindingValidity {
		return false
	}
	if !now.Before(validUntil) || !now.Before(reg.ExpiresAt) {
		return false
	}
	if !binding.ExpiresAt.IsZero() && !now.Before(binding.ExpiresAt) {
		return false
	}
	if !rc.ExpiresAt.IsZero() && !now.Before(rc.ExpiresAt) {
		return false
	}
	return true
}

func androidScopeIdentityEqual(a, b AndroidBindingScope) bool {
	return a.WorkspaceID == b.WorkspaceID &&
		a.AuthSubjectID == b.AuthSubjectID &&
		a.Subject == b.Subject &&
		a.ProjectID == b.ProjectID &&
		a.GoalID == b.GoalID &&
		a.GoalRevision == b.GoalRevision &&
		a.RunID == b.RunID &&
		a.StepID == b.StepID
}

func androidPermissionStateEqual(a, b resolvedContext) bool {
	if a.Revoked != b.Revoked || a.AllowPropose != b.AllowPropose || a.AllowReceipt != b.AllowReceipt {
		return false
	}
	return androidAllowedDriversEqual(a.AllowedDrivers, b.AllowedDrivers)
}

func androidAllowedDriversEqual(a, b []string) bool {
	for _, v := range a {
		if !slices.Contains(b, v) {
			return false
		}
	}
	for _, v := range b {
		if !slices.Contains(a, v) {
			return false
		}
	}
	return true
}

func androidGenerationValid(generation string) bool {
	return generation != "" && strings.TrimSpace(generation) == generation
}

func androidAliasValid(alias string) bool {
	if len(alias) <= len(androidAliasPrefix)+androidAliasSuffixMinLen-1 || len(alias) > androidAliasMaxLen {
		return false
	}
	if !strings.HasPrefix(alias, androidAliasPrefix) {
		return false
	}
	suffix := alias[len(androidAliasPrefix):]
	prevHyphen := true
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			prevHyphen = false
		case c == '-':
			if prevHyphen {
				return false
			}
			prevHyphen = true
		default:
			return false
		}
	}
	return !prevHyphen
}

func androidDiscoverOutput(device *AndroidDeviceView) *DiscoverOutput {
	out := &DiscoverOutput{
		ProtocolVersion:       ProtocolVersion,
		CallerRole:            interaction.CallerTool,
		ProposalEligible:      false,
		ReceiptEligible:       false,
		RequiresUserConfirm:   true,
		Instructions:          androidDiscoveryInstructions,
		AllowedActions:        []ActionSpec{},
		Scopes:                []interaction.Scope{},
		ForbiddenCapabilities: slices.Clone(forbiddenCapabilities),
		TotalDrivers:          0,
		ReadyDrivers:          0,
		Drivers:               []DriverView{},
		AndroidDevice:         device,
	}
	if device == nil {
		out.Gaps = []DiscoveryGap{{
			Code:    androidNoMatchGapCode,
			Summary: androidNoMatchSummary,
		}}
	}
	return out
}

// Propose 按受信上下文提交受控动作提案，返回冻结后的确认前预览，确认前绝不调用驱动。
func (s *Service) Propose(ctx context.Context, binding resourceapi.Binding, in ProposeInput) (*ProposeOutput, error) {
	rc, err := s.resolveAndVerify(ctx, binding, modePropose)
	if err != nil {
		return nil, err
	}

	driverID, err := validateID(in.DriverID, "driver_id")
	if err != nil {
		return nil, err
	}
	driverVersion, err := validateID(in.DriverVersion, "driver_version")
	if err != nil {
		return nil, err
	}
	if rc.hasAllowedFilter && !slices.Contains(rc.AllowedDrivers, driverID) {
		return nil, resourceapi.NewProblem("AccessDenied", "当前目标未允许使用所请求的驱动。")
	}

	reqScope, ok := in.Action.RequiredScope()
	if !in.Action.Known() || !ok {
		return nil, resourceapi.NewProblem("InvalidQuery", "action 必须属于封闭动作集合（read、screenshot、click、input、navigate 或 verify）。")
	}

	target, err := validateTargetInput(in.Target)
	if err != nil {
		return nil, err
	}
	control, err := validateControlInput(in.Control)
	if err != nil {
		return nil, err
	}
	params, err := validateParamsInput(in.Action, target, control, in.Params)
	if err != nil {
		return nil, err
	}
	expected, err := validateExpectedInput(in.Expected)
	if err != nil {
		return nil, err
	}
	ttl, err := validateProposalTTL(in.TTLSeconds, s.maxProposalTTL)
	if err != nil {
		return nil, err
	}

	// 校验驱动状态与版本绑定（仅查询注册表元数据，绝不调用任何驱动执行或观察接口）。
	if err := s.verifyDriverReady(driverID, driverVersion, in.Action, reqScope); err != nil {
		return nil, err
	}

	req := interaction.ProposeRequest{
		Caller:        rc.caller,
		GoalID:        rc.GoalID,
		GoalRevision:  rc.GoalRevision,
		Subject:       rc.Subject,
		ProjectID:     rc.ProjectID,
		RunID:         rc.RunID,
		StepID:        rc.StepID,
		DriverID:      driverID,
		DriverVersion: driverVersion,
		Target:        target,
		Control:       control,
		Action:        in.Action,
		Params:        params,
		Expected:      expected,
		TTL:           ttl,
	}

	proposal, err := s.backend.Propose(ctx, req)
	if err != nil {
		return nil, mapInteractionError(err)
	}
	if proposal.GoalID != rc.GoalID ||
		proposal.GoalRevision != rc.GoalRevision ||
		proposal.ProjectID != rc.ProjectID ||
		proposal.Subject != rc.Subject ||
		proposal.RunID != rc.RunID ||
		proposal.StepID != rc.StepID ||
		proposal.DriverID != driverID ||
		proposal.DriverVersion != driverVersion ||
		proposal.Action != in.Action {
		return nil, resourceapi.NewProblem("AccessDenied", "后台返回提案的上下文与当前受信绑定不一致，已拒绝返回。")
	}
	if proposal.Status != interaction.ProposalPending {
		return nil, resourceapi.NewProblem("DependencyUnavailable", "受控动作提案返回了非待确认状态，已拒绝放行。")
	}

	out := sanitizeProposalOutput(proposal)
	return &out, nil
}

func (s *Service) verifyDriverReady(driverID, driverVersion string, action interaction.ActionKind, reqScope interaction.Scope) error {
	for _, st := range s.backend.ListDrivers() {
		if strings.TrimSpace(st.Descriptor.ID) != driverID {
			continue
		}
		if !st.Enabled {
			return resourceapi.NewProblem("AccessDenied", "目标驱动已停用。")
		}
		if !st.Available {
			return resourceapi.NewProblem("DependencyUnavailable", "目标驱动当前不可用。")
		}
		if strings.TrimSpace(st.Descriptor.Version) != driverVersion {
			return resourceapi.NewProblem("RevisionConflict", "驱动版本已变化，请重新发现驱动后提交新提案。")
		}
		if !slices.Contains(st.Descriptor.Actions, action) {
			return resourceapi.NewProblem("InvalidQuery", "目标驱动不支持该受控动作类型。")
		}
		if !slices.Contains(st.Descriptor.Scopes, reqScope) {
			return resourceapi.NewProblem("InvalidQuery", "目标驱动未声明支持该动作所需的独立权限作用域。")
		}
		return nil
	}
	return resourceapi.NewProblem("DependencyUnavailable", "目标驱动未登记或当前不可用。")
}

// Receipt 查询当前受信目标下的脱敏执行回执，绝不暴露跨目标数据、截图正文或私密内容。
func (s *Service) Receipt(ctx context.Context, binding resourceapi.Binding, in ReceiptInput) (*ReceiptOutput, error) {
	rc, err := s.resolveAndVerify(ctx, binding, modeReceipt)
	if err != nil {
		return nil, err
	}
	receiptID, err := validateID(in.ReceiptID, "receipt_id")
	if err != nil {
		return nil, err
	}

	mr, err := s.backend.GetModelReceipt(ctx, rc.caller, rc.GoalID, receiptID)
	if err != nil {
		return nil, mapInteractionError(err)
	}
	if strings.TrimSpace(mr.GoalID) == "" || mr.GoalID != rc.GoalID {
		return nil, resourceapi.NewProblem("AccessDenied", "回执归属目标与当前受信目标不一致，已拦截跨目标访问。")
	}

	out := sanitizeReceiptOutput(mr)
	return &out, nil
}
