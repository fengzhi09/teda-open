package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// workFake 模拟后台自动模式：第一次方案回复在 idle 快照里带 WorkOfferID；
// 带该编号的直接确认才进入执行（responding，随后 idle），普通请求不带编号。
type workFake struct {
	sends         []uiprotocol.ChatSendArgs
	gets          int
	entries       []uiprotocol.ChatEntry
	stage         string
	getStage      string
	getError      string
	offer         string
	offerUsed     string
	execText      string
	sendErr       string
	sendBudget    *uiprotocol.BudgetQuote
	cancelErr     string
	cancelStage   string
	lastCmdID     string
	recordEntries bool
}

func (f *workFake) routes() map[string]route {
	return map[string]route{
		uiprotocol.FuncChatSend: func(args map[string]any, base uiprotocol.Base) any {
			req := uiprotocol.ChatSendArgs{
				ConversationRef:           asString(args["conversation_ref"]),
				AgentRef:                  asString(args["agent_ref"]),
				CommandID:                 asString(args["command_id"]),
				Text:                      asString(args["text"]),
				WorkOfferID:               asString(args["work_offer_id"]),
				BudgetApproval:            asString(args["budget_approval"]),
				ExpectedBackendInstanceID: asString(args["expected_backend_instance_id"]),
			}
			f.sends = append(f.sends, req)
			if f.sendErr != "" {
				return &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: f.sendErr}
			}
			if f.sendBudget != nil && req.BudgetApproval == "" {
				quote := *f.sendBudget
				quote.NeedsConfirmation = true
				return uiprotocol.ChatOut{Base: base, Budget: &quote}
			}
			if f.recordEntries {
				f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "user", Text: req.Text})
				f.lastCmdID = req.CommandID
			}
			if f.stage == "" {
				f.stage = "idle"
			}
			return uiprotocol.ChatOut{Base: base, ConversationRef: "conv-1", AgentRef: req.AgentRef,
				Stage: f.stage, LastCommandID: req.CommandID, WorkOfferID: f.offer,
				Entries: append([]uiprotocol.ChatEntry(nil), f.entries...)}
		},
		uiprotocol.FuncChatGet: func(args map[string]any, base uiprotocol.Base) any {
			f.gets++
			st := f.getStage
			if st == "" {
				st = "idle"
			}
			out := uiprotocol.ChatOut{Base: base, ConversationRef: "conv-1", AgentRef: "mcode",
				Stage: st, LastCommandID: f.lastCmdID, Error: f.getError, WorkOfferID: f.offer,
				Entries: append([]uiprotocol.ChatEntry(nil), f.entries...)}
			if st == "idle" && f.recordEntries && len(f.entries) > 0 && f.entries[len(f.entries)-1].Kind == "user" {
				last := f.entries[len(f.entries)-1]
				f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "assistant", Text: "回复：" + last.Text})
				out.Entries = append([]uiprotocol.ChatEntry(nil), f.entries...)
			}
			return out
		},
		uiprotocol.FuncChatCancel: func(args map[string]any, base uiprotocol.Base) any {
			if f.cancelErr != "" {
				return &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: f.cancelErr}
			}
			st := f.cancelStage
			if st == "" {
				st = "cancelled"
			}
			return uiprotocol.ChatOut{Base: base, ConversationRef: "conv-1", AgentRef: "mcode",
				Stage: st, LastCommandID: f.lastCmdID, Entries: append([]uiprotocol.ChatEntry(nil), f.entries...)}
		},
		uiprotocol.FuncBudgetGet: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.BudgetOut{Base: base, Settings: referenceBudgetSettings()}
		},
		uiprotocol.FuncChatClose: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.ChatCloseOut{Base: base, ConversationRef: asString(args["conversation_ref"]), Status: "closed"}
		},
		uiprotocol.FuncSourcesList: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.SourcesListOut{Base: base}
		},
	}
}

func newWorkTestModel(t *testing.T) (*model, *fakeBackend, *workFake) {
	t.Helper()
	f := &workFake{stage: "responding", offer: "offer-1"}
	client, fb := newBackend(t, f.routes())
	m := newChatModel(client, chatCaps())
	m.width, m.height = 100, 30
	return m, fb, f
}

// TestChatWorkOfferUndeliveredAndBudgetRetryUnchanged 验证未送达错误与预算报价确认重试不受影响，
// 但报价确认后已被后台受理的开工提议若失败，同样不再放回输入框。
func TestChatWorkOfferUndeliveredAndBudgetRetryUnchanged(t *testing.T) {
	t.Run("undelivered_send_error_restores_and_reuses_command_id", func(t *testing.T) {
		m, _, f := newWorkTestModel(t)
		f.recordEntries = true
		f.sendErr = "后台连接中断"
		m.chat.ref = "conv-1"
		m.chat.stage = "idle"
		m.chat.workOfferID = "offer-4"

		m.chat.input.SetValue("全部授权")
		_, cmd := m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = runCmd(m, cmd)

		if m.chat.input.Value() != "全部授权" {
			t.Fatalf("未送达错误应保留原输入以供重试，实际 %q", m.chat.input.Value())
		}
		if m.chat.retry == nil || len(f.sends) != 1 {
			t.Fatalf("应保留 retry 状态：retry=%v sends=%d", m.chat.retry != nil, len(f.sends))
		}

		// 网络恢复后重新按 Enter，复用原 CommandID 与 WorkOfferID。
		f.sendErr = ""
		f.stage = "idle"
		f.offer = ""
		_, retryCmd := m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = runCmd(m, retryCmd)
		if len(f.sends) != 2 || f.sends[1].CommandID != f.sends[0].CommandID || f.sends[1].WorkOfferID != "offer-4" {
			t.Fatalf("未送达重试应复用 CommandID 与 WorkOfferID：%+v", f.sends)
		}
	})

	t.Run("budget_quote_retry_works_and_accepted_failure_does_not_refill", func(t *testing.T) {
		m, _, f := newWorkTestModel(t)
		f.recordEntries = true
		quote := knownBudgetQuote()
		f.sendBudget = &quote
		f.stage = "responding"
		f.getStage = "failed"
		f.getError = "授权后执行超时。"
		m.chat.ref = "conv-1"
		m.chat.stage = "idle"
		m.chat.workOfferID = "offer-5"

		m.chat.input.SetValue("全部授权")
		_, cmd := m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = runCmd(m, cmd)
		if m.chat.approval == nil || m.chat.input.Value() != "全部授权" {
			t.Fatalf("收到报价后应进入确认弹窗并暂回输入框：approval=%v input=%q", m.chat.approval != nil, m.chat.input.Value())
		}

		// 按 y 确认报价后携带原 WorkOfferID 真正提交；后台受理后失败，不再放回输入框。
		_, approveCmd := m.handleChatKey(tea.KeyPressMsg{Code: 'y', Text: "y"})
		if approveCmd == nil {
			t.Fatal("确认报价应发起真正发送")
		}
		m = runCmd(m, approveCmd)
		if len(f.sends) != 2 || f.sends[1].WorkOfferID != "offer-5" || f.sends[1].BudgetApproval != "approval-1" {
			t.Fatalf("确认报价后应携带 WorkOfferID 与审批号发送：%+v", f.sends)
		}
		if m.chat.input.Value() != "" {
			t.Fatalf("报价确认并已受理的开工回复失败后不得放回输入框，实际 %q", m.chat.input.Value())
		}
		if !strings.Contains(m.chatStatus(), "未放回输入框") {
			t.Fatalf("提示应说明未放回输入框，实际 %q", m.chatStatus())
		}
	})
}
