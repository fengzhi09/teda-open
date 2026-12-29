package suitemcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/backend"
	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/interactionbridge"
	"teda/internal/interactionmcp"
	"teda/internal/resourceapi"
	"teda/internal/suitemcp"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const testNativeBackendToken = "suite-native-tok-12345"

type testClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newTestClock(t0 time.Time) *testClock { return &testClock{cur: t0.UTC()} }
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

type synthDriver struct {
	desc         interaction.DriverDescriptor
	observeCalls atomic.Int32
	executeCalls atomic.Int32
	verifyCalls  atomic.Int32
	cancelCalls  atomic.Int32
}

func newSynthDriver(id string, kind interaction.DriverKind, version, inst string) *synthDriver {
	return &synthDriver{
		desc: interaction.DriverDescriptor{
			ID:         id,
			Kind:       kind,
			Version:    version,
			InstanceID: inst,
			Title:      "合成测试驱动 " + id,
			Summary:    "隔离合成测试专用，不触碰真实浏览器或桌面",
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

func (d *synthDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *synthDriver) Observe(_ context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	d.observeCalls.Add(1)
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "合成只读观察完成",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "text/plain; charset=utf-8",
			Data:      []byte("SYNTHETIC_OBS_BODY_NEVER_LEAK_TO_MODEL"),
			Summary:   "执行前观察快照",
		},
	}, nil
}

func (d *synthDriver) Execute(_ context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.executeCalls.Add(1)
	return interaction.ExecuteResult{
		DriverReceiptID: "drv-rcpt-" + req.ClaimID,
		Applied:         true,
		Summary:         "合成动作执行成功",
		Evidence: []interaction.EvidencePayload{
			{
				Kind:      interaction.EvidenceScreenshot,
				MediaType: "image/png",
				Data:      []byte("\x89PNG\r\n\x1a\nPRIVATE_SCREENSHOT_BYTES_SECRET_999"),
				Summary:   "执行后私有截图证据",
			},
		},
	}, nil
}

func (d *synthDriver) Verify(_ context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	d.verifyCalls.Add(1)
	return interaction.VerifyResult{
		Verified:        true,
		AppliedObserved: true,
		Summary:         "核对通过",
		Assertions: []interaction.AssertionResult{
			{
				ID:          "a1",
				Kind:        "control_state",
				ControlID:   req.Control.ControlID,
				Passed:      true,
				Summary:     "控件状态核验通过",
				ActualHash:  "sha256:ok",
				EvaluatedAt: time.Now().UTC(),
			},
		},
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(`{"verified":true}`),
			Summary:   "核验观察数据",
		},
	}, nil
}

func (d *synthDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	d.cancelCalls.Add(1)
	return interaction.CancelResult{Acknowledged: true, Stopped: true, Detail: "合成驱动已停止"}, nil
}

func (d *synthDriver) totalCalls() int32 {
	return d.observeCalls.Load() + d.executeCalls.Load() + d.verifyCalls.Load() + d.cancelCalls.Load()
}

type realBackendFixture struct {
	t              *testing.T
	wsDir          string
	stateDir       string
	wsID           string
	clock          *testClock
	svc            *backend.Service
	srv            *http.Server
	origin         string
	nativeConnPath string
	tui            *uiclient.Client
	webCookie      *http.Cookie
	webCSRF        string
	goalID         string
	goalRev        uint64
	specRev        uint64
}

func newRealBackendFixture(t *testing.T, drivers ...interaction.Driver) *realBackendFixture {
	t.Helper()
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	stateDir := filepath.Join(base, "state")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsID, err := suitemcp.WorkspaceID(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	clock := newTestClock(time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))

	cfg := backend.Config{
		Workspace:          wsDir,
		Token:              testNativeBackendToken,
		StateDir:           stateDir,
		BudgetSettingsPath: filepath.Join(base, "budget.json"),
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		BoardOptions:       []goalbook.Option{goalbook.WithClock(clock.Now)},
		InteractionDrivers: drivers,
		Interaction: &backend.InteractionConfig{
			DefaultActionTimeout: 10 * time.Second,
			MaxActionTimeout:     30 * time.Second,
			Now:                  clock.Now,
		},
	}
	svc, err := backend.New(cfg)
	if err != nil {
		t.Fatalf("backend.New 失败: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		svc.Close()
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	srv := &http.Server{
		Handler:           svc.Handler(backend.HandlerOptions{Address: addr}),
		ReadHeaderTimeout: backend.ReadTimeout,
		ReadTimeout:       backend.ReadTimeout,
	}
	go func() { _ = srv.Serve(ln) }()

	origin := "http://" + addr
	nativeConnPath := filepath.Join(base, "connection.json")
	if err := interactionbridge.WritePrivateJSONFile(nativeConnPath, interactionbridge.NativeConnection{
		URL:               origin,
		Token:             testNativeBackendToken,
		BackendInstanceID: svc.InstanceID(),
	}); err != nil {
		t.Fatal(err)
	}
	tui, err := uiclient.New(uiclient.Config{
		URL:        origin,
		Token:      testNativeBackendToken,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	fx := &realBackendFixture{
		t:              t,
		wsDir:          wsDir,
		stateDir:       stateDir,
		wsID:           wsID,
		clock:          clock,
		svc:            svc,
		srv:            srv,
		origin:         origin,
		nativeConnPath: nativeConnPath,
		tui:            tui,
	}
	t.Cleanup(fx.close)
	fx.pairWeb()
	fx.createCodingGoal("产品 MCP 联调测试目标")
	return fx
}

func (fx *realBackendFixture) close() {
	if fx.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = fx.srv.Shutdown(ctx)
		fx.srv = nil
	}
	if fx.svc != nil {
		fx.svc.Close()
		fx.svc = nil
	}
}

func (fx *realBackendFixture) pairWeb() {
	fx.t.Helper()
	_, err := fx.tui.OpenWeb(context.Background())
	if err != nil {
		fx.t.Fatalf("签发网页配对码失败: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, fx.origin+"/web/session", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", fx.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fx.t.Fatalf("网页配对失败: %d", resp.StatusCode)
	}
	var out backend.WebSessionOut
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		fx.t.Fatal(err)
	}
	fx.webCSRF = out.CSRF
	for _, c := range resp.Cookies() {
		if strings.HasPrefix(c.Name, "teda_web_") {
			fx.webCookie = c
		}
	}
	if fx.webCookie == nil {
		fx.t.Fatal("网页配对未返回会话 Cookie")
	}
}

func (fx *realBackendFixture) callWeb(funcName string, funcArgs any, dst any) int {
	fx.t.Helper()
	rawArgs, _ := json.Marshal(funcArgs)
	var m map[string]any
	_ = json.Unmarshal(rawArgs, &m)
	m["api_version"] = uiprotocol.APIVersion
	m["request_id"] = "req-web-" + genToken(fx.t)[:12]
	finalArgs, _ := json.Marshal(m)
	env, _ := json.Marshal(map[string]any{
		"func_name": funcName,
		"func_args": json.RawMessage(finalArgs),
	})
	req, _ := http.NewRequest(http.MethodPost, fx.origin+"/web/api", bytes.NewReader(env))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", fx.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(backend.WebCSRFHeader, fx.webCSRF)
	req.AddCookie(fx.webCookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK && dst != nil {
		if err := json.Unmarshal(raw, dst); err != nil {
			fx.t.Fatalf("解析网页响应 %s 失败: %v body=%s", funcName, err, string(raw))
		}
	}
	return resp.StatusCode
}

func (fx *realBackendFixture) createCodingGoal(title string) {
	fx.t.Helper()
	ctx := context.Background()
	board1, err := fx.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-topic-1",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "T58 产品联测主题",
	})
	if err != nil {
		fx.t.Fatalf("创建主题失败: %v", err)
	}
	board2, err := fx.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-goal-1",
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   board1.Topics[0].ID,
		Title:     title,
		SuiteID:   builtins.SuiteCodingID,
	})
	if err != nil {
		fx.t.Fatalf("创建编码目标失败: %v", err)
	}
	g := board2.Goals[0]
	fx.goalID = g.ID
	fx.goalRev = g.Revision
	fx.specRev = g.SpecRevision
}

func (fx *realBackendFixture) issueBridgeFile(allowPropose, allowReceipt bool, allowedDrivers []string, ttlSec int) (interactionbridge.IssueLeaseResponse, string) {
	fx.t.Helper()
	lease, cf, err := interactionbridge.IssueLeaseFromConnectionFile(context.Background(), fx.nativeConnPath, interactionbridge.IssueLeaseRequest{
		WorkspaceID:    fx.wsID,
		GoalID:         fx.goalID,
		GoalRevision:   fx.goalRev,
		RunID:          "run-e2e-1",
		StepID:         "step-e2e-1",
		ClientID:       "teda-mcp-e2e",
		AllowPropose:   allowPropose,
		AllowReceipt:   allowReceipt,
		AllowedDrivers: allowedDrivers,
		TTLSeconds:     ttlSec,
	})
	if err != nil {
		fx.t.Fatalf("签发受控动作桥接租约失败: %v", err)
	}
	p := filepath.Join(fx.t.TempDir(), "interaction-bridge.json")
	if err := interactionbridge.WriteConnectionFile(p, cf); err != nil {
		fx.t.Fatal(err)
	}
	return lease, p
}

func (fx *realBackendFixture) writeGoalBinding() string {
	fx.t.Helper()
	p := filepath.Join(fx.t.TempDir(), "goal-binding.json")
	writeBindingFile(fx.t, p, suitemcp.ActiveBinding{
		Workspace:       fx.wsDir,
		WorkspaceID:     fx.wsID,
		GoalID:          fx.goalID,
		GoalRevision:    fx.goalRev,
		SpecRevision:    fx.specRev,
		SuiteID:         builtins.SuiteCodingID,
		SuiteRevision:   "1",
		PackageRevision: 1,
		InvocationID:    "inv-e2e-1",
	})
	return p
}

func (fx *realBackendFixture) waitReceiptSucceeded(goalID, proposalID string) uiprotocol.InteractionReceipt {
	fx.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, err := fx.tui.InteractionGet(context.Background(), uiprotocol.InteractionGetArgs{
			GoalID:     goalID,
			ProposalID: proposalID,
		})
		if err == nil {
			for _, r := range out.Receipts {
				if r.ProposalID == proposalID && r.Status == string(interaction.ReceiptSucceeded) {
					return r
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	fx.t.Fatalf("等待提案 %s 执行回执超时", proposalID)
	return uiprotocol.InteractionReceipt{}
}

func TestInteractionMCP_RealBackend_BothTransports_DiscoverProposeApproveRejectAndReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 启动无驱动的真实本机后台，先验证“未装驱动仍能发现说明与缺口”。
	fx := newRealBackendFixture(t)
	_, bridgePath := fx.issueBridgeFile(true, true, nil, 600)
	goalBindPath := fx.writeGoalBinding()
	mcpTok := genToken(t)

	rt, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceDir: fx.wsDir,
		StateDir:     fx.stateDir,
		BindingFile:  goalBindPath,
		Token:        mcpTok,
		Logger:       discardLogger(),
		Now:          fx.clock.Now,
		Interaction: &suitemcp.InteractionConfig{
			ConnectionFile: bridgePath,
		},
	})
	if err != nil {
		t.Fatalf("suitemcp.Open(含受控动作桥接) 失败: %v", err)
	}
	defer func() { _ = rt.Close() }()

	clients := connectBothTransports(t, ctx, rt, mcpTok)
	catalog, err := interactionmcp.ToolDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	transports := []struct {
		name string
		sess *mcp.ClientSession
	}{
		{"stdio", clients.stdioSess},
		{"streamable_http", clients.httpSess},
	}

	// 1. 核对工具面：仅暴露发现、提案、回执三工具，绝不暴露授权、批准、执行、停止、核对或取证据原文。
	for _, tr := range transports {
		tl, err := tr.sess.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("[%s] ListTools 失败: %v", tr.name, err)
		}
		var interactionTools []string
		for _, tool := range tl.Tools {
			if strings.HasPrefix(tool.Name, "teda_interaction_") {
				interactionTools = append(interactionTools, tool.Name)
			}
		}
		slices.Sort(interactionTools)
		want := []string{interactionmcp.ToolDiscover, interactionmcp.ToolPropose, interactionmcp.ToolReceipt}
		assertListedCatalogDefinitions(t, tl.Tools, catalog, want...)
		if !slices.Equal(interactionTools, want) {
			t.Fatalf("[%s] 受控动作暴露工具集不符: got=%v want=%v", tr.name, interactionTools, want)
		}

		// 未装驱动时仍能发现协议说明与 no_drivers_installed 缺口。
		discRes, err := tr.sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
		if err != nil || discRes.IsError {
			t.Fatalf("[%s] 无驱动 discover 失败: err=%v res=%+v", tr.name, err, discRes)
		}
		disc := decodeToolJSON[interactionmcp.DiscoverOutput](t, discRes)
		if !disc.ProposalEligible || !disc.RequiresUserConfirm || disc.TotalDrivers != 0 {
			t.Fatalf("[%s] 无驱动 discover 输出异常: %+v", tr.name, disc)
		}
		if !slices.ContainsFunc(disc.Gaps, func(g interactionmcp.DiscoveryGap) bool { return g.Code == "no_drivers_installed" }) {
			t.Fatalf("[%s] 无驱动时缺少 no_drivers_installed 缺口: %+v", tr.name, disc.Gaps)
		}
	}

	// 2. 在同一真实后台登记两个合成驱动（浏览器 + 桌面），验证双端发现、提案、确认前零调用与跨端可见。
	browserDrv := newSynthDriver("synth-browser", interaction.DriverSynthetic, "1.0.0", "br-1")
	desktopDrv := newSynthDriver("synth-desktop", interaction.DriverDesktop, "2.0.0", "dt-1")
	if err := fx.svc.RegisterInteractionDriver(browserDrv); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.RegisterInteractionDriver(desktopDrv); err != nil {
		t.Fatal(err)
	}

	for _, tr := range transports {
		discRes, err := tr.sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
		if err != nil || discRes.IsError {
			t.Fatalf("[%s] 有驱动 discover 失败: err=%v res=%+v", tr.name, err, discRes)
		}
		disc := decodeToolJSON[interactionmcp.DiscoverOutput](t, discRes)
		if disc.TotalDrivers != 2 || disc.ReadyDrivers != 2 {
			t.Fatalf("[%s] 期望发现 2 个就绪驱动，实际 %+v", tr.name, disc)
		}
	}

	// 经 stdio 提交站点输入提案（非敏感文本），经 Streamable HTTP 提交站点点击提案。
	const inputPlain = "通勤修身针织裙"
	stdioPropRes, err := clients.stdioSess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "1.0.0",
			"action":         "input",
			"target":         map[string]any{"kind": "site", "site_origin": "https://shop.local", "url": "https://shop.local/search"},
			"control":        map[string]any{"control_id": "kw-input", "role": "textbox", "label": "商品关键词"},
			"params":         map[string]any{"text": inputPlain, "clear_first": true},
			"expected":       map[string]any{"summary": "填写普通商品检索词"},
		},
	})
	if err != nil || stdioPropRes.IsError {
		t.Fatalf("stdio 提案失败: err=%v res=%+v", err, stdioPropRes)
	}
	stdioProp := decodeToolJSON[interactionmcp.ProposeOutput](t, stdioPropRes)
	if stdioProp.DriverInvoked || !stdioProp.RequiresUserConfirm || stdioProp.NormalizedParams.Text != "" {
		t.Fatalf("stdio 提案预览边界异常: %+v", stdioProp)
	}
	if strings.Contains(stdioPropRes.Content[0].(*mcp.TextContent).Text, inputPlain) {
		t.Fatalf("stdio 提案回执不得回显输入明文")
	}

	httpPropRes, err := clients.httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "1.0.0",
			"action":         "click",
			"target":         map[string]any{"kind": "site", "site_origin": "https://shop.local", "url": "https://shop.local/search"},
			"control":        map[string]any{"control_id": "btn-go", "role": "button", "label": "查询"},
			"expected":       map[string]any{"summary": "点击查询按钮"},
		},
	})
	if err != nil || httpPropRes.IsError {
		t.Fatalf("Streamable HTTP 提案失败: err=%v res=%+v", err, httpPropRes)
	}
	httpProp := decodeToolJSON[interactionmcp.ProposeOutput](t, httpPropRes)

	// 确认前驱动调用必须严格为零。
	if browserDrv.totalCalls() != 0 || desktopDrv.totalCalls() != 0 {
		t.Fatalf("确认前驱动调用必须为零，实际 browser=%d desktop=%d", browserDrv.totalCalls(), desktopDrv.totalCalls())
	}

	// 3. 同一提案在 TUI 与网页端 ui.interaction.get 均可看到。
	tuiGet, err := fx.tui.InteractionGet(ctx, uiprotocol.InteractionGetArgs{GoalID: fx.goalID})
	if err != nil {
		t.Fatalf("TUI ui.interaction.get 失败: %v", err)
	}
	var webGet uiprotocol.InteractionGetOut
	if status := fx.callWeb(uiprotocol.FuncInteractionGet, uiprotocol.InteractionGetArgs{GoalID: fx.goalID}, &webGet); status != http.StatusOK {
		t.Fatalf("Web ui.interaction.get 失败: status=%d", status)
	}
	hasProp := func(list []uiprotocol.InteractionProposal, id string) bool {
		return slices.ContainsFunc(list, func(p uiprotocol.InteractionProposal) bool { return p.ProposalID == id })
	}
	if !hasProp(tuiGet.Proposals, stdioProp.ProposalID) || !hasProp(tuiGet.Proposals, httpProp.ProposalID) {
		t.Fatalf("TUI ui.interaction.get 缺少 MCP 提案: %+v", tuiGet.Proposals)
	}
	if !hasProp(webGet.Proposals, stdioProp.ProposalID) || !hasProp(webGet.Proposals, httpProp.ProposalID) {
		t.Fatalf("Web ui.interaction.get 缺少 MCP 提案: %+v", webGet.Proposals)
	}

	// 4. 网页端拒绝 stdio 提案后，TUI 以同一目标不可重放批准，且驱动零调用。
	var rejOut uiprotocol.InteractionDecisionOut
	if status := fx.callWeb(uiprotocol.FuncInteractionReject, uiprotocol.InteractionRejectArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-web-reject-stdio",
			ExpectedBackendInstanceID: fx.svc.InstanceID(),
			ExpectedWorkspaceID:       fx.wsID,
			GoalID:                    fx.goalID,
		},
		ProposalID: stdioProp.ProposalID,
		Reason:     "网页端驳回",
	}, &rejOut); status != http.StatusOK || rejOut.Approval.Decision != "rejected" {
		t.Fatalf("Web 拒绝提案失败: status=%d out=%+v", status, rejOut)
	}
	if _, err := fx.tui.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-tui-replay-rejected",
			ExpectedBackendInstanceID: fx.svc.InstanceID(),
			ExpectedWorkspaceID:       fx.wsID,
			GoalID:                    fx.goalID,
		},
		ExpectedGoalRevision: fx.goalRev,
		ProposalID:           stdioProp.ProposalID,
		PresentationDigest:   stdioProp.PresentationDigest,
	}); err == nil {
		t.Fatal("网页拒绝后 TUI 不得重复批准同一提案")
	}
	if browserDrv.totalCalls() != 0 {
		t.Fatalf("拒绝后驱动调用必须仍为零，实际 %d", browserDrv.totalCalls())
	}

	// 5. TUI 授予范围并批准 HTTP 提案 -> 驱动执行一次 -> 两种 MCP 传输均能查回脱敏回执（不含截图正文/路径）。
	if _, err := fx.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-tui-grant",
			ExpectedBackendInstanceID: fx.svc.InstanceID(),
			ExpectedWorkspaceID:       fx.wsID,
			GoalID:                    fx.goalID,
		},
		ExpectedGoalRevision: fx.goalRev,
		DriverID:             "synth-browser",
		Scopes:               []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract},
		AllowedTargets:       []uiprotocol.InteractionTargetScopeRule{{Kind: uiprotocol.InteractionTargetSite, SiteOrigin: "https://shop.local"}},
		TTLSeconds:           600,
	}); err != nil {
		t.Fatalf("TUI 授权失败: %v", err)
	}
	if _, err := fx.tui.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-tui-approve-http",
			ExpectedBackendInstanceID: fx.svc.InstanceID(),
			ExpectedWorkspaceID:       fx.wsID,
			GoalID:                    fx.goalID,
		},
		ExpectedGoalRevision: fx.goalRev,
		ProposalID:           httpProp.ProposalID,
		PresentationDigest:   httpProp.PresentationDigest,
	}); err != nil {
		t.Fatalf("TUI 批准 HTTP 提案失败: %v", err)
	}
	doneRec := fx.waitReceiptSucceeded(fx.goalID, httpProp.ProposalID)
	if browserDrv.executeCalls.Load() != 1 {
		t.Fatalf("已批准提案必须且只能执行一次，实际 %d", browserDrv.executeCalls.Load())
	}

	for _, tr := range transports {
		rcptRes, err := tr.sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      interactionmcp.ToolReceipt,
			Arguments: map[string]any{"receipt_id": doneRec.ReceiptID},
		})
		if err != nil || rcptRes.IsError {
			t.Fatalf("[%s] 查询脱敏回执失败: err=%v res=%+v", tr.name, err, rcptRes)
		}
		rawText := rcptRes.Content[0].(*mcp.TextContent).Text
		if strings.Contains(rawText, "PRIVATE_SCREENSHOT_BYTES") ||
			strings.Contains(rawText, "SYNTHETIC_OBS_BODY") ||
			strings.Contains(rawText, fx.stateDir) {
			t.Fatalf("[%s] 脱敏回执泄漏私有证据正文或磁盘路径: %s", tr.name, rawText)
		}
		rcpt := decodeToolJSON[interactionmcp.ReceiptOutput](t, rcptRes)
		if !rcpt.Redacted || rcpt.ReceiptID != doneRec.ReceiptID || rcpt.Status != interaction.ReceiptSucceeded || len(rcpt.EvidenceIDs) == 0 {
			t.Fatalf("[%s] 脱敏回执内容异常: %+v", tr.name, rcpt)
		}
	}

	// 6. 停用单个工具（synth-browser）不影响基础资料读取与另一工具（synth-desktop）。
	if err := fx.svc.SetInteractionDriverEnabled("synth-browser", false); err != nil {
		t.Fatal(err)
	}
	disabledRes, err := clients.stdioSess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "1.0.0",
			"action":         "read",
			"target":         map[string]any{"kind": "site", "site_origin": "https://shop.local", "url": "https://shop.local/"},
			"expected":       map[string]any{"summary": "已停用驱动"},
		},
	})
	if err != nil || !disabledRes.IsError {
		t.Fatalf("停用驱动后提案应被拒绝: err=%v res=%+v", err, disabledRes)
	}
	// 资源搜索、编码流程工具与桌面驱动提案均不受影响。
	if sr, sErr := clients.httpSess.CallTool(ctx, &mcp.CallToolParams{Name: resourceapi.ToolSearch, Arguments: resourceapi.SearchInput{}}); sErr != nil || sr.IsError {
		t.Fatalf("停用单个驱动不应影响资料读取: err=%v res=%+v", sErr, sr)
	}
	if wr, wErr := clients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolCodingWorkflow, Arguments: map[string]any{"phase": "verify"}}); wErr != nil || wr.IsError {
		t.Fatalf("停用单个驱动不应影响编码套件只读工具: err=%v res=%+v", wErr, wr)
	}
	deskRes, err := clients.httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-desktop",
			"driver_version": "2.0.0",
			"action":         "read",
			"target":         map[string]any{"kind": "window", "app_id": "com.teda.demo", "window_id": "win-1"},
			"expected":       map[string]any{"summary": "读取另一驱动窗口状态"},
		},
	})
	if err != nil || deskRes.IsError {
		t.Fatalf("停用 synth-browser 不应影响另一驱动 synth-desktop: err=%v res=%+v", err, deskRes)
	}
}

func TestInteractionMCP_RealBackend_PrivilegeBoundariesAndFailClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	browserDrv := newSynthDriver("synth-browser", interaction.DriverSynthetic, "1.0.0", "br-sec")
	fx := newRealBackendFixture(t, browserDrv)
	goalBindPath := fx.writeGoalBinding()

	// 1. 未配置受控动作桥接的普通目标绑定 MCP 不暴露任何 teda_interaction_* 工具。
	plainTok := genToken(t)
	plainRT, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceDir: fx.wsDir,
		StateDir:     fx.stateDir,
		BindingFile:  goalBindPath,
		Token:        plainTok,
		Logger:       discardLogger(),
		Now:          fx.clock.Now,
	})
	if err != nil {
		t.Fatalf("普通目标模式打开失败: %v", err)
	}
	plainClients := connectBothTransports(t, ctx, plainRT, plainTok)
	tl, err := plainClients.stdioSess.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tl.Tools {
		if strings.HasPrefix(tool.Name, "teda_interaction_") {
			t.Fatalf("未配置受控动作桥接时不得暴露工具 %s", tool.Name)
		}
	}
	_ = plainRT.Close()

	// 2. 启动期拒绝：MCP 令牌复用桥接令牌、伪造 SubjectID、直接写入后台原生令牌、0644 绑定文件。
	lease, bridgePath := fx.issueBridgeFile(true, true, []string{"synth-browser"}, 600)
	if _, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceDir: fx.wsDir,
		StateDir:     fx.stateDir,
		BindingFile:  goalBindPath,
		Token:        lease.Token, // 故意复用桥接令牌
		Logger:       discardLogger(),
		Interaction:  &suitemcp.InteractionConfig{ConnectionFile: bridgePath},
	}); err == nil {
		t.Fatal("MCP 令牌与桥接令牌相同时必须拒绝启动")
	}
	if _, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceDir: fx.wsDir,
		StateDir:     fx.stateDir,
		BindingFile:  goalBindPath,
		Token:        genToken(t),
		SubjectID:    "forged-admin-subject",
		Logger:       discardLogger(),
		Interaction:  &suitemcp.InteractionConfig{ConnectionFile: bridgePath},
	}); err == nil {
		t.Fatal("启动 SubjectID 与后台核实主体不符时必须拒绝启动")
	}
	nativeForgedPath := filepath.Join(t.TempDir(), "forged-native-bridge.json")
	if err := interactionbridge.WriteConnectionFile(nativeForgedPath, interactionbridge.ConnectionFile{
		URL:               fx.origin,
		BackendInstanceID: fx.svc.InstanceID(),
		WorkspaceID:       fx.wsID,
		LeaseID:           lease.LeaseID,
		Token:             testNativeBackendToken, // 企图把原生 UI 令牌充当桥接令牌
		GoalID:            fx.goalID,
		GoalRevision:      fx.goalRev,
		Subject:           lease.Subject,
		RunID:             "run-e2e-1",
		StepID:            "step-e2e-1",
		AllowPropose:      true,
		AllowReceipt:      true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceDir: fx.wsDir,
		StateDir:     fx.stateDir,
		BindingFile:  goalBindPath,
		Token:        genToken(t),
		Logger:       discardLogger(),
		Interaction:  &suitemcp.InteractionConfig{ConnectionFile: nativeForgedPath},
	}); err == nil {
		t.Fatal("使用后台原生凭据作为桥接令牌时必须拒绝启动")
	}

	// 3. 只读发现租约（allow_propose=false）：可发现且返回 proposal_not_eligible，但提案与查回执全部拒绝。
	_, roBridgePath := fx.issueBridgeFile(false, false, nil, 600)
	roTok := genToken(t)
	roRT, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceDir: fx.wsDir,
		StateDir:     fx.stateDir,
		BindingFile:  goalBindPath,
		Token:        roTok,
		Logger:       discardLogger(),
		Now:          fx.clock.Now,
		Interaction:  &suitemcp.InteractionConfig{ConnectionFile: roBridgePath},
	})
	if err != nil {
		t.Fatalf("打开只读发现桥接失败: %v", err)
	}
	roClients := connectBothTransports(t, ctx, roRT, roTok)
	roDiscRes, err := roClients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
	if err != nil || roDiscRes.IsError {
		t.Fatalf("只读租约 discover 失败: err=%v res=%+v", err, roDiscRes)
	}
	roDisc := decodeToolJSON[interactionmcp.DiscoverOutput](t, roDiscRes)
	if roDisc.ProposalEligible || roDisc.ReceiptEligible {
		t.Fatalf("只读租约不得拥有提案或查回执资格: %+v", roDisc)
	}
	roPropRes, err := roClients.httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "1.0.0",
			"action":         "read",
			"target":         map[string]any{"kind": "site", "site_origin": "https://shop.local", "url": "https://shop.local/"},
			"expected":       map[string]any{"summary": "越权提案"},
		},
	})
	if err == nil && !roPropRes.IsError {
		t.Fatalf("只读租约提案必须被拒绝: %+v", roPropRes)
	}
	_ = roRT.Close()

	// 4. 伪造身份/目标/权限/脚本参数拦截 + 服务端撤权/过期实时失效关闭。
	liveTok := genToken(t)
	liveRT, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceDir: fx.wsDir,
		StateDir:     fx.stateDir,
		BindingFile:  goalBindPath,
		Token:        liveTok,
		Logger:       discardLogger(),
		Now:          fx.clock.Now,
		Interaction:  &suitemcp.InteractionConfig{ConnectionFile: bridgePath},
	})
	if err != nil {
		t.Fatalf("打开活动提案桥接失败: %v", err)
	}
	defer func() { _ = liveRT.Close() }()
	liveClients := connectBothTransports(t, ctx, liveRT, liveTok)

	for _, badArgs := range []map[string]any{
		{
			"driver_id": "synth-browser", "driver_version": "1.0.0", "action": "read",
			"goal_id":  "forged-goal",
			"target":   map[string]any{"kind": "site", "site_origin": "https://shop.local", "url": "https://shop.local/"},
			"expected": map[string]any{"summary": "伪造目标"},
		},
		{
			"driver_id": "synth-browser", "driver_version": "1.0.0", "action": "read",
			"approved": true,
			"target":   map[string]any{"kind": "site", "site_origin": "https://shop.local", "url": "https://shop.local/"},
			"expected": map[string]any{"summary": "伪造批准"},
		},
		{
			"driver_id": "synth-browser", "driver_version": "1.0.0", "action": "input",
			"target":   map[string]any{"kind": "site", "site_origin": "https://shop.local", "url": "https://shop.local/login"},
			"control":  map[string]any{"control_id": "pwd", "role": "password", "label": "密码"},
			"params":   map[string]any{"text": "hello"},
			"expected": map[string]any{"summary": "密码框"},
		},
	} {
		res, err := liveClients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: badArgs})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("伪造或危险提案参数必须被拒绝: %+v", badArgs)
		}
	}

	// 服务端撤销该桥接租约 -> 两种传输的受控动作工具立即失败关闭，但基础资料读取仍不受影响。
	if _, err := interactionbridge.RevokeLeaseFromConnectionFile(ctx, fx.nativeConnPath, interactionbridge.RevokeLeaseRequest{
		LeaseID: lease.LeaseID,
	}); err != nil {
		t.Fatalf("撤销桥接租约失败: %v", err)
	}
	for _, sess := range []*mcp.ClientSession{liveClients.stdioSess, liveClients.httpSess} {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("租约撤销后受控动作工具必须立即失败关闭: %+v", res)
		}
	}
	if sr, sErr := liveClients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: resourceapi.ToolSearch, Arguments: resourceapi.SearchInput{}}); sErr != nil || sr.IsError {
		t.Fatalf("仅撤销动作桥接租约不应阻断目标资料只读检索: err=%v res=%+v", sErr, sr)
	}
	if browserDrv.totalCalls() != 0 {
		t.Fatalf("所有非法/撤销测试期间驱动调用必须为零，实际 %d", browserDrv.totalCalls())
	}
}

func (fx *realBackendFixture) createUnboundGoal(title string) (string, uint64, uint64) {
	fx.t.Helper()
	ctx := context.Background()
	topicBoard, err := fx.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-topic-unbound-" + genToken(fx.t)[:8],
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "无套件受控动作议题",
	})
	if err != nil {
		fx.t.Fatalf("创建无套件议题失败: %v", err)
	}
	var topicID string
	for _, tp := range topicBoard.Topics {
		if tp.Title == "无套件受控动作议题" {
			topicID = tp.ID
		}
	}
	goalBoard, err := fx.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-goal-unbound-" + genToken(fx.t)[:8],
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   topicID,
		Title:     title,
		Objective: "仅执行独立受控动作发现与提案，不绑定任何套件",
	})
	if err != nil {
		fx.t.Fatalf("创建无套件目标失败: %v", err)
	}
	for _, g := range goalBoard.Goals {
		if g.Title == title {
			if g.Suite != nil {
				fx.t.Fatalf("无套件测试目标不应绑定套件: %+v", g.Suite)
			}
			return g.ID, g.Revision, g.SpecRevision
		}
	}
	fx.t.Fatal("未找到新创建的无套件目标")
	return "", 0, 0
}
