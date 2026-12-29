package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// commandPhase 是一条已确认命令在界面内的生命周期：确认 → 提交中 → 已接受（继续观察）
// 或结果待确认。它只描述前端等待，后台是否执行仍以后台回执为准。
type commandPhase int

const (
	commandNone commandPhase = iota
	commandConfirming
	commandSubmitting
	commandUncertain
	commandMonitoring
)

// taskActionSpec 集中声明任务写动作的协议方法、显示名称、确认提示与成功回执文案。
type taskActionSpec struct {
	fn            string
	label         string
	okStatus      string
	confirmPrefix string
	confirmDetail string
}

var taskActionSpecs = map[taskAction]taskActionSpec{
	actionSubmit: {uiprotocol.FuncTasksSubmit, "新建任务", "", "", ""},
	actionStartGoal: {uiprotocol.FuncGoalsStart, "确认执行", "任务已创建并开始执行", "",
		"将在当前工程建立持久议题与目标，绑定 teda/coding 套件并启动独立验收的编码任务"},
	actionAppendBoardGoal: {uiprotocol.FuncBoardApply, "追加看板目标", "已追加到看板目标，请按新修订重新提交编码任务", "追加到看板目标：",
		"将更新目标正文与修订；原编码任务不自动继续，需要按新修订重新提交"},
	actionCancel:  {uiprotocol.FuncTasksCancel, "取消目标", "已请求取消，等待后台确认清理", "取消目标：", "取消先进入 cancel_requested，后台确认清理后才显示已取消"},
	actionRetry:   {uiprotocol.FuncTasksRetry, "重试目标", "已重试，后台已产生新的运行", "重试目标：", ""},
	actionUpdate:  {uiprotocol.FuncTasksUpdate, "改写目标", "目标已更新，后台已产生新的修订", "改写目标：", ""},
	actionAppend:  {uiprotocol.FuncTasksAppend, "追加目标", "目标已更新，后台已产生新的修订", "追加目标：", ""},
	actionPause:   {uiprotocol.FuncTasksPause, "暂停目标", "已请求暂停，等待后台确认", "暂停目标：", "后台暂停会停止当前运行并冻结检查点，不恢复原生会话"},
	actionResume:  {uiprotocol.FuncTasksResume, "继续目标", "已请求继续，后台将基于检查点新建运行", "继续目标：", "后台继续会基于检查点新建运行，不恢复原生会话"},
	actionRespond: {uiprotocol.FuncTasksRespond, "答复权限", "权限答复已提交", "", ""},
}

func taskFuncName(action taskAction) string {
	if spec, ok := taskActionSpecs[action]; ok {
		return spec.fn
	}
	return uiprotocol.FuncTasksGet
}

func taskActionLabel(action taskAction) string {
	if spec, ok := taskActionSpecs[action]; ok {
		return spec.label
	}
	return "无命令"
}

// pendingCommand 是界面内唯一的待提交命令槽。参数在确认时冻结；之后的任何重发都只使用
// 同一个编号和同一份快照，不按目标文本去重。真正的新意图另建新槽、新编号。
// 每次发送都由用户在确认页按 Enter 发起，没有自动重试，所以不设次数上限：attempts 只用于展示。
// navGen 记下冻结时用户所在的导航代次；迟到回执据此判断用户是否已经另选任务。
type pendingCommand struct {
	phase          commandPhase
	gen            int64
	action         taskAction
	commandID      string
	args           any
	instance       string
	taskID         string
	navGen         int
	attempts       int
	appendCombined string
}

// busy 报告命令尚未归属：提交中或结果待确认时不能悄悄换成新命令。
func (p pendingCommand) busy() bool {
	return p.phase == commandSubmitting || p.phase == commandUncertain
}

// sealTaskArgs 把幂等键与后台实例写入冻结参数；之后不再重算。
func sealTaskArgs(args any, commandID, instance string) {
	switch a := args.(type) {
	case *uiprotocol.TasksSubmitArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.GoalsStartArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.BoardApplyArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.TasksRespondArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.TasksCancelArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.TasksRetryArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.TasksUpdateArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.TasksAppendArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.TasksPauseArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	case *uiprotocol.TasksResumeArgs:
		a.CommandID, a.ExpectedBackendInstanceID = commandID, instance
	}
}

// inspectFrozenArgs 从冻结参数中提取展示用的动作、任务标识、目标与追加文本。
func inspectFrozenArgs(args any, action taskAction, taskID, goal, addition string) (taskAction, string, string, string) {
	switch frozen := args.(type) {
	case *uiprotocol.TasksSubmitArgs:
		return actionSubmit, "", frozen.Goal, addition
	case *uiprotocol.GoalsStartArgs:
		return actionStartGoal, "", frozen.Draft.Objective, addition
	case *uiprotocol.BoardApplyArgs:
		return actionAppendBoardGoal, frozen.GoalID, frozen.Objective, addition
	case *uiprotocol.TasksCancelArgs:
		return actionCancel, frozen.TaskID, goal, addition
	case *uiprotocol.TasksRetryArgs:
		return actionRetry, frozen.TaskID, goal, addition
	case *uiprotocol.TasksUpdateArgs:
		return actionUpdate, frozen.TaskID, frozen.Goal, addition
	case *uiprotocol.TasksAppendArgs:
		return actionAppend, frozen.TaskID, goal, frozen.Addition
	case *uiprotocol.TasksPauseArgs:
		return actionPause, frozen.TaskID, goal, addition
	case *uiprotocol.TasksResumeArgs:
		return actionResume, frozen.TaskID, goal, addition
	}
	return action, taskID, goal, addition
}

// buildTaskArgs 按动作从当前表单与详情组装类型化参数，只在确认时调用一次。
func (m *model) buildTaskArgs(action taskAction) (any, bool) {
	tid, rev := m.tasks.taskID, m.tasks.revision
	switch action {
	case actionSubmit:
		if m.tasks.projectEntry && m.tasks.boardBinding == nil {
			m.status = "当前工程入口缺少目标归属：请选择新建目标或已有编码目标，不能退回无归属任务"
			return nil, false
		}
		deadline, err := m.deadlineSeconds()
		if err != nil {
			m.status = err.Error()
			return nil, false
		}
		profile, workspace, verifier := m.selectedProfile(), m.selectedWorkspace(), m.selectedVerifier()
		if profile == nil || workspace == nil || verifier == nil {
			m.status = "表单未就绪：档位、工程或验收器缺失"
			return nil, false
		}
		submitArgs := &uiprotocol.TasksSubmitArgs{
			Goal: m.tasks.goal.Value(), GoalMode: m.selectedGoalMode(),
			ProfileRef: profile.Ref, WorkspaceRef: workspace.Ref,
			ReadRefs: m.selectedReadRefs(), VerifierRef: verifier.Ref, DeadlineSeconds: deadline,
		}
		if b := m.tasks.boardBinding; b != nil {
			submitArgs.Goal, submitArgs.BoardGoalID, submitArgs.BoardGoalRevision = b.goalText, b.goalID, b.goalRevision
		}
		return submitArgs, true
	case actionStartGoal:
		deadline, err := m.deadlineSeconds()
		if err != nil {
			m.status = err.Error()
			return nil, false
		}
		profile, workspace, verifier := m.selectedProfile(), m.selectedWorkspace(), m.selectedVerifier()
		if profile == nil || workspace == nil || verifier == nil {
			m.status = "表单未就绪：档位、工程或验收器缺失"
			return nil, false
		}
		goalText := strings.TrimSpace(m.tasks.goal.Value())
		if goalText == "" {
			m.status = "表单未就绪：目标为空"
			return nil, false
		}
		if len(goalText) > uiprotocol.TaskGoalMaxBytes {
			m.status = "表单未就绪：目标正文超出长度上限"
			return nil, false
		}
		args := &uiprotocol.GoalsStartArgs{
			Confirmed:           true,
			ExpectedWorkspaceID: m.boardWorkspaceID(),
			Draft: uiprotocol.GoalStartDraft{
				Title: taskGoalTitle(goalText), Objective: goalText,
				RequiredChecks: slices.Clone(workspace.RequiredEvidenceByVerifier[verifier.Ref]),
			},
			SuiteID:         uiprotocol.SuiteCodingID,
			SuiteRevision:   uiprotocol.SuiteCodingRevision,
			ProfileRef:      profile.Ref,
			WorkspaceRef:    workspace.Ref,
			ReadRefs:        m.selectedReadRefs(),
			VerifierRef:     verifier.Ref,
			DeadlineSeconds: deadline,
		}
		if bound := m.tasks.boardBinding; bound != nil && bound.plan != nil {
			plan := bound.plan
			args.GoalID = plan.GoalID
			args.ExpectedGoalRevision = plan.GoalRevision
			args.ConfirmedPlanDigest = plan.PlanDigest
			args.Draft = plan.Goal
			args.SuiteID, args.SuiteRevision = plan.SuiteID, plan.SuiteRevision
			if plan.Execution != nil {
				args.ExpectedConfigRevision = plan.Execution.ConfigRevision
			}
			return args, true
		}
		if topicID := m.projectTopicID(); topicID != "" {
			args.TopicID = topicID
		} else {
			args.TopicTitle = m.projectTopicTitle()
		}
		return args, true
	case actionAppendBoardGoal:
		var goalID, goalText string
		var goalRevision uint64
		if b := m.tasks.boardBinding; b != nil {
			goalID, goalRevision, goalText = b.goalID, b.goalRevision, b.goalText
		} else if id, rev, text, ok := m.currentBoundCodingGoal(); ok {
			goalID, goalRevision, goalText = id, rev, text
		} else {
			m.status = "当前任务没有绑定看板编码目标，不能按目标追加"
			return nil, false
		}
		addition := strings.TrimSpace(m.tasks.addition)
		if m.tasks.projectEntry {
			addition = strings.TrimSpace(m.tasks.draftGoal)
		}
		if addition == "" {
			m.status = "表单未就绪：追加内容为空"
			return nil, false
		}
		if goalID == "" || goalRevision == 0 {
			m.status = "目标归属缺少编号或修订，请刷新看板后重试"
			return nil, false
		}
		combined := strings.TrimSpace(goalText + "\n" + addition)
		if len(combined) > uiprotocol.TaskGoalMaxBytes {
			m.status = "追加后目标正文超出长度上限"
			return nil, false
		}
		// 走 append_goal 只提交追加内容：后端按当前目标正文追加，并对运行中/待批任务做归属保护；
		// 不再由前端拼接整段正文后以 update_goal 覆盖，避免静默改写当前审批与工作的依据。
		return &uiprotocol.BoardApplyArgs{
			Action:           uiprotocol.BoardActionAppendGoal,
			GoalID:           goalID,
			ExpectedRevision: goalRevision,
			Objective:        addition,
		}, true
	case actionCancel:
		return &uiprotocol.TasksCancelArgs{TaskID: tid, ExpectedRevision: rev}, true
	case actionRetry:
		return &uiprotocol.TasksRetryArgs{TaskID: tid, ExpectedRevision: rev}, true
	case actionUpdate:
		return &uiprotocol.TasksUpdateArgs{TaskID: tid, ExpectedRevision: rev, Goal: m.tasks.goal.Value()}, true
	case actionAppend:
		return &uiprotocol.TasksAppendArgs{TaskID: tid, ExpectedRevision: rev, Addition: m.tasks.addition}, true
	case actionPause:
		return &uiprotocol.TasksPauseArgs{TaskID: tid, ExpectedRevision: rev}, true
	case actionResume:
		return &uiprotocol.TasksResumeArgs{TaskID: tid, ExpectedRevision: rev}, true
	}
	return nil, false
}

// freezePendingCommand 为一次新的意图建立命令槽：新编号、冻结参数与确认时看到的后台实例。
// 上一条命令仍在提交或结果待确认时拒绝，旧编号不会被悄悄丢弃。
func (m *model) freezePendingCommand(action taskAction, args any, taskID string) bool {
	if m.tasks.pending.busy() {
		m.status = "上一条命令仍在提交或结果待确认；先核对它的结果，再发新的命令"
		return false
	}
	id := newCommandID()
	if id == "" {
		m.status = "无法生成幂等键，未发送"
		return false
	}
	instance := m.taskInstanceID()
	sealTaskArgs(args, id, instance)
	combined := ""
	if action == actionAppendBoardGoal {
		if boardArgs, ok := args.(*uiprotocol.BoardApplyArgs); ok {
			base := ""
			if b := m.tasks.boardBinding; b != nil {
				base = b.goalText
			}
			combined = strings.TrimSpace(base + "\n" + strings.TrimSpace(boardArgs.Objective))
		}
	}
	m.tasks.pending = pendingCommand{
		phase: commandConfirming, gen: m.tasks.pending.gen + 1, action: action,
		commandID: id, args: args, instance: instance, taskID: taskID, navGen: m.tasks.navGen,
		appendCombined: combined,
	}
	return true
}

// performTaskAction 发送命令槽里的冻结参数。提交中再次到达的 Enter、长按或重开的权限确认
// 只被消费；结果待确认时 Enter 是用户发起的同编号核对，不会换编号重发。
func (m *model) performTaskAction() tea.Cmd {
	p := &m.tasks.pending
	if m.tasks.planBudgetPending != "" && m.tasks.planBudgetPending == p.commandID {
		m.status = "正在核对参考预算，尚未提交。"
		return nil
	}
	switch p.phase {
	case commandNone, commandMonitoring:
		return nil
	case commandSubmitting:
		m.status = "正在提交，等待后台确认；重复的确认不会再次发送"
		return nil
	case commandUncertain:
		return m.checkPendingCommand()
	}
	p.phase = commandSubmitting
	p.attempts++
	return m.startTaskCommand(*p)
}

// checkPendingCommand 用同一编号和同一份参数核对结果。后台实例变化时不改绑新实例重发：
// 旧编号属于旧实例，取消与拒绝也不例外。旧尝试连同冻结参数原样退役留作诊断，界面明确显示
// 实例变化；新命令必须由用户重新确认，冻结到新实例上。
func (m *model) checkPendingCommand() tea.Cmd {
	p := m.tasks.pending
	if p.phase != commandUncertain {
		return nil
	}
	if current := m.taskInstanceID(); current != p.instance {
		return m.retireForInstanceChange(current)
	}
	p.phase = commandSubmitting
	p.attempts++
	m.tasks.pending = p
	return m.startTaskCommand(p)
}

// retireForInstanceChange 退役结果未知的旧尝试并重新读取后台选项，让之后的命令绑定当前实例。
// 冻结参数不被改写；旧编号不再发送，也不声称它未执行。
func (m *model) retireForInstanceChange(current string) tea.Cmd {
	p := m.tasks.pending
	m.tasks.retired, m.tasks.retiredInstance = &p, current
	m.releaseTaskWrite(p.taskID)
	m.retirePendingCommand()
	m.status = "后台实例已变化（" + p.instance + " → " + current + "）；命令 " + p.commandID +
		" 未重发，结果未知。请核对任务历史，新命令需重新确认"
	return m.startTaskOptions()
}

// commandRejection 报告后台是否明确拒绝了命令。retrySameID 为真表示拒绝与参数无关，
// 用同一编号重试是安全的；其余拒绝重发同一份参数也不会成功，必须重新确认。
func commandRejection(err error) (rejected, retrySameID bool) {
	code, status, ok := uiErrCode(err)
	if !ok {
		return false, false
	}
	switch code {
	case uiprotocol.CodeBusy, uiprotocol.CodeRateLimited:
		return true, true
	case uiprotocol.CodeRevisionMismatch, uiprotocol.CodeInvalidState, uiprotocol.CodeConflict,
		uiprotocol.CodeBackendChanged, uiprotocol.CodeRegistrationChanged, uiprotocol.CodeInvalidArgument,
		uiprotocol.CodeCapabilityUnavailable, uiprotocol.CodeNotFound, uiprotocol.CodeUnauthenticated,
		uiprotocol.CodeAccessDenied, uiprotocol.CodeUnknownFunction, uiprotocol.CodeVersionUnsupported,
		uiprotocol.CodeConsentRequired, uiprotocol.CodePlanStale, uiprotocol.CodePlanMismatch:
		return true, false
	}
	return code == uiclient.CodeProtocol && status == 409, false
}

// retirePendingCommand 丢弃当前槽但保留代次单调，迟到回执因编号不匹配而被丢弃。
func (m *model) retirePendingCommand() {
	m.releaseTaskWrite(m.tasks.pending.taskID)
	m.tasks.pending = pendingCommand{gen: m.tasks.pending.gen}
}

// holdTaskWrite 登记在途写命令的目标任务并让此前发出的详情与事件回执过期。
// 该任务的状态读取暂停到回执到达，读结果不会与写回执交错后互相覆盖。
func (m *model) holdTaskWrite(taskID string) {
	if taskID == "" {
		return
	}
	m.tasks.writeTask = taskID
	m.invalidateTaskQuery()
}

// releaseTaskWrite 解除写屏障，回执结算后恢复该任务的读取。
func (m *model) releaseTaskWrite(taskID string) {
	if taskID != "" && m.tasks.writeTask == taskID {
		m.tasks.writeTask = ""
	}
}

// taskReadHeld 报告该任务是否有写命令在途、状态读取是否暂停。
func (m *model) taskReadHeld(taskID string) bool {
	return m.tasks.writeTask != "" && m.tasks.writeTask == taskID
}

// openPendingCheck 回到待核对命令的确认页。只恢复同一编号与冻结参数的显示，不发请求；
// 核对由用户在确认页按 Enter 发起。
func (m *model) openPendingCheck() tea.Cmd {
	if !m.tasks.pending.busy() {
		m.status = "没有待核对的命令"
		return nil
	}
	m.tasks.action, m.tasks.screen = m.tasks.pending.action, taskScreenConfirm
	m.status = "已回到待核对的命令；Enter 用同一编号核对，Esc 返回"
	return nil
}

// applyTaskCommand 只让匹配当前槽的回执改变该槽。命令被接受后推进查询代次，此前的详情与
// 事件回执一律过期，不能覆盖命令结果。
func (m *model) applyTaskCommand(msg taskCommandMsg) tea.Cmd {
	p := m.tasks.pending
	if msg.boundGen != m.boardBackendGen() || msg.commandID == "" || msg.commandID != p.commandID || msg.commandGen != p.gen || !p.busy() {
		return nil
	}
	m.releaseTaskWrite(p.taskID)
	if msg.err != nil {
		return m.failPendingCommand(msg.err)
	}
	out := msg.out
	instanceID, workspace := msg.out.Base.InstanceID, (*uiprotocol.WorkspaceIdentityOut)(nil)
	if msg.goalStart != nil {
		instanceID, workspace = msg.goalStart.InstanceID, msg.goalStart.Workspace
		if msg.goalStart.Task != nil {
			out = *msg.goalStart.Task
		} else {
			out = uiprotocol.TaskDetailOut{Base: msg.goalStart.Base, TaskID: msg.goalStart.TaskID}
		}
	} else if msg.boardOut != nil {
		instanceID, workspace = msg.boardOut.InstanceID, msg.boardOut.Workspace
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, instanceID, "", workspace); bad {
		m.tasks.backendChanged = true
		m.status = reason
		return nil
	}
	m.err = nil
	if out.TaskID != "" {
		p.taskID = out.TaskID
	}
	p.phase = commandMonitoring
	m.tasks.pending = p
	// 用户在命令发出后另选了任务或打开了表单：回执只结算命令，不替用户换回原任务。
	stayed := p.navGen == m.tasks.navGen
	if p.action == actionStartGoal {
		createdGoalID := ""
		if msg.goalStart != nil {
			createdGoalID = strings.TrimSpace(msg.goalStart.GoalID)
			if out.TaskID != "" && createdGoalID != "" {
				if m.board.goalTasks == nil {
					m.board.goalTasks = map[string]string{}
				}
				m.board.goalTasks[createdGoalID] = out.TaskID
			}
		}
		m.tasks.boardBinding = nil
		m.tasks.projectEntry = false
		m.tasks.appendEntry = false
		m.tasks.goalOwners = nil
		m.tasks.goalOwnerIdx = taskGoalOwnerNew
		verb := "已启动原目标"
		if msg.goalStart != nil && msg.goalStart.GoalCreated {
			verb = "已创建持久目标"
		}
		if !stayed {
			m.status = verb + "并启动任务：" + out.TaskID + "；当前查看的任务保持不变"
			return nil
		}
		if out.TaskID == "" {
			m.status = verb + "，后台未返回任务编号；请到看板核对"
			return nil
		}
		m.tasks.gen++
		m.tasks.taskID, m.tasks.detail, m.tasks.events, m.tasks.nextSeq = out.TaskID, &out, nil, 0
		m.tasks.canceling, m.tasks.stage, m.tasks.revision, m.tasks.screen = false, out.Stage, out.Revision, taskScreenDetail
		m.status = verb + " " + SafeText(createdGoalID) + " · 任务 " + out.TaskID
		return tea.Batch(m.rereadTask(out.TaskID), m.scheduleTaskPoll(m.tasks.gen, out.TaskID))
	}
	if p.action == actionAppendBoardGoal {
		m.tasks.projectEntry = false
		m.tasks.appendEntry = false
		m.tasks.appendConflict = nil
		m.tasks.goalOwners = nil
		m.tasks.goalOwnerIdx = taskGoalOwnerNew
		if msg.boardOut != nil {
			m.board.loaded, m.board.data = true, *msg.boardOut
			m.rebuildBoardItems(msg.boardOut.Receipt)
			m.board.backendChanged = false
		}
		goalID := ""
		if frozen, ok := p.args.(*uiprotocol.BoardApplyArgs); ok {
			goalID = strings.TrimSpace(frozen.GoalID)
		}
		if g, ok := findVal(m.board.data.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == goalID }); ok && goalID != "" {
			m.tasks.boardBinding = &boardTaskBinding{
				goalID: g.ID, goalRevision: g.Revision,
				title: strings.TrimSpace(g.Title), goalText: firstNonEmpty(strings.TrimSpace(g.Objective), strings.TrimSpace(g.Title)),
			}
			m.tasks.goal.SetValue(m.tasks.boardBinding.goalText)
			m.tasks.action = actionNone
			m.tasks.screen = taskScreenForm
			m.tasks.field = fieldProfile
			m.focusTaskField()
			m.status = fmt.Sprintf("已追加到看板目标 %s（r%d）；请核对并按 Enter 进入确认页，重新提交编码任务", SafeText(g.ID), g.Revision)
			return nil
		}
		m.status = "已追加到看板目标；请按最新修订重新提交编码任务"
		return nil
	}
	if p.action == actionSubmit {
		if frozen, ok := p.args.(*uiprotocol.TasksSubmitArgs); ok && frozen.BoardGoalID != "" && out.TaskID != "" {
			if m.board.goalTasks == nil {
				m.board.goalTasks = map[string]string{}
			}
			m.board.goalTasks[frozen.BoardGoalID] = out.TaskID
		}
		m.tasks.boardBinding = nil
		if !stayed {
			m.status = "任务已提交：" + out.TaskID + "，后台已接受；当前查看的任务保持不变"
			return nil
		}
		m.tasks.gen++
		m.tasks.taskID, m.tasks.detail, m.tasks.events, m.tasks.nextSeq = out.TaskID, &out, nil, 0
		m.tasks.canceling, m.tasks.stage, m.tasks.revision, m.tasks.screen = false, out.Stage, out.Revision, taskScreenDetail
		m.status = "任务已提交：" + out.TaskID
		return tea.Batch(m.rereadTask(out.TaskID), m.scheduleTaskPoll(m.tasks.gen, out.TaskID))
	}
	if p.taskID != m.tasks.taskID {
		m.status = taskActionLabel(p.action) + "已被后台接受：" + p.taskID + "；当前查看的任务保持不变"
		return nil
	}
	if stayed {
		m.tasks.screen = taskScreenDetail
	}
	if p.action == actionCancel {
		m.tasks.canceling = true
	}
	if spec, ok := taskActionSpecs[p.action]; ok && spec.okStatus != "" {
		m.status = spec.okStatus
	}
	m.applyCommandDetail(out)
	// 写回执之后按事件→详情重新读取一次；仍在详情页时接续轮询。代次推进让旧 tick 与在途读取全部过期。
	m.tasks.gen++
	m.invalidateTaskQuery()
	cmds := []tea.Cmd{m.rereadTask(m.tasks.taskID)}
	if m.tasks.screen == taskScreenDetail {
		cmds = append(cmds, m.scheduleTaskPoll(m.tasks.gen, m.tasks.taskID))
	}
	return tea.Batch(cmds...)
}

// rereadTask 在一次写入之后按事件、详情的顺序串行读取最新状态。
func (m *model) rereadTask(taskID string) tea.Cmd {
	return m.startTaskEvents(taskID, m.tasks.nextSeq, true)
}

// applyCommandDetail 把命令回执里的详情合并到当前显示；修订号只增不减，别的任务的回执不覆盖。
func (m *model) applyCommandDetail(out uiprotocol.TaskDetailOut) {
	if out.TaskID != "" && out.TaskID != m.tasks.taskID {
		return
	}
	if out.Revision >= m.tasks.revision {
		m.tasks.revision, m.tasks.stage = out.Revision, out.Stage
	}
	if m.tasks.detail != nil && out.TaskID == m.tasks.detail.TaskID {
		detail := out
		detail.Revision, detail.Stage = m.tasks.revision, m.tasks.stage
		m.tasks.detail = &detail
	} else if m.tasks.detail == nil {
		m.tasks.detail = &out
	}
}

// failPendingCommand 区分“后台明确未接受”与“没有可用答复”。前者按能否同编号重试回到确认
// 或退役编号；后者进入结果待确认，保留同编号同参数，不生成新请求。
func (m *model) failPendingCommand(err error) tea.Cmd {
	m.err = err
	m.releaseTaskWrite(m.tasks.pending.taskID)
	if backendChanged(err) {
		return m.failPendingCommandOnBackendChange()
	}
	rejected, retrySameID := commandRejection(err)
	if !rejected {
		m.tasks.pending.phase = commandUncertain
		m.status = "提交结果待确认：没有收到后台答复，后台可能已执行；未自动重发"
		if backendUnreachable(err) {
			m.status += "；" + backendMaybeRestartedHint
		}
		if m.tasks.pending.taskID != "" {
			return m.startTaskGet(m.tasks.pending.taskID)
		}
		return nil
	}
	action := m.tasks.pending.action
	frozen := m.tasks.pending.args
	m.status = taskCommandError(err)
	if retrySameID {
		m.tasks.pending.phase = commandConfirming
		m.status += "；未被接受，Enter 用同一编号重试"
		return nil
	}
	m.retirePendingCommand()
	if action == actionRespond {
		m.tasks.screen, m.status = taskScreenDetail, "该权限请求已失效，正在重新获取"
		return m.startTaskGet(m.tasks.taskID)
	}
	if stateChanged(err) {
		if action == actionAppendBoardGoal {
			if boardArgs, ok := frozen.(*uiprotocol.BoardApplyArgs); ok && strings.TrimSpace(boardArgs.GoalID) != "" {
				return m.beginAppendConflict(boardArgs.GoalID, boardArgs.ExpectedRevision,
					m.appendConflictBaseText(boardArgs), m.appendConflictAddition())
			}
		}
		if action == actionStartGoal {
			if args, ok := frozen.(*uiprotocol.GoalsStartArgs); ok && args.ConfirmedPlanDigest != "" {
				return m.returnToBoard(m.status+"。请重新读取原目标并核对规划。", true)
			}
			m.tasks.screen = taskScreenForm
			m.status += "；请按最新状态重新确认"
			return nil
		}
		m.tasks.screen = taskScreenDetail
		m.status += "；请按最新状态重新确认"
		return m.startTaskGet(m.tasks.taskID)
	}
	if action == actionSubmit || action == actionUpdate || action == actionStartGoal {
		m.tasks.screen = taskScreenForm
	} else if action == actionAppendBoardGoal && m.tasks.projectEntry && m.tasks.boardBinding != nil {
		m.tasks.screen = taskScreenForm
	} else {
		m.tasks.screen = taskScreenDetail
	}
	m.status += "；未被接受，请修改后重新确认"
	if backendReplaced(err) {
		return m.startTaskOptions()
	}
	return nil
}

// backendChangedNotice 是固定实例客户端拒绝异实例响应后留在目标面板的指引。界面没有启动时的
// 配置文件路径，所以路径用占位符说明；本会话不改绑实例，也不自动重连。
const backendChangedNotice = "后台实例已变化；请退出并重新运行 teda --backend-config <原 connection.json 路径>，重新连接后核对目标记录再确认"

// backendMaybeRestartedHint 只在没有收到后台答复时条件提示，不断言实例已变。
const backendMaybeRestartedHint = "若后台已重启，请退出并重新运行 teda --backend-config <原 connection.json 路径>，重连后核对目标记录"

// failPendingCommandOnBackendChange 处理 BackendChanged 的命令。固定实例客户端不采纳异实例回执，
// 界面无从判断命令是否执行，所以按结果未知处理：旧尝试连同冻结参数原样退役留作诊断，不改绑到
// 新实例，也不重发。
func (m *model) failPendingCommandOnBackendChange() tea.Cmd {
	p := m.tasks.pending
	m.tasks.retired, m.tasks.retiredInstance, m.tasks.backendChanged, m.tasks.boardBinding = &p, "", true, nil
	m.retirePendingCommand()
	m.tasks.screen = taskScreenDetail
	if m.tasks.taskID == "" {
		m.tasks.screen = taskScreenHome
	}
	m.status = "后台实例已变化；" + taskActionLabel(p.action) + " 命令 " + p.commandID + " 已发出，结果未知，未重发"
	return m.startTaskOptions()
}

// backendChanged 报告错误是否为稳定的 BackendChanged：后台已换实例，界面持有的实例标识已过期。
func backendChanged(err error) bool {
	code, _, ok := uiErrCode(err)
	return ok && code == uiprotocol.CodeBackendChanged
}

// backendUnreachable 报告是否没有拿到可判定的后台答复：连接中断或等待超时。
func backendUnreachable(err error) bool {
	code, _, ok := uiErrCode(err)
	return ok && (code == uiclient.CodeTransport || code == uiclient.CodeTimeout)
}

// backendReplaced 报告后台是否明确说明实例或登记已变化。
func backendReplaced(err error) bool {
	code, _, ok := uiErrCode(err)
	return ok && (code == uiprotocol.CodeBackendChanged || code == uiprotocol.CodeRegistrationChanged)
}
