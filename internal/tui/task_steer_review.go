package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const taskStagePendingReview = "pending_review"

type taskReviewStep int

const (
	taskReviewStepMain taskReviewStep = iota
	taskReviewStepDiff
	taskReviewStepReverify
	taskReviewStepRejectReason
	taskReviewStepConfirm
	taskReviewStepUncertain
)

// taskReviewPendingCmd 冻结一次即将提交或待核对的 ui.tasks.steer.review 写命令；
// 同一命令编号与冻结参数绝不篡改，断线/超时先只读核对原任务再按需幂等重放。
type taskReviewPendingCmd struct {
	action           string
	commandID        string
	expectedRevision uint64
	reviewDigest     string
	permissionRef    string
	candidateID      string
	patchDigest      string
	assertions       []uiprotocol.TaskSteerAssertion
	reason           string
	args             uiprotocol.TasksSteerReviewArgs
}

type taskSteerReviewState struct {
	open    bool
	step    taskReviewStep
	binding taskSteerBinding

	detail *uiprotocol.TaskDetailOut

	loadGen    int
	loadCancel context.CancelFunc
	loading    bool
	loadErr    string

	// 逐项检查状态：仅绑定到当前 reviewDigest，复核项变更时自动失效重核。
	checkedDigest string
	checkedItems  map[string]bool
	itemCursor    int
	diffViewed    bool

	// 冻结候选差异/报告只读查看（通过 ui.artifacts.get 严格绑定候选与摘要）。
	diffArtifactIdx int
	diffRef         string
	diffKind        string
	diffOffset      uint64
	diffData        string
	diffEOF         bool
	diffStack       []uint64
	diffBinding     *uiprotocol.ArtifactBindingOut
	diffGen         int
	diffCancel      context.CancelFunc
	diffLoading     bool
	diffErr         string
	diffScroll      int

	// 补断言复验复用同一声明式断言编辑器。
	assertions steerAssertionEditor

	// 驳回原因输入框（可选）。
	rejectReason textinput.Model

	// 写回执与待核对状态。
	writeGen    int
	writeCancel context.CancelFunc
	submitting  bool
	waitStopped bool
	uncertain   bool
	canReplay   bool
	writeErr    string
	pendingCmd  *taskReviewPendingCmd

	reconcileGen    int
	reconcileCancel context.CancelFunc
	reconciling     bool

	scroll int
	notice string
}

type taskSteerReviewLoadMsg struct {
	gen     int
	binding taskSteerBinding
	out     uiprotocol.TaskDetailOut
	err     error
}

type taskSteerReviewDiffMsg struct {
	gen     int
	binding taskSteerBinding
	ref     string
	kind    string
	out     uiprotocol.ArtifactsGetOut
	err     error
}

type taskSteerReviewWriteMsg struct {
	gen       int
	binding   taskSteerBinding
	action    string
	commandID string
	out       uiprotocol.TaskDetailOut
	err       error
}

type taskSteerReviewReconcileMsg struct {
	gen     int
	binding taskSteerBinding
	out     uiprotocol.TaskDetailOut
	err     error
}

func newTaskSteerReviewState() taskSteerReviewState {
	reason := textinput.New()
	reason.Prompt = ""
	reason.Placeholder = "输入驳回原因（可选；Enter 进入确认页，Esc 返回，不会自动提交）"
	reason.CharLimit = 1024
	return taskSteerReviewState{
		assertions:   newSteerAssertionEditor(),
		rejectReason: reason,
		checkedItems: map[string]bool{},
	}
}

// isSteerReviewPermission 严格识别后端复用的待人工复核权限项，避免与常规计划/工具审批混淆。
func isSteerReviewPermission(perm uiprotocol.TaskPermissionOut) bool {
	if strings.HasPrefix(strings.TrimSpace(perm.PermissionRef), "steer-review-") {
		return true
	}
	return len(perm.Argv) > 0 && strings.TrimSpace(perm.Argv[0]) == "steer.acceptance.review"
}

func taskSteerReviewOf(detail *uiprotocol.TaskDetailOut) *uiprotocol.TaskSteerReviewOut {
	if detail == nil || detail.Steer == nil || detail.Steer.Acceptance == nil {
		return nil
	}
	return detail.Steer.Acceptance.Review
}

// taskHasPendingSteerReview 报告任务当前是否处于补充要求冻结候选待人工复核阶段。
func taskHasPendingSteerReview(detail *uiprotocol.TaskDetailOut) bool {
	if detail == nil {
		return false
	}
	if strings.TrimSpace(detail.Stage) == taskStagePendingReview {
		return true
	}
	if len(detail.Pending) > 0 && isSteerReviewPermission(detail.Pending[0]) {
		return true
	}
	return false
}

// taskHasAnySteerReview 报告任务是否处于待复核或带有历史复核结论（允许只读回看）。
func taskHasAnySteerReview(detail *uiprotocol.TaskDetailOut) bool {
	return taskHasPendingSteerReview(detail) || taskSteerReviewOf(detail) != nil
}

// parseTaskSteerReviewNaturalInput 严格整句匹配打开冻结候选复核界面的自然语言口令。
// 绝不从自然语言直接提交核准或驳回，只打开只读复核界面；拒绝疑问、否定、引述与普通聊天。
func parseTaskSteerReviewNaturalInput(text string) bool {
	exact, ok := normalizeStrictExactPhrase(text)
	if !ok {
		return false
	}
	switch exact {
	case "复核候选", "打开复核", "查看复核", "人工复核", "复核补充要求", "补断言复验", "核准候选", "驳回候选":
		return true
	default:
		return false
	}
}

func (m *model) taskReviewBlocksQueue() bool {
	r := &m.review
	return r.open || r.submitting || r.uncertain || r.reconciling
}

func (m *model) hasActiveGoalPendingReview() bool {
	g := &m.chat.goal
	return g.run != nil && g.run.task != nil && taskHasPendingSteerReview(g.run.task)
}

func (m *model) cancelTaskSteerReview() {
	r := &m.review
	cancelSlot(&r.loadCancel)
	r.loadGen++
	r.loading = false
	cancelSlot(&r.diffCancel)
	r.diffGen++
	r.diffLoading = false
	cancelSlot(&r.writeCancel)
	r.writeGen++
	r.submitting = false
	cancelSlot(&r.reconcileCancel)
	r.reconcileGen++
	r.reconciling = false
}

func (m *model) resetTaskSteerReview(originFilter taskSteerOrigin) {
	r := &m.review
	if originFilter != taskSteerOriginNone && r.binding.origin != originFilter {
		return
	}
	m.cancelTaskSteerReview()
	lGen, dGen, wGen, rcGen := r.loadGen, r.diffGen, r.writeGen, r.reconcileGen
	fresh := newTaskSteerReviewState()
	fresh.loadGen, fresh.diffGen, fresh.writeGen, fresh.reconcileGen = lGen, dGen, wGen, rcGen
	*r = fresh
}

// --- 主入口接入（主对话、任务详情、目标看板）---

// handleChatTaskSteerReviewSubmit 拦截主对话中的冻结候选复核口令，绝不误发给顾问，也不自动核准。
func (m *model) handleChatTaskSteerReviewSubmit(text string) (bool, tea.Cmd) {
	if !parseTaskSteerReviewNaturalInput(text) {
		return false, nil
	}
	g := &m.chat.goal
	if g.run == nil || g.run.task == nil || !taskHasAnySteerReview(g.run.task) {
		return false, nil
	}
	return true, m.openTaskSteerReviewFromChat(true)
}

func (m *model) openTaskSteerReviewFromChat(fromDraft bool) tea.Cmd {
	c := &m.chat
	g := &c.goal
	run := g.run
	if run == nil || run.taskID() == "" || run.task == nil {
		c.notice = "当前没有待人工复核的冻结候选。"
		return nil
	}
	if run.convGen != c.convGen || run.convRef != c.ref {
		c.notice = "当前任务不属于当前对话，未打开冻结候选复核。"
		return nil
	}
	if run.client == nil {
		c.notice = "当前任务缺少执行服务连接，无法打开冻结候选复核。"
		return nil
	}
	if run.backendChanged {
		c.notice = "目标执行服务实例已变化，旧实例复核已禁止；请重新核对后台状态。"
		return nil
	}
	if g.control != nil && (g.control.pending || g.control.uncertain) {
		c.notice = fmt.Sprintf("当前任务%s请求正在处理或待核对，控制优先于复核；请等待或按 Ctrl+R 核对原任务。",
			goalControlActionLabel(g.control.action))
		return nil
	}
	binding := taskSteerBinding{
		origin:            taskSteerOriginChat,
		client:            run.client,
		instanceID:        firstNonEmpty(run.caps.InstanceID, run.task.InstanceID),
		workspaceID:       run.workspaceID(),
		workspaceRef:      strings.TrimSpace(run.task.WorkspaceRef),
		goalID:            goalTaskCanonicalGoalID(run, run.task),
		taskID:            run.taskID(),
		runID:             goalTaskActiveRunID(run.task),
		revision:          run.task.Revision,
		stage:             strings.TrimSpace(run.task.Stage),
		convGen:           c.convGen,
		convRef:           c.ref,
		goalRunGen:        run.runGen,
		restoreChatDraft:  fromDraft,
		originalChatDraft: c.input.Value(),
	}
	c.help = false
	c.queue.open = false
	m.closeChatMenu("")
	return m.openTaskSteerReviewWithBinding(binding, cloneTaskDetail(run.task))
}

func (m *model) openTaskSteerReviewFromTaskDetail(fromInput bool) tea.Cmd {
	if m.tasks.backendChanged {
		m.status = backendChangedNotice
		return nil
	}
	if m.tasks.pending.busy() {
		m.status = "上一条任务命令仍在提交或待核对（Ctrl+S 核对），请处理后再复核。"
		return nil
	}
	detail := m.tasks.detail
	if m.tasks.taskID == "" || detail == nil {
		m.status = "任务详情尚未读取完成，请稍候或按 Ctrl+R 刷新后再复核。"
		return nil
	}
	client, _, instID, wsID, boundGen := m.boardBackend()
	if client == nil {
		m.status = "缺少后台执行服务连接，无法打开冻结候选复核。"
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
	return m.openTaskSteerReviewWithBinding(binding, cloneTaskDetail(detail))
}

func (m *model) openTaskSteerReviewFromBoard(backTo boardScreen, g uiprotocol.BoardGoal, taskID string) tea.Cmd {
	if !m.boardCaps().Tasks.ExecutionAvailable {
		m.board.notice = m.taskUnavailableNotice("冻结候选复核")
		return nil
	}
	if m.board.backendChanged {
		m.board.notice = "后台实例已变化，请退出后重新连接目标后台。"
		return nil
	}
	client, _, instID, wsID, boundGen := m.boardBackend()
	if client == nil {
		m.board.notice = "缺少后台执行服务连接，无法打开冻结候选复核。"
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
	binding.formHandoff = m.taskFormSteerHandoff(g.ID)
	if m.mode == modeChat || m.tasks.returnToChat {
		binding.restoreChatDraft = true
		binding.originalChatDraft = m.chat.input.Value()
	}
	return m.openTaskSteerReviewWithBinding(binding, nil)
}

func (m *model) openTaskSteerReviewWithBinding(binding taskSteerBinding, initial *uiprotocol.TaskDetailOut) tea.Cmd {
	r := &m.review
	// 若同一任务仍有未核对的复核提交回执，直接回到待核对页，绝不覆盖或重复提交。
	if r.uncertain && r.pendingCmd != nil && r.binding.taskID == binding.taskID &&
		(r.binding.instanceID == "" || binding.instanceID == "" || r.binding.instanceID == binding.instanceID) {
		r.open = true
		r.step = taskReviewStepUncertain
		r.scroll = 0
		r.notice = "上次复核提交结果待核对（未自动重发）；请按 Ctrl+R 只读核对原任务最新状态。"
		return nil
	}

	m.cancelTaskSteerReview()
	r.open = true
	r.step = taskReviewStepMain
	r.binding = binding
	r.detail = cloneTaskDetail(initial)
	r.loadErr = ""
	r.writeErr = ""
	r.pendingCmd = nil
	r.uncertain = false
	r.canReplay = false
	r.waitStopped = false
	r.scroll = 0
	r.itemCursor = 0
	r.diffViewed = false
	r.diffArtifactIdx = 0
	r.diffRef = ""
	r.diffKind = ""
	r.diffData = ""
	r.diffOffset = 0
	r.diffEOF = false
	r.diffStack = nil
	r.diffBinding = nil
	r.diffErr = ""
	r.diffScroll = 0
	r.assertions.SetItems(nil)
	r.rejectReason.SetValue("")
	r.rejectReason.Blur()
	r.syncChecklistForDetail(r.detail)

	// 打开时立即发起一次只读 ui.tasks.get 重检，确保拿到最新修订、跨端状态与过期状态。
	r.notice = "正在只读核对原任务与冻结候选复核状态（不会新开 L2，不会自动核准）…"
	return m.startTaskReviewLoad()
}

func (r *taskSteerReviewState) currentReview() *uiprotocol.TaskSteerReviewOut {
	return taskSteerReviewOf(r.detail)
}

func (r *taskSteerReviewState) syncChecklistForDetail(detail *uiprotocol.TaskDetailOut) {
	rev := taskSteerReviewOf(detail)
	digest := ""
	if rev != nil {
		digest = strings.TrimSpace(rev.ReviewDigest) + "|" + strings.TrimSpace(rev.CandidateID) + "|" + strings.TrimSpace(rev.PatchDigest) + "|" + strings.TrimSpace(rev.GoalRevision)
	}
	if digest == "" || digest != r.checkedDigest {
		r.checkedDigest = digest
		r.checkedItems = map[string]bool{}
		r.itemCursor = 0
		r.diffViewed = false
	}
	if rev != nil {
		r.itemCursor = clampInt(r.itemCursor, 0, max(len(rev.UnverifiedItems)-1, 0))
	} else {
		r.itemCursor = 0
	}
}

func (r *taskSteerReviewState) unverifiedCheckKey(item uiprotocol.TaskSteerUnverifiedItemOut, idx int) string {
	if id := strings.TrimSpace(item.SteerID); id != "" {
		return id
	}
	return fmt.Sprintf("#%d:%s", idx, strings.TrimSpace(item.Addition))
}

func (r *taskSteerReviewState) checkedProgress() (checked int, total int) {
	rev := r.currentReview()
	if rev == nil {
		return 0, 0
	}
	total = len(rev.UnverifiedItems)
	for i, item := range rev.UnverifiedItems {
		if r.checkedItems[r.unverifiedCheckKey(item, i)] {
			checked++
		}
	}
	return checked, total
}

func (r *taskSteerReviewState) allUnverifiedItemsChecked() bool {
	checked, total := r.checkedProgress()
	return checked >= total
}

func (m *model) startTaskReviewLoad() tea.Cmd {
	r := &m.review
	if !r.open || r.binding.client == nil || r.binding.taskID == "" {
		return nil
	}
	if ok, reason := m.taskSteerBindingMatchesLive(r.binding); !ok {
		r.loadErr = reason
		r.notice = "无法核对：" + reason + "；按 Esc 返回。"
		return nil
	}
	r.loading = true
	r.loadErr = ""
	binding := r.binding
	return startSlotRPC(&r.loadCancel, &r.loadGen, taskSteerRPCTimeout, binding.client,
		uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: binding.taskID},
		func(gen int, out uiprotocol.TaskDetailOut, err error) tea.Msg {
			return taskSteerReviewLoadMsg{gen: gen, binding: binding, out: out, err: err}
		})
}

func (m *model) applyTaskSteerReviewLoadMsg(msg taskSteerReviewLoadMsg) (tea.Model, tea.Cmd) {
	r := &m.review
	if !r.open || msg.gen != r.loadGen || msg.binding.taskID != r.binding.taskID {
		return m, nil
	}
	if ok, _ := m.taskSteerBindingMatchesLive(msg.binding); !ok {
		r.open = false
		m.cancelTaskSteerReview()
		return m, nil
	}
	r.loadCancel = nil
	r.loading = false

	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			return m, nil
		}
		errText := SafeText(msg.err.Error())
		if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeBackendChanged {
			m.markReviewOriginBackendChanged()
			r.loadErr = "目标执行服务实例已变化，旧实例复核已禁止"
			r.notice = r.loadErr + "；按 Esc 返回。"
			return m, nil
		}
		r.loadErr = errText
		r.notice = "只读重检失败：" + errText + "；按 Ctrl+R 重试或 Esc 返回。"
		return m, nil
	}
	if reason, bad := validateBackendIdentity(r.binding.instanceID, msg.out.Base.InstanceID, r.binding.workspaceID, nil); bad {
		m.markReviewOriginBackendChanged()
		r.loadErr = reason
		r.notice = reason
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != r.binding.taskID {
		return m, nil
	}

	detail := msg.out
	r.detail = cloneTaskDetail(&detail)
	r.loadErr = ""
	if detail.Base.InstanceID != "" && r.binding.instanceID == "" {
		r.binding.instanceID = detail.Base.InstanceID
	}
	if detail.WorkspaceRef != "" {
		r.binding.workspaceRef = detail.WorkspaceRef
	}
	if rev := r.currentReview(); rev != nil && rev.GoalID != "" && r.binding.goalID == "" {
		r.binding.goalID = rev.GoalID
	} else if detail.CodingSOP != nil && detail.CodingSOP.GoalID != "" && r.binding.goalID == "" {
		r.binding.goalID = detail.CodingSOP.GoalID
	}
	r.binding.revision = detail.Revision
	r.binding.stage = strings.TrimSpace(detail.Stage)
	r.binding.runID = firstNonEmpty(goalTaskActiveRunID(&detail), r.binding.runID)
	r.syncChecklistForDetail(r.detail)

	// 同步权威快照到原对话与任务详情，保证跨端状态一致。
	_ = m.syncTaskDetailAfterSteer(r.binding, detail, "", false)

	// 若在确认/复验/驳回子页期间后台状态已变化或已由他端处理，立即回到只读主视图防止误提交。
	if r.step != taskReviewStepMain && r.step != taskReviewStepDiff && !r.submitting && !r.uncertain {
		rev := r.currentReview()
		if strings.TrimSpace(detail.Stage) != taskStagePendingReview || rev == nil || rev.Status != uiprotocol.TaskSteerReviewStatusPending {
			r.step = taskReviewStepMain
			r.pendingCmd = nil
			r.rejectReason.Blur()
			r.assertions.CloseEditor()
		}
	}

	r.notice = m.taskReviewReadyNotice()
	return m, nil
}

func isSteerReviewExpired(rev *uiprotocol.TaskSteerReviewOut, reviewStatus string) bool {
	st := strings.TrimSpace(reviewStatus)
	if st == "" && rev != nil {
		st = strings.TrimSpace(rev.Status)
	}
	if st == uiprotocol.TaskSteerReviewStatusExpired {
		return true
	}
	return rev != nil && rev.Expired && (st == "" || st == uiprotocol.TaskSteerReviewStatusPending)
}

func (m *model) taskReviewReadyNotice() string {
	r := &m.review
	detail := r.detail
	if detail == nil {
		return "按 Ctrl+R 只读重检原任务状态，或按 Esc 返回。"
	}
	rev := r.currentReview()
	if rev == nil {
		return fmt.Sprintf("当前任务状态为%s，无待人工复核记录；按 Esc 返回。", goalTaskStageLabel(detail.Stage))
	}
	if isSteerReviewExpired(rev, rev.Status) {
		if strings.TrimSpace(detail.Stage) == taskStagePendingReview {
			return "人工复核审批已过期（不可凭旧审批核准）：可按 A 补充声明式断言复验、按 D 驳回，或按 V 查看差异。"
		}
		return "复核已结束（人工复核审批已过期，仅只读回看）：按 V 查看补丁差异或按 Esc 返回。"
	}
	if strings.TrimSpace(detail.Stage) != taskStagePendingReview || rev.Status != uiprotocol.TaskSteerReviewStatusPending {
		pres := DeriveTaskVerificationPresentation(detail)
		summary := firstNonEmpty(pres.CompactSummary, taskReviewStatusLabel(rev.Status))
		return fmt.Sprintf("复核已结算（%s · 仅只读回看）：按 V 查看补丁差异或按 Esc 返回。", summary)
	}
	if ok, reason := steerReviewMachinePassed(detail, rev); !ok {
		return "【禁止人工转绿】" + reason + "；仅可查看差异（V）或驳回（D）。"
	}
	return "空格逐项勾选未核实要求 · V 查看冻结补丁差异 · A 补断言复验 · P 人工核准 · D 驳回 · Ctrl+R 重检 · Esc 返回"
}

// --- 机器检查防伪装与动作守卫 ---

// steerReviewOriginalMachinePassed 判断冻结候选的原始机器验收（旧行为/范围/规范或补断言机验）是否通过，
// 不会把人工复核驳回（human_rejected）带来的 Verification.Verdict=rejected 误判为原机器检查失败。
func steerReviewOriginalMachinePassed(detail *uiprotocol.TaskDetailOut, rev *uiprotocol.TaskSteerReviewOut) (bool, string) {
	if rev == nil {
		return false, "缺少冻结候选复核记录"
	}
	if !rev.MachinePassed {
		return false, firstNonEmpty(humanizeSteerBlockedReason(rev.BlockedReason), "既有机器检查未通过，禁止人工核准转绿")
	}
	if strings.TrimSpace(rev.MachineVerdict) == "rejected" {
		return false, "既有机器验收已失败，禁止人工核准转绿"
	}
	if detail != nil {
		if detail.Verification != nil && detail.Verification.MachinePassed != nil && !*detail.Verification.MachinePassed {
			return false, "既有机器检查未通过，禁止人工核准转绿"
		}
		if detail.CodingSOP != nil {
			for _, chk := range detail.CodingSOP.Checks {
				if (chk.Kind == "spec" || chk.Kind == "standards") && chk.Status != "pass" && chk.Status != "passed" {
					return false, "工程范围或规范机器检查未通过，禁止人工核准转绿"
				}
			}
		}
	}
	return true, ""
}

func steerReviewMachinePassed(detail *uiprotocol.TaskDetailOut, rev *uiprotocol.TaskSteerReviewOut) (bool, string) {
	if ok, reason := steerReviewOriginalMachinePassed(detail, rev); !ok {
		return false, reason
	}
	if detail != nil && detail.Verification != nil && strings.TrimSpace(detail.Verification.Verdict) == "rejected" {
		return false, "既有机器验收已失败，禁止人工核准转绿"
	}
	return true, ""
}

func (m *model) canReviewReverify() (bool, string) {
	r := &m.review
	detail := r.detail
	rev := r.currentReview()
	if detail == nil || rev == nil {
		return false, "尚未加载可信复核回执，请先按 Ctrl+R 只读重检。"
	}
	if strings.TrimSpace(detail.Stage) != taskStagePendingReview {
		return false, fmt.Sprintf("任务当前阶段为%s，已不在待人工复核状态。", goalTaskStageLabel(detail.Stage))
	}
	if rev.Status != uiprotocol.TaskSteerReviewStatusPending && !(rev.Status == uiprotocol.TaskSteerReviewStatusExpired && rev.CanReverify) {
		return false, fmt.Sprintf("当前复核状态为%s，不可再发起补断言复验。", taskReviewStatusLabel(rev.Status))
	}
	if ok, reason := steerReviewMachinePassed(detail, rev); !ok {
		return false, reason
	}
	if !rev.CanReverify {
		return false, firstNonEmpty(humanizeSteerBlockedReason(rev.BlockedReason), "当前不允许对冻结候选发起补断言复验。")
	}
	return true, ""
}

func (m *model) canReviewApprove() (bool, string) {
	r := &m.review
	detail := r.detail
	rev := r.currentReview()
	if detail == nil || rev == nil {
		return false, "尚未加载可信复核回执，请先按 Ctrl+R 只读重检。"
	}
	if strings.TrimSpace(detail.Stage) != taskStagePendingReview {
		return false, fmt.Sprintf("任务当前阶段为%s，不可执行人工核准。", goalTaskStageLabel(detail.Stage))
	}
	if ok, reason := steerReviewMachinePassed(detail, rev); !ok {
		return false, reason
	}
	if rev.Expired || rev.Status == uiprotocol.TaskSteerReviewStatusExpired {
		return false, "人工复核审批已过期，禁止凭旧审批核准；可按 A 补充声明式断言复验，或按 D 驳回后重试。"
	}
	if rev.Status != uiprotocol.TaskSteerReviewStatusPending || !rev.CanApprove {
		return false, firstNonEmpty(humanizeSteerBlockedReason(rev.BlockedReason), fmt.Sprintf("当前复核状态（%s）不允许人工核准。", taskReviewStatusLabel(rev.Status)))
	}
	checked, total := r.checkedProgress()
	if checked < total {
		return false, fmt.Sprintf("尚有 %d/%d 项补充要求未逐项勾选确认；请用 ↑↓ 与空格逐项检查后再按 P 人工核准（可先按 V 核对补丁差异）。", total-checked, total)
	}
	return true, ""
}

func (m *model) canReviewReject() (bool, string) {
	r := &m.review
	detail := r.detail
	rev := r.currentReview()
	if detail == nil || rev == nil {
		return false, "尚未加载可信复核回执，请先按 Ctrl+R 只读重检。"
	}
	if strings.TrimSpace(detail.Stage) != taskStagePendingReview {
		return false, fmt.Sprintf("任务当前阶段为%s，已不在待人工复核状态。", goalTaskStageLabel(detail.Stage))
	}
	if !rev.CanReject {
		return false, firstNonEmpty(humanizeSteerBlockedReason(rev.BlockedReason), "当前复核状态不允许驳回。")
	}
	return true, ""
}

// --- 冻结候选差异/报告只读核对（ui.artifacts.get 严格绑定当前候选与摘要）---

type reviewArtifactTarget struct {
	ref            string
	kind           string
	candidateID    string
	run            string
	patchDigest    string
	verifierDigest string
}

func (r *taskSteerReviewState) reviewArtifactTargets() []reviewArtifactTarget {
	detail := r.detail
	rev := r.currentReview()
	if detail == nil {
		return nil
	}
	wantCand := ""
	wantRun := ""
	wantPatch := ""
	wantVer := ""
	if rev != nil {
		wantCand = strings.TrimSpace(rev.CandidateID)
		wantRun = strings.TrimSpace(rev.Run)
		wantPatch = strings.TrimSpace(rev.PatchDigest)
		wantVer = strings.TrimSpace(rev.VerifierDigest)
	}

	var out []reviewArtifactTarget
	seen := map[string]bool{}
	addArt := func(a uiprotocol.TaskArtifactOut) {
		ref := strings.TrimSpace(a.Ref)
		if ref == "" || seen[ref] {
			return
		}
		if wantCand != "" && a.CandidateID != "" && a.CandidateID != wantCand {
			return
		}
		seen[ref] = true
		out = append(out, reviewArtifactTarget{
			ref:            ref,
			kind:           firstNonEmpty(strings.TrimSpace(a.Kind), "patch"),
			candidateID:    firstNonEmpty(strings.TrimSpace(a.CandidateID), wantCand),
			run:            firstNonEmpty(strings.TrimSpace(a.Run), wantRun),
			patchDigest:    firstNonEmpty(strings.TrimSpace(a.PatchDigest), wantPatch),
			verifierDigest: firstNonEmpty(strings.TrimSpace(a.VerifierDigest), wantVer),
		})
	}
	// 优先把 patch 排在第一位，便于按 V 直接看到补丁差异。
	for _, a := range detail.Artifacts {
		if strings.TrimSpace(a.Kind) == "patch" || strings.HasPrefix(strings.TrimSpace(a.Ref), "patch/") {
			addArt(a)
		}
	}
	for _, a := range detail.Artifacts {
		addArt(a)
	}
	// 若后端详情未重复列出 patch/<cand> 而复核回执已给可信 CandidateID，使用同一可信回执引用并带摘要绑定。
	if len(out) == 0 && wantCand != "" {
		out = append(out, reviewArtifactTarget{
			ref:            "patch/" + wantCand,
			kind:           "patch",
			candidateID:    wantCand,
			run:            wantRun,
			patchDigest:    wantPatch,
			verifierDigest: wantVer,
		})
	}
	if detail.Verification != nil && strings.TrimSpace(detail.Verification.ReportRef) != "" {
		repRef := strings.TrimSpace(detail.Verification.ReportRef)
		if !seen[repRef] {
			out = append(out, reviewArtifactTarget{
				ref:            repRef,
				kind:           "report",
				candidateID:    wantCand,
				run:            wantRun,
				patchDigest:    wantPatch,
				verifierDigest: firstNonEmpty(strings.TrimSpace(detail.Verification.VerifierDigest), wantVer),
			})
		}
	}
	return out
}

func (m *model) openTaskReviewDiff(targetIdx int) tea.Cmd {
	r := &m.review
	targets := r.reviewArtifactTargets()
	if len(targets) == 0 {
		r.notice = "当前可信回执未提供可查看的冻结补丁或验收报告；请按 Ctrl+R 只读重检。"
		return nil
	}
	idx := clampInt(targetIdx, 0, len(targets)-1)
	r.diffArtifactIdx = idx
	r.diffRef = targets[idx].ref
	r.diffKind = targets[idx].kind
	r.diffOffset = 0
	r.diffData = ""
	r.diffEOF = false
	r.diffStack = nil
	r.diffBinding = nil
	r.diffErr = ""
	r.diffScroll = 0
	r.step = taskReviewStepDiff
	return m.startTaskReviewDiffPage(targets[idx], 0)
}

func (m *model) startTaskReviewDiffPage(target reviewArtifactTarget, offset uint64) tea.Cmd {
	r := &m.review
	if r.binding.client == nil || r.binding.taskID == "" {
		return nil
	}
	if ok, reason := m.taskSteerBindingMatchesLive(r.binding); !ok {
		r.diffErr = reason
		r.notice = "无法读取冻结产物：" + reason
		return nil
	}
	args := uiprotocol.ArtifactsGetArgs{
		TaskID:              r.binding.taskID,
		Ref:                 target.ref,
		Offset:              offset,
		ExpectedRun:         target.run,
		ExpectedCandidateID: target.candidateID,
		ExpectedPatchDigest: target.patchDigest,
	}
	if target.kind == "report" || strings.HasPrefix(target.ref, "report/") {
		args.ExpectedVerifierDigest = target.verifierDigest
	}
	r.diffLoading = true
	r.diffErr = ""
	r.notice = fmt.Sprintf("正在按可信回执读取冻结产物（%s）…", goalDisplayID(target.ref))
	binding := r.binding
	return startSlotRPC(&r.diffCancel, &r.diffGen, taskSteerRPCTimeout, binding.client,
		uiprotocol.FuncArtifactsGet, args,
		func(gen int, out uiprotocol.ArtifactsGetOut, err error) tea.Msg {
			return taskSteerReviewDiffMsg{gen: gen, binding: binding, ref: target.ref, kind: target.kind, out: out, err: err}
		})
}

func (m *model) applyTaskSteerReviewDiffMsg(msg taskSteerReviewDiffMsg) (tea.Model, tea.Cmd) {
	r := &m.review
	if !r.open || msg.gen != r.diffGen || msg.binding.taskID != r.binding.taskID {
		return m, nil
	}
	r.diffCancel = nil
	r.diffLoading = false
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			return m, nil
		}
		errText := SafeText(msg.err.Error())
		if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeBackendChanged {
			m.markReviewOriginBackendChanged()
		}
		r.diffErr = errText
		r.notice = "读取冻结补丁/报告失败：" + errText + "；按 Ctrl+R 重试或 Esc 返回复核页。"
		return m, nil
	}
	if reason, bad := validateBackendIdentity(r.binding.instanceID, msg.out.Base.InstanceID, "", nil); bad {
		m.markReviewOriginBackendChanged()
		r.diffErr = reason
		r.notice = reason
		return m, nil
	}
	r.diffData = msg.out.Data
	r.diffOffset = msg.out.NextOffset
	r.diffEOF = msg.out.EOF
	if msg.out.Binding != nil {
		b := *msg.out.Binding
		r.diffBinding = &b
	} else {
		r.diffBinding = nil
	}
	r.diffScroll = 0
	if msg.kind == "patch" || strings.HasPrefix(msg.ref, "patch/") {
		r.diffViewed = true
	}
	tail := "按 n 下一页"
	if msg.out.EOF {
		tail = "已到末尾"
	}
	r.notice = fmt.Sprintf("已核对冻结产物（%s · %s）；按 Esc 返回复核页（不会提交决定）。", goalDisplayID(msg.ref), tail)
	return m, nil
}

// --- 构造受绑定复核命令与提交/重放/核对 ---

func (m *model) enterTaskReviewConfirm(action string, assertions []uiprotocol.TaskSteerAssertion, reason string) (tea.Model, tea.Cmd) {
	r := &m.review
	if ok, why := m.taskSteerBindingMatchesLive(r.binding); !ok {
		r.notice = "上下文已变化（" + why + "），未进入确认；按 Esc 返回。"
		return m, nil
	}
	switch action {
	case uiprotocol.TaskSteerReviewActionReverify:
		if ok, why := m.canReviewReverify(); !ok {
			r.notice = why
			return m, nil
		}
		if len(assertions) == 0 {
			r.notice = "补断言复验至少需要 1 条合法声明式断言；请按 A 添加。"
			return m, nil
		}
	case uiprotocol.TaskSteerReviewActionApprove:
		if ok, why := m.canReviewApprove(); !ok {
			r.notice = why
			return m, nil
		}
	case uiprotocol.TaskSteerReviewActionReject:
		if ok, why := m.canReviewReject(); !ok {
			r.notice = why
			return m, nil
		}
	default:
		return m, nil
	}

	detail := r.detail
	rev := r.currentReview()
	if detail == nil || rev == nil || detail.Revision == 0 ||
		strings.TrimSpace(rev.PermissionRef) == "" ||
		strings.TrimSpace(rev.ReviewDigest) == "" ||
		strings.TrimSpace(rev.CandidateID) == "" ||
		strings.TrimSpace(rev.PatchDigest) == "" ||
		strings.TrimSpace(rev.Run) == "" {
		r.notice = "当前复核回执绑定字段不完整（绝不手填摘要或引用）；请按 Ctrl+R 只读重检。"
		return m, nil
	}

	cmdID := newCommandID()
	if cmdID == "" {
		r.notice = "无法生成复核命令编号，请稍后重试。"
		return m, nil
	}

	steerIDs := make([]string, 0, len(rev.UnverifiedItems))
	for _, item := range rev.UnverifiedItems {
		if id := strings.TrimSpace(item.SteerID); id != "" && !slices.Contains(steerIDs, id) {
			steerIDs = append(steerIDs, id)
		}
	}
	frozenAssertions := cloneTaskSteerAssertions(assertions)
	trimmedReason := strings.TrimSpace(reason)

	args := uiprotocol.TasksSteerReviewArgs{
		CommandID:                 cmdID,
		TaskID:                    firstNonEmpty(strings.TrimSpace(rev.TaskID), strings.TrimSpace(detail.TaskID), r.binding.taskID),
		Action:                    action,
		ExpectedRevision:          detail.Revision,
		ExpectedBackendInstanceID: firstNonEmpty(r.binding.instanceID, detail.Base.InstanceID),
		ExpectedWorkspaceID:       r.binding.workspaceID,
		ExpectedWorkspaceRef:      firstNonEmpty(strings.TrimSpace(rev.WorkspaceRef), strings.TrimSpace(detail.WorkspaceRef), r.binding.workspaceRef),
		ExpectedGoalID:            firstNonEmpty(strings.TrimSpace(rev.GoalID), r.binding.goalID),
		ExpectedGoalRevision:      strings.TrimSpace(rev.GoalRevision),
		ExpectedRun:               strings.TrimSpace(rev.Run),
		ExpectedGrantEpoch:        rev.GrantEpoch,
		ExpectedPatchDigest:       strings.TrimSpace(rev.PatchDigest),
		ExpectedCandidateID:       strings.TrimSpace(rev.CandidateID),
		ExpectedSteerIDs:          steerIDs,
		PermissionRef:             strings.TrimSpace(rev.PermissionRef),
		ReviewDigest:              strings.TrimSpace(rev.ReviewDigest),
		Assertions:                frozenAssertions,
		Reason:                    trimmedReason,
	}

	r.pendingCmd = &taskReviewPendingCmd{
		action:           action,
		commandID:        cmdID,
		expectedRevision: detail.Revision,
		reviewDigest:     args.ReviewDigest,
		permissionRef:    args.PermissionRef,
		candidateID:      args.ExpectedCandidateID,
		patchDigest:      args.ExpectedPatchDigest,
		assertions:       cloneTaskSteerAssertions(frozenAssertions),
		reason:           trimmedReason,
		args:             args,
	}
	r.step = taskReviewStepConfirm
	r.scroll = 0
	r.writeErr = ""
	r.canReplay = false
	r.rejectReason.Blur()
	r.assertions.CloseEditor()
	r.notice = fmt.Sprintf("请核对上方冻结候选与绑定信息；按 Y 明确确认【%s】，按 N / Esc 返回（回车、空格与粘贴不会自动提交）。",
		taskReviewActionLabel(action))
	return m, nil
}

func (m *model) launchFrozenTaskReviewWrite(isReplay bool) (tea.Model, tea.Cmd) {
	r := &m.review
	if r.pendingCmd == nil {
		r.step = taskReviewStepMain
		r.notice = "缺少已冻结的复核参数，请重新检查。"
		return m, nil
	}
	if ok, reason := m.taskSteerBindingMatchesLive(r.binding); !ok {
		r.step = taskReviewStepMain
		r.pendingCmd = nil
		r.uncertain = false
		r.canReplay = false
		r.notice = "上下文已变化（" + reason + "），未提交复核；按 Esc 返回。"
		return m, nil
	}
	if r.binding.origin == taskSteerOriginChat {
		g := &m.chat.goal
		if g.control != nil && (g.control.pending || g.control.uncertain) {
			r.notice = "当前有任务控制命令在处理中，控制优先于复核，未提交。"
			return m, nil
		}
	}

	pending := *r.pendingCmd
	r.submitting = true
	r.waitStopped = false
	r.canReplay = false
	r.writeErr = ""
	if isReplay {
		r.notice = fmt.Sprintf("正在按原命令编号重放%s（核对号 %s，同一冻结候选不新开 L2）… Esc 仅停止本机等待。",
			taskReviewActionLabel(pending.action), goalDisplayID(pending.commandID))
	} else {
		r.notice = fmt.Sprintf("正在提交%s（核对号 %s，同一冻结候选不新开 L2）… Esc 仅停止本机等待。",
			taskReviewActionLabel(pending.action), goalDisplayID(pending.commandID))
	}
	binding := r.binding
	return m, startSlotRPC(&r.writeCancel, &r.writeGen, taskSteerRPCTimeout, binding.client,
		uiprotocol.FuncTasksSteerReview, pending.args,
		func(gen int, out uiprotocol.TaskDetailOut, err error) tea.Msg {
			return taskSteerReviewWriteMsg{
				gen:       gen,
				binding:   binding,
				action:    pending.action,
				commandID: pending.commandID,
				out:       out,
				err:       err,
			}
		})
}

func (m *model) stopTaskReviewLocalWait() {
	r := &m.review
	cancelSlot(&r.writeCancel)
	r.writeGen++
	r.submitting = false
	r.waitStopped = true
	r.uncertain = true
	r.canReplay = false
	r.step = taskReviewStepUncertain
	r.scroll = 0
	r.notice = "已停止本机等待复核回执（后台可能已处理，不代表已取消或已核准）；请按 Ctrl+R 只读核对原任务最新状态，绝不自动重发。"
}

func (m *model) applyTaskSteerReviewWriteMsg(msg taskSteerReviewWriteMsg) (tea.Model, tea.Cmd) {
	r := &m.review
	if r.pendingCmd == nil || msg.commandID != r.pendingCmd.commandID || msg.binding.taskID != r.binding.taskID {
		return m, nil
	}
	if ok, _ := m.taskSteerBindingMatchesLive(msg.binding); !ok {
		m.resetTaskSteerReview(taskSteerOriginNone)
		return m, nil
	}
	if msg.gen != r.writeGen {
		if !(r.waitStopped && r.uncertain && msg.err == nil && msg.out.TaskID == r.binding.taskID) {
			return m, nil
		}
	}
	r.writeCancel = nil
	r.submitting = false

	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) && r.waitStopped {
			return m, nil
		}
		errText := SafeText(msg.err.Error())
		code, _, hasCode := uiErrCode(msg.err)
		if hasCode && code == uiprotocol.CodeBackendChanged {
			m.markReviewOriginBackendChanged()
			r.uncertain = false
			r.canReplay = false
			r.pendingCmd = nil
			r.step = taskReviewStepMain
			r.writeErr = "目标执行服务实例已变化，旧实例复核已禁止"
			r.notice = r.writeErr + "；按 Esc 返回。"
			return m, nil
		}
		if isDefinitiveGoalTaskRejection(msg.err) || (hasCode && (code == uiprotocol.CodeInvalidArgument || code == uiprotocol.CodeInvalidState || code == uiprotocol.CodeAccessDenied || code == uiprotocol.CodeNotFound)) {
			r.uncertain = false
			r.canReplay = false
			r.pendingCmd = nil
			r.step = taskReviewStepMain
			r.writeErr = humanizeSteerBlockedReason(errText)
			r.notice = fmt.Sprintf("%s未生效（未自动重试）：%s；正在只读重检原任务最新状态…",
				taskReviewActionLabel(msg.action), r.writeErr)
			return m, m.startTaskReviewLoad()
		}
		// 丢回执、连接中断、超时或未知状态：进入待核对，先只读核对原任务，绝不自动重发。
		r.uncertain = true
		r.canReplay = false
		r.step = taskReviewStepUncertain
		r.writeErr = errText
		r.scroll = 0
		r.notice = fmt.Sprintf("%s回执待核对（核对号 %s，未自动重发）：%s；请按 Ctrl+R 只读核对原任务最新状态。",
			taskReviewActionLabel(msg.action), goalDisplayID(msg.commandID), errText)
		return m, nil
	}

	if reason, bad := validateBackendIdentity(r.binding.instanceID, msg.out.Base.InstanceID, "", nil); bad {
		m.markReviewOriginBackendChanged()
		r.uncertain = true
		r.canReplay = false
		r.step = taskReviewStepUncertain
		r.writeErr = reason
		r.notice = reason
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != r.binding.taskID {
		return m, nil
	}

	detail := msg.out
	pending := *r.pendingCmd
	r.uncertain = false
	r.canReplay = false
	r.waitStopped = false
	r.pendingCmd = nil
	r.writeErr = ""
	r.detail = cloneTaskDetail(&detail)
	r.binding.revision = detail.Revision
	r.binding.stage = strings.TrimSpace(detail.Stage)
	r.syncChecklistForDetail(r.detail)

	notice := formatTaskReviewResolvedNotice(pending.action, detail)
	// 若补断言复验未通过，保留只读结果视图以便立即查看逐条失败明细（禁止人工转绿）；其余终态关闭覆盖层并返回原视图。
	if rev := r.currentReview(); pending.action == uiprotocol.TaskSteerReviewActionReverify &&
		(strings.TrimSpace(detail.Stage) != "succeeded" || (rev != nil && rev.Status == uiprotocol.TaskSteerReviewStatusReverifyFail)) {
		r.step = taskReviewStepMain
		r.scroll = 0
		r.notice = notice + " 按 Esc 返回（机器复验未通过，禁止人工转绿）。"
		followCmd := m.syncTaskDetailAfterSteer(r.binding, detail, notice, false)
		return m, followCmd
	}

	r.open = false
	r.rejectReason.Blur()
	r.assertions.CloseEditor()
	followCmd := m.syncTaskDetailAfterSteer(r.binding, detail, notice, true)
	return m, followCmd
}

func (m *model) startTaskReviewReconcile() tea.Cmd {
	r := &m.review
	if r.binding.client == nil || r.binding.taskID == "" {
		return nil
	}
	if ok, reason := m.taskSteerBindingMatchesLive(r.binding); !ok {
		r.notice = "上下文已变化（" + reason + "），停止核对；按 Esc 返回。"
		return nil
	}
	r.reconciling = true
	r.notice = fmt.Sprintf("正在只读核对原任务 %s 最新复核状态（不自动重发）…", goalDisplayID(r.binding.taskID))
	binding := r.binding
	return startSlotRPC(&r.reconcileCancel, &r.reconcileGen, taskSteerRPCTimeout, binding.client,
		uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: binding.taskID},
		func(gen int, out uiprotocol.TaskDetailOut, err error) tea.Msg {
			return taskSteerReviewReconcileMsg{gen: gen, binding: binding, out: out, err: err}
		})
}

func (m *model) applyTaskSteerReviewReconcileMsg(msg taskSteerReviewReconcileMsg) (tea.Model, tea.Cmd) {
	r := &m.review
	if msg.gen != r.reconcileGen || msg.binding.taskID != r.binding.taskID {
		return m, nil
	}
	if ok, _ := m.taskSteerBindingMatchesLive(msg.binding); !ok {
		m.resetTaskSteerReview(taskSteerOriginNone)
		return m, nil
	}
	r.reconcileCancel = nil
	r.reconciling = false

	if msg.err != nil {
		if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeBackendChanged {
			m.markReviewOriginBackendChanged()
			r.canReplay = false
		}
		r.notice = "只读核对原任务失败：" + SafeText(msg.err.Error()) + "；未自动重发，请稍后再按 Ctrl+R 核对。"
		return m, nil
	}
	if reason, bad := validateBackendIdentity(r.binding.instanceID, msg.out.Base.InstanceID, "", nil); bad {
		m.markReviewOriginBackendChanged()
		r.canReplay = false
		r.notice = reason
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != r.binding.taskID {
		return m, nil
	}

	detail := msg.out
	r.detail = cloneTaskDetail(&detail)
	r.binding.revision = detail.Revision
	r.binding.stage = strings.TrimSpace(detail.Stage)
	r.syncChecklistForDetail(r.detail)

	notice, settled, stillSamePending := m.reconcileTaskReviewFromTaskDetail(detail)
	if settled {
		r.open = false
		r.rejectReason.Blur()
		r.assertions.CloseEditor()
		followCmd := m.syncTaskDetailAfterSteer(r.binding, detail, notice, true)
		return m, followCmd
	}
	_ = m.syncTaskDetailAfterSteer(r.binding, detail, "", false)
	if stillSamePending {
		r.canReplay = true
		r.notice = notice
		return m, nil
	}
	// 复核项已变更或过期（例如他端变动），清理旧待核对命令并回到主视图展示最新权威状态。
	r.uncertain = false
	r.canReplay = false
	r.pendingCmd = nil
	r.step = taskReviewStepMain
	r.notice = notice
	return m, nil
}

// syncOpenTaskReviewFromTaskDetail 在后台轮询或详情刷新带回更新修订时，同步已打开的复核覆盖层并失效过期勾选。
func (m *model) syncOpenTaskReviewFromTaskDetail(detail uiprotocol.TaskDetailOut) {
	r := &m.review
	if !r.open || r.submitting || r.uncertain || detail.TaskID != r.binding.taskID {
		return
	}
	if r.binding.instanceID != "" && detail.Base.InstanceID != "" && detail.Base.InstanceID != r.binding.instanceID {
		return
	}
	if detail.Revision <= r.binding.revision && strings.TrimSpace(detail.Stage) == r.binding.stage {
		return
	}
	r.detail = cloneTaskDetail(&detail)
	r.binding.revision = detail.Revision
	r.binding.stage = strings.TrimSpace(detail.Stage)
	r.syncChecklistForDetail(r.detail)
	rev := r.currentReview()
	settledOrExpired := strings.TrimSpace(detail.Stage) != taskStagePendingReview ||
		rev == nil || rev.Status != uiprotocol.TaskSteerReviewStatusPending || isSteerReviewExpired(rev, rev.Status)
	if r.step != taskReviewStepMain && r.step != taskReviewStepDiff {
		if settledOrExpired {
			r.step = taskReviewStepMain
			r.pendingCmd = nil
			r.rejectReason.Blur()
			r.assertions.CloseEditor()
			r.notice = "后台任务状态已更新，" + m.taskReviewReadyNotice()
		}
	} else if settledOrExpired {
		r.notice = m.taskReviewReadyNotice()
	}
}

// reconcileTaskReviewFromTaskDetail 根据后台权威 TaskDetailOut 收敛复核待核对状态（同时供轮询与 Ctrl+R 共用）。
func (m *model) reconcileTaskReviewFromTaskDetail(detail uiprotocol.TaskDetailOut) (notice string, settled bool, stillSamePending bool) {
	r := &m.review
	if !r.uncertain || r.pendingCmd == nil || detail.TaskID != r.binding.taskID {
		return "", false, false
	}
	if r.binding.instanceID != "" && detail.Base.InstanceID != "" && detail.Base.InstanceID != r.binding.instanceID {
		return "", false, false
	}
	pending := *r.pendingCmd
	rev := taskSteerReviewOf(&detail)
	tid := goalDisplayID(detail.TaskID)
	pres := DeriveTaskVerificationPresentation(&detail)

	if rev != nil && rev.CommandID != "" && rev.CommandID == pending.commandID {
		r.uncertain = false
		r.canReplay = false
		r.pendingCmd = nil
		summary := firstNonEmpty(pres.CompactSummary, taskReviewStatusLabel(rev.Status))
		return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：上次%s已生效（%s），未重复提交。",
			tid, detail.Revision, taskReviewActionLabel(pending.action), summary), true, false
	}
	if strings.TrimSpace(detail.Stage) != taskStagePendingReview {
		r.uncertain = false
		r.canReplay = false
		r.pendingCmd = nil
		extra := goalTaskStageLabel(detail.Stage)
		if pres.CompactSummary != "" {
			extra += " · " + pres.CompactSummary
		} else if rev != nil && rev.Status != "" {
			extra += " · " + taskReviewStatusLabel(rev.Status)
		}
		return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：复核已结束（%s），未重复提交。", tid, detail.Revision, extra), true, false
	}
	if rev != nil && rev.ReviewDigest == pending.reviewDigest && rev.PermissionRef == pending.permissionRef && detail.Revision == pending.expectedRevision {
		if isSteerReviewExpired(rev, rev.Status) {
			if pending.action == uiprotocol.TaskSteerReviewActionApprove {
				return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：人工复核审批已过期，原核准命令不再适用；可补断言复验或驳回。", tid, detail.Revision), false, false
			}
		}
		return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：上次%s尚未落盘（未自动重发）；按 R 可复用原命令编号重试一次，按 B 返回复核页。",
			tid, detail.Revision, taskReviewActionLabel(pending.action)), false, true
	}
	return fmt.Sprintf("已只读核对原任务 %s（修订 r%d）：复核绑定已变化，旧待核对命令已作废，请核对最新候选状态。", tid, detail.Revision), false, false
}

// --- 键盘、粘贴与滚轮分派 ---

func (m *model) handleTaskSteerReviewKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	r := &m.review
	if !r.open {
		return m, nil
	}
	key := msg.String()
	if key == "ctrl+c" {
		return m, m.quit()
	}
	switch r.step {
	case taskReviewStepDiff:
		return m.handleTaskReviewDiffKey(key)
	case taskReviewStepReverify:
		return m.handleTaskReviewReverifyKey(msg)
	case taskReviewStepRejectReason:
		return m.handleTaskReviewRejectReasonKey(msg)
	case taskReviewStepConfirm:
		return m.handleTaskReviewConfirmKey(key)
	case taskReviewStepUncertain:
		return m.handleTaskReviewUncertainKey(key)
	default:
		return m.handleTaskReviewMainKey(key)
	}
}

func (m *model) handleTaskSteerReviewPaste(msg tea.PasteMsg) tea.Cmd {
	r := &m.review
	if !r.open || r.submitting {
		return nil
	}
	// 主视图、差异页、确认页、待核对页：粘贴绝不触发勾选或提交。
	switch r.step {
	case taskReviewStepReverify:
		if r.assertions.editing {
			r.notice = "已粘贴到声明式断言输入栏（不会自动保存或提交）。"
			return r.assertions.HandleEditorPaste(msg)
		}
	case taskReviewStepRejectReason:
		var cmd tea.Cmd
		r.rejectReason, cmd = r.rejectReason.Update(msg)
		r.notice = "已粘贴到驳回原因输入框（不会自动提交）；按 Enter 进入确认页。"
		return cmd
	}
	return nil
}

func (m *model) handleTaskSteerReviewWheel(up bool) (tea.Model, tea.Cmd) {
	r := &m.review
	if !r.open {
		return m, nil
	}
	delta := chatWheelLines
	if r.step == taskReviewStepDiff {
		if up {
			r.diffScroll = max(r.diffScroll-delta, 0)
		} else {
			r.diffScroll += delta
		}
		return m, nil
	}
	if up {
		r.scroll = max(r.scroll-delta, 0)
	} else {
		r.scroll += delta
	}
	return m, nil
}

func (m *model) handleTaskReviewMainKey(key string) (tea.Model, tea.Cmd) {
	r := &m.review
	switch key {
	case "esc":
		m.closeTaskReviewPreserveInput("已退出冻结候选复核界面，未提交任何决定；原输入已保留。")
		return m, nil
	case "ctrl+r":
		r.notice = "正在只读重检原任务与冻结候选最新状态（不新开 L2）…"
		return m, m.startTaskReviewLoad()
	case "up", "k":
		if rev := r.currentReview(); rev != nil && len(rev.UnverifiedItems) > 0 && r.itemCursor > 0 {
			r.itemCursor--
			return m, nil
		}
		r.scroll = max(r.scroll-1, 0)
		return m, nil
	case "down", "j":
		if rev := r.currentReview(); rev != nil && len(rev.UnverifiedItems) > 0 && r.itemCursor < len(rev.UnverifiedItems)-1 {
			r.itemCursor++
			return m, nil
		}
		r.scroll++
		return m, nil
	case "pgup":
		r.scroll = max(r.scroll-6, 0)
		return m, nil
	case "pgdown":
		r.scroll += 6
		return m, nil
	case " ", "space", "x":
		rev := r.currentReview()
		if rev == nil || len(rev.UnverifiedItems) == 0 {
			r.notice = "当前没有待逐项勾选的未核实补充要求。"
			return m, nil
		}
		if r.detail == nil || strings.TrimSpace(r.detail.Stage) != taskStagePendingReview ||
			rev.Status != uiprotocol.TaskSteerReviewStatusPending || isSteerReviewExpired(rev, rev.Status) {
			r.notice = "当前复核已结束或已过期，仅支持只读查看（无法勾选核准）。"
			return m, nil
		}
		if ok, reason := steerReviewMachinePassed(r.detail, rev); !ok {
			r.notice = "【禁止人工转绿】" + reason
			return m, nil
		}
		idx := clampInt(r.itemCursor, 0, len(rev.UnverifiedItems)-1)
		k := r.unverifiedCheckKey(rev.UnverifiedItems[idx], idx)
		r.checkedItems[k] = !r.checkedItems[k]
		checked, total := r.checkedProgress()
		if checked == total {
			r.notice = fmt.Sprintf("已逐项检查完成（%d/%d）：可按 P 进入人工核准确认页，或按 A 补断言复验 / D 驳回。", checked, total)
		} else {
			r.notice = fmt.Sprintf("已勾选 %d/%d 项未核实补充要求；请继续逐项核对（也可按 V 查看补丁差异）。", checked, total)
		}
		return m, nil
	case "v", "ctrl+o":
		return m, m.openTaskReviewDiff(0)
	case "a":
		if ok, why := m.canReviewReverify(); !ok {
			r.notice = why
			return m, nil
		}
		r.step = taskReviewStepReverify
		r.scroll = 0
		if len(r.assertions.items) == 0 {
			r.assertions.OpenAdd()
			r.notice = "正在补充声明式验收断言（将在同一冻结候选上机器复验，不新开 L2）；Tab 切项，Enter 保存，Esc 取消。"
		} else {
			r.notice = "按 a 新增断言 · e 修改 · d 删除 · Enter 进入复验确认页 · Esc 返回复核主视图。"
		}
		return m, nil
	case "p":
		return m.enterTaskReviewConfirm(uiprotocol.TaskSteerReviewActionApprove, nil, "")
	case "d":
		if ok, why := m.canReviewReject(); !ok {
			r.notice = why
			return m, nil
		}
		r.step = taskReviewStepRejectReason
		r.rejectReason.Focus()
		r.notice = "可填写驳回原因（可留空），按 Enter 进入确认页，按 Esc 返回复核主视图（不会自动提交）。"
		return m, nil
	default:
		r.notice = "空格逐项勾选 · V 查看冻结补丁差异 · A 补断言复验 · P 人工核准 · D 驳回 · Ctrl+R 重检 · Esc 返回"
		return m, nil
	}
}

func (m *model) handleTaskReviewDiffKey(key string) (tea.Model, tea.Cmd) {
	r := &m.review
	switch key {
	case "esc":
		cancelSlot(&r.diffCancel)
		r.diffGen++
		r.diffLoading = false
		r.step = taskReviewStepMain
		r.notice = m.taskReviewReadyNotice()
		return m, nil
	case "tab":
		targets := r.reviewArtifactTargets()
		if len(targets) < 2 {
			r.notice = "当前冻结候选仅有一项产物可查看。"
			return m, nil
		}
		nextIdx := (r.diffArtifactIdx + 1) % len(targets)
		return m, m.openTaskReviewDiff(nextIdx)
	case "ctrl+r":
		targets := r.reviewArtifactTargets()
		if idx := clampInt(r.diffArtifactIdx, 0, max(len(targets)-1, 0)); idx < len(targets) {
			curOffset := uint64(0)
			if len(r.diffStack) > 0 {
				curOffset = r.diffStack[len(r.diffStack)-1]
			}
			return m, m.startTaskReviewDiffPage(targets[idx], curOffset)
		}
		return m, nil
	case "n":
		if r.diffLoading {
			return m, nil
		}
		if r.diffEOF {
			r.notice = "已经是冻结产物的最后一页。"
			return m, nil
		}
		targets := r.reviewArtifactTargets()
		if idx := clampInt(r.diffArtifactIdx, 0, max(len(targets)-1, 0)); idx < len(targets) {
			r.diffStack = append(r.diffStack, r.diffOffset)
			return m, m.startTaskReviewDiffPage(targets[idx], r.diffOffset)
		}
		return m, nil
	case "p":
		if r.diffLoading {
			return m, nil
		}
		if len(r.diffStack) == 0 {
			r.notice = "已经是第一页。"
			return m, nil
		}
		last := len(r.diffStack) - 1
		prevOffset := uint64(0)
		if last > 0 {
			prevOffset = r.diffStack[last-1]
		}
		r.diffStack = r.diffStack[:last]
		targets := r.reviewArtifactTargets()
		if idx := clampInt(r.diffArtifactIdx, 0, max(len(targets)-1, 0)); idx < len(targets) {
			return m, m.startTaskReviewDiffPage(targets[idx], prevOffset)
		}
		return m, nil
	case "up", "k":
		r.diffScroll = max(r.diffScroll-1, 0)
		return m, nil
	case "down", "j":
		r.diffScroll++
		return m, nil
	case "pgup":
		r.diffScroll = max(r.diffScroll-10, 0)
		return m, nil
	case "pgdown":
		r.diffScroll += 10
		return m, nil
	case "home":
		r.diffScroll = 0
		return m, nil
	}
	return m, nil
}

func (m *model) handleTaskReviewReverifyKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	r := &m.review
	if r.assertions.editing {
		saved, closed, cmd := r.assertions.HandleEditorKey(msg)
		if saved {
			r.notice = fmt.Sprintf("已添加声明式断言（共 %d 条）；按 a 继续添加，或按 Enter 进入复验确认页。", len(r.assertions.items))
			return m, cmd
		}
		if closed {
			if len(r.assertions.items) == 0 {
				r.step = taskReviewStepMain
				r.notice = "已取消补断言复验，未提交任何更改。"
			} else {
				r.notice = "已取消编辑当前断言；可继续修改或按 Enter 进入复验确认页。"
			}
			return m, cmd
		}
		return m, cmd
	}
	key := msg.String()
	switch key {
	case "esc":
		r.step = taskReviewStepMain
		r.notice = "已返回复核主视图，未提交复验。"
		return m, nil
	case "ctrl+r":
		return m, m.startTaskReviewLoad()
	case "up", "k":
		r.assertions.MoveCursor(-1)
		return m, nil
	case "down", "j":
		r.assertions.MoveCursor(1)
		return m, nil
	case "a", "ctrl+a":
		r.assertions.OpenAdd()
		r.notice = "正在新增声明式断言（纯数据，不含脚本或命令）；Tab 切项，Enter 保存，Esc 取消。"
		return m, nil
	case "e":
		if r.assertions.OpenEditSelected() {
			r.notice = "正在修改所选声明式断言；Tab 切项，Enter 保存，Esc 取消。"
		} else {
			r.notice = "当前没有断言可修改；请按 a 新增。"
		}
		return m, nil
	case "d", "backspace", "delete":
		if r.assertions.DeleteSelected() {
			r.notice = fmt.Sprintf("已移除所选断言（剩余 %d 条）。", len(r.assertions.items))
		}
		return m, nil
	case "c":
		if r.assertions.ClearAll() {
			r.notice = "已清空待复验断言列表。"
		}
		return m, nil
	case "enter":
		return m.enterTaskReviewConfirm(uiprotocol.TaskSteerReviewActionReverify, r.assertions.Items(), "")
	}
	return m, nil
}

func (m *model) handleTaskReviewRejectReasonKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	r := &m.review
	switch msg.String() {
	case "esc":
		r.rejectReason.Blur()
		r.step = taskReviewStepMain
		r.notice = "已取消驳回，未提交任何决定。"
		return m, nil
	case "enter":
		r.rejectReason.Blur()
		return m.enterTaskReviewConfirm(uiprotocol.TaskSteerReviewActionReject, nil, r.rejectReason.Value())
	}
	var cmd tea.Cmd
	r.rejectReason, cmd = r.rejectReason.Update(msg)
	return m, cmd
}

func (m *model) handleTaskReviewConfirmKey(key string) (tea.Model, tea.Cmd) {
	r := &m.review
	switch key {
	case "up", "k":
		r.scroll = max(r.scroll-1, 0)
		return m, nil
	case "down", "j":
		r.scroll++
		return m, nil
	case "pgup":
		r.scroll = max(r.scroll-6, 0)
		return m, nil
	case "pgdown":
		r.scroll += 6
		return m, nil
	case "esc", "n", "N":
		if r.submitting {
			m.stopTaskReviewLocalWait()
			return m, nil
		}
		backAction := ""
		if r.pendingCmd != nil {
			backAction = r.pendingCmd.action
		}
		r.pendingCmd = nil
		r.scroll = 0
		if backAction == uiprotocol.TaskSteerReviewActionReverify {
			r.step = taskReviewStepReverify
			r.notice = "已返回补断言复验编辑页，尚未提交。"
		} else {
			r.step = taskReviewStepMain
			r.notice = "已返回复核主视图，未提交任何决定。"
		}
		return m, nil
	case "y", "Y":
		if r.submitting {
			r.notice = "复核决定正在提交中，请稍候；按 Esc 仅停止本机等待（不代表已撤销）。"
			return m, nil
		}
		return m.launchFrozenTaskReviewWrite(false)
	default:
		r.notice = "请按 Y 明确确认提交，或按 N / Esc 返回（回车、空格与粘贴均不会自动确认）。"
		return m, nil
	}
}

func (m *model) handleTaskReviewUncertainKey(key string) (tea.Model, tea.Cmd) {
	r := &m.review
	switch key {
	case "up", "k":
		r.scroll = max(r.scroll-1, 0)
		return m, nil
	case "down", "j":
		r.scroll++
		return m, nil
	case "pgup":
		r.scroll = max(r.scroll-6, 0)
		return m, nil
	case "pgdown":
		r.scroll += 6
		return m, nil
	case "ctrl+r":
		if r.reconciling {
			r.notice = "正在只读核对原任务最新状态，请稍候…"
			return m, nil
		}
		return m, m.startTaskReviewReconcile()
	case "r", "R":
		if r.reconciling {
			r.notice = "正在只读核对原任务，请等待核对完成。"
			return m, nil
		}
		if !r.canReplay || r.pendingCmd == nil {
			r.notice = "请先按 Ctrl+R 只读核对原任务最新状态，确认未落盘后再决定是否按原命令编号重试。"
			return m, nil
		}
		return m.launchFrozenTaskReviewWrite(true)
	case "b", "B":
		if !r.canReplay {
			r.notice = "结果尚未完成只读核对，不能直接丢弃待核对命令；请先按 Ctrl+R 只读核对原任务。"
			return m, nil
		}
		// 经只读核对确认原请求未落盘时，允许用户放弃原命令返回主视图重新检查。
		r.uncertain = false
		r.canReplay = false
		r.pendingCmd = nil
		r.step = taskReviewStepMain
		r.notice = "已返回复核主视图（上次未落盘的请求已放弃，未自动提交）。"
		return m, nil
	case "esc":
		// 仅收起视图并保留待核对状态与原输入，绝不宣称已取消。
		r.open = false
		r.rejectReason.Blur()
		r.assertions.CloseEditor()
		m.restoreOriginAfterReviewClose("已收起复核待核对页（上次提交结果仍待核对，未自动重发）；按 Ctrl+R 只读核对原任务，原输入已保留。")
		return m, nil
	default:
		if r.canReplay {
			r.notice = "已核对未落盘：按 R 复用原命令编号重试一次 · B 返回复核页 · Ctrl+R 再次只读核对 · Esc 暂收起"
		} else {
			r.notice = "上次复核提交结果待核对（不自动重发）：请按 Ctrl+R 只读核对原任务最新状态，或按 Esc 暂收起。"
		}
		return m, nil
	}
}

func (m *model) closeTaskReviewPreserveInput(notice string) {
	r := &m.review
	cancelSlot(&r.loadCancel)
	r.loadGen++
	r.loading = false
	cancelSlot(&r.diffCancel)
	r.diffGen++
	r.diffLoading = false
	r.open = false
	r.rejectReason.Blur()
	r.assertions.CloseEditor()
	m.restoreOriginAfterReviewClose(notice)
}

func (m *model) restoreOriginAfterReviewClose(notice string) {
	switch m.review.binding.origin {
	case taskSteerOriginChat:
		if notice != "" {
			m.chat.notice = notice
		}
		m.restoreChatInputFocusIfIdle()
	case taskSteerOriginTaskDetail:
		if notice != "" {
			m.status = notice
		}
		m.tasks.input.Focus()
	case taskSteerOriginBoard:
		if notice != "" {
			m.board.notice = notice
		}
	}
}

func (m *model) markReviewOriginBackendChanged() {
	switch m.review.binding.origin {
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

// --- 渲染视图与标签 ---

func taskReviewActionLabel(action string) string {
	switch strings.TrimSpace(action) {
	case uiprotocol.TaskSteerReviewActionReverify:
		return "补断言机器复验"
	case uiprotocol.TaskSteerReviewActionApprove:
		return "人工复核核准"
	case uiprotocol.TaskSteerReviewActionReject:
		return "人工复核驳回"
	default:
		return "复核决定"
	}
}

// TaskVerificationPresentation 统一归纳任务独立验收与补充要求复核的真实展示结论：
// 严格区分机器通过、补断言机器复验通过、人工核准（非全量机验）、已驳回、未核实与过期，
// 同时保留原始机器验收结论，绝不用人工核准冒充机器通过。
type TaskVerificationPresentation struct {
	HasResult            bool
	HasReviewContext     bool
	Category             string // machine_passed | machine_reverified | human_approved | human_rejected | reverify_failed | machine_rejected | expired | unverified | superseded
	Headline             string // 简短权威最终结论
	CompactSummary       string // 用于终态提示、状态栏与只读回看摘要
	MachineSummary       string // 保留的原始机器验收结论
	Source               string // 规范化来源代码
	SourceLabel          string // 中文来源说明
	RawVerdict           string // 后端原始 Verdict（如 verified / rejected / inconclusive）
	ReviewStatus         string // 复核记录状态（若有）
	Approver             string // 复核处理人（若有）
	Reason               string // 复核或验收原因说明（若有）
	MachinePassed        *bool  // 原机器检查是否通过（保留真实三态）
	IsHumanApproved      bool   // 仅当机器检查通过且显式人工核准时为 true
	IsExpired            bool   // 人工复核审批是否已过期
	UnverifiedItemCount  int    // 尚未机验补充要求条目数
}

// DeriveTaskVerificationPresentation 基于权威 TaskDetailOut 派生统一的验收与补充复核展示结论，
// 供主对话进度卡片、终态提示、活动条、冻结候选复核页及后续看板/任务详情回看统一复用。
func DeriveTaskVerificationPresentation(detail *uiprotocol.TaskDetailOut) TaskVerificationPresentation {
	if detail == nil {
		return TaskVerificationPresentation{}
	}
	v := detail.Verification
	rev := taskSteerReviewOf(detail)
	stage := strings.TrimSpace(detail.Stage)
	if v == nil && rev == nil && stage != taskStagePendingReview {
		return TaskVerificationPresentation{}
	}

	rawVerdict := ""
	verReason := ""
	verSource := ""
	verReviewStatus := ""
	if v != nil {
		rawVerdict = strings.TrimSpace(v.Verdict)
		verReason = strings.TrimSpace(v.Reason)
		verSource = strings.TrimSpace(v.Source)
		verReviewStatus = strings.TrimSpace(v.HumanReviewStatus)
	}
	revSource := ""
	revStatus := ""
	approver := ""
	revReason := ""
	unverifiedN := 0
	if rev != nil {
		revSource = strings.TrimSpace(rev.Source)
		revStatus = strings.TrimSpace(rev.Status)
		approver = strings.TrimSpace(rev.Approver)
		revReason = strings.TrimSpace(rev.Reason)
		unverifiedN = len(rev.UnverifiedItems)
	}
	source := firstNonEmpty(verSource, revSource)
	reviewStatus := firstNonEmpty(revStatus, verReviewStatus)
	expired := isSteerReviewExpired(rev, reviewStatus)
	hasReviewContext := rev != nil ||
		stage == taskStagePendingReview ||
		source == uiprotocol.TaskVerificationSourceHumanApproved ||
		source == uiprotocol.TaskVerificationSourceHumanRejected ||
		source == uiprotocol.TaskVerificationSourceMachineReverified ||
		source == uiprotocol.TaskVerificationSourcePendingReview ||
		reviewStatus != "" ||
		(v != nil && v.HumanReviewed) ||
		(detail.Failure != nil && strings.TrimSpace(detail.Failure.Kind) == "human_review_rejected")

	var machinePassed *bool
	if rev != nil {
		mp, _ := steerReviewOriginalMachinePassed(detail, rev)
		machinePassed = &mp
	} else if v != nil && v.MachinePassed != nil {
		mp := *v.MachinePassed
		if detail.CodingSOP != nil {
			for _, chk := range detail.CodingSOP.Checks {
				if (chk.Kind == "spec" || chk.Kind == "standards") && chk.Status != "pass" && chk.Status != "passed" {
					mp = false
					break
				}
			}
		}
		machinePassed = &mp
	} else if rawVerdict != "" {
		switch rawVerdict {
		case "verified", "passed", "pass", "ok":
			mp := true
			machinePassed = &mp
		case "rejected", "failed", "fail":
			mp := false
			machinePassed = &mp
		}
	}
	machinePassedTrue := machinePassed != nil && *machinePassed
	machinePassedFalse := machinePassed != nil && !*machinePassed

	pres := TaskVerificationPresentation{
		HasResult:           true,
		HasReviewContext:    hasReviewContext,
		Source:              source,
		SourceLabel:         taskVerificationSourceLabel(source),
		RawVerdict:          rawVerdict,
		ReviewStatus:        reviewStatus,
		Approver:            approver,
		Reason:              firstNonEmpty(revReason, verReason),
		MachinePassed:       machinePassed,
		IsExpired:           expired,
		UnverifiedItemCount: unverifiedN,
	}

	// 1. 人工复核驳回（严格区别于机器失败，并保留原机器结论）
	if source == uiprotocol.TaskVerificationSourceHumanRejected ||
		reviewStatus == uiprotocol.TaskSteerReviewStatusRejected ||
		(detail.Failure != nil && strings.TrimSpace(detail.Failure.Kind) == "human_review_rejected") {
		pres.Category = "human_rejected"
		pres.Headline = "已驳回（人工复核驳回）"
		if pres.SourceLabel == "" {
			pres.SourceLabel = taskVerificationSourceLabel(uiprotocol.TaskVerificationSourceHumanRejected)
		}
		if machinePassedTrue {
			pres.MachineSummary = "原机器检查已通过（人工复核驳回）"
			pres.CompactSummary = "已驳回（人工复核驳回；原机器检查已通过）"
		} else if machinePassedFalse {
			pres.MachineSummary = "原机器检查未通过"
			pres.CompactSummary = "已驳回（人工复核驳回；原机器检查未通过）"
		} else {
			pres.MachineSummary = "人工复核驳回"
			pres.CompactSummary = "已驳回（人工复核驳回）"
		}
		return pres
	}

	// 2. 补断言机器复验未通过
	if reviewStatus == uiprotocol.TaskSteerReviewStatusReverifyFail ||
		(source == uiprotocol.TaskVerificationSourceMachineReverified && (rawVerdict == "rejected" || rawVerdict == "failed" || machinePassedFalse)) {
		pres.Category = "reverify_failed"
		pres.Headline = "补断言机器复验未通过"
		if pres.SourceLabel == "" {
			pres.SourceLabel = taskVerificationSourceLabel(uiprotocol.TaskVerificationSourceMachineReverified)
		}
		pres.MachineSummary = "补充声明式断言机器复验未通过"
		pres.CompactSummary = "补断言机器复验未通过（机器未通过）"
		return pres
	}

	// 3. 人工复核核准（仅在原机器检查通过时认定，绝不用人工核准冒充机器全量通过）
	if source == uiprotocol.TaskVerificationSourceHumanApproved || reviewStatus == uiprotocol.TaskSteerReviewStatusApproved {
		if machinePassedFalse {
			pres.Category = "machine_rejected"
			pres.Headline = "机器未通过（禁止人工转绿）"
			pres.MachineSummary = "原机器检查未通过（禁止人工核准转绿）"
			pres.CompactSummary = "机器未通过（禁止人工核准转绿）"
			return pres
		}
		pres.Category = "human_approved"
		pres.IsHumanApproved = true
		pres.Headline = "人工核准（非全量机验）"
		if pres.SourceLabel == "" {
			pres.SourceLabel = taskVerificationSourceLabel(uiprotocol.TaskVerificationSourceHumanApproved)
		}
		origVerdictTag := ""
		if rawVerdict == "inconclusive" {
			origVerdictTag = "，原机验结论 inconclusive"
		}
		if machinePassedTrue {
			pres.MachineSummary = "原机器检查已通过，补充要求未机验" + origVerdictTag
			pres.CompactSummary = "人工核准（非全量机验；原机器检查已通过，补充要求未机验）"
		} else {
			pres.MachineSummary = "补充要求未机验" + origVerdictTag
			pres.CompactSummary = "人工核准（非全量机验；补充要求未机验）"
		}
		return pres
	}

	// 4. 补断言机器复验通过（全量机器通过，含补充断言）
	if (source == uiprotocol.TaskVerificationSourceMachineReverified || reviewStatus == uiprotocol.TaskSteerReviewStatusReverified) &&
		reviewStatus != uiprotocol.TaskSteerReviewStatusSuperseded && !machinePassedFalse && rawVerdict != "inconclusive" {
		pres.Category = "machine_reverified"
		pres.Headline = "补断言机器复验通过"
		if pres.SourceLabel == "" {
			pres.SourceLabel = taskVerificationSourceLabel(uiprotocol.TaskVerificationSourceMachineReverified)
		}
		pres.MachineSummary = "原机器检查与补充声明式断言均已机器通过"
		pres.CompactSummary = "补断言机器复验通过（机器通过）"
		return pres
	}

	// 5. 人工复核审批已过期（不可凭旧审批核准）
	if expired {
		pres.Category = "expired"
		pres.Headline = "人工复核审批已过期（未核实）"
		if pres.SourceLabel == "" {
			pres.SourceLabel = "人工复核审批已过期"
		}
		if machinePassedTrue {
			pres.MachineSummary = "原机器检查已通过，补充要求未核实（审批已过期）"
			pres.CompactSummary = "已过期（人工复核审批已过期，不可凭旧审批核准；原机器检查已通过，补充要求未核实）"
		} else if machinePassedFalse {
			pres.MachineSummary = "原机器检查未通过（且复核审批已过期）"
			pres.CompactSummary = "已过期（人工复核审批已过期；原机器检查未通过）"
		} else {
			pres.MachineSummary = "补充要求未核实（审批已过期）"
			pres.CompactSummary = "已过期（人工复核审批已过期，补充要求未核实）"
		}
		return pres
	}

	// 6. 复核已失效或被取代
	if reviewStatus == uiprotocol.TaskSteerReviewStatusSuperseded {
		pres.Category = "superseded"
		pres.Headline = "复核已失效或被取代"
		if machinePassedFalse {
			pres.MachineSummary = "原机器检查未通过或候选校验异常"
		} else if machinePassedTrue {
			pres.MachineSummary = "原机器检查已通过，复核记录已失效或被取代"
		} else {
			pres.MachineSummary = "复核记录已失效或被取代"
		}
		pres.CompactSummary = "复核已失效或被取代"
		return pres
	}

	// 7. 待人工复核 / 补充要求未核实
	if stage == taskStagePendingReview || source == uiprotocol.TaskVerificationSourcePendingReview || reviewStatus == uiprotocol.TaskSteerReviewStatusPending {
		pres.Category = "unverified"
		if pres.SourceLabel == "" {
			pres.SourceLabel = taskVerificationSourceLabel(uiprotocol.TaskVerificationSourcePendingReview)
		}
		if machinePassedFalse {
			pres.Headline = "未核实（机器检查未通过，禁止人工转绿）"
			pres.MachineSummary = "原机器检查未通过（禁止人工核准转绿）"
			pres.CompactSummary = "未核实（原机器检查未通过，禁止人工转绿）"
		} else {
			pres.Headline = "未核实（待人工复核）"
			pres.MachineSummary = "原机器检查已通过，补充要求未机验（inconclusive）"
			pres.CompactSummary = "未核实（待人工复核；原机器检查已通过，补充要求未机验）"
		}
		return pres
	}

	// 8. 常规机器验收结果（无补充复核流程）
	switch rawVerdict {
	case "verified", "passed", "pass", "ok":
		pres.Category = "machine_passed"
		pres.Headline = "机器通过"
		pres.MachineSummary = "独立机器验收已通过"
		pres.CompactSummary = "机器通过"
	case "rejected", "failed", "fail":
		pres.Category = "machine_rejected"
		pres.Headline = "机器未通过"
		pres.MachineSummary = "独立机器验收未通过"
		pres.CompactSummary = "机器未通过"
	case "inconclusive":
		pres.Category = "unverified"
		pres.Headline = "未核实（无法确定）"
		pres.MachineSummary = "机器验收无法确定（inconclusive）"
		pres.CompactSummary = "未核实（无法确定）"
	default:
		pres.Category = "unverified"
		pres.Headline = goalVerdictLabel(rawVerdict)
		pres.MachineSummary = goalVerdictLabel(rawVerdict)
		pres.CompactSummary = goalVerdictLabel(rawVerdict)
	}
	return pres
}

// FormatTaskVerificationSummaryLine 生成单行真实复核/验收结论摘要，供任务详情与看板回看复用。
func FormatTaskVerificationSummaryLine(detail *uiprotocol.TaskDetailOut) string {
	pres := DeriveTaskVerificationPresentation(detail)
	if !pres.HasResult {
		return "验收：尚未出结论"
	}
	out := "验收：" + pres.Headline
	if pres.HasReviewContext && pres.MachineSummary != "" {
		out += " · 原机器结论：" + pres.MachineSummary
	} else if pres.RawVerdict != "" {
		out += "（" + SafeText(pres.RawVerdict) + "）"
	}
	if pres.SourceLabel != "" {
		out += " · 来源：" + pres.SourceLabel
	}
	if pres.Reason != "" {
		out += " · " + SafeText(pres.Reason)
	}
	return out
}

// FormatBoardGoalReviewSummary 为目标看板投影生成诚实的补充验收/复核回看摘要：
// 优先采用权威 TaskDetailOut；若仅有 BoardGoal 投影，则按交付证据与任务状态如实区分人工核准、补断言复验与待人工复核，绝不用人工冒充机器。
func FormatBoardGoalReviewSummary(g uiprotocol.BoardGoal, detail *uiprotocol.TaskDetailOut) string {
	if detail != nil {
		if pres := DeriveTaskVerificationPresentation(detail); pres.HasResult {
			return "验收回看：" + pres.CompactSummary
		}
	}
	if len(g.Deliveries) > 0 {
		latest := g.Deliveries[len(g.Deliveries)-1]
		for _, ev := range latest.Evidence {
			switch strings.TrimSpace(ev.Source) {
			case "human_review:steer_acceptance":
				return "验收回看：人工核准（非全量机验；原机器检查已通过，补充要求以人工复核为准）"
			case "machine_reverify:steer_assertions":
				if ev.Verified {
					return "验收回看：补断言机器复验通过（含原机器验收与补充声明式断言）"
				}
				return "验收回看：补断言机器复验未通过"
			}
		}
	}
	if g.CurrentTask != nil {
		switch strings.TrimSpace(g.CurrentTask.Status) {
		case taskStagePendingReview:
			return "验收回看：未核实（补充要求待人工复核，原机器检查结果以任务详情为准）"
		case "verification_failed":
			if sum := strings.TrimSpace(g.CurrentTask.Summary); sum != "" && strings.Contains(sum, "人工复核驳回") {
				return "验收回看：已驳回（人工复核驳回）"
			}
			return "验收回看：独立验收未通过"
		}
	}
	return ""
}

func taskReviewStatusLabel(status string) string {
	switch strings.TrimSpace(status) {
	case uiprotocol.TaskSteerReviewStatusPending:
		return "待人工复核（未核实）"
	case uiprotocol.TaskSteerReviewStatusApproved:
		return "人工核准（非全量机验）"
	case uiprotocol.TaskSteerReviewStatusRejected:
		return "已驳回（人工复核驳回）"
	case uiprotocol.TaskSteerReviewStatusReverified:
		return "补断言机器复验通过"
	case uiprotocol.TaskSteerReviewStatusReverifyFail:
		return "补断言机器复验未通过"
	case uiprotocol.TaskSteerReviewStatusExpired:
		return "人工复核审批已过期"
	case uiprotocol.TaskSteerReviewStatusSuperseded:
		return "复核已失效或被取代"
	default:
		return SafeText(status)
	}
}

func taskVerificationSourceLabel(source string) string {
	switch strings.TrimSpace(source) {
	case uiprotocol.TaskVerificationSourceMachine:
		return "机器独立验收"
	case uiprotocol.TaskVerificationSourceMachineReverified:
		return "同冻结候选补断言机器复验"
	case uiprotocol.TaskVerificationSourceHumanApproved:
		return "人工复核核准（原机器检查已通过，补充要求未机验、以人工复核为准，非全量机验）"
	case uiprotocol.TaskVerificationSourceHumanRejected:
		return "人工复核驳回"
	case uiprotocol.TaskVerificationSourcePendingReview:
		return "原机器检查已通过，补充要求未核实（待人工复核）"
	default:
		return ""
	}
}

func formatTaskReviewResolvedNotice(action string, detail uiprotocol.TaskDetailOut) string {
	tid := goalDisplayID(detail.TaskID)
	rev := taskSteerReviewOf(&detail)
	switch action {
	case uiprotocol.TaskSteerReviewActionReverify:
		if strings.TrimSpace(detail.Stage) == "succeeded" {
			return fmt.Sprintf("补充声明式断言在同一冻结候选上机器复验全部通过（任务 %s · 修订 r%d · 未新开 L2）。", tid, detail.Revision)
		}
		reason := ""
		if rev != nil && rev.Reason != "" {
			reason = "：" + SafeText(rev.Reason)
		} else if detail.Failure != nil && detail.Failure.Reason != "" {
			reason = "：" + SafeText(detail.Failure.Reason)
		}
		return fmt.Sprintf("补充声明式断言在冻结候选上机器复验未通过（任务 %s · 修订 r%d）%s。", tid, detail.Revision, reason)
	case uiprotocol.TaskSteerReviewActionApprove:
		return fmt.Sprintf("已完成人工复核核准放行（任务 %s · 修订 r%d · 旧机验通过，补充要求以人工复核为准，非全量机器断言通过，未自动合入原工程）。", tid, detail.Revision)
	case uiprotocol.TaskSteerReviewActionReject:
		return fmt.Sprintf("已驳回该冻结候选（任务 %s · 修订 r%d · 进入验收未通过）；原顾问对话保留。", tid, detail.Revision)
	default:
		return fmt.Sprintf("复核状态已更新（任务 %s · 修订 r%d · %s）。", tid, detail.Revision, goalTaskStageLabel(detail.Stage))
	}
}

func (m *model) taskSteerReviewHeader() string {
	r := &m.review
	stepTitle := "候选核对"
	switch r.step {
	case taskReviewStepDiff:
		stepTitle = "冻结补丁差异"
	case taskReviewStepReverify:
		stepTitle = "补断言复验"
	case taskReviewStepRejectReason:
		stepTitle = "填写驳回原因"
	case taskReviewStepConfirm:
		stepTitle = "确认复核决定"
	case taskReviewStepUncertain:
		stepTitle = "复核回执待核对"
	}
	parts := []string{"TEDA 冻结候选验收复核（人工核准/补断言复验）", stepTitle}
	if r.binding.taskID != "" {
		parts = append(parts, goalDisplayID(r.binding.taskID))
	}
	if r.binding.stage != "" {
		parts = append(parts, goalTaskStageLabel(r.binding.stage))
	}
	if r.binding.revision > 0 {
		parts = append(parts, fmt.Sprintf("r%d", r.binding.revision))
	}
	return strings.Join(parts, " · ")
}

func (m *model) taskSteerReviewFooter() string {
	r := &m.review
	switch r.step {
	case taskReviewStepDiff:
		return "↑↓/PgUp/PgDn 滚动  n 下一页  p 上一页  Tab 切补丁/报告  Ctrl+R 重载  Esc 返回复核"
	case taskReviewStepReverify:
		if r.assertions.editing {
			return "Tab/↑↓ 切项  ←/→ 切类型  Enter 保存断言  Esc 取消编辑  Ctrl+C 退出"
		}
		return "a 新增断言  e 修改  d 删除  c 清空  Enter 进入复验确认  Esc 返回复核"
	case taskReviewStepRejectReason:
		return "Enter 进入驳回确认页  Esc 返回复核（不会自动提交）  Ctrl+C 退出"
	case taskReviewStepConfirm:
		if r.submitting {
			return "正在提交复核决定…  Esc 仅停止本机等待（不代表已撤销）  Ctrl+C 退出"
		}
		return "Y 明确确认提交  N / Esc 返回  ↑↓/PgUp/PgDn 滚动  Ctrl+C 退出"
	case taskReviewStepUncertain:
		if r.canReplay {
			return "R 原命令重试一次  B 返回复核页  Ctrl+R 再次只读核对  Esc 暂收起"
		}
		return "Ctrl+R 只读核对原任务（不自动重发）  Esc 暂收起  Ctrl+C 退出"
	default:
		if r.detail != nil {
			rev := r.currentReview()
			stage := strings.TrimSpace(r.detail.Stage)
			if rev == nil || stage != taskStagePendingReview || (rev.Status != uiprotocol.TaskSteerReviewStatusPending && !isSteerReviewExpired(rev, rev.Status)) {
				return "V 查差异  Ctrl+R 只读重检  Esc 返回"
			}
			if isSteerReviewExpired(rev, rev.Status) {
				return "V 查差异  A 补断言复验  D 驳回  Ctrl+R 只读重检  Esc 返回"
			}
		}
		return "空格逐项勾选  V 查差异  A 补断言复验  P 人工核准  D 驳回  Ctrl+R 只读重检  Esc 返回"
	}
}

func (m *model) taskSteerReviewStatus() string {
	r := &m.review
	if r.notice != "" {
		return SafeText(r.notice)
	}
	if r.loading {
		return "正在只读核对原任务与冻结候选复核状态…"
	}
	if r.loadErr != "" {
		return "只读重检失败：" + SafeText(r.loadErr)
	}
	return "本界面针对同一冻结候选执行人工核准或补断言复验（区分常规执行审批，绝不新开 L2）。"
}

func (m *model) taskSteerReviewCursor() *tea.Cursor {
	r := &m.review
	if !r.open {
		return nil
	}
	if r.step == taskReviewStepRejectReason && r.rejectReason.Focused() {
		if cur := r.rejectReason.Cursor(); cur != nil {
			cur.Position.X += 11
			cur.Position.Y += 4
			return cur
		}
	}
	return nil
}

func (m *model) renderTaskSteerReviewView(width, height int) string {
	width = max(width, 24)
	height = max(height, 6)
	innerW := max(width-2, 12)
	r := &m.review

	var lines []string
	scroll := &r.scroll
	switch r.step {
	case taskReviewStepDiff:
		lines = m.taskReviewDiffLines(innerW)
		scroll = &r.diffScroll
	case taskReviewStepReverify:
		lines = m.taskReviewReverifyLines(innerW)
	case taskReviewStepRejectReason:
		lines = m.taskReviewRejectReasonLines(innerW)
	case taskReviewStepConfirm:
		lines = m.taskReviewConfirmLines(innerW)
	case taskReviewStepUncertain:
		lines = m.taskReviewUncertainLines(innerW)
	default:
		lines = m.taskReviewMainLines(innerW)
	}

	maxScroll := max(len(lines)-height, 0)
	*scroll = clampInt(*scroll, 0, maxScroll)

	out := make([]string, 0, height)
	for i := *scroll; i < len(lines) && len(out) < height; i++ {
		out = append(out, pad(" "+lines[i], width))
	}
	return fitLines(out, height, width)
}

func (m *model) taskReviewSummaryLines(width int) []string {
	r := &m.review
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	add("【补充要求冻结候选复核 · 非常规执行/计划审批】")
	add("边界说明：所有绑定取自后台当前可信回执（无需手填运行标识、摘要或引用）；针对同一冻结候选核对差异、补断言复验或人工核准/驳回，绝不新开 L2，绝不自动核准。")

	detail := r.detail
	rev := r.currentReview()
	if detail == nil {
		add("关联任务：" + firstNonEmpty(goalDisplayID(r.binding.taskID), "未知"))
		return lines
	}

	// 原任务与目标修订
	taskParts := []string{"原任务 " + goalDisplayID(detail.TaskID), "阶段 " + goalTaskStageLabel(detail.Stage), fmt.Sprintf("修订 r%d", detail.Revision)}
	if gid := firstNonEmpty(r.binding.goalID, func() string {
		if rev != nil {
			return rev.GoalID
		}
		return ""
	}()); gid != "" {
		taskParts = append(taskParts, "目标 "+goalDisplayID(gid))
	}
	if ws := firstNonEmpty(detail.WorkspaceLabel, detail.WorkspaceRef); ws != "" {
		taskParts = append(taskParts, "工程 "+ws)
	}
	add(strings.Join(taskParts, " · "))
	if gText := strings.TrimSpace(detail.Goal); gText != "" {
		add("原任务目标：" + gText)
	}

	if rev != nil {
		goalRev := firstNonEmpty(rev.GoalRevision, func() string {
			if detail.CodingSOP != nil {
				return detail.CodingSOP.GoalRevision
			}
			return ""
		}())
		candParts := []string{"冻结候选 " + goalDisplayID(rev.CandidateID), "运行 " + goalDisplayID(rev.Run), fmt.Sprintf("授权轮次 %d", rev.GrantEpoch)}
		if goalRev != "" {
			candParts = append(candParts, "目标修订 "+goalRev)
		}
		add(strings.Join(candParts, " · "))

		digestParts := []string{}
		if rev.PatchDigest != "" {
			digestParts = append(digestParts, "补丁摘要 "+goalDisplayID(rev.PatchDigest))
		}
		if rev.SnapshotDigest != "" {
			digestParts = append(digestParts, "快照 "+goalDisplayID(rev.SnapshotDigest))
		}
		if rev.TreeDigest != "" {
			digestParts = append(digestParts, "工作树 "+goalDisplayID(rev.TreeDigest))
		}
		if rev.PermissionRef != "" {
			digestParts = append(digestParts, "复核号 "+goalDisplayID(rev.PermissionRef))
		}
		if rev.ReviewDigest != "" {
			digestParts = append(digestParts, "绑定校验 "+goalDisplayID(rev.ReviewDigest))
		}
		if len(digestParts) > 0 {
			add(strings.Join(digestParts, " · "))
		}
		if detail.CodingSOP != nil && len(detail.CodingSOP.ChangedPaths) > 0 {
			add("变更文件：" + strings.Join(detail.CodingSOP.ChangedPaths, "、"))
		}
		if rev.ExpiresAt != "" {
			expTag := "有效期至 " + rev.ExpiresAt
			if isSteerReviewExpired(rev, rev.Status) {
				expTag += "（已过期，不可人工核准）"
			}
			add("审批时效：" + expTag)
		}
	}

	pres := DeriveTaskVerificationPresentation(detail)
	if pres.HasResult && (rev != nil || pres.HasReviewContext) {
		add("── 验收与复核结论 ──")
		add("最终结论：" + pres.Headline)
		if pres.SourceLabel != "" {
			add("验收来源：" + pres.SourceLabel)
		}
	}

	// 机器验收结果（始终保留原始机器结论，绝不用人工核准冒充机器通过）
	add("── 机器验收结果 ──")
	if rev != nil {
		if ok, reason := steerReviewOriginalMachinePassed(detail, rev); ok {
			switch {
			case pres.Category == "machine_reverified":
				add("机器结论：既有机器检查与补充声明式断言均已通过（已核验）")
			case strings.TrimSpace(rev.MachineVerdict) == "inconclusive" || pres.Category == "human_approved" || pres.Category == "unverified" || pres.Category == "expired":
				add("机器结论：既有机器检查已通过（补充要求未机验，原机验结论 inconclusive）")
			default:
				add("机器结论：既有机器检查已通过（" + firstNonEmpty(goalVerdictLabel(rev.MachineVerdict), "已核验") + "）")
			}
		} else {
			add("机器结论：【未通过】" + reason + "（机器已失败，绝不可人工转绿）")
		}
		if rev.MachineSummary != "" {
			add("机器摘要：" + rev.MachineSummary)
		}
	} else if detail.Verification != nil {
		add(goalVerificationText(detail))
	}
	if detail.CodingSOP != nil && len(detail.CodingSOP.Checks) > 0 {
		chkParts := make([]string, 0, len(detail.CodingSOP.Checks))
		for _, chk := range detail.CodingSOP.Checks {
			chkParts = append(chkParts, fmt.Sprintf("%s=%s", codingCheckKindLabel(chk.Kind), codingCheckStatusLabel(chk.Status)))
		}
		add("独立检查明细：" + strings.Join(chkParts, " · "))
	}
	if rev != nil && len(rev.AssertionChecks) > 0 {
		add("补充断言机器复验明细：")
		for i, c := range rev.AssertionChecks {
			mark := "[通过]"
			if !c.OK {
				mark = "[未通过]"
			}
			line := fmt.Sprintf("  %d) %s %s · 路径 %s", i+1, mark, steerAssertionKindLabel(c.Kind), c.Path)
			if c.Reason != "" {
				line += " · " + c.Reason
			}
			add(line)
		}
	}
	return lines
}

func codingCheckKindLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case "behavior":
		return "行为验收"
	case "spec":
		return "目标范围"
	case "standards":
		return "工程规范"
	default:
		return SafeText(kind)
	}
}

func codingCheckStatusLabel(status string) string {
	switch strings.TrimSpace(status) {
	case "pass", "passed":
		return "通过"
	case "human_approved":
		return "人工核准"
	case "fail", "failed", "rejected":
		return "失败"
	case "env_error":
		return "环境异常"
	default:
		return SafeText(status)
	}
}

func (m *model) taskReviewMainLines(width int) []string {
	r := &m.review
	lines := m.taskReviewSummaryLines(width)
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	if r.loading {
		add("正在只读重检后台最新复核状态…")
	}
	if r.loadErr != "" {
		add("重检错误：" + r.loadErr)
	}
	if r.writeErr != "" {
		add("上次操作未生效：" + r.writeErr)
	}

	rev := r.currentReview()
	if rev == nil {
		add("当前任务没有待人工复核记录；按 Ctrl+R 只读重检或 Esc 返回。")
		return lines
	}

	stage := ""
	if r.detail != nil {
		stage = strings.TrimSpace(r.detail.Stage)
	}
	expired := isSteerReviewExpired(rev, rev.Status)
	activePending := stage == taskStagePendingReview && rev.Status == uiprotocol.TaskSteerReviewStatusPending && !expired
	pres := DeriveTaskVerificationPresentation(r.detail)

	// 补充要求明细：待复核时可逐项勾选，已过期或已结算时仅只读展示，不误导“未勾选”。
	if activePending {
		checked, total := r.checkedProgress()
		add(fmt.Sprintf("── 尚未核实的补充要求（逐项检查：%d/%d 已勾选；↑↓ 选择，空格勾选）──", checked, total))
	} else {
		sectionTitle := "── 补充要求复核明细（只读）──"
		switch pres.Category {
		case "human_approved":
			sectionTitle = "── 补充要求明细（已由人工复核核准，未机验 · 只读回看）──"
		case "machine_reverified":
			sectionTitle = "── 补充要求明细（已补断言机器复验通过 · 只读回看）──"
		case "human_rejected":
			sectionTitle = "── 补充要求明细（已由人工复核驳回 · 只读回看）──"
		case "reverify_failed":
			sectionTitle = "── 补充要求明细（补断言机器复验未通过 · 只读回看）──"
		case "expired":
			sectionTitle = "── 尚未核实的补充要求（人工复核审批已过期 · 不可勾选核准）──"
		case "superseded":
			sectionTitle = "── 补充要求明细（原复核已失效或被取代 · 只读回看）──"
		}
		add(sectionTitle)
	}
	if len(rev.UnverifiedItems) == 0 {
		add("  （无具体未核实明细条目）")
	} else {
		for i, item := range rev.UnverifiedItems {
			meta := []string{goalDisplayID(item.SteerID)}
			if item.GoalRevision != "" {
				meta = append(meta, "目标修订 "+item.GoalRevision)
			}
			if item.AppliedRun != "" {
				meta = append(meta, "运行 "+goalDisplayID(item.AppliedRun))
			}
			if item.AppliedRevision > 0 {
				meta = append(meta, fmt.Sprintf("r%d", item.AppliedRevision))
			}
			if activePending {
				cur := "  "
				if i == r.itemCursor {
					cur = "▸ "
				}
				box := "[ ]"
				if r.checkedItems[r.unverifiedCheckKey(item, i)] {
					box = "[x]"
				}
				add(fmt.Sprintf("%s%s %d) %s（%s）", cur, box, i+1, item.Addition, strings.Join(meta, " · ")))
			} else {
				add(fmt.Sprintf("  %d) %s（%s）", i+1, item.Addition, strings.Join(meta, " · ")))
			}
		}
	}

	diffStatus := "尚未查看补丁差异（建议先按 V 核对冻结补丁差异）"
	if !activePending && !r.diffViewed {
		diffStatus = "按 V 可只读回看冻结补丁差异与独立验收报告"
	} else if r.diffViewed {
		diffStatus = "已核对冻结补丁差异（按 V 可随时再次查看）"
	}
	add("差异核对：" + diffStatus)

	// 若复核已结算或已过期，清晰展示最终来源、原机器结论与只读状态。
	if !activePending {
		if expired && stage == taskStagePendingReview {
			add("── 复核状态（审批已过期）──")
		} else {
			add("── 复核状态（只读回看）──")
		}
		add("状态：" + taskReviewStatusLabel(rev.Status))
		if pres.Headline != "" {
			add("最终结论：" + pres.Headline)
		}
		if pres.MachineSummary != "" {
			add("原机器结论：" + pres.MachineSummary)
		}
		if src := firstNonEmpty(taskVerificationSourceLabel(rev.Source), pres.SourceLabel); src != "" {
			add("验收来源：" + src)
		}
		if rev.Approver != "" {
			add("处理人：" + rev.Approver)
		}
		if rev.Reason != "" {
			add("说明：" + rev.Reason)
		}
		if rev.DecidedAt != "" {
			add("处理时间：" + rev.DecidedAt)
		}
		if rev.BlockedReason != "" {
			add("提示：" + humanizeSteerBlockedReason(rev.BlockedReason))
		}
		if !(expired && stage == taskStagePendingReview) {
			return lines
		}
	}

	add("── 可执行复核操作（绝不自动核准，绝不新开 L2）──")
	add("  [V] 核对冻结补丁差异与验收报告（只读）")
	if ok, why := m.canReviewReverify(); ok {
		add("  [A] 补充可信声明式断言并在同一冻结候选上机器复验")
	} else {
		add("  [A 不可用] " + why)
	}
	if ok, why := m.canReviewApprove(); ok {
		add("  [P] 逐项检查完成，进入人工复核核准确认页（标记为人工复核，非全量机验）")
	} else {
		add("  [P 暂不可用] " + why)
	}
	if ok, why := m.canReviewReject(); ok {
		add("  [D] 明确驳回该冻结候选（可选填写驳回原因）")
	} else {
		add("  [D 不可用] " + why)
	}
	return lines
}

func (m *model) taskReviewDiffLines(width int) []string {
	r := &m.review
	var lines []string
	add := func(text string) {
		lines = append(lines, wrap(SafeText(text), width)...)
	}
	kindLabel := "冻结补丁差异"
	if r.diffKind == "report" || strings.HasPrefix(r.diffRef, "report/") {
		kindLabel = "独立验收报告"
	}
	add(fmt.Sprintf("── %s（只读 · %s）──", kindLabel, firstNonEmpty(goalDisplayID(r.diffRef), "未绑定")))
	if b := r.diffBinding; b != nil {
		add(fmt.Sprintf("绑定校验：候选 %s · 运行 %s · 补丁 %s · 内容 %s",
			goalDisplayID(b.CandidateID), goalDisplayID(b.Run), goalDisplayID(b.PatchDigest), goalDisplayID(b.ContentDigest)))
	}
	if r.diffLoading {
		add("正在按可信回执读取冻结产物内容…")
		return lines
	}
	if r.diffErr != "" {
		add("读取失败：" + r.diffErr)
		return lines
	}
	if strings.TrimSpace(r.diffData) == "" {
		add("（产物内容为空）")
	} else {
		for _, rawLine := range strings.Split(strings.ReplaceAll(r.diffData, "\r\n", "\n"), "\n") {
			lines = append(lines, wrap(SafeText(rawLine), width)...)
		}
	}
	if r.diffEOF {
		add("── 已到末尾（Esc 返回复核主视图，不会提交决定）──")
	} else {
		add(fmt.Sprintf("── 当前偏移 %d（n 下一页 · p 上一页 · Esc 返回复核主视图）──", r.diffOffset))
	}
	return lines
}

func (m *model) taskReviewReverifyLines(width int) []string {
	r := &m.review
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}
	add("── 补充声明式验收断言复验（针对同一冻结候选，绝不新开 L2）──")
	if rev := r.currentReview(); rev != nil {
		add(fmt.Sprintf("冻结候选：%s · 补丁 %s · 目标修订 %s",
			goalDisplayID(rev.CandidateID), goalDisplayID(rev.PatchDigest), firstNonEmpty(rev.GoalRevision, "当前")))
		if len(rev.UnverifiedItems) > 0 {
			add("待核实补充要求：")
			for i, item := range rev.UnverifiedItems {
				add(fmt.Sprintf("  %d) %s", i+1, item.Addition))
			}
		}
	}
	if r.assertions.editing {
		lines = append(lines, r.assertions.RenderEditorLines(width)...)
	} else {
		header := fmt.Sprintf("待复验声明式断言列表（已选 %d 条；a 新增 · e 修改 · d 删除 · c 清空 · Enter 进确认页）：", len(r.assertions.items))
		emptyHint := "（尚未添加断言；请按 a 新增至少 1 条纯数据声明式断言，不含脚本或命令）"
		lines = append(lines, r.assertions.RenderListLines(width, true, header, emptyHint)...)
	}
	return lines
}

func (m *model) taskReviewRejectReasonLines(width int) []string {
	r := &m.review
	resizeTextInput(&r.rejectReason, max(width-12, 12))
	var lines []string
	add := func(text string) {
		lines = append(lines, wrap(SafeText(text), width)...)
	}
	add("── 驳回冻结候选 · 填写原因（可选）──")
	if rev := r.currentReview(); rev != nil {
		add(fmt.Sprintf("冻结候选：%s · 补丁 %s · 目标修订 %s",
			goalDisplayID(rev.CandidateID), goalDisplayID(rev.PatchDigest), firstNonEmpty(rev.GoalRevision, "当前")))
	}
	lines = append(lines, clip("驳回原因："+r.rejectReason.View(), width))
	add("操作：按 Enter 进入确认页（不会自动提交），按 Esc 返回复核主视图。")
	return lines
}

func (m *model) taskReviewConfirmLines(width int) []string {
	r := &m.review
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	action := ""
	if r.pendingCmd != nil {
		action = r.pendingCmd.action
	}
	title := fmt.Sprintf("── 确认【%s】（按 Y 明确确认提交，N/Esc 返回）──", taskReviewActionLabel(action))
	if r.submitting {
		title = fmt.Sprintf("── 正在提交【%s】，等待后台回执（Esc 仅停止本机等待）──", taskReviewActionLabel(action))
	}
	add(title)
	if r.pendingCmd != nil {
		add(fmt.Sprintf("核对号：%s · 冻结候选 %s · 补丁 %s · 基线修订 r%d",
			goalDisplayID(r.pendingCmd.commandID),
			goalDisplayID(r.pendingCmd.candidateID),
			goalDisplayID(r.pendingCmd.patchDigest),
			r.pendingCmd.expectedRevision))
	}
	switch action {
	case uiprotocol.TaskSteerReviewActionReverify:
		add("执行边界：在同一冻结候选上逐条机器求值下方声明式断言，绝不新开 L2 运行。")
		if r.pendingCmd != nil {
			for i, a := range r.pendingCmd.assertions {
				add(fmt.Sprintf("  %d) %s", i+1, formatSteerAssertionSummary(a)))
			}
		}
	case uiprotocol.TaskSteerReviewActionApprove:
		add("执行边界：既有机器检查已通过，本次为【人工复核核准】放行（明确标明人工复核而非全量机器断言通过，绝不新开 L2，不自动合入原工程）。")
		if rev := r.currentReview(); rev != nil {
			add(fmt.Sprintf("已逐项核对确认的补充要求（共 %d 项）：", len(rev.UnverifiedItems)))
			for i, item := range rev.UnverifiedItems {
				add(fmt.Sprintf("  [x] %d) %s", i+1, item.Addition))
			}
		}
	case uiprotocol.TaskSteerReviewActionReject:
		add("执行边界：明确驳回该冻结候选并进入验收未通过状态，保留原任务与对话供后续重试或调整。")
		if r.pendingCmd != nil && r.pendingCmd.reason != "" {
			add("驳回原因：" + r.pendingCmd.reason)
		} else {
			add("驳回原因：（使用默认驳回说明）")
		}
	}
	lines = append(lines, m.taskReviewSummaryLines(width)...)
	if !r.submitting {
		add("操作：按 Y 明确确认提交，按 N 或 Esc 返回（回车、空格与粘贴均不会自动确认）。")
	}
	return lines
}

func (m *model) taskReviewUncertainLines(width int) []string {
	r := &m.review
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}
	add("── 冻结候选复核回执待核对（绝不自动重发或自动核准）──")
	if r.pendingCmd != nil {
		add(fmt.Sprintf("上次操作：%s · 核对号 %s · 冻结候选 %s · 基线修订 r%d",
			taskReviewActionLabel(r.pendingCmd.action),
			goalDisplayID(r.pendingCmd.commandID),
			goalDisplayID(r.pendingCmd.candidateID),
			r.pendingCmd.expectedRevision))
	}
	if r.waitStopped {
		add("状态：已停止本机等待；后台可能已接收并处理该复核请求，不能当作已取消或已核准。")
	}
	if r.writeErr != "" {
		add("原因：" + r.writeErr)
	}
	if r.reconciling {
		add("正在只读查询原任务最新状态以核对是否已生效…")
	} else if r.canReplay {
		add("只读核对结果：原任务仍处于待人工复核且上次提交尚未落盘；按 R 可复用原命令编号重试一次，按 B 返回复核主视图，按 Ctrl+R 再次只读核对。")
	} else {
		add("下一步：按 Ctrl+R 只读核对原任务最新状态；核对前绝不自动重发。按 Esc 暂收起并保留原输入。")
	}
	return lines
}
