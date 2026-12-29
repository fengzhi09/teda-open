package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
)

const webTestNativeToken = "web-native-tok-987654"

type webTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newWebTestClock(start time.Time) *webTestClock {
	return &webTestClock{now: start.UTC()}
}

func (c *webTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *webTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type webTestServer struct {
	t      *testing.T
	svc    *Service
	server *http.Server
	addr   string
	origin string
	client *http.Client
	clock  *webTestClock
	logBuf *bytes.Buffer
	ws     string
}

type webStubProvider struct{}

func (webStubProvider) Name() string { return "stub" }
func (webStubProvider) Note() string { return "合成来源" }
func (webStubProvider) List(context.Context, string) ([]sessioncatalog.Entry, error) {
	return nil, errors.New("合成来源不可用")
}

func newWebTestServer(t *testing.T, opts ...func(*webRuntimeOptions)) *webTestServer {
	t.Helper()
	return newWebTestServerOnAddr(t, "127.0.0.1:0", opts...)
}

func newWebTestServerOnAddr(t *testing.T, listenAddr string, opts ...func(*webRuntimeOptions)) *webTestServer {
	t.Helper()
	ws := t.TempDir()
	sessionPath := filepath.Join(ws, "synthetic.jsonl")
	lines := []string{
		`{"type":"session_meta","payload":{"id":"s-web-1","cwd":"/tmp"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"c-1","arguments":"echo hi"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"c-1","output":"Process exited with code 0"}}`,
	}
	if err := os.WriteFile(sessionPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "note.txt"), []byte("hello web boundary\n"), 0o600); err != nil {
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

	var logBuf bytes.Buffer
	clock := newWebTestClock(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
	svc, err := New(Config{
		Workspace:          ws,
		AllowFiles:         []string{sessionPath},
		SkillRoots:         []string{skillRoot},
		Token:              webTestNativeToken,
		Providers:          []sessioncatalog.Provider{webStubProvider{}},
		StateDir:           filepath.Join(t.TempDir(), "state"),
		BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
		Logger:             slog.New(slog.NewTextHandler(&logBuf, nil)),
		BoardOptions:       []goalbook.Option{goalbook.WithClock(clock.Now)},
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		svc.Close()
		t.Fatalf("监听回环地址 %q 失败：%v", listenAddr, err)
	}
	actualAddr := ln.Addr().String()
	webOpts := defaultWebRuntimeOptions()
	webOpts.now = clock.Now
	for _, fn := range opts {
		fn(&webOpts)
	}

	srv := &http.Server{
		Handler:           svc.newHandler(HandlerOptions{Address: actualAddr}, webOpts),
		ReadHeaderTimeout: ReadTimeout,
		ReadTimeout:       ReadTimeout,
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: false,
		},
	}
	s := &webTestServer{
		t:      t,
		svc:    svc,
		server: srv,
		addr:   actualAddr,
		origin: "http://" + actualAddr,
		client: client,
		clock:  clock,
		logBuf: &logBuf,
		ws:     ws,
	}
	t.Cleanup(func() {
		s.close()
	})
	return s
}

func (s *webTestServer) close() {
	if s.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.server.Shutdown(ctx)
		s.server = nil
	}
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
	if s.svc != nil {
		s.svc.Close()
		s.svc = nil
	}
}

func (s *webTestServer) do(method, path, body string, headers http.Header, hostOverride string) (*http.Response, []byte) {
	s.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, s.origin+path, reader)
	if err != nil {
		s.t.Fatal(err)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		s.t.Fatal(err)
	}
	assertNoNativeSecretLeak(s.t, resp, raw, s.ws)
	return resp, raw
}

func assertNoNativeSecretLeak(t *testing.T, resp *http.Response, raw []byte, ws string) {
	t.Helper()
	if strings.Contains(string(raw), webTestNativeToken) {
		t.Fatalf("响应体泄漏原生密钥：%s", raw)
	}
	if ws != "" && strings.Contains(string(raw), ws) {
		t.Fatalf("响应体泄漏宿主路径 %q：%s", ws, raw)
	}
	for k, vals := range resp.Header {
		for _, v := range vals {
			if strings.Contains(v, webTestNativeToken) {
				t.Fatalf("响应头 %s 泄漏原生密钥：%q", k, v)
			}
			if ws != "" && strings.Contains(v, ws) {
				t.Fatalf("响应头 %s 泄漏宿主路径：%q", k, v)
			}
		}
	}
}

func assertWebNoCacheHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := resp.Header.Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("不得返回 CORS 允许头，实际 %q", got)
	}
}

func decodeProblemCode(t *testing.T, raw []byte) uiprotocol.ErrorResponse {
	t.Helper()
	var out uiprotocol.ErrorResponse
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		t.Fatalf("错误响应不是严格 ErrorResponse：%v body=%s", err, raw)
	}
	return out
}

// open 以受信原生凭据开启本实例直达模式（幂等），响应仅含 instance_id、不带任何凭据。
func (s *webTestServer) open() {
	s.t.Helper()
	h := http.Header{
		"Content-Type":  {"application/json"},
		"Authorization": {"Bearer " + webTestNativeToken},
	}
	resp, raw := s.do(http.MethodPost, "/web/open", "{}", h, "")
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("POST /web/open 失败：status=%d body=%s", resp.StatusCode, raw)
	}
	assertWebNoCacheHeaders(s.t, resp)
	if len(resp.Cookies()) != 0 {
		s.t.Fatalf("POST /web/open 不应下发 Cookie：%v", resp.Cookies())
	}
	var out struct {
		InstanceID string `json:"instance_id"`
	}
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		s.t.Fatalf("/web/open 严格解码失败：%v body=%s", err, raw)
	}
	if out.InstanceID != s.svc.InstanceID() {
		s.t.Fatalf("instance_id = %q, want %q", out.InstanceID, s.svc.InstanceID())
	}
}

// session 无 Cookie 时创建独立新会话并返回其 Cookie；传入 Cookie 则按已有会话恢复校验。
func (s *webTestServer) session(cookie *http.Cookie) (*http.Cookie, WebSessionOut, *http.Response, []byte) {
	s.t.Helper()
	h := http.Header{
		"Content-Type":   {"application/json"},
		"Origin":         {s.origin},
		"Sec-Fetch-Site": {"same-origin"},
	}
	if cookie != nil {
		h.Set("Cookie", cookie.Name+"="+cookie.Value)
	}
	resp, raw := s.do(http.MethodPost, "/web/session", "{}", h, "")
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("POST /web/session 失败：status=%d body=%s", resp.StatusCode, raw)
	}
	assertWebNoCacheHeaders(s.t, resp)
	if cookie == nil {
		cookies := resp.Cookies()
		if len(cookies) != 1 {
			s.t.Fatalf("无 Cookie 的 /web/session 应下发 1 个 Cookie，实际 %d", len(cookies))
		}
		cookie = cookies[0]
	}
	var out WebSessionOut
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		s.t.Fatalf("WebSessionOut 严格解码失败：%v body=%s", err, raw)
	}
	return cookie, out, resp, raw
}

func (s *webTestServer) callWebAPI(cookie *http.Cookie, csrf, funcName string, args map[string]any, extraHeaders http.Header) (*http.Response, []byte) {
	s.t.Helper()
	merged := map[string]any{
		"api_version": uiprotocol.APIVersion,
		"request_id":  "web-req-1",
	}
	for k, v := range args {
		merged[k] = v
	}
	payload, err := json.Marshal(map[string]any{
		"func_name": funcName,
		"func_args": merged,
	})
	if err != nil {
		s.t.Fatal(err)
	}
	h := http.Header{
		"Content-Type":   {"application/json"},
		"Origin":         {s.origin},
		"Sec-Fetch-Site": {"same-origin"},
	}
	if cookie != nil {
		h.Set("Cookie", cookie.Name+"="+cookie.Value)
	}
	if csrf != "" {
		h.Set(WebCSRFHeader, csrf)
	}
	for k, vals := range extraHeaders {
		h.Del(k)
		for _, v := range vals {
			h.Add(k, v)
		}
	}
	return s.do(http.MethodPost, "/web/api", string(payload), h, "")
}

func TestWebHTTPNativeFuncRoutesRegression(t *testing.T) {
	s := newWebTestServer(t)
	s.open()
	cookie, sess, _, _ := s.session(nil)

	// 1. 原生 /api/func_routes 默认仍为修订 1（隐藏 workspace），保留完整能力与 initial_source_refs。
	nativeCapBody := `{"func_name":"ui.capabilities.get","func_auth":"` + webTestNativeToken + `","func_args":{"api_version":"1","request_id":"r-native-1"}}`
	resp1, raw1 := s.do(http.MethodPost, "/api/func_routes", nativeCapBody, http.Header{"Content-Type": {"application/json"}}, "")
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("原生 capabilities(rev1) 失败：%d body=%s", resp1.StatusCode, raw1)
	}
	var nativeCap1 uiprotocol.CapabilitiesOut
	if err := uiprotocol.DecodeStrict(raw1, &nativeCap1); err != nil {
		t.Fatal(err)
	}
	if nativeCap1.Workspace != nil {
		t.Fatalf("原生接口缺省应保持修订 1（省略 workspace）：%+v", nativeCap1.Workspace)
	}
	if len(nativeCap1.InitialSourceRefs) != 1 || !slices.Contains(nativeCap1.Functions, uiprotocol.FuncSourcesList) || !slices.Contains(nativeCap1.Functions, uiprotocol.FuncContentView) {
		t.Fatalf("原生接口能力不应被网页白名单裁减：refs=%v funcs=%v", nativeCap1.InitialSourceRefs, nativeCap1.Functions)
	}

	// 2. 原生接口带 Teda-UI-Revision: 2 仍返回 workspace。
	resp2, raw2 := s.do(http.MethodPost, "/api/func_routes", nativeCapBody, http.Header{
		"Content-Type":              {"application/json"},
		uiprotocol.UIRevisionHeader: {uiprotocol.UIRevisionCurrent},
	}, "")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("原生 capabilities(rev2) 失败：%d body=%s", resp2.StatusCode, raw2)
	}
	var nativeCap2 uiprotocol.CapabilitiesOut
	if err := uiprotocol.DecodeStrict(raw2, &nativeCap2); err != nil || nativeCap2.Workspace == nil {
		t.Fatalf("原生修订 2 应包含 workspace：err=%v out=%+v", err, nativeCap2)
	}

	// 3. 原生接口允许来源策略不变：未配置 AllowedOrigins 时，即使同源 Origin 也拒绝 403。
	originResp, originRaw := s.do(http.MethodPost, "/api/func_routes", nativeCapBody, http.Header{
		"Content-Type": {"application/json"},
		"Origin":       {s.origin},
	}, "")
	if originResp.StatusCode != http.StatusForbidden || decodeProblemCode(t, originRaw).Error.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("原生接口不得放宽 Origin 限制：status=%d body=%s", originResp.StatusCode, originRaw)
	}

	// 4. 原生接口绝不接受网页 Cookie + CSRF 代替 func_auth。
	cookieOnlyBody := `{"func_name":"ui.capabilities.get","func_auth":"wrong-token-1234","func_args":{"api_version":"1","request_id":"r-native-cookie"}}`
	cookieResp, cookieRaw := s.do(http.MethodPost, "/api/func_routes", cookieOnlyBody, http.Header{
		"Content-Type": {"application/json"},
		"Cookie":       {cookie.Name + "=" + cookie.Value},
		WebCSRFHeader:  {sess.CSRF},
	}, "")
	if cookieResp.StatusCode != http.StatusUnauthorized || decodeProblemCode(t, cookieRaw).Error.Code != uiprotocol.CodeUnauthenticated {
		t.Fatalf("原生接口不得接受网页会话代替原生 token：status=%d body=%s", cookieResp.StatusCode, cookieRaw)
	}

	// 5. 原生接口仍可访问网页禁止的 ui.sources.list 与 ui.content.view。
	srcBody := `{"func_name":"ui.sources.list","func_auth":"` + webTestNativeToken + `","func_args":{"api_version":"1","request_id":"r-src","resource":"file","query":"","limit":20,"cursor":""}}`
	srcResp, srcRaw := s.do(http.MethodPost, "/api/func_routes", srcBody, http.Header{"Content-Type": {"application/json"}}, "")
	if srcResp.StatusCode != http.StatusOK {
		t.Fatalf("原生 ui.sources.list 回归失败：%d body=%s", srcResp.StatusCode, srcRaw)
	}
}
