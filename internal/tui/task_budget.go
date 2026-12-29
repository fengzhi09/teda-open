package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	taskBudgetRPCTimeout = 30 * time.Second
)

// taskBudgetAlertKey 唯一标识一条待处理预算告警，用于轮询去重与跨实例/跨任务防串扰。
type taskBudgetAlertKey struct {
	instanceID     string
	taskID         string
	alertID        string
	run            string
	grantEpoch     uint64
	policyRevision uint64
}

func makeTaskBudgetAlertKey(instanceID, taskID string, a *uiprotocol.TaskBudgetAlertOut) taskBudgetAlertKey {
	if a == nil {
		return taskBudgetAlertKey{}
	}
	return taskBudgetAlertKey{
		instanceID:     strings.TrimSpace(instanceID),
		taskID:         strings.TrimSpace(taskID),
		alertID:        strings.TrimSpace(a.ID),
		run:            strings.TrimSpace(a.Run),
		grantEpoch:     a.GrantEpoch,
		policyRevision: a.PolicyRevision,
	}
}

func (k taskBudgetAlertKey) valid() bool {
	return k.taskID != "" && k.alertID != ""
}

// taskBudgetPendingResolve 记录在途或待核对的预算告警决定，保留原 command_id 与五元组。
type taskBudgetPendingResolve struct {
	key            taskBudgetAlertKey
	taskRevision   uint64
	workspaceID    string
	goalID         string
	action         string
	commandID      string
	policy         *uiprotocol.TaskBudgetPolicy
	inFlight       bool
	uncertain      bool
	errMsg         string
}

// taskBudgetState 管理受管任务预算告警弹窗、详情与策略覆盖状态，与 F4 单轮预算严格分离。
type taskBudgetState struct {
	gen      int
	boundGen int

	// 当前受管任务上下文（来自原对话或任务面板）
	instanceID     string
	workspaceID    string
	goalID         string
	taskID         string
	taskRevision   uint64
	stage          string
	priorityAction string
	allowedActions []string
	allowedScopes  []string

	// 待处理告警与弹窗状态
	alert        *uiprotocol.TaskBudgetAlertOut
	alertOpen    bool
	alertScroll  int
	dismissedKey taskBudgetAlertKey
	resolve      *taskBudgetPendingResolve
	notice       string

	// 详情/检查回执缓存
	detail        *uiprotocol.TaskBudgetGetOut
	detailLoading bool
	detailErr     string

	// 异步取消槽
	getCancel     context.CancelFunc
	resolveCancel context.CancelFunc
	policyCancel  context.CancelFunc

	// 全局受管任务预算偏好（F4 第二页签）
	prefs taskBudgetPrefsState
}

type taskBudgetGetMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	taskID       string
	isCheck      bool
	out          uiprotocol.TaskBudgetGetOut
	err          error
}

type taskBudgetResolveMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	taskID       string
	alertID      string
	commandID    string
	action       string
	out          uiprotocol.TaskDetailOut
	err          error
}

type taskBudgetPolicyMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	taskID       string
	commandID    string
	out          uiprotocol.TaskDetailOut
	err          error
}

func (m *model) cancelTaskBudget() {
	cancelSlot(&m.taskBudget.getCancel)
	cancelSlot(&m.taskBudget.resolveCancel)
	cancelSlot(&m.taskBudget.policyCancel)
	m.cancelTaskBudgetPrefs()
}

func (m *model) resetTaskBudgetForBackendChange() {
	m.cancelTaskBudget()
	m.taskBudget.gen++
	m.taskBudget.instanceID = ""
	m.taskBudget.workspaceID = ""
	m.taskBudget.goalID = ""
	m.taskBudget.taskID = ""
	m.taskBudget.taskRevision = 0
	m.taskBudget.stage = ""
	m.taskBudget.priorityAction = ""
	m.taskBudget.allowedActions = nil
	m.taskBudget.allowedScopes = nil
	m.taskBudget.alert = nil
	m.taskBudget.alertOpen = false
	m.taskBudget.alertScroll = 0
	m.taskBudget.dismissedKey = taskBudgetAlertKey{}
	m.taskBudget.resolve = nil
	m.taskBudget.detail = nil
	m.taskBudget.detailLoading = false
	m.taskBudget.detailErr = ""
	m.taskBudget.notice = ""
	m.taskBudget.prefs.gen++
	m.taskBudget.prefs.loaded = false
	m.taskBudget.prefs.loading = false
	m.taskBudget.prefs.saving = false
}

// clearTaskBudgetForTaskSwitch 在切换任务或新建对话时丢弃旧任务的告警与待核对状态。
func (m *model) clearTaskBudgetForTaskSwitch(newTaskID string) {
	newTaskID = strings.TrimSpace(newTaskID)
	if m.taskBudget.taskID == "" || m.taskBudget.taskID == newTaskID {
		return
	}
	m.cancelTaskBudget()
	m.taskBudget.gen++
	m.taskBudget.taskID = newTaskID
	m.taskBudget.taskRevision = 0
	m.taskBudget.stage = ""
	m.taskBudget.priorityAction = ""
	m.taskBudget.allowedActions = nil
	m.taskBudget.allowedScopes = nil
	m.taskBudget.alert = nil
	m.taskBudget.alertOpen = false
	m.taskBudget.alertScroll = 0
	m.taskBudget.dismissedKey = taskBudgetAlertKey{}
	m.taskBudget.resolve = nil
	m.taskBudget.detail = nil
	m.taskBudget.detailLoading = false
	m.taskBudget.detailErr = ""
	m.taskBudget.notice = ""
}

func (m *model) hasActiveTaskBudgetAlert() bool {
	return m.taskBudget.alert != nil && m.taskBudget.alert.Status == uiprotocol.TaskBudgetAlertPending
}

func (m *model) hasBlockingTaskBudgetAlert() bool {
	return m.hasActiveTaskBudgetAlert() && m.taskBudget.alert.Blocking
}

func cloneTaskBudgetAlert(src *uiprotocol.TaskBudgetAlertOut) *uiprotocol.TaskBudgetAlertOut {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Triggers = append([]uiprotocol.TaskBudgetTriggerOut(nil), src.Triggers...)
	cp.ByCurrency = append([]uiprotocol.TaskUsageCurrencyOut(nil), src.ByCurrency...)
	cp.ForeignCurrencies = append([]uiprotocol.TaskUsageCurrencyOut(nil), src.ForeignCurrencies...)
	cp.UnknownAttemptIDs = append([]string(nil), src.UnknownAttemptIDs...)
	cp.UnknownReasons = append([]string(nil), src.UnknownReasons...)
	cp.AllowedActions = append([]string(nil), src.AllowedActions...)
	return &cp
}

func cloneTaskBudgetPolicy(src *uiprotocol.TaskBudgetPolicy) *uiprotocol.TaskBudgetPolicy {
	if src == nil {
		return nil
	}
	cp := *src
	return &cp
}

func (m *model) taskBudgetClient() (caller, string, string, int) {
	client, _, inst, ws, gen := m.boardBackend()
	if client == nil {
		client = m.client
	}
	if inst == "" {
		inst = m.caps.InstanceID
	}
	return client, inst, ws, gen
}

func (m *model) startTaskBudgetGet(taskID string, isCheck bool) tea.Cmd {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	client, inst, ws, boundGen := m.taskBudgetClient()
	if client == nil {
		return nil
	}
	cancelSlot(&m.taskBudget.getCancel)
	m.taskBudget.gen++
	gen := m.taskBudget.gen
	m.taskBudget.boundGen = boundGen
	m.taskBudget.detailLoading = true
	m.taskBudget.detailErr = ""

	expectedWS := strings.TrimSpace(m.taskBudget.workspaceID)
	if expectedWS == "" {
		expectedWS = ws
	}
	expectedGoal := strings.TrimSpace(m.taskBudget.goalID)

	ctx, cancel := context.WithTimeout(context.Background(), taskBudgetRPCTimeout)
	m.taskBudget.getCancel = cancel

	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.TaskBudgetGetOut
		var err error
		if isCheck {
			err = client.Call(ctx, uiprotocol.FuncTaskBudgetCheck, uiprotocol.TaskBudgetCheckArgs{
				TaskID:              taskID,
				ExpectedWorkspaceID: expectedWS,
				ExpectedGoalID:      expectedGoal,
			}, &out)
		} else {
			err = client.Call(ctx, uiprotocol.FuncTaskBudgetGet, uiprotocol.TaskBudgetGetArgs{
				TaskID:              taskID,
				ExpectedWorkspaceID: expectedWS,
				ExpectedGoalID:      expectedGoal,
			}, &out)
		}
		return taskBudgetGetMsg{
			gen:          gen,
			boundGen:     boundGen,
			expectedInst: inst,
			expectedWS:   expectedWS,
			taskID:       taskID,
			isCheck:      isCheck,
			out:          out,
			err:          err,
		}
	}
}

func (m *model) startTaskBudgetResolve(action string, policy *uiprotocol.TaskBudgetPolicy) tea.Cmd {
	tb := &m.taskBudget
	if !m.hasActiveTaskBudgetAlert() {
		return nil
	}
	client, inst, ws, boundGen := m.taskBudgetClient()
	if client == nil {
		return nil
	}
	key := makeTaskBudgetAlertKey(tb.instanceID, tb.taskID, tb.alert)
	if !key.valid() {
		return nil
	}
	// 若与上次未确认的提交同一告警且同一动作，复用原 command_id 实现幂等重试。
	cmdID := ""
	if tb.resolve != nil && tb.resolve.key == key && tb.resolve.action == action && tb.resolve.commandID != "" {
		cmdID = tb.resolve.commandID
	} else {
		cmdID = newCommandID()
	}

	cancelSlot(&tb.resolveCancel)
	tb.gen++
	gen := tb.gen
	tb.boundGen = boundGen

	expectedInst := strings.TrimSpace(tb.instanceID)
	if expectedInst == "" {
		expectedInst = inst
	}
	expectedWS := strings.TrimSpace(tb.workspaceID)
	if expectedWS == "" {
		expectedWS = ws
	}
	expectedRev := tb.alert.TaskRevision
	if expectedRev == 0 {
		expectedRev = tb.taskRevision
	}

	tb.resolve = &taskBudgetPendingResolve{
		key:          key,
		taskRevision: expectedRev,
		workspaceID:  expectedWS,
		goalID:       tb.goalID,
		action:       action,
		commandID:    cmdID,
		policy:       cloneTaskBudgetPolicy(policy),
		inFlight:     true,
		uncertain:    false,
	}
	tb.notice = fmt.Sprintf("正在提交预算决定：%s……", taskBudgetActionLabel(action))

	args := uiprotocol.TaskBudgetResolveArgs{
		CommandID:                 cmdID,
		TaskID:                    tb.taskID,
		ExpectedRevision:          expectedRev,
		ExpectedBackendInstanceID: expectedInst,
		ExpectedWorkspaceID:       expectedWS,
		ExpectedGoalID:            tb.goalID,
		AlertID:                   tb.alert.ID,
		Run:                       tb.alert.Run,
		GrantEpoch:                tb.alert.GrantEpoch,
		PolicyRevision:            tb.alert.PolicyRevision,
		Action:                    action,
		Policy:                    cloneTaskBudgetPolicy(policy),
	}

	ctx, cancel := context.WithTimeout(context.Background(), taskBudgetRPCTimeout)
	tb.resolveCancel = cancel

	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.TaskDetailOut
		err := client.Call(ctx, uiprotocol.FuncTaskBudgetResolve, args, &out)
		return taskBudgetResolveMsg{
			gen:          gen,
			boundGen:     boundGen,
			expectedInst: expectedInst,
			taskID:       tb.taskID,
			alertID:      tb.alert.ID,
			commandID:    cmdID,
			action:       action,
			out:          out,
			err:          err,
		}
	}
}

// --- 展示格式化辅助（只展示参考口径，未知不当零） ---

func taskBudgetActionLabel(action string) string {
	switch strings.TrimSpace(action) {
	case uiprotocol.TaskBudgetActionContinue:
		return "继续本次"
	case uiprotocol.TaskBudgetActionExtend:
		return "调额/调整策略"
	case uiprotocol.TaskBudgetActionPause:
		return "暂停任务"
	case uiprotocol.TaskBudgetActionStop:
		return "停止任务"
	default:
		return SafeText(action)
	}
}

func taskBudgetScopeLabel(scope string) string {
	switch strings.TrimSpace(scope) {
	case uiprotocol.TaskBudgetScopeTask:
		return "本任务（后续运行持续生效）"
	case uiprotocol.TaskBudgetScopeRun:
		return "仅当前运行（本次运行内生效）"
	case uiprotocol.TaskBudgetScopeNextStep:
		return "下一步起生效（不中断当前步骤）"
	default:
		if strings.TrimSpace(scope) == "" {
			return "未指定"
		}
		return SafeText(scope)
	}
}

func taskBudgetPriorityLabel(priority string) string {
	switch strings.TrimSpace(priority) {
	case uiprotocol.TaskBudgetPriorityReconcile:
		return "需先核对原任务状态（禁止继续/重派）"
	case uiprotocol.TaskBudgetPriorityStopPending:
		return "正在等待停止确认（停止优先）"
	case uiprotocol.TaskBudgetPriorityPausePending:
		return "正在等待暂停检查点"
	default:
		return ""
	}
}

func formatTaskBudgetDurationMs(ms int64) string {
	if ms <= 0 {
		return "未知"
	}
	d := time.Duration(ms) * time.Millisecond
	if d < time.Second {
		return fmt.Sprintf("%dms", ms)
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	mins := int(d / time.Minute)
	secs := int((d % time.Minute) / time.Second)
	if mins < 60 {
		return fmt.Sprintf("%d分%d秒", mins, secs)
	}
	hours := mins / 60
	mins = mins % 60
	return fmt.Sprintf("%d时%d分", hours, mins)
}

func formatTaskBudgetCurrencies(list []uiprotocol.TaskUsageCurrencyOut) string {
	if len(list) == 0 {
		return ""
	}
	parts := make([]string, 0, len(list))
	for _, c := range list {
		cur := SafeText(c.Currency)
		if cur == "" {
			cur = "未知币种"
		}
		amt := "金额未知"
		if c.KnownMicros != nil {
			amt = budgetMoney(cur, *c.KnownMicros)
			if !c.Complete || c.UnknownAttempts > 0 {
				amt += "（部分已知）"
			}
		}
		var tokParts []string
		if c.InputTokens != nil {
			tokParts = append(tokParts, fmt.Sprintf("入 %d", *c.InputTokens))
		}
		if c.OutputTokens != nil {
			tokParts = append(tokParts, fmt.Sprintf("出 %d", *c.OutputTokens))
		}
		if len(tokParts) > 0 {
			parts = append(parts, fmt.Sprintf("%s（%s Token）", amt, strings.Join(tokParts, " / ")))
		} else {
			parts = append(parts, amt)
		}
	}
	return strings.Join(parts, "；")
}

func taskBudgetActionAllowed(actions []string, action string) bool {
	return slices.Contains(actions, action)
}

func isUncertainTaskBudgetError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	// RPC 协议错误码（如冲突/拒绝）属于确定性失败，其余网络/连接错误按未确认处理。
	var rpcErr interface{ ErrorCode() string }
	if errors.As(err, &rpcErr) && strings.TrimSpace(rpcErr.ErrorCode()) != "" {
		return false
	}
	return true
}
