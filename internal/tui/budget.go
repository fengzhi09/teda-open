package tui

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// budgetMicro 是协议整数金额与界面常规小数之间的换算单位：1 货币单位 = 1000000。
const budgetMicro = 1_000_000

// budgetMaxAmountWhole 限制可填写的整数金额，换算后仍远在 int64 范围内。
const budgetMaxAmountWhole = 1_000_000_000

// budgetMaxTokens 限制可填写的参考输出长度。
const budgetMaxTokens = 1_000_000_000

// budgetDefaultOutputTokens 是未设置时的参考输出长度。
const budgetDefaultOutputTokens = 1024

// budgetPreviewRunes 是确认弹窗中最多展示的发送文本字数，其余只说明范围。
const budgetPreviewRunes = 120

// budgetWaitNotice 在状态行说明当前等待的决定，键位在前，窄窗口也能先看到怎么继续或留稿。
const budgetWaitNotice = "Y 本次继续  N/Esc 留稿：本轮需确认参考金额后才发送。"

// budgetApproval 是一轮等待用户决定的参考报价。原请求与报价在决定前冻结：只有 Y 才带确认号原样重发；
// N、Esc、换对话或草稿变化都让它失效，下次 Enter 重新报价。
type budgetApproval struct {
	send            chatSend
	quote           uiprotocol.BudgetQuote
	scroll          int
	restoredToInput bool
	fromQueue       bool
}

type budgetQuoteMsg struct {
	gen      int
	approval string
	out      uiprotocol.BudgetOut
	err      error
}

// budgetReasonLabels 把后台的稳定原因代码翻成中文；未登记的原因原样显示，不隐藏也不猜测。
var budgetReasonLabels = map[string]string{
	"missing_price":       "缺少参考单价",
	"unknown_price":       "参考单价未知",
	"auto_small_disabled": "未开启小额免提醒",
	"over_limit":          "超过单轮免提醒金额",
}

func budgetReasonLabel(reason string) string {
	reason = lineText(reason)
	if reason == "" {
		return ""
	}
	if label, ok := budgetReasonLabels[reason]; ok {
		return label
	}
	return SafeText(reason)
}

// formatBudgetAmount 把百万分之一货币单位显示为常规小数，最多 6 位、至少 2 位小数。
func formatBudgetAmount(micro int64) string {
	sign := ""
	if micro < 0 {
		sign, micro = "-", -micro
	}
	frac := strings.TrimRight(fmt.Sprintf("%06d", micro%budgetMicro), "0")
	if len(frac) < 2 {
		frac += strings.Repeat("0", 2-len(frac))
	}
	return fmt.Sprintf("%s%d.%s", sign, micro/budgetMicro, frac)
}

// parseBudgetAmount 把用户填写的常规小数精确换成百万分之一单位，不经过浮点数；空串表示未填。
func parseBudgetAmount(text string) (int64, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, true
	}
	whole, frac, _ := strings.Cut(text, ".")
	if whole == "" {
		whole = "0"
	}
	if !budgetDigits(whole) || strings.Contains(frac, ".") || (frac != "" && !budgetDigits(frac)) || len(frac) > 6 {
		return 0, false
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w > budgetMaxAmountWhole {
		return 0, false
	}
	f := 0
	if frac != "" {
		if f, err = strconv.Atoi(frac + strings.Repeat("0", 6-len(frac))); err != nil {
			return 0, false
		}
	}
	return w*budgetMicro + int64(f), true
}

func budgetDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// budgetMoney 显示带币种的金额；未登记的币种代码原样跟在数字前。
func budgetMoney(currency string, micro int64) string {
	currency = SafeText(currency)
	switch currency {
	case "USD":
		return "$" + formatBudgetAmount(micro)
	case "CNY":
		return "¥" + formatBudgetAmount(micro)
	}
	if currency == "" {
		return formatBudgetAmount(micro)
	}
	return currency + " " + formatBudgetAmount(micro)
}

func budgetRateText(micro int64) string {
	if micro <= 0 {
		return "未填"
	}
	return formatBudgetAmount(micro)
}

// syncChatApproval 丢弃已对不上当前草稿或对话的报价：参数一旦变化就必须重新报价。
func (m *model) syncChatApproval() {
	a := m.chat.approval
	if a == nil {
		return
	}
	agent, _ := m.chat.currentAgent()
	if (a.restoredToInput && m.chat.input.Value() != a.send.text) || a.send.args.ConversationRef != m.chat.ref || a.send.args.AgentRef != agent.Ref {
		m.declineChatBudget("草稿或对话已变化，原参考金额失效；下次 Enter 会重新估算。")
	}
}

func (m *model) declineChatBudget(notice string) {
	c := &m.chat
	a := c.approval
	c.approval, c.scroll, c.notice = nil, 0, notice
	if a == nil {
		return
	}
	// 待确认项不在输入框时（来自队列或用户已另写草稿）：输入框为空则退回原稿；
	// 已有另写草稿则保留新草稿并把待发原稿放回暂停队列首位，两份内容都不丢失。
	if !a.restoredToInput {
		if c.input.Value() == "" {
			c.input.SetValue(a.send.text)
		} else {
			c.queue.prepend(chatQueuedItem{
				commandID: a.send.args.CommandID, text: a.send.text,
				convGen: c.convGen, convRef: a.send.args.ConversationRef,
				agentRef: a.send.args.AgentRef, taskID: m.tasks.taskID,
				goalID: m.currentChatGoalID(), goalRunID: m.currentChatGoalRunGen(),
			})
			c.queue.pause("已暂不发送预算确认项，待发原稿已放回队列首位并暂停；另写草稿已保留（按 F6 处理）。")
			c.notice = c.queue.pauseReason
			return
		}
	}
	if a.fromQueue && len(c.queue.items) > 0 {
		c.queue.pause("已暂不发送本轮队列消息，剩余待发队列已暂停（按 F6 恢复或管理）。")
	}
}

// handleChatApprovalKey 处理报价等待期间的按键。Y 继续，N 与 Esc 留稿；翻看、帮助、重读和离开对话的
// 快捷键照常生效；其余按键（含 Enter、Tab 与可打印字符）既不改草稿也不发送，确认只能来自明确的按键。
func (m *model) handleChatApprovalKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	key := msg.String()
	approve, decline := budgetDecisionKey(msg)
	switch {
	case approve:
		if c.help {
			c.notice = "帮助打开时不会确认：按 F1 收起帮助后，Y 本次继续，N / Esc 留稿。"
			return m, nil
		}
		if c.question.submitting || c.question.resuming {
			c.notice = "当前待答正在提交或恢复步骤，请稍候再确认发送聊天消息。"
			return m, nil
		}
		return m, m.approveChatBudget()
	case decline, key == "esc":
		if c.help && key == "esc" {
			c.help = false
			return m, nil
		}
		m.declineChatBudget("已暂不发送，草稿已保留；下次 Enter 会重新给出参考金额。")
		return m, nil
	}
	switch key {
	case "up", "down", "pgup", "pgdown":
		if c.help {
			return m, nil
		}
		delta := stepDir(key == "up" || key == "pgup")
		if key == "pgup" || key == "pgdown" {
			delta *= m.listHeight()
		}
		m.scrollChatApproval(delta)
		return m, nil
	case "ctrl+h", "f1":
		c.help = !c.help
		return m, nil
	case "ctrl+r":
		return m, m.startChatPoll()
	case "ctrl+n", "ctrl+l", "f2", "ctrl+g", "ctrl+s", "f4":
		return m.dispatchChatKey(msg, true)
	}
	c.notice = "Y 本次继续  N/Esc 留稿：确认前其它按键不修改草稿，也不会发送。"
	return m, nil
}

// budgetDecisionKey 只把不带修饰键的 y，以及终端用 Shift 上档送达的 Y，认作确认或拒绝；
// 带 Ctrl、Alt 等修饰键的同一字母不构成决定。
func budgetDecisionKey(msg tea.KeyPressMsg) (approve, decline bool) {
	switch {
	case msg.Code == 'y' && msg.Mod == 0, msg.Code == 'Y' && msg.Mod == tea.ModShift:
		approve = true
	case msg.Code == 'n' && msg.Mod == 0, msg.Code == 'N' && msg.Mod == tea.ModShift:
		decline = true
	}
	return approve, decline
}

// scrollChatApproval 在确认弹窗内翻看；scroll 是从开头向下翻过的行数，上界与绘制共用同一算法。
func (m *model) scrollChatApproval(delta int) {
	a := m.chat.approval
	if a == nil {
		return
	}
	a.scroll = clampInt(a.scroll+delta, 0, m.chatScrollMax(m.chatLines(max(m.width-2, 10))))
}

// approveChatBudget 用与报价时完全相同的入参、只多填确认号重发一次；草稿或对话已变化时不发送。
func (m *model) approveChatBudget() tea.Cmd {
	c := &m.chat
	m.syncChatApproval()
	a := c.approval
	if a == nil {
		return nil
	}
	switch {
	case c.pending != nil || c.polling:
		c.notice = "上一条仍在处理，本次确认未发送；处理结束后再按 Y。"
		return nil
	case lineText(a.quote.ApprovalID) == "":
		m.declineChatBudget("后台没有给出确认编号，未发送；下次 Enter 会重新估算。")
		return nil
	}
	args := a.send.args
	args.BudgetApproval = a.quote.ApprovalID
	if a.restoredToInput && c.input.Value() == a.send.text {
		c.input.SetValue("") // 确认后立即腾空已提交原稿，不碰用户另写草稿
	}
	c.approval, c.retry, c.scroll = nil, nil, 0
	return m.launchChatSend(chatSend{args: args, text: a.send.text, fromQueue: a.fromQueue}, "已确认本次参考金额，正在发送…")
}

// budgetApprovalLines 生成确认弹窗：先给决定所需的金额、Token 与单价，再给模型、原因和可见文本范围。
func (m *model) budgetApprovalLines(a *budgetApproval, width int) []string {
	q := a.quote
	lines := []string{}
	add := func(parts ...string) {
		lines = append(lines, wrap(SafeText(strings.Join(parts, "")), width)...)
	}
	add("预算确认 · 发送前请决定（按参考单价，不是扣款）")
	switch {
	case q.Known && q.Amount > 0:
		add("参考估算 ", budgetMoney(q.Currency, q.Amount), "（按你填写的参考单价估算）")
	default:
		add("金额未知：", strings.Join(m.budgetMissingItems(&q), "、"))
		add("未知不按 0 计算，需你本次确认后才会发送。")
	}
	add(fmt.Sprintf("Token：本轮输入 %d · 预估输出 %d", q.InputTokens, q.OutputTokens))
	settings := m.budget.quoteSettings(q.ApprovalID)
	switch {
	case settings != nil:
		add("单价（每百万 Token）：输入 ", budgetRateText(settings.InputRate), " · 输出 ", budgetRateText(settings.OutputRate),
			" ", SafeText(settings.Currency))
	case m.budget.quoteLoading:
		add("单价（每百万 Token）：正在读取…")
	default:
		add("单价（每百万 Token）：暂未读到")
	}
	model := lineText(q.Model)
	if model == "" && settings != nil {
		model = lineText(settings.Model)
	}
	if model != "" {
		add("参考模型：", model)
	}
	if q.Limit > 0 {
		add("单轮免提醒金额 ", budgetMoney(q.Currency, q.Limit), "（本次未自动放行）")
	}
	if q.Known && q.Amount > 0 {
		if reason := budgetReasonLabel(q.Reason); reason != "" {
			add("原因：", reason)
		}
	}
	text := strings.ReplaceAll(strings.ReplaceAll(a.send.text, "\r\n", "\n"), "\r", "\n")
	runes := []rune(text)
	shown, note := runes, fmt.Sprintf("发送文本共 %d 字（全文如下）：", len(runes))
	if len(runes) > budgetPreviewRunes {
		shown, note = runes[:budgetPreviewRunes], fmt.Sprintf("发送文本共 %d 字，显示第 1–%d 字（其余未显示）：", len(runes), budgetPreviewRunes)
	}
	add(note)
	add("  " + strings.ReplaceAll(string(shown), "\n", "⏎"))
	add("Y 本次继续（仅此一轮）   N / Esc 留稿，不发送")
	return lines
}

// budgetMissingItems 列出让金额无法估算的缺项；能读到设置时按设置逐项说明，否则只转述后台给出的原因。
func (m *model) budgetMissingItems(q *uiprotocol.BudgetQuote) []string {
	items := []string{}
	if s := m.budget.quoteSettings(q.ApprovalID); s != nil {
		if s.InputRate <= 0 {
			items = append(items, "输入单价未填")
		}
		if s.OutputRate <= 0 {
			items = append(items, "输出单价未填")
		}
		if strings.TrimSpace(s.Model) == "" {
			items = append(items, "参考模型未填")
		}
		if strings.TrimSpace(s.Currency) == "" {
			items = append(items, "币种未设")
		}
		if reason := budgetReasonLabel(q.Reason); reason != "" {
			if _, mapped := budgetReasonLabels[lineText(q.Reason)]; mapped || len(items) == 0 {
				items = append(items, reason)
			}
		}
	} else {
		if reason := budgetReasonLabel(q.Reason); reason != "" {
			items = append(items, reason)
		} else if lineText(q.Model) == "" {
			items = append(items, "参考模型未填")
		}
	}
	if len(items) == 0 {
		items = append(items, "后台未给出参考金额")
	}
	return items
}
