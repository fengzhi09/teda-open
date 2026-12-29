package sessioncatalog

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// scriptedApp 按收到的请求回放预置的行，测试只关心本端发出的内容与帧校验。
type scriptedApp struct {
	lines   chan []byte
	mu      sync.Mutex
	sent    []map[string]any
	handler func(req map[string]any) []string
	closed  bool
}

func newScriptedApp(handler func(req map[string]any) []string) *scriptedApp {
	return &scriptedApp{lines: make(chan []byte, 64), handler: handler}
}

func (s *scriptedApp) Send(line []byte) error {
	var req map[string]any
	if err := json.Unmarshal(line, &req); err != nil {
		return err
	}
	s.mu.Lock()
	s.sent = append(s.sent, req)
	s.mu.Unlock()
	if _, hasID := req["id"]; !hasID {
		return nil
	}
	go func() {
		for _, out := range s.handler(req) {
			s.lines <- []byte(out)
		}
	}()
	return nil
}

func (s *scriptedApp) Lines() <-chan []byte { return s.lines }

func (s *scriptedApp) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *scriptedApp) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.sent))
	for _, req := range s.sent {
		out = append(out, fmt.Sprint(req["method"]))
	}
	return out
}

func (s *scriptedApp) urls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, req := range s.sent {
		params, _ := req["params"].(map[string]any)
		frame, _ := params["frame"].(map[string]any)
		if url, ok := frame["url"].(string); ok {
			out = append(out, url)
		}
	}
	return out
}

func initResult(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":1,"capabilities":{"desktopService":{"transportProtocolVersion":2}}}}`, id)
}

func acceptedLine(id int, requestID string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"accepted":true,"requestId":%q}}`, id, requestID)
}

func frameLine(requestID, typ string, seq, status int, chunk []byte) string {
	payload := ""
	if chunk != nil {
		payload = fmt.Sprintf(`,"payload":{"encoding":"base64","data":%q}`, base64.StdEncoding.EncodeToString(chunk))
	}
	statusPart := ""
	if status != 0 {
		statusPart = fmt.Sprintf(`,"status":%d`, status)
	}
	return fmt.Sprintf(`{"method":"desktopService/transport","params":{"frame":{"type":%q,"id":%q,"seq":%d%s%s}}}`, typ, requestID, seq, statusPart, payload)
}

// segments 把一个 JSON 文档切成 n 段，模拟分帧与分段。
func segments(body string, n int) [][]byte {
	out := make([][]byte, 0, n)
	size := (len(body) + n - 1) / n
	for i := 0; i < len(body); i += size {
		end := i + size
		if end > len(body) {
			end = len(body)
		}
		out = append(out, []byte(body[i:end]))
	}
	return out
}

func streamLines(requestID string, body string, n int) []string {
	out := []string{frameLine(requestID, "response-start", 0, 200, nil)}
	for i, chunk := range segments(body, n) {
		out = append(out, frameLine(requestID, "stream-chunk", i+1, 0, chunk))
	}
	return append(out, frameLine(requestID, "stream-done", n+1, 0, nil))
}

func appFor(app *scriptedApp) *McodeApp {
	return &McodeApp{dial: func([]string) (appLineConn, error) { return app, nil }, Timeout: 2 * time.Second}
}

func TestMcodeAppRejectsBeforeSend(t *testing.T) {
	cases := map[string]struct {
		method string
		url    string
	}{
		"非 GET":            {"POST", mcodeAPIPrefix + "/project/sessions?workspace_dir=/proj"},
		"续接会话":             {"GET", mcodeAPIPrefix + "/session/mvs_1/load"},
		"发送提示":             {"GET", mcodeAPIPrefix + "/session/mvs_1/prompt"},
		"任意 RPC 路径":        {"GET", mcodeAPIPrefix + "/runtime/config"},
		"绝对地址":             {"GET", "https://example.com" + mcodeAPIPrefix + "/project/sessions?workspace_dir=/proj"},
		"路径穿越":             {"GET", mcodeAPIPrefix + "/session/../runtime/config"},
		"缺少 workspace_dir": {"GET", mcodeAPIPrefix + "/project/sessions"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			app := newScriptedApp(func(map[string]any) []string { return nil })
			client := newMcodeAppClient(app, 1<<20)
			if _, err := client.get(context.Background(), tc.method, "req", tc.url); !errors.Is(err, ErrMcodeMethodNotAllowed) {
				t.Fatalf("应被拒绝，实际 %v", err)
			}
			if got := app.methods(); len(got) != 0 {
				t.Fatalf("拒绝必须发生在发出之前，实际已发出 %v", got)
			}
		})
	}
}

func TestMcodeAppRejectsOversizeAndTimeout(t *testing.T) {
	t.Run("超出字节预算", func(t *testing.T) {
		app := newScriptedApp(func(req map[string]any) []string {
			return append([]string{acceptedLine(int(req["id"].(float64)), "req")}, streamLines("req", strings.Repeat("x", 4096), 4)...)
		})
		client := newMcodeAppClient(app, 128)
		if _, err := client.get(context.Background(), "GET", "req", mcodeSessionURL("mvs_1")); err == nil {
			t.Fatal("超过预算必须报错")
		}
	})
	t.Run("超时", func(t *testing.T) {
		app := newScriptedApp(func(req map[string]any) []string {
			if req["method"] == "initialize" {
				return []string{initResult(int(req["id"].(float64)))}
			}
			return nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, err := appFor(app).List(ctx, "/proj"); err == nil {
			t.Fatal("没有帧时必须超时失败，不能返回空列表")
		}
	})
}

func TestMcodeAppOpenRejectsForeignWorkspace(t *testing.T) {
	meta := `{"session":{"session_id":"mvs_1","workspace_dir":"/other","title":"别人的会话"}}`
	app := newScriptedApp(func(req map[string]any) []string {
		id := int(req["id"].(float64))
		if req["method"] == "initialize" {
			return []string{initResult(id)}
		}
		params := req["params"].(map[string]any)
		requestID := params["frame"].(map[string]any)["id"].(string)
		return append([]string{acceptedLine(id, requestID)}, streamLines(requestID, meta, 1)...)
	})
	if _, err := appFor(app).Open(context.Background(), "/proj", "mvs_1"); err == nil {
		t.Fatal("目录不符的会话必须拒绝打开")
	}
}
