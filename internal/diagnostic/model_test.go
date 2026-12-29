package diagnostic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type captured struct {
	body   string
	called bool
}

func serveModel(t *testing.T, reply string, status int) (*captured, func()) {
	t.Helper()
	cap := &captured{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		cap.body = string(data)
		cap.called = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = w.Write([]byte("{\"error\":{\"message\":\"boom\"}}"))
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": reply}}},
		})
		_, _ = w.Write(payload)
	}))
	t.Setenv("TEDA_MODEL_BASE_URL", srv.URL)
	t.Setenv("TEDA_MODEL_NAME", "local-mock")
	t.Setenv("TEDA_MODEL_API_KEY", "local-mock-key")
	return cap, srv.Close
}

func TestModelRejectsBadReplies(t *testing.T) {
	snap := openDemo(t)
	cases := map[string]string{
		"引用未发送的行":     "{\"findings\":[{\"level\":\"inference\",\"title\":\"t\",\"detail\":\"d\",\"lines\":[999]}]}",
		"非 inference": "{\"findings\":[{\"level\":\"fact\",\"title\":\"t\",\"detail\":\"d\",\"lines\":[8]}]}",
		"未知字段":        "{\"findings\":[{\"level\":\"inference\",\"title\":\"t\",\"detail\":\"d\",\"lines\":[8],\"extra\":1}]}",
		"多余 JSON":     "{\"findings\":[{\"level\":\"inference\",\"title\":\"t\",\"detail\":\"d\",\"lines\":[8]}]}{\"x\":1}",
		"多余闭括号":       "{\"findings\":[{\"level\":\"inference\",\"title\":\"t\",\"detail\":\"d\",\"lines\":[8]}]}}",
		"空引用":         "{\"findings\":[{\"level\":\"inference\",\"title\":\"t\",\"detail\":\"d\",\"lines\":[]}]}",
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			_, closeFn := serveModel(t, reply, http.StatusOK)
			defer closeFn()
			if _, err := AnalyzeModel(context.Background(), snap, 0); err == nil {
				t.Fatalf("%s 应被拒绝", name)
			}
		})
	}
}

func TestModelAcceptsValidReplyAndScrubsOutput(t *testing.T) {
	reply := "{\"findings\":[{\"level\":\"inference\",\"title\":\"ok \\u001b[31m\",\"detail\":\"d\",\"lines\":[8]}]}"
	cap, closeFn := serveModel(t, reply, http.StatusOK)
	defer closeFn()
	rep, err := AnalyzeModel(context.Background(), openDemo(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Level != Inference {
		t.Fatalf("应得到一条推断结论：%+v", rep.Findings)
	}
	if strings.Contains(rep.Findings[0].Title, "\x1b") {
		t.Fatalf("模型输出应清洗后再显示：%q", rep.Findings[0].Title)
	}
	if !cap.called || !strings.Contains(cap.body, "[行 8]") {
		t.Fatalf("请求应包含实际发送的摘录：%s", cap.body)
	}
}

func TestModelRequestCarriesNoCanary(t *testing.T) {
	const canary = "CANARY-8f3a-do-not-leak"
	args, _ := json.Marshal(map[string]any{"command": []string{"curl"}, "api_key": canary})
	out, _ := json.Marshal(map[string]any{"exit_code": 1, "output": "Authorization: Bearer " + canary})
	call, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call", "name": "shell", "call_id": "c1", "arguments": string(args)}})
	result, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call_output", "call_id": "c1", "output": string(out)}})
	path := filepath.Join(t.TempDir(), "canary.jsonl")
	if err := os.WriteFile(path, []byte(string(call)+"\n"+string(result)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cap, closeFn := serveModel(t, "{\"findings\":[{\"level\":\"inference\",\"title\":\"t\",\"detail\":\"d\",\"lines\":[1]}]}", http.StatusOK)
	defer closeFn()
	if _, err := AnalyzeModel(context.Background(), openFile(t, path), 0); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cap.body, canary) {
		t.Fatalf("模型请求泄露了合成凭据：%s", cap.body)
	}
}

func TestModelRejectsNonOKStatus(t *testing.T) {
	_, closeFn := serveModel(t, "", http.StatusInternalServerError)
	defer closeFn()
	if _, err := AnalyzeModel(context.Background(), openDemo(t), 0); err == nil {
		t.Fatal("非 200 响应应报错")
	}
}

func TestHeadlessNonEvidenceNeverSendsRequest(t *testing.T) {
	for name, line := range map[string]string{
		"用户输入": `{"type":"event_msg","payload":{"type":"user_message","message":"synthetic"}}`,
		"推理记录": `{"type":"response_item","payload":{"type":"reasoning","summary":[{"text":"synthetic"}]}}`,
		"未知记录": `{"type":"future_record","payload":{"message":"synthetic"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			snap := openFile(t, writeLog(t, line+"\n"))
			cap, closeFn := serveModel(t, `{"findings":[]}`, http.StatusOK)
			defer closeFn()
			if refs := SemanticRefs(snap, 0); len(refs) != 0 {
				t.Fatalf("缺头记录不应变成可发送证据：%+v", refs)
			}
			if _, err := AnalyzeModel(context.Background(), snap, 0); err == nil {
				t.Fatal("没有可发送证据应报错")
			}
			if cap.called {
				t.Fatal("缺头缺口不能触发无效的模型请求")
			}
		})
	}
}
