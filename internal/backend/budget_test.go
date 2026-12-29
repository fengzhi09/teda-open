package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestChatBudgetConfirmationExpiryPolicyAndReplay(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "agent-started")
	logPath := filepath.Join(t.TempDir(), "agent.log")
	t.Setenv("FAKE_MCODE_MARKER", marker)
	t.Setenv("FAKE_MCODE_LOG", logPath)
	s := newChatServer(t)
	ctx := context.Background()
	settings := uiprotocol.BudgetSettings{
		Enabled: true, Model: "reference", Currency: "CNY", InputRate: 300000, OutputRate: 600000, Limit: 614,
	}
	settings = callOK[uiprotocol.BudgetOut](t, s.client, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: s.instance, Settings: settings,
	}).Settings

	send := uiprotocol.ChatSendArgs{AgentRef: "mcode", CommandID: "budget-1", Text: "中文", ExpectedBackendInstanceID: s.instance}
	status, rawQuote := postChatRevision(t, s.url, uiprotocol.UIRevisionCurrent, uiprotocol.FuncChatSend, `{"api_version":"1","request_id":"budget-raw","agent_ref":"mcode","command_id":"budget-raw","text":"raw","expected_backend_instance_id":"`+s.instance+`"}`, chatTestToken)
	if status != 200 || len(rawQuote) != 4 {
		t.Fatalf("待确认 JSON 只能含公共字段与 budget：status=%d out=%+v", status, rawQuote)
	}
	for _, key := range []string{"api_version", "request_id", "instance_id", "budget"} {
		if _, ok := rawQuote[key]; !ok {
			t.Fatalf("待确认响应缺少 %s：%+v", key, rawQuote)
		}
	}
	quoted := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, send)
	if quoted.Budget == nil || !quoted.Budget.NeedsConfirmation || !quoted.Budget.Known || quoted.Budget.ApprovalID == "" {
		t.Fatalf("已知价格且高于阈值时必须确认：%+v", quoted.Budget)
	}
	if quoted.Budget.Amount != 615 || quoted.Budget.InputTokens != 2 || quoted.Budget.OutputTokens != 1024 {
		t.Fatalf("参考报价不符：%+v", quoted.Budget)
	}
	if quoted.InstanceID != s.instance || quoted.RequestID == "" || quoted.ConversationRef != "" {
		t.Fatalf("待确认响应只能含公共字段与报价：%+v", quoted)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("报价不得启动 Agent：%v", err)
	}

	approved := send
	approved.APIVersion = uiprotocol.APIVersion
	approved.BudgetApproval = quoted.Budget.ApprovalID
	wrong := approved
	wrong.Text = "改参"
	if err := s.client.Call(ctx, uiprotocol.FuncChatSend, wrong, new(uiprotocol.ChatOut)); !budgetErrorCode(err, uiprotocol.CodeConflict) {
		t.Fatalf("变参确认应报 Conflict：%v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, prob := s.service.chatSend(canceled, approved); prob == nil || prob.Code != uiprotocol.CodeCanceled {
		t.Fatalf("取消确认应返回 Canceled：%+v", prob)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("取消确认不得启动 Agent：%v", err)
	}

	const replays = 8
	results := make(chan uiprotocol.ChatOut, replays)
	errs := make(chan error, replays)
	for i := 0; i < replays; i++ {
		go func() {
			var out uiprotocol.ChatOut
			errs <- s.client.Call(ctx, uiprotocol.FuncChatSend, approved, &out)
			results <- out
		}()
	}
	var first uiprotocol.ChatOut
	for i := 0; i < replays; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("并发确认失败：%v", err)
		}
		out := <-results
		if out.Budget != nil || out.ConversationRef == "" || out.LastCommandID != send.CommandID {
			t.Fatalf("确认成功响应不符：%+v", out)
		}
		if first.ConversationRef == "" {
			first = out
		} else if out.ConversationRef != first.ConversationRef {
			t.Fatalf("确认重放应返回同一会话：%s != %s", out.ConversationRef, first.ConversationRef)
		}
	}
	waitChatStage(t, s.client, first.ConversationRef)
	if count := countPromptEvents(logPath); count != 1 {
		t.Fatalf("并发确认与重放只能发送一轮，实际 %d", count)
	}

	second := send
	second.CommandID = "budget-2"
	second.BudgetApproval = ""
	quoted2 := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, second)
	if quoted2.Budget == nil {
		t.Fatal("第二轮仍应返回报价")
	}
	s.service.budget.mu.Lock()
	s.service.budget.now = func() time.Time { return time.Now().Add(6 * time.Minute) }
	s.service.budget.mu.Unlock()
	approved2 := second
	approved2.BudgetApproval = quoted2.Budget.ApprovalID
	if err := s.client.Call(ctx, uiprotocol.FuncChatSend, approved2, new(uiprotocol.ChatOut)); !budgetErrorCode(err, uiprotocol.CodeConflict) {
		t.Fatalf("过期确认号应报 Conflict：%v", err)
	}
	if count := countPromptEvents(logPath); count != 1 {
		t.Fatalf("过期确认不得新增模型轮次，实际 %d", count)
	}

	third := send
	third.CommandID = "budget-3"
	quoted3 := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, third)
	disabled := settings
	disabled.Enabled = false
	disabled.Revision = callOK[uiprotocol.BudgetOut](t, s.client, uiprotocol.FuncBudgetGet, uiprotocol.BudgetGetArgs{}).Settings.Revision
	callOK[uiprotocol.BudgetOut](t, s.client, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: s.instance, Settings: disabled,
	})
	approved3 := third
	approved3.BudgetApproval = quoted3.Budget.ApprovalID
	if err := s.client.Call(ctx, uiprotocol.FuncChatSend, approved3, new(uiprotocol.ChatOut)); !budgetErrorCode(err, uiprotocol.CodeRevisionMismatch) {
		t.Fatalf("设置变化后旧确认号应报 RevisionMismatch：%v", err)
	}
	if count := countPromptEvents(logPath); count != 1 {
		t.Fatalf("设置变化后的旧确认不得新增模型轮次，实际 %d", count)
	}
	direct := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, third)
	if direct.Budget != nil || direct.ConversationRef == "" {
		t.Fatalf("关闭预算后应恢复直接发送：%+v", direct)
	}
}

func TestChatBudgetUnknownPriceAndAutoSmall(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "agent.log")
	t.Setenv("FAKE_MCODE_LOG", logPath)
	s := newChatServer(t)
	unknown := uiprotocol.BudgetSettings{Enabled: true, AutoSmall: true, Currency: "USD"}
	unknown = callOK[uiprotocol.BudgetOut](t, s.client, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: s.instance, Settings: unknown,
	}).Settings
	send := uiprotocol.ChatSendArgs{AgentRef: "mcode", CommandID: "unknown-1", Text: "hello", ExpectedBackendInstanceID: s.instance}
	quoted := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, send)
	if quoted.Budget == nil || quoted.Budget.Known || !quoted.Budget.NeedsConfirmation || quoted.Budget.Amount != 0 {
		t.Fatalf("缺价必须显示未知并确认：%+v", quoted.Budget)
	}
	send.BudgetApproval = quoted.Budget.ApprovalID
	done := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, send)
	if done.Budget != nil || done.ConversationRef == "" {
		t.Fatalf("未知价格确认后应正常发送：%+v", done)
	}

	known := unknown
	known.AutoSmall = true
	known.Model = "reference"
	known.Currency = "CNY"
	known.InputRate = 300000
	known.OutputRate = 600000
	known.Limit = 615
	known = callOK[uiprotocol.BudgetOut](t, s.client, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: s.instance, Settings: known,
	}).Settings
	small := uiprotocol.ChatSendArgs{AgentRef: "mcode", CommandID: "small-1", Text: "中文", ExpectedBackendInstanceID: s.instance}
	direct := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, small)
	if direct.Budget != nil || direct.ConversationRef == "" {
		t.Fatalf("等于阈值应直接发送：%+v", direct)
	}
	large := small
	large.CommandID = "large-1"
	large.Text = "中文字"
	quotedLarge := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, large)
	if quotedLarge.Budget == nil || !quotedLarge.Budget.NeedsConfirmation || quotedLarge.Budget.Amount != 616 {
		t.Fatalf("高于阈值必须确认：%+v", quotedLarge.Budget)
	}
}

func budgetErrorCode(err error, code string) bool {
	var uiErr *uiclient.Error
	return errors.As(err, &uiErr) && uiErr.Code == code
}

func countPromptEvents(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), " prompt ")
}

func waitChatStage(t *testing.T, client *uiclient.Client, ref string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out := callOK[uiprotocol.ChatOut](t, client, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{ConversationRef: ref})
		if out.Stage == "idle" || out.Stage == "failed" {
			if out.Stage != "idle" || out.Error != "" {
				t.Fatalf("聊天未正常结束：%+v", out)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("等待聊天结束超时")
}
