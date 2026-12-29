package tui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type fakeTaskBudgetCaller struct {
	mu      sync.Mutex
	calls   []fakeTaskBudgetCall
	handler func(fn string, args any, out any) error
}

type fakeTaskBudgetCall struct {
	fn   string
	args any
}

func (f *fakeTaskBudgetCaller) Call(_ context.Context, fn string, args any, out any) error {
	f.mu.Lock()
	f.calls = append(f.calls, fakeTaskBudgetCall{fn: fn, args: args})
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(fn, args, out)
	}
	return nil
}

func (f *fakeTaskBudgetCaller) callCount(fn string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.fn == fn {
			n++
		}
	}
	return n
}

func (f *fakeTaskBudgetCaller) lastCall(fn string) (fakeTaskBudgetCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].fn == fn {
			return f.calls[i], true
		}
	}
	return fakeTaskBudgetCall{}, false
}

func mustAssignJSON(t *testing.T, src any, dst any) {
	t.Helper()
	b, err := json.Marshal(src)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
}

func samplePendingTaskDetail(inst, taskID, alertID string, rev uint64, blocking bool, allowed []string, priority string) *uiprotocol.TaskDetailOut {
	knownMicros := int64(1_250_000)
	inTok := int64(5000)
	outTok := int64(2000)
	return &uiprotocol.TaskDetailOut{
		Base:     uiprotocol.Base{InstanceID: inst},
		TaskID:   taskID,
		Revision: rev,
		Stage:    "running",
		Budget: &uiprotocol.TaskBudgetOut{
			ReferenceOnly:  true,
			AutoCharge:     false,
			PolicyRevision: 2,
			PriorityAction: priority,
			AllowedActions: allowed,
			PendingAlert: &uiprotocol.TaskBudgetAlertOut{
				ID:             alertID,
				Run:            "run-1",
				GrantEpoch:     3,
				PolicyRevision: 2,
				TaskRevision:   rev,
				Status:         uiprotocol.TaskBudgetAlertPending,
				Blocking:       blocking,
				Triggers: []uiprotocol.TaskBudgetTriggerOut{
					{Kind: "cost_limit", Category: "cost", Summary: "参考费用已达提醒阈值（非扣款）"},
				},
				ByCurrency: []uiprotocol.TaskUsageCurrencyOut{
					{Currency: "USD", Attempts: 1, KnownAttempts: 1, KnownMicros: &knownMicros, InputTokens: &inTok, OutputTokens: &outTok, Complete: true},
				},
				UnknownReasons:    []string{"subagent_missing_price"},
				UnknownAttemptIDs: []string{"att-2"},
				CumulativeWallMs:  125_000,
				IdleElapsedMs:     15_000,
				CallElapsedMs:     8_000,
				AllowedActions:    allowed,
			},
		},
	}
}

func TestTaskBudgetAlertPopupScrollNoAutoConfirmAndPollingDedup(t *testing.T) {
	fc := &fakeTaskBudgetCaller{}
	caps := uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "inst-a"}}
	m := newModel(fc, "", caps)
	m.mode = modeChat
	m.chat = newChatState(caps)
	m.width, m.height = 80, 20

	detail := samplePendingTaskDetail("inst-a", "task-1", "alert-1", 5, true, []string{
		uiprotocol.TaskBudgetActionContinue,
		uiprotocol.TaskBudgetActionPause,
		uiprotocol.TaskBudgetActionStop,
	}, "")

	// 1. 收到待处理阻塞告警：空草稿且无待答/审批时主动弹窗，并暂停普通队列。
	m.chat.queue.items = append(m.chat.queue.items, chatQueuedItem{text: "后续普通消息"})
	m.syncTaskBudgetFromDetail(detail, "inst-a", "ws-1")

	if !m.taskBudget.alertOpen {
		t.Fatal("收到待处理预算告警后应主动打开弹窗")
	}
	if !m.chat.queue.paused {
		t.Fatal("阻塞型预算告警应安全暂停普通待发队列")
	}

	view := m.bodyView()
	for _, want := range []string{"受管任务预算提醒", "非扣款", "$1.25", "统计缺口", "[C] 继续本次", "[P] 暂停", "[S] 停止", "[R] 核对原任务"} {
		if !strings.Contains(view, want) {
			t.Fatalf("弹窗视图缺少 %q:\n%s", want, view)
		}
	}

	// 2. 滚动支持（在较矮窗口下可滚）
	m.height = 12
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if m.taskBudget.alertScroll != 1 {
		t.Fatalf("按 Down 应向下滚动，实际 scroll=%d", m.taskBudget.alertScroll)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyHome})
	if m.taskBudget.alertScroll != 0 {
		t.Fatalf("按 Home 应回到顶部，实际 scroll=%d", m.taskBudget.alertScroll)
	}

	// 3. Enter 与粘贴绝不能自动确认或提交 resolve
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.Update(tea.PasteMsg{Content: "c"})
	if fc.callCount(uiprotocol.FuncTaskBudgetResolve) != 0 {
		t.Fatalf("Enter/Paste 绝不能自动确认，实际调用次数=%d", fc.callCount(uiprotocol.FuncTaskBudgetResolve))
	}

	// 4. Esc 仅收起弹窗，不提交决定；轮询同一告警不得重复弹窗
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.taskBudget.alertOpen {
		t.Fatal("按 Esc 应收起预算弹窗")
	}
	if fc.callCount(uiprotocol.FuncTaskBudgetResolve) != 0 {
		t.Fatal("按 Esc 不得向后台提交决定")
	}
	m.syncTaskBudgetFromDetail(detail, "inst-a", "ws-1")
	if m.taskBudget.alertOpen {
		t.Fatal("轮询同一已收起告警不得重复抢弹")
	}

	// 5. Ctrl+B 可重新打开告警弹窗
	m.Update(tea.KeyPressMsg{Code: 'b', Mod: tea.ModCtrl})
	if !m.taskBudget.alertOpen {
		t.Fatal("按 Ctrl+B 应重新打开待处理预算告警弹窗")
	}
}

func TestTaskBudgetAlertPreservesDraftQuestionAndApprovalFocus(t *testing.T) {
	fc := &fakeTaskBudgetCaller{}
	caps := uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "inst-a"}}
	m := newModel(fc, "", caps)
	m.mode = modeChat
	m.chat = newChatState(caps)
	m.chat.input.SetValue("正在输入的一段草稿")

	detail := samplePendingTaskDetail("inst-a", "task-1", "alert-2", 6, true, []string{
		uiprotocol.TaskBudgetActionContinue,
		uiprotocol.TaskBudgetActionStop,
	}, "")

	// 用户正在输入草稿：不得抢弹，也不得丢失草稿。
	m.syncTaskBudgetFromDetail(detail, "inst-a", "ws-1")
	if m.taskBudget.alertOpen {
		t.Fatal("用户正在输入草稿时不得主动弹窗抢走按键")
	}
	if m.chat.input.Value() != "正在输入的一段草稿" {
		t.Fatalf("草稿内容被篡改：%q", m.chat.input.Value())
	}
	if !m.hasActiveTaskBudgetAlert() {
		t.Fatal("虽未抢弹，但仍应记录待处理告警供用户手动打开")
	}

	// 清空草稿但存在待答问题时，同样不得抢弹。
	m.chat.input.SetValue("")
	m.chat.question.focused = true
	m.syncTaskBudgetFromDetail(samplePendingTaskDetail("inst-a", "task-1", "alert-3", 7, true, []string{uiprotocol.TaskBudgetActionStop}, ""), "inst-a", "ws-1")
	if m.taskBudget.alertOpen {
		t.Fatal("待答问题活跃时不得主动弹窗抢焦点")
	}
}

func TestTaskBudgetAlertResolveIdempotentUncertainAndPriorityReconcile(t *testing.T) {
	failOnce := true
	fc := &fakeTaskBudgetCaller{
		handler: func(fn string, args any, out any) error {
			switch fn {
			case uiprotocol.FuncTaskBudgetResolve:
				if failOnce {
					failOnce = false
					return errors.New("connection reset by peer")
				}
				resolved := uiprotocol.TaskDetailOut{
					Base:     uiprotocol.Base{InstanceID: "inst-a"},
					TaskID:   "task-1",
					Revision: 8,
					Stage:    "running",
					Budget:   &uiprotocol.TaskBudgetOut{ReferenceOnly: true, PolicyRevision: 2},
				}
				mustAssignJSON(t, resolved, out)
				return nil
			case uiprotocol.FuncTaskBudgetCheck:
				resp := uiprotocol.TaskBudgetGetOut{
					Base:           uiprotocol.Base{InstanceID: "inst-a"},
					TaskID:         "task-1",
					Revision:       7,
					Stage:          "running",
					PriorityAction: uiprotocol.TaskBudgetPriorityReconcile,
					AllowedActions: []string{uiprotocol.TaskBudgetActionStop},
					Budget: &uiprotocol.TaskBudgetOut{
						ReferenceOnly:  true,
						PolicyRevision: 2,
						PriorityAction: uiprotocol.TaskBudgetPriorityReconcile,
						AllowedActions: []string{uiprotocol.TaskBudgetActionStop},
						PendingAlert:   samplePendingTaskDetail("inst-a", "task-1", "alert-4", 7, true, []string{uiprotocol.TaskBudgetActionStop}, uiprotocol.TaskBudgetPriorityReconcile).Budget.PendingAlert,
					},
				}
				mustAssignJSON(t, resp, out)
				return nil
			}
			return nil
		},
	}

	caps := uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "inst-a"}}
	m := newModel(fc, "", caps)
	m.mode = modeChat

	detail := samplePendingTaskDetail("inst-a", "task-1", "alert-4", 7, true, []string{
		uiprotocol.TaskBudgetActionContinue,
		uiprotocol.TaskBudgetActionStop,
	}, "")
	m.syncTaskBudgetFromDetail(detail, "inst-a", "ws-1")
	if !m.taskBudget.alertOpen {
		t.Fatal("应打开预算弹窗")
	}

	// 第一次按 C 提交 continue，模拟丢回执（网络错误）
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'c'})
	if cmd == nil {
		t.Fatal("按 C 应发出 ui.task_budget.resolve 请求")
	}
	msg := cmd()
	m.Update(msg)

	if m.taskBudget.resolve == nil || !m.taskBudget.resolve.uncertain {
		t.Fatal("传输错误应标记为未确认回执")
	}
	firstCmdID := m.taskBudget.resolve.commandID
	if firstCmdID == "" {
		t.Fatal("应保留原 command_id")
	}

	// 再次按 C 重试：必须复用原 command_id 且携带完整五元组
	_, cmd = m.Update(tea.KeyPressMsg{Code: 'c'})
	if cmd == nil {
		t.Fatal("未确认回执允许按原操作幂等重试")
	}
	msg = cmd()
	m.Update(msg)

	last, ok := fc.lastCall(uiprotocol.FuncTaskBudgetResolve)
	if !ok {
		t.Fatal("未记录 resolve 调用")
	}
	req := last.args.(uiprotocol.TaskBudgetResolveArgs)
	if req.CommandID != firstCmdID {
		t.Fatalf("幂等重试必须复用原 command_id：got=%q want=%q", req.CommandID, firstCmdID)
	}
	if req.AlertID != "alert-4" || req.Run != "run-1" || req.GrantEpoch != 3 || req.PolicyRevision != 2 || req.ExpectedRevision != 7 {
		t.Fatalf("告警五元组不匹配：%+v", req)
	}
	if m.taskBudget.alertOpen || m.hasActiveTaskBudgetAlert() {
		t.Fatal("决定成功后应清除待处理告警并关闭弹窗")
	}

	// 停止/对账优先状态（PriorityAction=reconcile）下禁止 C（continue），仅允许 R 核对与允许的 S（stop）
	reconcileDetail := samplePendingTaskDetail("inst-a", "task-1", "alert-5", 9, true, []string{
		uiprotocol.TaskBudgetActionContinue,
		uiprotocol.TaskBudgetActionStop,
	}, uiprotocol.TaskBudgetPriorityReconcile)
	m.syncTaskBudgetFromDetail(reconcileDetail, "inst-a", "ws-1")
	before := fc.callCount(uiprotocol.FuncTaskBudgetResolve)
	m.Update(tea.KeyPressMsg{Code: 'c'})
	if fc.callCount(uiprotocol.FuncTaskBudgetResolve) != before {
		t.Fatal("PriorityAction=reconcile 时禁止发出 continue")
	}
	_, cmd = m.Update(tea.KeyPressMsg{Code: 'r'})
	if cmd == nil {
		t.Fatal("按 R 应发出 ui.task_budget.check 核对原任务")
	}
	m.Update(cmd())
	if fc.callCount(uiprotocol.FuncTaskBudgetCheck) != 1 {
		t.Fatalf("应调用一次 ui.task_budget.check，实际=%d", fc.callCount(uiprotocol.FuncTaskBudgetCheck))
	}
}

func TestTaskBudgetAlertDiscardedOnBackendOrTaskSwitch(t *testing.T) {
	fc := &fakeTaskBudgetCaller{}
	caps := uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "inst-a"}}
	m := newModel(fc, "", caps)
	m.mode = modeChat

	detail := samplePendingTaskDetail("inst-a", "task-1", "alert-1", 5, true, []string{uiprotocol.TaskBudgetActionStop}, "")
	m.syncTaskBudgetFromDetail(detail, "inst-a", "ws-1")
	if !m.taskBudget.alertOpen {
		t.Fatal("应打开告警")
	}

	// 切换后端实例：旧告警必须立即丢弃
	m.resetTaskBudgetForBackendChange()
	if m.taskBudget.alertOpen || m.hasActiveTaskBudgetAlert() {
		t.Fatal("切换后台实例后必须丢弃旧告警")
	}

	// 重新绑定 task-1 后切到 task-2：旧任务告警必须丢弃
	m.syncTaskBudgetFromDetail(detail, "inst-a", "ws-1")
	m.clearTaskBudgetForTaskSwitch("task-2")
	if m.taskBudget.alertOpen || m.hasActiveTaskBudgetAlert() {
		t.Fatal("切换任务后必须丢弃旧任务告警")
	}
}

func TestTaskBudgetAlertSameAlertPollPreservesQueueResumeAndNewAlertRepauses(t *testing.T) {
	m, f, _, _ := newBudgetQueueTestModel(t, "cancelled", true)

	// 用户显式按 r 表达恢复意愿：因阻塞告警暂不派发，且解除暂停。
	m.chat.queue.open = true
	_, resumeCmd := m.handleChatQueueKey(tea.KeyPressMsg{Code: 'r', Text: "r"})
	if resumeCmd != nil || m.chat.queue.paused {
		t.Fatalf("按 r 后应解除暂停并等待告警解除：cmd=%v paused=%v", resumeCmd != nil, m.chat.queue.paused)
	}

	// 同一条阻塞告警再次通过轮询或核对到达：不得覆盖用户按 r 的就绪态，也不得提前派发。
	sameDetail := samplePendingTaskDetail(m.caps.InstanceID, "task-1", "alert-1", 7, true, []string{
		uiprotocol.TaskBudgetActionContinue,
		uiprotocol.TaskBudgetActionStop,
	}, "")
	m.syncTaskBudgetFromDetail(sameDetail, m.caps.InstanceID, "ws-1")
	if m.chat.queue.paused || m.chat.queue.resumeIntent == nil || len(f.sends) != 0 {
		t.Fatalf("同一阻塞告警重复轮询不得重置用户按 r 的就绪态与恢复意图：paused=%v intent=%v sends=%d",
			m.chat.queue.paused, m.chat.queue.resumeIntent != nil, len(f.sends))
	}

	// 解决该条告警后应自动派发原队首一条，保留新草稿。
	m.openTaskBudgetAlert()
	next, resolveCmd := m.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	m = next.(*model)
	next, autoCmd := m.Update(resolveCmd())
	m = next.(*model)
	if autoCmd == nil || m.chat.pending == nil || m.chat.pending.text != "第一条追问" || m.chat.queue.len() != 1 {
		t.Fatalf("同一告警轮询后再解除应自动只发原队首一条：cmd=%v pending=%+v qlen=%d",
			autoCmd != nil, m.chat.pending, m.chat.queue.len())
	}
	if m.chat.input.Value() != "当前正在输入的新草稿" {
		t.Fatalf("自动派发不得覆盖当前新草稿：%q", m.chat.input.Value())
	}

	// 另测：等待期间若出现全新的阻塞告警（alert-2），必须立即重新暂停并作废原恢复意图。
	m2, f2, _, _ := newBudgetQueueTestModel(t, "failed", true)
	m2.chat.queue.open = true
	m2.handleChatQueueKey(tea.KeyPressMsg{Code: 'r', Text: "r"})
	newAlertDetail := samplePendingTaskDetail(m2.caps.InstanceID, "task-1", "alert-2", 8, true, []string{
		uiprotocol.TaskBudgetActionStop,
	}, "")
	m2.syncTaskBudgetFromDetail(newAlertDetail, m2.caps.InstanceID, "ws-1")
	if !m2.chat.queue.paused || m2.chat.queue.resumeIntent != nil || len(f2.sends) != 0 {
		t.Fatalf("新阻塞告警到来必须重新暂停队列并作废旧恢复意图：paused=%v intent=%v sends=%d",
			m2.chat.queue.paused, m2.chat.queue.resumeIntent != nil, len(f2.sends))
	}
}
