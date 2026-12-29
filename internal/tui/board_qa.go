package tui

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// boardQAState 保存当前目标唯一待答问题的交互状态，覆盖五类问答。
type boardQAState struct {
	goalID       string
	goalRev      uint64
	question     uiprotocol.BoardQuestion
	optCursor    int
	selected     map[string]bool
	useCustom    bool
	focus        int // 0=主选择/主输入框，1=附加输入框（自定义或评语）
	textInput    textinput.Model
	secretInput  textinput.Model
	scoreInput   textinput.Model
	commentInput textinput.Model
	refScroll    int
}

func (q *boardQAState) blur() {
	q.textInput.Blur()
	q.secretInput.Blur()
	q.scoreInput.Blur()
	q.commentInput.Blur()
}

// clearSensitive 立即清零凭据输入框，防止密钥在内存中残留或被意外回显。
func (q *boardQAState) clearSensitive() {
	q.secretInput.SetValue("")
	q.secretInput.Blur()
}

func (q *boardQAState) baseAnswerArgs() uiprotocol.BoardApplyArgs {
	return qaBaseAnswerArgs(q.goalID, q.goalRev, q.question)
}

func qaBaseAnswerArgs(goalID string, goalRev uint64, q uiprotocol.BoardQuestion) uiprotocol.BoardApplyArgs {
	return uiprotocol.BoardApplyArgs{
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: goalRev,
		QuestionID:       q.ID,
		QuestionRevision: q.QuestionRevision,
	}
}

func isSecretDeliveryUncertain(q uiprotocol.BoardQuestion) bool {
	return strings.EqualFold(strings.TrimSpace(q.Kind), "secret") &&
		q.Secret != nil &&
		strings.EqualFold(strings.TrimSpace(q.Secret.DeliveryState), uiprotocol.SecretDeliveryStateUncertain)
}

func newSecretQAInput() textinput.Model {
	in := newBoardInput("输入凭据（遮蔽显示，绝不回显或写日志）", 256)
	in.EchoMode, in.EchoCharacter = textinput.EchoPassword, '*'
	return in
}

func newScoreQAInput(spec *uiprotocol.BoardScoreSpec) textinput.Model {
	return newBoardInput(scorePlaceholder(spec), 32)
}

func newCommentQAInput() textinput.Model {
	return newBoardInput("可选：补充评分说明或修改建议", 240)
}

// qaBuildSingleArgs 按 goalbook 单选契约校验并构造 BoardApplyArgs；供看板与对话正式目标待答共用。
func qaBuildSingleArgs(goalID string, goalRev uint64, q uiprotocol.BoardQuestion, cursor int, customText string) (args uiprotocol.BoardApplyArgs, focusCustom bool, errMsg string) {
	ids, useCustom, text, focusCustom, errMsg := qaValidateSingleChoice(q, cursor, customText)
	if errMsg != "" {
		return uiprotocol.BoardApplyArgs{}, focusCustom, errMsg
	}
	args = qaBaseAnswerArgs(goalID, goalRev, q)
	if useCustom {
		args.UseCustom, args.CustomText = true, text
	} else {
		args.SelectedIDs = ids
	}
	return args, false, ""
}

// qaBuildMultiArgs 按 goalbook 多选契约校验并构造 BoardApplyArgs；供看板与对话正式目标待答共用。
func qaBuildMultiArgs(goalID string, goalRev uint64, q uiprotocol.BoardQuestion, selected map[string]bool, useCustom bool, customText string) (args uiprotocol.BoardApplyArgs, focusCustom bool, errMsg string) {
	ids, text, focusCustom, errMsg := qaValidateMultiChoice(q, selected, useCustom, customText)
	if errMsg != "" {
		return uiprotocol.BoardApplyArgs{}, focusCustom, errMsg
	}
	args = qaBaseAnswerArgs(goalID, goalRev, q)
	args.SelectedIDs, args.UseCustom, args.CustomText = ids, useCustom, text
	return args, false, ""
}

// qaBuildTextArgs 按 goalbook 自填契约校验并构造 BoardApplyArgs；保留多行原文。
func qaBuildTextArgs(goalID string, goalRev uint64, q uiprotocol.BoardQuestion, val string) (uiprotocol.BoardApplyArgs, string) {
	if errMsg := validateQAText(val, q.AllowEmpty, q.MinLength, q.MaxLength); errMsg != "" {
		return uiprotocol.BoardApplyArgs{}, errMsg
	}
	args := qaBaseAnswerArgs(goalID, goalRev, q)
	args.Text = val
	return args, ""
}

// qaBuildScoreArgs 按 goalbook 评分契约校验并构造 BoardApplyArgs（跳过绝不记 0，空值不等于 0）。
func qaBuildScoreArgs(goalID string, goalRev uint64, q uiprotocol.BoardQuestion, rawScore, comment string, skip bool) (args uiprotocol.BoardApplyArgs, focusField int, errMsg string) {
	args = qaBaseAnswerArgs(goalID, goalRev, q)
	comment = strings.TrimSpace(comment)
	if skip {
		if q.Score == nil || !q.Score.AllowSkip {
			return uiprotocol.BoardApplyArgs{}, 0, "该评分题不允许跳过，请输入有效分值。"
		}
		args.Skipped, args.ScoreComment = true, comment
		return args, 0, ""
	}
	raw := strings.TrimSpace(rawScore)
	if raw == "" {
		if q.Score != nil && q.Score.AllowSkip {
			return uiprotocol.BoardApplyArgs{}, 0, "尚未填写分值（空值不等于 0）：请输入数字分值，或按 Ctrl+K 跳过评分。"
		}
		return uiprotocol.BoardApplyArgs{}, 0, "尚未填写分值（空值不等于 0）：请输入有效数字分值。"
	}
	val, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return uiprotocol.BoardApplyArgs{}, 0, "评分无效：请输入合法数字。"
	}
	if errMsg := validateQAScore(q.Score, val); errMsg != "" {
		return uiprotocol.BoardApplyArgs{}, 0, errMsg
	}
	args.ScoreValue, args.ScoreComment = &val, comment
	return args, 0, ""
}

// qaBuildSecretArgs 构造凭据提交参数；调用方须立即清空输入源并避免将返回值写入持久缓存或日志。
func qaBuildSecretArgs(goalID string, goalRev uint64, q uiprotocol.BoardQuestion, val string) (uiprotocol.BoardApplyArgs, string) {
	if val == "" {
		return uiprotocol.BoardApplyArgs{}, "凭据不能为空；如需取消请按 Ctrl+X。"
	}
	args := qaBaseAnswerArgs(goalID, goalRev, q)
	args.SecretValue = val
	return args, ""
}

// qaBuildCancelArgs 构造正式目标待答取消参数：凭据题按原契约走 answer_question(canceled=true)，其余走 cancel_question。
func qaBuildCancelArgs(goalID string, goalRev uint64, q uiprotocol.BoardQuestion, reason string) (args uiprotocol.BoardApplyArgs, isSecret bool) {
	if strings.EqualFold(strings.TrimSpace(q.Kind), "secret") {
		args = qaBaseAnswerArgs(goalID, goalRev, q)
		args.Canceled = true
		return args, true
	}
	return uiprotocol.BoardApplyArgs{
		Action:           uiprotocol.BoardActionCancelQuestion,
		GoalID:           goalID,
		ExpectedRevision: goalRev,
		QuestionID:       q.ID,
		Reason:           reason,
	}, false
}

// qaFindDeliveryForQuestion 查找与待答问题对应的交付物：优先按评分题绑定版本精确匹配，其次取最新交付物。
func qaFindDeliveryForQuestion(deliveries []uiprotocol.BoardDelivery, q uiprotocol.BoardQuestion) (uiprotocol.BoardDelivery, bool) {
	if len(deliveries) == 0 {
		return uiprotocol.BoardDelivery{}, false
	}
	if spec := q.Score; spec != nil && spec.DeliveryID != "" {
		if d, ok := findVal(deliveries, func(d uiprotocol.BoardDelivery) bool {
			return d.ID == spec.DeliveryID && (spec.DeliveryVersion == 0 || d.Version == spec.DeliveryVersion)
		}); ok {
			return d, true
		}
	}
	return deliveries[len(deliveries)-1], true
}

func (q *boardQAState) optionCount() int { return qaOptionCount(q.question) }

func qaOptionCount(q uiprotocol.BoardQuestion) int {
	if q.AllowCustom {
		return len(q.Options) + 1
	}
	return len(q.Options)
}

func qaKindDisplayLabel(q uiprotocol.BoardQuestion) string {
	if label := strings.TrimSpace(q.KindLabel); label != "" {
		return SafeText(label)
	}
	switch strings.ToLower(strings.TrimSpace(q.Kind)) {
	case "single":
		return "单选"
	case "multi":
		return "多选"
	case "text":
		return "自填"
	case "score":
		return "评分"
	case "secret":
		return "凭据"
	default:
		return SafeText(q.Kind)
	}
}

// qaSanitizeSingleLinePaste 清理单行问答输入中的控制序列与换行符，绝不透出控制转义。
func qaSanitizeSingleLinePaste(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return SafeText(s)
}

func qaClearExclusiveOptions(q uiprotocol.BoardQuestion, selected map[string]bool) {
	for _, opt := range q.Options {
		if opt.Exclusive {
			delete(selected, opt.ID)
		}
	}
}

// qaToggleMultiOption 处理多选题的勾选/取消、互斥选项与自定义项切换；供看板与对话问答共用。
func qaToggleMultiOption(q uiprotocol.BoardQuestion, cursor int, selected map[string]bool, useCustom *bool) (focusCustom bool, setFocus bool) {
	if q.AllowCustom && cursor == len(q.Options) {
		*useCustom = !*useCustom
		if *useCustom {
			qaClearExclusiveOptions(q, selected)
		}
		return *useCustom, true
	}
	opt, ok := atVal(q.Options, cursor)
	if !ok {
		return false, false
	}
	if selected[opt.ID] {
		delete(selected, opt.ID)
		return false, false
	}
	if opt.Exclusive {
		for k := range selected {
			delete(selected, k)
		}
		selected[opt.ID] = true
		*useCustom = false
		return false, true
	}
	qaClearExclusiveOptions(q, selected)
	selected[opt.ID] = true
	return false, false
}

// qaValidateSingleChoice 校验单选题的选项或自定义输入；供看板与对话问答共用。
func qaValidateSingleChoice(q uiprotocol.BoardQuestion, cursor int, customText string) (ids []string, useCustom bool, text string, focusCustom bool, errMsg string) {
	if q.AllowCustom && cursor == len(q.Options) {
		if msg := validateQAText(strings.TrimSpace(customText), false, q.MinLength, q.MaxLength); msg != "" {
			return nil, false, "", true, msg
		}
		return nil, true, customText, false, ""
	}
	opt, ok := atVal(q.Options, cursor)
	if !ok {
		return nil, false, "", false, "请选择一个有效候选项。"
	}
	return []string{opt.ID}, false, "", false, ""
}

// qaValidateMultiChoice 校验多选题的已选集合、去重顺序、互斥约束、数量上下限与自定义文本；供看板与对话问答共用。
func qaValidateMultiChoice(q uiprotocol.BoardQuestion, selected map[string]bool, useCustom bool, customText string) (ids []string, text string, focusCustom bool, errMsg string) {
	ids = make([]string, 0, len(selected))
	seen := make(map[string]bool, len(selected))
	hasExclusive := false
	for _, opt := range q.Options {
		if !selected[opt.ID] || seen[opt.ID] {
			continue
		}
		seen[opt.ID] = true
		ids = append(ids, opt.ID)
		hasExclusive = hasExclusive || opt.Exclusive
	}
	total := len(ids)
	if useCustom {
		if !q.AllowCustom {
			return nil, "", false, "该问题不允许自定义输入。"
		}
		if msg := validateQAText(strings.TrimSpace(customText), false, q.MinLength, q.MaxLength); msg != "" {
			return nil, "", true, msg
		}
		text = customText
		total++
	}
	if hasExclusive && total > 1 {
		return nil, "", false, "互斥选项不能与其他选项或自定义输入同时选择。"
	}
	minSel := q.MinSelect
	if minSel == 0 && !q.AllowEmpty {
		minSel = 1
	}
	if total < minSel {
		return nil, "", false, fmt.Sprintf("至少需要选择 %d 项（空格勾选，Enter 提交）。", minSel)
	}
	if q.MaxSelect > 0 && total > q.MaxSelect {
		return nil, "", false, fmt.Sprintf("最多只能选择 %d 项，当前已选 %d 项。", q.MaxSelect, total)
	}
	return ids, text, false, ""
}

func (m *model) openBoardQuestion() tea.Cmd {
	g, ok := m.requireBoardGoal("按 a 打开待答问题")
	if !ok {
		return nil
	}
	if g.PendingQuestion == nil {
		m.board.notice = "当前选中目标没有待答问题。"
		return nil
	}
	q := *g.PendingQuestion
	qa := boardQAState{
		goalID: g.ID, goalRev: g.Revision, question: q, selected: map[string]bool{},
		textInput:    newBoardInput("输入答复内容", max(q.MaxLength, 400)),
		secretInput:  newSecretQAInput(),
		scoreInput:   newScoreQAInput(q.Score),
		commentInput: newCommentQAInput(),
	}
	m.board.qa, m.board.screen = qa, boardScreenQuestion
	if in := m.activeBoardQAInput(); in != nil {
		in.Focus()
	}
	switch {
	case isSecretDeliveryUncertain(q):
		m.board.notice = "凭据交付未确认（已禁止重发）：请先向接收方核对状态；按 Ctrl+R 只读刷新，核实后按 Ctrl+X 安全结束本题，Esc 返回看板。"
		return nil
	case strings.EqualFold(strings.TrimSpace(q.Kind), "secret"):
		m.board.notice = "正在答复：凭据问题（遮蔽输入，Enter 提交 · Ctrl+X 取消输入 · Esc 返回并清空草稿，不暂存）"
	default:
		m.board.notice = "正在答复：" + SafeText(q.KindLabel) + "问题（Esc 暂存返回看板，不提交；PgUp/PgDn 滚动交付物参考）"
	}
	return textinput.Blink
}

func scorePlaceholder(spec *uiprotocol.BoardScoreSpec) string {
	if spec == nil {
		return "输入分值"
	}
	step := spec.Step
	if step <= 0 {
		step = 1
	}
	return fmt.Sprintf("输入 %g–%g（步长 %g）", spec.Min, spec.Max, step)
}

func (m *model) activeBoardQAInput() *textinput.Model {
	qa := &m.board.qa
	switch qa.question.Kind {
	case "text":
		return &qa.textInput
	case "secret":
		if isSecretDeliveryUncertain(qa.question) {
			return nil
		}
		return &qa.secretInput
	case "score":
		if qa.focus == 1 {
			return &qa.commentInput
		}
		return &qa.scoreInput
	case "single", "multi":
		if qa.focus == 1 && qa.question.AllowCustom {
			return &qa.textInput
		}
	}
	return nil
}

func (m *model) handleBoardQAPaste(msg tea.PasteMsg) tea.Cmd {
	if in := m.activeBoardQAInput(); in != nil {
		var cmd tea.Cmd
		*in, cmd = in.Update(msg)
		return cmd
	}
	return nil
}

func (m *model) handleBoardQAKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	qa := &m.board.qa
	if m.board.applying {
		m.board.notice = "正在提交答复，请等待后台回执，不会重复发送。"
		return m, nil
	}
	switch msg.String() {
	case "esc":
		wasUncertain := isSecretDeliveryUncertain(qa.question)
		wasSecret := strings.EqualFold(strings.TrimSpace(qa.question.Kind), "secret")
		qa.clearSensitive()
		qa.blur()
		m.board.screen = boardScreenMain
		switch {
		case wasUncertain:
			m.board.notice = "已返回看板（凭据交付仍未确认，未重发、未自动核准）；按 a 查看核对或安全结束，按 Ctrl+R 刷新。"
		case wasSecret:
			m.board.notice = "已返回看板并清空凭据草稿，未提交；随时可按 a 重新输入，按 Enter 查看详情与交付物。"
		default:
			m.board.notice = "已关闭待答页面，未提交；随时可按 a 重新打开，按 Enter 查看详情与交付物。"
		}
		return m, nil
	case "ctrl+r":
		qa.clearSensitive()
		m.board.notice = "正在只读刷新看板以核对当前待答状态（不重发）…"
		return m, m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0)
	case "pgup":
		qa.refScroll = max(qa.refScroll-max(m.listHeight()-4, 1), 0)
		return m, nil
	case "pgdown":
		qa.refScroll += max(m.listHeight()-4, 1)
		return m, nil
	case "ctrl+x":
		return m, m.cancelCurrentBoardQuestion()
	}
	if isSecretDeliveryUncertain(qa.question) {
		qa.clearSensitive()
		m.board.notice = "凭据交付未确认，已禁止再次填写或重发；请先向接收方核对，按 Ctrl+R 只读刷新，或按 Ctrl+X 安全结束本题。"
		return m, nil
	}
	switch qa.question.Kind {
	case "single", "multi":
		return m.handleBoardChoiceKey(msg, qa.question.Kind == "multi")
	case "text", "secret":
		return m.handleBoardLineQAKey(msg, qa.question.Kind == "secret")
	case "score":
		return m.handleBoardScoreKey(msg)
	}
	m.board.notice = "不支持的问题类型：" + SafeText(qa.question.Kind)
	return m, nil
}

func (m *model) cancelCurrentBoardQuestion() tea.Cmd {
	qa := &m.board.qa
	qa.clearSensitive()
	qa.blur()
	args, isSecret := qaBuildCancelArgs(qa.goalID, qa.goalRev, qa.question, "用户在看板取消待答问题")
	if isSecret && isSecretDeliveryUncertain(qa.question) {
		summary := []string{
			fmt.Sprintf("目标：%s（修订 %d）", SafeText(qa.goalID), qa.goalRev),
			fmt.Sprintf("问题：%s（凭据 · 交付未确认）", SafeText(qa.question.ID)),
			"提示：" + SafeText(qa.question.Prompt),
		}
		if qa.question.Secret != nil {
			line := fmt.Sprintf("接收服务：%s（%s）", SafeText(qa.question.Secret.ReceiverService), SafeText(qa.question.Secret.Kind))
			if qa.question.Secret.DeliveryID != "" {
				line += " · 交付号 " + SafeText(qa.question.Secret.DeliveryID)
			}
			summary = append(summary, line)
		}
		summary = append(summary,
			"说明：安全结束会把本题归档为“交付未确认结束”（绝不越权标为已交付），解除阻塞后可由接收方另行发起新提问。",
		)
		m.openBoardConfirm(boardConfirmSpec{
			title:    "确认安全结束未确认的凭据提问",
			summary:  summary,
			args:     args,
			backTo:   boardScreenQuestion,
			isSecret: true,
		}, "")
		return nil
	}
	if isSecret {
		return m.startBoardApply(args, true)
	}
	m.openBoardConfirm(boardConfirmSpec{
		title: "确认取消待答问题",
		summary: []string{
			fmt.Sprintf("目标：%s（修订 %d）", SafeText(qa.goalID), qa.goalRev),
			fmt.Sprintf("问题：%s（%s）", SafeText(qa.question.ID), SafeText(qa.question.KindLabel)),
			"提示：" + SafeText(qa.question.Prompt),
		},
		args:   args,
		backTo: boardScreenQuestion,
	}, "")
	return nil
}

func (m *model) setQACustomFocus(on bool) {
	qa := &m.board.qa
	if on {
		qa.focus = 1
		qa.textInput.Focus()
	} else {
		qa.focus = 0
		qa.textInput.Blur()
	}
}

func (m *model) moveQAOption(delta int, multi bool) {
	qa := &m.board.qa
	total := qa.optionCount()
	if total <= 0 {
		return
	}
	qa.optCursor = clampInt(qa.optCursor+delta, 0, total-1)
	if !multi && qa.question.AllowCustom && qa.optCursor == len(qa.question.Options) {
		m.setQACustomFocus(true)
	} else if !multi || (qa.focus == 1 && qa.optCursor != len(qa.question.Options)) {
		m.setQACustomFocus(false)
	}
}

// handleBoardChoiceKey 共用处理单选与多选问题的方向移动、自定义输入框切换与提交。
func (m *model) handleBoardChoiceKey(msg tea.KeyPressMsg, multi bool) (tea.Model, tea.Cmd) {
	qa, key := &m.board.qa, msg.String()
	switch key {
	case "up", "down":
		m.moveQAOption(stepDir(key == "up"), multi)
		return m, nil
	case "tab":
		if qa.question.AllowCustom && (multi || qa.optCursor == len(qa.question.Options)) {
			if qa.focus == 1 {
				m.setQACustomFocus(false)
			} else {
				qa.optCursor = len(qa.question.Options)
				if multi {
					qa.useCustom = true
					qa.clearExclusiveOptions()
				}
				m.setQACustomFocus(true)
			}
		}
		return m, textinput.Blink
	case "space", " ":
		if multi && qa.focus == 0 {
			m.toggleMultiOption()
			return m, nil
		}
	case "enter":
		if multi {
			return m, m.submitBoardMulti()
		}
		return m, m.submitBoardSingle()
	}
	if qa.focus == 1 && qa.question.AllowCustom {
		var cmd tea.Cmd
		qa.textInput, cmd = qa.textInput.Update(msg)
		return m, cmd
	}
	if key == "k" || key == "j" {
		m.moveQAOption(stepDir(key == "k"), multi)
	}
	return m, nil
}

func (m *model) submitBoardSingle() tea.Cmd {
	qa := &m.board.qa
	args, focusCustom, errMsg := qaBuildSingleArgs(qa.goalID, qa.goalRev, qa.question, qa.optCursor, qa.textInput.Value())
	if errMsg != "" {
		m.board.notice = errMsg
		if focusCustom {
			m.setQACustomFocus(true)
		}
		return nil
	}
	return m.startBoardApply(args, false)
}

func (m *model) toggleMultiOption() {
	qa := &m.board.qa
	if focusCustom, setFocus := qaToggleMultiOption(qa.question, qa.optCursor, qa.selected, &qa.useCustom); setFocus {
		m.setQACustomFocus(focusCustom)
	}
}

func (qa *boardQAState) clearExclusiveOptions() {
	qaClearExclusiveOptions(qa.question, qa.selected)
}

func (m *model) submitBoardMulti() tea.Cmd {
	qa := &m.board.qa
	args, focusCustom, errMsg := qaBuildMultiArgs(qa.goalID, qa.goalRev, qa.question, qa.selected, qa.useCustom, qa.textInput.Value())
	if errMsg != "" {
		m.board.notice = errMsg
		if focusCustom {
			m.setQACustomFocus(true)
		}
		return nil
	}
	return m.startBoardApply(args, false)
}

func (m *model) handleBoardLineQAKey(msg tea.KeyPressMsg, secret bool) (tea.Model, tea.Cmd) {
	qa := &m.board.qa
	in := &qa.textInput
	if secret {
		in = &qa.secretInput
	}
	if msg.String() == "enter" {
		val := in.Value()
		if secret {
			args, errMsg := qaBuildSecretArgs(qa.goalID, qa.goalRev, qa.question, val)
			if errMsg != "" {
				m.board.notice = errMsg
				return m, nil
			}
			// 立即清空本地输入缓存，仅通过本次内存调用直传后台。
			in.SetValue("")
			return m, m.startBoardApply(args, true)
		}
		args, errMsg := qaBuildTextArgs(qa.goalID, qa.goalRev, qa.question, val)
		if errMsg != "" {
			m.board.notice = errMsg
			return m, nil
		}
		return m, m.startBoardApply(args, false)
	}
	var cmd tea.Cmd
	*in, cmd = in.Update(msg)
	return m, cmd
}

func (m *model) handleBoardScoreKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	qa := &m.board.qa
	focusScore := func(f int) {
		qa.focus = f
		if f == 1 {
			qa.scoreInput.Blur()
			qa.commentInput.Focus()
		} else {
			qa.commentInput.Blur()
			qa.scoreInput.Focus()
		}
	}
	switch msg.String() {
	case "tab", "shift+tab":
		focusScore(1 - qa.focus)
		return m, textinput.Blink
	case "ctrl+k":
		args, _, errMsg := qaBuildScoreArgs(qa.goalID, qa.goalRev, qa.question, "", qa.commentInput.Value(), true)
		if errMsg != "" {
			m.board.notice = errMsg
			return m, nil
		}
		return m, m.startBoardApply(args, false)
	case "enter":
		args, focusField, errMsg := qaBuildScoreArgs(qa.goalID, qa.goalRev, qa.question, qa.scoreInput.Value(), qa.commentInput.Value(), false)
		if errMsg != "" {
			m.board.notice = errMsg
			focusScore(focusField)
			return m, nil
		}
		return m, m.startBoardApply(args, false)
	}
	in := m.activeBoardQAInput()
	var cmd tea.Cmd
	*in, cmd = in.Update(msg)
	return m, cmd
}

func validateQAText(val string, allowEmpty bool, minLen, maxLen int) string {
	if strings.TrimSpace(val) == "" && !allowEmpty {
		return "输入不能为空。"
	}
	n := utf8.RuneCountInString(val)
	if minLen > 0 && n < minLen {
		return fmt.Sprintf("至少需要输入 %d 个字符（当前 %d）。", minLen, n)
	}
	if maxLen > 0 && n > maxLen {
		return fmt.Sprintf("最多允许输入 %d 个字符（当前 %d）。", maxLen, n)
	}
	return ""
}

func validateQAScore(spec *uiprotocol.BoardScoreSpec, val float64) string {
	if spec == nil {
		return ""
	}
	if val < spec.Min-1e-9 || val > spec.Max+1e-9 {
		return fmt.Sprintf("评分超出范围：必须在 %g 到 %g 之间。", spec.Min, spec.Max)
	}
	if spec.Step > 0 {
		steps := (val - spec.Min) / spec.Step
		if math.Abs(steps-math.Round(steps)) > 1e-6 {
			return fmt.Sprintf("评分不符合步长要求：步长为 %g。", spec.Step)
		}
	}
	return ""
}

// boardQADelivery 查找与当前待答问题对应的交付物，优先按评分题绑定的版本精确匹配，
// 未绑定时返回该目标最新交付物，确保评分或追问旁能直接读到草稿与来源。
func (m *model) boardQADelivery() (uiprotocol.BoardDelivery, bool) {
	g, ok := m.boardGoalByID(m.board.qa.goalID)
	if !ok {
		return uiprotocol.BoardDelivery{}, false
	}
	return qaFindDeliveryForQuestion(g.Deliveries, m.board.qa.question)
}
