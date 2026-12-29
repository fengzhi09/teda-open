package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// caller 是后台调用面。*uiclient.Client 满足它；测试替身必须走真实 JSON 编解码。
type caller interface {
	Call(ctx context.Context, funcName string, args, out any) error
}

const (
	// openTimeout 不短于后台 open 的 90 秒预算，避免界面提前截断大会话。
	openTimeout = 100 * time.Second
	// callTimeout 是元数据、证据、诊断等单项调用的有界期限。
	callTimeout = 30 * time.Second
	// pageLimit 是时间线单页条数，筛选与分页都由后台完成。
	pageLimit = 200
)

// Run 启动只读 TUI。initialSourceRef 为空时进入会话选择器，非空时直接 ui.session.open。
func Run(client *uiclient.Client, initialSourceRef string, caps uiprotocol.CapabilitiesOut) error {
	if client == nil {
		return errors.New("缺少后台客户端")
	}
	m := newModel(client, initialSourceRef, caps)
	defer func() { m.cancelAll(); releaseSnapshots(client, m.leases.stop()) }()
	_, err := tea.NewProgram(m).Run()
	return err
}

type viewMode int

const (
	modeTimeline viewMode = iota
	modeReport
	modeConfirm
	modePicker
	modeReader
	modeTasks
	modeChat
	modeBoard
	modeBudget
	modePresalesWorkflow
)

type focusPane int

const (
	focusTimeline focusPane = iota
	focusEvidence
)

// snapshotState 只保存后台授予的快照身份与摘要，不反序列化业务快照。
type snapshotState struct {
	ref         string
	digest      string
	lineKind    string
	bytes       int64
	lines       int
	turns       []int
	source      uiprotocol.SourceItem
	gaps        []uiprotocol.Gap
	gapCount    int
	gapsPartial bool
}

type reportState struct {
	turn     int
	summary  string
	findings []uiprotocol.Finding
	semantic bool
}

type openedMsg struct {
	gen int
	out uiprotocol.SessionOpenOut
	err error
}

type pageMsg struct {
	gen      int
	snapshot string
	appendTo bool
	anchor   int
	out      uiprotocol.SessionTimelineOut
	err      error
}

type evidenceMsg struct {
	gen int
	key string
	out uiprotocol.SessionEvidenceOut
	err error
}

type localMsg struct {
	gen int
	out uiprotocol.DiagnosisLocalOut
	err error
}

type prepareMsg struct {
	gen int
	out uiprotocol.DiagnosisPrepareOut
	err error
}

type submitMsg struct {
	gen int
	out uiprotocol.DiagnosisSubmitOut
	err error
}

type model struct {
	client            caller
	caps              uiprotocol.CapabilitiesOut
	boardBackendState boardBackendBinding

	sourceRef string
	snap      *snapshotState

	entries     []uiprotocol.Entry
	cursor      int
	offset      int
	expanded    map[string]bool
	selected    string
	turnFilter  int
	filter      string
	nextCursor  string
	complete    bool
	loadingPage bool
	partial     bool
	gapsCount   int

	ev    *uiprotocol.SessionEvidenceOut
	evKey string
	evErr string

	report       *reportState
	reportIndex  int
	refIndex     int
	reportOffset int
	plan         *uiprotocol.DiagnosisPrepareOut

	picker      pickerState
	reader      readerState
	filterInput textinput.Model
	tasks       taskState
	chat        chatState
	chatUI      chatOutputState
	board       boardState
	budget      budgetState
	taskBudget  taskBudgetState
	steer       taskSteerState
	review      taskSteerReviewState
	presalesWF  presalesWorkflowState

	filterActive bool
	mode         viewMode
	focus        focusPane

	evidence viewport.Model

	openGen    int
	openCancel context.CancelFunc
	tlGen      int
	tlCancel   context.CancelFunc
	evGen      int
	evCancel   context.CancelFunc
	diagGen    int
	diagCancel context.CancelFunc

	loading bool
	status  string
	err     error

	width, height int
	closing       bool
	leases        *snapshotLeases
}

func newModel(client caller, initialSourceRef string, caps uiprotocol.CapabilitiesOut) *model {
	filterInput := textinput.New()
	filterInput.Placeholder = "筛选关键字（工具名、状态、摘要）"
	m := &model{
		client:      client,
		leases:      &snapshotLeases{refs: map[string]bool{}},
		caps:        caps,
		sourceRef:   initialSourceRef,
		filterInput: filterInput,
		expanded:    map[string]bool{},
		evidence:    viewport.New(viewport.WithWidth(40), viewport.WithHeight(10)),
		picker:      newPickerState(),
		reader:      readerState{vp: viewport.New(viewport.WithWidth(40), viewport.WithHeight(10))},
		tasks:       newTaskState(),
		board:       newBoardState(),
		budget:      newBudgetState(),
		taskBudget:  taskBudgetState{prefs: newTaskBudgetPrefsState()},
		steer:       newTaskSteerState(),
		review:      newTaskSteerReviewState(),
		presalesWF:  newPresalesWorkflowState(),
		width:       80,
		height:      24,
	}
	if initialSourceRef == "" {
		m.mode = modePicker
		m.picker.input.Focus()
	}
	return m
}

func (m *model) Init() tea.Cmd {
	switch m.mode {
	case modeChat:
		if m.boardCaps().Tasks.ExecutionAvailable {
			return tea.Batch(textinput.Blink, m.startTaskOptions())
		}
		return textinput.Blink // 对话界面不列举历史，无共享后台时不读工程配置
	case modeTasks:
		return tea.Batch(textinput.Blink, m.startTaskOptions(), m.startTaskList(""))
	}
	if m.sourceRef == "" {
		return tea.Batch(textinput.Blink, m.startCatalog(""))
	}
	return m.startOpen(m.sourceRef)
}

func cancelSlot(slot *context.CancelFunc) {
	if *slot != nil {
		(*slot)()
		*slot = nil
	}
}

func (m *model) cancelOpen()     { cancelSlot(&m.openCancel) }
func (m *model) cancelTimeline() { cancelSlot(&m.tlCancel) }
func (m *model) cancelEvidence() { cancelSlot(&m.evCancel) }
func (m *model) cancelDiag()     { cancelSlot(&m.diagCancel) }

func (m *model) cancelAll() {
	for _, slot := range []*context.CancelFunc{&m.openCancel, &m.tlCancel, &m.evCancel, &m.diagCancel} {
		cancelSlot(slot)
	}
	m.picker.cancelLoad()
	m.cancelReader()
	m.reader.gen++
	m.invalidateSelector()
	m.invalidateChatMenu()
	m.cancelTasks()
	m.cancelBoard()
	m.cancelInteraction()
	m.cancelPresalesWorkflow()
	m.cancelBudget()
	m.cancelBudgetQuote()
	m.cancelTaskBudget()
	m.cancelTaskSteer()
	m.cancelTaskSteerReview()
	m.budget.gen++
	m.budget.quoteGen++
	m.chat.gen++
	m.cancelChat()
	m.cancelChatGoals()
	m.cancelChatQuestion()
}

// startOpen 递增打开代次后异步打开；旧代次回执不得覆盖当前快照，迟到回执取得的句柄会被释放。
func (m *model) startOpen(sourceRef string) tea.Cmd {
	if strings.TrimSpace(sourceRef) == "" {
		m.status = "缺少后台授予的来源引用"
		return nil
	}
	m.cancelOpen()
	m.cancelTimeline()
	m.tlGen++
	m.cancelEvidence()
	m.evGen++
	m.cancelDiag()
	m.diagGen++
	m.plan, m.sourceRef, m.loading, m.err, m.status = nil, sourceRef, true, nil, "正在打开来源"
	client, leases := m.client, m.leases
	return startSlotRPC(&m.openCancel, &m.openGen, openTimeout, client, uiprotocol.FuncSessionOpen,
		uiprotocol.SessionOpenArgs{SourceRef: sourceRef},
		func(gen int, out uiprotocol.SessionOpenOut, err error) tea.Msg {
			if err == nil && out.SnapshotRef != "" && !leases.track(out.SnapshotRef) {
				releaseSnapshots(client, []string{out.SnapshotRef})
				return openedMsg{gen: gen, err: context.Canceled}
			}
			return openedMsg{gen: gen, out: out, err: err}
		})
}

func (m *model) releaseCmd(snapshotRef string) tea.Cmd {
	if strings.TrimSpace(snapshotRef) == "" {
		return nil
	}
	client, leases := m.client, m.leases
	return func() tea.Msg {
		leases.forget(snapshotRef)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var out uiprotocol.SessionReleaseOut
		_ = client.Call(ctx, uiprotocol.FuncSessionRelease, uiprotocol.SessionReleaseArgs{SnapshotRef: snapshotRef}, &out)
		return nil
	}
}

// startTimeline 发起一次时间线请求：筛选、回合、分页与 anchor_line 定位都交给后台。
func (m *model) startTimeline(appendTo bool, anchor int) tea.Cmd {
	if m.snap == nil {
		m.status = "尚未打开会话"
		return nil
	}
	m.loadingPage, m.loading = true, true
	cursor := ""
	if appendTo {
		cursor = m.nextCursor
	}
	snapshot := m.snap.ref
	args := uiprotocol.SessionTimelineArgs{
		SnapshotRef: snapshot, Turn: m.turnFilter, Query: m.filter,
		Cursor: cursor, Limit: pageLimit, AnchorLine: anchor,
	}
	return startSlotRPC(&m.tlCancel, &m.tlGen, callTimeout, m.client, uiprotocol.FuncSessionTimeline, args,
		func(gen int, out uiprotocol.SessionTimelineOut, err error) tea.Msg {
			return pageMsg{gen: gen, snapshot: snapshot, appendTo: appendTo, anchor: anchor, out: out, err: err}
		})
}

func (m *model) startEvidence(ref uiprotocol.Ref) tea.Cmd {
	if m.snap == nil {
		return nil
	}
	key := refKey(ref)
	m.evKey, m.ev, m.evErr = key, nil, ""
	args := uiprotocol.SessionEvidenceArgs{
		SnapshotRef: m.snap.ref, Line: ref.Line, Turn: ref.Turn,
		CallID: ref.CallID, CallIDRedacted: ref.CallIDRedacted,
	}
	return startSlotRPC(&m.evCancel, &m.evGen, callTimeout, m.client, uiprotocol.FuncSessionEvidence, args,
		func(gen int, out uiprotocol.SessionEvidenceOut, err error) tea.Msg {
			return evidenceMsg{gen: gen, key: key, out: out, err: err}
		})
}

func startDiagRPC[Out any](m *model, status string, timeout time.Duration, fn string, args any, wrap func(int, Out, error) tea.Msg) tea.Cmd {
	m.loading, m.err, m.status = true, nil, status
	return startSlotRPC(&m.diagCancel, &m.diagGen, timeout, m.client, fn, args, wrap)
}

func (m *model) startLocal(turn int) tea.Cmd {
	if m.snap == nil {
		m.status = "尚未打开会话，无法诊断"
		return nil
	}
	return startDiagRPC(m, "正在做本地诊断", callTimeout, uiprotocol.FuncDiagnosisLocal,
		uiprotocol.DiagnosisLocalArgs{SnapshotRef: m.snap.ref, Turn: turn},
		func(gen int, out uiprotocol.DiagnosisLocalOut, err error) tea.Msg {
			return localMsg{gen: gen, out: out, err: err}
		})
}

// startPrepare 只取计划，不发送任何内容；准备完成才进入确认界面。
func (m *model) startPrepare(turn int) tea.Cmd {
	if m.snap == nil {
		m.status = "尚未打开会话"
		return nil
	}
	if !m.caps.Semantic.ModelConfigured {
		m.status = "后台未配置语义分析模型，仅提供本地诊断"
		return nil
	}
	return startDiagRPC(m, "正在准备语义分析计划", callTimeout, uiprotocol.FuncDiagnosisPrepare,
		uiprotocol.DiagnosisPrepareArgs{SnapshotRef: m.snap.ref, Turn: turn},
		func(gen int, out uiprotocol.DiagnosisPrepareOut, err error) tea.Msg {
			return prepareMsg{gen: gen, out: out, err: err}
		})
}

// startSubmit 只回传准备时的计划摘要与原样引用，不按当前光标重新计算。
func (m *model) startSubmit() tea.Cmd {
	if m.plan == nil {
		m.status = "没有可提交的计划"
		return nil
	}
	plan := m.plan
	args := uiprotocol.DiagnosisSubmitArgs{
		PlanRef: plan.PlanRef, PlanDigest: plan.PlanDigest, DisplayedRefs: plan.DisplayedRefs, Consent: true,
	}
	return startDiagRPC(m, "正在提交语义分析", 40*time.Second, uiprotocol.FuncDiagnosisSubmit, args,
		func(gen int, out uiprotocol.DiagnosisSubmitOut, err error) tea.Msg {
			return submitMsg{gen: gen, out: out, err: err}
		})
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.closing {
		return m, nil
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
	case catalogMsg:
		m.applyCatalog(msg)
	case lookupMsg:
		m.applyLookup(msg)
	case contentMsg:
		m.applyContent(msg)
	case fetchMsg:
		m.applyFetch(msg)
	case historyReadMsg:
		m.applyHistoryRead(msg)
	case openedMsg:
		return m.applyOpened(msg)
	case pageMsg:
		return m.applyPage(msg)
	case evidenceMsg:
		m.applyEvidence(msg)
	case localMsg:
		if msg.gen == m.diagGen {
			m.loading = false
			if msg.err != nil {
				m.err, m.status = msg.err, "本地诊断失败"
			} else {
				m.showReport(&reportState{turn: msg.out.Turn, summary: msg.out.Summary, findings: msg.out.Findings})
			}
		}
	case prepareMsg:
		if msg.gen == m.diagGen {
			m.loading = false
			if msg.err != nil {
				m.err, m.status = msg.err, "语义分析准备失败"
			} else if len(msg.out.DisplayedRefs) == 0 {
				m.status = "当前范围没有可发送的证据行，未调用模型"
			} else {
				plan := msg.out
				m.plan, m.mode, m.status = &plan, modeConfirm, "确认后才会发送上述行的脱敏摘录"
			}
		}
	case submitMsg:
		if msg.gen == m.diagGen {
			m.loading = false
			if msg.err != nil {
				m.err, m.mode, m.plan, m.status = msg.err, modeTimeline, nil, "语义分析失败"
			} else {
				m.plan = nil
				m.showReport(&reportState{turn: msg.out.Turn, summary: msg.out.Summary, findings: msg.out.Findings, semantic: true})
			}
		}
	case taskOptionsMsg:
		m.applyTaskOptions(msg)
	case taskListMsg:
		m.applyTaskList(msg)
	case taskDetailMsg:
		m.applyTaskDetail(msg)
	case taskEventsMsg:
		return m, m.applyTaskEvents(msg)
	case taskCommandMsg:
		return m, m.applyTaskCommand(msg)
	case taskArtifactMsg:
		m.applyTaskArtifact(msg)
	case boardBillingMsg:
		m.applyBoardBilling(msg)
	case taskPollMsg:
		return m.pollTasks(msg)
	case chatMsg:
		return m.applyChatMsgWithScrollPreserve(msg)
	case chatQuestionMsg:
		return m.applyChatQuestionMsg(msg)
	case chatGoalBoardSyncMsg:
		return m.applyGoalBoardSyncMsg(msg)
	case chatGoalQuestionApplyMsg:
		return m.applyChatGoalQuestionApplyMsg(msg)
	case chatGoalQuestionResumeMsg:
		return m.applyChatGoalQuestionResumeMsg(msg)
	case goalPlanMsg:
		return m.applyGoalPlanMsg(msg)
	case goalStartMsg:
		return m.applyGoalStartMsg(msg)
	case goalTaskPollMsg:
		return m.applyGoalTaskPollMsg(msg)
	case goalPermRespondMsg:
		return m.applyGoalPermRespondMsg(msg)
	case goalControlMsg:
		return m.applyGoalControlMsg(msg)
	case goalControlReconcileMsg:
		return m.applyGoalControlReconcileMsg(msg)
	case chatMenuMsg:
		m.applyChatMenu(msg)
	case boardPlanBudgetMsg:
		m.handleBoardPlanBudget(msg)
		return m, nil
	case boardConversationMsg:
		return m, m.applyBoardConversation(msg)
	case boardPlanTurnMsg:
		return m, m.handleBoardPlanTurn(msg)
	case boardPlanResumeMsg:
		return m, m.handleBoardPlanResume(msg)
	case boardLoadMsg:
		return m, m.applyBoardLoad(msg)
	case boardActivityMsg:
		m.applyBoardActivity(msg)
	case boardApplyMsg:
		return m, m.applyBoardApply(msg)
	case pwPreviewMsg:
		return m.applyPWPreviewMsg(msg)
	case pwBoardSyncMsg:
		return m.applyPWBoardSyncMsg(msg)
	case pwStartMsg:
		return m.applyPWStartMsg(msg)
	case pwApplyMsg:
		return m.applyPWApplyMsg(msg)
	case pwBoardVerifyMsg:
		return m.applyPWBoardVerifyMsg(msg)
	case pwPollMsg:
		return m.handlePWPollMsg(msg)
	case interactionGetMsg, interactionPollMsg, interactionGrantMsg, interactionRevokeMsg, interactionProposeMsg,
		interactionDecisionMsg, interactionStopMsg, interactionReconcileMsg, interactionEvidenceMsg:
		return m.handleInteractionMsg(msg)
	case presalesStatusMsg, presalesCurrentMsg, presalesPreflightMsg,
		presalesPublishMsg, presalesSelectMsg, presalesRevokeMsg:
		return m.handlePresalesMsg(msg)
	case budgetMsg:
		return m.applyBudgetMsg(msg)
	case budgetQuoteMsg:
		m.applyBudgetQuote(msg)
	case taskBudgetGetMsg:
		return m.applyTaskBudgetGetMsg(msg)
	case taskBudgetResolveMsg:
		return m.applyTaskBudgetResolveMsg(msg)
	case taskBudgetPrefsMsg:
		return m.applyTaskBudgetPrefsMsg(msg)
	case taskSteerPreviewMsg:
		return m.applyTaskSteerPreviewMsg(msg)
	case taskSteerWriteMsg:
		return m.applyTaskSteerWriteMsg(msg)
	case taskSteerReconcileMsg:
		return m.applyTaskSteerReconcileMsg(msg)
	case taskSteerReviewLoadMsg:
		return m.applyTaskSteerReviewLoadMsg(msg)
	case taskSteerReviewDiffMsg:
		return m.applyTaskSteerReviewDiffMsg(msg)
	case taskSteerReviewWriteMsg:
		return m.applyTaskSteerReviewWriteMsg(msg)
	case taskSteerReviewReconcileMsg:
		return m.applyTaskSteerReviewReconcileMsg(msg)
	case tea.KeyPressMsg:
		return m.handleKey(msg)
	case tea.MouseWheelMsg:
		if !m.taskBudget.alertOpen && m.review.open {
			return m.handleTaskSteerReviewWheel(msg.Mouse().Button == tea.MouseWheelUp)
		}
		if !m.taskBudget.alertOpen && m.steer.open {
			return m.handleTaskSteerWheel(msg.Mouse().Button == tea.MouseWheelUp)
		}
		if m.mode == modeChat {
			if handled, next, cmd := m.handleChatQuestionWheel(msg); handled {
				return next, cmd
			}
		}
		return m.handleMouseWheel(msg)
	case tea.MouseClickMsg:
		if !m.taskBudget.alertOpen && (m.review.open || m.steer.open) {
			return m, nil
		}
		if m.mode == modeChat {
			if handled, next, cmd := m.handleChatQuestionClick(msg); handled {
				return next, cmd
			}
		}
		return m.handleMouseClick(msg)
	case tea.PasteMsg:
		if m.taskBudget.alertOpen {
			return m, nil // 受管任务预算弹窗期间粘贴绝不能自动确认或改动底层草稿
		}
		if m.review.open {
			return m, m.handleTaskSteerReviewPaste(msg)
		}
		if m.steer.open {
			return m, m.handleTaskSteerPaste(msg)
		}
		if m.mode == modeChat {
			if m.chat.approval != nil || m.chat.goal.permModal != nil || m.chat.help {
				return m, nil // 报价、审批或帮助弹窗期间草稿冻结：粘贴既不能确认，也不能改动待确认的文本
			}
			if handled, cmd := m.handleChatQuestionPaste(msg); handled {
				return m, cmd
			}
			if m.chatUI.focus {
				m.exitChatOutputFocus()
			}
			if msg.Content != "" {
				m.chat.goal.draftPasted = true
			}
			var cmd tea.Cmd
			m.chat.input, cmd = m.chat.input.Update(msg)
			if syncCmd := m.syncChatMenu(); syncCmd != nil {
				return m, tea.Batch(cmd, syncCmd)
			}
			return m, cmd
		}
		if m.mode == modeBudget {
			return m, m.handleBudgetPaste(msg)
		}
		if m.mode == modeBoard {
			return m, m.handleBoardPaste(msg)
		}
		if m.mode == modePresalesWorkflow {
			return m, m.handlePresalesWorkflowPaste(msg)
		}
	}
	return m, nil
}

func (m *model) showReport(rep *reportState) {
	m.report, m.reportIndex, m.refIndex, m.reportOffset, m.mode = rep, 0, 0, 0, modeReport
	m.ensureReportVisible()
	m.status = "诊断完成，Enter 跳回证据，Esc 返回时间线"
}

func (m *model) applyOpened(msg openedMsg) (tea.Model, tea.Cmd) {
	if msg.gen != m.openGen {
		// 迟到的打开回执：取得的快照句柄无人持有，必须释放。
		if msg.err == nil && msg.out.SnapshotRef != "" {
			return m, m.releaseCmd(msg.out.SnapshotRef)
		}
		return m, nil
	}
	m.loading = false
	if msg.err != nil {
		m.err, m.mode = msg.err, modePicker
		if m.snap != nil {
			m.mode, m.sourceRef = modeTimeline, m.snap.source.SourceRef
		}
		m.picker.input.SetValue("")
		m.picker.input.Focus()
		m.status = "打开失败，可重新选择来源"
		return m, textinput.Blink
	}
	old := ""
	if m.snap != nil {
		old = m.snap.ref
	}
	m.snap = &snapshotState{
		ref: msg.out.SnapshotRef, digest: msg.out.ContentDigest, lineKind: msg.out.LineKind,
		bytes: msg.out.Bytes, lines: msg.out.Lines, turns: msg.out.TurnNumbers, source: msg.out.Source,
		gaps: msg.out.Gaps, gapCount: max(msg.out.GapCount, len(msg.out.Gaps)), gapsPartial: msg.out.GapsPartial,
	}
	m.entries, m.cursor, m.offset, m.selected = nil, 0, 0, ""
	m.expanded, m.report, m.plan = map[string]bool{}, nil, nil
	m.ev, m.evKey, m.evErr = nil, "", ""
	m.turnFilter, m.filter, m.nextCursor, m.complete, m.mode = 0, "", "", false, modeTimeline
	m.filterInput.SetValue("")
	m.status = fmt.Sprintf("已打开 %s：%d 行", SafeText(msg.out.Source.Label), msg.out.Lines)
	// 替换打开成功后才释放旧快照；失败时旧快照保持不变。
	if old != "" && old != m.snap.ref {
		return m, tea.Batch(m.startTimeline(false, 0), m.releaseCmd(old))
	}
	return m, m.startTimeline(false, 0)
}

func (m *model) applyPage(msg pageMsg) (tea.Model, tea.Cmd) {
	if msg.gen != m.tlGen || m.snap == nil || msg.snapshot != m.snap.ref {
		return m, nil
	}
	m.loading, m.loadingPage = false, false
	if msg.err != nil {
		m.err, m.status = msg.err, "时间线读取失败"
		return m, nil
	}
	if msg.appendTo {
		m.entries = append(m.entries, msg.out.Page.Entries...)
	} else {
		m.entries, m.cursor, m.offset, m.selected = msg.out.Page.Entries, 0, 0, ""
	}
	m.nextCursor, m.complete = msg.out.Page.NextCursor, msg.out.Page.Complete
	m.partial, m.gapsCount = msg.out.SourcePartial, msg.out.SourceGapsCount
	if msg.anchor > 0 {
		idx := m.indexOfLine(msg.anchor)
		if idx < 0 && msg.out.SelectedRef != nil {
			idx = m.indexOfLine(msg.out.SelectedRef.Line)
		}
		if idx < 0 {
			m.status = fmt.Sprintf("未在时间线找到第 %d 行的证据，无法跳转", msg.anchor)
			return m, nil
		}
		m.selectIndexQuiet(idx)
		m.status = fmt.Sprintf("已跳到第 %d 行", msg.anchor)
		return m, nil
	}
	if idx := m.indexOfKey(m.selected); idx >= 0 {
		m.cursor = idx
	} else if len(m.entries) > 0 {
		m.cursor = clampInt(m.cursor, 0, len(m.entries)-1)
		m.selected = m.keyAt(m.cursor)
	}
	if m.turnFilter > 0 {
		m.status = fmt.Sprintf("回合筛选：第 %d 回合 · 已载入 %d 条记录", m.turnFilter, len(m.entries))
	} else {
		m.status = fmt.Sprintf("已读取 %d 行 · 已显示全部回合 · 已载入 %d 条记录", m.snap.lines, len(m.entries))
	}
	if m.filter != "" {
		m.status += " · 关键词 " + lineText(m.filter)
	}
	m.ensureCursorVisible()
	return m, m.selectIndex(m.cursor)
}

func (m *model) applyEvidence(msg evidenceMsg) {
	if msg.gen != m.evGen || msg.key != m.evKey {
		return
	}
	if msg.err != nil {
		m.ev, m.evErr = nil, msg.err.Error()
	} else {
		out := msg.out
		m.ev, m.evErr = &out, ""
	}
	m.refreshEvidence()
}

func scrollViewport(vp *viewport.Model, key string, allowJK bool) bool {
	switch key {
	case "up":
		vp.ScrollUp(1)
	case "down":
		vp.ScrollDown(1)
	case "k":
		if !allowJK {
			return false
		}
		vp.ScrollUp(1)
	case "j":
		if !allowJK {
			return false
		}
		vp.ScrollDown(1)
	case "pgup":
		vp.PageUp()
	case "pgdown":
		vp.PageDown()
	default:
		return false
	}
	return true
}

func (m *model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.taskBudget.alertOpen {
		return m.handleTaskBudgetAlertKey(msg)
	}
	if m.review.open {
		return m.handleTaskSteerReviewKey(msg)
	}
	if m.steer.open {
		return m.handleTaskSteerKey(msg)
	}
	key := msg.String()
	switch m.mode {
	case modeChat:
		if handled, next, cmd := m.handleChatQuestionModeKey(msg); handled {
			return next, cmd
		}
		return m.handleChatModeKey(msg)
	case modeTasks:
		return m.handleTaskKey(msg)
	case modeBoard:
		return m.handleBoardKey(msg)
	case modeBudget:
		return m.handleBudgetModeKey(msg)
	case modePresalesWorkflow:
		return m.handlePresalesWorkflowKey(msg)
	case modePicker:
		return m.handlePickerKey(msg)
	case modeReader:
		return m.handleReaderKey(key)
	case modeConfirm:
		if key == "y" {
			if !m.confirmFullyVisible() {
				m.status = "窗口过小，无法完整显示全部待发送行号；请放大终端后再按 y 确认"
				return m, nil
			}
			m.mode = modeTimeline
			return m, m.startSubmit()
		}
		if key == "esc" || key == "n" {
			m.mode, m.plan = modeTimeline, nil
			m.cancelDiag()
			m.status = "已取消语义分析，未发送任何内容"
		}
		return m, nil
	}
	if m.filterActive {
		switch key {
		case "enter":
			m.filterActive = false
			m.filterInput.Blur()
			return m, nil
		case "esc":
			m.filterActive, m.filter = false, ""
			m.filterInput.Blur()
			m.filterInput.SetValue("")
			return m, m.startTimeline(false, 0)
		}
		var cmd tea.Cmd
		m.filterInput, cmd = m.filterInput.Update(msg)
		m.filter = m.filterInput.Value()
		return m, tea.Batch(cmd, m.startTimeline(false, 0))
	}
	switch key {
	case "ctrl+c", "q":
		return m, m.quit()
	case "s", "o":
		return m, m.openPicker()
	case "r":
		if m.sourceRef == "" {
			m.status = "尚未指定来源"
			return m, nil
		}
		return m, m.startOpen(m.sourceRef)
	case "/":
		m.filterActive = true
		m.filterInput.Focus()
		return m, textinput.Blink
	case "t":
		m.cycleTurn()
		return m, m.startTimeline(false, 0)
	case "0":
		m.turnFilter = 0
		return m, m.startTimeline(false, 0)
	case "n":
		if m.complete || m.nextCursor == "" {
			m.status = "没有下一页"
			return m, nil
		}
		return m, m.startTimeline(true, 0)
	case "d":
		return m, m.startLocal(m.scopeTurn())
	case "D":
		return m, m.startLocal(0)
	case "a":
		return m, m.startPrepare(m.scopeTurn())
	case "tab":
		m.focus = 1 - m.focus
		return m, nil
	case "esc":
		if m.mode == modeReport {
			m.mode, m.status = modeTimeline, "已返回时间线"
		}
		return m, nil
	}
	if m.mode == modeReport {
		return m.handleReportKey(key)
	}
	return m.handleTimelineKey(key)
}

func (m *model) handleTimelineKey(key string) (tea.Model, tea.Cmd) {
	if m.focus == focusEvidence && scrollViewport(&m.evidence, key, true) {
		return m, nil
	}
	switch key {
	case "up", "k":
		return m, m.moveCursor(-1)
	case "down", "j":
		return m, m.moveCursor(1)
	case "pgup":
		return m, m.moveCursor(-m.listHeight())
	case "pgdown":
		return m, m.moveCursor(m.listHeight())
	case "enter":
		if entry, ok := m.currentEntry(); ok {
			k := entryKey(entry)
			m.expanded[k] = !m.expanded[k]
			m.ensureCursorVisible()
		}
	case "[", "]":
		return m, m.rotateRelated(key == "]")
	}
	return m, nil
}

func (m *model) handleReportKey(key string) (tea.Model, tea.Cmd) {
	if m.report == nil || len(m.report.findings) == 0 {
		return m, nil
	}
	switch key {
	case "up", "k", "down", "j":
		m.reportIndex = clampInt(m.reportIndex+stepDir(key == "up" || key == "k"), 0, len(m.report.findings)-1)
		m.refIndex = 0
		m.ensureReportVisible()
	case "[", "]", "enter":
		refs := m.report.findings[m.reportIndex].Refs
		if len(refs) == 0 {
			m.status = "该结论没有可跳转的出处"
			return m, nil
		}
		if key == "enter" {
			return m, m.jumpToRef(refs[m.refIndex])
		}
		m.refIndex = (m.refIndex + stepDir(key == "[") + len(refs)) % len(refs)
		m.ensureReportVisible()
	}
	return m, nil
}

// quit 取消全部在途请求，并只释放自己持有的快照，不触碰共享后台。
func (m *model) quit() tea.Cmd {
	m.closing = true
	m.openGen++
	m.tlGen++
	m.evGen++
	m.diagGen++
	m.picker.gen++
	refs := m.leases.stop()
	m.cancelAll()
	client := m.client
	return func() tea.Msg { releaseSnapshots(client, refs); return tea.Quit() }
}

func (m *model) currentEntry() (uiprotocol.Entry, bool) { return atVal(m.entries, m.cursor) }

// selectIndex 移动游标并返回证据请求命令；调用方必须把它传回。
func (m *model) selectIndex(index int) tea.Cmd {
	if len(m.entries) == 0 {
		return nil
	}
	m.selectIndexQuiet(index)
	if entry, ok := m.currentEntry(); ok {
		return m.startEvidence(entry.Ref)
	}
	return nil
}

// selectIndexQuiet 只改游标与选中项，不发证据请求（跨页跳转已单独取过证据）。
func (m *model) selectIndexQuiet(index int) {
	m.cursor = clampInt(index, 0, len(m.entries)-1)
	m.selected, m.refIndex = m.keyAt(m.cursor), 0
	m.ensureCursorVisible()
	m.refreshEvidence()
}

func (m *model) moveCursor(delta int) tea.Cmd {
	if len(m.entries) == 0 {
		return nil
	}
	return m.selectIndex(m.cursor + delta)
}

func (m *model) rotateRelated(forward bool) tea.Cmd {
	entry, ok := m.currentEntry()
	if !ok || len(entry.Related) == 0 {
		m.status = "该事件没有关联记录可轮换"
		return nil
	}
	m.refIndex = (m.refIndex + stepDir(!forward) + len(entry.Related)) % len(entry.Related)
	return m.jumpToRef(entry.Related[m.refIndex].Ref)
}

// jumpToRef 先取精确证据，再让后台按 anchor_line 定位包含该行的时间线页。
func (m *model) jumpToRef(ref uiprotocol.Ref) tea.Cmd {
	if m.snap == nil {
		m.status = "尚未打开会话"
		return nil
	}
	m.turnFilter, m.filter, m.mode = 0, "", modeTimeline
	m.filterInput.SetValue("")
	m.status = fmt.Sprintf("正在定位第 %d 行", ref.Line)
	return tea.Batch(m.startEvidence(ref), m.startTimeline(false, ref.Line))
}

func (m *model) indexOfKey(key string) int {
	if key == "" {
		return -1
	}
	return slices.IndexFunc(m.entries, func(e uiprotocol.Entry) bool { return entryKey(e) == key })
}

func (m *model) indexOfLine(line int) int {
	return slices.IndexFunc(m.entries, func(e uiprotocol.Entry) bool { return e.Ref.Line == line })
}

func (m *model) keyAt(index int) string {
	if entry, ok := atVal(m.entries, index); ok {
		return entryKey(entry)
	}
	return ""
}

func entryKey(entry uiprotocol.Entry) string {
	if entry.EntryID != "" {
		return entry.EntryID
	}
	return fmt.Sprintf("%d|%s|%s|%s", entry.Ref.Line, entry.Ref.CallID, entry.Kind, entry.Name)
}

func refKey(ref uiprotocol.Ref) string {
	return fmt.Sprintf("%d|%d|%s|%t", ref.Line, ref.Turn, ref.CallID, ref.CallIDRedacted)
}

func (m *model) cycleTurn() {
	turns := m.turns()
	if len(turns) == 0 {
		m.status = "没有可筛选的回合"
		return
	}
	if m.turnFilter == 0 {
		m.turnFilter = turns[0]
		return
	}
	if idx := slices.Index(turns, m.turnFilter); idx >= 0 && idx+1 < len(turns) {
		m.turnFilter = turns[idx+1]
		return
	}
	m.turnFilter = 0
}

func (m *model) turns() []int {
	if m.snap == nil {
		return nil
	}
	return m.snap.turns
}

func (m *model) scopeTurn() int {
	if m.turnFilter > 0 {
		return m.turnFilter
	}
	if entry, ok := m.currentEntry(); ok {
		return entry.Ref.Turn
	}
	return 0
}

func (m *model) turnLabel() string {
	if m.turnFilter == 0 {
		return "全部"
	}
	return fmt.Sprintf("第 %d 回合", m.turnFilter)
}

func (m *model) wide() bool { return m.width >= 100 }

func (m *model) timelineWidth() int {
	if m.wide() {
		return max(m.width*45/100, 34)
	}
	return m.width - 2
}

func (m *model) listHeight() int { return max(m.height-4, 3) }

func (m *model) layout() {
	m.width, m.height = max(m.width, 20), max(m.height, 8)
	evidenceWidth := m.width - 2
	if m.wide() {
		evidenceWidth = m.width - m.timelineWidth() - 3
	}
	m.evidence.SetWidth(max(evidenceWidth, 10))
	m.evidence.SetHeight(m.listHeight())
	m.layoutReader()
	m.refreshEvidence()
	m.ensureCursorVisible()
	m.ensureReportVisible()
	m.ensureChatScrollBounds()
}

// refreshEvidence 只重排当前已取得的正文，不重复请求，也不清零滚动位置之外的状态。
func (m *model) refreshEvidence() { m.evidence.SetContent(m.evidenceText()) }

func (m *model) ensureCursorVisible() {
	rows := m.rows()
	start, end := -1, -1
	for i, r := range rows {
		if r.entry == m.cursor {
			if start < 0 {
				start = i
			}
			end = i
		}
	}
	m.offset = visibleOffset(m.offset, start, end, m.listHeight(), len(rows))
}

// visibleOffset 让选中区间 [start, end] 落在可见窗口内，再按总行数夹取滚动位置。
func visibleOffset(offset, start, end, avail, total int) int {
	if start < 0 {
		return 0
	}
	if start < offset {
		offset = start
	}
	if end >= offset+avail {
		offset = end - avail + 1
	}
	return clampInt(offset, 0, max(total-avail, 0))
}

func clampInt(value, low, high int) int {
	return min(max(value, low), max(low, high))
}
