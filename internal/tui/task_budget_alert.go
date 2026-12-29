package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// canAutoOpenTaskBudgetAlert 判断当前是否允许主动弹出受管任务预算告警弹窗：
// 绝不抢走正在输入的草稿按键、待答问题、审批弹窗、单轮预算确认或 F4 预算设置焦点。
func (m *model) canAutoOpenTaskBudgetAlert() bool {
	if m.mode == modeBudget {
		return false
	}
	if m.chat.approval != nil || m.chat.goal.permModal != nil {
		return false
	}
	if m.chat.question.focused {
		return false
	}
	if m.mode == modeTasks && m.tasks.screen == taskScreenPermission {
		return false
	}
	if m.mode == modeChat && strings.TrimSpace(m.chat.input.Value()) != "" {
		return false
	}
	return true
}

// syncTaskBudgetFromDetail 从 ui.tasks.get / resolve / policy 返回的 TaskDetailOut 同步受管任务预算与待处理告警。
func (m *model) syncTaskBudgetFromDetail(detail *uiprotocol.TaskDetailOut, instanceID, workspaceID string) {
	if detail == nil || strings.TrimSpace(detail.TaskID) == "" {
		return
	}
	tb := &m.taskBudget
	inst := strings.TrimSpace(instanceID)
	if inst == "" {
		inst = strings.TrimSpace(detail.Base.InstanceID)
	}
	if inst == "" {
		_, inst, _, _ = m.taskBudgetClient()
	}
	// 跨实例响应丢弃，避免旧实例告警串入新实例。
	if tb.instanceID != "" && inst != "" && tb.instanceID != inst {
		return
	}
	if tb.taskID != "" && tb.taskID != detail.TaskID {
		m.clearTaskBudgetForTaskSwitch(detail.TaskID)
	}
	tb.instanceID = inst
	if ws := strings.TrimSpace(workspaceID); ws != "" {
		tb.workspaceID = ws
	}
	if m.chat.goal.run != nil && strings.TrimSpace(m.chat.goal.run.goalID()) != "" {
		tb.goalID = strings.TrimSpace(m.chat.goal.run.goalID())
	}
	tb.taskID = detail.TaskID
	tb.taskRevision = detail.Revision
	tb.stage = detail.Stage

	if detail.Budget == nil {
		tb.priorityAction = ""
		tb.allowedActions = nil
		tb.allowedScopes = nil
		tb.alert = nil
		tb.alertOpen = false
		return
	}

	b := detail.Budget
	tb.priorityAction = strings.TrimSpace(b.PriorityAction)
	tb.allowedActions = append([]string(nil), b.AllowedActions...)
	tb.allowedScopes = append([]string(nil), b.AllowedScopes...)
	m.applyIncomingTaskBudgetAlert(b.PendingAlert)
}

// syncTaskBudgetFromGet 从 ui.task_budget.get / check 的结果同步告警与详情。
func (m *model) syncTaskBudgetFromGet(out uiprotocol.TaskBudgetGetOut, instanceID, workspaceID string) {
	if strings.TrimSpace(out.TaskID) == "" {
		return
	}
	tb := &m.taskBudget
	inst := strings.TrimSpace(instanceID)
	if inst == "" {
		inst = strings.TrimSpace(out.Base.InstanceID)
	}
	if tb.instanceID != "" && inst != "" && tb.instanceID != inst {
		return
	}
	if tb.workspaceID != "" {
		gotWS := strings.TrimSpace(workspaceID)
		if gotWS == "" {
			gotWS = strings.TrimSpace(out.Refs.WorkspaceID)
		}
		if gotWS != "" && tb.workspaceID != gotWS {
			return
		}
	}
	if tb.taskID != "" && tb.taskID != out.TaskID {
		m.clearTaskBudgetForTaskSwitch(out.TaskID)
	}
	tb.instanceID = inst
	if ws := strings.TrimSpace(workspaceID); ws != "" {
		tb.workspaceID = ws
	} else if strings.TrimSpace(out.Refs.WorkspaceID) != "" {
		tb.workspaceID = strings.TrimSpace(out.Refs.WorkspaceID)
	}
	if strings.TrimSpace(out.Refs.GoalID) != "" {
		tb.goalID = strings.TrimSpace(out.Refs.GoalID)
	}
	tb.taskID = out.TaskID
	tb.taskRevision = out.Revision
	tb.stage = out.Stage
	tb.priorityAction = strings.TrimSpace(out.PriorityAction)
	tb.allowedActions = append([]string(nil), out.AllowedActions...)
	tb.allowedScopes = append([]string(nil), out.AllowedScopes...)

	cp := out
	tb.detail = &cp

	var pending *uiprotocol.TaskBudgetAlertOut
	if out.Budget != nil {
		if tb.priorityAction == "" {
			tb.priorityAction = strings.TrimSpace(out.Budget.PriorityAction)
		}
		if len(tb.allowedActions) == 0 {
			tb.allowedActions = append([]string(nil), out.Budget.AllowedActions...)
		}
		if len(tb.allowedScopes) == 0 {
			tb.allowedScopes = append([]string(nil), out.Budget.AllowedScopes...)
		}
		pending = out.Budget.PendingAlert
	}
	m.applyIncomingTaskBudgetAlert(pending)
}

func (m *model) applyIncomingTaskBudgetAlert(incoming *uiprotocol.TaskBudgetAlertOut) {
	tb := &m.taskBudget
	if incoming == nil || incoming.Status != uiprotocol.TaskBudgetAlertPending {
		tb.alert = nil
		tb.alertOpen = false
		tb.alertScroll = 0
		if tb.resolve != nil && !tb.resolve.inFlight {
			tb.resolve = nil
		}
		return
	}

	wasBlocking := m.hasBlockingTaskBudgetAlert()
	newKey := makeTaskBudgetAlertKey(tb.instanceID, tb.taskID, incoming)
	oldKey := makeTaskBudgetAlertKey(tb.instanceID, tb.taskID, tb.alert)
	tb.alert = cloneTaskBudgetAlert(incoming)

	// 新阻塞型预算告警到来（或由非阻塞升级为阻塞）时，安全暂停普通待发队列，不自动发后续普通消息；
	// 同一条阻塞告警的重复轮询不覆盖用户显式按 r 表达的“解除后按序发送”就绪态。
	if tb.alert.Blocking && (newKey != oldKey || !wasBlocking) {
		m.chat.queue.pause("受管任务触发预算提醒，已暂停待发队列；处理后可恢复。")
	}

	// 新告警（且未被用户手动收起）在安全焦点下主动弹窗；轮询同一告警不重复抢弹。
	if newKey != oldKey {
		tb.alertScroll = 0
		if tb.resolve != nil && tb.resolve.key != newKey {
			tb.resolve = nil
		}
	}
	if newKey != tb.dismissedKey && m.canAutoOpenTaskBudgetAlert() {
		tb.alertOpen = true
	}
}

// openTaskBudgetAlert 手动打开当前受管任务的预算告警弹窗（如通过 Ctrl+B）。
func (m *model) openTaskBudgetAlert() bool {
	if !m.hasActiveTaskBudgetAlert() {
		return false
	}
	m.taskBudget.alertOpen = true
	m.taskBudget.alertScroll = 0
	return true
}

func (m *model) effectiveTaskBudgetAlertActions() []string {
	tb := &m.taskBudget
	if tb.alert != nil && len(tb.alert.AllowedActions) > 0 {
		return tb.alert.AllowedActions
	}
	return tb.allowedActions
}

func (m *model) handleTaskBudgetAlertKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	tb := &m.taskBudget
	key := msg.String()

	switch key {
	case "ctrl+c":
		m.closing = true
		m.cancelAll()
		return m, tea.Quit
	case "up", "k":
		if tb.alertScroll > 0 {
			tb.alertScroll--
		}
		return m, nil
	case "down", "j":
		tb.alertScroll++
		return m, nil
	case "pgup":
		tb.alertScroll -= 6
		if tb.alertScroll < 0 {
			tb.alertScroll = 0
		}
		return m, nil
	case "pgdown":
		tb.alertScroll += 6
		return m, nil
	case "home":
		tb.alertScroll = 0
		return m, nil
	case "esc", "n", "N":
		// 跳过与关闭绝不默认确认或向后台提交决定，仅收起弹窗并记录已收起键，防止轮询重复弹出。
		tb.alertOpen = false
		if tb.alert != nil {
			tb.dismissedKey = makeTaskBudgetAlertKey(tb.instanceID, tb.taskID, tb.alert)
		}
		tb.notice = "已收起预算提醒（未提交决定）；按 Ctrl+B 可重新打开。"
		return m, nil
	case "enter", " ", "space":
		// 回车与空格绝不能代替确认。
		tb.notice = "请按明确操作键（如 C/E/P/S/R），回车或空格不会自动确认。"
		return m, nil
	}

	if tb.resolve != nil && tb.resolve.inFlight {
		tb.notice = "预算决定正在提交中，请稍候；或按 Esc 仅收起视图。"
		return m, nil
	}

	actions := m.effectiveTaskBudgetAlertActions()
	priority := tb.priorityAction

	switch strings.ToLower(key) {
	case "r":
		// 核对原任务状态（不刷新无进展计时器，不重派）
		tb.notice = "正在核对原任务预算与执行状态……"
		return m, m.startTaskBudgetGet(tb.taskID, true)
	case "c":
		if priority == uiprotocol.TaskBudgetPriorityReconcile || priority == uiprotocol.TaskBudgetPriorityStopPending {
			tb.notice = "当前为停止/对账优先状态，禁止继续本次；请按 R 核对或按允许的操作。"
			return m, nil
		}
		if !taskBudgetActionAllowed(actions, uiprotocol.TaskBudgetActionContinue) {
			tb.notice = "后台当前不允许“继续本次”。"
			return m, nil
		}
		return m, m.startTaskBudgetResolve(uiprotocol.TaskBudgetActionContinue, nil)
	case "p":
		if !taskBudgetActionAllowed(actions, uiprotocol.TaskBudgetActionPause) {
			tb.notice = "后台当前不允许“暂停任务”。"
			return m, nil
		}
		return m, m.startTaskBudgetResolve(uiprotocol.TaskBudgetActionPause, nil)
	case "s":
		if !taskBudgetActionAllowed(actions, uiprotocol.TaskBudgetActionStop) {
			tb.notice = "后台当前不允许“停止任务”。"
			return m, nil
		}
		return m, m.startTaskBudgetResolve(uiprotocol.TaskBudgetActionStop, nil)
	case "e":
		if priority == uiprotocol.TaskBudgetPriorityReconcile || priority == uiprotocol.TaskBudgetPriorityStopPending {
			tb.notice = "当前为停止/对账优先状态，禁止调额。"
			return m, nil
		}
		if !taskBudgetActionAllowed(actions, uiprotocol.TaskBudgetActionExtend) {
			tb.notice = "后台当前不允许“调额/调整策略”。"
			return m, nil
		}
		// 若已有详情则直接打开策略调整，否则先拉取详情。
		tb.alertOpen = false
		tb.notice = "正在打开任务预算详情与调额视图……"
		return m, m.startTaskBudgetGet(tb.taskID, false)
	}
	return m, nil
}

func (m *model) applyTaskBudgetGetMsg(msg taskBudgetGetMsg) (tea.Model, tea.Cmd) {
	tb := &m.taskBudget
	if msg.gen != tb.gen && msg.boundGen != tb.boundGen {
		return m, nil
	}
	_, curInst, _, curBoundGen := m.taskBudgetClient()
	if msg.boundGen != curBoundGen {
		return m, nil
	}
	if msg.expectedInst != "" && curInst != "" && msg.expectedInst != curInst {
		return m, nil
	}
	if tb.taskID != "" && msg.taskID != "" && msg.taskID != tb.taskID {
		return m, nil
	}
	tb.detailLoading = false
	if msg.err != nil {
		tb.detailErr = SafeText(msg.err.Error())
		tb.notice = "核对任务预算失败：" + tb.detailErr
		return m, nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.Base.InstanceID, msg.expectedWS, nil); bad {
		tb.detailErr = reason
		tb.notice = tb.detailErr
		return m, nil
	}
	m.syncTaskBudgetFromGet(msg.out, msg.out.Base.InstanceID, msg.expectedWS)
	if msg.isCheck {
		if m.hasActiveTaskBudgetAlert() {
			tb.notice = "核对完成：仍有待处理的预算提醒。"
		} else {
			tb.notice = "核对完成：当前无待处理预算提醒。"
		}
	}
	return m, m.maybeDequeueChat()
}

func (m *model) applyTaskBudgetResolveMsg(msg taskBudgetResolveMsg) (tea.Model, tea.Cmd) {
	tb := &m.taskBudget
	_, curInst, _, curBoundGen := m.taskBudgetClient()
	if msg.boundGen != curBoundGen {
		return m, nil
	}
	if msg.expectedInst != "" && curInst != "" && msg.expectedInst != curInst {
		return m, nil
	}
	if tb.taskID != "" && msg.taskID != tb.taskID {
		return m, nil
	}
	if tb.resolve != nil && tb.resolve.commandID == msg.commandID {
		tb.resolve.inFlight = false
	}
	if msg.err != nil {
		if isUncertainTaskBudgetError(msg.err) {
			if tb.resolve != nil && tb.resolve.commandID == msg.commandID {
				tb.resolve.uncertain = true
				tb.resolve.errMsg = SafeText(msg.err.Error())
			}
			tb.notice = fmt.Sprintf("预算决定回执未确认（命令 %s）：请按 R 核对原任务，或重按原操作键幂等重试。", SafeText(msg.commandID))
		} else {
			if tb.resolve != nil && tb.resolve.commandID == msg.commandID {
				tb.resolve.uncertain = false
				tb.resolve.errMsg = SafeText(msg.err.Error())
			}
			tb.notice = "预算决定未生效：" + SafeText(msg.err.Error())
		}
		return m, nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.Base.InstanceID, "", nil); bad {
		tb.notice = reason
		return m, nil
	}
	tb.resolve = nil
	out := msg.out
	m.syncTaskBudgetFromDetail(&out, out.Base.InstanceID, "")
	if m.tasks.detail != nil && m.tasks.detail.TaskID == out.TaskID {
		cp := out
		m.tasks.detail = &cp
		m.tasks.revision = out.Revision
		m.tasks.stage = out.Stage
	}
	if m.chat.goal.run != nil && m.chat.goal.run.task != nil && m.chat.goal.run.task.TaskID == out.TaskID {
		m.chat.goal.run.task = cloneTaskDetail(&out)
	}
	tb.notice = fmt.Sprintf("已提交预算决定：%s。", taskBudgetActionLabel(msg.action))
	return m, m.maybeDequeueChat()
}

// taskBudgetAlertLines 生成可滚动的预算告警弹窗内容行。
func (m *model) taskBudgetAlertLines(width int) []string {
	tb := &m.taskBudget
	a := tb.alert
	if a == nil {
		return nil
	}
	lines := []string{
		fmt.Sprintf("任务：%s  运行：%s  告警：%s", SafeText(tb.taskID), SafeText(a.Run), SafeText(a.ID)),
		"口径说明：参考金额仅按公开单价估算，非扣款或真实账单；未知项不当零、不能推算。",
	}
	if p := taskBudgetPriorityLabel(tb.priorityAction); p != "" {
		lines = append(lines, "优先状态："+p)
	}
	if len(a.Triggers) > 0 {
		lines = append(lines, "触发原因：")
		for _, t := range a.Triggers {
			summary := SafeText(t.Summary)
			if summary == "" {
				summary = SafeText(t.Kind)
			}
			lines = append(lines, "  · "+summary)
		}
	}
	if cur := formatTaskBudgetCurrencies(a.ByCurrency); cur != "" {
		lines = append(lines, "参考金额（本币种）："+cur)
	}
	if foreign := formatTaskBudgetCurrencies(a.ForeignCurrencies); foreign != "" {
		lines = append(lines, "其他币种参考金额（不换汇）："+foreign)
	}
	if len(a.UnknownReasons) > 0 || len(a.UnknownAttemptIDs) > 0 {
		reasonText := strings.Join(a.UnknownReasons, "、")
		if reasonText == "" {
			reasonText = "存在未知用量或缺少参考单价"
		}
		lines = append(lines, fmt.Sprintf("统计缺口：%s（未知尝试 %d 条，不按零放行）", SafeText(reasonText), len(a.UnknownAttemptIDs)))
	}
	if a.CumulativeWallMs > 0 || a.CallElapsedMs > 0 || a.IdleElapsedMs > 0 {
		lines = append(lines, fmt.Sprintf("计时：累计 %s · 单步 %s · 无进展 %s",
			formatTaskBudgetDurationMs(a.CumulativeWallMs),
			formatTaskBudgetDurationMs(a.CallElapsedMs),
			formatTaskBudgetDurationMs(a.IdleElapsedMs),
		))
	}
	if tb.resolve != nil && tb.resolve.uncertain {
		lines = append(lines, fmt.Sprintf("未确认回执：命令 %s（%s），请按 R 核对原任务。", SafeText(tb.resolve.commandID), taskBudgetActionLabel(tb.resolve.action)))
	}
	if tb.notice != "" {
		lines = append(lines, "提示："+SafeText(tb.notice))
	}

	// 严格按后端 AllowedActions 与 PriorityAction 列出可执行操作。
	actions := m.effectiveTaskBudgetAlertActions()
	var opts []string
	if tb.priorityAction != uiprotocol.TaskBudgetPriorityReconcile && tb.priorityAction != uiprotocol.TaskBudgetPriorityStopPending {
		if taskBudgetActionAllowed(actions, uiprotocol.TaskBudgetActionContinue) {
			opts = append(opts, "[C] 继续本次")
		}
		if taskBudgetActionAllowed(actions, uiprotocol.TaskBudgetActionExtend) {
			opts = append(opts, "[E] 调额/调整策略")
		}
	}
	if taskBudgetActionAllowed(actions, uiprotocol.TaskBudgetActionPause) {
		opts = append(opts, "[P] 暂停")
	}
	if taskBudgetActionAllowed(actions, uiprotocol.TaskBudgetActionStop) {
		opts = append(opts, "[S] 停止")
	}
	opts = append(opts, "[R] 核对原任务", "[Esc/N] 仅收起（不确认）")
	lines = append(lines, "可用操作："+strings.Join(opts, "  "))
	lines = append(lines, "滚动：↑/↓/PgUp/PgDn  回车或粘贴不会自动确认。")

	if width < 20 {
		width = 20
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		out = append(out, wrap(l, width)...)
	}
	return out
}

// renderTaskBudgetAlertModal 渲染可滚动的受管任务预算提醒弹窗。
func (m *model) renderTaskBudgetAlertModal(width, height int) string {
	if width < 30 {
		width = 30
	}
	if height < 8 {
		height = 8
	}
	innerW := width - 4
	lines := m.taskBudgetAlertLines(innerW)
	maxBody := height - 4
	if maxBody < 3 {
		maxBody = 3
	}
	maxScroll := len(lines) - maxBody
	if maxScroll < 0 {
		maxScroll = 0
	}
	if m.taskBudget.alertScroll > maxScroll {
		m.taskBudget.alertScroll = maxScroll
	}
	if m.taskBudget.alertScroll < 0 {
		m.taskBudget.alertScroll = 0
	}
	start := m.taskBudget.alertScroll
	end := start + maxBody
	if end > len(lines) {
		end = len(lines)
	}

	var b strings.Builder
	title := "受管任务预算提醒（仅参考，非扣款）"
	if maxScroll > 0 {
		title += fmt.Sprintf("  [%d/%d行]", start+1, len(lines))
	}
	b.WriteString(pad("┌─ "+title, width) + "\n")
	for _, l := range lines[start:end] {
		b.WriteString(pad("│ "+l, width) + "\n")
	}
	for i := end - start; i < maxBody; i++ {
		b.WriteString(pad("│ ", width) + "\n")
	}
	b.WriteString(pad("└─ 按明确操作键执行，Esc/N 仅收起不确认", width))
	return b.String()
}
