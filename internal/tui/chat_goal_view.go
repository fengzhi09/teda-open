package tui

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"teda/internal/uiprotocol"
)

// goalNow 便于测试固定“已等待”时长的基准时间；生产环境始终取当前时间。
var goalNow = time.Now

func goalTaskStageLabel(stage string) string {
	switch strings.TrimSpace(stage) {
	case "starting":
		return "启动中"
	case "preparing":
		return "准备中"
	case "queued":
		return "排队中"
	case "pending":
		return "等待中"
	case "running", "executing":
		return "执行中"
	case "waiting_approval":
		return "等待审批"
	case taskStagePendingReview:
		return "待人工复核"
	case "freezing":
		return "冻结产物中"
	case "verifying":
		return "独立验收中"
	case "reconciling":
		return "对账核实中"
	case "pause_requested":
		return "请求暂停中"
	case "paused":
		return "已暂停"
	case "cancel_requested":
		return "请求停止中"
	case "succeeded":
		return "已完成"
	case "failed":
		return "失败"
	case "verification_failed":
		return "验收未通过"
	case "canceled", "cancelled":
		return "已取消"
	case "":
		return "等待后台回报"
	default:
		return SafeText(stage)
	}
}

func goalPermOptionLabel(opt string) string {
	switch opt {
	case uiprotocol.TaskPermissionAllowOnce:
		return "允许一次"
	case uiprotocol.TaskPermissionReject:
		return "拒绝"
	default:
		return SafeText(opt)
	}
}

func appendUniqueText(dst []string, items ...string) []string {
	seen := make(map[string]bool, len(dst)+len(items))
	for _, s := range dst {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			seen[trimmed] = true
		}
	}
	for _, s := range items {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		dst = append(dst, trimmed)
	}
	return dst
}

// chatGoalLines 生成原对话内就地展示的正式目标提议、主机核实方案、启动状态与持久任务进展行。
// 绝不修改 m.chat.entries，从而完整保留原顾问对话转录。
func (m *model) chatGoalLines(width int) []string {
	g := &m.chat.goal
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}

	// 1. 已启动的持久目标及持续进展（保留原顾问对话）
	if g.run != nil {
		lines = append(lines, m.chatGoalRunLines(g.run, width)...)
	}

	// 2. 启动处理中 / 结果未确认 / 拒绝失败
	if g.startPhase != goalStartNone {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, m.chatGoalStartLines(width)...)
	}

	// 3. 当前待审阅/待确认的正式目标提议与主机核实方案
	if g.offer != nil {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		switch {
		case g.planLoading:
			add("── 正式目标提议 · 正在核实 ──")
			m.appendGoalOfferDraftLines(g.offer, add)
			add("正在：核实套件、执行档位、工程、工具与验收条件；尚未创建目标或启动执行。Esc 停止等待。")
		case g.plan != nil:
			lines = append(lines, m.chatGoalPlanLines(g.plan, width)...)
		default:
			add("── 正式目标提议 · 方案核实未完成 ──")
			m.appendGoalOfferDraftLines(g.offer, add)
			if g.planErr != "" {
				add("核实失败：" + g.planErr)
			} else if g.planStopped {
				add("状态：已停止等待只读核实（未创建目标、未启动执行）。")
			} else if m.chat.goalHost == nil {
				add("缺口：当前终端未接入目标执行服务，暂无法核实或启动持久目标。")
			}
			add("下一步：按 Ctrl+R 重新核实，或继续输入修订需求。")
		}
	}

	return lines
}

func (m *model) appendGoalOfferDraftLines(offer *uiprotocol.ChatGoalOffer, add func(string)) {
	if offer == nil {
		return
	}
	if offer.Draft.Title != "" {
		add("标题：" + offer.Draft.Title)
	}
	if offer.Draft.Objective != "" {
		add("需求：" + offer.Draft.Objective)
	}
	if len(offer.Steps) > 0 {
		add("步骤：" + goalNumberedSteps(offer.Steps))
	}
}

// chatGoalPlanLines 以用户能直接核对的自然中文展示已核实方案：标题、需求、约束、步骤、依据、
// 套件、工程、Agent 与真实模型、工具、授权影响、预算、验收与确认方式。
// 不直接复述 plan.Summary，不展示其他套件候选，也不把首次登记时的临时未连接状态当成阻塞。
func (m *model) chatGoalPlanLines(plan *GoalPlan, width int) []string {
	if plan == nil {
		return nil
	}
	if isPresalesGoalPlan(plan) {
		return m.chatGoalPlanPresalesLines(plan, width)
	}
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}

	draft := goalPlanDraft(plan)
	autoPrepare := goalPlanAutoPrepare(plan)

	if plan.Ready {
		add("── 确认任务 ──")
	} else {
		add("── 任务详情 · 暂不可执行 ──")
	}

	if draft.Title != "" {
		add("标题：" + draft.Title)
	}
	if draft.Objective != "" {
		add("原目标：" + draft.Objective)
	}
	if len(draft.Constraints) > 0 {
		add("约束：" + strings.Join(draft.Constraints, "；"))
	}
	if len(plan.Offer.Steps) > 0 {
		add("步骤：" + goalNumberedSteps(plan.Offer.Steps))
	} else if plan.Preview.Scope != nil && plan.Preview.Scope.Status == uiprotocol.GoalsPreviewPlanningOnly {
		add("步骤：可先明确交付范围与验收条件")
	} else {
		add("步骤：提议未给出分步清单，将按目标正文与验收条件执行")
	}

	add("依据：" + goalPlanBasis(plan, autoPrepare))
	if adviser := m.goalPlanAdviserLine(plan); adviser != "" {
		add("顾问：" + adviser)
	}
	add("套件：" + goalPlanSuiteLine(plan, autoPrepare))
	if scope := plan.Preview.Scope; scope != nil {
		if scope.Status == uiprotocol.GoalsPreviewPlanningOnly && plan.StartArgs.SuiteID == uiprotocol.SuiteCodingID {
			add("适用范围：可核对通用编程候选，范围限于已登记工程内的代码补丁。其他交付能力仍待核对。")
		} else {
			add("适用范围：" + scope.Summary)
		}
	}
	add("执行：" + m.goalPlanExecutionLineForModel(plan))
	add("工程：" + goalPlanWorkspaceLine(plan, autoPrepare))
	if tools := goalPlanToolLine(plan); tools != "" {
		add("工具：" + tools)
	}
	if resources := formatResourceSuggestSummary(planResources(plan)); resources != "" {
		if hasGoalPlanExpandableDetail(plan) && !m.chat.goal.resourcesExpanded {
			resources += resourceSuggestExpandHint
		}
		add(resources)
	}
	add("授权影响：" + goalPlanImpactLine(plan))
	add("预算：" + m.goalPlanBudgetLine(plan))
	add("验收标准：" + firstNonEmpty(strings.Join(draft.Acceptance, "；"), "尚未记录可观察的验收标准"))
	if ver := findPlanVerifier(plan); ver != nil {
		name := firstNonEmpty(ver.Label, ver.Ref)
		if len(ver.Checks) > 0 {
			name += " · 检查名称：" + strings.Join(ver.Checks, "、")
		}
		add("固定验收器：" + name)
	} else if plan.StartArgs.VerifierRef != "" {
		add("固定验收器：" + plan.StartArgs.VerifierRef)
	}
	add("核验方法：" + goalPlanVerificationLine(plan, autoPrepare))
	if scope := plan.Preview.Scope; scope != nil {
		add("核验状态：" + scope.VerificationSummary)
	}
	if !plan.Ready {
		add("缺口：" + strings.Join(goalPlanGaps(plan), "；"))
	}
	if m.chat.goal.resourcesExpanded {
		lines = append(lines, m.formatGoalPlanExpandableDetailLines(plan, width)...)
	}
	lines = append(lines, m.chatGoalChoiceLines(plan, width)...)
	if plan.PlanDigest != "" {
		add("核对号：" + goalDisplayID(plan.PlanDigest))
	}
	if plan.Ready {
		add("手动发送“确认执行”以开始任务，也可以继续补充或修改需求。")
	} else {
		add("请先在对话中补齐缺少的信息或调整任务。")
	}

	return lines
}

func goalPlanDraft(plan *GoalPlan) uiprotocol.GoalStartDraft {
	draft := plan.StartArgs.Draft
	if draft.Title == "" {
		draft.Title = firstNonEmpty(plan.Preview.Draft.Title, plan.Offer.Draft.Title)
	}
	if draft.Objective == "" {
		draft.Objective = firstNonEmpty(plan.Preview.Draft.Objective, plan.Offer.Draft.Objective)
	}
	if len(draft.Constraints) == 0 {
		draft.Constraints = plan.Preview.Draft.Constraints
		if len(draft.Constraints) == 0 {
			draft.Constraints = plan.Offer.Draft.Constraints
		}
	}
	if len(draft.Acceptance) == 0 {
		draft.Acceptance = plan.Preview.Draft.Acceptance
		if len(draft.Acceptance) == 0 {
			draft.Acceptance = plan.Offer.Draft.Acceptance
		}
	}
	return draft
}

// goalPlanAutoPrepare 判定方案是否处于“首次登记、确认后由系统自动准备执行服务与验收”的状态。
// 此时预览里的“未连接执行服务/待配置”只是确认前的临时状态，不能当成阻塞缺口展示。
func goalPlanAutoPrepare(plan *GoalPlan) bool {
	if plan == nil || !plan.Ready {
		return false
	}
	if plan.Preview.Execution != nil && plan.Preview.Execution.Available {
		return false
	}
	return plan.StartArgs.ProfileRef == "" || plan.StartArgs.WorkspaceRef == "" || plan.StartArgs.VerifierRef == ""
}

func goalPlanDimensions(plan *GoalPlan) uiprotocol.BoardDimensions {
	switch {
	case plan.StartArgs.Dimensions != nil:
		return *plan.StartArgs.Dimensions
	case plan.Preview.Dimensions != nil:
		return *plan.Preview.Dimensions
	default:
		return plan.Offer.Dimensions
	}
}

func goalPlanBasis(plan *GoalPlan, autoPrepare bool) string {
	var parts []string
	if sug := plan.Preview.Suggestion; sug != nil {
		if by := goalSuggestionSourceLabel(sug.DecidedBy); by != "" {
			parts = append(parts, by)
		}
		if reason := goalNaturalReason(sug.Reason); reason != "" {
			parts = append(parts, reason)
		}
	}
	if len(parts) == 0 {
		if dims := goalDimensionBasis(goalPlanDimensions(plan)); dims != "" {
			parts = append(parts, "按需求匹配："+dims)
		}
	}
	if autoPrepare {
		parts = append(parts, "首次登记，确认后系统自动准备执行服务、工程与验收")
	}
	if len(parts) == 0 {
		parts = append(parts, "按当前授权目录与登记状态核实")
	}
	return strings.Join(parts, "；")
}

func goalSuggestionSourceLabel(source string) string {
	switch strings.TrimSpace(source) {
	case "":
		return ""
	case "dimension_tree", "dimension":
		return "按需求维度匹配"
	case "manual":
		return "手选"
	case "catalog":
		return "按套件目录匹配"
	case "rule":
		return "按规则匹配"
	default:
		return goalNaturalReason(source)
	}
}

// goalNaturalReason 只保留可直接给用户看的自然语言原因；含内部接口名、下划线代码或路径的说明不直接展示。
func goalNaturalReason(reason string) string {
	reason = strings.TrimSpace(SafeText(reason))
	if reason == "" {
		return ""
	}
	if strings.Contains(reason, "ui.") || strings.Contains(reason, "_") || strings.Contains(reason, "/") || strings.Contains(reason, "http") {
		return ""
	}
	return reason
}

func goalDimensionBasis(d uiprotocol.BoardDimensions) string {
	var parts []string
	if d.Deliverable != "" {
		parts = append(parts, "交付"+goalDimensionValue(d.Deliverable))
	}
	if d.Intent != "" {
		parts = append(parts, goalDimensionValue(d.Intent))
	}
	if d.Stage != "" {
		parts = append(parts, goalDimensionValue(d.Stage)+"阶段")
	}
	if d.DomainObject != "" {
		parts = append(parts, "对象 "+SafeText(d.DomainObject))
	}
	return strings.Join(parts, "、")
}

func goalDimensionValue(value string) string {
	switch strings.TrimSpace(value) {
	case "code_patch":
		return "代码补丁"
	case "draft":
		return "草稿"
	case "answer":
		return "答复"
	case "report":
		return "报告"
	case "plan":
		return "计划"
	case "test":
		return "补充测试"
	case "modify_code":
		return "修改代码"
	case "implement":
		return "实现"
	case "fix":
		return "修复"
	case "analyze":
		return "分析"
	case "verify":
		return "验证"
	case "design":
		return "设计"
	case "review":
		return "复核"
	default:
		return strings.ReplaceAll(strings.TrimSpace(value), "_", " ")
	}
}

func goalPlanSuiteLine(plan *GoalPlan, autoPrepare bool) string {
	opt := findPlanManualOption(plan)
	name := strings.TrimSpace(plan.StartArgs.SuiteID)
	if opt != nil && strings.TrimSpace(opt.Name) != "" {
		name = strings.TrimSpace(opt.Name)
	}
	if name == "" {
		return "尚未选定"
	}
	line := name
	if id := strings.TrimSpace(plan.StartArgs.SuiteID); id != "" {
		line += "（" + id
		if rev := strings.TrimSpace(plan.StartArgs.SuiteRevision); rev != "" {
			line += " " + rev
		}
		line += "）"
	}
	switch {
	case autoPrepare:
		line += " · 首次登记，确认后系统自动准备"
	case plan.Ready:
		line += " · 已核实可用"
	case opt != nil && opt.Status == uiprotocol.GoalsPreviewNeedsAuthorization:
		line += " · 未获授权或已停用"
	case opt != nil && opt.Status == uiprotocol.GoalsPreviewNotOffered:
		line += " · 当前不可选用"
	default:
		line += " · 暂不可启动"
	}
	return line
}

func (m *model) goalPlanAdviserLine(plan *GoalPlan) string {
	if plan == nil {
		return ""
	}
	ref := strings.TrimSpace(plan.Offer.AgentRef)
	if ref == "" {
		ref = strings.TrimSpace(m.chatBoundAgentRef())
	}
	if ref == uiprotocol.ChatAgentRefL3Model {
		modelName := ""
		if m != nil {
			modelName = m.chat.l3ModelName()
		}
		if modelName != "" {
			return "L3 独立推理模型 · " + modelName + "（与 L2 编程执行器独立）"
		}
		return "L3 独立推理模型（l3-model，与 L2 编程执行器独立）"
	}
	if m != nil && m.chat.l3 != nil && m.chat.l3.Mode == uiprotocol.ChatL3ModeFixedAdviser && ref == m.chat.l3.AdviserAgent && m.chat.l3.Model != "" {
		return "L3 固定顾问 " + ref + " · 模型 " + m.chat.l3.Model
	}
	if ref != "" {
		return "L3 顾问 " + ref
	}
	return ""
}

func (m *model) goalPlanExecutionLineForModel(plan *GoalPlan) string {
	line := goalPlanExecutionLine(plan)
	if plan == nil || findPlanProfile(plan) != nil {
		return line
	}
	if strings.TrimSpace(plan.Offer.AgentRef) == uiprotocol.ChatAgentRefL3Model {
		if m != nil && strings.TrimSpace(m.chat.l2Agent) != "" {
			return "L2 执行器 " + SafeText(m.chat.l2Agent) + " · 模型待核实（与 L3 独立模型分离）"
		}
	}
	return line
}

func goalPlanExecutionLine(plan *GoalPlan) string {
	profile := findPlanProfile(plan)
	agent, model := "", ""
	isL3Independent := strings.TrimSpace(plan.Offer.AgentRef) == uiprotocol.ChatAgentRefL3Model
	if profile != nil {
		agent = firstNonEmpty(profile.Agent, profile.Ref)
		model = firstNonEmpty(profile.Model, profile.ModelRef)
	} else {
		if !isL3Independent {
			agent = strings.TrimSpace(plan.Offer.AgentRef)
		}
		if strings.TrimSpace(plan.StartArgs.ProfileRef) != "" {
			agent = "待核实"
		}
	}
	parts := []string{}
	if agent != "" {
		if isL3Independent {
			parts = append(parts, "L2 Agent "+agent)
		} else {
			parts = append(parts, "Agent "+agent)
		}
	} else if isL3Independent {
		parts = append(parts, "L2 执行器尚未选定（与 L3 独立模型分离，请回复“执行器选 mcode”或“执行器选 codex”）")
	} else {
		parts = append(parts, "Agent 尚未选定")
	}
	if model != "" {
		parts = append(parts, "模型 "+model)
	}
	if profile != nil {
		if profile.Network {
			parts = append(parts, "网络外发 "+firstNonEmpty(profile.Destination, profile.NetworkMode, "已登记网络"))
		} else {
			parts = append(parts, "网络受限（"+firstNonEmpty(profile.NetworkMode, "restricted")+"）")
		}
		if !profile.Available && profile.UnavailableReason != "" {
			parts = append(parts, "当前不可用："+profile.UnavailableReason)
		}
	}
	return strings.Join(parts, " · ")
}

func goalPlanWorkspaceLine(plan *GoalPlan, autoPrepare bool) string {
	ws := findPlanWorkspace(plan)
	label := strings.TrimSpace(plan.StartArgs.WorkspaceRef)
	if plan.Preview.Workspace != nil && strings.TrimSpace(plan.Preview.Workspace.Label) != "" {
		label = strings.TrimSpace(plan.Preview.Workspace.Label)
	}
	if ws != nil && strings.TrimSpace(ws.Label) != "" {
		label = strings.TrimSpace(ws.Label)
	}
	parts := []string{}
	if label != "" {
		parts = append(parts, label)
	} else {
		parts = append(parts, "尚未确定")
	}
	switch {
	case ws != nil:
		parts = append(parts, "只写隔离副本，不直接改原工程")
	case autoPrepare:
		parts = append(parts, "首次确认后登记，不改动原工程")
	}
	if plan.Preview.Workspace != nil {
		switch plan.Preview.Workspace.Status {
		case uiprotocol.WorkspaceStatusExplicit:
			parts = append(parts, "当前工作区已确认")
		case uiprotocol.WorkspaceStatusAmbiguousLegacy:
			parts = append(parts, "工作区归属待核对")
		}
	}
	if len(plan.StartArgs.ReadRefs) > 0 {
		parts = append(parts, "只读参考 "+strings.Join(plan.StartArgs.ReadRefs, "、"))
	}
	return strings.Join(parts, " · ")
}

func goalPlanToolLine(plan *GoalPlan) string {
	opt := findPlanManualOption(plan)
	if opt == nil || len(opt.Required) == 0 {
		return ""
	}
	return strings.Join(goalCapabilityLabels(opt.Required), " · ")
}

// goalKnownCapabilityLabels 为已知套件能力、工具与受控影响提供准确中文说明；
// 未登记的标识原样保留，不替换下划线、点号或版本后缀，避免破坏工具名。
var goalKnownCapabilityLabels = map[string]string{
	"read_granted_sources": "读取已授权资料",
	"edit_isolated_copy":   "修改隔离副本",
	"test_isolated_copy":   "隔离副本测试",
	"draft_for_review":     "生成待复核草稿（不外发不建单）",

	"workspace.read_granted":        "读取已授权工程",
	"context.read_granted":          "读取已授权上下文资料",
	"verification.trusted":          "受信独立验收",
	"permission.current":            "当前授权校验",
	"plan.within_goal":              "改动计划符合目标范围",
	"baseline.failure_matches_goal": "基线检查与目标一致",
	"workspace.paths_allowed":       "改动路径在允许范围内",
	"self_test.passed":              "隔离副本自测通过",
	"artifact.digest_matches":       "产物摘要一致核对",
	"verification.same_run":         "同一运行上下文验收",
	"reports.same_snapshot":         "验收报告对应同一快照",
	"store.catalog":                 "店铺商品目录",
	"store.availability":            "商品库存状态",
	"brand.guide":                   "品牌规范",
	"team.wording":                  "团队话术规范",

	"isolated_copy_rw":     "隔离副本读写",
	"independent_verifier": "独立验收",
	"coding_dag":           "编程步骤编排",
	"docker":               "容器执行",
	"execution":            "受控执行",
	"knowledge_catalog":    "知识目录",
}

func goalCapabilityLabel(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if label, ok := goalKnownCapabilityLabels[trimmed]; ok {
		return label
	}
	if base, _, hasVer := strings.Cut(trimmed, "@"); hasVer && base != "" {
		if label, ok := goalKnownCapabilityLabels[base]; ok {
			return label
		}
	}
	return trimmed
}

func goalCapabilityLabels(items []string) []string {
	labels := make([]string, 0, len(items))
	for _, item := range items {
		labels = appendUniqueText(labels, goalCapabilityLabel(item))
	}
	return labels
}

func goalPlanImpactLine(plan *GoalPlan) string {
	parts := []string{}
	if opt := findPlanManualOption(plan); opt != nil {
		for _, eff := range opt.Effects {
			parts = appendUniqueText(parts, goalCapabilityLabel(eff))
		}
	}
	profile := findPlanProfile(plan)
	if profile != nil {
		if profile.Network {
			parts = appendUniqueText(parts, "模型调用可能外发到 "+firstNonEmpty(profile.Destination, profile.NetworkMode, "已登记网络"))
		} else {
			parts = appendUniqueText(parts, "容器隔离执行")
		}
	}
	if len(parts) == 0 {
		parts = appendUniqueText(parts, "仅修改隔离副本并交付候选补丁")
	}
	parts = appendUniqueText(parts, "本次确认不自动授予后续未知敏感操作")
	return strings.Join(parts, "；")
}

func (m *model) goalPlanBudgetSettings() *uiprotocol.BudgetSettings {
	if m == nil {
		return nil
	}
	if m.budget.loaded {
		s := m.budget.saved
		return &s
	}
	if m.budget.quote != nil {
		s := *m.budget.quote
		return &s
	}
	return nil
}

func (m *model) goalPlanBudgetLine(plan *GoalPlan) string {
	parts := []string{"仅参考估价，不推断真实费用"}
	if s := m.goalPlanBudgetSettings(); s != nil &&
		s.InputRate > 0 && s.OutputRate > 0 &&
		strings.TrimSpace(s.Currency) != "" && strings.TrimSpace(s.Model) != "" {
		parts = append(parts, fmt.Sprintf("参考单价（参照模型 %s，每百万 Token 输入 %s / 输出 %s %s）",
			strings.TrimSpace(s.Model), formatBudgetAmount(s.InputRate), formatBudgetAmount(s.OutputRate), strings.TrimSpace(s.Currency)))
	} else {
		parts = append(parts, "暂缺参考报价")
	}
	parts = append(parts, "用量未知")
	if plan != nil && plan.StartArgs.DeadlineSeconds > 0 {
		if int64(plan.StartArgs.DeadlineSeconds) <= maxTaskDeadlineSeconds {
			parts = append(parts, "时间上限 "+goalDurationText(time.Duration(plan.StartArgs.DeadlineSeconds)*time.Second))
		} else {
			parts = append(parts, fmt.Sprintf("时间上限 %d 秒", plan.StartArgs.DeadlineSeconds))
		}
	} else {
		parts = append(parts, "未设时间上限")
	}
	return strings.Join(parts, "；")
}

func goalPlanVerificationLine(plan *GoalPlan, autoPrepare bool) string {
	parts := []string{}
	if len(plan.Offer.Assertions) > 0 {
		parts = append(parts, "结构化核对："+strings.Join(goalAssertionLabels(plan.Offer.Assertions), "、"))
	}
	if autoPrepare && plan.StartArgs.VerifierRef == "" && len(plan.Offer.Assertions) > 0 {
		parts = append(parts, "首次登记时建立独立验收器")
	}
	if len(parts) == 0 {
		return "尚未记录具体核验方法"
	}
	return strings.Join(parts, " · ")
}

func goalAssertionLabels(assertions []uiprotocol.ChatGoalAssertion) []string {
	labels := make([]string, 0, len(assertions))
	for _, a := range assertions {
		if label := goalAssertionLabel(a); label != "" {
			labels = append(labels, label)
		}
	}
	return labels
}

// goalAssertionLabel 在 TUI 方案核对中说明每条断言实际检查什么：逐字文本检查与命名导出行为检查分开标注；
// js_export_equals 只展示隔离验收将调用的导出名、入参与预期返回值，不执行任何项目代码。
func goalAssertionLabel(a uiprotocol.ChatGoalAssertion) string {
	label := firstNonEmpty(a.Name, a.Kind)
	path := strings.TrimSpace(a.Path)
	switch strings.TrimSpace(a.Kind) {
	case uiprotocol.ChatGoalAssertionFileContains:
		return fmt.Sprintf("%s（文本检查：%s 包含 %q）", label, SafeText(path), a.Text)
	case uiprotocol.ChatGoalAssertionFileNotContains:
		return fmt.Sprintf("%s（文本检查：%s 不包含 %q）", label, SafeText(path), a.Text)
	case uiprotocol.ChatGoalAssertionJSONEquals:
		return fmt.Sprintf("%s（值检查：%s 字段 %s = %s）", label, SafeText(path),
			SafeText(strings.Join(a.JSONPath, ".")), SafeText(string(a.Value)))
	case uiprotocol.ChatGoalAssertionFileRefs:
		return fmt.Sprintf("%s（引用检查：%s 字段 %s）", label, SafeText(path), SafeText(strings.Join(a.JSONPath, ".")))
	case uiprotocol.ChatGoalAssertionJSExportEquals:
		var value struct {
			Args     []json.RawMessage `json:"args"`
			Expected json.RawMessage   `json:"expected"`
		}
		if err := json.Unmarshal(a.Value, &value); err != nil {
			return fmt.Sprintf("%s（行为检查：%s 导出 %s；入参与预期不可解析）", label, SafeText(path), SafeText(a.Text))
		}
		args := make([]string, 0, len(value.Args))
		for _, arg := range value.Args {
			args = append(args, string(arg))
		}
		return fmt.Sprintf("%s（行为检查：%s 导出 %s；入参 [%s]；预期 %s；仅隔离验收容器内调用）",
			label, SafeText(path), SafeText(a.Text), SafeText(strings.Join(args, ", ")), SafeText(string(value.Expected)))
	default:
		if path != "" {
			return label + "（" + SafeText(path) + "）"
		}
		return label
	}
}

// goalPlanGaps 只取权威缺口；去掉“请运行某命令”这类让用户自己搬运的提示，
// 不把确认后会自动准备的临时状态混进来。
func goalPlanGaps(plan *GoalPlan) []string {
	gaps := []string{}
	for _, gap := range plan.Gaps {
		if clean := goalNaturalGap(gap); clean != "" {
			gaps = appendUniqueText(gaps, clean)
		} else if strings.TrimSpace(gap) != "" {
			gaps = appendUniqueText(gaps, "执行登记不可用")
		}
	}
	if !plan.Ready {
		if plan.Preview.Execution != nil {
			for _, gap := range plan.Preview.Execution.Gaps {
				if clean := goalNaturalGap(gap); clean != "" {
					gaps = appendUniqueText(gaps, clean)
				}
			}
		}
		if opt := findPlanManualOption(plan); opt != nil {
			switch opt.Status {
			case uiprotocol.GoalsPreviewNeedsAuthorization, uiprotocol.GoalsPreviewNotOffered:
				gaps = appendUniqueText(gaps, "套件未获授权或已停用")
			}
		}
	}
	if len(gaps) == 0 {
		gaps = append(gaps, "存在未说明的执行缺口")
	}
	return gaps
}

// goalNaturalGap 把后台说明里的内部接口名换成用户能懂的说法，并去掉要求用户自行运行命令的片段。
func goalNaturalGap(text string) string {
	text = SafeText(text)
	text = strings.ReplaceAll(text, "ui.goals.start", "确认执行")
	text = strings.ReplaceAll(text, "ui.goals.preview", "方案核实")
	text = strings.ReplaceAll(text, "ui.tasks.get", "任务进展")
	text = strings.ReplaceAll(text, "ui.tasks.respond", "审批答复")
	if idx := strings.Index(text, "请运行"); idx >= 0 {
		text = text[:idx]
	}
	return strings.TrimRight(strings.TrimSpace(text), "；;，,。.")
}

func goalNumberedSteps(steps []string) string {
	parts := make([]string, 0, len(steps))
	for i, step := range steps {
		if trimmed := strings.TrimSpace(step); trimmed != "" {
			parts = append(parts, fmt.Sprintf("%d) %s", i+1, trimmed))
		}
	}
	return strings.Join(parts, " ")
}

// goalDisplayID 保留可核对的短标识；过长的摘要只留前缀，避免在正文里铺开整串 ID。
func goalDisplayID(id string) string {
	id = strings.TrimSpace(SafeText(id))
	if id == "" {
		return ""
	}
	runes := []rune(id)
	if len(runes) <= 24 {
		return id
	}
	return string(runes[:12]) + "…"
}

func goalDurationText(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	default:
		return fmt.Sprintf("%d 小时 %d 分钟", int(d.Hours()), int(d.Minutes())%60)
	}
}

func (m *model) chatGoalStartLines(width int) []string {
	g := &m.chat.goal
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}
	title := ""
	if g.startPlan != nil {
		title = firstNonEmpty(g.startPlan.StartArgs.Draft.Title, g.startPlan.Offer.Draft.Title)
	}
	switch g.startPhase {
	case goalStartRunning:
		add("── 正在启动持久目标 ──")
		if title != "" {
			add("目标：" + title)
		}
		add("正在：准备执行环境并提交持久目标")
		add("下一步：系统会自动完成；可继续输入，Esc 仅停止本机等待，不会取消已提交的后台任务。")
	case goalStartUncertain:
		add("── 启动结果待核对 ──")
		if title != "" {
			add("目标：" + title)
		}
		if g.startWaitStopped {
			add("状态：已停止本机等待；后台可能已提交，不代表目标已取消。")
		}
		if g.startErr != "" {
			add("原因：" + g.startErr)
		}
		add("下一步：按 Ctrl+R 核对实际结果；不要重复输入确认词。")
		if g.startCmdID != "" {
			add("启动核对号：" + goalDisplayID(g.startCmdID))
		}
	case goalStartFailed:
		add("── 启动未成功 ──")
		if title != "" {
			add("目标：" + title)
		}
		if g.startErr != "" {
			add("原因：" + g.startErr)
		}
		add("下一步：方案已保留，可在对话中调整后重试；不要重复输入确认词。")
		if g.startCmdID != "" {
			add("启动核对号：" + goalDisplayID(g.startCmdID))
		}
	}
	return lines
}

// chatGoalRunLines 启动后按用户最关心的顺序展示：正在做什么、进度、用时与慢进展事实、
// 具体失败/验收、交付与参考用量，最后紧邻输入区展示审批范围/自然语言操作与真实控制能力，
// 保证短窗口贴底时核心操作仍可见，并精简行数为主视图留出对话空间。
func (m *model) chatGoalRunLines(run *chatGoalRun, width int) []string {
	if run == nil {
		return nil
	}
	if isPresalesGoalRun(run) {
		return m.chatGoalRunPresalesLines(run, width)
	}
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}

	t := run.task
	if t == nil && run.boardGoal != nil {
		g := run.boardGoal
		title := firstNonEmpty(strings.TrimSpace(g.Title), goalDisplayID(g.ID))
		add("── 正式目标进展 · " + title + " ──")
		statusLabel := firstNonEmpty(strings.TrimSpace(g.StatusLabel), strings.TrimSpace(g.Status), "进行中")
		meta := fmt.Sprintf("状态：%s · 目标 %s r%d", statusLabel, goalDisplayID(g.ID), run.goalRevision())
		if g.Suite != nil && g.Suite.SuiteID != "" {
			meta += " · 套件 " + g.Suite.SuiteID
		}
		add(meta)
		if g.CurrentTask != nil && strings.TrimSpace(g.CurrentTask.TaskID) != "" {
			taskLabel := firstNonEmpty(strings.TrimSpace(g.CurrentTask.StatusLabel), goalTaskStageLabel(g.CurrentTask.Status))
			taskLine := fmt.Sprintf("关联任务：%s · %s", goalDisplayID(g.CurrentTask.TaskID), taskLabel)
			if sum := strings.TrimSpace(g.CurrentTask.Summary); sum != "" {
				taskLine += " · " + clip(lineText(sum), 120)
			}
			add(taskLine)
			if subLine := goalSubagentSummaryLine(g.CurrentTask.SubagentSummary); subLine != "" {
				add(subLine)
			}
		}
		if reviewLine := FormatBoardGoalReviewSummary(*g, nil); reviewLine != "" {
			add(reviewLine)
		}
		if len(g.Deliveries) > 0 {
			latest := g.Deliveries[len(g.Deliveries)-1]
			add(fmt.Sprintf("交付草稿 v%d（%s · 证据 %d 条，未外发）：%s",
				latest.Version, firstNonEmpty(latest.StatusLabel, latest.Status), latest.EvidenceCount,
				firstNonEmpty(latest.Summary, clip(lineText(latest.Draft), 80))))
		}
		if run.boardPollErr != "" {
			add("目标核对失败：" + goalNaturalGap(run.boardPollErr) + "（按 Ctrl+R 只读核对）")
		}
		return lines
	}
	stage := strings.TrimSpace(run.stage())
	ctrl := m.goalDisplayControlStatus(run)
	approval, fromBinding := m.goalDisplayApprovalPrompt(run)

	if t != nil && strings.TrimSpace(t.Goal) != "" {
		add("── 目标执行进展 · " + strings.TrimSpace(t.Goal) + " ──")
	} else {
		add("── 目标执行进展 ──")
	}
	if status := goalEffectiveStatusLine(t, stage, ctrl, approval, fromBinding); status != "" {
		add(status)
	}
	if progress := strings.Join(goalProgressParts(t), " · "); progress != "" {
		add("进度：" + progress)
	}
	if t != nil {
		if _, sum := taskCurrentSubagents(t); sum != nil {
			if subLine := goalSubagentSummaryLine(sum); subLine != "" {
				add(subLine)
			}
		}
	}
	if timing := goalDurationLine(t, stage); timing != "" {
		add(timing)
	}
	if slow := goalSlowProgressLine(t, stage, ctrl, approval); slow != "" {
		add(slow)
	}
	if failure := goalFailureText(t); failure != "" {
		add(failure)
	}
	if verdict := goalVerificationText(t); verdict != "" {
		add(verdict)
	}
	if findings := goalVerificationFindings(t); findings != "" {
		add("验收发现：" + findings)
	}
	if run.pollErr != "" {
		add("进展读取失败：" + goalNaturalGap(run.pollErr) + "（按 Ctrl+R 重新核对，原对话保留）")
	}
	if delivery := goalDeliveryText(t); delivery != "" {
		add("交付：" + delivery)
	}
	if t != nil && t.Usage != nil {
		for _, ul := range goalUsageDisplayLines(t.Usage) {
			add(ul)
		}
	}
	if meta := m.goalCompactMetaLine(run); meta != "" {
		add("信息：" + meta)
	}
	for _, sl := range goalSteerInlineLines(t) {
		add(sl)
	}
	// 核心审批与控制提示靠底部展示，短窗口贴底滚动时仍直接可见，且不与下一步重复。
	for _, al := range goalApprovalDisplayLines(approval, t) {
		add(al)
	}
	skipNext := approval.Active || ctrl.PendingAction != "" || ctrl.UncertainAction != "" ||
		stage == "waiting_approval" || stage == taskStagePendingReview || stage == "paused" || stage == "pause_requested" || stage == "cancel_requested"
	if !skipNext {
		if taskCanAcceptPendingApproval(t) {
			add("下一步：正在核对最新任务与审批状态；可按 Ctrl+R 立即核对。")
		} else if next := goalNextStepText(t, stage); next != "" {
			add("下一步：" + next)
		}
	}
	if ctrlLabel, ctrlText := goalControlDisplayLine(run, stage, ctrl, approval); ctrlText != "" {
		add(ctrlLabel + "：" + ctrlText)
	}
	return lines
}

func isGoalTaskWaiting(stage string) bool {
	switch strings.TrimSpace(stage) {
	case "waiting_approval", taskStagePendingReview, "queued", "pending", "":
		return true
	default:
		return false
	}
}

func goalStatusLine(t *uiprotocol.TaskDetailOut, stage string) string {
	if t == nil {
		return ""
	}
	switch strings.TrimSpace(stage) {
	case "waiting_approval":
		if len(t.Pending) > 0 {
			p := t.Pending[0]
			purpose := firstNonEmpty(p.Purpose, "敏感操作")
			detail := []string{}
			if len(p.Argv) > 0 {
				detail = append(detail, "命令 "+strings.Join(p.Argv, " "))
			}
			if ref := goalDisplayID(p.PermissionRef); ref != "" {
				detail = append(detail, "权限核对号 "+ref)
			}
			if len(detail) > 0 {
				return "等待：你批准：" + purpose + "（" + strings.Join(detail, " · ") + "）"
			}
			return "等待：你批准：" + purpose
		}
		return "等待：敏感操作审批"
	case taskStagePendingReview:
		pres := DeriveTaskVerificationPresentation(t)
		switch {
		case pres.IsExpired:
			return "等待：补充要求冻结候选复核审批已过期（不可凭旧审批核准；可补断言复验或驳回）"
		case pres.MachinePassed != nil && !*pres.MachinePassed:
			return "等待：原机器检查未通过（禁止人工核准转绿；仅可查看差异或驳回）"
		default:
			return "等待：补充要求冻结候选待人工复核（非常规执行审批）"
		}
	case "queued":
		return "等待：排队进入执行"
	case "pending":
		return "等待：后台开始执行"
	case "":
		return "等待：后台回报状态"
	case "paused":
		return "状态：已暂停"
	case "succeeded":
		pres := DeriveTaskVerificationPresentation(t)
		switch pres.Category {
		case "human_approved":
			return "状态：已完成（人工核准，非全量机验）"
		case "machine_reverified":
			return "状态：已完成（补断言机器复验通过）"
		default:
			return "状态：已完成"
		}
	case "failed":
		return "状态：执行失败"
	case "verification_failed":
		pres := DeriveTaskVerificationPresentation(t)
		switch pres.Category {
		case "human_rejected":
			return "状态：独立验收未通过（已驳回：人工复核驳回）"
		case "reverify_failed":
			return "状态：独立验收未通过（补断言机器复验未通过）"
		default:
			return "状态：独立验收未通过"
		}
	case "canceled", "cancelled":
		return "状态：已取消"
	case "verifying":
		if sop := t.CodingSOP; sop != nil {
			for _, chk := range sop.Checks {
				if chk.Status == "running" || chk.Status == "in_progress" {
					return "正在：独立验收：" + firstNonEmpty(chk.Summary, chk.Kind)
				}
			}
			if sop.Summary != "" {
				return "正在：独立验收：" + sop.Summary
			}
		}
		return "正在：独立验收中"
	case "running", "executing":
		if node := goalRunningNode(t); node != nil {
			if label := goalNodeBaseLabel(node); label != "" {
				return "正在：" + label
			}
		}
		return "正在：执行当前步骤"
	case "starting", "preparing":
		return "正在：准备执行环境"
	case "freezing":
		return "正在：冻结交付产物"
	case "reconciling":
		return "正在：核对执行结果"
	case "pause_requested":
		return "正在：请求暂停"
	case "cancel_requested":
		return "正在：请求停止"
	default:
		return "状态：" + goalTaskStageLabel(stage)
	}
}

func goalRunningNode(t *uiprotocol.TaskDetailOut) *uiprotocol.TaskCodingSOPNodeOut {
	if t == nil || t.CodingSOP == nil || len(t.CodingSOP.Nodes) == 0 {
		return nil
	}
	for i := range t.CodingSOP.Nodes {
		switch strings.TrimSpace(t.CodingSOP.Nodes[i].Status) {
		case "running", "in_progress":
			return &t.CodingSOP.Nodes[i]
		}
	}
	return nil
}

func goalStoppedNode(t *uiprotocol.TaskDetailOut) *uiprotocol.TaskCodingSOPNodeOut {
	if t == nil || t.CodingSOP == nil || len(t.CodingSOP.Nodes) == 0 {
		return nil
	}
	for i := range t.CodingSOP.Nodes {
		switch strings.TrimSpace(t.CodingSOP.Nodes[i].Status) {
		case "failed", "blocked", "timed_out", "canceled", "cancelled":
			return &t.CodingSOP.Nodes[i]
		}
	}
	return nil
}

func goalActiveNode(t *uiprotocol.TaskDetailOut) *uiprotocol.TaskCodingSOPNodeOut {
	if t == nil || t.CodingSOP == nil || len(t.CodingSOP.Nodes) == 0 {
		return nil
	}
	if node := goalRunningNode(t); node != nil {
		return node
	}
	for i := range t.CodingSOP.Nodes {
		switch strings.TrimSpace(t.CodingSOP.Nodes[i].Status) {
		case "waiting_approval", "paused":
			return &t.CodingSOP.Nodes[i]
		}
	}
	return goalStoppedNode(t)
}

// goalSubagentSummaryLine 把后台结构化子运行汇总压成一行，供对话内进展展示；
// 不展开整棵子运行树，也不从文本推断归属或能力。
func goalSubagentSummaryLine(sum *uiprotocol.TaskSubagentSummaryOut) string {
	if sum == nil || sum.Total == 0 {
		return ""
	}
	line := fmt.Sprintf("子运行：共 %d 个（活跃 %d · 可取消 %d · 仅观察 %d · 已确认停止 %d · 未确认 %d）",
		sum.Total, sum.Active, sum.Cancelable, sum.ObservedOnly, sum.CancelConfirmed, sum.Unconfirmed)
	if sum.BlocksRedispatch {
		line += "；存在未确认子运行，已阻止重发，按 Ctrl+R 只读核对"
	}
	return line
}

func goalProgressParts(t *uiprotocol.TaskDetailOut) []string {
	if t == nil || t.CodingSOP == nil || len(t.CodingSOP.Nodes) == 0 {
		return nil
	}
	done := 0
	for _, node := range t.CodingSOP.Nodes {
		if goalNodeDone(node.Status) {
			done++
		}
	}
	total := t.CodingSOP.TotalSteps
	knownTotal := total > 0 && done <= total
	active := goalActiveNode(t)
	stage := strings.TrimSpace(t.Stage)
	terminal := isGoalTaskTerminal(stage)

	var parts []string
	if knownTotal {
		parts = append(parts, fmt.Sprintf("%d/%d 步完成", done, total))
	} else if done > 0 || active != nil {
		parts = append(parts, fmt.Sprintf("已完成 %d 个节点", done))
	} else {
		return nil
	}

	if terminal {
		if stage != "succeeded" {
			if stopped := goalStoppedNode(t); stopped != nil {
				parts = append(parts, "停在："+goalNodeLabel(stopped))
			}
		} else if pres := DeriveTaskVerificationPresentation(t); pres.HasResult && pres.HasReviewContext && pres.Headline != "" {
			parts = append(parts, "验收："+pres.Headline)
		}
		return parts
	}

	if active != nil {
		parts = append(parts, "当前："+goalNodeLabel(active))
		return parts
	}

	if stage == taskStagePendingReview {
		pres := DeriveTaskVerificationPresentation(t)
		if pres.IsExpired {
			parts = append(parts, "当前：复核审批已过期（不可人工核准）")
		} else if pres.MachinePassed != nil && !*pres.MachinePassed {
			parts = append(parts, "当前：机器检查未通过（不可人工转绿）")
		} else {
			parts = append(parts, "当前：待人工复核（补充要求未核实）")
		}
		return parts
	}

	if knownTotal && stage != "paused" {
		nextRef := strings.TrimSpace(t.CodingSOP.NextNodeRef)
		nextID := strings.TrimSpace(t.CodingSOP.NextNodeID)
		if nextRef != "" || nextID != "" {
			label := goalNodeRefLabel(nextRef)
			if label == "" {
				label = nextID
			}
			switch {
			case stage == "waiting_approval":
				parts = append(parts, "当前："+label+"（等待审批）")
			case stage == "running" || stage == "executing":
				parts = append(parts, "当前："+label+"（进行中）")
			default:
				parts = append(parts, "待执行："+label)
			}
		}
	}
	return parts
}

var (
	nodeCtxCanceledRe = regexp.MustCompile(`(?i)\bcontext(?:\.|\s+)canceled\b`)
	nodeCtxTimeoutRe  = regexp.MustCompile(`(?i)\bcontext(?:\.|\s+)deadline\s*exceeded\b`)
)

func goalNodeLabel(node *uiprotocol.TaskCodingSOPNodeOut) string {
	if node == nil {
		return ""
	}
	label := goalNodeBaseLabel(node)
	if label == "" {
		label = "当前步骤"
	}
	status := strings.TrimSpace(node.Status)
	statusLabel := goalNodeStatusLabel(status)
	if statusLabel == "" {
		return label
	}
	if goalNodeIsStoppedStatus(status) || status == "waiting_approval" {
		if reason := goalNormalizeNodeReason(node.Summary, status, statusLabel); reason != "" && reason != label {
			return label + "（" + statusLabel + "：" + reason + "）"
		}
	}
	return label + "（" + statusLabel + "）"
}

func goalNodeIsStoppedStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case "failed", "blocked", "timed_out", "canceled", "cancelled":
		return true
	default:
		return false
	}
}

func goalNodeContextKind(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "context canceled", "context.canceled", "canceled", "cancelled", "canceled before execution":
		return "canceled", true
	case "context deadline exceeded", "context.deadlineexceeded", "deadline exceeded", "timed_out", "timed out", "timed out before execution":
		return "timed_out", true
	default:
		return "", false
	}
}

func goalReplaceEmbeddedContextErrors(s string) string {
	s = nodeCtxCanceledRe.ReplaceAllString(s, "已取消")
	s = nodeCtxTimeoutRe.ReplaceAllString(s, "已超时")
	return s
}

func goalIsSimpleKeyValueToken(tok string) bool {
	k, v, ok := strings.Cut(tok, "=")
	if !ok || k == "" || v == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func goalIsRawMachineNodeSummary(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "skipped because dependency ") {
		return true
	}
	for _, r := range trimmed {
		if r >= 0x4e00 && r <= 0x9fff {
			return false
		}
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return true
	}
	kvCount := 0
	for _, f := range fields {
		if goalIsSimpleKeyValueToken(f) {
			kvCount++
		}
	}
	if kvCount == len(fields) {
		return true
	}
	return kvCount >= 2 && len(fields)-kvCount <= 1
}

func goalHasMeaningfulSummaryText(s string) bool {
	if s == "" {
		return false
	}
	cleaned := strings.ReplaceAll(s, "[已隐藏路径]", "")
	cleaned = strings.ReplaceAll(cleaned, "[已隐藏]", "")
	cleaned = strings.Trim(cleaned, " \t\r\n·:;,.，。；：()（）[]{}-—_/\\")
	return cleaned != ""
}

// goalSafeNodeSummary 清洗节点摘要中的控制字符、凭据密钥、宿主绝对路径与内部接口名，
// 保留可读业务信息、真实失败原因与权限影响说明。
func goalSafeNodeSummary(raw string) string {
	s := lineText(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(strings.ToLower(s), "-----begin") {
		return ""
	}
	s = usageURLCredsRe.ReplaceAllString(s, "[已隐藏]")
	s = usageAuthHeaderRe.ReplaceAllString(s, "[已隐藏]")
	s = usageKeyValueRe.ReplaceAllString(s, "[已隐藏]")
	s = usageSecretTokenRe.ReplaceAllString(s, "[已隐藏]")
	s = usageUnixPathRe.ReplaceAllString(s, "[已隐藏路径]")
	s = usageWinPathRe.ReplaceAllString(s, "[已隐藏路径]")
	s = goalNaturalGap(s)
	s = strings.TrimSpace(s)
	if !goalHasMeaningfulSummaryText(s) {
		return ""
	}
	runes := []rune(s)
	if len(runes) > 160 {
		return string(runes[:157]) + "…"
	}
	return s
}

func goalNormalizeNodeReason(summary, status, statusLabel string) string {
	clean := goalSafeNodeSummary(summary)
	if clean == "" {
		return ""
	}
	if kind, exact := goalNodeContextKind(clean); exact {
		switch kind {
		case "canceled":
			if status == "canceled" || status == "cancelled" || statusLabel == "已取消" {
				return ""
			}
			return "运行已取消"
		case "timed_out":
			if status == "timed_out" || statusLabel == "超时" {
				return ""
			}
			return "已超时"
		}
	}
	if goalIsRawMachineNodeSummary(clean) {
		return ""
	}
	clean = goalReplaceEmbeddedContextErrors(clean)
	if strings.EqualFold(clean, status) || clean == statusLabel {
		return ""
	}
	return clean
}

var goalKnownNodeRefLabels = map[string]string{
	"goal.require_brief":          "核对目标简报",
	"workspace.inspect":           "扫描工程基线",
	"context.fetch_rules":         "读取项目规则",
	"l2.plan_slice":               "生成改动计划",
	"permission.approve_change":   "审批改动计划",
	"verification.check_baseline": "基线验收检查",
	"l2.change_and_self_test":     "修改隔离副本并自测",
	"workspace.freeze":            "冻结候选补丁",
	"verification.bind_candidate": "绑定候选快照",
	"verification.isolated_tests": "独立行为测试",
	"review.goal_and_scope":       "核对目标与范围",
	"review.project_standards":    "核对项目规范",
	"verification.combine":        "汇总验收结论",
	"plan":                        "制定计划",
	"exec":                        "执行",
	"execute":                     "执行",
	"verify":                      "独立验收",
	"verification":                "独立验收",
	"build":                       "构建",
	"test":                        "测试",
	"review":                      "复核",
}

// goalKnownNodeRefLabel 查询已知节点引用表：
// specific=true 表示具体协议节点（如 context.fetch_rules@1、l2.plan_slice@1）或已登记能力，优先显示中文步骤名；
// specific=false 且 known=true 表示通用短阶段名（如 plan/exec/verify），运行/完成态允许保留安全业务摘要。
func goalKnownNodeRefLabel(ref string) (label string, specific bool, known bool) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return "", false, false
	}
	lookup := func(key string) (string, bool, bool) {
		if l, ok := goalKnownNodeRefLabels[key]; ok {
			return l, strings.Contains(key, "."), true
		}
		if l, ok := goalKnownCapabilityLabels[key]; ok {
			return l, strings.Contains(key, "."), true
		}
		return "", false, false
	}
	if l, spec, ok := lookup(trimmed); ok {
		return l, spec, true
	}
	if base, _, hasVer := strings.Cut(trimmed, "@"); hasVer && base != "" {
		if l, spec, ok := lookup(base); ok {
			return l, spec, true
		}
	}
	return "", false, false
}

func goalNodeRefLabel(ref string) string {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return ""
	}
	if label, _, ok := goalKnownNodeRefLabel(trimmed); ok {
		return label
	}
	return goalCapabilityLabel(trimmed)
}

func goalNodeStatusLabel(status string) string {
	switch strings.TrimSpace(status) {
	case "done", "succeeded", "passed", "ok":
		return "已完成"
	case "running", "in_progress":
		return "进行中"
	case "waiting_approval":
		return "等待审批"
	case "blocked":
		return "受阻"
	case "failed":
		return "失败"
	case "timed_out":
		return "超时"
	case "canceled", "cancelled":
		return "已取消"
	case "paused":
		return "已暂停"
	case "skipped":
		return "已跳过"
	default:
		return ""
	}
}

func goalNodeDone(status string) bool {
	switch strings.TrimSpace(status) {
	case "done", "succeeded", "passed", "ok":
		return true
	default:
		return false
	}
}

func goalNodeTerminal(status string) bool {
	if goalNodeDone(status) {
		return true
	}
	switch strings.TrimSpace(status) {
	case "failed", "blocked", "timed_out", "canceled", "cancelled", "skipped":
		return true
	default:
		return false
	}
}

// goalDurationLine 分开展示处理中、等待、已暂停与终态的真实时长：
// 终态与暂停仅根据可信开始与结束时间计算并冻结，绝不随当前时间增长，也绝不把 UpdatedAt 当作总时长起点。
func goalDurationLine(t *uiprotocol.TaskDetailOut, stage string) string {
	if t == nil {
		return ""
	}
	stage = strings.TrimSpace(stage)
	if isGoalTaskTerminal(stage) {
		if d, ok := goalTerminalDuration(t); ok {
			return "用时：" + goalElapsedDuration(d)
		}
		return ""
	}
	if stage == "paused" {
		if d, ok := goalTerminalDuration(t); ok {
			return "已用时：" + goalElapsedDuration(d) + "（已暂停）"
		}
		return ""
	}

	now := goalNow()
	start, hasStart := goalTaskStartTime(t)
	hasTotal := hasStart && !now.Before(start)

	if isGoalTaskWaiting(stage) {
		waitSince, hasWait := goalWaitingSince(t, stage)
		if hasWait && !now.Before(waitSince) {
			parts := []string{"已等待：" + goalElapsedDuration(now.Sub(waitSince))}
			if hasTotal && start.Before(waitSince) {
				parts = append(parts, "累计已用 "+goalElapsedDuration(now.Sub(start)))
			}
			return strings.Join(parts, " · ")
		}
		if hasTotal {
			return "已等待：" + goalElapsedDuration(now.Sub(start))
		}
		return ""
	}

	var stepStart time.Time
	hasStep := false
	if node := goalRunningNode(t); node != nil {
		if ts, ok := goalParseTime(node.StartedAt); ok && !now.Before(ts) {
			stepStart, hasStep = ts, true
		}
	}
	updatedAt, hasUpdated := goalParseTime(t.UpdatedAt)
	if hasUpdated && now.Before(updatedAt) {
		hasUpdated = false
	}

	if hasTotal {
		parts := []string{"已用时：" + goalElapsedDuration(now.Sub(start))}
		if hasStep && stepStart.After(start) {
			parts = append(parts, "当前步骤已进行 "+goalElapsedDuration(now.Sub(stepStart)))
		} else if hasUpdated && updatedAt.After(start) {
			parts = append(parts, "距上次更新 "+goalElapsedDuration(now.Sub(updatedAt)))
		}
		return strings.Join(parts, " · ")
	}
	if hasStep {
		return "当前步骤已进行：" + goalElapsedDuration(now.Sub(stepStart))
	}
	if hasUpdated {
		return "距上次更新：" + goalElapsedDuration(now.Sub(updatedAt))
	}
	return ""
}

// goalTaskStartTime 仅取可信的开始时间（CreatedAt -> 最早 run.StartedAt -> 首节点 StartedAt），
// 绝不使用 UpdatedAt 或待审批时间替代总时长起点。
func goalTaskStartTime(t *uiprotocol.TaskDetailOut) (time.Time, bool) {
	if t == nil {
		return time.Time{}, false
	}
	if ts, ok := goalParseTime(t.CreatedAt); ok {
		return ts, true
	}
	var earliest time.Time
	found := false
	for _, r := range t.Runs {
		if ts, ok := goalParseTime(r.StartedAt); ok {
			if !found || ts.Before(earliest) {
				earliest, found = ts, true
			}
		}
	}
	if found {
		return earliest, true
	}
	if t.CodingSOP != nil && len(t.CodingSOP.Nodes) > 0 {
		for _, node := range t.CodingSOP.Nodes {
			if ts, ok := goalParseTime(node.StartedAt); ok {
				if !found || ts.Before(earliest) {
					earliest, found = ts, true
				}
			}
		}
		if found {
			return earliest, true
		}
	}
	return time.Time{}, false
}

func goalTaskTerminalEndTime(t *uiprotocol.TaskDetailOut) (time.Time, bool) {
	if t == nil {
		return time.Time{}, false
	}
	var latest time.Time
	found := false
	consider := func(ts time.Time) {
		if !found || ts.After(latest) {
			latest, found = ts, true
		}
	}
	if ts, ok := goalParseTime(t.UpdatedAt); ok {
		consider(ts)
	}
	if t.CodingSOP != nil {
		for _, node := range t.CodingSOP.Nodes {
			ts, ok := goalParseTime(node.StartedAt)
			if !ok {
				continue
			}
			if node.DurationMs > 0 {
				consider(ts.Add(time.Duration(node.DurationMs) * time.Millisecond))
			} else if goalNodeTerminal(node.Status) {
				consider(ts)
			}
		}
	}
	return latest, found
}

func goalTerminalDuration(t *uiprotocol.TaskDetailOut) (time.Duration, bool) {
	start, hasStart := goalTaskStartTime(t)
	end, hasEnd := goalTaskTerminalEndTime(t)
	if !hasStart || !hasEnd || !end.After(start) {
		return 0, false
	}
	return end.Sub(start), true
}

func goalWaitingSince(t *uiprotocol.TaskDetailOut, stage string) (time.Time, bool) {
	if t == nil {
		return time.Time{}, false
	}
	if stage == "waiting_approval" {
		for _, p := range t.Pending {
			if ts, ok := goalParseTime(p.At); ok {
				return ts, true
			}
		}
		if t.CodingSOP != nil {
			for i := range t.CodingSOP.Nodes {
				if strings.TrimSpace(t.CodingSOP.Nodes[i].Status) == "waiting_approval" {
					if ts, ok := goalParseTime(t.CodingSOP.Nodes[i].StartedAt); ok {
						return ts, true
					}
				}
			}
		}
	}
	if ts, ok := goalParseTime(t.UpdatedAt); ok {
		return ts, true
	}
	return goalTaskStartTime(t)
}

func goalParseTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if ts, err := time.Parse(layout, value); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

func goalElapsedDuration(d time.Duration) string {
	if d < 0 {
		return ""
	}
	switch {
	case d < time.Second:
		return "不足 1 秒"
	case d < time.Minute:
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d 分 %02d 秒", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%d 小时 %d 分", int(d.Hours()), int(d.Minutes())%60)
	}
}

func goalNextStepText(t *uiprotocol.TaskDetailOut, stage string) string {
	if _, sum := taskCurrentSubagents(t); sum != nil && sum.BlocksRedispatch {
		return "存在未确认子运行，已阻止重发；按 Ctrl+R 只读核对执行容器回收结果，核实后再重试。"
	}
	if t != nil && t.Failure != nil {
		switch strings.TrimSpace(t.Failure.Kind) {
		case "deadline_exceeded":
			return "已超过时间上限；在对话中说明是否调整范围，不会自动重发。"
		case "sop_denied":
			return "如仍需执行，在对话中说明并重新确认；不会自动重发。"
		case "no_change_needed":
			return "当前工程无需改动；在对话中说明下一步目标。"
		}
	}
	switch stage {
	case "waiting_approval":
		return "查看并批准或拒绝这项敏感操作（Ctrl+P）；未决定前后台继续等待。"
	case taskStagePendingReview:
		pres := DeriveTaskVerificationPresentation(t)
		if pres.IsExpired {
			return "人工复核审批已过期（不可凭旧审批核准）；按 Ctrl+P / Ctrl+T 或回复“复核候选”补断言复验或驳回。"
		}
		if pres.MachinePassed != nil && !*pres.MachinePassed {
			return "既有机器检查未通过（禁止人工核准转绿）；按 Ctrl+P / Ctrl+T 或回复“复核候选”查看差异或驳回。"
		}
		return "按 Ctrl+P / Ctrl+T 或回复“复核候选”核对补丁差异、补断言复验或逐项检查后人工核准/驳回（不会新开 L2）。"
	case "running", "executing":
		return "等待当前步骤完成；完成后自动进入独立验收。"
	case "verifying":
		return "等待独立验收结论；通过后冻结交付产物。"
	case "freezing":
		return "等待产物冻结完成。"
	case "reconciling":
		return "等待后台核对真实结果；按 Ctrl+R 可立即核对。"
	case "paused":
		return "在对话中说明继续或调整；按 Ctrl+R 核对最新状态。"
	case "pause_requested":
		return "等待后台确认暂停；按 Ctrl+R 核对结果。"
	case "cancel_requested":
		return "等待后台确认停止；按 Ctrl+R 核对结果。"
	case "succeeded":
		pres := DeriveTaskVerificationPresentation(t)
		switch pres.Category {
		case "human_approved":
			return "审阅交付产物（补充要求经人工核准放行、非全量机验，回复“查看复核”可回看复核记录）；确认后再决定是否合入原工程。"
		case "machine_reverified":
			return "审阅交付产物（原机器验收与补充断言均已通过，回复“查看复核”可回看复核记录）；确认后再决定是否合入原工程。"
		default:
			return "审阅交付产物；确认后再决定是否合入原工程。"
		}
	case "failed", "verification_failed":
		pres := DeriveTaskVerificationPresentation(t)
		if pres.Category == "human_rejected" {
			return "该冻结候选已由人工复核驳回（回复“查看复核”可回看）；在对话中说明如何调整，不会自动重发。"
		}
		if pres.Category == "reverify_failed" {
			return "补充声明式断言复验未通过（回复“查看复核”可查看逐条失败明细）；在对话中说明如何调整，不会自动重发。"
		}
		return "在对话中说明如何调整；按 Ctrl+R 重新核对状态。"
	case "canceled", "cancelled":
		return "如需继续，在对话中说明；不会自动重发。"
	case "starting", "preparing", "queued", "pending":
		return "系统会自动继续，无需操作。"
	case "":
		return "等待后台回报；按 Ctrl+R 可立即核对。"
	default:
		return "按 Ctrl+R 核对最新状态。"
	}
}

func goalDeliveryText(t *uiprotocol.TaskDetailOut) string {
	if t == nil {
		return "尚未生成产物"
	}
	pres := DeriveTaskVerificationPresentation(t)
	parts := []string{}
	if strings.TrimSpace(t.Stage) == taskStagePendingReview {
		if pres.IsExpired {
			parts = append(parts, "冻结候选已生成，人工复核审批已过期（不可凭旧审批核准；可补断言复验或驳回，未自动合入原工程）")
		} else {
			parts = append(parts, "冻结候选已生成，待补断言复验或人工核准后方可交付（未自动合入原工程）")
		}
	}
	if sop := t.CodingSOP; sop != nil {
		if sop.Deliverable {
			if pres.Category == "human_approved" {
				parts = append(parts, "候选补丁已生成（人工核准放行，非全量机验，未自动合入原工程）")
			} else {
				parts = append(parts, "候选补丁已生成，未自动合入原工程")
			}
		}
		if len(sop.ChangedPaths) > 0 {
			parts = append(parts, "变更 "+strings.Join(sop.ChangedPaths, "、"))
		}
		if sop.PatchDigest != "" {
			parts = append(parts, "校验 "+goalDisplayID(sop.PatchDigest))
		}
	}
	if len(t.Artifacts) > 0 {
		refs := make([]string, 0, len(t.Artifacts))
		for _, a := range t.Artifacts {
			refs = append(refs, a.Ref+"（"+firstNonEmpty(a.Kind, "产物")+"）")
		}
		parts = append(parts, "产物 "+strings.Join(refs, "、"))
	}
	if len(parts) == 0 {
		if isGoalTaskTerminal(t.Stage) {
			return "未生成交付产物"
		}
		return "尚未生成产物；完成后在本地冻结候选补丁"
	}
	return strings.Join(parts, " · ")
}

func goalFailureText(t *uiprotocol.TaskDetailOut) string {
	if t == nil || t.Failure == nil {
		return ""
	}
	label := goalFailureKindLabel(t.Failure.Kind)
	reason := strings.TrimSpace(t.Failure.Reason)
	switch {
	case label != "" && reason != "":
		return "失败原因：" + label + "：" + reason
	case label != "":
		return "失败原因：" + label
	case reason != "":
		return "失败原因：" + reason
	default:
		return ""
	}
}

func goalFailureKindLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case "":
		return ""
	case "prepare_error":
		return "准备执行环境失败"
	case "run_error":
		return "运行异常"
	case "run_failed":
		return "执行失败"
	case "run_stopped":
		return "运行已停止"
	case "deadline_exceeded":
		return "超过时间上限"
	case "interrupted_by_restart":
		return "被重启中断"
	case "stop_unconfirmed":
		return "停止未确认"
	case "event_budget_exhausted":
		return "事件预算用尽"
	case "stale_outcome":
		return "结果已过期"
	case "freeze_error":
		return "冻结产物失败"
	case "check_error":
		return "验收检查异常"
	case "verification_inconclusive":
		return "验收无法确定"
	case "checkpoint_error":
		return "检查点异常"
	case "capability_unavailable":
		return "所需能力不可用"
	case "sop_denied":
		return "审批被拒绝"
	case "sop_blocked":
		return "执行流程受阻"
	case "human_review_rejected":
		return "人工复核驳回"
	case "no_change_needed":
		return "无需改动"
	default:
		return SafeText(kind)
	}
}

func goalVerificationText(t *uiprotocol.TaskDetailOut) string {
	if t == nil {
		return ""
	}
	pres := DeriveTaskVerificationPresentation(t)
	if !pres.HasResult {
		return ""
	}
	v := t.Verification
	if pres.HasReviewContext {
		line := "验收结论：" + pres.Headline
		if pres.MachineSummary != "" {
			line += " · 原机器结论：" + pres.MachineSummary
		}
		if pres.SourceLabel != "" {
			line += " · 来源：" + pres.SourceLabel
		}
		if pres.Approver != "" {
			line += " · 处理人：" + pres.Approver
		}
		if pres.Reason != "" {
			line += " · " + pres.Reason
		}
		if v != nil && v.ReportRef != "" {
			line += " · 报告 " + goalDisplayID(v.ReportRef)
		}
		return line
	}
	if v == nil {
		return ""
	}
	label := goalVerdictLabel(v.Verdict)
	if strings.TrimSpace(v.Source) == uiprotocol.TaskVerificationSourceMachine {
		switch strings.TrimSpace(v.Verdict) {
		case "verified", "passed", "pass", "ok":
			label = "机器通过"
		case "inconclusive":
			label = "未核实"
		}
	}
	line := "验收结论：" + label
	if raw := strings.TrimSpace(v.Verdict); raw != "" && raw != label {
		line += "（" + raw + "）"
	}
	if src := taskVerificationSourceLabel(v.Source); src != "" {
		line += " · 来源：" + src
	}
	if v.MachinePassed != nil {
		if *v.MachinePassed {
			line += " · 机器检查通过"
		} else {
			line += " · 机器检查未通过"
		}
	}
	if reason := strings.TrimSpace(v.Reason); reason != "" {
		line += " · " + reason
	}
	if v.ReportRef != "" {
		line += " · 报告 " + goalDisplayID(v.ReportRef)
	}
	return line
}

func goalVerdictLabel(verdict string) string {
	switch strings.TrimSpace(verdict) {
	case "verified", "passed", "pass", "ok":
		return "通过"
	case "rejected", "failed", "fail":
		return "未通过"
	case "inconclusive":
		return "无法确定"
	case "":
		return "未给出"
	default:
		return SafeText(verdict)
	}
}

func goalVerificationFindings(t *uiprotocol.TaskDetailOut) string {
	if t == nil {
		return ""
	}
	pres := DeriveTaskVerificationPresentation(t)
	var findings []string
	if t.Verification != nil && pres.Category != "human_approved" {
		switch strings.TrimSpace(t.Verification.Verdict) {
		case "rejected", "failed", "inconclusive":
			if reason := strings.TrimSpace(t.Verification.Reason); reason != "" {
				findings = append(findings, reason)
			}
		}
	}
	if sop := t.CodingSOP; sop != nil {
		for _, chk := range sop.Checks {
			switch strings.TrimSpace(chk.Status) {
			case "failed", "rejected", "inconclusive", "blocked":
				if summary := strings.TrimSpace(chk.Summary); summary != "" {
					findings = append(findings, summary)
				}
				findings = append(findings, chk.Findings...)
			}
		}
	}
	return strings.Join(appendUniqueText(nil, findings...), "；")
}

func goalRunConfigText(t *uiprotocol.TaskDetailOut) string {
	if t == nil {
		return ""
	}
	parts := []string{}
	if t.Model != "" {
		parts = append(parts, "模型 "+t.Model)
	} else if t.ProfileRef != "" {
		parts = append(parts, "档位 "+t.ProfileRef)
	}
	if ws := firstNonEmpty(t.WorkspaceLabel, t.WorkspaceRef); ws != "" {
		parts = append(parts, "工程 "+ws)
	}
	if t.VerifierRef != "" {
		parts = append(parts, "验收器 "+t.VerifierRef)
	}
	return strings.Join(parts, " · ")
}

func (m *model) goalRunCheckText(run *chatGoalRun) string {
	if run == nil {
		return ""
	}
	parts := []string{}
	if run.result.TopicID != "" {
		topic := "议题 " + goalDisplayID(run.result.TopicID)
		if run.result.TopicCreated {
			topic += "（新建）"
		}
		parts = append(parts, topic)
	}
	if run.result.GoalID != "" {
		goal := fmt.Sprintf("目标 %s（r%d", goalDisplayID(run.result.GoalID), run.result.GoalRevision)
		if run.result.GoalCreated {
			goal += " · 新建"
		}
		goal += "）"
		parts = append(parts, goal)
	}
	if tid := run.taskID(); tid != "" {
		parts = append(parts, "任务 "+goalDisplayID(tid))
	}
	if run.task != nil && run.task.Revision > 0 {
		parts = append(parts, fmt.Sprintf("修订 r%d", run.task.Revision))
	}
	if run.caps.InstanceID != "" && run.caps.InstanceID != m.caps.InstanceID {
		parts = append(parts, "执行服务 "+goalDisplayID(run.caps.InstanceID))
	}
	if run.result.Replayed {
		parts = append(parts, "已核对命中既有目标，未重复创建")
	}
	return strings.Join(parts, " · ")
}

// chatGoalPermModalLines 渲染原对话内审批确认页的可滚动正文（保留弹窗关闭逻辑与真实范围说明）；
// 固定在底部的操作/状态提示由 chatGoalPermModalFooterLines 单独渲染，不随正文滚动。
func (m *model) chatGoalPermModalLines(width int) []string {
	lines, _ := m.chatGoalPermModalBody(width)
	return lines
}

// chatGoalPermModalBody 返回可滚动正文及当前选中选项所在行（从 0 起，未找到为 -1）。
func (m *model) chatGoalPermModalBody(width int) ([]string, int) {
	g := &m.chat.goal
	pm := g.permModal
	if pm == nil {
		return nil, -1
	}
	var lines []string
	selectedRow := -1
	add := func(s string) {
		lines = append(lines, wrap(SafeText(s), width)...)
	}
	kind := classifyGoalApproval(pm.perm)
	allowPhrase, rejectPhrase := goalApprovalPhrases(kind)
	if kind == goalApprovalCodingPlan {
		add("── 改动计划审批 ──")
	} else {
		add("── 敏感操作审批 ──")
	}
	add("说明：本次目标启动不包含该操作，需要你单独决定；普通字母键不构成同意或拒绝。")
	add(fmt.Sprintf("目标：任务 %s · 修订 r%d · 运行 %s · 授权轮次 %d", goalDisplayID(pm.taskID), pm.revision, goalDisplayID(pm.perm.Run), pm.perm.GrantEpoch))
	if g.run != nil && g.run.caps.InstanceID != "" {
		add("执行服务：" + goalDisplayID(g.run.caps.InstanceID) + "（与顾问对话隔离）")
	}
	add("权限核对号：" + goalDisplayID(pm.perm.PermissionRef))
	scope := ""
	if g.run != nil && g.run.task != nil {
		scope = formatGoalApprovalScope(kind, *g.run.task, pm.perm)
	}
	if scope != "" {
		add("审批范围：" + scope)
	} else {
		if pm.perm.Purpose != "" {
			add("用途：" + pm.perm.Purpose)
		}
		if len(pm.perm.Argv) > 0 {
			add("请求命令：" + strings.Join(pm.perm.Argv, " "))
		}
	}
	lines = append(lines, "")
	for i, opt := range permissionOptions() {
		optLabel := goalPermOptionLabel(opt)
		if opt == uiprotocol.TaskPermissionAllowOnce && allowPhrase != "" {
			optLabel += "（对话可回复“" + allowPhrase + "”）"
		} else if opt == uiprotocol.TaskPermissionReject && rejectPhrase != "" {
			optLabel += "（对话可回复“" + rejectPhrase + "”）"
		}
		if i == pm.idx {
			selectedRow = len(lines)
		}
		add(selectMark(i == pm.idx) + optLabel)
	}
	lines = append(lines, "")
	return lines, selectedRow
}

// chatGoalPermModalFooterLines 渲染固定在审批弹窗底部的操作/状态提示，始终可见且不参与正文滚动。
func (m *model) chatGoalPermModalFooterLines(width int) []string {
	pm := m.chat.goal.permModal
	if pm == nil {
		return nil
	}
	var text string
	switch {
	case pm.pending:
		text = fmt.Sprintf("状态：正在提交决定（%s · 核对号 %s）… Esc 仅停止本机等待。", goalPermOptionLabel(pm.optionID), goalDisplayID(pm.cmdID))
	case pm.uncertain:
		text = fmt.Sprintf("状态：核对号 %s 的决定结果未确认（后台可能已提交，不代表已取消）；按 Ctrl+R 核对。", goalDisplayID(pm.cmdID))
		if pm.errMsg != "" {
			text += "错误：" + pm.errMsg
		}
	case pm.errMsg != "":
		text = "上次答复未通过：" + pm.errMsg
	default:
		text = "操作：↑↓ 选择 · Enter 提交决定 · Esc 暂不答复并返回原对话"
	}
	return wrap(SafeText(text), width)
}

// chatGoalActivityLines 在顾问空闲但目标核实/启动/追踪活跃时，给出紧凑的就地状态条（最多 1 行）。
func (m *model) chatGoalActivityLines(width, avail int) []string {
	c := &m.chat
	g := &c.goal
	// 审批确认页为最上层模态时，底部固定显示其操作/状态提示，不随正文滚动。
	if c.help || c.approval != nil {
		return nil
	}
	if g.permModal != nil {
		return m.chatGoalPermModalFooterLines(max(width, 1))
	}
	if c.activity != nil || c.queue.open {
		return nil
	}
	if avail <= 1 || width <= 0 {
		return nil
	}
	if line := m.goalActivitySummaryLine(width); line != "" {
		return []string{line}
	}
	return nil
}

func findPlanManualOption(plan *GoalPlan) *uiprotocol.GoalsPreviewManualOption {
	if plan == nil || plan.StartArgs.SuiteID == "" {
		return nil
	}
	for i := range plan.Preview.ManualOptions {
		opt := &plan.Preview.ManualOptions[i]
		if opt.SuiteID == plan.StartArgs.SuiteID &&
			(plan.StartArgs.SuiteRevision == "" || opt.SuiteRevision == "" || opt.SuiteRevision == plan.StartArgs.SuiteRevision) {
			return opt
		}
	}
	return nil
}

func findPlanProfile(plan *GoalPlan) *uiprotocol.TaskProfileOut {
	if plan == nil || plan.Preview.Execution == nil || plan.StartArgs.ProfileRef == "" {
		return nil
	}
	for i := range plan.Preview.Execution.Profiles {
		if plan.Preview.Execution.Profiles[i].Ref == plan.StartArgs.ProfileRef {
			return &plan.Preview.Execution.Profiles[i]
		}
	}
	return nil
}

func findPlanWorkspace(plan *GoalPlan) *uiprotocol.TaskWorkspaceOut {
	if plan == nil || plan.Preview.Execution == nil || plan.StartArgs.WorkspaceRef == "" {
		return nil
	}
	for i := range plan.Preview.Execution.Workspaces {
		if plan.Preview.Execution.Workspaces[i].Ref == plan.StartArgs.WorkspaceRef {
			return &plan.Preview.Execution.Workspaces[i]
		}
	}
	return nil
}

func findPlanVerifier(plan *GoalPlan) *uiprotocol.TaskVerifierOut {
	if plan == nil || plan.Preview.Execution == nil || plan.StartArgs.VerifierRef == "" {
		return nil
	}
	for i := range plan.Preview.Execution.Verifiers {
		if plan.Preview.Execution.Verifiers[i].Ref == plan.StartArgs.VerifierRef {
			return &plan.Preview.Execution.Verifiers[i]
		}
	}
	return nil
}
