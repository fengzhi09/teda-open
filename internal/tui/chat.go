package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	// chatPollInterval 是等待模型回复时的轮询间隔；同一时刻只有一个在途请求。
	chatPollInterval = 300 * time.Millisecond
	// chatSendTimeout 覆盖后台创建对话与启动基础 Agent 的时间。
	chatSendTimeout = 60 * time.Second
	// chatCloseTimeout 是单次关闭对话请求的期限。
	chatCloseTimeout = 5 * time.Second

	// chatWelcome 是本地说明，不是模型回复；真实回复只从 assistant 条目渲染。
	chatWelcome = "我是 TEDA，可以日常咨询对话，也可以在当前对话里规划并推进持久工程目标。\n" +
		"直接说你的需求即可，例如“介绍一下你自己”“我该如何开始”；要完成编码或业务任务，直接描述要做什么：\n" +
		"我会先整理方案与执行组合供你确认任务，可随时补充修改。手动发送“确认执行”后，我才会自动准备执行服务并提交。\n" +
		"如需管理议题、目标或预置套件，可按 F2 打开【议题与目标看板】或使用 L@suite / V@suite / U@suite；更多说明与安全边界按 F1 查看。"

	// chatHelp 是 Ctrl+H / F1 的说明；普通字母都是输入字符，不作快捷键。
	chatHelp = "TEDA 使用说明\n" +
		"  新建任务  直接输入自然语言提出任务。顾问会整理方案与执行组合供你确认任务，可随时补充修改。手动发送“确认执行”后才会自动准备执行服务并提交持久目标（可按 Esc 停止当前轮）\n" +
		"  Enter    发送消息，或本地执行 G/、L@、N@、V@、U@、R@、H@ 命令；回复期间按 Enter 按需追加到待发队列（无固定条数上限，从下一轮生效，不打断当前回答）\n" +
		"  Ctrl+J / Shift+Enter  插入换行；粘贴保留空行、缩进与 Tab，长稿随光标滚动\n" +
		"  F2       打开【议题与目标看板】（带入草稿预填目标，Esc 退回并保留原草稿；顶部显示“持有 N 套 / 成功 N 次”，仅本地计数不扣费）\n" +
		"           选套件步骤：进看板 ↑↓ 选目标 → 按 u 选预置套件（teda/coding v1 或 teda/customer-service v2）→ Enter 确认绑定；也可用 L@suite / V@suite / U@suite\n" +
		"           客服：在看板按 s 核对正式单店资料或显式选择合成演示。选客服套件 → 按 w 确认执行（先核对资料）→ 缺预算时按 a 输入预算，再按 w 确认 → 按 Enter 查看草稿与来源 → 按 a 评分。草稿待人工复核，不外发、不建单。\n" +
		"           编码目标：可直接在原对话提出任务并确认执行，或在看板选 teda/coding v1 → w 进入表单与确认页 → 详情看事件、Ctrl+P 审批、Ctrl+O 产物；回看板按 v 回看关联任务\n" +
		"  Ctrl+P   执行中若有待批准权限，在原对话打开审批弹窗逐项处理（不自动放行）\n" +
		"  Ctrl+G   执行服务就绪时把当前草稿预填为编码任务（确认前不提交）或打开目标面板；尚未启动时直接在原对话提出任务并确认即可自动准备\n" +
		"  L@ / V@ / U@  即时列出、查看或选用对象（含 suite 预置套件、task、agent、session 等），↑↓ 选择，Esc 收起留稿\n" +
		"  G/       目标命令（执行服务就绪后可用）：G/add 内容、G/edit、G/off、G/on、G/esc（均需确认，不发给聊天模型）\n" +
		"  Ctrl+R   只重新读取对话回复或核对目标状态，不重复发送、不动草稿\n" +
		"  Ctrl+S   有待核对的目标命令时，回到核对页\n" +
		"  F4       打开【预算设置】（全局，默认关闭）：开启后每轮对话发送前按你填写的参考单价显示估算金额，" +
		"不是账单也不扣款；价格未知时显示未知并需本次确认；小额免提醒只跳过金额提醒，不授予任何工具权限\n" +
		"  F6 / Ctrl+Q  打开或收起【待发队列】（查看顺序与摘要、↑↓/PgUp/PgDn/Home/End 选择定位、e/Enter 撤回编辑、d 删除、p 暂停、r 恢复，保留当前草稿）\n" +
		"  F10      查看工程运行摘要。选目标按 Enter 查看分层证据。\n" +
		"  F7 / Ctrl+O  打开或暂收起当前待答问题（独立控件作答、保留当前草稿、不自动授权）\n" +
		"  F8       打开【客服售前草稿工作台】（已建主题或未建目标均可进，预填或录入条件、只读预览店铺/团队/目录有效状态/范围/用量与验收条件，确认执行后才创建目标，就地答复并原地续跑、实时核实撤回失效草稿、评分与原目标重开，禁止外发、保留普通草稿）\n" +
		"  F9       展开或折叠当前方案中按授权目录只读召回的【资源与能力建议】（建议套件、模型、工具、知识、核验经验的来源/版本/适用范围/标签依据/可用性与缺项）；纯本地查看，不安装、不授权、不外发私有上下文\n" +
		"  Esc      优先收起帮助、队列面板、预算确认或候选并留稿；回复中仅停止当前轮并暂停队列（保留对话、历史与草稿）；空闲不清空历史\n" +
		"  Ctrl+N   关闭当前对话并新建对话（有未发队列项会暂停并提醒，不串发）\n" +
		"  Ctrl+L   历史会话：退出后运行 teda inspect --session PATH\n" +
		"  Tab      有对象候选时补全对象名；否则切换基础 Agent（仅在尚未发送或新对话时可用）\n" +
		"  Ctrl+H / F1  显示或收起本说明\n" +
		"  Ctrl+C   退出并关闭当前对话（后台持久目标继续运行）\n" +
		"  ↑ ↓     编辑多行草稿（候选打开时选择候选）；PgUp PgDn 翻看对话记录\n" +
		"  安全与隔离  方案讨论阶段 TEDA 不向基础 Agent 授予任何原生工具权限（权限请求一律拒绝），但基础 Agent 子进程并非操作系统沙箱；" +
		"即便模型未提供或未切换至 plan 模式，仍受拒权约束，出现真实警告或未授权工具行为时会如实显示。" +
		"执行服务尚未启动不等同于缺少真实配置或授权，确认启动时若缺少真实配置或授权会如实提示，绝不冒充准备成功。\n" +
		"普通输入在原对话与基础 Agent 交流（不自动授权或执行）；只读查看历史用 teda inspect；高级外部后台连接参数仍保留可用。"

	// chatFooterHint 在 80 列内完整可见；其余快捷方式见帮助。
	chatFooterHint = "Enter 发送 Ctrl+J 换行 F2 看板 F10 摘要 F4 预算 F6 队列 F1 帮助 Ctrl+C 退出"
)

// chatPrefix 是转录角色前缀；未知 kind 缩进显示。
var chatPrefix = map[string]string{"user": "你：", "assistant": "TEDA：", "status": "（状态）", "error": "（错误）", "detail": "（详情）"}

// chatStages 是后台阶段在头部的如实显示；空或未知阶段按“尚未连接”处理，未成功前不写已就绪。
var chatStages = map[string]string{"starting": "连接中", "responding": "回复中", "idle": "已回复", "cancelled": "已停止", "failed": "上一轮失败", "closed": "已结束", "": "尚未连接"}

// chatSend 是一次冻结的发送：编号、Agent 与文本在结果返回前不再变化。
type chatSend struct {
	args      uiprotocol.ChatSendArgs
	text      string
	fromQueue bool
}

// chatState 是对话界面的完整生命周期；ref 为空表示尚未创建对话。
type chatState struct {
	input    chatInput
	agents   []uiprotocol.ChatAgent
	agent    int
	l3       *uiprotocol.ChatL3Capability
	l3Error  string
	l2Agent  string
	ref      string
	agentRef string
	stage    string
	activity *uiprotocol.ChatActivity
	usage    *uiprotocol.ChatUsage
	entries  []uiprotocol.ChatEntry
	scroll   int       // 从底部向上翻过的行数；0 表示跟随最新回复
	pending  *chatSend // 在途发送
	retry    *chatSend // 结果未知的发送；同文本重试复用原编号
	// workOfferID 是后台在 idle 快照中给出的待确认方案编号；非空时直接输入才携带它，队列与历史副本绝不携带。
	workOfferID string
	// approval 是等待用户决定的参考报价；非空时输入草稿冻结，转录区改显示确认弹窗。
	approval            *budgetApproval
	last                string // 最近一次交给后台的文本；普通轮失败且输入为空时放回
	lastWorkOfferID     string // 最近一次交给后台时携带的待确认方案编号；非空时失败不自动放回
	lastFromQuestion    bool   // 最近一次交给后台的是结构化待答提交，失败时不把旧普通文本放回草稿
	offerCmdID          string // 最近一次绑定待确认方案提交的命令编号，防止后续刷新误填
	activeCmdID         string // 当前已提交且尚未确认终态的轮次编号
	lastCmdID           string // 后台快照最近确认的命令编号
	polling             bool
	gen                 int
	convGen             int // 对话代次：每次切换/新建对话递增，阻止旧队列项跨对话串发
	cancel              context.CancelFunc
	cancelRPC           context.CancelFunc
	cancelGen           int
	cancelReq           *chatCancelReq
	cancelAfterSend     bool
	cancelTargetCmdID   string
	cancelPendingNotice bool
	help                bool
	notice              string
	owned               *chatOwned
	menu                chatMenuState
	queue               chatQueue
	question            chatQuestionState
	goalHost            GoalHost
	goal                chatGoalState
	action              chatActionState
}

type chatMsg struct {
	gen    int
	kind   string // send、get、close、cancel 或 action
	ref    string
	cmdID  string
	out    uiprotocol.ChatOut
	action any
	err    error
}

// chatOwned 记录本界面创建且尚未确认关闭的对话；退出时统一关闭，迟到的创建也在此清理。
type chatOwned struct {
	mu       sync.Mutex
	client   caller
	instance string
	refs     map[string]bool
	closed   bool
}

func (o *chatOwned) add(ref string) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		_ = o.closeOne(ref) // 迟到的创建已不属于当前界面：关闭结果无处呈现，退出时不再重试
		return
	}
	if o.refs == nil {
		o.refs = map[string]bool{}
	}
	o.refs[ref] = true
	o.mu.Unlock()
}

func (o *chatOwned) drop(ref string) {
	o.mu.Lock()
	delete(o.refs, ref)
	o.mu.Unlock()
}

func (o *chatOwned) shutdown() {
	o.mu.Lock()
	o.closed = true
	refs := make([]string, 0, len(o.refs))
	for ref := range o.refs {
		refs = append(refs, ref)
	}
	o.refs = nil
	o.mu.Unlock()
	for _, ref := range refs {
		_ = o.closeOne(ref) // 界面已退出：失败也无法再告知用户
	}
}

// closeOne 关闭一条自己持有的对话并返回后台结果，不影响共享后台上的其它对话或任务。
func (o *chatOwned) closeOne(ref string) error {
	ctx, cancel := context.WithTimeout(context.Background(), chatCloseTimeout)
	defer cancel()
	var out uiprotocol.ChatCloseOut
	return o.client.Call(ctx, uiprotocol.FuncChatClose,
		uiprotocol.ChatCloseArgs{ConversationRef: ref, ExpectedBackendInstanceID: o.instance}, &out)
}

// RunChat 启动默认的自然语言对话界面：不列举历史、不读工程配置，首次 Enter 才发送。
// 退出时只关闭自己持有的对话；共享后台上的其它任务不受影响。
func RunChat(client *uiclient.Client, caps uiprotocol.CapabilitiesOut) error {
	return RunChatWithGoals(client, caps, nil)
}

func newChatModel(client caller, caps uiprotocol.CapabilitiesOut) *model {
	return newChatModelWithGoals(client, caps, nil)
}

func newChatModelWithGoals(client caller, caps uiprotocol.CapabilitiesOut, host GoalHost) *model {
	m := newModel(client, "", caps)
	m.mode, m.tasks.unified = modeChat, true
	m.chat = newChatState(caps)
	m.chat.goalHost = host
	m.chat.owned = &chatOwned{client: client, instance: caps.InstanceID}
	m.chat.input.Focus()
	return m
}

func newChatState(caps uiprotocol.CapabilitiesOut) chatState {
	input := newChatInput()
	st := chatState{
		input:  input,
		agents: append([]uiprotocol.ChatAgent(nil), caps.Chat.Agents...),
	}
	if caps.Chat.L3 != nil {
		cp := *caps.Chat.L3
		st.l3 = &cp
	}
	selectInitialChatAgent(&st)
	return st
}

// selectInitialChatAgent 严格按优先级选择默认 L3 对话入口：
//  1. 显式配置了 L3 错误（Mode=="error" 或 Error 非空）时，绝不自动回退到 mcode/codex，保留错误态就地提示；
//  2. 显式配置了 independent（l3-model）时，必须优先选中 l3-model，绝不被已安装的 mcode/codex 覆盖；
//  3. 显式配置了 fixed_adviser 时，必须优先选中指定的 adviser_agent，不可用或未登记时绝不静默改选其他 Agent；
//  4. 未配置 L3 或 Mode=="default" 时，沿用已有默认（首个可用 Agent，否则第 0 项）。
func selectInitialChatAgent(st *chatState) {
	if st == nil {
		return
	}
	findIdx := func(ref string) int {
		for i, a := range st.agents {
			if a.Ref == ref {
				return i
			}
		}
		return -1
	}
	if st.l3 != nil {
		if errMsg := strings.TrimSpace(st.l3.Error); errMsg != "" || st.l3.Mode == uiprotocol.ChatL3ModeError {
			if errMsg == "" {
				errMsg = "L3 模型配置无效，请检查配置文件或环境变量。"
			}
			st.l3Error = errMsg
			st.agent = -1
			if st.l3.Mode == uiprotocol.ChatL3ModeFixedAdviser && st.l3.AdviserAgent != "" {
				if idx := findIdx(st.l3.AdviserAgent); idx >= 0 {
					st.agent = idx
				}
			} else if idx := findIdx(uiprotocol.ChatAgentRefL3Model); idx >= 0 {
				st.agent = idx
			}
			return
		}
		switch st.l3.Mode {
		case uiprotocol.ChatL3ModeIndependent:
			if idx := findIdx(uiprotocol.ChatAgentRefL3Model); idx >= 0 && st.agents[idx].Available {
				st.agent = idx
				return
			}
			st.agent = -1
			st.l3Error = "已配置 L3 独立推理模型（l3-model），但独立模型入口当前不可用（不会静默改用 mcode/codex），请检查 L3 配置。"
			return
		case uiprotocol.ChatL3ModeFixedAdviser:
			target := strings.TrimSpace(st.l3.AdviserAgent)
			if idx := findIdx(target); idx >= 0 {
				st.agent = idx
				if !st.agents[idx].Available {
					reason := strings.TrimSpace(st.agents[idx].UnavailableReason)
					if reason == "" {
						reason = "未安装或未完成原生 CLI 配置"
					}
					st.l3Error = "固定顾问指定的 Agent（" + SafeText(target) + "）当前不可用（不会静默改用其他 Agent）：" + SafeText(reason)
				}
				return
			}
			st.agent = -1
			st.l3Error = "固定顾问指定的 Agent（" + SafeText(target) + "）未在后台登记（不会静默改用其他 Agent），请检查 L3 配置。"
			return
		}
	}
	for i, agent := range st.agents {
		if agent.Available {
			st.agent = i
			return
		}
	}
}

func (m *model) chatL3ConfigError() string {
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m.chat.l3Error)
}

func (m *model) chatUsageSummary() string {
	if m == nil || m.chat.usage == nil {
		return ""
	}
	usage := m.chat.usage
	parts := make([]string, 0, 2)
	if strings.TrimSpace(usage.Model) != "" {
		parts = append(parts, "L3 模型 "+SafeText(usage.Model))
	}
	if usage.TotalTokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tok（%d+%d）", usage.TotalTokens, usage.PromptTokens, usage.CompletionTokens))
	}
	return strings.Join(parts, " · ")
}

func (c *chatState) l3ModelName() string {
	if c == nil {
		return ""
	}
	if c.usage != nil && strings.TrimSpace(c.usage.Model) != "" {
		return strings.TrimSpace(c.usage.Model)
	}
	if c.l3 != nil && strings.TrimSpace(c.l3.Model) != "" {
		return strings.TrimSpace(c.l3.Model)
	}
	if a, ok := c.currentAgent(); ok && strings.TrimSpace(a.DefaultModel) != "" {
		return strings.TrimSpace(a.DefaultModel)
	}
	return ""
}

func (m *model) chatL2ExecutorSummary() string {
	if m == nil {
		return "待在确认方案时独立选用"
	}
	if chosen := strings.TrimSpace(m.chat.l2Agent); chosen != "" {
		return "已选 " + SafeText(chosen)
	}
	if chooser, ok := m.chat.goalHost.(GoalExecutionAgentChooser); ok && chooser != nil {
		if chosen := strings.TrimSpace(chooser.SelectedExecutionAgent()); chosen != "" {
			return "已选 " + SafeText(chosen)
		}
	}
	if m.tasks.optionsLoaded && m.tasks.profileIdx >= 0 && m.tasks.profileIdx < len(m.tasks.options.Profiles) {
		p := m.tasks.options.Profiles[m.tasks.profileIdx]
		if p.Available {
			return "已选 " + SafeText(firstNonEmpty(p.Agent, p.Ref)) + "（" + SafeText(firstNonEmpty(p.Model, p.ModelRef)) + "）"
		}
	}
	if m.boardCaps().Tasks.ExecutionAvailable {
		return "执行服务已就绪（确认编程方案时单独选用 mcode/codex）"
	}
	return "尚未选定（确认编程方案时单独选用 mcode/codex）"
}

func (c *chatState) currentAgent() (uiprotocol.ChatAgent, bool) { return atVal(c.agents, c.agent) }
func (m *model) cancelChat() {
	cancelSlot(&m.chat.cancel)
	cancelSlot(&m.chat.cancelRPC)
}

func (m *model) scrollChat(delta int) {
	m.chat.scroll = clampInt(m.chat.scroll+delta, 0, m.chatScrollMax(m.chatLines(max(m.width-2, 10))))
}

func (m *model) handleChatKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	return m.dispatchChatKey(msg, false)
}

// dispatchChatKey 是对话界面的键位分派。decided 为 true 表示用户在报价等待中选择了离开，
// 此时按键照常执行离开对话的快捷键，不再交给报价确认。
func (m *model) dispatchChatKey(msg tea.KeyPressMsg, decided bool) (tea.Model, tea.Cmd) {
	if msg.String() == "ctrl+c" {
		return m, m.quit()
	}
	m.syncChatApproval()
	if !decided && m.chat.approval != nil {
		return m.handleChatApprovalKey(msg)
	}
	if !decided && m.chat.goal.permModal != nil {
		return m.handleChatGoalPermKey(msg)
	}
	if !decided && m.chat.queue.open {
		return m.handleChatQueueKey(msg)
	}
	if !decided {
		if handled, next, cmd := m.handleChatQuestionDispatchKey(msg); handled {
			return next, cmd
		}
	}
	switch key := msg.String(); key {
	case "ctrl+h", "f1": // 部分终端把 Ctrl+H 当退格发送，F1 始终可用
		m.chat.help = !m.chat.help
		if m.chat.help {
			m.chat.queue.open = false
			if m.chat.menu.active {
				m.closeChatMenu("")
			}
		}
		return m, nil
	case "f6", "ctrl+q":
		m.toggleChatQueuePanel()
		return m, nil
	case "ctrl+g":
		return m, m.triggerGoalFromChat()
	case "f2":
		return m, m.openBoardFromChat()
	case "f10":
		return m, m.openBoardActivity(true)
	case "f8":
		return m, m.openPresalesWorkflowFromChat()
	case "f4":
		return m, m.openBudgetSettings()
	case "ctrl+b":
		if m.openTaskBudgetAlert() {
			return m, nil
		}
		return m, nil
	case "ctrl+s":
		return m, m.openPendingCheckFromChat()
	case "ctrl+p":
		return m, m.openChatGoalPermissionModal()
	case "ctrl+t":
		return m, m.openTaskSteerShortcutFromChat()
	case "f9":
		// 展开/折叠当前方案中按授权目录只读召回的知识、核验经验与工具候选详情（纯本地视图）。
		m.toggleChatGoalResources()
		return m, nil
	case "ctrl+r":
		if handled, cmd := m.handleChatQuestionRefresh(); handled {
			return m, cmd
		}
		return m, m.handleChatRefresh() // 核对启动/任务状态或只读刷新对话，不重复发送
	case "ctrl+n":
		m.closeChatMenu("")
		return m, m.endChat("已新建对话；输入内容后 Enter 发送。")
	case "ctrl+l":
		m.chat.notice = "查看历史会话请退出后运行：teda inspect --session PATH（只读，不创建目标）"
		return m, nil
	case "tab":
		if m.chatMenuCanAdoptObject() {
			return m, m.adoptChatObjectCompletion()
		}
		m.rotateChatAgent()
		return m, nil
	case "esc":
		return m.handleChatEsc()
	case "enter":
		return m, m.handleChatEnter()
	case "up", "down":
		if m.chat.menu.active && len(m.chat.menu.candidates) > 0 {
			m.moveChatMenu(stepDir(key == "up"))
			return m, nil
		}
	case "pgup", "pgdown":
		m.scrollChat(stepDir(key == "pgdown") * m.listHeight())
		return m, nil
	}
	var cmd tea.Cmd
	m.chat.input, cmd = m.chat.input.Update(msg)
	if m.chat.input.Value() == "" {
		m.chat.goal.clearDraftOrigin()
		m.chat.action.clearDraftOrigin()
	}
	if syncCmd := m.syncChatMenu(); syncCmd != nil {
		return m, tea.Batch(cmd, syncCmd)
	}
	return m, cmd
}

func (m *model) rotateChatAgent() {
	c := &m.chat
	if errMsg := m.chatL3ConfigError(); errMsg != "" {
		c.notice = "L3 配置存在错误，已阻止静默切换或外发：" + SafeText(errMsg) + "；请修复配置后重启 teda。"
		return
	}
	if c.ref != "" || c.pending != nil {
		c.notice = "当前对话不能更换 Agent；Ctrl+N 新对话后再按 Tab 选择。"
		return
	}
	if len(c.agents) < 2 {
		c.notice = "没有其它可选的基础 Agent。"
		return
	}
	c.agent = (c.agent + 1) % len(c.agents)
	m.resetChatQuestion()
	m.resetChatAction()
	c.notice = "已选择 L3 对话入口：" + SafeText(c.agents[c.agent].Label) + "；发送后才开始连接。"
	if len(c.queue.items) > 0 {
		c.queue.pause("基础 Agent 已更换，待发队列已暂停（不会跨 Agent 发送）；按 F6 撤回或删除。")
		c.notice += " 待发队列已暂停（按 F6 处理）。"
	}
}

// endChat 关闭当前对话并清空转录；在途发送若稍后带回新对话，由 applyChatMsg 关闭。
func (m *model) endChat(notice string) tea.Cmd {
	c := &m.chat
	m.cancelChat()
	m.resetChatGoals()
	m.resetChatQuestion()
	m.resetChatAction()
	c.gen++
	c.cancelGen++
	c.convGen++
	ref := c.ref
	c.ref, c.agentRef, c.stage, c.activity, c.usage, c.entries, c.scroll = "", "", "", nil, nil, nil, 0
	c.pending, c.retry, c.polling, c.workOfferID = nil, nil, false, ""
	c.last, c.lastWorkOfferID, c.lastFromQuestion, c.offerCmdID = "", "", false, ""
	c.activeCmdID, c.lastCmdID = "", ""
	c.cancelReq, c.cancelAfterSend, c.cancelTargetCmdID, c.cancelPendingNotice = nil, false, "", false
	c.approval = nil // 对话已换，原报价对应的请求不再成立
	c.queue.open = false
	c.queue.resumeIntent = nil
	if len(c.queue.items) > 0 {
		c.queue.pause("原对话已结束，待发消息已暂停（不会串发到新对话）；按 F6 撤回编辑或删除。")
		notice += " 原对话仍有待发消息（已暂停，不会串发，按 F6 撤回或删除）。"
	}
	c.notice = notice
	return m.closeChatCmd(ref)
}

func (m *model) closeChatCmd(ref string) tea.Cmd {
	if ref == "" || ref == m.chat.ref {
		return nil // 无对话可关，或它正是界面在用的对话：旧代次回执不得把它关掉
	}
	owned, gen := m.chat.owned, m.chat.gen
	return func() tea.Msg {
		return chatMsg{gen: gen, kind: "close", ref: ref, err: owned.closeOne(ref)}
	}
}

// submitChat 把输入原样交给基础 Agent：不做关键词分类；回复或发送期间按 FIFO 排队，同一时刻只有一个在途请求。
func (m *model) submitChat() tea.Cmd {
	c := &m.chat
	m.syncChatQuestionContext()
	text := c.input.Value()
	if strings.TrimSpace(text) == "" {
		c.notice = "请先输入内容；普通文字会原样交给基础 Agent。"
		return nil
	}
	if m.chatQuestionBlocksQueue() {
		// 待答/提交中/结果不明期间，普通文字绝不直接发送、绝不自动答题，也绝不触发目标确认或授权，只能安全入队。
		return m.enqueueChat(text)
	}
	if handled, cmd := m.handleChatActionSubmit(text); handled {
		return cmd
	}
	if handled, cmd := m.handleChatGoalSubmit(text); handled {
		return cmd
	}
	offer := c.workOfferID
	if c.stage != "idle" {
		offer = ""
	}
	if offer != "" {
		// 待确认方案只能由用户此刻的直接输入携带编号；不排到历史队列之后，也不由队列代答。
		if c.pending != nil || c.polling || c.chatCancelling() {
			c.notice = "正在同步当前状态，请稍候再按 Enter 直接回复确认。"
			return nil
		}
	} else if c.chatBusyForDirectSend() || len(c.queue.items) > 0 {
		return m.enqueueChat(text)
	}
	if errMsg := m.chatL3ConfigError(); errMsg != "" {
		c.notice = "L3 配置错误，未发送请求：" + SafeText(errMsg) + "；请修复配置后重启 teda（不会静默外发或改用其他 Agent）。"
		return nil
	}
	agent, ok := c.currentAgent()
	if !ok || !agent.Available {
		c.notice = "没有可用的基础 Agent，未发送。请先用对应原生 CLI 完成安装、登录与模型配置，或配置 L3 独立模型后重新启动 teda。"
		if ok && agent.UnavailableReason != "" {
			c.notice = "基础 Agent 不可用，未发送：" + SafeText(agent.UnavailableReason)
		}
		return nil
	}
	args := uiprotocol.ChatSendArgs{ConversationRef: c.ref, AgentRef: agent.Ref, Text: text,
		WorkOfferID: offer, ExpectedBackendInstanceID: m.caps.InstanceID, SupportsDraftQuestion: true, GoalID: m.chatActionGoalIDParam()}
	if r := c.retry; r != nil && r.text == text && r.args.AgentRef == agent.Ref && r.args.ConversationRef == c.ref &&
		r.args.WorkOfferID == offer && r.args.GoalID == args.GoalID {
		args.CommandID = r.args.CommandID // 同编号同内容：后台返回原收据，不会重复发起
	} else if args.CommandID = newCommandID(); args.CommandID == "" {
		c.notice = "无法生成请求编号，未发送；请稍后重试。"
		return nil
	}
	c.retry = nil
	c.input.SetValue("") // 提交后立即腾空编辑器，避免新草稿与已提交文本粘贴或被晚回执吞掉
	c.goal.clearDraftOrigin()
	c.action.clearDraftOrigin()
	return m.launchChatSend(chatSend{args: args, text: text}, "正在发送…")
}

// launchChatSend 登记一次在途发送并异步调用 ui.chat.send；同一时刻只有一个在途发送。
func (m *model) launchChatSend(send chatSend, notice string) tea.Cmd {
	c := &m.chat
	c.queue.resumeIntent = nil
	c.question.rejectedNote = ""
	c.pending, c.last, c.lastWorkOfferID, c.lastFromQuestion, c.activeCmdID, c.scroll, c.notice, c.activity =
		&send, send.text, send.args.WorkOfferID, false, send.args.CommandID, 0, notice, nil
	if send.args.WorkOfferID != "" {
		c.offerCmdID = send.args.CommandID
	}
	owned := c.owned
	return startSlotRPC(&c.cancel, &c.gen, chatSendTimeout, m.client, uiprotocol.FuncChatSend, send.args,
		func(gen int, out uiprotocol.ChatOut, err error) tea.Msg {
			if err == nil && out.ConversationRef != "" {
				owned.add(out.ConversationRef)
			}
			return chatMsg{gen: gen, kind: "send", out: out, err: err}
		})
}

// startChatPoll 在间隔后读取一次快照。发送或读取在途时互不抢占：回执自带快照，
// 此时取消请求或推进代次会让回执失效、在途状态无法清除。关闭或切换后旧响应因代次不符被丢弃。
func (m *model) startChatPoll() tea.Cmd {
	c := &m.chat
	if c.pending != nil || c.polling || c.ref == "" {
		return nil
	}
	c.polling = true
	m.cancelChat()
	c.gen++
	gen, ref, client := c.gen, c.ref, m.client
	goalID := m.chatActionGoalIDParam()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	c.cancel = cancel
	return func() tea.Msg {
		defer cancel()
		select {
		case <-time.After(chatPollInterval):
		case <-ctx.Done():
			return nil
		}
		var out uiprotocol.ChatOut
		err := client.Call(ctx, uiprotocol.FuncChatGet,
			uiprotocol.ChatGetArgs{ConversationRef: ref, SupportsDraftQuestion: true, GoalID: goalID}, &out)
		return chatMsg{gen: gen, kind: "get", out: out, err: err}
	}
}

func (m *model) applyChatMsg(msg chatMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	switch msg.kind {
	case "close":
		if msg.err != nil {
			c.notice = "关闭对话未确认：" + SafeText(msg.err.Error()) + "；退出时仍会再试。"
			return m, nil
		}
		c.owned.drop(msg.ref)
		return m, nil
	case "cancel":
		return m.applyChatCancelMsg(msg)
	case "action":
		return m.applyChatActionMsg(msg.action)
	case "send":
		if msg.gen != c.gen || c.pending == nil {
			return m, m.closeChatCmd(msg.out.ConversationRef) // 迟到的创建：不属于当前界面，立即关闭
		}
		sent := c.pending
		c.pending, c.cancel = nil, nil
		if c.cancelAfterSend {
			targetCmdID := c.cancelTargetCmdID
			c.cancelAfterSend, c.cancelTargetCmdID = false, ""
			return m.handlePendingSendCancel(sent, targetCmdID, msg)
		}
		if msg.err != nil {
			c.activeCmdID = ""
			c.activity = nil
			c.retry = sent
			item := m.newChatQueuedItem(sent.args.CommandID, sent.text, sent.args.ConversationRef, sent.args.AgentRef)
			if sent.fromQueue {
				c.queue.prepend(item)
				c.queue.pause("队列消息发送未完成，已放回队首并暂停；核对后按 F6 恢复。")
				c.notice = "待发队列发送未完成，已放回队首并暂停，未自动重发：" + SafeText(msg.err.Error())
				return m, nil
			}
			if c.input.Value() == "" {
				c.input.SetValue(sent.text)
			} else {
				c.queue.prepend(item)
			}
			if len(c.queue.items) > 0 {
				c.queue.pause("发送未完成，待发队列已暂停；核对后按 F6 恢复。")
			}
			c.notice = "发送未完成，原输入已保留，未自动重发：" + SafeText(msg.err.Error())
			if sent.args.BudgetApproval != "" {
				c.notice = "确认后的发送未完成，原输入已保留，未自动重发：" + SafeText(msg.err.Error()) +
					"；下次 Enter 会重新核对预算。"
			}
			return m, nil
		}
		if quote := msg.out.Budget; quote != nil && quote.NeedsConfirmation {
			// 只拿到报价：请求没有发出，也没有创建对话。若用户未另写草稿则放回编辑器；已另写草稿则原样保留。
			c.activeCmdID = ""
			c.activity = nil
			restored := false
			if !sent.fromQueue && c.input.Value() == "" {
				c.input.SetValue(sent.text)
				restored = true
			}
			c.approval, c.scroll = &budgetApproval{send: *sent, quote: *quote, restoredToInput: restored, fromQueue: sent.fromQueue}, 0
			c.notice = budgetWaitNotice
			return m, m.startBudgetQuoteSettings(quote.ApprovalID)
		}
		c.approval = nil
		c.retry, c.ref = nil, msg.out.ConversationRef
		c.lastCmdID = firstNonEmpty(msg.out.LastCommandID, c.lastCmdID)
		c.queue.bindConvRef(c.convGen, c.ref)
		return m.applyChatSnapshot(msg.out)
	case "get":
		if msg.gen != c.gen {
			return m, nil // 迟到的读取：新一轮读取可能仍在途，不能替它清掉 polling
		}
		c.polling = false
		if msg.err != nil {
			c.activity = nil
			if len(c.queue.items) > 0 {
				c.queue.pause("读取回复失败，待发队列已暂停；按 Ctrl+R 核对，确认后按 F6 恢复。")
			}
			c.notice = "读取回复失败：" + SafeText(msg.err.Error()) + "；按 Ctrl+R 重新读取，不会重发，草稿保留。"
			return m, nil
		}
		if msg.out.ConversationRef != c.ref {
			return m, nil
		}
		c.lastCmdID = firstNonEmpty(msg.out.LastCommandID, c.lastCmdID)
		if c.retry != nil && msg.out.LastCommandID != "" && msg.out.LastCommandID == c.retry.args.CommandID {
			c.retry = nil
		}
		return m.applyChatSnapshot(msg.out)
	}
	return m, nil
}

// applyChatSnapshot 用后台快照整体替换有界转录；每次都重写状态行，阶段仍在处理时继续轮询。
// 翻页位置只在用户停在末尾或刚发送时才跟随，读旧内容时不被新回复拉回。
func (m *model) applyChatSnapshot(out uiprotocol.ChatOut) (tea.Model, tea.Cmd) {
	c := &m.chat
	c.stage, c.entries, c.notice = out.Stage, append([]uiprotocol.ChatEntry(nil), out.Entries...), ""
	c.agentRef = firstNonEmpty(out.AgentRef, c.agentRef)
	c.lastCmdID = firstNonEmpty(out.LastCommandID, c.lastCmdID)
	c.activity = nil
	if out.Usage != nil {
		cp := *out.Usage
		c.usage = &cp
	}
	// 待确认方案只在 idle 且后台明确给出编号时有效；非 idle、切换对话或后续快照清空时立即失效。
	c.workOfferID = ""
	if out.Stage == "idle" {
		c.workOfferID = out.WorkOfferID
	}
	goalActive, goalPlanCmd := m.syncGoalOfferFromSnapshot(out)
	questionActive, questionNotice := m.syncDraftQuestionFromSnapshot(out)
	actionActive, actionMCPCmd := m.syncActionOfferFromSnapshot(out)
	if reason := out.Error; reason != "" || out.Stage == "failed" {
		c.activeCmdID = ""
		c.cancelPendingNotice = false
		if len(c.queue.items) > 0 {
			c.queue.pause("本轮回复失败，待发队列已暂停；核对后按 F6 恢复或管理。")
		}
		reasonText := SafeText(firstNonEmpty(reason, "基础 Agent 未完成本轮。"))
		offerReply := c.lastWorkOfferID != "" || (c.offerCmdID != "" && out.LastCommandID == c.offerCmdID)
		if offerReply {
			c.notice = "本轮回复失败：" + reasonText + "；本次执行确认已提交（见上方记录），未放回输入框，请勿直接重复提交；可按 Ctrl+R 核对或说明下一步。"
		} else if c.lastFromQuestion {
			c.notice = "本轮回复失败：" + reasonText + "；原草稿已保留，请按 Ctrl+R 核对当前状态。"
		} else {
			c.notice = "本轮回复失败：" + reasonText + "；可修改后重新发送（输入为空时已放回原文）。"
			if c.input.Value() == "" {
				c.input.SetValue(c.last) // 用户已另写草稿时不覆盖
			}
		}
		if len(c.queue.items) > 0 {
			c.notice += " 待发队列已暂停（按 F6 处理）。"
		}
	} else if out.Stage == "cancelled" {
		c.activeCmdID = ""
		c.cancelPendingNotice = false
		c.queue.pause("当前回复已停止，待发队列已暂停；按 F6 查看或恢复。")
		c.notice = "已停止当前回复；原对话、历史与草稿已保留。"
		if len(c.queue.items) > 0 {
			c.notice += " 待发队列已暂停（按 F6 查看或恢复）。"
		}
	} else if out.Stage == "starting" || out.Stage == "responding" {
		c.queue.resumeIntent = nil
		c.activity = cloneChatActivity(out.Activity)
		c.notice = chatActivityStatusNotice(c.activity, c.cancelPendingNotice)
		if summary := m.chatQueueStatusSummary(); summary != "" {
			c.notice += " " + summary
		}
		return m, m.startChatPoll()
	} else if out.Stage == "idle" {
		c.activeCmdID = ""
		if c.cancelPendingNotice {
			c.cancelPendingNotice = false
			c.queue.pause("当前轮已在取消前完成回复，待发队列已暂停；按 F6 查看或恢复。")
			c.notice = "当前轮已在取消前完成回复；原对话、历史与草稿已保留。"
			if len(c.queue.items) > 0 {
				c.notice += " 待发队列已暂停（按 F6 查看或恢复）。"
			}
			return m, goalPlanCmd
		}
		if questionActive {
			if questionNotice != "" {
				c.notice = questionNotice
			}
			return m, goalPlanCmd
		}
		if goalActive {
			return m, goalPlanCmd
		}
		if actionActive {
			return m, tea.Batch(goalPlanCmd, actionMCPCmd)
		}
		if c.workOfferID != "" {
			if len(c.queue.items) > 0 {
				c.notice = "模型已给出方案，直接回复确认后才会继续；待发队列暂不自动发送（F6 查看）。"
			} else {
				c.notice = "顾问已给出方案。核对任务后，手动发送“确认执行”，也可以继续修改需求。"
			}
			return m, nil
		}
		if cmd := m.maybeDequeueChat(); cmd != nil {
			return m, combineCmds(goalPlanCmd, cmd)
		}
		if questionNotice != "" {
			c.notice = questionNotice
		} else if len(c.queue.items) > 0 {
			if blockLabel, _ := m.chatQueueBlockReason(); c.queue.paused || blockLabel != "" {
				c.notice = m.chatQueueStatusSummary()
			}
		}
	}
	return m, goalPlanCmd
}

// chatHeader 把阶段放在 Agent 之前，80 列内状态一定可见；明确区分 L3 独立模型/固定顾问与基础 Agent。
func (m *model) chatHeader() string {
	c := &m.chat
	name := "没有可用的基础 Agent"
	activeRef := c.agentRef
	if activeRef == "" {
		if agent, ok := c.currentAgent(); ok {
			activeRef = agent.Ref
		}
	}
	switch {
	case m.chatL3ConfigError() != "":
		name = "L3配置错误"
	case activeRef == uiprotocol.ChatAgentRefL3Model:
		modelName := firstNonEmpty(c.l3ModelName(), func() string {
			if c.activity != nil {
				return strings.TrimSpace(c.activity.AgentName)
			}
			return ""
		}(), uiprotocol.ChatAgentRefL3Model)
		name = clip("L3:"+SafeText(modelName), 24)
	case c.l3 != nil && c.l3.Mode == uiprotocol.ChatL3ModeFixedAdviser && activeRef == c.l3.AdviserAgent && c.l3.Model != "":
		name = clip("L3:"+SafeText(activeRef)+"/"+SafeText(c.l3.Model), 24)
	case c.activity != nil && strings.TrimSpace(c.activity.AgentName) != "":
		name = clip(SafeText(c.activity.AgentName), 24)
	case c.agentRef != "":
		name = clip(SafeText(c.agentRef), 24)
	default:
		if agent, ok := c.currentAgent(); ok {
			name = SafeText(agent.Ref) // 可用与否及原因在欢迎区和发送提示里说明
		}
	}
	return "TEDA 对话 · " + chatStages[c.stage] + " · " + name + m.chatQuestionHeaderBadge() + m.chatQueueHeaderBadge()
}

func (m *model) chatStatus() string {
	if m.chat.notice != "" {
		return m.chat.notice
	}
	if errMsg := m.chatL3ConfigError(); errMsg != "" {
		return "L3 配置错误（未发送）：" + SafeText(errMsg)
	}
	if m.chat.approval != nil {
		return budgetWaitNotice
	}
	if hint := m.chatQuestionStatusHint(); hint != "" {
		return hint
	}
	if summary := m.chatQueueStatusSummary(); summary != "" {
		return summary
	}
	if m.tasks.pending.busy() {
		return "有待核对的目标命令：按 Ctrl+S 核对，或继续输入聊天。"
	}
	if m.chat.ref != "" {
		if usageSummary := m.chatUsageSummary(); usageSummary != "" {
			return usageSummary + " · 可继续输入；PgUp PgDn 翻看对话记录。"
		}
		return "可继续输入；PgUp PgDn 翻看对话记录。"
	}
	if m.chat.l3 != nil {
		switch m.chat.l3.Mode {
		case uiprotocol.ChatL3ModeIndependent:
			return "当前 L3 独立模型 " + SafeText(firstNonEmpty(m.chat.l3.Model, uiprotocol.ChatAgentRefL3Model)) + "（无需 CLI）；Enter 直接问答，Esc 可取消。"
		case uiprotocol.ChatL3ModeFixedAdviser:
			return "当前 L3 固定顾问 " + SafeText(m.chat.l3.AdviserAgent) + "（模型 " + SafeText(m.chat.l3.Model) + "）；首次 Enter 连接并核验模型。"
		}
	}
	return "Tab 切换 Agent；首次 Enter 才会连接基础 Agent。"
}

// chatLines 生成按宽度折行后的全部行：帮助、预算确认弹窗、欢迎说明或后台转录。
func (m *model) chatLines(width int) []string {
	c := &m.chat
	if c.help {
		return m.chatHelpLines(width)
	}
	if c.approval != nil {
		return m.budgetApprovalLines(c.approval, width)
	}
	if c.goal.permModal != nil {
		return m.chatGoalPermModalLines(width)
	}
	if c.queue.open {
		return m.chatQueueLines(width)
	}
	if m.chatQuestionFocused() {
		lines, _ := m.chatQuestionLines(width)
		return lines
	}
	var base []string
	if len(c.entries) == 0 {
		intro := "没有可用的基础 Agent：请先用对应原生 CLI 完成安装、登录与模型配置，或配置 L3 独立模型后重新启动 teda。"
		if errMsg := m.chatL3ConfigError(); errMsg != "" {
			intro = "L3 配置错误（已阻止静默外发，不会自动改用其他 Agent）：" + SafeText(errMsg) +
				"\n请检查本机 XDG 配置（teda/l3_model.json）或 TEDA_L3_* 环境变量后重新启动 teda。"
		} else if agent, ok := c.currentAgent(); ok && agent.Available {
			switch {
			case agent.Ref == uiprotocol.ChatAgentRefL3Model:
				modelName := firstNonEmpty(c.l3ModelName(), agent.DefaultModel)
				intro = "当前 L3 顾问：" + SafeText(agent.Label) + "（独立推理模型：" + SafeText(modelName) + "，不依赖本地 CLI，Esc 可取消；首次发送后才连接）。\n" +
					"L2 编程执行器：" + m.chatL2ExecutorSummary() + "（与 L3 顾问独立，不把顾问当成执行器）。"
			case c.l3 != nil && c.l3.Mode == uiprotocol.ChatL3ModeFixedAdviser && agent.Ref == c.l3.AdviserAgent:
				intro = "当前 L3 顾问：" + SafeText(agent.Ref) + "（固定模型：" + SafeText(c.l3.Model) + "，首次发送后核验精确模型身份并连接）。\n" +
					"L2 编程执行器：" + m.chatL2ExecutorSummary() + "（与 L3 顾问独立）。"
			default:
				intro = "当前基础 Agent：" + SafeText(agent.Label) + "。首次发送时连接。"
			}
		} else if agent, ok := c.currentAgent(); ok && agent.UnavailableReason != "" {
			intro += "\n" + SafeText(agent.UnavailableReason)
		}
		base = append(wrap(chatWelcome+"\n", width), wrap(intro, width)...)
	} else {
		base = m.chatEntryLines(width)
	}
	if goalLines := m.chatGoalLines(width); len(goalLines) > 0 {
		if len(base) > 0 {
			base = append(base, "")
		}
		base = append(base, goalLines...)
	}
	if actionLines := m.chatActionOfferLines(width); len(actionLines) > 0 {
		if len(base) > 0 {
			base = append(base, "")
		}
		base = append(base, actionLines...)
	}
	if banner := m.chatQuestionBannerLines(width); len(banner) > 0 {
		if len(base) > 0 {
			base = append(base, "")
		}
		base = append(base, banner...)
	}
	return base
}

func (m *model) chatView() string {
	c := &m.chat
	if m.chatQuestionViewActive() {
		return m.renderChatQuestionView()
	}
	inputH := m.chatInputHeight()
	width := max(m.width-2, 10)
	lines := m.chatLines(width)
	height := max(m.listHeight()-inputH, 1)
	var menuLines []string
	if c.menu.active && !c.help && c.approval == nil && c.goal.permModal == nil {
		menuLines = m.chatMenuLines(min(max(height/2, 3), height))
	}
	availForChatAndAct := m.chatActivityAvail()
	actLines := m.chatActivityLines(width, availForChatAndAct)
	chatH := max(availForChatAndAct-len(actLines), 0)
	offset := m.chatViewOffset(lines, chatH)
	body := make([]string, 0, height)
	for i := offset; i < len(lines) && len(body) < chatH; i++ {
		body = append(body, pad(" "+lines[i], m.width))
	}
	blank := strings.Repeat(" ", m.width)
	for len(body) < chatH {
		body = append(body, blank)
	}
	for _, al := range actLines {
		if len(body) >= availForChatAndAct {
			break
		}
		body = append(body, pad(" "+al, m.width))
	}
	for _, ml := range menuLines {
		if len(body) >= height {
			break
		}
		body = append(body, pad(ml, m.width))
	}
	inputLines := strings.Split(strings.TrimSuffix(c.input.View(), "\n"), "\n")
	return fitLines(body, height, m.width) + "\n" + fitLines(padLines(inputLines, m.width), inputH, m.width)
}

// chatScrollMax 是当前还能向上翻过的行数，按键与绘制共用同一上界：帮助与欢迎固定从头显示，转录默认跟随末尾。
func (m *model) chatScrollMax(lines []string) int {
	return m.chatScrollMaxFor(lines, m.chatVisibleHeight())
}

func (m *model) chatScrollMaxFor(lines []string, avail int) int {
	if avail <= 0 {
		return 0
	}
	return max(len(lines)-avail, 0)
}
