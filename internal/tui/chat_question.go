package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// chatQuestionSource 区分对话内待答问题的来源阶段。
// 本单元实现草稿期（chatQuestionSourceDraft）；后续已有目标阶段接入可扩展 chatQuestionSourceGoal。
type chatQuestionSource int

const (
	chatQuestionSourceNone chatQuestionSource = iota
	chatQuestionSourceDraft
	// chatQuestionSourceGoal 预留给后续已有目标阶段接入（按 goal_id/goal_revision/question_id/command_id 一次消费）。
	chatQuestionSourceGoal
)

// chatQuestionContext 绑定待答问题归属的会话与目标身份；任一归属变化都必须丢弃旧待答及旧回执。
type chatQuestionContext struct {
	convGen    int
	convRef    string
	agentRef   string
	taskID     string
	goalRunID  int
	instanceID string
	goalID     string
	goalRev    uint64
}

func (a chatQuestionContext) sameOwner(b chatQuestionContext) bool {
	return a.convGen == b.convGen && a.convRef == b.convRef &&
		a.taskID == b.taskID && a.goalRunID == b.goalRunID &&
		a.instanceID == b.instanceID && a.goalID == b.goalID
}

func (a chatQuestionContext) matches(b chatQuestionContext) bool {
	return a.sameOwner(b) && a.goalRev == b.goalRev
}

// chatQuestionState 保存当前对话唯一待答问题的独立交互状态，与普通草稿 m.chat.input 严格隔离。
// 同时承载草稿期三题型（chatQuestionSourceDraft）与已绑定正式目标五题型（chatQuestionSourceGoal），
// 复用 board_qa 的校验、安全输入框与提交构造器，并在同步与提交通道处按 source 分派。
type chatQuestionState struct {
	source   chatQuestionSource
	ctx      chatQuestionContext
	question uiprotocol.BoardQuestion
	delivery *uiprotocol.BoardDelivery // 正式目标评分或追问对应的交付物参考（只读投影）
	focused  bool                      // true=独立答题控件接管按键；false=暂收起回普通草稿（普通输入仅排队）

	optCursor    int
	selected     map[string]bool
	useCustom    bool
	customAuto   bool // Tab 切入多选自定义框时自动勾选；若留空退出则自动撤销
	focus        int  // 0=选项列表/分值框，1=自定义输入框（single/multi）或评语框（score）
	customInput  textinput.Model
	textInput    chatInput       // 自填题型专用多行编辑器，保留多行原文与 Tab
	secretInput  textinput.Model // 凭据题专用遮蔽输入框（仅正式目标受信路径使用，随时清零）
	scoreInput   textinput.Model // 评分题分值输入框（仅正式目标使用）
	commentInput textinput.Model // 评分题可选评语输入框（仅正式目标使用）
	scroll       int
	refScroll    int

	submitting     bool
	uncertain      bool
	resuming       bool
	submitCmdID    string
	submitCancel   bool
	submitIsSecret bool
	submitGen      int
	submitStop     context.CancelFunc
	resumeGen      int
	resumeStop     context.CancelFunc
	pendingArgs    *uiprotocol.ChatSendArgs
	budgetQuote    *uiprotocol.BudgetQuote
	lastErr        string
	rejectedNote   string
}

type chatQuestionMsg struct {
	gen         int
	ctx         chatQuestionContext
	questionID  string
	questionRev uint64
	cmdID       string
	cancel      bool
	out         uiprotocol.ChatOut
	err         error
}

func (q *chatQuestionState) active() bool {
	return q.source != chatQuestionSourceNone && q.question.ID != ""
}

func (q *chatQuestionState) blurInputs() {
	q.customInput.Blur()
	q.textInput.Blur()
	q.secretInput.Blur()
	q.scoreInput.Blur()
	q.commentInput.Blur()
}

// clearSensitive 立即清零凭据输入框，绝不在切页、收起、出错、切换目标或退出后残留明文。
func (q *chatQuestionState) clearSensitive() {
	q.secretInput.SetValue("")
	q.secretInput.Blur()
}

func (m *model) currentChatGoalRunGen() int {
	if m.chat.goal.run == nil {
		return 0
	}
	return m.chat.goal.run.runGen
}

func (m *model) currentChatQuestionContext() chatQuestionContext {
	return chatQuestionContext{
		convGen:    m.chat.convGen,
		convRef:    m.chat.ref,
		agentRef:   m.chatBoundAgentRef(),
		taskID:     m.tasks.taskID,
		goalRunID:  m.currentChatGoalRunGen(),
		instanceID: m.currentChatGoalInstanceID(),
		goalID:     m.currentChatGoalID(),
		goalRev:    m.currentChatGoalRevision(),
	}
}

func (m *model) chatQuestionPending() bool {
	m.syncChatQuestionContext()
	return m.chat.question.active()
}

func (m *model) chatQuestionFocused() bool {
	m.syncChatQuestionContext()
	return m.chat.question.active() && m.chat.question.focused
}

// chatQuestionBlocksQueue 判断当前是否存在待答、提交中、结果不明或恢复原步骤中，需要暂停普通消息派发。
func (m *model) chatQuestionBlocksQueue() bool {
	m.syncChatQuestionContext()
	q := &m.chat.question
	return q.active() || q.submitting || q.uncertain || q.resuming
}

// chatQuestionViewActive 仅在无高优先级模态页（帮助、预算确认、审批弹窗、队列管理）时展示独立答题视图。
func (m *model) chatQuestionViewActive() bool {
	c := &m.chat
	return m.chatQuestionFocused() && !c.help && c.approval == nil && c.goal.permModal == nil && !c.queue.open
}

func (m *model) cancelChatQuestion() {
	q := &m.chat.question
	q.clearSensitive()
	cancelSlot(&q.submitStop)
	q.submitGen++
	q.submitting = false
	cancelSlot(&q.resumeStop)
	q.resumeGen++
	q.resuming = false
}

// resetChatQuestion 彻底清空当前待答状态、凭据输入与在途请求并递增代次，使所有旧回执失效，同时保留普通草稿。
func (m *model) resetChatQuestion() {
	q := &m.chat.question
	q.clearSensitive()
	cancelSlot(&q.submitStop)
	cancelSlot(&q.resumeStop)
	gen := q.submitGen + 1
	resumeGen := q.resumeGen + 1
	q.blurInputs()
	*q = chatQuestionState{submitGen: gen, resumeGen: resumeGen}
	m.restoreChatInputFocusIfIdle()
}

func (m *model) restoreChatInputFocusIfIdle() {
	c := &m.chat
	if m.mode == modeChat && !c.question.focused {
		c.input.Focus()
	}
}

// syncChatQuestionContext 检测对话或目标归属上下文是否切换；若切换立即丢弃旧待答、清零凭据并作废旧回执。
func (m *model) syncChatQuestionContext() bool {
	q := &m.chat.question
	if !q.active() && !q.submitting && !q.uncertain && !q.resuming && q.rejectedNote == "" {
		return false
	}
	cur := m.currentChatQuestionContext()
	if q.ctx.sameOwner(cur) {
		return false
	}
	hadActive := q.active() || q.submitting || q.uncertain || q.resuming
	m.resetChatQuestion()
	if hadActive {
		if len(m.chat.queue.items) > 0 {
			m.chat.queue.pause("会话或目标上下文已切换，待发队列已暂停（不会跨上下文发送）；按 F6 处理。")
		}
		m.chat.notice = "会话或目标上下文已切换，原待答问题已丢弃，当前草稿已保留。"
	}
	return true
}

func cloneBoardQuestion(src *uiprotocol.BoardQuestion) uiprotocol.BoardQuestion {
	if src == nil {
		return uiprotocol.BoardQuestion{}
	}
	cp := *src
	if len(src.Options) > 0 {
		cp.Options = append([]uiprotocol.BoardOption(nil), src.Options...)
	}
	if src.Score != nil {
		sc := *src.Score
		if len(src.Score.Labels) > 0 {
			sc.Labels = make(map[string]string, len(src.Score.Labels))
			for k, v := range src.Score.Labels {
				sc.Labels[k] = v
			}
		}
		cp.Score = &sc
	}
	if src.Secret != nil {
		sec := *src.Secret
		cp.Secret = &sec
	}
	if src.ExpiresAt != nil {
		t := *src.ExpiresAt
		cp.ExpiresAt = &t
	}
	return cp
}

// validateDraftQuestion 严格校验来自模型的草稿待答问题：
// 仅接受单选、多选、自填；硬拒绝凭据、评分、目标字段混入、重复/缺失选项与未知题型。
func validateDraftQuestion(q *uiprotocol.BoardQuestion, now time.Time) (terminalStatus string, rejectReason string, ok bool) {
	if q == nil {
		return "", "", false
	}
	kind := strings.ToLower(strings.TrimSpace(q.Kind))
	// 最高优先级拦截：凭据与评分绝不允许从模型草稿路径提交或展示输入框，防止凭据泄露与伪评分。
	if kind == "secret" || q.Secret != nil {
		return "", "已拒绝非法草稿提问：模型草稿阶段禁止索取凭据或密钥，未提交且不泄露。", false
	}
	if kind == "score" || q.Score != nil {
		return "", "已拒绝非法草稿提问：模型草稿阶段禁止发起评分题，评分仅限受信交付流程。", false
	}
	if strings.TrimSpace(q.GoalID) != "" || q.GoalRevision != 0 {
		return "", "已拒绝非法草稿提问：草稿提问不得携带目标编号或目标修订。", false
	}
	if status := strings.ToLower(strings.TrimSpace(q.Status)); status != "" && status != "pending" {
		return status, "", false
	}
	if q.ExpiresAt != nil && !q.ExpiresAt.IsZero() && !q.ExpiresAt.After(now) {
		return "expired", "", false
	}
	if kind != "single" && kind != "multi" && kind != "text" {
		return "", fmt.Sprintf("已拒绝不支持的草稿题型（%s）：仅限单选、多选或自填，不得伪装为审批或授权。",
			SafeText(firstNonEmpty(q.Kind, "未知"))), false
	}
	if strings.TrimSpace(q.ID) == "" || q.QuestionRevision == 0 {
		return "", "已拒绝非法草稿提问：缺少有效的问题编号或修订号。", false
	}
	if strings.TrimSpace(SafeText(q.Prompt)) == "" {
		return "", "已拒绝非法草稿提问：缺少问题说明。", false
	}
	if q.MinLength < 0 || q.MaxLength < 0 || (q.MaxLength > 0 && q.MinLength > q.MaxLength) {
		return "", "已拒绝非法草稿提问：输入长度范围无效。", false
	}
	if q.MinSelect < 0 || q.MaxSelect < 0 || (q.MaxSelect > 0 && q.MinSelect > q.MaxSelect) {
		return "", "已拒绝非法草稿提问：选项数量范围无效。", false
	}
	if kind == "single" || kind == "multi" {
		if len(q.Options) == 0 {
			return "", "已拒绝非法草稿提问：选择题缺少候选项。", false
		}
		seen := make(map[string]struct{}, len(q.Options))
		for _, opt := range q.Options {
			id := strings.TrimSpace(opt.ID)
			if id == "" || strings.TrimSpace(SafeText(opt.Label)) == "" {
				return "", "已拒绝非法草稿提问：存在空选项编号或空选项名称。", false
			}
			if _, dup := seen[id]; dup {
				return "", fmt.Sprintf("已拒绝非法草稿提问：存在重复选项编号 %s。", SafeText(id)), false
			}
			seen[id] = struct{}{}
		}
		if kind == "multi" {
			maxAvail := len(q.Options)
			if q.AllowCustom {
				maxAvail++
			}
			if q.MinSelect > maxAvail {
				return "", "已拒绝非法草稿提问：最少选择数超过可选项总数。", false
			}
		}
	}
	return "", "", true
}

func draftQuestionTerminalNotice(status string) string {
	switch status {
	case "expired":
		return "原待答问题已过期，已清除本地待答；草稿已保留。"
	case "superseded":
		return "原待答问题已被新问题替代，已清除本地待答；草稿已保留。"
	case "canceled", "cancelled":
		return "原待答问题已取消，已清除本地待答；草稿已保留。"
	case "answered":
		return "原待答问题已由另一端回答，已清除本地待答；草稿已保留。"
	default:
		return fmt.Sprintf("原待答问题已失效（状态：%s），已清除本地待答；草稿已保留。", SafeText(status))
	}
}

// loadChatQuestion 装载一个经过校验的待答问题到独立控件，绝不修改普通草稿 m.chat.input。
func (m *model) loadChatQuestion(source chatQuestionSource, ctx chatQuestionContext, raw uiprotocol.BoardQuestion) {
	q := &m.chat.question
	q.clearSensitive()
	cancelSlot(&q.submitStop)
	cancelSlot(&q.resumeStop)
	gen := q.submitGen + 1
	resumeGen := q.resumeGen + 1
	q.blurInputs()

	normalized := cloneBoardQuestion(&raw)
	normalized.Kind = strings.ToLower(strings.TrimSpace(normalized.Kind))
	customLimit := max(normalized.MaxLength, 400)
	customIn := newBoardInput("自定义或补充说明（Enter 提交，Tab 切换）", customLimit)
	textIn := newChatInput()
	textIn.Placeholder = "输入答复内容（Enter 提交，Ctrl+J 换行）"
	textIn.MaxHeight = 4
	textIn.SetValue("")

	*q = chatQuestionState{
		source:       source,
		ctx:          ctx,
		question:     normalized,
		focused:      true,
		selected:     map[string]bool{},
		customInput:  customIn,
		textInput:    textIn,
		secretInput:  newSecretQAInput(),
		scoreInput:   newScoreQAInput(normalized.Score),
		commentInput: newCommentQAInput(),
		submitGen:    gen,
		resumeGen:    resumeGen,
	}
	if isSecretDeliveryUncertain(normalized) {
		q.uncertain = true
		q.lastErr = "凭据交付未确认（已禁止重发）：请先向接收方核对状态；按 Ctrl+R 只读刷新，核实后按 Ctrl+X 安全结束本题。"
	} else {
		switch normalized.Kind {
		case "text":
			q.textInput.Focus()
		case "score":
			q.scoreInput.Focus()
		case "secret":
			q.secretInput.Focus()
		}
	}
	m.chat.input.Blur()
	if m.chat.menu.active {
		m.closeChatMenu("")
	}
	m.exitChatOutputFocus()
}

// syncDraftQuestionFromSnapshot 根据后台 ChatOut 快照同步草稿期待答状态。
// 返回 active 表示当前快照存在待答或非法草稿阻断（需阻止自动出队），notice 为需展示的状态提示。
func (m *model) syncDraftQuestionFromSnapshot(out uiprotocol.ChatOut) (bool, string) {
	c := &m.chat
	q := &c.question
	m.syncChatQuestionContext()
	if q.source == chatQuestionSourceGoal && (q.active() || q.submitting || q.uncertain || q.resuming || q.rejectedNote != "") {
		// 正式目标待答与草稿待答严格互斥：不覆盖正式目标待答。
		return q.active() || q.submitting || q.uncertain || q.resuming || q.rejectedNote != "", ""
	}

	switch out.Stage {
	case "starting", "responding":
		// 后台已开始处理后续回复（例如已受理答复），释放草稿待答控件并保留普通草稿。
		if q.active() || q.uncertain || q.rejectedNote != "" {
			m.resetChatQuestion()
			m.maybeLoadPendingGoalQuestion()
		}
		return q.active() || q.submitting || q.uncertain || q.resuming, ""
	case "closed":
		if q.active() || q.uncertain || q.rejectedNote != "" {
			m.resetChatQuestion()
		}
		return false, ""
	case "cancelled":
		if out.DraftQuestion == nil && (q.active() || q.uncertain || q.rejectedNote != "") {
			m.resetChatQuestion()
			m.maybeLoadPendingGoalQuestion()
		}
		return q.active() || q.submitting || q.uncertain || q.resuming, ""
	case "failed":
		if out.DraftQuestion == nil && q.active() && !q.uncertain {
			m.resetChatQuestion()
			m.maybeLoadPendingGoalQuestion()
		}
		return q.active() || q.uncertain || q.resuming, ""
	case "idle":
		if out.DraftQuestion == nil {
			wasUncertain := q.uncertain
			wasActive := q.active()
			wasRejected := q.rejectedNote != ""
			if wasActive || wasUncertain || wasRejected {
				m.resetChatQuestion()
				m.maybeLoadPendingGoalQuestion()
				if q.source == chatQuestionSourceGoal && q.active() {
					return true, m.chatQuestionActiveNotice()
				}
			}
			if wasUncertain {
				return false, "已核对：原待答问题已处理完成，未重复提交；草稿已保留。"
			}
			if wasActive {
				return false, "原待答问题已结束（可能已回答或取消），已返回原对话；草稿已保留。"
			}
			return false, ""
		}

		terminal, rejectReason, ok := validateDraftQuestion(out.DraftQuestion, time.Now())
		if !ok {
			if terminal != "" {
				m.resetChatQuestion()
				m.maybeLoadPendingGoalQuestion()
				return q.active() || q.submitting || q.uncertain || q.resuming, draftQuestionTerminalNotice(terminal)
			}
			// 非法草稿提问（含凭据/评分/伪审批/非法结构）：硬拒绝，绝不渲染输入框或提交，并暂停队列。
			m.resetChatQuestion()
			q.ctx = m.currentChatQuestionContext()
			q.rejectedNote = rejectReason
			if len(c.queue.items) > 0 {
				c.queue.pause("收到非法草稿提问，待发队列已暂停；核对后按 F6 处理。")
			}
			return true, rejectReason
		}

		q.rejectedNote = ""
		curCtx := m.currentChatQuestionContext()
		dq := out.DraftQuestion
		sameQuestion := q.active() && q.source == chatQuestionSourceDraft &&
			q.ctx.sameOwner(curCtx) && q.question.ID == dq.ID &&
			q.question.QuestionRevision == dq.QuestionRevision

		if sameQuestion {
			if q.uncertain {
				if q.submitCmdID != "" && out.LastCommandID == q.submitCmdID {
					notice := fmt.Sprintf("已核对：后台已记录命令 %s，但问题尚未关闭，暂不重发；请稍后按 Ctrl+R 再核对。", SafeText(q.submitCmdID))
					return true, notice
				}
				q.uncertain = false
				q.submitCmdID = ""
				q.pendingArgs = nil
				q.budgetQuote = nil
				q.lastErr = ""
				notice := "已核对：该待答问题仍等待回答，已保留当前选择；确认后按 Enter 提交或 Ctrl+X 取消。"
				return true, notice
			}
			// 同一题同修订静默刷新：保留用户已选选项、补充输入及焦点状态。
			q.question.Prompt = dq.Prompt
			q.question.Purpose = dq.Purpose
			q.question.KindLabel = dq.KindLabel
			q.question.ExpiresAt = cloneBoardQuestion(dq).ExpiresAt
			return true, m.chatQuestionActiveNotice()
		}

		// 载入新的合法草稿待答问题（或修订递增后的新版本）。
		c.workOfferID = ""
		wasActive := q.active()
		m.loadChatQuestion(chatQuestionSourceDraft, curCtx, *dq)
		notice := m.chatQuestionActiveNotice()
		if wasActive {
			notice = "待答问题已更新：" + notice
		}
		return true, notice
	}
	return false, ""
}

func (m *model) chatQuestionActiveNotice() string {
	q := &m.chat.question
	if q.rejectedNote != "" {
		return q.rejectedNote
	}
	if q.resuming {
		return "答复已保存，正在按原目标恢复业务步骤（未另开目标，请稍候）…"
	}
	if !q.active() {
		return ""
	}
	if q.budgetQuote != nil {
		return "答复发送前需确认参考金额：Y 继续提交答复  N/Esc 返回待答（草稿与已选内容已保留）。"
	}
	if q.submitting {
		if q.submitIsSecret {
			return "正在通过本机安全路径提交凭据，请等待后台回执，不会重复发送（草稿已保留）。"
		}
		return "正在提交答复，请等待后台回执，不会重复发送（草稿已保留）。"
	}
	if q.uncertain {
		if isSecretDeliveryUncertain(q.question) {
			return "凭据交付未确认（已禁止重发）：请先向接收方核对状态；按 Ctrl+R 只读刷新核对，核实后按 Ctrl+X 安全结束本题（草稿已保留）。"
		}
		return "提交结果未确认，未自动重发；请按 Ctrl+R 只读核对状态（草稿已保留）。"
	}
	if q.lastErr != "" {
		return q.lastErr
	}
	if !q.focused {
		if q.source == chatQuestionSourceGoal {
			return "有目标待答问题（已暂收起）：普通输入仅加入队列不会自动答题；按 F7 / Ctrl+O 回到待答。"
		}
		return "有待答问题（已暂收起）：普通输入仅加入队列不会自动答题；按 F7 / Ctrl+O 回到待答。"
	}
	head := "待答（" + qaKindDisplayLabel(q.question) + "，仅澄清不授权）："
	if q.source == chatQuestionSourceGoal {
		head = fmt.Sprintf("目标待答（%s · 目标 %s r%d，不代替审批）：",
			qaKindDisplayLabel(q.question), goalDisplayID(q.ctx.goalID), q.ctx.goalRev)
	}
	prefix := head
	switch q.question.Kind {
	case "multi":
		prefix += "↑↓ 移动 · 空格勾选 · Enter 提交 · Ctrl+X 取消 · Esc 暂收起"
	case "text":
		prefix += "输入答复 · Ctrl+J 换行 · Enter 提交 · Ctrl+X 取消 · Esc 暂收起"
	case "score":
		if q.question.Score != nil && q.question.Score.AllowSkip {
			prefix += "Tab 切评语 · Enter 提交评分 · Ctrl+K 跳过 · Ctrl+X 取消 · Esc 暂收起"
		} else {
			prefix += "Tab 切评语 · Enter 提交评分 · Ctrl+X 取消 · Esc 暂收起"
		}
	case "secret":
		prefix += "输入凭据（遮蔽直传，不入记录/模型） · Enter 提交 · Ctrl+X 取消 · Esc 暂收起"
	default:
		prefix += "↑↓ 选择 · Enter 提交 · Ctrl+X 取消 · Esc 暂收起"
	}
	if q.question.AllowCustom && (q.question.Kind == "single" || q.question.Kind == "multi") {
		prefix += " · Tab 补充输入"
	}
	if len(m.chat.queue.items) > 0 {
		prefix += fmt.Sprintf(" · 队列已暂停(%d)", len(m.chat.queue.items))
	}
	return prefix
}

// handleChatQuestionModeKey 在 modeChat 键位入口处优先拦截待答面板按键，防止空草稿滚动或普通输入框劫持方向键。
func (m *model) handleChatQuestionModeKey(msg tea.KeyPressMsg) (bool, tea.Model, tea.Cmd) {
	m.syncChatQuestionContext()
	key := msg.String()
	if key == "ctrl+c" {
		return false, m, nil
	}
	m.syncChatApproval()
	c := &m.chat
	if c.help || c.approval != nil || c.goal.permModal != nil || c.queue.open {
		return false, m, nil
	}
	if key == "f7" || key == "ctrl+o" {
		return true, m, m.toggleChatQuestionFocus()
	}
	if !m.chatQuestionFocused() {
		return false, m, nil
	}
	q := &c.question
	switch key {
	case "f1", "ctrl+h", "f2", "f4", "ctrl+l":
		if key == "f2" || key == "f4" {
			q.clearSensitive()
		}
		return false, m, nil
	case "ctrl+p":
		if q.submitting || q.uncertain || q.resuming {
			c.notice = "当前待答正在提交、待核对或恢复步骤，暂不可并发审批（答题不能代替审批）。"
			return true, m, nil
		}
		return false, m, nil
	case "f6", "ctrl+q":
		q.clearSensitive()
		m.toggleChatQueuePanel()
		return true, m, nil
	case "ctrl+n":
		q.clearSensitive()
		m.closeChatMenu("")
		return true, m, m.endChat("已新建对话；输入内容后 Enter 发送。")
	case "ctrl+r":
		_, cmd := m.handleChatQuestionRefresh()
		return true, m, cmd
	}
	next, cmd := m.handleChatQuestionKey(msg)
	return true, next, cmd
}

// handleChatQuestionDispatchKey 供直接调用 handleChatKey/dispatchChatKey 的路径保持与 modeChat 完全一致的行为。
func (m *model) handleChatQuestionDispatchKey(msg tea.KeyPressMsg) (bool, tea.Model, tea.Cmd) {
	m.syncChatQuestionContext()
	key := msg.String()
	if key == "f7" || key == "ctrl+o" {
		return true, m, m.toggleChatQuestionFocus()
	}
	if !m.chatQuestionFocused() {
		return false, m, nil
	}
	q := &m.chat.question
	switch key {
	case "ctrl+h", "f1", "f2", "f4", "ctrl+l", "f6", "ctrl+q", "ctrl+n":
		if key == "f2" || key == "f4" || key == "f6" || key == "ctrl+q" || key == "ctrl+n" {
			q.clearSensitive()
		}
		return false, m, nil
	case "ctrl+p":
		if q.submitting || q.uncertain || q.resuming {
			m.chat.notice = "当前待答正在提交、待核对或恢复步骤，暂不可并发审批（答题不能代替审批）。"
			return true, m, nil
		}
		return false, m, nil
	case "ctrl+r":
		_, cmd := m.handleChatQuestionRefresh()
		return true, m, cmd
	}
	next, cmd := m.handleChatQuestionKey(msg)
	return true, next, cmd
}

func (m *model) toggleChatQuestionFocus() tea.Cmd {
	c := &m.chat
	q := &c.question
	if !q.active() {
		if q.rejectedNote != "" {
			c.notice = q.rejectedNote
		} else {
			c.notice = "当前没有待答问题。"
		}
		return nil
	}
	if q.focused {
		q.focused = false
		q.clearSensitive()
		q.blurInputs()
		c.input.Focus()
		c.notice = m.chatQuestionActiveNotice()
		return textinput.Blink
	}
	if c.approval != nil {
		c.notice = "当前正在等待预算确认，请先完成或取消预算确认后再打开待答。"
		return nil
	}
	if m.hasGoalApprovalBlockingQuestion() {
		c.notice = "当前存在待处理或待核对的审批，请先完成或暂收起审批后再打开待答（答题不能代替审批）。"
		return nil
	}
	q.focused = true
	c.input.Blur()
	if c.menu.active {
		m.closeChatMenu("")
	}
	m.exitChatOutputFocus()
	m.focusChatQuestionInnerInput()
	c.notice = m.chatQuestionActiveNotice()
	return textinput.Blink
}

func (m *model) focusChatQuestionInnerInput() {
	q := &m.chat.question
	if !q.focused || q.submitting || q.uncertain || q.resuming || q.budgetQuote != nil {
		q.blurInputs()
		return
	}
	q.blurInputs()
	switch q.question.Kind {
	case "text":
		q.textInput.Focus()
	case "single", "multi":
		if q.focus == 1 && q.question.AllowCustom {
			q.customInput.Focus()
		}
	case "score":
		if q.focus == 1 {
			q.commentInput.Focus()
		} else {
			q.scoreInput.Focus()
		}
	case "secret":
		if !isSecretDeliveryUncertain(q.question) {
			q.secretInput.Focus()
		}
	}
}

// handleChatQuestionRefresh 处理待答期间的 Ctrl+R：提交中不重发；结果不明或普通态只读核对。
// 草稿待答走 ui.chat.get，正式目标待答走 ui.board.get(GoalID, IncludeClosed: true)。
func (m *model) handleChatQuestionRefresh() (bool, tea.Cmd) {
	m.syncChatQuestionContext()
	c := &m.chat
	q := &c.question
	if !q.active() && !q.submitting && !q.uncertain && !q.resuming && q.rejectedNote == "" {
		return false, nil
	}
	if q.submitting {
		c.notice = "正在提交答复，请等待后台回执，不会重复发送。"
		return true, nil
	}
	if q.resuming {
		c.notice = "正在恢复原目标业务步骤，请稍候，不会重复发送。"
		return true, nil
	}
	if q.source == chatQuestionSourceGoal {
		run := c.goal.run
		if run == nil || run.goalID() == "" {
			m.resetChatQuestion()
			c.notice = "当前已无绑定目标，原待答已清除；草稿已保留。"
			return true, nil
		}
		if run.backendChanged {
			c.notice = "目标后台实例已变化（可能已重启），已停止沿旧实例核对或作答；请核对后台状态。"
			return true, nil
		}
		if q.uncertain {
			c.notice = "正在只读核对目标待答最新状态（不会重复提交答复）…"
		} else {
			c.notice = "正在只读刷新目标待答状态（不会提交或改动草稿）…"
		}
		return true, m.startGoalBoardSync(run, true)
	}
	if c.ref == "" {
		c.notice = "当前尚未建立对话引用，无法只读核对待答状态。"
		return true, nil
	}
	if q.uncertain {
		c.notice = "正在只读核对后台待答状态（不会重复提交答复）…"
	} else {
		c.notice = "正在只读刷新待答问题状态（不会提交或改动草稿）…"
	}
	if c.polling {
		return true, nil
	}
	return true, m.startChatPoll()
}

// handleChatQuestionPaste 处理待答面板打开时的粘贴事件：绝不改动普通草稿，也绝不自动答题/提交。
func (m *model) handleChatQuestionPaste(msg tea.PasteMsg) (bool, tea.Cmd) {
	m.syncChatQuestionContext()
	if !m.chatQuestionViewActive() {
		return false, nil
	}
	q := &m.chat.question
	if q.submitting || q.uncertain || q.resuming || q.budgetQuote != nil {
		m.chat.notice = m.chatQuestionActiveNotice()
		return true, nil
	}
	switch q.question.Kind {
	case "text":
		var cmd tea.Cmd
		q.textInput, cmd = q.textInput.Update(msg)
		q.lastErr = ""
		m.chat.notice = m.chatQuestionActiveNotice()
		return true, cmd
	case "single", "multi":
		if q.focus == 1 && q.question.AllowCustom {
			clean := msg
			clean.Content = qaSanitizeSingleLinePaste(msg.Content)
			var cmd tea.Cmd
			q.customInput, cmd = q.customInput.Update(clean)
			q.lastErr = ""
			m.chat.notice = m.chatQuestionActiveNotice()
			return true, cmd
		}
		// 选项列表焦点下忽略粘贴：防止粘贴内容触发选项选择或自动提交。
		m.chat.notice = "当前在选项列表，粘贴未触发选择或提交；如需填写自定义内容请先按 Tab。"
		return true, nil
	case "score":
		clean := msg
		clean.Content = qaSanitizeSingleLinePaste(msg.Content)
		var cmd tea.Cmd
		if q.focus == 1 {
			q.commentInput, cmd = q.commentInput.Update(clean)
		} else {
			q.scoreInput, cmd = q.scoreInput.Update(clean)
		}
		q.lastErr = ""
		m.chat.notice = m.chatQuestionActiveNotice()
		return true, cmd
	case "secret":
		// 仅写入本地遮蔽输入框，不写入普通草稿、不自动提交，仍需用户显式按 Enter。
		clean := msg
		clean.Content = qaSanitizeSingleLinePaste(msg.Content)
		var cmd tea.Cmd
		q.secretInput, cmd = q.secretInput.Update(clean)
		q.lastErr = ""
		m.chat.notice = m.chatQuestionActiveNotice()
		return true, cmd
	}
	return true, nil
}

func (m *model) handleChatQuestionWheel(msg tea.MouseWheelMsg) (bool, tea.Model, tea.Cmd) {
	m.syncChatQuestionContext()
	if !m.chatQuestionViewActive() {
		return false, m, nil
	}
	mouse := msg.Mouse()
	if mouse.Button == tea.MouseWheelUp {
		m.scrollChatQuestion(-chatWheelLines)
	} else if mouse.Button == tea.MouseWheelDown {
		m.scrollChatQuestion(chatWheelLines)
	}
	return true, m, nil
}

func (m *model) handleChatQuestionClick(msg tea.MouseClickMsg) (bool, tea.Model, tea.Cmd) {
	m.syncChatQuestionContext()
	if !m.chatQuestionViewActive() {
		return false, m, nil
	}
	// 待答面板聚焦时拦截点击，防止误点底部草稿框造成焦点冲突或误提交。
	return true, m, nil
}

func (m *model) scrollChatQuestion(delta int) {
	q := &m.chat.question
	avail := m.chatQuestionAreaHeight()
	if q.source == chatQuestionSourceGoal && q.delivery != nil && q.budgetQuote == nil && m.wide() {
		leftW := max(m.width*50/100, 42)
		rightW := max(m.width-leftW-3, 24)
		leftLines, _ := m.chatQuestionLinesInner(max(leftW-2, 10), false)
		leftTop := max(len(leftLines)-avail, 0)
		q.scroll = clampInt(q.scroll+delta, 0, leftTop)
		refWrapped := wrap(qaDeliveryRefText(*q.delivery), max(rightW-2, 10))
		refTop := max(len(refWrapped)-max(avail-1, 1), 0)
		q.refScroll = clampInt(q.refScroll+delta, 0, refTop)
		return
	}
	width := max(m.width-2, 10)
	lines, _ := m.chatQuestionLines(width)
	top := max(len(lines)-avail, 0)
	q.scroll = clampInt(q.scroll+delta, 0, top)
}

func (m *model) handleChatQuestionKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	q := &c.question
	key := msg.String()

	if q.budgetQuote != nil {
		return m.handleChatQuestionBudgetKey(msg)
	}
	if q.resuming {
		if key == "esc" {
			q.focused = false
			q.clearSensitive()
			q.blurInputs()
			c.input.Focus()
			c.notice = "答复已保存，原目标步骤仍在恢复中（已暂收起面板；草稿已保留）。"
			return m, textinput.Blink
		}
		c.notice = "答复已保存，正在按原目标恢复业务步骤，请稍候。"
		return m, nil
	}
	if q.submitting {
		if key == "esc" {
			// 提交中按 Esc 只收起面板，不解除锁定、不重复发送。
			q.focused = false
			q.clearSensitive()
			q.blurInputs()
			c.input.Focus()
			c.notice = "答复仍在提交中（已暂收起面板，未重复发送；草稿已保留，按 F7 查看）。"
			return m, textinput.Blink
		}
		c.notice = "正在提交答复，请等待后台回执，不会重复发送。"
		return m, nil
	}
	if q.uncertain {
		switch key {
		case "esc":
			q.focused = false
			q.clearSensitive()
			q.blurInputs()
			c.input.Focus()
			if isSecretDeliveryUncertain(q.question) {
				c.notice = "凭据交付仍未确认（已暂收起，未重发、未自动核准）；按 Ctrl+R 只读核对，或按 F7 回到待答后 Ctrl+X 安全结束。"
			} else {
				c.notice = "上次答复结果未确认（已暂收起，未重发）；请按 Ctrl+R 只读核对状态，或按 F7 回到待答。"
			}
			return m, textinput.Blink
		case "ctrl+x":
			if q.source == chatQuestionSourceGoal && isSecretDeliveryUncertain(q.question) {
				return m, m.submitChatGoalQuestionCancel()
			}
			c.notice = "上次答复结果未确认，已锁定禁止重发；请按 Ctrl+R 只读核对后台状态。"
			return m, nil
		case "pgup", "pgdown":
			m.scrollChatQuestion(stepDir(key == "pgup") * max(m.chatQuestionAreaHeight()-2, 1))
			return m, nil
		default:
			if isSecretDeliveryUncertain(q.question) {
				c.notice = "凭据交付未确认，已禁止重发；请先向接收方核对，按 Ctrl+R 只读刷新，核实后按 Ctrl+X 安全结束本题。"
			} else {
				c.notice = "上次答复结果未确认，已锁定禁止重发；请按 Ctrl+R 只读核对后台状态。"
			}
			return m, nil
		}
	}

	switch key {
	case "esc":
		q.focused = false
		q.clearSensitive()
		q.blurInputs()
		c.input.Focus()
		c.notice = m.chatQuestionActiveNotice()
		return m, textinput.Blink
	case "pgup", "pgdown":
		m.scrollChatQuestion(stepDir(key == "pgup") * max(m.chatQuestionAreaHeight()-2, 1))
		return m, nil
	case "ctrl+x":
		return m, m.submitChatQuestionCancel()
	}

	switch q.question.Kind {
	case "single", "multi":
		return m.handleChatQuestionChoiceKey(msg, q.question.Kind == "multi")
	case "text":
		return m.handleChatQuestionTextKey(msg)
	case "score":
		if q.source == chatQuestionSourceGoal {
			return m.handleChatQuestionScoreKey(msg)
		}
	case "secret":
		if q.source == chatQuestionSourceGoal {
			return m.handleChatQuestionSecretKey(msg)
		}
	}
	c.notice = "不支持的待答问题类型：" + SafeText(q.question.Kind)
	return m, nil
}

func (m *model) handleChatQuestionBudgetKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	q := &c.question
	approve, decline := budgetDecisionKey(msg)
	switch {
	case approve:
		if q.pendingArgs == nil || q.budgetQuote == nil || lineText(q.budgetQuote.ApprovalID) == "" {
			q.budgetQuote = nil
			q.pendingArgs = nil
			c.notice = "缺少预算确认编号，未提交；已返回待答并保留已选内容。"
			m.focusChatQuestionInnerInput()
			return m, nil
		}
		args := *q.pendingArgs
		args.BudgetApproval = q.budgetQuote.ApprovalID
		q.budgetQuote = nil
		return m, m.launchChatQuestionSend(args, "已确认本次参考金额，正在提交答复…")
	case decline, msg.String() == "esc":
		q.budgetQuote = nil
		q.pendingArgs = nil
		m.focusChatQuestionInnerInput()
		c.notice = "已暂不提交答复，已选内容与普通草稿均已保留。"
		return m, textinput.Blink
	case msg.String() == "pgup", msg.String() == "pgdown":
		m.scrollChatQuestion(stepDir(msg.String() == "pgup") * max(m.chatQuestionAreaHeight()-2, 1))
		return m, nil
	}
	c.notice = "Y 本次继续提交答复  N/Esc 返回待答（其它按键不改动草稿也不提交）。"
	return m, nil
}

func (m *model) setChatQuestionCustomFocus(on bool) {
	q := &m.chat.question
	if on && q.question.AllowCustom {
		q.focus = 1
		q.customInput.Focus()
		return
	}
	if q.focus == 1 && q.customAuto && strings.TrimSpace(q.customInput.Value()) == "" {
		q.useCustom = false
	}
	q.customAuto = false
	q.focus = 0
	q.customInput.Blur()
}

func (m *model) moveChatQuestionOption(delta int, multi bool) {
	q := &m.chat.question
	total := qaOptionCount(q.question)
	if total <= 0 {
		return
	}
	q.optCursor = clampInt(q.optCursor+delta, 0, total-1)
	if !multi && q.question.AllowCustom && q.optCursor == len(q.question.Options) {
		m.setChatQuestionCustomFocus(true)
	} else if !multi || (q.focus == 1 && q.optCursor != len(q.question.Options)) {
		m.setChatQuestionCustomFocus(false)
	}
	q.lastErr = ""
	m.chat.notice = m.chatQuestionActiveNotice()
}

func (m *model) handleChatQuestionChoiceKey(msg tea.KeyPressMsg, multi bool) (tea.Model, tea.Cmd) {
	q := &m.chat.question
	key := msg.String()
	switch key {
	case "up", "down":
		m.moveChatQuestionOption(stepDir(key == "up"), multi)
		return m, nil
	case "tab", "shift+tab":
		if q.question.AllowCustom {
			if q.focus == 1 {
				m.setChatQuestionCustomFocus(false)
			} else {
				if multi {
					if !q.useCustom {
						q.useCustom = true
						q.customAuto = true
						qaClearExclusiveOptions(q.question, q.selected)
					}
					q.optCursor = len(q.question.Options)
				} else if q.source == chatQuestionSourceGoal {
					// 正式目标单选按 goalbook 契约选项与自定义二选一，Tab 切入自定义时同步指向“其他”。
					q.optCursor = len(q.question.Options)
				}
				m.setChatQuestionCustomFocus(true)
			}
			q.lastErr = ""
			m.chat.notice = m.chatQuestionActiveNotice()
			return m, textinput.Blink
		}
		m.chat.notice = "该问题不支持自定义或补充输入；请用 ↑↓ 选择选项后按 Enter 提交。"
		return m, nil
	case "space", " ":
		if multi && q.focus == 0 {
			q.customAuto = false
			if focusCustom, setFocus := qaToggleMultiOption(q.question, q.optCursor, q.selected, &q.useCustom); setFocus {
				m.setChatQuestionCustomFocus(focusCustom)
			}
			q.lastErr = ""
			m.chat.notice = m.chatQuestionActiveNotice()
			return m, nil
		}
	case "enter":
		return m, m.submitChatQuestionAnswer()
	}
	if q.focus == 1 && q.question.AllowCustom {
		var cmd tea.Cmd
		q.customInput, cmd = q.customInput.Update(msg)
		q.lastErr = ""
		m.chat.notice = m.chatQuestionActiveNotice()
		return m, cmd
	}
	if key == "k" || key == "j" {
		m.moveChatQuestionOption(stepDir(key == "k"), multi)
		return m, nil
	}
	// 选项列表焦点下忽略普通字符，防止普通文字触发误选或自动提交。
	m.chat.notice = "当前在选项列表：请用 ↑↓ 移动、" +
		map[bool]string{true: "空格勾选、", false: ""}[multi] +
		"Enter 提交" +
		map[bool]string{true: "、Tab 填写自定义/补充", false: ""}[q.question.AllowCustom] +
		"（普通文字不会自动答题）。"
	return m, nil
}

func (m *model) handleChatQuestionTextKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	q := &m.chat.question
	if msg.String() == "enter" {
		return m, m.submitChatQuestionAnswer()
	}
	var cmd tea.Cmd
	q.textInput, cmd = q.textInput.Update(msg)
	q.lastErr = ""
	m.chat.notice = m.chatQuestionActiveNotice()
	return m, cmd
}

func (m *model) setChatQuestionScoreFocus(f int) {
	q := &m.chat.question
	if f == 1 {
		q.focus = 1
		q.scoreInput.Blur()
		q.commentInput.Focus()
	} else {
		q.focus = 0
		q.commentInput.Blur()
		q.scoreInput.Focus()
	}
}

func (m *model) handleChatQuestionScoreKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	q := &m.chat.question
	switch msg.String() {
	case "tab", "shift+tab":
		m.setChatQuestionScoreFocus(1 - q.focus)
		q.lastErr = ""
		m.chat.notice = m.chatQuestionActiveNotice()
		return m, textinput.Blink
	case "ctrl+k":
		return m, m.submitChatGoalQuestionAnswer(true)
	case "enter":
		return m, m.submitChatGoalQuestionAnswer(false)
	}
	var cmd tea.Cmd
	if q.focus == 1 {
		q.commentInput, cmd = q.commentInput.Update(msg)
	} else {
		q.scoreInput, cmd = q.scoreInput.Update(msg)
	}
	q.lastErr = ""
	m.chat.notice = m.chatQuestionActiveNotice()
	return m, cmd
}

func (m *model) handleChatQuestionSecretKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	q := &m.chat.question
	if msg.String() == "enter" {
		return m, m.submitChatGoalQuestionAnswer(false)
	}
	var cmd tea.Cmd
	q.secretInput, cmd = q.secretInput.Update(msg)
	q.lastErr = ""
	m.chat.notice = m.chatQuestionActiveNotice()
	return m, cmd
}

func (m *model) buildChatDraftAnswer() (*uiprotocol.ChatDraftAnswer, string) {
	q := &m.chat.question
	if _, rejectReason, ok := validateDraftQuestion(&q.question, time.Now()); !ok {
		if rejectReason != "" {
			return nil, rejectReason
		}
		return nil, "当前待答问题已失效或已过期，请按 Ctrl+R 核对。"
	}
	ans := &uiprotocol.ChatDraftAnswer{
		QuestionID:       q.question.ID,
		QuestionRevision: q.question.QuestionRevision,
	}
	switch q.question.Kind {
	case "single":
		ids, useCustom, customText, focusCustom, errMsg := qaValidateSingleChoice(q.question, q.optCursor, q.customInput.Value())
		if errMsg != "" {
			if focusCustom {
				m.setChatQuestionCustomFocus(true)
			}
			return nil, errMsg
		}
		if useCustom {
			ans.Text = customText
		} else {
			ans.OptionIDs = ids
			// 允许单选在选中标准选项的同时附带补充说明（仅当 AllowCustom 为 true）。
			if q.question.AllowCustom && strings.TrimSpace(q.customInput.Value()) != "" {
				supp := q.customInput.Value()
				if errMsg := validateQAText(supp, true, 0, q.question.MaxLength); errMsg != "" {
					m.setChatQuestionCustomFocus(true)
					return nil, errMsg
				}
				ans.Text = supp
			}
		}
		return ans, ""
	case "multi":
		ids, customText, focusCustom, errMsg := qaValidateMultiChoice(q.question, q.selected, q.useCustom, q.customInput.Value())
		if errMsg != "" {
			if focusCustom {
				m.setChatQuestionCustomFocus(true)
			}
			return nil, errMsg
		}
		ans.OptionIDs = ids
		if q.useCustom {
			ans.Text = customText
		}
		return ans, ""
	case "text":
		val := q.textInput.Value()
		if errMsg := validateQAText(val, q.question.AllowEmpty, q.question.MinLength, q.question.MaxLength); errMsg != "" {
			return nil, errMsg
		}
		ans.Text = val
		return ans, ""
	default:
		return nil, "不支持的草稿题型，已拒绝提交。"
	}
}

func (m *model) submitChatQuestionAnswer() tea.Cmd {
	m.syncChatQuestionContext()
	c := &m.chat
	q := &c.question
	if !q.active() {
		c.notice = "当前没有待答问题。"
		return nil
	}
	if q.source == chatQuestionSourceGoal {
		return m.submitChatGoalQuestionAnswer(false)
	}
	if q.submitting || q.uncertain || q.resuming {
		c.notice = m.chatQuestionActiveNotice()
		return nil
	}
	ans, errMsg := m.buildChatDraftAnswer()
	if errMsg != "" {
		q.lastErr = errMsg
		c.notice = errMsg
		return nil
	}
	return m.prepareAndLaunchDraftAnswer(ans, "正在提交答复…")
}

func (m *model) submitChatQuestionCancel() tea.Cmd {
	m.syncChatQuestionContext()
	c := &m.chat
	q := &c.question
	if !q.active() {
		c.notice = "当前没有待答问题。"
		return nil
	}
	if q.source == chatQuestionSourceGoal {
		return m.submitChatGoalQuestionCancel()
	}
	if q.submitting || q.uncertain || q.resuming {
		c.notice = m.chatQuestionActiveNotice()
		return nil
	}
	ans := &uiprotocol.ChatDraftAnswer{
		QuestionID:       q.question.ID,
		QuestionRevision: q.question.QuestionRevision,
		Cancel:           true,
	}
	return m.prepareAndLaunchDraftAnswer(ans, "正在取消待答问题…")
}

func (m *model) prepareAndLaunchDraftAnswer(ans *uiprotocol.ChatDraftAnswer, notice string) tea.Cmd {
	c := &m.chat
	q := &c.question
	if c.pending != nil || c.chatCancelling() {
		c.notice = "当前对话仍有请求正在处理，请稍候再提交答复。"
		return nil
	}
	if c.ref == "" {
		c.notice = "缺少对话引用，无法提交草稿答复。"
		return nil
	}
	agentRef := firstNonEmpty(c.agentRef, q.ctx.agentRef)
	if agentRef == "" {
		if agent, ok := c.currentAgent(); ok {
			agentRef = agent.Ref
		}
	}
	if agentRef == "" {
		c.notice = "缺少可用的基础 Agent 引用，无法提交答复。"
		return nil
	}
	cmdID := newCommandID()
	if cmdID == "" {
		c.notice = "无法生成请求编号，未提交；请稍后重试。"
		return nil
	}
	// 严格遵守协议：DraftAnswer 必须与 Text 及 WorkOfferID 互斥，且必须声明 SupportsDraftQuestion=true。
	args := uiprotocol.ChatSendArgs{
		ConversationRef:           c.ref,
		AgentRef:                  agentRef,
		CommandID:                 cmdID,
		Text:                      "",
		WorkOfferID:               "",
		ExpectedBackendInstanceID: m.caps.InstanceID,
		SupportsDraftQuestion:     true,
		DraftAnswer:               ans,
	}
	return m.launchChatQuestionSend(args, notice)
}

func (m *model) launchChatQuestionSend(args uiprotocol.ChatSendArgs, notice string) tea.Cmd {
	c := &m.chat
	q := &c.question
	// 取消旧轮询避免与本次提交并发冲突。
	if c.polling {
		cancelSlot(&c.cancel)
		c.polling = false
	}
	q.submitting = true
	q.uncertain = false
	q.submitCmdID = args.CommandID
	q.submitCancel = args.DraftAnswer != nil && args.DraftAnswer.Cancel
	argsCopy := args
	q.pendingArgs = &argsCopy
	q.budgetQuote = nil
	q.lastErr = ""
	q.blurInputs()
	c.lastFromQuestion = true
	c.activeCmdID = args.CommandID
	c.notice = notice

	ctxSnap := q.ctx
	qID, qRev := q.question.ID, q.question.QuestionRevision
	cmdID, isCancel := args.CommandID, q.submitCancel
	owned := c.owned
	return startSlotRPC(&q.submitStop, &q.submitGen, chatSendTimeout, m.client, uiprotocol.FuncChatSend, args,
		func(gen int, out uiprotocol.ChatOut, err error) tea.Msg {
			if err == nil && out.ConversationRef != "" {
				owned.add(out.ConversationRef)
			}
			return chatQuestionMsg{
				gen: gen, ctx: ctxSnap, questionID: qID, questionRev: qRev,
				cmdID: cmdID, cancel: isCancel, out: out, err: err,
			}
		})
}

func (m *model) applyChatQuestionMsg(msg chatQuestionMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	q := &c.question
	m.syncChatQuestionContext()
	curCtx := m.currentChatQuestionContext()
	if msg.gen != q.submitGen || !q.submitting || !msg.ctx.sameOwner(curCtx) || !q.ctx.sameOwner(msg.ctx) {
		// 迟到或跨会话/跨目标的旧回执：严格丢弃，绝不污染当前界面；若意外新建了非当前会话则关闭它。
		if msg.err == nil && msg.out.ConversationRef != "" && msg.out.ConversationRef != c.ref {
			return m, m.closeChatCmd(msg.out.ConversationRef)
		}
		return m, nil
	}
	q.submitting = false
	q.submitStop = nil

	if msg.err != nil {
		c.activeCmdID = ""
		code, _, hasCode := uiErrCode(msg.err)
		if hasCode && code == uiprotocol.CodeInvalidArgument {
			// 明确的参数校验拒绝：未消费且无需重放，允许用户修改后重新提交，原草稿不变。
			q.uncertain = false
			q.submitCmdID = ""
			q.pendingArgs = nil
			q.lastErr = "答复未通过后台校验：" + SafeText(msg.err.Error())
			c.notice = q.lastErr
			if len(c.queue.items) > 0 {
				c.queue.pause("答复校验未通过，待发队列已暂停；处理待答后按 F6 恢复。")
			}
			m.focusChatQuestionInnerInput()
			return m, nil
		}
		// 其余错误（超时、断线、冲突、修订不符、后端重启等）：结果不明，锁定绝不自动重发，要求 Ctrl+R 只读核对。
		q.uncertain = true
		if len(c.queue.items) > 0 {
			c.queue.pause("待答提交结果未确认，待发队列已暂停；请先按 Ctrl+R 核对，确认后按 F6 恢复。")
		}
		switch code {
		case uiprotocol.CodeConflict, uiprotocol.CodeRevisionMismatch, uiprotocol.CodeInvalidState, uiprotocol.CodeNotFound:
			q.lastErr = "该待答问题状态可能已变更、过期或已被另一端处理（" + SafeText(msg.err.Error()) + "）；未重复提交，请按 Ctrl+R 只读核对。"
		case uiprotocol.CodeBackendChanged:
			q.lastErr = "后台实例已变化，未重复提交答复；请按 Ctrl+R 核对当前状态。"
		default:
			q.lastErr = "提交结果未确认（" + SafeText(msg.err.Error()) + "），已锁定不自动重发；请按 Ctrl+R 只读核对状态（草稿已保留）。"
		}
		c.notice = q.lastErr
		return m, nil
	}

	if quote := msg.out.Budget; quote != nil && quote.NeedsConfirmation {
		c.activeCmdID = ""
		quoteCopy := *quote
		q.budgetQuote = &quoteCopy
		c.notice = m.chatQuestionActiveNotice()
		return m, nil
	}

	if msg.out.ConversationRef != "" && c.ref != "" && msg.out.ConversationRef != c.ref {
		return m, m.closeChatCmd(msg.out.ConversationRef)
	}
	if msg.out.ConversationRef != "" {
		c.ref = msg.out.ConversationRef
		c.queue.bindConvRef(c.convGen, c.ref)
	}
	q.pendingArgs = nil
	q.budgetQuote = nil
	q.submitCmdID = ""
	q.uncertain = false
	q.lastErr = ""
	c.lastCmdID = firstNonEmpty(msg.out.LastCommandID, c.lastCmdID)

	// 若后台返回 idle 且不再包含当前待答问题，先清理本地控件，确保回到对话续接与队列核对。
	if msg.out.Stage == "idle" && msg.out.DraftQuestion == nil {
		m.resetChatQuestion()
		m.maybeLoadPendingGoalQuestion()
		next, cmd := m.applyChatSnapshot(msg.out)
		if c.notice == "" {
			if msg.cancel {
				c.notice = "已取消待答问题，草稿已保留。"
			} else {
				c.notice = "已提交答复，草稿已保留。"
			}
		}
		return next, cmd
	}
	return m.applyChatSnapshot(msg.out)
}
