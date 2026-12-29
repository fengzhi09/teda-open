package tui

import (
	"fmt"
	"strings"

	"teda/internal/uiprotocol"
)

// resourceSuggestIntro 是展开详情时的统一说明：资源建议全部来自后台只读召回，
// 不会自动安装、授权、绑定或向外发送私有上下文。
const resourceSuggestIntro = "【资源与能力建议 · 按当前授权目录与登记状态只读核实；不会自动安装、授权、绑定或外发私有上下文】"

// resourceSuggestExpandHint 是折叠态下说明如何展开的提示。
const resourceSuggestExpandHint = "（F9 或回复“展开资源建议”查看套件/模型/工具/知识/经验候选详情）"

// planResources 提取方案中的资源召回快照，优先取 Preview.Resources，其次回退 Suggestion.Resources。
func planResources(plan *GoalPlan) *uiprotocol.ResourceSuggestions {
	if plan == nil {
		return nil
	}
	if plan.Preview.Resources != nil {
		return plan.Preview.Resources
	}
	if plan.Preview.Suggestion != nil && plan.Preview.Suggestion.Resources != nil {
		return plan.Preview.Suggestion.Resources
	}
	return nil
}

// resourceGroupTitle 返回三类候选的固定中文名称，顺序与后台一致。
func resourceGroupTitle(kind string) string {
	switch strings.TrimSpace(kind) {
	case uiprotocol.SuggestedResourceKindKnowledge:
		return "知识"
	case uiprotocol.SuggestedResourceKindExperience:
		return "核验经验"
	case uiprotocol.SuggestedResourceKindTool:
		return "工具"
	default:
		return "其他"
	}
}

func isResourceCandidateAutoPrepare(cand uiprotocol.SuggestedResourceCandidate) bool {
	if cand.Available || strings.TrimSpace(cand.Status) != uiprotocol.ResourceCandidateNeedsConfig {
		return false
	}
	lbl := strings.TrimSpace(cand.StatusLabel)
	return strings.Contains(lbl, "自动准备") || strings.Contains(lbl, "待启动")
}

func countResourceCandidates(candidates []uiprotocol.SuggestedResourceCandidate) (ready, autoPrepare, unavailable int) {
	for _, cand := range candidates {
		if cand.Available && strings.TrimSpace(cand.Status) == uiprotocol.ResourceCandidateReady {
			ready++
		} else if isResourceCandidateAutoPrepare(cand) {
			autoPrepare++
		} else {
			unavailable++
		}
	}
	return ready, autoPrepare, unavailable
}

// resourceGroupStateText 把单组召回状态压缩成一句不夸大的说明。
// 关键约束：未配置时必须说明“未检索”，绝不把未配置资源说成查过；不可用工具绝不说成具备；
// 已返回候选时绝不误报“检索通道故障，未返回候选”。
func resourceGroupStateText(group uiprotocol.ResourceSuggestionGroup) string {
	status := strings.TrimSpace(group.Status)
	total := len(group.Candidates)
	readyCnt, autoPrepCnt, unavailCnt := countResourceCandidates(group.Candidates)
	degradedSuffix := func() string {
		if group.Degraded {
			return "（仅维度/关键词召回）"
		}
		return ""
	}
	switch {
	case !group.Configured:
		return "未配置（未检索）"
	case status == uiprotocol.ResourceCandidateNeedsAuthorization:
		return "待授权（已拦截，未返回候选）"
	case !group.Available && group.Degraded && total == 0:
		return "不可用（检索通道故障，未返回候选）"
	case status == uiprotocol.ResourceCandidateUnverified:
		if total > 0 {
			return fmt.Sprintf("未核验（%d 项待核验，不可直接使用）", total)
		}
		return "未核验（未返回可用候选）"
	case status == uiprotocol.ResourceCandidateUnavailable:
		if total > 0 {
			return fmt.Sprintf("%d 项不可用（不具备）", total)
		}
		return "不可用（未返回候选）"
	case total == 0:
		if !group.Available && status == uiprotocol.ResourceCandidateNeedsConfig {
			return "待配置（不可用）"
		}
		if status == uiprotocol.ResourceCandidateEmpty {
			return "已检索无匹配"
		}
		if status == uiprotocol.ResourceCandidateReady && group.Available {
			return "已就绪（当前无匹配候选）"
		}
		return firstNonEmpty(SafeText(group.StatusLabel), SafeText(status), "状态待核实")
	case readyCnt > 0 && autoPrepCnt > 0 && unavailCnt > 0:
		return fmt.Sprintf("%d 项就绪 / %d 项确认后自动准备 / %d 项不可用", readyCnt, autoPrepCnt, unavailCnt) + degradedSuffix()
	case readyCnt > 0 && autoPrepCnt > 0:
		return fmt.Sprintf("%d 项就绪 / %d 项确认后自动准备", readyCnt, autoPrepCnt) + degradedSuffix()
	case readyCnt > 0 && unavailCnt > 0:
		text := fmt.Sprintf("%d 项就绪 / %d 项不可用", readyCnt, unavailCnt)
		if group.Degraded {
			text += "（通道降级）"
		}
		return text
	case readyCnt > 0:
		text := fmt.Sprintf("%d 项已就绪", readyCnt)
		if group.Degraded {
			text += "（通道降级）"
		}
		return text
	case autoPrepCnt > 0 && unavailCnt > 0:
		return fmt.Sprintf("%d 项确认后自动准备 / %d 项待配置", autoPrepCnt, unavailCnt) + degradedSuffix()
	case autoPrepCnt > 0:
		return fmt.Sprintf("%d 项确认后自动准备", autoPrepCnt) + degradedSuffix()
	case status == uiprotocol.ResourceCandidateNeedsConfig:
		lbl := firstNonEmpty(SafeText(group.StatusLabel), "待配置")
		if strings.Contains(lbl, "自动准备") || strings.Contains(lbl, "待启动") {
			return fmt.Sprintf("%d 项%s", total, lbl) + degradedSuffix()
		}
		return fmt.Sprintf("%d 项待配置（未就绪）", total) + degradedSuffix()
	default:
		return fmt.Sprintf("%d 项不可用（%s）", unavailCnt, firstNonEmpty(SafeText(group.StatusLabel), SafeText(status), "不具备")) + degradedSuffix()
	}
}

// resourceCandidateStateText 返回单条候选的可用性与原因，不省略不可用原因。
func resourceCandidateStateText(cand uiprotocol.SuggestedResourceCandidate) string {
	state := firstNonEmpty(SafeText(cand.StatusLabel), SafeText(cand.Status), "状态待核实")
	if !cand.Available || strings.TrimSpace(cand.Status) != uiprotocol.ResourceCandidateReady {
		if !strings.Contains(state, "不可用") && !strings.Contains(state, "待配置") &&
			!strings.Contains(state, "待授权") && !strings.Contains(state, "未核验") &&
			!strings.Contains(state, "待启动") && !strings.Contains(state, "自动准备") {
			state += "·不可用"
		}
	}
	if reason := strings.TrimSpace(SafeText(cand.Reason)); reason != "" {
		state += "：" + reason
	}
	return state
}

// formatResourceSuggestSummary 生成默认折叠态的单行摘要。
// 返回空串表示后台本次没有返回资源建议，界面不得据此声称“已查过”。
func formatResourceSuggestSummary(res *uiprotocol.ResourceSuggestions) string {
	if res == nil {
		return ""
	}
	groups := []uiprotocol.ResourceSuggestionGroup{res.Knowledge, res.Experiences, res.Tools}
	parts := make([]string, 0, len(groups))
	for _, group := range groups {
		title := resourceGroupTitle(group.Kind)
		if title == "" {
			continue
		}
		parts = append(parts, title+" "+resourceGroupStateText(group))
	}
	if len(parts) == 0 {
		return ""
	}
	line := "资源建议（可选参考）：" + strings.Join(parts, " · ")
	if scope := strings.TrimSpace(res.QueryScope); scope == "draft" {
		line += "（按本次草稿召回）"
	}
	return line
}

// resourceScopeText 描述候选的授权适用范围与隔离边界，全部为后台已脱敏元数据。
func resourceScopeText(scope uiprotocol.SuggestedResourceScope) string {
	var parts []string
	if kind := resourceScopeKindLabel(scope.Kind); kind != "" {
		parts = append(parts, kind)
	}
	if ws := strings.TrimSpace(scope.WorkspaceID); ws != "" {
		parts = append(parts, "工作区 "+goalDisplayID(ws))
	}
	if taskID := strings.TrimSpace(scope.TaskID); taskID != "" {
		parts = append(parts, "任务 "+goalDisplayID(taskID))
	}
	if purpose := strings.TrimSpace(scope.Purpose); purpose != "" {
		parts = append(parts, "用途 "+SafeText(purpose))
	}
	if suite := strings.TrimSpace(scope.SuiteID); suite != "" {
		parts = append(parts, "套件 "+goalDisplayID(suite))
	}
	if store := strings.TrimSpace(scope.Store); store != "" {
		parts = append(parts, "单店 "+SafeText(store))
	}
	if len(scope.Actions) > 0 {
		parts = append(parts, "动作 "+strings.Join(scope.Actions, "/"))
	}
	if len(scope.Scopes) > 0 {
		parts = append(parts, "权限 "+strings.Join(scope.Scopes, "/"))
	}
	if note := strings.TrimSpace(scope.IsolationNote); note != "" {
		parts = append(parts, SafeText(note))
	}
	return strings.Join(parts, " · ")
}

func resourceScopeKindLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case "workspace":
		return "当前工作区"
	case "task":
		return "当前任务"
	case "suite":
		return "当前套件"
	case "store":
		return "当前单店"
	case "driver":
		return "当前受控驱动"
	case "":
		return ""
	default:
		return SafeText(kind)
	}
}

// resourceSourceText 描述候选的稳定来源与版本，只使用后台返回的脱敏定位信息。
func resourceSourceText(src uiprotocol.SuggestedResourceSource) string {
	var parts []string
	if service := strings.TrimSpace(src.Service); service != "" {
		parts = append(parts, SafeText(service))
	}
	if ref := strings.TrimSpace(src.Ref); ref != "" {
		parts = append(parts, "引用 "+goalDisplayID(ref))
	}
	if itemID := strings.TrimSpace(src.ItemID); itemID != "" {
		parts = append(parts, "对象 "+SafeText(itemID))
	}
	if version := strings.TrimSpace(src.Version); version != "" {
		parts = append(parts, "版本 "+SafeText(version))
	}
	if upstream := strings.TrimSpace(src.UpstreamVersion); upstream != "" {
		parts = append(parts, "上游版本 "+SafeText(upstream))
	}
	if snapshot := strings.TrimSpace(src.SnapshotRef); snapshot != "" {
		parts = append(parts, "快照 "+goalDisplayID(snapshot))
	}
	if release := strings.TrimSpace(src.ReleaseRef); release != "" {
		parts = append(parts, "发布 "+goalDisplayID(release))
	}
	if idx := strings.TrimSpace(src.IndexRevision); idx != "" {
		parts = append(parts, "索引修订 "+SafeText(idx))
	}
	if host := strings.TrimSpace(src.EndpointHost); host != "" {
		parts = append(parts, "主机 "+SafeText(host))
	}
	return strings.Join(parts, " · ")
}

// resourceBasisText 描述标签依据、召回通道与匹配层级，供用户核对“为什么是这一条”。
func resourceBasisText(cand uiprotocol.SuggestedResourceCandidate) string {
	var parts []string
	if len(cand.EvidenceTags) > 0 {
		parts = append(parts, "标签 "+strings.Join(cand.EvidenceTags, "、"))
	}
	if len(cand.RecallSources) > 0 {
		parts = append(parts, "召回 "+strings.Join(cand.RecallSources, "+"))
	}
	if level := strings.TrimSpace(cand.MatchLevel); level != "" {
		parts = append(parts, "匹配 "+SafeText(level))
	}
	return strings.Join(parts, " · ")
}

// resourceValidityText 描述候选的有效性与核验记录元数据（不含原文正文）。
func resourceValidityText(v uiprotocol.SuggestedResourceValidity) string {
	var parts []string
	if elig := strings.TrimSpace(v.Eligibility); elig != "" {
		parts = append(parts, "资格 "+SafeText(elig))
	}
	if v.Validation != nil {
		val := v.Validation
		if strings.EqualFold(val.SourceFaithfulness, "pass") &&
			strings.EqualFold(val.ProfessionalCorrectness, "pass") &&
			strings.EqualFold(val.TaskApplicability, "pass") {
			parts = append(parts, "三项核验通过")
		} else {
			parts = append(parts, fmt.Sprintf("核验(%s/%s/%s)",
				firstNonEmpty(SafeText(val.SourceFaithfulness), "-"),
				firstNonEmpty(SafeText(val.ProfessionalCorrectness), "-"),
				firstNonEmpty(SafeText(val.TaskApplicability), "-")))
		}
		if rec := strings.TrimSpace(val.RecordRef); rec != "" {
			parts = append(parts, "记录 "+goalDisplayID(rec))
		}
	} else if v.Verified {
		parts = append(parts, "已核验")
	}
	if v.AuthorizationRevision > 0 {
		parts = append(parts, fmt.Sprintf("授权 r%d", v.AuthorizationRevision))
	}
	if checked := strings.TrimSpace(v.CheckedAt); checked != "" {
		parts = append(parts, "核验于 "+SafeText(checked))
	}
	return strings.Join(parts, " · ")
}

// orderedResourceDetailGroups 突出与当前任务匹配到具体候选的分组，将未配置/无候选分组排在后面，
// 同桶内保持 知识 -> 核验经验 -> 工具 的稳定顺序。
func orderedResourceDetailGroups(res *uiprotocol.ResourceSuggestions) []uiprotocol.ResourceSuggestionGroup {
	raw := []uiprotocol.ResourceSuggestionGroup{res.Knowledge, res.Experiences, res.Tools}
	matched := make([]uiprotocol.ResourceSuggestionGroup, 0, len(raw))
	rest := make([]uiprotocol.ResourceSuggestionGroup, 0, len(raw))
	for _, g := range raw {
		if len(g.Candidates) > 0 {
			matched = append(matched, g)
		} else {
			rest = append(rest, g)
		}
	}
	return append(matched, rest...)
}

// formatResourceSuggestDetailLines 生成展开后的逐条资源候选详情：
// 每条给出可用性与原因、稳定来源与版本、适用范围、标签依据、核验状态与确实缺项。
func formatResourceSuggestDetailLines(res *uiprotocol.ResourceSuggestions, width int) []string {
	return formatResourceSuggestDetailLinesWithGaps(res, width, true)
}

func formatResourceSuggestDetailLinesWithGaps(res *uiprotocol.ResourceSuggestions, width int, includeGroupGaps bool) []string {
	if res == nil {
		return nil
	}
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}
	add(resourceSuggestIntro)
	if checkedAt := strings.TrimSpace(res.CheckedAt); checkedAt != "" {
		add("核实时间：" + SafeText(checkedAt) + "（确认执行时后台会重新核实）")
	}
	groups := orderedResourceDetailGroups(res)
	for _, group := range groups {
		title := resourceGroupTitle(group.Kind)
		if title == "" {
			continue
		}
		add(fmt.Sprintf("%s：%s", title, resourceGroupStateText(group)))
		if reason := strings.TrimSpace(SafeText(group.Reason)); reason != "" {
			add("  说明：" + reason)
		}
		for _, cand := range group.Candidates {
			name := strings.TrimSpace(SafeText(cand.Title))
			if name == "" {
				name = "未命名候选"
			}
			add("  · " + name + " [" + resourceCandidateStateText(cand) + "]")
			if src := resourceSourceText(cand.Source); src != "" {
				add("      来源：" + src)
			}
			if scope := resourceScopeText(cand.Scope); scope != "" {
				add("      适用范围：" + scope)
			}
			if basis := resourceBasisText(cand); basis != "" {
				add("      依据：" + basis)
			}
			if val := resourceValidityText(cand.Validity); val != "" {
				add("      核验：" + val)
			}
			if len(cand.Requires) > 0 {
				add("      需要：" + strings.Join(goalCapabilityLabels(cand.Requires), "、"))
			}
			if len(cand.Effects) > 0 {
				add("      影响：" + strings.Join(goalCapabilityLabels(cand.Effects), "、"))
			}
		}
		if includeGroupGaps {
			for _, gap := range group.Gaps {
				if clean := goalNaturalGap(gap); clean != "" {
					add("  可选缺项（不阻断启动）：" + clean)
				}
			}
		}
		for _, note := range group.ChannelNotes {
			if clean := goalNaturalGap(note); clean != "" {
				add("  通道说明：" + clean)
			}
		}
	}
	if len(lines) <= 1 {
		return nil
	}
	return lines
}

// collectOptionalResourceGaps 汇总资源/工具召回组中的可选参考缺项（与阻塞启动的缺口严格分开）。
func collectOptionalResourceGaps(res *uiprotocol.ResourceSuggestions, blockingGaps ...string) []string {
	if res == nil {
		return nil
	}
	var out []string
	for _, group := range []uiprotocol.ResourceSuggestionGroup{res.Knowledge, res.Experiences, res.Tools} {
		title := resourceGroupTitle(group.Kind)
		for _, gap := range group.Gaps {
			clean := goalNaturalGap(gap)
			if clean == "" || resourceGapCoveredByBlocking(clean, blockingGaps) {
				continue
			}
			out = appendUniqueText(out, title+"："+clean)
		}
	}
	return out
}

func resourceGapCoveredByBlocking(cleanGap string, blockingGaps []string) bool {
	if cleanGap == "" || len(blockingGaps) == 0 {
		return false
	}
	core := cleanGap
	for _, prefix := range []string{"编程执行工具缺口：", "售前资料工具缺口："} {
		if strings.HasPrefix(core, prefix) {
			core = strings.TrimSpace(strings.TrimPrefix(core, prefix))
			break
		}
	}
	for _, b := range blockingGaps {
		bn := goalNaturalGap(b)
		if bn == "" {
			continue
		}
		if bn == cleanGap || (core != "" && (bn == core || strings.Contains(bn, core) || strings.Contains(core, bn))) {
			return true
		}
	}
	return false
}

// hasResourceSuggestDetail 判断是否存在可展开的具体资源候选或缺口。
func hasResourceSuggestDetail(res *uiprotocol.ResourceSuggestions) bool {
	if res == nil {
		return false
	}
	for _, group := range []uiprotocol.ResourceSuggestionGroup{res.Knowledge, res.Experiences, res.Tools} {
		if !group.Configured || len(group.Candidates) > 0 || len(group.Gaps) > 0 ||
			len(group.ChannelNotes) > 0 || strings.TrimSpace(group.Reason) != "" {
			return true
		}
	}
	return false
}

// hasGoalPlanExpandableDetail 判断当前主对话方案是否具备可展开的套件、模型或资源候选详情。
func hasGoalPlanExpandableDetail(plan *GoalPlan) bool {
	if plan == nil {
		return false
	}
	if hasResourceSuggestDetail(planResources(plan)) {
		return true
	}
	if len(plan.Preview.ManualOptions) > 0 {
		return true
	}
	if plan.Preview.Suggestion != nil && len(plan.Preview.Suggestion.Candidates) > 0 {
		return true
	}
	if plan.Preview.Execution != nil && len(plan.Preview.Execution.Profiles) > 0 {
		return true
	}
	return false
}

// formatGoalPlanExpandableDetailLines 在主对话计划展开态展示完整的建议套件、L3/L2 模型、
// 工具、知识、核验经验具体候选，并明确区分阻塞原因与可选参考缺项。
func (m *model) formatGoalPlanExpandableDetailLines(plan *GoalPlan, width int) []string {
	if plan == nil {
		return nil
	}
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}

	add("── 能力与资源候选详情（只读 · 不替代选择/不自动安装/不自动授权/不外发私有上下文 · F9 收起）──")

	// 1. 建议套件与能力候选
	if sug := plan.Preview.Suggestion; sug != nil {
		head := "建议套件："
		switch {
		case sug.Unavailable:
			head += "建议通道不可用（" + firstNonEmpty(SafeText(sug.Reason), "暂不可用") + "）"
		case sug.NeedsClarify:
			head += "需用户澄清（不自动代选）"
			if p := strings.TrimSpace(sug.ClarifyPrompt); p != "" {
				head += " · " + SafeText(p)
			}
		case sug.Recommended != "":
			head += SafeText(sug.Recommended)
			if sug.RecommendedRev != "" {
				head += " " + SafeText(sug.RecommendedRev)
			}
			head += "（仅建议，需用户确认）"
		default:
			head += "无唯一推荐（由用户自行选择）"
		}
		if by := goalSuggestionSourceLabel(sug.DecidedBy); by != "" {
			head += " · 来源 " + by
		}
		add(head)
		for _, cand := range sug.Candidates {
			item := "  · 套件候选 " + firstNonEmpty(SafeText(cand.Name), SafeText(cand.SuiteID)) +
				"（" + SafeText(cand.SuiteID)
			if cand.SuiteRevision != "" {
				item += " " + SafeText(cand.SuiteRevision)
			}
			item += "）"
			if cand.MatchLevel != "" {
				item += " · 匹配 " + SafeText(cand.MatchLevel)
			}
			if len(cand.Sources) > 0 {
				item += " · 召回 " + strings.Join(cand.Sources, "+")
			}
			if cand.Reason != "" {
				item += "：" + SafeText(cand.Reason)
			}
			add(item)
		}
		for _, note := range sug.ChannelNotes {
			if clean := goalNaturalGap(note); clean != "" {
				add("  通道说明：" + clean)
			}
		}
	}
	if len(plan.Preview.ManualOptions) > 0 {
		targetSuiteID := strings.TrimSpace(plan.StartArgs.SuiteID)
		if targetSuiteID == "" && plan.Preview.Suggestion != nil && !plan.Preview.Suggestion.NeedsClarify {
			targetSuiteID = strings.TrimSpace(plan.Preview.Suggestion.Recommended)
		}
		clarifyMode := targetSuiteID == "" || (plan.Preview.Suggestion != nil && plan.Preview.Suggestion.NeedsClarify)

		renderManualOpt := func(opt uiprotocol.GoalsPreviewManualOption) {
			item := fmt.Sprintf("  · %s（%s %s）[%s]",
				firstNonEmpty(SafeText(opt.Name), SafeText(opt.SuiteID)),
				SafeText(opt.SuiteID), SafeText(opt.SuiteRevision),
				firstNonEmpty(SafeText(opt.StatusLabel), SafeText(opt.Status), "状态待核实"))
			if reason := goalNaturalGap(opt.Reason); reason != "" {
				item += "：" + reason
			}
			add(item)
			if len(opt.Required) > 0 {
				add("      所需能力：" + strings.Join(goalCapabilityLabels(opt.Required), "、"))
			}
			if len(opt.Effects) > 0 {
				add("      受控效果：" + strings.Join(goalCapabilityLabels(opt.Effects), "、"))
			}
			if len(opt.Agents) > 0 {
				add("      核实执行器：" + strings.Join(opt.Agents, "、"))
			}
		}

		if clarifyMode {
			add("当前授权目录中的套件选项（不自动代选）：")
			for _, opt := range plan.Preview.ManualOptions {
				renderManualOpt(opt)
			}
		} else {
			var primary []uiprotocol.GoalsPreviewManualOption
			var secondary []string
			for _, opt := range plan.Preview.ManualOptions {
				if strings.TrimSpace(opt.SuiteID) == targetSuiteID {
					primary = append(primary, opt)
				} else {
					secondary = append(secondary, fmt.Sprintf("%s（%s %s · %s）",
						firstNonEmpty(SafeText(opt.Name), SafeText(opt.SuiteID)),
						SafeText(opt.SuiteID), SafeText(opt.SuiteRevision),
						firstNonEmpty(SafeText(opt.StatusLabel), SafeText(opt.Status), "待核实")))
				}
			}
			if len(primary) > 0 {
				add("当前任务套件能力（不自动代选）：")
				for _, opt := range primary {
					renderManualOpt(opt)
				}
			}
			if len(secondary) > 0 {
				add("其他已授权套件（本次未选用）：" + strings.Join(secondary, "；"))
			}
		}
	}

	// 2. L3 顾问与 L2 执行模型候选（严格区分身份）
	if adviser := m.goalPlanAdviserLine(plan); adviser != "" {
		add("L3 顾问身份：" + adviser)
	}
	if isPresalesGoalPlan(plan) {
		add("L2 编程模型：客服售前草稿工作流不依赖编程 L2 模型档位、工程副本或代码验收器。")
		if mat := plan.Preview.PresalesMaterials; mat != nil {
			status := "不可用（禁止回退演示）"
			if mat.FormalImported && !mat.Synthetic {
				status = fmt.Sprintf("正式单店 %s / 团队 %s · 版本 v%s", SafeText(mat.Store), SafeText(mat.Team), SafeText(mat.Revision))
			} else if mat.Synthetic {
				status = "用户显式选择的合成演示资料（非真实门店）"
			}
			line := "单店资料来源：" + status
			if mat.Source != "" {
				line += " · 来源 " + SafeText(mat.Source)
			}
			add(line)
		}
	} else if exec := plan.Preview.Execution; exec != nil && len(exec.Profiles) > 0 {
		add("L2 执行模型候选（与 L3 顾问独立）：")
		for _, prof := range exec.Profiles {
			avail := "已核验可用"
			if !prof.Available {
				avail = "不可用"
				if reason := strings.TrimSpace(prof.UnavailableReason); reason != "" {
					avail += "：" + SafeText(reason)
				}
			}
			netDesc := "网络受限"
			if prof.Network {
				netDesc = "网络外发 " + firstNonEmpty(SafeText(prof.Destination), SafeText(prof.NetworkMode), "已登记网络")
			} else if prof.NetworkMode != "" {
				netDesc = "网络 " + SafeText(prof.NetworkMode)
			}
			add(fmt.Sprintf("  · %s（档位 %s · Agent %s · 模型 %s）[%s · %s]",
				firstNonEmpty(SafeText(prof.Label), SafeText(prof.Ref)),
				SafeText(prof.Ref),
				firstNonEmpty(SafeText(prof.Agent), SafeText(prof.Ref)),
				firstNonEmpty(SafeText(prof.Model), SafeText(prof.ModelRef), "型号未核实"),
				avail, netDesc))
		}
		if goalPlanAutoPrepare(plan) {
			add("执行服务状态：尚未启动；确认后按上述本机已核实档位自动准备受管服务并在隔离副本执行（不改动原工程）。")
		}
	} else {
		add("L2 执行模型候选：当前预览未列出已登记执行模型档位（确认前不伪造已配置）。")
	}

	// 3. 工具、知识与核验经验召回候选（缺项统一在下方第 4 节区分阻塞与可选参考，避免重复刷屏）
	res := planResources(plan)
	if res != nil {
		lines = append(lines, formatResourceSuggestDetailLinesWithGaps(res, width, false)...)
	} else {
		add("知识 / 核验经验 / 工具召回：本次预览未返回资源召回快照（未检索，不伪造命中）。")
	}

	// 4. 阻塞原因 vs 可选参考缺项
	var blockingGaps []string
	if !plan.Ready {
		if isPresalesGoalPlan(plan) {
			realGaps, _ := presalesGoalPlanGaps(plan)
			blockingGaps = realGaps
			if len(realGaps) > 0 {
				add("阻塞原因（需补齐后方可启动）：" + strings.Join(realGaps, "；"))
			}
		} else {
			blockingGaps = goalPlanGaps(plan)
			add("阻塞原因（需补齐后方可启动）：" + strings.Join(blockingGaps, "；"))
		}
	} else {
		add("阻塞原因：无（核心启动条件已核实）。")
	}
	if optGaps := collectOptionalResourceGaps(res, blockingGaps...); len(optGaps) > 0 {
		add("可选参考缺项（不阻断启动）：" + strings.Join(optGaps, "；"))
	}
	add("操作：PgUp/PgDn/滚轮或空草稿 ↑↓ 滚动查看；按 F9 或回复“收起资源建议”折叠；变更后按 Ctrl+R 重新核实。")
	return lines
}

// cloneResourceSuggestions 深拷贝资源建议，避免只读预览快照被界面或后续流程改写。
func cloneResourceSuggestions(res *uiprotocol.ResourceSuggestions) *uiprotocol.ResourceSuggestions {
	if res == nil {
		return nil
	}
	cp := *res
	cp.Knowledge = cloneResourceSuggestGroup(res.Knowledge)
	cp.Experiences = cloneResourceSuggestGroup(res.Experiences)
	cp.Tools = cloneResourceSuggestGroup(res.Tools)
	return &cp
}

func cloneResourceSuggestGroup(group uiprotocol.ResourceSuggestionGroup) uiprotocol.ResourceSuggestionGroup {
	cp := group
	cp.Gaps = append([]string(nil), group.Gaps...)
	cp.ChannelNotes = append([]string(nil), group.ChannelNotes...)
	if len(group.Candidates) > 0 {
		cp.Candidates = make([]uiprotocol.SuggestedResourceCandidate, len(group.Candidates))
		for i, cand := range group.Candidates {
			c := cand
			c.EvidenceTags = append([]string(nil), cand.EvidenceTags...)
			c.RecallSources = append([]string(nil), cand.RecallSources...)
			c.Requires = append([]string(nil), cand.Requires...)
			c.Effects = append([]string(nil), cand.Effects...)
			c.Scope.Actions = append([]string(nil), cand.Scope.Actions...)
			c.Scope.Scopes = append([]string(nil), cand.Scope.Scopes...)
			if cand.Validity.Validation != nil {
				v := *cand.Validity.Validation
				c.Validity.Validation = &v
			}
			cp.Candidates[i] = c
		}
	}
	return cp
}
