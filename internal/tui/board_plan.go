package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"teda/internal/uiprotocol"
)

type boardPlanKey struct {
	backend int
	goalID  string
}

type boardPlanTurn struct {
	args  uiprotocol.ChatSendArgs
	quote *uiprotocol.BudgetQuote
	busy  bool
}

type boardPlanTurnMsg struct {
	key  boardPlanKey
	turn *boardPlanTurn
	out  uiprotocol.ChatOut
	err  error
}

type boardPlanResumeMsg struct {
	key    boardPlanKey
	backTo boardScreen
	out    uiprotocol.GoalsPlanResumeOut
	err    error
}

func (m *model) boardPlanningAgent(caps uiprotocol.CapabilitiesOut) string {
	if !slices.Contains(caps.Functions, uiprotocol.FuncGoalsPlanResume) {
		return ""
	}
	state := chatState{agents: caps.Chat.Agents, l3: caps.Chat.L3}
	selectInitialChatAgent(&state)
	if state.l3Error != "" {
		return ""
	}
	agent, ok := state.currentAgent()
	if caps.Chat.L3 == nil || caps.Chat.L3.Mode == uiprotocol.ChatL3ModeDefault {
		if current, chosen := m.chat.currentAgent(); chosen && !m.hasSeparateBoardBackend() {
			for _, registered := range caps.Chat.Agents {
				if current.Ref == registered.Ref {
					agent, ok = registered, true
					break
				}
			}
		}
	}
	if ok && agent.Available {
		return agent.Ref
	}
	return ""
}

func (m *model) startBoardPlanTurn(g uiprotocol.BoardGoal, confirmQuote bool) tea.Cmd {
	client, caps, instance, _, backend := m.boardBackend()
	agent := m.boardPlanningAgent(caps)
	if agent == "" || instance == "" || g.Suite == nil || g.PendingQuestion != nil {
		m.board.notice = "请先核对规划咨询渠道、目标套件和待答问题。"
		return nil
	}
	key := boardPlanKey{backend, g.ID}
	if m.board.planTurns == nil {
		m.board.planTurns = make(map[boardPlanKey]*boardPlanTurn)
	}
	turn := m.board.planTurns[key]
	if turn != nil && turn.busy {
		m.board.notice = "此目标正在规划。"
		return nil
	}
	if turn == nil || turn.args.ExpectedGoalRevision != g.Revision || turn.args.AgentRef != agent {
		if confirmQuote {
			m.board.notice = "此目标没有可确认的咨询费用。"
			return nil
		}
		command := newCommandID()
		if command == "" {
			m.board.notice = "无法生成规划命令编号。"
			return nil
		}
		turn = &boardPlanTurn{args: uiprotocol.ChatSendArgs{
			ExpectedBackendInstanceID: instance,
			CommandID:                 command, AgentRef: agent,
			Text:   firstNonEmpty(strings.TrimSpace(m.board.chatDraft), "请规划当前目标，并向我确认首轮实施范围。"),
			GoalID: g.ID, ExpectedGoalRevision: g.Revision, PlanInGoal: true, SupportsDraftQuestion: true,
		}}
		m.board.planTurns[key] = turn
	}
	args := turn.args
	if turn.quote != nil && turn.quote.NeedsConfirmation {
		if !confirmQuote {
			m.board.notice = boardPlanQuoteNotice(turn.quote)
			return nil
		}
		if turn.quote.ApprovalID == "" {
			m.board.notice = "缺少费用确认编号。"
			return nil
		}
		args.BudgetApproval = turn.quote.ApprovalID
	} else if confirmQuote {
		return nil
	}
	turn.busy = true
	m.board.notice = "正在规划目标，咨询渠道：" + SafeText(agent)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	m.trackCancel(cancel)
	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.ChatOut
		err := client.Call(ctx, uiprotocol.FuncChatSend, args, &out)
		for err == nil && out.InstanceID == instance && (out.Stage == "starting" || out.Stage == "responding") && out.ConversationRef != "" {
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return boardPlanTurnMsg{key, turn, out, ctx.Err()}
			}
			ref := out.ConversationRef
			out = uiprotocol.ChatOut{}
			err = client.Call(ctx, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{
				ConversationRef: ref, GoalID: g.ID, SupportsDraftQuestion: true,
			}, &out)
		}
		if err == nil && out.InstanceID != instance {
			err = fmt.Errorf("后台实例已变化")
		}
		return boardPlanTurnMsg{key, turn, out, err}
	}
}

func boardPlanQuoteNotice(quote *uiprotocol.BudgetQuote) string {
	price := ""
	if quote.Known {
		price = " 参考估算 " + budgetMoney(quote.Currency, quote.Amount) + "。"
	}
	return "本次咨询费用待确认。" + SafeText(quote.Reason) + price + " 按大写 Y 确认本次咨询。"
}

func (m *model) handleBoardPlanTurn(msg boardPlanTurnMsg) tea.Cmd {
	if m.board.planTurns[msg.key] != msg.turn {
		return nil
	}
	msg.turn.busy = false
	if msg.key.backend != m.boardBackendGen() {
		delete(m.board.planTurns, msg.key)
		return nil
	}
	if msg.err == nil {
		msg.turn.quote = msg.out.Budget
		if msg.out.Budget == nil || !msg.out.Budget.NeedsConfirmation {
			delete(m.board.planTurns, msg.key)
		}
	}
	if m.mode != modeBoard || m.board.selectedGoalID != msg.key.goalID {
		return nil
	}
	switch {
	case msg.err != nil:
		m.board.notice = "规划请求未完成：" + SafeText(msg.err.Error())
	case msg.turn.quote != nil && msg.turn.quote.NeedsConfirmation:
		m.board.notice = boardPlanQuoteNotice(msg.turn.quote)
	case msg.out.Stage == "failed" || msg.out.Stage == "cancelled":
		m.board.notice = firstNonEmpty(SafeText(msg.out.Error), "本轮规划未完成。")
	default:
		m.board.notice = "已核对规划轮次，按 a 答复原问题。"
		return m.startBoardLoad()
	}
	return nil
}

func (m *model) startBoardPlanResume(g uiprotocol.BoardGoal, backTo boardScreen) tea.Cmd {
	client, _, instance, _, gen := m.boardBackend()
	q := g.PlanQuestion
	if q == nil || q.GoalID != g.ID || q.Status != "answered" || q.PlanWait == nil || g.PendingQuestion != nil {
		m.board.notice = "当前没有可恢复的原问题。"
		return nil
	}
	args := uiprotocol.GoalsPlanResumeArgs{
		ExpectedBackendInstanceID: instance,
		GoalID:                    g.ID, QuestionID: q.ID, QuestionRevision: q.QuestionRevision,
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	m.trackCancel(cancel)
	return callRPC(ctx, cancel, client, uiprotocol.FuncGoalsPlanResume, args,
		func(out uiprotocol.GoalsPlanResumeOut, err error) tea.Msg {
			return boardPlanResumeMsg{boardPlanKey{gen, g.ID}, backTo, out, err}
		})
}

func (m *model) handleBoardPlanResume(msg boardPlanResumeMsg) tea.Cmd {
	g, ok := m.selectedBoardGoal()
	if !ok || m.mode != modeBoard || g.ID != msg.key.goalID || msg.key.backend != m.boardBackendGen() ||
		m.board.screen != msg.backTo {
		return nil
	}
	if msg.err != nil {
		m.board.notice = "原目标的规划无法恢复：" + SafeText(msg.err.Error()) + "。按 Ctrl+R 重新读取原目标后核对。"
		return nil
	}
	p, q := msg.out, g.PlanQuestion
	if p.InstanceID != m.boardInstanceID() || p.Workspace == nil || p.Workspace.WorkspaceID != m.boardWorkspaceID() ||
		p.GoalID != g.ID || p.GoalRevision != g.Revision || p.SpecRevision != g.SpecRevision || p.PlanDigest == "" ||
		q == nil || q.ID != p.QuestionID || q.QuestionRevision != p.QuestionRevision ||
		g.Suite == nil || g.Suite.SuiteID != p.SuiteID || g.Suite.SuiteRevision != p.SuiteRevision ||
		g.PendingQuestion != nil {
		m.board.notice = "原目标、问题、套件或工作区已变更，请刷新看板。"
		return nil
	}
	cmd := m.openBoardCodingForm(g, msg.backTo)
	if m.mode == modeTasks && m.tasks.boardBinding != nil {
		m.tasks.boardBinding.plan = &p
		m.status = "已恢复原目标的规划。核对执行条件后按 Enter 查看确认页。"
	}
	return cmd
}

func boardPlanReviewLines(plan *uiprotocol.GoalsPlanResumeOut) []string {
	reply := []string{plan.Answer.Text, plan.Answer.CustomText}
	for _, option := range plan.Answer.Options {
		reply = append(reply, option.Label)
	}
	lines := []string{
		"原目标：" + SafeText(firstNonEmpty(plan.Goal.Objective, "尚未记录目标正文")),
		"验收标准：" + SafeText(firstNonEmpty(strings.Join(plan.Goal.Acceptance, "；"), "尚未记录可观察的验收标准")),
		"原问题：" + SafeText(plan.Question),
		"答复范围：" + SafeText(strings.TrimSpace(strings.Join(reply, " "))),
		fmt.Sprintf("目标规格 r%d · 问题 %s", plan.SpecRevision, SafeText(plan.QuestionID)),
		"委托：" + SafeText(plan.Wait.DelegationID) + " · 等待点：" + SafeText(plan.Wait.WaitPoint),
		"规划摘要：" + SafeText(plan.PlanDigest),
		"通用编程适用于登记工程内的代码与检查。附加能力须有对应的登记和验收依据，缺少依据时仍待核验。",
	}
	if plan.Replayed {
		lines = append(lines, "已取回原回执："+SafeText(plan.ResumedAt))
	}
	if plan.Suggestion != nil {
		lines = append(lines, "套件依据："+SafeText(plan.Suggestion.Reason))
	}
	for _, check := range plan.Goal.RequiredChecks {
		lines = append(lines, "必验项："+SafeText(check.Label)+" · 核验范围 "+SafeText(check.Scope)+" · 验收器 "+SafeText(firstNonEmpty(check.VerifierRef, "未登记")))
	}
	if plan.Execution == nil || len(plan.Execution.Combinations) == 0 {
		lines = append(lines, "核验方法：本次规划尚未记录可用的方法。")
	}
	if plan.Execution != nil {
		for _, combo := range plan.Execution.Combinations {
			lines = append(lines, "已登记组合："+SafeText(firstNonEmpty(combo.WorkspaceLabel, combo.WorkspaceRef))+
				" · "+SafeText(firstNonEmpty(combo.VerifierLabel, combo.VerifierRef)))
			if len(combo.Checks) > 0 {
				lines = append(lines, "验收检查名称："+SafeText(strings.Join(combo.Checks, "、")))
			}
		}
		if len(plan.Execution.Combinations) > 0 {
			lines = append(lines, "核验方法：尚未记录具体核验方法")
		}
		for _, gap := range plan.Execution.Gaps {
			lines = append(lines, "能力缺口："+SafeText(gap))
		}
	}
	return append(lines, "实际证据：此处是规划回执，独立核验结果在交付复核时展示。")
}

type boardPlanBudgetMsg struct {
	backend int
	command string
	out     uiprotocol.TaskBudgetGetOut
	err     error
}

func (m *model) startBoardPlanBudget(args *uiprotocol.GoalsStartArgs) tea.Cmd {
	client, _, _, _, gen := m.boardBackend()
	m.tasks.planBudgetPending = args.CommandID
	m.status = "正在核对任务参考预算…"
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	m.trackCancel(cancel)
	return callRPC(ctx, cancel, client, uiprotocol.FuncTaskBudgetGet, uiprotocol.TaskBudgetGetArgs{
		ExpectedWorkspaceID: args.ExpectedWorkspaceID, ExpectedGoalID: args.GoalID,
		GoalID: args.GoalID, ProfileRef: args.ProfileRef, WorkspaceRef: args.WorkspaceRef, VerifierRef: args.VerifierRef,
	}, func(out uiprotocol.TaskBudgetGetOut, err error) tea.Msg {
		return boardPlanBudgetMsg{gen, args.CommandID, out, err}
	})
}

func (m *model) handleBoardPlanBudget(msg boardPlanBudgetMsg) {
	if m.tasks.planBudgetPending != msg.command {
		return
	}
	m.tasks.planBudgetPending = ""
	pending := &m.tasks.pending
	args, ok := pending.args.(*uiprotocol.GoalsStartArgs)
	if !ok || pending.commandID != msg.command || pending.phase != commandConfirming ||
		m.mode != modeTasks || m.tasks.screen != taskScreenConfirm {
		return
	}
	out := msg.out
	if msg.err != nil || msg.backend != m.boardBackendGen() || out.InstanceID != args.ExpectedBackendInstanceID ||
		out.Refs.WorkspaceID != args.ExpectedWorkspaceID || out.Refs.GoalID != args.GoalID ||
		out.Refs.WorkspaceRef != args.WorkspaceRef || out.Refs.VerifierRef != args.VerifierRef ||
		out.Model.ProfileRef != args.ProfileRef || !out.ReferenceOnly || out.AutoCharge {
		m.retirePendingCommand()
		m.tasks.screen = taskScreenForm
		m.status = "未能核对所选执行组合的参考预算。请重新核对执行条件。"
		if msg.err != nil {
			m.status += " " + SafeText(msg.err.Error())
		}
		return
	}
	args.BudgetPolicy = out.EffectivePolicy
	if args.BudgetPolicy == nil {
		args.BudgetPolicy = &uiprotocol.TaskBudgetPolicy{}
	}
	m.status = "已核对任务参考预算。按 Enter 明确确认执行，按 Esc 返回表单。"
}

func boardPlanBudgetLines(policy *uiprotocol.TaskBudgetPolicy) []string {
	if policy == nil {
		return []string{"任务预算：等待核对后台当前默认策略。"}
	}
	if !policy.Enabled {
		return []string{"任务预算：当前没有启用参考金额或时长限制。"}
	}
	lines := []string{"任务预算：本机参考策略。"}
	if policy.CostEnabled {
		limit := "仅提醒"
		if policy.CostLimitMicros > 0 {
			limit = budgetMoney(policy.Currency, policy.CostLimitMicros)
		}
		lines = append(lines, "参考金额上限："+limit)
	}
	for _, row := range []struct {
		name string
		ms   int64
	}{{"单次调用超时", policy.CallTimeoutMs}, {"无进展超时", policy.IdleTimeoutMs}, {"累计时长上限", policy.MaxCumulativeMs}} {
		if row.ms > 0 {
			lines = append(lines, fmt.Sprintf("%s：%d ms", row.name, row.ms))
		}
	}
	return lines
}
