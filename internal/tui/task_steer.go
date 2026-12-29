package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const taskSteerRPCTimeout = 30 * time.Second

type taskSteerOrigin int

const (
	taskSteerOriginNone taskSteerOrigin = iota
	taskSteerOriginChat
	taskSteerOriginTaskDetail
	taskSteerOriginBoard
)

type taskSteerStep int

const (
	taskSteerStepEdit taskSteerStep = iota
	taskSteerStepConfirm
	taskSteerStepCancelConfirm
	taskSteerStepUncertain
)

type taskSteerFocus int

const (
	steerFocusAddition taskSteerFocus = iota
	steerFocusAssertions
	steerFocusProfile
	steerFocusApplyMode
)

type taskSteerWriteKind string

const (
	steerWriteConfirm taskSteerWriteKind = "confirm"
	steerWriteEdit    taskSteerWriteKind = "edit"
	steerWriteCancel  taskSteerWriteKind = "cancel"
)

type taskSteerNaturalKind int

const (
	taskSteerNaturalNone taskSteerNaturalKind = iota
	taskSteerNaturalAdd
	taskSteerNaturalModel
	taskSteerNaturalEdit
	taskSteerNaturalCancel
)

// taskSteerFormHandoff 冻结运行中调整从目标追加表单接手的同来源原稿。
// 提交成功或只读核实成功后，仅当表单仍绑定同一目标且追加草稿未被继续编辑时，
// 才消费原稿并退出旧表单；取消、失败、未知结果一律保留原稿，不盲目重发。
type taskSteerFormHandoff struct {
	active bool
	goalID string
	draft  string
}

// taskSteerBinding 冻结运行中调整所绑定的真实目标、任务、运行、实例、工作区与原始输入。
type taskSteerBinding struct {
	origin       taskSteerOrigin
	client       caller
	instanceID   string
	workspaceID  string
	workspaceRef string
	goalID       string
	taskID       string
	runID        string
	revision     uint64
	stage        string

	convGen     int
	convRef     string
	goalRunGen  int
	boardGen    int
	taskGen     int
	boardScreen boardScreen

	restoreChatDraft   bool
	originalChatDraft  string
	restoreTaskInput   bool
	originalTaskInput  string
	chatQueueCandidate bool
	formHandoff        taskSteerFormHandoff
}

// taskSteerPendingCmd 冻结一次即将提交或待核对的写命令；同一命令编号绝不改写参数或盲目重派。
type taskSteerPendingCmd struct {
	kind             taskSteerWriteKind
	commandID        string
	expectedRevision uint64
	expectedRun      string
	steerID          string
	baseEditCount    int
	applyMode        string
	addition         string
	assertions       []uiprotocol.TaskSteerAssertion
	assertionDigest  string
	profileRef       string
	args             any
}

// taskSteerState 管理终端主对话、看板与任务详情共用的运行中补充要求与调整模型交互状态。
type taskSteerState struct {
	open    bool
	step    taskSteerStep
	binding taskSteerBinding

	focus           taskSteerFocus
	addition        chatInput
	assertions      steerAssertionEditor
	profileIdx      int
	selectedProfRef string
	applyMode       string
	editPending     bool
	initialProfHint string
	inlineAssertErr string
	previewDirty    bool
	openCancelAfter bool

	previewGen     int
	previewCancel  context.CancelFunc
	previewLoading bool
	previewErr     string
	preview        *uiprotocol.TasksSteerPreviewOut

	writeGen    int
	writeCancel context.CancelFunc
	submitting  bool
	waitStopped bool
	uncertain   bool
	writeErr    string
	pendingCmd  *taskSteerPendingCmd

	reconcileGen    int
	reconcileCancel context.CancelFunc
	reconciling     bool

	scroll int
	notice string
}

type taskSteerPreviewMsg struct {
	gen         int
	binding     taskSteerBinding
	sentSteerID string
	out         uiprotocol.TasksSteerPreviewOut
	err         error
}

type taskSteerWriteMsg struct {
	gen       int
	binding   taskSteerBinding
	kind      taskSteerWriteKind
	commandID string
	out       uiprotocol.TaskDetailOut
	err       error
}

type taskSteerReconcileMsg struct {
	gen     int
	binding taskSteerBinding
	out     uiprotocol.TaskDetailOut
	err     error
}

func newTaskSteerState() taskSteerState {
	in := newChatInput()
	in.Placeholder = "输入补充要求（可留空仅调整模型；Ctrl+J 换行；Ctrl+A 可附声明式验收断言）"
	in.MaxHeight = 3
	return taskSteerState{
		addition:   in,
		assertions: newSteerAssertionEditor(),
		applyMode:  uiprotocol.TaskSteerApplySafePoint,
	}
}

func cloneTaskSteerDiff(src uiprotocol.TaskSteerDiffOut) uiprotocol.TaskSteerDiffOut {
	cp := src
	cp.Acceptance = cloneTaskSteerAcceptance(src.Acceptance)
	cp.AllowedPaths = append([]string(nil), src.AllowedPaths...)
	return cp
}

func cloneTaskSteerRecord(src *uiprotocol.TaskSteerRecordOut) *uiprotocol.TaskSteerRecordOut {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Diff = cloneTaskSteerDiff(src.Diff)
	return &cp
}

func cloneTaskSteerState(src *uiprotocol.TaskSteerStateOut) *uiprotocol.TaskSteerStateOut {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Acceptance = cloneTaskSteerAcceptancePtr(src.Acceptance)
	cp.Pending = cloneTaskSteerRecord(src.Pending)
	cp.LastApplied = cloneTaskSteerRecord(src.LastApplied)
	if len(src.History) > 0 {
		cp.History = make([]uiprotocol.TaskSteerRecordOut, len(src.History))
		for i := range src.History {
			cp.History[i] = *cloneTaskSteerRecord(&src.History[i])
		}
	}
	if len(src.PriorEvidence) > 0 {
		cp.PriorEvidence = make([]uiprotocol.TaskSteerEvidenceOut, len(src.PriorEvidence))
		for i, ev := range src.PriorEvidence {
			evCp := ev
			evCp.ChangedPaths = append([]string(nil), ev.ChangedPaths...)
			cp.PriorEvidence[i] = evCp
		}
	}
	return &cp
}

func cloneTaskSteerPreview(src uiprotocol.TasksSteerPreviewOut) *uiprotocol.TasksSteerPreviewOut {
	cp := src
	cp.Diff = cloneTaskSteerDiff(src.Diff)
	cp.Timing.ReplanNodes = append([]string(nil), src.Timing.ReplanNodes...)
	cp.CostImpact.SpentByCurrency = append([]uiprotocol.TaskUsageCurrencyOut(nil), src.CostImpact.SpentByCurrency...)
	cp.CostImpact.UnknownReasons = append([]string(nil), src.CostImpact.UnknownReasons...)
	cp.CostImpact.Notes = append([]string(nil), src.CostImpact.Notes...)
	if src.CostImpact.Pricing != nil {
		p := *src.CostImpact.Pricing
		cp.CostImpact.Pricing = &p
	}
	cp.AvailableProfiles = append([]uiprotocol.TaskSteerProfileOption(nil), src.AvailableProfiles...)
	cp.CurrentPending = cloneTaskSteerRecord(src.CurrentPending)
	cp.LastApplied = cloneTaskSteerRecord(src.LastApplied)
	return &cp
}

// parseTaskSteerNaturalInput 解析自然语言运行中调整意图：
// 支持“补充要求 …”“调整模型 …”“切换模型 …”“修改待生效调整”“撤回待生效调整”等；
// 拒绝否定、疑问、引述与无关普通聊天，且只打开只读预览，绝不直接写入。
func parseTaskSteerNaturalInput(text string) (taskSteerNaturalKind, string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return taskSteerNaturalNone, "", false
	}
	firstRune, _ := utf8.DecodeRuneInString(trimmed)
	if strings.ContainsRune("\"'“”‘’「」『』`", firstRune) {
		return taskSteerNaturalNone, "", false
	}

	// 1. 严格整句管理待生效调整。
	if exact, ok := normalizeStrictExactPhrase(trimmed); ok {
		switch exact {
		case "修改待生效调整", "编辑待生效调整", "查看待生效调整", "查看运行中调整":
			return taskSteerNaturalEdit, "", true
		case "撤回待生效调整", "取消待生效调整":
			return taskSteerNaturalCancel, "", true
		}
	}

	// 2. “补充要求 …” 允许正文本身带多行，但首行不得为疑问句或引述。
	firstLine, _, hasNewline := strings.Cut(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	firstLineTrim := strings.TrimSpace(firstLine)
	if strings.HasSuffix(firstLineTrim, "?") || strings.HasSuffix(firstLineTrim, "？") {
		return taskSteerNaturalNone, "", false
	}
	if strings.HasPrefix(trimmed, "补充要求") {
		rest := trimmed[len("补充要求"):]
		if rest == "" {
			return taskSteerNaturalAdd, "", true
		}
		if exact, ok := normalizeStrictExactPhrase(trimmed); ok && exact == "补充要求" {
			return taskSteerNaturalAdd, "", true
		}
		sep, sepSize := utf8.DecodeRuneInString(rest)
		if isSteerNaturalSep(sep) {
			body := strings.TrimSpace(rest[sepSize:])
			if body == "" {
				return taskSteerNaturalAdd, "", true
			}
			if strings.HasSuffix(body, "?") || strings.HasSuffix(body, "？") {
				return taskSteerNaturalNone, "", false
			}
			return taskSteerNaturalAdd, body, true
		}
		return taskSteerNaturalNone, "", false
	}

	// 3. “调整模型 …” / “切换模型 …” 仅接受单行，拒绝疑问/引述。
	if hasNewline || strings.ContainsAny(trimmed, "\r\n?？\"'“”‘’「」『』`") {
		return taskSteerNaturalNone, "", false
	}
	for _, prefix := range []string{"调整模型", "切换模型"} {
		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		rest := trimmed[len(prefix):]
		if rest == "" {
			return taskSteerNaturalModel, "", true
		}
		if exact, ok := normalizeStrictExactPhrase(trimmed); ok && exact == prefix {
			return taskSteerNaturalModel, "", true
		}
		sep, sepSize := utf8.DecodeRuneInString(rest)
		if !isSteerNaturalSep(sep) {
			return taskSteerNaturalNone, "", false
		}
		hint := trimSteerHintTail(strings.TrimSpace(rest[sepSize:]))
		return taskSteerNaturalModel, hint, true
	}

	return taskSteerNaturalNone, "", false
}

func isSteerNaturalSep(r rune) bool {
	switch r {
	case ' ', '\t', '\u3000', ':', '：', '\n', '\r':
		return true
	default:
		return false
	}
}

func trimSteerHintTail(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		switch r {
		case '。', '！', '!':
			s = strings.TrimSpace(s[:len(s)-size])
		default:
			return s
		}
	}
	return s
}

func isTaskSteerableStage(stage string) bool {
	stage = strings.TrimSpace(stage)
	if stage == "" || isGoalTaskTerminal(stage) {
		return false
	}
	return true
}

func (m *model) taskSteerBlocksQueue() bool {
	s := &m.steer
	return s.open || s.submitting || s.uncertain || s.reconciling
}

func (m *model) cancelTaskSteer() {
	s := &m.steer
	cancelSlot(&s.previewCancel)
	s.previewGen++
	s.previewLoading = false
	cancelSlot(&s.writeCancel)
	s.writeGen++
	s.submitting = false
	cancelSlot(&s.reconcileCancel)
	s.reconcileGen++
	s.reconciling = false
}

func (m *model) resetTaskSteer(originFilter taskSteerOrigin) {
	s := &m.steer
	if originFilter != taskSteerOriginNone && s.binding.origin != originFilter {
		return
	}
	m.cancelTaskSteer()
	pGen, wGen, rGen := s.previewGen, s.writeGen, s.reconcileGen
	fresh := newTaskSteerState()
	fresh.previewGen, fresh.writeGen, fresh.reconcileGen = pGen, wGen, rGen
	*s = fresh
}

// taskFormSteerHandoff 检查当前目标追加表单是否就是本次运行中调整的原稿来源。
// 只有工程入口的追加表单、同一目标绑定且草稿非空时才建立交接；其他入口不消费任何表单。
func (m *model) taskFormSteerHandoff(goalID string) taskSteerFormHandoff {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" || m.tasks.screen != taskScreenForm || !m.tasks.projectEntry || !m.tasks.appendEntry {
		return taskSteerFormHandoff{}
	}
	if m.tasks.boardBinding == nil || strings.TrimSpace(m.tasks.boardBinding.goalID) != goalID {
		return taskSteerFormHandoff{}
	}
	draft := strings.TrimSpace(m.tasks.draftGoal)
	if draft == "" {
		return taskSteerFormHandoff{}
	}
	return taskSteerFormHandoff{active: true, goalID: goalID, draft: draft}
}

func (m *model) currentPendingSteer() *uiprotocol.TaskSteerRecordOut {
	s := &m.steer
	if s.preview != nil && s.preview.CurrentPending != nil {
		return s.preview.CurrentPending
	}
	switch s.binding.origin {
	case taskSteerOriginChat:
		if run := m.chat.goal.run; run != nil && run.task != nil && run.task.Steer != nil {
			return run.task.Steer.Pending
		}
	case taskSteerOriginTaskDetail:
		if m.tasks.detail != nil && m.tasks.detail.Steer != nil {
			return m.tasks.detail.Steer.Pending
		}
	}
	return nil
}

// handleChatTaskSteerSubmit 在原对话有活跃/暂停持久任务时拦截自然语言“补充要求 …”“调整模型 …”及待生效调整管理；
// 无持久任务或已终态时返回 false，保持普通对话不受影响。
func (m *model) handleChatTaskSteerSubmit(text string) (bool, tea.Cmd) {
	kind, payload, ok := parseTaskSteerNaturalInput(text)
	if !ok {
		return false, nil
	}
	g := &m.chat.goal
	if g.run == nil || g.run.task == nil || !isTaskSteerableStage(g.run.stage()) {
		return false, nil
	}
	return true, m.openTaskSteerFromChat(kind, payload, true, false)
}

// openTaskSteerShortcutFromChat 处理主对话 Ctrl+T：
// 若输入框有普通文本草稿，提供本目标运行中调整（同时可一键转向顾问下轮咨询），并完整保留原草稿。
func (m *model) openTaskSteerShortcutFromChat() tea.Cmd {
	c := &m.chat
	if c.question.focused || c.question.submitting || c.question.uncertain || c.question.resuming {
		c.notice = "当前有待答问题处理中，请先处理待答后再进行运行中调整。"
		return nil
	}
	raw := c.input.Value()
	trimmed := strings.TrimSpace(raw)
	if kind, payload, ok := parseTaskSteerNaturalInput(raw); ok {
		return m.openTaskSteerFromChat(kind, payload, true, false)
	}
	if trimmed != "" {
		// 非命令普通文本：作为本目标补充要求预填，并支持在调整面板内切回下轮咨询，保留原草稿。
		if _, isGoalCmd := ParseGoalCommand(raw); !isGoalCmd {
			if _, isSel := MatchTaskCommand(raw, len(raw)); !isSel {
				return m.openTaskSteerFromChat(taskSteerNaturalAdd, trimmed, true, true)
			}
		}
	}
	return m.openTaskSteerFromChat(taskSteerNaturalAdd, "", false, false)
}

func (m *model) openTaskSteerFromChat(kind taskSteerNaturalKind, payload string, fromDraft, queueCandidate bool) tea.Cmd {
	c := &m.chat
	g := &c.goal
	run := g.run
	if run == nil || run.taskID() == "" || run.task == nil {
		c.notice = "当前没有运行中或已暂停的持久目标可调整；发起持久目标后可随时按 Ctrl+T 或回复“补充要求 …”/“调整模型 …”。"
		return nil
	}
	if run.convGen != c.convGen || run.convRef != c.ref {
		c.notice = "当前任务不属于当前对话，未打开运行中调整。"
		return nil
	}
	if run.client == nil {
		c.notice = "当前任务缺少执行服务连接，无法打开运行中调整。"
		return nil
	}
	if run.backendChanged {
		c.notice = "目标执行服务实例已变化，禁止对旧实例发起调整；请先核对后台状态。"
		return nil
	}
	if m.review.uncertain && m.review.binding.origin == taskSteerOriginChat {
		return m.openTaskSteerReviewFromChat(fromDraft)
	}
	if taskHasPendingSteerReview(run.task) {
		cmd := m.openTaskSteerReviewFromChat(fromDraft)
		if strings.TrimSpace(payload) != "" && m.review.open {
			m.review.notice = "任务处于待人工复核阶段，请先在此完成补断言复验、人工核准或驳回后再追加调整（原输入已保留）。"
		}
		return cmd
	}
	if isGoalTaskTerminal(run.stage()) {
		c.notice = fmt.Sprintf("任务 %s 已结束（%s），不能再补充要求或调整模型。", goalDisplayID(run.taskID()), goalTaskStageLabel(run.stage()))
		return nil
	}
	if g.control != nil && (g.control.pending || g.control.uncertain) {
		c.notice = fmt.Sprintf("当前任务%s请求正在处理或待核对，控制优先于运行中调整；请等待或按 Ctrl+R 核对原任务。",
			goalControlActionLabel(g.control.action))
		return nil
	}
	if g.permRespond != nil && (g.permRespond.pending || g.permRespond.uncertain) {
		c.notice = "当前有审批决定正在提交或待核对，请等待审批确认后再进行运行中调整。"
		return nil
	}

	binding := taskSteerBinding{
		origin:             taskSteerOriginChat,
		client:             run.client,
		instanceID:         firstNonEmpty(run.caps.InstanceID, run.task.InstanceID),
		workspaceID:        run.workspaceID(),
		workspaceRef:       strings.TrimSpace(run.task.WorkspaceRef),
		goalID:             goalTaskCanonicalGoalID(run, run.task),
		taskID:             run.taskID(),
		runID:              goalTaskActiveRunID(run.task),
		revision:           run.task.Revision,
		stage:              strings.TrimSpace(run.task.Stage),
		convGen:            c.convGen,
		convRef:            c.ref,
		goalRunGen:         run.runGen,
		restoreChatDraft:   fromDraft,
		originalChatDraft:  c.input.Value(),
		chatQueueCandidate: queueCandidate,
	}
	c.help = false
	c.queue.open = false
	m.closeChatMenu("")
	return m.openTaskSteerWithBinding(binding, kind, payload, run.task.Steer)
}

// openTaskSteerFromTaskDetail 在任务详情页（modeTasks/taskScreenDetail）打开运行中调整。
func (m *model) openTaskSteerFromTaskDetail(kind taskSteerNaturalKind, payload string, fromInput bool) tea.Cmd {
	if m.tasks.backendChanged {
		m.status = backendChangedNotice
		return nil
	}
	if m.tasks.pending.busy() {
		m.status = "上一条任务命令仍在提交或待核对（Ctrl+S 核对），请处理后再进行运行中调整。"
		return nil
	}
	detail := m.tasks.detail
	if m.tasks.taskID == "" || detail == nil {
		m.status = "任务详情尚未读取完成，请稍候或按 Ctrl+R 刷新后再调整。"
		return nil
	}
	if m.review.uncertain && m.review.binding.origin == taskSteerOriginTaskDetail {
		return m.openTaskSteerReviewFromTaskDetail(fromInput)
	}
	if taskHasPendingSteerReview(detail) {
		cmd := m.openTaskSteerReviewFromTaskDetail(fromInput)
		if strings.TrimSpace(payload) != "" && m.review.open {
			m.review.notice = "任务处于待人工复核阶段，请先在此完成补断言复验、人工核准或驳回后再追加调整。"
		}
		return cmd
	}
	if isGoalTaskTerminal(detail.Stage) {
		m.status = fmt.Sprintf("任务 %s 已结束（%s），不能再补充要求或调整模型。", goalDisplayID(detail.TaskID), goalTaskStageLabel(detail.Stage))
		return nil
	}
	client, _, instID, wsID, boundGen := m.boardBackend()
	if client == nil {
		m.status = "缺少后台执行服务连接，无法打开运行中调整。"
		return nil
	}
	goalID := ""
	if detail.CodingSOP != nil {
		goalID = strings.TrimSpace(detail.CodingSOP.GoalID)
	}
	if goalID == "" && m.tasks.boardBinding != nil {
		goalID = strings.TrimSpace(m.tasks.boardBinding.goalID)
	}
	binding := taskSteerBinding{
		origin:            taskSteerOriginTaskDetail,
		client:            client,
		instanceID:        firstNonEmpty(instID, detail.InstanceID),
		workspaceID:       wsID,
		workspaceRef:      strings.TrimSpace(detail.WorkspaceRef),
		goalID:            goalID,
		taskID:            detail.TaskID,
		runID:             goalTaskActiveRunID(detail),
		revision:          detail.Revision,
		stage:             strings.TrimSpace(detail.Stage),
		boardGen:          boundGen,
		taskGen:           m.tasks.gen,
		restoreTaskInput:  fromInput,
		originalTaskInput: m.tasks.input.Value(),
	}
	if m.mode == modeChat {
		binding.restoreChatDraft = true
		binding.originalChatDraft = m.chat.input.Value()
	}
	return m.openTaskSteerWithBinding(binding, kind, payload, detail.Steer)
}

// openTaskSteerForBoardGoal 从对话或任务入口把指定看板目标的运行中/待批任务交给现有运行中调整面板。
// 只预填追加内容并加载只读差异预览（含生效时机），不直接改写目标正文；用户确认后才真正提交。
func (m *model) openTaskSteerForBoardGoal(g uiprotocol.BoardGoal, payload string) tea.Cmd {
	fail := func(msg string) tea.Cmd {
		m.status = msg
		if m.mode == modeChat {
			m.chat.notice = msg
		}
		return nil
	}
	taskID := m.boardGoalTaskID(g)
	if taskID == "" {
		return fail("目标 " + SafeText(g.ID) + " 没有可调整的关联编码任务；请先核对看板归属")
	}
	if !m.boardCaps().Tasks.ExecutionAvailable {
		return fail(m.taskUnavailableNotice("运行中调整"))
	}
	if m.board.backendChanged {
		return fail("后台实例已变化，请退出后重新连接目标后台。")
	}
	client, _, instID, wsID, boundGen := m.boardBackend()
	if client == nil {
		return fail("缺少后台执行服务连接，无法打开运行中调整。")
	}
	if g.CurrentTask != nil && strings.TrimSpace(g.CurrentTask.Status) == taskStagePendingReview {
		return m.openTaskSteerReviewFromBoard(boardScreenMain, g, taskID)
	}
	binding := taskSteerBinding{
		origin:      taskSteerOriginBoard,
		client:      client,
		instanceID:  instID,
		workspaceID: wsID,
		goalID:      strings.TrimSpace(g.ID),
		taskID:      taskID,
		boardGen:    boundGen,
		boardScreen: boardScreenMain,
	}
	binding.formHandoff = m.taskFormSteerHandoff(g.ID)
	if m.mode == modeChat || m.tasks.returnToChat {
		binding.restoreChatDraft = true
		binding.originalChatDraft = m.chat.input.Value()
	}
	// 从任务面板输入 G/add 进入追加表单时，输入框原命令也是同来源原稿；仅当内容与追加草稿一致时才在成功后清理。
	if goal, ok := ParseGoalCommand(m.tasks.input.Value()); ok && goal.Verb == GoalAdd &&
		strings.TrimSpace(goal.Content) == strings.TrimSpace(m.tasks.draftGoal) {
		binding.restoreTaskInput = true
		binding.originalTaskInput = m.tasks.input.Value()
	}
	return m.openTaskSteerWithBinding(binding, taskSteerNaturalAdd, payload, nil)
}

// openTaskSteerFromBoard 在 F2 看板选中含关联编码任务的目标时按 Ctrl+T 直接打开运行中调整。
func (m *model) openTaskSteerFromBoard(backTo boardScreen) tea.Cmd {
	g, ok := m.requireBoardGoal("按 Ctrl+T 进行运行中补充要求或调整模型")
	if !ok {
		return nil
	}
	taskID := m.boardGoalTaskID(g)
	if taskID == "" {
		m.board.notice = "当前目标尚无关联的编码任务；绑定编码套件并启动后可按 Ctrl+T 调整。"
		return nil
	}
	if g.CurrentTask != nil && strings.TrimSpace(g.CurrentTask.Status) == taskStagePendingReview {
		return m.openTaskSteerReviewFromBoard(backTo, g, taskID)
	}
	if !m.boardCaps().Tasks.ExecutionAvailable {
		m.board.notice = m.taskUnavailableNotice("运行中调整")
		return nil
	}
	if m.board.backendChanged {
		m.board.notice = "后台实例已变化，请退出后重新连接目标后台。"
		return nil
	}
	client, _, instID, wsID, boundGen := m.boardBackend()
	if client == nil {
		m.board.notice = "缺少后台执行服务连接，无法打开运行中调整。"
		return nil
	}
	binding := taskSteerBinding{
		origin:      taskSteerOriginBoard,
		client:      client,
		instanceID:  instID,
		workspaceID: wsID,
		goalID:      strings.TrimSpace(g.ID),
		taskID:      taskID,
		boardGen:    boundGen,
		boardScreen: backTo,
	}
	return m.openTaskSteerWithBinding(binding, taskSteerNaturalAdd, "", nil)
}

func (m *model) openTaskSteerWithBinding(
	binding taskSteerBinding,
	kind taskSteerNaturalKind,
	payload string,
	knownSteer *uiprotocol.TaskSteerStateOut,
) tea.Cmd {
	s := &m.steer
	// 若同一任务仍有未核对的调整写回执，直接回到待核对页，禁止覆盖或重发。
	if s.uncertain && s.pendingCmd != nil && s.binding.taskID == binding.taskID &&
		(s.binding.instanceID == "" || binding.instanceID == "" || s.binding.instanceID == binding.instanceID) {
		s.open = true
		s.step = taskSteerStepUncertain
		s.scroll = 0
		s.notice = "上次运行中调整提交结果待核对（未自动重发）；请按 Ctrl+R 只读核对原任务最新状态。"
		return nil
	}

	m.cancelTaskSteer()
	s.open = true
	s.step = taskSteerStepEdit
	s.binding = binding
	s.preview = nil
	s.previewErr = ""
	s.writeErr = ""
	s.pendingCmd = nil
	s.uncertain = false
	s.waitStopped = false
	s.scroll = 0
	s.profileIdx = 0
	s.selectedProfRef = ""
	s.applyMode = uiprotocol.TaskSteerApplySafePoint
	s.editPending = knownSteer != nil && knownSteer.Pending != nil
	s.initialProfHint = ""
	s.inlineAssertErr = ""
	s.openCancelAfter = false
	s.previewDirty = false
	s.addition.SetValue("")
	s.assertions.SetItems(nil)

	switch kind {
	case taskSteerNaturalModel:
		s.focus = steerFocusProfile
		s.initialProfHint = strings.TrimSpace(payload)
		s.addition.Blur()
		if knownSteer != nil && knownSteer.Pending != nil {
			s.addition.SetValue(knownSteer.Pending.Diff.Goal.Addition)
			s.assertions.SetItems(knownSteer.Pending.Diff.Acceptance.Assertions)
		}
	case taskSteerNaturalCancel:
		s.focus = steerFocusAddition
		s.addition.Blur()
		s.openCancelAfter = true
		if knownSteer != nil && knownSteer.Pending != nil {
			s.addition.SetValue(knownSteer.Pending.Diff.Goal.Addition)
			s.assertions.SetItems(knownSteer.Pending.Diff.Acceptance.Assertions)
		}
	case taskSteerNaturalEdit:
		s.focus = steerFocusAddition
		s.addition.Focus()
		if knownSteer != nil && knownSteer.Pending != nil {
			s.addition.SetValue(knownSteer.Pending.Diff.Goal.Addition)
			s.assertions.SetItems(knownSteer.Pending.Diff.Acceptance.Assertions)
			if knownSteer.Pending.Diff.Profile.Changed {
				s.selectedProfRef = knownSteer.Pending.Diff.Profile.After.ProfileRef
			}
		}
	default:
		s.focus = steerFocusAddition
		s.addition.Focus()
		if payload != "" {
			cleanAdd, parsedAsserts, assertErr := parseSteerInlineAssertions(payload)
			s.addition.SetValue(cleanAdd)
			s.assertions.SetItems(parsedAsserts)
			s.inlineAssertErr = assertErr
		} else if knownSteer != nil && knownSteer.Pending != nil {
			s.addition.SetValue(knownSteer.Pending.Diff.Goal.Addition)
			s.assertions.SetItems(knownSteer.Pending.Diff.Acceptance.Assertions)
			if knownSteer.Pending.Diff.Profile.Changed {
				s.selectedProfRef = knownSteer.Pending.Diff.Profile.After.ProfileRef
			}
		}
	}

	s.notice = "正在向后台获取只读差异预览、补充验收标准、生效点与预算影响…"
	return m.startTaskSteerPreview(binding.revision == 0)
}

func (m *model) taskSteerBindingMatchesLive(b taskSteerBinding) (bool, string) {
	switch b.origin {
	case taskSteerOriginChat:
		c := &m.chat
		run := c.goal.run
		if b.convGen != c.convGen || b.convRef != c.ref {
			return false, "当前对话已切换"
		}
		if run == nil || run.runGen != b.goalRunGen || run.taskID() != b.taskID {
			return false, "当前目标或任务已切换"
		}
		if run.backendChanged {
			return false, "目标执行服务实例已变化"
		}
		if b.instanceID != "" && run.caps.InstanceID != "" && run.caps.InstanceID != b.instanceID {
			return false, "执行服务实例已变化"
		}
		return true, ""
	case taskSteerOriginTaskDetail:
		if b.boardGen != m.boardBackendGen() {
			return false, "后台实例或工作区已切换"
		}
		if m.tasks.backendChanged {
			return false, "目标执行服务实例已变化"
		}
		if m.tasks.taskID != b.taskID || m.tasks.gen != b.taskGen {
			return false, "当前查看的任务已切换"
		}
		return true, ""
	case taskSteerOriginBoard:
		if b.boardGen != m.boardBackendGen() {
			return false, "后台实例或工作区已切换"
		}
		if m.board.backendChanged {
			return false, "后台实例已变化"
		}
		return true, ""
	default:
		return false, "未绑定有效任务上下文"
	}
}

func (m *model) startTaskSteerPreview(refreshLatest bool) tea.Cmd {
	s := &m.steer
	if !s.open || s.binding.client == nil || s.binding.taskID == "" {
		return nil
	}
	if ok, reason := m.taskSteerBindingMatchesLive(s.binding); !ok {
		s.previewErr = reason
		s.notice = "无法预览：" + reason + "；按 Esc 返回。"
		return nil
	}

	args := uiprotocol.TasksSteerPreviewArgs{
		TaskID:               s.binding.taskID,
		ExpectedWorkspaceID:  s.binding.workspaceID,
		ExpectedWorkspaceRef: s.binding.workspaceRef,
		ExpectedGoalID:       s.binding.goalID,
		Addition:             strings.TrimSpace(s.addition.Value()),
		Assertions:           s.assertions.Items(),
		ProfileRef:           strings.TrimSpace(s.selectedProfRef),
		ApplyMode:            firstNonEmpty(s.applyMode, uiprotocol.TaskSteerApplySafePoint),
	}
	if !refreshLatest {
		args.ExpectedRun = s.binding.runID
		args.ExpectedRevision = s.binding.revision
	}
	if p := m.currentPendingSteer(); p != nil {
		if args.ApplyMode == uiprotocol.TaskSteerApplyReplanDispatch {
			// 派发已有待生效调整时，后台直接取持久化记录，不接受内联改写字段。
			args.SteerID = p.SteerID
			args.Addition = ""
			args.Assertions = nil
			args.ProfileRef = ""
		} else if s.editPending {
			args.SteerID = p.SteerID
		}
	}

	s.previewLoading = true
	s.previewErr = ""
	s.previewDirty = false
	binding := s.binding
	sentSteerID := args.SteerID
	return startSlotRPC(&s.previewCancel, &s.previewGen, taskSteerRPCTimeout, binding.client,
		uiprotocol.FuncTasksSteerPreview, args,
		func(gen int, out uiprotocol.TasksSteerPreviewOut, err error) tea.Msg {
			return taskSteerPreviewMsg{gen: gen, binding: binding, sentSteerID: sentSteerID, out: out, err: err}
		})
}

func (m *model) applyTaskSteerPreviewMsg(msg taskSteerPreviewMsg) (tea.Model, tea.Cmd) {
	s := &m.steer
	if !s.open || msg.gen != s.previewGen || msg.binding.taskID != s.binding.taskID {
		return m, nil
	}
	if ok, _ := m.taskSteerBindingMatchesLive(msg.binding); !ok {
		s.open = false
		m.cancelTaskSteer()
		return m, nil
	}
	s.previewCancel = nil
	s.previewLoading = false

	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			return m, nil
		}
		errText := SafeText(msg.err.Error())
		if code, _, ok := uiErrCode(msg.err); ok {
			switch code {
			case uiprotocol.CodeBackendChanged:
				m.markSteerOriginBackendChanged()
				s.previewErr = "目标执行服务实例已变化，旧实例调整已禁止"
				s.notice = s.previewErr + "；按 Esc 返回。"
				return m, nil
			case uiprotocol.CodeRevisionMismatch:
				// 任务修订在外部前进，自动按最新修订做一次只读刷新（仅当本次带了旧修订时，防循环）。
				if s.binding.revision > 0 {
					s.binding.revision = 0
					s.binding.runID = ""
					s.notice = "任务状态已更新，正在按最新状态重新获取只读预览…"
					return m, m.startTaskSteerPreview(true)
				}
			}
		}
		s.previewErr = errText
		s.notice = "获取只读预览失败：" + errText + "；按 Ctrl+R 重试或 Esc 返回（原输入已保留）。"
		return m, nil
	}

	if reason, bad := validateBackendIdentity(s.binding.instanceID, msg.out.Base.InstanceID, s.binding.workspaceID, nil); bad {
		m.markSteerOriginBackendChanged()
		s.previewErr = reason
		s.notice = reason
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != s.binding.taskID {
		return m, nil
	}

	pv := cloneTaskSteerPreview(msg.out)
	s.preview = pv
	s.previewErr = ""
	if pv.Base.InstanceID != "" && s.binding.instanceID == "" {
		s.binding.instanceID = pv.Base.InstanceID
	}
	if pv.WorkspaceID != "" && s.binding.workspaceID == "" {
		s.binding.workspaceID = pv.WorkspaceID
	}
	if pv.WorkspaceRef != "" {
		s.binding.workspaceRef = pv.WorkspaceRef
	}
	if pv.GoalID != "" && s.binding.goalID == "" {
		s.binding.goalID = pv.GoalID
	}
	s.binding.revision = pv.Revision
	s.binding.stage = strings.TrimSpace(pv.Stage)
	s.binding.runID = firstNonEmpty(strings.TrimSpace(pv.ActiveRun), strings.TrimSpace(pv.LastRun), s.binding.runID)

	if strings.TrimSpace(pv.Stage) == taskStagePendingReview {
		binding := s.binding
		s.open = false
		s.addition.Blur()
		s.assertions.CloseEditor()
		return m, m.openTaskSteerReviewWithBinding(binding, nil)
	}

	// 同步已有待生效调整状态；若首次无编号预览发现了后台已有待生效调整，立即带上该编号重拉编辑预览。
	if pv.CurrentPending != nil {
		s.editPending = true
		if strings.TrimSpace(s.addition.Value()) == "" && len(s.assertions.items) == 0 && s.selectedProfRef == "" && s.initialProfHint == "" {
			s.addition.SetValue(pv.CurrentPending.Diff.Goal.Addition)
			s.assertions.SetItems(pv.CurrentPending.Diff.Acceptance.Assertions)
			if pv.CurrentPending.Diff.Profile.Changed {
				s.selectedProfRef = pv.CurrentPending.Diff.Profile.After.ProfileRef
			}
		}
		if msg.sentSteerID == "" && pv.PriorityAction == "" && !s.openCancelAfter && s.initialProfHint == "" {
			s.syncSteerProfileCursor(pv.AvailableProfiles)
			s.notice = "检测到当前任务已有待生效调整，正在加载编辑预览…"
			return m, m.startTaskSteerPreview(false)
		}
	} else {
		s.editPending = false
	}

	s.syncSteerProfileCursor(pv.AvailableProfiles)

	// 若由“调整模型 <hint>”触发，在拿到后台已登记档位列表后仅从已登记选项中匹配，绝不猜未知模型。
	if hint := s.initialProfHint; hint != "" {
		s.initialProfHint = ""
		return m.applySteerProfileHint(pv, hint)
	}

	// 若由“撤回待生效调整”触发，在核实存在待生效调整后直接进入撤回确认页。
	if s.openCancelAfter {
		s.openCancelAfter = false
		if pv.CurrentPending != nil && pv.CanCancel && pv.PriorityAction == "" {
			m.enterTaskSteerCancelConfirm()
			return m, nil
		}
		if pv.CurrentPending == nil {
			s.notice = "当前任务没有待生效调整可撤回；如需新增补充要求或调整模型可在此编辑。"
		} else {
			s.notice = "当前暂不可撤回待生效调整：" + SafeText(firstNonEmpty(pv.BlockedReason, taskSteerPriorityLabel(pv.PriorityAction), "状态限制"))
		}
		return m, nil
	}

	if s.inlineAssertErr != "" {
		s.notice = s.inlineAssertErr + "；请按 Ctrl+A 添加合法声明式断言，或修正后再确认。"
		return m, nil
	}

	s.notice = m.taskSteerPreviewReadyNotice(pv)
	return m, nil
}

func (m *model) applySteerProfileHint(pv *uiprotocol.TasksSteerPreviewOut, hint string) (tea.Model, tea.Cmd) {
	s := &m.steer
	lower := strings.ToLower(strings.TrimSpace(hint))
	matches := make([]int, 0, 2)
	exactIdx := -1
	for i, opt := range pv.AvailableProfiles {
		if strings.EqualFold(opt.ProfileRef, lower) ||
			(opt.Model != "" && strings.EqualFold(opt.Model, lower)) ||
			(opt.ModelRef != "" && strings.EqualFold(opt.ModelRef, lower)) {
			exactIdx = i
			break
		}
		if matchesNeedle(lower, opt.ProfileRef, opt.ProfileLabel, opt.Model, opt.ModelRef, opt.Agent) {
			matches = append(matches, i)
		}
	}
	chosen := exactIdx
	if chosen < 0 && len(matches) == 1 {
		chosen = matches[0]
	}
	if chosen < 0 {
		s.focus = steerFocusProfile
		s.addition.Blur()
		s.notice = fmt.Sprintf("未在后台已登记档位中唯一匹配“%s”（仅支持后台已登记档位，不猜测未知模型）；请用 ↑↓ 从下方列表选择。", SafeText(hint))
		return m, nil
	}
	opt := pv.AvailableProfiles[chosen]
	s.profileIdx = chosen
	s.focus = steerFocusProfile
	s.addition.Blur()
	if opt.Current {
		s.selectedProfRef = ""
		s.notice = fmt.Sprintf("“%s”正是当前任务已使用的档位；如需切换请用 ↑↓ 选择其他兼容档位。", SafeText(steerProfileDisplayName(opt.TaskSteerProfileSummary)))
		return m, nil
	}
	if !opt.Available || !opt.Compatible {
		reason := firstNonEmpty(opt.IncompatibleReason, opt.UnavailableReason, "与当前任务不兼容或不可用")
		s.notice = fmt.Sprintf("档位 %s 不可切换：%s；请用 ↑↓ 选择其他兼容档位。", SafeText(steerProfileDisplayName(opt.TaskSteerProfileSummary)), SafeText(reason))
		return m, nil
	}
	s.selectedProfRef = opt.ProfileRef
	s.notice = fmt.Sprintf("已匹配已登记档位 %s，正在获取切换后的差异与预算影响预览…", SafeText(steerProfileDisplayName(opt.TaskSteerProfileSummary)))
	return m, m.startTaskSteerPreview(false)
}

func (s *taskSteerState) syncSteerProfileCursor(profiles []uiprotocol.TaskSteerProfileOption) {
	if len(profiles) == 0 {
		s.profileIdx = 0
		return
	}
	if s.selectedProfRef != "" {
		for i, opt := range profiles {
			if opt.ProfileRef == s.selectedProfRef {
				s.profileIdx = i
				return
			}
		}
	}
	for i, opt := range profiles {
		if opt.Current {
			s.profileIdx = i
			return
		}
	}
	s.profileIdx = clampInt(s.profileIdx, 0, len(profiles)-1)
}

func (m *model) taskSteerPreviewReadyNotice(pv *uiprotocol.TasksSteerPreviewOut) string {
	if pv == nil {
		return ""
	}
	if pv.PriorityAction != "" {
		return "当前受控状态优先：" + taskSteerPriorityLabel(pv.PriorityAction) + "；仅可只读查看，Esc 返回。"
	}
	if pv.BlockedReason != "" {
		return "当前提示：" + humanizeSteerBlockedReason(pv.BlockedReason)
	}
	if pv.CurrentPending != nil {
		extra := ""
		if strings.TrimSpace(pv.Stage) == "paused" {
			extra = " · Ctrl+D 重规划派发(新运行)"
		}
		return "已有待生效调整：Enter 进入修改确认 · Ctrl+X 撤回待生效" + extra + " · Tab 切换字段 · Esc 返回留稿"
	}
	if m.steer.binding.chatQueueCandidate {
		return "Enter 进入确认页（将干预本目标） · Ctrl+Q 改为发给顾问(下轮咨询) · Tab 选模型 · Esc 返回留稿"
	}
	return "Tab 切补充要求/模型档位 · Enter 预览并进入确认页 · Esc 返回（原输入已保留）"
}

func (m *model) canToggleSteerApplyMode() bool {
	s := &m.steer
	stage := strings.TrimSpace(s.binding.stage)
	if s.preview != nil && strings.TrimSpace(s.preview.Stage) != "" {
		stage = strings.TrimSpace(s.preview.Stage)
	}
	return stage == "paused"
}

// handleTaskSteerKey 是运行中调整覆盖层的统一键位分派。
func (m *model) handleTaskSteerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := &m.steer
	if !s.open {
		return m, nil
	}
	key := msg.String()
	if key == "ctrl+c" {
		return m, m.quit()
	}
	// 预算提醒入口：复用现有任务预算提醒弹窗，只读打开；不代为授权、改预算或重复派发。
	if key == "ctrl+b" {
		return m.openSteerBudgetEntry()
	}
	switch s.step {
	case taskSteerStepConfirm:
		return m.handleTaskSteerConfirmKey(key)
	case taskSteerStepCancelConfirm:
		return m.handleTaskSteerCancelConfirmKey(key)
	case taskSteerStepUncertain:
		return m.handleTaskSteerUncertainKey(key)
	default:
		return m.handleTaskSteerEditKey(msg)
	}
}

func (m *model) handleTaskSteerPaste(msg tea.PasteMsg) tea.Cmd {
	s := &m.steer
	if !s.open {
		return nil
	}
	// 确认页、撤回页、待核对页与提交中：粘贴绝不自动确认或修改已冻结内容。
	if s.step != taskSteerStepEdit || s.submitting {
		return nil
	}
	if s.assertions.editing {
		s.notice = "已粘贴到声明式断言输入栏（不会自动保存或提交）。"
		return s.assertions.HandleEditorPaste(msg)
	}
	if s.focus != steerFocusAddition {
		return nil
	}
	var cmd tea.Cmd
	s.addition, cmd = s.addition.Update(msg)
	s.previewDirty = true
	s.inlineAssertErr = ""
	s.notice = "已粘贴到补充要求输入框（不会自动提交）；按 Enter 刷新差异预览。"
	return cmd
}

func (m *model) handleTaskSteerWheel(up bool) (tea.Model, tea.Cmd) {
	s := &m.steer
	if !s.open {
		return m, nil
	}
	if up {
		s.scroll = max(s.scroll-chatWheelLines, 0)
	} else {
		s.scroll += chatWheelLines
	}
	return m, nil
}

func (m *model) handleTaskSteerEditKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := &m.steer
	if s.assertions.editing {
		saved, closed, cmd := s.assertions.HandleEditorKey(msg)
		if saved {
			s.inlineAssertErr = ""
			s.focus = steerFocusAssertions
			s.addition.Blur()
			s.notice = fmt.Sprintf("已更新声明式验收断言（共 %d 条），正在刷新只读差异预览…", len(s.assertions.items))
			return m, tea.Batch(cmd, m.startTaskSteerPreview(false))
		}
		if closed {
			if s.focus == steerFocusAddition {
				s.addition.Focus()
			}
			s.notice = "已取消编辑声明式断言，原断言列表保持不变。"
			return m, cmd
		}
		return m, cmd
	}
	key := msg.String()
	switch key {
	case "esc":
		m.closeTaskSteerPreserveInput("已取消运行中调整，未提交任何更改；原输入已保留。")
		return m, nil
	case "ctrl+r":
		s.notice = "正在按后台最新状态重新获取只读预览…"
		return m, m.startTaskSteerPreview(true)
	case "ctrl+a":
		if s.preview != nil && s.preview.PriorityAction != "" {
			s.notice = "受控状态优先：" + taskSteerPriorityLabel(s.preview.PriorityAction) + "，暂不可编辑断言。"
			return m, nil
		}
		if s.applyMode == uiprotocol.TaskSteerApplyReplanDispatch && m.currentPendingSteer() != nil {
			s.notice = "直接派发已有待生效调整时不可同时修改断言；请先按 Ctrl+D 切回编辑模式。"
			return m, nil
		}
		s.focus = steerFocusAssertions
		s.addition.Blur()
		s.assertions.OpenAdd()
		s.notice = "正在新增声明式验收断言（纯数据，不含脚本或命令）；Tab 切项，Enter 保存，Esc 取消。"
		return m, nil
	case "ctrl+q":
		if s.binding.origin == taskSteerOriginChat && s.binding.chatQueueCandidate {
			return m.routeSteerDraftToAdvisorChat()
		}
		return m, nil
	case "ctrl+x":
		if s.previewLoading {
			s.notice = "正在获取最新预览，请稍候再撤回待生效调整。"
			return m, nil
		}
		if s.preview == nil || s.preview.CurrentPending == nil {
			s.notice = "当前没有待生效调整可撤回。"
			return m, nil
		}
		if s.preview.PriorityAction != "" || !s.preview.CanCancel {
			s.notice = "当前暂不可撤回待生效调整：" + SafeText(firstNonEmpty(s.preview.BlockedReason, taskSteerPriorityLabel(s.preview.PriorityAction), "状态不允许"))
			return m, nil
		}
		m.enterTaskSteerCancelConfirm()
		return m, nil
	case "ctrl+d":
		if !m.canToggleSteerApplyMode() {
			s.notice = "仅在任务已暂停时可切换为立即重规划派发（新运行）；运行中调整在下一个安全点生效。"
			return m, nil
		}
		if s.applyMode == uiprotocol.TaskSteerApplyReplanDispatch {
			s.applyMode = uiprotocol.TaskSteerApplySafePoint
			s.notice = "已切换为“恢复时生效”，正在刷新只读预览…"
		} else {
			s.applyMode = uiprotocol.TaskSteerApplyReplanDispatch
			s.notice = "已切换为“确认后立即作为新运行重规划派发（非检查点恢复）”，正在刷新只读预览…"
		}
		return m, m.startTaskSteerPreview(false)
	case "pgup":
		s.scroll = max(s.scroll-6, 0)
		return m, nil
	case "pgdown":
		s.scroll += 6
		return m, nil
	case "tab", "shift+tab":
		return m.cycleTaskSteerFocus(key == "shift+tab")
	case "enter":
		if s.previewLoading {
			s.notice = "正在获取只读差异预览，请稍候…"
			return m, nil
		}
		if s.previewDirty || s.preview == nil {
			s.notice = "正在按当前输入刷新只读差异预览…"
			return m, m.startTaskSteerPreview(false)
		}
		return m.tryEnterTaskSteerConfirm()
	}

	switch s.focus {
	case steerFocusAssertions:
		switch key {
		case "up", "k":
			s.assertions.MoveCursor(-1)
		case "down", "j":
			s.assertions.MoveCursor(1)
		case "a":
			if s.applyMode == uiprotocol.TaskSteerApplyReplanDispatch && m.currentPendingSteer() != nil {
				s.notice = "直接派发已有待生效调整时不可同时修改断言；请先按 Ctrl+D 切回编辑模式。"
				return m, nil
			}
			s.assertions.OpenAdd()
			s.notice = "正在新增声明式验收断言（纯数据，不含脚本或命令）；Tab 切项，Enter 保存，Esc 取消。"
		case "e":
			if s.applyMode == uiprotocol.TaskSteerApplyReplanDispatch && m.currentPendingSteer() != nil {
				s.notice = "直接派发已有待生效调整时不可同时修改断言；请先按 Ctrl+D 切回编辑模式。"
				return m, nil
			}
			if s.assertions.OpenEditSelected() {
				s.notice = "正在修改所选声明式断言；Tab 切项，Enter 保存，Esc 取消。"
			} else {
				s.notice = "当前没有已添加的声明式断言；按 a 或 Ctrl+A 新增（也可留空保留未提供断言的用法）。"
			}
		case "d", "backspace", "delete":
			if s.assertions.DeleteSelected() {
				s.inlineAssertErr = ""
				s.notice = fmt.Sprintf("已移除所选声明式断言（剩余 %d 条），正在刷新只读预览…", len(s.assertions.items))
				return m, m.startTaskSteerPreview(false)
			}
			s.notice = "当前没有可移除的声明式断言。"
		case "c":
			if s.assertions.ClearAll() {
				s.inlineAssertErr = ""
				s.notice = "已清空声明式断言（保留未提供断言的用法），正在刷新只读预览…"
				return m, m.startTaskSteerPreview(false)
			}
			s.notice = "当前未附声明式断言。"
		}
		return m, nil
	case steerFocusProfile:
		switch key {
		case "up", "k", "down", "j":
			return m.moveTaskSteerProfile(stepDir(key == "up" || key == "k"))
		}
		return m, nil
	case steerFocusApplyMode:
		switch key {
		case "up", "down", "left", "right", " ", "space":
			if !m.canToggleSteerApplyMode() {
				return m, nil
			}
			if s.applyMode == uiprotocol.TaskSteerApplyReplanDispatch {
				s.applyMode = uiprotocol.TaskSteerApplySafePoint
			} else {
				s.applyMode = uiprotocol.TaskSteerApplyReplanDispatch
			}
			s.notice = "正在按所选生效方式刷新只读差异预览…"
			return m, m.startTaskSteerPreview(false)
		}
		return m, nil
	default:
		// 补充要求输入框接收编辑字符（Ctrl+J / Shift+Enter 换行）。
		before := s.addition.Value()
		var cmd tea.Cmd
		s.addition, cmd = s.addition.Update(msg)
		if s.addition.Value() != before {
			s.previewDirty = true
			s.inlineAssertErr = ""
		}
		return m, cmd
	}
}

func (m *model) cycleTaskSteerFocus(back bool) (tea.Model, tea.Cmd) {
	s := &m.steer
	order := []taskSteerFocus{steerFocusAddition, steerFocusAssertions, steerFocusProfile}
	if m.canToggleSteerApplyMode() {
		order = append(order, steerFocusApplyMode)
	}
	cur := 0
	for i, f := range order {
		if f == s.focus {
			cur = i
			break
		}
	}
	next := order[(cur+stepDir(back)+len(order))%len(order)]
	wasAdd := s.focus == steerFocusAddition
	s.focus = next
	if s.focus == steerFocusAddition {
		s.addition.Focus()
	} else {
		s.addition.Blur()
	}
	if wasAdd && s.previewDirty {
		s.notice = "已切换字段，正在刷新补充要求的只读差异预览…"
		return m, m.startTaskSteerPreview(false)
	}
	return m, nil
}

func (m *model) moveTaskSteerProfile(delta int) (tea.Model, tea.Cmd) {
	s := &m.steer
	if s.preview == nil || len(s.preview.AvailableProfiles) == 0 {
		s.notice = "后台暂未返回可选模型档位；按 Ctrl+R 重新获取。"
		return m, nil
	}
	profiles := s.preview.AvailableProfiles
	nextIdx := clampInt(s.profileIdx+delta, 0, len(profiles)-1)
	if nextIdx == s.profileIdx {
		return m, nil
	}
	s.profileIdx = nextIdx
	opt := profiles[nextIdx]
	if opt.Current {
		s.selectedProfRef = ""
		s.notice = "已选择保持当前档位，正在刷新只读预览…"
		return m, m.startTaskSteerPreview(false)
	}
	if !opt.Available || !opt.Compatible {
		reason := firstNonEmpty(opt.IncompatibleReason, opt.UnavailableReason, "与当前任务不兼容或不可用")
		s.notice = fmt.Sprintf("档位 %s 不可切换：%s", SafeText(steerProfileDisplayName(opt.TaskSteerProfileSummary)), SafeText(reason))
		return m, nil
	}
	s.selectedProfRef = opt.ProfileRef
	s.notice = fmt.Sprintf("已选择档位 %s，正在刷新差异与费用影响预览…", SafeText(steerProfileDisplayName(opt.TaskSteerProfileSummary)))
	return m, m.startTaskSteerPreview(false)
}

func (m *model) tryEnterTaskSteerConfirm() (tea.Model, tea.Cmd) {
	s := &m.steer
	pv := s.preview
	if pv == nil {
		s.notice = "尚未取得只读差异预览，请按 Ctrl+R 刷新。"
		return m, nil
	}
	if ok, reason := m.taskSteerBindingMatchesLive(s.binding); !ok {
		s.notice = "上下文已变化（" + reason + "），未进入确认；按 Esc 返回。"
		return m, nil
	}
	if pv.PriorityAction != "" {
		s.notice = "受控状态优先：" + taskSteerPriorityLabel(pv.PriorityAction) + "，暂不可提交调整。"
		return m, nil
	}
	if pv.BlockedReason != "" {
		s.notice = "当前暂不可提交调整：" + humanizeSteerBlockedReason(pv.BlockedReason)
		return m, nil
	}
	if s.inlineAssertErr != "" {
		s.notice = "存在未修正的声明式断言格式错误：" + s.inlineAssertErr + "；请修正或按 Ctrl+A 添加合法断言后再确认。"
		return m, nil
	}
	if strings.TrimSpace(pv.PreviewDigest) == "" {
		s.notice = "只读预览尚未包含有效校验摘要，请按 Ctrl+R 重新预览。"
		return m, nil
	}
	// 若当前选中档位本身不可用或不兼容，明确拦截。
	if opt, ok := atVal(pv.AvailableProfiles, s.profileIdx); ok && !opt.Current && (!opt.Available || !opt.Compatible) {
		reason := firstNonEmpty(opt.IncompatibleReason, opt.UnavailableReason, "与当前任务不兼容或不可用")
		s.notice = fmt.Sprintf("当前所选档位 %s 不可切换：%s；请改选兼容档位。", SafeText(steerProfileDisplayName(opt.TaskSteerProfileSummary)), SafeText(reason))
		return m, nil
	}

	mode := firstNonEmpty(pv.Timing.ApplyMode, s.applyMode, uiprotocol.TaskSteerApplySafePoint)
	isDispatchPending := pv.CurrentPending != nil && mode == uiprotocol.TaskSteerApplyReplanDispatch
	isEdit := pv.CurrentPending != nil && !isDispatchPending

	if isEdit {
		if !pv.CanEdit {
			s.notice = "当前不能修改待生效调整，请按 Ctrl+R 核对最新状态。"
			return m, nil
		}
	} else {
		if !pv.CanApply {
			s.notice = "当前不能提交该调整，请按 Ctrl+R 核对最新状态。"
			return m, nil
		}
	}
	assertionsChanged := isEdit && pv.CurrentPending != nil &&
		pv.CurrentPending.Diff.Acceptance.AssertionDigest != pv.Diff.Acceptance.AssertionDigest
	if !pv.Diff.Goal.Changed && !pv.Diff.Profile.Changed && !isDispatchPending && !assertionsChanged {
		s.notice = "未检测到任何目标补充或模型变更；请先输入补充要求或选择其他兼容模型档位。"
		return m, nil
	}

	cmdID := newCommandID()
	if cmdID == "" {
		s.notice = "无法生成调整命令编号，请稍后重试。"
		return m, nil
	}
	expInst := firstNonEmpty(s.binding.instanceID, pv.Base.InstanceID)
	expWSID := firstNonEmpty(pv.WorkspaceID, s.binding.workspaceID)
	expWSRef := firstNonEmpty(pv.WorkspaceRef, s.binding.workspaceRef)
	expGoalID := firstNonEmpty(pv.GoalID, s.binding.goalID)
	expRun := firstNonEmpty(strings.TrimSpace(pv.ActiveRun), strings.TrimSpace(pv.LastRun), s.binding.runID)
	addition := strings.TrimSpace(s.addition.Value())
	profRef := strings.TrimSpace(s.selectedProfRef)
	// 优先沿用后端只读预览已规范化的断言副本，确保预览与确认信息及摘要逐条一致。
	frozenAssertions := cloneTaskSteerAssertions(s.assertions.Items())
	if len(pv.Diff.Acceptance.Assertions) > 0 && len(frozenAssertions) > 0 {
		frozenAssertions = cloneTaskSteerAssertions(pv.Diff.Acceptance.Assertions)
	}

	var pending taskSteerPendingCmd
	if isEdit {
		pending = taskSteerPendingCmd{
			kind:             steerWriteEdit,
			commandID:        cmdID,
			expectedRevision: pv.Revision,
			expectedRun:      expRun,
			steerID:          pv.CurrentPending.SteerID,
			baseEditCount:    pv.CurrentPending.EditCount,
			applyMode:        uiprotocol.TaskSteerApplySafePoint,
			addition:         addition,
			assertions:       cloneTaskSteerAssertions(frozenAssertions),
			assertionDigest:  pv.Diff.Acceptance.AssertionDigest,
			profileRef:       profRef,
			args: uiprotocol.TasksSteerEditArgs{
				CommandID:                 cmdID,
				TaskID:                    pv.TaskID,
				SteerID:                   pv.CurrentPending.SteerID,
				ExpectedRevision:          pv.Revision,
				ExpectedBackendInstanceID: expInst,
				ExpectedWorkspaceID:       expWSID,
				ExpectedWorkspaceRef:      expWSRef,
				ExpectedGoalID:            expGoalID,
				ExpectedRun:               expRun,
				ExpectedConfigRevision:    pv.ConfigRevision,
				PreviewDigest:             pv.PreviewDigest,
				Addition:                  addition,
				Assertions:                cloneTaskSteerAssertions(frozenAssertions),
				ProfileRef:                profRef,
				ApplyMode:                 uiprotocol.TaskSteerApplySafePoint,
			},
		}
	} else {
		steerID := ""
		confirmAdd := addition
		confirmAssertions := cloneTaskSteerAssertions(frozenAssertions)
		confirmProf := profRef
		if isDispatchPending && pv.CurrentPending != nil {
			steerID = pv.CurrentPending.SteerID
			confirmAdd = ""
			confirmAssertions = nil
			confirmProf = ""
		}
		pending = taskSteerPendingCmd{
			kind:             steerWriteConfirm,
			commandID:        cmdID,
			expectedRevision: pv.Revision,
			expectedRun:      expRun,
			steerID:          steerID,
			applyMode:        mode,
			addition:         confirmAdd,
			assertions:       cloneTaskSteerAssertions(confirmAssertions),
			assertionDigest:  pv.Diff.Acceptance.AssertionDigest,
			profileRef:       confirmProf,
			args: uiprotocol.TasksSteerConfirmArgs{
				CommandID:                 cmdID,
				TaskID:                    pv.TaskID,
				ExpectedRevision:          pv.Revision,
				ExpectedBackendInstanceID: expInst,
				ExpectedWorkspaceID:       expWSID,
				ExpectedWorkspaceRef:      expWSRef,
				ExpectedGoalID:            expGoalID,
				ExpectedRun:               expRun,
				ExpectedConfigRevision:    pv.ConfigRevision,
				PreviewDigest:             pv.PreviewDigest,
				SteerID:                   steerID,
				Addition:                  confirmAdd,
				Assertions:                cloneTaskSteerAssertions(confirmAssertions),
				ProfileRef:                confirmProf,
				ApplyMode:                 mode,
			},
		}
	}

	s.pendingCmd = &pending
	s.step = taskSteerStepConfirm
	s.scroll = 0
	s.addition.Blur()
	s.writeErr = ""
	s.notice = "请核对上方差异、生效点、影响与预算；按 Y 确认提交，按 N / Esc 返回修改（回车与粘贴不会自动确认）。"
	return m, nil
}

func (m *model) enterTaskSteerCancelConfirm() {
	s := &m.steer
	pv := s.preview
	if pv == nil || pv.CurrentPending == nil {
		return
	}
	cmdID := newCommandID()
	if cmdID == "" {
		s.notice = "无法生成撤回命令编号，请稍后重试。"
		return
	}
	expInst := firstNonEmpty(s.binding.instanceID, pv.Base.InstanceID)
	expWSID := firstNonEmpty(pv.WorkspaceID, s.binding.workspaceID)
	expWSRef := firstNonEmpty(pv.WorkspaceRef, s.binding.workspaceRef)
	expGoalID := firstNonEmpty(pv.GoalID, s.binding.goalID)
	expRun := firstNonEmpty(strings.TrimSpace(pv.ActiveRun), strings.TrimSpace(pv.LastRun), s.binding.runID)
	s.pendingCmd = &taskSteerPendingCmd{
		kind:             steerWriteCancel,
		commandID:        cmdID,
		expectedRevision: pv.Revision,
		expectedRun:      expRun,
		steerID:          pv.CurrentPending.SteerID,
		args: uiprotocol.TasksSteerCancelArgs{
			CommandID:                 cmdID,
			TaskID:                    pv.TaskID,
			SteerID:                   pv.CurrentPending.SteerID,
			ExpectedRevision:          pv.Revision,
			ExpectedBackendInstanceID: expInst,
			ExpectedWorkspaceID:       expWSID,
			ExpectedWorkspaceRef:      expWSRef,
			ExpectedGoalID:            expGoalID,
			ExpectedRun:               expRun,
		},
	}
	s.step = taskSteerStepCancelConfirm
	s.scroll = 0
	s.addition.Blur()
	s.writeErr = ""
	s.notice = "确认撤回尚未生效的调整？按 Y 确认撤回，按 N / Esc 返回（回车与粘贴不会自动确认）。"
}

func (m *model) handleTaskSteerConfirmKey(key string) (tea.Model, tea.Cmd) {
	s := &m.steer
	switch key {
	case "up", "k":
		s.scroll = max(s.scroll-1, 0)
		return m, nil
	case "down", "j":
		s.scroll++
		return m, nil
	case "pgup":
		s.scroll = max(s.scroll-6, 0)
		return m, nil
	case "pgdown":
		s.scroll += 6
		return m, nil
	case "home":
		s.scroll = 0
		return m, nil
	case "esc", "n", "N":
		if s.submitting {
			m.stopTaskSteerLocalWait()
			return m, nil
		}
		s.step = taskSteerStepEdit
		s.pendingCmd = nil
		s.scroll = 0
		if s.focus == steerFocusAddition {
			s.addition.Focus()
		}
		s.notice = "已返回调整编辑页，尚未提交；可继续修改或按 Esc 返回原界面。"
		return m, nil
	case "y", "Y":
		if s.submitting {
			s.notice = "调整正在提交中，请稍候；按 Esc 仅停止本机等待（不代表已撤销）。"
			return m, nil
		}
		return m.launchFrozenTaskSteerWrite()
	default:
		s.notice = "请按 Y 明确确认提交，或按 N / Esc 返回修改（回车、空格与粘贴不会自动确认）。"
		return m, nil
	}
}

func (m *model) handleTaskSteerCancelConfirmKey(key string) (tea.Model, tea.Cmd) {
	s := &m.steer
	switch key {
	case "up", "k":
		s.scroll = max(s.scroll-1, 0)
		return m, nil
	case "down", "j":
		s.scroll++
		return m, nil
	case "pgup":
		s.scroll = max(s.scroll-6, 0)
		return m, nil
	case "pgdown":
		s.scroll += 6
		return m, nil
	case "esc", "n", "N":
		if s.submitting {
			m.stopTaskSteerLocalWait()
			return m, nil
		}
		s.step = taskSteerStepEdit
		s.pendingCmd = nil
		s.scroll = 0
		if s.focus == steerFocusAddition {
			s.addition.Focus()
		}
		s.notice = "已取消撤回操作，待生效调整保持不变。"
		return m, nil
	case "y", "Y":
		if s.submitting {
			s.notice = "撤回请求正在提交中，请稍候；按 Esc 仅停止本机等待。"
			return m, nil
		}
		return m.launchFrozenTaskSteerWrite()
	default:
		s.notice = "请按 Y 确认撤回待生效调整，或按 N / Esc 返回（回车与粘贴不会自动确认）。"
		return m, nil
	}
}

func (m *model) handleTaskSteerUncertainKey(key string) (tea.Model, tea.Cmd) {
	s := &m.steer
	switch key {
	case "up", "k":
		s.scroll = max(s.scroll-1, 0)
		return m, nil
	case "down", "j":
		s.scroll++
		return m, nil
	case "pgup":
		s.scroll = max(s.scroll-6, 0)
		return m, nil
	case "pgdown":
		s.scroll += 6
		return m, nil
	case "ctrl+r", "r":
		if s.reconciling {
			s.notice = "正在只读核对原任务最新状态，请稍候…"
			return m, nil
		}
		return m, m.startTaskSteerReconcile()
	case "esc":
		// 仅收起视图并保留原输入与待核对状态（绝不宣称已取消，也不允许新写覆盖）。
		s.open = false
		s.addition.Blur()
		m.restoreOriginAfterSteerClose("已收起运行中调整待核对页（上次提交结果仍待核对，未自动重发）；按 Ctrl+R 只读核对原任务，原输入已保留。")
		return m, nil
	default:
		s.notice = "上次提交结果待核对（不自动重发）：请按 Ctrl+R 只读核对原任务最新状态，或按 Esc 暂收起。"
		return m, nil
	}
}

func (m *model) stopTaskSteerLocalWait() {
	s := &m.steer
	cancelSlot(&s.writeCancel)
	s.writeGen++
	s.submitting = false
	s.waitStopped = true
	s.uncertain = true
	s.step = taskSteerStepUncertain
	s.scroll = 0
	s.notice = "已停止本机等待调整回执（后台可能已收到并处理，不代表已取消）；请按 Ctrl+R 只读核对原任务，绝不重复提交。"
}

func (m *model) launchFrozenTaskSteerWrite() (tea.Model, tea.Cmd) {
	s := &m.steer
	if s.pendingCmd == nil {
		s.step = taskSteerStepEdit
		s.notice = "缺少已冻结的调整参数，请重新预览。"
		return m, nil
	}
	if ok, reason := m.taskSteerBindingMatchesLive(s.binding); !ok {
		s.step = taskSteerStepEdit
		s.pendingCmd = nil
		s.notice = "上下文已变化（" + reason + "），未提交调整；按 Esc 返回。"
		return m, nil
	}
	// 提交前再次检查是否有并发控制/审批写操作在途或待核对。
	if s.binding.origin == taskSteerOriginChat {
		g := &m.chat.goal
		if g.control != nil && (g.control.pending || g.control.uncertain) {
			s.step = taskSteerStepEdit
			s.pendingCmd = nil
			s.notice = "当前有任务控制命令在处理中，控制优先于运行中调整，未提交。"
			return m, nil
		}
		if g.permRespond != nil && (g.permRespond.pending || g.permRespond.uncertain) {
			s.step = taskSteerStepEdit
			s.pendingCmd = nil
			s.notice = "当前有审批决定在处理中，未并发提交运行中调整。"
			return m, nil
		}
	}

	pending := *s.pendingCmd
	var fn string
	switch pending.kind {
	case steerWriteConfirm:
		fn = uiprotocol.FuncTasksSteerConfirm
	case steerWriteEdit:
		fn = uiprotocol.FuncTasksSteerEdit
	case steerWriteCancel:
		fn = uiprotocol.FuncTasksSteerCancel
	default:
		return m, nil
	}

	s.submitting = true
	s.waitStopped = false
	s.writeErr = ""
	s.notice = fmt.Sprintf("正在提交%s（核对号 %s）… 按 Esc 仅停止本机等待（不代表已撤销）。",
		taskSteerWriteKindLabel(pending.kind, pending.applyMode), goalDisplayID(pending.commandID))
	binding := s.binding
	return m, startSlotRPC(&s.writeCancel, &s.writeGen, taskSteerRPCTimeout, binding.client, fn, pending.args,
		func(gen int, out uiprotocol.TaskDetailOut, err error) tea.Msg {
			return taskSteerWriteMsg{
				gen:       gen,
				binding:   binding,
				kind:      pending.kind,
				commandID: pending.commandID,
				out:       out,
				err:       err,
			}
		})
}

func (m *model) applyTaskSteerWriteMsg(msg taskSteerWriteMsg) (tea.Model, tea.Cmd) {
	s := &m.steer
	if s.pendingCmd == nil || msg.commandID != s.pendingCmd.commandID || msg.binding.taskID != s.binding.taskID {
		return m, nil
	}
	if ok, _ := m.taskSteerBindingMatchesLive(msg.binding); !ok {
		m.resetTaskSteer(taskSteerOriginNone)
		return m, nil
	}
	if msg.gen != s.writeGen {
		// 仅当本机刚停止等待且后台返回真实成功回执时采纳；错误/取消回执一律忽略。
		if !(s.waitStopped && s.uncertain && msg.err == nil && msg.out.TaskID == s.binding.taskID) {
			return m, nil
		}
	}
	s.writeCancel = nil
	s.submitting = false

	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) && s.waitStopped {
			return m, nil
		}
		errText := SafeText(msg.err.Error())
		code, _, hasCode := uiErrCode(msg.err)
		if hasCode && code == uiprotocol.CodeBackendChanged {
			m.markSteerOriginBackendChanged()
			s.uncertain = false
			s.pendingCmd = nil
			s.step = taskSteerStepEdit
			s.writeErr = "目标执行服务实例已变化，旧实例调整已禁止"
			s.notice = s.writeErr + "；按 Esc 返回。"
			return m, nil
		}
		if isDefinitiveGoalTaskRejection(msg.err) {
			s.uncertain = false
			s.pendingCmd = nil
			s.step = taskSteerStepEdit
			s.writeErr = errText
			if hasCode && code == uiprotocol.CodeRevisionMismatch {
				s.binding.revision = 0
				s.binding.runID = ""
				s.notice = "任务状态或配置已变化，原预览已失效（未作任何更改）；正在重新获取最新只读预览…"
				return m, m.startTaskSteerPreview(true)
			}
			s.notice = fmt.Sprintf("%s被后台拒绝（未自动重试）：%s；可按 Ctrl+R 重新预览或 Esc 返回。",
				taskSteerWriteKindLabel(msg.kind, ""), errText)
			return m, nil
		}
		// 断连、超时、服务暂不可用或未知回执：进入待核对，先只读核对原任务，绝不重复派发。
		s.uncertain = true
		s.step = taskSteerStepUncertain
		s.writeErr = errText
		s.scroll = 0
		s.notice = fmt.Sprintf("%s结果待核对（核对号 %s，未自动重发）：%s；请按 Ctrl+R 只读核对原任务最新状态。",
			taskSteerWriteKindLabel(msg.kind, s.pendingCmd.applyMode), goalDisplayID(msg.commandID), errText)
		return m, nil
	}

	if reason, bad := validateBackendIdentity(s.binding.instanceID, msg.out.Base.InstanceID, "", nil); bad {
		m.markSteerOriginBackendChanged()
		s.uncertain = true
		s.step = taskSteerStepUncertain
		s.writeErr = reason
		s.notice = reason
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != s.binding.taskID {
		return m, nil
	}

	detail := msg.out
	pending := *s.pendingCmd
	s.uncertain = false
	s.waitStopped = false
	s.pendingCmd = nil
	s.writeErr = ""
	s.open = false
	s.addition.Blur()

	notice := formatTaskSteerAppliedNotice(pending, detail)
	followCmd := m.syncTaskDetailAfterSteer(s.binding, detail, notice, true)
	return m, followCmd
}

func (m *model) startTaskSteerReconcile() tea.Cmd {
	s := &m.steer
	if s.binding.client == nil || s.binding.taskID == "" {
		return nil
	}
	if ok, reason := m.taskSteerBindingMatchesLive(s.binding); !ok {
		s.notice = "上下文已变化（" + reason + "），停止核对；按 Esc 返回。"
		return nil
	}
	s.reconciling = true
	s.notice = fmt.Sprintf("正在只读核对原任务 %s 最新状态（不重复派发）…", goalDisplayID(s.binding.taskID))
	binding := s.binding
	return startSlotRPC(&s.reconcileCancel, &s.reconcileGen, taskSteerRPCTimeout, binding.client,
		uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: binding.taskID},
		func(gen int, out uiprotocol.TaskDetailOut, err error) tea.Msg {
			return taskSteerReconcileMsg{gen: gen, binding: binding, out: out, err: err}
		})
}

func (m *model) applyTaskSteerReconcileMsg(msg taskSteerReconcileMsg) (tea.Model, tea.Cmd) {
	s := &m.steer
	if msg.gen != s.reconcileGen || msg.binding.taskID != s.binding.taskID {
		return m, nil
	}
	if ok, _ := m.taskSteerBindingMatchesLive(msg.binding); !ok {
		m.resetTaskSteer(taskSteerOriginNone)
		return m, nil
	}
	s.reconcileCancel = nil
	s.reconciling = false

	if msg.err != nil {
		if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeBackendChanged {
			m.markSteerOriginBackendChanged()
		}
		s.notice = "只读核对原任务失败：" + SafeText(msg.err.Error()) + "；未重复提交，请稍后再按 Ctrl+R 核对。"
		return m, nil
	}
	if reason, bad := validateBackendIdentity(s.binding.instanceID, msg.out.Base.InstanceID, "", nil); bad {
		m.markSteerOriginBackendChanged()
		s.notice = reason
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != s.binding.taskID {
		return m, nil
	}

	detail := msg.out
	notice, settled := m.reconcileTaskSteerFromTaskDetail(detail)
	if settled {
		s.open = false
		s.addition.Blur()
		followCmd := m.syncTaskDetailAfterSteer(s.binding, detail, notice, true)
		return m, followCmd
	}
	// 尚未观察到该调整落盘：同步权威快照并回到编辑页让用户重新预览，绝不自动重发。
	s.uncertain = false
	s.pendingCmd = nil
	s.step = taskSteerStepEdit
	s.binding.revision = detail.Revision
	s.binding.stage = strings.TrimSpace(detail.Stage)
	s.binding.runID = goalTaskActiveRunID(&detail)
	s.notice = notice
	_ = m.syncTaskDetailAfterSteer(s.binding, detail, "", false)
	if s.open && !isGoalTaskTerminal(detail.Stage) {
		return m, m.startTaskSteerPreview(true)
	}
	return m, nil
}

// reconcileTaskSteerFromTaskDetail 在只读查回原任务后，依据后台权威 TaskDetailOut.Steer 收敛待核对调整状态。
func (m *model) reconcileTaskSteerFromTaskDetail(detail uiprotocol.TaskDetailOut) (string, bool) {
	s := &m.steer
	if !s.uncertain || s.pendingCmd == nil || detail.TaskID != s.binding.taskID {
		return "", false
	}
	if s.binding.instanceID != "" && detail.Base.InstanceID != "" && detail.Base.InstanceID != s.binding.instanceID {
		return "", false
	}
	pending := *s.pendingCmd
	st := detail.Steer
	tid := goalDisplayID(detail.TaskID)

	switch pending.kind {
	case steerWriteCancel:
		if st == nil || st.Pending == nil || (pending.steerID != "" && st.Pending.SteerID != pending.steerID) {
			s.uncertain = false
			s.pendingCmd = nil
			return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：待生效调整已撤回或已结算，未重复提交。", tid, detail.Revision), true
		}
		return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：原待生效调整仍在排队；未自动重发，请按需重新确认撤回。", tid, detail.Revision), false

	case steerWriteEdit:
		if st != nil && st.Pending != nil && st.Pending.SteerID == pending.steerID &&
			(st.Pending.EditCount > pending.baseEditCount || detail.Revision > pending.expectedRevision) {
			s.uncertain = false
			s.pendingCmd = nil
			return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：待生效调整已更新，未重复提交。", tid, detail.Revision), true
		}
		if st != nil && st.LastApplied != nil && st.LastApplied.SteerID == pending.steerID {
			s.uncertain = false
			s.pendingCmd = nil
			return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：原调整已生效，无需修改。", tid, detail.Revision), true
		}
		return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：未见编辑生效，已刷新最新状态（未自动重发）。", tid, detail.Revision), false

	default: // steerWriteConfirm
		if pending.applyMode == uiprotocol.TaskSteerApplyReplanDispatch {
			newRun := goalTaskActiveRunID(&detail)
			if (st != nil && st.LastApplied != nil && st.LastApplied.BaseRevision >= pending.expectedRevision) ||
				(newRun != "" && pending.expectedRun != "" && newRun != pending.expectedRun && detail.Revision > pending.expectedRevision) {
				s.uncertain = false
				s.pendingCmd = nil
				return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：重规划新运行已派发，未重复派发。", tid, detail.Revision), true
			}
		} else {
			if st != nil && st.Pending != nil && (st.Pending.BaseRevision >= pending.expectedRevision || detail.Revision > pending.expectedRevision) {
				s.uncertain = false
				s.pendingCmd = nil
				return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：运行中调整已登记待生效，未重复提交。", tid, detail.Revision), true
			}
			if st != nil && st.LastApplied != nil && st.LastApplied.BaseRevision >= pending.expectedRevision {
				s.uncertain = false
				s.pendingCmd = nil
				return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：运行中调整已生效，未重复提交。", tid, detail.Revision), true
			}
		}
		if isGoalTaskTerminal(detail.Stage) {
			s.uncertain = false
			s.pendingCmd = nil
			return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：任务已结束（%s），调整未重复提交。", tid, detail.Revision, goalTaskStageLabel(detail.Stage)), true
		}
		return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：未见调整登记，已刷新最新状态（未自动重发，可重新预览确认）。", tid, detail.Revision), false
	}
}

func (m *model) syncTaskDetailAfterSteer(binding taskSteerBinding, detail uiprotocol.TaskDetailOut, notice string, clearSubmittedDraft bool) tea.Cmd {
	var cmds []tea.Cmd

	// 1. 同步主对话的持久目标快照（若为同一实例同一任务）。
	if run := m.chat.goal.run; run != nil && run.taskID() == detail.TaskID {
		if run.caps.InstanceID == "" || detail.Base.InstanceID == "" || run.caps.InstanceID == detail.Base.InstanceID {
			if !isLaggingGoalTaskDetail(run.task, detail) {
				run.task = cloneTaskDetail(&detail)
				run.pollErr = ""
				run.backendChanged = false
				m.syncTaskBudgetFromDetail(&detail, detail.Base.InstanceID, "")
				m.syncGoalApprovalFromTask(run, detail)
				if !isGoalTaskTerminal(detail.Stage) && strings.TrimSpace(detail.Stage) != "paused" && !run.polling {
					cmds = append(cmds, m.startGoalTaskPoll(run, goalTaskPollInterval))
				}
			}
		}
	}

	// 2. 同步任务详情面板快照（若为同一实例同一任务）。
	if m.tasks.detail != nil && m.tasks.detail.TaskID == detail.TaskID {
		if detail.Revision >= m.tasks.revision {
			cp := detail
			m.tasks.detail = &cp
			m.tasks.revision = detail.Revision
			m.tasks.stage = detail.Stage
			m.syncTaskBudgetFromDetail(&detail, detail.Base.InstanceID, "")
		}
	}

	// 3. 提交成功或只读核实成功后消费同来源原稿：只清理与冻结原稿完全一致的内容，
	// 不吞用户继续编辑；目标追加表单只有在同一目标且草稿未变时才退出。
	formConsumed := false
	if clearSubmittedDraft && binding.formHandoff.active {
		var formCmd tea.Cmd
		formCmd, formConsumed = m.consumeSteerFormHandoff(binding, detail, notice)
		if formCmd != nil {
			cmds = append(cmds, formCmd)
		}
	}

	switch binding.origin {
	case taskSteerOriginChat:
		if clearSubmittedDraft && binding.restoreChatDraft && m.chat.input.Value() == binding.originalChatDraft {
			m.clearSteerChatDraft()
		}
		if notice != "" {
			m.chat.notice = notice
		}
		m.restoreChatInputFocusIfIdle()
	case taskSteerOriginTaskDetail:
		if clearSubmittedDraft && binding.restoreTaskInput && m.tasks.input.Value() == binding.originalTaskInput {
			m.tasks.input.SetValue("")
			m.tasks.addition = ""
		}
		if clearSubmittedDraft && binding.restoreChatDraft && m.chat.input.Value() == binding.originalChatDraft {
			m.clearSteerChatDraft()
		}
		if notice != "" {
			m.status = m.steerAppliedWithTaskNotice(notice, detail, false)
			if m.mode == modeChat {
				m.chat.notice = m.status
			}
		}
		m.tasks.input.Focus()
	case taskSteerOriginBoard:
		if clearSubmittedDraft && binding.restoreTaskInput && m.tasks.input.Value() == binding.originalTaskInput {
			m.tasks.input.SetValue("")
			m.tasks.addition = ""
		}
		if clearSubmittedDraft && binding.restoreChatDraft && m.chat.input.Value() == binding.originalChatDraft {
			m.clearSteerChatDraft()
		}
		if formConsumed {
			// 旧表单已退出；确认状态与同目标当前任务、最新审批显示在任务详情页。
			if notice != "" {
				m.status = m.steerAppliedWithTaskNotice(notice, detail, true)
				m.board.notice = m.status
			}
			if !m.board.loading {
				cmds = append(cmds, m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0))
			}
			return tea.Batch(cmds...)
		}
		if notice != "" {
			m.board.notice = notice
			if m.tasks.screen == taskScreenForm {
				m.status = m.steerAppliedWithTaskNotice(notice, detail, false)
			}
		}
		if clearSubmittedDraft && !m.board.loading {
			// 只读刷新看板，但不覆盖刚显示的确认状态。
			cmds = append(cmds, m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0))
		}
	}
	return tea.Batch(cmds...)
}

// consumeSteerFormHandoff 在提交成功或只读核实成功后消费目标追加表单的同来源原稿并退出旧表单。
// 仅当表单仍绑定同一目标且追加草稿未被继续编辑时生效；否则保留表单和草稿，不自动重发。
func (m *model) consumeSteerFormHandoff(binding taskSteerBinding, detail uiprotocol.TaskDetailOut, notice string) (tea.Cmd, bool) {
	h := binding.formHandoff
	if !h.active {
		return nil, false
	}
	if m.tasks.screen != taskScreenForm || !m.tasks.projectEntry || !m.tasks.appendEntry ||
		m.tasks.boardBinding == nil || strings.TrimSpace(m.tasks.boardBinding.goalID) != h.goalID ||
		strings.TrimSpace(m.tasks.draftGoal) != h.draft {
		return nil, false
	}

	// 消费同来源原稿并退出旧表单。
	m.tasks.appendConflict = nil
	m.tasks.draftGoal = ""
	m.tasks.addition = ""
	m.tasks.projectEntry = false
	m.tasks.appendEntry = false
	m.tasks.goalOwners = nil
	m.tasks.goalOwnerIdx = taskGoalOwnerNew
	m.tasks.boardBinding = nil
	m.tasks.action = actionNone
	m.tasks.goal.Blur()
	m.tasks.deadline.Blur()

	// 打开同目标当前任务详情：展示最新修订、审批与待生效调整，可继续新计划。
	taskID := strings.TrimSpace(detail.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(binding.taskID)
	}
	if taskID == "" {
		return nil, true
	}
	m.mode = modeTasks
	cmd := m.openTaskDetail(taskID)
	// openTaskDetail 先显示“正在打开任务”；立即用提交回执的权威快照覆盖，保证确认状态可见。
	cp := detail
	m.tasks.detail = &cp
	m.tasks.revision = detail.Revision
	m.tasks.stage = strings.TrimSpace(detail.Stage)
	m.status = m.steerAppliedWithTaskNotice(notice, detail, true)
	return cmd, true
}

// clearSteerChatDraft 只在对话输入仍等于冻结原稿时清理，避免吞掉用户后续编辑。
func (m *model) clearSteerChatDraft() {
	m.chat.input.SetValue("")
	m.chat.goal.clearDraftOrigin()
	m.chat.action.clearDraftOrigin()
}

func (m *model) closeTaskSteerPreserveInput(notice string) {
	s := &m.steer
	cancelSlot(&s.previewCancel)
	s.previewGen++
	s.previewLoading = false
	s.open = false
	s.addition.Blur()
	s.assertions.CloseEditor()
	m.restoreOriginAfterSteerClose(notice)
}

func (m *model) restoreOriginAfterSteerClose(notice string) {
	switch m.steer.binding.origin {
	case taskSteerOriginChat:
		if notice != "" {
			m.chat.notice = notice
		}
		m.restoreChatInputFocusIfIdle()
	case taskSteerOriginTaskDetail:
		if notice != "" {
			m.status = notice
			if m.mode == modeChat {
				m.chat.notice = notice
			}
		}
		m.tasks.input.Focus()
	case taskSteerOriginBoard:
		if notice != "" {
			m.board.notice = notice
			// 从对话进入目标表单后取消/失败/未知时，旧表单仍保留；确认状态必须可见。
			if m.mode == modeChat {
				m.chat.notice = notice
			} else if m.tasks.screen == taskScreenForm {
				m.status = notice
			}
		}
	}
}

// routeSteerDraftToAdvisorChat 把用户在主对话输入的普通文本按“下轮咨询”走原有顾问对话/普通待发队列，不改动运行中任务。
func (m *model) routeSteerDraftToAdvisorChat() (tea.Model, tea.Cmd) {
	draft := m.steer.binding.originalChatDraft
	m.closeTaskSteerPreserveInput("")
	if strings.TrimSpace(draft) == "" {
		m.chat.notice = "已返回对话（无待发送草稿）。"
		return m, nil
	}
	m.chat.input.SetValue(draft)
	return m, m.submitChatAsAdvisorTurn(draft)
}

// submitChatAsAdvisorTurn 直接把普通文本作为下轮顾问咨询发送或加入普通待发队列，不触发本目标干预。
func (m *model) submitChatAsAdvisorTurn(text string) tea.Cmd {
	c := &m.chat
	if m.chatQuestionBlocksQueue() || c.chatBusyForDirectSend() || len(c.queue.items) > 0 {
		return m.enqueueChat(text)
	}
	agent, ok := c.currentAgent()
	if !ok || !agent.Available {
		c.notice = "没有可用的基础 Agent，未发送；原草稿已保留。"
		return nil
	}
	cmdID := newCommandID()
	if cmdID == "" {
		c.notice = "无法生成请求编号，未发送；请稍后重试。"
		return nil
	}
	args := uiprotocol.ChatSendArgs{
		ConversationRef:           c.ref,
		AgentRef:                  agent.Ref,
		CommandID:                 cmdID,
		Text:                      text,
		ExpectedBackendInstanceID: m.caps.InstanceID,
		SupportsDraftQuestion:     true,
		GoalID:                    m.chatActionGoalIDParam(),
	}
	c.retry = nil
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	c.action.clearDraftOrigin()
	return m.launchChatSend(chatSend{args: args, text: text}, "已作为下轮咨询发送给顾问（不影响正在运行的持久目标）…")
}

func (m *model) markSteerOriginBackendChanged() {
	switch m.steer.binding.origin {
	case taskSteerOriginChat:
		if m.chat.goal.run != nil {
			m.chat.goal.run.backendChanged = true
		}
	case taskSteerOriginTaskDetail:
		m.tasks.backendChanged = true
	case taskSteerOriginBoard:
		m.board.backendChanged = true
	}
}

// steerAppliedWithTaskNotice 把调整生效提示与同目标当前任务、最新审批摘要合并，
// 作为退出旧表单或返回对话后的可见确认状态。
func (m *model) steerAppliedWithTaskNotice(applied string, detail uiprotocol.TaskDetailOut, consumedForm bool) string {
	var b strings.Builder
	if applied != "" {
		b.WriteString(applied)
	}
	if consumedForm {
		b.WriteString(" 已退出原追加表单并消费同来源草稿")
	}
	stage := goalTaskStageLabel(strings.TrimSpace(detail.Stage))
	if stage == "" {
		stage = "未知"
	}
	b.WriteString(fmt.Sprintf("；同目标当前任务 %s（修订 r%d，阶段 %s）", goalDisplayID(detail.TaskID), detail.Revision, stage))
	switch {
	case len(detail.Pending) > 0:
		b.WriteString(fmt.Sprintf("；最新审批 %d 项待答复，按 Ctrl+P 处理", len(detail.Pending)))
	case taskHasPendingSteerReview(&detail):
		b.WriteString("；待人工复核，按 Ctrl+P/Ctrl+T 处理")
	case detail.Steer != nil && detail.Steer.Pending != nil:
		b.WriteString("；补充要求待生效，按 Ctrl+T 修改或撤回")
	}
	b.WriteString("；可在此继续新计划。")
	return b.String()
}

func formatTaskSteerAppliedNotice(pending taskSteerPendingCmd, detail uiprotocol.TaskDetailOut) string {
	tid := goalDisplayID(detail.TaskID)
	switch pending.kind {
	case steerWriteCancel:
		return fmt.Sprintf("已撤回待生效调整（任务 %s · 修订 r%d）。", tid, detail.Revision)
	case steerWriteEdit:
		return fmt.Sprintf("已修改待生效调整（任务 %s · 修订 r%d）；生效前仍可按 Ctrl+T 修改或撤回。", tid, detail.Revision)
	default:
		if pending.applyMode == uiprotocol.TaskSteerApplyReplanDispatch {
			return fmt.Sprintf("已确认重规划派发（任务 %s · 修订 r%d）：后台将作为新运行重新规划、审批与独立验收（非检查点恢复）。", tid, detail.Revision)
		}
		if detail.Steer != nil && detail.Steer.Pending != nil {
			timing := taskSteerTimingLabel(detail.Steer.Pending.EffectiveTiming)
			return fmt.Sprintf("已确认运行中调整（任务 %s · 修订 r%d）：%s；生效前可按 Ctrl+T 修改或撤回。", tid, detail.Revision, timing)
		}
		return fmt.Sprintf("已确认运行中调整（任务 %s · 修订 r%d）。", tid, detail.Revision)
	}
}
