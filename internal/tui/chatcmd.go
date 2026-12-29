package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// chatMenuState 是默认输入框的即时候选与命令提示层，复用 grammar/selector 的 Match、Candidate 与代次模型。
type chatMenuState struct {
	candidateMenu
	dismissed     bool
	dismissVal    string
	dismissPos    int
	aliasOf       string
	detailSuiteID string
	detailLines   []string
}

type chatMenuMsg struct {
	gen        int
	candidates []Candidate
	gaps       []string
}

type chatCmdKind int

const (
	chatCmdNone chatCmdKind = iota
	chatCmdGoal
	chatCmdBadGoal
	chatCmdSelector
	chatCmdUnresolved
)

type chatParsed struct {
	kind     chatCmdKind
	goal     GoalCommand
	match    Match
	aliasOf  string
	rawToken string
	rawOp    opDef
}

// pluralResourceAlias 仅兼容用户常见复数输入，识别后指向规范单数对象并提示规范拼写，避免误发给聊天模型。
var pluralResourceAlias = map[string]Resource{
	"tasks": ResTask, "agents": ResAgent, "suites": ResSuite,
	"sessions": ResSession, "files": ResFile, "skills": ResSkill,
}

func chatOpLookup(c byte) (opDef, bool) { return opByKeyIn(taskOps, c) }

// parseChatInput 在单行默认输入框中识别 G/ 目标命令、选择语法与未解析命令入口。
// 输入时只看光标左侧；提交时（forSubmit=true）若光标左侧未命中则补查整行，防止移动光标绕过拦截。
// 多行草稿整体作为自然语言，避免把正文中的命令示例当成本地命令。
func parseChatInput(text string, cursor int, forSubmit bool) chatParsed {
	if strings.ContainsAny(text, "\r\n") {
		return chatParsed{kind: chatCmdNone}
	}
	trimmed := strings.TrimLeft(text, " \t")
	if goal, ok := ParseGoalCommand(text); ok {
		return chatParsed{kind: chatCmdGoal, goal: goal}
	}
	if strings.HasPrefix(trimmed, "G/") {
		return chatParsed{kind: chatCmdBadGoal, rawToken: trimmed}
	}
	if parsed := matchChatSelector(text, cursor); parsed.kind != chatCmdNone {
		return parsed
	}
	if forSubmit && cursor < len(text) {
		if parsed := matchChatSelector(text, len(text)); parsed.kind != chatCmdNone {
			return parsed
		}
	}
	return chatParsed{kind: chatCmdNone}
}

func matchChatSelector(text string, cursor int) chatParsed {
	se, ok := scanCommandToken(text, cursor, chatOpLookup)
	if !ok {
		return chatParsed{kind: chatCmdNone}
	}
	if se.emptyRest {
		return chatParsed{kind: chatCmdSelector, match: Match{Operation: se.op.op, Span: se.span}}
	}
	if se.spaceAfterAt {
		return chatParsed{kind: chatCmdUnresolved, rawOp: se.op, rawToken: string(se.op.key) + "@"}
	}
	m := Match{Operation: se.op.op, Span: se.span}
	applyMatchTail(&m, se.tail)
	switch {
	case se.name == "":
		return chatParsed{kind: chatCmdSelector, match: m}
	case resourceByNameOK(se.name):
		m.Resource = Resource(se.name)
		return chatParsed{kind: chatCmdSelector, match: m}
	case len(resourcesWithPrefix(se.name)) > 0:
		m.TypePrefix = se.name
		return chatParsed{kind: chatCmdSelector, match: m}
	case strings.Contains(se.name, ".") && !strings.HasPrefix(se.tail, "#"):
		// 含点号且无 # 的段落按域名/邮箱放行，不拦截普通自然语言里的邮箱地址。
		return chatParsed{kind: chatCmdNone}
	}
	if canonical, ok := pluralResourceAlias[se.name]; ok {
		m.Resource = canonical
		return chatParsed{kind: chatCmdSelector, match: m, aliasOf: se.name}
	}
	return chatParsed{kind: chatCmdUnresolved, rawOp: se.op, rawToken: string(se.op.key) + "@" + se.name}
}

func (m *model) invalidateChatMenu() { m.chat.menu.invalidate() }

func (m *model) resetChatMenu(dismiss bool, notice string) {
	st := &m.chat.menu
	st.resetBase()
	st.dismissed, st.aliasOf, st.detailSuiteID, st.detailLines = dismiss, "", "", nil
	if dismiss {
		st.dismissVal, st.dismissPos = m.chat.input.Value(), m.chat.input.Position()
	}
	if notice != "" {
		m.chat.notice = notice
	}
}

func (m *model) closeChatMenu(notice string)   { m.resetChatMenu(false, notice) }
func (m *model) dismissChatMenu(notice string) { m.resetChatMenu(true, notice) }

func (m *model) setChatMenuNote(note string) {
	st := &m.chat.menu
	st.resetBase()
	st.active, st.aliasOf, st.note = true, "", note
	st.detailSuiteID, st.detailLines = "", nil
}

func (m *model) chatMenuCanAdoptObject() bool {
	st := &m.chat.menu
	if !st.active || st.match.Resource != "" {
		return false
	}
	cand, ok := st.selected()
	return ok && cand.Provider == "对象"
}

func (m *model) moveChatMenu(delta int) {
	st := &m.chat.menu
	if len(st.detailLines) > 0 && len(st.candidates) > 1 {
		st.detailSuiteID, st.detailLines, st.note = "", nil, ""
	}
	st.move(delta)
}

func (m *model) syncChatMenu() tea.Cmd {
	st := &m.chat.menu
	value, pos := m.chat.input.Value(), m.chat.input.Position()
	if st.dismissed {
		if value == st.dismissVal && pos == st.dismissPos {
			return nil
		}
		st.dismissed = false
	}
	parsed := parseChatInput(value, byteOffset(value, pos), false)
	switch parsed.kind {
	case chatCmdNone:
		if st.active {
			m.closeChatMenu("")
		}
		return nil
	case chatCmdGoal:
		m.setChatMenuNote(m.chatGoalHint(parsed.goal))
		return nil
	case chatCmdBadGoal:
		m.setChatMenuNote("G/ 目标命令：G/add 内容 · G/edit · G/off · G/on · G/esc（不会发给聊天模型，Esc 收起）")
		return nil
	case chatCmdUnresolved:
		m.setChatMenuNote(fmt.Sprintf("未识别的命令 %s：请写完整对象名（如 L@task、L@agent、L@session），不会发给聊天模型；Esc 收起", SafeText(parsed.rawToken)))
		return nil
	}
	match := parsed.match
	if st.active && st.match == match && st.aliasOf == parsed.aliasOf {
		return nil
	}
	st.resetBase()
	st.active, st.match, st.aliasOf = true, match, parsed.aliasOf
	st.detailSuiteID, st.detailLines = "", nil
	switch {
	case match.Resource == "":
		st.candidates = m.chatObjectCandidates(match)
		st.note = chatOpDisplay(match.Operation) + "：↑↓ 选择对象 · Enter/Tab 补全 · Esc 收起并保留草稿"
		return nil
	case match.Operation == OpHelp:
		st.note = chatHelpNote(match.Resource)
		return nil
	case match.Resource == ResTask:
		return m.syncChatTaskMenu(match, parsed.aliasOf)
	case match.Resource == ResAgent:
		return m.syncChatAgentMenu(match)
	case match.Resource == ResSuite:
		return m.syncChatSuiteMenu(match, parsed.aliasOf)
	case comboWired(match.Operation, match.Resource):
		return m.startChatResourceLookup(match)
	default:
		st.note = notWiredNote(match.Operation, match.Resource) + "（不会发给聊天模型）"
		return nil
	}
}

var chatGoalHints = map[GoalVerb]string{
	GoalEdit:   "G/edit：Enter 打开当前目标的编辑表单（运行中不可改写）",
	GoalOff:    "G/off：Enter 进入暂停目标确认页（需要后台检查点暂停能力）",
	GoalOn:     "G/on：Enter 进入继续目标确认页（基于检查点新建运行）",
	GoalCancel: "G/esc：Enter 进入取消当前目标确认页（键盘 Esc 不取消目标）",
}

func (m *model) chatGoalHint(goal GoalCommand) string {
	if !m.boardCaps().Tasks.ExecutionAvailable {
		return m.taskUnavailableNotice("G/" + string(goal.Verb))
	}
	if goal.Verb == GoalAdd {
		if m.tasks.taskID == "" {
			return "G/add：Enter 打开新建任务表单并预填（确认前不提交）"
		}
		return "G/add：Enter 进入当前目标 " + SafeText(m.tasks.taskID) + " 的追加确认页"
	}
	return firstNonEmpty(chatGoalHints[goal.Verb], "G/ 目标命令")
}

func chatOpDisplay(op Operation) string {
	if op == OpRetry {
		return "R@ 重试"
	}
	return opLabel(op)
}

var chatResourceHelpNotes = map[Resource]string{
	ResTask:  "task（目标）已接入：可在原对话提出任务、查看方案与执行组合并确认后自动准备服务；执行服务就绪后也可使用 N@、L@、V@、R@ 及 G/add、G/edit、G/off、G/on、G/esc",
	ResAgent: "agent（Agent）已接入：L@ 列出基础 Agent 与编码档位、U@ 选用默认档位或未发送对话的基础 Agent",
	ResSuite: "suite（能力套件）已接入：L@suite 列出预置套件、V@suite 查看版本、交付物与副作用、U@suite 转入看板为已选目标选用（选中不自动执行，未发送给聊天模型）",
}

func chatHelpNote(res Resource) string {
	if note, ok := chatResourceHelpNotes[res]; ok {
		return note
	}
	return helpNote(res)
}

var chatOpPriorities = map[Operation][]Resource{
	OpNew:   {ResTask},
	OpRetry: {ResTask},
	OpUse:   {ResSuite, ResAgent, ResSession, ResFile, ResSkill, ResKg},
	OpView:  {ResSuite, ResTask, ResSession, ResFile, ResSkill, ResKg},
}

func (m *model) chatObjectCandidates(match Match) []Candidate {
	priority := chatOpPriorities[match.Operation]
	if len(priority) == 0 {
		priority = []Resource{ResSuite, ResTask, ResAgent, ResSession, ResFile, ResSkill, ResKg}
	}
	seen := map[Resource]bool{}
	ordered := make([]resDef, 0, len(resources))
	for _, res := range priority {
		if def, ok := resourceByName(string(res)); ok && strings.HasPrefix(string(def.name), match.TypePrefix) {
			ordered = append(ordered, def)
			seen[res] = true
		}
	}
	for _, def := range resourcesWithPrefix(match.TypePrefix) {
		if !seen[def.name] {
			ordered = append(ordered, def)
		}
	}
	out := make([]Candidate, 0, len(ordered))
	for _, def := range ordered {
		out = append(out, Candidate{
			Resource: def.name, Provider: "对象", ID: string(def.name), Label: string(def.name),
			Detail: m.chatObjectDetail(match.Operation, def),
		})
	}
	return out
}

var chatTaskOpDetails = map[Operation]string{
	OpNew:   "任务 · 打开新建任务表单（确认前不提交）",
	OpList:  "目标 · 列出后台持久目标",
	OpView:  "目标 · 查看目标详情、权限与产物",
	OpRetry: "目标 · 读取目标并准备重试确认",
	OpHelp:  "目标 · 查看目标命令说明",
}

func (m *model) chatObjectDetail(op Operation, def resDef) string {
	switch def.name {
	case ResTask:
		tc := m.boardCaps().Tasks
		if !tc.ExecutionAvailable {
			if isExplicitTaskUnavailableReason(tc.Reason) {
				return "目标 · 暂不可用：" + clip(SafeText(tc.Reason), 48)
			}
			return "目标 · 执行服务尚未启动（原对话提出任务、查看方案，确认后自动准备并提交）"
		}
		return firstNonEmpty(chatTaskOpDetails[op], "目标 · 该操作暂未接入")
	case ResAgent:
		if op == OpList || op == OpUse || op == OpHelp {
			tc := m.boardCaps().Tasks
			suffix := "（执行服务尚未启动，原对话确认任务后自动准备编码档位）"
			if tc.ExecutionAvailable {
				suffix = " + 持久执行编码档位"
			} else if isExplicitTaskUnavailableReason(tc.Reason) {
				suffix = "（编码档位暂不可用：" + clip(SafeText(tc.Reason), 36) + "）"
			}
			return fmt.Sprintf("Agent · 基础对话 %d 个%s", len(m.chat.agents), suffix)
		}
	case ResSuite:
		if op == OpList || op == OpView || op == OpUse || op == OpHelp {
			return fmt.Sprintf("能力套件 · 预置 %d 个（选中不自动执行）", len(m.boardSuites()))
		}
	case ResSession:
		if comboWired(op, ResSession) {
			return "会话 · 当前工作区只读历史（不发给模型）"
		}
	case ResFile, ResSkill:
		if comboWired(op, def.name) {
			return def.label + " · 当前工作区只读来源"
		}
	case ResKg:
		if comboWired(op, ResKg) {
			if !m.caps.Knowledge.Configured {
				return "知识 · 后台未登记知识服务"
			}
			return "知识 · 需输入关键词检索"
		}
	default:
		if op == OpHelp {
			return def.label + " · 查看说明"
		}
		return def.label + " · 暂未接入"
	}
	return def.label + " · 该操作暂未接入"
}

func (m *model) syncChatTaskMenu(match Match, aliasOf string) tea.Cmd {
	st := &m.chat.menu
	if !m.boardCaps().Tasks.ExecutionAvailable {
		st.note = m.taskUnavailableNotice(chatOpDisplay(match.Operation) + " task")
		return nil
	}
	prefix := ""
	if aliasOf != "" {
		prefix = fmt.Sprintf("规范拼法为 task（已识别 %s）· ", SafeText(aliasOf))
	}
	switch match.Operation {
	case OpNew:
		st.note = prefix + "新建编码目标：Enter 打开目标表单并预填（确认前不提交）"
		return nil
	case OpList:
		return m.startChatTaskLookup(match)
	case OpView, OpRetry:
		if match.ExplicitID != "" {
			if match.Operation == OpView {
				st.note = prefix + "查看目标 " + SafeText(match.ExplicitID) + "：Enter 打开目标详情"
			} else {
				st.note = prefix + "重试目标 " + SafeText(match.ExplicitID) + "：Enter 读取目标详情，确认后才重试"
			}
			return nil
		}
		return m.startChatTaskLookup(match)
	}
	st.note = notWiredNote(match.Operation, ResTask) + "（不会发给聊天模型）"
	return nil
}

func (m *model) startChatTaskLookup(match Match) tea.Cmd {
	ctx, cancel, gen := m.chat.menu.beginLookup()
	client, _, expectedInst, _, _ := m.boardBackend()
	return callRPC(ctx, cancel, client, uiprotocol.FuncTasksList,
		uiprotocol.TasksListArgs{Query: match.queryOrID(), Limit: taskListLimit},
		func(res uiprotocol.TasksListOut, err error) tea.Msg {
			if err != nil {
				return chatMenuMsg{gen: gen, gaps: []string{"目标列表读取失败：" + err.Error()}}
			}
			if reason, bad := validateBackendIdentity(expectedInst, res.Base.InstanceID, "", nil); bad {
				return chatMenuMsg{gen: gen, gaps: []string{reason}}
			}
			out := make([]Candidate, 0, len(res.Tasks))
			for _, item := range res.Tasks {
				out = append(out, Candidate{
					Resource: ResTask, Provider: "目标", ID: item.TaskID, Label: item.TaskID,
					Detail: item.Stage + " · " + firstNonEmpty(item.Goal, "（无目标）"),
				})
			}
			return chatMenuMsg{gen: gen, candidates: out}
		})
}

func (m *model) syncChatAgentMenu(match Match) tea.Cmd {
	if match.Operation != OpList && match.Operation != OpUse {
		m.chat.menu.note = notWiredNote(match.Operation, ResAgent) + "（不会发给聊天模型）"
		return nil
	}
	m.refreshChatAgentMenu()
	if m.boardCaps().Tasks.ExecutionAvailable && !m.tasks.optionsLoaded {
		return m.startTaskOptions()
	}
	return nil
}

func matchesNeedle(needle string, parts ...string) bool {
	if needle == "" {
		return true
	}
	for _, p := range parts {
		if strings.Contains(strings.ToLower(p), needle) {
			return true
		}
	}
	return false
}

func (m *model) refreshChatAgentMenu() {
	st := &m.chat.menu
	needle := strings.ToLower(strings.TrimSpace(st.match.queryOrID()))
	out := []Candidate{}
	for i, a := range m.chat.agents {
		if !matchesNeedle(needle, a.Ref, a.Label, a.DefaultModel) {
			continue
		}
		roleLabel := "L3 基础顾问"
		providerLabel := "L3 顾问"
		if a.Ref == uiprotocol.ChatAgentRefL3Model {
			roleLabel = "L3 独立模型"
			if a.DefaultModel != "" {
				roleLabel += "（" + a.DefaultModel + "）"
			}
		} else if m.chat.l3 != nil && m.chat.l3.Mode == uiprotocol.ChatL3ModeFixedAdviser && a.Ref == m.chat.l3.AdviserAgent && m.chat.l3.Model != "" {
			roleLabel = "L3 固定顾问（" + m.chat.l3.Model + "）"
		}
		detail := roleLabel + " · 可用"
		if !a.Available {
			detail = roleLabel + " · 不可用：" + a.UnavailableReason
		} else if i == m.chat.agent {
			detail = roleLabel + " · 当前选中"
		}
		out = append(out, Candidate{Resource: ResAgent, Provider: providerLabel, ID: a.Ref, Label: a.Ref, Detail: detail})
	}
	tc := m.boardCaps().Tasks
	if tc.ExecutionAvailable {
		for i, p := range m.tasks.options.Profiles {
			if !matchesNeedle(needle, p.Ref, p.Label, p.Agent, p.Model) {
				continue
			}
			detail := "L2 编码档位 · " + p.Model
			if !p.Available {
				detail += " · 不可用：" + p.UnavailableReason
			} else if i == m.tasks.profileIdx {
				detail += " · 当前默认"
			}
			out = append(out, Candidate{Resource: ResAgent, Provider: "L2 执行器", ID: p.Ref, Label: p.Ref, Detail: detail})
		}
	}
	st.candidates, st.gaps = out, nil
	if !tc.ExecutionAvailable {
		if isExplicitTaskUnavailableReason(tc.Reason) {
			st.gaps = append(st.gaps, "当前仅列出基础对话 Agent；L2 编码档位不可用（未冒充就绪）："+SafeText(tc.Reason))
		} else {
			st.gaps = append(st.gaps, "当前仅列出基础对话 Agent，执行服务尚未启动（非缺少真实配置或授权）：可在原对话提出任务、查看方案与执行组合并补充，明确确认后自动准备服务（缺配置或授权会如实提示）")
		}
	} else if !m.tasks.optionsLoaded {
		st.gaps = append(st.gaps, "正在载入持久执行服务编码档位…")
	}
	st.clampCursor()
}

func (m *model) startChatResourceLookup(match Match) tea.Cmd {
	st := &m.chat.menu
	query := match.queryOrID()
	resource, gap := validateResourceLookup(match.Resource, query, m.caps.Knowledge.Configured)
	if gap != "" {
		st.gaps = append(st.gaps, gap)
		return nil
	}
	if resource == "" {
		st.note = notWiredNote(match.Operation, match.Resource) + "（不会发给聊天模型）"
		return nil
	}
	ctx, cancel, gen := st.beginLookup()
	client := m.client
	return func() tea.Msg {
		defer cancel()
		if match.Resource == ResSession {
			timer := time.NewTimer(120 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return nil
			case <-timer.C:
			}
			if ctx.Err() != nil {
				return nil
			}
		}
		out, gaps := fetchResourceCandidates(ctx, client, match.Resource, resource, query, false)
		return chatMenuMsg{gen: gen, candidates: out, gaps: gaps}
	}
}

func (m *model) applyChatMenu(msg chatMenuMsg) {
	st := &m.chat.menu
	if !st.active || msg.gen != st.gen {
		return
	}
	st.loading, st.candidates = false, msg.candidates
	st.gaps = append(st.gaps, msg.gaps...)
	if st.match.HasID && st.match.ExplicitID != "" {
		if idx := findExactCandidateID(st.candidates, st.match.ExplicitID); idx >= 0 {
			st.cursor = idx
		}
	}
	st.clampCursor()
}

func (m *model) adoptChatObjectCompletion() tea.Cmd {
	st := &m.chat.menu
	if !m.chatMenuCanAdoptObject() {
		return nil
	}
	cand, _ := st.selected()
	if !applyTypeCompletion(&m.chat.input, st.match, cand.ID) {
		m.chat.notice = "补全位置已失效，请重新输入。"
		return nil
	}
	st.dismissed = false
	return m.syncChatMenu()
}

// handleChatEnter 统一分派默认输入框的回车：先补全或本地拦截命令，确认是自然语言才发给聊天模型。
func (m *model) handleChatEnter() tea.Cmd {
	if m.chatMenuCanAdoptObject() {
		return m.adoptChatObjectCompletion()
	}
	value := m.chat.input.Value()
	parsed := parseChatInput(value, byteOffset(value, m.chat.input.Position()), true)
	switch parsed.kind {
	case chatCmdNone:
		return m.submitChat()
	case chatCmdBadGoal:
		m.chat.notice = "G/ 命令格式：G/add 内容、G/edit、G/off、G/on、G/esc；未发送给聊天模型，草稿已保留。"
	case chatCmdUnresolved:
		m.chat.notice = fmt.Sprintf("未识别的命令入口 %s：请使用完整对象名（如 L@task、L@agent、L@session）；未发送给聊天模型，草稿已保留。", SafeText(parsed.rawToken))
	case chatCmdGoal:
		return m.dispatchChatGoal(parsed.goal)
	case chatCmdSelector:
		return m.dispatchChatSelector(parsed)
	}
	return nil
}

const defaultTaskServiceNotReadyReason = "执行服务尚未启动。可以在原对话提出任务、查看方案与执行组合并补充要求。明确确认后会自动准备服务并提交任务。如缺少配置或授权，系统会提示。"

// isExplicitTaskUnavailableReason 判断后台给出的不可用原因是否属于明确的配置/授权缺失等真实阻断，
// 而非默认对话入口里“执行服务尚未启动”的初始状态。
func isExplicitTaskUnavailableReason(reason string) bool {
	trimmed := strings.TrimSpace(reason)
	return trimmed != "" && !strings.Contains(trimmed, "尚未启动")
}

func (m *model) taskUnavailableNotice(action string) string {
	reason := firstNonEmpty(strings.TrimSpace(m.boardCaps().Tasks.Reason), defaultTaskServiceNotReadyReason)
	if action != "" {
		return action + "暂不可用（草稿已保留）：" + SafeText(reason)
	}
	return "执行服务尚未准备（草稿已保留）：" + SafeText(reason)
}

func (m *model) requireOpenTaskFromChat(action string) bool {
	if m.tasks.taskID != "" && m.tasks.detail != nil {
		return true
	}
	m.chat.notice = "当前没有打开的目标；请先用 L@task 或 V@task#id 打开目标再" + action + "（草稿已保留）。"
	return false
}

func (m *model) dispatchChatGoal(goal GoalCommand) tea.Cmd {
	if !m.boardCaps().Tasks.ExecutionAvailable {
		m.chat.notice = m.taskUnavailableNotice("G/" + string(goal.Verb))
		return nil
	}
	switch goal.Verb {
	case GoalAdd:
		content := strings.TrimSpace(goal.Content)
		if content == "" {
			return m.enterProjectTaskFormFromChat("", "", true)
		}
		switch {
		case m.tasks.taskID == "":
			// G/add 有当前看板目标时追加到该目标；没有当前目标时进入带归属的表单，绝不静默新建无归属任务。
			if goalID, rev, _, ok := m.selectedCodingGoal(); ok {
				if g, found := m.boardGoalByID(goalID); found {
					if reason, blocked := boardGoalAppendBlocked(g); blocked {
						m.chat.notice = fmt.Sprintf("目标 %s 关联任务%s；G/add 将打开运行中调整，确认后生效，不直接改写目标正文（草稿已保留）。",
							SafeText(goalID), reason)
						return m.openTaskSteerForBoardGoal(g, content)
					}
				}
				cmd := m.enterProjectTaskFormFromChat(content, goalID, true)
				m.status = fmt.Sprintf("G/add 将追加到看板当前目标 %s（r%d）；确认后更新目标正文与修订，不另建任务", SafeText(goalID), rev)
				return cmd
			}
			cmd := m.enterProjectTaskFormFromChat(content, "", true)
			m.status = "没有当前目标，已预填新建表单；↑↓ 可选择新建任务或追加至已有目标，确认后才会提交"
			return cmd
		case m.tasks.detail == nil:
			m.chat.notice = "目标 " + SafeText(m.tasks.taskID) + " 的详情尚未读到，无法追加；请用 V@task#" + SafeText(m.tasks.taskID) + " 打开后再追加，不会另建目标。"
			return nil
		case !isGoalTaskTerminal(m.tasks.stage):
			// 运行中或待批的目标不能靠改原正文追加；交给现有运行中调整面板，显示追加内容与生效时机。
			m.tasks.addition = content
			m.chat.notice = "目标关联任务仍在运行或待批；已打开运行中调整，追加内容已保留，确认后生效（草稿已保留）。"
			return m.openTaskSteerFromTaskDetail(taskSteerNaturalAdd, content, false)
		}
		if goalID, rev, _, ok := m.currentBoundCodingGoal(); ok {
			m.tasks.addition = content
			m.chat.notice = fmt.Sprintf("当前任务绑定看板目标 %s（r%d）；G/add 将追加到该目标，不直接改任务。", SafeText(goalID), rev)
			return m.enterTaskConfirmFromChat(actionAppendBoardGoal)
		}
		if m.hasBoundCodingGoalRef() {
			m.chat.notice = "当前任务绑定看板目标但缺少有效修订；请刷新看板后重试，不会另建目标或直接改任务。"
			return nil
		}
		m.tasks.addition = content
		return m.enterTaskConfirmFromChat(actionAppend)
	case GoalEdit:
		if !m.requireOpenTaskFromChat("编辑") {
			return nil
		}
		editText := firstNonEmpty(goal.Content, m.tasks.detail.Goal)
		if !isGoalTaskTerminal(m.tasks.stage) {
			// 运行中或待批：打开现有运行中调整表单，保留输入，不要求用户改走看板。
			m.chat.notice = "目标正在运行或待批；已打开运行中调整表单，输入已保留，确认后才生效。"
			return m.openTaskSteerFromTaskDetail(taskSteerNaturalAdd, editText, false)
		}
		if goalID, rev, _, ok := m.currentBoundCodingGoal(); ok {
			// 已绑定目标：从当前入口直接打开现有目标编辑表单，不再只提示用户去按 e。
			m.chat.notice = fmt.Sprintf("已从当前入口打开看板目标 %s（r%d）的编辑表单；输入已保留。", SafeText(goalID), rev)
			return m.openBoardGoalEditForEntry(goalID, editText)
		}
		return m.enterTaskFormFromChat(editText, true)
	case GoalOff, GoalOn:
		label, act := "暂停", actionPause
		if goal.Verb == GoalOn {
			label, act = "恢复", actionResume
		}
		if ok, reason := m.checkpointPauseSupported(); !ok {
			m.chat.notice = "后台不提供检查点" + label + "能力（草稿已保留）：" + SafeText(reason)
			return nil
		}
		if !m.requireOpenTaskFromChat(label) {
			return nil
		}
		return m.enterTaskConfirmFromChat(act)
	case GoalCancel:
		if !m.requireOpenTaskFromChat("取消") {
			return nil
		}
		return m.enterTaskConfirmFromChat(actionCancel)
	}
	return nil
}

func (m *model) dispatchChatSelector(parsed chatParsed) tea.Cmd {
	match := parsed.match
	if match.Resource == "" {
		m.chat.menu.dismissed = false
		cmd := m.syncChatMenu()
		m.chat.notice = "请先选择完整对象名（如 L@task、L@agent、L@session）；未发送给聊天模型，草稿已保留。"
		return cmd
	}
	if match.Operation == OpHelp {
		m.chat.notice = chatHelpNote(match.Resource)
		return nil
	}
	switch match.Resource {
	case ResTask:
		if !m.boardCaps().Tasks.ExecutionAvailable {
			m.chat.notice = m.taskUnavailableNotice(chatOpDisplay(match.Operation) + " task")
			return nil
		}
		switch match.Operation {
		case OpNew:
			return m.enterTaskFormFromChat(match.Query, false)
		case OpList:
			return m.enterTaskPanelFromChat(match.Query)
		case OpView, OpRetry:
			id := strings.TrimSpace(match.ExplicitID)
			if id == "" && m.chat.menu.active {
				if cand, ok := m.chat.menu.selected(); ok && cand.Resource == ResTask {
					id = cand.ID
				}
			}
			if id = firstNonEmpty(id, m.tasks.taskID); id == "" {
				return m.enterTaskPanelFromChat(match.Query)
			}
			return m.enterTaskDetailFromChat(id)
		}
	case ResAgent:
		return m.dispatchChatAgentSelector(match, parsed.aliasOf)
	case ResSuite:
		return m.dispatchChatSuiteSelector(match, parsed.aliasOf)
	case ResSession, ResFile, ResSkill, ResKg:
		if !comboWired(match.Operation, match.Resource) {
			break
		}
		if match.Resource == ResSession && (match.Operation == OpList || match.Operation == OpView) {
			return m.dispatchChatSessionView(match, parsed.aliasOf)
		}
		st := &m.chat.menu
		if st.active && st.match == match {
			if cand, ok := st.selected(); ok {
				m.setRef(Ref{Operation: match.Operation, Resource: cand.Resource, Provider: cand.Provider, ID: cand.ID, SourceRef: cand.SourceRef})
				note := "已记录只读引用 " + SafeText(refText(cand)) + "（不发送给聊天模型）"
				if parsed.aliasOf != "" {
					note = fmt.Sprintf("规范拼法为 %s · %s", match.Resource, note)
				}
				m.chat.notice = note
				return nil
			}
		}
		st.dismissed = false
		cmd := m.syncChatMenu()
		if len(st.gaps) > 0 {
			m.chat.notice = SafeText(st.gaps[0]) + "（未发送给聊天模型，草稿已保留）"
		} else if st.loading {
			m.chat.notice = fmt.Sprintf("正在按当前访问范围读取 %s 候选（未发送给聊天模型）…", match.Resource)
		} else {
			m.chat.notice = fmt.Sprintf("当前访问范围没有匹配的 %s 候选（未发送给聊天模型，草稿已保留）。", match.Resource)
		}
		return cmd
	}
	m.chat.notice = notWiredNote(match.Operation, match.Resource) + "；未发送给聊天模型。"
	return nil
}

func (m *model) findChatAgentOrProfile(needle string, exact, profileFirst bool) (string, int) {
	needle = strings.TrimSpace(needle)
	if needle == "" {
		return "", -1
	}
	if profileFirst {
		if idx := m.findProfileIdx(needle, exact); idx >= 0 {
			return "profile", idx
		}
	}
	lower := strings.ToLower(needle)
	for i, a := range m.chat.agents {
		if (exact && a.Ref == needle) || (!exact && matchesNeedle(lower, a.Ref, a.Label)) {
			return "agent", i
		}
	}
	return "", -1
}

func (m *model) applyAgentChoice(kind string, idx int) tea.Cmd {
	if kind == "profile" {
		p := m.tasks.options.Profiles[idx]
		m.tasks.profileIdx = idx
		if !p.Available {
			m.chat.notice = "该 L2 编码档位不可用（未启动模型）：" + SafeText(p.UnavailableReason)
			return nil
		}
		if p.Agent != "" {
			if chooser, ok := m.chat.goalHost.(GoalExecutionAgentChooser); ok && chooser != nil {
				if err := chooser.SelectExecutionAgent(p.Agent); err == nil {
					m.chat.l2Agent = p.Agent
				}
			} else {
				m.chat.l2Agent = p.Agent
			}
		}
		m.chat.notice = "已选择默认 L2 编码档位 " + SafeText(p.Label) + "；仅记录引用，不启动模型（不影响 L3 顾问）。"
		return nil
	}
	if errMsg := m.chatL3ConfigError(); errMsg != "" {
		m.chat.notice = "L3 配置存在错误，已阻止切换或外发：" + SafeText(errMsg) + "；请先修复配置后重启 teda。"
		return nil
	}
	a := m.chat.agents[idx]
	if m.chat.ref != "" || m.chat.pending != nil {
		m.chat.notice = "当前对话不能更换基础 Agent；按 Ctrl+N 新建对话后再用 U@agent 或 Tab 切换。"
		return nil
	}
	m.chat.agent = idx
	if len(m.chat.queue.items) > 0 {
		m.chat.queue.pause("基础 Agent 已更换，待发队列已暂停（不会跨 Agent 发送）；按 F6 撤回或删除。")
	}
	if !a.Available {
		m.chat.notice = "已选中 L3 顾问 " + SafeText(a.Label) + "，但当前不可用：" + SafeText(a.UnavailableReason)
		return nil
	}
	m.chat.notice = "已选择 L3 顾问：" + SafeText(a.Label) + "；发送后才开始连接。"
	return nil
}

func (m *model) ensureChatMenuSynced(match Match) tea.Cmd {
	st := &m.chat.menu
	if !st.active || st.match != match {
		st.dismissed = false
		return m.syncChatMenu()
	}
	return nil
}

func (m *model) dispatchChatAgentSelector(match Match, aliasOf string) tea.Cmd {
	if match.Operation != OpList && match.Operation != OpUse {
		m.chat.notice = notWiredNote(match.Operation, ResAgent) + "；未发送给聊天模型。"
		return nil
	}
	prefix := ""
	if aliasOf != "" {
		prefix = "规范拼法为 agent · "
	}
	st := &m.chat.menu
	wasInactive := !st.active || st.match != match
	syncCmd := m.ensureChatMenuSynced(match)
	if match.Operation == OpList {
		if wasInactive {
			m.chat.notice = prefix + fmt.Sprintf("已列出 %d 个 Agent/档位候选（未发送给聊天模型）。", len(st.candidates))
			return syncCmd
		}
		cand, ok := st.selected()
		if !ok {
			m.chat.notice = prefix + "没有匹配的 Agent 或编码档位（未发送给聊天模型）。"
			return nil
		}
		m.setRef(Ref{Operation: OpList, Resource: ResAgent, Provider: cand.Provider, ID: cand.ID})
		m.chat.notice = prefix + fmt.Sprintf("已记录 %s %s（%s）；不自动切换也不启动模型。", cand.Provider, SafeText(cand.ID), SafeText(cand.Detail))
		return nil
	}
	target := strings.TrimSpace(match.ExplicitID)
	if target == "" {
		if cand, ok := st.selected(); ok {
			if kind, idx := m.findChatAgentOrProfile(cand.ID, true, cand.Provider == "目标档位"); idx >= 0 {
				return m.applyAgentChoice(kind, idx)
			}
			m.chat.notice = "未找到该 Agent 或档位引用：" + SafeText(cand.ID)
			return nil
		}
	}
	query, exact := target, true
	if query == "" {
		query, exact = match.Query, false
	}
	if kind, idx := m.findChatAgentOrProfile(query, exact, true); idx >= 0 {
		return m.applyAgentChoice(kind, idx)
	}
	if m.boardCaps().Tasks.ExecutionAvailable && !m.tasks.optionsLoaded {
		m.chat.notice = "正在载入持久执行服务编码档位，请稍候再试（未发送给聊天模型）。"
		return m.startTaskOptions()
	}
	if target != "" {
		m.chat.notice = "未找到 Agent 或档位引用 " + SafeText(target) + "（未发送给聊天模型，草稿已保留）。"
	} else {
		m.chat.notice = "没有匹配的 Agent 或编码档位；可用 L@agent 查看可用项，或用 U@agent#ref 指定（草稿已保留）。"
	}
	return nil
}

// triggerGoalFromChat 响应统一界面中的 Ctrl+G：
// 非空自然语言草稿直接转入编码目标表单预填（确认前不提交）；空草稿打开目标面板查看状态和列表。
func (m *model) triggerGoalFromChat() tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	draft := strings.TrimSpace(m.chat.input.Value())
	if !m.boardCaps().Tasks.ExecutionAvailable {
		if draft != "" {
			m.chat.notice = m.taskUnavailableNotice("转成编码目标")
			return nil
		}
		return m.enterTaskPanelFromChat("")
	}
	if draft == "" {
		return m.enterTaskPanelFromChat("")
	}
	goalText := draft
	if goal, ok := ParseGoalCommand(draft); ok && goal.Verb == GoalAdd && strings.TrimSpace(goal.Content) != "" {
		goalText = strings.TrimSpace(goal.Content)
	} else if match, ok := MatchTaskCommand(draft, len(draft)); ok && match.Resource == ResTask && match.Operation == OpNew && strings.TrimSpace(match.Query) != "" {
		goalText = strings.TrimSpace(match.Query)
	}
	cmd := m.enterProjectTaskFormFromChat(goalText, "", false)
	m.status = "已将当前工程草稿预填为编码目标（未提交）；↑↓ 可选择新建任务或使用已有目标，填写表单后按 Enter 进入确认页，Esc 返回对话并保留原草稿"
	return cmd
}

func (m *model) enterTasksFromChat(returnToChat bool) {
	m.closeChatMenu("")
	m.chat.input.Blur()
	m.mode = modeTasks
	m.tasks.returnToChat, m.tasks.returnToBoard, m.tasks.boardBinding = returnToChat, false, nil
}

func (m *model) withTaskOptions(cmds ...tea.Cmd) tea.Cmd {
	if !m.tasks.optionsLoaded && m.boardCaps().Tasks.ExecutionAvailable {
		cmds = append(cmds, m.startTaskOptions())
	}
	if len(cmds) == 1 {
		return cmds[0]
	}
	return tea.Batch(cmds...)
}

func (m *model) openPendingCheckFromChat() tea.Cmd {
	if !m.tasks.pending.busy() {
		m.chat.notice = "当前没有待核对的目标命令。"
		return nil
	}
	m.enterTasksFromChat(true)
	return m.openPendingCheck()
}

func (m *model) enterTaskPanelFromChat(query string) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	m.enterTasksFromChat(false)
	m.tasks.screen = taskScreenHome
	m.tasks.input.Focus()
	if !m.boardCaps().Tasks.ExecutionAvailable {
		m.status = m.taskUnavailableNotice("目标面板")
		return textinput.Blink
	}
	m.tasks.listQuery, m.tasks.listReady = query, false
	return m.withTaskOptions(textinput.Blink, m.startTaskList(query))
}

func (m *model) enterTaskFormFromChat(goal string, edit bool) tea.Cmd {
	m.enterTasksFromChat(true)
	m.openTaskForm(goal, edit)
	return m.withTaskOptions(textinput.Blink)
}

// enterProjectTaskFormFromChat 从当前工程（Ctrl+G、G/add）打开带目标归属的编码表单。
func (m *model) enterProjectTaskFormFromChat(goal, preferGoalID string, appendEntry bool) tea.Cmd {
	m.enterTasksFromChat(true)
	return m.openProjectTaskForm(goal, preferGoalID, appendEntry)
}

func (m *model) enterTaskConfirmFromChat(action taskAction) tea.Cmd {
	m.enterTasksFromChat(true)
	cmd := m.confirmTaskAction(action)
	if m.tasks.screen != taskScreenConfirm {
		m.returnToChat(m.status)
	}
	return cmd
}

func (m *model) enterTaskDetailFromChat(taskID string) tea.Cmd {
	m.enterTasksFromChat(false)
	m.tasks.input.Focus()
	return m.withTaskOptions(textinput.Blink, m.openTaskDetail(taskID))
}

// returnToChat 从目标面板返回统一对话界面：保留当前对话、待回执状态和输入草稿。
func (m *model) returnToChat(notice string) {
	m.leaveTaskInputs()
	m.mode, m.err = modeChat, nil
	m.chat.input.Focus()
	if notice != "" {
		m.chat.notice = notice
	}
}

// chatMenuLines 渲染输入框上方的候选与命令提示层，行数严格不超过 limit。
func (m *model) chatMenuLines(limit int) []string {
	st := &m.chat.menu
	if !st.active || limit < 1 {
		return nil
	}
	lines := []string{" " + m.chatMenuHeader()}
	if limit == 1 {
		return lines
	}
	if len(st.detailLines) > 0 {
		wrapW := max(m.width-2, 12)
		for _, dl := range st.detailLines {
			for _, wl := range wrap(SafeText(dl), wrapW) {
				if len(lines) >= limit {
					return lines
				}
				lines = append(lines, " "+wl)
			}
		}
		return lines
	}
	avail := limit - 1
	return append(lines, st.renderRows(" 缺口：", avail, avail, avail)...)
}

func (m *model) chatMenuHeader() string {
	st := &m.chat.menu
	if st.note != "" {
		return SafeText(st.note)
	}
	prefix := chatOpDisplay(st.match.Operation) + " " + string(st.match.Resource)
	if st.aliasOf != "" {
		prefix += fmt.Sprintf("（规范拼法为 %s）", st.match.Resource)
	}
	if st.loading {
		return prefix + " · 正在按当前访问范围读取候选…"
	}
	if len(st.candidates) == 0 {
		if st.match.Resource == ResSession {
			return prefix + " · 当前工作区没有匹配的会话历史（Esc 收起并保留草稿）"
		}
		return prefix + " · 没有匹配的候选（Esc 收起并保留草稿）"
	}
	if st.match.Resource == ResSession && (st.match.Operation == OpList || st.match.Operation == OpView) {
		return fmt.Sprintf("%s · %d 个候选 · ↑↓ 选择 · Enter 只读查看 · Esc 收起", prefix, len(st.candidates))
	}
	return fmt.Sprintf("%s · %d 个候选 · ↑↓ 选择 · Enter 采纳 · Esc 收起", prefix, len(st.candidates))
}

func (m *model) syncChatSuiteMenu(match Match, aliasOf string) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	st := &m.chat.menu
	if match.Operation != OpList && match.Operation != OpView && match.Operation != OpUse {
		st.note = notWiredNote(match.Operation, ResSuite) + "（不会发给聊天模型）"
		return nil
	}
	st.aliasOf = aliasOf
	m.refreshChatSuiteMenu()
	if !m.board.loaded && m.boardCaps().Board.Available {
		return m.startBoardLoad()
	}
	return nil
}

func (m *model) refreshChatSuiteMenu() {
	st := &m.chat.menu
	needle := strings.ToLower(strings.TrimSpace(st.match.queryOrID()))
	suites := m.boardSuites()
	out := make([]Candidate, 0, len(suites))
	for _, s := range suites {
		if !matchesNeedle(needle, s.SuiteID, s.Name, s.Summary, s.ArtifactType) {
			continue
		}
		detail := fmt.Sprintf("v%s · %s · %s · %s", lineText(s.SuiteRevision), lineText(s.Mode), lineText(s.StatusLabel), lineText(s.Summary))
		if s.ArtifactType != "" || len(s.Effects) > 0 {
			detail = fmt.Sprintf("v%s · %s · 交付 %s · 副作用 %s",
				lineText(s.SuiteRevision), lineText(s.Mode),
				formatSuiteArtifact(s.ArtifactType, true), formatSuiteEffects(s.Effects, true))
		}
		out = append(out, Candidate{
			Resource: ResSuite, Provider: "套件", ID: s.SuiteID,
			Label:  lineText(s.SuiteID) + "（" + lineText(s.Name) + "）",
			Detail: detail,
		})
	}
	st.candidates, st.gaps = out, nil
	if st.detailSuiteID != "" {
		if s, ok := findVal(suites, func(it uiprotocol.BoardSuiteInfo) bool { return it.SuiteID == st.detailSuiteID }); ok {
			st.detailLines = suiteDetailLines(s)
		}
	}
	if len(suites) == 0 {
		bc := m.boardCaps().Board
		if !bc.Available && strings.TrimSpace(bc.Reason) != "" {
			st.gaps = append(st.gaps, "预置套件不可用："+bc.Reason)
		} else {
			st.gaps = append(st.gaps, "当前尚未读取到预置套件清单，按 F2 打开看板刷新。")
		}
	}
	st.clampCursor()
}

func (m *model) dispatchChatSuiteSelector(match Match, aliasOf string) tea.Cmd {
	if match.Operation != OpList && match.Operation != OpView && match.Operation != OpUse {
		m.chat.notice = notWiredNote(match.Operation, ResSuite) + "；未发送给聊天模型。"
		return nil
	}
	prefix := ""
	if aliasOf != "" {
		prefix = "规范拼法为 suite · "
	}
	syncCmd := m.ensureChatMenuSynced(match)
	switch match.Operation {
	case OpList:
		cand, ok := m.chat.menu.selected()
		if !ok {
			m.chat.notice = prefix + "没有匹配的预置套件（未发送给聊天模型）。"
			return syncCmd
		}
		m.setRef(Ref{Operation: OpList, Resource: ResSuite, Provider: cand.Provider, ID: cand.ID})
		m.chat.notice = prefix + fmt.Sprintf("已列出 %d 个预置套件（当前 %s；未发送给聊天模型，选用请用 U@suite 或按 F2）。", len(m.chat.menu.candidates), SafeText(cand.Label))
		return syncCmd
	case OpView, OpUse:
		suite, ok := m.resolveChatSuite(match)
		if !ok {
			m.chat.notice = prefix + "未找到匹配的预置套件；可用 L@suite 查看可用套件（未发送给聊天模型）。"
			return syncCmd
		}
		if match.Operation == OpUse {
			return m.enterBoardSuiteFromChat(suite)
		}
		m.setRef(Ref{Operation: OpView, Resource: ResSuite, Provider: "套件", ID: suite.SuiteID})
		m.chat.help = false
		m.chat.menu.active = true
		m.chat.menu.note = "套件详情 · 仅绑定不自动执行，未发送给聊天模型（Esc 收起）"
		m.chat.menu.detailSuiteID = suite.SuiteID
		m.chat.menu.detailLines = suiteDetailLines(suite)
		m.chat.notice = formatSuiteViewNotice(prefix, suite)
		return syncCmd
	}
	return syncCmd
}

func (m *model) resolveChatSuite(match Match) (uiprotocol.BoardSuiteInfo, bool) {
	suites := m.boardSuites()
	byID := func(id string) (uiprotocol.BoardSuiteInfo, bool) {
		return findVal(suites, func(s uiprotocol.BoardSuiteInfo) bool { return s.SuiteID == id })
	}
	if target := strings.TrimSpace(match.ExplicitID); target != "" {
		return byID(target)
	}
	if m.chat.menu.active {
		if cand, ok := m.chat.menu.selected(); ok {
			if s, ok := byID(cand.ID); ok {
				return s, true
			}
		}
	}
	if needle := strings.ToLower(strings.TrimSpace(match.Query)); needle != "" {
		return findVal(suites, func(s uiprotocol.BoardSuiteInfo) bool { return matchesNeedle(needle, s.SuiteID, s.Name) })
	}
	return uiprotocol.BoardSuiteInfo{}, false
}

// enterBoardSuiteFromChat 将 U@suite 接到真实看板选择：若已明确选中目标则直接进入确认页；
// 否则记录预选套件并进入看板等待用户手动选定目标，绝不默默套用第一个目标。
func (m *model) enterBoardSuiteFromChat(suite uiprotocol.BoardSuiteInfo) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	m.closeChatMenu("")
	m.chat.input.Blur()
	m.mode, m.err = modeBoard, nil
	m.board.pendingSuiteID, m.board.pendingSuiteRev = suite.SuiteID, suite.SuiteRevision
	bc := m.boardCaps().Board
	if !bc.Available && strings.TrimSpace(bc.Reason) != "" {
		m.board.screen = boardScreenMain
		m.board.notice = "看板不可用（未发送给聊天模型）：" + SafeText(bc.Reason)
		return nil
	}
	if m.board.loaded {
		if g, ok := m.selectedBoardGoal(); ok {
			m.openBoardConfirm(suiteConfirmSpec(g, suite, boardScreenMain, nil, nil),
				"请确认将套件绑定到当前已选目标（仅绑定不自动执行，未发送给聊天模型；Esc 取消）。")
			return nil
		}
	}
	m.board.screen, m.board.focus = boardScreenMain, boardPaneList
	m.board.notice = fmt.Sprintf("已预选套件 %s（未发送给聊天模型）：请按 ↑↓ 选中具体目标后按 u 确认选用（不会自动套用第一个目标）。", SafeText(suite.SuiteID))
	return m.startBoardLoad()
}
