package tui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/backend"
	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// tuiCodingPreviewTestProvider 是隔离的商品卡独立副本 HTTP 预览提供器，
// 真实监听 127.0.0.1:0 提供商品卡 HTML 并在每次校验时重算摘要。
type tuiCodingPreviewTestProvider struct {
	mu           sync.Mutex
	srv          *httptest.Server
	files        map[string]string
	patchDigest  string
	deliveryID   string
	deliveryVer  int
	tampered     bool
	resolveCalls atomic.Int32
}

func newTUICodingPreviewTestProvider(t *testing.T, deliveryID string, deliveryVer int, patchDigest string, files map[string]string) *tuiCodingPreviewTestProvider {
	t.Helper()
	cp := make(map[string]string, len(files))
	for k, v := range files {
		cp[k] = v
	}
	p := &tuiCodingPreviewTestProvider{
		files:       cp,
		patchDigest: patchDigest,
		deliveryID:  deliveryID,
		deliveryVer: deliveryVer,
	}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/preview/tok-tui-1/")
		p.mu.Lock()
		body, ok := p.files[rel]
		tampered := p.tampered
		p.mu.Unlock()
		if !ok || tampered {
			http.Error(w, "preview unavailable", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Teda-Delivery-ID", p.deliveryID)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *tuiCodingPreviewTestProvider) ResolvePreview(_ context.Context, req backend.CodingDeliveryPreviewResolveRequest) (backend.CodingDeliveryPreviewTarget, error) {
	p.resolveCalls.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tampered {
		return backend.CodingDeliveryPreviewTarget{}, fmt.Errorf("%w: 预览副本已篡改", interaction.ErrDeliveryTampered)
	}
	rel := strings.TrimSpace(req.PreviewPath)
	if rel == "" {
		rel = "product-card.html"
	}
	body, ok := p.files[rel]
	if !ok {
		return backend.CodingDeliveryPreviewTarget{}, fmt.Errorf("%w: 独立副本中不存在 %q", interaction.ErrDeliveryInvalid, rel)
	}
	sum := sha256.Sum256([]byte(body))
	previewURL := p.srv.URL + "/preview/tok-tui-1/" + rel
	return backend.CodingDeliveryPreviewTarget{
		GoalID:          req.GoalID,
		WorkspaceID:     req.WorkspaceID,
		DeliveryID:      req.DeliveryID,
		DeliveryVersion: req.DeliveryVersion,
		TaskID:          req.TaskID,
		RunID:           req.RunID,
		CandidateID:     "cand-card-1",
		ApplyID:         "apply-card-1",
		PatchDigest:     req.PatchDigest,
		VerifierDigest:  "sha256:verifier-card-1",
		PreviewPath:     rel,
		PreviewDigest:   hex.EncodeToString(sum[:]),
		PreviewURL:      previewURL,
		SiteOrigin:      p.srv.URL,
	}, nil
}

func (p *tuiCodingPreviewTestProvider) VerifyPreview(_ context.Context, expected backend.CodingDeliveryPreviewTarget) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tampered {
		return fmt.Errorf("%w: 独立副本商品卡预览已被篡改", interaction.ErrDeliveryTampered)
	}
	body, ok := p.files[expected.PreviewPath]
	if !ok {
		return fmt.Errorf("%w: 预览文件缺失", interaction.ErrDeliveryTampered)
	}
	sum := sha256.Sum256([]byte(body))
	if hex.EncodeToString(sum[:]) != expected.PreviewDigest {
		return fmt.Errorf("%w: 预览文件摘要不匹配", interaction.ErrDeliveryTampered)
	}
	return nil
}

// tuiStockCardBrowserDriver 通过真实 HTTP GET 读取独立副本预览页，
// 依据页面内商品卡阈值规则模拟 #stock 输入、#check 点击与 #result 断言回读，并输出 SafeControls。
type tuiStockCardBrowserDriver struct {
	desc interaction.DriverDescriptor

	mu           sync.Mutex
	httpClient   *http.Client
	stockVal     string
	resultVal    string
	executeCalls atomic.Int32
	execActions  []interaction.ActionKind
}

func newTUIStockCardBrowserDriver() *tuiStockCardBrowserDriver {
	return &tuiStockCardBrowserDriver{
		desc: interaction.DriverDescriptor{
			ID:         "drv-t63-browser",
			Kind:       interaction.DriverBrowser,
			Version:    "1.0.0",
			InstanceID: "inst-t63-browser",
			Title:      "商品卡独立副本预览驱动",
			Summary:    "受控访问独立副本商品卡预览并执行填4/5、点击与断言回读",
			Actions: []interaction.ActionKind{
				interaction.ActionRead,
				interaction.ActionScreenshot,
				interaction.ActionClick,
				interaction.ActionInput,
				interaction.ActionVerify,
			},
			Scopes: []interaction.Scope{
				interaction.ScopeObserve,
				interaction.ScopeScreenshot,
				interaction.ScopeInteract,
			},
		},
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}
}

func (d *tuiStockCardBrowserDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *tuiStockCardBrowserDriver) fetchPreview(ctx context.Context, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("预览端点拒绝请求: HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (d *tuiStockCardBrowserDriver) safeControlsJSON() []byte {
	payload := map[string]any{
		"page": "product-card",
		"safe_controls": []map[string]any{
			{"control_id": "stock", "role": "textbox", "locator": "#stock", "label": "当前库存"},
			{"control_id": "check", "role": "button", "locator": "#check", "label": "检查库存"},
			{"control_id": "result", "role": "status", "locator": "#result", "label": "检查结果"},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func (d *tuiStockCardBrowserDriver) Observe(ctx context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	if _, err := d.fetchPreview(ctx, req.Target.URL); err != nil {
		return interaction.ObserveResult{TargetMatched: false, DriftReason: err.Error(), CurrentTarget: req.Target}, nil
	}
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "商品卡独立副本前置只读观察成功",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      d.safeControlsJSON(),
			Summary:   "商品卡安全控件观察",
		},
	}, nil
}

func (d *tuiStockCardBrowserDriver) Execute(ctx context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	html, err := d.fetchPreview(ctx, req.Target.URL)
	if err != nil {
		return interaction.ExecuteResult{NotApplied: true}, err
	}
	d.executeCalls.Add(1)
	d.mu.Lock()
	d.execActions = append(d.execActions, req.Action)
	switch req.Action {
	case interaction.ActionInput:
		if req.Params.ClearFirst {
			d.stockVal = req.Params.Text
		} else {
			d.stockVal += req.Params.Text
		}
	case interaction.ActionClick:
		if req.Control.ControlID == "check" || req.Control.Locator == "#check" {
			n, convErr := strconv.Atoi(strings.TrimSpace(d.stockVal))
			if convErr == nil && strings.Contains(html, "low 库存紧张") && n < 5 {
				d.resultVal = "low 库存紧张"
			} else {
				d.resultVal = "ok"
			}
		}
	}
	curRes := d.resultVal
	d.mu.Unlock()
	return interaction.ExecuteResult{
		DriverReceiptID: "bu-card-" + req.ClaimID,
		Applied:         true,
		Summary:         fmt.Sprintf("已执行 %s（当前结果:%s）", req.Action, firstNonEmpty(curRes, "未触发")),
		Evidence: []interaction.EvidencePayload{{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      d.safeControlsJSON(),
			Summary:   fmt.Sprintf("执行后商品卡快照(%s)", req.Action),
		}},
	}, nil
}

func (d *tuiStockCardBrowserDriver) Verify(ctx context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	if _, err := d.fetchPreview(ctx, req.Target.URL); err != nil {
		return interaction.VerifyResult{Verified: false, Summary: err.Error()}, nil
	}
	d.mu.Lock()
	curRes := d.resultVal
	d.mu.Unlock()
	now := time.Now().UTC()
	var results []interaction.AssertionResult
	allOK := true
	for _, a := range req.Expected.Assertions {
		passed := false
		switch a.Kind {
		case "control_text_contains":
			passed = strings.Contains(curRes, a.ExpectedValue)
		case "control_text_equals":
			passed = strings.TrimSpace(curRes) == strings.TrimSpace(a.ExpectedValue)
		default:
			passed = true
		}
		if !passed {
			allOK = false
		}
		results = append(results, interaction.AssertionResult{
			ID:          a.ID,
			Kind:        a.Kind,
			ControlID:   a.ControlID,
			Passed:      passed,
			Summary:     fmt.Sprintf("控件 %s 断言(%s=%q) => %t", a.ControlID, a.Kind, a.ExpectedValue, passed),
			EvaluatedAt: now,
		})
	}
	return interaction.VerifyResult{
		Verified:        allOK,
		AppliedObserved: allOK,
		Summary:         fmt.Sprintf("商品卡断言核验(%t)", allOK),
		Assertions:      results,
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      d.safeControlsJSON(),
			Summary:   "商品卡核验后快照",
		},
	}, nil
}

func (d *tuiStockCardBrowserDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	return interaction.CancelResult{Acknowledged: true, Stopped: true}, nil
}

// tuiPracticeWindowDesktopDriver 模拟获准的本地练习窗口驱动：
// 严格校验 ContextID / WindowID，记录填入文本与发送次数，并故意在回执/证据中夹带明文以验证服务端/TUI脱敏。
type tuiPracticeWindowDesktopDriver struct {
	desc interaction.DriverDescriptor

	mu           sync.Mutex
	appID        string
	windowID     string
	windowTitle  string
	processID    int
	filledText   string
	sentClicks   int
	executeCalls atomic.Int32
}

func (d *tuiPracticeWindowDesktopDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *tuiPracticeWindowDesktopDriver) Observe(_ context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	if req.Target.Kind != interaction.TargetWindow || strings.TrimSpace(req.Target.WindowID) == "" || strings.TrimSpace(req.Target.ContextID) == "" {
		return interaction.ObserveResult{}, fmt.Errorf("%w: 桌面驱动要求显式 WindowID 与 ContextID", interaction.ErrInvalidInput)
	}
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "练习窗口前置只读观察成功",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(`{"safe_controls":[{"control_id":"draft-input","role":"textbox","label":"客服练习输入框"}]}`),
			Summary:   "练习窗口观察",
		},
	}, nil
}

func (d *tuiPracticeWindowDesktopDriver) Execute(_ context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.executeCalls.Add(1)
	d.mu.Lock()
	if req.Action == interaction.ActionInput {
		d.filledText = req.Params.Text
	} else if req.Action == interaction.ActionClick {
		d.sentClicks++
	}
	txt := req.Params.Text
	d.mu.Unlock()
	return interaction.ExecuteResult{
		DriverReceiptID: "cu-prac-" + req.ClaimID,
		Applied:         true,
		Summary:         "已填入练习窗口：" + txt,
		Evidence: []interaction.EvidencePayload{{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(fmt.Sprintf(`{"control":%q,"attempt_leak":%q}`, req.Control.ControlID, txt)),
			Summary:   "练习窗口证据：" + txt,
		}},
	}, nil
}

func (d *tuiPracticeWindowDesktopDriver) Verify(_ context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	now := time.Now().UTC()
	var results []interaction.AssertionResult
	for _, a := range req.Expected.Assertions {
		results = append(results, interaction.AssertionResult{
			ID:          a.ID,
			Kind:        a.Kind,
			ControlID:   a.ControlID,
			Passed:      true,
			Summary:     "练习窗口状态已核验",
			EvaluatedAt: now,
		})
	}
	return interaction.VerifyResult{
		Verified:        true,
		AppliedObserved: true,
		Summary:         "练习窗口核验通过",
		Assertions:      results,
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(`{"focused":true}`),
			Summary:   "练习窗口核验证据",
		},
	}, nil
}

func (d *tuiPracticeWindowDesktopDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	return interaction.CancelResult{Acknowledged: true, Stopped: true}, nil
}

func (d *tuiPracticeWindowDesktopDriver) snapshot() (filled string, sent int, calls int32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.filledText, d.sentClicks, d.executeCalls.Load()
}

// seedT63CodingGoalWithDelivery 在隔离 goalbook 中写入真实绑定 teda/coding v1 的目标与冻结补丁交付。
func seedT63CodingGoalWithDelivery(t *testing.T, stateDir, wsID, patchDigest string) (goalbook.Goal, goalbook.Delivery) {
	t.Helper()
	st, err := goalbook.OpenWorkspace(stateDir, wsID)
	if err != nil {
		t.Fatalf("goalbook.OpenWorkspace: %v", err)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{
		CommandID: "cmd-seed-topic",
		Title:     "商品卡低库存提示",
	})
	if err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	goal, _, err := st.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "cmd-seed-goal",
		TopicID:   topic.ID,
		Title:     "商品卡低于5显示库存紧张",
		Objective: "在独立副本商品卡中校验 4 显示 low 库存紧张，5 显示 ok",
	})
	if err != nil {
		t.Fatalf("CreateGoal: %v", err)
	}
	goal, _, err = st.UpdateGoal(goalbook.UpdateGoalInput{
		CommandMeta: goalbook.CommandMeta{
			CommandID:        "cmd-seed-suite",
			ExpectedRevision: goal.Revision,
		},
		GoalID: goal.ID,
		Suite: &goalbook.SuiteBinding{
			SuiteID:       uiprotocol.SuiteCodingID,
			SuiteRevision: uiprotocol.SuiteCodingRevision,
			Name:          "编码套件",
		},
	})
	if err != nil {
		t.Fatalf("UpdateGoal suite: %v", err)
	}
	goal, _, err = st.StartRun(goalbook.StartRunInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "cmd-seed-start-run"},
		GoalID:      goal.ID,
		RunID:       "run-card-1",
		TaskID:      "task-card-1",
		Agent:       "synth-agent",
		Kind:        "coding",
		Summary:     "生成商品卡候选补丁",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	goal, _, err = st.FinishRun(goalbook.FinishRunInput{
		CommandMeta: goalbook.CommandMeta{
			CommandID:        "cmd-seed-finish-run",
			ExpectedRevision: goal.Revision,
		},
		GoalID:  goal.ID,
		RunID:   "run-card-1",
		Status:  "succeeded",
		Summary: "独立验收通过并冻结补丁",
		Delivery: &goalbook.Delivery{
			Kind:          "code_patch",
			Status:        goalbook.DeliveryReady,
			TaskID:        "task-card-1",
			SuiteID:       uiprotocol.SuiteCodingID,
			SuiteRevision: uiprotocol.SuiteCodingRevision,
			Summary:       "商品卡库存阈值补丁（<5 显示 low 库存紧张，>=5 显示 ok）",
			Artifacts: []goalbook.ArtifactRef{
				{Kind: "patch", Path: "patch/card.diff", Digest: patchDigest, Summary: "冻结商品卡补丁"},
			},
		},
	})
	if err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if len(goal.Deliveries) != 1 {
		t.Fatalf("期望 1 条编程交付，实际 %d", len(goal.Deliveries))
	}
	return goal, goal.Deliveries[0]
}

// waitTUIDeliveryReceiptTerminal 通过 TUI 只读刷新等待指定提案回执抵达终态。
func waitTUIDeliveryReceiptTerminal(t *testing.T, m *model, proposalID string) uiprotocol.InteractionReceipt {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		runInteractionCmd(m, m.startInteractionGet())
		for _, r := range m.board.interaction.data.Receipts {
			if r.ProposalID == proposalID && r.Status != string(interaction.ReceiptRunning) {
				return r
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("等待提案 %s 执行回执超时，当前回执=%+v", proposalID, m.board.interaction.data.Receipts)
	return uiprotocol.InteractionReceipt{}
}

func selectCodingActionInProposeForm(t *testing.T, m *model, wantAction string) {
	t.Helper()
	for i := 0; i < 8; i++ {
		if m.board.interaction.currentAction() == wantAction {
			return
		}
		_, _ = m.handleInteractionKey(tea.KeyPressMsg{Code: 'a', Mod: tea.ModCtrl})
	}
	t.Fatalf("无法切到目标动作 %q，当前=%q 可用=%v", wantAction, m.board.interaction.currentAction(), m.board.interaction.availableActions())
}

func selectAssertKindInProposeForm(t *testing.T, m *model, wantKind string) {
	t.Helper()
	for i := 0; i < 5; i++ {
		if m.board.interaction.currentAssertKind() == wantKind {
			return
		}
		_, _ = m.handleInteractionKey(tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl})
	}
	t.Fatalf("无法切到目标断言类型 %q，当前=%q", wantKind, m.board.interaction.currentAssertKind())
}

func newRealT63CodingTUIHarness(t *testing.T) (*model, *tuiStockCardBrowserDriver, string, string, string) {
	t.Helper()
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	budgetPath := filepath.Join(t.TempDir(), "budget.json")
	const wsID = "ws-t63-recovery-tui"
	const token = "tui-t63-recovery-tok01"
	const patchDigest = "sha256:card-patch-digest-recovery-v1"
	const originalPlaceholder = "<!-- 原工程占位，严禁被预览核验修改 -->\n"

	origFile := filepath.Join(wsDir, "product-card.html")
	if err := os.WriteFile(origFile, []byte(originalPlaceholder), 0o600); err != nil {
		t.Fatalf("write original file: %v", err)
	}

	goal, dlv := seedT63CodingGoalWithDelivery(t, stateDir, wsID, patchDigest)
	cardHTML := `<html><body><input id="stock"/><button id="check">检查</button><span id="result"></span><!-- low 库存紧张 / ok --></body></html>`
	previewProv := newTUICodingPreviewTestProvider(t, dlv.ID, dlv.Version, patchDigest, map[string]string{
		"product-card.html": cardHTML,
	})
	browserDrv := newTUIStockCardBrowserDriver()

	svc, err := backend.New(backend.Config{
		Workspace:          wsDir,
		WorkspaceID:        wsID,
		Token:              token,
		StateDir:           stateDir,
		BudgetSettingsPath: budgetPath,
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		InteractionDrivers: []interaction.Driver{browserDrv},
		Interaction: &backend.InteractionConfig{
			DefaultActionTimeout: 10 * time.Second,
			MaxActionTimeout:     30 * time.Second,
		},
	})
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(func() { svc.Close() })
	svc.SetCodingDeliveryPreviewProvider(previewProv)

	httpSrv := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(httpSrv.Close)

	cli, err := uiclient.New(uiclient.Config{URL: httpSrv.URL, Token: token, InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatalf("uiclient.New: %v", err)
	}
	var caps uiprotocol.CapabilitiesOut
	if err := cli.Call(context.Background(), uiprotocol.FuncCapabilitiesGet, uiprotocol.CapabilitiesArgs{}, &caps); err != nil {
		t.Fatalf("capabilities.get: %v", err)
	}

	m := newModel(cli, "", caps)
	m.width, m.height = 120, 36
	m.board.interaction.pollFastOverride = 5 * time.Millisecond
	m.board.interaction.pollIdleOverride = 5 * time.Millisecond
	m.mode = modeBoard
	m.board.screen = boardScreenMain
	boardOut, err := cli.BoardGet(context.Background(), uiprotocol.BoardGetArgs{IncludeClosed: true})
	if err != nil {
		t.Fatalf("BoardGet: %v", err)
	}
	m.board.data = boardOut
	m.board.loaded = true
	m.rebuildBoardItems(nil)
	for i, it := range m.board.items {
		if it.kind == "goal" && it.goalID == goal.ID {
			m.setBoardCursor(i)
			break
		}
	}
	_, cmd := m.handleBoardKey(tea.KeyPressMsg{Code: 'y', Text: "y"})
	runInteractionCmd(m, cmd)
	return m, browserDrv, dlv.ID, origFile, originalPlaceholder
}

func TestInteractionDeliveryMismatchRevokePartialScopeAndNoFallback(t *testing.T) {
	m, browserDrv, _, _, _ := newRealT63CodingTUIHarness(t)

	// 1. 首次授权 g1（observe + interact，保留不撤销），并制造一次 verification_mismatch。
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "g"})
	m.board.interaction.setFieldValue(interactionFieldPreviewPath, "product-card.html")
	_, cmd := m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	runInteractionCmd(m, cmd)

	// 触发不一致：click check 断言 result == "wrong-val"
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "5"})
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "p"})
	selectCodingActionInProposeForm(t, m, uiprotocol.InteractionActionClick)
	m.board.interaction.setFieldValue(interactionFieldControlID, "check")
	m.board.interaction.setFieldValue(interactionFieldControlLocator, "#check")
	selectAssertKindInProposeForm(t, m, "control_text_equals")
	m.board.interaction.setFieldValue(interactionFieldAssertControlID, "result")
	m.board.interaction.setFieldValue(interactionFieldAssertValue, "wrong-val")
	m.board.interaction.setFieldValue(interactionFieldExpectedSummary, "触发核验不一致")
	_, pCmd := m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	runInteractionCmd(m, pCmd)
	selMis, _ := m.board.interaction.selectedProposal()
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, aCmd := m.handleInteractionKey(tea.KeyPressMsg{Text: "y"})
	runInteractionCmd(m, aCmd)
	recMis := waitTUIDeliveryReceiptTerminal(t, m, selMis.ProposalID)
	if recMis.EffectStatus != string(interaction.EffectVerificationMismatch) {
		t.Fatalf("期望触发 verification_mismatch，实际=%+v", recMis)
	}

	// 2. 不撤销旧授权 g1，仅新授 observe（F5 取消勾选 interact）得到 g2。
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "5"})
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "g"})
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "y"})
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyF5}) // 取消 interact，仅留 observe
	m.board.interaction.setFieldValue(interactionFieldPreviewPath, "product-card.html")
	_, g2Cmd := m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	runInteractionCmd(m, g2Cmd)
	g2, okG2 := m.board.interaction.selectedGrant()
	if !okG2 || slices.Contains(g2.Scopes, uiprotocol.InteractionScopeInteract) {
		t.Fatalf("g2 应仅含 observe 不含 interact，实际=%+v", g2)
	}

	// 3. 仅有新授 observe 时：尝试提交需要 interact 的 input 提案必须在前端拦截，绝不回退旧授权 g1！
	callsBeforeBlocked := browserDrv.executeCalls.Load()
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "5"})
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "p"})
	if m.board.interaction.sub != interactionScreenProposeForm {
		t.Fatalf("已有新授 observe 应可进入提案表单，实际 sub=%v notice=%s", m.board.interaction.sub, m.board.interaction.notice)
	}
	selectCodingActionInProposeForm(t, m, uiprotocol.InteractionActionInput)
	m.board.interaction.setFieldValue(interactionFieldControlID, "stock")
	m.board.interaction.setFieldValue(interactionFieldControlLocator, "#stock")
	m.board.interaction.setFieldValue(interactionFieldInputText, "9")
	m.board.interaction.setFieldValue(interactionFieldExpectedSummary, "缺少新 interact 授权应拦截")
	_, blockedInputCmd := m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if blockedInputCmd != nil || m.board.interaction.sub != interactionScreenProposeForm ||
		!strings.Contains(m.board.interaction.notice, "禁止回退旧授权") {
		t.Fatalf("仅新授 observe 时提交 interact 提案应被拦截且不得回退旧授权：cmd=%v sub=%v notice=%s",
			blockedInputCmd, m.board.interaction.sub, m.board.interaction.notice)
	}

	// 改为 read（observe）则放行并执行。
	selectCodingActionInProposeForm(t, m, uiprotocol.InteractionActionRead)
	m.board.interaction.setFieldValue(interactionFieldExpectedSummary, "新授 observe 允许只读观察")
	_, readPropCmd := m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	runInteractionCmd(m, readPropCmd)
	selRead, _ := m.board.interaction.selectedProposal()
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, readAppCmd := m.handleInteractionKey(tea.KeyPressMsg{Text: "y"})
	runInteractionCmd(m, readAppCmd)
	recRead := waitTUIDeliveryReceiptTerminal(t, m, selRead.ProposalID)
	if recRead.Status != string(interaction.ReceiptSucceeded) || browserDrv.executeCalls.Load() != callsBeforeBlocked+1 {
		t.Fatalf("新授 observe 应仅放行 read，实际 rec=%+v calls=%d", recRead, browserDrv.executeCalls.Load())
	}

	// 4. 撤销新授权 g2 后（即使旧授权 g1 仍未撤销）：按 p 必须重新阻断，绝不回退 g1！
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "2"})
	m.board.interaction.selectItemByID(g2.GrantID)
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "x"})
	_, revG2Cmd := m.handleInteractionKey(tea.KeyPressMsg{Text: "y"})
	runInteractionCmd(m, revG2Cmd)

	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "5"})
	_, blockedAfterRevG2 := m.handleInteractionKey(tea.KeyPressMsg{Text: "p"})
	if blockedAfterRevG2 != nil || m.board.interaction.sub != interactionScreenMain {
		t.Fatalf("撤销新授权 g2 后不得回退旧授权 g1，按 p 必须阻断：cmd=%v sub=%v", blockedAfterRevG2, m.board.interaction.sub)
	}

	// 5. 再签发新授权 g3 并创建待审提案后打开审批弹窗，期间 g3 被撤销并经轮询同步：按 y 必须当场阻断！
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "g"})
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "y"})
	m.board.interaction.setFieldValue(interactionFieldPreviewPath, "product-card.html")
	_, g3Cmd := m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	runInteractionCmd(m, g3Cmd)
	g3, _ := m.board.interaction.selectedGrant()

	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "5"})
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Text: "p"})
	selectCodingActionInProposeForm(t, m, uiprotocol.InteractionActionRead)
	m.board.interaction.setFieldValue(interactionFieldExpectedSummary, "审批期间撤权阻断验证")
	_, p3Cmd := m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	runInteractionCmd(m, p3Cmd)
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.board.interaction.sub != interactionScreenReview {
		t.Fatalf("期望打开核查弹窗，实际=%v", m.board.interaction.sub)
	}

	// 模拟另一端撤销 g3 并只读刷新。
	cli := m.board.interaction.client
	if cli == nil {
		cli, _, _, _ = m.interactionBackend()
	}
	var revOut uiprotocol.InteractionGrantOut
	if err := cli.Call(context.Background(), uiprotocol.FuncInteractionRevoke, uiprotocol.InteractionRevokeArgs{
		InteractionCommandMeta: m.interactionCommandMeta("cmd-concurrent-rev-g3"),
		GrantID:                g3.GrantID,
		Reason:                 "并发撤销新授权",
	}, &revOut); err != nil {
		t.Fatalf("concurrent revoke g3: %v", err)
	}
	runInteractionCmd(m, m.startInteractionGetWithMode(true))
	revView := m.boardBodyView()
	if !strings.Contains(revView, "交付绑定状态拦截") {
		t.Fatalf("审批弹窗在新授权被并发撤销后应实时告警：\n%s", revView)
	}
	callsBeforeBlockedApprove := browserDrv.executeCalls.Load()
	_, blockedYCmd := m.handleInteractionKey(tea.KeyPressMsg{Text: "y"})
	if blockedYCmd != nil || browserDrv.executeCalls.Load() != callsBeforeBlockedApprove {
		t.Fatalf("新授权被撤销后按 y 必须阻断批准，cmd=%v calls=%d", blockedYCmd, browserDrv.executeCalls.Load())
	}
}
