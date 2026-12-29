package tui

import (
	"fmt"
	"strings"
	"time"

	"teda/internal/uiprotocol"
)

const (
	// goalSlowProgressThreshold 表示非终态任务超过该时长未收到新的有效进展时，
	// 汇报上一次已确认的有效动作，避免用户误判且绝不把推断写成事实。
	goalSlowProgressThreshold = 30 * time.Second
)

// goalDisplayControlStatus 优先读取模型当前的 ChatGoalControlStatus()；
// 当调用方直接传入独立 run 渲染（未挂接为当前会话 run）时，按同一只读规则派生控制能力，
// 既保证实时反映控制回执在途/待核对状态，又不串用其他任务的控制状态。
func (m *model) goalDisplayControlStatus(run *chatGoalRun) GoalControlStatus {
	if run == nil {
		return GoalControlStatus{}
	}
	if m != nil && m.chat.goal.run == run {
		return m.ChatGoalControlStatus()
	}
	return deriveGoalControlStatusFromRun(run)
}

func deriveGoalControlStatusFromRun(run *chatGoalRun) GoalControlStatus {
	if run == nil || run.taskID() == "" {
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
		st.StatusNotice = fmt.Sprintf("任务 %s 处于待人工复核（修订 r%d）。", goalDisplayID(st.TaskID), st.Revision)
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

// goalDisplayApprovalPrompt 优先接入模型已冻结展示的 ChatGoalApprovalPrompt()；
// 对于当前模型挂载的实时运行，仅在动作已可用（ChatGoalApprovalPrompt().Active）时展示审批回复提示；
// 未挂载到模型的纯只读快照视图保留同一派生规则。
func (m *model) goalDisplayApprovalPrompt(run *chatGoalRun) (prompt GoalApprovalPrompt, fromBinding bool) {
	if m != nil && m.chat.goal.run == run {
		if p := m.ChatGoalApprovalPrompt(); p.Active {
			return p, true
		}
		return GoalApprovalPrompt{}, false
	}
	if run == nil || run.task == nil || !taskCanAcceptPendingApproval(run.task) {
		return GoalApprovalPrompt{}, false
	}
	perm := run.task.Pending[0]
	kind := classifyGoalApproval(perm)
	if kind == goalApprovalNone {
		return GoalApprovalPrompt{}, false
	}
	allowPhrase, rejectPhrase := goalApprovalPhrases(kind)
	return GoalApprovalPrompt{
		Active:        true,
		Kind:          goalApprovalKindCode(kind),
		StageLabel:    goalApprovalStageLabel(kind, run.task.Stage),
		InstanceID:    run.caps.InstanceID,
		GoalID:        run.result.GoalID,
		GoalRevision:  run.result.GoalRevision,
		TaskID:        firstNonEmpty(run.task.TaskID, run.taskID()),
		TaskRevision:  run.task.Revision,
		RunID:         perm.Run,
		GrantEpoch:    perm.GrantEpoch,
		PermissionRef: perm.PermissionRef,
		ScopeSummary:  formatGoalApprovalScope(kind, *run.task, perm),
		AllowPhrase:   allowPhrase,
		RejectPhrase:  rejectPhrase,
	}, false
}

func goalControlActionCodeLabel(code string) string {
	switch strings.TrimSpace(code) {
	case "cancel":
		return "停止"
	case "pause":
		return "暂停"
	case "resume":
		return "继续"
	default:
		return "控制"
	}
}

func goalNodeBaseLabel(node *uiprotocol.TaskCodingSOPNodeOut) string {
	if node == nil {
		return ""
	}
	refLabel, specificKnown, known := goalKnownNodeRefLabel(node.Ref)
	if specificKnown {
		return refLabel
	}
	if known && goalNodeIsStoppedStatus(node.Status) {
		return refLabel
	}
	if summary := goalSafeNodeSummary(node.Summary); summary != "" {
		if _, isCtx := goalNodeContextKind(summary); !isCtx {
			if !known || !goalIsRawMachineNodeSummary(summary) {
				return goalReplaceEmbeddedContextErrors(summary)
			}
		}
	}
	if known {
		return refLabel
	}
	if ref := goalNodeRefLabel(node.Ref); ref != "" {
		return ref
	}
	return SafeText(strings.TrimSpace(node.ID))
}

func goalLastCompletedNode(t *uiprotocol.TaskDetailOut) *uiprotocol.TaskCodingSOPNodeOut {
	if t == nil || t.CodingSOP == nil || len(t.CodingSOP.Nodes) == 0 {
		return nil
	}
	var best *uiprotocol.TaskCodingSOPNodeOut
	var bestEnd time.Time
	hasBestTime := false
	for i := range t.CodingSOP.Nodes {
		n := &t.CodingSOP.Nodes[i]
		if !goalNodeDone(n.Status) {
			continue
		}
		end, ok := goalNodeEndTime(n)
		if best == nil {
			best, bestEnd, hasBestTime = n, end, ok
			continue
		}
		if ok && (!hasBestTime || !end.Before(bestEnd)) {
			best, bestEnd, hasBestTime = n, end, true
		} else if !hasBestTime {
			best = n
		}
	}
	return best
}

func goalNodeEndTime(n *uiprotocol.TaskCodingSOPNodeOut) (time.Time, bool) {
	if n == nil {
		return time.Time{}, false
	}
	ts, ok := goalParseTime(n.StartedAt)
	if !ok {
		return time.Time{}, false
	}
	if n.DurationMs > 0 {
		return ts.Add(time.Duration(n.DurationMs) * time.Millisecond), true
	}
	return ts, true
}

// goalEffectiveStatusLine 统一生成状态/动作行：
//  1. 优先反映控制或审批回执在途/待核对；
//  2. 在 starting/preparing 阶段若已进入具体编码节点（如“生成改动计划”）或已完成前置节点，
//     绝不与“准备执行环境”矛盾同时出现，也绝不把未确认开始的节点推断为已开始；
//  3. 在待审批时复用已有 Approval 提示，避免与下方审批区重复。
func goalEffectiveStatusLine(t *uiprotocol.TaskDetailOut, stage string, ctrl GoalControlStatus, approval GoalApprovalPrompt, fromBinding bool) string {
	if ctrl.PendingAction != "" {
		return "正在：请求" + goalControlActionCodeLabel(ctrl.PendingAction) + "当前任务（等待后台回执）"
	}
	if ctrl.UncertainAction != "" {
		return "状态：" + goalControlActionCodeLabel(ctrl.UncertainAction) + "请求待核对（后台可能已收到，结果未确认）"
	}
	if approval.PendingSubmit {
		return "正在：提交审批决定（等待后台回执）"
	}
	if approval.Uncertain {
		return "状态：审批决定待核对（后台可能已收到，结果未确认）"
	}
	if t == nil {
		return ""
	}
	stage = strings.TrimSpace(stage)
	if (stage == "waiting_approval" || approval.Active) && fromBinding {
		label := firstNonEmpty(approval.StageLabel, "等待审批")
		if ref := goalDisplayID(approval.PermissionRef); ref != "" {
			return "等待：" + label + "（权限 " + ref + "）"
		}
		return "等待：" + label
	}
	if stage == "starting" || stage == "preparing" {
		if node := goalRunningNode(t); node != nil {
			if label := goalNodeBaseLabel(node); label != "" {
				return "正在：" + label
			}
		}
		if last := goalLastCompletedNode(t); last != nil {
			if label := goalNodeBaseLabel(last); label != "" {
				return "正在：推进后续步骤（已完成：" + label + "，等待后台回报下一步）"
			}
		}
		return "正在：准备执行环境"
	}
	return goalStatusLine(t, stage)
}

// goalSlowProgressLine 在长时间未收到新进展时，严格依据已落盘的节点/运行/快照时间戳，
// 报告上一次确认的有效动作与已静默时长；绝不把猜测或推断写成事实。
func goalSlowProgressLine(t *uiprotocol.TaskDetailOut, stage string, ctrl GoalControlStatus, approval GoalApprovalPrompt) string {
	if t == nil {
		return ""
	}
	stage = strings.TrimSpace(stage)
	if isGoalTaskTerminal(stage) || stage == "paused" {
		return ""
	}
	// 等待用户审批或控制/审批回执在途/待核对时，已有专门的等待/回执说明。
	if stage == "waiting_approval" || approval.Active || approval.PendingSubmit || approval.Uncertain ||
		ctrl.PendingAction != "" || ctrl.UncertainAction != "" {
		return ""
	}

	now := goalNow()
	action, at, ok := goalLastEffectiveAction(t)
	if !ok || now.Before(at) {
		return ""
	}
	idle := now.Sub(at)
	if idle >= goalSlowProgressThreshold {
		return fmt.Sprintf("最近动作：%s（已 %s未收到新进展；未收到后台新回执，可按 Ctrl+R 核对）",
			action, goalElapsedDuration(idle))
	}
	// 本阶段长时间未切换，但近期仍持续收到绑定当前 Run/Epoch 的可信可见活动：
	// 明确告知最近动作与“本阶段仍在进行中”，避免误报卡住。
	if node := goalRunningNode(t); node != nil {
		if nodeStart, hasStart := goalParseTime(node.StartedAt); hasStart && !now.Before(nodeStart) && now.Sub(nodeStart) >= goalSlowProgressThreshold {
			if actLabel, actAt, hasAct := goalLatestTrustedActivity(t); hasAct && !now.Before(actAt) && now.Sub(actAt) < goalSlowProgressThreshold {
				ago := "刚刚"
				if d := now.Sub(actAt); d >= time.Second {
					ago = goalElapsedDuration(d) + "前"
				}
				if nodeLabel := goalNodeBaseLabel(node); nodeLabel != "" {
					return fmt.Sprintf("最近动作：%s（%s；当前阶段「%s」仍在进行中）", actLabel, ago, nodeLabel)
				}
				return fmt.Sprintf("最近动作：%s（%s；当前阶段仍在进行中）", actLabel, ago)
			}
		}
	}
	return ""
}

// goalActiveRunStage 报告任务是否处于仍在执行的活跃阶段：终态、等待用户、暂停、待复核与对账都不算，
// 这些阶段一律视为没有活跃运行，避免把上一轮 LastRun 或已结束事件当作当前进展。
func goalActiveRunStage(stage string) bool {
	switch strings.TrimSpace(stage) {
	case "starting", "preparing", "running", "executing", "freezing", "verifying":
		return true
	}
	return false
}

// goalCurrentRunIdentity 只在任务确实处于活跃执行阶段时返回当前活跃 Run/Epoch 与启动时刻。
// 与网页 resolveTaskActivityContext 同口径：按当前授权代次与当前尝试次数定位活跃运行，再取启动时刻最新者；
// 绝不盲取 Runs[0]（回看历史时旧运行可能排在前面），终态或等待阶段即使残留 LastRun 也不采信。
func goalCurrentRunIdentity(t *uiprotocol.TaskDetailOut) (string, uint64, time.Time, bool) {
	if t == nil || !goalActiveRunStage(t.Stage) || len(t.Runs) == 0 || t.GrantEpoch == 0 {
		return "", 0, time.Time{}, false
	}
	var candidates []*uiprotocol.TaskRunOut
	for i := range t.Runs {
		r := &t.Runs[i]
		if strings.TrimSpace(r.Run) == "" || r.GrantEpoch != t.GrantEpoch {
			continue
		}
		if t.Attempts > 0 && r.Attempt != t.Attempts {
			continue
		}
		candidates = append(candidates, r)
	}
	if len(candidates) == 0 {
		return "", 0, time.Time{}, false
	}
	var best *uiprotocol.TaskRunOut
	var bestStart time.Time
	tied := false
	for _, r := range candidates {
		startedAt, ok := goalParseTime(r.StartedAt)
		// 启动时刻未知就无法证明活动属于本轮，fail-closed。
		if !ok || startedAt.IsZero() {
			continue
		}
		if best == nil || startedAt.After(bestStart) {
			best, bestStart, tied = r, startedAt, false
		} else if startedAt.Equal(bestStart) {
			tied = true
		}
	}
	if best == nil || tied {
		return "", 0, time.Time{}, false
	}
	return strings.TrimSpace(best.Run), best.GrantEpoch, bestStart, true
}

func goalSafeActivityLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case "command_started":
		return "正在执行命令/工具"
	case "command_finished":
		return "刚完成命令/工具执行"
	case "assistant_text":
		return "正在生成输出"
	case "native_subagent":
		return "子代理活动更新"
	default:
		return "收到执行活动"
	}
}

func goalLatestTrustedActivity(t *uiprotocol.TaskDetailOut) (string, time.Time, bool) {
	if t == nil {
		return "", time.Time{}, false
	}
	curRun, curEpoch, runStart, hasRun := goalCurrentRunIdentity(t)
	// 没有明确活跃 Run/Epoch 时一律 fail-closed：绝不把上一轮或已结束的动态当作当前进展。
	if !hasRun || runStart.IsZero() {
		return "", time.Time{}, false
	}
	if act := t.LatestActivity; act != nil {
		if at, ok := goalParseTime(act.At); ok {
			// 必须严格绑定当前活跃 Run/Epoch，且活动时间不早于本轮启动时刻。
			if strings.TrimSpace(act.Run) == curRun && act.GrantEpoch == curEpoch && !at.Before(runStart) {
				return goalSafeActivityLabel(act.Kind), at, true
			}
		}
	}
	// 兼容旧协议：当未下发 latest_activity 时，仅接受不早于当前活跃 Run 启动时刻的 Budget.LastProgressAt。
	if t.LatestActivity == nil && t.Budget != nil && strings.TrimSpace(t.Budget.LastProgressAt) != "" {
		if at, ok := goalParseTime(t.Budget.LastProgressAt); ok && !at.Before(runStart) {
			return "收到后台执行活动", at, true
		}
	}
	return "", time.Time{}, false
}

func goalLastEffectiveAction(t *uiprotocol.TaskDetailOut) (string, time.Time, bool) {
	if t == nil {
		return "", time.Time{}, false
	}

	var bestAction string
	var bestTime time.Time
	hasBest := false
	consider := func(action string, at time.Time) {
		if action == "" {
			return
		}
		if !hasBest || !at.Before(bestTime) {
			bestAction, bestTime, hasBest = action, at, true
		}
	}

	if lastDone := goalLastCompletedNode(t); lastDone != nil {
		if ts, ok := goalNodeEndTime(lastDone); ok {
			if label := goalNodeBaseLabel(lastDone); label != "" {
				consider("已完成「"+label+"」", ts)
			}
		}
	}
	if node := goalRunningNode(t); node != nil {
		if ts, ok := goalParseTime(node.StartedAt); ok {
			if label := goalNodeBaseLabel(node); label != "" {
				consider("已进入「"+label+"」", ts)
			}
		}
	}
	if actLabel, actAt, ok := goalLatestTrustedActivity(t); ok {
		consider(actLabel, actAt)
	}
	if hasBest {
		return bestAction, bestTime, true
	}

	for _, r := range t.Runs {
		if ts, ok := goalParseTime(r.StartedAt); ok {
			label := "已启动执行"
			if rid := goalDisplayID(r.Run); rid != "" {
				label = "已启动运行 " + rid
			}
			consider(label, ts)
		}
	}
	if hasBest {
		return bestAction, bestTime, true
	}

	updatedAt, hasUpdated := goalParseTime(t.UpdatedAt)
	createdAt, hasCreated := goalParseTime(t.CreatedAt)
	switch {
	case hasUpdated && (!hasCreated || updatedAt.After(createdAt)):
		return "上次状态更新", updatedAt, true
	case hasCreated:
		return "已创建任务，尚未收到后台执行回报", createdAt, true
	case hasUpdated:
		return "上次状态更新", updatedAt, true
	default:
		return "", time.Time{}, false
	}
}

// goalApprovalDisplayLines 使用已有 GoalApprovalPrompt 生成确切审批范围与可原地输入的自然语言操作，
// 且不与顶部状态行或下一步提示重复。
func goalApprovalDisplayLines(approval GoalApprovalPrompt, t *uiprotocol.TaskDetailOut) []string {
	if !approval.Active {
		return nil
	}
	if approval.PendingSubmit {
		cmdPart := ""
		if id := goalDisplayID(approval.CommandID); id != "" {
			cmdPart = "（命令 " + id + "）"
		}
		return []string{
			"审批状态：正在提交审批决定" + cmdPart + "，等待后台回执；Esc 仅停止本机等待（不代表已批准或拒绝）。",
		}
	}
	if approval.Uncertain {
		cmdPart := ""
		if id := goalDisplayID(approval.CommandID); id != "" {
			cmdPart = "（命令 " + id + "）"
		}
		return []string{
			"审批状态：审批结果待核对" + cmdPart + "，后台可能已收到；按 Ctrl+R 用原命令编号核对，切勿重复发送。",
		}
	}

	var lines []string
	scope := strings.TrimSpace(approval.ScopeSummary)
	if scope == "" && t != nil && len(t.Pending) > 0 {
		p := t.Pending[0]
		parts := []string{}
		if purpose := strings.TrimSpace(p.Purpose); purpose != "" {
			parts = append(parts, SafeText(purpose))
		}
		if len(p.Argv) > 0 {
			parts = append(parts, "命令 "+SafeText(strings.Join(p.Argv, " ")))
		}
		scope = strings.Join(parts, " · ")
	}
	if scope != "" {
		lines = append(lines, "审批范围："+scope)
	}
	if approval.AllowPhrase != "" && approval.RejectPhrase != "" {
		lines = append(lines, fmt.Sprintf("审批操作：直接回复“%s”或“%s”（也可 Ctrl+P 弹窗确认）",
			approval.AllowPhrase, approval.RejectPhrase))
	} else {
		lines = append(lines, "审批操作：按 Ctrl+P 查看并批准或拒绝；未决定前后台继续等待。")
	}
	return lines
}

// goalControlDisplayLine 根据 ChatGoalControlStatus() 的真实阶段与可用能力，
// 准确展示停止、暂停、恢复、是否在等回执与可使用的自然语言说法。
func goalControlDisplayLine(run *chatGoalRun, stage string, ctrl GoalControlStatus, approval GoalApprovalPrompt) (label, text string) {
	stage = strings.TrimSpace(stage)
	if isGoalTaskTerminal(stage) {
		return "停止", "已结束，无需停止。"
	}
	if ctrl.PendingAction != "" {
		actLabel := goalControlActionCodeLabel(ctrl.PendingAction)
		cmdPart := ""
		if id := goalDisplayID(ctrl.CommandID); id != "" {
			cmdPart = "（命令 " + id + "）"
		}
		return "控制", fmt.Sprintf("正在请求%s当前任务%s，等待后台回执；Esc 仅停止本机等待（不代表已%s）。", actLabel, cmdPart, actLabel)
	}
	if ctrl.UncertainAction != "" {
		actLabel := goalControlActionCodeLabel(ctrl.UncertainAction)
		cmdPart := ""
		if id := goalDisplayID(ctrl.CommandID); id != "" {
			cmdPart = "（命令 " + id + "）"
		}
		return "控制", fmt.Sprintf("上次%s请求结果待核对%s，后台可能已收到；按 Ctrl+R 只读核对，不重复发送。", actLabel, cmdPart)
	}
	// 审批提交在途或待核对时，已由审批状态行完整说明 Esc 仅停本机等待 / Ctrl+R 核对，不再重复。
	if approval.PendingSubmit || approval.Uncertain {
		return "", ""
	}
	if run != nil && run.backendChanged {
		return "控制", "目标执行服务实例已变化，旧实例控制已禁用；请按 Ctrl+R 核对后台状态。"
	}
	if stage == "cancel_requested" {
		return "控制", "正在停止，等待后台确认清理；按 Ctrl+R 只读核对（不重复发送）。"
	}
	if stage == "pause_requested" {
		return "控制", "正在暂停，等待后台冻结检查点；如需中止可回复“停止当前任务”或按 Esc 停止当前任务。"
	}
	if stage == "paused" {
		if ctrl.CanResume && ctrl.CanStop {
			return "控制", "可回复“继续当前任务”或“停止当前任务”；按 Ctrl+R 核对状态。"
		}
		if ctrl.CanStop {
			reason := ""
			if ctrl.PauseReason != "" {
				reason = "：" + ctrl.PauseReason
			}
			return "控制", "可回复“停止当前任务”（当前不支持恢复" + reason + "）；按 Ctrl+R 核对状态。"
		}
		return "控制", "任务修订尚未同步，暂不可控制；按 Ctrl+R 只读核对。"
	}
	if stage == taskStagePendingReview {
		if run != nil && run.task != nil {
			pres := DeriveTaskVerificationPresentation(run.task)
			if pres.IsExpired {
				return "复核", "人工复核审批已过期（不可凭旧审批核准）：按 Ctrl+P / Ctrl+T 或回复“复核候选”补断言复验或驳回；如需中止可回复“停止当前任务”。"
			}
			if pres.MachinePassed != nil && !*pres.MachinePassed {
				return "复核", "既有机器检查未通过（禁止人工核准转绿）：按 Ctrl+P / Ctrl+T 或回复“复核候选”核对差异或驳回；如需中止可回复“停止当前任务”。"
			}
		}
		return "复核", "按 Ctrl+P / Ctrl+T 或回复“复核候选”打开冻结候选复核界面（非常规执行审批，不自动核准）；如需中止可回复“停止当前任务”。"
	}

	if ctrl.CanStop {
		var parts []string
		if ctrl.CanPause {
			parts = append(parts, "可回复“停止当前任务”或“暂停当前任务”")
		} else {
			parts = append(parts, "可回复“停止当前任务”")
		}
		if ctrl.EscHint != "" {
			parts = append(parts, "按 "+ctrl.EscHint)
		}
		line := strings.Join(parts, "；")
		if !ctrl.CanPause && ctrl.PauseKnown && !ctrl.PauseSupported {
			if ctrl.PauseReason != "" {
				line += "（当前暂不支持暂停：" + ctrl.PauseReason + "）"
			} else {
				line += "（当前暂不支持暂停）"
			}
		}
		if stage == "waiting_approval" || approval.Active {
			line += "（审批弹窗内 Esc 仅返回对话）"
		}
		return "控制", line + "。"
	}

	if ctrl.Active {
		return "控制", "任务修订尚未同步，暂不可直接控制；按 Ctrl+R 只读核对。"
	}
	return "", ""
}

// goalCompactMetaLine 将执行环境配置与任务核对标识精简为单行，为主视图留出对话空间。
func (m *model) goalCompactMetaLine(run *chatGoalRun) string {
	if run == nil {
		return ""
	}
	var parts []string
	if cfg := goalRunConfigText(run.task); cfg != "" {
		parts = append(parts, cfg)
	}
	if check := m.goalRunCheckText(run); check != "" {
		parts = append(parts, check)
	}
	return strings.Join(parts, " · ")
}

// goalActivitySummaryLine 生成固定在输入框上方的单行活动条：
// 即使在短窗口下也能看到审批自然语言操作与范围、回执等待、或真实阶段与控制方式。
func (m *model) goalActivitySummaryLine(width int) string {
	c := &m.chat
	g := &c.goal
	switch {
	case g.startPhase == goalStartRunning:
		return clip("[启动中] 正在准备执行环境并提交目标 · Esc 停止本机等待", width)
	case g.startPhase == goalStartUncertain:
		return clip("[待核对] 启动结果未确认，后台可能已提交 · Ctrl+R 核对", width)
	case g.planLoading:
		return clip("[核实中] 正在核实方案与执行条件 · Esc 停止等待", width)
	}
	run := g.run
	if run == nil || run.taskID() == "" {
		return ""
	}
	ctrl := m.goalDisplayControlStatus(run)
	approval, _ := m.goalDisplayApprovalPrompt(run)
	stage := strings.TrimSpace(run.stage())

	switch {
	case m.review.submitting && m.review.binding.origin == taskSteerOriginChat:
		return clip("[等待回执] 正在提交冻结候选复核决定 · Esc 仅停本机等待", width)
	case m.review.uncertain && m.review.binding.origin == taskSteerOriginChat:
		return clip("[待核对] 冻结候选复核回执未确认 · Ctrl+R 只读核对", width)
	case approval.PendingSubmit:
		return clip("[等待回执] 正在提交审批决定 · Esc 仅停本机等待", width)
	case approval.Uncertain:
		return clip("[待核对] 审批结果未确认 · Ctrl+R 核对", width)
	case ctrl.PendingAction != "":
		return clip(fmt.Sprintf("[等待回执] 正在请求%s当前任务 · Esc 仅停本机等待", goalControlActionCodeLabel(ctrl.PendingAction)), width)
	case ctrl.UncertainAction != "":
		return clip(fmt.Sprintf("[待核对] %s结果未确认 · Ctrl+R 只读核对", goalControlActionCodeLabel(ctrl.UncertainAction)), width)
	case stage == taskStagePendingReview:
		pres := DeriveTaskVerificationPresentation(run.task)
		if pres.IsExpired {
			return clip("[复核已过期] 人工复核审批已过期（不可人工核准） · Ctrl+P/Ctrl+T 补断言复验或驳回 · Ctrl+R 重检", width)
		}
		if pres.MachinePassed != nil && !*pres.MachinePassed {
			return clip("[机验未通过] 原机器检查未通过（禁止人工转绿） · Ctrl+P/Ctrl+T 查差异或驳回 · Ctrl+R 重检", width)
		}
		unverifiedN := pres.UnverifiedItemCount
		if unverifiedN > 0 {
			return clip(fmt.Sprintf("[待人工复核] %d 项补充要求待核实（非常规审批） · Ctrl+P/Ctrl+T 或回复“复核候选” · Ctrl+R 重检", unverifiedN), width)
		}
		return clip("[待人工复核] 冻结候选需复核（非常规审批） · Ctrl+P/Ctrl+T 或回复“复核候选” · Ctrl+R 重检", width)
	case approval.Active:
		tag := firstNonEmpty(approval.StageLabel, "待审批")
		parts := []string{}
		if approval.AllowPhrase != "" && approval.RejectPhrase != "" {
			parts = append(parts, fmt.Sprintf("回复“%s”/“%s”", approval.AllowPhrase, approval.RejectPhrase))
		}
		if scope := strings.TrimSpace(approval.ScopeSummary); scope != "" {
			parts = append(parts, scope)
		}
		parts = append(parts, "Ctrl+P")
		return clip("["+tag+"] "+strings.Join(parts, " · "), width)
	case taskCanAcceptPendingApproval(run.task):
		return clip("[核对审批] 正在核对最新任务与审批状态 · Ctrl+R 核对", width)
	case stage == "paused":
		steerTag := "Ctrl+T 调整"
		if run.task != nil && run.task.Steer != nil && run.task.Steer.Pending != nil {
			steerTag = "待生效调整(Ctrl+T 改/撤)"
		}
		if ctrl.CanResume {
			return clip("[已暂停] 回复“继续当前任务”或“停止当前任务” · "+steerTag+" · Ctrl+R 核对", width)
		}
		return clip("[已暂停] 回复“停止当前任务” · "+steerTag+" · Ctrl+R 核对", width)
	case !isGoalTaskTerminal(stage):
		tag := goalActivityStageTag(run.task, stage)
		parts := []string{}
		if p := goalProgressParts(run.task); len(p) > 0 {
			parts = append(parts, strings.Join(p, " · "))
		}
		switch {
		case stage == "cancel_requested":
			parts = append(parts, "等待确认停止")
		case stage == "pause_requested":
			parts = append(parts, "等待确认暂停")
		case ctrl.CanStop:
			parts = append(parts, "Esc 停止")
		}
		if stage != "cancel_requested" && stage != "pause_requested" && stage != "reconciling" {
			if run.task != nil && run.task.Steer != nil && run.task.Steer.Pending != nil {
				parts = append(parts, "Ctrl+T 改/撤待生效")
			} else {
				parts = append(parts, "Ctrl+T 补充/换模型")
			}
		}
		parts = append(parts, "Ctrl+R 核对")
		return clip("["+tag+"] "+strings.Join(parts, " · "), width)
	default:
		return ""
	}
}

func goalActivityStageTag(t *uiprotocol.TaskDetailOut, stage string) string {
	stage = strings.TrimSpace(stage)
	if (stage == "starting" || stage == "preparing") && t != nil {
		if node := goalRunningNode(t); node != nil {
			if label := goalNodeBaseLabel(node); label != "" {
				return label
			}
		}
		if goalLastCompletedNode(t) != nil {
			return "执行中"
		}
	}
	return goalTaskStageLabel(stage)
}
