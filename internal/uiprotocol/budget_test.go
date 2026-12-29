package uiprotocol

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestBudgetFunctionsAndDTOContract(t *testing.T) {
	for _, name := range []string{FuncBudgetGet, FuncBudgetSet} {
		if !slices.Contains(SupportedFunctions, name) {
			t.Fatalf("SupportedFunctions 缺少 %s", name)
		}
	}

	settings := BudgetSettings{
		Enabled: true, AutoSmall: true, Model: "reference-model", Currency: "CNY",
		InputRate: 300000, OutputRate: 600000, Limit: 1000000, OutputTokens: 1024, Revision: 7,
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{
		"enabled", "auto_small", "model", "currency", "input_rate", "output_rate",
		"limit", "output_tokens", "revision",
	}
	if len(fields) != len(wantKeys) {
		t.Fatalf("BudgetSettings 字段集合不符：%s", raw)
	}
	for _, key := range wantKeys {
		if _, ok := fields[key]; !ok {
			t.Fatalf("BudgetSettings 缺少 %s：%s", key, raw)
		}
	}

	var decoded BudgetSettings
	if err := DecodeStrict(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded != settings {
		t.Fatalf("BudgetSettings 往返不符： %+v", decoded)
	}

	sendRaw, err := json.Marshal(ChatSendArgs{CommandID: "cmd-1", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	var sendFields map[string]json.RawMessage
	if err := json.Unmarshal(sendRaw, &sendFields); err != nil {
		t.Fatal(err)
	}
	if _, ok := sendFields["budget_approval"]; ok {
		t.Fatalf("空 budget_approval 应省略：%s", sendRaw)
	}
	var send ChatSendArgs
	if err := DecodeStrict([]byte(`{"api_version":"1","request_id":"r1","budget_approval":"approval-1"}`), &send); err != nil {
		t.Fatal(err)
	}
	if send.BudgetApproval != "approval-1" {
		t.Fatalf("budget_approval 解码不符：%+v", send)
	}

	chatRaw, err := json.Marshal(ChatOut{})
	if err != nil {
		t.Fatal(err)
	}
	var chatFields map[string]json.RawMessage
	if err := json.Unmarshal(chatRaw, &chatFields); err != nil {
		t.Fatal(err)
	}
	if _, ok := chatFields["budget"]; ok {
		t.Fatalf("空 budget 应省略：%s", chatRaw)
	}
	for _, key := range []string{"conversation_ref", "agent_ref", "stage", "last_command_id", "entries"} {
		if _, ok := chatFields[key]; ok {
			t.Fatalf("空 %s 应省略：%s", key, chatRaw)
		}
	}
	quoteRaw, err := json.Marshal(BudgetQuote{
		Model: "reference-model", Currency: "CNY", Reason: "missing_price", ApprovalID: "approval-1",
		InputTokens: 2, OutputTokens: 1024, Amount: 0, Limit: 1000000, Known: false, NeedsConfirmation: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var quoteFields map[string]json.RawMessage
	if err := json.Unmarshal(quoteRaw, &quoteFields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"model", "currency", "reason", "approval_id", "input_tokens", "output_tokens",
		"amount", "limit", "known", "needs_confirmation",
	} {
		if _, ok := quoteFields[key]; !ok {
			t.Fatalf("BudgetQuote 缺少 %s：%s", key, quoteRaw)
		}
	}

	out := BudgetOut{Settings: settings}
	outRaw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var outFields map[string]json.RawMessage
	if err := json.Unmarshal(outRaw, &outFields); err != nil {
		t.Fatal(err)
	}
	if _, ok := outFields["settings"]; !ok {
		t.Fatalf("BudgetOut 缺少 settings：%s", outRaw)
	}
}
