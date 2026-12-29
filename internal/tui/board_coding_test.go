package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type boardCodingFake struct {
	*boardFake
	submitID     string
	permResolved bool
	events       []uiprotocol.TaskEventOut
	artifacts    []uiprotocol.TaskArtifactOut
	artifactData string
	heldSuites   int
	successCalls int
}

func newBoardCodingFake() *boardCodingFake {
	return &boardCodingFake{
		boardFake:    newBoardFake(),
		submitID:     "task-coding-1",
		heldSuites:   2,
		successCalls: 5,
		events: []uiprotocol.TaskEventOut{
			{Seq: 1, Run: "run-1", Epoch: 1, Kind: "stage_changed", Text: "进入编码执行", At: "2026-12-13T10:00:00Z"},
		},
		artifacts: []uiprotocol.TaskArtifactOut{
			{Ref: "patch/cand-1", Kind: "patch", BaselineDigest: "b1", TreeDigest: "t1", PatchDigest: "p1"},
		},
		artifactData: "diff --git a/stock.go b/stock.go\n+status := \"low\"\n",
	}
}

func (f *boardCodingFake) routes(cf *chatFake) map[string]route {
	r := f.boardFake.routes(cf)
	origBoardGet := r[uiprotocol.FuncBoardGet]
	r[uiprotocol.FuncBoardGet] = func(args map[string]any, base uiprotocol.Base) any {
		out := origBoardGet(args, base).(uiprotocol.BoardOut)
		out.Summary.HeldSuites = f.heldSuites
		out.Summary.SuccessfulCalls = f.successCalls
		return out
	}
	r[uiprotocol.FuncTasksOptions] = func(_ map[string]any, base uiprotocol.Base) any {
		return uiprotocol.TasksOptionsOut{
			Base: base,
			Profiles: []uiprotocol.TaskProfileOut{{
				Ref: "p-mcode", Label: "mcode 默认", Agent: "mcode", Model: "MiniMax",
				ModelRef: "api.minimax.example", Network: true, NetworkMode: "bridge", Available: true,
			}},
			Workspaces: []uiprotocol.TaskWorkspaceOut{{
				Ref: "w-demo", Label: "合成库存工程",
				ReadOnly: []uiprotocol.TaskRefOut{{Ref: "r-spec", Label: "规格文档"}},
			}},
			Verifiers: []uiprotocol.TaskVerifierOut{{
				Ref: "v-stock", Label: "库存固定验收", AllowedPaths: []string{"stock.go"}, Checks: []string{"go test ./..."},
			}},
			GoalModes: []string{uiprotocol.TaskGoalHost},
			Capabilities: uiprotocol.TasksCapabilities{
				ExecutionAvailable: true, Mode: uiprotocol.TaskModePersistent, MaxDeadlineSeconds: 3600,
			},
		}
	}
	detail := func(base uiprotocol.Base, goal string) uiprotocol.TaskDetailOut {
		var pending []uiprotocol.TaskPermissionOut
		if !f.permResolved {
			pending = []uiprotocol.TaskPermissionOut{{
				PermissionRef: "perm-1", Run: "run-1", GrantEpoch: 1,
				Argv: []string{"go", "test", "./..."}, Purpose: "运行库存测试",
				Options: []string{uiprotocol.TaskPermissionAllowOnce, uiprotocol.TaskPermissionReject},
				At:      "2026-12-13T10:00:01Z",
			}}
		}
		return uiprotocol.TaskDetailOut{
			Base: base, TaskID: f.submitID, Revision: 1, Stage: "waiting_permission", Goal: goal,
			GoalMode: uiprotocol.TaskGoalHost, GrantEpoch: 1, Attempts: 1,
			ProfileRef: "p-mcode", Model: "MiniMax", WorkspaceRef: "w-demo", WorkspaceLabel: "合成库存工程",
			VerifierRef: "v-stock",
			Runs:        []uiprotocol.TaskRunOut{{Run: "run-1", Attempt: 1, GrantEpoch: 1, ProfileRef: "p-mcode"}},
			Pending:     pending,
			Artifacts:   f.artifacts,
			Capabilities: uiprotocol.TasksCapabilities{
				ExecutionAvailable: true, Mode: uiprotocol.TaskModePersistent,
			},
		}
	}
	r[uiprotocol.FuncTasksSubmit] = func(args map[string]any, base uiprotocol.Base) any {
		return detail(base, asString(args["goal"]))
	}
	r[uiprotocol.FuncGoalsStart] = func(args map[string]any, base uiprotocol.Base) any {
		draft, _ := args["draft"].(map[string]any)
		d := detail(base, asString(draft["objective"]))
		return uiprotocol.GoalsStartOut{
			Base: base, CommandID: asString(args["command_id"]), GoalID: "goal-new-1", GoalRevision: 1,
			TopicID: "topic-new-1", TaskID: d.TaskID, Task: &d,
			SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision,
		}
	}
	r[uiprotocol.FuncTasksGet] = func(args map[string]any, base uiprotocol.Base) any {
		return detail(base, "库存 1-4 显示 low，5-9 显示 ok")
	}
	r[uiprotocol.FuncTasksEvents] = func(args map[string]any, base uiprotocol.Base) any {
		return uiprotocol.TasksEventsOut{
			Base: base, TaskID: asString(args["task_id"]), Events: f.events,
			NextSeq: uint64(len(f.events)), Revision: 1, Stage: "waiting_permission",
		}
	}
	r[uiprotocol.FuncTasksRespond] = func(args map[string]any, base uiprotocol.Base) any {
		f.permResolved = true
		d := detail(base, "库存 1-4 显示 low，5-9 显示 ok")
		d.Revision = 2
		d.Stage = "running"
		return d
	}
	r[uiprotocol.FuncArtifactsGet] = func(args map[string]any, base uiprotocol.Base) any {
		return uiprotocol.ArtifactsGetOut{
			Base: base, TaskID: asString(args["task_id"]), Ref: asString(args["ref"]),
			Data: f.artifactData, NextOffset: uint64(len(f.artifactData)), EOF: true,
		}
	}
	return r
}

func boardCodingCaps(bf *boardFake, execAvail bool) uiprotocol.CapabilitiesOut {
	caps := boardCaps(bf)
	caps.Tasks = uiprotocol.TasksCapabilities{
		ExecutionAvailable: execAvail,
		Mode:               uiprotocol.TaskModePersistent,
		MaxDeadlineSeconds: 3600,
	}
	if !execAvail {
		caps.Tasks.Mode = uiprotocol.TaskModeEphemeral
		caps.Tasks.Reason = "自动模式只提供对话，连接共享后台请用 teda --backend-config PATH"
	}
	return caps
}

func drainBoardAndTasks(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		switch msg := c().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		case boardLoadMsg, boardApplyMsg, boardPlanTurnMsg, boardPlanResumeMsg, boardPlanBudgetMsg, boardConversationMsg, chatMsg, chatMenuMsg,
			taskOptionsMsg, taskListMsg, taskDetailMsg, taskEventsMsg, taskCommandMsg, taskArtifactMsg:
			next, more := m.Update(msg)
			*m = *next.(*model)
			if more != nil {
				queue = append(queue, more)
			}
		default:
		}
	}
}

func pressBoardOrTask(t *testing.T, m *model, msg tea.KeyPressMsg) {
	t.Helper()
	next, cmd := m.Update(msg)
	*m = *next.(*model)
	drainBoardAndTasks(t, m, cmd)
}

func advanceFormToConfirm(t *testing.T, m *model) {
	t.Helper()
	for i := 0; i < fieldCount+2 && m.tasks.screen == taskScreenForm; i++ {
		pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	if m.tasks.screen != taskScreenConfirm {
		t.Fatalf("应进入确认页，实际 screen=%d status=%q", m.tasks.screen, m.status)
	}
}

// TestBoardCodingStartWorkSubmitApprovalArtifactAndReopen 验证 F2 看板编码目标完整路径：
// 绑定 teda/coding v1 后按 w 进入现有表单（目标只读禁止静默改写）→ 确认页提交带 BoardGoalID/BoardGoalRevision →
// 详情页事件、人工 Ctrl+P 审批（绝不自动批准）、Ctrl+O 产物 → Esc 返回看板当前目标 → 按 v 回看关联任务，
// 以及 Objective 为空时回退使用 Title。
func TestBoardCodingStartWorkSubmitApprovalArtifactAndReopen(t *testing.T) {
	bcf := newBoardCodingFake()
	cf := &chatFake{stage: "responding"}
	client, fb := newBackend(t, bcf.routes(cf))
	m := newChatModel(client, boardCodingCaps(bcf.boardFake, true))
	m.width, m.height = 120, 32

	// 1. F2 进入看板，选中已绑定 teda/coding v1 的 goal-1
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyF2})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // goal-1
	g, ok := m.selectedBoardGoal()
	if !ok || g.ID != "goal-1" {
		t.Fatalf("应选中 goal-1，实际 ok=%v id=%q", ok, g.ID)
	}

	// 2. 按 w 进入现有任务表单，不得发 ui.board.apply(start_work) 或 ui.chat.send
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: 'w', Text: "w"})
	if m.mode != modeTasks || m.tasks.screen != taskScreenForm {
		t.Fatalf("编码目标按 w 应进入任务表单：mode=%d screen=%d notice=%q", m.mode, m.tasks.screen, m.board.notice)
	}
	if len(bcf.applyCalls) != 0 || fb.count(uiprotocol.FuncChatSend) != 0 {
		t.Fatalf("进入编码表单不应调用 start_work 或 chat.send：apply=%d chat=%d", len(bcf.applyCalls), fb.count(uiprotocol.FuncChatSend))
	}
	if m.tasks.goal.Value() != "库存 1-4 显示 low，5-9 显示 ok" {
		t.Fatalf("目标文本应取 Objective，实际 %q", m.tasks.goal.Value())
	}
	formView := m.view()
	if !strings.Contains(formView, "只读") || !strings.Contains(formView, "goal-1") {
		t.Fatalf("编码表单应标注已绑定目标且只读：\n%s", formView)
	}

	// 3. Shift+Tab 切回目标字段尝试打字：必须拒绝修改且保留原目标文本
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: 'X', Text: "X"})
	if m.tasks.goal.Value() != "库存 1-4 显示 low，5-9 显示 ok" {
		t.Fatalf("禁止在任务表单静默修改已绑定目标，实际变为 %q", m.tasks.goal.Value())
	}
	if !strings.Contains(m.status, "不可在此修改") {
		t.Fatalf("尝试编辑绑定目标应提示回看板编辑，实际 %q", m.status)
	}

	// 4. 走完表单进入现有确认页，再 Enter 提交
	advanceFormToConfirm(t, m)
	confirmView := m.view()
	for _, want := range []string{"绑定看板目标：goal-1", "r1", "库存 1-4 显示 low，5-9 显示 ok", "合成库存工程", "stock.go", "go test ./..."} {
		if !strings.Contains(confirmView, want) {
			t.Fatalf("确认页缺少 %q:\n%s", want, confirmView)
		}
	}
	if fb.count(uiprotocol.FuncTasksSubmit) != 0 {
		t.Fatal("确认前绝不能提交任务")
	}
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if fb.count(uiprotocol.FuncTasksSubmit) != 1 {
		t.Fatalf("确认后应提交 1 次任务，实际 %d", fb.count(uiprotocol.FuncTasksSubmit))
	}
	sub := fb.argsOf(uiprotocol.FuncTasksSubmit)[0]
	if asString(sub["board_goal_id"]) != "goal-1" || sub["board_goal_revision"] != float64(1) ||
		asString(sub["goal"]) != "库存 1-4 显示 low，5-9 显示 ok" ||
		asString(sub["expected_backend_instance_id"]) != "test-instance" || asString(sub["command_id"]) == "" {
		t.Fatalf("提交参数不符：%v", sub)
	}

	// 5. 详情页展示事件与待审批权限，绝不自动批准
	if m.mode != modeTasks || m.tasks.screen != taskScreenDetail {
		t.Fatalf("提交后应进入任务详情页：mode=%d screen=%d", m.mode, m.tasks.screen)
	}
	if fb.count(uiprotocol.FuncTasksRespond) != 0 {
		t.Fatal("绝不能自动批准权限请求")
	}
	detailView := m.view()
	for _, want := range []string{"进入编码执行", "待答复权限", "运行库存测试", "Esc 返回看板"} {
		if !strings.Contains(detailView, want) {
			t.Fatalf("任务详情缺少 %q:\n%s", want, detailView)
		}
	}

	// 6. Ctrl+P 人工批准 + Ctrl+O 查看冻结产物
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	if m.tasks.screen != taskScreenPermission {
		t.Fatalf("Ctrl+P 应进入权限答复页，实际 %d", m.tasks.screen)
	}
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if fb.count(uiprotocol.FuncTasksRespond) != 1 {
		t.Fatalf("人工确认后应发 1 次权限答复，实际 %d", fb.count(uiprotocol.FuncTasksRespond))
	}
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	if m.tasks.screen != taskScreenArtifact || !strings.Contains(m.view(), `status := "low"`) {
		t.Fatalf("Ctrl+O 应展示冻结产物，实际 screen=%d view=\n%s", m.tasks.screen, m.view())
	}
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEsc}) // 回详情

	// 7. 详情页按 Esc 返回看板当前目标，按 v 回看关联任务（且验证后端 Runs 同步回看）
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.mode != modeBoard || m.board.selectedGoalID != "goal-1" {
		t.Fatalf("详情 Esc 应回到看板当前目标 goal-1：mode=%d goal=%q", m.mode, m.board.selectedGoalID)
	}
	if !strings.Contains(m.view(), "task-coding-1") {
		t.Fatalf("看板详情应展示关联编码任务与 v 回看提示：\n%s", m.view())
	}
	// 清空内存缓存并写入 Runs.TaskID，验证跨刷新/重启也能按 v 回看
	m.board.goalTasks = map[string]string{}
	bcf.goals[0].Runs = []uiprotocol.BoardRun{{
		RunID: "run-1", TaskID: "task-coding-1", Status: "completed", Summary: "编码验收通过", StartedAt: time.Now().UTC(),
	}}
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: 'v', Text: "v"})
	if m.mode != modeTasks || m.tasks.screen != taskScreenDetail || m.tasks.taskID != "task-coding-1" {
		t.Fatalf("看板按 v 应打开本目标关联任务详情：mode=%d screen=%d id=%q", m.mode, m.tasks.screen, m.tasks.taskID)
	}

	// 8. Objective 为空时回退使用 Title
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	bcf.goals[0].Objective = "   "
	bcf.goals[0].Title = "  仅标题的编码目标  "
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: 'w', Text: "w"})
	if m.tasks.boardBinding == nil || m.tasks.boardBinding.goalText != "仅标题的编码目标" {
		t.Fatalf("Objective 为空时应回退使用 Title，实际 %+v", m.tasks.boardBinding)
	}
}
