package tui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// chatCancelReq 记录一次在途的 ui.chat.cancel 请求，防止重复发取消。
type chatCancelReq struct {
	ref       string
	commandID string
}

func (c *chatState) chatCancelling() bool {
	return c.cancelReq != nil || c.cancelAfterSend
}

func (c *chatState) chatTurnActive() bool {
	return c.pending != nil || c.cancelReq != nil || c.polling ||
		(c.ref != "" && (c.stage == "starting" || c.stage == "responding"))
}

// handleChatEsc 按优先级处理 Esc：先关帮助、队列面板或候选；回复中仅停止当前轮并暂停队列；
// 空闲时无操作，不关闭对话、不清空历史和草稿（新建对话请用 Ctrl+N）。
func (m *model) handleChatEsc() (tea.Model, tea.Cmd) {
	c := &m.chat
	if c.help {
		c.help = false
		return m, nil
	}
	if c.queue.open {
		c.queue.open = false
		c.notice = "已收起待发队列，输入草稿已保留。"
		return m, nil
	}
	if c.menu.active {
		m.dismissChatMenu("已收起候选，输入草稿已保留。")
		return m, nil
	}
	if handled, cmd := m.handleChatGoalEsc(); handled {
		return m, cmd
	}
	if c.pending != nil {
		c.cancelAfterSend = true
		c.cancelTargetCmdID = c.pending.args.CommandID
		c.queue.pause("已请求停止当前回复，待发队列已暂停；按 F6 查看或恢复。")
		c.notice = "已请求停止本轮，等待发送回执后按编号取消；原对话、历史与草稿已保留。"
		return m, nil
	}
	if c.cancelReq != nil {
		c.queue.pause("正在停止当前回复，待发队列已暂停；按 F6 查看或恢复。")
		c.notice = "正在请求停止当前回复，请稍候确认；原对话、历史与草稿已保留。"
		return m, nil
	}
	if c.ref != "" && (c.polling || c.stage == "starting" || c.stage == "responding") {
		c.queue.pause("已请求停止当前回复，待发队列已暂停；按 F6 查看或恢复。")
		cmdID := firstNonEmpty(c.activeCmdID, c.lastCmdID)
		return m, m.launchChatCancel(c.ref, cmdID)
	}
	// 普通空闲无操作：保留原对话 ref、转录历史、草稿与滚动位置。
	return m, nil
}

// launchChatCancel 向后台发送 ui.chat.cancel，按对话引用与命令号只中断当前轮。
func (m *model) launchChatCancel(ref, cmdID string) tea.Cmd {
	c := &m.chat
	cancelSlot(&c.cancel)
	c.polling = false
	c.cancelReq = &chatCancelReq{ref: ref, commandID: cmdID}
	c.cancelPendingNotice = true
	c.notice = "正在请求停止当前回复（原对话、历史与草稿已保留）…"
	args := uiprotocol.ChatCancelArgs{
		ConversationRef:           ref,
		CommandID:                 cmdID,
		ExpectedBackendInstanceID: m.caps.InstanceID,
		SupportsDraftQuestion:     true,
		GoalID:                    m.chatActionGoalIDParam(),
	}
	return startSlotRPC(&c.cancelRPC, &c.cancelGen, callTimeout, m.client, uiprotocol.FuncChatCancel, args,
		func(gen int, out uiprotocol.ChatOut, err error) tea.Msg {
			return chatMsg{gen: gen, kind: "cancel", ref: ref, cmdID: cmdID, out: out, err: err}
		})
}

func (m *model) applyChatCancelMsg(msg chatMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	if msg.gen != c.cancelGen || msg.ref != c.ref {
		return m, nil
	}
	c.cancelReq, c.cancelRPC = nil, nil
	if msg.err != nil {
		c.cancelPendingNotice = false
		c.activity = nil
		c.queue.pause("停止未确认，待发队列已暂停；请按 Ctrl+R 核对。")
		c.notice = "停止未确认：" + SafeText(msg.err.Error()) + "；原对话、历史与草稿已保留，可按 Ctrl+R 核对或再按 Esc 重试。"
		return m, nil
	}
	if msg.out.ConversationRef != "" && msg.out.ConversationRef != c.ref {
		return m, nil
	}
	if msg.out.Entries != nil {
		c.entries = append([]uiprotocol.ChatEntry(nil), msg.out.Entries...)
	}
	c.stage = msg.out.Stage
	c.agentRef = firstNonEmpty(msg.out.AgentRef, c.agentRef)
	c.lastCmdID = firstNonEmpty(msg.out.LastCommandID, c.lastCmdID)
	c.activity = nil
	c.queue.pause("已请求停止当前回复，待发队列已暂停；按 F6 查看或恢复。")
	switch msg.out.Stage {
	case "cancelled":
		c.activeCmdID = ""
		c.cancelPendingNotice = false
		c.polling = false
		c.notice = "已停止当前回复；原对话、历史与草稿已保留。"
		if len(c.queue.items) > 0 {
			c.notice += fmt.Sprintf(" 待发队列已暂停（共 %d 条），按 F6 查看或恢复。", len(c.queue.items))
		}
		return m, nil
	case "starting", "responding":
		c.cancelPendingNotice = true
		c.activity = cloneChatActivity(msg.out.Activity)
		c.notice = "已发出停止请求，停止尚未确认，正在继续轮询…（原对话、历史与草稿已保留）"
		if summary := m.chatQueueStatusSummary(); summary != "" {
			c.notice += " " + summary
		}
		return m, m.startChatPoll()
	case "idle":
		c.activeCmdID = ""
		c.cancelPendingNotice = false
		c.polling = false
		c.notice = "当前轮已在取消前完成回复；原对话、历史与草稿已保留。"
		if len(c.queue.items) > 0 {
			c.notice += fmt.Sprintf(" 待发队列已暂停（共 %d 条），按 F6 查看或恢复。", len(c.queue.items))
		}
		return m, nil
	case "failed":
		c.activeCmdID = ""
		c.cancelPendingNotice = false
		c.polling = false
		c.notice = "当前轮已失败结束：" + SafeText(firstNonEmpty(msg.out.Error, "基础 Agent 未完成本轮。")) + "；原对话、历史与草稿已保留。"
		return m, nil
	default:
		c.cancelPendingNotice = false
		c.notice = "停止未确认（后台阶段：" + SafeText(firstNonEmpty(msg.out.Stage, "未知")) + "）；原对话、历史与草稿已保留，请按 Ctrl+R 核对。"
		return m, nil
	}
}

// handlePendingSendCancel 处理 pending 期间按 Esc 后收到的 send 回执：按命令号发起取消，不误伤其他轮次。
func (m *model) handlePendingSendCancel(sent *chatSend, targetCmdID string, msg chatMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	c.queue.pause("已请求停止当前回复，待发队列已暂停；按 F6 查看或恢复。")
	c.activity = nil
	if msg.err != nil {
		c.activeCmdID = ""
		c.retry = sent
		c.notice = "发送未完成，停止未确认：" + SafeText(msg.err.Error()) + "；原对话、历史与草稿已保留，可按 Ctrl+R 核对。"
		return m, nil
	}
	if quote := msg.out.Budget; quote != nil && quote.NeedsConfirmation {
		c.activeCmdID = ""
		if !sent.fromQueue && c.input.Value() == "" {
			c.input.SetValue(sent.text)
		}
		c.notice = "已取消本轮待确认发送；原对话、历史与草稿已保留。"
		return m, nil
	}
	c.approval, c.retry = nil, nil
	c.ref = msg.out.ConversationRef
	c.agentRef = firstNonEmpty(msg.out.AgentRef, c.agentRef)
	c.stage = msg.out.Stage
	if msg.out.Entries != nil {
		c.entries = append([]uiprotocol.ChatEntry(nil), msg.out.Entries...)
	}
	c.lastCmdID = firstNonEmpty(msg.out.LastCommandID, c.lastCmdID)
	c.queue.bindConvRef(c.convGen, c.ref)
	switch msg.out.Stage {
	case "starting", "responding":
		c.activity = cloneChatActivity(msg.out.Activity)
		cmdID := firstNonEmpty(targetCmdID, sent.args.CommandID, msg.out.LastCommandID)
		return m, m.launchChatCancel(c.ref, cmdID)
	case "cancelled":
		c.activeCmdID = ""
		c.notice = "已停止当前回复；原对话、历史与草稿已保留。"
		if len(c.queue.items) > 0 {
			c.notice += fmt.Sprintf(" 待发队列已暂停（共 %d 条），按 F6 查看或恢复。", len(c.queue.items))
		}
		return m, nil
	default:
		c.activeCmdID = ""
		c.notice = "当前轮已在取消前结束；原对话、历史与草稿已保留。"
		if len(c.queue.items) > 0 {
			c.notice += fmt.Sprintf(" 待发队列已暂停（共 %d 条），按 F6 查看或恢复。", len(c.queue.items))
		}
		return m, nil
	}
}
