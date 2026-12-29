package tui

import (
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const goalAddSteerTaskID = "task-goal-add-steer-1"

// newGoalAddSteerFake 构造“待审批目标 + G/add 追加表单 → 运行中调整”的合成后端。
func newGoalAddSteerFake(t *testing.T) (*model, *fakeBackend, *boardCodingFake, map[string]route, *sync.Mutex, *int) {
	t.Helper()
	bcf := newBoardCodingFake()
	cf := &chatFake{stage: "responding"}
	routes := bcf.routes(cf)
	var mu sync.Mutex
	confirms := 0
	perm := uiprotocol.TaskPermissionOut{
		PermissionRef: "perm-goal-add", Run: "run-goal-add", GrantEpoch: 1,
		Argv: []string{"go", "test", "./..."}, Purpose: "审批新计划",
		Options: []string{uiprotocol.TaskPermissionAllowOnce, uiprotocol.TaskPermissionReject},
		At:      "2026-12-15T10:00:01Z",
	}
	makeDetail := func(base uiprotocol.Base, rev uint64) uiprotocol.TaskDetailOut {
		return uiprotocol.TaskDetailOut{
			Base: base, TaskID: goalAddSteerTaskID, Revision: rev, Stage: "waiting_permission",
			Goal: "库存 1-4 显示 low，5-9 显示 ok\n补充待批要求", GoalMode: uiprotocol.TaskGoalHost,
			WorkspaceRef: "w-demo", WorkspaceLabel: "合成库存工程", Attempts: 1,
			Runs:    []uiprotocol.TaskRunOut{{Run: "run-goal-add", Attempt: 1, GrantEpoch: 1}},
			Pending: []uiprotocol.TaskPermissionOut{perm},
			CodingSOP: &uiprotocol.TaskCodingSOPOut{
				GoalID: "goal-1", GoalRevision: "r1", Status: "waiting_approval",
			},
			Steer: &uiprotocol.TaskSteerStateOut{
				CanEdit: true, CanCancel: true,
				Pending: &uiprotocol.TaskSteerRecordOut{
					SteerID: "st-goal-add", Status: uiprotocol.TaskSteerStatusPending,
					SourceRun: "run-goal-add", BaseRevision: rev - 1,
					ApplyMode:       uiprotocol.TaskSteerApplySafePoint,
					EffectiveTiming: uiprotocol.TaskSteerTimingNextSafePoint,
				},
			},
			Capabilities: uiprotocol.TasksCapabilities{
				ExecutionAvailable: true, Mode: uiprotocol.TaskModePersistent,
			},
		}
	}
	routes[uiprotocol.FuncTasksGet] = func(_ map[string]any, base uiprotocol.Base) any {
		mu.Lock()
		defer mu.Unlock()
		return makeDetail(base, 2)
	}
	routes[uiprotocol.FuncTasksEvents] = func(args map[string]any, base uiprotocol.Base) any {
		return uiprotocol.TasksEventsOut{
			Base: base, TaskID: asString(args["task_id"]), Revision: 2, Stage: "waiting_permission",
		}
	}
	routes[uiprotocol.FuncTasksSteerPreview] = func(args map[string]any, base uiprotocol.Base) any {
		mu.Lock()
		defer mu.Unlock()
		return sampleSteerPreviewOut(base, goalAddSteerTaskID, 1, "waiting_permission", "run-goal-add", "goal-1",
			"ws-demo", "w-demo", asString(args["addition"]), asString(args["profile_ref"]), asString(args["apply_mode"]), nil)
	}
	routes[uiprotocol.FuncTasksSteerConfirm] = func(_ map[string]any, base uiprotocol.Base) any {
		mu.Lock()
		defer mu.Unlock()
		confirms++
		return makeDetail(base, 2)
	}
	client, fb := newBackend(t, routes)
	m := newChatModel(client, boardCodingCaps(bcf.boardFake, true))
	m.width, m.height = 120, 42
	bcf.goals[0].CurrentTask = &uiprotocol.BoardTaskRef{
		TaskID: goalAddSteerTaskID, Stage: "waiting_permission", Status: "pending_approval",
		StatusLabel:     "待批准",
		PendingApproval: &uiprotocol.BoardTaskApprovalRef{PermissionRef: "perm-goal-add"},
	}
	return m, fb, bcf, routes, &mu, &confirms
}

// openGoalAddAppendForm 从对话 G/add 进入工程追加表单，并选择已有待审批目标。
func openGoalAddAppendForm(t *testing.T, m *model) {
	t.Helper()
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyF2})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	// 重进 TUI 后没有明确选中的目标：G/add 应进入带归属的新建表单，由用户下拉选择原目标。
	m.board.selectedKind, m.board.selectedGoalID = "", ""
	m.chat.input.SetValue("G/add 补充待批要求")
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.tasks.screen != taskScreenForm || !m.tasks.projectEntry || !m.tasks.appendEntry {
		t.Fatalf("G/add 应进入工程追加表单，实际 screen=%d project=%v append=%v status=%q",
			m.tasks.screen, m.tasks.projectEntry, m.tasks.appendEntry, m.status)
	}
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.tasks.boardBinding == nil || m.tasks.boardBinding.goalID != "goal-1" {
		t.Fatalf("下拉应选中已有待审批目标 goal-1，实际 binding=%+v", m.tasks.boardBinding)
	}
	if got := m.tasks.draftGoal; got != "补充待批要求" {
		t.Fatalf("追加草稿应保留，实际 %q", got)
	}
}

// enterSteerFromAppendForm 在追加表单末项按 Enter，因目标待审批而转交运行中调整。
func enterSteerFromAppendForm(t *testing.T, m *model) {
	t.Helper()
	m.tasks.field = fieldDeadline
	m.focusTaskField()
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*model)
	m = drainSteerCmds(m, cmd, 6)
	if !m.steer.open || m.steer.binding.origin != taskSteerOriginBoard {
		t.Fatalf("待审批目标末项确认应打开运行中调整，实际 open=%v origin=%v status=%q",
			m.steer.open, m.steer.binding.origin, m.status)
	}
	if !m.steer.binding.formHandoff.active || m.steer.binding.formHandoff.goalID != "goal-1" ||
		m.steer.binding.formHandoff.draft != "补充待批要求" {
		t.Fatalf("应冻结追加表单原稿交接，实际 %+v", m.steer.binding.formHandoff)
	}
	if m.tasks.screen != taskScreenForm || m.tasks.draftGoal != "补充待批要求" {
		t.Fatalf("打开调整时旧表单和原稿应保留，实际 screen=%d draft=%q", m.tasks.screen, m.tasks.draftGoal)
	}
}

// confirmSteerFromEdit 预览完成后 Enter 进确认页，再按 Y 提交。
func confirmSteerFromEdit(t *testing.T, m *model) {
	t.Helper()
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*model)
	m = drainSteerCmds(m, cmd, 4)
	if m.steer.step != taskSteerStepConfirm {
		t.Fatalf("应进入调整确认页，实际 step=%d notice=%q", m.steer.step, m.steer.notice)
	}
	next, cmd = m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m = next.(*model)
	m = drainSteerCmds(m, cmd, 10)
}

// TestGoalAddPendingApprovalSteerConsumesFormDraftAndShowsTask 覆盖实际终端故障：
// 待审批目标的 G/add 追加表单转交运行中调整并确认后，必须消费同来源原稿、退出旧表单，
// 展示同目标当前任务与最新审批，且旧表单的“将追加/已打开运行中调整”不得再次出现或重发。
func TestGoalAddPendingApprovalSteerConsumesFormDraftAndShowsTask(t *testing.T) {
	m, fb, _, _, _, confirms := newGoalAddSteerFake(t)
	openGoalAddAppendForm(t, m)
	enterSteerFromAppendForm(t, m)
	confirmSteerFromEdit(t, m)

	if *confirms != 1 || fb.count(uiprotocol.FuncTasksSteerConfirm) != 1 {
		t.Fatalf("已生效补充只能提交一次，实际 confirms=%d backend=%d", *confirms, fb.count(uiprotocol.FuncTasksSteerConfirm))
	}
	if m.steer.open {
		t.Fatalf("提交成功后应关闭运行中调整覆盖层")
	}
	if m.tasks.screen != taskScreenDetail || m.tasks.taskID != goalAddSteerTaskID {
		t.Fatalf("应退出旧表单并打开同目标当前任务详情，实际 screen=%d task=%q status=%q",
			m.tasks.screen, m.tasks.taskID, m.status)
	}
	if m.tasks.projectEntry || m.tasks.appendEntry || m.tasks.appendConflict != nil ||
		m.tasks.draftGoal != "" || m.tasks.addition != "" || m.tasks.boardBinding != nil {
		t.Fatalf("应消费同来源原稿并清除旧表单状态，实际 project=%v append=%v conflict=%+v draft=%q addition=%q binding=%+v",
			m.tasks.projectEntry, m.tasks.appendEntry, m.tasks.appendConflict,
			m.tasks.draftGoal, m.tasks.addition, m.tasks.boardBinding)
	}
	if got := m.chat.input.Value(); got != "" {
		t.Fatalf("已生效的 G/add 原命令应被消费，避免再次提交，实际 %q", got)
	}
	for _, needle := range []string{"已确认运行中调整", "已退出原追加表单", goalAddSteerTaskID, "最新审批"} {
		if !strings.Contains(m.status, needle) {
			t.Fatalf("确认状态应包含 %q，实际 %q", needle, m.status)
		}
	}
	view := m.taskDetailView()
	for _, needle := range []string{goalAddSteerTaskID, "待答复权限", "审批新计划"} {
		if !strings.Contains(view, needle) {
			t.Fatalf("任务详情应展示同目标当前任务与最新审批 %q，实际：\n%s", needle, view)
		}
	}
	for _, forbidden := range []string{"将追加：", "已打开运行中调整，追加内容已保留", "编码目标表单"} {
		if strings.Contains(view, forbidden) {
			t.Fatalf("旧追加表单不应残留 %q，实际：\n%s", forbidden, view)
		}
	}

	// 退出旧表单后，重复 Enter 不得再次提交已生效补充。
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*model)
	m = drainSteerCmds(m, cmd, 4)
	if *confirms != 1 || fb.count(uiprotocol.FuncTasksSteerConfirm) != 1 {
		t.Fatalf("已生效补充不得再次提交，实际 confirms=%d backend=%d", *confirms, fb.count(uiprotocol.FuncTasksSteerConfirm))
	}
}

// TestGoalAddPendingApprovalSteerCancelKeepsFormDraft 覆盖取消：旧表单、追加草稿和原命令全部保留，
// 不自动重发，并显示可见的取消状态。
func TestGoalAddPendingApprovalSteerCancelKeepsFormDraft(t *testing.T) {
	m, fb, _, _, _, confirms := newGoalAddSteerFake(t)
	openGoalAddAppendForm(t, m)
	enterSteerFromAppendForm(t, m)

	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = next.(*model)
	if m.steer.open {
		t.Fatalf("Esc 应关闭运行中调整覆盖层")
	}
	if m.tasks.screen != taskScreenForm || !m.tasks.projectEntry || !m.tasks.appendEntry ||
		m.tasks.boardBinding == nil || m.tasks.boardBinding.goalID != "goal-1" ||
		m.tasks.draftGoal != "补充待批要求" || m.tasks.addition != "" {
		t.Fatalf("取消应保留原追加表单和草稿，实际 screen=%d binding=%+v draft=%q addition=%q",
			m.tasks.screen, m.tasks.boardBinding, m.tasks.draftGoal, m.tasks.addition)
	}
	if got := m.chat.input.Value(); got != "G/add 补充待批要求" {
		t.Fatalf("取消应保留原命令，实际 %q", got)
	}
	if !strings.Contains(m.status, "已取消运行中调整") || !strings.Contains(m.status, "原输入已保留") {
		t.Fatalf("取消状态应可见，实际 %q", m.status)
	}
	if *confirms != 0 || fb.count(uiprotocol.FuncTasksSteerConfirm) != 0 {
		t.Fatalf("取消不得提交，实际 confirms=%d backend=%d", *confirms, fb.count(uiprotocol.FuncTasksSteerConfirm))
	}
}

// TestGoalAddPendingApprovalSteerReconcileConsumesFormDraft 覆盖只读核实成功：
// 提交回执未知时保留旧表单和草稿；Ctrl+R 核对确认调整已登记后，同样消费同来源原稿并退出旧表单。
func TestGoalAddPendingApprovalSteerReconcileConsumesFormDraft(t *testing.T) {
	m, fb, _, routes, _, _ := newGoalAddSteerFake(t)
	routes[uiprotocol.FuncTasksSteerConfirm] = func(_ map[string]any, base uiprotocol.Base) any {
		return &uiprotocol.Problem{Code: "internal_error", Message: "模拟未知回执"}
	}
	openGoalAddAppendForm(t, m)
	enterSteerFromAppendForm(t, m)
	confirmSteerFromEdit(t, m)

	if !m.steer.uncertain || m.steer.step != taskSteerStepUncertain {
		t.Fatalf("未知回执应进入待核对，实际 uncertain=%v step=%d notice=%q",
			m.steer.uncertain, m.steer.step, m.steer.notice)
	}
	if m.tasks.screen != taskScreenForm || m.tasks.draftGoal != "补充待批要求" ||
		m.tasks.boardBinding == nil || m.tasks.boardBinding.goalID != "goal-1" {
		t.Fatalf("未知回执应保留旧表单和草稿，实际 screen=%d draft=%q binding=%+v",
			m.tasks.screen, m.tasks.draftGoal, m.tasks.boardBinding)
	}
	if got := m.chat.input.Value(); got != "G/add 补充待批要求" {
		t.Fatalf("未知回执应保留原命令，实际 %q", got)
	}

	next, cmd := m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	m = next.(*model)
	m = drainSteerCmds(m, cmd, 10)

	if m.steer.open {
		t.Fatalf("只读核实成功后应关闭运行中调整覆盖层")
	}
	if m.tasks.screen != taskScreenDetail || m.tasks.taskID != goalAddSteerTaskID {
		t.Fatalf("只读核实成功后应退出旧表单并打开同目标当前任务详情，实际 screen=%d task=%q status=%q",
			m.tasks.screen, m.tasks.taskID, m.status)
	}
	if m.tasks.projectEntry || m.tasks.appendEntry || m.tasks.draftGoal != "" || m.tasks.boardBinding != nil {
		t.Fatalf("只读核实成功后应消费同来源原稿，实际 project=%v append=%v draft=%q binding=%+v",
			m.tasks.projectEntry, m.tasks.appendEntry, m.tasks.draftGoal, m.tasks.boardBinding)
	}
	if got := m.chat.input.Value(); got != "" {
		t.Fatalf("只读核实成功后应消费原命令，实际 %q", got)
	}
	if !strings.Contains(m.status, "只读核对") || !strings.Contains(m.status, "最新审批") {
		t.Fatalf("应显示只读核实结果与最新审批，实际 %q", m.status)
	}
	if fb.count(uiprotocol.FuncTasksSteerConfirm) != 1 {
		t.Fatalf("只读核实不得重发调整，实际 confirms=%d", fb.count(uiprotocol.FuncTasksSteerConfirm))
	}
}
