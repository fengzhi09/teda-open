package tui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// 任务界面只依赖 uiprotocol 与 uiclient：不读任务目录、不取密钥、不直接调用运行时。

const (
	taskEventLimit  = 200
	taskListLimit   = 50
	taskDetailEvery = 5
	taskCancelLimit = 64
)

// taskPollInterval 是详情页的轮询间隔。它是变量只为了让测试夹具缩短模拟时间，生产保持一秒。
var taskPollInterval = time.Second

// taskScreen 是任务界面内部的页面。
type taskScreen int

const (
	taskScreenHome taskScreen = iota
	taskScreenForm
	taskScreenConfirm
	taskScreenDetail
	taskScreenPermission
	taskScreenArtifact
)

// taskAction 是需要幂等键的任务命令。
type taskAction int

const (
	actionNone taskAction = iota
	actionSubmit
	actionStartGoal
	actionAppendBoardGoal
	actionCancel
	actionRetry
	actionUpdate
	actionAppend
	actionPause
	actionResume
	actionRespond
)

// boardTaskBinding 记录从 F2 看板编码目标进入任务表单时的只读目标绑定。
type boardTaskBinding struct {
	goalID       string
	goalRevision uint64
	title        string
	goalText     string
	plan         *uiprotocol.GoalsPlanResumeOut
}

// taskState 保存目标面板的全部状态。
type taskState struct {
	unified           bool // 嵌入在统一对话界面内；Esc 可返回统一输入
	returnToChat      bool // 当前表单/确认页直接从统一输入打开，Esc 直接返回统一输入
	returnToBoard     bool // 从 F2 看板进入编码表单/确认/详情，Esc 返回看板当前目标
	boardReturnScreen boardScreen
	boardBinding      *boardTaskBinding
	planBudgetPending string
	planConfirmTop    int
	// projectEntry 表示表单来自当前工程入口（Ctrl+G、G/add）：禁止无归属提交；
	// appendEntry 表示 G/add 语义，选中已有目标时追加到该目标而不是另建任务。
	projectEntry bool
	appendEntry  bool
	goalOwners   []taskGoalOwner
	goalOwnerIdx int
	draftGoal    string
	// appendConflict 非 nil 表示 G/add 追加因目标修订冲突进入恢复：追加内容已保留，
	// 只允许在同实例同目标的最新修订上由用户明确重新确认，不改投其他目标或新建。
	appendConflict *boardAppendConflict
	screen         taskScreen
	gen            int
	taskID         string

	input textinput.Model

	options       uiprotocol.TasksOptionsOut
	optionsLoaded bool

	// 列表选择沿用选择器的代次范式：listGen 让较早请求的回执失效，listMatch 记下显示中的
	// 列表对应的输入与光标。输入与 listMatch 完全一致且仍在选择时，Enter 才选行，且只记录引用。
	list       []uiprotocol.TaskSummaryOut
	listQuery  string
	listCursor int
	selecting  bool
	listReady  bool
	listGen    int
	listMatch  Match

	detail   *uiprotocol.TaskDetailOut
	events   []uiprotocol.TaskEventOut
	nextSeq  uint64
	ticks    int
	native   bool
	stage    string
	revision uint64
	// archivedEvents / archivedBeforeSeq 来自事件页的归档标记：较早事件已归档时，
	// 详情页必须明确说明当前只是未归档部分，不能把截断记录显示成完整历史。
	archivedEvents    uint64
	archivedBeforeSeq uint64
	subagentScroll    int
	runEvidenceOpen   bool
	runEvidenceScroll int

	goal     textinput.Model
	deadline textinput.Model
	field    int

	profileIdx   int
	workspaceIdx int
	readRefs     map[string]bool
	readCursor   int
	verifierIdx  int
	goalModeIdx  int

	action    taskAction
	addition  string
	canceling bool

	// pending 是界面内唯一的待提交命令槽；queryToken 与 queryInflight 构成详情页唯一的查询槽，
	// 详情与事件读取串行经过它，动作或切任务推进代次后旧回执一律过期。
	pending       pendingCommand
	queryToken    int
	queryInflight bool

	// navGen 是用户显式导航的代次：打开或切换任务、打开表单时推进。命令冻结时记下当时的代次，
	// 迟到回执据此只结算命令，不把用户的选择换回去。
	navGen int
	// writeTask 是有写命令在途的任务；它的详情与事件读取暂停到回执到达。
	writeTask string
	// retired 是因后台实例变化而退役的命令，连同冻结参数留作诊断；retiredInstance 是退役时的实例。
	retired         *pendingCommand
	retiredInstance string
	// backendChanged 为真表示固定实例客户端已拒绝来自其他实例的响应。界面不知道新实例标识，
	// 也不改绑；指引留在主页与详情页，直到固定实例的响应重新被采纳。
	backendChanged bool

	perm    uiprotocol.TaskPermissionOut
	permIdx int

	artifactRef    string
	artifactOffset uint64
	artifactData   string
	artifactEOF    bool
	artifactStack  []uint64

	cancels []context.CancelFunc
}

func newTaskState() taskState {
	input := textinput.New()
	input.Placeholder = "N@task 目标 / L@task 关键词 / V@task#id / U@agent#ref / G/add / G/esc"
	goal := textinput.New()
	goal.Prompt, goal.Placeholder = "", "编码目标"
	deadline := textinput.New()
	deadline.Prompt, deadline.Placeholder = "", "秒，留空或 0 表示不设时限"
	return taskState{input: input, goal: goal, deadline: deadline, readRefs: map[string]bool{}, goalOwnerIdx: taskGoalOwnerNew}
}

// 表单字段顺序。文本字段用输入框，其余字段用方向键选择后台提供的选项。
const (
	fieldGoal = iota
	fieldGoalOwner
	fieldProfile
	fieldWorkspace
	fieldReadRefs
	fieldVerifier
	fieldGoalMode
	fieldDeadline
	fieldCount
)

var fieldLabels = [fieldCount]string{
	fieldGoal:      "目标",
	fieldGoalOwner: "目标归属",
	fieldProfile:   "档位",
	fieldWorkspace: "可写工程",
	fieldReadRefs:  "只读参考",
	fieldVerifier:  "固定验收器",
	fieldGoalMode:  "Goal 模式",
	fieldDeadline:  "deadline 秒",
}

func fieldLabel(field int) string {
	if field >= 0 && field < fieldCount {
		return fieldLabels[field]
	}
	return "未知字段"
}

// newCommandID 生成幂等键。确认动作时生成一次并保存，重发复用同一个键。
func newCommandID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	id := "tui-" + hex.EncodeToString(buf)
	if len(id) > uiprotocol.TaskCommandIDMaxLen {
		id = id[:uiprotocol.TaskCommandIDMaxLen]
	}
	return id
}

type taskOptionsMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	out          uiprotocol.TasksOptionsOut
	err          error
}

type taskListMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	out          uiprotocol.TasksListOut
	err          error
}

type taskDetailMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	token        int
	taskID       string
	out          uiprotocol.TaskDetailOut
	err          error
}

type taskEventsMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	token        int
	taskID       string
	refresh      bool
	out          uiprotocol.TasksEventsOut
	err          error
}

type taskCommandMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	commandID    string
	commandGen   int64
	action       taskAction
	out          uiprotocol.TaskDetailOut
	goalStart    *uiprotocol.GoalsStartOut
	boardOut     *uiprotocol.BoardOut
	err          error
}

type taskArtifactMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	out          uiprotocol.ArtifactsGetOut
	err          error
}

type taskPollMsg struct {
	gen      int
	boundGen int
	taskID   string
}

// cancelTasks 只停 UI 轮询与在途请求，不取消后台任务。
func (m *model) cancelTasks() {
	for _, cancel := range m.tasks.cancels {
		cancel()
	}
	m.tasks.cancels = nil
}

// trackCancel 登记在途请求的取消函数，供退出时统一中止。
// 列表保持有界：超出上限时中止最早的请求，它的回执本来就已过期。
func (m *model) trackCancel(cancel context.CancelFunc) {
	m.tasks.cancels = append(m.tasks.cancels, cancel)
	if len(m.tasks.cancels) <= taskCancelLimit {
		return
	}
	oldest := m.tasks.cancels[0]
	m.tasks.cancels = m.tasks.cancels[1:]
	oldest()
}

func (m *model) startTaskOptions() tea.Cmd {
	gen := m.tasks.gen
	_, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	return callTaskRPC(m, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{},
		func(out uiprotocol.TasksOptionsOut, err error) tea.Msg {
			return taskOptionsMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS, out: out, err: err}
		})
}

// startTaskList 每次请求都推进列表代次：较早请求的回执一律丢弃，不会覆盖新输入对应的列表。
func (m *model) startTaskList(query string) tea.Cmd {
	m.tasks.listGen++
	gen := m.tasks.listGen
	_, _, expectedInst, _, boundGen := m.boardBackend()
	return callTaskRPC(m, uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{Query: query, Limit: taskListLimit},
		func(out uiprotocol.TasksListOut, err error) tea.Msg {
			return taskListMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, out: out, err: err}
		})
}

// takeTaskQuery 占用查询槽并推进代次：同一任务的详情与事件读取一次只在途一个，
// 推进代次后仍在途的旧回执到达时因代次不符被丢弃。
func (m *model) takeTaskQuery() (int, context.Context, context.CancelFunc) {
	m.tasks.queryToken++
	m.tasks.queryInflight = true
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	m.trackCancel(cancel)
	return m.tasks.queryToken, ctx, cancel
}

// invalidateTaskQuery 让在途的详情与事件回执过期，并释放查询槽。
func (m *model) invalidateTaskQuery() {
	m.tasks.queryToken++
	m.tasks.queryInflight = false
}

func (m *model) startTaskGet(taskID string) tea.Cmd {
	gen := m.tasks.gen
	client, _, expectedInst, _, boundGen := m.boardBackend()
	token, ctx, done := m.takeTaskQuery()
	return callRPC(ctx, done, client, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID},
		func(out uiprotocol.TaskDetailOut, err error) tea.Msg {
			return taskDetailMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, token: token, taskID: taskID, out: out, err: err}
		})
}

// startTaskEvents 读取一页事件；refresh 为真时本页链结束后串行再读一次详情，合成一次轮询结果。
func (m *model) startTaskEvents(taskID string, afterSeq uint64, refresh bool) tea.Cmd {
	gen := m.tasks.gen
	client, _, expectedInst, _, boundGen := m.boardBackend()
	token, ctx, done := m.takeTaskQuery()
	return callRPC(ctx, done, client, uiprotocol.FuncTasksEvents,
		uiprotocol.TasksEventsArgs{TaskID: taskID, AfterSeq: afterSeq, Limit: taskEventLimit},
		func(out uiprotocol.TasksEventsOut, err error) tea.Msg {
			return taskEventsMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, token: token, taskID: taskID, refresh: refresh, out: out, err: err}
		})
}

// taskInstanceID 返回写请求要绑定的后台实例。表单与命令来自当前已载入的选项或详情，
// 两者都没有时才退回显式绑定后台或握手得到的实例；它与幂等键 command_id 无关。
func (m *model) taskInstanceID() string {
	if m.tasks.optionsLoaded && m.tasks.options.Base.InstanceID != "" {
		return m.tasks.options.Base.InstanceID
	}
	if m.tasks.detail != nil && m.tasks.detail.Base.InstanceID != "" {
		return m.tasks.detail.Base.InstanceID
	}
	return m.boardInstanceID()
}

// startTaskCommand 发送命令槽里已冻结的参数：同一编号永远携带同一份快照。
func (m *model) startTaskCommand(p pendingCommand) tea.Cmd {
	gen := m.tasks.gen
	_, _, expectedInst, _, boundGen := m.boardBackend()
	m.holdTaskWrite(p.taskID)
	switch p.action {
	case actionStartGoal:
		return callTaskRPC(m, uiprotocol.FuncGoalsStart, p.args,
			func(out uiprotocol.GoalsStartOut, err error) tea.Msg {
				return taskCommandMsg{
					gen: gen, boundGen: boundGen, expectedInst: expectedInst,
					commandID: p.commandID, commandGen: p.gen, action: p.action, goalStart: &out, err: err,
				}
			})
	case actionAppendBoardGoal:
		return callTaskRPC(m, uiprotocol.FuncBoardApply, p.args,
			func(out uiprotocol.BoardOut, err error) tea.Msg {
				return taskCommandMsg{
					gen: gen, boundGen: boundGen, expectedInst: expectedInst,
					commandID: p.commandID, commandGen: p.gen, action: p.action, boardOut: &out, err: err,
				}
			})
	}
	return callTaskRPC(m, taskFuncName(p.action), p.args,
		func(out uiprotocol.TaskDetailOut, err error) tea.Msg {
			return taskCommandMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst,
				commandID: p.commandID, commandGen: p.gen, action: p.action, out: out, err: err,
			}
		})
}

func (m *model) startTaskArtifact(taskID, ref string, offset uint64) tea.Cmd {
	gen := m.tasks.gen
	_, _, expectedInst, _, boundGen := m.boardBackend()
	return callTaskRPC(m, uiprotocol.FuncArtifactsGet, uiprotocol.ArtifactsGetArgs{TaskID: taskID, Ref: ref, Offset: offset},
		func(out uiprotocol.ArtifactsGetOut, err error) tea.Msg {
			return taskArtifactMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, out: out, err: err}
		})
}

func (m *model) scheduleTaskPoll(gen int, taskID string) tea.Cmd {
	boundGen := m.boardBackendGen()
	return tea.Tick(taskPollInterval, func(time.Time) tea.Msg { return taskPollMsg{gen: gen, boundGen: boundGen, taskID: taskID} })
}

// noteReadFailure 是读取回执失败的统一出口，已显示的数据一律保留。固定实例客户端拒绝异实例
// 响应时留下持久指引；连接中断或超时只给条件提示，因为界面没有证据断言实例已变。
func (m *model) noteReadFailure(what string, err error) {
	m.err = err
	switch {
	case backendChanged(err):
		m.tasks.backendChanged = true
		m.status = backendChangedNotice
	case backendUnreachable(err):
		m.status = what + "：" + err.Error() + "；" + backendMaybeRestartedHint
	default:
		m.status = what + "：" + err.Error()
	}
}

// noteReadSuccess 在响应被采纳后清除错误。固定实例客户端只采纳固定实例的响应，所以实例变化
// 指引连同状态栏里的同一条一并撤下；这只说明后台重新应答，不改绑实例。退役命令的诊断留在页面上。
func (m *model) noteReadSuccess() {
	m.err = nil
	if m.tasks.backendChanged {
		m.tasks.backendChanged = false
		m.status = "已重新收到后台应答，实例变化指引已撤下；退役命令的结果仍需在任务记录核对"
	}
}

// applyTaskOptions 只在当前代次生效。
func (m *model) applyTaskOptions(msg taskOptionsMsg) {
	if msg.gen != m.tasks.gen || msg.boundGen != m.boardBackendGen() {
		return
	}
	if msg.err != nil {
		m.noteReadFailure("目标选项读取失败", msg.err)
		return
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.Base.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		m.tasks.backendChanged = true
		m.status = reason
		return
	}
	m.noteReadSuccess()
	firstLoad := !m.tasks.optionsLoaded
	m.tasks.options, m.tasks.optionsLoaded = msg.out, true
	if firstLoad && len(msg.out.Profiles) > 0 {
		if cur := m.selectedProfile(); cur == nil || !cur.Available {
			for i, p := range msg.out.Profiles {
				if p.Available {
					m.tasks.profileIdx = i
					break
				}
			}
		}
	}
	if m.mode == modeChat && m.chat.menu.active && m.chat.menu.match.Resource == ResAgent {
		m.refreshChatAgentMenu()
	}
	if m.tasks.retired == nil {
		m.status = "已载入档位、工程与验收器"
	}
}

// applyTaskList 只接受最近一次列表请求的回执。
func (m *model) applyTaskList(msg taskListMsg) {
	if msg.gen != m.tasks.listGen || msg.boundGen != m.boardBackendGen() {
		return
	}
	if msg.err != nil {
		m.tasks.selecting = false
		m.noteReadFailure("目标列表读取失败", msg.err)
		return
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.Base.InstanceID, "", nil); bad {
		m.tasks.selecting = false
		m.tasks.backendChanged = true
		m.status = reason
		return
	}
	m.noteReadSuccess()
	m.tasks.list, m.tasks.listReady = msg.out.Tasks, true
	m.tasks.listCursor = clampInt(m.tasks.listCursor, 0, max(len(m.tasks.list)-1, 0))
	m.status = fmt.Sprintf("持久目标 %d 个", len(m.tasks.list))
}

// applyTaskDetail 只接受当前查询代次的回执。修订号只增不减：低于当前修订的详情不覆盖
// 命令回执或较新的事件快照。
func (m *model) applyTaskDetail(msg taskDetailMsg) {
	if msg.gen != m.tasks.gen || msg.boundGen != m.boardBackendGen() || msg.taskID != m.tasks.taskID || !m.settleTaskQuery(msg.token) {
		return
	}
	if msg.err != nil {
		m.noteReadFailure("任务详情读取失败", msg.err)
		return
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.Base.InstanceID, "", nil); bad {
		m.tasks.backendChanged = true
		m.status = reason
		return
	}
	m.noteReadSuccess()
	out := msg.out
	if m.tasks.revision == 0 || out.Revision >= m.tasks.revision {
		m.tasks.detail, m.tasks.revision, m.tasks.stage = &out, out.Revision, out.Stage
		m.syncTaskBudgetFromDetail(&out, out.Base.InstanceID, "")
		if steerNotice, settled := m.reconcileTaskSteerFromTaskDetail(out); settled && steerNotice != "" {
			m.status = steerNotice
		}
		if reviewNotice, settled, _ := m.reconcileTaskReviewFromTaskDetail(out); settled && reviewNotice != "" {
			m.status = reviewNotice
		}
		m.syncOpenTaskReviewFromTaskDetail(out)
	}
	for i := range m.tasks.list {
		if m.tasks.list[i].TaskID == out.TaskID {
			m.tasks.list[i].Stage, m.tasks.list[i].Revision = m.tasks.stage, m.tasks.revision
		}
	}
}

// settleTaskQuery 报告回执是否仍属于当前查询；过期回执不释放查询槽，槽由推进代次的那次请求持有。
func (m *model) settleTaskQuery(token int) bool {
	if token != m.tasks.queryToken {
		return false
	}
	m.tasks.queryInflight = false
	return true
}

// applyTaskEvents 串行追加事件：按 Seq 去重，游标只增不减，修订号不回退。has_more 为真时
// 在同一查询槽里接着拉下一页，页面链结束后才按需读取详情，不会与定时请求并行。
func (m *model) applyTaskEvents(msg taskEventsMsg) tea.Cmd {
	if msg.gen != m.tasks.gen || msg.boundGen != m.boardBackendGen() || msg.taskID != m.tasks.taskID || !m.settleTaskQuery(msg.token) {
		return nil
	}
	if msg.err != nil {
		m.noteReadFailure("任务事件读取失败", msg.err)
		return nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.Base.InstanceID, "", nil); bad {
		m.tasks.backendChanged = true
		m.status = reason
		return nil
	}
	m.noteReadSuccess()
	if msg.out.ArchivedEvents > m.tasks.archivedEvents {
		m.tasks.archivedEvents = msg.out.ArchivedEvents
	}
	if msg.out.ArchivedBeforeSeq > m.tasks.archivedBeforeSeq {
		m.tasks.archivedBeforeSeq = msg.out.ArchivedBeforeSeq
	}
	for _, event := range msg.out.Events {
		if event.Seq <= m.tasks.nextSeq {
			continue
		}
		m.tasks.events = append(m.tasks.events, event)
		m.tasks.nextSeq = event.Seq
		if nativeSubAgentKind(event.Kind) {
			m.tasks.native = true
		}
	}
	if msg.out.NextSeq > m.tasks.nextSeq {
		m.tasks.nextSeq = msg.out.NextSeq
	}
	// 低于当前修订的页面只去重追加事件，修订与阶段都不退回。同一修订可以带新阶段：后台在
	// 执行器推进阶段时不递增修订号。新旧按查询槽的请求代次判定。
	if msg.out.Revision >= m.tasks.revision {
		m.tasks.revision = msg.out.Revision
		if msg.out.Stage != "" {
			m.tasks.stage = msg.out.Stage
		}
	}
	if m.tasks.detail != nil {
		m.tasks.detail.Revision, m.tasks.detail.Stage = m.tasks.revision, m.tasks.stage
	}
	if msg.out.HasMore {
		return m.startTaskEvents(msg.taskID, m.tasks.nextSeq, msg.refresh)
	}
	if msg.refresh {
		return m.startTaskGet(msg.taskID)
	}
	return nil
}

// nativeSubAgentKind 判断事件是否为后台上报的原生子 Agent 事件。
func nativeSubAgentKind(kind string) bool {
	return slices.Contains([]string{"sub_agent", "subagent", "child_agent", "agent_spawn"}, kind)
}

func taskCommandError(err error) string {
	code, status, ok := uiErrCode(err)
	if !ok {
		return "任务命令失败：" + err.Error()
	}
	switch code {
	case uiprotocol.CodeConflict, uiprotocol.CodeRevisionMismatch, uiprotocol.CodeInvalidState:
		return "任务命令被后台拒绝：" + code + "；界面将重新读取最新状态"
	case uiprotocol.CodeBusy:
		return "后台正忙，未接受本次命令"
	case uiprotocol.CodeCapabilityUnavailable:
		return "后台不提供该能力：" + code
	case uiprotocol.CodeInvalidArgument:
		return "请求参数不符合合同：" + err.Error()
	case uiprotocol.CodeNotFound:
		return "后台找不到该任务"
	}
	// 客户端把冲突类错误折叠成 Protocol，状态码仍是 409。
	if code == uiclient.CodeProtocol && status == 409 {
		return "任务状态已变化，请刷新后重试"
	}
	return "任务命令失败：" + err.Error()
}

// stateChanged 报告后台是否因为任务状态变化拒绝了本次命令。
func stateChanged(err error) bool {
	code, status, ok := uiErrCode(err)
	if !ok {
		return false
	}
	return code == uiprotocol.CodeConflict || code == uiprotocol.CodeRevisionMismatch ||
		code == uiprotocol.CodeInvalidState || (code == uiclient.CodeProtocol && status == 409)
}

// openTaskForm 打开表单并预填目标。edit 为真时表单用于改写已有任务的目标。
// 普通任务面板入口保留无归属提交；当前工程入口必须改用 openProjectTaskForm。
func (m *model) openTaskForm(goal string, edit bool) {
	m.tasks.navGen++
	m.tasks.boardBinding = nil
	m.tasks.projectEntry = false
	m.tasks.appendEntry = false
	m.tasks.appendConflict = nil
	m.tasks.goalOwners = nil
	m.tasks.goalOwnerIdx = taskGoalOwnerNew
	m.tasks.draftGoal = goal
	m.tasks.screen, m.tasks.field = taskScreenForm, fieldGoal
	m.tasks.goal.SetValue(goal)
	m.tasks.deadline.SetValue("")
	m.tasks.action = actionNone
	if edit {
		m.tasks.action = actionUpdate
	}
	m.focusTaskField()
	m.status = "按 Tab/Enter 逐项核对，至 deadline 秒后按 Enter 进入确认页"
}

// openProjectTaskForm 从当前工程（Ctrl+G、G/add）打开编码目标表单：
// 明确展示“新建目标 / 已有编码目标”的归属，禁止缺目标时静默退回无归属任务。
// appendEntry 为真时，选中已有目标表示追加到该目标；否则表示启动该目标。
func (m *model) openProjectTaskForm(goal, preferGoalID string, appendEntry bool) tea.Cmd {
	m.openTaskForm(goal, false)
	m.tasks.projectEntry = true
	m.tasks.appendEntry = appendEntry
	m.tasks.goalOwners = codingGoalOwners(m.board.data.Goals)
	m.tasks.goalOwnerIdx = defaultTaskGoalOwnerIdx(m.tasks.goalOwners, preferGoalID)
	m.applyTaskGoalOwner()
	m.focusTaskField()
	if m.tasks.goalOwnerIdx == taskGoalOwnerNew {
		m.status = "已从当前工程预填编码目标（未提交）；↑↓ 可选择新建任务或使用已有目标，确认执行后才会提交"
	} else {
		owner := m.tasks.goalOwners[m.tasks.goalOwnerIdx]
		m.status = fmt.Sprintf("已绑定当前工程已有目标 %s（r%d，未提交）；↑↓ 可改为新建任务，Esc 返回并保留原草稿",
			SafeText(owner.goalID), owner.revision)
	}
	var cmds []tea.Cmd
	if !m.board.loading {
		// 始终按当前绑定后台刷新一次当前工程目标，避免沿用其他工程或旧实例的看板快照。
		cmds = append(cmds, m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0))
	}
	cmds = append(cmds, textinput.Blink)
	return m.withTaskOptions(cmds...)
}

// openTaskDetail 打开任务详情并绑定新的 UI 代次。
func (m *model) openTaskDetail(taskID string) tea.Cmd {
	if strings.TrimSpace(taskID) == "" {
		m.status = "缺少任务标识"
		return nil
	}
	m.tasks.gen++
	m.tasks.navGen++
	m.resetTaskSteer(taskSteerOriginTaskDetail)
	m.resetTaskSteerReview(taskSteerOriginTaskDetail)
	m.tasks.appendConflict = nil
	m.tasks.taskID, m.tasks.screen = taskID, taskScreenDetail
	m.tasks.events, m.tasks.nextSeq, m.tasks.detail = nil, 0, nil
	m.tasks.archivedEvents, m.tasks.archivedBeforeSeq, m.tasks.subagentScroll = 0, 0, 0
	m.tasks.runEvidenceOpen, m.tasks.runEvidenceScroll = false, 0
	m.tasks.canceling, m.tasks.native, m.tasks.stage, m.tasks.revision = false, false, "", 0
	m.status = "正在打开任务 " + taskID
	m.invalidateTaskQuery()
	// 该任务有写命令在途时先不读：回执到达后按事件→详情重新读取，避免读到写之前的状态。
	if m.taskReadHeld(taskID) {
		return m.scheduleTaskPoll(m.tasks.gen, taskID)
	}
	return tea.Batch(m.startTaskGet(taskID), m.scheduleTaskPoll(m.tasks.gen, taskID))
}

func (m *model) selectedProfile() *uiprotocol.TaskProfileOut {
	return atPtr(m.tasks.options.Profiles, m.tasks.profileIdx)
}

func (m *model) selectedWorkspace() *uiprotocol.TaskWorkspaceOut {
	return atPtr(m.tasks.options.Workspaces, m.tasks.workspaceIdx)
}

func (m *model) selectedVerifier() *uiprotocol.TaskVerifierOut {
	return atPtr(m.tasks.options.Verifiers, m.tasks.verifierIdx)
}

func (m *model) goalModes() []string {
	if len(m.tasks.options.GoalModes) == 0 && m.tasks.options.Capabilities.NativeGoal {
		return []string{uiprotocol.TaskGoalHost}
	}
	return m.tasks.options.GoalModes
}

func (m *model) selectedGoalMode() string {
	mode, _ := atVal(m.goalModes(), m.tasks.goalModeIdx)
	return mode
}

func (m *model) currentReadRefs() []uiprotocol.TaskRefOut {
	if ws := m.selectedWorkspace(); ws != nil {
		return ws.ReadOnly
	}
	return nil
}

func (m *model) selectedReadRefs() []string {
	refs := []string{}
	for _, ref := range m.currentReadRefs() {
		if m.tasks.readRefs[ref.Ref] {
			refs = append(refs, ref.Ref)
		}
	}
	return refs
}

// formReady 报告确认页所需的字段是否齐备。
func (m *model) formReady() (bool, string) {
	if strings.TrimSpace(m.tasks.goal.Value()) == "" {
		return false, "目标为空"
	}
	profile := m.selectedProfile()
	if profile == nil {
		return false, "尚未选择档位"
	}
	if !profile.Available {
		return false, "该档位不可用：" + profile.UnavailableReason
	}
	workspace := m.selectedWorkspace()
	if workspace == nil {
		return false, "尚未选择可写工程"
	}
	verifier := m.selectedVerifier()
	if verifier == nil {
		return false, "尚未选择固定验收器"
	}
	required, registered := workspace.RequiredEvidenceByVerifier[verifier.Ref]
	if (m.tasks.boardBinding != nil || m.tasks.projectEntry) && len(workspace.EvidenceVerifiers) > 0 && !registered {
		return false, "所选验收档位尚未登记必验范围。"
	}
	if binding := m.tasks.boardBinding; binding != nil {
		if goal, found := m.boardGoalByID(binding.goalID); found {
			for _, check := range required {
				if !slices.ContainsFunc(goal.RequiredChecks, func(item uiprotocol.BoardRequiredCheck) bool {
					return item.ID == check.ID && item.VerifierRef == check.VerifierRef && item.Scope == check.Scope
				}) {
					return false, "原目标缺少档位必验项：" + SafeText(check.Label) + "；按 Esc 返回并编辑原目标。"
				}
			}
			for _, check := range goal.RequiredChecks {
				if !slices.ContainsFunc(workspace.EvidenceVerifiers, func(item uiprotocol.TaskEvidenceVerifierOut) bool {
					return item.Ref == check.VerifierRef && item.Checks[check.ID] == check.Scope
				}) {
					return false, "所选工程缺少原目标所需的检查：" + SafeText(check.Label)
				}
			}
		}
	}
	if m.selectedGoalMode() == "" {
		return false, "后台没有可用的 Goal 模式"
	}
	if _, err := m.deadlineSeconds(); err != nil {
		return false, err.Error()
	}
	return true, ""
}

const maxTaskDeadlineSeconds = math.MaxInt64 / int64(time.Second)

func (m *model) deadlineSeconds() (int, error) {
	text := strings.TrimSpace(m.tasks.deadline.Value())
	if text == "" {
		return 0, nil
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("deadline 只能是非负整数秒")
		}
	}
	raw, err := strconv.ParseInt(text, 10, 64)
	if err != nil || raw > maxTaskDeadlineSeconds || raw > int64(math.MaxInt) {
		return 0, fmt.Errorf("deadline 超出可表示的时长上限")
	}
	value := int(raw)
	if limit := m.tasks.options.Capabilities.MaxDeadlineSeconds; limit > 0 && value > limit {
		return 0, fmt.Errorf("deadline 超过后台上限 %d 秒", limit)
	}
	return value, nil
}

// confirmTaskAction 进入确认页；只有全部内容可见后才允许提交。
func (m *model) confirmTaskAction(action taskAction) tea.Cmd {
	if action == actionSubmit || action == actionStartGoal {
		if ready, reason := m.formReady(); !ready {
			m.status = "表单未就绪：" + reason
			return nil
		}
		planned := m.tasks.boardBinding != nil && m.tasks.boardBinding.plan != nil
		if action == actionStartGoal && !planned && (!m.tasks.projectEntry || m.tasks.boardBinding != nil) {
			m.status = "请在当前工程选择新建任务。要使用已有目标，请先从看板选中该目标，再确认执行。"
			return nil
		}
	} else if action == actionAppendBoardGoal {
		if c := m.tasks.appendConflict; c != nil && c.busyReason != "" {
			if g, ok := m.boardGoalByID(c.goalID); ok {
				m.status = fmt.Sprintf("目标 %s 关联任务%s；不能直接追加目标正文，已打开运行中调整，追加内容已保留。",
					SafeText(c.goalID), c.busyReason)
				return m.openTaskSteerForBoardGoal(g, c.addition)
			}
			m.status = "原目标已不在当前看板快照中，无法打开运行中调整；请刷新后重试"
			return nil
		}
		if reason, ready := m.appendConflictReady(); !ready {
			m.status = "追加未发送：" + reason
			return nil
		}
		if m.tasks.projectEntry && m.tasks.boardBinding != nil {
			if strings.TrimSpace(m.tasks.draftGoal) == "" {
				m.status = "表单未就绪：追加内容为空"
				return nil
			}
			// 运行中或待批的目标不能通过改原正文让当前审批或工作失去依据：交给现有运行中调整面板，
			// 由只读预览展示追加内容与生效时机，用户确认后才真正提交。
			if g, ok := m.boardGoalByID(m.tasks.boardBinding.goalID); ok {
				if reason, blocked := boardGoalAppendBlocked(g); blocked {
					m.status = fmt.Sprintf("目标 %s 关联任务%s；不能直接追加目标正文，已打开运行中调整，追加内容已保留。",
						SafeText(g.ID), reason)
					return m.openTaskSteerForBoardGoal(g, m.appendConflictAddition())
				}
			}
		} else {
			if m.tasks.taskID == "" || m.tasks.detail == nil {
				m.status = "当前没有打开的任务，请先用 V@task#id 打开详情"
				return nil
			}
			if _, _, _, ok := m.currentBoundCodingGoal(); !ok {
				m.status = "当前任务没有绑定看板编码目标，不能按目标追加；请改用 G/edit 或在看板修订目标"
				return nil
			}
			if !isGoalTaskTerminal(m.tasks.stage) {
				m.status = "目标关联任务仍在运行或待批；已打开运行中调整，追加内容已保留，确认后生效。"
				return m.openTaskSteerFromTaskDetail(taskSteerNaturalAdd, m.appendConflictAddition(), true)
			}
		}
	} else if action != actionNone && action != actionRespond {
		if action == actionRetry {
			if taskStopUnconfirmed(m.tasks.detail) {
				m.status = "停止未确认，按 Ctrl+R 只读核对原任务"
				return nil
			}
			if blocked, notice := m.taskRetryBlockedBySubagents(); blocked {
				m.status = notice
				return nil
			}
		}
		if m.tasks.taskID == "" || m.tasks.detail == nil {
			m.status = "当前没有打开的任务，请先用 V@task#id 打开详情"
			return nil
		}
		if action == actionUpdate || action == actionAppend {
			if m.taskRunning() {
				verb := "改写目标"
				if action == actionAppend {
					verb = "追加目标"
				}
				m.status = "任务正在运行，请先取消或等终态再" + verb
				return nil
			}
			if action == actionUpdate && strings.TrimSpace(m.tasks.goal.Value()) == "" {
				m.status = "表单未就绪：目标为空"
				return nil
			}
		}
	}
	args, ok := m.buildTaskArgs(action)
	if !ok || !m.freezePendingCommand(action, args, m.tasks.taskID) {
		return nil
	}
	m.tasks.action, m.tasks.screen = action, taskScreenConfirm
	m.tasks.planConfirmTop = 0
	m.status = "确认后才会发送上面的内容"
	if start, ok := args.(*uiprotocol.GoalsStartArgs); ok && start.ConfirmedPlanDigest != "" &&
		slices.Contains(m.boardCaps().Functions, uiprotocol.FuncTaskBudgetGet) {
		return m.startBoardPlanBudget(start)
	}
	return nil
}

// respondPermission 提交权限答复。答复绑定 run、授权代次与期望修订，参数在选择时冻结；
// 提交中再次打开权限页并确认只被消费，不会发出第二个答复。
func (m *model) respondPermission(option string) tea.Cmd {
	if m.tasks.detail == nil {
		m.status = "当前没有打开的任务"
		return nil
	}
	if m.tasks.pending.busy() {
		m.status = "上一条命令仍在提交或结果待确认；本次确认未发送"
		return nil
	}
	perm := m.tasks.perm
	args := &uiprotocol.TasksRespondArgs{
		TaskID: m.tasks.taskID, Run: perm.Run, GrantEpoch: perm.GrantEpoch,
		PermissionRef: perm.PermissionRef, OptionID: option, ExpectedRevision: m.tasks.revision,
	}
	if !m.freezePendingCommand(actionRespond, args, m.tasks.taskID) {
		return nil
	}
	return m.performTaskAction()
}

var taskHintTable = map[Operation]string{
	OpNew:   "新建任务，Enter 打开表单",
	OpList:  "列出持久目标，Enter 确认",
	OpView:  "打开目标详情，Enter 确认",
	OpRetry: "重试该目标，Enter 确认",
}

// taskHint 依据当前输入给出目标语法的提示，不发起任何请求。
func (m *model) taskHint() (Match, string) {
	value := m.tasks.input.Value()
	match, ok := MatchTaskCommand(value, byteOffset(value, m.tasks.input.Position()))
	if !ok {
		return Match{}, ""
	}
	switch {
	case match.Resource == ResTask:
		return match, taskHintTable[match.Operation]
	case match.Resource == "":
		return match, "对象名未输入完整：L@task 或 N@task；Enter 不会执行任何命令"
	case match.Resource == ResAgent && match.Operation == OpUse:
		return match, "只选择默认档位，不执行任何模型"
	}
	return match, ""
}

// enterTaskList 处理列表语法下的 Enter。显示中的列表对应当前输入且已载入时，Enter 只选行并
// 记录引用：不打开详情，不发任何目标命令。列表在途、已被取消或对应别的输入时，按当前输入重新列出。
func (m *model) enterTaskList(match Match) tea.Cmd {
	if m.tasks.selecting && match == m.tasks.listMatch {
		if !m.tasks.listReady {
			m.status = "正在列出持久目标"
			return nil
		}
		if len(m.tasks.list) == 0 {
			m.status = "没有匹配的目标"
			return nil
		}
		m.tasks.listCursor = clampInt(m.tasks.listCursor, 0, len(m.tasks.list)-1)
		id := m.tasks.list[m.tasks.listCursor].TaskID
		m.setRef(Ref{Operation: OpList, Resource: ResTask, Provider: "backend", ID: id})
		m.status = "已记录目标引用 " + id + "；用 V@task#" + id + " 打开详情，选行本身不查看也不执行"
		return nil
	}
	m.tasks.listMatch, m.tasks.listQuery = match, match.Query
	m.tasks.listCursor, m.tasks.listReady, m.tasks.selecting = 0, false, true
	m.status = "正在列出持久目标"
	return m.startTaskList(match.Query)
}

// syncTaskListSelection 在输入或光标变化后核对选择是否仍对应当前输入。列表是按某一刻的输入取回的，
// 输入一变，旧列表就不能再被 Enter 选中；它留在屏幕上仅供参考。
func (m *model) syncTaskListSelection() {
	value := m.tasks.input.Value()
	match, ok := MatchTaskCommand(value, byteOffset(value, m.tasks.input.Position()))
	if ok && match.Resource == ResTask && match.Operation == OpList && match == m.tasks.listMatch {
		return
	}
	m.tasks.selecting = false
}

// cancelTaskListSelection 取消选行并让在途的列表回执失效；输入草稿与已显示的列表都保留。
func (m *model) cancelTaskListSelection(status string) {
	m.tasks.listGen++
	m.tasks.selecting = false
	m.status = status
}

func (m *model) resolveTaskID(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if item, ok := atVal(m.tasks.list, m.tasks.listCursor); ok {
		return item.TaskID
	}
	return ""
}

// dispatchTaskCommand 把任务语法分派到具体动作。它只在 Enter 时调用，输入字符不会触发。
func (m *model) dispatchTaskCommand(match Match) tea.Cmd {
	if match.Resource == "" {
		m.status = "对象名未输入完整，未执行任何命令"
		return nil
	}
	if match.Resource == ResAgent && match.Operation == OpUse {
		return m.selectAgentProfile(match)
	}
	if match.Resource == ResTask {
		switch match.Operation {
		case OpNew:
			m.openTaskForm(match.Query, false)
			return nil
		case OpList:
			return m.enterTaskList(match)
		case OpView:
			return m.openTaskDetail(m.resolveTaskID(match.ExplicitID))
		case OpRetry:
			taskID := m.resolveTaskID(match.ExplicitID)
			if taskID == "" {
				m.status = "缺少任务标识"
				return nil
			}
			m.tasks.taskID = taskID
			m.tasks.gen++
			m.tasks.navGen++
			m.invalidateTaskQuery()
			m.status = "正在读取任务 " + taskID
			return tea.Batch(m.startTaskGet(taskID), m.scheduleTaskPoll(m.tasks.gen, taskID))
		}
	}
	m.status = notWiredNote(match.Operation, match.Resource)
	return nil
}

func (m *model) findProfileIdx(needle string, exact bool) int {
	lower := strings.ToLower(needle)
	for i, p := range m.tasks.options.Profiles {
		if (exact && p.Ref == needle) || (!exact && matchesNeedle(lower, p.Label, p.Ref, p.Agent)) {
			return i
		}
	}
	return -1
}

// selectAgentProfile 只记录默认档位，不启动任何模型。
func (m *model) selectAgentProfile(match Match) tea.Cmd {
	profiles := m.tasks.options.Profiles
	if len(profiles) == 0 {
		m.status = "后台没有登记可用的 Agent 档位"
		return m.startTaskOptions()
	}
	idx := -1
	if match.ExplicitID != "" {
		idx = m.findProfileIdx(match.ExplicitID, true)
		if idx < 0 {
			m.status = "后台没有该档位引用 " + match.ExplicitID
			return nil
		}
	} else if match.Query != "" {
		idx = m.findProfileIdx(match.Query, false)
	}
	if idx < 0 {
		m.status = "没有匹配的档位；请用 U@agent#ref 指定"
		return nil
	}
	m.tasks.profileIdx = idx
	profile := profiles[idx]
	if !profile.Available {
		m.status = "该档位不可用：" + profile.UnavailableReason
		return nil
	}
	m.status = "已选择默认档位 " + profile.Label + "；仅记录引用，不启动模型"
	return nil
}

// checkpointPauseSupported 返回后台是否支持检查点暂停/恢复；选项未载入前先看握手能力。
func (m *model) checkpointPauseSupported() (bool, string) {
	if m.tasks.optionsLoaded {
		return m.tasks.options.Capabilities.CheckpointPause, m.tasks.options.Capabilities.Reason
	}
	tc := m.boardCaps().Tasks
	return tc.CheckpointPause, tc.Reason
}

// dispatchGoalCommand 把 G/ 动作接到目标命令上。G/add 没有当前目标时新建、有目标时追加；
// 两者的写入都先进入确认页，这里不直接发送请求。
func (m *model) dispatchGoalCommand(cmd GoalCommand) tea.Cmd {
	if !m.boardCaps().Tasks.ExecutionAvailable {
		m.status = m.taskUnavailableNotice("G/" + string(cmd.Verb))
		return nil
	}
	switch cmd.Verb {
	case GoalAdd:
		content := strings.TrimSpace(cmd.Content)
		if content == "" {
			return m.openProjectTaskForm("", "", true)
		}
		if m.tasks.taskID == "" {
			if goalID, rev, _, ok := m.selectedCodingGoal(); ok {
				if g, found := m.boardGoalByID(goalID); found {
					if reason, blocked := boardGoalAppendBlocked(g); blocked {
						m.status = fmt.Sprintf("目标 %s 关联任务%s；G/add 将打开运行中调整，确认后生效，不直接改写目标正文。",
							SafeText(goalID), reason)
						return m.openTaskSteerForBoardGoal(g, content)
					}
				}
				cmd := m.openProjectTaskForm(content, goalID, true)
				m.status = fmt.Sprintf("G/add 将追加到看板当前目标 %s（r%d）；确认后更新目标正文与修订，不另建任务", SafeText(goalID), rev)
				return cmd
			}
			cmd := m.openProjectTaskForm(content, "", true)
			m.status = "没有当前目标，已预填新建表单；↑↓ 可选择新建任务或使用已有目标，逐项核对至 deadline 后按 Enter 进入确认页"
			return cmd
		}
		if m.tasks.detail == nil {
			m.status = "目标 " + m.tasks.taskID + " 的详情尚未读到，无法追加；请等待读取完成或用 V@task#id 重新打开，不会另建目标"
			return nil
		}
		if goalID, rev, _, ok := m.currentBoundCodingGoal(); ok {
			m.tasks.addition = content
			m.status = fmt.Sprintf("当前任务绑定看板目标 %s（r%d）；G/add 将追加到该目标，不直接改任务。", SafeText(goalID), rev)
			return m.confirmTaskAction(actionAppendBoardGoal)
		}
		if m.hasBoundCodingGoalRef() {
			m.status = "当前任务绑定看板目标但缺少有效修订；请刷新看板后重试，不会另建目标或直接改任务"
			return nil
		}
		m.tasks.addition = content
		return m.confirmTaskAction(actionAppend)
	case GoalEdit:
		if m.tasks.taskID == "" || m.tasks.detail == nil {
			m.status = "当前没有打开的目标；请先用 V@task#id 打开详情再编辑"
			return nil
		}
		editText := firstNonEmpty(cmd.Content, m.tasks.detail.Goal)
		if !isGoalTaskTerminal(m.tasks.stage) {
			m.status = "目标正在运行或待批；已打开运行中调整表单，输入已保留，确认后才生效"
			return m.openTaskSteerFromTaskDetail(taskSteerNaturalAdd, editText, true)
		}
		if goalID, rev, _, ok := m.currentBoundCodingGoal(); ok {
			m.status = fmt.Sprintf("已从当前入口打开看板目标 %s（r%d）的编辑表单；输入已保留", SafeText(goalID), rev)
			return m.openBoardGoalEditForEntry(goalID, editText)
		}
		m.openTaskForm(editText, true)
		return nil
	case GoalOff, GoalOn:
		label, act := "暂停", actionPause
		if cmd.Verb == GoalOn {
			label, act = "恢复", actionResume
		}
		if ok, reason := m.checkpointPauseSupported(); !ok {
			m.status = "后台不提供检查点" + label + "能力：" + reason
			return nil
		}
		return m.confirmTaskAction(act)
	case GoalCancel:
		return m.confirmTaskAction(actionCancel)
	}
	m.status = cmd.Note()
	return nil
}

// handleTaskKey 是任务界面的键位分派。
func (m *model) handleTaskKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.tasks.screen {
	case taskScreenForm:
		return m.handleTaskFormKey(msg)
	case taskScreenConfirm:
		return m.handleTaskConfirmKey(msg)
	case taskScreenPermission:
		return m.handleTaskPermissionKey(msg)
	case taskScreenArtifact:
		return m.handleTaskArtifactKey(msg)
	case taskScreenDetail:
		return m.handleTaskDetailKey(msg)
	}
	return m.handleTaskHomeKey(msg)
}

func (m *model) leaveTaskToOrigin(boardNotice, chatNotice, homeNotice string, blurForm bool) tea.Cmd {
	m.tasks.projectEntry = false
	m.tasks.appendEntry = false
	m.tasks.appendConflict = nil
	m.tasks.goalOwners = nil
	m.tasks.goalOwnerIdx = taskGoalOwnerNew
	m.tasks.boardBinding = nil
	if m.tasks.returnToBoard {
		return m.returnToBoard(boardNotice, false)
	}
	if m.tasks.returnToChat {
		m.returnToChat(chatNotice)
		return textinput.Blink
	}
	m.tasks.boardBinding = nil
	m.tasks.projectEntry = false
	m.tasks.appendEntry = false
	m.tasks.appendConflict = nil
	m.tasks.goalOwners = nil
	m.tasks.goalOwnerIdx = taskGoalOwnerNew
	m.tasks.screen = taskScreenHome
	if blurForm {
		m.tasks.goal.Blur()
		m.tasks.deadline.Blur()
	}
	m.tasks.input.Focus()
	m.status = homeNotice
	return nil
}

func (m *model) handleTaskHomeKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// 主页输入框接收全部普通字符；全局动作只用组合键。
	switch key := msg.String(); key {
	case "ctrl+c":
		return m, m.quit()
	case "up", "down":
		m.tasks.listCursor = clampInt(m.tasks.listCursor+stepDir(key == "up"), 0, max(len(m.tasks.list)-1, 0))
		return m, nil
	case "enter":
		// 新命令优先：G/ 与 N@task、V@task 等照常分派，不会选中之前列表里的行。
		value := m.tasks.input.Value()
		if goal, ok := ParseGoalCommand(value); ok {
			return m, m.dispatchGoalCommand(goal)
		}
		if match, ok := MatchTaskCommand(value, byteOffset(value, m.tasks.input.Position())); ok && match.Resource == ResTask && match.Operation == OpList {
			return m, m.enterTaskList(match)
		}
		if match, hint := m.taskHint(); hint != "" {
			return m, m.dispatchTaskCommand(match)
		}
		if strings.TrimSpace(value) == "" {
			m.status = "没有可选择的任务"
		} else {
			m.status = "输入 N@task、L@task、V@task#id 或 G/ 命令"
		}
		return m, nil
	case "esc":
		if m.tasks.selecting || !m.tasks.unified {
			m.cancelTaskListSelection("已取消搜索，保留输入草稿")
			return m, nil
		}
		m.returnToChat("已返回统一输入；当前对话与草稿已保留。")
		return m, textinput.Blink
	case "ctrl+r":
		m.tasks.listReady = false
		return m, m.startTaskList(m.tasks.listQuery)
	case "ctrl+s":
		return m, m.openPendingCheck()
	}
	var cmd tea.Cmd
	m.tasks.input, cmd = m.tasks.input.Update(msg)
	m.syncTaskListSelection()
	if _, hint := m.taskHint(); hint != "" {
		m.status = hint
	}
	return m, cmd
}

func (m *model) handleTaskFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key := msg.String(); key {
	case "ctrl+c":
		return m, m.quit()
	case "tab", "shift+tab":
		step := 1
		if key == "shift+tab" {
			step = fieldCount - 1
		}
		m.focusNextTaskField(step)
		return m, nil
	case "up", "down":
		m.moveTaskField(stepDir(key == "up"))
		return m, nil
	case " ":
		if m.tasks.field == fieldReadRefs {
			m.toggleReadRef()
			return m, nil
		}
	case "enter":
		if m.tasks.field == fieldDeadline {
			act := m.taskFormConfirmAction()
			return m, m.confirmTaskAction(act)
		}
		m.focusNextTaskField(1)
		return m, nil
	case "esc":
		return m, m.leaveTaskToOrigin(
			"已取消编码任务表单，返回看板当前目标，未提交任何内容。",
			"已离开目标表单，未提交任何内容；原草稿已保留。",
			"已离开表单，未提交任何内容", true)
	}
	var cmd tea.Cmd
	switch m.tasks.field {
	case fieldGoal:
		if m.tasks.boardBinding != nil {
			m.status = "已绑定看板目标不可在此修改；请按 Esc 回看板按 e 编辑"
			return m, nil
		}
		m.tasks.goal, cmd = m.tasks.goal.Update(msg)
		if m.tasks.projectEntry {
			m.tasks.draftGoal = m.tasks.goal.Value()
		}
	case fieldDeadline:
		m.tasks.deadline, cmd = m.tasks.deadline.Update(msg)
	}
	return m, cmd
}

// taskFormConfirmAction 按表单来源与归属决定确认页要发送的动作：
// 当前工程新建目标走 ui.goals.start；G/add 选中已有目标走看板目标追加；
// 其余沿用 ui.tasks.submit（含 F2 绑定目标）。
func (m *model) taskFormConfirmAction() taskAction {
	if m.tasks.action == actionUpdate {
		return actionUpdate
	}
	if m.tasks.boardBinding != nil && m.tasks.boardBinding.plan != nil {
		return actionStartGoal
	}
	if !m.tasks.projectEntry {
		return actionSubmit
	}
	if m.tasks.appendEntry && m.tasks.boardBinding != nil {
		return actionAppendBoardGoal
	}
	if m.tasks.boardBinding == nil {
		return actionStartGoal
	}
	return actionSubmit
}

// focusNextTaskField 按方向移动表单焦点；非当前工程入口不展示也不进入“目标归属”字段。
func (m *model) focusNextTaskField(delta int) {
	for i := 0; i < fieldCount; i++ {
		m.tasks.field = (m.tasks.field + delta + fieldCount) % fieldCount
		if m.tasks.field != fieldGoalOwner || m.tasks.projectEntry {
			break
		}
	}
	m.focusTaskField()
}

func (m *model) focusTaskField() {
	m.tasks.goal.Blur()
	m.tasks.deadline.Blur()
	if m.tasks.field == fieldGoal && m.tasks.boardBinding == nil {
		m.tasks.goal.Focus()
	} else if m.tasks.field == fieldDeadline {
		m.tasks.deadline.Focus()
	}
}

func (m *model) moveTaskField(delta int) {
	switch m.tasks.field {
	case fieldGoalOwner:
		m.cycleTaskGoalOwner(delta)
	case fieldProfile:
		m.tasks.profileIdx = clampInt(m.tasks.profileIdx+delta, 0, max(len(m.tasks.options.Profiles)-1, 0))
	case fieldWorkspace:
		m.tasks.workspaceIdx = clampInt(m.tasks.workspaceIdx+delta, 0, max(len(m.tasks.options.Workspaces)-1, 0))
		m.tasks.readRefs, m.tasks.readCursor = map[string]bool{}, 0
	case fieldReadRefs:
		m.tasks.readCursor = clampInt(m.tasks.readCursor+delta, 0, max(len(m.currentReadRefs())-1, 0))
	case fieldVerifier:
		m.tasks.verifierIdx = clampInt(m.tasks.verifierIdx+delta, 0, max(len(m.tasks.options.Verifiers)-1, 0))
	case fieldGoalMode:
		m.tasks.goalModeIdx = clampInt(m.tasks.goalModeIdx+delta, 0, max(len(m.goalModes())-1, 0))
	}
}

func (m *model) toggleReadRef() {
	refs := m.currentReadRefs()
	if len(refs) == 0 {
		m.status = "该工程没有登记只读参考"
		return
	}
	m.tasks.readCursor = clampInt(m.tasks.readCursor, 0, len(refs)-1)
	ref := refs[m.tasks.readCursor].Ref
	if m.tasks.readRefs[ref] {
		delete(m.tasks.readRefs, ref)
		m.status = "已取消只读参考 " + ref
		return
	}
	m.tasks.readRefs[ref] = true
	m.status = "已勾选只读参考 " + ref
}

func (m *model) handleTaskConfirmKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c", "q":
		return m, m.quit()
	case "up", "down", "pgup", "pgdown":
		if m.isPlanningConfirmation() {
			key := msg.String()
			delta := stepDir(key == "up" || key == "pgup")
			if key == "pgup" || key == "pgdown" {
				delta *= m.planConfirmPage()
			}
			m.tasks.planConfirmTop = clampInt(m.tasks.planConfirmTop+delta, 0, m.maxPlanConfirmTop())
		}
		return m, nil
	case "enter":
		if !m.taskConfirmFullyVisible() {
			m.status = "窗口过小，无法完整显示待发送内容；请放大终端后再确认"
			if m.isPlanningConfirmation() {
				m.status = "请用方向键或翻页键查看其余规划和执行条件。"
			}
			return m, nil
		}
		return m, m.performTaskAction()
	case "esc":
		if m.tasks.pending.busy() {
			// 请求已经发出：离开只结束界面等待，后台可能继续执行，不能说成已撤销。
			waitNotice := "已停止等待；命令已发送，后台可能继续执行，未撤销；Ctrl+S 回到核对页"
			return m, m.leaveTaskToOrigin(
				"已停止等待，返回看板当前目标；命令已发送，后台可能继续执行，未撤销（可按 Esc 回对话后 Ctrl+S 核对）。",
				waitNotice, waitNotice, false)
		}
		m.retirePendingCommand()
		m.tasks.action = actionNone
		return m, m.leaveTaskToOrigin(
			"已取消提交，返回看板当前目标，未发送任何内容。",
			"已取消，未发送任何内容；原草稿已保留。",
			"已取消，未发送任何内容", false)
	}
	return m, nil
}

// taskConfirmFullyVisible 判断确认页能否完整显示待发送内容；不能时不提供提交。
func (m *model) taskConfirmFullyVisible() bool {
	if m.isPlanningConfirmation() {
		return m.listHeight() > 3 && m.tasks.planConfirmTop >= m.maxPlanConfirmTop()
	}
	return len(m.taskConfirmLines())+2 <= m.listHeight()
}

func (m *model) isPlanningConfirmation() bool {
	args, ok := m.tasks.pending.args.(*uiprotocol.GoalsStartArgs)
	return ok && args.ConfirmedPlanDigest != ""
}

func (m *model) planConfirmPage() int { return max(m.listHeight()-2, 1) }

func (m *model) maxPlanConfirmTop() int {
	return max(len(m.taskConfirmLines())-m.planConfirmPage(), 0)
}

func (m *model) handleTaskPermissionKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key := msg.String(); key {
	case "ctrl+c", "q":
		return m, m.quit()
	case "up", "down":
		m.tasks.permIdx = clampInt(m.tasks.permIdx+stepDir(key == "up"), 0, 1)
		return m, nil
	case "enter":
		option := permissionOptions()[clampInt(m.tasks.permIdx, 0, 1)]
		m.tasks.screen = taskScreenDetail
		return m, m.respondPermission(option)
	case "esc":
		m.tasks.screen = taskScreenDetail
		m.status = "未答复权限请求；后台会继续等待"
		return m, nil
	}
	// 普通字符键不构成同意，也不构成拒绝。
	return m, nil
}

func (m *model) handleTaskDetailKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, m.quit()
	case "esc":
		if m.tasks.runEvidenceOpen {
			m.tasks.runEvidenceOpen = false
			return m, nil
		}
		if m.tasks.returnToBoard {
			return m, m.returnToBoard("已返回看板当前目标（后台编码任务继续运行，可按 v 随时回看）。", true)
		}
		m.tasks.screen, m.tasks.returnToChat = taskScreenHome, false
		m.tasks.input.Focus()
		if m.tasks.unified {
			m.status = "已关闭目标详情；后台目标继续运行；再按 Esc 返回统一输入"
		} else {
			m.status = "已关闭详情；后台目标继续运行"
		}
		return m, nil
	case "enter":
		value := m.tasks.input.Value()
		if goal, ok := ParseGoalCommand(value); ok {
			return m, m.dispatchGoalCommand(goal)
		}
		if match, hint := m.taskHint(); hint != "" {
			return m, m.dispatchTaskCommand(match)
		}
		if parseTaskSteerReviewNaturalInput(value) && taskHasAnySteerReview(m.tasks.detail) {
			return m, m.openTaskSteerReviewFromTaskDetail(true)
		}
		if kind, payload, ok := parseTaskSteerNaturalInput(value); ok {
			return m, m.openTaskSteerFromTaskDetail(kind, payload, true)
		}
		if m.tasks.pending.busy() && strings.TrimSpace(value) == "" {
			return m, m.openPendingCheck()
		}
		m.status = "按 Ctrl+T 运行中补充要求/调整模型，或输入 G/ 命令、V@task#id"
		return m, nil
	case "ctrl+t":
		raw := m.tasks.input.Value()
		if kind, payload, ok := parseTaskSteerNaturalInput(raw); ok {
			return m, m.openTaskSteerFromTaskDetail(kind, payload, true)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			if _, isGoalCmd := ParseGoalCommand(raw); !isGoalCmd {
				if _, isSel := MatchTaskCommand(raw, len(raw)); !isSel {
					return m, m.openTaskSteerFromTaskDetail(taskSteerNaturalAdd, trimmed, true)
				}
			}
		}
		return m, m.openTaskSteerFromTaskDetail(taskSteerNaturalAdd, "", false)
	case "ctrl+p":
		if m.review.uncertain && m.review.binding.origin == taskSteerOriginTaskDetail {
			return m, m.openTaskSteerReviewFromTaskDetail(false)
		}
		if m.tasks.detail != nil && taskHasPendingSteerReview(m.tasks.detail) {
			return m, m.openTaskSteerReviewFromTaskDetail(false)
		}
		if m.tasks.detail == nil || len(m.tasks.detail.Pending) == 0 {
			m.status = "当前没有待答复的权限请求"
			return m, nil
		}
		m.tasks.perm, m.tasks.permIdx, m.tasks.screen = m.tasks.detail.Pending[0], 0, taskScreenPermission
		m.status = "选择允许一次或拒绝；普通字符键不构成同意"
		return m, nil
	case "ctrl+o":
		return m, m.openFirstArtifact()
	case "f7":
		m.tasks.runEvidenceOpen = !m.tasks.runEvidenceOpen
		return m, nil
	case "pgup", "pgdown":
		if m.tasks.runEvidenceOpen {
			pageSize := max(m.listHeight()-3, 1)
			shift := pageSize
			if msg.String() == "pgup" {
				shift = -shift
			}
			m.tasks.runEvidenceScroll = clampInt(m.tasks.runEvidenceScroll+shift, 0, max(len(m.taskRunEvidenceRows())-pageSize, 0))
			return m, nil
		}
		if m.scrollTaskSubagents(msg.String()) {
			return m, nil
		}
	case "ctrl+r":
		m.status = "正在只读核对原任务"
		if blocked, notice := m.taskRetryBlockedBySubagents(); blocked {
			m.status = notice
		}
		if m.tasks.queryInflight || m.taskReadHeld(m.tasks.taskID) {
			return m, nil
		}
		return m, m.startTaskEvents(m.tasks.taskID, m.tasks.nextSeq, true)
	case "alt+r":
		return m, m.confirmTaskAction(actionRetry)
	case "ctrl+s":
		return m, m.openPendingCheck()
	}
	// 详情输入框接收全部普通字符，Enter 才分派命令。
	var cmd tea.Cmd
	m.tasks.input, cmd = m.tasks.input.Update(msg)
	return m, cmd
}

func (m *model) openFirstArtifact() tea.Cmd {
	if m.tasks.detail == nil || len(m.tasks.detail.Artifacts) == 0 {
		m.status = "当前任务没有可查看的冻结产物"
		return nil
	}
	ref := m.tasks.detail.Artifacts[0].Ref
	if ref == "" {
		m.status = "产物引用为空，无法读取"
		return nil
	}
	m.tasks.artifactRef, m.tasks.artifactOffset, m.tasks.artifactData = ref, 0, ""
	m.tasks.artifactEOF, m.tasks.artifactStack, m.tasks.screen = false, nil, taskScreenArtifact
	return m.startTaskArtifact(m.tasks.taskID, ref, 0)
}

func (m *model) handleTaskArtifactKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c", "q":
		return m, m.quit()
	case "esc":
		m.tasks.screen, m.status = taskScreenDetail, "已返回任务详情"
		return m, nil
	case "n":
		if m.tasks.artifactEOF {
			m.status = "已经是最后一页"
			return m, nil
		}
		m.tasks.artifactStack = append(m.tasks.artifactStack, m.tasks.artifactOffset)
		return m, m.startTaskArtifact(m.tasks.taskID, m.tasks.artifactRef, m.tasks.artifactOffset)
	case "p":
		if len(m.tasks.artifactStack) == 0 {
			m.status = "已经是第一页"
			return m, nil
		}
		last := len(m.tasks.artifactStack) - 1
		offset := m.tasks.artifactStack[last]
		m.tasks.artifactStack = m.tasks.artifactStack[:last]
		return m, m.startTaskArtifact(m.tasks.taskID, m.tasks.artifactRef, offset)
	}
	return m, nil
}

// applyTaskArtifact 只在当前代次生效。
func (m *model) applyTaskArtifact(msg taskArtifactMsg) {
	if msg.gen != m.tasks.gen || msg.boundGen != m.boardBackendGen() {
		return
	}
	if msg.err != nil {
		m.noteReadFailure("产物读取失败", msg.err)
		return
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.Base.InstanceID, "", nil); bad {
		m.tasks.backendChanged = true
		m.status = reason
		return
	}
	m.noteReadSuccess()
	m.tasks.artifactData, m.tasks.artifactOffset, m.tasks.artifactEOF = msg.out.Data, msg.out.NextOffset, msg.out.EOF
	tail := "还有下一页"
	if msg.out.EOF {
		tail = "已到末尾"
	}
	m.status = fmt.Sprintf("产物 %s · 偏移 %d · %s", msg.out.Ref, msg.out.NextOffset, tail)
}

// pollTasks 是详情页的每秒轮询。只有一条 tick 链；查询槽仍被占用时本轮不再发请求，
// 只续约下一次 tick，慢请求不会重叠。详情读取在一页事件链之后串行进行。
func (m *model) pollTasks(msg taskPollMsg) (tea.Model, tea.Cmd) {
	if msg.gen != m.tasks.gen || msg.boundGen != m.boardBackendGen() || msg.taskID != m.tasks.taskID || m.mode != modeTasks || m.tasks.screen != taskScreenDetail {
		return m, nil
	}
	m.tasks.ticks++
	cmds := []tea.Cmd{m.scheduleTaskPoll(msg.gen, msg.taskID)}
	// 该任务有写命令在途：本轮只续约 tick，不读状态；回执结算后按事件→详情重新读取。
	if !m.tasks.queryInflight && !m.taskReadHeld(msg.taskID) {
		// 请求排在续约 tick 之前：串行执行器里下一次 tick 不会抢在本轮请求前触发。
		cmds = append([]tea.Cmd{m.startTaskEvents(msg.taskID, m.tasks.nextSeq, m.tasks.ticks%taskDetailEvery == 0)}, cmds...)
	}
	return m, tea.Batch(cmds...)
}

// permissionOptions 是固定的两个选项：只允许本次，或拒绝。
func permissionOptions() []string {
	return []string{uiprotocol.TaskPermissionAllowOnce, uiprotocol.TaskPermissionReject}
}

var runningTaskStages = map[string]bool{
	"starting": true, "running": true, "executing": true, "pending": true,
	"preparing": true, "queued": true, "freezing": true, "verifying": true,
	"pause_requested": true, "cancel_requested": true, "reconciling": true,
}

// taskRunning 判断任务是否仍在运行中。运行中不允许改写或追加目标。
func (m *model) taskRunning() bool { return runningTaskStages[m.tasks.stage] }
