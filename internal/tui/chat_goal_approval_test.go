package tui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func sampleCodingPlanPermission(runID string, epoch uint64) uiprotocol.TaskPermissionOut {
	return uiprotocol.TaskPermissionOut{
		PermissionRef: "codingsop-approve-" + runID,
		Run:           runID,
		GrantEpoch:    epoch,
		Argv:          []string{"codingsop.approve", "plan7f8e9d", "internal/auth/auth_test.go", "internal/auth/token.go"},
		Purpose:       "approve coding plan plan7f8e9d for goal r1:s1 (baseline=base111 verifier=ver-go-test)",
		Options:       []string{uiprotocol.TaskPermissionAllowOnce, uiprotocol.TaskPermissionReject},
		At:            "2026-12-14T02:00:00Z",
	}
}

func startGoalToWaitingApproval(
	t *testing.T,
	execRoutes map[string]route,
	initialTask *uiprotocol.TaskDetailOut,
) (*model, *fakeBackend, *fakeBackend) {
	t.Helper()
	origInterval := goalTaskPollInterval
	goalTaskPollInterval = time.Millisecond
	t.Cleanup(func() { goalTaskPollInterval = origInterval })

	offer := sampleGoalOffer("offer-approval")
	adv := &advisorFake{
		replyFn: func(req uiprotocol.ChatSendArgs) (string, *uiprotocol.ChatGoalOffer) {
			if strings.Contains(req.Text, "起草编码方案") {
				return "已整理正式编码目标提议", &offer
			}
			return "顾问普通回复：" + req.Text, nil
		},
	}
	execClient, execFB := newNamedBackend(t, "inst-exec-appr", execRoutes)
	execCaps := uiprotocol.CapabilitiesOut{
		Base:  uiprotocol.Base{InstanceID: "inst-exec-appr"},
		Tasks: uiprotocol.TasksCapabilities{ExecutionAvailable: true, Mode: uiprotocol.TaskModePersistent},
	}
	if initialTask == nil {
		initialTask = &uiprotocol.TaskDetailOut{
			Base:           uiprotocol.Base{InstanceID: "inst-exec-appr"},
			TaskID:         "task-88",
			Revision:       1,
			Stage:          "starting",
			Model:          "gpt-5-codex",
			WorkspaceLabel: "demo-app",
			VerifierRef:    "ver-go-test",
		}
	}
	host := &fakeGoalHost{
		startFn: func(ctx context.Context, plan GoalPlan, cmdID string) (GoalStarted, error) {
			return GoalStarted{
				Client: execClient,
				Caps:   execCaps,
				Result: uiprotocol.GoalsStartOut{
					CommandID:        cmdID,
					TopicID:          "topic-88",
					TopicCreated:     true,
					GoalID:           "goal-88",
					GoalRevision:     1,
					GoalSpecRevision: 1,
					GoalCreated:      true,
					SuiteID:          "teda/coding",
					SuiteRevision:    "v1",
					TaskID:           initialTask.TaskID,
					Task:             cloneTaskDetail(initialTask),
				},
			}, nil
		},
	}
	m, advisorFB := newGoalChatTestModel(t, host, adv)

	m.chat.input.SetValue("起草编码方案")
	next, c := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drainCmds(next.(*model), c, 8)

	// 初始启动使用“全部授权”：严禁自动批准后续 13 节点计划审批或敏感操作。
	m.chat.input.SetValue("全部授权")
	next, startCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, pollCmd := stepGoalCmd(next.(*model), startCmd)
	if pollCmd != nil {
		m, _ = stepGoalCmd(m, pollCmd)
	}
	return m, execFB, advisorFB
}

// TestGoalNaturalApprovalCodingPlanApproveAndReject 验证 13 节点编程计划审批在原对话直接回复
// “同意本次计划”/“拒绝本次计划”生效，展示真实范围/阶段/可用说法，且点按 Ctrl+P 与自然语言一致。
func TestGoalNaturalApprovalCodingPlanApproveAndReject(t *testing.T) {
	for _, tc := range []struct {
		name       string
		phrase     string
		wantOption string
		nextStage  string
	}{
		{name: "同意本次计划", phrase: "同意本次计划", wantOption: uiprotocol.TaskPermissionAllowOnce, nextStage: "succeeded"},
		{name: "拒绝本次计划", phrase: "拒绝本次计划！", wantOption: uiprotocol.TaskPermissionReject, nextStage: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			responded := false
			planPerm := sampleCodingPlanPermission("run-1", 1)
			execRoutes := map[string]route{
				uiprotocol.FuncTasksGet: func(args map[string]any, base uiprotocol.Base) any {
					mu.Lock()
					defer mu.Unlock()
					if !responded {
						return uiprotocol.TaskDetailOut{
							Base:           base,
							TaskID:         "task-88",
							Revision:       2,
							Stage:          "running", // 真实 taskruntime 在等待审批时阶段可为 running
							Model:          "gpt-5-codex",
							WorkspaceLabel: "demo-app",
							VerifierRef:    "ver-go-test",
							Pending:        []uiprotocol.TaskPermissionOut{planPerm},
							CodingSOP: &uiprotocol.TaskCodingSOPOut{
								GoalID:     "goal-88",
								Status:     "waiting_approval",
								PlanDigest: "plan7f8e9d",
								Nodes: []uiprotocol.TaskCodingSOPNodeOut{
									{ID: "plan", Ref: "plan", Status: "done", Summary: "已生成编码计划"},
									{ID: "approve", Ref: "approve", Status: "waiting_approval", Summary: "等待计划审批"},
								},
							},
						}
					}
					return uiprotocol.TaskDetailOut{
						Base:           base,
						TaskID:         "task-88",
						Revision:       4,
						Stage:          tc.nextStage,
						Model:          "gpt-5-codex",
						WorkspaceLabel: "demo-app",
						VerifierRef:    "ver-go-test",
					}
				},
				uiprotocol.FuncTasksRespond: func(args map[string]any, base uiprotocol.Base) any {
					mu.Lock()
					defer mu.Unlock()
					responded = true
					return uiprotocol.TaskDetailOut{
						Base:           base,
						TaskID:         "task-88",
						Revision:       3,
						Stage:          "running",
						Model:          "gpt-5-codex",
						WorkspaceLabel: "demo-app",
						VerifierRef:    "ver-go-test",
					}
				},
			}

			m, execFB, advisorFB := startGoalToWaitingApproval(t, execRoutes, nil)

			if execFB.count(uiprotocol.FuncTasksRespond) != 0 {
				t.Fatalf("初始“全部授权”严禁自动批准 13 节点编程计划，实际 respond=%d", execFB.count(uiprotocol.FuncTasksRespond))
			}

			// 校验 c.notice 与只读小接口 ChatGoalApprovalPrompt() 清晰展示真实范围、阶段与可用说法，且保留 Ctrl+P。
			for _, want := range []string{
				"等待计划审批", "同意本次计划", "拒绝本次计划", "Ctrl+P",
				"task-88", "r2", "goal-88", "codingsop-approve-run-1",
				"demo-app", "internal/auth/auth_test.go", "plan7f8e9d", "ver-go-test",
			} {
				if !strings.Contains(m.chat.notice, want) {
					t.Fatalf("待计划审批提示缺少 %q：notice=%q", want, m.chat.notice)
				}
			}
			prompt := m.ChatGoalApprovalPrompt()
			if !prompt.Active || prompt.Kind != "coding_plan" || prompt.AllowPhrase != "同意本次计划" ||
				prompt.RejectPhrase != "拒绝本次计划" || prompt.TaskID != "task-88" ||
				prompt.TaskRevision != 2 || prompt.PermissionRef != planPerm.PermissionRef ||
				prompt.InstanceID != "inst-exec-appr" || prompt.GoalID != "goal-88" {
				t.Fatalf("ChatGoalApprovalPrompt() 字段不完整：%+v", prompt)
			}

			// 在待计划审批时误输工具审批词或“全部授权”：均不得触发授权，也不发往顾问。
			advisorBefore := advisorFB.count(uiprotocol.FuncChatSend)
			for _, wrong := range []string{"允许这次操作", "拒绝这次操作", "全部授权"} {
				m.chat.input.SetValue(wrong)
				next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
				m = next.(*model)
				if cmd != nil || execFB.count(uiprotocol.FuncTasksRespond) != 0 {
					t.Fatalf("在计划审批态输入 %q 不得提交权限决定：cmd=%v respond=%d", wrong, cmd != nil, execFB.count(uiprotocol.FuncTasksRespond))
				}
				if advisorFB.count(uiprotocol.FuncChatSend) != advisorBefore {
					t.Fatalf("拦截提示时不应把 %q 误发给顾问", wrong)
				}
				if !strings.Contains(m.chat.notice, "同意本次计划") || !strings.Contains(m.chat.notice, "拒绝本次计划") {
					t.Fatalf("拦截提示应告知正确的计划审批说法：notice=%q", m.chat.notice)
				}
			}

			// 终端原对话直接手动输入计划审批词 -> 触发真实 ui.tasks.respond
			m.chat.input.SetValue(tc.phrase)
			next, respCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			m = drainCmds(next.(*model), respCmd, 6)

			if execFB.count(uiprotocol.FuncTasksRespond) != 1 {
				t.Fatalf("自然语言回复 %q 应提交 1 次 ui.tasks.respond，实际 %d", tc.phrase, execFB.count(uiprotocol.FuncTasksRespond))
			}
			args := execFB.argsOf(uiprotocol.FuncTasksRespond)[0]
			if asString(args["task_id"]) != "task-88" ||
				asString(args["run"]) != "run-1" ||
				int(args["grant_epoch"].(float64)) != 1 ||
				asString(args["permission_ref"]) != planPerm.PermissionRef ||
				asString(args["option_id"]) != tc.wantOption ||
				int(args["expected_revision"].(float64)) != 2 ||
				asString(args["expected_backend_instance_id"]) != "inst-exec-appr" ||
				asString(args["command_id"]) == "" {
				t.Fatalf("自然语言计划审批参数绑定不完整：%+v", args)
			}
			if advisorFB.count(uiprotocol.FuncChatSend) != advisorBefore {
				t.Fatalf("计划审批回复不得误发给顾问")
			}
			if m.chat.input.Value() != "" {
				t.Fatalf("审批提交后应清空输入框：%q", m.chat.input.Value())
			}
			if m.chat.goal.run.stage() != tc.nextStage {
				t.Fatalf("审批后应继续轮询至终态 %q，实际 %q", tc.nextStage, m.chat.goal.run.stage())
			}
		})
	}
}

// TestGoalNaturalApprovalDefinitiveRejectionAndStaleConvReceipt 验证后台明确拒绝（如修订不符）不自动重试，
// 且切换新对话后滞后审批回执被严格丢弃。
func TestGoalNaturalApprovalDefinitiveRejectionAndStaleConvReceipt(t *testing.T) {
	planPerm := sampleCodingPlanPermission("run-1", 1)
	execRoutes := map[string]route{
		uiprotocol.FuncTasksGet: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TaskDetailOut{
				Base:     base,
				TaskID:   "task-88",
				Revision: 2,
				Stage:    "waiting_approval",
				Pending:  []uiprotocol.TaskPermissionOut{planPerm},
			}
		},
		uiprotocol.FuncTasksRespond: func(args map[string]any, base uiprotocol.Base) any {
			return &uiprotocol.Problem{Code: uiprotocol.CodeRevisionMismatch, Message: "revision mismatch: have 5"}
		},
	}

	m, execFB, _ := startGoalToWaitingApproval(t, execRoutes, nil)

	m.chat.input.SetValue("同意本次计划")
	next, respCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, follow := stepGoalCmd(next.(*model), respCmd)
	if follow != nil || execFB.count(uiprotocol.FuncTasksRespond) != 1 {
		t.Fatalf("后台明确拒绝后不得自动重试：follow=%v count=%d", follow != nil, execFB.count(uiprotocol.FuncTasksRespond))
	}
	if !strings.Contains(m.chat.notice, "被拒绝") || m.chat.goal.permRespond != nil {
		t.Fatalf("明确拒绝应退出待核对并提示用户核对最新状态：notice=%q pr=%+v", m.chat.notice, m.chat.goal.permRespond)
	}
	if m.chat.goal.run.displayedApproval != nil {
		t.Fatal("修订不符拒绝后应使旧已展示审批失效，避免继续用旧修订提交")
	}

	// 切换新对话后，迟到的旧审批回执不得影响新对话
	oldConvGen := m.chat.convGen
	next, _ = m.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	m = next.(*model)
	next, _ = m.Update(goalPermRespondMsg{
		runGen:    1,
		respGen:   1,
		convGen:   oldConvGen,
		taskID:    "task-88",
		commandID: "cmd-old",
		optionID:  uiprotocol.TaskPermissionAllowOnce,
		out:       uiprotocol.TaskDetailOut{TaskID: "task-88", Revision: 3, Stage: "running"},
	})
	m = next.(*model)
	if m.chat.goal.run != nil || m.chat.goal.permRespond != nil {
		t.Fatal("新对话严禁接收旧对话迟到的审批回执")
	}
}

// escApprovalHarness 固化“真实审批 RPC 在途 → 服务端已收到 → Esc 停止本机等待”的流程。
// 首个服务端 handler 一直阻塞到测试显式放行，确保旧 RPC 在放行前只能以取消收尾，
// 不会因服务端抢跑成功而把“旧 RPC 真正取消”的分支变成随机结果。
type escApprovalHarness struct {
	m          *model
	execFB     *fakeBackend
	cmdID      string
	oldRespGen int
	inFlight   chan struct{}
	block      chan struct{}
	release    sync.Once
	respMsgs   chan tea.Msg
}

func newEscApprovalHarness(t *testing.T) *escApprovalHarness {
	t.Helper()
	h := &escApprovalHarness{
		inFlight: make(chan struct{}, 1),
		block:    make(chan struct{}),
		respMsgs: make(chan tea.Msg, 1),
	}
	var mu sync.Mutex
	attempts := 0
	planPerm := sampleCodingPlanPermission("run-1", 1)
	execRoutes := map[string]route{
		uiprotocol.FuncTasksGet: func(args map[string]any, base uiprotocol.Base) any {
			mu.Lock()
			defer mu.Unlock()
			if attempts < 2 {
				return uiprotocol.TaskDetailOut{
					Base:     base,
					TaskID:   "task-88",
					Revision: 2,
					Stage:    "waiting_approval",
					Pending:  []uiprotocol.TaskPermissionOut{planPerm},
				}
			}
			return uiprotocol.TaskDetailOut{
				Base:     base,
				TaskID:   "task-88",
				Revision: 4,
				Stage:    "succeeded",
			}
		},
		uiprotocol.FuncTasksRespond: func(args map[string]any, base uiprotocol.Base) any {
			mu.Lock()
			attempts++
			cur := attempts
			mu.Unlock()
			if cur == 1 {
				h.inFlight <- struct{}{}
				<-h.block
			}
			return uiprotocol.TaskDetailOut{
				Base:     base,
				TaskID:   "task-88",
				Revision: 3,
				Stage:    "running",
			}
		},
	}

	m, execFB, _ := startGoalToWaitingApproval(t, execRoutes, nil)
	m.chat.input.SetValue("同意本次计划")
	next, respCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*model)
	if respCmd == nil {
		t.Fatal("审批提交应返回真实 RPC 命令")
	}
	h.m, h.execFB = m, execFB
	h.cmdID = m.chat.goal.permRespond.cmdID
	if h.cmdID == "" {
		t.Fatal("应生成非空审批命令编号")
	}

	// 真实并发执行首次审批 RPC，待服务端已收到后再按 Esc 停止本机等待。
	go func() { h.respMsgs <- respCmd() }()
	<-h.inFlight
	h.oldRespGen = m.chat.goal.run.respGen
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	h.m = next.(*model)
	if pr := h.m.chat.goal.permRespond; pr == nil || pr.pending || !pr.uncertain {
		t.Fatalf("审批在途按 Esc 应进入待核对态：%+v", pr)
	}
	if !strings.Contains(h.m.chat.notice, "已停止本机等待") || !strings.Contains(h.m.chat.notice, "不代表") {
		t.Fatalf("Esc 提示不得声称已取消或已批准：%q", h.m.chat.notice)
	}
	t.Cleanup(h.releaseServer)
	return h
}

// releaseServer 放行阻塞中的首个服务端 handler；失败路径也会经 cleanup 调用，保证 goroutine 可回收。
func (h *escApprovalHarness) releaseServer() {
	h.release.Do(func() { close(h.block) })
}

// awaitReceipt 等待旧 RPC 回执；超时先放行服务端再失败，避免测试因死等而挂起。
func (h *escApprovalHarness) awaitReceipt(t *testing.T) goalPermRespondMsg {
	t.Helper()
	select {
	case msg := <-h.respMsgs:
		resp, ok := msg.(goalPermRespondMsg)
		if !ok {
			t.Fatalf("审批 RPC 回执类型 = %T", msg)
		}
		return resp
	case <-time.After(3 * time.Second):
		h.releaseServer()
		t.Fatal("Esc 后旧审批 RPC 未及时返回取消回执")
		return goalPermRespondMsg{}
	}
}

// lateSuccessMsg 构造一条旧 respGen 的合法成功回执，模拟服务端已提交、成功回执迟到。
func (h *escApprovalHarness) lateSuccessMsg(stage string) goalPermRespondMsg {
	pr := h.m.chat.goal.permRespond
	run := h.m.chat.goal.run
	return goalPermRespondMsg{
		runGen:     run.runGen,
		respGen:    h.oldRespGen,
		convGen:    h.m.chat.convGen,
		taskID:     pr.args.TaskID,
		commandID:  pr.cmdID,
		optionID:   pr.optionID,
		instanceID: pr.binding.instanceID,
		out: uiprotocol.TaskDetailOut{
			Base:     uiprotocol.Base{InstanceID: pr.binding.instanceID},
			TaskID:   pr.args.TaskID,
			Revision: 3,
			Stage:    stage,
		},
	}
}

// TestGoalNaturalApprovalEscStopsLocalWaitWithoutClaimingDecided 验证自然语言审批在途按 Esc 仅停止本机等待，
// 进入待核对态且不声称已取消或已批准；旧 RPC 真正取消（context.Canceled）时保留待核对，
// 之后 Ctrl+R 仍用原命令编号核对。
func TestGoalNaturalApprovalEscStopsLocalWaitWithoutClaimingDecided(t *testing.T) {
	h := newEscApprovalHarness(t)

	// 先等旧 RPC 以取消收尾，再放行服务端：保证这里是“旧 RPC 真正取消”的分支，
	// 而不是服务端抢跑成功后的迟到成功回执。
	resp := h.awaitReceipt(t)
	if !errors.Is(resp.err, context.Canceled) {
		h.releaseServer()
		t.Fatalf("Esc 后旧审批 RPC 应回 context.Canceled，实际 %v", resp.err)
	}
	h.releaseServer()

	next, _ := h.m.Update(resp)
	h.m = next.(*model)
	if pr := h.m.chat.goal.permRespond; pr == nil || pr.pending || !pr.uncertain {
		t.Fatalf("旧取消回执后仍应维持待核对态：%+v", pr)
	}

	// Ctrl+R 复用原命令编号核对成功
	next, reconcileCmd := h.m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	h.m = drainCmds(next.(*model), reconcileCmd, 6)
	args := h.execFB.argsOf(uiprotocol.FuncTasksRespond)
	if len(args) != 2 || asString(args[0]["command_id"]) != h.cmdID || asString(args[1]["command_id"]) != h.cmdID {
		t.Fatalf("Ctrl+R 核对必须复用原命令编号 %q，实际 %v", h.cmdID, args)
	}
	if asString(args[1]["option_id"]) != uiprotocol.TaskPermissionAllowOnce {
		t.Fatalf("Ctrl+R 核对必须沿用原冻结选项 allow_once，实际 %+v", args[1])
	}
	if got := h.m.chat.goal.run.stage(); got != "succeeded" {
		t.Fatalf("核对后应追踪至终态 succeeded，实际 %q", got)
	}
}

// TestGoalNaturalApprovalEscLateSuccessIsAcceptedWithoutRedispatch 验证已提交审批的合法迟到成功回执
// （旧 respGen、无错误、任务标识一致）会结束待核对并更新状态；Ctrl+R 不得重复派发同一命令。
func TestGoalNaturalApprovalEscLateSuccessIsAcceptedWithoutRedispatch(t *testing.T) {
	h := newEscApprovalHarness(t)

	next, _ := h.m.Update(h.lateSuccessMsg("running"))
	h.m = next.(*model)
	if pr := h.m.chat.goal.permRespond; pr != nil {
		t.Fatalf("合法迟到成功回执应结束待核对态：%+v", pr)
	}
	if got := h.m.chat.goal.run.stage(); got != "running" {
		t.Fatalf("合法迟到成功回执应更新任务状态为 running，实际 %q", got)
	}

	next, refresh := h.m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	h.m = next.(*model)
	// Ctrl+R 会安排普通对话轮询（固定 300ms）；取消该等待后再排空命令，只验证审批命令未重发。
	h.m.cancelChat()
	h.m = drainCmds(h.m, refresh, 6)
	if got := h.execFB.count(uiprotocol.FuncTasksRespond); got != 1 {
		t.Fatalf("合法迟到成功后 Ctrl+R 不得重复提交审批，实际 %d 次", got)
	}
}

// TestGoalNaturalApprovalEscInvalidStaleReceiptIsDropped 验证任务标识不符的旧成功回执明确无效：
// 不得结束待核对、不得更新任务状态，Ctrl+R 仍按原命令编号只读核对且不重复派发。
func TestGoalNaturalApprovalEscInvalidStaleReceiptIsDropped(t *testing.T) {
	h := newEscApprovalHarness(t)

	msg := h.lateSuccessMsg("running")
	msg.out.TaskID = "task-other"
	next, _ := h.m.Update(msg)
	h.m = next.(*model)
	if pr := h.m.chat.goal.permRespond; pr == nil || !pr.uncertain {
		t.Fatalf("无效旧回执不得结束待核对态：%+v", pr)
	}
	if got := h.m.chat.goal.run.stage(); got != "waiting_approval" {
		t.Fatalf("无效旧回执不得更新任务状态，实际 %q", got)
	}

	next, reconcileCmd := h.m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	h.m = drainCmds(next.(*model), reconcileCmd, 6)
	args := h.execFB.argsOf(uiprotocol.FuncTasksRespond)
	if len(args) != 2 || asString(args[0]["command_id"]) != h.cmdID || asString(args[1]["command_id"]) != h.cmdID {
		t.Fatalf("Ctrl+R 核对必须复用原命令编号 %q，实际 %v", h.cmdID, args)
	}
	if asString(args[1]["option_id"]) != uiprotocol.TaskPermissionAllowOnce {
		t.Fatalf("Ctrl+R 核对必须沿用原冻结选项 allow_once，实际 %+v", args[1])
	}
	if got := h.m.chat.goal.run.stage(); got != "succeeded" {
		t.Fatalf("核对后应追踪至终态 succeeded，实际 %q", got)
	}
}

// typeApprovalText逐键输入测试辅助，模拟真实终端逐键敲入文字。

// Verify uiclient error handling compiles and matches error codes cleanly.
var _ = (*uiclient.Error)(nil)
