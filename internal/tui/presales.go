package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// presalesSubScreen 是单店客服资料管理页内部子视图。
type presalesSubScreen int

const (
	presalesSubMain presalesSubScreen = iota
	presalesSubPreflightForm
	presalesSubPreflightPreview
	presalesSubConfirm
)

// presalesPane 是单店客服资料主视图焦点分栏。
type presalesPane int

const (
	presalesPaneList presalesPane = iota
	presalesPaneDetail
)

// presalesRowKind 描述主视图左栏可选项类别。
type presalesRowKind int

const (
	presalesRowOverview presalesRowKind = iota
	presalesRowPublished
	presalesRowCandidate
	presalesRowRootCustom
)

type presalesRow struct {
	kind         presalesRowKind
	key          string
	publishedIdx int
	rootIdx      int
	candIdx      int
	label        string
}

type presalesConfirmKind int

const (
	presalesConfirmNone presalesConfirmKind = iota
	presalesConfirmPublish
	presalesConfirmSelectFormal
	presalesConfirmSelectDemo
	presalesConfirmSelectNone
	presalesConfirmRevoke
)

type presalesConfirmSpec struct {
	kind            presalesConfirmKind
	title           string
	summary         []string
	backTo          presalesSubScreen
	demoAck         bool
	revokeStoreWide bool
	publishArgs     *uiprotocol.PresalesPublishArgs
	selectArgs      *uiprotocol.PresalesSelectArgs
	revokeArgs      *uiprotocol.PresalesRevokeArgs
}

// presalesPendingOp 记录失联、超时或丢回执后的写操作冻结请求，禁止自动重发，仅允许用户显式复核。
type presalesPendingOp struct {
	action       string // "publish" | "select" | "revoke"
	commandID    string
	summary      string
	observedHint string
	publishArgs  *uiprotocol.PresalesPublishArgs
	selectArgs   *uiprotocol.PresalesSelectArgs
	revokeArgs   *uiprotocol.PresalesRevokeArgs
}

type presalesFormFieldKey string

const (
	presalesFieldSubDir   presalesFormFieldKey = "sub_dir"
	presalesFieldStore    presalesFormFieldKey = "store"
	presalesFieldTeam     presalesFormFieldKey = "team"
	presalesFieldBrands   presalesFormFieldKey = "brands"
	presalesFieldRevision presalesFormFieldKey = "revision"
)

type presalesFormField struct {
	key   presalesFormFieldKey
	label string
	input textinput.Model
}

// presalesState 保存单店客服资料管理的全部前端状态，仅通过 ui.presales.* JSON 协议交互，
// 不访问宿主机原资料、不持有文件凭证，也不要求用户手填内部标识。
type presalesState struct {
	backTo       boardScreen
	returnToChat bool
	sub          presalesSubScreen
	focus        presalesPane

	loaded         bool
	loading        bool
	currentLoading bool
	preflighting   bool
	busy           bool
	busyAction     string
	backendChanged bool
	capabilityGap  string

	status      uiprotocol.PresalesStatusOut
	rows        []presalesRow
	cursor      int
	listOffset  int
	selectedKey string
	detailY     int
	previewY    int
	confirmY    int

	currentDetail     *uiprotocol.PresalesCurrentOut
	currentScopeStore string
	currentScopeTeam  string
	currentErr        string

	formRootIdx        int
	formRootRef        string
	formRootLabel      string
	formRootKind       string
	formPublishedCycle int
	formFields         []presalesFormField
	formIdx            int
	formScrollY        int

	preflightArgs        *uiprotocol.PresalesPreflightArgs
	preflightOut         *uiprotocol.PresalesPreflightOut
	preflightRootLabel   string
	preflightStale       bool
	preflightStaleReason string

	confirm     *presalesConfirmSpec
	unknownOp   *presalesPendingOp
	lastReceipt string
	notice      string
	errText     string

	loadGen       int
	loadCancel    context.CancelFunc
	currentGen    int
	currentCancel context.CancelFunc
	actGen        int
	actCancel     context.CancelFunc
}

type presalesStatusMsg struct {
	gen            int
	boundGen       int
	expectedInst   string
	expectedWS     string
	preserveNotice bool
	out            uiprotocol.PresalesStatusOut
	err            error
}

type presalesCurrentMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	reqStore     string
	reqTeam      string
	out          uiprotocol.PresalesCurrentOut
	err          error
}

type presalesPreflightMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	rootLabel    string
	args         uiprotocol.PresalesPreflightArgs
	out          uiprotocol.PresalesPreflightOut
	err          error
}

type presalesPublishMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	args         uiprotocol.PresalesPublishArgs
	out          uiprotocol.PresalesPublishOut
	err          error
}

type presalesSelectMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	args         uiprotocol.PresalesSelectArgs
	out          uiprotocol.PresalesSelectOut
	err          error
}

type presalesRevokeMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	args         uiprotocol.PresalesRevokeArgs
	out          uiprotocol.PresalesRevokeOut
	err          error
}

func newPresalesState() presalesState {
	return presalesState{
		backTo: boardScreenMain,
		sub:    presalesSubMain,
		focus:  presalesPaneList,
	}
}

func (m *model) cancelPresales() {
	ps := &m.board.presales
	cancelSlot(&ps.loadCancel)
	cancelSlot(&ps.currentCancel)
	cancelSlot(&ps.actCancel)
	ps.loadGen++
	ps.currentGen++
	ps.actGen++
	ps.loading = false
	ps.currentLoading = false
	ps.preflighting = false
	ps.busy = false
	ps.busyAction = ""
}

func (m *model) blurPresalesInputs() {
	ps := &m.board.presales
	for i := range ps.formFields {
		ps.formFields[i].input.Blur()
	}
}

// invalidatePresalesBackendState 在正式目标后端切换时中止并清空旧后台的单店资料缓存与在途操作，
// 避免预览实例与受管实例状态混淆或旧回执污染新实例。
func (m *model) invalidatePresalesBackendState() {
	m.cancelPresales()
	m.blurPresalesInputs()
	backTo := m.board.presales.backTo
	retChat := m.board.presales.returnToChat
	loadGen := m.board.presales.loadGen
	curGen := m.board.presales.currentGen
	actGen := m.board.presales.actGen
	m.board.presales = presalesState{
		backTo:       backTo,
		returnToChat: retChat,
		sub:          presalesSubMain,
		focus:        presalesPaneList,
		loadGen:      loadGen,
		currentGen:   curGen,
		actGen:       actGen,
	}
}

// openBoardPresales 从 F2 看板打开单店客服资料管理页（即使空工程、无目标也可直接使用）。
// 优先使用当前绑定的受管后台实例，不退回初始预览实例。
func (m *model) openBoardPresales(backTo boardScreen) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	if backTo != boardScreenDetail {
		backTo = boardScreenMain
	}
	return m.enterPresalesScreen(backTo, false, "")
}

// openPresalesFromChat 供后续客服目标流程（如 T62）从对话直接进入单店客服资料管理页，
// Esc 返回对话并保留原对话草稿，不修改对话发送状态。
func (m *model) openPresalesFromChat(notice string) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	m.closeChatMenu("")
	m.chat.question.clearSensitive()
	m.chat.question.blurInputs()
	m.chat.input.Blur()
	return m.enterPresalesScreen(boardScreenMain, true, notice)
}

// presalesSummarySnapshot 返回最近一次经 ui.presales.status 同步的单店资料实时状态只读副本，供后续单元读取。
func (m *model) presalesSummarySnapshot() (uiprotocol.PresalesStatusOut, bool) {
	ps := &m.board.presales
	if !ps.loaded {
		return uiprotocol.PresalesStatusOut{}, false
	}
	return ps.status, true
}

const boardPresalesStartRecheck = "确认后由后台按当前授权重新核对资料。可按 F8 查看客服工作台，或按 s 管理单店资料。"

func (m *model) boardPresalesStartSource() string {
	const unknown = "尚无已核对的客服资料状态。"
	st, loaded := m.presalesSummarySnapshot()
	_, _, instance, workspace, _ := m.boardBackend()
	if !loaded || m.board.presales.backendChanged || m.board.presales.errText != "" ||
		instance == "" || st.InstanceID != instance || workspace == "" || st.Workspace.WorkspaceID != workspace {
		return unknown
	}
	switch {
	case !st.SuiteAuthorized:
		return "上次核对：客服套件未获授权或已停用。"
	case st.Mode == uiprotocol.PresalesModeFormal && !st.Available:
		return "上次核对：正式单店资料不可用，不会回退到演示。"
	case st.Mode == uiprotocol.PresalesModeFormal && st.Available && st.FormalImported && !st.Synthetic &&
		st.Current != nil && st.Current.Active && !st.Current.Expired:
		return fmt.Sprintf("上次核对：正式单店资料 %s/%s v%d。", SafeText(st.Current.Store), SafeText(st.Current.Team), st.Current.Revision)
	case st.Mode == uiprotocol.PresalesModeDemo && st.Available && st.Synthetic && !st.FormalImported:
		return "上次核对：已显式选择合成演示资料，仅供演练。"
	case st.Mode == uiprotocol.PresalesModeNone && !st.Available:
		return "上次核对：未配置客服资料，不会自动启用演示。"
	default:
		return unknown
	}
}

func (m *model) enterPresalesScreen(backTo boardScreen, returnToChat bool, initialNotice string) tea.Cmd {
	m.blurBoardInputs()
	ps := &m.board.presales
	ps.backTo = backTo
	ps.returnToChat = returnToChat
	ps.sub = presalesSubMain
	ps.focus = presalesPaneList
	ps.detailY = 0
	ps.previewY = 0
	ps.confirmY = 0
	ps.confirm = nil
	m.board.screen = boardScreenPresales
	m.mode = modeBoard
	m.err = nil

	if gap := m.presalesCapabilityGap(m.boardCaps()); gap != "" {
		ps.capabilityGap = gap
		ps.loaded = false
		ps.errText = ""
		m.rebuildPresalesRows()
		if strings.TrimSpace(initialNotice) != "" {
			ps.notice = SafeText(initialNotice) + " · " + gap
		} else {
			ps.notice = gap
		}
		return nil
	}
	ps.capabilityGap = ""
	if strings.TrimSpace(initialNotice) != "" {
		ps.notice = SafeText(initialNotice)
		return m.startPresalesStatus("", true)
	}
	return m.startPresalesStatus("正在读取单店客服资料状态…", false)
}

// presalesCapabilityGap 在后台能力清单已显式返回且缺少 ui.presales.status 时生成可解释中文缺项说明。
func (m *model) presalesCapabilityGap(caps uiprotocol.CapabilitiesOut) string {
	if len(caps.Functions) > 0 && !slices.Contains(caps.Functions, uiprotocol.FuncPresalesStatus) {
		var reasons []string
		for _, u := range caps.Unavailable {
			if uiprotocol.IsPresalesFunction(u.FuncName) && strings.TrimSpace(u.Reason) != "" {
				reasons = append(reasons, fmt.Sprintf("%s（%s）", SafeText(u.FuncName), SafeText(u.Reason)))
			}
		}
		if len(reasons) > 0 {
			return "当前后台未开放单店客服资料管理能力：" + strings.Join(reasons, "；") + "。"
		}
		if caps.Presales != nil && strings.TrimSpace(caps.Presales.Reason) != "" {
			return "当前后台未开放单店客服资料管理能力：" + SafeText(caps.Presales.Reason)
		}
		return "当前后台未开放单店客服资料管理接口（ui.presales.status），可能是旧协议修订或精简模式；可按 r 重新探测，或连接支持单店资料管理的受信后台。"
	}
	return ""
}

func (m *model) presalesWorkspaceID() string {
	if id := strings.TrimSpace(m.board.presales.status.Workspace.WorkspaceID); id != "" {
		return id
	}
	return m.boardWorkspaceID()
}

func (m *model) presalesSubject() string {
	return strings.TrimSpace(m.board.presales.status.Subject)
}

func (m *model) presalesWritable() bool {
	ps := &m.board.presales
	if ps.loaded {
		return ps.status.Writable
	}
	if caps := m.boardCaps(); caps.Presales != nil {
		return caps.Presales.Writable
	}
	return false
}

func (m *model) startPresalesStatus(loadingNotice string, preserveNotice bool) tea.Cmd {
	ps := &m.board.presales
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	if client == nil {
		ps.errText = "当前未连接可用后台，无法查询单店客服资料状态。"
		ps.notice = ps.errText
		return nil
	}
	ps.loading = true
	if loadingNotice != "" && !preserveNotice {
		ps.notice = loadingNotice
	}
	args := uiprotocol.PresalesStatusArgs{ExpectedBackendInstanceID: expectedInst}
	return startSlotRPC(&ps.loadCancel, &ps.loadGen, callTimeout, client, uiprotocol.FuncPresalesStatus, args,
		func(gen int, out uiprotocol.PresalesStatusOut, err error) tea.Msg {
			return presalesStatusMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				preserveNotice: preserveNotice, out: out, err: err,
			}
		})
}

func (m *model) startPresalesCurrent(store, team string) tea.Cmd {
	ps := &m.board.presales
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	if client == nil {
		ps.currentErr = "当前未连接可用后台，无法核验现选版本。"
		ps.notice = ps.currentErr
		return nil
	}
	store, team = strings.TrimSpace(store), strings.TrimSpace(team)
	ps.currentLoading = true
	ps.currentErr = ""
	if store != "" && team != "" {
		ps.notice = fmt.Sprintf("正在实时重检 %s/%s 的生效单店资料…", SafeText(store), SafeText(team))
	} else {
		ps.notice = "正在实时重检当前活动正式单店资料（不会回退演示）…"
	}
	args := uiprotocol.PresalesCurrentArgs{
		ExpectedBackendInstanceID: expectedInst,
		Store:                     store,
		Team:                      team,
	}
	return startSlotRPC(&ps.currentCancel, &ps.currentGen, callTimeout, client, uiprotocol.FuncPresalesCurrent, args,
		func(gen int, out uiprotocol.PresalesCurrentOut, err error) tea.Msg {
			return presalesCurrentMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				reqStore: store, reqTeam: team, out: out, err: err,
			}
		})
}

func (m *model) startPresalesPreflight(args uiprotocol.PresalesPreflightArgs, rootLabel string) tea.Cmd {
	ps := &m.board.presales
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	if client == nil {
		ps.errText = "当前未连接可用后台，无法执行预检。"
		ps.notice = ps.errText
		return nil
	}
	if args.ExpectedBackendInstanceID == "" {
		args.ExpectedBackendInstanceID = expectedInst
	}
	if args.ExpectedWorkspaceID == "" {
		args.ExpectedWorkspaceID = m.presalesWorkspaceID()
	}
	if args.ExpectedSubject == "" {
		args.ExpectedSubject = m.presalesSubject()
	}
	ps.preflighting = true
	ps.errText = ""
	ps.notice = fmt.Sprintf("正在只读预检 %s / %s（不会修改当前生效资料）…", SafeText(firstNonEmpty(rootLabel, args.RootRef)), SafeText(args.SubDir))
	reqCopy := args
	return startSlotRPC(&ps.actCancel, &ps.actGen, callTimeout, client, uiprotocol.FuncPresalesPreflight, args,
		func(gen int, out uiprotocol.PresalesPreflightOut, err error) tea.Msg {
			return presalesPreflightMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				rootLabel: rootLabel, args: reqCopy, out: out, err: err,
			}
		})
}

func (m *model) startPresalesPublish(args uiprotocol.PresalesPublishArgs, isReconcile bool) tea.Cmd {
	ps := &m.board.presales
	if ps.busy {
		ps.notice = "已有单店资料变更正在等待回执，请勿重复提交。"
		return nil
	}
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	if client == nil {
		ps.errText = "当前未连接可用后台，无法发布单店资料。"
		ps.notice = ps.errText
		return nil
	}
	if args.ExpectedBackendInstanceID == "" {
		args.ExpectedBackendInstanceID = expectedInst
	}
	if args.ExpectedWorkspaceID == "" {
		args.ExpectedWorkspaceID = m.presalesWorkspaceID()
	}
	if args.ExpectedSubject == "" {
		args.ExpectedSubject = m.presalesSubject()
	}
	if strings.TrimSpace(args.CommandID) == "" {
		args.CommandID = newCommandID()
		if args.CommandID == "" {
			ps.notice = "无法生成命令编号，未发送发布请求。"
			return nil
		}
	}
	args.Confirmed = true
	ps.busy = true
	ps.busyAction = "发布单店资料"
	if isReconcile {
		ps.busyAction = "按原命令复核发布"
		ps.notice = fmt.Sprintf("正在按原命令 %s 幂等复核发布结果…", SafeText(args.CommandID))
	} else {
		ps.notice = fmt.Sprintf("正在发布正式单店资料 %s/%s v%d…", SafeText(args.Store), SafeText(args.Team), args.Revision)
	}
	reqCopy := args
	return startSlotRPC(&ps.actCancel, &ps.actGen, callTimeout, client, uiprotocol.FuncPresalesPublish, args,
		func(gen int, out uiprotocol.PresalesPublishOut, err error) tea.Msg {
			return presalesPublishMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				args: reqCopy, out: out, err: err,
			}
		})
}

func (m *model) startPresalesSelect(args uiprotocol.PresalesSelectArgs, isReconcile bool) tea.Cmd {
	ps := &m.board.presales
	if ps.busy {
		ps.notice = "已有单店资料变更正在等待回执，请勿重复提交。"
		return nil
	}
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	if client == nil {
		ps.errText = "当前未连接可用后台，无法切换资料来源。"
		ps.notice = ps.errText
		return nil
	}
	if args.ExpectedBackendInstanceID == "" {
		args.ExpectedBackendInstanceID = expectedInst
	}
	if args.ExpectedWorkspaceID == "" {
		args.ExpectedWorkspaceID = m.presalesWorkspaceID()
	}
	if args.ExpectedSubject == "" {
		args.ExpectedSubject = m.presalesSubject()
	}
	if strings.TrimSpace(args.CommandID) == "" {
		args.CommandID = newCommandID()
		if args.CommandID == "" {
			ps.notice = "无法生成命令编号，未发送切换请求。"
			return nil
		}
	}
	args.Confirmed = true
	ps.busy = true
	ps.busyAction = "切换资料来源"
	if isReconcile {
		ps.busyAction = "按原命令复核切换"
		ps.notice = fmt.Sprintf("正在按原命令 %s 幂等复核切换结果…", SafeText(args.CommandID))
	} else {
		ps.notice = "正在切换当前工作空间资料来源…"
	}
	reqCopy := args
	return startSlotRPC(&ps.actCancel, &ps.actGen, callTimeout, client, uiprotocol.FuncPresalesSelect, args,
		func(gen int, out uiprotocol.PresalesSelectOut, err error) tea.Msg {
			return presalesSelectMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				args: reqCopy, out: out, err: err,
			}
		})
}

func (m *model) startPresalesRevoke(args uiprotocol.PresalesRevokeArgs, isReconcile bool) tea.Cmd {
	ps := &m.board.presales
	if ps.busy {
		ps.notice = "已有单店资料变更正在等待回执，请勿重复提交。"
		return nil
	}
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	if client == nil {
		ps.errText = "当前未连接可用后台，无法执行撤权。"
		ps.notice = ps.errText
		return nil
	}
	if args.ExpectedBackendInstanceID == "" {
		args.ExpectedBackendInstanceID = expectedInst
	}
	if args.ExpectedWorkspaceID == "" {
		args.ExpectedWorkspaceID = m.presalesWorkspaceID()
	}
	if args.ExpectedSubject == "" {
		args.ExpectedSubject = m.presalesSubject()
	}
	if strings.TrimSpace(args.CommandID) == "" {
		args.CommandID = newCommandID()
		if args.CommandID == "" {
			ps.notice = "无法生成命令编号，未发送撤权请求。"
			return nil
		}
	}
	args.Confirmed = true
	ps.busy = true
	ps.busyAction = "撤销资料授权"
	if isReconcile {
		ps.busyAction = "按原命令复核撤权"
		ps.notice = fmt.Sprintf("正在按原命令 %s 幂等复核撤权结果…", SafeText(args.CommandID))
	} else {
		ps.notice = fmt.Sprintf("正在撤销 %s/%s v%d 授权…", SafeText(args.Store), SafeText(args.Team), args.ExpectedRevision)
	}
	reqCopy := args
	return startSlotRPC(&ps.actCancel, &ps.actGen, callTimeout, client, uiprotocol.FuncPresalesRevoke, args,
		func(gen int, out uiprotocol.PresalesRevokeOut, err error) tea.Msg {
			return presalesRevokeMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				args: reqCopy, out: out, err: err,
			}
		})
}

func (m *model) reconcilePresalesUnknownOp() tea.Cmd {
	ps := &m.board.presales
	op := ps.unknownOp
	if op == nil {
		ps.notice = "当前没有待核对的写操作。"
		return nil
	}
	if ps.backendChanged {
		ps.notice = "后台实例已变化，不能再复核旧实例上的待核对命令；请退出后重新连接目标后台。"
		return nil
	}
	switch op.action {
	case "publish":
		if op.publishArgs != nil {
			return m.startPresalesPublish(*op.publishArgs, true)
		}
	case "select":
		if op.selectArgs != nil {
			return m.startPresalesSelect(*op.selectArgs, true)
		}
	case "revoke":
		if op.revokeArgs != nil {
			return m.startPresalesRevoke(*op.revokeArgs, true)
		}
	}
	ps.notice = "待核对记录缺少原始参数，请先按 r/Ctrl+R 只读核对当前状态。"
	return nil
}

// handlePresalesMsg 统一分发全部 ui.presales.* 异步响应。
func (m *model) handlePresalesMsg(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case presalesStatusMsg:
		return m, m.applyPresalesStatus(msg)
	case presalesCurrentMsg:
		return m, m.applyPresalesCurrent(msg)
	case presalesPreflightMsg:
		return m, m.applyPresalesPreflight(msg)
	case presalesPublishMsg:
		return m, m.applyPresalesPublish(msg)
	case presalesSelectMsg:
		return m, m.applyPresalesSelect(msg)
	case presalesRevokeMsg:
		return m, m.applyPresalesRevoke(msg)
	}
	return m, nil
}

func (m *model) applyPresalesStatus(msg presalesStatusMsg) tea.Cmd {
	ps := &m.board.presales
	if msg.gen != ps.loadGen || msg.boundGen != m.boardBackendGen() {
		return nil
	}
	ps.loading = false
	ps.loadCancel = nil
	if msg.err != nil {
		if backendChanged(msg.err) {
			ps.backendChanged = true
			ps.confirm = nil
			ps.notice = "后台实例已变化，原单店资料状态未采纳；请退出后重新连接目标后台。"
			ps.errText = ps.notice
			return nil
		}
		errMsg := formatPresalesError("读取单店资料状态", msg.err)
		if isPresalesCapabilityGapErr(msg.err) {
			ps.capabilityGap = errMsg
		}
		ps.errText = errMsg
		if !msg.preserveNotice {
			ps.notice = errMsg
		}
		m.rebuildPresalesRows()
		return nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, &msg.out.Workspace); bad {
		ps.backendChanged = true
		ps.confirm = nil
		ps.errText = reason
		ps.notice = reason
		return nil
	}

	prevLoaded, prevStatus := ps.loaded, ps.status
	ps.backendChanged = false
	ps.capabilityGap = ""
	ps.errText = ""
	ps.loaded = true
	ps.status = msg.out

	delta := describePresalesStatusChange(prevLoaded, prevStatus, msg.out)
	ps.revalidateCurrentAgainstStatus()
	ps.revalidatePreflightAgainstStatus()
	ps.revalidateConfirmAgainstStatus()
	if ps.unknownOp != nil {
		if hint := presalesUnknownObservedHint(msg.out, *ps.unknownOp); hint != "" {
			ps.unknownOp.observedHint = hint
		}
	}
	m.rebuildPresalesRows()

	switch {
	case delta != "" && !msg.preserveNotice:
		ps.notice = delta
	case !msg.preserveNotice:
		ps.notice = "已同步：" + presalesStatusShortSummary(msg.out)
	}
	return nil
}

func (m *model) applyPresalesCurrent(msg presalesCurrentMsg) tea.Cmd {
	ps := &m.board.presales
	if msg.gen != ps.currentGen || msg.boundGen != m.boardBackendGen() {
		return nil
	}
	ps.currentLoading = false
	ps.currentCancel = nil
	if msg.err != nil {
		// 实时重检失败时绝不保留旧的“可用”现选详情，防止跨端撤权或过期后误显示为可用。
		ps.currentDetail = nil
		if backendChanged(msg.err) {
			ps.backendChanged = true
			ps.confirm = nil
			ps.currentErr = "后台实例已变化，现选核验响应未采纳；请退出后重新连接目标后台。"
			ps.notice = ps.currentErr
			return nil
		}
		ps.currentErr = formatPresalesError("实时核验现选", msg.err)
		ps.notice = ps.currentErr
		if shouldRefreshPresalesAfterErr(msg.err) {
			return m.startPresalesStatus("", true)
		}
		return nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, &msg.out.Workspace); bad {
		ps.currentDetail = nil
		ps.backendChanged = true
		ps.currentErr = reason
		ps.notice = reason
		return nil
	}

	out := msg.out
	ps.backendChanged = false
	ps.currentDetail = &out
	ps.currentScopeStore = msg.reqStore
	ps.currentScopeTeam = msg.reqTeam
	ps.currentErr = ""
	v := out.Version
	switch {
	case v.Expired:
		ps.notice = fmt.Sprintf("实时核验发现已过期：%s/%s v%d（已停止使用，绝不回退演示）", SafeText(v.Store), SafeText(v.Team), v.Revision)
	case !v.Active:
		ps.notice = fmt.Sprintf("实时核验发现未启用：%s/%s v%d（不可用，绝不回退演示）", SafeText(v.Store), SafeText(v.Team), v.Revision)
	default:
		ps.notice = fmt.Sprintf("实时核验有效：%s/%s v%d（正式单店资料 · 摘要 %s · 不自动外发）",
			SafeText(v.Store), SafeText(v.Team), v.Revision, SafeText(shortDigest(v.SourceDigest)))
	}
	// 若实时核验到的修订或摘要与当前 status 列表不一致（如另一端已发布新版本），顺带只读刷新 status。
	if ps.loaded && !presalesStatusMatchesVersion(ps.status, v) {
		return m.startPresalesStatus("", true)
	}
	return nil
}

func (m *model) applyPresalesPreflight(msg presalesPreflightMsg) tea.Cmd {
	ps := &m.board.presales
	if msg.gen != ps.actGen || msg.boundGen != m.boardBackendGen() {
		return nil
	}
	ps.preflighting = false
	ps.actCancel = nil
	if msg.err != nil {
		if backendChanged(msg.err) {
			ps.backendChanged = true
			ps.notice = "后台实例已变化，预检结果未采纳；请退出后重新连接目标后台。"
			ps.errText = ps.notice
			return nil
		}
		ps.errText = formatPresalesError("只读预检", msg.err)
		ps.notice = ps.errText
		return nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, &msg.out.Workspace); bad {
		ps.backendChanged = true
		ps.errText = reason
		ps.notice = reason
		return nil
	}

	out := msg.out
	reqCopy := msg.args
	ps.backendChanged = false
	ps.errText = ""
	ps.preflightArgs = &reqCopy
	ps.preflightOut = &out
	ps.preflightRootLabel = msg.rootLabel
	ps.preflightStale = false
	ps.preflightStaleReason = ""
	ps.previewY = 0
	m.blurPresalesInputs()
	ps.sub = presalesSubPreflightPreview

	rep := out.Preflight
	switch {
	case rep.Expired:
		ps.notice = fmt.Sprintf("预检完成但资料已过期（%s/%s v%d）：禁止发布，请重新采集后预检。", SafeText(rep.Store), SafeText(rep.Team), rep.Revision)
	case rep.Conflict:
		ps.notice = fmt.Sprintf("预检发现版本冲突（%s/%s v%d 摘要不同）：禁止发布，请递增版本号后重新预检。", SafeText(rep.Store), SafeText(rep.Team), rep.Revision)
	default:
		ps.notice = fmt.Sprintf("预检通过（只读，尚未生效）：%s/%s v%d · 商品 %d · 指南 %d；核对后按 p/Enter 进入发布确认。",
			SafeText(rep.Store), SafeText(rep.Team), rep.Revision, rep.ProductCount, rep.GuideCount)
	}
	return nil
}

func (m *model) applyPresalesPublish(msg presalesPublishMsg) tea.Cmd {
	ps := &m.board.presales
	if msg.gen != ps.actGen || msg.boundGen != m.boardBackendGen() {
		return nil
	}
	ps.busy = false
	ps.busyAction = ""
	ps.actCancel = nil
	if msg.err != nil {
		return m.handlePresalesWriteError("publish", "发布", msg.args.CommandID,
			fmt.Sprintf("发布正式单店 %s/%s v%d", SafeText(msg.args.Store), SafeText(msg.args.Team), msg.args.Revision),
			&msg.args, nil, nil, msg.err)
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, &msg.out.Workspace); bad {
		ps.backendChanged = true
		ps.confirm = nil
		ps.sub = presalesSubMain
		ps.errText = reason
		ps.notice = reason
		return nil
	}

	ps.backendChanged = false
	ps.errText = ""
	ps.unknownOp = nil
	ps.confirm = nil
	ps.preflightOut = nil
	ps.preflightStale = false
	ps.preflightStaleReason = ""
	ps.currentDetail = nil
	ps.currentErr = ""
	ps.sub = presalesSubMain
	ps.detailY = 0

	v := msg.out.Version
	replayedTag := ""
	if msg.out.Replayed {
		replayedTag = "（原命令幂等复核）"
	}
	ps.lastReceipt = fmt.Sprintf("发布 %s/%s v%d · 摘要 %s%s", SafeText(v.Store), SafeText(v.Team), v.Revision, SafeText(shortDigest(v.SourceDigest)), replayedTag)
	ps.notice = fmt.Sprintf("已发布正式单店资料%s：%s/%s v%d（仅用于待审草稿，不自动外发）", replayedTag, SafeText(v.Store), SafeText(v.Team), v.Revision)
	ps.selectedKey = presalesPublishedKey(v.Store, v.Team)
	return m.startPresalesStatus("", true)
}

func (m *model) applyPresalesSelect(msg presalesSelectMsg) tea.Cmd {
	ps := &m.board.presales
	if msg.gen != ps.actGen || msg.boundGen != m.boardBackendGen() {
		return nil
	}
	ps.busy = false
	ps.busyAction = ""
	ps.actCancel = nil
	if msg.err != nil {
		summary := "切换资料来源为 " + presalesModeLabel(msg.args.Mode)
		if msg.args.Mode == uiprotocol.PresalesModeFormal {
			summary = fmt.Sprintf("切换到正式单店 %s/%s v%d", SafeText(msg.args.Store), SafeText(msg.args.Team), msg.args.ExpectedRevision)
		}
		return m.handlePresalesWriteError("select", "切换", msg.args.CommandID, summary, nil, &msg.args, nil, msg.err)
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, &msg.out.Workspace); bad {
		ps.backendChanged = true
		ps.confirm = nil
		ps.sub = presalesSubMain
		ps.errText = reason
		ps.notice = reason
		return nil
	}

	ps.backendChanged = false
	ps.errText = ""
	ps.unknownOp = nil
	ps.confirm = nil
	ps.currentDetail = nil
	ps.currentErr = ""
	ps.sub = presalesSubMain
	ps.detailY = 0

	replayedTag := ""
	if msg.out.Replayed {
		replayedTag = "（原命令幂等复核）"
	}
	switch msg.out.Mode {
	case uiprotocol.PresalesModeFormal:
		if msg.out.Version != nil {
			v := *msg.out.Version
			ps.lastReceipt = fmt.Sprintf("切换正式 %s/%s v%d%s", SafeText(v.Store), SafeText(v.Team), v.Revision, replayedTag)
			ps.notice = fmt.Sprintf("已切换至正式单店资料%s：%s/%s v%d（仅用于待审草稿，不自动外发）", replayedTag, SafeText(v.Store), SafeText(v.Team), v.Revision)
			ps.selectedKey = presalesPublishedKey(v.Store, v.Team)
		} else {
			ps.lastReceipt = "切换正式单店资料" + replayedTag
			ps.notice = "已切换至正式单店资料" + replayedTag
		}
	case uiprotocol.PresalesModeDemo:
		ps.lastReceipt = "启用合成演示资料（非真实店铺）" + replayedTag
		ps.notice = "已显式启用【合成演示资料】" + replayedTag + "（非真实店铺，仅用于演练，不自动外发）"
		ps.selectedKey = "overview"
	default:
		ps.lastReceipt = "清空当前资料选择" + replayedTag
		ps.notice = "已清空当前资料选择" + replayedTag + "（未配置态，默认不回退演示）"
		ps.selectedKey = "overview"
	}
	return m.startPresalesStatus("", true)
}

func (m *model) applyPresalesRevoke(msg presalesRevokeMsg) tea.Cmd {
	ps := &m.board.presales
	if msg.gen != ps.actGen || msg.boundGen != m.boardBackendGen() {
		return nil
	}
	ps.busy = false
	ps.busyAction = ""
	ps.actCancel = nil
	if msg.err != nil {
		summary := fmt.Sprintf("撤销 %s/%s v%d 授权", SafeText(msg.args.Store), SafeText(msg.args.Team), msg.args.ExpectedRevision)
		return m.handlePresalesWriteError("revoke", "撤权", msg.args.CommandID, summary, nil, nil, &msg.args, msg.err)
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, &msg.out.Workspace); bad {
		ps.backendChanged = true
		ps.confirm = nil
		ps.sub = presalesSubMain
		ps.errText = reason
		ps.notice = reason
		return nil
	}

	ps.backendChanged = false
	ps.errText = ""
	ps.unknownOp = nil
	ps.confirm = nil
	// 立即清除与被撤权范围匹配的现选缓存与列表可用态，防止刷新返回前误显示为可用。
	if ps.currentDetail != nil && ps.currentDetail.Version.Store == msg.out.Store &&
		(msg.out.RevokeStoreWide || ps.currentDetail.Version.Team == msg.out.Team) {
		ps.currentDetail = nil
		ps.currentErr = ""
	}
	ps.status.PublishedStores = slices.DeleteFunc(ps.status.PublishedStores, func(v uiprotocol.PresalesStoreVersionOut) bool {
		return v.Store == msg.out.Store && (msg.out.RevokeStoreWide || v.Team == msg.out.Team)
	})
	if msg.out.ActiveAffected {
		ps.status.Available = false
		ps.status.FormalImported = false
		ps.status.Current = nil
		ps.status.ProblemCode = uiprotocol.PresalesProblemRevoked
		ps.status.ProblemReason = "该店铺单店资料已被撤权，已停止使用，绝不回退演示资料。"
	}
	m.rebuildPresalesRows()
	ps.sub = presalesSubMain
	ps.detailY = 0

	replayedTag := ""
	if msg.out.Replayed {
		replayedTag = "（原命令幂等复核）"
	}
	scopeLabel := fmt.Sprintf("%s/%s", SafeText(msg.out.Store), SafeText(msg.out.Team))
	if msg.out.RevokeStoreWide {
		scopeLabel = fmt.Sprintf("%s（整店全部团队）", SafeText(msg.out.Store))
	}
	activeNote := ""
	if msg.out.ActiveAffected {
		activeNote = "；当前活动资料已立即停用，绝不回退演示"
	}
	ps.lastReceipt = fmt.Sprintf("撤权 %s v%d%s", scopeLabel, msg.out.RevokedRevision, replayedTag)
	ps.notice = fmt.Sprintf("已撤销授权%s：%s v%d%s。", replayedTag, scopeLabel, msg.out.RevokedRevision, activeNote)
	ps.selectedKey = "overview"
	return m.startPresalesStatus("", true)
}

func (m *model) handlePresalesWriteError(
	action, actionCN, cmdID, summary string,
	pubArgs *uiprotocol.PresalesPublishArgs,
	selArgs *uiprotocol.PresalesSelectArgs,
	revArgs *uiprotocol.PresalesRevokeArgs,
	err error,
) tea.Cmd {
	ps := &m.board.presales
	if backendChanged(err) {
		ps.backendChanged = true
		ps.confirm = nil
		ps.sub = presalesSubMain
		ps.errText = "后台实例已变化，原命令未重发；请退出后重新连接目标后台并重新确认。"
		ps.notice = ps.errText
		return nil
	}
	if isPresalesUnknownReceiptErr(err) {
		op := &presalesPendingOp{
			action:    action,
			commandID: cmdID,
			summary:   summary,
		}
		if pubArgs != nil {
			cp := *pubArgs
			cp.Brands = slices.Clone(pubArgs.Brands)
			op.publishArgs = &cp
		}
		if selArgs != nil {
			cp := *selArgs
			op.selectArgs = &cp
		}
		if revArgs != nil {
			cp := *revArgs
			op.revokeArgs = &cp
		}
		ps.unknownOp = op
		ps.confirm = nil
		ps.sub = presalesSubMain
		ps.detailY = 0
		ps.errText = formatPresalesError(actionCN+"回执未知", err)
		ps.notice = fmt.Sprintf("%s回执丢失或超时（命令 %s），结果未知，绝不自动重发；请先按 r/Ctrl+R 只读核对状态，或按 k 以原命令编号复核。",
			actionCN, SafeText(cmdID))
		return nil
	}

	// 确定性拒绝：绝不改动先前有效版本；若可能涉及远端修订漂移或跨端撤权，触发只读状态同步。
	prevKeep := presalesPreservedActiveHint(ps)
	errMsg := formatPresalesError(actionCN, err)
	if prevKeep != "" && (action == "select" || action == "publish") {
		errMsg = fmt.Sprintf("%s（%s）", errMsg, prevKeep)
	}
	ps.errText = errMsg
	ps.notice = errMsg
	ps.confirm = nil
	ps.sub = presalesSubMain
	ps.detailY = 0
	if shouldRefreshPresalesAfterErr(err) {
		return m.startPresalesStatus("", true)
	}
	return nil
}

func (ps *presalesState) revalidateCurrentAgainstStatus() {
	if ps.currentDetail == nil {
		return
	}
	v := ps.currentDetail.Version
	// 若查询的是当前活动店铺且当前已非有效正式模式，立即作废旧现选缓存。
	if ps.currentScopeStore == "" && ps.currentScopeTeam == "" {
		if ps.status.Mode != uiprotocol.PresalesModeFormal || !ps.status.Available || ps.status.Current == nil {
			ps.currentDetail = nil
			ps.currentErr = "当前活动正式单店资料已失效或已撤权，原核验快照已清空。"
			return
		}
		cur := ps.status.Current
		if cur.Store != v.Store || cur.Team != v.Team || cur.Revision != v.Revision || cur.SourceDigest != v.SourceDigest || !cur.Active || cur.Expired {
			ps.currentDetail = nil
			ps.currentErr = "当前活动正式单店资料版本或修订已更新，原核验快照已清空；可按 c 重新核验。"
			return
		}
	}
	// 核对目标 (Store, Team) 在实时 PublishedStores 中是否仍有效且版本/摘要一致。
	matched, ok := findVal(ps.status.PublishedStores, func(it uiprotocol.PresalesStoreVersionOut) bool {
		return it.Store == v.Store && it.Team == v.Team
	})
	if !ok && ps.status.Current != nil && ps.status.Current.Store == v.Store && ps.status.Current.Team == v.Team {
		matched, ok = *ps.status.Current, true
	}
	if !ok || !matched.Active || matched.Expired {
		ps.currentDetail = nil
		ps.currentErr = fmt.Sprintf("店铺 %s/%s 已在远端撤权、停用或过期，不再显示为可用。", SafeText(v.Store), SafeText(v.Team))
		return
	}
	if matched.Revision != v.Revision || matched.SourceDigest != v.SourceDigest {
		ps.currentDetail = nil
		ps.currentErr = fmt.Sprintf("店铺 %s/%s 已更新至 v%d，原 v%d 核验快照已清空；可按 c 重新核验。", SafeText(v.Store), SafeText(v.Team), matched.Revision, v.Revision)
	}
}

func (ps *presalesState) revalidatePreflightAgainstStatus() {
	if ps.preflightOut == nil {
		return
	}
	rep := ps.preflightOut.Preflight
	if wsID := strings.TrimSpace(ps.status.Workspace.WorkspaceID); wsID != "" && rep.WorkspaceID != "" && wsID != rep.WorkspaceID {
		ps.preflightOut = nil
		ps.preflightStale = false
		ps.preflightStaleReason = ""
		return
	}
	if subj := strings.TrimSpace(ps.status.Subject); subj != "" && rep.Subject != "" && subj != rep.Subject {
		ps.preflightOut = nil
		ps.preflightStale = false
		ps.preflightStaleReason = ""
		return
	}
	if matched, ok := findVal(ps.status.PublishedStores, func(it uiprotocol.PresalesStoreVersionOut) bool {
		return it.Store == rep.Store && it.Team == rep.Team
	}); ok {
		if matched.Revision == rep.Revision && matched.SourceDigest != rep.SourceDigest {
			ps.preflightStale = true
			ps.preflightStaleReason = fmt.Sprintf("远端已存在 %s/%s v%d 且摘要不同，请递增版本号后按 r 重新预检。", SafeText(rep.Store), SafeText(rep.Team), rep.Revision)
		} else if matched.Revision > rep.Revision {
			ps.preflightStale = true
			ps.preflightStaleReason = fmt.Sprintf("远端 %s/%s 已更新至更高版本 v%d（高于本预检 v%d），请刷新并重新预检。", SafeText(rep.Store), SafeText(rep.Team), matched.Revision, rep.Revision)
		}
	}
}

func (ps *presalesState) revalidateConfirmAgainstStatus() {
	if ps.confirm == nil {
		return
	}
	switch ps.confirm.kind {
	case presalesConfirmSelectFormal:
		if ps.confirm.selectArgs == nil {
			return
		}
		a := ps.confirm.selectArgs
		matched, ok := findVal(ps.status.PublishedStores, func(it uiprotocol.PresalesStoreVersionOut) bool {
			return it.Store == a.Store && it.Team == a.Team
		})
		if !ok || !matched.Active || matched.Expired || matched.Revision != a.ExpectedRevision || matched.SourceDigest != a.ExpectedSourceDigest {
			ps.confirm = nil
			ps.sub = presalesSubMain
			ps.notice = "目标店铺状态或版本已在远端变更（可能已撤权、过期或升级），已取消原切换确认，请刷新后重新选择。"
		}
	case presalesConfirmRevoke:
		if ps.confirm.revokeArgs == nil {
			return
		}
		a := ps.confirm.revokeArgs
		matched, ok := findVal(ps.status.PublishedStores, func(it uiprotocol.PresalesStoreVersionOut) bool {
			return it.Store == a.Store && it.Team == a.Team
		})
		if !ok || matched.Revision != a.ExpectedRevision || matched.SourceDigest != a.ExpectedSourceDigest {
			ps.confirm = nil
			ps.sub = presalesSubMain
			ps.notice = "待撤权店铺状态或版本已在远端变更（可能已被另一端撤销或更新），已取消原确认。"
		}
	}
}
