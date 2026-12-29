package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// boardScreen 是议题与目标看板内部的页面。
type boardScreen int

const (
	boardScreenMain boardScreen = iota
	boardScreenDetail
	boardScreenSuite
	boardScreenDocs
	boardScreenForm
	boardScreenConfirm
	boardScreenQuestion
	boardScreenInteraction
	boardScreenPresales
	boardScreenHelp
	boardScreenDeliveryReview
	boardScreenRequiredChecks
	boardScreenGoalConversation
	boardScreenActivity
)

type boardPane int

const (
	boardPaneList boardPane = iota
	boardPaneDetail
)

type boardFormKind int

const (
	boardFormNone boardFormKind = iota
	boardFormCreateTopic
	boardFormEditTopic
	boardFormCreateGoal
	boardFormEditGoal
	boardFormAppendGoal
)

// boardItem 表示看板列表中的一行（议题行或目标行）。
type boardItem struct {
	kind    string // "topic" 或 "goal"
	topicID string
	goalID  string
}

type boardField struct {
	label string
	input textinput.Model
}

type boardFieldSpec struct {
	label, placeholder, value string
	limit                     int
}

// boardConfirmSpec 描述待用户确认的一次看板写操作。
type boardConfirmSpec struct {
	title    string
	summary  []string
	args     uiprotocol.BoardApplyArgs
	backTo   boardScreen
	isSecret bool
}

// boardDimOption 对应 internal/selection/builtin.go 已注册的精确维度节点值；空值表示按目标标题自动查询。
type boardDimOption struct {
	value, label string
}

type boardDimDef struct {
	key     string
	name    string
	options []boardDimOption
	get     func(uiprotocol.BoardDimensions) string
	set     func(*uiprotocol.BoardDimensions, string)
}

var boardDimDefs = [4]boardDimDef{
	{
		key:  "d",
		name: "交付物",
		options: []boardDimOption{
			{"", "自动"},
			{"code_patch", "代码补丁 (code_patch)"},
			{"reviewable_reply", "待审回复 (reviewable_reply)"},
			{"reference_doc", "参考资料 (reference_doc)"},
			{"search_snippet", "检索片段 (search_snippet)"},
		},
		get: func(d uiprotocol.BoardDimensions) string { return d.Deliverable },
		set: func(d *uiprotocol.BoardDimensions, v string) { d.Deliverable = v },
	},
	{
		key:  "i",
		name: "意图",
		options: []boardDimOption{
			{"", "自动"},
			{"modify_code", "代码改动 (modify_code)"},
			{"pick_style", "选款 (pick_style)"},
			{"recommend", "推荐 (recommend)"},
			{"aftersales_exchange", "售后换码 (aftersales_exchange)"},
			{"search_files", "文件搜索 (search_files)"},
			{"consult", "客服接待 (consult)"},
		},
		get: func(d uiprotocol.BoardDimensions) string { return d.Intent },
		set: func(d *uiprotocol.BoardDimensions, v string) { d.Intent = v },
	},
	{
		key:  "s",
		name: "阶段",
		options: []boardDimOption{
			{"", "自动"},
			{"presales", "售前 (presales)"},
			{"aftersales", "售后 (aftersales)"},
		},
		get: func(d uiprotocol.BoardDimensions) string { return d.Stage },
		set: func(d *uiprotocol.BoardDimensions, v string) { d.Stage = v },
	},
	{
		key:  "o",
		name: "类目",
		options: []boardDimOption{
			{"", "自动"},
			{"skirt", "裙装/裙子 (skirt)"},
			{"dress", "连衣裙 (dress)"},
		},
		get: func(d uiprotocol.BoardDimensions) string { return d.DomainObject },
		set: func(d *uiprotocol.BoardDimensions, v string) { d.DomainObject = v },
	},
}

func boardDimsEmpty(d uiprotocol.BoardDimensions) bool {
	return d == uiprotocol.BoardDimensions{}
}

func boardDimsVal(p *uiprotocol.BoardDimensions) uiprotocol.BoardDimensions {
	if p == nil {
		return uiprotocol.BoardDimensions{}
	}
	return *p
}

func normalizeBoardDimVal(key, raw string) string {
	v := strings.TrimSpace(raw)
	if key == "o" && v == "裙子" {
		return "skirt"
	}
	return v
}

func boardDimOptionLabel(def boardDimDef, val string) string {
	v := normalizeBoardDimVal(def.key, val)
	for _, opt := range def.options {
		if opt.value == v {
			return opt.label
		}
	}
	return SafeText(v)
}

func formatBoardDims(d *uiprotocol.BoardDimensions, emptyText string) string {
	val := boardDimsVal(d)
	if boardDimsEmpty(val) {
		return emptyText
	}
	parts := make([]string, 0, len(boardDimDefs))
	for _, def := range boardDimDefs {
		if v := strings.TrimSpace(def.get(val)); v != "" {
			parts = append(parts, def.name+"="+boardDimOptionLabel(def, v))
		}
	}
	return strings.Join(parts, " · ")
}

type boardSuggestState struct {
	loading bool
	gen     int
	cancel  context.CancelFunc
	goalID  string
	goalRev uint64
	dims    [len(boardDimDefs)]int
	edited  bool
	result  *uiprotocol.SuiteSuggestion
	errText string
	missing bool
	// resourcesExpanded 控制套件建议页内“资源与能力建议”详情的本地展开/折叠，
	// 只影响本地视图，不落库、不授权、不发送模型请求。
	resourcesExpanded bool
	detailScroll      int
}

func (s *boardSuggestState) currentDims() uiprotocol.BoardDimensions {
	var out uiprotocol.BoardDimensions
	for i, def := range boardDimDefs {
		idx := clampInt(s.dims[i], 0, len(def.options)-1)
		def.set(&out, def.options[idx].value)
	}
	return out
}

func (s *boardSuggestState) loadDims(d *uiprotocol.BoardDimensions) {
	s.dims = [len(boardDimDefs)]int{}
	s.edited = false
	if d == nil {
		return
	}
	for i, def := range boardDimDefs {
		v := normalizeBoardDimVal(def.key, def.get(*d))
		if idx := slices.IndexFunc(def.options, func(o boardDimOption) bool { return o.value == v }); idx >= 0 {
			s.dims[i] = idx
		}
	}
}

func (s *boardSuggestState) cycleDim(key string) (boardDimDef, boardDimOption, bool) {
	for i, def := range boardDimDefs {
		if def.key == key {
			s.dims[i] = (s.dims[i] + 1) % len(def.options)
			s.edited = true
			return def, def.options[s.dims[i]], true
		}
	}
	return boardDimDef{}, boardDimOption{}, false
}

func (s *boardSuggestState) resetDims() {
	s.dims = [len(boardDimDefs)]int{}
	s.edited = true
}

type boardLoadMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	suggest      bool
	docs         bool
	goalID       string
	goalRev      uint64
	docQuery     string
	docRef       string
	out          uiprotocol.BoardOut
	err          error
}

type boardApplyMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	commandID    string
	action       string
	goalID       string
	questionID   string
	isSecret     bool
	canceled     bool
	out          uiprotocol.BoardOut
	err          error
}

// boardState 保存议题与目标看板的全部客户端状态，仅依赖 uiprotocol DTO。
type boardState struct {
	conversationBack boardScreen
	conversationKey  boardConversationKey
	conversations    map[boardConversationKey]*boardConversation
	screen           boardScreen
	focus            boardPane
	includeClosed    bool
	loaded           bool
	loading          bool
	applying         bool

	data    uiprotocol.BoardOut
	items   []boardItem
	cursor  int
	offset  int
	detailY int

	selectedKind    string // "topic" 或 "goal"
	selectedTopicID string
	selectedGoalID  string

	// chatDraft 是从对话界面按 F2 带入的普通文本草稿，仅用于新建目标预填，不自动提交。
	chatDraft string
	// pendingSuiteID 是从 U@suite 预选的套件；未选中具体目标时等待用户手动选定目标。
	pendingSuiteID  string
	pendingSuiteRev string
	// pendingEditGoalID 记录从对话/任务入口打开目标编辑时看板尚未加载的意图；加载后自动打开该目标编辑表单。
	pendingEditGoalID  string
	pendingEditPrefill string

	suiteCursor int
	suiteBackTo boardScreen
	helpBackTo  boardScreen
	suggest     boardSuggestState
	docs        boardDocsState
	billing     boardBillingState

	formKind   boardFormKind
	formFields []boardField
	formIdx    int
	formTopic  string
	formGoal   string
	formRev    uint64

	activity       boardActivityState
	deliveryReview boardDeliveryReviewState
	checkEditor    boardCheckEditor
	confirm        *boardConfirmSpec
	retry          *uiprotocol.BoardApplyArgs

	planTurns   map[boardPlanKey]*boardPlanTurn
	qa          boardQAState
	interaction interactionState
	presales    presalesState

	loadGen     int
	loadCancel  context.CancelFunc
	applyGen    int
	applyCancel context.CancelFunc

	notice         string
	lastReceipt    string
	backendChanged bool
	goalTasks      map[string]string
}

func newBoardState() boardState {
	return boardState{
		screen:        boardScreenMain,
		includeClosed: true,
		docs:          newBoardDocsState(),
		interaction:   newInteractionState(),
		presales:      newPresalesState(),
		goalTasks:     map[string]string{},
	}
}

func newBoardInput(placeholder string, limit int) textinput.Model {
	in := textinput.New()
	in.Placeholder = placeholder
	in.SetVirtualCursor(false)
	if limit > 0 {
		in.CharLimit = limit
	}
	return in
}

func (m *model) cancelBoard() {
	m.clearBoardActivity()
	m.closeBoardBilling()
	cancelSlot(&m.board.loadCancel)
	cancelSlot(&m.board.applyCancel)
	m.cancelBoardSuggest()
	m.cancelBoardDocs()
	m.cancelPresales()
}

func (m *model) cancelBoardSuggest() {
	cancelSlot(&m.board.suggest.cancel)
	m.board.suggest.gen++
	m.board.suggest.loading = false
}

func (m *model) clearBoardSuggestion() {
	m.cancelBoardSuggest()
	m.board.suggest = boardSuggestState{gen: m.board.suggest.gen}
}

// openBoardFromChat 从对话界面按 F2 进入议题与目标看板，保留对话草稿供新建目标预填。
func (m *model) openBoardFromChat() tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	m.closeChatMenu("")
	m.chat.question.clearSensitive()
	m.chat.question.blurInputs()
	m.chat.input.Blur()
	m.board.chatDraft = strings.TrimSpace(m.chat.input.Value())
	m.board.screen, m.board.focus, m.mode, m.err = boardScreenMain, boardPaneList, modeBoard, nil
	caps := m.boardCaps()
	if !caps.Board.Available && strings.TrimSpace(caps.Board.Reason) != "" {
		m.board.notice = "看板不可用：" + SafeText(caps.Board.Reason)
		return nil
	}
	return m.startBoardLoad()
}

// returnFromBoardToChat 从看板退回对话界面，保留原对话与输入框草稿，不取消目标。
// 若当前对话绑定了正式目标，同步看板可能已发生的跨端答题/取消/修订变更并触发只读核对。
func (m *model) returnFromBoardToChat(notice string) tea.Cmd {
	m.cancelBoardSuggest()
	m.cancelInteraction()
	m.cancelPresales()
	m.stopPWPoll()
	m.clearInteractionDrafts()
	m.clearBoardDocs()
	m.blurBoardInputs()
	m.board.qa.clearSensitive()
	m.mode, m.err = modeChat, nil
	if notice != "" {
		m.chat.notice = notice
	}
	syncCmd := m.syncBoundGoalFromBoardReturn()
	if m.chatQuestionFocused() {
		m.chat.input.Blur()
		m.focusChatQuestionInnerInput()
	} else {
		m.chat.input.Focus()
	}
	return syncCmd
}

func (m *model) blurBoardInputs() {
	m.board.deliveryReview.reason.Blur()
	for i := range m.board.formFields {
		m.board.formFields[i].input.Blur()
	}
	m.board.docs.searchInput.Blur()
	m.board.qa.blur()
	m.blurInteractionInputs()
	m.blurPresalesInputs()
}

func (m *model) startBoardGet(args uiprotocol.BoardGetArgs, suggest bool, goalRev uint64) tea.Cmd {
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	slot, genPtr := &m.board.loadCancel, &m.board.loadGen
	if suggest {
		slot, genPtr = &m.board.suggest.cancel, &m.board.suggest.gen
		m.board.suggest.loading = true
	} else {
		m.board.loading = true
	}
	return startSlotRPC(slot, genPtr, callTimeout, client, uiprotocol.FuncBoardGet, args,
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return boardLoadMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				suggest: suggest, goalID: args.GoalID, goalRev: goalRev, out: out, err: err,
			}
		})
}

func (m *model) startBoardLoad() tea.Cmd {
	m.board.notice = "正在读取议题与目标看板…"
	return m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0)
}

// startBoardSuggest 通过 ui.board.get 请求当前目标的只读套件建议，不发模型、不落库也不自动选用。
func (m *model) startBoardSuggest(g uiprotocol.BoardGoal) tea.Cmd {
	s := &m.board.suggest
	s.goalID, s.goalRev, s.errText, s.missing = g.ID, g.Revision, "", false
	args := uiprotocol.BoardGetArgs{
		GoalID:        g.ID,
		IncludeClosed: m.board.includeClosed,
		SuggestSuites: true,
	}
	if s.edited {
		dims := s.currentDims()
		// 显式传非 nil 指针（全空即 {} 清空本次查询维度），并向后兼容旧 deliverable/intent 字段。
		args.Dimensions = &dims
		args.Deliverable, args.Intent = dims.Deliverable, dims.Intent
		if boardDimsEmpty(dims) {
			m.board.notice = fmt.Sprintf("正在清空本次查询维度并按标题补查建议（%s，只读不落库）…", SafeText(g.Title))
		} else {
			m.board.notice = fmt.Sprintf("正在按手工纠正维度补查建议（%s，只读不落库不自动选用）…", formatBoardDims(&dims, ""))
		}
	} else if g.Suite != nil && g.Suite.Dimensions != nil && !boardDimsEmpty(*g.Suite.Dimensions) {
		m.board.notice = fmt.Sprintf("正在按目标已确认维度请求建议（%s，只读不落库）…", formatBoardDims(g.Suite.Dimensions, ""))
	} else {
		m.board.notice = fmt.Sprintf("正在按目标标题请求套件建议（%s，只读查询不发聊天模型）…", SafeText(g.Title))
	}
	return m.startBoardGet(args, true, g.Revision)
}

func (m *model) startBoardApply(args uiprotocol.BoardApplyArgs, isSecret bool) tea.Cmd {
	if m.board.applying {
		m.board.notice = "正在提交，请等待后台回执，不会重复发送。"
		return nil
	}
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	if args.ExpectedBackendInstanceID == "" {
		args.ExpectedBackendInstanceID = expectedInst
	}
	if strings.TrimSpace(args.CommandID) == "" {
		if args.CommandID = newCommandID(); args.CommandID == "" {
			m.board.notice = "无法生成命令编号，未提交；请稍后重试。"
			return nil
		}
	}
	m.board.applying, m.board.notice, m.board.retry = true, "正在提交："+boardActionLabel(args.Action)+"…", nil
	if !isSecret {
		cp := args
		m.board.retry = &cp
	}
	cmdID, action := args.CommandID, args.Action
	goalID, questionID, canceled := args.GoalID, args.QuestionID, args.Canceled
	return startSlotRPC(&m.board.applyCancel, &m.board.applyGen, callTimeout, client, uiprotocol.FuncBoardApply, args,
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return boardApplyMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				commandID: cmdID, action: action, goalID: goalID, questionID: questionID,
				isSecret: isSecret, canceled: canceled, out: out, err: err,
			}
		})
}

func (m *model) syncSingleBoardGoal(out uiprotocol.BoardOut, goalID string) {
	// ui.board.get 带 GoalID 只返回单个目标投影；仅原地同步套件清单与该目标，绝不覆盖其余议题和目标。
	if len(out.Suites) > 0 {
		m.board.data.Suites = out.Suites
	}
	if updated, ok := findVal(out.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == goalID }); ok {
		if idx := slices.IndexFunc(m.board.data.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == updated.ID }); idx >= 0 {
			m.board.data.Goals[idx] = updated
		}
	}
}

func (m *model) applyBoardLoad(msg boardLoadMsg) tea.Cmd {
	if msg.suggest {
		m.applyBoardSuggest(msg)
		return nil
	}
	if msg.docs {
		m.applyBoardDocs(msg)
		return nil
	}
	if msg.gen != m.board.loadGen || msg.boundGen != m.boardBackendGen() {
		return nil
	}
	m.board.loading, m.board.loadCancel = false, nil
	if msg.err != nil {
		m.handleBoardError("读取看板失败", msg.err)
		return nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		m.board.backendChanged, m.board.retry, m.board.notice = true, nil, reason
		return nil
	}
	if msg.goalID != "" {
		m.syncSingleBoardGoal(msg.out, msg.goalID)
		if m.board.screen == boardScreenDeliveryReview {
			g, ok := m.selectedBoardGoal()
			d, found := boardCurrentReviewDelivery(g)
			if ok && g.ID == msg.goalID && found && d.Review != nil {
				state := &m.board.deliveryReview
				m.board.backendChanged = false
				state.revision, state.digest, state.ready = g.Revision, d.Review.ReviewDigest, true
				m.board.notice = "已读取当前交付复核信息。"
			}
		}
		return nil
	}
	m.board.backendChanged, m.board.loaded, m.board.data = false, true, msg.out
	m.rebuildBoardItems(nil)
	m.refreshProjectGoalOwners()
	m.resolveAppendConflict()
	m.guardBoardDocsAfterRefresh()
	m.syncBoardQAAfterLoad()
	var cmds []tea.Cmd
	if m.board.pendingEditGoalID != "" {
		cmds = append(cmds, m.openPendingBoardGoalEdit())
	}
	if m.board.pendingSuiteID != "" {
		m.board.notice = fmt.Sprintf("已预选套件 %s（未发送给聊天模型）：请按 ↑↓ 选中具体目标后按 u 确认选用（不会自动套用第一个目标）。", SafeText(m.board.pendingSuiteID))
	} else if m.board.notice == "正在读取议题与目标看板…" {
		m.board.notice = fmt.Sprintf("已同步：%d 个议题 · %d 个目标 · %d 条待答",
			msg.out.Summary.TopicCount, msg.out.Summary.GoalCount, msg.out.Summary.PendingQuestionCount)
	}
	if m.mode == modeChat && m.chat.menu.active && m.chat.menu.match.Resource == ResSuite {
		m.refreshChatSuiteMenu()
	}
	return tea.Batch(cmds...)
}

func (m *model) syncBoardQAAfterLoad() {
	if m.board.screen != boardScreenQuestion {
		return
	}
	qa := &m.board.qa
	g, ok := m.boardGoalByID(qa.goalID)
	if !ok || g.PendingQuestion == nil || g.PendingQuestion.ID != qa.question.ID {
		qa.clearSensitive()
		qa.blur()
		m.board.screen = boardScreenMain
		if m.board.notice == "正在只读刷新看板以核对当前待答状态（不重发）…" {
			m.board.notice = "已核对：原待答问题已结束或由接收方确认完成，可继续其他动作。"
		}
		return
	}
	qa.goalRev = g.Revision
	qa.question = *g.PendingQuestion
	if isSecretDeliveryUncertain(qa.question) {
		qa.clearSensitive()
		qa.blur()
		if m.board.notice == "正在只读刷新看板以核对当前待答状态（不重发）…" {
			m.board.notice = "已核对：凭据交付仍未确认（已禁止重发）；请先向接收方核对状态，核实后按 Ctrl+X 安全结束本题。"
		}
	} else if m.board.notice == "正在只读刷新看板以核对当前待答状态（不重发）…" {
		m.board.notice = "已核对：该待答问题仍等待处理。"
		if in := m.activeBoardQAInput(); in != nil {
			in.Focus()
		}
	}
}

func (m *model) markBoardSecretUncertainLocally(goalID, questionID string) {
	if m.board.screen == boardScreenQuestion && m.board.qa.goalID == goalID && m.board.qa.question.ID == questionID {
		if m.board.qa.question.Secret == nil {
			m.board.qa.question.Secret = &uiprotocol.BoardSecretMeta{}
		}
		m.board.qa.question.Secret.DeliveryState = uiprotocol.SecretDeliveryStateUncertain
		m.board.qa.clearSensitive()
		m.board.qa.blur()
	}
	for i := range m.board.data.Goals {
		g := &m.board.data.Goals[i]
		if g.ID == goalID && g.PendingQuestion != nil && g.PendingQuestion.ID == questionID {
			if g.PendingQuestion.Secret == nil {
				g.PendingQuestion.Secret = &uiprotocol.BoardSecretMeta{}
			}
			g.PendingQuestion.Secret.DeliveryState = uiprotocol.SecretDeliveryStateUncertain
			break
		}
	}
}

func (m *model) applyBoardSuggest(msg boardLoadMsg) {
	s := &m.board.suggest
	if msg.gen != s.gen || msg.boundGen != m.boardBackendGen() {
		return
	}
	s.loading, s.cancel = false, nil
	// 跨目标保护：响应返回时用户已切到其它目标或议题，直接忽略。
	if m.board.selectedKind != "goal" || m.board.selectedGoalID != msg.goalID {
		return
	}
	if msg.err != nil {
		s.result, s.missing = nil, false
		m.handleBoardError("套件建议查询失败", msg.err)
		s.errText = m.board.notice
		return
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		s.result, s.missing, s.errText = nil, false, reason
		m.board.backendChanged, m.board.notice = true, reason
		return
	}
	m.board.backendChanged = false
	m.syncSingleBoardGoal(msg.out, msg.goalID)
	g, ok := m.selectedBoardGoal()
	if !ok || g.ID != msg.goalID {
		return
	}
	if msg.out.Suggestion == nil {
		s.result, s.missing = nil, true
		m.board.notice = "后台未返回套件建议；可按 r 补查，或直接 ↑↓ 手工选套件按 Enter 确认。"
		return
	}
	sug := *msg.out.Suggestion
	if sug.GoalID != "" && sug.GoalID != g.ID {
		s.result, s.errText = nil, fmt.Sprintf("后台返回的建议归属 %s 与当前目标 %s 不一致，已忽略。", SafeText(sug.GoalID), SafeText(g.ID))
		m.board.notice = s.errText
		return
	}
	if (sug.Revision > 0 && g.Revision > 0 && sug.Revision != g.Revision) || (msg.goalRev > 0 && g.Revision > msg.goalRev) {
		s.result, s.errText = nil, fmt.Sprintf("目标修订已更新（当前 r%d），原建议已过期，请按 r 重新补查。", g.Revision)
		m.board.notice = s.errText
		return
	}
	s.result, s.errText, s.missing, s.detailScroll = &sug, "", false, 0
	if !s.edited {
		if sug.Dimensions != nil {
			s.loadDims(sug.Dimensions)
		} else if g.Suite != nil {
			s.loadDims(g.Suite.Dimensions)
		}
	}
	switch {
	case sug.Unavailable:
		m.board.notice = "套件建议服务暂不可用（故障）：可按 r 补查，或直接 ↑↓ 手工选套件按 Enter 确认。"
	case sug.NeedsClarify || (sug.Recommended == "" && len(sug.Candidates) == 0):
		m.board.notice = "未匹配到确定套件，请澄清：按 d/i/s/o 纠正维度（0 重置）后按 r 补查，或直接 ↑↓ 手选。"
	case sug.Recommended != "":
		// 仅高亮推荐套件便于核对，绝不自动选用或跳过确认页。
		if idx := slices.IndexFunc(m.boardSuites(), func(it uiprotocol.BoardSuiteInfo) bool { return it.SuiteID == sug.Recommended }); idx >= 0 {
			m.board.suiteCursor = idx
		}
		m.board.notice = fmt.Sprintf("建议套件 %s（仅建议不自动选用）：Enter 确认，d/i/s/o 改维度（0 重置）后按 r 补查。", SafeText(sug.Recommended))
	default:
		m.board.notice = fmt.Sprintf("返回 %d 个候选套件（不自动选用）：↑↓ 选后 Enter 确认，或 d/i/s/o 改维度按 r 补查。", len(sug.Candidates))
	}
}

func (m *model) applyBoardApply(msg boardApplyMsg) tea.Cmd {
	if msg.gen != m.board.applyGen || msg.boundGen != m.boardBackendGen() {
		return nil
	}
	m.board.applying, m.board.applyCancel = false, nil
	m.board.qa.clearSensitive()
	if msg.err != nil {
		if code, _, ok := uiErrCode(msg.err); ok {
			switch {
			case code == uiprotocol.CodeSecretDeliveryUncertain:
				m.markBoardSecretUncertainLocally(msg.goalID, msg.questionID)
				m.board.notice = "凭据交付未确认（已停止且禁止重发）：请先向接收方核对状态；按 Ctrl+R 只读刷新核对，核实后按 Ctrl+X 安全结束本题。"
				return m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0)
			case code == uiprotocol.CodeSecretRejected:
				m.board.notice = "凭据交付被接收方明确拒绝（未生效，未自动重发）：请核对后重新输入凭据，或按 Ctrl+X 取消。"
				if m.board.screen == boardScreenQuestion {
					if in := m.activeBoardQAInput(); in != nil {
						in.Focus()
					}
				}
				return nil
			case msg.isSecret && !msg.canceled && code == uiprotocol.CodeDependencyUnavailable:
				m.board.notice = "凭据未发出（接收管道当前不可用，未自动重发）：请检查接收服务状态后再试，或按 Ctrl+X 取消。"
				if m.board.screen == boardScreenQuestion {
					if in := m.activeBoardQAInput(); in != nil {
						in.Focus()
					}
				}
				return nil
			case msg.isSecret && !msg.canceled && (code == uiprotocol.CodeTimeout || code == uiclient.CodeTimeout || code == uiclient.CodeTransport || code == uiclient.CodeCanceled):
				m.markBoardSecretUncertainLocally(msg.goalID, msg.questionID)
				m.board.notice = "凭据交付结果未确认（通信超时或中断，已禁止重发）：正在只读刷新核对状态，请先向接收方核对。"
				return m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0)
			}
		}
		m.handleBoardError(boardActionLabel(msg.action)+"失败", msg.err)
		if msg.action == uiprotocol.BoardActionSelectSuite {
			if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeAccessDenied {
				m.board.notice += "（可能与已确认维度存在硬性排除冲突或套件未授权，可按 Esc 调整维度或改选套件）"
			}
		}
		return nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		m.board.backendChanged, m.board.retry, m.board.confirm, m.board.notice = true, nil, nil, reason
		return nil
	}
	m.board.backendChanged, m.board.retry, m.board.confirm = false, nil, nil
	m.clearBoardDocs()
	m.clearBoardSuggestion()
	m.board.loaded, m.board.data = true, msg.out
	m.rebuildBoardItems(msg.out.Receipt)
	if msg.action == uiprotocol.BoardActionSelectSuite {
		m.board.pendingSuiteID, m.board.pendingSuiteRev = "", ""
	}
	if msg.out.Receipt != nil {
		m.board.lastReceipt = formatBoardReceipt(msg.action, *msg.out.Receipt)
	}
	m.blurBoardInputs()
	m.board.screen, m.board.detailY = boardScreenMain, 0
	m.board.notice = m.postApplyNotice(msg.action, msg.out.Receipt)
	return nil
}

func (m *model) postApplyNotice(action string, rec *uiprotocol.BoardReceipt) string {
	base := boardActionLabel(action) + "已完成"
	if rec != nil {
		if s := humanizeBoardReceiptSummary(action, rec.Summary); s != "" {
			base = s
		}
		if rec.Replayed {
			base += "（幂等重放）"
		}
	}
	if g, ok := m.selectedBoardGoal(); ok {
		switch {
		case action == uiprotocol.BoardActionStartWork && g.PendingQuestion != nil:
			return base + " · 目标产生待答问题（" + SafeText(g.PendingQuestion.KindLabel) + "），按 a 答复，按 Enter 查看详情/交付"
		case g.PendingQuestion != nil && action == uiprotocol.BoardActionAnswerQuestion:
			return base + " · 仍有待答问题，按 a 继续答复"
		case action == uiprotocol.BoardActionAnswerQuestion:
			return base + " · 如需继续生成业务草稿，按 w 启动当前目标业务动作"
		}
	}
	return base
}

func (m *model) handleBoardError(prefix string, err error) {
	if backendChanged(err) {
		m.board.backendChanged, m.board.retry = true, nil
		m.board.notice = "后台实例已变化，原命令未重发；请退出后重新连接目标后台。"
		return
	}
	m.board.notice = prefix + "：" + SafeText(err.Error())
}

func formatBoardReceipt(action string, r uiprotocol.BoardReceipt) string {
	op := r.Operation
	if op == uiprotocol.BoardActionUpdateGoal && (action == uiprotocol.BoardActionSelectSuite || action == uiprotocol.BoardActionAppendGoal) {
		op = action
	}
	text := boardActionLabel(op)
	if r.TargetID != "" {
		text += " " + SafeText(r.TargetID)
	}
	if r.Revision > 0 {
		text += fmt.Sprintf(" r%d", r.Revision)
	}
	if s := humanizeBoardReceiptSummary(action, r.Summary); s != "" {
		text += " · " + s
	}
	if r.Replayed {
		text += "（重放）"
	}
	return text
}

var boardReceiptSummaryLabels = map[string]string{
	"created topic": "已新建议题", "updated topic": "已更新议题", "created goal": "已新建目标",
	"pause_goal": "已暂停目标", "paused goal": "已暂停目标", "resume_goal": "已恢复目标", "resumed goal": "已恢复目标",
	"cancel_goal": "已取消目标", "canceled goal": "已取消目标", "complete_goal": "已完成目标", "completed goal": "已完成目标",
	"reopen_goal": "已重新打开目标", "reopened goal": "已重新打开目标", "asked question": "已发起待答问题",
	"answered question": "已提交答复", "canceled question": "已取消待答问题", "linked task": "已关联编码任务",
	"started run": "已开始执行", "finished run": "已完成执行", "recorded delivery": "已记录交付物",
	"withdrew delivery": "已撤回交付物", "recorded score": "已记录评分", "requested approval": "已发起审批",
	"decided approval": "已处理审批",
}

// humanizeBoardReceiptSummary 将后台可能返回的英文命令摘要转为可读中文，保留原有中文摘要。
func humanizeBoardReceiptSummary(action, raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	if lower == "updated goal" {
		if action == uiprotocol.BoardActionSelectSuite {
			return "已选用套件"
		}
		if action == uiprotocol.BoardActionAppendGoal {
			return "已追加目标内容"
		}
		return "已更新目标"
	}
	if label, ok := boardReceiptSummaryLabels[lower]; ok {
		return label
	}
	return SafeText(s)
}

// rebuildBoardItems 按议题分组重建列表，并严格保持用户已选中的目标或议题。
func (m *model) rebuildBoardItems(rec *uiprotocol.BoardReceipt) {
	b := &m.board
	goalsByTopic, topicExists := map[string][]uiprotocol.BoardGoal{}, map[string]bool{}
	for _, t := range b.data.Topics {
		topicExists[t.ID] = true
	}
	var orphanGoals []uiprotocol.BoardGoal
	for _, g := range b.data.Goals {
		if topicExists[g.TopicID] {
			goalsByTopic[g.TopicID] = append(goalsByTopic[g.TopicID], g)
		} else {
			orphanGoals = append(orphanGoals, g)
		}
	}
	items := make([]boardItem, 0, len(b.data.Topics)+len(b.data.Goals))
	for _, t := range b.data.Topics {
		items = append(items, boardItem{kind: "topic", topicID: t.ID})
		for _, g := range goalsByTopic[t.ID] {
			items = append(items, boardItem{kind: "goal", topicID: t.ID, goalID: g.ID})
		}
	}
	for _, g := range orphanGoals {
		items = append(items, boardItem{kind: "goal", topicID: g.TopicID, goalID: g.ID})
	}
	b.items = items
	if len(items) == 0 {
		b.cursor, b.offset = 0, 0
		b.selectedKind, b.selectedTopicID, b.selectedGoalID = "", "", ""
		m.clearBoardSuggestion()
		m.clearBoardDocs()
		return
	}
	if rec != nil {
		if target := firstNonEmpty(rec.ResultID, rec.TargetID); target != "" {
			kind := map[string]string{uiprotocol.BoardActionCreateGoal: "goal", uiprotocol.BoardActionCreateTopic: "topic"}[rec.Operation]
			if kind != "" {
				if idx := findBoardItem(items, kind, target); idx >= 0 {
					m.setBoardCursor(idx)
					return
				}
			}
		}
	}
	// 优先还原用户上次明确选中的目标或议题，绝不默默跳回第一个目标。
	for _, want := range [][2]string{
		{b.selectedKind, pickIDByKind(b.selectedKind, b.selectedTopicID, b.selectedGoalID)},
		{"goal", b.selectedGoalID},
		{"topic", b.selectedTopicID},
	} {
		if want[0] != "" && want[1] != "" {
			if idx := findBoardItem(items, want[0], want[1]); idx >= 0 {
				m.setBoardCursor(idx)
				return
			}
		}
	}
	m.setBoardCursor(clampInt(b.cursor, 0, len(items)-1))
}

func pickIDByKind(kind, topicID, goalID string) string {
	if kind == "goal" {
		return goalID
	}
	if kind == "topic" {
		return topicID
	}
	return ""
}

func (m *model) setBoardCursor(idx int) {
	b := &m.board
	if len(b.items) == 0 {
		b.cursor, b.selectedKind, b.selectedTopicID, b.selectedGoalID = 0, "", "", ""
		m.clearBoardSuggestion()
		m.clearBoardDocs()
		return
	}
	prevGoal := b.selectedGoalID
	b.cursor = clampInt(idx, 0, len(b.items)-1)
	it := b.items[b.cursor]
	b.selectedKind, b.selectedTopicID, b.selectedGoalID, b.detailY = it.kind, it.topicID, it.goalID, 0
	if prevGoal != b.selectedGoalID || (b.suggest.goalID != "" && b.suggest.goalID != b.selectedGoalID) {
		m.clearBoardSuggestion()
	}
	if prevGoal != b.selectedGoalID || (b.docs.goalID != "" && b.docs.goalID != b.selectedGoalID) {
		m.clearBoardDocs()
	}
}

func findBoardItem(items []boardItem, kind, id string) int {
	return slices.IndexFunc(items, func(it boardItem) bool {
		return it.kind == kind && pickIDByKind(kind, it.topicID, it.goalID) == id
	})
}

func (m *model) boardTopicByID(id string) (uiprotocol.BoardTopic, bool) {
	return findVal(m.board.data.Topics, func(t uiprotocol.BoardTopic) bool { return t.ID == id })
}

func (m *model) boardGoalByID(id string) (uiprotocol.BoardGoal, bool) {
	return findVal(m.board.data.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == id })
}

// selectedBoardGoal 仅当当前光标确实停在某个目标行上时返回该目标，绝不回退到第一个目标。
func (m *model) selectedBoardGoal() (uiprotocol.BoardGoal, bool) {
	if m.board.selectedKind != "goal" || m.board.selectedGoalID == "" {
		return uiprotocol.BoardGoal{}, false
	}
	return m.boardGoalByID(m.board.selectedGoalID)
}

func (m *model) selectedBoardTopic() (uiprotocol.BoardTopic, bool) {
	if m.board.selectedTopicID == "" {
		return uiprotocol.BoardTopic{}, false
	}
	return m.boardTopicByID(m.board.selectedTopicID)
}

// requireBoardGoal 统一要求光标停在具体目标行上；落在议题行时明确提示先移动到目标。
func (m *model) requireBoardGoal(action string) (uiprotocol.BoardGoal, bool) {
	if g, ok := m.selectedBoardGoal(); ok {
		return g, true
	}
	if m.board.selectedKind == "topic" {
		m.board.notice = "当前停在议题上，请先按 ↑↓ 移动到并选中具体目标再" + action + "（不会默默作用于第一个目标）。"
	} else {
		m.board.notice = "请先按 ↑↓ 选中具体目标再" + action + "。"
	}
	return uiprotocol.BoardGoal{}, false
}

func (m *model) openBoardConfirm(spec boardConfirmSpec, notice string) {
	cp := spec
	m.board.confirm, m.board.screen, m.board.detailY = &cp, boardScreenConfirm, 0
	if notice != "" {
		m.board.notice = notice
	}
}

func (m *model) boardSuites() []uiprotocol.BoardSuiteInfo {
	if len(m.board.data.Suites) > 0 {
		return m.board.data.Suites
	}
	return m.boardCaps().Board.Suites
}

func (m *model) openBoardHelp(backTo boardScreen) {
	if backTo != boardScreenDetail && backTo != boardScreenDocs && backTo != boardScreenPresales {
		backTo = boardScreenMain
	}
	m.board.helpBackTo, m.board.screen, m.board.detailY = backTo, boardScreenHelp, 0
}

func (m *model) handleBoardKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		m.board.qa.clearSensitive()
		return m, m.quit()
	}
	switch m.board.screen {
	case boardScreenActivity:
		return m, m.handleBoardActivityKey(key)
	case boardScreenGoalConversation:
		return m, m.handleBoardConversationKey(msg)
	case boardScreenHelp:
		if key == "esc" || key == "h" || key == "f1" || key == "enter" {
			back := m.board.helpBackTo
			if back != boardScreenDetail && back != boardScreenDocs && back != boardScreenPresales {
				back = boardScreenMain
			}
			m.board.screen, m.board.detailY = back, 0
			if back == boardScreenDocs && !m.board.docs.reading {
				m.board.docs.searchInput.Focus()
				return m, textinput.Blink
			}
		} else {
			m.scrollBoardDetail(key)
		}
		return m, nil
	case boardScreenForm:
		return m.handleBoardFormKey(msg)
	case boardScreenDeliveryReview:
		return m.handleBoardDeliveryReviewKey(msg)
	case boardScreenRequiredChecks:
		return m.handleBoardRequiredChecksKey(key)
	case boardScreenConfirm:
		return m.handleBoardConfirmKey(key)
	case boardScreenSuite:
		return m.handleBoardSuiteKey(key)
	case boardScreenDocs:
		return m.handleBoardDocsKey(msg)
	case boardScreenQuestion:
		return m.handleBoardQAKey(msg)
	case boardScreenInteraction:
		return m.handleInteractionKey(msg)
	case boardScreenPresales:
		return m.handlePresalesKey(msg)
	case boardScreenDetail:
		return m.handleBoardDetailKey(key)
	default:
		return m.handleBoardMainKey(key)
	}
}

func (m *model) handleBoardPaste(msg tea.PasteMsg) tea.Cmd {
	if m.board.screen == boardScreenGoalConversation {
		return m.updateBoardConversationInput(msg)
	}
	if m.board.screen == boardScreenDeliveryReview && m.board.deliveryReview.reason.Focused() {
		var cmd tea.Cmd
		m.board.deliveryReview.reason, cmd = m.board.deliveryReview.reason.Update(msg)
		return cmd
	}
	if m.board.screen == boardScreenForm && m.board.formIdx >= 0 && m.board.formIdx < len(m.board.formFields) {
		var cmd tea.Cmd
		m.board.formFields[m.board.formIdx].input, cmd = m.board.formFields[m.board.formIdx].input.Update(msg)
		return cmd
	}
	if m.board.screen == boardScreenDocs {
		return m.handleBoardDocsPaste(msg)
	}
	if m.board.screen == boardScreenQuestion {
		return m.handleBoardQAPaste(msg)
	}
	if m.board.screen == boardScreenPresales {
		return m.handlePresalesPaste(msg)
	}
	if m.board.screen == boardScreenInteraction {
		return m.handleInteractionPaste(msg)
	}
	return nil
}

func (m *model) scrollBoardDetail(key string) bool {
	switch key {
	case "up", "k":
		m.board.detailY = max(m.board.detailY-1, 0)
	case "down", "j":
		m.board.detailY++
	case "pgup":
		m.board.detailY = max(m.board.detailY-m.listHeight(), 0)
	case "pgdown":
		m.board.detailY += m.listHeight()
	default:
		return false
	}
	return true
}

// handleBoardGoalActionKey 统一处理主视图与全屏详情页共用的看板动作快捷键。
func (m *model) handleBoardGoalActionKey(key string, backTo boardScreen) (bool, tea.Cmd) {
	switch key {
	case "f10":
		return true, m.openBoardActivity(false)
	case "f11":
		return true, m.openBoardGoalConversation(backTo)
	case "h", "f1":
		m.openBoardHelp(backTo)
		return true, nil
	case "ctrl+r":
		return true, m.startBoardLoad()
	case "r":
		return true, m.openBoardSuitePicker(backTo, true)
	case "d":
		return true, m.openBoardDocs(backTo)
	case "+", "m":
		return true, m.openBoardForm(boardFormAppendGoal)
	case "p":
		return true, m.prepareBoardGoalState(false)
	case "x":
		return true, m.prepareBoardGoalState(true)
	case "u":
		return true, m.openBoardSuitePicker(backTo, false)
	case "w":
		return true, m.prepareBoardStartWork(backTo)
	case "W", "Y":
		if g, ok := m.requireBoardGoal("请先选择原目标"); ok {
			return true, m.startBoardPlanTurn(g, key == "Y")
		}
		return true, nil
	case "a":
		return true, m.openBoardQuestion()
	case "v":
		return true, m.openBoardGoalTask(backTo)
	case "ctrl+t":
		return true, m.openTaskSteerFromBoard(backTo)
	case "b":
		return true, m.openBoardInteraction(backTo)
	case "y":
		return true, m.openBoardDeliveryVerify(backTo)
	case "i":
		return true, m.openBoardDeliveryReview(backTo)
	case "s":
		return true, m.openBoardPresales(backTo)
	case "f8":
		return true, m.openPresalesWorkflowFromBoard(backTo)
	case "f":
		return true, m.triggerBoardPresalesVerify()
	case "o":
		return true, m.openBoardPresalesReopen(backTo)
	}
	return false, nil
}

func (m *model) handleBoardMainKey(key string) (tea.Model, tea.Cmd) {
	if handled, cmd := m.handleBoardGoalActionKey(key, boardScreenMain); handled {
		return m, cmd
	}
	switch key {
	case "esc":
		return m, m.returnFromBoardToChat("已返回对话界面，草稿已保留。")
	case "tab":
		m.board.focus = 1 - m.board.focus
	case "up", "k", "down", "j", "pgup", "pgdown":
		if m.board.focus == boardPaneDetail {
			m.scrollBoardDetail(key)
		} else if len(m.board.items) > 0 {
			page := max(m.listHeight()-2, 1)
			step := map[string]int{"up": -1, "k": -1, "down": 1, "j": 1, "pgup": -page, "pgdown": page}[key]
			m.setBoardCursor(m.board.cursor + step)
		}
	case "c":
		m.board.includeClosed = !m.board.includeClosed
		return m, m.startBoardLoad()
	case "enter":
		if g, ok := m.requireBoardGoal("按 Enter 查看详情与交付物"); ok {
			m.board.screen, m.board.detailY = boardScreenDetail, 0
			return m, m.startBoardDetailPresalesVerify(g)
		}
	case "t":
		return m, m.openBoardForm(boardFormCreateTopic)
	case "g":
		return m, m.openBoardForm(boardFormCreateGoal)
	case "e":
		if m.board.selectedKind == "goal" {
			return m, m.openBoardForm(boardFormEditGoal)
		}
		if m.board.selectedKind == "topic" {
			return m, m.openBoardForm(boardFormEditTopic)
		}
		m.board.notice = "当前没有选中的议题或目标。"
	}
	return m, nil
}

func (m *model) handleBoardDetailKey(key string) (tea.Model, tea.Cmd) {
	if m.boardBillingOpen() {
		switch key {
		case "esc":
			m.closeBoardBilling()
			m.board.detailY = 0
		case "f9", "ctrl+r":
			return m, m.readBoardBilling(0)
		case "[":
			return m, m.readBoardBilling(-1)
		case "]":
			return m, m.readBoardBilling(1)
		default:
			m.scrollBoardDetail(key)
		}
		return m, nil
	}
	if key == "f9" {
		return m, m.readBoardBilling(0)
	}
	if handled, cmd := m.handleBoardGoalActionKey(key, boardScreenDetail); handled {
		return m, cmd
	}
	switch key {
	case "esc":
		m.stopPWPoll()
		m.board.screen, m.board.detailY = boardScreenMain, 0
	case "e":
		return m, m.openBoardForm(boardFormEditGoal)
	default:
		m.scrollBoardDetail(key)
	}
	return m, nil
}

func initBoardFormFields(specs []boardFieldSpec) []boardField {
	fields := make([]boardField, len(specs))
	for i, sp := range specs {
		in := newBoardInput(sp.placeholder, sp.limit)
		if sp.value != "" {
			in.SetValue(sp.value)
		}
		fields[i] = boardField{label: sp.label, input: in}
	}
	return fields
}

// openBoardGoalEditForEntry 从对话或任务入口打开现有目标编辑表单：看板已加载时直接打开；
// 未加载或快照里没有该目标时先按同实例只读刷新，加载后自动打开，避免要求用户再手动跳到看板按 e。
func (m *model) openBoardGoalEditForEntry(goalID, prefill string) tea.Cmd {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" {
		m.status = "缺少要编辑的目标编号"
		return nil
	}
	if g, ok := m.boardGoalByID(goalID); ok {
		return m.openBoardGoalEditNow(g, prefill)
	}
	m.board.pendingEditGoalID, m.board.pendingEditPrefill = goalID, prefill
	m.status = "正在读取目标 " + SafeText(goalID) + " 的最新修订以打开编辑表单…"
	if !m.board.loading {
		return m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0)
	}
	return nil
}

// openPendingBoardGoalEdit 在看板刷新后兑现先前的编辑意图；找不到目标时明确提示，不改投其他目标。
func (m *model) openPendingBoardGoalEdit() tea.Cmd {
	goalID, prefill := m.board.pendingEditGoalID, m.board.pendingEditPrefill
	m.board.pendingEditGoalID, m.board.pendingEditPrefill = "", ""
	if goalID == "" {
		return nil
	}
	g, ok := m.boardGoalByID(goalID)
	if !ok {
		m.board.notice = "未找到要编辑的目标 " + SafeText(goalID) + "；请刷新看板后重试，未打开其他目标。"
		return nil
	}
	return m.openBoardGoalEditNow(g, prefill)
}

// openBoardGoalEditNow 用看板现有编辑表单打开指定目标，并保留从当前入口带入的输入。
func (m *model) openBoardGoalEditNow(g uiprotocol.BoardGoal, prefill string) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	m.closeChatMenu("")
	m.chat.input.Blur()
	m.board.selectedKind, m.board.selectedGoalID, m.board.selectedTopicID = "goal", g.ID, g.TopicID
	m.board.screen, m.board.focus, m.mode, m.err = boardScreenMain, boardPaneList, modeBoard, nil
	m.board.notice = fmt.Sprintf("已从当前入口打开目标 %s（r%d）的编辑表单；Esc 取消并保留原输入。", SafeText(g.ID), g.Revision)
	cmd := m.openBoardForm(boardFormEditGoal)
	if strings.TrimSpace(prefill) != "" && len(m.board.formFields) > 1 {
		m.board.formFields[0].input.Blur()
		m.board.formFields[1].input.SetValue(strings.TrimSpace(prefill))
		m.board.formFields[1].input.CursorEnd()
		m.board.formFields[1].input.Focus()
		m.board.formIdx = 1
	}
	return cmd
}

func (m *model) openBoardForm(kind boardFormKind) tea.Cmd {
	b := &m.board
	b.formFields, b.formIdx, b.formTopic, b.formGoal, b.formRev = nil, 0, "", "", 0
	b.checkEditor = boardCheckEditor{}
	var specs []boardFieldSpec
	switch kind {
	case boardFormCreateTopic:
		specs = []boardFieldSpec{
			{"议题标题", "必填：例如 售前女装推荐 或 库存提示改动", "", 120},
			{"议题简介", "可选：说明背景与范围", "", 240},
		}
	case boardFormEditTopic:
		t, ok := m.selectedBoardTopic()
		if !ok {
			b.notice = "请先选中一个议题再编辑。"
			return nil
		}
		b.formTopic, b.formRev = t.ID, t.Revision
		specs = []boardFieldSpec{{"议题标题", "议题标题", t.Title, 120}, {"议题简介", "议题简介", t.Summary, 240}}
	case boardFormCreateGoal:
		t, ok := m.selectedBoardTopic()
		if !ok {
			b.notice = "请先按 t 新建议题或选中已有议题，再新建目标。"
			return nil
		}
		b.formTopic = t.ID
		specs = []boardFieldSpec{
			{"目标标题", "必填：目标名称", clip(b.chatDraft, 40), 120},
			{"目标说明", "可选：目标详细说明", b.chatDraft, 300},
			{"约束条件", "可选：多项用中文/英文逗号分隔", "", 240},
			{"验收标准", "可选：多项用中文/英文逗号分隔", "", 240},
			{"初始备注", "可选：补充背景备注", "", 240},
		}
	case boardFormEditGoal:
		g, ok := m.requireBoardGoal("编辑")
		if !ok {
			return nil
		}
		b.formGoal, b.formRev = g.ID, g.Revision
		b.checkEditor.objective = g.Objective
		b.checkEditor.initial = slices.Clone(g.RequiredChecks)
		b.checkEditor.selected = slices.Clone(g.RequiredChecks)
		specs = []boardFieldSpec{
			{"目标标题", "目标标题", g.Title, 120},
			{"目标说明", "目标说明", g.Objective, 300},
			{"约束条件", "约束条件（留空则不覆盖）", strings.Join(g.Constraints, "，"), 240},
			{"验收标准", "验收标准（留空则不覆盖）", strings.Join(g.Acceptance, "，"), 240},
			{"追加备注", "可选：顺带追加一条备注", "", 240},
		}
	case boardFormAppendGoal:
		g, ok := m.requireBoardGoal("追加内容")
		if !ok {
			return nil
		}
		b.formGoal, b.formRev = g.ID, g.Revision
		specs = []boardFieldSpec{
			{"追加备注", "至少填一项：新增备注", "", 240},
			{"追加约束", "可选：多项用逗号分隔", "", 240},
			{"追加验收", "可选：多项用逗号分隔", "", 240},
		}
	}
	b.formFields, b.formKind, b.screen = initBoardFormFields(specs), kind, boardScreenForm
	if len(b.formFields) > 0 {
		b.formFields[0].input.Focus()
		b.formFields[0].input.CursorEnd()
	}
	return textinput.Blink
}

func (m *model) handleBoardFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	b := &m.board
	switch key := msg.String(); key {
	case "ctrl+k":
		if b.formKind == boardFormCreateGoal || b.formKind == boardFormEditGoal {
			m.blurBoardInputs()
			b.screen = boardScreenRequiredChecks
			return m, m.startTaskOptions()
		}
		return m, nil
	case "esc":
		m.blurBoardInputs()
		b.screen, b.notice = boardScreenMain, "已取消表单，未提交。"
		return m, nil
	case "tab", "down", "shift+tab", "up":
		if len(b.formFields) > 1 {
			b.formFields[b.formIdx].input.Blur()
			b.formIdx = (b.formIdx + stepDir(key == "shift+tab" || key == "up") + len(b.formFields)) % len(b.formFields)
			b.formFields[b.formIdx].input.Focus()
		}
		return m, textinput.Blink
	case "enter":
		spec, errMsg := m.buildBoardFormConfirm()
		if errMsg != "" {
			b.notice = errMsg
			return m, nil
		}
		if reason := m.applyRequiredChecksToConfirm(spec); reason != "" {
			b.notice = reason
			return m, nil
		}
		m.blurBoardInputs()
		m.openBoardConfirm(*spec, "请核对变更内容，按 y 或 Enter 确认提交，Esc 取消。")
		return m, nil
	}
	if b.formIdx >= 0 && b.formIdx < len(b.formFields) {
		var cmd tea.Cmd
		b.formFields[b.formIdx].input, cmd = b.formFields[b.formIdx].input.Update(msg)
		return m, cmd
	}
	return m, nil
}

func goalFormSummary(header, title, obj string, cons, acc []string, noteLabel, note string) []string {
	return []string{
		header, "目标标题：" + emptyDash(title), "目标说明：" + emptyDash(obj),
		"约束条件：" + emptyDash(strings.Join(cons, "；")), "验收标准：" + emptyDash(strings.Join(acc, "；")),
		noteLabel + "：" + emptyDash(note),
	}
}

func (m *model) buildBoardFormConfirm() (*boardConfirmSpec, string) {
	b := &m.board
	val := func(i int) string {
		if f, ok := atVal(b.formFields, i); ok {
			return strings.TrimSpace(f.input.Value())
		}
		return ""
	}
	switch b.formKind {
	case boardFormCreateTopic:
		title, summary := val(0), val(1)
		if title == "" {
			return nil, "议题标题不能为空。"
		}
		return &boardConfirmSpec{
			title:   "确认新建议题",
			summary: []string{"议题标题：" + SafeText(title), "议题简介：" + emptyDash(summary)},
			args:    uiprotocol.BoardApplyArgs{Action: uiprotocol.BoardActionCreateTopic, Title: title, Summary: summary},
			backTo:  boardScreenForm,
		}, ""
	case boardFormEditTopic:
		title, summary := val(0), val(1)
		if title == "" && summary == "" {
			return nil, "编辑议题至少需要填写标题或简介。"
		}
		return &boardConfirmSpec{
			title:   "确认编辑议题",
			summary: []string{fmt.Sprintf("议题 %s（修订 %d）", SafeText(b.formTopic), b.formRev), "标题：" + emptyDash(title), "简介：" + emptyDash(summary)},
			args:    uiprotocol.BoardApplyArgs{Action: uiprotocol.BoardActionUpdateTopic, TopicID: b.formTopic, ExpectedRevision: b.formRev, Title: title, Summary: summary},
			backTo:  boardScreenForm,
		}, ""
	case boardFormCreateGoal, boardFormEditGoal:
		title, obj, cons, acc, note := val(0), val(1), splitBoardList(val(2)), splitBoardList(val(3)), val(4)
		if b.formKind == boardFormCreateGoal {
			if title == "" {
				return nil, "目标标题不能为空。"
			}
			return &boardConfirmSpec{
				title:   "确认新建目标",
				summary: goalFormSummary("归属议题："+SafeText(b.formTopic), title, obj, cons, acc, "初始备注", note),
				args:    uiprotocol.BoardApplyArgs{Action: uiprotocol.BoardActionCreateGoal, TopicID: b.formTopic, Title: title, Objective: obj, Constraints: cons, Acceptance: acc, Note: note},
				backTo:  boardScreenForm,
			}, ""
		}
		if title == "" && obj == "" && len(cons) == 0 && len(acc) == 0 && note == "" {
			return nil, "编辑目标至少需要提供一项修改内容。"
		}
		return &boardConfirmSpec{
			title:   "确认编辑目标",
			summary: goalFormSummary(fmt.Sprintf("目标 %s（修订 %d）", SafeText(b.formGoal), b.formRev), title, obj, cons, acc, "追加备注", note),
			args:    uiprotocol.BoardApplyArgs{Action: uiprotocol.BoardActionUpdateGoal, GoalID: b.formGoal, ExpectedRevision: b.formRev, Title: title, Objective: obj, Constraints: cons, Acceptance: acc, Note: note},
			backTo:  boardScreenForm,
		}, ""
	case boardFormAppendGoal:
		note, cons, acc := val(0), splitBoardList(val(1)), splitBoardList(val(2))
		if note == "" && len(cons) == 0 && len(acc) == 0 {
			return nil, "追加内容至少需要填写备注、约束或验收之一。"
		}
		return &boardConfirmSpec{
			title: "确认追加目标内容",
			summary: []string{
				fmt.Sprintf("目标 %s（修订 %d）", SafeText(b.formGoal), b.formRev),
				"追加备注：" + emptyDash(note), "追加约束：" + emptyDash(strings.Join(cons, "；")), "追加验收：" + emptyDash(strings.Join(acc, "；")),
			},
			args:   uiprotocol.BoardApplyArgs{Action: uiprotocol.BoardActionAppendGoal, GoalID: b.formGoal, ExpectedRevision: b.formRev, Constraints: cons, Acceptance: acc, Note: note},
			backTo: boardScreenForm,
		}, ""
	}
	return nil, "无效的表单状态。"
}

// prepareBoardGoalState 统一处理目标暂停/恢复与取消的确认页准备。
func (m *model) prepareBoardGoalState(cancel bool) tea.Cmd {
	verb := "暂停或恢复"
	if cancel {
		verb = "取消目标"
	}
	g, ok := m.requireBoardGoal(verb)
	if !ok {
		return nil
	}
	summary := []string{
		fmt.Sprintf("目标：%s（%s，修订 %d）", SafeText(g.Title), SafeText(g.ID), g.Revision),
		"当前状态：" + SafeText(g.StatusLabel),
	}
	var action, title, reason string
	if cancel {
		if g.Status == "canceled" {
			m.board.notice = "该目标已取消。"
			return nil
		}
		action, title, reason = uiprotocol.BoardActionCancelGoal, "确认取消目标", "用户在看板取消目标"
		summary = append(summary, "说明：取消后目标不再执行，保留历史证据与记录。")
	} else {
		if g.Status == "canceled" || g.Status == "completed" {
			m.board.notice = "已结束或已取消的目标不能暂停/恢复。"
			return nil
		}
		action, title, reason = uiprotocol.BoardActionPauseGoal, "确认暂停目标", "用户在看板暂停目标"
		if g.Status == "paused" {
			action, title, reason = uiprotocol.BoardActionResumeGoal, "确认恢复目标", "用户在看板恢复目标"
		}
	}
	m.openBoardConfirm(boardConfirmSpec{
		title: title, summary: summary, backTo: m.board.screen,
		args: uiprotocol.BoardApplyArgs{Action: action, GoalID: g.ID, ExpectedRevision: g.Revision, Reason: reason},
	}, "")
	return nil
}

func suiteCandidateReason(sug *uiprotocol.SuiteSuggestion, suiteID string) string {
	if sug == nil {
		return ""
	}
	if c, ok := findVal(sug.Candidates, func(c uiprotocol.SuiteCandidate) bool {
		return c.SuiteID == suiteID && strings.TrimSpace(c.Reason) != ""
	}); ok {
		return c.Reason
	}
	if sug.Recommended == suiteID {
		return sug.Reason
	}
	return ""
}

func suiteConfirmSpec(
	g uiprotocol.BoardGoal,
	s uiprotocol.BoardSuiteInfo,
	backTo boardScreen,
	sug *uiprotocol.SuiteSuggestion,
	dims *uiprotocol.BoardDimensions,
) boardConfirmSpec {
	summary := []string{
		fmt.Sprintf("目标：%s（%s，修订 %d）", SafeText(g.Title), SafeText(g.ID), g.Revision),
		fmt.Sprintf("套件：%s（%s v%s · %s）", SafeText(s.Name), SafeText(s.SuiteID), SafeText(s.SuiteRevision), SafeText(s.Mode)),
		"交付物：" + formatSuiteArtifact(s.ArtifactType, false),
	}
	summary = append(summary, suiteEffectLines("实际副作用：", s.Effects)...)

	var prevDims uiprotocol.BoardDimensions
	if g.Suite != nil && g.Suite.Dimensions != nil {
		prevDims = *g.Suite.Dimensions
	}
	var argDims *uiprotocol.BoardDimensions
	if dims != nil && !boardDimsEmpty(*dims) {
		cp := *dims
		argDims = &cp
		line := "确认维度：" + formatBoardDims(&cp, "")
		if !boardDimsEmpty(prevDims) && prevDims != cp {
			line += "（更新原已确认维度：" + formatBoardDims(&prevDims, "") + "）"
		} else {
			line += "（确认后随套件绑定保存）"
		}
		summary = append(summary, line)
	} else if !boardDimsEmpty(prevDims) {
		summary = append(summary, "维度重置：本次未指定维度，确认后将重置原已确认维度（"+formatBoardDims(&prevDims, "")+"）。")
	} else {
		summary = append(summary, "确认维度：无（按目标默认）")
	}

	if sug != nil && sug.Recommended != "" && sug.Recommended != s.SuiteID {
		summary = append(summary, fmt.Sprintf("手选覆盖：本次手选 %s 将有意覆盖当前建议推荐 %s（选用依据由后台按人工确认生成）。",
			SafeText(s.SuiteID), SafeText(sug.Recommended)))
	} else if sug != nil && (sug.NeedsClarify || sug.Unavailable) {
		summary = append(summary, "手选说明：当前建议未形成确定推荐，本次按人工手选绑定（选用依据由后台生成）。")
	}
	if g.Suite != nil && g.Suite.SuiteID != s.SuiteID {
		summary = append(summary, fmt.Sprintf("覆盖已选套件：将从原绑定 %s v%s 改选为 %s v%s。",
			SafeText(g.Suite.SuiteID), SafeText(g.Suite.SuiteRevision), SafeText(s.SuiteID), SafeText(s.SuiteRevision)))
	}
	if reason := suiteCandidateReason(sug, s.SuiteID); strings.TrimSpace(reason) != "" {
		summary = append(summary, "建议依据："+SafeText(reason))
	}
	summary = append(summary,
		"简介："+SafeText(s.Summary),
		"边界：选中套件仅绑定目标，不会自动执行业务或写入外部系统；选用依据由后台生成。",
	)
	return boardConfirmSpec{
		title: "确认选用预置套件", summary: summary, backTo: backTo,
		args: uiprotocol.BoardApplyArgs{
			Action: uiprotocol.BoardActionSelectSuite, GoalID: g.ID, ExpectedRevision: g.Revision,
			SuiteID: s.SuiteID, SuiteRevision: s.SuiteRevision, Dimensions: argDims,
		},
	}
}

func (m *model) openBoardSuitePicker(backTo boardScreen, autoSuggest bool) tea.Cmd {
	action := "选用套件"
	if autoSuggest {
		action = "请求套件建议（刷新请按 Ctrl+R）"
	}
	g, ok := m.requireBoardGoal(action)
	if !ok {
		return nil
	}
	suites := m.boardSuites()
	if len(suites) == 0 && !autoSuggest {
		m.board.notice = "当前没有可选用的预置套件，请先按 Ctrl+R 刷新。"
		return nil
	}
	targetSuite := m.board.pendingSuiteID
	if targetSuite == "" && g.Suite != nil {
		targetSuite = g.Suite.SuiteID
	}
	idx := max(slices.IndexFunc(suites, func(s uiprotocol.BoardSuiteInfo) bool { return s.SuiteID == targetSuite }), 0)
	if backTo != boardScreenDetail {
		backTo = boardScreenMain
	}
	m.board.suiteBackTo, m.board.suiteCursor, m.board.screen = backTo, idx, boardScreenSuite
	// 每次进入套件/建议页都按当前目标的已确认维度重新载入，防止 Esc 残留草稿或跨目标串扰。
	m.clearBoardSuggestion()
	m.board.suggest.goalID, m.board.suggest.goalRev = g.ID, g.Revision
	if g.Suite != nil && g.Suite.Dimensions != nil {
		m.board.suggest.loadDims(g.Suite.Dimensions)
	}
	if autoSuggest {
		return m.startBoardSuggest(g)
	}
	m.board.notice = "↑↓ 选套件，Enter 确认（仅绑定不执行），d/i/s/o 纠正维度（0 重置），r 查建议，Esc 返回。"
	return nil
}

func (m *model) handleBoardSuiteKey(key string) (tea.Model, tea.Cmd) {
	suites, s := m.boardSuites(), &m.board.suggest
	switch key {
	case "esc":
		wasEdited := s.edited
		m.clearBoardSuggestion()
		back := m.board.suiteBackTo
		if back != boardScreenDetail {
			back = boardScreenMain
		}
		m.board.screen = back
		if wasEdited {
			m.board.notice = "已取消选用套件，未保存本次维度修改。"
		} else {
			m.board.notice = "已取消选用套件。"
		}
	case "up", "k", "down", "j":
		if len(suites) > 0 {
			m.board.suiteCursor = clampInt(m.board.suiteCursor+stepDir(key == "up" || key == "k"), 0, len(suites)-1)
			s.detailScroll = 0
		}
	case "pgup", "[":
		step := max(m.listHeight()-3, 3)
		if key == "[" {
			step = 3
		}
		s.detailScroll = max(s.detailScroll-step, 0)
	case "pgdown", "]":
		step := max(m.listHeight()-3, 3)
		if key == "]" {
			step = 3
		}
		s.detailScroll += step
	case "home":
		s.detailScroll = 0
	case "end":
		s.detailScroll = 1 << 20
	case "d", "i", "s", "o":
		if def, opt, ok := s.cycleDim(key); ok {
			m.board.notice = fmt.Sprintf("%s维度已切换为 %s，按 r 补查建议，Enter 确认后才保存。", def.name, opt.label)
		}
	case "0":
		s.resetDims()
		m.board.notice = "已重置全部 4 项维度（交付物/意图/阶段/类目），按 r 清空本次查询补查，确认后重置保存。"
	case "tab":
		// 展开或折叠套件建议附带的资源与能力候选详情（纯本地只读视图）。
		if s.result == nil || !hasResourceSuggestDetail(s.result.Resources) {
			s.resourcesExpanded = false
			s.detailScroll = 0
			m.board.notice = "本次建议未返回可展开的资源建议详情（后台未提供具体候选或缺口）；按 r 补查或直接 ↑↓ 手选，不会自动安装或授权。"
			return m, nil
		}
		s.resourcesExpanded = !s.resourcesExpanded
		s.detailScroll = 0
		if s.resourcesExpanded {
			m.board.notice = "已展开资源与能力建议详情（来源、版本、适用范围、标签依据、可用性与缺项）；PgUp/PgDn 或 [/] 滚动，Tab 折叠。不会自动安装、授权或外发私有上下文。"
		} else {
			m.board.notice = "已收起资源与能力建议详情；按 Tab 可重新展开。"
		}
	case "r":
		if g, ok := m.selectedBoardGoal(); ok {
			return m, m.startBoardSuggest(g)
		}
		m.board.screen, m.board.notice = boardScreenMain, "当前未选中具体目标，无法请求建议。"
	case "enter":
		g, ok := m.selectedBoardGoal()
		if !ok || len(suites) == 0 {
			m.board.screen = boardScreenMain
			return m, nil
		}
		chosen := suites[clampInt(m.board.suiteCursor, 0, len(suites)-1)]
		dims := s.currentDims()
		var dimPtr *uiprotocol.BoardDimensions
		if !boardDimsEmpty(dims) {
			dimPtr = &dims
		}
		m.openBoardConfirm(suiteConfirmSpec(g, chosen, boardScreenSuite, s.result, dimPtr),
			"请确认选用预置套件与维度（仅绑定目标，不自动执行）；y/Enter 确认，Esc 取消。")
	}
	return m, nil
}

func (m *model) prepareBoardStartWork(backTo boardScreen) tea.Cmd {
	g, ok := m.requireBoardGoal("按 w 确认执行")
	if !ok {
		return nil
	}
	if g.PendingQuestion != nil {
		if g.PlanQuestion != nil && g.PlanQuestion.ID == g.PendingQuestion.ID {
			return m.openBoardQuestion()
		}
		m.board.notice = "当前目标有未答问题（" + SafeText(g.PendingQuestion.KindLabel) + "），请先按 a 完成答复或取消后再按 w。"
		return nil
	}
	if g.Suite == nil {
		m.board.notice = "请先按 u 为该目标选用预置套件（或按 r 请求套件建议），再按 w 确认执行。"
		return nil
	}
	if g.Status == "paused" || g.Status == "canceled" || g.Status == "completed" {
		m.board.notice = "当前目标状态（" + SafeText(g.StatusLabel) + "）无法执行任务。"
		return nil
	}
	if isCodingSuiteBinding(g.Suite) {
		if g.PlanQuestion != nil && g.PlanQuestion.Status == "answered" {
			return m.startBoardPlanResume(g, backTo)
		}
		if m.boardPlanningAgent(m.boardCaps()) != "" {
			return m.startBoardPlanTurn(g, false)
		}
		return m.openBoardCodingForm(g, backTo)
	}
	summary := []string{
		fmt.Sprintf("目标：%s（%s，修订 %d）", SafeText(g.Title), SafeText(g.ID), g.Revision),
		fmt.Sprintf("已选套件：%s（%s v%s）", SafeText(g.Suite.Name), SafeText(g.Suite.SuiteID), SafeText(g.Suite.SuiteRevision)),
	}
	if g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID {
		summary = append(summary, m.boardPresalesStartSource(), boardPresalesStartRecheck,
			"条件齐备后仅生成待人工复核草稿，不外发、不建单。缺少条件时，先按 a 答复，再按 w 核对并确认执行。")
	}
	m.openBoardConfirm(boardConfirmSpec{
		title:   "确认执行",
		summary: summary,
		args:    uiprotocol.BoardApplyArgs{Action: uiprotocol.BoardActionStartWork, GoalID: g.ID, ExpectedRevision: g.Revision, WorkKind: g.Suite.SuiteID},
		backTo:  backTo,
	}, "")
	return nil
}

func isCodingSuiteBinding(s *uiprotocol.BoardSuiteBinding) bool {
	return s != nil && s.SuiteID == uiprotocol.SuiteCodingID && s.SuiteRevision == uiprotocol.SuiteCodingRevision
}

func (m *model) enterTasksFromBoard(backTo boardScreen) {
	m.blurBoardInputs()
	m.mode = modeTasks
	m.tasks.returnToChat, m.tasks.returnToBoard, m.tasks.boardReturnScreen, m.tasks.boardBinding = false, true, backTo, nil
}

func (m *model) leaveTaskInputs() {
	m.tasks.input.Blur()
	m.tasks.goal.Blur()
	m.tasks.deadline.Blur()
	m.tasks.returnToChat, m.tasks.returnToBoard, m.tasks.boardBinding = false, false, nil
}

func (m *model) openBoardCodingForm(g uiprotocol.BoardGoal, backTo boardScreen) tea.Cmd {
	if !m.boardCaps().Tasks.ExecutionAvailable {
		m.board.notice = m.taskUnavailableNotice("启动编码目标")
		return nil
	}
	if m.tasks.pending.busy() {
		m.board.notice = "上一条编码任务命令仍在提交或结果待确认；请先核对结果（回对话按 Ctrl+S），不会重复发起。"
		return nil
	}
	goalText := firstNonEmpty(g.Objective, g.Title)
	if goalText == "" {
		m.board.notice = "当前目标正文与标题均为空，请先按 e 编辑目标后再按 w 发起编码任务。"
		return nil
	}
	m.enterTasksFromBoard(backTo)
	m.openTaskForm(goalText, false)
	m.tasks.boardBinding = &boardTaskBinding{goalID: g.ID, goalRevision: g.Revision, title: strings.TrimSpace(g.Title), goalText: goalText}
	m.tasks.field = fieldProfile
	m.focusTaskField()
	m.status = fmt.Sprintf("已绑定看板目标 %s（r%d，目标只读；编辑请 Esc 回看板按 e）；逐项核对至 deadline 后按 Enter 进入确认页", SafeText(g.ID), g.Revision)
	return m.withTaskOptions(textinput.Blink)
}

func (m *model) boardGoalTaskID(g uiprotocol.BoardGoal) string {
	if g.CurrentTask != nil {
		if id := strings.TrimSpace(g.CurrentTask.TaskID); id != "" {
			return id
		}
	}
	for i := len(g.Runs) - 1; i >= 0; i-- {
		if id := strings.TrimSpace(g.Runs[i].TaskID); id != "" {
			return id
		}
	}
	if m.board.goalTasks != nil {
		return strings.TrimSpace(m.board.goalTasks[g.ID])
	}
	return ""
}

func (m *model) openBoardGoalTask(backTo boardScreen) tea.Cmd {
	g, ok := m.requireBoardGoal("按 v 查看关联编码任务")
	if !ok {
		return nil
	}
	taskID := m.boardGoalTaskID(g)
	if taskID == "" {
		m.board.notice = "当前目标尚无关联的编码任务；绑定 teda/coding v1 后按 w 发起。"
		return nil
	}
	if !m.boardCaps().Tasks.ExecutionAvailable {
		m.board.notice = m.taskUnavailableNotice("查看关联编码任务")
		return nil
	}
	m.enterTasksFromBoard(backTo)
	m.tasks.input.Focus()
	return m.withTaskOptions(textinput.Blink, m.openTaskDetail(taskID))
}

func (m *model) returnToBoard(notice string, reload bool) tea.Cmd {
	back := m.tasks.boardReturnScreen
	m.leaveTaskInputs()
	m.mode, m.err = modeBoard, nil
	if back != boardScreenDetail {
		back = boardScreenMain
	}
	m.board.screen = back
	if notice != "" {
		m.board.notice = notice
	}
	if reload {
		return m.startBoardLoad()
	}
	return nil
}

func (m *model) handleBoardConfirmKey(key string) (tea.Model, tea.Cmd) {
	b := &m.board
	if b.confirm == nil {
		b.screen = boardScreenMain
		return m, nil
	}
	switch key {
	case "esc", "n":
		if b.applying {
			b.notice = "正在提交，请等待后台回执。"
			return m, nil
		}
		back := b.confirm.backTo
		b.confirm, b.retry, b.screen = nil, nil, back
		if back == boardScreenForm && b.formIdx >= 0 && b.formIdx < len(b.formFields) {
			b.formFields[b.formIdx].input.Focus()
		}
		b.notice = "已取消操作，未提交。"
	case "y", "enter":
		if b.applying {
			b.notice = "正在提交，请等待后台回执，不会重复发送。"
			return m, nil
		}
		args := b.confirm.args
		if b.retry != nil && b.retry.Action == args.Action && b.retry.GoalID == args.GoalID && b.retry.TopicID == args.TopicID {
			args.CommandID = b.retry.CommandID
		}
		return m, m.startBoardApply(args, b.confirm.isSecret)
	default:
		m.scrollBoardDetail(key)
	}
	return m, nil
}

var boardActionLabels = map[string]string{
	uiprotocol.BoardActionCreateTopic:    "新建议题",
	uiprotocol.BoardActionUpdateTopic:    "编辑议题",
	uiprotocol.BoardActionCreateGoal:     "新建目标",
	uiprotocol.BoardActionUpdateGoal:     "编辑目标",
	uiprotocol.BoardActionAppendGoal:     "追加目标",
	uiprotocol.BoardActionPauseGoal:      "暂停目标",
	uiprotocol.BoardActionResumeGoal:     "恢复目标",
	uiprotocol.BoardActionCancelGoal:     "取消目标",
	uiprotocol.BoardActionSelectSuite:    "选用套件",
	uiprotocol.BoardActionAskQuestion:    "发起提问",
	uiprotocol.BoardActionAnswerQuestion: "提交答复",
	uiprotocol.BoardActionCancelQuestion: "取消问题",
	uiprotocol.BoardActionStartWork:      "确认执行",
	uiprotocol.BoardActionReopenGoal:     "重新打开目标",
	uiprotocol.BoardActionVerifyDelivery: "复核交付草稿",
	uiprotocol.BoardActionAcceptDelivery: "接受交付",
	uiprotocol.BoardActionReturnDelivery: "退回交付",
}

func boardActionLabel(action string) string { return lookupLabel(boardActionLabels, action, "") }

func splitBoardList(raw string) []string {
	parts := strings.FieldsFunc(strings.TrimSpace(raw), func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '；'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "（空）"
	}
	return SafeText(s)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
