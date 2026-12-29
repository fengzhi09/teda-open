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
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
)

// 本文件只针对 F069/T53 同工程受管交接的网页侧边界做隔离回归：
// 过期、错工程、撤回、旧请求晚到/不重派、无配置普通咨询保留。
// 全部使用合成工作区与内存假宿主，不启动真实受管执行服务。

type fakeManagedSession struct {
	target    WebManagedTarget
	expiresAt time.Time

	mu         sync.Mutex
	calls      []string
	aliveErr   error
	callStatus int
	callBody   []byte
	callWait   func(context.Context) error
	revoked    bool
	logoutCnt  atomic.Int32
}

func (s *fakeManagedSession) Target() WebManagedTarget { return s.target }

func (s *fakeManagedSession) ExpiresAt() time.Time { return s.expiresAt }

func (s *fakeManagedSession) CallAPI(ctx context.Context, funcName string, funcArgs json.RawMessage, uiRevision string) (int, []byte, error) {
	s.mu.Lock()
	if s.revoked {
		s.mu.Unlock()
		return 0, nil, ErrWebManagedSessionExpired
	}
	s.calls = append(s.calls, funcName)
	status, body := s.callStatus, s.callBody
	s.mu.Unlock()
	if s.callWait != nil {
		if err := s.callWait(ctx); err != nil {
			return 0, nil, err
		}
	}
	if status != 0 {
		return status, append([]byte(nil), body...), nil
	}
	raw, _ := json.Marshal(map[string]string{
		"api_version": uiprotocol.APIVersion,
		"instance_id": s.target.InstanceID,
	})
	return http.StatusOK, raw, nil
}

func (s *fakeManagedSession) setCallResponse(status int, body []byte) {
	s.mu.Lock()
	s.callStatus = status
	s.callBody = append([]byte(nil), body...)
	s.mu.Unlock()
}

func (s *fakeManagedSession) RevokeLocal() {
	s.mu.Lock()
	s.revoked = true
	s.mu.Unlock()
}

func (s *fakeManagedSession) CheckAlive(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aliveErr
}

func (s *fakeManagedSession) setAliveErr(err error) {
	s.mu.Lock()
	s.aliveErr = err
	s.mu.Unlock()
}

func (s *fakeManagedSession) Logout(ctx context.Context) error {
	s.logoutCnt.Add(1)
	return nil
}

func (s *fakeManagedSession) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

type fakeOpenArgs struct {
	localWorkspaceID      string
	expectedInstanceID    string
	expectedConfigVersion string
}

type fakeManagedHandoff struct {
	mu           sync.Mutex
	probe        WebManagedStatus
	openSession  *fakeManagedSession
	openErr      error
	verifyErr    error
	preflightOut WebManagedPreflightOut
	preflightReq WebManagedPreflightRequest
	prepareOut   WebManagedPrepareOut
	prepareErr   error
	prepareReq   WebManagedPrepareRequest
	prepareCalls int
	openCalls    int
	verifyCalls  int
	openArgs     []fakeOpenArgs
	verifyTarget []WebManagedTarget
}

func (f *fakeManagedHandoff) Probe(ctx context.Context, localWorkspaceID string) WebManagedStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probe
}

func (f *fakeManagedHandoff) OpenSession(ctx context.Context, localWorkspaceID, expectedInstanceID, expectedConfigRevision string) (WebManagedSession, error) {
	f.mu.Lock()
	f.openCalls++
	f.openArgs = append(f.openArgs, fakeOpenArgs{
		localWorkspaceID:      localWorkspaceID,
		expectedInstanceID:    expectedInstanceID,
		expectedConfigVersion: expectedConfigRevision,
	})
	sess, err := f.openSession, f.openErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, errors.New("合成受管会话未配置")
	}
	return sess, nil
}

func (f *fakeManagedHandoff) VerifyTarget(ctx context.Context, localWorkspaceID string, target WebManagedTarget) error {
	f.mu.Lock()
	f.verifyCalls++
	f.verifyTarget = append(f.verifyTarget, target)
	err := f.verifyErr
	f.mu.Unlock()
	return err
}

func (f *fakeManagedHandoff) Preflight(ctx context.Context, localWorkspaceID string, req WebManagedPreflightRequest) WebManagedPreflightOut {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.preflightReq = req
	return f.preflightOut
}

func (f *fakeManagedHandoff) Prepare(ctx context.Context, localWorkspaceID string, req WebManagedPrepareRequest) (WebManagedPrepareOut, error) {
	f.mu.Lock()
	f.prepareCalls++
	f.prepareReq = req
	out, err := f.prepareOut, f.prepareErr
	f.mu.Unlock()
	return out, err
}

func (f *fakeManagedHandoff) setProbe(st WebManagedStatus) {
	f.mu.Lock()
	f.probe = st
	f.mu.Unlock()
}

func (f *fakeManagedHandoff) setOpenSession(sess *fakeManagedSession, err error) {
	f.mu.Lock()
	f.openSession = sess
	f.openErr = err
	f.mu.Unlock()
}

func (f *fakeManagedHandoff) prepareRequest() (WebManagedPrepareRequest, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prepareReq, f.prepareCalls
}

func (f *fakeManagedHandoff) preflightRequest() WebManagedPreflightRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.preflightReq
}

func (f *fakeManagedHandoff) openCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openCalls
}

func (f *fakeManagedHandoff) openArgsCopy() []fakeOpenArgs {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeOpenArgs(nil), f.openArgs...)
}

// newWebHandoffTestServer 与 newWebTestServer 相同地构造隔离合成工作区，
// 但允许注入内存 WebManagedHandoff 假宿主，绝不启动真实受管执行服务。
func newWebHandoffTestServer(t *testing.T, handoff WebManagedHandoff, opts ...func(*webRuntimeOptions)) *webTestServer {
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

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		svc.Close()
		t.Fatalf("监听回环地址失败：%v", err)
	}
	actualAddr := ln.Addr().String()
	webOpts := defaultWebRuntimeOptions()
	webOpts.now = clock.Now
	for _, fn := range opts {
		fn(&webOpts)
	}

	srv := &http.Server{
		Handler:           svc.newHandler(HandlerOptions{Address: actualAddr, WebManagedHandoff: handoff}, webOpts),
		ReadHeaderTimeout: ReadTimeout,
		ReadTimeout:       ReadTimeout,
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	s := &webTestServer{
		t:      t,
		svc:    svc,
		server: srv,
		addr:   actualAddr,
		origin: "http://" + actualAddr,
		client: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: false,
			},
		},
		clock:  clock,
		logBuf: &logBuf,
		ws:     ws,
	}
	t.Cleanup(s.close)
	return s
}

func (s *webTestServer) webSessionRequest(cookie *http.Cookie) (*http.Response, []byte) {
	s.t.Helper()
	h := http.Header{
		"Content-Type":   {"application/json"},
		"Origin":         {s.origin},
		"Sec-Fetch-Site": {"same-origin"},
	}
	if cookie != nil {
		h.Set("Cookie", cookie.Name+"="+cookie.Value)
	}
	return s.do(http.MethodPost, "/web/session", "{}", h, "")
}

func (s *webTestServer) webHandoffRequest(cookie *http.Cookie, csrf, body string) (*http.Response, []byte) {
	s.t.Helper()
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
	return s.do(http.MethodPost, "/web/handoff", body, h, "")
}

func decodeHandoffOut(t *testing.T, raw []byte) WebHandoffOut {
	t.Helper()
	var out WebHandoffOut
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		t.Fatalf("WebHandoffOut 严格解码失败：%v body=%s", err, raw)
	}
	return out
}

func decodeSessionOut(t *testing.T, raw []byte) WebSessionOut {
	t.Helper()
	var out WebSessionOut
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		t.Fatalf("WebSessionOut 严格解码失败：%v body=%s", err, raw)
	}
	return out
}

func newReadyTarget(instanceID, workspaceID string) WebManagedTarget {
	return WebManagedTarget{
		InstanceID:     instanceID,
		WorkspaceID:    workspaceID,
		ConfigRevision: "cfg-managed-9",
		TaskMode:       "coding",
		ExecutionReady: true,
	}
}

func TestWebHandoffSwitchRotatesCSRFAndRoutesManagedAPI(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff)
	wsID := s.svc.workspaceIdentity().WorkspaceID
	target := newReadyTarget("managed-inst-1", wsID)
	sess := &fakeManagedSession{target: target, expiresAt: s.clock.Now().Add(WebSessionTTL)}
	handoff.setOpenSession(sess, nil)
	handoff.setProbe(WebManagedStatus{State: WebManagedStateReady, Target: &target})

	s.open()
	cookie, paired, _, _ := s.session(nil)
	if paired.InstanceID != s.svc.InstanceID() {
		t.Fatalf("配对应绑定本机实例，实际 %q", paired.InstanceID)
	}

	body, err := json.Marshal(map[string]string{
		"action":                   "switch",
		"expected_instance_id":     target.InstanceID,
		"expected_config_revision": target.ConfigRevision,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, raw := s.webHandoffRequest(cookie, paired.CSRF, string(body))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /web/handoff status=%d body=%s", resp.StatusCode, raw)
	}
	out := decodeHandoffOut(t, raw)
	if !out.Switched || out.InstanceID != target.InstanceID || out.PreviousInstanceID != s.svc.InstanceID() {
		t.Fatalf("交接结果错误：%+v", out)
	}
	if out.CSRF == "" || out.CSRF == paired.CSRF {
		t.Fatalf("交接必须轮换 CSRF，旧=%q 新=%q", paired.CSRF, out.CSRF)
	}
	if !out.ExpiresAt.Equal(paired.ExpiresAt) {
		t.Fatalf("交接不得延长会话寿命：before=%v after=%v", paired.ExpiresAt, out.ExpiresAt)
	}
	if out.Handoff == nil || out.Handoff.State != WebManagedStateActive || out.Handoff.TargetInstance != target.InstanceID {
		t.Fatalf("交接提示错误：%+v", out.Handoff)
	}
	if out.Handoff.WorkspaceID != wsID || !out.Handoff.ExecutionReady {
		t.Fatalf("交接提示必须携带同工程与执行就绪：%+v", out.Handoff)
	}
	if got := handoff.openCallCount(); got != 1 {
		t.Fatalf("OpenSession 调用次数=%d，want 1", got)
	}
	openArgs := handoff.openArgsCopy()
	if len(openArgs) != 1 || openArgs[0].localWorkspaceID != wsID ||
		openArgs[0].expectedInstanceID != target.InstanceID ||
		openArgs[0].expectedConfigVersion != target.ConfigRevision {
		t.Fatalf("OpenSession 参数错误：%+v", openArgs)
	}

	// 会话查询应显示 active 且仍使用同一 Cookie 与未延长寿命。
	resp, raw = s.webSessionRequest(cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /web/session status=%d body=%s", resp.StatusCode, raw)
	}
	sessOut := decodeSessionOut(t, raw)
	if sessOut.InstanceID != target.InstanceID || sessOut.Handoff == nil || sessOut.Handoff.State != WebManagedStateActive {
		t.Fatalf("交接后 /web/session 状态错误：%+v", sessOut)
	}
	if !sessOut.ExpiresAt.Equal(paired.ExpiresAt) {
		t.Fatalf("/web/session 不得延长寿命：before=%v after=%v", paired.ExpiresAt, sessOut.ExpiresAt)
	}

	// 受控派发：显式期望实例匹配时转发到目标实例。
	apiResp, apiRaw := s.callWebAPI(cookie, out.CSRF, uiprotocol.FuncBoardApply, map[string]any{
		"expected_backend_instance_id": target.InstanceID,
		"operations":                   []any{},
	}, nil)
	if apiResp.StatusCode != http.StatusOK {
		t.Fatalf("受控 /web/api status=%d body=%s", apiResp.StatusCode, apiRaw)
	}
	if got := sess.callCount(); got != 1 {
		t.Fatalf("目标实例 CallAPI 次数=%d，want 1", got)
	}

	// 跨实例旧引用不得转发到新目标。
	apiResp, apiRaw = s.callWebAPI(cookie, out.CSRF, uiprotocol.FuncBoardApply, map[string]any{
		"expected_backend_instance_id": s.svc.InstanceID(),
		"operations":                   []any{},
	}, nil)
	if apiResp.StatusCode != http.StatusConflict {
		t.Fatalf("旧实例引用应 409，实际 status=%d body=%s", apiResp.StatusCode, apiRaw)
	}
	prob := decodeProblemCode(t, apiRaw)
	if prob.Error.Code != uiprotocol.CodeBackendChanged {
		t.Fatalf("旧实例引用错误码=%s，want %s", prob.Error.Code, uiprotocol.CodeBackendChanged)
	}
	if got := sess.callCount(); got != 1 {
		t.Fatalf("跨实例写入不得到达目标实例，实际 CallAPI 次数=%d", got)
	}

	// 同一目标幂等重试不得再次 OpenSession，也不得延长寿命。
	resp, raw = s.webHandoffRequest(cookie, out.CSRF, string(body))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("幂等 handoff status=%d body=%s", resp.StatusCode, raw)
	}
	idem := decodeHandoffOut(t, raw)
	if idem.Switched || idem.InstanceID != target.InstanceID || idem.CSRF != out.CSRF {
		t.Fatalf("幂等 handoff 结果错误：%+v", idem)
	}
	if got := handoff.openCallCount(); got != 1 {
		t.Fatalf("幂等重试不得重复 OpenSession，实际=%d", got)
	}
	if got := handoff.verifyCalls; got < 2 {
		t.Fatalf("幂等重试应重新核验目标，verifyCalls=%d", got)
	}

	// 旧 CSRF 的晚到请求必须被拒绝，且不得触发重新派发。
	resp, raw = s.webHandoffRequest(cookie, paired.CSRF, string(body))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("旧 CSRF handoff 应 403，实际 status=%d body=%s", resp.StatusCode, raw)
	}
	if got := handoff.openCallCount(); got != 1 {
		t.Fatalf("旧 CSRF 晚到请求不得重新 OpenSession，实际=%d", got)
	}
}

func TestMapManagedHandoffErrorProtocolMismatch(t *testing.T) {
	status, code, msg, retryable := mapManagedHandoffError(ErrWebManagedProtocolMismatch)
	if status != http.StatusUpgradeRequired || code != uiprotocol.CodeVersionUnsupported || retryable {
		t.Fatalf("协议不兼容映射错误：status=%d code=%s retryable=%t", status, code, retryable)
	}
	if !strings.Contains(msg, "重启") || !strings.Contains(msg, "匹配同一版本") {
		t.Fatalf("协议不兼容提示不可操作：%q", msg)
	}
}

func TestWebHandoffProtocolMismatchDoesNotSwitch(t *testing.T) {
	handoff := &fakeManagedHandoff{openErr: ErrWebManagedProtocolMismatch}
	s := newWebHandoffTestServer(t, handoff)

	s.open()
	cookie, paired, _, _ := s.session(nil)
	body, _ := json.Marshal(map[string]string{
		"action":               "switch",
		"expected_instance_id": "managed-inst-old-protocol",
	})
	resp, raw := s.webHandoffRequest(cookie, paired.CSRF, string(body))
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("协议不兼容交接应 426，实际 status=%d body=%s", resp.StatusCode, raw)
	}
	prob := decodeProblemCode(t, raw)
	if prob.Error.Code != uiprotocol.CodeVersionUnsupported || !strings.Contains(prob.Error.Message, "重启") {
		t.Fatalf("协议不兼容交接提示不可操作：%+v", prob.Error)
	}
	if got := handoff.openCallCount(); got != 1 {
		t.Fatalf("协议不兼容交接尝试次数=%d，want 1", got)
	}
	resp, raw = s.webSessionRequest(cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("协议不兼容不得破坏原会话，/web/session status=%d body=%s", resp.StatusCode, raw)
	}
	if out := decodeSessionOut(t, raw); out.InstanceID != s.svc.InstanceID() {
		t.Fatalf("协议不兼容不得切换实例，实际 %q", out.InstanceID)
	}
}

// gatedWebBody 让 /web/api 请求在客户端收到 100 Continue 后仍不发送请求体，
// 从而确定性复现“鉴权快照已取、派发尚未发生”时发生切换/撤回的竞态窗口。
type gatedWebBody struct {
	data    []byte
	release chan struct{}
	sent    bool
}

func (b *gatedWebBody) Read(p []byte) (int, error) {
	<-b.release
	if b.sent {
		return 0, io.EOF
	}
	b.sent = true
	return copy(p, b.data), nil
}

func startGatedWebAPI(t *testing.T, s *webTestServer, cookie *http.Cookie, csrf, instanceID, funcName string) (*gatedWebBody, chan *http.Response, chan error) {
	t.Helper()
	args := map[string]any{"api_version": uiprotocol.APIVersion, "request_id": "stale-snapshot-1"}
	if funcName == uiprotocol.FuncBoardApply {
		args["expected_backend_instance_id"] = instanceID
		args["operations"] = []any{}
	}
	payload, err := json.Marshal(map[string]any{"func_name": funcName, "func_args": args})
	if err != nil {
		t.Fatal(err)
	}
	gated := &gatedWebBody{data: payload, release: make(chan struct{})}
	req, err := http.NewRequest(http.MethodPost, s.origin+"/web/api", gated)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", s.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Expect", "100-continue")
	req.Header.Set(WebCSRFHeader, csrf)
	req.AddCookie(cookie)
	started := make(chan struct{})
	var startOnce sync.Once
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotFirstResponseByte: func() { startOnce.Do(func() { close(started) }) },
	}))
	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := s.client.Do(req)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("等待 /web/api 完成鉴权并读取请求体超时")
	}
	return gated, respCh, errCh
}

func finishGatedWebAPI(t *testing.T, gated *gatedWebBody, respCh chan *http.Response, errCh chan error) (int, []byte, http.Header) {
	t.Helper()
	close(gated.release)
	select {
	case err := <-errCh:
		t.Fatalf("晚到 /web/api 请求失败：%v", err)
	case resp := <-respCh:
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("读取晚到 /web/api 响应失败：%v", err)
		}
		return resp.StatusCode, raw, resp.Header
	case <-time.After(5 * time.Second):
		t.Fatal("等待晚到 /web/api 响应超时")
	}
	return 0, nil, nil
}

func TestWebAPIRejectsStaleSnapshotAfterRevoke(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff)
	wsID := s.svc.workspaceIdentity().WorkspaceID
	target := newReadyTarget("managed-inst-stale-revoke", wsID)
	sess := &fakeManagedSession{target: target, expiresAt: s.clock.Now().Add(WebSessionTTL)}
	handoff.setOpenSession(sess, nil)
	handoff.setProbe(WebManagedStatus{State: WebManagedStateReady, Target: &target})

	s.open()
	cookie, paired, _, _ := s.session(nil)
	body, _ := json.Marshal(map[string]string{
		"action":               "switch",
		"expected_instance_id": target.InstanceID,
	})
	resp, raw := s.webHandoffRequest(cookie, paired.CSRF, string(body))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("switch status=%d body=%s", resp.StatusCode, raw)
	}
	switched := decodeHandoffOut(t, raw)

	gated, respCh, errCh := startGatedWebAPI(t, s, cookie, switched.CSRF, target.InstanceID, uiprotocol.FuncBoardApply)

	// 旧请求已完成鉴权但尚未派发，此时撤回受管交接。
	resp, raw = s.webHandoffRequest(cookie, switched.CSRF, `{"action":"revoke"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", resp.StatusCode, raw)
	}
	status, apiRaw, header := finishGatedWebAPI(t, gated, respCh, errCh)
	if header.Get("Teda-Web-Stale-Read") != "" {
		t.Fatal("不得把旧写入标记为未派发的只读请求")
	}
	if status != http.StatusConflict {
		t.Fatalf("撤回后旧快照写入应 409，实际 status=%d body=%s", status, apiRaw)
	}
	prob := decodeProblemCode(t, apiRaw)
	if prob.Error.Code != uiprotocol.CodeBackendChanged {
		t.Fatalf("撤回后旧快照错误码=%s，want %s", prob.Error.Code, uiprotocol.CodeBackendChanged)
	}
	if got := sess.callCount(); got != 0 {
		t.Fatalf("撤回后旧快照写入不得到达旧受管实例，CallAPI=%d", got)
	}
}

func TestWebHandoffExpiredSessionDoesNotOpenManagedSession(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff, func(o *webRuntimeOptions) {
		o.sessionTTL = 2 * time.Minute
	})
	wsID := s.svc.workspaceIdentity().WorkspaceID
	target := newReadyTarget("managed-inst-exp", wsID)
	handoff.setOpenSession(&fakeManagedSession{target: target}, nil)
	handoff.setProbe(WebManagedStatus{State: WebManagedStateReady, Target: &target})

	s.open()
	cookie, paired, _, _ := s.session(nil)
	s.clock.Advance(3 * time.Minute)

	body, _ := json.Marshal(map[string]string{
		"action":               "switch",
		"expected_instance_id": target.InstanceID,
	})
	resp, raw := s.webHandoffRequest(cookie, paired.CSRF, string(body))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("过期会话 handoff 应 401，实际 status=%d body=%s", resp.StatusCode, raw)
	}
	prob := decodeProblemCode(t, raw)
	if prob.Error.Code != uiprotocol.CodeUnauthenticated {
		t.Fatalf("过期会话错误码=%s，want %s", prob.Error.Code, uiprotocol.CodeUnauthenticated)
	}
	if got := handoff.openCallCount(); got != 0 {
		t.Fatalf("过期会话不得调用 OpenSession，实际=%d", got)
	}

	resp, raw = s.webSessionRequest(cookie)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("过期 /web/session 应 401，实际 status=%d body=%s", resp.StatusCode, raw)
	}
	if got := handoff.openCallCount(); got != 0 {
		t.Fatalf("过期 /web/session 不得调用 OpenSession，实际=%d", got)
	}
}

func TestWebHandoffRejectsWrongProjectTarget(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff)
	wsID := s.svc.workspaceIdentity().WorkspaceID
	wrong := newReadyTarget("managed-inst-other", "ws-other-project")
	handoff.setOpenSession(&fakeManagedSession{target: wrong}, nil)
	// 发现层不应把错工程目标当成同工程就绪目标；本用例只模拟显式交接被错误返回。
	handoff.setProbe(WebManagedStatus{State: WebManagedStateNone, Reason: "当前工程尚未登记受管执行服务"})

	s.open()
	cookie, paired, _, _ := s.session(nil)
	body, _ := json.Marshal(map[string]string{
		"action":               "switch",
		"expected_instance_id": wrong.InstanceID,
	})
	resp, raw := s.webHandoffRequest(cookie, paired.CSRF, string(body))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("错工程目标应 403，实际 status=%d body=%s", resp.StatusCode, raw)
	}
	prob := decodeProblemCode(t, raw)
	if prob.Error.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("错工程错误码=%s，want %s", prob.Error.Code, uiprotocol.CodeAccessDenied)
	}

	openArgs := handoff.openArgsCopy()
	if len(openArgs) != 1 || openArgs[0].localWorkspaceID != wsID {
		t.Fatalf("错工程用例 OpenSession 参数错误：%+v", openArgs)
	}

	// 会话仍停留在原临时实例，不得静默切往错误工程。
	resp, raw = s.webSessionRequest(cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("错工程拒绝后 /web/session status=%d body=%s", resp.StatusCode, raw)
	}
	sessOut := decodeSessionOut(t, raw)
	if sessOut.InstanceID != s.svc.InstanceID() {
		t.Fatalf("错工程拒绝后会话实例=%q，want 本机 %q", sessOut.InstanceID, s.svc.InstanceID())
	}
	if strings.Contains(string(raw), "ws-other-project") {
		t.Fatalf("响应泄漏错误工程标识：%s", raw)
	}
}

func TestWebHandoffRevokePausesAndAllowsExplicitRecovery(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff)
	wsID := s.svc.workspaceIdentity().WorkspaceID
	target := newReadyTarget("managed-inst-revoke", wsID)
	sess := &fakeManagedSession{target: target, expiresAt: s.clock.Now().Add(WebSessionTTL)}
	handoff.setOpenSession(sess, nil)
	handoff.setProbe(WebManagedStatus{State: WebManagedStateReady, Target: &target})

	s.open()
	cookie, paired, _, _ := s.session(nil)
	switchBody, _ := json.Marshal(map[string]string{
		"action":               "switch",
		"expected_instance_id": target.InstanceID,
	})
	resp, raw := s.webHandoffRequest(cookie, paired.CSRF, string(switchBody))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("switch status=%d body=%s", resp.StatusCode, raw)
	}
	switched := decodeHandoffOut(t, raw)

	// 撤回：切回本机、轮换 CSRF、标记暂停并同步注销旧受管会话。
	resp, raw = s.webHandoffRequest(cookie, switched.CSRF, `{"action":"revoke"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", resp.StatusCode, raw)
	}
	revoked := decodeHandoffOut(t, raw)
	if !revoked.Revoked || !revoked.Switched || revoked.InstanceID != s.svc.InstanceID() ||
		revoked.PreviousInstanceID != target.InstanceID {
		t.Fatalf("撤回结果错误：%+v", revoked)
	}
	if revoked.CSRF == "" || revoked.CSRF == switched.CSRF {
		t.Fatalf("撤回必须轮换 CSRF，旧=%q 新=%q", switched.CSRF, revoked.CSRF)
	}
	if revoked.Handoff == nil || revoked.Handoff.State != WebManagedStatePaused {
		t.Fatalf("撤回后提示应为 paused：%+v", revoked.Handoff)
	}
	if got := sess.logoutCnt.Load(); got != 1 {
		t.Fatalf("撤回应注销旧受管会话，logout=%d", got)
	}

	// 撤回后 /web/session 必须显示暂停，且不重新探测为 ready 自动切换。
	resp, raw = s.webSessionRequest(cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("撤回后 /web/session status=%d body=%s", resp.StatusCode, raw)
	}
	sessOut := decodeSessionOut(t, raw)
	if sessOut.InstanceID != s.svc.InstanceID() || sessOut.Handoff == nil || sessOut.Handoff.State != WebManagedStatePaused {
		t.Fatalf("撤回后 /web/session 状态错误：%+v", sessOut)
	}

	// 撤回前 CSRF 的晚到请求必须被拒绝，不得重复注销或重新派发。
	resp, raw = s.webHandoffRequest(cookie, switched.CSRF, `{"action":"revoke"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("旧 CSRF revoke 应 403，实际 status=%d body=%s", resp.StatusCode, raw)
	}
	if got := sess.logoutCnt.Load(); got != 1 {
		t.Fatalf("旧 CSRF 晚到不得重复注销，logout=%d", got)
	}
	if got := handoff.openCallCount(); got != 1 {
		t.Fatalf("旧 CSRF 晚到不得重新 OpenSession，实际=%d", got)
	}

	// 显式手动重连可以恢复，且清掉暂停标记。
	handoff.setOpenSession(sess, nil)
	resp, raw = s.webHandoffRequest(cookie, revoked.CSRF, string(switchBody))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("显式恢复 status=%d body=%s", resp.StatusCode, raw)
	}
	recovered := decodeHandoffOut(t, raw)
	if !recovered.Switched || recovered.InstanceID != target.InstanceID {
		t.Fatalf("显式恢复结果错误：%+v", recovered)
	}
	if got := handoff.openCallCount(); got != 2 {
		t.Fatalf("显式恢复应重新 OpenSession，实际=%d", got)
	}
	resp, raw = s.webSessionRequest(cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("恢复后 /web/session status=%d body=%s", resp.StatusCode, raw)
	}
	sessOut = decodeSessionOut(t, raw)
	if sessOut.InstanceID != target.InstanceID || sessOut.Handoff == nil || sessOut.Handoff.State != WebManagedStateActive {
		t.Fatalf("恢复后 /web/session 状态错误：%+v", sessOut)
	}
}

func TestWebHandoffRejectsUnknownFieldsPathsAndOverlongExpectations(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff)
	wsID := s.svc.workspaceIdentity().WorkspaceID
	target := newReadyTarget("managed-inst-strict", wsID)
	handoff.setOpenSession(&fakeManagedSession{target: target}, nil)
	handoff.setProbe(WebManagedStatus{State: WebManagedStateReady, Target: &target})

	s.open()
	cookie, paired, _, _ := s.session(nil)
	cases := []struct {
		name string
		body string
	}{
		{"unknown-path-and-command", `{"action":"switch","path":"/tmp/should-not-pass","command":"touch /tmp/should-not-pass","backend_token":"secret","expected_instance_id":"managed-inst-strict"}`},
		{"unknown-action", `{"action":"delete"}`},
		{"revoke-with-target", `{"action":"revoke","expected_instance_id":"managed-inst-strict"}`},
		{"overlong-instance", `{"action":"switch","expected_instance_id":"` + strings.Repeat("a", 129) + `"}`},
		{"overlong-config", `{"action":"switch","expected_config_revision":"` + strings.Repeat("b", 129) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := s.webHandoffRequest(cookie, paired.CSRF, tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
			}
			prob := decodeProblemCode(t, raw)
			if prob.Error.Code != uiprotocol.CodeInvalidArgument {
				t.Fatalf("错误码=%s，want %s", prob.Error.Code, uiprotocol.CodeInvalidArgument)
			}
			if strings.Contains(string(raw), "/tmp/should-not-pass") || strings.Contains(string(raw), "backend_token") {
				t.Fatalf("响应不得回显路径或凭据字段：%s", raw)
			}
		})
	}
	if got := handoff.openCallCount(); got != 0 {
		t.Fatalf("非法请求不得调用 OpenSession，实际=%d", got)
	}
}

func TestGuardWebExpectedInstanceID(t *testing.T) {
	cases := []struct {
		name    string
		args    string
		bound   string
		wantErr bool
	}{
		{name: "matching", args: `{"expected_backend_instance_id":"inst-a"}`, bound: "inst-a"},
		{name: "empty-expected", args: `{"expected_backend_instance_id":""}`, bound: "inst-a"},
		{name: "absent", args: `{"foo":"bar"}`, bound: "inst-a"},
		{name: "mismatch", args: `{"expected_backend_instance_id":"inst-b"}`, bound: "inst-a", wantErr: true},
		{name: "case-variant", args: `{"expected_backend_instance_id":"INST-A"}`, bound: "inst-a", wantErr: true},
		{name: "non-string", args: `{"expected_backend_instance_id":123}`, bound: "inst-a", wantErr: true},
		{name: "duplicate", args: `{"expected_backend_instance_id":"inst-a","expected_backend_instance_id":"inst-b"}`, bound: "inst-a", wantErr: true},
		{name: "empty-bound-allows", args: `{"expected_backend_instance_id":"inst-b"}`, bound: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prob := guardWebExpectedInstanceID([]byte(tc.args), tc.bound)
			if tc.wantErr && prob == nil {
				t.Fatalf("应拒绝：%s", tc.args)
			}
			if !tc.wantErr && prob != nil {
				t.Fatalf("不应拒绝：%s prob=%+v", tc.args, prob)
			}
			if prob != nil && prob.Code != uiprotocol.CodeBackendChanged && tc.name != "non-string" && tc.name != "duplicate" {
				t.Fatalf("错误码=%s", prob.Code)
			}
		})
	}
}

func TestWebHandoffHintSanitizesWhitespace(t *testing.T) {
	st := WebManagedStatus{
		State:  "  ready  ",
		Reason: "  原因  ",
		Target: &WebManagedTarget{
			InstanceID:     "  inst-1  ",
			WorkspaceID:    "  ws-1  ",
			ConfigRevision: "  cfg-1  ",
			ExecutionReady: true,
		},
	}
	hint := webHandoffHintFromStatus(st)
	if hint.State != "ready" || hint.Reason != "原因" || hint.TargetInstance != "inst-1" ||
		hint.WorkspaceID != "ws-1" || hint.ConfigRevision != "cfg-1" || !hint.ExecutionReady {
		t.Fatalf("提示清洗错误：%+v", hint)
	}
	empty := webHandoffHintFromStatus(WebManagedStatus{})
	if empty.State != WebManagedStateNone {
		t.Fatalf("空状态应为 none，实际 %q", empty.State)
	}
}
