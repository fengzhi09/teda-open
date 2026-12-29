package tui

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	// goalChoiceDefaultLimit 是界面默认直接展开的执行模型候选上限，超出后按需展开。
	goalChoiceDefaultLimit = 6
	// goalChoiceTimeout 覆盖宿主核验、原子落盘偏好及自动重核原方案的有界期限。
	goalChoiceTimeout = 45 * time.Second
)

// GoalExecutionAgentPreference 是 GoalHost 的可选扩展接口：
// 在 GoalExecutionAgentChooser 基础上提供按工程记住选择的来源展示、改回自动与清除能力。
// 宿主只持久化执行器名称与来源，绝不持久化授权、令牌或修改 mcode/codex 配置。
type GoalExecutionAgentPreference interface {
	GoalExecutionAgentChooser
	ExecutionAgentSource() string
	SelectExecutionAgentAuto() error
	ClearExecutionAgent() error
}

type chatGoalChoiceState struct {
	saving             bool
	gen                int
	cancel             context.CancelFunc
	target             string
	planDigest         string
	offerID            string
	errMsg             string
	errOfferID         string
	expanded           bool
	draftBeforePresent bool
	staleDraft         string
	agentNotice        string
}

func cloneGoalExecutionChoice(src *GoalExecutionChoice) *GoalExecutionChoice {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Candidates = append([]GoalExecutionCandidate(nil), src.Candidates...)
	return &cp
}

func (g *chatGoalState) clearChoiceDraftOrigin() {
	g.choice.draftBeforePresent = false
	g.choice.staleDraft = ""
}

func (m *model) cancelGoalChoice() {
	g := &m.chat.goal
	cancelSlot(&g.choice.cancel)
	g.choice.gen++
	g.choice.saving = false
	g.choice.target = ""
	g.choice.planDigest = ""
	g.choice.offerID = ""
	g.choice.agentNotice = ""
}

func (m *model) clearPendingGoalChoice() {
	m.cancelGoalChoice()
	g := &m.chat.goal
	g.choice.errMsg = ""
	g.choice.errOfferID = ""
	g.choice.expanded = false
	g.clearChoiceDraftOrigin()
}

// syncGoalChoiceDraftOrigin 在新方案含首次执行模型选择快照落地时，记录展示前已存在的输入草稿，
// 防止旧草稿直接按 Enter 误触发配置写入。
func (m *model) syncGoalChoiceDraftOrigin(prevPlan, nextPlan *GoalPlan) {
	c := &m.chat
	g := &c.goal
	if nextPlan == nil || nextPlan.ExecutionChoice == nil || len(nextPlan.ExecutionChoice.Candidates) == 0 {
		g.choice.expanded = false
		g.clearChoiceDraftOrigin()
		return
	}
	sameChoice := prevPlan != nil &&
		prevPlan.ExecutionChoice != nil &&
		prevPlan.PlanDigest == nextPlan.PlanDigest &&
		prevPlan.ExecutionChoice.ConfigDigest == nextPlan.ExecutionChoice.ConfigDigest
	if !sameChoice {
		g.choice.expanded = false
		g.choice.errMsg = ""
		g.choice.errOfferID = ""
		if curInput := c.input.Value(); strings.TrimSpace(curInput) != "" {
			g.choice.draftBeforePresent = true
			g.choice.staleDraft = curInput
		} else {
			g.clearChoiceDraftOrigin()
		}
	}
}

func goalChoicePlanNotice(plan *GoalPlan) string {
	if plan == nil || plan.Ready || plan.ExecutionChoice == nil || len(plan.ExecutionChoice.Candidates) == 0 {
		return ""
	}
	return "主机已核实方案：当前 mcode 默认模型不能直接隔离委派，请查看上方候选后手动回复“执行模型选 <provider>/<model>”完成首次选择（不改 mcode 配置，选后自动重核，仍需单独确认执行）。"
}

// parseGoalChoiceViewToggle 解析只读的候选展开/收起指令。
func parseGoalChoiceViewToggle(text string) (string, bool) {
	if strings.ContainsAny(text, "\r\n?？\"'“”‘’「」『』`") {
		return "", false
	}
	s := strings.TrimSpace(text)
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		switch r {
		case '。', '！', '!':
			s = strings.TrimSpace(s[:len(s)-size])
		default:
			goto doneToggleTrim
		}
	}
doneToggleTrim:
	switch s {
	case "查看全部执行模型", "展开执行模型", "查看更多执行模型":
		return "expand", true
	case "收起执行模型", "折叠执行模型":
		return "collapse", true
	default:
		return "", false
	}
}

// parseGoalExecutionChoiceCommand 严格解析整句“执行模型选 <provider>/<model>”。
// 拒绝多行、疑问、引述、否定与前后夹字；不剥离模型名里合法的英文句点 '.'。
func parseGoalExecutionChoiceCommand(text string) (provider, model string, looksChoice, valid bool) {
	if strings.ContainsAny(text, "\r\n?？\"'“”‘’「」『』`") {
		return "", "", false, false
	}
	s := strings.TrimSpace(text)
	const prefix = "执行模型选"
	if !strings.HasPrefix(s, prefix) {
		return "", "", false, false
	}
	rest := s[len(prefix):]
	if rest == "" {
		return "", "", true, false
	}
	first, _ := utf8.DecodeRuneInString(rest)
	if first != ' ' && first != '\t' && first != '\u3000' {
		return "", "", true, false
	}
	target := strings.TrimSpace(strings.TrimLeft(rest, " \t\u3000"))
	for len(target) > 0 {
		r, size := utf8.DecodeLastRuneInString(target)
		switch r {
		case '。', '！', '!':
			target = strings.TrimSpace(target[:len(target)-size])
		default:
			goto doneTargetTrim
		}
	}
doneTargetTrim:
	if target == "" || strings.ContainsAny(target, " \t\r\n\u3000") {
		return "", "", true, false
	}
	prov, mod, ok := strings.Cut(target, "/")
	if !ok || prov == "" || mod == "" {
		return "", "", true, false
	}
	return prov, mod, true, true
}

// parseGoalExecutionAgentCommand 严格解析整句“执行器选 <mcode|codex|pi|自动>”。
// 用于独立选定 L2 编程执行器（含 L3 固定 Agent/默认顾问场景）；拒绝多行、疑问、引述、否定与把顾问 l3-model 当执行器。
func parseGoalExecutionAgentCommand(text string) (agent string, auto bool, looksCmd, valid bool) {
	if strings.ContainsAny(text, "\r\n?？\"'“”‘’「」『』`") {
		return "", false, false, false
	}
	s := strings.TrimSpace(text)
	const prefix = "执行器选"
	if !strings.HasPrefix(s, prefix) {
		return "", false, false, false
	}
	rest := s[len(prefix):]
	if rest == "" {
		return "", false, true, false
	}
	first, _ := utf8.DecodeRuneInString(rest)
	if first != ' ' && first != '\t' && first != '\u3000' {
		return "", false, true, false
	}
	target := strings.TrimSpace(strings.TrimLeft(rest, " \t\u3000"))
	for len(target) > 0 {
		r, size := utf8.DecodeLastRuneInString(target)
		switch r {
		case '。', '！', '!':
			target = strings.TrimSpace(target[:len(target)-size])
		default:
			goto doneAgentTrim
		}
	}
doneAgentTrim:
	if target == "" || strings.ContainsAny(target, " \t\r\n\u3000") {
		return "", false, true, false
	}
	switch target {
	case "自动", "自动选择":
		return "", true, true, true
	case uiprotocol.ChatAgentRefMcode, uiprotocol.ChatAgentRefCodex, uiprotocol.ChatAgentRefPi:
		return target, false, true, true
	default:
		return target, false, true, false
	}
}

// parseGoalExecutionAgentClearCommand 解析“清除执行器/清空执行器”，仅清除按工程记住的明确选择。
func parseGoalExecutionAgentClearCommand(text string) bool {
	if strings.ContainsAny(text, "\r\n?？\"'“”‘’「」『』`") {
		return false
	}
	s := strings.TrimSpace(text)
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		switch r {
		case '。', '！', '!':
			s = strings.TrimSpace(s[:len(s)-size])
		default:
			goto doneClearTrim
		}
	}
doneClearTrim:
	switch s {
	case "清除执行器", "清空执行器", "执行器清除", "执行器清空":
		return true
	default:
		return false
	}
}

// handleChatGoalChoiceSubmit 处理终端首次执行模型选择、L2 执行器独立选择与按需展开/收起查看。
// 任何“执行器选 ...”与“执行模型选 ...”均在本地拦截核验，绝不转发给模型，也绝不在未通过人工核验时写入配置。
func (m *model) handleChatGoalChoiceSubmit(text string) (bool, tea.Cmd) {
	c := &m.chat
	g := &c.goal

	// 0. 独立选择 L2 编程执行器（执行器选 mcode / codex / pi / 自动）：本地拦截，绝不发给顾问模型。
	if l2Agent, autoChoice, looksAgent, validAgent := parseGoalExecutionAgentCommand(text); looksAgent {
		if g.draftPasted {
			c.notice = "粘贴内容不能作为 L2 执行器选择；请清空输入框后手动输入“执行器选 mcode”或“执行器选 codex”。"
			return true, nil
		}
		if g.draftFromQueue {
			c.notice = "待发队列中的内容不能作为 L2 执行器选择；请清空输入框后手动输入“执行器选 mcode”或“执行器选 codex”。"
			return true, nil
		}
		if !validAgent {
			if l2Agent == uiprotocol.ChatAgentRefL3Model {
				c.notice = "L3 独立推理模型（l3-model）不能作为 L2 编程执行器；请单独输入“执行器选 mcode”或“执行器选 codex”。"
			} else {
				c.notice = "L2 执行器仅支持 mcode、codex、pi 或自动（未发送给模型）；请输入“执行器选 mcode”“执行器选 codex”或“执行器选 自动”。"
			}
			return true, nil
		}
		if autoChoice {
			pref, ok := c.goalHost.(GoalExecutionAgentPreference)
			if !ok || pref == nil {
				c.notice = "当前宿主未启用按工程记住 L2 执行器选择，无法改回自动；请直接输入“执行器选 mcode/codex/pi”。"
				return true, nil
			}
			if err := pref.SelectExecutionAgentAuto(); err != nil {
				c.notice = "改回自动 L2 执行器失败：" + SafeText(err.Error())
				return true, nil
			}
			c.l2Agent = ""
			c.input.SetValue("")
			g.clearDraftOrigin()
			m.closeChatMenu("")
			g.choice.agentNotice = "已改回自动选择 L2 编程执行器，并清除本项目记住的明确选择（不持久化授权）；确认编程方案时按当前可用档位推荐，可随时改选。"
			c.notice = g.choice.agentNotice
			if g.offer != nil && c.stage == "idle" && !g.isOfferConsumed(g.offer.OfferID) {
				return true, m.startGoalPlan(*g.offer)
			}
			return true, nil
		}
		chooser, ok := c.goalHost.(GoalExecutionAgentChooser)
		if !ok || chooser == nil {
			c.notice = "当前宿主未启用独立 L2 执行器选择接口。"
			return true, nil
		}
		if err := chooser.SelectExecutionAgent(l2Agent); err != nil {
			c.notice = "选定 L2 执行器失败：" + SafeText(err.Error())
			return true, nil
		}
		c.l2Agent = l2Agent
		c.input.SetValue("")
		g.clearDraftOrigin()
		m.closeChatMenu("")
		sourceNote := ""
		if pref, ok := c.goalHost.(GoalExecutionAgentPreference); ok && pref != nil {
			switch strings.TrimSpace(pref.ExecutionAgentSource()) {
			case "session":
				sourceNote = "已按工程记住，重启后复用；不持久化授权。"
			case "selected":
				sourceNote = "当前宿主未启用跨进程记住。"
			}
		}
		g.choice.agentNotice = fmt.Sprintf("已独立选定 L2 编程执行器：%s（不影响 L3 顾问身份；确认编程方案时按该执行器核实）。%s",
			SafeText(l2Agent), sourceNote)
		c.notice = g.choice.agentNotice
		if g.offer != nil && c.stage == "idle" && !g.isOfferConsumed(g.offer.OfferID) {
			return true, m.startGoalPlan(*g.offer)
		}
		return true, nil
	}

	// 0.5 清除按工程记住的 L2 执行器明确选择（清除执行器/清空执行器）。
	if parseGoalExecutionAgentClearCommand(text) {
		if g.draftPasted || g.draftFromQueue {
			c.notice = "粘贴或待发队列内容不能作为清除执行器操作；请清空输入框后手动输入“清除执行器”。"
			return true, nil
		}
		pref, ok := c.goalHost.(GoalExecutionAgentPreference)
		if !ok || pref == nil {
			c.notice = "当前宿主未启用按工程记住 L2 执行器选择，无需清除。"
			return true, nil
		}
		if err := pref.ClearExecutionAgent(); err != nil {
			c.notice = "清除记住的 L2 执行器失败：" + SafeText(err.Error())
			return true, nil
		}
		c.l2Agent = ""
		c.input.SetValue("")
		g.clearDraftOrigin()
		m.closeChatMenu("")
		g.choice.agentNotice = "已清除本项目记住的 L2 执行器明确选择（不持久化授权）；后续按当前可用档位自动推荐，可随时改选。"
		c.notice = g.choice.agentNotice
		if g.offer != nil && c.stage == "idle" && !g.isOfferConsumed(g.offer.OfferID) {
			return true, m.startGoalPlan(*g.offer)
		}
		return true, nil
	}

	// 1. 按需展开/收起全部候选（纯本地视图切换，不写配置、不发模型）。
	if toggle, ok := parseGoalChoiceViewToggle(text); ok &&
		g.offer != nil && c.stage == "idle" && !g.choice.saving &&
		g.plan != nil && g.plan.ExecutionChoice != nil &&
		len(g.plan.ExecutionChoice.Candidates) > goalChoiceDefaultLimit {
		c.input.SetValue("")
		g.clearDraftOrigin()
		m.closeChatMenu("")
		if toggle == "expand" {
			g.choice.expanded = true
			c.notice = fmt.Sprintf("已展开全部 %d 个受校验执行模型候选；请手动回复“执行模型选 <provider>/<model>”选定，或回复“收起执行模型”折叠。",
				len(g.plan.ExecutionChoice.Candidates))
		} else {
			g.choice.expanded = false
			c.notice = fmt.Sprintf("已收起执行模型候选列表（默认展示前 %d 项）；回复“查看全部执行模型”可重新展开。",
				goalChoiceDefaultLimit)
		}
		return true, nil
	}

	provider, modelName, looksChoice, valid := parseGoalExecutionChoiceCommand(text)
	if !looksChoice {
		if g.choice.saving && isGoalConfirmationPhrase(text) {
			c.notice = fmt.Sprintf("正在保存执行模型偏好（%s）并自动重核原方案，尚未就绪，未启动目标；按 Esc 仅停止本机等待。",
				SafeText(g.choice.target))
			return true, nil
		}
		return false, nil
	}

	// 2. 命中“执行模型选 ...”：一律本地拦截，绝不把渠道/模型选择命令发给顾问模型。
	if g.choice.saving {
		c.notice = fmt.Sprintf("正在核验并保存执行模型偏好（%s），未重复提交；按 Esc 仅停止本机等待。", SafeText(g.choice.target))
		return true, nil
	}
	if g.draftPasted {
		c.notice = "粘贴内容不能作为执行模型选择（未写入配置）；请清空输入框后直接手动输入“执行模型选 <provider>/<model>”。"
		return true, nil
	}
	if g.draftFromQueue {
		c.notice = "待发队列中的内容不能作为执行模型选择（未写入配置）；请清空输入框后直接手动输入“执行模型选 <provider>/<model>”。"
		return true, nil
	}
	if g.choice.draftBeforePresent && text == g.choice.staleDraft {
		c.notice = "当前输入是在执行模型候选项展示前写下的（未写入配置）；请核对上方候选后清空并重新手动输入“执行模型选 <provider>/<model>”。"
		return true, nil
	}
	if c.stage != "idle" || c.pending != nil || c.polling || c.chatCancelling() {
		c.notice = "正在同步当前对话状态，暂不可保存执行模型偏好（未写入配置）；请稍候重试。"
		return true, nil
	}
	if g.offer == nil || g.planLoading || g.plan == nil ||
		g.plan.Offer.OfferID != g.offer.OfferID || g.isOfferConsumed(g.offer.OfferID) {
		c.notice = "当前没有待选执行模型的已核实方案（未写入配置）；请先等待方案核实完成。"
		return true, nil
	}
	choice := g.plan.ExecutionChoice
	if choice == nil || len(choice.Candidates) == 0 {
		c.notice = "当前方案无需或不支持界面首次选择执行模型（未写入配置）。"
		return true, nil
	}
	if !valid {
		c.notice = "执行模型选择格式不完整（未写入配置）；请严格手动回复“执行模型选 <provider>/<model>”。"
		return true, nil
	}
	chooser, ok := c.goalHost.(GoalExecutionChooser)
	if !ok || chooser == nil {
		c.notice = "当前宿主未启用界面执行模型选择接口（未写入配置）。"
		return true, nil
	}

	var matched *GoalExecutionCandidate
	for i := range choice.Candidates {
		cand := &choice.Candidates[i]
		if cand.Provider == provider && cand.Model == modelName {
			matched = cand
			break
		}
	}
	if matched == nil {
		c.notice = fmt.Sprintf("当前可选列表中不包含 %s/%s（未写入配置）；请核对上方受校验渠道与真实模型后重新输入。",
			SafeText(provider), SafeText(modelName))
		return true, nil
	}

	offerCopy := *cloneGoalOffer(g.offer)
	if strings.TrimSpace(offerCopy.ConversationRef) == "" {
		offerCopy.ConversationRef = strings.TrimSpace(g.plan.Offer.ConversationRef)
	}
	if strings.TrimSpace(offerCopy.ConversationRef) == "" {
		offerCopy.ConversationRef = strings.TrimSpace(c.ref)
	}
	if strings.TrimSpace(offerCopy.AgentRef) == "" {
		offerCopy.AgentRef = strings.TrimSpace(g.plan.Offer.AgentRef)
	}

	selection := GoalExecutionChoiceSelection{
		ConversationRef: offerCopy.ConversationRef,
		AgentRef:        offerCopy.AgentRef,
		OfferID:         offerCopy.OfferID,
		CommandID:       offerCopy.CommandID,
		PlanDigest:      g.plan.PlanDigest,
		ConfigDigest:    choice.ConfigDigest,
		Provider:        matched.Provider,
		Model:           matched.Model,
		CredentialStamp: matched.CredentialStamp,
	}

	c.input.SetValue("")
	g.clearDraftOrigin()
	m.closeChatMenu("")
	return true, m.launchGoalExecutionChoice(chooser, offerCopy, selection)
}

func (m *model) launchGoalExecutionChoice(
	chooser GoalExecutionChooser,
	offer uiprotocol.ChatGoalOffer,
	selection GoalExecutionChoiceSelection,
) tea.Cmd {
	c := &m.chat
	g := &c.goal
	cancelSlot(&g.choice.cancel)
	g.choice.gen++
	gen := g.choice.gen
	convGen, convRef := c.convGen, c.ref
	target := selection.Provider + "/" + selection.Model

	g.choice.saving = true
	g.choice.target = target
	g.choice.planDigest = selection.PlanDigest
	g.choice.offerID = offer.OfferID
	g.choice.errMsg = ""
	g.choice.errOfferID = ""

	ctx, cancel := context.WithTimeout(context.Background(), goalChoiceTimeout)
	g.choice.cancel = cancel
	c.notice = fmt.Sprintf("正在核验并保存 TEDA 执行模型偏好（%s）并自动重核原方案…（不改动 mcode 配置，Esc 停止等待）", SafeText(target))

	return func() tea.Msg {
		defer cancel()
		plan, err := chooser.ChooseExecutionModel(ctx, offer, selection)
		return goalPlanMsg{
			gen:          gen,
			convGen:      convGen,
			convRef:      convRef,
			offerID:      offer.OfferID,
			plan:         plan,
			err:          err,
			choiceApply:  true,
			choiceTarget: target,
		}
	}
}

func (m *model) applyGoalChoiceMsg(msg goalPlanMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	if !g.choice.saving || msg.gen != g.choice.gen || msg.convGen != c.convGen || msg.convRef != c.ref {
		return m, nil
	}
	if g.offer == nil || msg.offerID != g.offer.OfferID || g.isOfferConsumed(msg.offerID) {
		return m, nil
	}
	g.choice.saving = false
	g.choice.cancel = nil
	g.choice.target = ""
	g.choice.planDigest = ""
	g.choice.offerID = ""

	if msg.err != nil {
		g.choice.errMsg = SafeText(msg.err.Error())
		g.choice.errOfferID = msg.offerID
		c.notice = "保存执行模型偏好失败（未启动任何目标）：" + g.choice.errMsg + "；可按 Ctrl+R 刷新最新候选后重试。"
		return m, nil
	}

	prevPlan := g.plan
	plan := cloneGoalPlan(msg.plan)
	if plan.Offer.OfferID == "" {
		plan.Offer = *cloneGoalOffer(g.offer)
	}
	if plan.Offer.OfferID != g.offer.OfferID {
		return m, nil
	}
	g.plan = &plan
	g.planErr = ""
	g.planErrOfferID = ""
	g.planStopped = false
	g.choice.errMsg = ""
	g.choice.errOfferID = ""
	m.syncGoalChoiceDraftOrigin(prevPlan, g.plan)

	if g.plan.Ready {
		c.notice = fmt.Sprintf("已保存 TEDA 后续未登记工程的 mcode 执行偏好（%s），未改动 mcode 配置；原方案已自动重核就绪。核对任务后请手动发送“确认执行”。",
			SafeText(msg.choiceTarget))
	} else {
		c.notice = fmt.Sprintf("已保存 TEDA 后续未登记工程的 mcode 执行偏好（%s），原方案已自动重核，但仍存在其他缺口，暂不可启动。",
			SafeText(msg.choiceTarget))
	}
	return m, nil
}

func (m *model) stopGoalChoiceLocalWait() bool {
	c := &m.chat
	g := &c.goal
	if !g.choice.saving {
		return false
	}
	target := g.choice.target
	m.cancelGoalChoice()
	c.notice = fmt.Sprintf("已停止本机等待保存执行模型偏好（%s）；请按 Ctrl+R 重新核实最新方案与配置状态。", SafeText(target))
	return true
}

func goalExecutionAgentSourceLabel(source string) string {
	switch strings.TrimSpace(source) {
	case "remembered":
		return "本项目已记住的明确选择"
	case "session":
		return "本次会话明确选择（已按工程记住）"
	case "selected":
		return "本次会话明确选择"
	case "confirmed":
		return "按已确认方案记住"
	case "recommended":
		return "自动推荐（当前唯一可用档位，可改选）"
	case "auto":
		return "自动"
	default:
		return ""
	}
}

func (m *model) chatGoalChoiceLines(plan *GoalPlan, width int) []string {
	g := &m.chat.goal
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}
	if notice := strings.TrimSpace(g.choice.agentNotice); notice != "" {
		add(notice)
	} else if plan != nil && plan.StartArgs.SuiteID == uiprotocol.SuiteCodingID &&
		strings.TrimSpace(m.chat.l2Agent) == "" && m.chat.goalHost != nil {
		// 重启后从宿主加载的按工程记住选择也必须在方案视图显示来源。
		if pref, ok := m.chat.goalHost.(GoalExecutionAgentPreference); ok && pref != nil {
			if agent := strings.TrimSpace(pref.SelectedExecutionAgent()); agent != "" {
				if label := goalExecutionAgentSourceLabel(pref.ExecutionAgentSource()); label != "" {
					add("L2 执行器：" + SafeText(agent) + "（来源：" + label + "）")
				}
			}
		}
	}
	if plan == nil || plan.Ready || plan.ExecutionChoice == nil || len(plan.ExecutionChoice.Candidates) == 0 {
		return lines
	}
	choice := plan.ExecutionChoice

	if g.choice.saving && g.choice.offerID == plan.Offer.OfferID {
		add(fmt.Sprintf("首次选择执行模型：正在核验并保存 %s 为 TEDA 后续未登记工程的 mcode 执行偏好，并自动重核原方案…（Esc 停止等待）",
			g.choice.target))
		return lines
	}

	if choice.DefaultModel != "" {
		add(fmt.Sprintf("首次选择执行模型：当前 mcode 默认模型（%s）不能直接隔离委派，以下为宿主核验通过的自定义渠道与真实模型：",
			choice.DefaultModel))
	} else {
		add("首次选择执行模型：当前 mcode 默认模型不能直接隔离委派，以下为宿主核验通过的自定义渠道与真实模型：")
	}

	impact := strings.TrimSpace(choice.Impact)
	if impact == "" {
		impact = "选定后会保存为 TEDA 后续未登记工程的 mcode 执行偏好，不会修改 mcode 配置，也不影响已登记工程或已有任务；选后自动重核本方案，仍需单独确认执行。"
	}
	add("选择影响：" + impact)

	total := len(choice.Candidates)
	limit := total
	collapsed := false
	if total > goalChoiceDefaultLimit && !g.choice.expanded {
		limit = goalChoiceDefaultLimit
		collapsed = true
	}

	for i := 0; i < limit; i++ {
		add("  · " + formatGoalExecutionCandidateLine(choice.Candidates[i]))
	}

	switch {
	case collapsed:
		add(fmt.Sprintf("其余 %d 个候选已折叠；回复“查看全部执行模型”按需展开全部，或直接手动回复“执行模型选 <provider>/<model>”（不会默选，未选择不写配置）。",
			total-limit))
	case total > goalChoiceDefaultLimit:
		add(fmt.Sprintf("已展示全部 %d 个候选；回复“收起执行模型”可折叠，或直接手动回复“执行模型选 <provider>/<model>”（不会默选，未选择不写配置）。",
			total))
	default:
		add("选择方式：直接手动回复“执行模型选 <provider>/<model>”（不会默选，未选择不写入配置）。")
	}

	if g.choice.errMsg != "" && g.choice.errOfferID == plan.Offer.OfferID {
		add("上次选择未保存：" + g.choice.errMsg)
	}
	return lines
}

func formatGoalExecutionCandidateLine(cand GoalExecutionCandidate) string {
	head := cand.Provider + "/" + cand.Model
	var tags []string
	if cand.MatchesDefault {
		tags = append(tags, "与默认模型同名匹配")
	}
	if cand.ProviderLabel != "" && cand.ProviderLabel != cand.Provider {
		tags = append(tags, "渠道名 "+cand.ProviderLabel)
	}
	if cand.ModelLabel != "" && cand.ModelLabel != cand.Model {
		tags = append(tags, "模型名 "+cand.ModelLabel)
	}
	if cand.Destination != "" {
		tags = append(tags, cand.Destination)
	}
	if len(tags) == 0 {
		return head
	}
	return head + "（" + strings.Join(tags, " · ") + "）"
}
