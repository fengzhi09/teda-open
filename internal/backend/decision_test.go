package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/decision"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const decisionTestToken = "dec-token-01234567"

type stubDecisionEngine struct {
	mu           sync.Mutex
	calls        int
	closed       int
	lastIn       decision.Input
	lastDeadline time.Time
	hasDeadline  bool
	proposeFn    func(ctx context.Context, in decision.Input) (decision.Result, error)
}

func (e *stubDecisionEngine) Propose(ctx context.Context, in decision.Input) (decision.Result, error) {
	e.mu.Lock()
	e.calls++
	e.lastIn = in
	e.lastDeadline, e.hasDeadline = ctx.Deadline()
	fn := e.proposeFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, in)
	}
	return decision.Result{}, nil
}

func (e *stubDecisionEngine) Close() {
	e.mu.Lock()
	e.closed++
	e.mu.Unlock()
}

func (e *stubDecisionEngine) stats() (calls, closed int, in decision.Input, hasDeadline bool, deadline time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls, e.closed, e.lastIn, e.hasDeadline, e.lastDeadline
}

type decisionHarness struct {
	svc    *Service
	stub   *stubDecisionEngine
	server *httptest.Server
	client *uiclient.Client
}

func newDecisionHarness(t *testing.T, fn func(ctx context.Context, in decision.Input) (decision.Result, error)) *decisionHarness {
	t.Helper()
	svc, err := New(Config{Workspace: t.TempDir(), Token: decisionTestToken})
	if err != nil {
		t.Fatal(err)
	}
	stub := &stubDecisionEngine{proposeFn: fn}
	svc.decisionTestCaller = stub
	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(func() {
		server.Close()
		svc.Close()
	})
	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: decisionTestToken})
	if err != nil {
		t.Fatal(err)
	}
	return &decisionHarness{svc: svc, stub: stub, server: server, client: client}
}

func postDecisionRaw(t *testing.T, url, args, token string) (int, map[string]any, string) {
	t.Helper()
	body, err := json.Marshal(uiprotocol.Request{
		FuncName: uiprotocol.FuncDecisionPropose,
		FuncAuth: token,
		FuncArgs: json.RawMessage(args),
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(url+"/api/func_routes", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON：%v body=%s", err, buf.String())
	}
	return resp.StatusCode, out, buf.String()
}

func TestDecisionErrorMappingAndNoSecretLeak(t *testing.T) {
	const leakMarker = "/secret/internal/model/path-token-xyz"
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		retryable  bool
	}{
		{"invalid", fmt.Errorf("%w: %s", decision.ErrInvalid, leakMarker), http.StatusBadRequest, uiprotocol.CodeInvalidArgument, false},
		{"unavailable", fmt.Errorf("%w: %s", decision.ErrUnavailable, leakMarker), http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, true},
		{"timeout", fmt.Errorf("%w: %w: %s", decision.ErrUnavailable, context.DeadlineExceeded, leakMarker), http.StatusServiceUnavailable, uiprotocol.CodeTimeout, true},
		{"canceled", fmt.Errorf("%w: %s", context.Canceled, leakMarker), 499, uiprotocol.CodeCanceled, true},
		{"unknown", errors.New("unexpected " + leakMarker), http.StatusInternalServerError, uiprotocol.CodeInternal, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDecisionHarness(t, func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{}, tc.err
			})
			args := fmt.Sprintf(`{"api_version":"1","request_id":"dec-err","expected_backend_instance_id":%q,"state":"s","questions":{"q":{"type":"noul","instructions":"成立吗？"}}}`, h.svc.InstanceID())
			status, out, bodyText := postDecisionRaw(t, h.server.URL, args, decisionTestToken)
			if status != tc.wantStatus || codeOf(out) != tc.wantCode {
				t.Fatalf("错误映射不符合预期：got=(%d,%s) want=(%d,%s) body=%s", status, codeOf(out), tc.wantStatus, tc.wantCode, bodyText)
			}
			rawErr, _ := json.Marshal(out["error"])
			var prob uiprotocol.Problem
			_ = json.Unmarshal(rawErr, &prob)
			if prob.Retryable != tc.retryable {
				t.Fatalf("retryable 不符合预期：got=%v want=%v", prob.Retryable, tc.retryable)
			}
			if strings.Contains(bodyText, leakMarker) {
				t.Fatalf("错误响应不得泄漏底层错误细节：%s", bodyText)
			}
		})
	}
}

func TestDecisionServiceCloseClosesEngineAndBlocksFurtherCalls(t *testing.T) {
	svc, err := New(Config{Workspace: t.TempDir(), Token: decisionTestToken})
	if err != nil {
		t.Fatal(err)
	}
	if svc.decision == nil {
		t.Fatal("Service 必须持有默认 decision.Engine")
	}
	stub := &stubDecisionEngine{}
	svc.decisionTestCaller = stub

	svc.Close()

	_, closed, _, _, _ := stub.stats()
	if closed != 1 {
		t.Fatalf("Service.Close 必须调用决策引擎 Close()，实际 %d 次", closed)
	}

	rawArgs := json.RawMessage(fmt.Sprintf(
		`{"api_version":"1","request_id":"dec-closed","expected_backend_instance_id":%q,"state":"s","questions":{"q":{"type":"noul","instructions":"成立吗？"}}}`,
		svc.InstanceID(),
	))
	_, prob, _ := svc.Dispatch(context.Background(), uiprotocol.Request{
		FuncName: uiprotocol.FuncDecisionPropose,
		FuncArgs: rawArgs,
	})
	if prob == nil || prob.Code != uiprotocol.CodeInvalidState {
		t.Fatalf("后台关闭后调用应报 InvalidState，得到 %+v", prob)
	}
	calls, _, _, _, _ := stub.stats()
	if calls != 0 {
		t.Fatalf("后台关闭后不得再调用决策引擎，实际 %d 次", calls)
	}
}

func TestDecisionDefaultEngineZeroValueSafeWithoutStub(t *testing.T) {
	svc, err := New(Config{Workspace: t.TempDir(), Token: decisionTestToken})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	if svc.decision == nil {
		t.Fatal("未注入 stub 时 Service 必须持有零值可用的 decision.Engine")
	}
	// 无效输入在协议层拦截，不触发冷启动或联网。
	rawArgs := json.RawMessage(fmt.Sprintf(
		`{"api_version":"1","request_id":"dec-invalid","expected_backend_instance_id":%q,"state":"","questions":{}}`,
		svc.InstanceID(),
	))
	_, prob, _ := svc.Dispatch(context.Background(), uiprotocol.Request{
		FuncName: uiprotocol.FuncDecisionPropose,
		FuncArgs: rawArgs,
	})
	if prob == nil || prob.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("无效输入应返回 InvalidArgument，得到 %+v", prob)
	}
}
