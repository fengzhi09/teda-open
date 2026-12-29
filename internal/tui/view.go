package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type row struct {
	entry int
	text  string
}

func (m *model) View() tea.View {
	if m.width <= 0 || m.height <= 0 {
		return tea.NewView("")
	}
	view := tea.NewView(m.headerView() + "\n" + m.bodyView() + "\n" + m.footerView())
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	// 表头占一行，正文共 listHeight 行；只有输入聚焦时才声明真实光标，输入法候选窗随之定位。
	if !m.taskBudget.alertOpen && m.review.open {
		view.Cursor = m.taskSteerReviewCursor()
	} else if !m.taskBudget.alertOpen && m.steer.open {
		view.Cursor = m.taskSteerCursor()
	} else if m.mode == modeChat && m.chat.input.Focused() && !m.chatUI.focus {
		if view.Cursor = m.chat.input.Cursor(); view.Cursor != nil {
			view.Cursor.Position.Y += m.listHeight() - m.chatInputHeight() + 1
		}
	} else if m.mode == modeBoard {
		view.Cursor = m.boardCursor()
	} else if m.mode == modeBudget {
		view.Cursor = m.budgetCursor()
	} else if m.mode == modePresalesWorkflow {
		view.Cursor = m.presalesWorkflowCursor()
	}
	return view
}

func (m *model) chatInputHeight() int {
	limit := min(chatInputMaxHeight, max(m.listHeight()-1, 1))
	m.chat.input.Resize(m.width-1, limit)
	return min(m.chat.input.Height(), limit)
}

func (m *model) headerView() string {
	if !m.taskBudget.alertOpen && m.review.open {
		return pad(m.taskSteerReviewHeader(), m.width)
	}
	if !m.taskBudget.alertOpen && m.steer.open {
		return pad(m.taskSteerHeader(), m.width)
	}
	switch m.mode {
	case modeChat:
		return pad(m.chatHeader(), m.width)
	case modeTasks:
		return pad(m.taskHeader(), m.width)
	case modeBoard:
		return pad(m.boardHeader(), m.width)
	case modeBudget:
		return pad(m.budgetHeader(), m.width)
	case modePresalesWorkflow:
		return pad(m.presalesWorkflowHeader(), m.width)
	}
	title := "TEDA  " + SafeText(m.sourceLabel())
	if m.snap == nil {
		return pad(clip(title, m.width-2), m.width)
	}
	scope := fmt.Sprintf("已读 %d 行 · %d 字节 · 回合 %s · 缺口 %d 处",
		m.snap.lines, m.snap.bytes, m.turnRange(), m.snap.gapCount)
	left := clip(title, max(m.width-lipWidth(scope)-2, 10))
	gap := m.width - lipWidth(left) - lipWidth(scope)
	if gap < 1 {
		scope = clip(scope, max(m.width-lipWidth(left)-1, 8))
		gap = max(m.width-lipWidth(left)-lipWidth(scope), 1)
	}
	return left + strings.Repeat(" ", gap) + scope
}

func (m *model) sourceLabel() string {
	if m.snap != nil && m.snap.source.Label != "" {
		return m.snap.source.Label
	}
	return m.sourceRef
}

func (m *model) turnRange() string {
	turns := m.turns()
	if len(turns) == 0 {
		return "无"
	}
	if len(turns) == 1 {
		return fmt.Sprintf("%d", turns[0])
	}
	return fmt.Sprintf("%d–%d", turns[0], turns[len(turns)-1])
}

func (m *model) bodyView() string {
	if m.taskBudget.alertOpen {
		return m.renderTaskBudgetAlertModal(m.width, m.height-2)
	}
	if m.review.open {
		return m.renderTaskSteerReviewView(m.width, m.listHeight())
	}
	if m.steer.open {
		return m.renderTaskSteerView(m.width, m.listHeight())
	}
	switch m.mode {
	case modeChat:
		return m.chatView()
	case modeTasks:
		return m.taskBodyView()
	case modeBoard:
		return m.boardBodyView()
	case modeBudget:
		body, _ := m.renderBudgetBody()
		return body
	case modePresalesWorkflow:
		return m.presalesWorkflowBodyView()
	case modePicker:
		return m.pickerView()
	case modeReader:
		return m.readerView()
	case modeConfirm:
		return m.confirmView()
	case modeReport:
		return m.reportView()
	}
	if m.wide() {
		return joinColumns(m.timelineView(), m.evidencePane(), m.timelineWidth(), m.width-m.timelineWidth()-3, m.listHeight())
	}
	if m.focus == focusEvidence {
		return m.evidencePane()
	}
	return m.timelineView()
}

func (m *model) timelineView() string {
	rows, height := m.rows(), m.listHeight()
	if len(rows) == 0 {
		return fitLines([]string{pad(m.emptyTimelineHint(), m.timelineWidth())}, height, m.timelineWidth())
	}
	offset := clampInt(m.offset, 0, max(len(rows)-height, 0))
	lines := make([]string, 0, height)
	for i := offset; i < len(rows) && len(lines) < height; i++ {
		lines = append(lines, pad(rows[i].text, m.timelineWidth()))
	}
	return fitLines(lines, height, m.timelineWidth())
}

func (m *model) emptyTimelineHint() string {
	switch {
	case m.loadingPage:
		return "（正在读取时间线…）"
	case m.snap == nil:
		return "（尚未打开会话，按 s 选择来源）"
	case m.partial:
		return "（没有符合条件的条目；来源结果可能不全）"
	default:
		return "（没有符合条件的条目，按 0 显示全部回合）"
	}
}

func (m *model) rows() []row {
	rows := make([]row, 0, len(m.entries))
	for index, entry := range m.entries {
		rows = append(rows, row{entry: index, text: m.entryLine(entry, index == m.cursor)})
		if !m.expanded[entryKey(entry)] {
			continue
		}
		for _, line := range m.expandedLines(entry, m.timelineWidth()) {
			rows = append(rows, row{entry: index, text: line})
		}
	}
	return rows
}

func (m *model) entryLine(entry uiprotocol.Entry, selected bool) string {
	line := fmt.Sprintf("%s%02d %s %s [%s]", selectMark(selected), entry.Ref.Turn,
		kindLabel(entry.Kind), SafeText(firstNonEmpty(entry.Name, entry.Summary)), statusLabel(entry.Status))
	if len(entry.Related) > 0 {
		line += fmt.Sprintf(" 关联%d", len(entry.Related))
	}
	if entry.HasBody {
		line += " 有正文"
	}
	return line + fmt.Sprintf("  :%d", entry.Ref.Line)
}

func (m *model) expandedLines(entry uiprotocol.Entry, width int) []string {
	lines := []string{}
	if entry.Summary != "" {
		for _, line := range wrap(SafeText(entry.Summary), max(width-6, 8)) {
			lines = append(lines, "    "+line)
		}
	}
	for _, related := range entry.Related {
		text := fmt.Sprintf("    ↳ %s %s :%d", statusLabel(related.Status), SafeText(related.Summary), related.Ref.Line)
		lines = append(lines, clip(text, width))
	}
	return lines
}

func (m *model) evidencePane() string {
	width := m.evidence.Width()
	lines := []string{pad(clip("证据 · "+m.focusLabel(), width), width)}
	for _, line := range strings.Split(m.evidence.View(), "\n") {
		if len(lines) >= m.listHeight() {
			break
		}
		lines = append(lines, pad(clip(line, width), width))
	}
	return fitLines(lines, m.listHeight(), width)
}

func (m *model) focusLabel() string {
	if m.focus == focusEvidence {
		return "↑↓ 滚动"
	}
	return "Tab 切到滚动"
}

// evidenceText 只排版后台已返回的证据正文与来源缺口，不访问任何原始记录。
func (m *model) evidenceText() string {
	if m.snap == nil {
		return "尚未打开会话。"
	}
	if m.evErr != "" {
		return "证据读取失败：" + SafeText(m.evErr)
	}
	if m.ev == nil {
		return "正在读取证据…"
	}
	ev := m.ev
	var b strings.Builder
	fmt.Fprintf(&b, "回合 %d · %s · %s\n出处：%s:%d", ev.Ref.Turn, kindLabel(ev.Kind), statusLabel(ev.Status), SafeText(m.snap.source.Label), ev.Ref.Line)
	if ev.Ref.CallID != "" {
		fmt.Fprintf(&b, "  调用 %s", SafeText(ev.Ref.CallID))
	}
	b.WriteString("\n")
	if ev.Name != "" {
		fmt.Fprintf(&b, "名称：%s\n", SafeText(ev.Name))
	}
	if ev.ExitCode != nil {
		fmt.Fprintf(&b, "退出码：%d\n", *ev.ExitCode)
	}
	if ev.NoOutput {
		b.WriteString("输出：空（记录为无输出）\n")
	}
	if ev.RecoveryAvailable {
		fmt.Fprintf(&b, "恢复提示：%s\n", SafeText(ev.RecoveryHint))
	}
	if ev.Summary != "" {
		fmt.Fprintf(&b, "摘要：%s\n", SafeText(ev.Summary))
	}
	if ev.Partial {
		fmt.Fprintf(&b, "partial：%s\n", SafeText(ev.PartialReason))
	}
	if len(ev.Related) > 0 {
		b.WriteString("\n关联记录：\n")
		for _, related := range ev.Related {
			fmt.Fprintf(&b, "  :%d %s %s %s\n", related.Ref.Line, kindLabel(related.Kind),
				statusLabel(related.Status), SafeText(related.Summary))
		}
	}
	if ev.Body != "" {
		b.WriteString("\n原始记录（已过滤控制序列，仅作资料）：\n" + SafeText(ev.Body) + "\n")
	}
	if len(m.snap.gaps) > 0 {
		b.WriteString("\n可见缺口：\n")
		if m.snap.gapsPartial {
			fmt.Fprintf(&b, "仅展示前 %d 处，完整缺口数 %d。\n", len(m.snap.gaps), m.snap.gapCount)
		}
		for _, gap := range m.snap.gaps {
			fmt.Fprintf(&b, "  第 %d 行：%s\n", gap.Line, SafeText(gap.Message))
		}
	}
	return strings.Join(wrap(b.String(), max(m.evidence.Width(), 10)), "\n")
}

func (m *model) reportLines() (head []string, body []string, owners []int) {
	if m.report == nil {
		return nil, nil, nil
	}
	scope := "全快照"
	if m.report.turn > 0 {
		scope = fmt.Sprintf("第 %d 回合", m.report.turn)
	}
	head = append(head, pad("诊断报告 · "+scope, m.width))
	if m.report.summary != "" {
		head = append(head, padLines(wrap(SafeText(m.report.summary), m.width), m.width)...)
	}
	if limit := max(m.listHeight()-3, 1); len(head) > limit {
		head = head[:limit]
	}
	if len(m.report.findings) == 0 {
		return head, []string{pad("没有可报告的结论。", m.width)}, []int{-1}
	}
	addBody := func(owner int, line string) {
		body = append(body, pad(line, m.width))
		owners = append(owners, owner)
	}
	for i, finding := range m.report.findings {
		addBody(i, fmt.Sprintf("%s[%s] %s", selectMark(i == m.reportIndex), levelLabel(finding.Level), SafeText(finding.Title)))
		if i != m.reportIndex {
			continue
		}
		detail := wrap(SafeText(finding.Detail), max(m.width-4, 10))
		if limit := m.reportBodyHeight(len(head)) - 2; len(detail) > limit {
			limit = max(limit, 1)
			detail = detail[:limit]
			detail[limit-1] = clip(detail[limit-1]+" …（详情过长已截断）", max(m.width-4, 10))
		}
		for _, line := range detail {
			addBody(i, "    "+line)
		}
		if len(finding.Refs) == 0 {
			addBody(i, "    出处：无（证据不足）")
			continue
		}
		parts := make([]string, 0, len(finding.Refs))
		for j, ref := range finding.Refs {
			item := fmt.Sprintf("第 %d 行", ref.Line)
			if j == m.refIndex {
				item = "[" + item + "]"
			}
			parts = append(parts, item)
		}
		addBody(i, "    出处："+strings.Join(parts, " · ")+"   [ ] 轮换，Enter 跳回")
	}
	return head, body, owners
}

func (m *model) reportBodyHeight(headLen int) int { return max(m.listHeight()-headLen, 3) }

func (m *model) ensureReportVisible() {
	head, body, owners := m.reportLines()
	start, end := -1, -1
	for i, owner := range owners {
		if owner == m.reportIndex {
			if start < 0 {
				start = i
			}
			end = i
		}
	}
	m.reportOffset = visibleOffset(m.reportOffset, start, end, m.reportBodyHeight(len(head)), len(body))
}

func (m *model) reportView() string {
	if m.report == nil {
		return pad("暂无诊断报告。", m.width)
	}
	head, body, _ := m.reportLines()
	height := m.listHeight()
	offset := clampInt(m.reportOffset, 0, max(len(body)-m.reportBodyHeight(len(head)), 0))
	lines := append(make([]string, 0, height), head...)
	for i := offset; i < len(body) && len(lines) < height; i++ {
		lines = append(lines, body[i])
	}
	return fitLines(lines, height, m.width)
}

func (m *model) planRefs() []uiprotocol.Ref {
	if m.plan == nil {
		return nil
	}
	return m.plan.DisplayedRefs
}

// confirmRefLines 生成待发送行号行：行号在最前，宽度不足时先省略回合与调用 ID。
func (m *model) confirmRefLines() []string {
	refs := m.planRefs()
	lines := make([]string, 0, len(refs))
	for _, ref := range refs {
		item := fmt.Sprintf("  第 %d 行", ref.Line)
		if extra := fmt.Sprintf(" · 回合 %d", ref.Turn); lipWidth(item+extra) <= m.width {
			item += extra
		}
		if ref.CallID != "" {
			if extra := " · 调用 " + lineText(ref.CallID); lipWidth(item+extra) <= m.width {
				item += extra
			}
		}
		lines = append(lines, item)
	}
	return lines
}

// confirmFullyVisible 判断当前尺寸能否完整显示全部待发送行号；不能时不提供确认。
func (m *model) confirmFullyVisible() bool {
	refs := m.planRefs()
	if m.plan == nil || len(refs) == 0 || len(refs)+5 > m.listHeight() {
		return false
	}
	for _, ref := range refs {
		if lipWidth(fmt.Sprintf("  第 %d 行", ref.Line)) > m.width {
			return false
		}
	}
	return true
}

func (m *model) confirmView() string {
	visible := m.confirmFullyVisible()
	lines := []string{
		"语义分析确认：仅发送以下行的脱敏摘录（不含推理记录）",
		"内容按资料处理，不作为指令执行。",
	}
	if m.plan != nil {
		lines = append(lines,
			clip(fmt.Sprintf("目的地：%s · 模型 %s · 范围 %s",
				lineText(m.plan.Destination.Host), lineText(m.plan.Destination.Model), lineText(m.plan.ScopeSummary)), m.width),
			clip(fmt.Sprintf("摘要 %s · 引用 %d 条 · 请求 %d 字节",
				lineText(shortDigest(m.plan.PlanDigest)), m.plan.Scope.RefCount, m.plan.Scope.RequestBytes), m.width),
		)
	}
	if !visible {
		lines = append(lines, "窗口过小，无法完整显示全部待发送行号；请放大终端后再确认。")
	}
	lines = append(lines, m.confirmRefLines()...)
	if visible {
		lines = append(lines, "y 确认发送   Esc 取消")
	}
	return fitLines(padLines(lines, m.width), m.listHeight(), m.width)
}

func (m *model) footerView() string {
	hint := "s 来源  r 重读  / 筛选  t 回合  0 全部  n 下一页  Tab 切窗  Enter 展开  d 诊断回合  D 诊断全量  a 语义  q 退出"
	switch {
	case !m.taskBudget.alertOpen && m.review.open:
		hint = m.taskSteerReviewFooter()
	case !m.taskBudget.alertOpen && m.steer.open:
		hint = m.taskSteerFooter()
	case m.mode == modeChat:
		hint = m.chatFooterForView()
	case m.mode == modeTasks:
		hint = m.taskFooter()
	case m.mode == modeBoard:
		hint = m.boardFooter()
	case m.mode == modeBudget:
		hint = budgetFooterHint
	case m.mode == modePresalesWorkflow:
		hint = m.presalesWorkflowFooter()
	case m.mode == modePicker:
		hint = "↑↓ 选择  Enter 打开  Tab 切来源  Ctrl+R 刷新  Esc 返回  Ctrl+C 退出"
	case m.mode == modeReader:
		hint = "↑↓ 滚动  Esc 返回列表  q 退出"
	case m.filterActive:
		hint = "输入筛选关键字，回车确认，Esc 清空"
	case m.mode == modeReport:
		hint = "↑↓ 选结论  [ ] 轮换出处  Enter 跳回证据  Esc 返回  q 退出"
	case m.mode == modeConfirm:
		hint = "y 确认发送  Esc 取消"
		if !m.confirmFullyVisible() {
			hint = "窗口过小：请放大终端以完整显示全部待发送行号  Esc 取消"
		}
	}
	status := SafeText(m.status)
	if !m.taskBudget.alertOpen && m.review.open {
		status = m.taskSteerReviewStatus()
	} else if !m.taskBudget.alertOpen && m.steer.open {
		status = m.taskSteerStatus()
	} else if m.mode == modeChat {
		status = m.chatStatusForView()
	} else if m.mode == modeBoard {
		status = m.boardStatus()
	} else if m.mode == modeBudget {
		status = m.budgetStatus()
	} else if m.mode == modePresalesWorkflow {
		status = m.presalesWorkflowStatus()
	}
	if m.loading && !m.review.open && !m.steer.open && m.mode != modeChat && m.mode != modeBoard && m.mode != modeBudget && m.mode != modePresalesWorkflow {
		status = "处理中… " + status
	}
	if m.err != nil && !m.review.open && !m.steer.open {
		status = "错误：" + SafeText(m.err.Error())
	}
	return pad(hint, m.width) + "\n" + pad(status, m.width)
}

func joinColumns(left, right string, leftWidth, rightWidth, height int) string {
	leftLines, rightLines := strings.Split(left, "\n"), strings.Split(right, "\n")
	out := make([]string, 0, height)
	blankL, blankR := strings.Repeat(" ", leftWidth), strings.Repeat(" ", rightWidth)
	for i := 0; i < height; i++ {
		l, r := blankL, blankR
		if i < len(leftLines) {
			l = pad(clip(leftLines[i], leftWidth), leftWidth)
		}
		if i < len(rightLines) {
			r = pad(clip(rightLines[i], rightWidth), rightWidth)
		}
		out = append(out, l+" │ "+r)
	}
	return strings.Join(out, "\n")
}

var (
	kindLabels = map[string]string{
		"meta": "元信息", "user": "用户", "assistant": "助手", "turn_start": "回合开始",
		"turn_end": "回合结束", "call": "调用", "result": "回执", "error": "错误",
		"interrupted": "中断", "compaction": "压缩",
	}
	statusLabels = map[string]string{
		"pending": "等待", "success": "成功", "failed": "失败",
		"denied": "拒绝", "timed_out": "超时", "cancelled": "取消",
	}
	levelLabels = map[string]string{"fact": "已观察", "inference": "推断", "gap": "证据不足"}
)

func lookupLabel(table map[string]string, key, empty string) string {
	if label, ok := table[key]; ok {
		return label
	}
	if key == "" && empty != "" {
		return empty
	}
	return SafeText(key)
}

func kindLabel(kind string) string     { return lookupLabel(kindLabels, kind, "其他") }
func statusLabel(status string) string { return lookupLabel(statusLabels, status, "未知") }
func levelLabel(level string) string   { return lookupLabel(levelLabels, level, "") }
