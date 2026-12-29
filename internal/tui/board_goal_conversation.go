package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const goalConversationPage = 20

type boardConversationKey struct {
	workspace, goal, agent string
}

type boardConversation struct {
	input     chatInput
	turns     []uiprotocol.GoalConversationTurn
	context   *[]string
	quote     *uiprotocol.BudgetQuote
	quoted    uiprotocol.GoalConversationSendArgs
	commandID string
	busy      bool
	loaded    bool
	more      bool
	after     uint64
	at        int
	offset    int
}

type boardConversationMsg struct {
	key      boardConversationKey
	gen      int
	instance string
	sent     *uiprotocol.GoalConversationSendArgs
	lookup   string
	limit    int
	out      uiprotocol.GoalConversationOut
	err      error
}

func boardConversationAgents(caps uiprotocol.CapabilitiesOut) []string {
	if caps.Chat.GoalConversation == nil ||
		!slices.Contains(caps.Functions, uiprotocol.FuncGoalConversationSend) ||
		!slices.Contains(caps.Functions, uiprotocol.FuncGoalConversationGet) {
		return nil
	}
	return caps.Chat.GoalConversation.AgentRefs
}

func (m *model) openBoardGoalConversation(back boardScreen) tea.Cmd {
	g, ok := m.requireBoardGoal("请先选择原目标。")
	if !ok {
		return nil
	}
	_, caps, instance, workspace, _ := m.boardBackend()
	agents := boardConversationAgents(caps)
	if len(agents) == 0 || workspace == "" || instance == "" {
		m.board.notice = "此工作区暂无登记可用的原目标顾问。"
		return nil
	}
	m.board.conversationBack = back
	m.board.screen = boardScreenGoalConversation
	key := m.board.conversationKey
	agent := agents[0]
	if key.goal == g.ID && key.workspace == workspace && slices.Contains(agents, key.agent) {
		agent = key.agent
	}
	return m.selectBoardConversation(boardConversationKey{workspace, g.ID, agent}, true)
}

func (m *model) selectBoardConversation(key boardConversationKey, seed bool) tea.Cmd {
	if m.board.conversations == nil {
		m.board.conversations = make(map[boardConversationKey]*boardConversation)
	}
	c := m.board.conversations[key]
	if c == nil {
		c = &boardConversation{input: newChatInput()}
		if seed {
			c.input.SetValue(m.board.chatDraft)
		}
		m.board.conversations[key] = c
	}
	m.board.conversationKey = key
	c.turns, c.loaded, c.more, c.after, c.at, c.offset = nil, false, false, 0, 0, 0
	m.board.notice = ""
	if c.quoted.ExpectedBackendInstanceID != m.boardInstanceID() {
		c.quote = nil
	}
	return tea.Batch(c.input.Focus(), m.boardConversationRPC(nil, "", 0))
}

func (m *model) boardConversationRPC(sent *uiprotocol.GoalConversationSendArgs, lookup string, after uint64) tea.Cmd {
	key := m.board.conversationKey
	c := m.board.conversations[key]
	client, caps, instance, workspace, gen := m.boardBackend()
	g, selected := m.selectedBoardGoal()
	if c == nil || c.busy || !selected || key.goal != g.ID || workspace == "" ||
		workspace != key.workspace || instance == "" || !slices.Contains(boardConversationAgents(caps), key.agent) {
		return nil
	}
	c.busy = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	m.trackCancel(cancel)
	result := boardConversationMsg{key: key, gen: gen, instance: instance, sent: sent, lookup: lookup}
	if sent != nil {
		c.commandID, c.quote = sent.CommandID, nil
		return callRPC(ctx, cancel, client, uiprotocol.FuncGoalConversationSend, *sent,
			func(out uiprotocol.GoalConversationOut, err error) tea.Msg {
				result.out, result.err = out, err
				return result
			})
	}
	args := uiprotocol.GoalConversationGetArgs{
		ExpectedWorkspaceID: workspace, ExpectedBackendInstanceID: instance,
		GoalID: key.goal, AgentRef: key.agent, CommandID: lookup,
	}
	if lookup == "" {
		args.AfterSequence, args.Limit = after, goalConversationPage
	}
	return func() tea.Msg {
		defer cancel()
		for {
			var out uiprotocol.GoalConversationOut
			err := client.Call(ctx, uiprotocol.FuncGoalConversationGet, args, &out)
			if errors.Is(err, uiclient.ErrResponseTooLarge) && args.Limit > 1 {
				args.Limit /= 2
				continue
			}
			result.out, result.err, result.limit = out, err, args.Limit
			return result
		}
	}
}

func (m *model) applyBoardConversation(msg boardConversationMsg) tea.Cmd {
	c := m.board.conversations[msg.key]
	if c == nil {
		return nil
	}
	c.busy = false
	current := m.mode == modeBoard && m.board.screen == boardScreenGoalConversation && m.board.conversationKey == msg.key
	if msg.gen != m.boardBackendGen() || msg.instance != m.boardInstanceID() {
		return nil
	}
	notice := func(text string) {
		if current {
			m.board.notice = text
		}
	}
	if msg.err != nil {
		var problem *uiclient.Error
		if msg.sent != nil && errors.As(msg.err, &problem) {
			rejected := problem.Status >= 400 && problem.Status < 500 &&
				problem.Status != 408 && problem.Status != 429 && !problem.Retryable &&
				problem.Code != uiprotocol.CodeBackendChanged && problem.Code != uiprotocol.CodeUnauthenticated &&
				problem.Code != uiprotocol.CodeConflict
			if problem.Code == uiprotocol.CodeBusy || rejected {
				c.commandID = ""
			}
		}
		notice("原目标对话请求未完成。" + SafeText(msg.err.Error()))
		return nil
	}
	out := msg.out
	if out.InstanceID != msg.instance || out.WorkspaceID != msg.key.workspace ||
		out.GoalID != msg.key.goal || out.AgentRef != msg.key.agent {
		notice("回执的后台、工作区、目标或顾问绑定已变更。")
		return nil
	}
	if msg.sent != nil && out.Budget != nil && out.Budget.NeedsConfirmation && len(out.Turns) == 0 {
		c.commandID, c.quote, c.quoted = "", out.Budget, *msg.sent
		notice("本次消息费用待确认。F9 确认，F10 取消报价。")
		return nil
	}
	if msg.sent == nil && msg.lookup == "" {
		c.loaded, c.more = true, len(out.Turns) == msg.limit
		if n := len(out.Turns); n > 0 {
			c.after = out.Turns[n-1].Sequence
		}
	}
	for _, turn := range out.Turns {
		idx := slices.IndexFunc(c.turns, func(old uiprotocol.GoalConversationTurn) bool { return old.CommandID == turn.CommandID })
		if idx < 0 {
			c.turns = append(c.turns, turn)
		} else {
			c.turns[idx] = turn
		}
		if turn.CommandID == c.commandID && turn.Status != "pending" {
			c.commandID = ""
			if turn.Status == "completed" {
				c.input.SetValue("")
			}
		}
	}
	slices.SortFunc(c.turns, func(a, b uiprotocol.GoalConversationTurn) int {
		switch {
		case a.Sequence < b.Sequence:
			return -1
		case a.Sequence > b.Sequence:
			return 1
		default:
			return 0
		}
	})
	if msg.sent != nil || msg.lookup != "" {
		command := msg.lookup
		if msg.sent != nil {
			command = msg.sent.CommandID
		}
		if idx := slices.IndexFunc(c.turns, func(turn uiprotocol.GoalConversationTurn) bool { return turn.CommandID == command }); idx >= 0 {
			c.at, c.offset = idx, 0
		}
	}
	notice("")
	return nil
}

func (m *model) updateBoardConversationInput(msg tea.Msg) tea.Cmd {
	c := m.board.conversations[m.board.conversationKey]
	if c == nil || c.busy || c.commandID != "" {
		return nil
	}
	before := c.input.Value()
	var cmd tea.Cmd
	c.input, cmd = c.input.Update(msg)
	if c.input.Value() != before {
		c.quote = nil
	}
	return cmd
}

func (m *model) handleBoardConversationKey(msg tea.KeyPressMsg) tea.Cmd {
	key := m.board.conversationKey
	c := m.board.conversations[key]
	if c == nil {
		return nil
	}
	g, _ := m.selectedBoardGoal()
	_, caps, instance, _, _ := m.boardBackend()
	switch msg.String() {
	case "esc":
		m.board.screen, m.board.notice = m.board.conversationBack, ""
	case "f2":
		agents := boardConversationAgents(caps)
		if len(agents) > 1 {
			key.agent = agents[(slices.Index(agents, key.agent)+1)%len(agents)]
			return m.selectBoardConversation(key, false)
		}
	case "f3", "f4":
		if len(c.turns) > 0 {
			delta := 1
			if msg.String() == "f3" {
				delta = -1
			}
			c.at, c.offset = clampInt(c.at+delta, 0, len(c.turns)-1), 0
		}
	case "pgup":
		c.offset = max(0, c.offset-4)
	case "pgdown":
		c.offset += 4
	case "f5", "f6", "ctrl+space":
		if c.busy || c.commandID != "" {
			return nil
		}
		switch msg.String() {
		case "f5":
			c.context = nil
		case "f6":
			c.context = &[]string{}
		default:
			if len(c.turns) == 0 || c.turns[c.at].Status != "completed" {
				return nil
			}
			id := c.turns[c.at].CommandID
			var ids []string
			if c.context != nil {
				ids = slices.Clone(*c.context)
			}
			if i := slices.Index(ids, id); i >= 0 {
				ids = slices.Delete(ids, i, i+1)
			} else if len(ids) < 8 {
				ids = append(ids, id)
			} else {
				m.board.notice = "每条消息最多选择 8 份回执。"
				return nil
			}
			c.context = &ids
		}
		c.quote = nil
	case "ctrl+r":
		if c.busy {
			return nil
		}
		c.quote = nil
		c.turns, c.loaded, c.more, c.after, c.at, c.offset = nil, false, false, 0, 0, 0
		return tea.Batch(m.startBoardLoad(), m.boardConversationRPC(nil, "", 0))
	case "f7":
		if c.more {
			return m.boardConversationRPC(nil, "", c.after)
		}
	case "f8":
		command := c.commandID
		if command == "" && len(c.turns) > 0 {
			command = c.turns[c.at].CommandID
		}
		if command != "" {
			return m.boardConversationRPC(nil, command, 0)
		}
	case "f9":
		if c.quote != nil && c.quote.ApprovalID != "" && c.quoted.GoalRevision == g.SpecRevision &&
			c.quoted.ExpectedBackendInstanceID == instance && c.commandID == "" {
			args := c.quoted
			args.BudgetApproval = c.quote.ApprovalID
			return m.boardConversationRPC(&args, "", 0)
		}
	case "f10":
		c.quote = nil
		m.board.notice = ""
	case "enter":
		if c.busy || c.commandID != "" || c.quote != nil || !c.loaded {
			return nil
		}
		text := c.input.Value()
		if strings.TrimSpace(text) == "" || len(text) > uiprotocol.GoalConversationTextMaxBytes {
			m.board.notice = "请输入消息，最多 8192 字节。草稿已保留。"
			return nil
		}
		command := newCommandID()
		if command == "" {
			m.board.notice = "无法生成命令编号。"
			return nil
		}
		return m.boardConversationRPC(&uiprotocol.GoalConversationSendArgs{
			ExpectedWorkspaceID: key.workspace, ExpectedBackendInstanceID: instance, GoalID: key.goal, AgentRef: key.agent,
			GoalRevision: g.SpecRevision, CommandID: command, Text: text, ContextCommandIDs: c.context,
		}, "", 0)
	default:
		return m.updateBoardConversationInput(msg)
	}
	return nil
}

func (m *model) renderBoardGoalConversation() (string, *tea.Cursor) {
	key := m.board.conversationKey
	c := m.board.conversations[key]
	g, _ := m.selectedBoardGoal()
	if c == nil {
		return "", nil
	}
	w, h := max(m.width-2, 12), m.listHeight()
	c.input.Resize(w, min(4, max(h/4, 1)))
	input := c.input.View()
	inputHeight := strings.Count(input, "\n") + 1
	contextLabel := "最近 3 条回执"
	if c.context != nil {
		contextLabel = "仅目标和标签"
		if len(*c.context) > 0 {
			contextLabel = fmt.Sprintf("已选 %d 份回执", len(*c.context))
		}
	}
	header := []string{
		fmt.Sprintf("原目标对话 · %s · %s · 规格 %d", SafeText(g.Title), SafeText(key.agent), g.SpecRevision),
		"当前上下文：" + contextLabel,
	}
	if c.busy {
		header = append(header, "正在读取原目标对话回执。")
	} else if c.commandID != "" {
		header = append(header, "F8 核对原命令 "+SafeText(c.commandID))
	}
	if c.quote != nil {
		amount := "金额未知"
		if c.quote.Known {
			amount = budgetMoney(c.quote.Currency, c.quote.Amount)
		}
		header = append(header, "F9 确认 / F10 取消 · 本次消息费用 "+amount+" · "+SafeText(c.quote.Reason))
	}
	var lines []string
	if len(c.turns) == 0 {
		lines = []string{"暂无历史回执。"}
	} else {
		turn := c.turns[c.at]
		label := map[string]string{"completed": "已完成", "pending": "等待回执", "failed": "未完成", "unconfirmed": "结果未确认"}
		picked := ""
		if c.context != nil && slices.Contains(*c.context, turn.CommandID) {
			picked = " · 已选"
		}
		head := fmt.Sprintf("历史 %d/%d · 轮次 %d · %s · 规格 %d%s", c.at+1, len(c.turns), turn.Sequence, label[turn.Status], turn.GoalRevision, picked)
		header = append(header, head)
		lines = append(lines, wrap("命令 "+SafeText(turn.CommandID), w)...)
		lines = append(lines, wrap("你 › "+SafeText(turn.Input), w)...)
		lines = append(lines, wrap("顾问 › "+SafeText(turn.Reply), w)...)
		for _, source := range turn.ContextSources {
			lines = append(lines, wrap(fmt.Sprintf("来源 %s %s · 修订 %d · %s", SafeText(source.Source), SafeText(source.Ref), source.Revision, SafeText(source.Reason)), w)...)
		}
		if run := turn.Run; run != nil {
			lines = append(lines, wrap(fmt.Sprintf("运行 %s · 启动 %s · 模型调用 %d · 边界已验证 %t · 已确认停止 %t", SafeText(run.RunID), SafeText(run.GuestBootID), run.ModelCalls, run.BoundaryVerified, run.StopConfirmed), w)...)
		}
	}
	room := max(h-inputHeight-len(header), 0)
	c.offset = clampInt(c.offset, 0, max(len(lines)-room, 0))
	content := append(header, slicePaddedLines(lines, c.offset, room, w, " ")...)
	content = append(content, strings.Split(input, "\n")...)
	cursor := c.input.Cursor()
	if cursor != nil {
		cursor.Y += len(header) + room + 1
	}
	return fitLines(content, h, m.width), cursor
}
