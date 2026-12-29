package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	chatQueueSummaryMax = 24
)

// chatQueuedItem 是一条等待下一轮发送的本地队列项；保留独立编号、原始正文与入队时的上下文身份。
type chatQueuedItem struct {
	commandID       string
	text            string
	convGen         int
	convRef         string
	agentRef        string
	instanceID      string
	workspaceID     string
	chatInstanceID  string
	chatWorkspaceID string
	taskID          string
	goalID          string
	goalRunID       int
}

// chatQueueResumeIntent 记录用户在 failed/cancelled 或初始空态下显式按 r 表达的恢复意图，
// 严格绑定原队首与对话/工程/实例/目标上下文；任一变化、暂停或新发送都会立即失效。
type chatQueueResumeIntent struct {
	commandID        string
	text             string
	stage            string
	convGen          int
	convRef          string
	agentRef         string
	chatInstanceID   string
	chatWorkspaceID  string
	boardInstanceID  string
	boardWorkspaceID string
	boardGen         int
	taskID           string
	goalID           string
	goalRunID        int
	budgetTaskID     string
	budgetInstanceID string
	budgetWorkspace  string
}

// chatQueue 维护当前对话的按需 FIFO 待发队列及 F6/Ctrl+Q 管理视图状态。
type chatQueue struct {
	items        []chatQueuedItem
	paused       bool
	pauseReason  string
	open         bool
	cursor       int
	resumeIntent *chatQueueResumeIntent
}

func (q *chatQueue) len() int { return len(q.items) }

func (q *chatQueue) clamp() {
	if len(q.items) == 0 {
		q.cursor = 0
		return
	}
	q.cursor = clampInt(q.cursor, 0, len(q.items)-1)
}

func (q *chatQueue) pause(reason string) {
	q.resumeIntent = nil
	if len(q.items) == 0 {
		return
	}
	q.paused = true
	if reason != "" {
		q.pauseReason = reason
	}
}

func (q *chatQueue) clearPauseIfEmpty() {
	if len(q.items) == 0 {
		q.paused = false
		q.pauseReason = ""
		q.resumeIntent = nil
	}
}

func (q *chatQueue) bindConvRef(convGen int, ref string) {
	if ref == "" {
		return
	}
	for i := range q.items {
		if q.items[i].convGen == convGen && q.items[i].convRef == "" {
			q.items[i].convRef = ref
		}
	}
}

func (q *chatQueue) prepend(item chatQueuedItem) bool {
	q.resumeIntent = nil
	q.items = append([]chatQueuedItem{item}, q.items...)
	q.clamp()
	return true
}

func combineCmds(cmds ...tea.Cmd) tea.Cmd {
	var nonNil []tea.Cmd
	for _, cmd := range cmds {
		if cmd != nil {
			nonNil = append(nonNil, cmd)
		}
	}
	switch len(nonNil) {
	case 0:
		return nil
	case 1:
		return nonNil[0]
	default:
		return tea.Batch(nonNil...)
	}
}

func chatStageAllowsExplicitResume(stage, ref string) bool {
	return stage == "failed" || stage == "cancelled" || (stage == "" && ref == "")
}

func (m *model) chatBoundGoalBackendChanged() bool {
	c := &m.chat
	run := c.goal.run
	return run != nil && run.convGen == c.convGen && run.convRef == c.ref && run.backendChanged
}

func (m *model) currentChatQueueInstanceID() string {
	return firstNonEmpty(
		strings.TrimSpace(m.currentChatGoalInstanceID()),
		strings.TrimSpace(m.boardInstanceID()),
		strings.TrimSpace(resolveClientInstanceID(m.client, m.caps)),
	)
}

func (m *model) currentChatQueueWorkspaceID() string {
	if run := m.chat.goal.run; run != nil && run.convGen == m.chat.convGen && run.convRef == m.chat.ref {
		if ws := strings.TrimSpace(run.workspaceID()); ws != "" {
			return ws
		}
	}
	return firstNonEmpty(
		strings.TrimSpace(m.boardWorkspaceID()),
		strings.TrimSpace(resolveWorkspaceID(m.caps, nil)),
	)
}

func (m *model) newChatQueuedItem(commandID, text, convRef, agentRef string) chatQueuedItem {
	return chatQueuedItem{
		commandID:       commandID,
		text:            text,
		convGen:         m.chat.convGen,
		convRef:         convRef,
		agentRef:        agentRef,
		instanceID:      m.currentChatQueueInstanceID(),
		workspaceID:     m.currentChatQueueWorkspaceID(),
		chatInstanceID:  strings.TrimSpace(resolveClientInstanceID(m.client, m.caps)),
		chatWorkspaceID: strings.TrimSpace(resolveWorkspaceID(m.caps, nil)),
		taskID:          m.tasks.taskID,
		goalID:          m.currentChatGoalID(),
		goalRunID:       m.currentChatGoalRunGen(),
	}
}

func (m *model) newChatQueueResumeIntent(head chatQueuedItem, agentRef string) *chatQueueResumeIntent {
	return &chatQueueResumeIntent{
		commandID:        head.commandID,
		text:             head.text,
		stage:            m.chat.stage,
		convGen:          m.chat.convGen,
		convRef:          m.chat.ref,
		agentRef:         agentRef,
		chatInstanceID:   strings.TrimSpace(resolveClientInstanceID(m.client, m.caps)),
		chatWorkspaceID:  strings.TrimSpace(resolveWorkspaceID(m.caps, nil)),
		boardInstanceID:  strings.TrimSpace(m.boardInstanceID()),
		boardWorkspaceID: strings.TrimSpace(m.boardWorkspaceID()),
		boardGen:         m.boardBackendGen(),
		taskID:           m.tasks.taskID,
		goalID:           m.currentChatGoalID(),
		goalRunID:        m.currentChatGoalRunGen(),
		budgetTaskID:     strings.TrimSpace(m.taskBudget.taskID),
		budgetInstanceID: strings.TrimSpace(m.taskBudget.instanceID),
		budgetWorkspace:  strings.TrimSpace(m.taskBudget.workspaceID),
	}
}

func chatQueueSummary(text string) string {
	s := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	s = strings.ReplaceAll(s, "\n", "⏎")
	s = SafeText(strings.TrimSpace(s))
	runes := []rune(s)
	if len(runes) > chatQueueSummaryMax {
		return string(runes[:chatQueueSummaryMax]) + "…"
	}
	if len(runes) == 0 {
		return "（空白）"
	}
	return s
}

func (c *chatState) chatBusyForDirectSend() bool {
	return c.pending != nil || c.polling || c.stage == "starting" || c.stage == "responding" || c.chatCancelling()
}

// enqueueChat 把普通自然语言按需加入本对话的 FIFO 待发队列，提交后立即腾空输入框且不打断当前回复。
func (m *model) enqueueChat(text string) tea.Cmd {
	c := &m.chat
	agent, ok := c.currentAgent()
	if !ok || !agent.Available {
		c.notice = "没有可用的基础 Agent，未入队。请先用对应原生 CLI 完成安装、登录与模型配置，再重新启动 teda。"
		if ok && agent.UnavailableReason != "" {
			c.notice = "基础 Agent 不可用，未入队：" + SafeText(agent.UnavailableReason)
		}
		return nil
	}
	cmdID := newCommandID()
	if cmdID == "" {
		c.notice = "无法生成请求编号，未入队；请稍后重试。"
		return nil
	}
	c.queue.items = append(c.queue.items, m.newChatQueuedItem(cmdID, text, c.ref, agent.Ref))
	c.queue.clamp()
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	c.action.clearDraftOrigin()
	m.closeChatMenu("")
	pos := len(c.queue.items)
	if c.queue.paused {
		c.notice = fmt.Sprintf("队列已暂停，已追加为第 %d 条（按 F6 恢复、撤回或删除）：%s", pos, chatQueueSummary(text))
		return nil
	}
	if m.chatQuestionBlocksQueue() {
		c.notice = fmt.Sprintf("当前有待答问题，已加入待发队列（第 %d 条，不会作为答案提交，待答完成后按序核对发送；F7 回到待答 / F6 管理）：%s", pos, chatQueueSummary(text))
		return nil
	}
	c.notice = fmt.Sprintf("已加入待发队列（第 %d 条，补充内容从下一轮生效，不打断当前回复；F6 管理）：%s", pos, chatQueueSummary(text))
	return nil
}

// chatQueueBlockReason 统一返回当前阻塞待发队列自动派发的门禁短标签与可读等待原因。
func (m *model) chatQueueBlockReason() (label, detail string) {
	c := &m.chat
	switch {
	case m.chatL3ConfigError() != "":
		return "L3 配置错误", "当前 L3 模型配置有误，已阻止静默外发；请修复配置后重启"
	case m.chatQuestionBlocksQueue():
		return "待答暂停", "待答问题处理并核对完成后自动按序发送"
	case m.hasBlockingTaskBudgetAlert():
		return "等待预算告警", "当前有阻塞性预算告警待处理，处理后自动按序发送"
	case c.approval != nil:
		return "等待费用确认", "当前有费用确认待处理，确认后自动按序发送"
	case m.chatActionBlocksQueue():
		return "等待动作提议", "当前有动作提议或执行确认待处理，完成后自动按序发送"
	case m.chatGoalBlocksQueue():
		return "等待目标确认", "当前有目标待确认或目标操作处理中，完成后自动按序发送"
	case c.workOfferID != "":
		return "等待任务提议", "当前有任务提议待确认，处理后自动按序发送"
	case m.tasks.pending.busy():
		return "等待后台任务", "当前后台任务操作仍在处理中，完成后自动按序发送"
	case c.chatCancelling():
		return "等待取消完成", "当前轮正在取消，完成后自动按序发送"
	default:
		return "", ""
	}
}

// maybeDequeueChat 仅在当前对话处于可派发态、身份/工程/实例/目标匹配且无阻塞门禁时派发队首一条。
// - stage == "idle"：无门禁且未暂停时按序派发队首一条；
// - stage == "failed"/"cancelled" 或初始空态：仅当存在用户显式按 r 登记的有效恢复意图、
//   且原队首与工程/实例/目标/对话绑定未变化时，消费意图并派发队首一条。
func (m *model) maybeDequeueChat() tea.Cmd {
	c := &m.chat
	q := &c.queue
	if m.mode != modeChat || len(q.items) == 0 || q.paused {
		return nil
	}
	if c.pending != nil || c.polling {
		return nil
	}
	if _, reason := m.chatQueueBlockReason(); reason != "" {
		return nil
	}

	explicitResume := false
	switch {
	case c.stage == "idle":
		q.resumeIntent = nil
	case chatStageAllowsExplicitResume(c.stage, c.ref):
		if q.resumeIntent == nil {
			return nil
		}
		if reason := m.chatQueueResumeIntentMismatchReason(q.resumeIntent, q.items[0]); reason != "" {
			q.resumeIntent = nil
			q.pause(reason)
			c.notice = reason
			return nil
		}
		explicitResume = true
	default:
		return nil
	}

	head := q.items[0]
	if reason := m.chatQueueMismatchReason(head); reason != "" {
		q.resumeIntent = nil
		q.pause(reason)
		c.notice = reason
		return nil
	}
	if head.convRef == "" && c.ref != "" && head.convGen == c.convGen {
		head.convRef = c.ref
	}
	q.resumeIntent = nil
	q.items = q.items[1:]
	q.clamp()
	q.clearPauseIfEmpty()
	args := uiprotocol.ChatSendArgs{
		ConversationRef:           c.ref,
		AgentRef:                  head.agentRef,
		CommandID:                 head.commandID,
		Text:                      head.text,
		ExpectedBackendInstanceID: m.caps.InstanceID,
		SupportsDraftQuestion:     true,
		GoalID:                    m.chatActionGoalIDParam(),
	}
	notice := fmt.Sprintf("正在发送待发队列消息：%s", chatQueueSummary(head.text))
	if explicitResume {
		notice = fmt.Sprintf("已恢复队列，正在发送：%s", chatQueueSummary(head.text))
	}
	if len(q.items) > 0 {
		notice += fmt.Sprintf("（剩余 %d 条）", len(q.items))
	}
	return m.launchChatSend(chatSend{args: args, text: head.text, fromQueue: true}, notice)
}

func (m *model) chatQueueResumeIntentMismatchReason(intent *chatQueueResumeIntent, head chatQueuedItem) string {
	if intent == nil {
		return "缺少明确恢复意图，待发队列未自动发送；请按 F6 核对后按 r 恢复。"
	}
	if head.commandID != intent.commandID || head.text != intent.text {
		return "原队首消息已变更，待续发意图已失效；请按 F6 核对后按 r 重新恢复。"
	}
	c := &m.chat
	if c.convGen != intent.convGen || c.ref != intent.convRef {
		return "对话已切换，待发队列已暂停（不会跨对话发送）；按 F6 撤回编辑或删除。"
	}
	if c.stage != intent.stage {
		return "对话状态已变化，原恢复意图已失效；请按 F6 核对后按 r 重新恢复。"
	}
	agent, ok := c.currentAgent()
	if !ok || !agent.Available || agent.Ref != intent.agentRef {
		return "基础 Agent 已变更或不可用，待发队列已暂停；按 F6 撤回编辑或删除。"
	}
	curChatInst := strings.TrimSpace(resolveClientInstanceID(m.client, m.caps))
	if intent.chatInstanceID != curChatInst {
		return "后台实例已变化，待发队列已暂停（不会跨实例自动发送）；按 F6 撤回编辑或删除。"
	}
	curBoardInst := strings.TrimSpace(m.boardInstanceID())
	if intent.boardInstanceID != curBoardInst || m.boardBackendGen() != intent.boardGen || m.chatBoundGoalBackendChanged() {
		return "受管服务实例已变化，待发队列已暂停（不会跨实例自动发送）；按 F6 撤回编辑或删除。"
	}
	curBudgetInst := strings.TrimSpace(m.taskBudget.instanceID)
	if (intent.budgetInstanceID != "" && curBudgetInst != intent.budgetInstanceID) ||
		(intent.budgetInstanceID == "" && curBudgetInst != "" && intent.boardInstanceID != "" && curBudgetInst != intent.boardInstanceID) {
		return "受管任务实例已变化，待发队列已暂停（不会跨实例自动发送）；按 F6 撤回编辑或删除。"
	}
	curChatWS := strings.TrimSpace(resolveWorkspaceID(m.caps, nil))
	if intent.chatWorkspaceID != curChatWS {
		return "当前工程已切换，待发队列已暂停（不会跨工程自动发送）；按 F6 撤回编辑或删除。"
	}
	curBoardWS := strings.TrimSpace(m.boardWorkspaceID())
	if intent.boardWorkspaceID != curBoardWS {
		return "当前工程上下文已切换，待发队列已暂停（不会跨工程自动发送）；按 F6 撤回编辑或删除。"
	}
	curBudgetWS := strings.TrimSpace(m.taskBudget.workspaceID)
	if (intent.budgetWorkspace != "" && curBudgetWS != intent.budgetWorkspace) ||
		(intent.budgetWorkspace == "" && curBudgetWS != "" && intent.boardWorkspaceID != "" && curBudgetWS != intent.boardWorkspaceID) {
		return "受管任务所属工程已变化，待发队列已暂停（不会跨工程自动发送）；按 F6 撤回编辑或删除。"
	}
	if m.tasks.taskID != intent.taskID || m.currentChatGoalID() != intent.goalID || m.currentChatGoalRunGen() != intent.goalRunID {
		return "当前目标上下文已切换，待发队列已暂停（不会跨目标自动发送）；按 F6 处理或恢复。"
	}
	if intent.budgetTaskID != "" && strings.TrimSpace(m.taskBudget.taskID) != intent.budgetTaskID {
		return "受管任务已切换，待发队列已暂停（不会跨任务自动发送）；按 F6 撤回编辑或删除。"
	}
	return ""
}

func (m *model) chatQueueMismatchReason(item chatQueuedItem) string {
	c := &m.chat
	if item.convGen != c.convGen {
		return "对话已切换，待发队列已暂停（不会跨对话发送）；按 F6 撤回编辑或删除。"
	}
	if item.convRef != "" && item.convRef != c.ref {
		return "对话引用已变化，待发队列已暂停（不会跨对话发送）；按 F6 撤回编辑或删除。"
	}
	agent, ok := c.currentAgent()
	if !ok || !agent.Available || item.agentRef != agent.Ref {
		return "基础 Agent 已变更或不可用，待发队列已暂停；按 F6 撤回编辑或删除。"
	}
	if m.chatBoundGoalBackendChanged() ||
		(item.instanceID != "" && item.instanceID != m.currentChatQueueInstanceID()) ||
		(item.chatInstanceID != "" && item.chatInstanceID != strings.TrimSpace(resolveClientInstanceID(m.client, m.caps))) {
		return "后台实例已变化，待发队列已暂停（不会跨实例自动发送）；按 F6 撤回编辑或删除。"
	}
	if (item.workspaceID != "" && item.workspaceID != m.currentChatQueueWorkspaceID()) ||
		(item.chatWorkspaceID != "" && item.chatWorkspaceID != strings.TrimSpace(resolveWorkspaceID(m.caps, nil))) {
		return "当前工程上下文已切换，待发队列已暂停（不会跨工程自动发送）；按 F6 撤回编辑或删除。"
	}
	if item.taskID != m.tasks.taskID || item.goalID != m.currentChatGoalID() || item.goalRunID != m.currentChatGoalRunGen() {
		return "当前目标上下文已切换，待发队列已暂停（不会跨目标自动发送）；按 F6 处理或恢复。"
	}
	return ""
}

func (m *model) chatQueueHeaderBadge() string {
	n := len(m.chat.queue.items)
	if n == 0 {
		return ""
	}
	if m.chat.queue.paused {
		return fmt.Sprintf(" · 待发 %d 条(暂停)", n)
	}
	if label, _ := m.chatQueueBlockReason(); label != "" {
		return fmt.Sprintf(" · 待发 %d 条(%s)", n, label)
	}
	return fmt.Sprintf(" · 待发 %d 条", n)
}

func (m *model) chatQueueStatusSummary() string {
	c := &m.chat
	q := &c.queue
	if len(q.items) == 0 {
		return ""
	}
	parts := make([]string, 0, min(len(q.items), 3))
	for i := 0; i < len(q.items) && i < 3; i++ {
		parts = append(parts, fmt.Sprintf("%d.%s", i+1, chatQueueSummary(q.items[i].text)))
	}
	if len(q.items) > 3 {
		parts = append(parts, fmt.Sprintf("…共%d条", len(q.items)))
	}
	prefix := fmt.Sprintf("待发 %d 条（下轮生效）：", len(q.items))
	if q.paused {
		prefix = fmt.Sprintf("队列已暂停（%d 条待发）：", len(q.items))
	} else if m.chatQuestionBlocksQueue() {
		prefix = fmt.Sprintf("待答期间队列暂停（%d 条待发）：", len(q.items))
	} else if label, _ := m.chatQueueBlockReason(); label != "" {
		prefix = fmt.Sprintf("%s（%d 条待发）：", label, len(q.items))
	} else if c.stage == "starting" || c.stage == "responding" || c.pending != nil || c.polling {
		prefix = fmt.Sprintf("待发 %d 条（下轮生效）：", len(q.items))
	} else if c.stage == "idle" {
		prefix = fmt.Sprintf("待发 %d 条（当前空闲，按 F6→r 发送）：", len(q.items))
	} else if chatStageAllowsExplicitResume(c.stage, c.ref) {
		prefix = fmt.Sprintf("待发 %d 条（需按 F6→r 恢复）：", len(q.items))
	}
	return prefix + strings.Join(parts, " | ") + " · F6 管理"
}

func (m *model) toggleChatQueuePanel() {
	c := &m.chat
	c.queue.open = !c.queue.open
	if c.queue.open {
		c.help = false
		if c.menu.active {
			m.closeChatMenu("")
		}
		c.queue.clamp()
		c.scroll = 0
		m.chatUI.queueScroll = 0
		if len(c.queue.items) == 0 {
			c.notice = "待发队列为空；回复期间按 Enter 可按需追加下一轮消息（F6/Esc 返回对话，草稿已保留）。"
		} else {
			c.notice = "待发队列：↑↓/PgUp/PgDn/Home/End/g/G 选择  e/Enter 撤回编辑  d 删除  p 暂停  r 恢复  F6/Esc 返回（保留草稿）"
		}
		return
	}
	c.notice = "已收起待发队列，输入草稿已保留。"
}

func (m *model) handleChatQueueKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	q := &c.queue
	key := msg.String()
	switch key {
	case "esc", "f6", "ctrl+q":
		q.open = false
		c.notice = "已收起待发队列，输入草稿已保留。"
		return m, nil
	case "ctrl+h", "f1":
		q.open = false
		c.help = true
		return m, nil
	case "ctrl+n", "ctrl+r", "ctrl+l", "f2", "f4", "ctrl+g", "ctrl+s":
		q.open = false
		return m.dispatchChatKey(msg, false)
	case "up", "k":
		if len(q.items) > 0 {
			q.cursor = clampInt(q.cursor-1, 0, len(q.items)-1)
			if q.cursor == 0 {
				m.chatUI.queueScroll = 0
			}
		}
		return m, nil
	case "down", "j":
		if len(q.items) > 0 {
			q.cursor = clampInt(q.cursor+1, 0, len(q.items)-1)
		}
		return m, nil
	case "pgup":
		if len(q.items) > 0 {
			q.cursor = clampInt(q.cursor-3, 0, len(q.items)-1)
			if q.cursor == 0 {
				m.chatUI.queueScroll = 0
			}
		}
		return m, nil
	case "pgdown":
		if len(q.items) > 0 {
			q.cursor = clampInt(q.cursor+3, 0, len(q.items)-1)
		}
		return m, nil
	case "home", "g":
		if len(q.items) > 0 {
			q.cursor = 0
			m.chatUI.queueScroll = 0
		}
		return m, nil
	case "end", "G":
		if len(q.items) > 0 {
			q.cursor = len(q.items) - 1
		}
		return m, nil
	case "enter", "e":
		return m, m.withdrawChatQueueSelected()
	case "d", "backspace", "delete":
		return m, m.deleteChatQueueSelected()
	case "p":
		if len(q.items) == 0 {
			c.notice = "当前没有待发消息可暂停。"
			return m, nil
		}
		q.pause("已手动暂停待发队列；按 r 恢复，或撤回/删除条目。")
		c.notice = q.pauseReason
		return m, nil
	case "r":
		return m, m.resumeChatQueue()
	}
	c.notice = "待发队列：↑↓/PgUp/PgDn/Home/End/g/G 选择  e/Enter 撤回编辑  d 删除  p 暂停  r 恢复  F6/Esc 返回"
	return m, nil
}

func (m *model) withdrawChatQueueSelected() tea.Cmd {
	c := &m.chat
	q := &c.queue
	if len(q.items) == 0 {
		c.notice = "待发队列为空，没有可撤回的消息。"
		return nil
	}
	q.clamp()
	if c.input.Value() != "" {
		c.notice = "输入框已有草稿，未覆盖；请先处理当前草稿再撤回编辑，或按 d 直接删除该条。"
		return nil
	}
	idx := q.cursor
	if idx == 0 {
		q.resumeIntent = nil
	}
	item := q.items[idx]
	q.items = append(q.items[:idx], q.items[idx+1:]...)
	q.clamp()
	q.clearPauseIfEmpty()
	c.input.SetValue(item.text)
	c.goal.draftFromQueue = true
	c.goal.draftPasted = false
	q.open = false
	if c.question.focused {
		c.question.focused = false
		c.question.clearSensitive()
		c.question.blurInputs()
		c.input.Focus()
	}
	c.notice = fmt.Sprintf("已撤回第 %d 条到输入框，可编辑后重新 Enter 发送。", idx+1)
	return nil
}

func (m *model) deleteChatQueueSelected() tea.Cmd {
	c := &m.chat
	q := &c.queue
	if len(q.items) == 0 {
		c.notice = "待发队列为空，没有可删除的消息。"
		return nil
	}
	q.clamp()
	idx := q.cursor
	if idx == 0 {
		q.resumeIntent = nil
	}
	removed := q.items[idx]
	q.items = append(q.items[:idx], q.items[idx+1:]...)
	q.clamp()
	q.clearPauseIfEmpty()
	if len(q.items) == 0 {
		c.notice = fmt.Sprintf("已删除第 %d 条待发消息（%s），待发队列已清空；输入草稿已保留。", idx+1, chatQueueSummary(removed.text))
		return nil
	}
	c.notice = fmt.Sprintf("已删除第 %d 条待发消息（%s），剩余 %d 条；输入草稿已保留。", idx+1, chatQueueSummary(removed.text), len(q.items))
	return nil
}

func (m *model) resumeChatQueue() tea.Cmd {
	c := &m.chat
	q := &c.queue
	if len(q.items) == 0 {
		c.notice = "待发队列为空。"
		return nil
	}
	q.clamp()
	head := q.items[0]
	if head.convGen != c.convGen || (head.convRef != "" && head.convRef != c.ref) {
		c.notice = "队首消息属于原对话，不能跨对话发送；请按 e/Enter 撤回编辑后重新发送，或按 d 删除。"
		return nil
	}
	agent, ok := c.currentAgent()
	if !ok || !agent.Available || head.agentRef != agent.Ref {
		c.notice = "队首消息绑定的基础 Agent 与当前不符或不可用，无法自动发送；请撤回编辑或删除。"
		return nil
	}
	if m.chatBoundGoalBackendChanged() ||
		(head.instanceID != "" && head.instanceID != m.currentChatQueueInstanceID()) ||
		(head.chatInstanceID != "" && head.chatInstanceID != strings.TrimSpace(resolveClientInstanceID(m.client, m.caps))) {
		c.notice = "队首消息入队时的后台实例已变化，不能跨实例自动发送；请按 e/Enter 撤回核对后发送，或按 d 删除。"
		return nil
	}
	if (head.workspaceID != "" && head.workspaceID != m.currentChatQueueWorkspaceID()) ||
		(head.chatWorkspaceID != "" && head.chatWorkspaceID != strings.TrimSpace(resolveWorkspaceID(m.caps, nil))) {
		c.notice = "队首消息入队时的工程上下文已变化，不能跨工程自动发送；请按 e/Enter 撤回核对后发送，或按 d 删除。"
		return nil
	}
	if head.taskID != m.tasks.taskID || head.goalID != m.currentChatGoalID() || head.goalRunID != m.currentChatGoalRunGen() {
		// 用户在当前上下文显式按 r 恢复时，允许仅把同对话同 Agent 的队首改绑到当前目标上下文吗？
		// 按 T67 要求不跨目标自动发送；这里明确提示先撤回编辑或切回原目标。
		c.notice = "队首消息入队时的目标上下文已变化，不能直接续发；请按 e/Enter 撤回核对后发送，或按 d 删除。"
		return nil
	}
	if m.chatQuestionBlocksQueue() && (c.question.uncertain || c.question.resuming) {
		c.notice = "待答问题提交结果尚未核对或原步骤仍在恢复中，暂不能恢复自动派发；请先核对状态。"
		return nil
	}
	q.paused = false
	q.pauseReason = ""
	q.open = false
	if chatStageAllowsExplicitResume(c.stage, c.ref) {
		q.resumeIntent = m.newChatQueueResumeIntent(head, agent.Ref)
	} else {
		q.resumeIntent = nil
	}
	if _, reason := m.chatQueueBlockReason(); reason != "" {
		c.notice = fmt.Sprintf("待发队列已就绪（共 %d 条），%s。", len(q.items), reason)
		return nil
	}
	if c.stage == "starting" || c.stage == "responding" || c.pending != nil || c.polling {
		q.resumeIntent = nil
		c.notice = fmt.Sprintf("已恢复待发队列（共 %d 条），当前轮成功回复后自动按序发送。", len(q.items))
		return nil
	}
	if c.stage == "idle" || chatStageAllowsExplicitResume(c.stage, c.ref) {
		return m.maybeDequeueChat()
	}
	c.notice = fmt.Sprintf("已恢复待发队列（共 %d 条）；按 Ctrl+R 核对当前轮状态。", len(q.items))
	return nil
}

func (m *model) chatQueueLines(width int) []string {
	c := &m.chat
	q := &c.queue
	lines := []string{}
	add := func(s string) {
		lines = append(lines, wrap(SafeText(s), width)...)
	}
	narrow := width > 0 && width < 52
	blockLabel, blockDetail := m.chatQueueBlockReason()
	var stateText string
	switch {
	case q.paused:
		stateText = "已暂停（需按 r 恢复后才会继续发送）"
		if narrow {
			stateText = "已暂停（按 r 恢复）"
		}
	case blockDetail != "":
		stateText = fmt.Sprintf("%s（%s）", blockLabel, blockDetail)
		if narrow {
			stateText = blockLabel
		}
	case len(q.items) == 0:
		stateText = "空闲（回复期间按 Enter 追加下一轮）"
		if narrow {
			stateText = "空闲"
		}
	case c.stage == "starting" || c.stage == "responding" || c.pending != nil || c.polling:
		stateText = "运行中（当前轮成功回复后按序发送）"
		if narrow {
			stateText = "运行中（下轮按序发）"
		}
	case c.stage == "idle":
		stateText = "待发送（当前空闲，按 r 立即发送队首）"
		if narrow {
			stateText = "待发送（按 r 发）"
		}
	case chatStageAllowsExplicitResume(c.stage, c.ref):
		if q.resumeIntent != nil {
			stateText = "待续发（门禁解除后自动发送，也可按 r 立即发送队首）"
			if narrow {
				stateText = "待续发（按 r 发）"
			}
		} else {
			stateText = "待确认（上一轮未成功，需按 r 明确恢复发送）"
			if narrow {
				stateText = "待确认（按 r 恢复）"
			}
		}
	default:
		stateText = "待核对（按 Ctrl+R 核对当前轮状态，或按 r 恢复）"
		if narrow {
			stateText = "待核对（Ctrl+R/r）"
		}
	}
	if len(q.items) == 0 {
		add(fmt.Sprintf("待发队列（共 0 条）· %s", stateText))
	} else {
		q.clamp()
		if narrow {
			add(fmt.Sprintf("待发队列（共 %d 条 · %d/%d）· %s", len(q.items), q.cursor+1, len(q.items), stateText))
		} else {
			add(fmt.Sprintf("待发队列（共 %d 条 · 已选 %d/%d）· %s", len(q.items), q.cursor+1, len(q.items), stateText))
		}
	}
	if q.paused && q.pauseReason != "" {
		add("暂停原因：" + q.pauseReason)
	}
	if narrow {
		add("操作：↑↓/Home/End/g/G 选 · e 撤回 · d 删 · p 停 · r 复 · Esc 返")
	} else {
		add("操作：↑↓/PgUp/PgDn/Home/End/g/G 选择 · e/Enter 撤回到输入框 · d 删除 · p 暂停 · r 恢复 · F6/Esc 返回对话")
	}
	if len(q.items) == 0 {
		add("当前没有待发消息。模型回复期间直接编辑并按 Enter 即可按需追加（无固定条数上限，从下一轮生效，不打断当前回复）。")
		return lines
	}
	q.clamp()
	for i, item := range q.items {
		marker := "  "
		if i == q.cursor {
			marker = "> "
		}
		tag := ""
		if item.convGen != c.convGen || (item.convRef != "" && item.convRef != c.ref) {
			tag = " [原对话]"
		} else if item.taskID != m.tasks.taskID || item.goalID != m.currentChatGoalID() || item.goalRunID != m.currentChatGoalRunGen() {
			tag = " [原目标]"
		}
		idSuffix := ""
		if len(item.commandID) > 8 {
			idSuffix = " #" + item.commandID[len(item.commandID)-6:]
		} else if item.commandID != "" {
			idSuffix = " #" + item.commandID
		}
		prefix := fmt.Sprintf("%s%d. ", marker, i+1)
		summary := chatQueueSummary(item.text)
		suffix := tag + idSuffix
		line := SafeText(prefix + summary + suffix)
		if width > 0 && lipWidth(line) > width {
			// 窄屏下保持每条队列项单行可见，确保选中标记与最末项完整落在视口内。
			availWithSuffix := width - lipWidth(prefix) - lipWidth(suffix)
			if availWithSuffix >= 6 {
				line = SafeText(prefix + clip(summary, availWithSuffix) + suffix)
			} else {
				avail := width - lipWidth(prefix) - lipWidth(tag)
				if avail >= 4 {
					line = SafeText(prefix + clip(summary, avail) + tag)
				} else {
					line = SafeText(clip(line, width))
				}
			}
		}
		lines = append(lines, line)
	}
	return lines
}
