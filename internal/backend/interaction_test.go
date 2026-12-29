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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/sessioncatalog"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const interactionTestToken = "inter-test-tok-123456"

// synthInteractionDriver 是受控动作测试专用合成驱动，绝不触碰真实浏览器或桌面主机。
type synthInteractionDriver struct {
	desc interaction.DriverDescriptor

	mu          sync.Mutex
	observeHook func(ctx context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error)
	executeHook func(ctx context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error)
	verifyHook  func(ctx context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error)
	cancelHook  func(ctx context.Context, req interaction.CancelRequest) (interaction.CancelResult, error)

	observeCalls atomic.Int32
	executeCalls atomic.Int32
	verifyCalls  atomic.Int32
	cancelCalls  atomic.Int32
	lastExecReq  interaction.ExecuteRequest
}

func newSynthBrowserDriver(id, version, inst string) *synthInteractionDriver {
	return &synthInteractionDriver{
		desc: interaction.DriverDescriptor{
			ID:         id,
			Kind:       interaction.DriverSynthetic,
			Version:    version,
			InstanceID: inst,
			Title:      "合成浏览器驱动",
			Summary:    "隔离测试专用站点动作驱动",
			Actions: []interaction.ActionKind{
				interaction.ActionRead,
				interaction.ActionScreenshot,
				interaction.ActionClick,
				interaction.ActionInput,
				interaction.ActionNavigate,
				interaction.ActionVerify,
			},
			Scopes: []interaction.Scope{
				interaction.ScopeObserve,
				interaction.ScopeScreenshot,
				interaction.ScopeInteract,
			},
		},
	}
}

func newSynthWindowDriver(id, version, inst string) *synthInteractionDriver {
	return &synthInteractionDriver{
		desc: interaction.DriverDescriptor{
			ID:         id,
			Kind:       interaction.DriverSynthetic,
			Version:    version,
			InstanceID: inst,
			Title:      "合成桌面窗口驱动",
			Summary:    "隔离测试专用应用窗口动作驱动",
			Actions: []interaction.ActionKind{
				interaction.ActionRead,
				interaction.ActionClick,
				interaction.ActionVerify,
			},
			Scopes: []interaction.Scope{
				interaction.ScopeObserve,
				interaction.ScopeInteract,
			},
		},
	}
}

func (d *synthInteractionDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *synthInteractionDriver) Observe(ctx context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	d.observeCalls.Add(1)
	d.mu.Lock()
	hook := d.observeHook
	d.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "前置只读观察一致",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "text/plain; charset=utf-8",
			Data:      []byte("before-observe-snapshot"),
			Summary:   "执行前观察快照",
		},
	}, nil
}

func (d *synthInteractionDriver) Execute(ctx context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.executeCalls.Add(1)
	d.mu.Lock()
	d.lastExecReq = req
	hook := d.executeHook
	d.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	var ev []interaction.EvidencePayload
	if req.Action == interaction.ActionScreenshot {
		ev = append(ev, interaction.EvidencePayload{
			Kind:      interaction.EvidenceScreenshot,
			MediaType: "image/png",
			Data:      []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 'S', 'Y', 'N', 'T', 'H'},
			Summary:   "合成局部截图",
		})
	} else {
		ev = append(ev, interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "text/plain; charset=utf-8",
			Data:      []byte("after-exec-ok"),
			Summary:   "执行后观察快照",
		})
	}
	return interaction.ExecuteResult{
		DriverReceiptID: "drv-rcp-" + req.ClaimID,
		Applied:         true,
		Summary:         "合成驱动执行完成",
		Evidence:        ev,
	}, nil
}

func (d *synthInteractionDriver) Verify(ctx context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	d.verifyCalls.Add(1)
	d.mu.Lock()
	hook := d.verifyHook
	d.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return interaction.VerifyResult{
		Verified:        true,
		AppliedObserved: true,
		Summary:         "只读核验通过",
		Assertions: []interaction.AssertionResult{{
			ID:          "a1",
			Kind:        "control_state",
			ControlID:   req.Control.ControlID,
			Passed:      true,
			Summary:     "控件状态已变更",
			EvaluatedAt: time.Now().UTC(),
		}},
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(`{"verified":true}`),
			Summary:   "核验观察数据",
		},
	}, nil
}

func (d *synthInteractionDriver) Cancel(ctx context.Context, req interaction.CancelRequest) (interaction.CancelResult, error) {
	d.cancelCalls.Add(1)
	d.mu.Lock()
	hook := d.cancelHook
	d.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return interaction.CancelResult{Acknowledged: true, Stopped: true, Detail: "合成驱动已停止"}, nil
}

func (d *synthInteractionDriver) counts() (obs, exec, ver, cancel int32) {
	return d.observeCalls.Load(), d.executeCalls.Load(), d.verifyCalls.Load(), d.cancelCalls.Load()
}

type interactionHarness struct {
	t         *testing.T
	wsDir     string
	stateDir  string
	budget    string
	svc       *Service
	srv       *http.Server
	addr      string
	origin    string
	tui       *uiclient.Client
	httpCli   *http.Client
	webCookie *http.Cookie
	webCSRF   string
	clock     *webTestClock
}

func newInteractionHarness(t *testing.T, wsDir, stateDir, workspaceID string, drivers ...interaction.Driver) *interactionHarness {
	t.Helper()
	if wsDir == "" {
		wsDir = t.TempDir()
	}
	if stateDir == "" {
		stateDir = t.TempDir()
	}
	budgetPath := filepath.Join(t.TempDir(), "budget.json")
	clock := newWebTestClock(time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC))

	cfg := Config{
		Workspace:          wsDir,
		WorkspaceID:        workspaceID,
		Token:              interactionTestToken,
		StateDir:           stateDir,
		BudgetSettingsPath: budgetPath,
		Providers:          []sessioncatalog.Provider{webStubProvider{}},
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		BoardOptions:       []goalbook.Option{goalbook.WithClock(clock.Now)},
		InteractionDrivers: drivers,
	}
	if len(drivers) > 0 {
		cfg.Interaction = &InteractionConfig{
			DefaultActionTimeout: 10 * time.Second,
			MaxActionTimeout:     30 * time.Second,
			Now:                  clock.Now,
		}
	}

	svc, err := New(cfg)
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		svc.Close()
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	webOpts := defaultWebRuntimeOptions()
	webOpts.now = clock.Now

	srv := &http.Server{
		Handler:           svc.newHandler(HandlerOptions{Address: addr}, webOpts),
		ReadHeaderTimeout: ReadTimeout,
		ReadTimeout:       ReadTimeout,
	}
	go func() { _ = srv.Serve(ln) }()

	origin := "http://" + addr
	tui, err := uiclient.New(uiclient.Config{
		URL:        origin,
		Token:      interactionTestToken,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		_ = srv.Close()
		svc.Close()
		t.Fatalf("uiclient.New: %v", err)
	}
	h := &interactionHarness{
		t:        t,
		wsDir:    wsDir,
		stateDir: stateDir,
		budget:   budgetPath,
		svc:      svc,
		srv:      srv,
		addr:     addr,
		origin:   origin,
		tui:      tui,
		httpCli:  &http.Client{Timeout: 10 * time.Second},
		clock:    clock,
	}
	h.pairWeb()
	t.Cleanup(h.close)
	return h
}

func (h *interactionHarness) close() {
	if h.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = h.srv.Shutdown(ctx)
		h.srv = nil
	}
	if h.httpCli != nil {
		h.httpCli.CloseIdleConnections()
	}
	if h.svc != nil {
		h.svc.Close()
		h.svc = nil
	}
}

func (h *interactionHarness) pairWeb() {
	h.t.Helper()
	_, err := h.tui.OpenWeb(context.Background())
	if err != nil {
		h.t.Fatalf("OpenWeb: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, h.origin+"/web/session", strings.NewReader("{}"))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", h.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := h.httpCli.Do(req)
	if err != nil {
		h.t.Fatalf("POST /web/session: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("POST /web/session failed: %d %s", resp.StatusCode, raw)
	}
	var paired WebSessionOut
	if err := uiprotocol.DecodeStrict(raw, &paired); err != nil {
		h.t.Fatalf("decode WebSessionOut: %v", err)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 {
		h.t.Fatalf("expected 1 session cookie, got %d", len(cookies))
	}
	h.webCookie = cookies[0]
	h.webCSRF = paired.CSRF
}

func (h *interactionHarness) callWebRaw(funcName string, funcArgs any) (int, []byte) {
	h.t.Helper()
	argsMap := map[string]any{}
	if funcArgs != nil {
		b, err := json.Marshal(funcArgs)
		if err != nil {
			h.t.Fatal(err)
		}
		if err := json.Unmarshal(b, &argsMap); err != nil {
			h.t.Fatal(err)
		}
	}
	argsMap["api_version"] = uiprotocol.APIVersion
	argsMap["request_id"] = "web-" + randomHex(6)
	rawArgs, _ := json.Marshal(argsMap)
	envBytes, _ := json.Marshal(map[string]any{
		"func_name": funcName,
		"func_args": json.RawMessage(rawArgs),
	})
	req, err := http.NewRequest(http.MethodPost, h.origin+"/web/api", bytes.NewReader(envBytes))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", h.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Cookie", h.webCookie.Name+"="+h.webCookie.Value)
	req.Header.Set(WebCSRFHeader, h.webCSRF)
	resp, err := h.httpCli.Do(req)
	if err != nil {
		h.t.Fatalf("POST /web/api %s: %v", funcName, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func callWebOK[Out any](h *interactionHarness, funcName string, funcArgs any) Out {
	h.t.Helper()
	status, raw := h.callWebRaw(funcName, funcArgs)
	if status != http.StatusOK {
		h.t.Fatalf("web %s 期望 200，实际 %d body=%s", funcName, status, raw)
	}
	var out Out
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		h.t.Fatalf("web %s DecodeStrict 失败：%v\nbody=%s", funcName, err, raw)
	}
	return out
}

func (h *interactionHarness) createGoal(title string) (goalID string, rev uint64) {
	h.t.Helper()
	ctx := context.Background()
	topic, err := h.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-topic-" + randomHex(4),
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "议题-" + title,
	})
	if err != nil || len(topic.Topics) == 0 {
		h.t.Fatalf("create topic: out=%+v err=%v", topic, err)
	}
	topicID := topic.Topics[len(topic.Topics)-1].ID
	goalOut, err := h.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-goal-" + randomHex(4),
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   topicID,
		Title:     title,
		Objective: "受控动作测试目标",
	})
	if err != nil || len(goalOut.Goals) == 0 {
		h.t.Fatalf("create goal: out=%+v err=%v", goalOut, err)
	}
	for _, g := range goalOut.Goals {
		if g.Title == title {
			return g.ID, g.Revision
		}
	}
	h.t.Fatalf("未找到刚创建的目标 %q: %+v", title, goalOut.Goals)
	return "", 0
}

func (h *interactionHarness) waitReceipt(goalID, proposalID string, pred func(uiprotocol.InteractionReceipt) bool) uiprotocol.InteractionReceipt {
	h.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		out, err := h.tui.InteractionGet(context.Background(), uiprotocol.InteractionGetArgs{
			GoalID:     goalID,
			ProposalID: proposalID,
		})
		if err == nil && len(out.Receipts) > 0 && pred(out.Receipts[0]) {
			return out.Receipts[0]
		}
		time.Sleep(25 * time.Millisecond)
	}
	h.t.Fatalf("等待提案 %s 回执满足条件超时", proposalID)
	return uiprotocol.InteractionReceipt{}
}

func requireUIClientCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %s，实际成功", wantCode)
	}
	var uerr *uiclient.Error
	if !errors.As(err, &uerr) {
		t.Fatalf("期望 *uiclient.Error(%s)，实际 %T: %v", wantCode, err, err)
	}
	if uerr.Code != wantCode {
		t.Fatalf("期望错误码 %s，实际 %s (%s)", wantCode, uerr.Code, uerr.Message)
	}
}

func TestInteractionCapabilitiesWithoutDriversAndNoFakeExecution(t *testing.T) {
	h := newInteractionHarness(t, "", "", "ws-nodrv")
	ctx := context.Background()

	// 1. TUI 与 Web 在 0 驱动时均可正常查询能力与动作状态，且基本功能（board/budget）不受影响。
	var tuiCaps uiprotocol.CapabilitiesOut
	if err := h.tui.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &tuiCaps); err != nil {
		t.Fatalf("TUI capabilities: %v", err)
	}
	if tuiCaps.Interaction == nil || !tuiCaps.Interaction.Available || tuiCaps.Interaction.ExecutionAvailable || tuiCaps.Interaction.DriverCount != 0 || tuiCaps.Interaction.Reason == "" {
		t.Fatalf("无驱动时 TUI capabilities.interaction 异常：%+v", tuiCaps.Interaction)
	}

	webCaps := callWebOK[uiprotocol.CapabilitiesOut](h, uiprotocol.FuncCapabilitiesGet, nil)
	if webCaps.Interaction == nil || !webCaps.Interaction.Available || webCaps.Interaction.ExecutionAvailable || webCaps.Interaction.DriverCount != 0 {
		t.Fatalf("无驱动时 Web capabilities.interaction 异常：%+v", webCaps.Interaction)
	}

	tuiGet, err := h.tui.InteractionGet(ctx, uiprotocol.InteractionGetArgs{})
	if err != nil || !tuiGet.Capabilities.Available || tuiGet.Capabilities.ExecutionAvailable || len(tuiGet.Drivers) != 0 {
		t.Fatalf("无驱动时 TUI ui.interaction.get 异常：out=%+v err=%v", tuiGet, err)
	}
	webGet := callWebOK[uiprotocol.InteractionGetOut](h, uiprotocol.FuncInteractionGet, uiprotocol.InteractionGetArgs{})
	if !webGet.Capabilities.Available || webGet.Capabilities.ExecutionAvailable || len(webGet.Drivers) != 0 {
		t.Fatalf("无驱动时 Web ui.interaction.get 异常：%+v", webGet)
	}

	// 2. 修订 1 旧客户端仍可严格解码 capabilities（不含 interaction），调用新函数报 VersionUnsupported。
	status, rawLegCaps := postRawRevision(t, h.origin, uiprotocol.FuncCapabilitiesGet, `{"api_version":"1","request_id":"leg-c"}`, interactionTestToken)
	var legCaps revision1CapabilitiesOut
	if status != http.StatusOK || uiprotocol.DecodeStrict(rawLegCaps, &legCaps) != nil {
		t.Fatalf("修订 1 capabilities 兼容破坏：status=%d body=%s", status, rawLegCaps)
	}
	status, rawLegInter := postRawRevision(t, h.origin, uiprotocol.FuncInteractionGet, `{"api_version":"1","request_id":"leg-i"}`, interactionTestToken)
	if status != http.StatusBadRequest || rawProblemCode(t, rawLegInter) != uiprotocol.CodeVersionUnsupported {
		t.Fatalf("修订 1 调用 ui.interaction.get 应报 VersionUnsupported：status=%d body=%s", status, rawLegInter)
	}

	// 3. 无驱动时不能假执行：提出动作明确报 CapabilityUnavailable。
	goalID, rev := h.createGoal("无驱动核验")
	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-nodrv-prop", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               "drv-missing",
		DriverVersion:          "1.0.0",
		Target:                 uiprotocol.InteractionTargetRef{Kind: uiprotocol.InteractionTargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/order"},
		Control:                uiprotocol.InteractionControlRef{ControlID: "btn-1", Role: "button", Locator: "#ok"},
		Action:                 uiprotocol.InteractionActionClick,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "点击确认"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeCapabilityUnavailable)

	// 4. Web 白名单仍严格禁止任意文件/来源读取。
	for _, forbidden := range []string{uiprotocol.FuncSourcesList, uiprotocol.FuncContentView, uiprotocol.FuncSessionOpen} {
		st, raw := h.callWebRaw(forbidden, map[string]any{})
		if st != http.StatusForbidden || rawProblemCode(t, raw) != uiprotocol.CodeAccessDenied {
			t.Fatalf("Web 不得调用 %s：status=%d body=%s", forbidden, st, raw)
		}
	}
}
