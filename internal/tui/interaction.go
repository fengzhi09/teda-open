package tui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// interactionSubScreen 是工具终端内部的子视图。
type interactionSubScreen int

const (
	interactionScreenMain interactionSubScreen = iota
	interactionScreenGrantForm
	interactionScreenProposeForm
	interactionScreenReview   // 提案核查与批准/拒绝弹窗
	interactionScreenConfirm  // 撤销授权 / 停止确认弹窗
	interactionScreenEvidence // 私有证据只读查看
)

// interactionSection 是工具终端主视图的五个分区。
type interactionSection int

const (
	interactionSecDrivers interactionSection = iota
	interactionSecGrants
	interactionSecProposals
	interactionSecReceipts
	interactionSecDeliveries
)

type interactionConfirmKind int

const (
	interactionConfirmNone interactionConfirmKind = iota
	interactionConfirmRevoke
	interactionConfirmStopProposal
	interactionConfirmStopGoal
	interactionConfirmDeliveryRegrant
)

type interactionFieldKey string

const (
	interactionFieldSiteOrigin      interactionFieldKey = "site_origin"
	interactionFieldPathPrefix      interactionFieldKey = "path_prefix"
	interactionFieldSiteURL         interactionFieldKey = "site_url"
	interactionFieldContextID       interactionFieldKey = "context_id"
	interactionFieldAppID           interactionFieldKey = "app_id"
	interactionFieldWindowID        interactionFieldKey = "window_id"
	interactionFieldWindowTitle     interactionFieldKey = "window_title"
	interactionFieldWindowTitlePref interactionFieldKey = "window_title_prefix"
	interactionFieldTTL             interactionFieldKey = "ttl"
	interactionFieldControlID       interactionFieldKey = "control_id"
	interactionFieldControlRole     interactionFieldKey = "control_role"
	interactionFieldControlLocator  interactionFieldKey = "control_locator"
	interactionFieldControlLabel    interactionFieldKey = "control_label"
	interactionFieldInputText       interactionFieldKey = "input_text"
	interactionFieldNavigateURL     interactionFieldKey = "navigate_url"
	interactionFieldReadAttribute   interactionFieldKey = "read_attribute"
	interactionFieldExpectedSummary interactionFieldKey = "expected_summary"
	interactionFieldPreviewPath     interactionFieldKey = "preview_path"
	interactionFieldAssertControlID interactionFieldKey = "assert_control_id"
	interactionFieldAssertValue     interactionFieldKey = "assert_value"
)

type interactionField struct {
	key   interactionFieldKey
	label string
	input textinput.Model
}

// interactionTargetBinding 表示从当前目标已有授权、受信绑定或提案中提取的可靠站点/窗口绑定候选；
// 窗口候选严格要求显式 AppID 与 WindowID，绝不以模糊标题冒充窗口身份。
type interactionTargetBinding struct {
	kind           string
	driverID       string
	contextID      string
	siteOrigin     string
	url            string
	pathPrefix     string
	appID          string
	windowID       string
	processID      int
	windowTitle    string
	practiceWindow bool
	source         string
}

type interactionConfirmSpec struct {
	kind            interactionConfirmKind
	title           string
	summary         []string
	grantID         string
	proposalID      string
	deliveryID      string
	deliveryVersion int
	deliveryMode    string
	receiptID       string
}

type interactionDeliveryRegrantRecord struct {
	grantID    string
	receiptID  string
	mismatchAt time.Time
}

type interactionPrefillKind int

const (
	interactionPrefillNone interactionPrefillKind = iota
	interactionPrefillMain
	interactionPrefillGrant
	interactionPrefillReview
	interactionPrefillEvidence
)

// interactionActionPrefill 描述从主对话受控动作提议切入现有工具终端时的一次性首屏填充意图；
// 仅作首屏聚焦与受信只读字段预填，绝不自动提交授权、提案或审批。
type interactionActionPrefill struct {
	kind           interactionPrefillKind
	section        interactionSection
	proposalID     string
	receiptID      string
	driverID       string
	requiredScope  string
	target         uiprotocol.InteractionTargetRef
	allowedTargets []uiprotocol.InteractionTargetScopeRule
	needsWinBind   bool
}

type interactionChatOpenRequest struct {
	client      caller
	instanceID  string
	workspaceID string
	goalID      string
	goalTitle   string
	goalRev     uint64
	section     interactionSection
	notice      string
	prefill     *interactionActionPrefill
}

var (
	// interactionFastPollInterval 用于已批准待回执、执行中或存在失联待核查命令时的短周期只读跟进。
	// 作为变量仅便于测试缩短模拟等待，生产保持亚秒级跟进，绝不自动重发写命令。
	interactionFastPollInterval = 400 * time.Millisecond
	// interactionIdlePollInterval 用于工具终端打开期间的低频只读刷新，自动感知跨端提案与撤权。
	interactionIdlePollInterval = 1500 * time.Millisecond
)

// interactionDispatchedApproval 记录本端批准且后台已受理/待回执的提案快照；
// 仅用于回执空档期间的只读跟进与状态展示，绝不触发重发审批或二次执行。
type interactionDispatchedApproval struct {
	goalID     string
	proposalID string
	approvalID string
	dispatched bool
	proposal   uiprotocol.InteractionProposal
}

// interactionAwaitingReceipt 描述已批准或已领取但首条按 proposal_id 匹配的回执尚未落盘的中间态。
type interactionAwaitingReceipt struct {
	proposal          uiprotocol.InteractionProposal
	locallyDispatched bool
	confirmedOnServer bool
	stage             string // "approved" | "claimed"
}

type interactionState struct {
	backTo         boardScreen
	returnToChat   bool
	client         caller
	pendingPrefill *interactionActionPrefill
	sub            interactionSubScreen
	section        interactionSection
	cursor         int
	scrollY        int
	detailY        int

	goalID      string
	goalTitle   string
	goalRev     uint64
	workspaceID string
	instanceID  string
	boundGen    int

	loading         bool
	pollLoading     bool // 后台静默只读刷新在途（不覆盖主加载提示、编辑或滚动状态）
	pollArmed       bool
	pollGen         int
	pollCancel      context.CancelFunc
	pollErr         string
	pollFastOverride time.Duration // 仅测试注入短轮询间隔，生产保持 0 以走 interactionFastPollInterval
	pollIdleOverride time.Duration // 仅测试注入短轮询间隔，生产保持 0 以走 interactionIdlePollInterval
	minLoadGen      int // 写命令发起或结算后的读水位线，防止早于写操作的旧 GET 回退状态
	busy            bool // 写操作进行中，防连按与重复提交
	busyAction      string
	lastCommandID   string
	unknownCmdID    string // 失联/超时后保留的原命令编号，禁止自动重做
	unknownCmdKind  string // "grant" | "revoke" | "propose" | "approve" | "reject" | "stop" | "reconcile"
	unknownTargetID string // 失联命令关联的提案/授权/回执编号，仅用于只读核实

	dispatchedAwaiting map[string]interactionDispatchedApproval

	loadGen    int
	loadCancel context.CancelFunc
	actGen     int
	actCancel  context.CancelFunc

	data    uiprotocol.InteractionGetOut
	hasData bool
	notice  string
	errText string

	// 表单状态（授权 / 提案共用结构化选项 + 文本字段；禁止通用敏感输入开关）
	formDriverIdx        int
	formScopeMask        int // bit0=observe, bit1=screenshot, bit2=interact
	formActionIdx        int
	formTargetIdx        int // 0=site, 1=window
	formClear            bool
	formPracticeWindow   bool // 窗口授权规则显式标记 PracticeWindow=true（仅客服草稿练习窗口）
	formDeliveryVerify   *uiprotocol.InteractionDeliveryVerification
	formRegrantConfirmed bool
	formRegrantReceiptID string
	formAssertKindIdx    int // 0=无断言, 1=control_text_contains, 2=control_text_equals
	formSafeControls     []uiprotocol.InteractionControlRef
	formSafeControlIdx   int
	formSensitiveBlocked bool
	formSensitiveReason  string
	formBindings         []interactionTargetBinding
	formBindingIdx       int
	formBoundProcessID   int
	formScrollY          int
	formFields           []interactionField
	formIdx              int

	// 跨步骤只读记忆：同一目标/交付通过观察证据解析出的安全控件，以及上次使用的相对 preview_path。
	cachedSafeControls map[string][]uiprotocol.InteractionControlRef
	lastPreviewPaths   map[string]string
	deliveryRegrants   map[string][]interactionDeliveryRegrantRecord

	// 写操作完成后优先定位刚创建的实体（例如刚提交的待审批提案或刚授予的新权限），防止刷新后回跳到老条目。
	pendingSelectSection interactionSection
	pendingSelectID      string

	// 提案核查弹窗绑定的不可变提案快照
	reviewProposal *uiprotocol.InteractionProposal

	// 确认弹窗（撤销 / 停止）
	confirm        *interactionConfirmSpec
	confirmScrollY int

	// 证据查看
	evidenceLoading bool
	evidenceOut     *uiprotocol.InteractionEvidenceOut
	evidenceErr     string
	evidenceY       int
}

type interactionGetMsg struct {
	gen            int
	boundGen       int
	expectedInst   string
	expectedWS     string
	expectedGoalID string
	silent         bool
	out            uiprotocol.InteractionGetOut
	err            error
}

type interactionPollMsg struct {
	pollGen      int
	boundGen     int
	goalID       string
	expectedInst string
	expectedWS   string
}

type interactionGrantMsg struct {
	gen                    int
	boundGen               int
	expectedInst           string
	cmdID                  string
	regrantKey             string
	regrantReceiptID       string
	regrantMismatchAt      time.Time
	regrantDeliveryID      string
	regrantDeliveryVersion int
	out                    uiprotocol.InteractionGrantOut
	err                    error
}

type interactionRevokeMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	cmdID        string
	grantID      string
	out          uiprotocol.InteractionGrantOut
	err          error
}

type interactionProposeMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	cmdID        string
	out          uiprotocol.InteractionProposeOut
	err          error
}

type interactionDecisionMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	cmdID        string
	approve      bool
	proposal     uiprotocol.InteractionProposal
	out          uiprotocol.InteractionDecisionOut
	err          error
}

type interactionStopMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	cmdID        string
	proposalID   string
	out          uiprotocol.InteractionStopOut
	err          error
}

type interactionReconcileMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	cmdID        string
	receiptID    string
	out          uiprotocol.InteractionReconcileOut
	err          error
}

type interactionEvidenceMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	out          uiprotocol.InteractionEvidenceOut
	err          error
}

func newInteractionState() interactionState {
	return interactionState{
		backTo:             boardScreenMain,
		sub:                interactionScreenMain,
		section:            interactionSecProposals,
		formScopeMask:      1, // 默认勾选 observe
		formBindingIdx:     -1,
		formSafeControlIdx: -1,
	}
}

func newInteractionCmdID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b[:]))
}

func (m *model) cancelInteraction() {
	it := &m.board.interaction
	cancelSlot(&it.loadCancel)
	cancelSlot(&it.actCancel)
	cancelSlot(&it.pollCancel)
	it.pollGen++
	it.pollArmed = false
	it.loadGen++
	it.minLoadGen = it.loadGen
	it.loading = false
	it.pollLoading = false
	it.pollErr = ""
	it.busy = false
	it.evidenceLoading = false
	it.dispatchedAwaiting = nil
}

// stopInteractionPolling 立即终止工具终端的后台只读轮询与在途读请求，
// 用于关闭工具页、切换目标或检测到实例/工作区漂移时确保零后续背景请求。
func (m *model) stopInteractionPolling() {
	it := &m.board.interaction
	cancelSlot(&it.loadCancel)
	cancelSlot(&it.pollCancel)
	it.pollGen++
	it.pollArmed = false
	it.loadGen++
	it.minLoadGen = it.loadGen
	it.loading = false
	it.pollLoading = false
	it.pollErr = ""
}

// bumpInteractionReadWatermark 在写命令发起或结算时推进读水位线，
// 丢弃早于本次写操作发起的迟到 ui.interaction.get，防止已派发/撤权状态被旧快照回退。
func (m *model) bumpInteractionReadWatermark() {
	it := &m.board.interaction
	cancelSlot(&it.loadCancel)
	it.loadGen++
	it.minLoadGen = it.loadGen
	it.loading = false
	it.pollLoading = false
}

func batchInteractionCmds(cmds ...tea.Cmd) tea.Cmd {
	nonNil := make([]tea.Cmd, 0, len(cmds))
	for _, c := range cmds {
		if c != nil {
			nonNil = append(nonNil, c)
		}
	}
	switch len(nonNil) {
	case 0:
		return nil
	case 1:
		return nonNil[0]
	default:
		return tea.Batch(nonNil...)
	}
}

func (m *model) blurInteractionInputs() {
	for i := range m.board.interaction.formFields {
		m.board.interaction.formFields[i].input.Blur()
	}
}

func (m *model) clearInteractionDrafts() {
	it := &m.board.interaction
	for i := range it.formFields {
		it.formFields[i].input.SetValue("")
		it.formFields[i].input.Blur()
	}
	it.formFields = nil
	it.formIdx = 0
	it.formClear = false
	it.formPracticeWindow = false
	it.formDeliveryVerify = nil
	it.formRegrantConfirmed = false
	it.formRegrantReceiptID = ""
	it.formAssertKindIdx = 0
	it.formSafeControls = nil
	it.formSafeControlIdx = -1
	it.formSensitiveBlocked = false
	it.formSensitiveReason = ""
	it.formBindings = nil
	it.formBindingIdx = -1
	it.formBoundProcessID = 0
	it.formScrollY = 0
	it.reviewProposal = nil
	it.confirm = nil
	it.confirmScrollY = 0
}

// openBoardInteraction 从看板打开浏览器/桌面工具终端。
func (m *model) openBoardInteraction(backTo boardScreen) tea.Cmd {
	return m.openBoardInteractionWithSection(backTo, interactionSecProposals, false)
}

// openBoardDeliveryVerify 从看板当前目标的交付区域直接进入工具终端的【交付核验】分区，
// 保留普通独立动作并允许直接围绕当前目标真实交付发起授权、核验提案、回执与证据核实。
func (m *model) openBoardDeliveryVerify(backTo boardScreen) tea.Cmd {
	if _, ok := m.requireBoardGoal("核验交付"); !ok {
		return nil
	}
	return m.openBoardInteractionWithSection(backTo, interactionSecDeliveries, true)
}

func (m *model) openBoardInteractionWithSection(backTo boardScreen, targetSection interactionSection, deliveryEntry bool) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	if backTo != boardScreenDetail {
		backTo = boardScreenMain
	}
	m.blurBoardInputs()
	it := &m.board.interaction
	client, caps, instID, wsID, boundGen := m.boardBackend()
	resolvedWS := firstNonEmpty(wsID, resolveWorkspaceID(caps, m.board.data.Workspace))

	var nextGoalID, nextGoalTitle string
	var nextGoalRev uint64
	if g, ok := m.selectedBoardGoal(); ok {
		nextGoalID = strings.TrimSpace(g.ID)
		nextGoalTitle = g.Title
		nextGoalRev = g.Revision
	}

	m.stopInteractionPolling()
	if it.boundGen != boundGen ||
		(it.client != nil && it.client != client) ||
		(instID != "" && it.instanceID != "" && it.instanceID != instID) ||
		(resolvedWS != "" && it.workspaceID != "" && it.workspaceID != resolvedWS) ||
		nextGoalID != it.goalID {
		m.cancelInteraction()
		it.actGen++
		it.hasData = false
		it.data = uiprotocol.InteractionGetOut{}
		it.dispatchedAwaiting = nil
		it.deliveryRegrants = nil
	}
	it.pendingSelectID = ""
	it.boundGen = boundGen
	it.instanceID = instID
	it.workspaceID = resolvedWS
	it.backTo = backTo
	it.returnToChat = false
	it.client = nil
	it.pendingPrefill = nil
	it.sub = interactionScreenMain
	it.cursor = 0
	it.scrollY = 0
	it.detailY = 0
	it.errText = ""
	it.pollErr = ""
	it.unknownCmdID = ""
	it.unknownCmdKind = ""
	it.unknownTargetID = ""
	it.reviewProposal = nil
	it.confirm = nil
	it.confirmScrollY = 0
	it.evidenceOut = nil
	it.evidenceErr = ""

	if nextGoalID != "" {
		it.goalID = nextGoalID
		it.goalTitle = nextGoalTitle
		it.goalRev = nextGoalRev
		it.section = targetSection
		if deliveryEntry {
			it.notice = fmt.Sprintf("正在加载目标「%s」的原交付状态与独立外部验证状态…", SafeText(nextGoalTitle))
		} else {
			it.notice = fmt.Sprintf("正在加载目标「%s」的工具能力、交付核验与待决提案…", SafeText(nextGoalTitle))
		}
	} else {
		it.goalID = ""
		it.goalTitle = ""
		it.goalRev = 0
		it.section = interactionSecDrivers
		it.notice = "当前未选中具体目标，仅查询工作区工具能力与驱动状态。"
	}
	m.board.screen = boardScreenInteraction
	return m.startInteractionGet()
}

// interactionBackend 返回当前工具终端应使用的后台客户端、预期实例、预期工作区与绑定代次。
// 从主对话受控动作进入且显式绑定正式服务实例时优先使用该客户端与对应身份快照；
// 若当前正式工作面已绑定独立受管实例 B，则绝不因请求指向初始预览客户端 A 而回退到 A；
// 从看板 F2 进入或未指定独立客户端时，统一走 m.boardBackend()（F026 受管客户端 B 优先）。
func (m *model) interactionBackend() (client caller, expectedInst, expectedWS string, boundGen int) {
	it := &m.board.interaction
	boardClient, _, boardInst, boardWS, boardGen := m.boardBackend()
	hasSeparateBoard := m.hasSeparateBoardBackend() || (boardClient != nil && boardClient != m.client)
	if it.client != nil && !(hasSeparateBoard && it.client == m.client) {
		inst := firstNonEmpty(
			strings.TrimSpace(it.instanceID),
			resolveClientInstanceID(it.client, uiprotocol.CapabilitiesOut{}),
		)
		ws := firstNonEmpty(strings.TrimSpace(it.workspaceID), boardWS)
		if inst == "" && it.client == boardClient {
			inst = boardInst
		}
		return it.client, inst, ws, boardGen
	}
	return boardClient, boardInst, boardWS, boardGen
}

// interactionClient 返回当前工具终端绑定的后台客户端；从主对话进入且宿主提供正式实例时优先使用正式实例，
// 从看板 F2 正常进入时沿用 m.boardBackend()（已绑定受管客户端 B 时绝不回退到预览客户端 A）。
func (m *model) interactionClient() caller {
	client, _, _, _ := m.interactionBackend()
	return client
}

// openInteractionFromChat 从主对话受控动作入口直接复用现有工具终端：
// 绑定正式服务实例与目标快照，保留主对话草稿，按 Esc 返回主对话并刷新动作提议状态。
func (m *model) openInteractionFromChat(req interactionChatOpenRequest) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	m.closeChatMenu("")
	m.chat.question.clearSensitive()
	m.chat.question.blurInputs()
	m.chat.input.Blur()
	m.blurBoardInputs()
	m.clearInteractionDrafts()

	it := &m.board.interaction
	prevClient, prevInst, prevWS, _ := m.interactionBackend()
	boardClient, boardCaps, boardInst, boardWS, boardGen := m.boardBackend()
	hasSeparateBoard := m.hasSeparateBoardBackend() || (boardClient != nil && boardClient != m.client)

	useReqClient := req.client != nil && !(hasSeparateBoard && req.client == m.client)
	var nextClient caller
	var resolvedInst, resolvedWS string
	if useReqClient {
		nextClient = req.client
		resolvedInst = firstNonEmpty(
			strings.TrimSpace(req.instanceID),
			resolveClientInstanceID(req.client, uiprotocol.CapabilitiesOut{}),
		)
		resolvedWS = firstNonEmpty(
			strings.TrimSpace(req.workspaceID),
			resolveWorkspaceID(boardCaps, nil),
			resolveWorkspaceID(m.caps, nil),
		)
	} else {
		nextClient = boardClient
		resolvedInst = firstNonEmpty(boardInst, strings.TrimSpace(req.instanceID))
		resolvedWS = firstNonEmpty(
			boardWS,
			strings.TrimSpace(req.workspaceID),
			resolveWorkspaceID(boardCaps, nil),
			resolveWorkspaceID(m.caps, nil),
		)
	}

	nextGoalID := strings.TrimSpace(req.goalID)
	m.stopInteractionPolling()
	if it.boundGen != boardGen ||
		(prevClient != nil && nextClient != nil && prevClient != nextClient) ||
		(resolvedInst != "" && prevInst != "" && prevInst != resolvedInst) ||
		(resolvedWS != "" && prevWS != "" && prevWS != resolvedWS) ||
		nextGoalID != it.goalID {
		m.cancelInteraction()
		it.actGen++
		it.hasData = false
		it.data = uiprotocol.InteractionGetOut{}
		it.dispatchedAwaiting = nil
		it.deliveryRegrants = nil
	}
	it.pendingSelectID = ""

	it.backTo = boardScreenMain
	it.returnToChat = true
	if useReqClient {
		it.client = req.client
	} else {
		it.client = nil
	}
	it.boundGen = boardGen
	it.pendingPrefill = req.prefill
	it.sub = interactionScreenMain
	it.section = req.section
	it.cursor = 0
	it.scrollY = 0
	it.detailY = 0
	it.errText = ""
	it.pollErr = ""
	it.unknownCmdID = ""
	it.unknownCmdKind = ""
	it.unknownTargetID = ""
	it.reviewProposal = nil
	it.confirm = nil
	it.evidenceOut = nil
	it.evidenceErr = ""

	it.instanceID = resolvedInst
	it.workspaceID = resolvedWS
	it.goalID = nextGoalID
	it.goalTitle = strings.TrimSpace(req.goalTitle)
	it.goalRev = req.goalRev
	if strings.TrimSpace(req.notice) != "" {
		it.notice = req.notice
	} else if it.goalID != "" {
		it.notice = "正在加载目标的受控工具能力、授权与提案…"
	} else {
		it.notice = "正在加载工作区受控工具能力与驱动状态…"
	}

	m.mode = modeBoard
	m.board.screen = boardScreenInteraction
	m.err = nil
	return m.startInteractionGet()
}

func (m *model) startInteractionGet() tea.Cmd {
	return m.startInteractionGetWithMode(false)
}

func (m *model) startInteractionGetWithMode(silent bool) tea.Cmd {
	it := &m.board.interaction
	client, expectedInst, expectedWS, boundGen := m.interactionBackend()
	if silent {
		it.pollLoading = true
	} else {
		it.loading = true
		it.pollLoading = false
	}
	if it.workspaceID == "" && expectedWS != "" {
		it.workspaceID = expectedWS
	}
	if it.instanceID == "" && expectedInst != "" {
		it.instanceID = expectedInst
	}
	wsExpected := firstNonEmpty(expectedWS, it.workspaceID)
	goalExpected := strings.TrimSpace(it.goalID)
	args := uiprotocol.InteractionGetArgs{
		ExpectedWorkspaceID:          wsExpected,
		GoalID:                       goalExpected,
		IncludeDeliveryVerifications: goalExpected != "",
		IncludeAudit:                 goalExpected != "",
		Limit:                        50,
	}
	return startInteractionRPC(&it.loadCancel, &it.loadGen, client,
		func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionGetOut, error) {
			return c.InteractionGet(ctx, args)
		},
		uiprotocol.FuncInteractionGet, args,
		func(gen int, out uiprotocol.InteractionGetOut, err error) tea.Msg {
			return interactionGetMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: wsExpected,
				expectedGoalID: goalExpected, silent: silent,
				out: out, err: err,
			}
		},
	)
}

func (m *model) isInteractionScreenActive() bool {
	return !m.closing && m.mode == modeBoard && m.board.screen == boardScreenInteraction
}

func (m *model) shouldPollInteraction() bool {
	it := &m.board.interaction
	if !m.isInteractionScreenActive() || m.board.backendChanged {
		return false
	}
	if strings.TrimSpace(it.goalID) == "" {
		return false
	}
	if it.hasData && !it.data.Capabilities.Available {
		return false
	}
	return true
}

func (it *interactionState) awaitingReceiptProposals() []interactionAwaitingReceipt {
	return deriveInteractionAwaitingReceipts(
		it.goalID,
		it.goalRev,
		it.data,
		it.hasData,
		it.dispatchedAwaiting,
		interactionNow(),
	)
}

func (it *interactionState) hasActiveInFlightReceipt() bool {
	for _, r := range it.data.Receipts {
		if it.goalID != "" && r.GoalID != "" && r.GoalID != it.goalID {
			continue
		}
		if interactionReceiptIsInFlight(r) {
			return true
		}
	}
	return false
}

func (it *interactionState) needsFastFollowUp() bool {
	if len(it.awaitingReceiptProposals()) > 0 {
		return true
	}
	if it.hasActiveInFlightReceipt() {
		return true
	}
	if it.unknownCmdID != "" {
		return true
	}
	return false
}

func (m *model) scheduleInteractionPoll() tea.Cmd {
	it := &m.board.interaction
	if !m.shouldPollInteraction() {
		cancelSlot(&it.pollCancel)
		it.pollArmed = false
		return nil
	}
	_, expectedInst, expectedWS, boundGen := m.interactionBackend()
	cancelSlot(&it.pollCancel)
	ctx, cancel := context.WithCancel(context.Background())
	it.pollCancel = cancel
	it.pollGen++
	it.pollArmed = true
	pollGen := it.pollGen
	goalID := strings.TrimSpace(it.goalID)
	inst := firstNonEmpty(expectedInst, it.instanceID)
	ws := firstNonEmpty(expectedWS, it.workspaceID)
	interval := interactionIdlePollInterval
	if it.pollIdleOverride > 0 {
		interval = it.pollIdleOverride
	}
	if it.needsFastFollowUp() {
		interval = interactionFastPollInterval
		if it.pollFastOverride > 0 {
			interval = it.pollFastOverride
		}
	}
	return func() tea.Msg {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return interactionPollMsg{
				pollGen:      pollGen,
				boundGen:     boundGen,
				goalID:       goalID,
				expectedInst: inst,
				expectedWS:   ws,
			}
		}
	}
}

func (m *model) handleInteractionPollMsg(msg interactionPollMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	if !m.shouldPollInteraction() {
		it.pollArmed = false
		return m, nil
	}
	if msg.pollGen != it.pollGen || msg.boundGen != m.boardBackendGen() || msg.goalID != strings.TrimSpace(it.goalID) {
		return m, nil
	}
	_, expectedInst, expectedWS, _ := m.interactionBackend()
	curInst := firstNonEmpty(expectedInst, it.instanceID)
	curWS := firstNonEmpty(expectedWS, it.workspaceID)
	if (msg.expectedInst != "" && curInst != "" && msg.expectedInst != curInst) ||
		(msg.expectedWS != "" && curWS != "" && msg.expectedWS != curWS) {
		it.pollArmed = false
		return m, nil
	}
	it.pollArmed = false
	// 有写命令或查询在途时本轮不重叠发 GET，只续约下一次 tick。
	if it.busy || it.loading || it.pollLoading {
		return m, m.scheduleInteractionPoll()
	}
	return m, m.startInteractionGetWithMode(true)
}

func startInteractionRPC[Out any](
	slot *context.CancelFunc,
	gen *int,
	client caller,
	direct func(context.Context, *uiclient.Client) (Out, error),
	funcName string,
	args any,
	wrap func(int, Out, error) tea.Msg,
) tea.Cmd {
	cancelSlot(slot)
	*gen++
	curGen := *gen
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	*slot = cancel
	return func() tea.Msg {
		defer cancel()
		var out Out
		var err error
		if c, ok := client.(*uiclient.Client); ok && direct != nil {
			out, err = direct(ctx, c)
		} else {
			err = client.Call(ctx, funcName, args, &out)
		}
		return wrap(curGen, out, err)
	}
}

func (m *model) interactionCommandMeta(cmdID string) uiprotocol.InteractionCommandMeta {
	it := &m.board.interaction
	_, expectedInst, expectedWS, _ := m.interactionBackend()
	return uiprotocol.InteractionCommandMeta{
		CommandID:                 cmdID,
		ExpectedBackendInstanceID: firstNonEmpty(it.instanceID, expectedInst),
		ExpectedWorkspaceID:       firstNonEmpty(it.workspaceID, expectedWS),
		GoalID:                    it.goalID,
	}
}

func (m *model) markInteractionBackendChanged() {
	m.board.backendChanged = true
	if m.board.interaction.returnToChat || m.board.interaction.client != nil {
		m.chat.action.backendChanged = true
		m.chat.action.serviceClient = nil
	}
}

func (it *interactionState) selectedItemID() string {
	switch it.section {
	case interactionSecDrivers:
		if it.cursor >= 0 && it.cursor < len(it.data.Drivers) {
			return it.data.Drivers[it.cursor].ID
		}
	case interactionSecGrants:
		if g, ok := it.selectedGrant(); ok {
			return g.GrantID
		}
	case interactionSecProposals:
		if p, ok := it.selectedProposal(); ok {
			return p.ProposalID
		}
	case interactionSecReceipts:
		if r, ok := it.selectedReceipt(); ok {
			return r.ReceiptID
		}
	case interactionSecDeliveries:
		if v, ok := it.selectedDeliveryVerification(); ok {
			return fmt.Sprintf("%s@v%d", v.DeliveryID, v.DeliveryVersion)
		}
	}
	return ""
}

func (it *interactionState) effectiveGoalRev() uint64 {
	if it.hasData && (it.data.GoalID == "" || it.goalID == "" || it.data.GoalID == it.goalID) && it.data.GoalRevision > 0 {
		return it.data.GoalRevision
	}
	return it.goalRev
}

func (it *interactionState) pendingRevokeGrantID() string {
	if it.unknownCmdID != "" && it.unknownCmdKind == "revoke" {
		return it.unknownTargetID
	}
	return ""
}

func (it *interactionState) evaluateGrantAt(g uiprotocol.InteractionGrant, now time.Time) interactionGrantEval {
	return evaluateInteractionGrantEffective(
		g,
		strings.TrimSpace(it.goalID),
		it.effectiveGoalRev(),
		it.data.GoalStatus,
		it.data.Drivers,
		it.pendingRevokeGrantID(),
		now,
	)
}

// orderedGrants 按当前授权状态、目标修订、驱动启用状态与当前时间实时重算，
// 返回“有效授权在前、历史/非生效授权在后”的一致视图顺序（组内保持原序）。
func (it *interactionState) orderedGrants() []interactionGrantEntry {
	if len(it.data.Grants) == 0 {
		return nil
	}
	now := interactionNow()
	active := make([]interactionGrantEntry, 0, len(it.data.Grants))
	history := make([]interactionGrantEntry, 0, len(it.data.Grants))
	for _, g := range it.data.Grants {
		ev := it.evaluateGrantAt(g, now)
		entry := interactionGrantEntry{grant: g, eval: ev}
		if ev.effective {
			active = append(active, entry)
		} else {
			history = append(history, entry)
		}
	}
	return append(active, history...)
}

func (it *interactionState) grantCounts() (active, history int) {
	now := interactionNow()
	for _, g := range it.data.Grants {
		if it.evaluateGrantAt(g, now).effective {
			active++
		} else {
			history++
		}
	}
	return active, history
}

func (it *interactionState) formatGrantCountSummary() string {
	active, history := it.grantCounts()
	if history > 0 {
		return fmt.Sprintf("有效授权 %d（历史 %d）", active, history)
	}
	return fmt.Sprintf("有效授权 %d", active)
}

func (it *interactionState) selectItemByID(id string) bool {
	if id == "" {
		return false
	}
	switch it.section {
	case interactionSecDrivers:
		for i, d := range it.data.Drivers {
			if d.ID == id {
				it.cursor = i
				return true
			}
		}
	case interactionSecGrants:
		for i, entry := range it.orderedGrants() {
			if entry.grant.GrantID == id {
				it.cursor = i
				return true
			}
		}
	case interactionSecProposals:
		for i, p := range it.data.Proposals {
			if p.ProposalID == id {
				it.cursor = i
				return true
			}
		}
	case interactionSecReceipts:
		for i, r := range it.data.Receipts {
			if r.ReceiptID == id {
				it.cursor = i
				return true
			}
		}
	case interactionSecDeliveries:
		for i, v := range it.data.DeliveryVerifications {
			if fmt.Sprintf("%s@v%d", v.DeliveryID, v.DeliveryVersion) == id {
				it.cursor = i
				return true
			}
		}
	}
	return false
}

func (it *interactionState) restoreSelectedItemID(id string) {
	if it.selectItemByID(id) {
		return
	}
	it.clampCursor()
}

// resolveUnknownCmdFromSnapshot 仅以只读快照核实先前失联写命令是否已落盘，绝不自动重发写命令。
func (it *interactionState) resolveUnknownCmdFromSnapshot(out uiprotocol.InteractionGetOut) string {
	if it.unknownCmdID == "" || it.unknownTargetID == "" {
		return ""
	}
	targetID := it.unknownTargetID
	switch it.unknownCmdKind {
	case "approve", "reject":
		if r := findInteractionReceiptForProposal(targetID, it.goalID, out.Receipts); r != nil {
			it.unknownCmdID, it.unknownCmdKind, it.unknownTargetID = "", "", ""
			return fmt.Sprintf("只读同步已核实提案 %s 已有回执 %s（%s/%s），未重发命令。",
				SafeText(targetID), SafeText(r.ReceiptID),
				interactionReceiptStatusLabel(r.Status), interactionEffectStatusLabel(r.EffectStatus))
		}
		for _, p := range out.Proposals {
			if p.ProposalID == targetID && p.Status != "pending" {
				it.unknownCmdID, it.unknownCmdKind, it.unknownTargetID = "", "", ""
				if p.Status == "approved" || p.Status == "claimed" {
					return fmt.Sprintf("只读同步已核实提案 %s 当前为「%s」，将继续只读跟进回执（未重发命令）。",
						SafeText(targetID), interactionProposalStatusLabel(p.Status))
				}
				return fmt.Sprintf("只读同步已核实提案 %s 当前为「%s」（未重发命令）。",
					SafeText(targetID), interactionProposalStatusLabel(p.Status))
			}
		}
	case "revoke":
		now := interactionNow()
		for _, g := range out.Grants {
			if g.GrantID != targetID {
				continue
			}
			st := strings.ToLower(strings.TrimSpace(g.Status))
			if st != "active" || (g.RevokedAt != nil && !g.RevokedAt.IsZero()) {
				it.unknownCmdID, it.unknownCmdKind, it.unknownTargetID = "", "", ""
				ev := evaluateInteractionGrantEffective(g, strings.TrimSpace(it.goalID), it.effectiveGoalRev(), out.GoalStatus, out.Drivers, "", now)
				return fmt.Sprintf("只读同步已核实授权 %s 为「%s(%s)」，当前%s（未重发命令）。",
					SafeText(targetID), ev.label, SafeText(firstNonEmpty(g.Status, "-")), it.formatGrantCountSummary())
			}
		}
	case "reconcile":
		for _, r := range out.Receipts {
			if r.ReceiptID == targetID && !interactionReceiptNeedsReconcile(r) {
				it.unknownCmdID, it.unknownCmdKind, it.unknownTargetID = "", "", ""
				return fmt.Sprintf("只读同步已核实回执 %s 核对完成（%s，未重发命令）。",
					SafeText(targetID), interactionEffectStatusLabel(r.EffectStatus))
			}
		}
	}
	return ""
}

func (it *interactionState) detectSyncEventNotice(
	prevHasData bool,
	prevData uiprotocol.InteractionGetOut,
	prevAwaiting []interactionAwaitingReceipt,
	prevPollErr string,
	resolvedNote string,
) string {
	if resolvedNote != "" {
		return resolvedNote
	}
	if !prevHasData || (prevData.GoalID != "" && it.goalID != "" && prevData.GoalID != it.goalID) {
		return ""
	}
	prevReceiptByID := make(map[string]uiprotocol.InteractionReceipt, len(prevData.Receipts))
	for _, r := range prevData.Receipts {
		prevReceiptByID[r.ReceiptID] = r
	}
	// 1. 优先提示先前待回执提案迎来首条按 proposal_id 匹配的真实回执
	for _, aw := range prevAwaiting {
		if matched := findInteractionReceiptForProposal(aw.proposal.ProposalID, it.goalID, it.data.Receipts); matched != nil {
			if _, existed := prevReceiptByID[matched.ReceiptID]; !existed {
				if interactionReceiptNeedsReconcile(*matched) {
					return fmt.Sprintf("同步提示：回执 %s 已抵达（%s · %s(%s)/%s(%s)），请到 [4]回执按 c 只读核对（不会重放）。",
						SafeText(matched.ReceiptID), SafeText(matched.Action),
						interactionReceiptStatusLabel(matched.Status), SafeText(matched.Status),
						interactionEffectStatusLabel(matched.EffectStatus), SafeText(matched.EffectStatus))
				}
				if interactionReceiptIsAbnormalTerminal(*matched) {
					return fmt.Sprintf("同步提示：回执 %s 已终结（%s · %s(%s)/%s(%s)），请到 [4]回执查看详情。",
						SafeText(matched.ReceiptID), SafeText(matched.Action),
						interactionReceiptStatusLabel(matched.Status), SafeText(matched.Status),
						interactionEffectStatusLabel(matched.EffectStatus), SafeText(matched.EffectStatus))
				}
				return fmt.Sprintf("同步完成：回执 %s 已抵达（%s · %s(%s)/%s(%s)）。",
					SafeText(matched.ReceiptID), SafeText(matched.Action),
					interactionReceiptStatusLabel(matched.Status), SafeText(matched.Status),
					interactionEffectStatusLabel(matched.EffectStatus), SafeText(matched.EffectStatus))
			}
		}
	}
	// 2. 检测在途回执状态变化（例如 running -> succeeded / failed / unknown）或新回执抵达
	for _, r := range it.data.Receipts {
		prevR, existed := prevReceiptByID[r.ReceiptID]
		if !existed {
			if interactionReceiptNeedsReconcile(r) {
				return fmt.Sprintf("跨端同步：收到待核对回执 %s（%s/%s），请到 [4]回执按 c 只读核对。",
					SafeText(r.ReceiptID), interactionReceiptStatusLabel(r.Status), interactionEffectStatusLabel(r.EffectStatus))
			}
			return fmt.Sprintf("同步更新：收到执行回执 %s（%s · %s(%s)/%s(%s)）。",
				SafeText(r.ReceiptID), SafeText(r.Action),
				interactionReceiptStatusLabel(r.Status), SafeText(r.Status),
				interactionEffectStatusLabel(r.EffectStatus), SafeText(r.EffectStatus))
		}
		if prevR.Status != r.Status || prevR.EffectStatus != r.EffectStatus || prevR.NeedsReconcile != r.NeedsReconcile {
			if interactionReceiptNeedsReconcile(r) {
				return fmt.Sprintf("同步提示：回执 %s 状态更新为 %s(%s)/%s(%s)，请到 [4]回执按 c 只读核对。",
					SafeText(r.ReceiptID), interactionReceiptStatusLabel(r.Status), SafeText(r.Status),
					interactionEffectStatusLabel(r.EffectStatus), SafeText(r.EffectStatus))
			}
			return fmt.Sprintf("同步更新：回执 %s 已更新为 %s(%s)/%s(%s)。",
				SafeText(r.ReceiptID), interactionReceiptStatusLabel(r.Status), SafeText(r.Status),
				interactionEffectStatusLabel(r.EffectStatus), SafeText(r.EffectStatus))
		}
	}
	// 3. 检测跨端新待审提案与提案状态变更
	prevPropByID := make(map[string]uiprotocol.InteractionProposal, len(prevData.Proposals))
	for _, p := range prevData.Proposals {
		prevPropByID[p.ProposalID] = p
	}
	for _, p := range it.data.Proposals {
		prevP, existed := prevPropByID[p.ProposalID]
		if !existed && p.Status == "pending" {
			return fmt.Sprintf("跨端同步：收到新待审提案 %s（%s），请到 [3]提案按 Enter 核查。",
				SafeText(p.ProposalID), SafeText(p.Action))
		}
		if existed && prevP.Status != p.Status {
			if (p.Status == "approved" || p.Status == "claimed") &&
				findInteractionReceiptForProposal(p.ProposalID, it.goalID, it.data.Receipts) == nil {
				return fmt.Sprintf("同步更新：提案 %s 已变为「%s」，正在自动只读跟进执行回执。",
					SafeText(p.ProposalID), interactionProposalStatusLabel(p.Status))
			}
			return fmt.Sprintf("跨端同步：提案 %s 状态已变为「%s(%s)」。",
				SafeText(p.ProposalID), interactionProposalStatusLabel(p.Status), SafeText(p.Status))
		}
	}
	// 4. 检测跨端授权新增、撤销、过期、停用或修订漂移（按实时生效状态重算）
	now := interactionNow()
	prevRev := prevData.GoalRevision
	if prevRev == 0 {
		prevRev = it.goalRev
	}
	prevGrantByID := make(map[string]uiprotocol.InteractionGrant, len(prevData.Grants))
	for _, g := range prevData.Grants {
		prevGrantByID[g.GrantID] = g
	}
	for _, g := range it.data.Grants {
		curEval := it.evaluateGrantAt(g, now)
		prevG, existed := prevGrantByID[g.GrantID]
		if !existed {
			return fmt.Sprintf("跨端同步：检测到授权 %s（%s/%s），当前%s。",
				SafeText(g.GrantID), curEval.label, SafeText(firstNonEmpty(g.Status, "-")), it.formatGrantCountSummary())
		}
		prevEval := evaluateInteractionGrantEffective(prevG, strings.TrimSpace(it.goalID), prevRev, prevData.GoalStatus, prevData.Drivers, "", now)
		if prevG.Status != g.Status || prevEval.effective != curEval.effective || prevEval.bucket != curEval.bucket {
			return fmt.Sprintf("跨端同步：授权 %s 已变为「%s(%s)」，当前%s。",
				SafeText(g.GrantID), curEval.label, SafeText(firstNonEmpty(g.Status, "-")), it.formatGrantCountSummary())
		}
	}
	// 5. 检测跨端交付状态或外部验证状态变化（含证据不一致、撤回与新版本交付）
	type dvKey struct {
		id  string
		ver int
	}
	prevDV := make(map[dvKey]uiprotocol.InteractionDeliveryVerification, len(prevData.DeliveryVerifications))
	for _, v := range prevData.DeliveryVerifications {
		prevDV[dvKey{id: v.DeliveryID, ver: v.DeliveryVersion}] = v
	}
	for _, v := range it.data.DeliveryVerifications {
		k := dvKey{id: v.DeliveryID, ver: v.DeliveryVersion}
		pv, existed := prevDV[k]
		if !existed {
			return fmt.Sprintf("同步更新：发现交付 %s v%d（原交付:%s · 外部验证:%s），按 5 或 y 查看交付核验。",
				SafeText(v.DeliveryID), v.DeliveryVersion,
				interactionDeliveryRawStatusLabel(v.DeliveryStatus),
				interactionDeliveryVerifyStatusLabel(v.VerificationStatus))
		}
		if v.Mismatch && !pv.Mismatch {
			return fmt.Sprintf("⚠ 证据不一致：交付 %s v%d 外部验证与原交付预期不符，已停止后续动作（原交付态与外部验证态已分列）。",
				SafeText(v.DeliveryID), v.DeliveryVersion)
		}
		if pv.DeliveryStatus != v.DeliveryStatus || pv.VerificationStatus != v.VerificationStatus || pv.IsLatest != v.IsLatest {
			pres := deriveDeliveryVerificationPresentation(v, it.data.Proposals, it.data.Receipts)
			return fmt.Sprintf("同步更新：交付 %s v%d 原交付:%s(%s) | 外部验证:%s(%s)。",
				SafeText(v.DeliveryID), v.DeliveryVersion,
				pres.RawStatusLabel, SafeText(v.DeliveryStatus),
				pres.VerifyStatusLabel, SafeText(v.VerificationStatus))
		}
	}
	if prevPollErr != "" {
		return "后台只读同步已恢复。"
	}
	return ""
}

func (m *model) handleInteractionMsg(msg tea.Msg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	switch msg := msg.(type) {
	case interactionPollMsg:
		return m.handleInteractionPollMsg(msg)
	case interactionGetMsg:
		if msg.gen != it.loadGen || msg.gen < it.minLoadGen || msg.boundGen != m.boardBackendGen() {
			return m, nil
		}
		it.loading = false
		it.pollLoading = false
		if !m.isInteractionScreenActive() {
			return m, nil
		}
		if msg.err != nil {
			if backendChanged(msg.err) {
				m.markInteractionBackendChanged()
				m.stopInteractionPolling()
				it.errText = SafeText(msg.err.Error())
				it.notice = "读取工具终端失败：" + it.errText
				return m, nil
			}
			if msg.silent {
				// 静默刷新遇瞬时错误时不覆盖当前视图、表单草稿、选中项或弹窗焦点。
				it.pollErr = SafeText(msg.err.Error())
				return m, m.scheduleInteractionPoll()
			}
			it.errText = SafeText(msg.err.Error())
			it.notice = "读取工具终端失败：" + it.errText
			return m, m.scheduleInteractionPoll()
		}
		if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
			m.markInteractionBackendChanged()
			m.stopInteractionPolling()
			it.errText = reason
			it.notice = reason
			return m, nil
		}
		// 目标隔离：防止切换目标后的迟到回执串入当前目标视图。
		curGoalID := strings.TrimSpace(it.goalID)
		if (msg.expectedGoalID != "" && msg.expectedGoalID != curGoalID) ||
			(curGoalID != "" && msg.out.GoalID != "" && msg.out.GoalID != curGoalID) ||
			(msg.expectedGoalID != "" && msg.out.GoalID != "" && msg.out.GoalID != msg.expectedGoalID) {
			return m, m.scheduleInteractionPoll()
		}

		prevHasData := it.hasData
		prevData := it.data
		prevAwaiting := it.awaitingReceiptProposals()
		prevSelectedID := it.selectedItemID()
		prevPollErr := it.pollErr

		it.errText = ""
		it.pollErr = ""
		it.data = msg.out
		it.hasData = true
		if msg.out.InstanceID != "" {
			it.instanceID = msg.out.InstanceID
		}
		if msg.out.Workspace != nil && msg.out.Workspace.WorkspaceID != "" {
			it.workspaceID = msg.out.Workspace.WorkspaceID
		}
		if msg.out.GoalID != "" {
			it.goalID = msg.out.GoalID
		}
		if msg.out.GoalRevision > 0 {
			it.goalRev = msg.out.GoalRevision
		}
		it.dispatchedAwaiting = pruneInteractionDispatchedTrackers(
			it.dispatchedAwaiting, it.goalID, it.goalRev, msg.out, interactionNow(),
		)
		// 若刚刚提交了新提案/新授权，优先定位到刚创建的项；否则保持用户当前选中的实体，不冲掉编辑与弹窗焦点。
		if it.pendingSelectID != "" && it.section == it.pendingSelectSection {
			if it.selectItemByID(it.pendingSelectID) {
				it.detailY = 0
				it.pendingSelectID = ""
			} else if !msg.silent {
				it.pendingSelectID = ""
				it.restoreSelectedItemID(prevSelectedID)
			} else {
				it.restoreSelectedItemID(prevSelectedID)
			}
		} else {
			it.restoreSelectedItemID(prevSelectedID)
		}

		resolvedNote := it.resolveUnknownCmdFromSnapshot(msg.out)
		eventNotice := it.detectSyncEventNotice(prevHasData, prevData, prevAwaiting, prevPollErr, resolvedNote)
		awaiting := it.awaitingReceiptProposals()

		if msg.silent {
			if it.sub == interactionScreenMain && eventNotice != "" {
				it.notice = eventNotice
			}
		} else {
			pending := it.pendingProposalCount()
			reconcile := it.reconcileReceiptCount()
			grantSummary := it.formatGrantCountSummary()
			dlvSummary := ""
			if len(msg.out.DeliveryVerifications) > 0 {
				dlvSummary = fmt.Sprintf("，交付 %d", len(msg.out.DeliveryVerifications))
				if mm := it.mismatchDeliveryCount(); mm > 0 {
					dlvSummary += fmt.Sprintf("(不一致%d)", mm)
				}
			}
			if it.goalID == "" {
				it.notice = fmt.Sprintf("已加载 %d 个驱动（启用 %d）。返回看板选中目标后可授权与提案。",
					msg.out.Capabilities.DriverCount, msg.out.Capabilities.EnabledCount)
			} else if resolvedNote != "" {
				it.notice = resolvedNote
			} else if len(awaiting) > 0 {
				it.notice = fmt.Sprintf("已刷新：驱动 %d，%s，待审提案 %d，待回执 %d（自动只读同步中），待核对回执 %d%s。",
					len(msg.out.Drivers), grantSummary, pending, len(awaiting), reconcile, dlvSummary)
			} else {
				it.notice = fmt.Sprintf("已刷新：驱动 %d，%s，待审提案 %d，待核对回执 %d%s。",
					len(msg.out.Drivers), grantSummary, pending, reconcile, dlvSummary)
			}
		}

		m.syncChatActionFromInteraction(msg.out)
		var prefillCmd tea.Cmd
		if prefill := it.pendingPrefill; prefill != nil {
			it.pendingPrefill = nil
			prefillCmd = m.applyInteractionPrefill(*prefill)
		}
		return m, batchInteractionCmds(prefillCmd, m.scheduleInteractionPoll())
	case interactionGrantMsg:
		return m.handleInteractionGrantMsg(msg)
	case interactionRevokeMsg:
		return m.handleInteractionRevokeMsg(msg)
	case interactionProposeMsg:
		return m.handleInteractionProposeMsg(msg)
	case interactionDecisionMsg:
		return m.handleInteractionDecisionMsg(msg)
	case interactionStopMsg:
		return m.handleInteractionStopMsg(msg)
	case interactionReconcileMsg:
		return m.handleInteractionReconcileMsg(msg)
	case interactionEvidenceMsg:
		return m.handleInteractionEvidenceMsg(msg)
	}
	return m, nil
}

func (it *interactionState) sectionLen() int {
	switch it.section {
	case interactionSecDrivers:
		return len(it.data.Drivers)
	case interactionSecGrants:
		return len(it.data.Grants)
	case interactionSecProposals:
		return len(it.data.Proposals)
	case interactionSecReceipts:
		return len(it.data.Receipts)
	case interactionSecDeliveries:
		return len(it.data.DeliveryVerifications)
	}
	return 0
}

func (it *interactionState) clampCursor() {
	n := it.sectionLen()
	if n == 0 {
		it.cursor = 0
		return
	}
	if it.cursor < 0 {
		it.cursor = 0
	}
	if it.cursor >= n {
		it.cursor = n - 1
	}
}

func (it *interactionState) pendingProposalCount() int {
	n := 0
	for _, p := range it.data.Proposals {
		if p.Status == "pending" {
			n++
		}
	}
	return n
}

func (it *interactionState) reconcileReceiptCount() int {
	n := 0
	for _, r := range it.data.Receipts {
		if interactionReceiptNeedsReconcile(r) {
			n++
		}
	}
	return n
}

func (it *interactionState) selectedGrantEntry() (interactionGrantEntry, bool) {
	if it.section != interactionSecGrants || it.cursor < 0 {
		return interactionGrantEntry{}, false
	}
	entries := it.orderedGrants()
	if it.cursor >= len(entries) {
		return interactionGrantEntry{}, false
	}
	return entries[it.cursor], true
}

func (it *interactionState) selectedGrant() (uiprotocol.InteractionGrant, bool) {
	entry, ok := it.selectedGrantEntry()
	if !ok {
		return uiprotocol.InteractionGrant{}, false
	}
	return entry.grant, true
}

func (it *interactionState) selectedProposal() (uiprotocol.InteractionProposal, bool) {
	if it.section != interactionSecProposals || it.cursor < 0 || it.cursor >= len(it.data.Proposals) {
		return uiprotocol.InteractionProposal{}, false
	}
	return it.data.Proposals[it.cursor], true
}

func (it *interactionState) selectedReceipt() (uiprotocol.InteractionReceipt, bool) {
	if it.section != interactionSecReceipts || it.cursor < 0 || it.cursor >= len(it.data.Receipts) {
		return uiprotocol.InteractionReceipt{}, false
	}
	return it.data.Receipts[it.cursor], true
}

func (it *interactionState) selectedDeliveryVerification() (uiprotocol.InteractionDeliveryVerification, bool) {
	if it.section != interactionSecDeliveries || it.cursor < 0 || it.cursor >= len(it.data.DeliveryVerifications) {
		return uiprotocol.InteractionDeliveryVerification{}, false
	}
	return it.data.DeliveryVerifications[it.cursor], true
}

func (it *interactionState) latestGrantableDelivery() (uiprotocol.InteractionDeliveryVerification, bool) {
	for _, v := range it.data.DeliveryVerifications {
		if ok, _ := canGrantDeliveryVerify(v); ok {
			return v, true
		}
	}
	return uiprotocol.InteractionDeliveryVerification{}, false
}

func (it *interactionState) latestProposableDelivery() (uiprotocol.InteractionDeliveryVerification, bool) {
	for _, v := range it.data.DeliveryVerifications {
		if ok, _ := it.canProposeDeliveryVerify(v, "", "", "", nil); ok {
			return v, true
		}
	}
	return uiprotocol.InteractionDeliveryVerification{}, false
}

func (it *interactionState) mismatchDeliveryCount() int {
	n := 0
	for _, v := range it.data.DeliveryVerifications {
		if v.Mismatch || v.VerificationStatus == uiprotocol.InteractionDeliveryVerifyMismatch {
			n++
		}
	}
	return n
}

func (m *model) handleInteractionPaste(msg tea.PasteMsg) tea.Cmd {
	it := &m.board.interaction
	if it.sub != interactionScreenGrantForm && it.sub != interactionScreenProposeForm {
		return nil
	}
	if it.formSensitiveBlocked {
		return nil
	}
	if it.formIdx < 0 || it.formIdx >= len(it.formFields) {
		return nil
	}
	var cmd tea.Cmd
	it.formFields[it.formIdx].input, cmd = it.formFields[it.formIdx].input.Update(msg)
	it.syncBoundSelectionAfterEdit()
	return cmd
}

func (m *model) handleInteractionKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	switch it.sub {
	case interactionScreenGrantForm:
		return m.handleInteractionGrantFormKey(msg)
	case interactionScreenProposeForm:
		return m.handleInteractionProposeFormKey(msg)
	case interactionScreenReview:
		return m.handleInteractionReviewKey(msg.String())
	case interactionScreenConfirm:
		return m.handleInteractionConfirmKey(msg.String())
	case interactionScreenEvidence:
		return m.handleInteractionEvidenceKey(msg.String())
	default:
		return m.handleInteractionMainKey(msg.String())
	}
}

func (m *model) handleInteractionMainKey(key string) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	switch key {
	case "esc":
		it.pendingSelectID = ""
		m.stopInteractionPolling()
		m.clearInteractionDrafts()
		if it.returnToChat {
			it.returnToChat = false
			it.client = nil
			it.pendingPrefill = nil
			return m, m.returnFromInteractionToChat()
		}
		back := it.backTo
		if back != boardScreenDetail {
			back = boardScreenMain
		}
		m.board.screen, m.board.detailY = back, 0
		return m, nil
	case "ctrl+r":
		return m, m.startInteractionGet()
	case "tab":
		it.pendingSelectID = ""
		it.section = (it.section + 1) % 5
		it.cursor, it.detailY = 0, 0
		it.clampCursor()
	case "shift+tab":
		it.pendingSelectID = ""
		it.section = (it.section + 4) % 5
		it.cursor, it.detailY = 0, 0
		it.clampCursor()
	case "1":
		it.pendingSelectID = ""
		it.section, it.cursor, it.detailY = interactionSecDrivers, 0, 0
	case "2":
		it.pendingSelectID = ""
		it.section, it.cursor, it.detailY = interactionSecGrants, 0, 0
	case "3":
		it.pendingSelectID = ""
		it.section, it.cursor, it.detailY = interactionSecProposals, 0, 0
	case "4":
		it.pendingSelectID = ""
		it.section, it.cursor, it.detailY = interactionSecReceipts, 0, 0
	case "5", "y":
		it.pendingSelectID = ""
		it.section, it.cursor, it.detailY = interactionSecDeliveries, 0, 0
		it.clampCursor()
	case "up", "k":
		it.pendingSelectID = ""
		if it.sectionLen() <= 1 {
			it.detailY = max(it.detailY-1, 0)
		} else if it.cursor+1 >= it.sectionLen() && it.detailY > 0 {
			it.detailY--
		} else if it.cursor > 0 {
			it.cursor--
			it.detailY = 0
		} else if it.detailY > 0 {
			it.detailY--
		}
	case "down", "j":
		it.pendingSelectID = ""
		if it.cursor+1 < it.sectionLen() {
			it.cursor++
			it.detailY = 0
		} else {
			it.detailY++
		}
	case "pgup":
		it.detailY = max(it.detailY-max(m.listHeight()-2, 3), 0)
	case "pgdown":
		it.detailY += max(m.listHeight()-2, 3)
	case "g":
		if it.section == interactionSecDeliveries {
			return m, m.openInteractionGrantFormForSelectedDelivery()
		}
		return m, m.openInteractionGrantForm()
	case "p":
		if it.section == interactionSecDeliveries {
			return m, m.openInteractionProposeFormForSelectedDelivery()
		}
		return m, m.openInteractionProposeForm()
	case "enter":
		switch it.section {
		case interactionSecProposals:
			return m, m.openInteractionReview()
		case interactionSecReceipts:
			return m, m.startInteractionEvidenceFromReceipt()
		case interactionSecDeliveries:
			return m, m.activateSelectedDeliveryVerification()
		}
	case "x":
		if it.section == interactionSecGrants {
			return m, m.openInteractionRevokeConfirm()
		}
	case "s":
		return m, m.openInteractionStopConfirm(false)
	case "S":
		return m, m.openInteractionStopConfirm(true)
	case "e":
		if it.section == interactionSecDeliveries {
			return m, m.startInteractionEvidenceFromDelivery()
		}
		return m, m.startInteractionEvidenceFromReceipt()
	case "c":
		if it.section == interactionSecDeliveries {
			return m, m.startInteractionReconcileFromDelivery()
		}
		return m, m.startInteractionReconcile()
	}
	return m, nil
}
