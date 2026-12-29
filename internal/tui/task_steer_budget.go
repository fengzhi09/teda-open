package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// formatTaskSteerBudgetLines 展示后端 cost_impact.budget：
// 目标累计时间、分币种参考用量、剩余阈值、待用户决定的预算提醒与可操作的预算入口。
// 未知值一律写未知并保留原因，绝不按零处理；金额只是参考估算，不是账单。
func formatTaskSteerBudgetLines(b *uiprotocol.TaskSteerBudgetImpactOut, width int, budgetEntry bool) []string {
	if b == nil {
		return wrap(SafeText("预算影响：后台未返回预算明细（未知，不按零处理）。"), width)
	}
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	add("── 预算提醒与剩余阈值 ──")
	add("口径说明：预算金额仅按公开参考单价估算，不是真实账单，不自动扣费；未知用量不按零元处理。")

	// 目标累计时间：优先预算投影的累计墙钟，其次目标用量汇总；都缺时显式未知。
	goalUsage := b.GoalUsage
	switch {
	case b.CumulativeWallMs > 0:
		text := fmt.Sprintf("目标累计时间：%s（按目标保留，换模型、重跑或重规划都不会清零）",
			formatTaskBudgetDurationMs(b.CumulativeWallMs))
		if goalUsage != nil && (goalUsage.TaskCount > 0 || goalUsage.Runs > 0) {
			text += fmt.Sprintf("；目标累计覆盖 %d 个任务 / %d 次运行", goalUsage.TaskCount, goalUsage.Runs)
			if goalUsage.TasksOmitted > 0 {
				text += fmt.Sprintf("（另有 %d 个任务未列出）", goalUsage.TasksOmitted)
			}
		}
		add(text)
	case goalUsage != nil && goalUsage.WallClockMs > 0:
		add(fmt.Sprintf("目标累计时间：%s（按目标保留，换模型、重跑或重规划都不会清零）",
			formatTaskBudgetDurationMs(goalUsage.WallClockMs)))
	default:
		add("目标累计时间：未知（后台未返回累计时长，不按零处理）")
	}

	// 分币种参考用量：本任务与目标累计分别列示，不换汇、不把未知当零。
	if taskSpent := formatSteerBudgetCurrencies(b.SpentByCurrency); taskSpent != "" {
		add("本任务参考用量（按币种，不换汇）：" + taskSpent)
	} else if goalUsage == nil {
		add("本任务参考用量：未知（后台未返回分币种用量，不按零处理）")
	}
	if goalUsage != nil {
		if goalSpent := formatSteerBudgetCurrencies(goalUsage.ByCurrency); goalSpent != "" {
			add("目标累计参考用量（按币种，不换汇）：" + goalSpent)
		} else {
			add("目标累计参考用量：未知（无分币种记录，不按零处理）")
		}
		if goalUsage.UnknownPhases > 0 {
			add(fmt.Sprintf("目标用量统计缺口：%d 个阶段用量未知（不按零处理）", goalUsage.UnknownPhases))
		}
	}

	// 预算策略与剩余阈值。
	if b.PolicyEnabled {
		policy := []string{"已启用"}
		if cur := strings.TrimSpace(b.Currency); cur != "" {
			policy = append(policy, "币种 "+cur)
		}
		if b.CostLimitMicros > 0 {
			policy = append(policy, "参考金额上限 "+budgetMoney(firstNonEmpty(b.Currency, "未知币种"), b.CostLimitMicros))
		}
		if b.MaxCumulativeMs > 0 {
			policy = append(policy, "累计时限 "+formatTaskBudgetDurationMs(b.MaxCumulativeMs))
		}
		if dl := strings.TrimSpace(b.Deadline); dl != "" {
			policy = append(policy, "截止 "+dl)
		}
		add("预算策略：" + strings.Join(policy, " · ") + "。")
	} else {
		add("预算策略：未启用额外预算阈值。")
	}

	moneyRemaining := "未知"
	if b.RemainingMicros != nil {
		moneyRemaining = budgetMoney(firstNonEmpty(b.Currency, "未知币种"), *b.RemainingMicros)
		if *b.RemainingMicros < 0 {
			moneyRemaining += "（已超参考金额阈值）"
		}
	}
	timeRemaining := "未知"
	if b.RemainingTimeMs != nil {
		timeRemaining = formatTaskBudgetDurationMs(*b.RemainingTimeMs)
		if *b.RemainingTimeMs < 0 {
			timeRemaining += "（已超累计时限）"
		}
	}
	if b.RemainingMicros != nil || b.RemainingTimeMs != nil || b.BudgetUnknown || b.PolicyEnabled {
		add(fmt.Sprintf("剩余阈值：参考金额 %s · 累计时间 %s", moneyRemaining, timeRemaining))
	}

	var unknownReasons []string
	unknownReasons = append(unknownReasons, b.UnknownReasons...)
	if goalUsage != nil {
		unknownReasons = append(unknownReasons, goalUsage.UnknownReasons...)
	}
	unknownReasons = dedupeStrings(unknownReasons)
	if b.BudgetUnknown {
		add("预算余额未知：存在未知用量或未知价格，不能据此认定仍有余量，未知不按零处理。")
	}
	if len(unknownReasons) > 0 {
		add("预算未知说明：" + strings.Join(unknownReasons, "；"))
	}

	// 待用户决定的预算提醒：明确“正等待你的决定”，并给出可操作入口，不代为授权或改预算。
	if alert := b.PendingAlert; alert != nil {
		status := "待处理"
		if alert.Blocking {
			status = "待处理（阻断重派发/调整）"
		}
		add(fmt.Sprintf("预算提醒：%s（%s，正等待你的决定）", taskBudgetAlertSummary(alert), status))
		if actions := taskBudgetActionLabels(alert.AllowedActions); actions != "" {
			add("预算提醒可操作：" + actions)
		}
		if b.RequiresUserDecision {
			add("本次调整不会代为决定预算提醒，也不会自动授权、修改预算或重复派发。")
		}
		if len(alert.UnknownReasons) > 0 || len(alert.UnknownAttemptIDs) > 0 {
			reasons := strings.Join(alert.UnknownReasons, "、")
			if reasons == "" {
				reasons = "存在未知用量或缺少参考单价"
			}
			add(fmt.Sprintf("提醒统计缺口：%s（未知尝试 %d 条，不按零放行）", reasons, len(alert.UnknownAttemptIDs)))
		}
	}
	if b.RequiresUserDecision || b.PendingAlert != nil {
		if budgetEntry {
			add("预算入口：按 Ctrl+B 打开预算提醒（继续本次 / 调额 / 暂停 / 停止），处理后才可继续重派发。")
		} else {
			add("预算入口：返回任务后按 Ctrl+B 打开预算提醒；全局预算设置按 F4。")
		}
	}

	for _, note := range b.Notes {
		if strings.TrimSpace(note) != "" {
			add("预算提示：" + note)
		}
	}
	return lines
}

// taskBudgetAlertSummary 汇总预算提醒触发原因；无摘要时回退到触发类别。
func taskBudgetAlertSummary(a *uiprotocol.TaskBudgetAlertOut) string {
	if a == nil {
		return "预算策略已触发"
	}
	var parts []string
	for _, t := range a.Triggers {
		text := strings.TrimSpace(t.Summary)
		if text == "" {
			text = strings.TrimSpace(t.Kind)
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		if a.CumulativeWallMs > 0 {
			return fmt.Sprintf("累计时间已达 %s", formatTaskBudgetDurationMs(a.CumulativeWallMs))
		}
		return "预算策略已触发"
	}
	return strings.Join(parts, "；")
}

// taskBudgetActionLabels 把后端允许动作翻译为中文操作名，空列表不制造按钮。
func taskBudgetActionLabels(actions []string) string {
	var labels []string
	for _, action := range actions {
		label := taskBudgetActionLabel(action)
		if strings.TrimSpace(label) != "" {
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, " / ")
}

// taskSteerNextActionLabel 把后端 next_actions 翻译为用户可读的后续动作。
func taskSteerNextActionLabel(action string) string {
	switch strings.TrimSpace(action) {
	case "replan_dispatch":
		return "重规划派发（新运行）"
	case "edit":
		return "修改待生效调整"
	case "cancel":
		return "取消待生效调整"
	case "dispatch":
		return "派发"
	default:
		return SafeText(action)
	}
}

// taskSteerNextActionLabels 汇总后续动作；空列表不制造动作。
func taskSteerNextActionLabels(actions []string) string {
	var labels []string
	for _, action := range actions {
		if label := strings.TrimSpace(taskSteerNextActionLabel(action)); label != "" {
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, " / ")
}

func dedupeStrings(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

// steerBudgetEntryAvailable 报告当前任务是否已有可直接打开的预算提醒；
// 任务号不一致时视为不可用，避免切换目标后串用旧提醒。
func (m *model) steerBudgetEntryAvailable(pv *uiprotocol.TasksSteerPreviewOut) bool {
	if !m.hasActiveTaskBudgetAlert() {
		return false
	}
	taskID := strings.TrimSpace(m.taskBudget.taskID)
	if pv != nil && taskID != "" && taskID != strings.TrimSpace(pv.TaskID) {
		return false
	}
	return true
}

// openSteerBudgetEntry 从运行中调整界面打开现有预算提醒；本地没有提醒时只读拉取。
// 绝不代为授权、修改预算或重复派发。
func (m *model) openSteerBudgetEntry() (tea.Model, tea.Cmd) {
	s := &m.steer
	if m.steerBudgetEntryAvailable(s.preview) && m.openTaskBudgetAlert() {
		return m, nil
	}
	if s.preview != nil && s.preview.CostImpact.Budget != nil && s.preview.CostImpact.Budget.PendingAlert != nil {
		s.notice = "正在只读获取该任务的预算提醒；不会代为决定或修改预算。"
		return m, m.startTaskBudgetGet(s.preview.TaskID, false)
	}
	s.notice = "当前没有待处理的预算提醒；全局预算设置可按 F4 打开。"
	return m, nil
}

// formatSteerBudgetCurrencies 分币种列示参考用量；未知金额保留币种与“未知”，不写零、不换汇。
func formatSteerBudgetCurrencies(list []uiprotocol.TaskUsageCurrencyOut) string {
	if len(list) == 0 {
		return ""
	}
	parts := make([]string, 0, len(list))
	for _, c := range list {
		cur := strings.TrimSpace(SafeText(c.Currency))
		if cur == "" {
			cur = "未知币种"
		}
		var amt string
		if c.KnownMicros != nil {
			amt = budgetMoney(cur, *c.KnownMicros)
			if !c.Complete || c.UnknownAttempts > 0 {
				amt += "（部分已知）"
			}
		} else {
			amt = cur + " 金额未知"
		}
		var tokParts []string
		if c.InputTokens != nil {
			tokParts = append(tokParts, fmt.Sprintf("入 %d", *c.InputTokens))
		}
		if c.OutputTokens != nil {
			tokParts = append(tokParts, fmt.Sprintf("出 %d", *c.OutputTokens))
		}
		if len(tokParts) > 0 {
			parts = append(parts, fmt.Sprintf("%s（%s Token）", amt, strings.Join(tokParts, " / ")))
		} else {
			parts = append(parts, amt)
		}
	}
	return strings.Join(parts, "；")
}
