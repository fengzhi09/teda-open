package uiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

const token = "synthetic-token-0123456789"

// newClient 用真实 HTTP 处理器构造客户端与测试服务。
func newClient(t *testing.T, handler http.HandlerFunc, tweak func(*Config)) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := Config{URL: server.URL, Token: token}
	if tweak != nil {
		tweak(&cfg)
	}
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// echoHandler 回显请求的 request_id 并返回合法成功体；mutate 可破坏公共字段或加字段。
func echoHandler(mutate func(map[string]any)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req uiprotocol.Request
		_ = uiprotocol.DecodeStrict(readBody(r), &req)
		var common struct {
			RequestID string `json:"request_id"`
		}
		_ = json.Unmarshal(req.FuncArgs, &common)
		body := map[string]any{"api_version": "1", "request_id": common.RequestID, "instance_id": "b-1", "workspace_label": "ws"}
		if mutate != nil {
			mutate(body)
		}
		writeJSON(w, http.StatusOK, body)
	}
}

func rawHandler(status int, contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// problemHandler 回显 request_id 并返回错误体。
func problemHandler(status int, code, message string, retryable bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req uiprotocol.Request
		_ = uiprotocol.DecodeStrict(readBody(r), &req)
		var common struct {
			RequestID string `json:"request_id"`
		}
		_ = json.Unmarshal(req.FuncArgs, &common)
		writeJSON(w, status, uiprotocol.ErrorResponse{APIVersion: "1", RequestID: common.RequestID, InstanceID: "b-1",
			Error: uiprotocol.Problem{Code: code, Message: message, Retryable: retryable}})
	}
}

func readBody(r *http.Request) []byte {
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			return []byte(sb.String())
		}
	}
}

func callCaps(ctx context.Context, client *Client, args any) (*uiprotocol.CapabilitiesOut, error) {
	var out uiprotocol.CapabilitiesOut
	err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, args, &out)
	return &out, err
}

// 本客户端能解码目标当前任务与预算报价，每次请求都必须声明当前响应视图；后台据此返回完整输出。
func TestClientDeclaresCurrentUIRevision(t *testing.T) {
	var revisions []string
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		revisions = append(revisions, r.Header.Get("Teda-UI-Revision"))
		echoHandler(nil)(w, r)
	}, nil)
	var out uiprotocol.CapabilitiesOut
	if err := client.Call(context.Background(), uiprotocol.FuncCapabilitiesGet, nil, &out); err != nil {
		t.Fatal(err)
	}
	if err := client.Call(context.Background(), uiprotocol.FuncCapabilitiesGet, nil, &out); err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 2 {
		t.Fatalf("应发出两次请求，实际记录 %d 次", len(revisions))
	}
	for _, revision := range revisions {
		if revision != "2" {
			t.Fatalf("Teda-UI-Revision 应为 2，实际 %q", revision)
		}
	}
}

func assertCode(t *testing.T, err error, code string, status int) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实际成功", code)
	}
	var uerr *Error
	if !errors.As(err, &uerr) || uerr.Code != code || uerr.Status != status {
		t.Fatalf("错误不符：%v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatal("错误文本泄漏凭据")
	}
}

func TestSuccessMetadataMismatchRejected(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"request_id 不符", func(b map[string]any) { b["request_id"] = "r-other" }},
		{"缺 instance_id", func(b map[string]any) { delete(b, "instance_id") }},
		{"版本不符", func(b map[string]any) { b["api_version"] = "2" }},
		{"未知字段", func(b map[string]any) { b["extra"] = 1 }},
		{"实例不符", func(b map[string]any) { b["instance_id"] = "b-2" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newClient(t, echoHandler(tc.mutate), func(c *Config) { c.InstanceID = "b-1" })
			_, err := callCaps(context.Background(), client, nil)
			// 实例不符是稳定的 BackendChanged，其余元数据与合同错误仍是 Protocol。
			want := CodeProtocol
			if tc.name == "实例不符" {
				want = uiprotocol.CodeBackendChanged
			}
			assertCode(t, err, want, 200)
		})
	}
}

func TestSuccessMalformedBodyRejected(t *testing.T) {
	over := `{"api_version":"1","request_id":"","instance_id":"b-1","workspace_label":"` + strings.Repeat("x", MaxResponseBytes) + `"}`
	cases := []struct {
		name        string
		contentType string
		body        string
	}{
		{"null", "application/json", `null`},
		{"数组", "application/json", `[1,2]`},
		{"尾随 JSON", "application/json", `{"api_version":"1","instance_id":"b-1"} {}`},
		{"缺全部公共字段", "application/json", `{"workspace_label":"ws"}`},
		{"非 JSON 类型", "text/html", `{"api_version":"1"}`},
		{"类型带前缀", "application/jsonp", `{}`},
		{"超过 1MiB", "application/json", over},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newClient(t, rawHandler(http.StatusOK, tc.contentType, tc.body), nil)
			_, err := callCaps(context.Background(), client, nil)
			assertCode(t, err, CodeProtocol, 200)
		})
	}
}

func TestRateLimitedEmptyRequestIDExactSignature(t *testing.T) {
	exact := `{"api_version":"1","request_id":"","instance_id":"b-1","error":{"code":"RateLimited","message":"x","retryable":true}}`
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"精确限流", http.StatusServiceUnavailable, exact, uiprotocol.CodeRateLimited},
		{"限流但不可重试", http.StatusServiceUnavailable, strings.Replace(exact, `"retryable":true`, `"retryable":false`, 1), CodeProtocol},
		{"错误码不是限流", http.StatusServiceUnavailable, strings.Replace(exact, `"code":"RateLimited"`, `"code":"Timeout"`, 1), CodeProtocol},
		{"request_id 错配", http.StatusServiceUnavailable, strings.Replace(exact, `"request_id":""`, `"request_id":"r-other"`, 1), CodeProtocol},
		{"状态码不是 503", http.StatusInternalServerError, exact, CodeProtocol},
		{"api_version 不符", http.StatusServiceUnavailable, strings.Replace(exact, `"api_version":"1"`, `"api_version":"2"`, 1), CodeProtocol},
		{"instance_id 缺失", http.StatusServiceUnavailable, strings.Replace(exact, `"instance_id":"b-1",`, ``, 1), CodeProtocol},
		{"instance_id 不符", http.StatusServiceUnavailable, strings.Replace(exact, `"instance_id":"b-1"`, `"instance_id":"b-2"`, 1), uiprotocol.CodeBackendChanged},
		{"成功体空 request_id", http.StatusOK, `{"api_version":"1","request_id":"","instance_id":"b-1","workspace_label":"ws"}`, CodeProtocol},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newClient(t, rawHandler(tc.status, "application/json", tc.body), func(c *Config) { c.InstanceID = "b-1" })
			_, err := callCaps(context.Background(), client, nil)
			assertCode(t, err, tc.want, tc.status)
			if tc.want != uiprotocol.CodeRateLimited {
				return
			}
			uerr := err.(*Error)
			if !uerr.Retryable || uerr.Message != "后台请求过多，请稍后重试。" {
				t.Fatalf("限流错误应可重试且使用本客户端固定文案：%+v", uerr)
			}
		})
	}
}

func TestRateLimitedEmptyRequestIDNotRetried(t *testing.T) {
	var count atomic.Int32
	body := `{"api_version":"1","request_id":"","instance_id":"b-1","error":{"code":"RateLimited","message":"x","retryable":true}}`
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		rawHandler(http.StatusServiceUnavailable, "application/json", body)(w, r)
	}, nil)
	_, err := callCaps(context.Background(), client, nil)
	assertCode(t, err, uiprotocol.CodeRateLimited, http.StatusServiceUnavailable)
	if count.Load() != 1 {
		t.Fatalf("限流不得转为自动重试，实际请求 %d 次", count.Load())
	}
}

func TestUnauthenticatedWithEmptyRequestIDIsNotSuccess(t *testing.T) {
	client := newClient(t, problemHandler(http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "凭据无效。", false), func(c *Config) { c.InstanceID = "b-1" })
	out, err := callCaps(context.Background(), client, nil)
	if err == nil || out.InstanceID != "" {
		t.Fatalf("401 被当作成功：%+v %v", out.Base, err)
	}
	assertCode(t, err, uiprotocol.CodeUnauthenticated, http.StatusUnauthorized)
}

func TestRedirectTargetReceivesZeroRequests(t *testing.T) {
	var targets atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/func_routes", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/target", http.StatusFound) })
	mux.HandleFunc("/target", func(w http.ResponseWriter, r *http.Request) { targets.Add(1) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := New(Config{URL: server.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	_, err = callCaps(context.Background(), client, nil)
	assertCode(t, err, CodeRedirect, 0)
	if !errors.Is(err, ErrRedirect) || targets.Load() != 0 {
		t.Fatalf("重定向未被拒绝或目标收到请求：%v %d", err, targets.Load())
	}
}

func TestContextCancelObservable(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan bool, 1)
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		readBody(r) // 服务端读到请求体 EOF 后才会启动断连检测
		close(started)
		select {
		case <-r.Context().Done():
			canceled <- true
		case <-time.After(5 * time.Second):
			canceled <- false
		}
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := callCaps(ctx, client, nil)
		done <- err
	}()
	<-started
	cancel()
	err := <-done
	assertCode(t, err, CodeCanceled, 0)
	if !errors.Is(err, context.Canceled) || !err.(*Error).Canceled() {
		t.Fatalf("取消不可用 errors.Is 判定：%v", err)
	}
	if !<-canceled {
		t.Fatal("后台没有观察到取消")
	}
}

func TestTimeoutIsBounded(t *testing.T) {
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		<-r.Context().Done()
	}, func(c *Config) { c.Timeout = 150 * time.Millisecond })
	start := time.Now()
	_, err := callCaps(context.Background(), client, nil)
	assertCode(t, err, CodeTimeout, 0)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("超时不可判定或等待过久：%v", err)
	}
}

func TestTransportStructureAndRequestDeadline(t *testing.T) {
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		<-r.Context().Done()
	}, func(c *Config) { c.Timeout = 2 * time.Second })
	transport, ok := client.http.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil || client.http.CheckRedirect == nil || client.http.Timeout != 0 {
		t.Fatal("传输结构不符：必须无代理、拒绝重定向、不依赖 Client.Timeout")
	}
	if client.timeout != 2*time.Second {
		t.Fatalf("调用期限不符：%s", client.timeout)
	}
	// 调用方自己的 ctx 期限同样生效：短期限下得到可判定的超时错误。
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := callCaps(ctx, client, nil)
	assertCode(t, err, CodeTimeout, 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("调用方期限不可用 errors.Is 判定：%v", err)
	}
	if transport.ResponseHeaderTimeout != client.timeout || transport.MaxIdleConns != 4 {
		t.Fatal("默认传输边界不符")
	}
}

func TestConnectionRefusedIsTransport(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	addr := server.URL
	server.Close()
	client, err := New(Config{URL: addr, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	_, err = callCaps(context.Background(), client, nil)
	assertCode(t, err, CodeTransport, 0)
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatal("错误文本含底层网络地址")
	}
}

func TestTokenNeverFormattedOrSerialized(t *testing.T) {
	cfg := Config{URL: "http://127.0.0.1:1", Token: token, InstanceID: "b-1"}
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprint(cfg) + fmt.Sprintf("%v %+v %#v %s %q %d", cfg, cfg, cfg, cfg, cfg, cfg)
	text += fmt.Sprint(client, *client) + fmt.Sprintf("%v %+v %#v", client, client, client)
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	text += string(raw)
	if strings.Contains(text, token) {
		t.Fatal("凭据进入了格式化输出或 JSON")
	}
}

func TestArgsValidatedLocallyWithoutRequests(t *testing.T) {
	var count atomic.Int32
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		echoHandler(nil)(w, r)
	}, nil)
	var out uiprotocol.CapabilitiesOut
	ctx := context.Background()
	bad := uiprotocol.SourcesListArgs{}
	bad.APIVersion = "2"
	for _, args := range []any{&bad, "not-an-object", struct {
		APIVersion int `json:"api_version"`
	}{2}} {
		err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, args, &out)
		assertCode(t, err, CodeInvalidArgs, 0)
	}
	assertCode(t, client.Call(ctx, "", nil, &out), CodeInvalidArgs, 0)
	assertCode(t, client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, nil), CodeInvalidArgs, 0)
	if count.Load() != 0 {
		t.Fatalf("非法入参发出了请求：%d 次", count.Load())
	}
}
