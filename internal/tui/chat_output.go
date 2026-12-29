package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	chatWheelLines = 3
	// chatOutputHelpExtra 在渲染 F1 帮助时补充输出滚动与折叠块按键说明，不改动 chat.go 常量。
	chatOutputHelpExtra = "\n  F3 / F5  进入或退出【输出块焦点】：Tab 选块，Enter 折叠/展开，↑↓/PgUp/PgDn/滚轮块内滚动，Esc 退焦点" +
		"\n  Ctrl+T   持久目标运行中/暂停打开【运行中调整】（补充要求、Ctrl+A 声明式验收断言、换模型、改/撤待生效；待人工复核时直达复核）" +
		"\n  Ctrl+P   常规待审批时打开审批弹窗；处于【待人工复核】时打开冻结候选复核界面（区分常规审批，可查差异/补断言复验/逐项核准或驳回）" +
		"\n  空草稿   ↑↓ 可直接滚动对话输出；有草稿时方向键编辑多行草稿；鼠标滚轮与点击输入框定位光标随时可用" +
		"\n  弹窗滚动 F1 帮助与预算确认/设置弹窗优先响应 ↑↓、PgUp/PgDn 与鼠标滚轮，从顶部开始，关闭后回到原位置"
)

// chatOutputState 保存对话输出交互、折叠块、块内滚动与弹窗滚动状态，挂在 model 上以隔离 chatState。
type chatOutputState struct {
	helpScroll     int
	welcomeScroll  int
	queueScroll    int
	savedScroll    int
	savedScrollRef string
	hasSavedScroll bool

	focus       bool
	selectedKey int
	collapsed   map[int]bool
	blockScroll map[int]int
	stateRef    string
	notice      string
}

type chatBlockSpan struct {
	index       int
	key         int
	startRow    int
	endRow      int // 不含
	totalLines  int
	innerHeight int
	collapsed   bool
	selected    bool
}

type chatBlockLayout struct {
	lines []string
	spans []chatBlockSpan
}

func chatEntryKey(idx int, entry uiprotocol.ChatEntry) int {
	if entry.Seq > 0 {
		return entry.Seq
	}
	return -(idx + 1)
}

func chatBlockRole(kind string) string {
	switch kind {
	case "user":
		return "你"
	case "assistant":
		return "TEDA"
	case "status":
		return "状态"
	case "error":
		return "错误"
	case "detail":
		return "详情"
	default:
		return "消息"
	}
}

// chatEntryFullText 返回块内展开时的完整文本；独立详情默认只显示摘要，展开后显示完整核对信息。
func chatEntryFullText(entry uiprotocol.ChatEntry) string {
	if entry.Detail != nil && strings.TrimSpace(entry.Detail.Body) != "" {
		return entry.Detail.Body
	}
	return entry.Text
}

func firstNonEmptySummary(text string) string {
	clean := SafeText(text)
	for _, line := range strings.Split(clean, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return "（空）"
}

// syncChatOutputBlocks 在对话切换或清空时清理过期的折叠/焦点状态，并确保选中块有效。
func (m *model) syncChatOutputBlocks() {
	ui := &m.chatUI
	c := &m.chat
	if len(c.entries) == 0 {
		ui.focus = false
		ui.selectedKey = 0
		ui.collapsed = nil
		ui.blockScroll = nil
		ui.stateRef = c.ref
		return
	}
	if c.ref != ui.stateRef {
		if ui.stateRef != "" {
			ui.focus = false
			ui.selectedKey = 0
			ui.collapsed = nil
			ui.blockScroll = nil
		}
		ui.stateRef = c.ref
	}
	if ui.focus && m.chatSelectedBlockIndex() < 0 {
		idx := m.defaultChatFocusBlockIndex()
		ui.selectedKey = chatEntryKey(idx, c.entries[idx])
	}
}

func (m *model) defaultChatFocusBlockIndex() int {
	entries := m.chat.entries
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == "assistant" {
			return i
		}
	}
	return len(entries) - 1
}

func (m *model) chatSelectedBlockIndex() int {
	if m.chatUI.selectedKey == 0 {
		return -1
	}
	for i, entry := range m.chat.entries {
		if chatEntryKey(i, entry) == m.chatUI.selectedKey {
			return i
		}
	}
	return -1
}

func (m *model) chatCollapsedCount() int {
	if len(m.chatUI.collapsed) == 0 || len(m.chat.entries) == 0 {
		return 0
	}
	count := 0
	for i, entry := range m.chat.entries {
		if m.chatUI.collapsed[chatEntryKey(i, entry)] {
			count++
		}
	}
	return count
}

// chatVisibleHeight 计算当前转录/弹窗区域的真实可见行数，与绘制共享同一口径。
func (m *model) chatVisibleHeight() int {
	avail := m.chatActivityAvail()
	actLen := len(m.chatActivityLines(max(m.width-2, 10), avail))
	return max(avail-actLen, 1)
}

// chatActivityAvail 是正文与活动条共用的行数（扣除输入框与候选菜单），绘制与状态去重共用同一口径。
func (m *model) chatActivityAvail() int {
	c := &m.chat
	inputH := m.chatInputHeight()
	height := max(m.listHeight()-inputH, 1)
	menuLen := 0
	if c.menu.active && !c.help && c.approval == nil && c.goal.permModal == nil {
		menuLen = len(m.chatMenuLines(min(max(height/2, 3), height)))
	}
	return max(height-menuLen, 0)
}

func (m *model) chatHelpLines(width int) []string {
	return wrap(SafeText(chatHelp+chatOutputHelpExtra), width)
}

// chatEntryLines 统一渲染转录块：支持折叠摘要与输出块焦点下的独立块内滚动窗口。
func (m *model) chatEntryLines(width int) []string {
	return m.buildChatBlockLayout(width, m.chatVisibleHeight()).lines
}

func (m *model) buildChatBlockLayout(width, chatH int) chatBlockLayout {
	m.syncChatOutputBlocks()
	entries := m.chat.entries
	if len(entries) == 0 {
		return chatBlockLayout{}
	}
	maxInnerH := max(chatH-2, 1)
	if chatH >= 6 {
		maxInnerH = chatH - 3
	}
	ui := &m.chatUI
	lines := make([]string, 0, len(entries)*3)
	spans := make([]chatBlockSpan, 0, len(entries))
	totalBlocks := len(entries)

	for i, entry := range entries {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		key := chatEntryKey(i, entry)
		collapsed := ui.collapsed[key]
		selected := ui.focus && ui.selectedKey == key
		startRow := len(lines)
		prefix := chatPrefix[entry.Kind]
		role := chatBlockRole(entry.Kind)

		var span chatBlockSpan
		span.index, span.key, span.startRow, span.collapsed, span.selected = i, key, startRow, collapsed, selected

		fullText := chatEntryFullText(entry)
		switch {
		case collapsed && selected:
			bodyW := max(width-lipWidth(prefix), 8)
			total := len(wrap(SafeText(fullText), bodyW))
			summary := firstNonEmptySummary(entry.Text)
			header := clip(fmt.Sprintf("▶ 块%d/%d %s [已折叠 %d行] Enter展开", i+1, totalBlocks, role, total), width)
			sub := clip("  摘要："+summary, width)
			lines = append(lines, header, sub)
			span.totalLines = total
			span.innerHeight = 0

		case collapsed:
			bodyW := max(width-lipWidth(prefix), 8)
			total := len(wrap(SafeText(fullText), bodyW))
			summary := firstNonEmptySummary(entry.Text)
			line := clip(fmt.Sprintf("%s▸[折叠 %d行] %s", prefix, total, summary), width)
			lines = append(lines, line)
			span.totalLines = total
			span.innerHeight = 0

		case selected:
			innerW := max(width-2, 8)
			body := wrap(SafeText(fullText), innerW)
			total := len(body)
			innerH := min(total, maxInnerH)
			maxScroll := max(total-innerH, 0)
			bScroll := 0
			if ui.blockScroll != nil {
				bScroll = clampInt(ui.blockScroll[key], 0, maxScroll)
			}
			var header, footer string
			if maxScroll > 0 {
				header = clip(fmt.Sprintf("▼ 块%d/%d %s [%d–%d/%d行] ↑↓滚块 Enter折叠", i+1, totalBlocks, role, bScroll+1, bScroll+innerH, total), width)
				if remain := maxScroll - bScroll; remain > 0 {
					footer = clip(fmt.Sprintf("└─ 下方还有%d行 · PgDn翻页 Tab换块 Esc退焦点", remain), width)
				} else {
					footer = clip("└─ 已到块尾 · PgUp回看 Enter折叠 Esc退焦点", width)
				}
			} else {
				header = clip(fmt.Sprintf("▼ 块%d/%d %s [共%d行] Enter折叠 Tab换块", i+1, totalBlocks, role, total), width)
				footer = clip("└─ 块尾 · Tab换块 Enter折叠 Esc退焦点", width)
			}
			lines = append(lines, header)
			for row := bScroll; row < bScroll+innerH; row++ {
				lines = append(lines, clip("│ "+body[row], width))
			}
			lines = append(lines, footer)
			span.totalLines = total
			span.innerHeight = innerH

		default:
			text := entry.Text
			if entry.Detail != nil {
				text += " [F3 选块展开]"
			}
			body := wrap(SafeText(text), max(width-lipWidth(prefix), 8))
			lines = append(lines, prefix+body[0])
			indent := strings.Repeat(" ", lipWidth(prefix))
			for _, line := range body[1:] {
				lines = append(lines, indent+line)
			}
			span.totalLines = len(body)
			span.innerHeight = len(body)
		}

		span.endRow = len(lines)
		spans = append(spans, span)
	}
	return chatBlockLayout{lines: lines, spans: spans}
}

func (m *model) selectedBlockSpan(layout chatBlockLayout) (chatBlockSpan, bool) {
	for _, sp := range layout.spans {
		if sp.selected {
			return sp, true
		}
	}
	return chatBlockSpan{}, false
}

// ensureSelectedBlockVisible 调整主转录滚动位置，使当前焦点选中的块完整落入可见窗口。
func (m *model) ensureSelectedBlockVisible() {
	if !m.chatUI.focus || len(m.chat.entries) == 0 {
		return
	}
	chatH := m.chatVisibleHeight()
	layout := m.buildChatBlockLayout(max(m.width-2, 10), chatH)
	sp, ok := m.selectedBlockSpan(layout)
	if !ok {
		return
	}
	top := m.chatScrollMaxFor(layout.lines, chatH)
	curOffset := top - clampInt(m.chat.scroll, 0, top)
	newOffset := visibleOffset(curOffset, sp.startRow, max(sp.endRow-1, sp.startRow), chatH, len(layout.lines))
	m.chat.scroll = clampInt(top-newOffset, 0, top)
}

func (m *model) enterChatOutputFocus() {
	m.syncChatOutputBlocks()
	if len(m.chat.entries) == 0 {
		m.chatUI.notice = "当前没有可折叠的输出块；发送对话后按 F3 / F5 选块查看。"
		return
	}
	if m.chat.menu.active {
		m.closeChatMenu("")
	}
	idx := m.defaultChatFocusBlockIndex()
	m.chatUI.focus = true
	m.chatUI.selectedKey = chatEntryKey(idx, m.chat.entries[idx])
	m.ensureSelectedBlockVisible()
}

func (m *model) exitChatOutputFocus() {
	m.chatUI.focus = false
	m.chatUI.notice = ""
}

func (m *model) stepChatOutputBlock(delta int) {
	m.syncChatOutputBlocks()
	n := len(m.chat.entries)
	if n == 0 {
		return
	}
	cur := m.chatSelectedBlockIndex()
	if cur < 0 {
		cur = m.defaultChatFocusBlockIndex()
	}
	next := (cur + delta%n + n) % n
	m.chatUI.selectedKey = chatEntryKey(next, m.chat.entries[next])
	m.ensureSelectedBlockVisible()
}

func (m *model) toggleSelectedChatBlock() {
	m.syncChatOutputBlocks()
	idx := m.chatSelectedBlockIndex()
	if idx < 0 {
		return
	}
	key := chatEntryKey(idx, m.chat.entries[idx])
	if m.chatUI.collapsed == nil {
		m.chatUI.collapsed = map[int]bool{}
	}
	m.chatUI.collapsed[key] = !m.chatUI.collapsed[key]
	m.clampBlockScroll(key)
	m.ensureSelectedBlockVisible()
}

func (m *model) clampBlockScroll(key int) {
	if m.chatUI.blockScroll == nil {
		return
	}
	chatH := m.chatVisibleHeight()
	layout := m.buildChatBlockLayout(max(m.width-2, 10), chatH)
	for _, sp := range layout.spans {
		if sp.key == key {
			maxScroll := max(sp.totalLines-sp.innerHeight, 0)
			m.chatUI.blockScroll[key] = clampInt(m.chatUI.blockScroll[key], 0, maxScroll)
			return
		}
	}
}

// scrollFocusedBlockOrTranscript 在输出焦点态优先滚选中块内部；块已折叠或无溢出时滚主转录。
func (m *model) scrollFocusedBlockOrTranscript(delta int, pageJump bool, toTop bool, toBottom bool) {
	m.syncChatOutputBlocks()
	chatH := m.chatVisibleHeight()
	layout := m.buildChatBlockLayout(max(m.width-2, 10), chatH)
	sp, ok := m.selectedBlockSpan(layout)
	if ok && !sp.collapsed && sp.totalLines > sp.innerHeight {
		maxScroll := sp.totalLines - sp.innerHeight
		if m.chatUI.blockScroll == nil {
			m.chatUI.blockScroll = map[int]int{}
		}
		cur := clampInt(m.chatUI.blockScroll[sp.key], 0, maxScroll)
		switch {
		case toTop:
			cur = 0
		case toBottom:
			cur = maxScroll
		case pageJump:
			cur = clampInt(cur+delta*max(sp.innerHeight, 1), 0, maxScroll)
		default:
			cur = clampInt(cur+delta, 0, maxScroll)
		}
		m.chatUI.blockScroll[sp.key] = cur
		return
	}
	// 块已折叠或无需块内滚动时，改为滚动主转录以便浏览其他块。
	top := m.chatScrollMaxFor(layout.lines, chatH)
	switch {
	case toTop:
		m.chat.scroll = top
	case toBottom:
		m.chat.scroll = 0
	case pageJump:
		m.scrollChat(-delta * chatH)
	default:
		m.scrollChat(-delta)
	}
}

// chatViewOffset 计算当前对话视图的顶部行偏移：帮助、预算确认与欢迎页从顶部开始，转录默认跟随底部。
func (m *model) chatViewOffset(lines []string, chatH int) int {
	c := &m.chat
	top := m.chatScrollMaxFor(lines, chatH)
	switch {
	case c.help:
		return clampInt(m.chatUI.helpScroll, 0, top)
	case c.approval != nil:
		return clampInt(c.approval.scroll, 0, top)
	case c.goal.permModal != nil:
		return clampInt(c.goal.permModal.scroll, 0, top)
	case c.queue.open:
		return m.chatQueueViewOffset(lines, chatH)
	case len(c.entries) == 0 && len(m.chatGoalLines(max(m.width-2, 10))) == 0:
		return clampInt(m.chatUI.welcomeScroll, 0, top)
	default:
		return top - clampInt(c.scroll, 0, top)
	}
}

// chatQueueViewOffset 计算待发队列面板的顶部行偏移，并保证当前选中行（“> ”标记）落在可见范围内。
func (m *model) chatQueueViewOffset(lines []string, chatH int) int {
	top := m.chatScrollMaxFor(lines, chatH)
	if top <= 0 {
		m.chatUI.queueScroll = 0
		return 0
	}
	cur := clampInt(m.chatUI.queueScroll, 0, top)
	for i, line := range lines {
		if strings.HasPrefix(line, "> ") {
			cur = visibleOffset(cur, i, i, chatH, len(lines))
			break
		}
	}
	m.chatUI.queueScroll = clampInt(cur, 0, top)
	return m.chatUI.queueScroll
}

func (m *model) chatTranscriptLines() []string {
	return m.chatLines(max(m.width-2, 10))
}

func (m *model) chatTranscriptScrollMax() int {
	return m.chatScrollMaxFor(m.chatTranscriptLines(), m.chatVisibleHeight())
}

func (m *model) scrollChatHelp(delta int) {
	top := m.chatScrollMaxFor(m.chatTranscriptLines(), m.chatVisibleHeight())
	m.chatUI.helpScroll = clampInt(m.chatUI.helpScroll+delta, 0, top)
}

func (m *model) scrollChatWelcome(delta int) {
	top := m.chatScrollMaxFor(m.chatTranscriptLines(), m.chatVisibleHeight())
	m.chatUI.welcomeScroll = clampInt(m.chatUI.welcomeScroll+delta, 0, top)
}

func (m *model) scrollChatApprovalBy(delta int) {
	if m.chat.approval == nil {
		return
	}
	top := m.chatScrollMaxFor(m.chatTranscriptLines(), m.chatVisibleHeight())
	m.chat.approval.scroll = clampInt(m.chat.approval.scroll+delta, 0, top)
}

// goalPermModalScrollTop 返回目标审批弹窗正文的最大滚动偏移（按真实可见高度，底部固定提示不占滚动行）。
func (m *model) goalPermModalScrollTop() int {
	return m.chatScrollMaxFor(m.chatTranscriptLines(), m.chatVisibleHeight())
}

func (m *model) clampGoalPermModalScroll() {
	pm := m.chat.goal.permModal
	if pm == nil {
		return
	}
	pm.scroll = clampInt(pm.scroll, 0, m.goalPermModalScrollTop())
}

// scrollGoalPermModalBy 按行滚动目标审批弹窗正文，并夹在有效范围内。
func (m *model) scrollGoalPermModalBy(delta int) {
	pm := m.chat.goal.permModal
	if pm == nil {
		return
	}
	pm.scroll = clampInt(pm.scroll+delta, 0, m.goalPermModalScrollTop())
}

// ensureGoalPermSelectionVisible 在方向键切换选项后，把选中项所在行滚入可见范围，避免选项被长正文挤出视口。
func (m *model) ensureGoalPermSelectionVisible() {
	pm := m.chat.goal.permModal
	if pm == nil {
		return
	}
	lines, row := m.chatGoalPermModalBody(max(m.width-2, 10))
	chatH := m.chatVisibleHeight()
	if row < 0 || m.chatScrollMaxFor(lines, chatH) <= 0 {
		pm.scroll = 0
		return
	}
	pm.scroll = clampInt(visibleOffset(pm.scroll, row, row, chatH, len(lines)), 0, m.goalPermModalScrollTop())
}

// handleChatModeKey 是 modeChat 的按键入口：优先处理弹窗滚动、输出块焦点与空草稿滚动，再委托给原对话逻辑。
func (m *model) handleChatModeKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	m.chatUI.notice = ""
	m.syncChatOutputBlocks()
	wasApproval := m.chat.approval != nil
	if handled, next, cmd := m.handleChatOutputKey(msg); handled {
		m.syncApprovalScrollRestore(wasApproval)
		return next, cmd
	}
	next, cmd := m.handleChatKey(msg)
	m.syncApprovalScrollRestore(wasApproval)
	m.ensureGoalPermSelectionVisible()
	m.syncChatOutputBlocks()
	return next, cmd
}

func (m *model) handleChatOutputKey(msg tea.KeyPressMsg) (bool, tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		return false, m, nil
	}
	m.syncChatApproval()
	c := &m.chat
	page := m.chatVisibleHeight()

	// F1 / Ctrl+H 帮助弹窗优先响应滚动，每次打开从顶部开始，关闭后恢复原转录位置或输出焦点。
	if c.help {
		switch key {
		case "f1", "ctrl+h", "esc":
			c.help = false
			return true, m, nil
		case "up":
			m.scrollChatHelp(-1)
			return true, m, nil
		case "down":
			m.scrollChatHelp(1)
			return true, m, nil
		case "pgup":
			m.scrollChatHelp(-page)
			return true, m, nil
		case "pgdown":
			m.scrollChatHelp(page)
			return true, m, nil
		case "home":
			m.chatUI.helpScroll = 0
			return true, m, nil
		case "end":
			m.scrollChatHelp(1 << 20)
			return true, m, nil
		case "f2", "f4", "f8", "f10", "ctrl+g", "ctrl+s", "ctrl+r", "ctrl+n", "ctrl+l":
			return false, m, nil
		}
		if c.approval != nil {
			return false, m, nil
		}
		// 帮助弹窗打开时不让 Enter 或普通字符误发送或修改草稿。
		return true, m, nil
	}

	if key == "f1" || key == "ctrl+h" {
		m.chatUI.helpScroll = 0
		return false, m, nil
	}

	// 预算确认弹窗优先吃上下与翻页键，按真实可见高度从顶部滚动。
	if c.approval != nil {
		switch key {
		case "up":
			m.scrollChatApprovalBy(-1)
			return true, m, nil
		case "down":
			m.scrollChatApprovalBy(1)
			return true, m, nil
		case "pgup":
			m.scrollChatApprovalBy(-page)
			return true, m, nil
		case "pgdown":
			m.scrollChatApprovalBy(page)
			return true, m, nil
		case "home":
			c.approval.scroll = 0
			return true, m, nil
		case "end":
			m.scrollChatApprovalBy(1 << 20)
			return true, m, nil
		}
		return false, m, nil
	}

	// 目标审批确认页先吃翻页/首尾滚动键：正文超长时可独立翻看，方向键仍交给审批选项，Enter/Esc 不被输出区拦截。
	if c.goal.permModal != nil {
		switch key {
		case "pgup":
			m.scrollGoalPermModalBy(-page)
			return true, m, nil
		case "pgdown":
			m.scrollGoalPermModalBy(page)
			return true, m, nil
		case "home":
			m.scrollGoalPermModalBy(-(1 << 20))
			return true, m, nil
		case "end":
			m.scrollGoalPermModalBy(1 << 20)
			return true, m, nil
		}
		return false, m, nil
	}

	// 待发队列面板优先于主转录、输出块焦点与草稿编辑：按键交给队列处理器，
	// 保证 ↑↓/PgUp/PgDn 不被主转录滚动吃掉（即使输入为空），Enter 也不会误发。
	if c.queue.open {
		switch key {
		case "pgup", "pgdown":
			if len(c.queue.items) > 0 {
				delta := 3
				if key == "pgup" {
					delta = -3
				}
				c.queue.cursor = clampInt(c.queue.cursor+delta, 0, len(c.queue.items)-1)
			}
			return true, m, nil
		}
		return false, m, nil
	}

	// F3 / F5 切换输出块焦点模式，不抢主输入、队列、候选或预算，也不打断对话。
	if key == "f3" || key == "f5" {
		if m.chatUI.focus {
			m.exitChatOutputFocus()
		} else {
			m.enterChatOutputFocus()
		}
		return true, m, nil
	}

	// 输出块焦点模式：Esc 先退焦点，Tab 选块，Enter 折叠/展开，↑↓/PgUp/PgDn/Home/End 块内滚动。
	if m.chatUI.focus {
		switch key {
		case "esc":
			m.exitChatOutputFocus()
			return true, m, nil
		case "tab", "right", "]":
			m.stepChatOutputBlock(1)
			return true, m, nil
		case "shift+tab", "left", "[":
			m.stepChatOutputBlock(-1)
			return true, m, nil
		case "enter", "space":
			m.toggleSelectedChatBlock()
			return true, m, nil
		case "up":
			m.scrollFocusedBlockOrTranscript(-1, false, false, false)
			return true, m, nil
		case "down":
			m.scrollFocusedBlockOrTranscript(1, false, false, false)
			return true, m, nil
		case "pgup":
			m.scrollFocusedBlockOrTranscript(-1, true, false, false)
			return true, m, nil
		case "pgdown":
			m.scrollFocusedBlockOrTranscript(1, true, false, false)
			return true, m, nil
		case "home":
			m.scrollFocusedBlockOrTranscript(0, false, true, false)
			return true, m, nil
		case "end":
			m.scrollFocusedBlockOrTranscript(0, false, false, true)
			return true, m, nil
		case "ctrl+r", "ctrl+l":
			return false, m, nil
		case "f2", "f4", "f8", "f10", "ctrl+g", "ctrl+s", "ctrl+n", "f6", "ctrl+q", "ctrl+t":
			m.exitChatOutputFocus()
			return false, m, nil
		default:
			m.chatUI.notice = "当前在输出块焦点：Tab 选块，Enter 折叠/展开，↑↓/PgUp/PgDn 滚块，F3/Esc 退回输入。"
			return true, m, nil
		}
	}

	// 主转录区：PgUp/PgDn 始终可翻看记录；无草稿且无候选时 ↑↓ 直接滚输出，有草稿保留编辑。
	switch key {
	case "pgup", "pgdown":
		if len(c.entries) == 0 {
			m.scrollChatWelcome(stepDir(key == "pgup") * page)
		} else {
			m.scrollChat(stepDir(key == "pgdown") * page)
		}
		return true, m, nil
	case "up", "down":
		if c.menu.active && len(c.menu.candidates) > 0 {
			return false, m, nil
		}
		if c.input.Value() == "" {
			if len(c.entries) == 0 {
				m.scrollChatWelcome(stepDir(key == "up"))
			} else {
				m.scrollChat(stepDir(key == "down"))
			}
			return true, m, nil
		}
	}
	return false, m, nil
}

// handleBudgetModeKey 为预算设置弹窗补充 PgUp/PgDn 翻动支持（到顶/到底不绕回），不修改 budget_settings.go。
func (m *model) handleBudgetModeKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	b := &m.budget
	if !b.loaded || b.saving {
		return m.handleBudgetKey(msg)
	}
	switch msg.String() {
	case "pgup":
		steps := min(3, b.field)
		if steps == 0 {
			b.scroll = max(b.scroll-3, 0)
			return m, nil
		}
		for range steps {
			m.handleBudgetKey(tea.KeyPressMsg{Code: tea.KeyUp})
		}
		return m, nil
	case "pgdown":
		maxField := max(len(budgetFields)-1, 0)
		steps := min(3, maxField-b.field)
		if steps == 0 {
			b.scroll += 3
			return m, nil
		}
		for range steps {
			m.handleBudgetKey(tea.KeyPressMsg{Code: tea.KeyDown})
		}
		return m, nil
	}
	return m.handleBudgetKey(msg)
}

// handleMouseWheel 处理鼠标滚轮：对话弹窗与焦点块优先，主对话始终可翻记录，同时兼顾其他常用页面与弹窗。
func (m *model) handleMouseWheel(msg tea.MouseWheelMsg) (tea.Model, tea.Cmd) {
	mouse := msg.Mouse()
	up := mouse.Button == tea.MouseWheelUp
	down := mouse.Button == tea.MouseWheelDown
	if !up && !down {
		return m, nil
	}
	switch m.mode {
	case modeChat:
		return m.handleChatMouseWheel(mouse, up)
	case modeBudget:
		b := &m.budget
		if !b.loaded || b.saving {
			return m, nil
		}
		if up {
			if b.field > 0 {
				return m.handleBudgetKey(tea.KeyPressMsg{Code: tea.KeyUp})
			}
			b.scroll = max(b.scroll-1, 0)
			return m, nil
		}
		if b.field < len(budgetFields)-1 {
			return m.handleBudgetKey(tea.KeyPressMsg{Code: tea.KeyDown})
		}
		b.scroll++
		return m, nil
	case modeBoard:
		code := tea.KeyDown
		if up {
			code = tea.KeyUp
		}
		return m.handleBoardKey(tea.KeyPressMsg{Code: code})
	case modePresalesWorkflow:
		return m.handlePresalesWorkflowWheel(up)
	case modeReader:
		if up {
			m.reader.vp.ScrollUp(chatWheelLines)
		} else {
			m.reader.vp.ScrollDown(chatWheelLines)
		}
		return m, nil
	case modePicker:
		code := tea.KeyDown
		if up {
			code = tea.KeyUp
		}
		return m.handlePickerKey(tea.KeyPressMsg{Code: code})
	case modeReport:
		key := "down"
		if up {
			key = "up"
		}
		return m.handleReportKey(key)
	case modeTimeline:
		if m.focus == focusEvidence || (m.wide() && mouse.X > m.timelineWidth()+1) {
			if up {
				m.evidence.ScrollUp(chatWheelLines)
			} else {
				m.evidence.ScrollDown(chatWheelLines)
			}
			return m, nil
		}
		delta := chatWheelLines
		if up {
			delta = -chatWheelLines
		}
		return m, m.moveCursor(delta)
	}
	return m, nil
}

func (m *model) handleChatMouseWheel(mouse tea.Mouse, up bool) (tea.Model, tea.Cmd) {
	m.syncChatApproval()
	m.syncChatOutputBlocks()
	c := &m.chat
	if c.help {
		m.scrollChatHelp(stepDir(up) * chatWheelLines)
		return m, nil
	}
	if c.approval != nil {
		m.scrollChatApprovalBy(stepDir(up) * chatWheelLines)
		return m, nil
	}
	if c.goal.permModal != nil {
		m.scrollGoalPermModalBy(stepDir(up) * chatWheelLines)
		return m, nil
	}
	// F6 待发队列弹窗：鼠标滚轮上下移动队列选中行，不滚动主转录。
	if c.queue.open {
		if len(c.queue.items) > 0 {
			if up {
				c.queue.cursor = max(c.queue.cursor-1, 0)
			} else {
				c.queue.cursor = min(c.queue.cursor+1, len(c.queue.items)-1)
			}
		}
		return m, nil
	}
	if m.chatUI.focus {
		m.scrollFocusedBlockOrTranscript(stepDir(up)*chatWheelLines, false, false, false)
		return m, nil
	}
	// 若候选菜单激活且指针落在候选区，滚动候选列表；否则滚动对话输出。
	if c.menu.active && len(c.menu.candidates) > 0 {
		inputH := m.chatInputHeight()
		height := max(m.listHeight()-inputH, 1)
		menuLen := len(m.chatMenuLines(min(max(height/2, 3), height)))
		menuTop := 1 + max(height-menuLen, 0)
		if mouse.Y >= menuTop && mouse.Y < menuTop+menuLen {
			m.moveChatMenu(stepDir(up))
			return m, nil
		}
	}
	if len(c.entries) == 0 {
		m.scrollChatWelcome(stepDir(up) * chatWheelLines)
		return m, nil
	}
	m.scrollChat(stepDir(!up) * chatWheelLines)
	return m, nil
}

// handleMouseClick 处理对话界面鼠标左键点击：点中输入框退焦点并定位光标；焦点态点中输出区可选中块。
func (m *model) handleMouseClick(msg tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	mouse := msg.Mouse()
	if mouse.Button != tea.MouseLeft || m.mode != modeChat {
		return m, nil
	}
	m.syncChatApproval()
	m.syncChatOutputBlocks()
	if m.chat.help || m.chat.approval != nil || m.chat.goal.permModal != nil {
		return m, nil
	}
	if m.chat.queue.open {
		return m, nil // 队列弹窗为模态：点击不改变输出块焦点或输入光标
	}
	inputH := m.chatInputHeight()
	inputTop := 1 + m.listHeight() - inputH
	if mouse.Y >= inputTop && mouse.Y < inputTop+inputH {
		m.exitChatOutputFocus()
		if !m.chat.input.Focused() {
			m.chat.input.Focus()
		}
		m.chat.input.ClickAt(mouse.X, mouse.Y-inputTop)
		return m, m.syncChatMenu()
	}
	if m.chatUI.focus && len(m.chat.entries) > 0 {
		chatH := m.chatVisibleHeight()
		if mouse.Y >= 1 && mouse.Y < 1+chatH {
			layout := m.buildChatBlockLayout(max(m.width-2, 10), chatH)
			offset := m.chatViewOffset(layout.lines, chatH)
			row := offset + (mouse.Y - 1)
			for _, sp := range layout.spans {
				if row >= sp.startRow && row < sp.endRow {
					m.chatUI.selectedKey = sp.key
					m.ensureSelectedBlockVisible()
					break
				}
			}
		}
	}
	return m, nil
}

// applyChatMsgWithScrollPreserve 在后台快照刷新期间保持用户向上查看的顶部行位置与焦点块内滚动位置，并记录预算弹窗前的滚动位置。
func (m *model) applyChatMsgWithScrollPreserve(msg chatMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	oldRef := c.ref
	oldEntries := len(c.entries)
	oldScroll := c.scroll
	oldApproval := c.approval != nil
	oldHelp := c.help
	preserve := false
	oldOffset := 0
	if !oldHelp && !oldApproval && oldEntries > 0 && oldScroll > 0 {
		lines := m.chatTranscriptLines()
		chatH := m.chatVisibleHeight()
		oldTop := m.chatScrollMaxFor(lines, chatH)
		oldOffset = oldTop - clampInt(oldScroll, 0, oldTop)
		preserve = true
	}

	next, cmd := m.applyChatMsg(msg)
	m.syncChatOutputBlocks()

	// 记录进入预算确认弹窗前的滚动位置，取消留稿时恢复。
	if !oldApproval && c.approval != nil {
		m.chatUI.savedScroll = oldScroll
		m.chatUI.savedScrollRef = oldRef
		m.chatUI.hasSavedScroll = true
	}

	// 正在向上查看历史且同一对话收到流式刷新时，按旧顶部行号反算新 scroll，避免内容漂移或跳底。
	if preserve && msg.kind == "get" && c.ref == oldRef && c.approval == nil && !c.help && len(c.entries) > 0 {
		newTop := m.chatTranscriptScrollMax()
		c.scroll = clampInt(newTop-oldOffset, 0, newTop)
	}
	if m.chatUI.focus && m.chatUI.selectedKey != 0 {
		m.clampBlockScroll(m.chatUI.selectedKey)
	}
	if len(c.entries) > 0 {
		m.chatUI.welcomeScroll = 0
	}
	return next, cmd
}

func (m *model) syncApprovalScrollRestore(wasApproval bool) {
	c := &m.chat
	if !wasApproval || c.approval != nil {
		return
	}
	if !m.chatUI.hasSavedScroll {
		return
	}
	saved, savedRef := m.chatUI.savedScroll, m.chatUI.savedScrollRef
	m.chatUI.hasSavedScroll = false
	if c.pending == nil && c.ref == savedRef && len(c.entries) > 0 {
		c.scroll = clampInt(saved, 0, m.chatTranscriptScrollMax())
	}
}

// ensureChatScrollBounds 在窗口尺寸或草稿高度变化后把滚动偏移夹在有效范围内。
func (m *model) ensureChatScrollBounds() {
	if m.mode != modeChat {
		return
	}
	m.syncChatOutputBlocks()
	top := m.chatScrollMaxFor(m.chatTranscriptLines(), m.chatVisibleHeight())
	m.chat.scroll = clampInt(m.chat.scroll, 0, top)
	m.chatUI.helpScroll = clampInt(m.chatUI.helpScroll, 0, top)
	m.chatUI.welcomeScroll = clampInt(m.chatUI.welcomeScroll, 0, top)
	m.chatUI.queueScroll = clampInt(m.chatUI.queueScroll, 0, top)
	if m.chat.approval != nil {
		m.chat.approval.scroll = clampInt(m.chat.approval.scroll, 0, top)
	}
	if m.chat.goal.permModal != nil {
		m.chat.goal.permModal.scroll = clampInt(m.chat.goal.permModal.scroll, 0, top)
		m.ensureGoalPermSelectionVisible()
	}
	if m.chatUI.focus {
		if m.chatUI.selectedKey != 0 {
			m.clampBlockScroll(m.chatUI.selectedKey)
		}
		m.ensureSelectedBlockVisible()
	}
}

func (m *model) chatFooterForView() string {
	switch {
	case m.chat.help:
		return "↑↓/PgUp/PgDn/滚轮 滚动帮助  Home/End 首尾  F1/Esc 收起帮助"
	case m.chat.approval != nil:
		return "↑↓/PgUp/PgDn/滚轮 滚动确认页  Y 继续  N/Esc 留稿  F1 帮助"
	case m.chat.goal.permModal != nil:
		return "↑↓ 选择  PgUp/PgDn/滚轮 滚动审批页  Home/End 首尾  Enter 提交决定  Esc 暂不答复返回"
	case m.chat.queue.open:
		return "↑↓/滚轮 选择  e/Enter 撤回编辑  d 删除  p 暂停  r 恢复  F6/Esc 返回"
	case m.chatQuestionViewActive():
		q := &m.chat.question
		switch q.question.Kind {
		case "score":
			if q.question.Score != nil && q.question.Score.AllowSkip {
				return "Tab 切评语  Enter 提交评分  Ctrl+K 跳过  Ctrl+X 取消  Esc 暂收起  Ctrl+R 核对"
			}
			return "Tab 切评语  Enter 提交评分  Ctrl+X 取消  Esc 暂收起  Ctrl+R 核对"
		case "secret":
			return "输入凭据(*遮蔽直传)  Enter 提交  Ctrl+X 取消  Esc 暂收起  Ctrl+R 核对"
		case "multi":
			return "↑↓ 移动  空格 勾选  Enter 提交  Ctrl+X 取消  Esc 暂收起  Ctrl+R 核对"
		case "text":
			return "Ctrl+J 换行  Enter 提交  Ctrl+X 取消  Esc 暂收起  Ctrl+R 核对"
		default:
			return "↑↓ 选择  Enter 提交  Ctrl+X 取消  Esc 暂收起  Ctrl+R 核对"
		}
	case m.chatUI.focus:
		return "F3/Esc 退焦点  Tab 选块  Enter 折叠/展开  ↑↓/PgUp/PgDn 块内滚动"
	default:
		return chatFooterHint
	}
}

func (m *model) chatStatusForView() string {
	if m.chat.help {
		lines := m.chatTranscriptLines()
		chatH := m.chatVisibleHeight()
		offset := m.chatViewOffset(lines, chatH)
		end := min(offset+chatH, len(lines))
		return fmt.Sprintf("使用说明（第 %d–%d/%d 行）：↑↓/PgUp/PgDn/滚轮滚动，F1/Esc 收起并回原位。", offset+1, max(end, 1), len(lines))
	}
	// 敏感操作审批确认页优先于输出块焦点提示，避免状态栏被旧焦点提示覆盖。
	if m.chat.goal.permModal != nil {
		if m.chat.notice != "" {
			return m.chat.notice
		}
		return "待审批敏感操作：↑↓ 选择允许一次或拒绝，PgUp/PgDn/滚轮滚动审批页，Enter 提交，Esc 暂不答复返回。"
	}
	// 待发队列面板提示优先于输出块焦点提示，避免队列操作提示被 chatUI.notice 吞掉。
	if m.chat.queue.open {
		if m.chat.notice != "" {
			return m.chat.notice
		}
		return "待发队列：↑↓/滚轮 选择  e/Enter 撤回编辑  d 删除  p 暂停  r 恢复  F6/Esc 返回。"
	}
	if m.chatQuestionViewActive() {
		if m.chat.notice != "" {
			return m.chat.notice
		}
		return m.chatQuestionStatusHint()
	}
	if m.chatUI.notice != "" {
		return m.chatUI.notice
	}
	if m.chatUI.focus && m.chat.approval == nil {
		m.syncChatOutputBlocks()
		idx := m.chatSelectedBlockIndex()
		if idx >= 0 && idx < len(m.chat.entries) {
			entry := m.chat.entries[idx]
			key := chatEntryKey(idx, entry)
			state := "已展开"
			if m.chatUI.collapsed[key] {
				state = "已折叠"
			}
			return fmt.Sprintf("输出块焦点（%d/%d %s·%s）：Tab 选块，Enter 切折叠，↑↓/PgUp/PgDn 滚块，Esc 返回输入。",
				idx+1, len(m.chat.entries), chatBlockRole(entry.Kind), state)
		}
	}
	if hint, ok := m.chatActivityDedupedStatus(); ok {
		return hint
	}
	status := m.chatStatus()
	if m.chat.notice == "" && m.chat.approval == nil && !m.tasks.pending.busy() && len(m.chat.entries) > 0 {
		if collapsed := m.chatCollapsedCount(); collapsed > 0 {
			return fmt.Sprintf("已折叠 %d 块；F3/F5 选块展开，PgUp/PgDn 翻页。", collapsed)
		}
		if usageSummary := m.chatUsageSummary(); usageSummary != "" {
			return usageSummary + " · 可继续输入；PgUp/PgDn 翻页，F3/F5 选块折叠。"
		}
		return "可继续输入；PgUp/PgDn 翻页，F3/F5 选块折叠。"
	}
	return status
}
