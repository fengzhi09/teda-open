package uiprotocol

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// sortedKeys 返回 JSON 对象里按字典序排列的顶层字段名。
func sortedKeys(t *testing.T, raw []byte) string {
	t.Helper()
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return strings.Join(keys, ",")
}

// TestChatCancelRegisteredAndStrictDecode 固定 ui.chat.cancel 的登记与入参合同：snake_case、严格解码，
// 输出沿用 send/get 的 ChatOut。
func TestChatCancelRegisteredAndStrictDecode(t *testing.T) {
	if FuncChatCancel != "ui.chat.cancel" || !slices.Contains(SupportedFunctions, FuncChatCancel) || !slices.Contains(ChatFunctions, FuncChatCancel) {
		t.Fatalf("ui.chat.cancel 未登记：functions=%v chat=%v", SupportedFunctions, ChatFunctions)
	}
	raw, err := json.Marshal(ChatCancelArgs{ConversationRef: "chat-1", CommandID: "cmd-1", ExpectedBackendInstanceID: "inst-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sortedKeys(t, raw), "api_version,command_id,conversation_ref,expected_backend_instance_id,request_id"; got != want {
		t.Fatalf("ChatCancelArgs 的 JSON 字段：%s，应为 %s", got, want)
	}
	var args ChatCancelArgs
	if err := DecodeStrict(raw, &args); err != nil {
		t.Fatal(err)
	}
	if args.Version() != "" || args.ID() != "" || args.ConversationRef != "chat-1" || args.CommandID != "cmd-1" || args.ExpectedBackendInstanceID != "inst-1" {
		t.Fatalf("ChatCancelArgs 解码不符：%+v", args)
	}
	if err := DecodeStrict([]byte(`{"api_version":"1","request_id":"r1","conversation_ref":"chat-1","command_id":"cmd-1","expected_backend_instance_id":"inst-1"}`), &args); err != nil {
		t.Fatal(err)
	}
	if args.Version() != APIVersion || args.ID() != "r1" {
		t.Fatalf("公共字段解码不符：%+v", args)
	}
	for _, bad := range []string{
		// send 独有的字段与 camelCase 都不属于本函数的合同。
		`{"api_version":"1","request_id":"r1","conversation_ref":"chat-1","command_id":"cmd-1","expected_backend_instance_id":"inst-1","text":"hi"}`,
		`{"api_version":"1","request_id":"r1","conversation_ref":"chat-1","commandId":"cmd-1","expected_backend_instance_id":"inst-1"}`,
	} {
		var args ChatCancelArgs
		if err := DecodeStrict([]byte(bad), &args); err == nil {
			t.Fatalf("应拒绝与本函数合同不符的入参：%s", bad)
		}
	}

	outRaw, err := json.Marshal(ChatOut{ConversationRef: "chat-1", Stage: "cancelled", LastCommandID: "cmd-1",
		Entries: []ChatEntry{{Seq: 1, Kind: "status", Text: "本轮已取消"}}})
	if err != nil {
		t.Fatal(err)
	}
	keys := sortedKeys(t, outRaw)
	for _, want := range []string{"conversation_ref", "stage", "last_command_id", "entries"} {
		if !slices.Contains(strings.Split(keys, ","), want) {
			t.Fatalf("取消快照缺少 %s：%s", want, outRaw)
		}
	}
	if strings.Contains(keys, "error") || strings.Contains(keys, "budget") || strings.Contains(keys, "agent_ref") {
		t.Fatalf("取消快照不得带出 error、budget 或空 agent_ref：%s", outRaw)
	}
}

// TestChatAgentExecutionProfileCodexACPAndStrictRejection 验证仅显式映射 codex-acp -> codex，
// 保持 mcode/codex/pi 不变，且绝不扩大任意别名、大小写、空白或前缀变体（claude 永久拒绝）。
func TestChatAgentExecutionProfileCodexACPAndStrictRejection(t *testing.T) {
	allowed := []struct {
		in   string
		want string
	}{
		{in: ChatAgentRefMcode, want: "mcode"},
		{in: ChatAgentRefCodex, want: "codex"},
		{in: ChatAgentRefCodexACP, want: "codex"},
		{in: ChatAgentRefPi, want: "pi"},
	}
	for _, tc := range allowed {
		got, ok := ChatAgentExecutionProfile(tc.in)
		if !ok || got != tc.want {
			t.Fatalf("ChatAgentExecutionProfile(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}

	rejected := []string{
		"",
		" ",
		" codex-acp",
		"codex-acp ",
		"CODEX-ACP",
		"Codex-ACP",
		"codex_acp",
		"codex-cli",
		"codex-acp-2",
		"codex-acp.mjs",
		"mcode-acp",
		"claude",
		"claude-opus",
		"claude-acp",
		"claude-code",
		"default",
		"unknown",
		ChatAgentRefL3Model,
	}
	for _, bad := range rejected {
		if got, ok := ChatAgentExecutionProfile(bad); ok || got != "" {
			t.Fatalf("ChatAgentExecutionProfile(%q) 应严格拒绝，实际 = (%q, %v)", bad, got, ok)
		}
	}
}

// TestChatEntryDetailContract 固定独立详情的可选合同、snake_case 严格解码与无详情时省略字段。
func TestChatEntryDetailContract(t *testing.T) {
	plain, err := json.Marshal(ChatEntry{Seq: 1, Kind: "assistant", Text: "正文"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), `"detail"`) {
		t.Fatalf("无详情时必须省略 detail：%s", plain)
	}
	out := ChatOut{Entries: []ChatEntry{{Seq: 2, Kind: "detail", Text: "摘要", Detail: &ChatEntryDetail{
		Kind: ChatEntryDetailModel, Level: "warning", Title: "模型路由提示（未核实）",
		Summary: "摘要", Body: "完整核对信息", RequestedModel: "req", ServedModel: "srv",
		Boundary: &ChatBoundaryStatus{Level: "unverified_host_process", CLIToolBoundary: "unverified", ProtocolPermRejected: true, EmptyWorkDir: true},
	}}}}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ChatOut
	if err := DecodeStrict(raw, &decoded); err != nil {
		t.Fatalf("带详情的 ChatOut 严格解码失败：%v\n%s", err, raw)
	}
	detail := decoded.Entries[0].Detail
	if detail == nil || detail.Kind != ChatEntryDetailModel || detail.RequestedModel != "req" || detail.ServedModel != "srv" ||
		detail.Boundary == nil || !detail.Boundary.ProtocolPermRejected || !detail.Boundary.EmptyWorkDir {
		t.Fatalf("ChatEntryDetail 解码不符：%+v", detail)
	}
	if !strings.Contains(string(raw), `"requested_model":"req"`) || !strings.Contains(string(raw), `"os_sandbox_verified":false`) {
		t.Fatalf("详情字段应按 snake_case 输出：%s", raw)
	}
}
