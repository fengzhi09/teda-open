package tui

import (
	"fmt"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// queueFake 是离线可控对话假后台：按每轮分别控制回复何时进入 idle，验证 FIFO 队列与并发边界。
type queueFake struct {
	sends      []uiprotocol.ChatSendArgs
	cancels    []uiprotocol.ChatCancelArgs
	closes     int
	gets       int
	entries    []uiprotocol.ChatEntry
	stage      string
	getStage   string
	getErr     string
	sendErr    string
	failOnText string
	convSeq    int
	quoteOnce  map[string]uiprotocol.BudgetQuote
	approved   map[string]bool
}

func newQueueFake() *queueFake {
	return &queueFake{
		stage:     "responding",
		getStage:  "responding",
		quoteOnce: map[string]uiprotocol.BudgetQuote{},
		approved:  map[string]bool{},
	}
}

func (f *queueFake) routes() map[string]route {
	return map[string]route{
		uiprotocol.FuncChatSend: func(args map[string]any, base uiprotocol.Base) any {
			req := uiprotocol.ChatSendArgs{
				ConversationRef:           asString(args["conversation_ref"]),
				AgentRef:                  asString(args["agent_ref"]),
				CommandID:                 asString(args["command_id"]),
				Text:                      asString(args["text"]),
				ExpectedBackendInstanceID: asString(args["expected_backend_instance_id"]),
				BudgetApproval:            asString(args["budget_approval"]),
			}
			f.sends = append(f.sends, req)
			if f.sendErr != "" {
				return &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: f.sendErr}
			}
			if q, ok := f.quoteOnce[req.Text]; ok && req.BudgetApproval == "" {
				q.NeedsConfirmation = true
				return uiprotocol.ChatOut{Base: base, Budget: &q}
			}
			if req.BudgetApproval != "" {
				f.approved[req.BudgetApproval] = true
			}
			ref := req.ConversationRef
			if ref == "" {
				f.convSeq++
				ref = fmt.Sprintf("conv-%d", f.convSeq)
			}
			f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "user", Text: req.Text})
			st := f.stage
			if st == "idle" {
				f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "assistant", Text: "回复：" + req.Text})
			}
			return uiprotocol.ChatOut{
				Base: base, ConversationRef: ref, AgentRef: req.AgentRef,
				Stage: st, LastCommandID: req.CommandID,
				Entries: append([]uiprotocol.ChatEntry(nil), f.entries...),
			}
		},
		uiprotocol.FuncChatGet: func(args map[string]any, base uiprotocol.Base) any {
			f.gets++
			if f.getErr != "" {
				return &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: f.getErr}
			}
			ref := asString(args["conversation_ref"])
			lastID := ""
			if len(f.sends) > 0 {
				lastID = f.sends[len(f.sends)-1].CommandID
			}
			if f.getStage == "failed" {
				return uiprotocol.ChatOut{
					Base: base, ConversationRef: ref, AgentRef: "mcode",
					Stage: "failed", LastCommandID: lastID, Error: "模型临时失败。",
					Entries: append([]uiprotocol.ChatEntry(nil), f.entries...),
				}
			}
			if f.getStage == "idle" && len(f.entries) > 0 && f.entries[len(f.entries)-1].Kind == "user" {
				last := f.entries[len(f.entries)-1]
				if f.failOnText != "" && last.Text == f.failOnText {
					return uiprotocol.ChatOut{
						Base: base, ConversationRef: ref, AgentRef: "mcode",
						Stage: "failed", LastCommandID: lastID, Error: "指定轮次失败。",
						Entries: append([]uiprotocol.ChatEntry(nil), f.entries...),
					}
				}
				f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "assistant", Text: "回复：" + last.Text})
			}
			return uiprotocol.ChatOut{
				Base: base, ConversationRef: ref, AgentRef: "mcode",
				Stage: f.getStage, LastCommandID: lastID,
				Entries: append([]uiprotocol.ChatEntry(nil), f.entries...),
			}
		},
		uiprotocol.FuncChatClose: func(args map[string]any, base uiprotocol.Base) any {
			f.closes++
			return uiprotocol.ChatCloseOut{Base: base, ConversationRef: asString(args["conversation_ref"]), Status: "closed"}
		},
		uiprotocol.FuncBudgetGet: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.BudgetOut{Base: base, Settings: referenceBudgetSettings()}
		},
		uiprotocol.FuncSourcesList: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.SourcesListOut{Base: base}
		},
	}
}

func newQueueModel(t *testing.T, f *queueFake) (*model, *fakeBackend) {
	t.Helper()
	client, fb := newBackend(t, f.routes())
	m := newChatModel(client, chatCaps())
	m.width, m.height = 80, 24
	return m, fb
}

func TestChatQueueBudgetApprovalPreservesSeparateDraftAndRestoresOnDecline(t *testing.T) {
	t.Run("队列项触发预算确认且保留另写草稿_取消放回队首", func(t *testing.T) {
		f := newQueueFake()
		f.quoteOnce["B需要预算"] = knownBudgetQuote()
		m, _ := newQueueModel(t, f)

		m.chat.input.SetValue("A")
		_, sendA := m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m, pollA := m.step(sendA)
		m.chat.input.SetValue("B需要预算")
		m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m.chat.input.SetValue("C后续项")
		m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m.chat.input.SetValue("等待期间另写草稿")

		f.getStage = "idle"
		m = runCmd(m, pollA)
		if m.chat.approval == nil || m.chat.approval.send.text != "B需要预算" {
			t.Fatalf("B 应进入原预算确认弹窗：approval=%+v", m.chat.approval)
		}
		if m.chat.input.Value() != "等待期间另写草稿" {
			t.Fatalf("预算确认不得覆盖另写草稿：input=%q", m.chat.input.Value())
		}
		if len(f.sends) != 2 || m.chat.queue.len() != 1 {
			t.Fatalf("C 不得绕过预算确认先发：sends=%d qlen=%d", len(f.sends), m.chat.queue.len())
		}

		// 按 Esc 取消预算：另写草稿保留，待发原稿 B 回到暂停队列首位（仍在 C 前）。
		m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEsc})
		if m.chat.approval != nil || m.chat.input.Value() != "等待期间另写草稿" || !m.chat.queue.paused ||
			m.chat.queue.len() != 2 || m.chat.queue.items[0].text != "B需要预算" || m.chat.queue.items[1].text != "C后续项" {
			t.Fatalf("取消后应保留另写草稿并把 B 放回队首：approval=%v input=%q paused=%v items=%+v",
				m.chat.approval != nil, m.chat.input.Value(), m.chat.queue.paused, m.chat.queue.items)
		}
	})

	t.Run("队列项触发预算_编辑器为空时取消退回原稿_确认Y后继续出队C", func(t *testing.T) {
		f := newQueueFake()
		f.quoteOnce["B需要预算"] = knownBudgetQuote()
		m, _ := newQueueModel(t, f)

		m.chat.input.SetValue("A")
		_, sendA := m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m, pollA := m.step(sendA)
		m.chat.input.SetValue("B需要预算")
		m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m.chat.input.SetValue("C后续项")
		m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})

		f.getStage = "idle"
		m = runCmd(m, pollA)
		if m.chat.approval == nil {
			t.Fatal("B 应触发预算确认")
		}
		// Esc 取消：编辑器本为空，退回待发原稿 B 到编辑器并暂停 C。
		m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEsc})
		if m.chat.input.Value() != "B需要预算" || !m.chat.queue.paused || m.chat.queue.len() != 1 {
			t.Fatalf("空编辑器取消预算应返回待发原稿 B 并暂停 C：input=%q paused=%v qlen=%d",
				m.chat.input.Value(), m.chat.queue.paused, m.chat.queue.len())
		}

		// 另测直接按 Y 确认 B 后继续派发 C，且另写草稿保持不变。
		f2 := newQueueFake()
		f2.quoteOnce["B需要预算"] = knownBudgetQuote()
		m2, _ := newQueueModel(t, f2)
		m2.chat.input.SetValue("A")
		_, s2 := m2.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m2, p2 := m2.step(s2)
		m2.chat.input.SetValue("B需要预算")
		m2.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m2.chat.input.SetValue("C后续项")
		m2.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m2.chat.input.SetValue("另写草稿D")
		f2.getStage = "idle"
		m2 = runCmd(m2, p2)
		if m2.chat.approval == nil {
			t.Fatal("B 应等待确认")
		}
		_, yCmd := m2.handleChatKey(tea.KeyPressMsg{Code: 'y', Text: "y"})
		m2 = runCmd(m2, yCmd)
		if m2.chat.input.Value() != "另写草稿D" || !f2.approved["approval-1"] || m2.chat.queue.len() != 0 {
			t.Fatalf("确认 B 后应发送 B 和 C 并保留另写草稿 D：input=%q approved=%v qlen=%d",
				m2.chat.input.Value(), f2.approved, m2.chat.queue.len())
		}
	})

	t.Run("直发等待报价期间另写草稿_取消后保留另写草稿且原稿可找回", func(t *testing.T) {
		f := newQueueFake()
		f.quoteOnce["直发原稿A"] = knownBudgetQuote()
		m, _ := newQueueModel(t, f)

		m.chat.input.SetValue("直发原稿A")
		_, sendA := m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if m.chat.input.Value() != "" {
			t.Fatalf("直发后应立即腾空编辑器，实际 %q", m.chat.input.Value())
		}
		// 报价回来前用户另写了草稿。
		m.chat.input.SetValue("等待报价时另写草稿")
		m = runCmd(m, sendA)
		if m.chat.approval == nil || m.chat.input.Value() != "等待报价时另写草稿" {
			t.Fatalf("报价弹窗不得覆盖另写草稿：approval=%v input=%q", m.chat.approval != nil, m.chat.input.Value())
		}
		// 按 N 取消预算：另写草稿保留，原稿 A 放回暂停队列首位，可撤回编辑。
		m.handleChatKey(tea.KeyPressMsg{Code: 'n', Text: "n"})
		if m.chat.approval != nil || m.chat.input.Value() != "等待报价时另写草稿" ||
			!m.chat.queue.paused || m.chat.queue.len() != 1 || m.chat.queue.items[0].text != "直发原稿A" {
			t.Fatalf("取消后两份内容都应保留：approval=%v input=%q paused=%v items=%+v",
				m.chat.approval != nil, m.chat.input.Value(), m.chat.queue.paused, m.chat.queue.items)
		}
	})
}

func newBudgetQueueTestModel(t *testing.T, stage string, withGoalRun bool) (*model, *queueFake, *fakeBackend, func(bool)) {
	t.Helper()
	f := newQueueFake()
	alertPending := true
	routes := f.routes()
	routes[uiprotocol.FuncTaskBudgetResolve] = func(args map[string]any, base uiprotocol.Base) any {
		alertPending = false
		return uiprotocol.TaskDetailOut{
			Base:     base,
			TaskID:   asString(args["task_id"]),
			Revision: 8,
			Stage:    "running",
			Budget:   &uiprotocol.TaskBudgetOut{ReferenceOnly: true, PolicyRevision: 2},
		}
	}
	routes[uiprotocol.FuncTaskBudgetCheck] = func(args map[string]any, base uiprotocol.Base) any {
		var pending *uiprotocol.TaskBudgetAlertOut
		if alertPending {
			pending = samplePendingTaskDetail(base.InstanceID, asString(args["task_id"]), "alert-1", 7, true, []string{
				uiprotocol.TaskBudgetActionContinue,
				uiprotocol.TaskBudgetActionStop,
			}, "").Budget.PendingAlert
		}
		return uiprotocol.TaskBudgetGetOut{
			Base:     base,
			TaskID:   asString(args["task_id"]),
			Revision: 8,
			Stage:    "running",
			Refs:     uiprotocol.TaskBudgetRefsOut{WorkspaceID: "ws-1", GoalID: asString(args["expected_goal_id"])},
			Budget: &uiprotocol.TaskBudgetOut{
				ReferenceOnly:  true,
				PolicyRevision: 2,
				PendingAlert:   pending,
			},
		}
	}
	caps := chatCaps()
	caps.Workspace = &uiprotocol.WorkspaceIdentityOut{WorkspaceID: "ws-1", Label: "工程一"}
	client, fb := newBackend(t, routes)
	m := newChatModel(client, caps)
	m.width, m.height = 100, 28
	m.chat.ref = "conv-q-1"
	m.chat.stage = stage
	if withGoalRun {
		m.chat.goal.run = &chatGoalRun{
			runGen:  1,
			convGen: m.chat.convGen,
			convRef: m.chat.ref,
			client:  client,
			caps:    caps,
			result: uiprotocol.GoalsStartOut{
				GoalID:    "goal-1",
				TaskID:    "task-1",
				Workspace: caps.Workspace,
			},
			task: samplePendingTaskDetail(caps.InstanceID, "task-1", "alert-1", 7, true, []string{
				uiprotocol.TaskBudgetActionContinue,
				uiprotocol.TaskBudgetActionStop,
			}, ""),
		}
	}
	// 通过真实入队入口追加两条消息，确保绑定完整。
	m.enqueueChat("第一条追问")
	m.enqueueChat("第二条追问")
	m.chat.input.SetValue("当前正在输入的新草稿")
	detail := samplePendingTaskDetail(caps.InstanceID, "task-1", "alert-1", 7, true, []string{
		uiprotocol.TaskBudgetActionContinue,
		uiprotocol.TaskBudgetActionStop,
	}, "")
	m.syncTaskBudgetFromDetail(detail, caps.InstanceID, "ws-1")
	return m, f, fb, func(v bool) { alertPending = v }
}
