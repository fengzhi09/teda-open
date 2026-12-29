package tui

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
)

func (m *model) chatQuestionAreaHeight() int {
	inputH := m.chatInputHeight()
	return max(m.listHeight()-inputH, 1)
}

func (m *model) chatQuestionHeaderBadge() string {
	m.syncChatQuestionContext()
	q := &m.chat.question
	switch {
	case q.resuming:
		return " · 恢复步骤中"
	case q.submitting:
		return " · 答复提交中"
	case q.uncertain:
		return " · 待答待核对"
	case q.active():
		label := "待答"
		if q.source == chatQuestionSourceGoal {
			label = "目标待答"
		}
		if q.focused {
			return " · " + label
		}
		return " · " + label + "(F7)"
	case q.rejectedNote != "":
		return " · 待答已拦截"
	default:
		return ""
	}
}

func (m *model) chatQuestionStatusHint() string {
	m.syncChatQuestionContext()
	return m.chatQuestionActiveNotice()
}

// renderChatQuestionView 渲染独立待答控件视图：上方展示待答面板（宽屏下有交付物参考时自动左右分栏，
// 窄屏上下紧凑展示），下方保持原有普通草稿编辑框的只读预览（失焦但不清空），让用户确认原草稿完好保留。
func (m *model) renderChatQuestionView() string {
	c := &m.chat
	q := &c.question
	if c.input.Focused() {
		c.input.Blur()
	}
	inputH := m.chatInputHeight()
	height := max(m.listHeight()-inputH, 1)
	inputLines := strings.Split(strings.TrimSuffix(c.input.View(), "\n"), "\n")
	inputBlock := fitLines(padLines(inputLines, m.width), inputH, m.width)

	if q.source == chatQuestionSourceGoal && q.delivery != nil && q.budgetQuote == nil && m.wide() {
		leftW := max(m.width*50/100, 42)
		rightW := max(m.width-leftW-3, 24)
		leftLines, focusRow := m.chatQuestionLinesInner(max(leftW-2, 10), false)
		top := max(len(leftLines)-height, 0)
		offset := clampInt(q.scroll, 0, top)
		if focusRow >= 0 {
			offset = visibleOffset(offset, focusRow, focusRow, height, len(leftLines))
		}
		q.scroll = clampInt(offset, 0, top)
		leftBody := make([]string, 0, height)
		for i := q.scroll; i < len(leftLines) && len(leftBody) < height; i++ {
			leftBody = append(leftBody, pad(" "+leftLines[i], leftW))
		}
		refWrapped := wrap(qaDeliveryRefText(*q.delivery), max(rightW-2, 10))
		q.refScroll = clampInt(q.refScroll, 0, max(len(refWrapped)-max(height-1, 1), 0))
		rightBody := append([]string{pad(" 交付物与审核来源参考（PgUp/PgDn 滚动）", rightW)},
			slicePaddedLines(refWrapped, q.refScroll, max(height-1, 1), rightW, " ")...)
		mainArea := joinColumns(fitLines(leftBody, height, leftW), fitLines(rightBody, height, rightW), leftW, rightW, height)
		return mainArea + "\n" + inputBlock
	}

	width := max(m.width-2, 10)
	lines, focusRow := m.chatQuestionLines(width)
	top := max(len(lines)-height, 0)
	offset := clampInt(q.scroll, 0, top)
	if focusRow >= 0 {
		offset = visibleOffset(offset, focusRow, focusRow, height, len(lines))
	}
	q.scroll = clampInt(offset, 0, top)

	body := make([]string, 0, height)
	for i := q.scroll; i < len(lines) && len(body) < height; i++ {
		body = append(body, pad(" "+lines[i], m.width))
	}
	blank := strings.Repeat(" ", m.width)
	for len(body) < height {
		body = append(body, blank)
	}
	return fitLines(body, height, m.width) + "\n" + inputBlock
}

// chatQuestionLines 生成待答控件的折行文本及焦点行索引；所有文本均经 SafeText 转义。
func (m *model) chatQuestionLines(width int) ([]string, int) {
	return m.chatQuestionLinesInner(width, true)
}

func (m *model) chatQuestionLinesInner(width int, inlineDelivery bool) ([]string, int) {
	q := &m.chat.question
	bq := q.question
	lines := make([]string, 0, 20)
	focusRow := -1
	add := func(s string) {
		lines = append(lines, wrap(SafeText(s), width)...)
	}

	title := fmt.Sprintf("【待答问题 · %s · 修订 %d · 仅澄清需求，不授予权限或审批】",
		qaKindDisplayLabel(bq), bq.QuestionRevision)
	if q.source == chatQuestionSourceGoal {
		title = fmt.Sprintf("【目标待答 · %s · 目标 %s(r%d) · 题修订 %d · 仅作答，不代替审批】",
			qaKindDisplayLabel(bq), goalDisplayID(q.ctx.goalID), q.ctx.goalRev, bq.QuestionRevision)
	}
	add(title)
	add("问题：" + bq.Prompt)
	if strings.TrimSpace(bq.Purpose) != "" {
		add("原因：" + bq.Purpose)
	}
	if run := m.chat.goal.run; q.source == chatQuestionSourceGoal && run != nil &&
		run.boardGoal != nil && run.boardGoal.ID == q.ctx.goalID && shouldContinuePresalesAnswer(run, bq) {
		if demand := run.boardGoal.PresalesDemand; demand != nil &&
			fingerprintBoardPresalesDemand(demand) == run.boundDemandFP {
			var summary strings.Builder
			pwWriteDemandSummary(&summary, demand, "")
			for _, line := range strings.Split(strings.TrimSpace(summary.String()), "\n") {
				add(line)
			}
			if demand.Fit != nil {
				add("顾客更正已确认条件时，请返回客服工作流重开原目标。")
			}
		}
	}
	if bq.ExpiresAt != nil && !bq.ExpiresAt.IsZero() {
		add("有效期至：" + bq.ExpiresAt.Local().Format("15:04:05"))
	}
	lines = append(lines, "")

	if q.budgetQuote != nil {
		focusRow = len(lines)
		lines = append(lines, m.chatQuestionBudgetLines(width)...)
		return lines, focusRow
	}

	switch bq.Kind {
	case "single", "multi":
		multi := bq.Kind == "multi"
		if multi {
			hint := "多选：↑↓ 移动，空格勾选/取消，Enter 提交"
			if bq.MinSelect > 0 || bq.MaxSelect > 0 {
				if bq.MaxSelect > 0 {
					hint += fmt.Sprintf("（需选 %d–%d 项）", bq.MinSelect, bq.MaxSelect)
				} else {
					hint += fmt.Sprintf("（至少选 %d 项）", bq.MinSelect)
				}
			}
			add(hint)
		} else {
			add("单选：↑↓ 选择，Enter 提交")
		}
		for i, opt := range bq.Options {
			focused := q.focus == 0 && i == q.optCursor
			if i == q.optCursor && q.focus == 0 {
				focusRow = len(lines)
			}
			prefix := selectMark(focused) + qaChoiceBox(multi, i == q.optCursor, q.selected[opt.ID])
			body := SafeText(opt.Label)
			if multi && opt.Exclusive {
				body += "（互斥）"
			}
			if strings.TrimSpace(opt.Description) != "" {
				body += " — " + SafeText(opt.Description)
			}
			lines = append(lines, wrapPrefixed(prefix, strings.Repeat(" ", lipWidth(prefix)), body, width)...)
		}
		if bq.AllowCustom {
			customIdx := len(bq.Options)
			customFocused := q.optCursor == customIdx
			customLabel := "其他（自定义输入）"
			if multi {
				customLabel = "其他 / 补充输入"
			}
			if customFocused && q.focus == 0 {
				focusRow = len(lines)
			}
			prefix := selectMark(customFocused && q.focus == 0) + qaChoiceBox(multi, customFocused, q.useCustom)
			lines = append(lines, wrapPrefixed(prefix, strings.Repeat(" ", lipWidth(prefix)), customLabel, width)...)

			inputLabel := "补充说明（可选，Tab 切入）："
			if q.source == chatQuestionSourceGoal && !multi {
				inputLabel = "自定义答复（选“其他”或 Tab 切入）："
			}
			if !multi && customFocused {
				inputLabel = "自定义答复（必填）："
			} else if multi {
				inputLabel = "自定义/补充（Tab 切入）："
			}
			if q.focus == 1 {
				focusRow = len(lines)
				inputLabel = "> " + inputLabel
			} else {
				inputLabel = "  " + inputLabel
			}
			lines = append(lines, renderChatQuestionSingleInput(inputLabel, &q.customInput, width))
			if bq.MinLength > 0 || bq.MaxLength > 0 {
				add(chatQuestionLengthHint(bq.MinLength, bq.MaxLength, false))
			}
		}

	case "text":
		if bq.MinLength > 0 || bq.MaxLength > 0 || bq.AllowEmpty {
			add(chatQuestionLengthHint(bq.MinLength, bq.MaxLength, bq.AllowEmpty))
		}
		add("答复（支持多行原文，Ctrl+J / Shift+Enter 换行，Enter 提交）：")
		focusRow = len(lines)
		q.textInput.Resize(max(width-2, 8), 4)
		for _, ln := range strings.Split(strings.TrimSuffix(q.textInput.View(), "\n"), "\n") {
			lines = append(lines, clip(strings.ReplaceAll(ln, "\x00", ""), width))
		}

	case "score":
		for _, ln := range qaScoreSpecLines(bq.Score) {
			add(ln)
		}
		if q.focus == 0 {
			focusRow = len(lines)
		}
		lines = append(lines, renderChatQuestionSingleInput(selectMark(q.focus == 0)+"分值：", &q.scoreInput, width))
		if q.focus == 1 {
			focusRow = len(lines)
		}
		lines = append(lines, renderChatQuestionSingleInput(selectMark(q.focus == 1)+"说明：", &q.commentInput, width))

	case "secret":
		for _, ln := range qaSecretMetaLines(bq.Secret) {
			add(ln)
		}
		if isSecretDeliveryUncertain(bq) {
			focusRow = len(lines)
			add("状态：凭据交付未确认（未收到接收方确认回执），系统已持久锁定同一题禁止重发（重启亦不会重派），本界面不会越权标为已交付。")
			add("下一步：请先向接收方核对是否已收到该凭据；按 Ctrl+R 只读刷新核对，核实后按 Ctrl+X 安全结束本题以允许另行发起新提问。")
		} else {
			add("安全说明：输入全程以 * 遮蔽，通过本机安全路径直传接收方，绝不写入聊天记录、模型、日志、队列、剪贴板或普通消息。")
			focusRow = len(lines)
			lines = append(lines, renderChatQuestionSingleInput("> 凭据：", &q.secretInput, width))
		}
	}

	if inlineDelivery && q.source == chatQuestionSourceGoal && q.delivery != nil {
		lines = append(lines, "")
		add("── 对应交付物与审核来源参考（PgUp/PgDn 滚动）──")
		for _, ln := range wrap(qaDeliveryRefText(*q.delivery), width) {
			lines = append(lines, ln)
		}
	}

	lines = append(lines, "")
	if q.resuming {
		focusRow = len(lines)
		add("[恢复步骤中] 答复已保存，正在按原目标继续业务步骤（未另开目标，请稍候）。")
	} else if q.submitting {
		focusRow = len(lines)
		if q.submitIsSecret {
			add("[提交中] 正在通过本机安全路径提交凭据，请等待后台回执，已锁定防止重复发送。")
		} else {
			add("[提交中] 正在提交答复，请等待后台回执，已锁定防止重复发送。")
		}
	} else if q.uncertain {
		focusRow = len(lines)
		add("[结果未确认] " + firstNonEmpty(q.lastErr, "提交结果不明，已锁定禁止重发；请按 Ctrl+R 只读核对状态。"))
	} else if q.lastErr != "" {
		add("[校验提示] " + q.lastErr)
	}
	if draft := m.chat.input.Value(); draft != "" {
		add(fmt.Sprintf("原草稿已保留（%d 字，答题不改动草稿；Esc 可暂收起回草稿区）", utf8.RuneCountInString(draft)))
	}
	if n := len(m.chat.queue.items); n > 0 {
		add(fmt.Sprintf("待发队列已暂停（共 %d 条，不会替代答题；回答并核对后再按序处理，F6 查看）", n))
	}
	add(chatQuestionFooterHint(bq.Kind, bq.AllowCustom, bq.Score != nil && bq.Score.AllowSkip, isSecretDeliveryUncertain(bq)))
	return lines, focusRow
}

func renderChatQuestionSingleInput(prefix string, in *textinput.Model, width int) string {
	prefixW := lipWidth(prefix)
	resizeTextInput(in, max(width-prefixW-2, 8))
	// 清理 bubbles textinput 宽字符占位符可能残留的 NUL 字节。
	view := strings.ReplaceAll(in.View(), "\x00", "")
	return clip(prefix+view, width)
}

func chatQuestionLengthHint(minLen, maxLen int, allowEmpty bool) string {
	switch {
	case minLen > 0 && maxLen > 0:
		return fmt.Sprintf("  长度要求：%d–%d 字", minLen, maxLen)
	case minLen > 0:
		return fmt.Sprintf("  长度要求：至少 %d 字", minLen)
	case maxLen > 0:
		return fmt.Sprintf("  长度要求：最多 %d 字", maxLen)
	case allowEmpty:
		return "  允许留空直接按 Enter 提交"
	default:
		return ""
	}
}

func chatQuestionFooterHint(kind string, allowCustom, allowSkip, uncertainSecret bool) string {
	switch kind {
	case "multi":
		if allowCustom {
			return "操作：↑↓ 移动 · 空格 勾选 · Tab 自定义/补充 · Enter 提交 · Ctrl+X 取消提问 · Esc 暂收起 · Ctrl+R 核对"
		}
		return "操作：↑↓ 移动 · 空格 勾选 · Enter 提交 · Ctrl+X 取消提问 · Esc 暂收起 · Ctrl+R 核对"
	case "text":
		return "操作：输入多行答复 · Ctrl+J 换行 · Enter 提交 · Ctrl+X 取消提问 · Esc 暂收起 · Ctrl+R 核对"
	case "score":
		if allowSkip {
			return "操作：Tab 切评语 · Enter 提交评分 · Ctrl+K 跳过评分 · PgUp/PgDn 滚交付 · Ctrl+X 取消提问 · Esc 暂收起 · Ctrl+R 核对"
		}
		return "操作：Tab 切评语 · Enter 提交评分 · PgUp/PgDn 滚交付 · Ctrl+X 取消提问 · Esc 暂收起 · Ctrl+R 核对"
	case "secret":
		if uncertainSecret {
			return "操作：交付未确认(禁止重发) · Ctrl+R 只读刷新核对 · Ctrl+X 安全结束本题 · Esc 暂收起"
		}
		return "操作：输入凭据（*遮蔽直传，不写入记录或模型） · Enter 提交 · Ctrl+X 取消 · Esc 暂收起 · Ctrl+R 核对"
	default:
		if allowCustom {
			return "操作：↑↓ 选择 · Tab 补充/自定义 · Enter 提交 · Ctrl+X 取消提问 · Esc 暂收起 · Ctrl+R 核对"
		}
		return "操作：↑↓ 选择 · Enter 提交 · Ctrl+X 取消提问 · Esc 暂收起 · Ctrl+R 核对"
	}
}

func (m *model) chatQuestionBudgetLines(width int) []string {
	q := m.chat.question.budgetQuote
	lines := []string{}
	add := func(parts ...string) {
		lines = append(lines, wrap(SafeText(strings.Join(parts, "")), width)...)
	}
	add("预算确认 · 本轮答复发送前请决定（按参考单价，不是扣款）")
	if q.Known && q.Amount > 0 {
		add("参考估算：", budgetMoney(q.Currency, q.Amount))
	} else {
		add("金额未知：未知不按 0 计算，需你本次确认后才会发送。")
	}
	add(fmt.Sprintf("Token：本轮输入 %d · 预估输出 %d", q.InputTokens, q.OutputTokens))
	if model := lineText(q.Model); model != "" {
		add("参考模型：", model)
	}
	if reason := budgetReasonLabel(q.Reason); reason != "" {
		add("原因：", reason)
	}
	add("Y 本次继续提交答复（仅此一轮）   N / Esc 返回待答，保留已选内容与普通草稿")
	return lines
}

// chatQuestionBannerLines 在用户按 Esc 暂收起待答控件回到普通对话/草稿区时，
// 在转录末尾保持展示待答提示条，避免用户遗忘问题或误把普通输入当答案。
func (m *model) chatQuestionBannerLines(width int) []string {
	m.syncChatQuestionContext()
	q := &m.chat.question
	if !q.active() {
		return nil
	}
	lines := []string{}
	add := func(s string) {
		lines = append(lines, wrap(SafeText(s), width)...)
	}
	state := "待答"
	if q.source == chatQuestionSourceGoal {
		state = fmt.Sprintf("目标待答·%s r%d", goalDisplayID(q.ctx.goalID), q.ctx.goalRev)
	}
	if q.resuming {
		state = "恢复步骤中"
	} else if q.submitting {
		state = "提交中"
	} else if q.uncertain {
		state = "结果未确认·按 Ctrl+R 核对"
	}
	add(fmt.Sprintf("【%s · %s】%s", state, qaKindDisplayLabel(q.question), q.question.Prompt))
	if strings.TrimSpace(q.question.Purpose) != "" {
		add("  原因：" + q.question.Purpose)
	}
	add("  按 F7 / Ctrl+O 回到独立待答面板；此处输入按 Enter 仅加入待发队列，不会自动答题。")
	return lines
}
