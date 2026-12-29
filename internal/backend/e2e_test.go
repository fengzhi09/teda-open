package backend_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/backend"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
)

const token = "0123456789abcdef"

type harness struct {
	t      *testing.T
	svc    *backend.Service
	server *httptest.Server
	ws     string
}

// sessionStub 是一个不提供任何会话的合成来源，用来覆盖来源不可用状态。
type sessionStub struct{}

func (sessionStub) Name() string { return "stub" }
func (sessionStub) Note() string { return "合成来源" }
func (sessionStub) List(context.Context, string) ([]sessioncatalog.Entry, error) {
	return nil, fmt.Errorf("合成来源不可用")
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ws := t.TempDir()
	sessionPath := filepath.Join(ws, "synthetic.jsonl")
	lines := []string{
		"{\"type\":\"session_meta\",\"payload\":{\"id\":\"s-1\",\"cwd\":\"/tmp\"}}",
		"{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call\",\"name\":\"shell\",\"call_id\":\"c-1\",\"arguments\":\"echo hi\"}}",
		"{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call_output\",\"call_id\":\"c-1\",\"output\":\"Process exited with code 0\"}}",
	}
	if err := os.WriteFile(sessionPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "note.txt"), []byte("hello\nworld\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), bytes.Repeat([]byte("0123456789\n"), 40000), 0o600); err != nil {
		t.Fatal(err)
	}
	skillRoot := filepath.Join(t.TempDir(), "skills")
	skillDir := filepath.Join(skillRoot, "demo")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc, err := backend.New(backend.Config{
		Workspace:  ws,
		AllowFiles: []string{sessionPath},
		SkillRoots: []string{skillRoot},
		Token:      token,
		Providers:  []sessioncatalog.Provider{sessionStub{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(func() {
		server.Close()
		svc.Close()
	})
	return &harness{t: t, svc: svc, server: server, ws: ws}
}

func (h *harness) post(body string, headers map[string]string) (int, map[string]any) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.server.URL+"/api/func_routes", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		h.t.Fatal(err)
	}
	return resp.StatusCode, out
}

func (h *harness) call(funcName string, args map[string]any) (int, map[string]any) {
	h.t.Helper()
	args["api_version"] = uiprotocol.APIVersion
	if _, ok := args["request_id"]; !ok {
		args["request_id"] = "r-1"
	}
	raw, err := json.Marshal(map[string]any{"func_name": funcName, "func_auth": token, "func_args": args})
	if err != nil {
		h.t.Fatal(err)
	}
	return h.post(string(raw), nil)
}

func env(funcName, args string) string {
	return "{\"func_name\":\"" + funcName + "\",\"func_auth\":\"" + token + "\",\"func_args\":" + args + "}"
}

func TestEnvelopeAndAuth(t *testing.T) {
	h := newHarness(t)
	if status, _ := h.post("{\"func_name\":\"ui.capabilities.get\",\"func_auth\":\"wrong-token-1234\",\"func_args\":{\"api_version\":\"1\",\"request_id\":\"r\"}}", nil); status != http.StatusUnauthorized {
		t.Fatalf("错误 token 应返回 401，实际 %d", status)
	}
	ok := env("ui.capabilities.get", "{\"api_version\":\"1\",\"request_id\":\"r\"}")
	cases := []struct {
		name string
		body string
		want int
	}{
		{"未知封套字段", ok[:len(ok)-1] + ",\"extra\":1}", 400},
		{"尾随 JSON", ok + "{}", 400},
		{"未知函数", env("ui.nope.get", "{\"api_version\":\"1\",\"request_id\":\"r\"}"), 400},
		{"未知版本", env("ui.capabilities.get", "{\"api_version\":\"2\",\"request_id\":\"r\"}"), 400},
		{"未知入参字段", env("ui.capabilities.get", "{\"api_version\":\"1\",\"request_id\":\"r\",\"scope\":\"root\"}"), 400},
		{"能力未接入", env("ui.knowledge.search", "{\"api_version\":\"1\",\"request_id\":\"r\"}"), 403},
	}
	for _, tc := range cases {
		if status, _ := h.post(tc.body, nil); status != tc.want {
			t.Errorf("%s：期望 %d，实际 %d", tc.name, tc.want, status)
		}
	}
	if status, _ := h.post(ok, map[string]string{"Origin": "http://evil.example"}); status != http.StatusForbidden {
		t.Errorf("带 Origin 的请求应被拒绝，实际 %d", status)
	}
}

func TestCapabilitiesAndSources(t *testing.T) {
	h := newHarness(t)
	status, out := h.call(uiprotocol.FuncCapabilitiesGet, map[string]any{})
	if status != 200 || out["instance_id"] == "" || out["api_version"] != "1" {
		t.Fatalf("capabilities 输出不完整：%v", out)
	}
	if refs, _ := out["initial_source_refs"].([]any); len(refs) != 1 {
		t.Fatalf("应有一个启动授权来源：%v", out["initial_source_refs"])
	}
	if strings.Contains(fmt.Sprint(out), h.ws) {
		t.Fatalf("输出不得包含绝对路径")
	}
	_, sessions := h.call(uiprotocol.FuncSourcesList, map[string]any{"resource": "session"})
	if items, _ := sessions["items"].([]any); len(items) != 1 {
		t.Fatalf("应列出启动授权的会话来源：%v", sessions)
	}
	providers, _ := sessions["providers"].([]any)
	if len(providers) != 1 || providers[0].(map[string]any)["status"] != "unavailable" {
		t.Fatalf("合成来源不可用状态应被保留：%v", sessions["providers"])
	}
	_, files := h.call(uiprotocol.FuncSourcesList, map[string]any{"resource": "file", "query": "note"})
	if items, _ := files["items"].([]any); len(items) != 1 {
		t.Fatalf("应按 query 找到一个文件：%v", files)
	}
	_, skills := h.call(uiprotocol.FuncSourcesList, map[string]any{"resource": "skill"})
	if items, _ := skills["items"].([]any); len(items) != 1 {
		t.Fatalf("应列出一个技能：%v", skills)
	}
}

func TestContentViewAndBudget(t *testing.T) {
	h := newHarness(t)
	_, files := h.call(uiprotocol.FuncSourcesList, map[string]any{"resource": "file", "query": "big"})
	ref := files["items"].([]any)[0].(map[string]any)["source_ref"].(string)
	status, view := h.call(uiprotocol.FuncContentView, map[string]any{"source_ref": ref})
	if status != 200 || view["partial"] != true {
		t.Fatalf("超上限文件应标记 partial：%v", view["partial"])
	}
	if strings.Contains(fmt.Sprint(view), h.ws) {
		t.Fatalf("输出不得包含绝对路径")
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(h.ws, "escape.txt")); err == nil {
		_, listed := h.call(uiprotocol.FuncSourcesList, map[string]any{"resource": "file", "query": "escape"})
		if items, _ := listed["items"].([]any); len(items) != 0 {
			t.Fatalf("符号链接不应被登记为来源")
		}
	}
	_, sessions := h.call(uiprotocol.FuncSourcesList, map[string]any{"resource": "session"})
	sourceRef := sessions["items"].([]any)[0].(map[string]any)["source_ref"].(string)
	for i := 0; i < 2; i++ {
		if status, out := h.call(uiprotocol.FuncSessionOpen, map[string]any{"source_ref": sourceRef}); status != 200 {
			t.Fatalf("第 %d 次打开失败：%v", i+1, out)
		}
	}
	if status, out := h.call(uiprotocol.FuncSessionOpen, map[string]any{"source_ref": sourceRef}); status != 422 {
		t.Fatalf("第三份快照应被预算拒绝，实际 %d %v", status, out)
	}
}

func TestCancelDoesNotRegister(t *testing.T) {
	h := newHarness(t)
	_, sessions := h.call(uiprotocol.FuncSourcesList, map[string]any{"resource": "session"})
	sourceRef := sessions["items"].([]any)[0].(map[string]any)["source_ref"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	args, _ := json.Marshal(map[string]any{"api_version": "1", "request_id": "r-cancel", "source_ref": sourceRef})
	raw, prob, _ := h.svc.Dispatch(ctx, uiprotocol.Request{
		FuncName: uiprotocol.FuncSessionOpen,
		FuncAuth: token,
		FuncArgs: args,
	})
	if raw != nil || prob == nil || prob.Code != uiprotocol.CodeCanceled {
		t.Fatalf("取消应返回 Canceled，实际 %v", prob)
	}
	if status, out := h.call(uiprotocol.FuncSessionOpen, map[string]any{"source_ref": sourceRef}); status != 200 {
		t.Fatalf("取消后仍应能正常打开：%v", out)
	}
	if h.svc.OpenHandles() != 1 {
		t.Fatalf("受信句柄数不应变化")
	}
}
