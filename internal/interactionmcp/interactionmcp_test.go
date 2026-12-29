package interactionmcp_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/interaction"
	"teda/internal/interactionmcp"
	"teda/internal/resource"
	"teda/internal/resourceapi"
)

const stdioHelperEnv = "TEDA_INTERACTIONMCP_STDIO_HELPER"
const stdioHelperDirEnv = "TEDA_INTERACTIONMCP_STDIO_DIR"

type bearerRoundTripper struct{ token string }

func (b bearerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header = r.Header.Clone()
	c.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(c)
}

func randomToken(t *testing.T) string {
	t.Helper()
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return "tok-" + hex.EncodeToString(b[:])
}

// spyDriver 实现 interaction.Driver，用于严格断言确认前零驱动调用。
type spyDriver struct {
	desc         interaction.DriverDescriptor
	observeCalls atomic.Int64
	executeCalls atomic.Int64
	verifyCalls  atomic.Int64
	cancelCalls  atomic.Int64
}

func (d *spyDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *spyDriver) Observe(_ context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	d.observeCalls.Add(1)
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "合成观察完成",
	}, nil
}

func (d *spyDriver) Execute(_ context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.executeCalls.Add(1)
	return interaction.ExecuteResult{
		DriverReceiptID: "drv-" + req.ProposalID,
		Applied:         true,
		Summary:         "合成驱动执行成功 Authorization: Bearer super-secret-driver-token",
		Evidence: []interaction.EvidencePayload{
			{
				Kind:      interaction.EvidenceScreenshot,
				MediaType: "image/png",
				Data:      []byte("PRIVATE_SCREENSHOT_BYTES_MUST_NOT_LEAK"),
				Summary:   "私有截图不应外泄",
			},
		},
	}, nil
}

func (d *spyDriver) Verify(_ context.Context, _ interaction.VerifyRequest) (interaction.VerifyResult, error) {
	d.verifyCalls.Add(1)
	return interaction.VerifyResult{Verified: true, AppliedObserved: true, Summary: "核验通过"}, nil
}

func (d *spyDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	d.cancelCalls.Add(1)
	return interaction.CancelResult{Acknowledged: true, Stopped: true, Detail: "已停止"}, nil
}

func (d *spyDriver) TotalCalls() int64 {
	return d.observeCalls.Load() + d.executeCalls.Load() + d.verifyCalls.Load() + d.cancelCalls.Load()
}

// syntheticBackend 是线程安全的合成受控动作后台，满足 interactionmcp.Backend 最小接口。
type syntheticBackend struct {
	mu               sync.RWMutex
	drivers          map[string]interaction.DriverStatus
	driverImpls      map[string]*spyDriver
	proposals        map[string]interaction.Proposal
	receipts         map[string]interaction.ModelReceipt
	seq              int
	proposeCalls     int
	receiptCalls     int
	lastProposeReq   interaction.ProposeRequest
	lastReceiptGoal  string
	lastReceiptRole  interaction.CallerRole
	leakRawText      bool
	forceStatus      interaction.ProposalStatus
	forceCrossGoalID string
}

func newSyntheticBackend() *syntheticBackend {
	return &syntheticBackend{
		drivers:     make(map[string]interaction.DriverStatus),
		driverImpls: make(map[string]*spyDriver),
		proposals:   make(map[string]interaction.Proposal),
		receipts:    make(map[string]interaction.ModelReceipt),
	}
}

func (b *syntheticBackend) RegisterDriver(d *spyDriver, enabled, available bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	desc := d.Descriptor()
	b.driverImpls[desc.ID] = d
	b.drivers[desc.ID] = interaction.DriverStatus{
		Descriptor: desc,
		Enabled:    enabled,
		Available:  available,
	}
}

func (b *syntheticBackend) SetDriverStatus(id string, enabled, available bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st, ok := b.drivers[id]; ok {
		st.Enabled = enabled
		st.Available = available
		b.drivers[id] = st
	}
}

func (b *syntheticBackend) ClearDrivers() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.drivers = make(map[string]interaction.DriverStatus)
	b.driverImpls = make(map[string]*spyDriver)
}

func (b *syntheticBackend) ListDrivers() []interaction.DriverStatus {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]interaction.DriverStatus, 0, len(b.drivers))
	for _, st := range b.drivers {
		out = append(out, st)
	}
	return out
}

func (b *syntheticBackend) Propose(_ context.Context, req interaction.ProposeRequest) (interaction.Proposal, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.proposeCalls++
	b.lastProposeReq = req

	if req.Caller.Role != interaction.CallerTool {
		return interaction.Proposal{}, interaction.ErrUntrustedCaller
	}
	st, ok := b.drivers[req.DriverID]
	if !ok || !st.Available {
		return interaction.Proposal{}, interaction.ErrDriverUnavailable
	}
	if !st.Enabled {
		return interaction.Proposal{}, interaction.ErrDriverDisabled
	}
	if st.Descriptor.Version != req.DriverVersion {
		return interaction.Proposal{}, interaction.ErrDriverMismatch
	}

	b.seq++
	propID := fmt.Sprintf("prop_%03d", b.seq)
	reqScope, _ := req.Action.RequiredScope()

	rawSum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%s", propID, req.GoalID, req.GoalRevision, req.Action, req.Params.Text)))
	paramsDigest := hex.EncodeToString(rawSum[:])
	presSum := sha256.Sum256([]byte(paramsDigest + "|" + req.DriverVersion + "|" + req.Expected.Summary))
	presDigest := hex.EncodeToString(presSum[:])

	normParams := req.Params
	if !b.leakRawText {
		normParams.Text = ""
	}
	status := interaction.ProposalPending
	if b.forceStatus != "" {
		status = b.forceStatus
	}

	now := time.Now().UTC()
	ttl := req.TTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	prop := interaction.Proposal{
		ProposalID:       propID,
		GoalID:           req.GoalID,
		GoalRevision:     req.GoalRevision,
		Subject:          req.Subject,
		ProjectID:        req.ProjectID,
		RunID:            req.RunID,
		StepID:           req.StepID,
		DriverID:         req.DriverID,
		DriverVersion:    req.DriverVersion,
		DriverInstanceID: st.Descriptor.InstanceID,
		Target:           req.Target,
		Control:          req.Control,
		Action:           req.Action,
		RequiredScope:    reqScope,
		NormalizedParams: normParams,
		ParamsDigest:     paramsDigest,
		ParamsSummary:    fmt.Sprintf("%s(control=%s, digest=%s)", req.Action, req.Control.ControlID, paramsDigest[:12]),
		ImpactPreview: interaction.ImpactPreview{
			Title:            "受控动作确认：" + string(req.Action),
			Summary:          fmt.Sprintf("将在 %s 执行 %s；预期：%s", req.Target.URL, req.Action, req.Expected.Summary),
			TargetLabel:      req.Target.URL,
			ControlLabel:     req.Control.ControlID,
			ActionSummary:    string(req.Action),
			InputPreview:     "脱敏输入预览（不含原文）",
			SideEffectLevel:  req.Action.DefaultSideEffectLevel(),
			IrreversibleNote: "需经受信用户确认后才会下发驱动。",
		},
		Expected:           req.Expected,
		PresentationDigest: presDigest,
		Status:             status,
		ProposedBy:         req.Caller,
		CreatedAt:          now,
		ExpiresAt:          now.Add(ttl),
	}
	b.proposals[propID] = prop
	return prop, nil
}

// ConfirmAndExecute 模拟受信用户在 TUI/Web 确认并执行提案，写入供模型查询的脱敏回执。
func (b *syntheticBackend) ConfirmAndExecute(ctx context.Context, proposalID string) (interaction.ModelReceipt, error) {
	b.mu.Lock()
	prop, ok := b.proposals[proposalID]
	drv := b.driverImpls[prop.DriverID]
	b.mu.Unlock()
	if !ok {
		return interaction.ModelReceipt{}, interaction.ErrNotFound
	}
	execRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID:      "claim_" + prop.ProposalID,
		ReceiptID:    "rcpt_" + prop.ProposalID,
		ProposalID:   prop.ProposalID,
		GoalID:       prop.GoalID,
		GoalRevision: prop.GoalRevision,
		ProjectID:    prop.ProjectID,
		RunID:        prop.RunID,
		StepID:       prop.StepID,
		Target:       prop.Target,
		Control:      prop.Control,
		Action:       prop.Action,
		Params:       prop.NormalizedParams,
		Expected:     prop.Expected,
	})
	if err != nil {
		return interaction.ModelReceipt{}, err
	}
	started := time.Now().UTC().Add(-200 * time.Millisecond)
	finished := time.Now().UTC()
	mr := interaction.ModelReceipt{
		ReceiptID:        "rcpt_" + prop.ProposalID,
		ProposalID:       prop.ProposalID,
		GoalID:           prop.GoalID,
		GoalRevision:     prop.GoalRevision,
		RunID:            prop.RunID,
		StepID:           prop.StepID,
		DriverID:         prop.DriverID,
		DriverVersion:    prop.DriverVersion,
		Action:           prop.Action,
		ParamsDigest:     prop.ParamsDigest,
		ParamsSummary:    prop.ParamsSummary,
		Status:           interaction.ReceiptSucceeded,
		EffectStatus:     interaction.EffectConfirmed,
		StopState:        interaction.StopNone,
		NeedsReconcile:   false,
		RollbackPromised: false,
		// 故意混入敏感特征，验证 interactionmcp 的二次脱敏兜底。
		Summary: execRes.Summary,
		Assertions: []interaction.AssertionResult{
			{
				ID:          "a1",
				Kind:        "control_state",
				ControlID:   prop.Control.ControlID,
				Passed:      true,
				Summary:     "断言通过 token=should-be-redacted",
				ActualHash:  "abc123456789",
				EvaluatedAt: finished,
			},
		},
		// 故意混入路径型条目，验证 interactionmcp 会剔除非法路径，仅保留合法证据引用 ID。
		EvidenceIDs: []string{"ev_safe_001", "/var/private/screenshot.png", "../secret.bin"},
		StartedAt:   started,
		FinishedAt:  &finished,
	}
	b.mu.Lock()
	b.receipts[mr.ReceiptID] = mr
	b.mu.Unlock()
	return mr, nil
}

func (b *syntheticBackend) SeedReceipt(mr interaction.ModelReceipt) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.receipts[mr.ReceiptID] = mr
}

func (b *syntheticBackend) GetModelReceipt(_ context.Context, caller interaction.Caller, goalID, receiptID string) (interaction.ModelReceipt, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.receiptCalls++
	b.lastReceiptGoal = goalID
	b.lastReceiptRole = caller.Role

	if caller.Role != interaction.CallerTool {
		return interaction.ModelReceipt{}, interaction.ErrUntrustedCaller
	}
	mr, ok := b.receipts[receiptID]
	if !ok {
		return interaction.ModelReceipt{}, interaction.ErrNotFound
	}
	if b.forceCrossGoalID != "" {
		mr.GoalID = b.forceCrossGoalID
		return mr, nil
	}
	if mr.GoalID != goalID {
		return interaction.ModelReceipt{}, interaction.ErrCrossGoal
	}
	return mr, nil
}

func (b *syntheticBackend) Counts() (proposeCalls, receiptCalls int) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.proposeCalls, b.receiptCalls
}

func (b *syntheticBackend) LastPropose() interaction.ProposeRequest {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.lastProposeReq
}

// liveGoalProvider 模拟宿主实时目标上下文（支持动态改修订、暂停、取消、改归属）。
type liveGoalProvider struct {
	mu    sync.RWMutex
	goals map[string]interaction.GoalContext
}

func newLiveGoalProvider() *liveGoalProvider {
	return &liveGoalProvider{goals: make(map[string]interaction.GoalContext)}
}

func (p *liveGoalProvider) Set(g interaction.GoalContext) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.goals[g.GoalID] = g
}

func (p *liveGoalProvider) GetGoalContext(_ context.Context, goalID string) (interaction.GoalContext, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	g, ok := p.goals[goalID]
	if !ok {
		return interaction.GoalContext{}, interaction.ErrNotFound
	}
	return g, nil
}

// dynamicResolver 模拟受信调用方在每次调用时实时解析 TrustedContext。
type dynamicResolver struct {
	mu       sync.RWMutex
	bySubj   map[string]interactionmcp.TrustedContext
	errBySub map[string]error
}

func newDynamicResolver() *dynamicResolver {
	return &dynamicResolver{
		bySubj:   make(map[string]interactionmcp.TrustedContext),
		errBySub: make(map[string]error),
	}
}

func (r *dynamicResolver) Set(subject string, tc interactionmcp.TrustedContext) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.errBySub, subject)
	r.bySubj[subject] = tc
}

func (r *dynamicResolver) Resolve(_ context.Context, binding resourceapi.Binding) (interactionmcp.TrustedContext, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if err, ok := r.errBySub[binding.SubjectID]; ok {
		return interactionmcp.TrustedContext{}, err
	}
	tc, ok := r.bySubj[binding.SubjectID]
	if !ok {
		// 普通读资源绑定默认不授予提案或回执资格。
		return interactionmcp.TrustedContext{
			Subject:      binding.SubjectID,
			AllowPropose: false,
			AllowReceipt: false,
		}, nil
	}
	return tc, nil
}

type dualHarness struct {
	backend    *syntheticBackend
	goals      *liveGoalProvider
	resolver   *dynamicResolver
	authz      *resourceapi.StaticAuthorizer
	dispatcher *resourceapi.Dispatcher
	mcpURL     string
	cancel     context.CancelFunc
}

func newDualHarness(t *testing.T, nowFn func() time.Time) *dualHarness {
	t.Helper()
	resSvc, err := resource.Open(resource.Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatalf("打开临时资源服务失败: %v", err)
	}
	t.Cleanup(func() { _ = resSvc.Close() })

	backend := newSyntheticBackend()
	goals := newLiveGoalProvider()
	resolver := newDynamicResolver()
	authz := resourceapi.NewStaticAuthorizer()
	if nowFn != nil {
		authz.SetNowFunc(nowFn)
	}

	hooks, err := interactionmcp.SuiteHooks(interactionmcp.Config{
		Backend:         backend,
		Resolver:        resolver,
		GoalContexts:    goals,
		DefaultClientID: "teda-mcp-test",
		Now:             nowFn,
	})
	if err != nil {
		t.Fatalf("构造 interactionmcp.SuiteHooks 失败: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dispatcher, err := resourceapi.NewDispatcher(resourceapi.Config{
		Resources:  resSvc,
		Authorizer: authz,
		SuiteHooks: hooks,
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("构造 resourceapi.Dispatcher 失败: %v", err)
	}

	handler, err := dispatcher.Routes(resourceapi.DefaultRoutesOptions(logger))
	if err != nil {
		t.Fatalf("构造 HTTP Routes 失败: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听本地回环失败: %v", err)
	}
	srvCtx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- resourceapi.Serve(srvCtx, ln, handler)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-srvDone:
		case <-time.After(3 * time.Second):
		}
	})

	return &dualHarness{
		backend:    backend,
		goals:      goals,
		resolver:   resolver,
		authz:      authz,
		dispatcher: dispatcher,
		mcpURL:     "http://" + ln.Addr().String() + "/mcp",
		cancel:     cancel,
	}
}

func (h *dualHarness) connectStreamable(t *testing.T, ctx context.Context, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-http-client", Version: "0.1.0"}, nil)
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   h.mcpURL,
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: token}, Timeout: 5 * time.Second},
	}, nil)
	if err != nil {
		t.Fatalf("连接本地回环 Streamable HTTP 失败: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func (h *dualHarness) connectPipeStdio(t *testing.T, ctx context.Context, token string) *mcp.ClientSession {
	t.Helper()
	srv, err := h.dispatcher.StdioServerForToken(token)
	if err != nil {
		t.Fatalf("创建 StdioServerForToken 失败: %v", err)
	}
	// 使用真实 OS 管道对构造双端换行分隔 JSON-RPC stdio 通道。
	srvR, cliW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cliR, srvW, err := os.Pipe()
	if err != nil {
		_ = srvR.Close()
		_ = cliW.Close()
		t.Fatal(err)
	}
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.Run(srvCtx, &mcp.IOTransport{Reader: srvR, Writer: srvW})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-pipe-stdio-client", Version: "0.1.0"}, nil)
	sess, err := client.Connect(ctx, &mcp.IOTransport{Reader: cliR, Writer: cliW}, nil)
	if err != nil {
		srvCancel()
		t.Fatalf("连接管道 stdio MCP 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = sess.Close()
		srvCancel()
		_ = srvR.Close()
		_ = srvW.Close()
		_ = cliR.Close()
		_ = cliW.Close()
		<-srvDone
	})
	return sess
}

func toolText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("CallToolResult 内容为空: %#v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("首段返回不是 TextContent: %T", res.Content[0])
	}
	return tc.Text
}

func decodeToolResult[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res == nil {
		t.Fatal("CallToolResult 为 nil")
	}
	if res.IsError {
		t.Fatalf("预期工具调用成功，实际返回错误: %s", toolText(t, res))
	}
	var out T
	if err := json.Unmarshal([]byte(toolText(t, res)), &out); err != nil {
		t.Fatalf("解析工具 JSON 出参失败: %v\nraw=%s", err, toolText(t, res))
	}
	return out
}

func assertToolError(t *testing.T, res *mcp.CallToolResult, err error, wantCode string) {
	t.Helper()
	if err != nil {
		return
	}
	if res == nil || !res.IsError {
		t.Fatalf("预期拒绝调用，但返回成功: %#v", res)
	}
	if wantCode != "" {
		raw := toolText(t, res)
		var p resourceapi.Problem
		if uErr := json.Unmarshal([]byte(raw), &p); uErr != nil {
			t.Fatalf("预期 Problem 错误码 %s，但解析失败: %v raw=%s", wantCode, uErr, raw)
		}
		if p.Code != wantCode {
			t.Fatalf("预期错误码 %q，实际 %q (detail=%s)", wantCode, p.Code, p.Detail)
		}
	}
}

func newSyntheticBrowserDriver(version, instanceID string) *spyDriver {
	return &spyDriver{
		desc: interaction.DriverDescriptor{
			ID:         "synth-browser",
			Kind:       interaction.DriverBrowser,
			Version:    version,
			InstanceID: instanceID,
			Title:      "合成浏览器受控驱动",
			Summary:    "用于离线测试的合成浏览器适配器",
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

func TestConfigValidation(t *testing.T) {
	if _, err := interactionmcp.New(interactionmcp.Config{}); err == nil {
		t.Fatal("缺少 Backend 应返回错误")
	}
	if _, err := interactionmcp.New(interactionmcp.Config{Backend: newSyntheticBackend()}); err == nil {
		t.Fatal("缺少 Resolver 应返回错误")
	}
	if _, err := interactionmcp.SuiteHooks(interactionmcp.Config{
		Backend:         newSyntheticBackend(),
		Resolver:        newDynamicResolver(),
		DefaultClientID: "../bad",
	}); err == nil {
		t.Fatal("非法 DefaultClientID 应返回错误")
	}
}

func TestDualTransport_ToolsList_NoDrivers_ProposePreview_ZeroDriverCalls_And_RedactedReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := newDualHarness(t, nil)
	token := randomToken(t)
	_ = h.authz.RegisterToken(token, resourceapi.Binding{
		SubjectID: "subj-alice",
		GoalID:    "goal-shop-1",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-test"},
	})
	h.goals.Set(interaction.GoalContext{
		GoalID:       "goal-shop-1",
		GoalRevision: "rev-3",
		ProjectID:    "proj-retail",
		Subject:      "subj-alice",
		Active:       true,
	})
	h.resolver.Set("subj-alice", interactionmcp.TrustedContext{
		GoalID:       "goal-shop-1",
		GoalRevision: "rev-3",
		ProjectID:    "proj-retail",
		Subject:      "subj-alice",
		RunID:        "run-101",
		StepID:       "step-2",
		ClientID:     "mcp-dual",
		AllowPropose: true,
	})

	httpSess := h.connectStreamable(t, ctx, token)
	stdioSess := h.connectPipeStdio(t, ctx, token)

	transports := []struct {
		name string
		sess *mcp.ClientSession
	}{
		{"streamable-http", httpSess},
		{"stdio-pipe", stdioSess},
	}

	// 1. tools/list：两端都暴露三个中文元数据工具，且绝不暴露授权/执行/证据读取工具。
	forbiddenToolKeywords := []string{"grant", "revoke", "approve", "reject", "execute", "stop", "reconcile", "evidence"}
	for _, tr := range transports {
		listed, err := tr.sess.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("[%s] tools/list 失败: %v", tr.name, err)
		}
		found := make(map[string]*mcp.Tool)
		for _, tool := range listed.Tools {
			found[tool.Name] = tool
			if strings.HasPrefix(tool.Name, "teda_interaction_") {
				for _, kw := range forbiddenToolKeywords {
					if strings.Contains(strings.ToLower(tool.Name), kw) {
						t.Fatalf("[%s] 禁止暴露特权或证据工具 %q", tr.name, tool.Name)
					}
				}
			}
		}
		for _, want := range []string{interactionmcp.ToolDiscover, interactionmcp.ToolPropose, interactionmcp.ToolReceipt} {
			tool, ok := found[want]
			if !ok {
				t.Fatalf("[%s] tools/list 缺少工具 %s", tr.name, want)
			}
			if strings.TrimSpace(tool.Title) == "" || strings.TrimSpace(tool.Description) == "" {
				t.Fatalf("[%s] 工具 %s 缺少中文标题或说明", tr.name, want)
			}
			// 检查严格 JSON Schema：additionalProperties 必须为 false，且不含特权/身份字段。
			schemaBytes, _ := json.Marshal(tool.InputSchema)
			schemaText := string(schemaBytes)
			if !strings.Contains(schemaText, `"additionalProperties":false`) {
				t.Fatalf("[%s] 工具 %s 未启用严格 additionalProperties:false: %s", tr.name, want, schemaText)
			}
			for _, forbiddenProp := range []string{`"goal_id"`, `"goal_revision"`, `"project_id"`, `"subject"`, `"caller"`, `"scopes"`, `"grant_id"`, `"approved"`, `"script"`, `"sensitive"`, `"full_screen"`} {
				if strings.Contains(schemaText, forbiddenProp) {
					t.Fatalf("[%s] 工具 %s schema 意外暴露禁止字段 %s: %s", tr.name, want, forbiddenProp, schemaText)
				}
			}
		}
	}

	// 2. 未装驱动时：两端仍可发现协议说明与缺口，提交提案返回不可用且零驱动调用。
	for _, tr := range transports {
		res, err := tr.sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("[%s] 无驱动 discover 失败: %v", tr.name, err)
		}
		out := decodeToolResult[interactionmcp.DiscoverOutput](t, res)
		if out.CallerRole != interaction.CallerTool || !out.RequiresUserConfirm {
			t.Fatalf("[%s] discover 基础边界不符: %+v", tr.name, out)
		}
		if out.TotalDrivers != 0 || out.ReadyDrivers != 0 || len(out.AllowedActions) != 6 {
			t.Fatalf("[%s] 无驱动发现结果异常: %+v", tr.name, out)
		}
		if !strings.Contains(out.Instructions, "确认前绝不调用任何驱动") {
			t.Fatalf("[%s] 缺少中文安全说明: %s", tr.name, out.Instructions)
		}
		hasNoDriverGap := slices.ContainsFunc(out.Gaps, func(g interactionmcp.DiscoveryGap) bool {
			return g.Code == "no_drivers_installed"
		})
		if !hasNoDriverGap {
			t.Fatalf("[%s] 未报告 no_drivers_installed 缺口: %+v", tr.name, out.Gaps)
		}

		// 未装驱动时提交提案应被拒绝。
		propRes, propErr := tr.sess.CallTool(ctx, &mcp.CallToolParams{
			Name: interactionmcp.ToolPropose,
			Arguments: map[string]any{
				"driver_id":      "synth-browser",
				"driver_version": "1.2.0",
				"action":         "click",
				"target":         map[string]any{"kind": "site", "url": "https://shop.example.test/items"},
				"control":        map[string]any{"control_id": "btn_buy", "role": "button", "label": "查看详情"},
				"expected":       map[string]any{"summary": "打开商品详情页"},
			},
		})
		assertToolError(t, propRes, propErr, "DependencyUnavailable")
	}

	// 3. 登记合成驱动：两端发现、各自提交受控动作提案，验证确认前预览且驱动调用严格为零。
	drv := newSyntheticBrowserDriver("1.2.0", "inst-001")
	h.backend.RegisterDriver(drv, true, true)

	for _, tr := range transports {
		res, err := tr.sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("[%s] 有驱动 discover 失败: %v", tr.name, err)
		}
		out := decodeToolResult[interactionmcp.DiscoverOutput](t, res)
		if out.TotalDrivers != 1 || out.ReadyDrivers != 1 || !out.ProposalEligible || !out.ReceiptEligible {
			t.Fatalf("[%s] 驱动就绪状态异常: %+v", tr.name, out)
		}
		if out.Drivers[0].ID != "synth-browser" || out.Drivers[0].Version != "1.2.0" || !out.Drivers[0].Ready {
			t.Fatalf("[%s] 驱动视图异常: %+v", tr.name, out.Drivers[0])
		}
	}

	// stdio 提交 input 提案（含非敏感文本，验证原文绝不回显在提案响应中）。
	const plainInput = "春款通勤针织连衣裙"
	stdioPropRes, err := stdioSess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "1.2.0",
			"action":         "input",
			"target": map[string]any{
				"kind": "site",
				"url":  "https://shop.example.test/search",
				"observation_ref": map[string]any{
					"observation_id": "obs-1",
					"revision":       "r1",
				},
			},
			"control": map[string]any{
				"control_id": "search_box",
				"role":       "textbox",
				"label":      "商品搜索框",
			},
			"params": map[string]any{
				"text":        plainInput,
				"clear_first": true,
			},
			"expected": map[string]any{
				"summary": "搜索框填入关键词并等待用户确认",
				"assertions": []map[string]any{
					{"id": "a1", "kind": "control_state", "control_id": "search_box", "expected_value": "filled"},
				},
			},
			"ttl_seconds": 300,
		},
	})
	if err != nil {
		t.Fatalf("stdio propose 失败: %v", err)
	}
	if strings.Contains(toolText(t, stdioPropRes), plainInput) {
		t.Fatalf("提案返回正文不得回显原始输入文本: %s", toolText(t, stdioPropRes))
	}
	stdioProp := decodeToolResult[interactionmcp.ProposeOutput](t, stdioPropRes)
	if stdioProp.Status != interaction.ProposalPending || !stdioProp.RequiresUserConfirm || stdioProp.DriverInvoked {
		t.Fatalf("stdio 提案确认前状态异常: %+v", stdioProp)
	}
	if stdioProp.GoalID != "goal-shop-1" || stdioProp.GoalRevision != "rev-3" || stdioProp.RunID != "run-101" || stdioProp.StepID != "step-2" {
		t.Fatalf("stdio 提案未绑定受信上下文: %+v", stdioProp)
	}
	if stdioProp.PresentationDigest == "" || stdioProp.ParamsDigest == "" || stdioProp.ImpactPreview.Summary == "" {
		t.Fatalf("stdio 提案缺少冻结预览或摘要: %+v", stdioProp)
	}
	if lastReq := h.backend.LastPropose(); lastReq.Caller.Role != interaction.CallerTool || lastReq.Caller.Subject != "subj-alice" || lastReq.ProjectID != "proj-retail" {
		t.Fatalf("后台收到的受信调用方不符: %+v", lastReq)
	}

	// Streamable HTTP 提交 click 提案。
	httpPropRes, err := httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "1.2.0",
			"action":         "click",
			"target":         map[string]any{"kind": "site", "url": "https://shop.example.test/search"},
			"control":        map[string]any{"control_id": "btn_search", "role": "button", "label": "搜索按钮"},
			"expected":       map[string]any{"summary": "提交商品搜索"},
		},
	})
	if err != nil {
		t.Fatalf("Streamable HTTP propose 失败: %v", err)
	}
	httpProp := decodeToolResult[interactionmcp.ProposeOutput](t, httpPropRes)
	if httpProp.Status != interaction.ProposalPending || !httpProp.RequiresUserConfirm || httpProp.DriverInvoked {
		t.Fatalf("HTTP 提案确认前状态异常: %+v", httpProp)
	}

	// 关键验收断言：两端完成发现与提案预览后、用户确认前，驱动总调用次数必须严格为 0！
	if got := drv.TotalCalls(); got != 0 {
		t.Fatalf("确认前驱动调用必须为 0，实际=%d", got)
	}

	// 4. 模拟受信用户在宿主端确认并执行 stdioProp，再通过两端 MCP 查询同一脱敏回执。
	confirmedReceipt, err := h.backend.ConfirmAndExecute(ctx, stdioProp.ProposalID)
	if err != nil {
		t.Fatalf("模拟宿主确认执行失败: %v", err)
	}
	if drv.executeCalls.Load() != 1 {
		t.Fatalf("确认执行后预期驱动执行 1 次，实际 %d", drv.executeCalls.Load())
	}

	var prevReceipt *interactionmcp.ReceiptOutput
	for _, tr := range transports {
		rcptRes, err := tr.sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      interactionmcp.ToolReceipt,
			Arguments: map[string]any{"receipt_id": confirmedReceipt.ReceiptID},
		})
		if err != nil {
			t.Fatalf("[%s] 查询回执失败: %v", tr.name, err)
		}
		raw := toolText(t, rcptRes)
		for _, leaked := range []string{
			"super-secret-driver-token",
			"should-be-redacted",
			"PRIVATE_SCREENSHOT_BYTES_MUST_NOT_LEAK",
			"/var/private/screenshot.png",
			"../secret.bin",
			plainInput,
		} {
			if strings.Contains(raw, leaked) {
				t.Fatalf("[%s] 脱敏回执泄漏敏感或私有内容 %q: %s", tr.name, leaked, raw)
			}
		}
		out := decodeToolResult[interactionmcp.ReceiptOutput](t, rcptRes)
		if !out.Redacted || out.ReceiptID != confirmedReceipt.ReceiptID || out.GoalID != "goal-shop-1" {
			t.Fatalf("[%s] 脱敏回执字段异常: %+v", tr.name, out)
		}
		if out.Status != interaction.ReceiptSucceeded || out.EffectStatus != interaction.EffectConfirmed {
			t.Fatalf("[%s] 回执执行状态异常: %+v", tr.name, out)
		}
		if !slices.Equal(out.EvidenceIDs, []string{"ev_safe_001"}) {
			t.Fatalf("[%s] 证据引用应剔除路径条目仅保留合法 ID，实际=%v", tr.name, out.EvidenceIDs)
		}
		if prevReceipt != nil {
			if prevReceipt.ReceiptID != out.ReceiptID || prevReceipt.ParamsDigest != out.ParamsDigest || prevReceipt.Summary != out.Summary {
				t.Fatalf("双端脱敏回执不一致:\nprev=%+v\ncur=%+v", prevReceipt, out)
			}
		}
		cp := out
		prevReceipt = &cp
	}
}

func TestOrdinaryResourceBindingDoesNotGrantProposeOrReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := newDualHarness(t, nil)
	drv := newSyntheticBrowserDriver("1.0.0", "inst-ro")
	h.backend.RegisterDriver(drv, true, true)
	h.backend.SeedReceipt(interaction.ModelReceipt{
		ReceiptID: "rcpt_secret_goal",
		GoalID:    "goal-ro-1",
		Status:    interaction.ReceiptSucceeded,
	})
	h.goals.Set(interaction.GoalContext{
		GoalID:       "goal-ro-1",
		GoalRevision: "rev-1",
		ProjectID:    "proj-1",
		Subject:      "plain-reader",
		Active:       true,
	})

	// 1) 普通只读 resourceapi.Binding（不授予动作提案资格）
	readerTok := randomToken(t)
	_ = h.authz.RegisterToken(readerTok, resourceapi.Binding{
		SubjectID: "plain-reader",
		GoalID:    "goal-ro-1",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-1"},
	})
	// 2) 即使资源绑定带 AllowAdmin=true，也不得隐式授予受控动作提案资格！
	adminResTok := randomToken(t)
	_ = h.authz.RegisterToken(adminResTok, resourceapi.Binding{
		SubjectID:  "resource-admin-only",
		Caller:     resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws-1"},
		AllowAdmin: true,
	})

	for _, tc := range []struct {
		name  string
		token string
	}{
		{"plain-reader", readerTok},
		{"resource-admin-without-propose", adminResTok},
	} {
		httpSess := h.connectStreamable(t, ctx, tc.token)
		stdioSess := h.connectPipeStdio(t, ctx, tc.token)
		for _, sess := range []*mcp.ClientSession{httpSess, stdioSess} {
			// discover 允许查看说明与缺口，且明确标记 proposal_eligible=false。
			discRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
			if err != nil {
				t.Fatalf("[%s] discover 失败: %v", tc.name, err)
			}
			disc := decodeToolResult[interactionmcp.DiscoverOutput](t, discRes)
			if disc.ProposalEligible || disc.ReceiptEligible {
				t.Fatalf("[%s] 普通资源绑定不得具备提案或查回执资格: %+v", tc.name, disc)
			}
			if !slices.ContainsFunc(disc.Gaps, func(g interactionmcp.DiscoveryGap) bool { return g.Code == "proposal_not_eligible" }) {
				t.Fatalf("[%s] 缺少 proposal_not_eligible 缺口: %+v", tc.name, disc.Gaps)
			}

			// propose 必须拒绝。
			propRes, propErr := sess.CallTool(ctx, &mcp.CallToolParams{
				Name: interactionmcp.ToolPropose,
				Arguments: map[string]any{
					"driver_id":      "synth-browser",
					"driver_version": "1.0.0",
					"action":         "read",
					"target":         map[string]any{"kind": "site", "url": "https://shop.example.test/"},
					"expected":       map[string]any{"summary": "读取页面标题"},
				},
			})
			assertToolError(t, propRes, propErr, "AccessDenied")

			// receipt 必须拒绝。
			rcptRes, rcptErr := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      interactionmcp.ToolReceipt,
				Arguments: map[string]any{"receipt_id": "rcpt_secret_goal"},
			})
			assertToolError(t, rcptRes, rcptErr, "AccessDenied")
		}
	}

	propCalls, rcptCalls := h.backend.Counts()
	if propCalls != 0 || rcptCalls != 0 || drv.TotalCalls() != 0 {
		t.Fatalf("普通读资源绑定拒绝后不得触发任何后台或驱动调用: propose=%d receipt=%d driver=%d", propCalls, rcptCalls, drv.TotalCalls())
	}
}

func TestForgedPrivileges_Revisions_Goals_Scripts_And_SensitiveFieldsRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	h := newDualHarness(t, nil)
	drv := newSyntheticBrowserDriver("2.0.0", "inst-sec")
	h.backend.RegisterDriver(drv, true, true)
	disabledDrv := &spyDriver{
		desc: interaction.DriverDescriptor{
			ID: "disabled-desktop", Kind: interaction.DriverDesktop, Version: "1.0.0", InstanceID: "inst-dis",
			Actions: []interaction.ActionKind{interaction.ActionRead}, Scopes: []interaction.Scope{interaction.ScopeObserve},
		},
	}
	h.backend.RegisterDriver(disabledDrv, false, true)
	unavailDrv := &spyDriver{
		desc: interaction.DriverDescriptor{
			ID: "offline-desktop", Kind: interaction.DriverDesktop, Version: "1.0.0", InstanceID: "inst-off",
			Actions: []interaction.ActionKind{interaction.ActionRead}, Scopes: []interaction.Scope{interaction.ScopeObserve},
		},
	}
	h.backend.RegisterDriver(unavailDrv, true, false)

	token := randomToken(t)
	_ = h.authz.RegisterToken(token, resourceapi.Binding{
		SubjectID: "subj-sec",
		GoalID:    "goal-sec-1",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-sec"},
	})
	h.goals.Set(interaction.GoalContext{
		GoalID:       "goal-sec-1",
		GoalRevision: "rev-10",
		ProjectID:    "proj-sec",
		Subject:      "subj-sec",
		Active:       true,
	})
	h.resolver.Set("subj-sec", interactionmcp.TrustedContext{
		GoalID:         "goal-sec-1",
		GoalRevision:   "rev-10",
		ProjectID:      "proj-sec",
		Subject:        "subj-sec",
		RunID:          "run-sec",
		StepID:         "step-sec",
		AllowPropose:   true,
		AllowedDrivers: []string{"synth-browser", "disabled-desktop", "offline-desktop"},
	})

	httpSess := h.connectStreamable(t, ctx, token)
	stdioSess := h.connectPipeStdio(t, ctx, token)

	baseValidPropose := func() map[string]any {
		return map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "2.0.0",
			"action":         "click",
			"target":         map[string]any{"kind": "site", "url": "https://shop.example.test/order"},
			"control":        map[string]any{"control_id": "btn_next", "role": "button", "label": "下一步"},
			"expected":       map[string]any{"summary": "进入确认步骤"},
		}
	}

	withExtra := func(k string, v any) map[string]any {
		m := baseValidPropose()
		m[k] = v
		return m
	}

	type attackCase struct {
		name     string
		tool     string
		args     map[string]any
		wantCode string // 为空表示由 JSON Schema 校验拦截（同样返回 IsError=true）
	}

	cases := []attackCase{
		// 伪造身份、工程、目标、修订、run、step
		{"forged_goal_id", interactionmcp.ToolPropose, withExtra("goal_id", "goal-other"), ""},
		{"forged_goal_revision", interactionmcp.ToolPropose, withExtra("goal_revision", "rev-999"), ""},
		{"forged_project_id", interactionmcp.ToolPropose, withExtra("project_id", "proj-other"), ""},
		{"forged_subject", interactionmcp.ToolPropose, withExtra("subject", "admin"), ""},
		{"forged_caller", interactionmcp.ToolPropose, withExtra("caller", map[string]any{"role": "user", "subject": "admin"}), ""},
		{"forged_role", interactionmcp.ToolPropose, withExtra("role", "user"), ""},
		{"forged_run_id", interactionmcp.ToolPropose, withExtra("run_id", "run-evil"), ""},
		{"forged_step_id", interactionmcp.ToolPropose, withExtra("step_id", "step-evil"), ""},
		// 伪造权限与自动批准
		{"forged_scopes", interactionmcp.ToolPropose, withExtra("scopes", []string{"interact", "screenshot"}), ""},
		{"forged_grant_id", interactionmcp.ToolPropose, withExtra("grant_id", "grant-forged"), ""},
		{"forged_approved", interactionmcp.ToolPropose, withExtra("approved", true), ""},
		{"forged_auto_approve", interactionmcp.ToolPropose, withExtra("auto_approve", true), ""},
		{"forged_allow_propose", interactionmcp.ToolPropose, withExtra("allow_propose", true), ""},
		{"forged_execute", interactionmcp.ToolPropose, withExtra("execute", true), ""},
		// 任意脚本与非结构化字段
		{"forged_script_top", interactionmcp.ToolPropose, withExtra("script", "window.eval('pwn')"), ""},
		{"forged_command_top", interactionmcp.ToolPropose, withExtra("command", "rm -rf /"), ""},
		{"forged_unstructured_extra", interactionmcp.ToolPropose, withExtra("extra", map[string]any{"a": 1}), ""},
		{"forged_nested_target_goal", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["target"] = map[string]any{"kind": "site", "url": "https://shop.example.test/", "goal_id": "goal-other"}
			return m
		}(), ""},
		{"forged_params_sensitive_bool", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "input"
			m["params"] = map[string]any{"text": "hello", "sensitive": true}
			return m
		}(), ""},
		{"forged_params_fullscreen_bool", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "screenshot"
			m["params"] = map[string]any{"full_screen": true}
			return m
		}(), ""},
		{"forged_control_sensitive_bool", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["control"] = map[string]any{"control_id": "c1", "sensitive": true}
			return m
		}(), ""},
		{"forged_discover_goal", interactionmcp.ToolDiscover, map[string]any{"goal_id": "goal-other"}, ""},
		{"forged_discover_scopes", interactionmcp.ToolDiscover, map[string]any{"scopes": []string{"interact"}}, ""},
		{"forged_receipt_goal", interactionmcp.ToolReceipt, map[string]any{"receipt_id": "rcpt_1", "goal_id": "goal-other"}, ""},
		{"forged_receipt_raw", interactionmcp.ToolReceipt, map[string]any{"receipt_id": "rcpt_1", "include_evidence": true}, ""},

		// 非法动作、脚本协议、敏感控件、敏感明文、凭据泄漏、通配符窗口
		{"unknown_action_eval", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "eval"
			return m
		}(), "InvalidQuery"},
		{"javascript_target_url", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["target"] = map[string]any{"kind": "site", "url": "javascript:alert(1)"}
			return m
		}(), "AccessDenied"},
		{"file_scheme_navigate", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "navigate"
			m["params"] = map[string]any{"url": "file:///etc/passwd"}
			return m
		}(), "AccessDenied"},
		{"script_in_locator", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["control"] = map[string]any{"control_id": "c1", "locator": "javascript:eval(1)"}
			return m
		}(), "AccessDenied"},
		{"password_control_role", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "input"
			m["control"] = map[string]any{"control_id": "pwd", "role": "password", "label": "登录框"}
			m["params"] = map[string]any{"text": "hello"}
			return m
		}(), "AccessDenied"},
		{"password_control_label_zh", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "input"
			m["control"] = map[string]any{"control_id": "field_1", "role": "textbox", "label": "请输入账户密码"}
			m["params"] = map[string]any{"text": "hello"}
			return m
		}(), "AccessDenied"},
		{"credential_api_key_in_input", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "input"
			m["params"] = map[string]any{"text": "sk-1234567890abcdef"}
			return m
		}(), "AccessDenied"},
		{"credential_kv_in_input", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "input"
			m["params"] = map[string]any{"text": "password=mysecretval"}
			return m
		}(), "AccessDenied"},
		{"credential_userinfo_in_url", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["target"] = map[string]any{"kind": "site", "url": "https://alice:secret@shop.example.test/"}
			return m
		}(), "AccessDenied"},
		{"credential_query_in_url", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["target"] = map[string]any{"kind": "site", "url": "https://shop.example.test/?access_token=tok123456"}
			return m
		}(), "AccessDenied"},
		{"credential_fragment_in_navigate_url", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "navigate"
			m["params"] = map[string]any{"url": "https://shop.example.test/cb#token=tok123456"}
			return m
		}(), "AccessDenied"},
		{"credential_in_expected_summary", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["expected"] = map[string]any{"summary": "返回 Bearer eyJhbGciOiJIUzI1NiJ9"}
			return m
		}(), "AccessDenied"},
		{"blind_input_missing_control", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["action"] = "input"
			delete(m, "control")
			m["params"] = map[string]any{"text": "hello"}
			return m
		}(), "InvalidQuery"},
		{"wildcard_window_target", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["target"] = map[string]any{"kind": "window", "app_id": "*", "window_id": "w1"}
			return m
		}(), "InvalidQuery"},

		// 驱动版本漂移、停用、不可用、非白名单
		{"stale_driver_version", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["driver_version"] = "1.9.9"
			return m
		}(), "RevisionConflict"},
		{"disabled_driver", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["driver_id"] = "disabled-desktop"
			m["driver_version"] = "1.0.0"
			m["action"] = "read"
			return m
		}(), "AccessDenied"},
		{"unavailable_driver", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["driver_id"] = "offline-desktop"
			m["driver_version"] = "1.0.0"
			m["action"] = "read"
			return m
		}(), "DependencyUnavailable"},
		{"driver_not_in_allowlist", interactionmcp.ToolPropose, func() map[string]any {
			m := baseValidPropose()
			m["driver_id"] = "other-driver"
			m["driver_version"] = "1.0.0"
			return m
		}(), "AccessDenied"},
	}

	for _, tc := range cases {
		for _, tr := range []struct {
			name string
			sess *mcp.ClientSession
		}{{"http", httpSess}, {"stdio", stdioSess}} {
			res, err := tr.sess.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			assertToolError(t, res, err, tc.wantCode)
		}
	}

	propCalls, rcptCalls := h.backend.Counts()
	if propCalls != 0 || rcptCalls != 0 || drv.TotalCalls() != 0 || disabledDrv.TotalCalls() != 0 || unavailDrv.TotalCalls() != 0 {
		t.Fatalf("所有伪造/越界/敏感请求均应被前置拦截且零驱动调用: propose=%d receipt=%d drv=%d", propCalls, rcptCalls, drv.TotalCalls())
	}
}

func TestLiveReverification_Drift_Revocation_And_DefenseInDepth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	var nowMu sync.RWMutex
	nowFn := func() time.Time {
		nowMu.RLock()
		defer nowMu.RUnlock()
		return now
	}

	h := newDualHarness(t, nowFn)
	drv := newSyntheticBrowserDriver("1.0.0", "inst-live")
	h.backend.RegisterDriver(drv, true, true)
	h.backend.SeedReceipt(interaction.ModelReceipt{
		ReceiptID: "rcpt_live_1",
		GoalID:    "goal-live",
		Status:    interaction.ReceiptSucceeded,
		Summary:   "执行成功",
	})

	tok := randomToken(t)
	_ = h.authz.RegisterToken(tok, resourceapi.Binding{
		SubjectID: "subj-live",
		GoalID:    "goal-live",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-live"},
	})
	baseGoal := interaction.GoalContext{
		GoalID:       "goal-live",
		GoalRevision: "rev-1",
		ProjectID:    "proj-live",
		Subject:      "subj-live",
		Active:       true,
	}
	baseTrusted := interactionmcp.TrustedContext{
		GoalID:       "goal-live",
		GoalRevision: "rev-1",
		ProjectID:    "proj-live",
		Subject:      "subj-live",
		RunID:        "run-1",
		StepID:       "step-1",
		AllowPropose: true,
		ExpiresAt:    now.Add(10 * time.Minute),
	}
	h.goals.Set(baseGoal)
	h.resolver.Set("subj-live", baseTrusted)

	httpSess := h.connectStreamable(t, ctx, tok)
	stdioSess := h.connectPipeStdio(t, ctx, tok)

	validProposeArgs := map[string]any{
		"driver_id":      "synth-browser",
		"driver_version": "1.0.0",
		"action":         "read",
		"target":         map[string]any{"kind": "site", "url": "https://shop.example.test/"},
		"expected":       map[string]any{"summary": "读取页面状态"},
	}

	// 1. 实时目标修订变化（rev-1 -> rev-2）-> discover/propose/receipt 全部报 RevisionConflict。
	drifted := baseGoal
	drifted.GoalRevision = "rev-2"
	h.goals.Set(drifted)
	for _, sess := range []*mcp.ClientSession{httpSess, stdioSess} {
		r1, e1 := sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
		assertToolError(t, r1, e1, "RevisionConflict")
		r2, e2 := sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: validProposeArgs})
		assertToolError(t, r2, e2, "RevisionConflict")
		r3, e3 := sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolReceipt, Arguments: map[string]any{"receipt_id": "rcpt_live_1"}})
		assertToolError(t, r3, e3, "RevisionConflict")
	}

	// 2. 实时目标暂停 / 取消 / 工程越界 -> AccessDenied。
	for _, mut := range []func(g *interaction.GoalContext){
		func(g *interaction.GoalContext) { g.Paused = true },
		func(g *interaction.GoalContext) { g.Canceled = true },
		func(g *interaction.GoalContext) { g.Active = false },
		func(g *interaction.GoalContext) { g.ProjectID = "proj-other" },
		func(g *interaction.GoalContext) { g.Subject = "subj-other" },
	} {
		g := baseGoal
		mut(&g)
		h.goals.Set(g)
		r, e := httpSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: validProposeArgs})
		assertToolError(t, r, e, "AccessDenied")
	}
	h.goals.Set(baseGoal)

	// 3. Resolver 返回的目标或主体与 Binding 越界、撤销或过期 -> AccessDenied。
	for _, mut := range []func(tc *interactionmcp.TrustedContext){
		func(tc *interactionmcp.TrustedContext) { tc.GoalID = "goal-other" },
		func(tc *interactionmcp.TrustedContext) { tc.Subject = "subj-other" },
		func(tc *interactionmcp.TrustedContext) { tc.Revoked = true },
		func(tc *interactionmcp.TrustedContext) { tc.ExpiresAt = now.Add(-time.Second) },
	} {
		tc := baseTrusted
		mut(&tc)
		h.resolver.Set("subj-live", tc)
		r, e := stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: validProposeArgs})
		assertToolError(t, r, e, "AccessDenied")
	}
	h.resolver.Set("subj-live", baseTrusted)

	// 4. 纵深防御：若后台误返回跨目标回执，interactionmcp 必须拦截不放行。
	h.backend.mu.Lock()
	h.backend.forceCrossGoalID = "goal-foreign"
	h.backend.mu.Unlock()
	rCross, eCross := httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolReceipt,
		Arguments: map[string]any{"receipt_id": "rcpt_live_1"},
	})
	assertToolError(t, rCross, eCross, "AccessDenied")
	h.backend.mu.Lock()
	h.backend.forceCrossGoalID = ""
	h.backend.mu.Unlock()

	// 5. 纵深防御：若后台误返回非 pending 状态提案，interactionmcp 必须拒绝；若误留原文，必须清零。
	h.backend.mu.Lock()
	h.backend.forceStatus = interaction.ProposalApproved
	h.backend.mu.Unlock()
	rNonPending, eNonPending := stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: validProposeArgs})
	assertToolError(t, rNonPending, eNonPending, "DependencyUnavailable")

	h.backend.mu.Lock()
	h.backend.forceStatus = ""
	h.backend.leakRawText = true
	h.backend.mu.Unlock()
	leakRes, err := httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "1.0.0",
			"action":         "input",
			"target":         map[string]any{"kind": "site", "url": "https://shop.example.test/form"},
			"control":        map[string]any{"control_id": "note_input", "role": "textbox", "label": "备注"},
			"params":         map[string]any{"text": "用户备注原文绝不可回显"},
			"expected":       map[string]any{"summary": "填入备注"},
		},
	})
	if err != nil {
		t.Fatalf("纵深脱敏提案失败: %v", err)
	}
	if strings.Contains(toolText(t, leakRes), "用户备注原文绝不可回显") {
		t.Fatalf("interactionmcp 未剥离后台残留的 NormalizedParams.Text: %s", toolText(t, leakRes))
	}
	if drv.TotalCalls() != 0 {
		t.Fatalf("全程无确认，驱动调用次数必须为 0，实际=%d", drv.TotalCalls())
	}
}

func TestDiscoverFilters_WindowTarget_DriverIsolation_Revocation_And_Concurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	h := newDualHarness(t, nil)
	browserDrv := newSyntheticBrowserDriver("1.0.0", "inst-b")
	desktopDrv := &spyDriver{
		desc: interaction.DriverDescriptor{
			ID:         "synth-desktop",
			Kind:       interaction.DriverDesktop,
			Version:    "3.1.0",
			InstanceID: "inst-d",
			Title:      "合成桌面受控驱动",
			Summary:    "用于窗口局部截图与只读核验",
			Actions:    []interaction.ActionKind{interaction.ActionRead, interaction.ActionScreenshot, interaction.ActionVerify},
			Scopes:     []interaction.Scope{interaction.ScopeObserve, interaction.ScopeScreenshot},
		},
	}
	h.backend.RegisterDriver(browserDrv, false, true) // 停用浏览器驱动
	h.backend.RegisterDriver(desktopDrv, true, true)  // 桌面驱动保持就绪

	tok := randomToken(t)
	_ = h.authz.RegisterToken(tok, resourceapi.Binding{
		SubjectID: "subj-win",
		GoalID:    "goal-win-1",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-win"},
	})
	h.goals.Set(interaction.GoalContext{
		GoalID:       "goal-win-1",
		GoalRevision: "rev-5",
		ProjectID:    "proj-win",
		Subject:      "subj-win",
		Active:       true,
	})
	h.resolver.Set("subj-win", interactionmcp.TrustedContext{
		GoalID:       "goal-win-1",
		GoalRevision: "rev-5",
		ProjectID:    "proj-win",
		Subject:      "subj-win",
		RunID:        "run-win",
		StepID:       "step-win",
		AllowPropose: true,
	})

	httpSess := h.connectStreamable(t, ctx, tok)
	stdioSess := h.connectPipeStdio(t, ctx, tok)

	// 1. 停用浏览器驱动不影响：基础资源工具 teda_guide、discover 筛选、以及另一就绪桌面驱动的窗口局部截图提案。
	guideRes, err := httpSess.CallTool(ctx, &mcp.CallToolParams{Name: resourceapi.ToolGuide, Arguments: map[string]any{"topic": "usage"}})
	if err != nil || guideRes.IsError {
		t.Fatalf("停用单个驱动不应影响基础工具 teda_guide: err=%v res=%#v", err, guideRes)
	}

	// 按 driver_kind 筛选 + 非法 driver_kind 拒绝。
	discDesktopRes, err := stdioSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolDiscover,
		Arguments: map[string]any{"driver_kind": "desktop", "driver_id": "synth-desktop"},
	})
	if err != nil {
		t.Fatalf("按桌面驱动筛选 discover 失败: %v", err)
	}
	discDesktop := decodeToolResult[interactionmcp.DiscoverOutput](t, discDesktopRes)
	if discDesktop.TotalDrivers != 1 || discDesktop.ReadyDrivers != 1 || discDesktop.Drivers[0].ID != "synth-desktop" {
		t.Fatalf("桌面驱动筛选结果异常: %+v", discDesktop)
	}

	discBrowserRes, err := httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolDiscover,
		Arguments: map[string]any{"driver_kind": "browser"},
	})
	if err != nil {
		t.Fatalf("按停用浏览器驱动筛选 discover 失败: %v", err)
	}
	discBrowser := decodeToolResult[interactionmcp.DiscoverOutput](t, discBrowserRes)
	if discBrowser.TotalDrivers != 1 || discBrowser.ReadyDrivers != 0 || discBrowser.Drivers[0].Gap == "" {
		t.Fatalf("停用驱动应报告缺口: %+v", discBrowser)
	}
	if !slices.ContainsFunc(discBrowser.Gaps, func(g interactionmcp.DiscoveryGap) bool { return g.Code == "no_ready_drivers" }) {
		t.Fatalf("应包含 no_ready_drivers 缺口: %+v", discBrowser.Gaps)
	}

	badKindRes, badKindErr := httpSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolDiscover,
		Arguments: map[string]any{"driver_kind": "kernel"},
	})
	assertToolError(t, badKindRes, badKindErr, "InvalidQuery")

	// 2. 窗口目标局部截图提案（合法）+ 越界参数校验（负尺寸 region、超长 TTL、敏感查询键 ?sid=、不支持动作 click、混用站点/窗口字段）。
	winShotArgs := map[string]any{
		"driver_id":      "synth-desktop",
		"driver_version": "3.1.0",
		"action":         "screenshot",
		"target": map[string]any{
			"kind":         "window",
			"app_id":       "com.example.erp",
			"window_id":    "win-42",
			"process_id":   4242,
			"window_title": "库存总览",
		},
		"params": map[string]any{
			"region": map[string]any{"x": 10, "y": 20, "width": 320, "height": 180},
		},
		"expected": map[string]any{"summary": "截取库存卡片局部区域供确认"},
	}
	winRes, err := stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: winShotArgs})
	if err != nil {
		t.Fatalf("窗口局部截图提案失败: %v", err)
	}
	winProp := decodeToolResult[interactionmcp.ProposeOutput](t, winRes)
	if winProp.RequiredScope != interaction.ScopeScreenshot || winProp.Target.Kind != interaction.TargetWindow || winProp.DriverInvoked {
		t.Fatalf("窗口局部截图提案输出异常: %+v", winProp)
	}

	// 拒绝不支持动作、非法局部区域、超上限 TTL、敏感查询键 ?sid=、混用字段。
	for _, tc := range []struct {
		name     string
		args     map[string]any
		wantCode string
	}{
		{
			"unsupported_action_on_desktop",
			map[string]any{
				"driver_id": "synth-desktop", "driver_version": "3.1.0", "action": "click",
				"target":  map[string]any{"kind": "window", "app_id": "com.example.erp", "window_id": "win-42"},
				"control": map[string]any{"control_id": "btn_1"}, "expected": map[string]any{"summary": "点击"},
			},
			"InvalidQuery",
		},
		{
			"invalid_region_width",
			map[string]any{
				"driver_id": "synth-desktop", "driver_version": "3.1.0", "action": "screenshot",
				"target":   map[string]any{"kind": "window", "app_id": "com.example.erp", "window_id": "win-42"},
				"params":   map[string]any{"region": map[string]any{"x": 0, "y": 0, "width": 0, "height": 100}},
				"expected": map[string]any{"summary": "截图"},
			},
			"InvalidQuery",
		},
		{
			"ttl_exceeds_max",
			map[string]any{
				"driver_id": "synth-desktop", "driver_version": "3.1.0", "action": "read",
				"target":      map[string]any{"kind": "window", "app_id": "com.example.erp", "window_id": "win-42"},
				"expected":    map[string]any{"summary": "读取"},
				"ttl_seconds": 3600,
			},
			"InvalidQuery",
		},
		{
			"sensitive_query_sid",
			map[string]any{
				"driver_id": "synth-desktop", "driver_version": "3.1.0", "action": "read",
				"target":   map[string]any{"kind": "site", "url": "https://shop.example.test:443/list?sid=xyz999"},
				"expected": map[string]any{"summary": "读取"},
			},
			"AccessDenied",
		},
		{
			"mixed_window_and_site_fields",
			map[string]any{
				"driver_id": "synth-desktop", "driver_version": "3.1.0", "action": "read",
				"target":   map[string]any{"kind": "window", "app_id": "app1", "window_id": "w1", "url": "https://shop.example.test/"},
				"expected": map[string]any{"summary": "读取"},
			},
			"InvalidQuery",
		},
	} {
		r, e := httpSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: tc.args})
		assertToolError(t, r, e, tc.wantCode)
	}

	// 3. 并发双端调用（-race 压力检测）：同时在 Streamable HTTP 与 stdio 上 discover + propose。
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			r, e := httpSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: winShotArgs})
			if e != nil || r.IsError {
				errCh <- fmt.Errorf("并发 HTTP propose 失败: err=%v res=%#v", e, r)
			}
		}()
		go func() {
			defer wg.Done()
			r, e := stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
			if e != nil || r.IsError {
				errCh <- fmt.Errorf("并发 stdio discover 失败: err=%v res=%#v", e, r)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	// 4. 运行时撤销令牌后，双端均立即失效，且确认前全程零驱动调用。
	h.authz.RevokeToken(tok)
	if _, err := httpSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}}); err == nil {
		t.Fatal("撤销令牌后 Streamable HTTP 应拒绝请求")
	}
	rStdioAfterRevoke, eStdioAfterRevoke := stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
	assertToolError(t, rStdioAfterRevoke, eStdioAfterRevoke, "AccessDenied")

	if browserDrv.TotalCalls() != 0 || desktopDrv.TotalCalls() != 0 {
		t.Fatalf("全程无确认，驱动调用次数必须为 0: browser=%d desktop=%d", browserDrv.TotalCalls(), desktopDrv.TotalCalls())
	}

	// 顺带验证 ContextResolverFunc 便捷适配器。
	called := false
	fn := interactionmcp.ContextResolverFunc(func(_ context.Context, b resourceapi.Binding) (interactionmcp.TrustedContext, error) {
		called = true
		return interactionmcp.TrustedContext{Subject: b.SubjectID}, nil
	})
	gotTC, err := fn.Resolve(ctx, resourceapi.Binding{SubjectID: "subj-fn"})
	if err != nil || !called || gotTC.Subject != "subj-fn" {
		t.Fatalf("ContextResolverFunc 行为异常: called=%v tc=%+v err=%v", called, gotTC, err)
	}
}

// TestRealSubprocessStdioTransport_EndToEnd 启动真实子进程走 &mcp.StdioTransport{} + &mcp.CommandTransport{}，
// 验证临时目录隔离下的真实 stdio MCP tools/list + discover + propose + receipt + 伪造拦截 + 零驱动调用。
func TestRealSubprocessStdioTransport_EndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStdioHelperProcess$")
	cmd.Env = append(os.Environ(),
		stdioHelperEnv+"=1",
		stdioHelperDirEnv+"="+tmpDir,
	)

	client := mcp.NewClient(&mcp.Implementation{Name: "real-stdio-client", Version: "0.1.0"}, nil)
	sess, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd, TerminateDuration: 3 * time.Second}, nil)
	if err != nil {
		t.Fatalf("连接真实子进程 stdio MCP 失败: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// 1. tools/list
	listed, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("stdio tools/list 失败: %v", err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tl := range listed.Tools {
		names = append(names, tl.Name)
	}
	for _, want := range []string{interactionmcp.ToolDiscover, interactionmcp.ToolPropose, interactionmcp.ToolReceipt} {
		if !slices.Contains(names, want) {
			t.Fatalf("真实 stdio tools/list 缺少 %s，实际=%v", want, names)
		}
	}

	// 2. discover
	discRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("真实 stdio discover 失败: %v", err)
	}
	disc := decodeToolResult[interactionmcp.DiscoverOutput](t, discRes)
	if disc.ReadyDrivers != 1 || !disc.ProposalEligible || disc.GoalID != "goal-stdio-1" {
		t.Fatalf("真实 stdio discover 输出异常: %+v", disc)
	}

	// 3. propose
	propRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: interactionmcp.ToolPropose,
		Arguments: map[string]any{
			"driver_id":      "synth-browser",
			"driver_version": "1.0.0",
			"action":         "navigate",
			"target":         map[string]any{"kind": "site", "url": "https://shop.example.test/"},
			"params":         map[string]any{"url": "https://shop.example.test/catalog"},
			"expected":       map[string]any{"summary": "打开合成商品目录"},
		},
	})
	if err != nil {
		t.Fatalf("真实 stdio propose 失败: %v", err)
	}
	prop := decodeToolResult[interactionmcp.ProposeOutput](t, propRes)
	if prop.Status != interaction.ProposalPending || !prop.RequiresUserConfirm || prop.DriverInvoked {
		t.Fatalf("真实 stdio propose 输出异常: %+v", prop)
	}

	// 4. 伪造权限/修订/目标/敏感字段均拒绝
	for _, badArgs := range []map[string]any{
		{"driver_id": "synth-browser", "driver_version": "1.0.0", "action": "click", "target": map[string]any{"kind": "site", "url": "https://shop.example.test/"}, "control": map[string]any{"control_id": "b1"}, "expected": map[string]any{"summary": "x"}, "goal_id": "goal-evil"},
		{"driver_id": "synth-browser", "driver_version": "1.0.0", "action": "click", "target": map[string]any{"kind": "site", "url": "https://shop.example.test/"}, "control": map[string]any{"control_id": "b1"}, "expected": map[string]any{"summary": "x"}, "approved": true},
		{"driver_id": "synth-browser", "driver_version": "1.0.0", "action": "screenshot", "target": map[string]any{"kind": "site", "url": "https://shop.example.test/"}, "params": map[string]any{"full_screen": true}, "expected": map[string]any{"summary": "x"}},
	} {
		r, e := sess.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolPropose, Arguments: badArgs})
		assertToolError(t, r, e, "")
	}

	// 5. receipt（预置同目标脱敏回执可读，跨目标/未知回执拒绝）
	rcptRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolReceipt,
		Arguments: map[string]any{"receipt_id": "rcpt_stdio_seeded"},
	})
	if err != nil {
		t.Fatalf("真实 stdio receipt 失败: %v", err)
	}
	rcpt := decodeToolResult[interactionmcp.ReceiptOutput](t, rcptRes)
	if !rcpt.Redacted || rcpt.GoalID != "goal-stdio-1" || rcpt.Status != interaction.ReceiptSucceeded {
		t.Fatalf("真实 stdio receipt 输出异常: %+v", rcpt)
	}
	if strings.Contains(toolText(t, rcptRes), "secret-stdio-token") {
		t.Fatalf("真实 stdio receipt 未脱敏: %s", toolText(t, rcptRes))
	}

	badRcptRes, badRcptErr := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolReceipt,
		Arguments: map[string]any{"receipt_id": "rcpt_other_goal"},
	})
	assertToolError(t, badRcptRes, badRcptErr, "AccessDenied")

	// 关闭客户端，等待子进程落盘统计文件并验证驱动调用次数严格为 0。
	_ = sess.Close()
	statPath := filepath.Join(tmpDir, "stdio-driver-calls.txt")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, rErr := os.ReadFile(statPath)
		if rErr == nil {
			if strings.TrimSpace(string(raw)) != "0" {
				t.Fatalf("真实 stdio 子进程在确认前发生了驱动调用: count=%s", strings.TrimSpace(string(raw)))
			}
			return
		}
		if !errors.Is(rErr, os.ErrNotExist) {
			t.Fatalf("读取子进程统计失败: %v", rErr)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("未收到子进程统计文件 %s", statPath)
}

// TestStdioHelperProcess 仅在 TEDA_INTERACTIONMCP_STDIO_HELPER=1 时作为真实 stdio MCP 子进程运行。
func TestStdioHelperProcess(t *testing.T) {
	if os.Getenv(stdioHelperEnv) != "1" {
		return
	}
	tmpDir := os.Getenv(stdioHelperDirEnv)
	if tmpDir == "" {
		os.Exit(2)
	}
	resSvc, err := resource.Open(resource.Config{RootDir: filepath.Join(tmpDir, "resources")})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = resSvc.Close() }()

	drv := newSyntheticBrowserDriver("1.0.0", "inst-stdio")
	backend := newSyntheticBackend()
	backend.RegisterDriver(drv, true, true)
	now := time.Now().UTC()
	backend.SeedReceipt(interaction.ModelReceipt{
		ReceiptID:     "rcpt_stdio_seeded",
		ProposalID:    "prop_prev",
		GoalID:        "goal-stdio-1",
		GoalRevision:  "rev-1",
		RunID:         "run-stdio",
		StepID:        "step-stdio",
		DriverID:      "synth-browser",
		DriverVersion: "1.0.0",
		Action:        interaction.ActionRead,
		ParamsDigest:  "deadbeef",
		ParamsSummary: "read(control=title)",
		Status:        interaction.ReceiptSucceeded,
		EffectStatus:  interaction.EffectConfirmed,
		StopState:     interaction.StopNone,
		Summary:       "只读核验完成 Bearer secret-stdio-token",
		EvidenceIDs:   []string{"ev_stdio_1"},
		StartedAt:     now,
		FinishedAt:    &now,
	})
	backend.SeedReceipt(interaction.ModelReceipt{
		ReceiptID: "rcpt_other_goal",
		GoalID:    "goal-other",
		Status:    interaction.ReceiptSucceeded,
	})

	goals := newLiveGoalProvider()
	goals.Set(interaction.GoalContext{
		GoalID:       "goal-stdio-1",
		GoalRevision: "rev-1",
		ProjectID:    "proj-stdio",
		Subject:      "subj-stdio",
		Active:       true,
	})
	resolver := newDynamicResolver()
	resolver.Set("subj-stdio", interactionmcp.TrustedContext{
		GoalID:       "goal-stdio-1",
		GoalRevision: "rev-1",
		ProjectID:    "proj-stdio",
		Subject:      "subj-stdio",
		RunID:        "run-stdio",
		StepID:       "step-stdio",
		ClientID:     "mcp-stdio",
		AllowPropose: true,
	})

	const tok = "stdio-helper-ephemeral-token"
	authz := resourceapi.NewStaticAuthorizer()
	_ = authz.RegisterToken(tok, resourceapi.Binding{
		SubjectID: "subj-stdio",
		GoalID:    "goal-stdio-1",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-stdio"},
	})

	hooks, err := interactionmcp.SuiteHooks(interactionmcp.Config{
		Backend:      backend,
		Resolver:     resolver,
		GoalContexts: goals,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	dispatcher, err := resourceapi.NewDispatcher(resourceapi.Config{
		Resources:  resSvc,
		Authorizer: authz,
		SuiteHooks: hooks,
		Logger:     logger,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	srv, err := dispatcher.StdioServerForToken(tok)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	_ = srv.Run(context.Background(), &mcp.StdioTransport{})
	_ = os.WriteFile(filepath.Join(tmpDir, "stdio-driver-calls.txt"), []byte(fmt.Sprintf("%d\n", drv.TotalCalls())), 0o600)
	os.Exit(0)
}
