package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	// goalControlTimeout 覆盖 ui.tasks.cancel / pause / resume 单次调用的有界期限。
	goalControlTimeout = 30 * time.Second
)

type goalControlAction int

const (
	goalControlNone goalControlAction = iota
	goalControlCancel
	goalControlPause
	goalControlResume
)

type goalControlSource int

const (
	goalControlSourceNatural goalControlSource = iota + 1
	goalControlSourceEsc
)

// GoalControlStatus 描述当前持久任务的控制状态与可用自然语言控制提示，供进度视图只读接入。
type GoalControlStatus struct {
	Active          bool
	TaskID          string
	Revision        uint64
	Stage           string
	InstanceID      string
	PendingAction   string // "cancel" / "pause" / "resume" / ""
	UncertainAction string // "cancel" / "pause" / "resume" / ""
	CommandID       string
	CanStop         bool
	CanPause        bool
	CanResume       bool
	PauseSupported  bool
	PauseKnown      bool
	PauseReason     string
	EscHint         string
	NaturalHint     string
	StatusNotice    string
}

// chatGoalControlState 记录当前任务控制命令的在途/待核对状态，防止同一状态并发发出两次控制。
type chatGoalControlState struct {
	runGen       int
	ctrlGen      int
	taskID       string
	goalID       string
	goalText     string
	workspaceRef string
	runID        string
	attempts     int
	revision     uint64
	stage        string
	instanceID   string
	action       goalControlAction
	source       goalControlSource
	commandID    string
	pending      bool
	reconciling  bool // F044: RevisionMismatch 后只读核对同一实例/任务/目标/运行中
	reconciled   bool // F044: 本次停止意图最多只做一次只读核对并重发，禁止循环
	uncertain    bool
	waitStopped  bool
	errMsg       string
}

// goalControlMsg 是 ui.tasks.cancel / pause / resume 的异步回执。
type goalControlMsg struct {
	runGen     int
	ctrlGen    int
	convGen    int
	convRef    string
	taskID     string
	commandID  string
	action     goalControlAction
	instanceID string
	out        uiprotocol.TaskDetailOut
	err        error
}

// goalControlReconcileMsg 是 F044 在停止请求收到 RevisionMismatch 后发起只读 ui.tasks.get 核对的回执。
type goalControlReconcileMsg struct {
	runGen     int
	ctrlGen    int
	convGen    int
	convRef    string
	taskID     string
	instanceID string
	out        uiprotocol.TaskDetailOut
	err        error
}

// goalTaskActiveRunID 返回任务详情中的当前活跃运行标识（无运行标识时返回空串）。
// 兼容后台 [ActiveRun, LastRun] 顺序与按 Attempt/StartedAt 递增的记录顺序。
func goalTaskActiveRunID(detail *uiprotocol.TaskDetailOut) string {
	if detail == nil {
		return ""
	}
	if len(detail.Runs) > 0 {
		best := detail.Runs[0]
		bestTime, hasBestTime := goalParseTime(best.StartedAt)
		for _, r := range detail.Runs[1:] {
			if r.Attempt > best.Attempt {
				best = r
				bestTime, hasBestTime = goalParseTime(r.StartedAt)
				continue
			}
			if r.Attempt == best.Attempt {
				if ts, ok := goalParseTime(r.StartedAt); ok && (!hasBestTime || ts.After(bestTime)) {
					best = r
					bestTime, hasBestTime = ts, true
				}
			}
		}
		if id := strings.TrimSpace(best.Run); id != "" {
			return id
		}
	}
	if len(detail.Pending) > 0 {
		return strings.TrimSpace(detail.Pending[0].Run)
	}
	return ""
}

// goalTaskCanonicalGoalID 返回持久任务绑定的规范目标标识（优先 CodingSOP.GoalID，再退回启动回执 GoalID）。
func goalTaskCanonicalGoalID(run *chatGoalRun, detail *uiprotocol.TaskDetailOut) string {
	if detail != nil && detail.CodingSOP != nil {
		if id := strings.TrimSpace(detail.CodingSOP.GoalID); id != "" {
			return id
		}
	}
	if run != nil {
		if id := strings.TrimSpace(run.result.GoalID); id != "" {
			return id
		}
	}
	return ""
}

func goalControlActionCode(action goalControlAction) string {
	switch action {
	case goalControlCancel:
		return "cancel"
	case goalControlPause:
		return "pause"
	case goalControlResume:
		return "resume"
	default:
		return ""
	}
}

func goalControlActionLabel(action goalControlAction) string {
	switch action {
	case goalControlCancel:
		return "停止"
	case goalControlPause:
		return "暂停"
	case goalControlResume:
		return "继续"
	default:
		return "控制"
	}
}

func goalControlPhrase(action goalControlAction) string {
	switch action {
	case goalControlCancel:
		return "停止当前任务"
	case goalControlPause:
		return "暂停当前任务"
	case goalControlResume:
		return "继续当前任务"
	default:
		return ""
	}
}

// parseGoalControlPhrase 严格整句匹配“停止当前任务”“暂停当前任务”“继续当前任务”。
// 拒绝否定、疑问、引述、多行、模糊语义与夹字。
func parseGoalControlPhrase(text string) (goalControlAction, bool) {
	s, ok := normalizeStrictExactPhrase(text)
	if !ok {
		return goalControlNone, false
	}
	switch s {
	case "停止当前任务":
		return goalControlCancel, true
	case "暂停当前任务":
		return goalControlPause, true
	case "继续当前任务":
		return goalControlResume, true
	default:
		return goalControlNone, false
	}
}

// goalRunPauseCapability 判断目标执行服务是否声明支持检查点暂停/恢复。
// 若快照与握手能力均未声明任务能力字段，则 known=false，交由真实后端 RPC 裁决。
func goalRunPauseCapability(run *chatGoalRun) (supported bool, known bool, reason string) {
	if run == nil {
		return false, false, ""
	}
	if run.task != nil {
		tc := run.task.Capabilities
		if tc.CheckpointPause || tc.ExecutionAvailable || tc.Mode != "" || tc.Reason != "" {
			return tc.CheckpointPause, true, SafeText(strings.TrimSpace(tc.Reason))
		}
	}
	tc := run.caps.Tasks
	if tc.CheckpointPause || tc.ExecutionAvailable || tc.Mode != "" || tc.Reason != "" {
		return tc.CheckpointPause, true, SafeText(strings.TrimSpace(tc.Reason))
	}
	return false, false, ""
}

func isGoalTaskActiveForEsc(stage string) bool {
	stage = strings.TrimSpace(stage)
	if stage == "" || isGoalTaskTerminal(stage) || stage == "paused" || stage == taskStagePendingReview {
		return false
	}
	return true
}

func isGoalTaskPausableStage(stage string) bool {
	switch strings.TrimSpace(stage) {
	case "starting", "preparing", "queued", "pending", "running", "executing", "waiting_approval", "freezing", "verifying":
		return true
	default:
		return false
	}
}

// ChatGoalControlStatus 返回当前原对话持久任务的控制状态与自然语言提示，供进度视图只读接入。
func (m *model) ChatGoalControlStatus() GoalControlStatus {
	c := &m.chat
	g := &c.goal
	run := g.run
	if run == nil || run.taskID() == "" || run.convGen != c.convGen || run.convRef != c.ref {
		return GoalControlStatus{}
	}
	pauseSupported, pauseKnown, pauseReason := goalRunPauseCapability(run)
	st := GoalControlStatus{
		Active:         true,
		TaskID:         run.taskID(),
		Stage:          run.stage(),
		InstanceID:     run.caps.InstanceID,
		PauseSupported: pauseSupported,
		PauseKnown:     pauseKnown,
		PauseReason:    pauseReason,
	}
	if run.task != nil {
		st.Revision = run.task.Revision
	}
	if ctrl := g.control; ctrl != nil {
		st.CommandID = ctrl.commandID
		if ctrl.pending {
			st.PendingAction = goalControlActionCode(ctrl.action)
			if ctrl.reconciling {
				st.EscHint = "Esc 取消本机核对（尚未重新发出停止）"
				st.StatusNotice = fmt.Sprintf("任务 %s 修订已变化，正在只读核对同一实例、目标与运行后再处理停止意图…",
					goalDisplayID(ctrl.taskID))
				return st
			}
			st.EscHint = "Esc 停止本机等待（不代表已停止）"
			st.StatusNotice = fmt.Sprintf("正在请求%s任务 %s（修订 r%d · 命令 %s）…",
				goalControlActionLabel(ctrl.action), goalDisplayID(ctrl.taskID), ctrl.revision, SafeText(ctrl.commandID))
			return st
		}
		if ctrl.uncertain {
			st.UncertainAction = goalControlActionCode(ctrl.action)
			st.EscHint = "控制结果待核对，按 Ctrl+R 只读核对原任务"
			st.StatusNotice = fmt.Sprintf("%s请求待核对（任务 %s · 命令 %s，不重复执行）：请按 Ctrl+R 只读核对原任务。",
				goalControlActionLabel(ctrl.action), goalDisplayID(ctrl.taskID), SafeText(ctrl.commandID))
			return st
		}
	}

	if run.task == nil || run.task.Revision == 0 || run.backendChanged {
		return st
	}
	stage := strings.TrimSpace(run.task.Stage)
	var phrases []string
	switch {
	case isGoalTaskTerminal(stage):
		if stage == "canceled" || stage == "cancelled" {
			st.StatusNotice = fmt.Sprintf("任务 %s 已停止（已取消）。", goalDisplayID(st.TaskID))
		}
	case stage == "cancel_requested":
		st.StatusNotice = fmt.Sprintf("任务 %s 正在停止（修订 r%d），等待后台确认清理…", goalDisplayID(st.TaskID), st.Revision)
	case stage == "pause_requested":
		st.CanStop = true
		st.EscHint = "Esc 停止当前任务"
		phrases = append(phrases, "“停止当前任务”")
		st.StatusNotice = fmt.Sprintf("任务 %s 正在暂停（修订 r%d），等待后台冻结检查点…", goalDisplayID(st.TaskID), st.Revision)
	case stage == "paused":
		st.CanStop = true
		if !pauseKnown || pauseSupported || run.task.Checkpoint != nil {
			st.CanResume = true
			phrases = append(phrases, "“继续当前任务”")
		}
		phrases = append(phrases, "“停止当前任务”")
		st.StatusNotice = fmt.Sprintf("任务 %s 已暂停（修订 r%d）。", goalDisplayID(st.TaskID), st.Revision)
	case stage == taskStagePendingReview:
		st.CanStop = true
		phrases = append(phrases, "“停止当前任务”")
		st.StatusNotice = fmt.Sprintf("任务 %s 处于待人工复核（修订 r%d），按 Ctrl+P/Ctrl+T 或回复“复核候选”打开复核界面。", goalDisplayID(st.TaskID), st.Revision)
	case isGoalTaskActiveForEsc(stage):
		st.CanStop = true
		st.EscHint = "Esc 停止当前任务"
		phrases = append(phrases, "“停止当前任务”")
		if isGoalTaskPausableStage(stage) && (!pauseKnown || pauseSupported) {
			st.CanPause = true
			phrases = append(phrases, "“暂停当前任务”")
		}
	}
	if len(phrases) > 0 {
		st.NaturalHint = "可直接回复" + strings.Join(phrases, "或")
		if st.EscHint != "" {
			st.NaturalHint += "（" + st.EscHint + "）"
		}
	}
	return st
}

func (m *model) goalControlIdleNotice() string {
	st := m.ChatGoalControlStatus()
	if !st.Active {
		return ""
	}
	if st.StatusNotice != "" {
		return st.StatusNotice
	}
	return ""
}

// handleChatGoalControlSubmit 处理原对话直接手输的“停止当前任务”“暂停当前任务”“继续当前任务”。
func (m *model) handleChatGoalControlSubmit(text string) (bool, tea.Cmd) {
	action, ok := parseGoalControlPhrase(text)
	if !ok {
		return false, nil
	}
	return m.tryLaunchGoalControl(action, goalControlSourceNatural)
}

// stopGoalControlLocalWait 仅停止本机等待任务控制回执，进入待核对态，绝不把本机取消等待当作已停止。
// 若正处于 RevisionMismatch 后的只读核对阶段（前次停止已证明未生效、尚未重新发出新停止），取消本机核对后不进入未知写状态。
func (m *model) stopGoalControlLocalWait() bool {
	c := &m.chat
	g := &c.goal
	ctrl := g.control
	if ctrl == nil || !ctrl.pending || g.run == nil {
		return false
	}
	cancelSlot(&g.run.ctrlCancel)
	g.run.ctrlGen++
	if ctrl.reconciling {
		g.control = nil
		c.notice = "已取消本机核对（上次停止请求因修订变化未生效，后台任务可能仍在运行）；请按 Ctrl+R 核对最新状态后再决定是否停止。"
		return true
	}
	ctrl.pending = false
	ctrl.uncertain = true
	ctrl.waitStopped = true
	c.notice = fmt.Sprintf("已停止本机等待%s回执（后台可能已收到请求，不代表任务已停止）；状态待核对，请按 Ctrl+R 只读核对原任务，不重复执行。",
		goalControlActionLabel(ctrl.action))
	return true
}

// tryLaunchGoalControl 统一校验当前任务标识、实例、修订、状态、来源、后端能力与并发锁，再调用真实控制 API。
func (m *model) tryLaunchGoalControl(action goalControlAction, source goalControlSource) (bool, tea.Cmd) {
	c := &m.chat
	g := &c.goal

	// 1. 并发与待核对防重：同一状态绝不并发发出两次控制。
	if ctrl := g.control; ctrl != nil {
		if ctrl.pending {
			if source == goalControlSourceEsc {
				m.stopGoalControlLocalWait()
				return true, nil
			}
			c.notice = fmt.Sprintf("已有任务控制请求正在提交中（%s · 任务 %s r%d · 命令 %s），同一状态不能并发发出两次控制；按 Esc 仅停止本机等待。",
				goalControlActionLabel(ctrl.action), goalDisplayID(ctrl.taskID), ctrl.revision, SafeText(ctrl.commandID))
			return true, nil
		}
		if ctrl.uncertain {
			c.notice = fmt.Sprintf("上次任务控制（%s · 任务 %s · 命令 %s）结果待核对，不重复执行；请按 Ctrl+R 只读核对原任务最新状态。",
				goalControlActionLabel(ctrl.action), goalDisplayID(ctrl.taskID), SafeText(ctrl.commandID))
			return true, nil
		}
	}

	// 2. 审批提交在途或结果未确认时，避免与同一修订的并发控制竞争。
	if pr := g.permRespond; pr != nil && (pr.pending || pr.uncertain) {
		if pr.pending {
			c.notice = fmt.Sprintf("审批决定正在提交中（命令 %s），暂不并发发送任务%s；按 Esc 仅停止本机等待。",
				SafeText(pr.cmdID), goalControlActionLabel(action))
			return true, nil
		}
		c.notice = fmt.Sprintf("上次审批命令（%s）结果待核对，暂不并发发送任务%s；请先按 Ctrl+R 核对审批状态。",
			SafeText(pr.cmdID), goalControlActionLabel(action))
		return true, nil
	}

	if m.review.submitting || m.review.uncertain {
		if m.review.submitting {
			c.notice = "冻结候选复核正在提交中，暂不并发发送任务控制；按 Esc 仅停止本机等待。"
			return true, nil
		}
		c.notice = "上次冻结候选复核结果待核对，暂不并发发送任务控制；请先按 Ctrl+R 只读核对原任务。"
		return true, nil
	}

	// 3. 校验当前持久任务存在性。
	run := g.run
	if run == nil || run.taskID() == "" {
		if source == goalControlSourceEsc {
			return false, nil
		}
		if g.startPhase == goalStartRunning || g.startPhase == goalStartUncertain {
			c.notice = "持久目标尚未返回任务编号（启动处理中或待核对），暂不可直接控制；按 Esc 仅停止本机等待，或按 Ctrl+R 核对启动结果。"
			return true, nil
		}
		return false, nil
	}

	// 4. 校验来源：自然语言控制严禁粘贴与待发队列撤回内容触发。
	if source == goalControlSourceNatural {
		if g.draftPasted {
			c.notice = fmt.Sprintf("粘贴内容不能作为任务控制指令（未发送“%s”）；请清空输入框后直接手动输入。", goalControlPhrase(action))
			return true, nil
		}
		if g.draftFromQueue {
			c.notice = fmt.Sprintf("待发队列内容不能作为任务控制指令（未发送“%s”）；请清空输入框后直接手动输入。", goalControlPhrase(action))
			return true, nil
		}
	}

	// 5. 校验当前对话与任务标识绑定。
	if run.convGen != c.convGen || run.convRef != c.ref {
		if source == goalControlSourceEsc {
			return false, nil
		}
		c.notice = "当前任务不属于当前对话，未发送控制请求。"
		return true, nil
	}
	if run.client == nil {
		c.notice = "当前任务缺少执行服务连接，未发送控制请求。"
		return true, nil
	}
	taskID := run.taskID()
	if run.task == nil {
		c.notice = fmt.Sprintf("任务 %s 详情尚未同步，无法核验修订与状态（未发送%s）；请按 Ctrl+R 只读核对原任务。",
			SafeText(taskID), goalControlActionLabel(action))
		return true, nil
	}
	if run.task.TaskID != "" && run.task.TaskID != taskID {
		c.notice = fmt.Sprintf("任务快照标识不一致（当前 %s，快照 %s），未发送控制请求；请按 Ctrl+R 只读核对。",
			SafeText(taskID), SafeText(run.task.TaskID))
		return true, nil
	}

	// 6. 校验执行服务实例绑定。
	instanceID := run.caps.InstanceID
	if run.backendChanged {
		c.notice = "目标执行服务实例已变化，旧实例控制请求已禁止；请核对后台状态。"
		return true, nil
	}
	if run.task.InstanceID != "" && instanceID != "" && run.task.InstanceID != instanceID {
		c.notice = fmt.Sprintf("目标执行服务实例不匹配（预期 %s，任务快照 %s），未发送控制请求；请按 Ctrl+R 只读核对。",
			SafeText(instanceID), SafeText(run.task.InstanceID))
		return true, nil
	}

	// 7. 校验任务修订。
	revision := run.task.Revision
	if revision == 0 {
		c.notice = fmt.Sprintf("任务 %s 修订号尚未同步，未发送%s请求；请按 Ctrl+R 只读核对最新状态。",
			SafeText(taskID), goalControlActionLabel(action))
		return true, nil
	}

	// 8. 校验任务状态与后端能力。
	stage := strings.TrimSpace(run.task.Stage)
	switch action {
	case goalControlCancel:
		if isGoalTaskTerminal(stage) {
			if source == goalControlSourceEsc {
				return false, nil
			}
			c.notice = fmt.Sprintf("任务 %s 已结束（%s），无需停止。", SafeText(taskID), goalTaskTerminalDetailLabel(run.task))
			return true, nil
		}
		if stage == "cancel_requested" {
			c.notice = fmt.Sprintf("任务 %s 正在停止中（修订 r%d），同一状态不重复发送停止请求；等待后台确认或按 Ctrl+R 只读核对。",
				SafeText(taskID), revision)
			if !run.polling {
				return true, m.startGoalTaskPoll(run, 0)
			}
			return true, nil
		}
		if stage == "paused" || stage == taskStagePendingReview {
			if source == goalControlSourceEsc {
				// Esc 仅针对进行中目标，已暂停或待人工复核任务避免误删检查点/冻结候选；如需取消请直接回复“停止当前任务”。
				return false, nil
			}
		} else if stage == "" {
			c.notice = fmt.Sprintf("任务 %s 当前阶段未知，未发送停止请求；请按 Ctrl+R 只读核对原任务。", SafeText(taskID))
			return true, nil
		}

	case goalControlPause:
		if supported, known, reason := goalRunPauseCapability(run); known && !supported {
			msg := "当前后端不支持检查点暂停"
			if reason != "" {
				msg += "：" + reason
			}
			c.notice = msg + "（未发送暂停请求；如需中止请按 Esc 或回复“停止当前任务”）。"
			return true, nil
		}
		if isGoalTaskTerminal(stage) {
			c.notice = fmt.Sprintf("任务 %s 已结束（%s），无法暂停。", SafeText(taskID), goalTaskTerminalDetailLabel(run.task))
			return true, nil
		}
		if stage == "paused" {
			c.notice = fmt.Sprintf("任务 %s 当前已暂停（修订 r%d），无需重复暂停；回复“继续当前任务”可恢复。", SafeText(taskID), revision)
			return true, nil
		}
		if stage == "pause_requested" {
			c.notice = fmt.Sprintf("任务 %s 正在暂停中（修订 r%d），同一状态不重复发送暂停请求；等待后台冻结检查点或按 Ctrl+R 只读核对。",
				SafeText(taskID), revision)
			if !run.polling {
				return true, m.startGoalTaskPoll(run, 0)
			}
			return true, nil
		}
		if stage == "cancel_requested" {
			c.notice = fmt.Sprintf("任务 %s 正在停止中，无法暂停。", SafeText(taskID))
			return true, nil
		}
		if !isGoalTaskPausableStage(stage) {
			c.notice = fmt.Sprintf("任务 %s 当前阶段（%s）暂不可暂停；请按 Ctrl+R 只读核对最新状态。",
				SafeText(taskID), goalTaskStageLabel(stage))
			return true, nil
		}

	case goalControlResume:
		if stage != "paused" {
			if isGoalTaskTerminal(stage) {
				c.notice = fmt.Sprintf("任务 %s 已结束（%s），无法继续。", SafeText(taskID), goalTaskTerminalDetailLabel(run.task))
			} else {
				c.notice = fmt.Sprintf("任务 %s 当前处于%s（非已暂停），无需继续。", SafeText(taskID), goalTaskStageLabel(stage))
			}
			return true, nil
		}
		if supported, known, reason := goalRunPauseCapability(run); known && !supported && run.task.Checkpoint == nil {
			msg := "当前后端不支持检查点继续"
			if reason != "" {
				msg += "：" + reason
			}
			c.notice = msg + "（未发送继续请求）。"
			return true, nil
		}
	default:
		return false, nil
	}

	cmdID := newCommandID()
	if cmdID == "" {
		c.notice = "无法生成任务控制命令编号，未发送；请稍后重试。"
		return true, nil
	}

	// 自然语言指令发送后清空输入框；Esc 触发停止时完整保留用户草稿与当前会话。
	if source == goalControlSourceNatural {
		c.input.SetValue("")
		g.clearDraftOrigin()
		m.closeChatMenu("")
	}
	if len(c.queue.items) > 0 && action == goalControlCancel {
		c.queue.pause("已请求停止当前任务，待发队列已暂停；按 F6 查看或恢复。")
	}
	return true, m.launchGoalControlRPC(run, action, source, taskID, revision, stage, instanceID, cmdID, false)
}

func (m *model) launchGoalControlRPC(
	run *chatGoalRun,
	action goalControlAction,
	source goalControlSource,
	taskID string,
	revision uint64,
	stage string,
	instanceID string,
	cmdID string,
	reconciled bool,
) tea.Cmd {
	c := &m.chat
	g := &c.goal

	// 控制命令在途期间作废旧轮询，避免旧快照覆盖控制状态。
	cancelSlot(&run.pollCancel)
	run.pollGen++
	run.polling = false

	cancelSlot(&run.ctrlCancel)
	run.ctrlGen++
	ctrlGen := run.ctrlGen

	goalID := goalTaskCanonicalGoalID(run, run.task)
	goalText := ""
	wsRef := ""
	runID := goalTaskActiveRunID(run.task)
	attempts := 0
	if run.task != nil {
		goalText = strings.TrimSpace(run.task.Goal)
		wsRef = strings.TrimSpace(run.task.WorkspaceRef)
		attempts = run.task.Attempts
	}

	g.control = &chatGoalControlState{
		runGen:       run.runGen,
		ctrlGen:      ctrlGen,
		taskID:       taskID,
		goalID:       goalID,
		goalText:     goalText,
		workspaceRef: wsRef,
		runID:        runID,
		attempts:     attempts,
		revision:     revision,
		stage:        stage,
		instanceID:   instanceID,
		action:       action,
		source:       source,
		commandID:    cmdID,
		pending:      true,
		reconciled:   reconciled,
	}

	switch action {
	case goalControlCancel:
		if reconciled {
			c.notice = fmt.Sprintf("正在停止：已核对同一任务与运行（任务 %s · %s · 修订 r%d · 命令 %s），正在提交本次停止请求；按 Esc 仅停止本机等待（不代表已停止）。",
				goalDisplayID(taskID), goalDisplayID(runID), revision, SafeText(cmdID))
		} else {
			c.notice = fmt.Sprintf("正在停止：已发出停止请求（任务 %s r%d · 命令 %s），等待后台确认；按 Esc 仅停止本机等待（不代表已停止）。",
				goalDisplayID(taskID), revision, SafeText(cmdID))
		}
	case goalControlPause:
		c.notice = fmt.Sprintf("正在暂停：已发出暂停请求（任务 %s r%d · 命令 %s），等待后台冻结检查点；按 Esc 仅停止本机等待。",
			goalDisplayID(taskID), revision, SafeText(cmdID))
	case goalControlResume:
		c.notice = fmt.Sprintf("正在继续：已发出继续请求（任务 %s r%d · 命令 %s），等待后台基于检查点恢复；按 Esc 仅停止本机等待。",
			goalDisplayID(taskID), revision, SafeText(cmdID))
	}

	var fn string
	var args any
	switch action {
	case goalControlCancel:
		fn = uiprotocol.FuncTasksCancel
		args = uiprotocol.TasksCancelArgs{
			CommandID:                 cmdID,
			TaskID:                    taskID,
			ExpectedRevision:          revision,
			ExpectedBackendInstanceID: instanceID,
		}
	case goalControlPause:
		fn = uiprotocol.FuncTasksPause
		args = uiprotocol.TasksPauseArgs{
			CommandID:                 cmdID,
			TaskID:                    taskID,
			ExpectedRevision:          revision,
			ExpectedBackendInstanceID: instanceID,
		}
	case goalControlResume:
		fn = uiprotocol.FuncTasksResume
		args = uiprotocol.TasksResumeArgs{
			CommandID:                 cmdID,
			TaskID:                    taskID,
			ExpectedRevision:          revision,
			ExpectedBackendInstanceID: instanceID,
		}
	}

	runGen, convGen, convRef := run.runGen, c.convGen, c.ref
	client := run.client
	ctx, cancel := context.WithTimeout(context.Background(), goalControlTimeout)
	run.ctrlCancel = cancel
	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.TaskDetailOut
		err := client.Call(ctx, fn, args, &out)
		return goalControlMsg{
			runGen:     runGen,
			ctrlGen:    ctrlGen,
			convGen:    convGen,
			convRef:    convRef,
			taskID:     taskID,
			commandID:  cmdID,
			action:     action,
			instanceID: instanceID,
			out:        out,
			err:        err,
		}
	}
}

func (m *model) applyGoalControlMsg(msg goalControlMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	run := g.run
	ctrl := g.control
	if run == nil || ctrl == nil ||
		msg.convGen != c.convGen || msg.convRef != c.ref ||
		msg.runGen != run.runGen || msg.taskID != run.taskID() ||
		msg.commandID != ctrl.commandID || msg.action != ctrl.action {
		return m, nil
	}
	if msg.ctrlGen != run.ctrlGen {
		// 仅当本机刚停止等待且后台返回真实成功回执时才允许核验采纳；错误/取消回执一律忽略。
		if !(ctrl.waitStopped && ctrl.uncertain && msg.err == nil && msg.out.TaskID == run.taskID()) {
			return m, nil
		}
	}
	run.ctrlCancel = nil
	ctrl.pending = false

	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) && ctrl.waitStopped {
			return m, nil
		}
		errText := SafeText(msg.err.Error())
		code, _, hasCode := uiErrCode(msg.err)
		if hasCode && code == uiprotocol.CodeBackendChanged {
			run.backendChanged = true
		}
		if hasCode && (code == uiprotocol.CodeCapabilityUnavailable || code == uiprotocol.CodeUnknownFunction) {
			g.control = nil
			c.notice = fmt.Sprintf("后端不支持%s当前任务（%s）：%s；未重复发送。",
				goalControlActionLabel(msg.action), goalDisplayID(msg.taskID), errText)
			if !isGoalTaskTerminal(run.stage()) && run.stage() != "paused" && !run.backendChanged {
				return m, m.startGoalTaskPoll(run, goalTaskPollInterval)
			}
			return m, nil
		}
		if hasCode && code == uiprotocol.CodeRevisionMismatch &&
			msg.action == goalControlCancel &&
			!ctrl.waitStopped && !ctrl.reconciled && !run.backendChanged && run.client != nil &&
			ctrl.instanceID != "" && ctrl.runID != "" {
			// F044：RevisionMismatch 证明前次停止在修订校验处已被拒绝（未执行任何操作）；
			// 仅按同一实例、同一任务、同一目标、同一运行发起一次只读核对，严禁对新运行或未知回执盲目重发。
			return m, m.startGoalCancelRevisionReconcile(run, ctrl)
		}
		if isDefinitiveGoalTaskRejection(msg.err) {
			g.control = nil
			c.notice = fmt.Sprintf("%s请求被后台拒绝（任务 %s）：%s；未自动重试，请按 Ctrl+R 只读核对原任务状态。",
				goalControlActionLabel(msg.action), goalDisplayID(msg.taskID), errText)
			if !isGoalTaskTerminal(run.stage()) && run.stage() != "paused" && !run.backendChanged {
				delay := goalTaskPollInterval
				if hasCode && code == uiprotocol.CodeRevisionMismatch {
					delay = 0
				}
				return m, m.startGoalTaskPoll(run, delay)
			}
			return m, nil
		}
		// 断线/超时/未知结果：进入待核对，绝不声称已停止，且必须由用户 Ctrl+R 只读查原任务、不重复执行。
		ctrl.uncertain = true
		ctrl.errMsg = errText
		c.notice = fmt.Sprintf("%s回执断线或结果待核对（任务 %s · 命令 %s，不代表已完成）：%s；请按 Ctrl+R 只读核对原任务，不重复执行。",
			goalControlActionLabel(msg.action), goalDisplayID(msg.taskID), SafeText(msg.commandID), errText)
		return m, nil
	}

	// 严格核验实例、任务标识与修订单调性，拒绝滞后或异实例响应。
	if msg.out.InstanceID != "" && run.caps.InstanceID != "" && msg.out.InstanceID != run.caps.InstanceID {
		ctrl.uncertain = true
		ctrl.errMsg = "执行服务实例不匹配，已丢弃控制响应"
		c.notice = ctrl.errMsg + "；请按 Ctrl+R 只读核对原任务。"
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != run.taskID() {
		return m, nil
	}
	if isLaggingGoalTaskDetail(run.task, msg.out) {
		ctrl.uncertain = true
		ctrl.errMsg = "收到滞后的任务控制响应（修订落后），已丢弃"
		c.notice = ctrl.errMsg + "；请按 Ctrl+R 只读核对原任务最新状态。"
		return m, nil
	}

	detail := msg.out
	run.task = cloneTaskDetail(&detail)
	m.syncTaskBudgetFromDetail(&detail, detail.Base.InstanceID, "")
	run.pollErr = ""
	run.backendChanged = false
	action := msg.action
	g.control = nil

	// 作废控制前可能仍在途的旧轮询，随后按最新真实阶段决定是否继续/恢复轮询。
	cancelSlot(&run.pollCancel)
	run.pollGen++
	run.polling = false

	_, hasApproval := m.syncGoalApprovalFromTask(run, detail)

	var pollCmd tea.Cmd
	switch action {
	case goalControlCancel:
		switch strings.TrimSpace(detail.Stage) {
		case "canceled", "cancelled":
			c.notice = fmt.Sprintf("任务 %s 已停止（已取消 · 修订 r%d）；原顾问对话保留。", SafeText(run.taskID()), detail.Revision)
		case "cancel_requested":
			c.notice = fmt.Sprintf("任务 %s 正在停止（修订 r%d），等待后台确认清理；原顾问对话保留。", SafeText(run.taskID()), detail.Revision)
			pollCmd = m.startGoalTaskPoll(run, goalTaskPollInterval)
		default:
			if isGoalTaskTerminal(detail.Stage) {
				c.notice = formatGoalTaskTerminalNotice(run)
			} else {
				c.notice = fmt.Sprintf("已提交停止请求，任务 %s 当前阶段为%s（修订 r%d），正在继续核对。",
					SafeText(run.taskID()), goalTaskStageLabel(detail.Stage), detail.Revision)
				pollCmd = m.startGoalTaskPoll(run, goalTaskPollInterval)
			}
		}

	case goalControlPause:
		switch strings.TrimSpace(detail.Stage) {
		case "paused":
			c.notice = fmt.Sprintf("任务 %s 已暂停（修订 r%d）；需要继续时请直接回复“继续当前任务”，回复“停止当前任务”可取消。",
				SafeText(run.taskID()), detail.Revision)
		case "pause_requested":
			c.notice = fmt.Sprintf("任务 %s 正在暂停（修订 r%d），等待后台冻结检查点…", SafeText(run.taskID()), detail.Revision)
			pollCmd = m.startGoalTaskPoll(run, goalTaskPollInterval)
		default:
			if isGoalTaskTerminal(detail.Stage) {
				c.notice = formatGoalTaskTerminalNotice(run)
			} else {
				c.notice = fmt.Sprintf("已提交暂停请求，任务 %s 当前阶段为%s（修订 r%d），正在继续核对。",
					SafeText(run.taskID()), goalTaskStageLabel(detail.Stage), detail.Revision)
				pollCmd = m.startGoalTaskPoll(run, goalTaskPollInterval)
			}
		}

	case goalControlResume:
		if isGoalTaskTerminal(detail.Stage) {
			c.notice = formatGoalTaskTerminalNotice(run)
		} else if strings.TrimSpace(detail.Stage) == "paused" {
			c.notice = fmt.Sprintf("任务 %s 当前仍为已暂停（修订 r%d）；请按 Ctrl+R 只读核对最新状态。",
				SafeText(run.taskID()), detail.Revision)
		} else {
			c.notice = fmt.Sprintf("任务 %s 已恢复运行（%s · 修订 r%d），已恢复轮询进展；原顾问对话保留。",
				SafeText(run.taskID()), goalTaskStageLabel(detail.Stage), detail.Revision)
			if hasApproval && run.displayedApproval != nil && m.goalApprovalActionAvailable(run, run.displayedApproval) {
				m.setGoalApprovalWaitNotice(*run.displayedApproval, true)
			}
			pollCmd = m.startGoalTaskPoll(run, goalTaskPollInterval)
		}
	}
	return m, combineCmds(pollCmd, m.maybeDequeueChat())
}

// startGoalCancelRevisionReconcile 在停止请求收到 RevisionMismatch 后发起一次只读 ui.tasks.get，
// 严格核对仍为同一实例、同一任务、同一目标、同一运行且仍在运行后才处理本次停止意图（F044）。
func (m *model) startGoalCancelRevisionReconcile(run *chatGoalRun, ctrl *chatGoalControlState) tea.Cmd {
	c := &m.chat
	cancelSlot(&run.pollCancel)
	run.pollGen++
	run.polling = false

	ctrl.pending = true
	ctrl.reconciling = true
	ctrl.reconciled = true
	runGen, convGen, convRef := run.runGen, c.convGen, c.ref
	taskID, instanceID := ctrl.taskID, ctrl.instanceID
	c.notice = fmt.Sprintf("任务 %s 修订已变化（原 r%d，上次停止未生效），正在只读核对是否为同一实例、目标与运行…",
		goalDisplayID(taskID), ctrl.revision)
	cmd := startSlotRPC(&run.ctrlCancel, &run.ctrlGen, goalControlTimeout, run.client, uiprotocol.FuncTasksGet,
		uiprotocol.TasksGetArgs{TaskID: taskID},
		func(ctrlGen int, out uiprotocol.TaskDetailOut, err error) tea.Msg {
			return goalControlReconcileMsg{
				runGen:     runGen,
				ctrlGen:    ctrlGen,
				convGen:    convGen,
				convRef:    convRef,
				taskID:     taskID,
				instanceID: instanceID,
				out:        out,
				err:        err,
			}
		})
	ctrl.ctrlGen = run.ctrlGen
	return cmd
}

// applyGoalControlReconcileMsg 处理 F044 只读核对回执：
// 仅在能够证明原停止未发出生效且当前仍为同一实例、同一任务、同一目标、同一活跃运行且修订前进时，
// 才用最新修订提交本次停止意图；绝不提交给新运行、异实例、异目标、已暂停或未知状态。
func (m *model) applyGoalControlReconcileMsg(msg goalControlReconcileMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	run := g.run
	ctrl := g.control
	if run == nil || ctrl == nil || !ctrl.reconciling ||
		msg.convGen != c.convGen || msg.convRef != c.ref ||
		msg.runGen != run.runGen || msg.ctrlGen != run.ctrlGen ||
		msg.taskID != run.taskID() || msg.taskID != ctrl.taskID {
		return m, nil
	}
	run.ctrlCancel = nil
	ctrl.pending = false
	ctrl.reconciling = false

	if msg.err != nil {
		if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeBackendChanged {
			run.backendChanged = true
		}
		g.control = nil
		c.notice = fmt.Sprintf("只读核对原任务最新状态失败（%s）：%s；未再次发送停止请求，请按 Ctrl+R 核对后再试。",
			goalDisplayID(ctrl.taskID), SafeText(msg.err.Error()))
		return m, nil
	}

	gotInst := strings.TrimSpace(msg.out.InstanceID)
	if gotInst == "" || gotInst != ctrl.instanceID || (run.caps.InstanceID != "" && gotInst != run.caps.InstanceID) {
		if gotInst != "" && gotInst != ctrl.instanceID {
			run.backendChanged = true
		}
		g.control = nil
		c.notice = fmt.Sprintf("核对响应的执行服务实例不一致（预期 %s，收到 %s），未再次发送停止请求；请核对后台状态。",
			SafeText(ctrl.instanceID), SafeText(firstNonEmpty(gotInst, "空")))
		return m, nil
	}
	if msg.out.TaskID == "" || msg.out.TaskID != ctrl.taskID {
		g.control = nil
		c.notice = "核对响应的任务标识不一致，未再次发送停止请求；请按 Ctrl+R 只读核对。"
		return m, nil
	}
	if isLaggingGoalTaskDetail(run.task, msg.out) || msg.out.Revision <= ctrl.revision {
		g.control = nil
		c.notice = fmt.Sprintf("核对得到的任务修订未前进（原 r%d，现 r%d），未自动重发停止请求；请按 Ctrl+R 核对。",
			ctrl.revision, msg.out.Revision)
		if !isGoalTaskTerminal(run.stage()) && run.stage() != "paused" && !run.backendChanged {
			return m, m.startGoalTaskPoll(run, goalTaskPollInterval)
		}
		return m, nil
	}

	detail := msg.out
	run.task = cloneTaskDetail(&detail)
	run.pollErr = ""
	run.backendChanged = false
	m.syncTaskBudgetFromDetail(&detail, detail.Base.InstanceID, "")
	m.syncGoalApprovalFromTask(run, detail)

	resumePoll := func() tea.Cmd {
		if !isGoalTaskTerminal(detail.Stage) && strings.TrimSpace(detail.Stage) != "paused" && !run.backendChanged {
			return m.startGoalTaskPoll(run, goalTaskPollInterval)
		}
		return nil
	}

	// 核对工作区与目标身份一致，防止跨目标/跨工程误停。
	if ctrl.workspaceRef != "" && strings.TrimSpace(detail.WorkspaceRef) != "" &&
		strings.TrimSpace(detail.WorkspaceRef) != ctrl.workspaceRef {
		g.control = nil
		c.notice = fmt.Sprintf("已核对任务 %s（修订 r%d）：所属工程已变化，本次停止意图未重发；请确认后重新操作。",
			goalDisplayID(detail.TaskID), detail.Revision)
		return m, resumePoll()
	}
	latestGoalID := goalTaskCanonicalGoalID(run, &detail)
	goalIDChanged := (ctrl.goalID != "" && latestGoalID != ctrl.goalID) || (ctrl.goalID == "" && latestGoalID != "")
	goalTextChanged := ctrl.goalText != "" && strings.TrimSpace(detail.Goal) != ctrl.goalText
	if goalIDChanged || goalTextChanged {
		g.control = nil
		c.notice = fmt.Sprintf("已核对任务 %s（修订 r%d）：目标已变化，本次停止意图未重发；如需停止请再次按 Esc 或回复“停止当前任务”。",
			goalDisplayID(detail.TaskID), detail.Revision)
		return m, resumePoll()
	}

	// 严格核对同一运行，严禁把旧停止意图提交给新运行。
	latestRunID := goalTaskActiveRunID(&detail)
	attemptsChanged := ctrl.attempts > 0 && detail.Attempts > 0 && detail.Attempts != ctrl.attempts
	if latestRunID == "" || latestRunID != ctrl.runID || attemptsChanged {
		g.control = nil
		c.notice = fmt.Sprintf("已核对任务 %s（修订 r%d）：运行已切换（%s → %s），本次停止意图未提交给新运行；如需停止新运行请再次按 Esc 或回复“停止当前任务”。",
			goalDisplayID(detail.TaskID), detail.Revision, goalDisplayID(ctrl.runID), firstNonEmpty(goalDisplayID(latestRunID), "未知"))
		return m, resumePoll()
	}

	// 若核对期间已有其他写命令在途或待核对，不并发提交。
	if pr := g.permRespond; pr != nil && (pr.pending || pr.uncertain) {
		g.control = nil
		c.notice = fmt.Sprintf("已核对任务 %s（修订 r%d），但当前有审批命令处理中，未自动重发停止。",
			goalDisplayID(detail.TaskID), detail.Revision)
		return m, nil
	}

	stage := strings.TrimSpace(detail.Stage)
	switch {
	case isGoalTaskTerminal(stage):
		g.control = nil
		if stage == "canceled" || stage == "cancelled" {
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 已停止（已取消 · 修订 r%d）；原顾问对话保留。", SafeText(detail.TaskID), detail.Revision)
		} else {
			c.notice = formatGoalTaskTerminalNotice(run)
		}
		return m, nil
	case stage == "cancel_requested":
		g.control = nil
		c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 正在停止（修订 r%d），等待后台确认清理…", SafeText(detail.TaskID), detail.Revision)
		return m, resumePoll()
	case stage == "paused":
		g.control = nil
		c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 当前已暂停（修订 r%d），未取消检查点；如需彻底取消请回复“停止当前任务”。",
			SafeText(detail.TaskID), detail.Revision)
		return m, nil
	case stage == "reconciling":
		g.control = nil
		c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 正在对账核实中（修订 r%d），未再次发送停止；请按 Ctrl+R 核对。",
			SafeText(detail.TaskID), detail.Revision)
		return m, resumePoll()
	case !isGoalTaskActiveForEsc(stage):
		g.control = nil
		c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 当前阶段为%s（修订 r%d），未再次发送停止。",
			SafeText(detail.TaskID), goalTaskStageLabel(stage), detail.Revision)
		return m, resumePoll()
	}

	// 同一实例、同一任务、同一目标、同一活跃运行且修订前进：以新命令编号和最新修订处理本次停止意图（仅此一次）。
	newCmdID := newCommandID()
	if newCmdID == "" {
		g.control = nil
		c.notice = "无法生成停止命令编号，未重发；请再次按 Esc 或回复“停止当前任务”。"
		return m, resumePoll()
	}
	return m, m.launchGoalControlRPC(run, goalControlCancel, ctrl.source, detail.TaskID, detail.Revision, stage, ctrl.instanceID, newCmdID, true)
}

// reconcileGoalControlFromPoll 在 Ctrl+R 只读查回原任务后，依据后台权威阶段收敛待核对控制状态。
func (m *model) reconcileGoalControlFromPoll(run *chatGoalRun, detail uiprotocol.TaskDetailOut) bool {
	c := &m.chat
	g := &c.goal
	ctrl := g.control
	if run == nil || ctrl == nil || !ctrl.uncertain {
		return false
	}
	action := ctrl.action
	g.control = nil
	stage := strings.TrimSpace(detail.Stage)
	tid := SafeText(run.taskID())
	switch action {
	case goalControlCancel:
		switch {
		case stage == "canceled" || stage == "cancelled":
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 已停止（已取消 · 修订 r%d）；原顾问对话保留。", tid, detail.Revision)
		case stage == "cancel_requested":
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 正在停止（修订 r%d），等待后台确认清理…", tid, detail.Revision)
		case isGoalTaskTerminal(stage):
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 已在停止前结束（%s）；原顾问对话保留。", tid, goalTaskTerminalDetailLabel(&detail))
		default:
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 当前为%s（修订 r%d），停止尚未生效；如需停止请再次按 Esc 或回复“停止当前任务”。",
				tid, goalTaskStageLabel(stage), detail.Revision)
		}
		return true

	case goalControlPause:
		switch {
		case stage == "paused":
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 已暂停（修订 r%d）；回复“继续当前任务”可恢复。", tid, detail.Revision)
		case stage == "pause_requested":
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 正在暂停（修订 r%d），等待后台冻结检查点…", tid, detail.Revision)
		case isGoalTaskTerminal(stage):
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 已结束（%s）；原顾问对话保留。", tid, goalTaskTerminalDetailLabel(&detail))
		default:
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 当前为%s（修订 r%d），暂停尚未生效。",
				tid, goalTaskStageLabel(stage), detail.Revision)
		}
		return true

	case goalControlResume:
		switch {
		case stage == "paused":
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 仍为已暂停（修订 r%d），继续尚未生效；可再次回复“继续当前任务”。",
				tid, detail.Revision)
		case isGoalTaskTerminal(stage):
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 已结束（%s）；原顾问对话保留。", tid, goalTaskTerminalDetailLabel(&detail))
		default:
			c.notice = fmt.Sprintf("已只读核对原任务：任务 %s 已恢复运行（%s · 修订 r%d），已恢复轮询进展。",
				tid, goalTaskStageLabel(stage), detail.Revision)
		}
		return true
	}
	return false
}
