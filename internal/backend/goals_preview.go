package backend

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"teda/internal/goalcheck"
	"teda/internal/presales"
	"teda/internal/recall"
	"teda/internal/selection"
	"teda/internal/uiprotocol"
)

// goalsPreview 处理 ui.goals.preview：以草稿与可选维度为输入，复用 suggestSuitesFor 的授权目录、召回、
// 选用与返回前复核流程给出真实候选，并按当前登记状态投影执行组合与缺口。
// 全程只读：不打开目标簿、不创建 Topic/Goal/任务/授权/对话，不改变任何套件绑定，不触发审批或计费。
func (s *Service) goalsPreview(ctx context.Context, args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
	out := uiprotocol.GoalsPreviewOut{ManualOptions: []uiprotocol.GoalsPreviewManualOption{}}
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return out, prob
	}
	if s.isClosed() {
		return out, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}

	draft := uiprotocol.GoalStartDraft{
		Title:       strings.TrimSpace(args.Draft.Title),
		Objective:   strings.TrimSpace(args.Draft.Objective),
		Constraints: cleanGoalStartStrings(args.Draft.Constraints),
		Acceptance:  cleanGoalStartStrings(args.Draft.Acceptance),
		Note:        strings.TrimSpace(args.Draft.Note),
	}
	if draft.Title == "" && draft.Objective == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "目标草稿缺少题名或正文（draft.title / draft.objective）。", false)
	}
	if len(draft.Title)+len(draft.Objective) > uiprotocol.TaskGoalMaxBytes {
		return out, problem(uiprotocol.CodeBudgetExceeded, "目标草稿超出长度上限。", false)
	}
	var dims uiprotocol.BoardDimensions
	if args.Dimensions != nil {
		var prob *uiprotocol.Problem
		dims, prob = validateBoardDimensions(*args.Dimensions)
		if prob != nil {
			return out, prob
		}
		if !boardDimsEmpty(dims) {
			out.Dimensions = &dims
		}
	}
	parsedPresales, prob := parsePresalesDemandArgs(args.Presales)
	if prob != nil {
		return out, prob
	}
	out.Draft = draft
	out.Workspace = s.previewWorkspace()

	if args.Review != nil {
		return s.previewReviewedGoal(ctx, out, args)
	}

	// 1. 当前真实授权目录：只决定可见性与缺口，不在此处授予任何权限。
	live, err := s.loadLiveSuites(ctx)
	if err != nil {
		return out, mapError(ctx, err, "预置套件目录读取失败。")
	}

	// 2. 复用目标推荐的同一流程；草稿主体只携带本次输入，没有目标簿与任何既有授权可借用。
	// 将本次预览起始读取的授权快照纳入返回前复核：即便撤权发生在首次读快照与 suggestSuitesFor
	// 内部读快照之间，也会在复核阶段整份拦截，绝不用过期的 live 快照投影执行组合或手选项。
	subj := draftSuggestSubject(s.boardWorkspaceID(), draft, dims)
	subj.recheck = func() error {
		return s.verifyPreviewLiveSnapshot(ctx, live)
	}
	sug, prob := s.suggestSuitesFor(ctx, subj, dims)
	switch {
	case prob == nil:
		// 草稿没有持久目标：对外不冒充目标 ID 与修订；返回前复核已覆盖执行中的撤权与目录变化。
		sug.GoalID, sug.Revision = "", 0
		out.Suggestion = sug
		out.Resources = sug.Resources
	case prob.Code == uiprotocol.CodeAccessDenied && len(live.entryIDs) == 0:
		// 请求开始时授权目录即为空：不生成套件推荐，也不借用其他目标的授权；
		// 仍实时核验知识、已核验经验与工作区工具状态及缺口，并给出手选状态与咨询说明。
		out.Notes = append(out.Notes, "预置套件当前未获授权或已停用，本次未生成推荐；可继续补充需求或在授权后手选套件。")
		res, resProb := s.suggestContextResources(ctx, resourceSuggestInput{
			subject:    subj,
			queryScope: "draft",
			dims:       dims,
			live:       live,
			hook:       s.suggestHook(),
			checkLive: func(checkCtx context.Context) error {
				return s.verifyPreviewLiveSnapshot(checkCtx, live)
			},
		})
		if resProb != nil {
			return out, resProb
		}
		out.Resources = res
	case prob.Code == uiprotocol.CodeAccessDenied:
		// 开始时有授权、计算中被撤权或停用：与目标推荐一致，整份结果拦截并明确告知。
		return out, prob
	default:
		return out, prob
	}

	// 3. 执行组合、客服单店资料实时重检与手选项均按当前登记状态投影，不自动选用任何一项，也不回退演示。
	out.Execution = s.previewExecution(live)
	if !parsedPresales.provided && dims.Stage != "presales" && dims.Deliverable != "reviewable_reply" &&
		(out.Suggestion == nil || out.Suggestion.Recommended != uiprotocol.SuiteCustomerServiceID) {
		requiredChecks := domainRequiredChecks(args.Draft.RequiredChecks)
		hasConditions := len(draft.Acceptance) > 0 || (len(requiredChecks) > 0 && goalcheck.ValidateRequiredChecks(requiredChecks) == nil)
		out.Scope = previewGoalScope(out.Suggestion, live, hasConditions)
	}
	var presalesRef *PresalesMaterialRef
	if _, ok := live.entriesByID[selection.EntryPresalesSuite]; ok {
		ref, _, _ := s.resolvePresalesMaterialWithCatalog(ctx, nil, true)
		presalesRef = &ref
		matOut := materialsOutFromRef(ref)
		out.PresalesMaterials = &matOut
		defCur := strings.TrimSpace(ref.Currency)
		if defCur == "" && ref.Mode == uiprotocol.PresalesModeDemo && ref.Available {
			defCur = "CNY"
		}
		if parsedPresales.provided {
			merged := parsedPresales.demand
			words := strings.TrimSpace(draft.Objective)
			if words == "" {
				words = strings.TrimSpace(draft.Title)
			}
			if interp, err := presalesGoalTextDemandInterpreter(ctx, presales.DemandInput{
				CustomerWords:   words,
				AuthorizedStore: strings.TrimSpace(ref.Store),
				AuthorizedTeam:  strings.TrimSpace(ref.Team),
				CurrencyHint:    defCur,
			}); err == nil {
				merged = presales.MergeCustomerDemand(&parsedPresales.demand, nil, &interp)
			}
			out.PresalesDemand = projectPresalesDemandOut(&merged, defCur)
		} else if out.Suggestion != nil && out.Suggestion.Recommended == uiprotocol.SuiteCustomerServiceID {
			words := strings.TrimSpace(draft.Objective)
			if words == "" {
				words = strings.TrimSpace(draft.Title)
			}
			if interp, err := presalesGoalTextDemandInterpreter(ctx, presales.DemandInput{
				CustomerWords:   words,
				AuthorizedStore: strings.TrimSpace(ref.Store),
				AuthorizedTeam:  strings.TrimSpace(ref.Team),
				CurrencyHint:    defCur,
			}); err == nil {
				out.PresalesDemand = projectPresalesDemandOut(&interp, defCur)
			}
		}
	}
	out.ManualOptions = s.previewManualOptions(live, out.Execution, presalesRef)
	// 返回前复核本次预览依据的授权目录快照，覆盖推荐返回后、投影组装期间的并发撤权或修订变化。
	if err := s.verifyPreviewLiveSnapshot(ctx, live); err != nil {
		return uiprotocol.GoalsPreviewOut{ManualOptions: []uiprotocol.GoalsPreviewManualOption{}}, suggestGuardProblem(ctx, "", err, true)
	}
	if out.Notes == nil {
		out.Notes = []string{}
	}
	if presalesRef != nil && (parsedPresales.provided || (out.Suggestion != nil && out.Suggestion.Recommended == uiprotocol.SuiteCustomerServiceID)) {
		authStore := presalesAuthorizedStore
		if presalesRef.Mode == uiprotocol.PresalesModeFormal && presalesRef.Available && strings.TrimSpace(presalesRef.Store) != "" {
			authStore = strings.TrimSpace(presalesRef.Store)
		}
		var policyProb *uiprotocol.Problem
		if parsedPresales.provided {
			policyProb = validatePresalesDemandPolicy(parsedPresales, authStore)
		}
		if policyProb == nil && presalesRef.Available && parsedPresales.demand.Fit == nil {
			policyProb = validatePresalesDraftScopeForAuthorized(presalesScopeDraft(draft, parsedPresales), authStore)
		}
		if policyProb != nil {
			out.Notes = append(out.Notes, "顾客条件政策预检拦截："+policyProb.Message)
		} else {
			if parsedPresales.provided && parsedPresales.expectedRev != "" && presalesRef.FormalImported && presalesRef.Revision > 0 && strconv.Itoa(presalesRef.Revision) != parsedPresales.expectedRev {
				out.Notes = append(out.Notes, fmt.Sprintf("单店资料修订已变化：预期 v%s，当前生效 v%d，确认执行时将按最新修订重新核实。", parsedPresales.expectedRev, presalesRef.Revision))
			}
			if parsedPresales.provided && parsedPresales.expectedDigest != "" && presalesRef.FormalImported && presalesRef.SourceDigest != "" && presalesRef.SourceDigest != parsedPresales.expectedDigest {
				out.Notes = append(out.Notes, "单店资料源摘要已变化，确认执行时需重新核实。")
			}
			if out.PresalesDemand != nil && len(out.PresalesDemand.Missing) > 0 {
				out.Notes = append(out.Notes, "尚缺必要顾客条件（"+strings.Join(out.PresalesDemand.Missing, "、")+"），确认执行后将在原目标先追问澄清，确认前不查询商品。")
			} else if out.PresalesDemand != nil {
				out.Notes = append(out.Notes, "必要顾客条件已齐备，确认执行后将直接按当前授权资料取证、选款、起草并复核，无缺项不拦。")
			}
		}
	}
	for i := range out.ManualOptions {
		if out.ManualOptions[i].SuiteID == uiprotocol.SuiteCustomerServiceID {
			if out.ManualOptions[i].Status == uiprotocol.GoalsPreviewReady {
				out.Notes = append(out.Notes, "客服套件可直接确认执行，不需要编程执行档位、工程或验收器；草稿仅待人工审核，不会发送。")
			} else if out.ManualOptions[i].Status == uiprotocol.GoalsPreviewNeedsConfig {
				out.Notes = append(out.Notes, "客服套件尚未配置有效正式单店资料（默认不启用合成演示）；请先在单店资料管理（终端按 F2 进入，或网页工作台）完成目录预检并确认发布后再执行。")
			}
			break
		}
	}
	out.Notes = append(out.Notes, "当前页面仅查看任务建议。后台会在确认执行时按授权目录与登记状态重新核验。")
	return out, nil
}

func previewGoalScope(suggestion *uiprotocol.SuiteSuggestion, live liveSuiteSnapshot, hasConditions bool) *uiprotocol.GoalsPreviewScopeOut {
	out := &uiprotocol.GoalsPreviewScopeOut{
		Status:              uiprotocol.GoalsPreviewPlanningOnly,
		Summary:             "当前需求尚未匹配到可承接的已登记套件。可以先规划、补充交付要求，或明确选择已登记能力及其适用范围。",
		VerificationStatus:  uiprotocol.GoalsPreviewVerificationUndefined,
		VerificationSummary: "当前草稿缺少明确验收条件。请先说明如何判断交付达标。",
	}
	if hasConditions {
		out.VerificationStatus = uiprotocol.GoalsPreviewVerificationUnproven
		out.VerificationSummary = "草稿已有验收条件，仍需核对对应的独立检查及实际结果。"
	}
	// 补查可以提供候选。这里只用确定性规则命中说明契约适用范围。
	if suggestion == nil || suggestion.DecidedBy != string(recall.SourceTree) {
		return out
	}
	entry, ok := live.entriesByID[suiteSelectionEntryIDs[suggestion.Recommended]]
	if !ok || entry.info.SuiteRevision != suggestion.RecommendedRev {
		return out
	}
	out.Status = uiprotocol.GoalsPreviewContractMatch
	out.SuiteID, out.SuiteRevision, out.ArtifactType = entry.info.SuiteID, entry.info.SuiteRevision, entry.info.ArtifactType
	out.Summary = "匹配已登记能力。"
	if entry.info.SuiteID == uiprotocol.SuiteCodingID {
		out.Summary = "匹配通用编程。交付限于登记工程中的可复核代码补丁，执行前仍需确认授权。"
	}
	return out
}

// verifyPreviewLiveSnapshot 核对预览起始快照至今未被撤权、停用或变更目录/授权修订。
// 与 board_suggest.go 的 checkLive 保持同一拦截口径：原有任一授权套件消失返回 ErrAccessDenied，
// 修订变化返回 ErrSnapshotStale。
func (s *Service) verifyPreviewLiveSnapshot(ctx context.Context, initial liveSuiteSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.isClosed() {
		return recall.ErrCancelled
	}
	curLive, err := s.loadLiveSuites(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(initial.entryIDs, func(prevID string) bool {
		_, stillOK := curLive.entriesByID[prevID]
		return !stillOK
	}) {
		return fmt.Errorf("%w: 预置套件未获授权、已撤销或已停用", recall.ErrAccessDenied)
	}
	if curLive.authRev != initial.authRev || curLive.catalogRev != initial.catalogRev {
		return fmt.Errorf("%w: 预置套件目录或授权修订已变化", recall.ErrSnapshotStale)
	}
	return nil
}

func (s *Service) previewWorkspace() *uiprotocol.WorkspaceIdentityOut {
	ws := s.workspaceIdentity()
	// 旧多工程待核对记录不属于本次草稿预览的可见资料。
	ws.LegacyCandidates = nil
	return &ws
}

// draftSuggestSubject 把草稿投影为推荐主体：ID 为内容指纹，不触碰目标簿，也没有可复核的持久修订。
func draftSuggestSubject(wsID string, draft uiprotocol.GoalStartDraft, dims uiprotocol.BoardDimensions) suggestSubject {
	query := buildDraftQueryText(draft)
	return suggestSubject{
		id:           "draft-" + shortHash("", wsID+"|"+query+"|"+formatBoardDimsSummary(dims), 12),
		queryText:    query,
		stateSummary: buildDraftStateSummary(draft),
	}
}

// buildDraftQueryText 与 buildGoalQueryText 口径一致：题名、正文、约束与验收条件逐项去空白后以换行连接。
func buildDraftQueryText(d uiprotocol.GoalStartDraft) string {
	items := make([]string, 0, 2+len(d.Constraints)+len(d.Acceptance))
	items = append(items, d.Title, d.Objective)
	items = append(items, d.Constraints...)
	items = append(items, d.Acceptance...)
	return joinNonEmpty(items...)
}

func buildDraftStateSummary(d uiprotocol.GoalStartDraft) string {
	return joinNonEmpty("目标标题："+d.Title, "目标正文："+d.Objective)
}

func joinNonEmpty(items ...string) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		if t := strings.TrimSpace(item); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// previewExecution 复用 ui.tasks.options 的登记投影给出编程套件当前可见的 Agent/模型/工程/验收组合。
// 任一缺口都如实列出，不暗设执行者，也不把登记但不可用的档位当作可用。
func (s *Service) previewExecution(live liveSuiteSnapshot) *uiprotocol.GoalsPreviewExecutionOut {
	if _, ok := live.entriesByID[selection.EntryCodingSuite]; !ok {
		return nil
	}
	if s.tasks == nil {
		return &uiprotocol.GoalsPreviewExecutionOut{
			Available: false, Reason: "后台没有任务运行时。",
			Profiles: []uiprotocol.TaskProfileOut{}, Workspaces: []uiprotocol.TaskWorkspaceOut{}, Verifiers: []uiprotocol.TaskVerifierOut{}, Combinations: []uiprotocol.TaskCombinationOut{},
			Gaps: []string{"未连接执行服务"},
		}
	}
	opts, prob := s.tasks.options(uiprotocol.TasksOptionsArgs{}, *s.previewWorkspace())
	if prob != nil {
		return &uiprotocol.GoalsPreviewExecutionOut{
			Available: false, Reason: prob.Message,
			Profiles: []uiprotocol.TaskProfileOut{}, Workspaces: []uiprotocol.TaskWorkspaceOut{}, Verifiers: []uiprotocol.TaskVerifierOut{}, Combinations: []uiprotocol.TaskCombinationOut{},
			Gaps: []string{"执行登记不可用"},
		}
	}
	out := &uiprotocol.GoalsPreviewExecutionOut{
		Reason:         opts.Capabilities.Reason,
		ConfigRevision: opts.ConfigRevision,
		Profiles:       opts.Profiles,
		Workspaces:     opts.Workspaces,
		Verifiers:      opts.Verifiers,
		Combinations:   opts.Combinations,
	}
	if out.Profiles == nil {
		out.Profiles = []uiprotocol.TaskProfileOut{}
	}
	if out.Workspaces == nil {
		out.Workspaces = []uiprotocol.TaskWorkspaceOut{}
	}
	if out.Verifiers == nil {
		out.Verifiers = []uiprotocol.TaskVerifierOut{}
	}
	if out.Combinations == nil {
		out.Combinations = []uiprotocol.TaskCombinationOut{}
	}
	if !opts.Capabilities.ExecutionAvailable {
		out.Gaps = append(out.Gaps, "未连接执行服务")
	}
	if !slices.ContainsFunc(out.Profiles, func(p uiprotocol.TaskProfileOut) bool { return p.Available }) {
		out.Gaps = append(out.Gaps, "没有实际可用的执行档位（Agent/模型）")
	}
	if len(out.Workspaces) == 0 {
		out.Gaps = append(out.Gaps, "没有已登记的编码工程")
	}
	if len(out.Combinations) == 0 {
		out.Gaps = append(out.Gaps, "没有与工程绑定的独立验收器")
	}
	out.Available = len(out.Gaps) == 0
	if out.Available {
		out.Reason = ""
	}
	return out
}

// previewManualOptions 按固定顺序列出两条预置套件的真实状态；未授权套件只说明不可选用，不暴露其资料。
func (s *Service) previewManualOptions(live liveSuiteSnapshot, exec *uiprotocol.GoalsPreviewExecutionOut, presalesRef *PresalesMaterialRef) []uiprotocol.GoalsPreviewManualOption {
	opts := make([]uiprotocol.GoalsPreviewManualOption, 0, len(builtinBoardSuites))
	for _, info := range builtinBoardSuites {
		entryID := suiteSelectionEntryIDs[info.SuiteID]
		opt := uiprotocol.GoalsPreviewManualOption{
			SuiteID: info.SuiteID, SuiteRevision: info.SuiteRevision, Name: info.Name,
			Status: uiprotocol.GoalsPreviewNeedsAuthorization, StatusLabel: "待授权",
			Reason: "该预置套件当前不在本工作区的授权目录内或已停用，不能选用，也不会被推荐。",
		}
		le, ok := live.entriesByID[entryID]
		if !ok {
			opts = append(opts, opt)
			continue
		}
		opt.Summary, opt.Mode = le.info.Summary, le.info.Mode
		opt.Required = slices.Clone(le.docs.Requires)
		opt.Effects = slices.Clone(le.info.Effects)
		switch info.SuiteID {
		case uiprotocol.SuiteCodingID:
			opt.Entry = "确认后经 ui.goals.start 绑定持久 Topic/Goal，进入编程 DAG 与独立验收。"
			if exec != nil {
				for _, p := range exec.Profiles {
					if p.Available && !slices.Contains(opt.Agents, p.Agent) && p.Agent != "" {
						opt.Agents = append(opt.Agents, p.Agent)
					}
				}
				switch {
				case exec.Available:
					opt.Status, opt.StatusLabel = uiprotocol.GoalsPreviewReady, "配置可用"
					opt.Reason = "执行服务、执行档位、编码工程与独立验收器已登记。选择此能力时，交付范围限于可复核的代码补丁，仍需显式确认。"
				default:
					opt.Status, opt.StatusLabel = uiprotocol.GoalsPreviewNeedsConfig, "待配置"
					opt.Reason = "套件已授权，但执行条件未齐：" + strings.Join(exec.Gaps, "、") + "。"
				}
			}
		case uiprotocol.SuiteCustomerServiceID:
			opt.Entry = "确认后经 ui.goals.start 创建或复用持久 Topic/Goal，生成待人工审核草稿（不发送、不建单）；也可经看板 start_work 发起。"
			switch {
			case presalesRef != nil && presalesRef.Mode == uiprotocol.PresalesModeFormal && presalesRef.Available:
				opt.Status, opt.StatusLabel = uiprotocol.GoalsPreviewReady, "已就绪"
				opt.Reason = fmt.Sprintf("套件与同工程已发布正式单店资料已实时核实（店铺 %s / 团队 %s / 版本 v%d / 来源 %s）；草稿仍需人工审核，不会发送。",
					presalesRef.Store, presalesRef.Team, presalesRef.Revision, presalesRef.Source)
			case presalesRef != nil && presalesRef.Mode == uiprotocol.PresalesModeDemo && presalesRef.Available:
				opt.Status, opt.StatusLabel = uiprotocol.GoalsPreviewReady, "已就绪"
				opt.Reason = "套件与授权目录资料已核实；当前为用户显式选择的合成演示资料（T61 正式单店资料可随时导入替换），草稿仅用于人工审核演练，不得作为真实对客资料。"
			default:
				opt.Status, opt.StatusLabel = uiprotocol.GoalsPreviewNeedsConfig, "待配置"
				if presalesRef != nil && strings.TrimSpace(presalesRef.ProblemReason) != "" {
					opt.Reason = presalesRef.ProblemReason
				} else {
					opt.Reason = "套件已授权，但当前工作空间尚未发布有效正式单店资料且未显式选择演示模式（不会自动回退到模拟事实）。"
				}
			}
		}
		opts = append(opts, opt)
	}
	return opts
}
