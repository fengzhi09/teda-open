package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// t63PreviewHTTPDriver 是一个按目标隔离的受控浏览器测试驱动：
// 真正通过 HTTP GET 访问服务端受控的独立副本商品卡预览地址，检验响应头与页面内容，
// 并统计每次 Observe/Execute/Verify 调用，确保拦截路径下 Execute 严格为 0。
type t63PreviewHTTPDriver struct {
	mu           sync.Mutex
	desc         interaction.DriverDescriptor
	httpClient   *http.Client
	lastURL      string
	lastBody     string
	lastStatus   int
	lastHeaders  http.Header
	executeCalls atomic.Int64
	verifyCalls  atomic.Int64
	failNextBody string // 若非空，执行后核验时返回该假内容以模拟证据不一致
	verifyHook   func(req interaction.VerifyRequest, res interaction.VerifyResult) interaction.VerifyResult
}

func (d *t63PreviewHTTPDriver) Descriptor() interaction.DriverDescriptor {
	return d.desc
}

func (d *t63PreviewHTTPDriver) fetch(ctx context.Context, rawURL string) (int, string, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, "", nil, err
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, "", resp.Header.Clone(), err
	}
	return resp.StatusCode, string(b), resp.Header.Clone(), nil
}

func (d *t63PreviewHTTPDriver) Observe(ctx context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	status, body, hdr, err := d.fetch(ctx, req.Target.URL)
	if err != nil {
		return interaction.ObserveResult{}, err
	}
	if status != http.StatusOK {
		return interaction.ObserveResult{
			TargetMatched: false,
			DriftReason:   fmt.Sprintf("预览页返回状态 %d", status),
			CurrentTarget: req.Target,
		}, nil
	}
	d.mu.Lock()
	d.lastURL = req.Target.URL
	d.lastBody = body
	d.lastStatus = status
	d.lastHeaders = hdr
	d.mu.Unlock()
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "独立副本商品卡预览观察成功",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(fmt.Sprintf(`{"url":%q,"status":%d,"bytes":%d}`, req.Target.URL, status, len(body))),
			Summary:   "独立副本预览前置观察",
		},
	}, nil
}

func (d *t63PreviewHTTPDriver) Execute(ctx context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.executeCalls.Add(1)
	status, body, hdr, err := d.fetch(ctx, req.Target.URL)
	if err != nil {
		return interaction.ExecuteResult{NotApplied: true}, err
	}
	if status != http.StatusOK {
		return interaction.ExecuteResult{NotApplied: true}, fmt.Errorf("预览端点拒绝请求: HTTP %d", status)
	}
	d.mu.Lock()
	d.lastURL = req.Target.URL
	d.lastBody = body
	d.lastStatus = status
	d.lastHeaders = hdr
	d.mu.Unlock()
	return interaction.ExecuteResult{
		DriverReceiptID: "bu-rcp-" + req.ClaimID,
		Applied:         true,
		Summary:         "已只读读取独立副本商品卡预览页",
		Evidence: []interaction.EvidencePayload{{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(fmt.Sprintf(`{"url":%q,"status":%d,"delivery_hdr":%q}`, req.Target.URL, status, hdr.Get("X-Teda-Delivery-ID"))),
			Summary:   "独立副本预览核验快照",
		}},
	}, nil
}

func (d *t63PreviewHTTPDriver) Verify(ctx context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	d.verifyCalls.Add(1)
	status, body, _, err := d.fetch(ctx, req.Target.URL)
	if err != nil {
		return interaction.VerifyResult{}, err
	}
	d.mu.Lock()
	override := d.failNextBody
	d.mu.Unlock()
	if override != "" {
		body = override
	}
	now := time.Now().UTC()
	var results []interaction.AssertionResult
	allOK := status == http.StatusOK
	for _, a := range req.Expected.Assertions {
		passed := status == http.StatusOK && strings.Contains(body, a.ExpectedValue)
		if !passed {
			allOK = false
		}
		results = append(results, interaction.AssertionResult{
			ID:          a.ID,
			Kind:        a.Kind,
			ControlID:   a.ControlID,
			Passed:      passed,
			Summary:     fmt.Sprintf("页面预览断言 %s passed=%t", a.Kind, passed),
			EvaluatedAt: now,
		})
	}
	res := interaction.VerifyResult{
		Verified:        allOK,
		AppliedObserved: allOK,
		Summary:         fmt.Sprintf("独立副本预览断言核验完成(passed=%t)", allOK),
		Assertions:      results,
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(fmt.Sprintf(`{"status":%d,"passed":%t}`, status, allOK)),
			Summary:   "独立副本预览核验结果",
		},
	}
	d.mu.Lock()
	hook := d.verifyHook
	d.mu.Unlock()
	if hook != nil {
		res = hook(req, res)
	}
	return res, nil
}

func (d *t63PreviewHTTPDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	return interaction.CancelResult{Acknowledged: true, Stopped: true}, nil
}

// t63PracticeDesktopDriver 是模拟已绑定本地练习窗口的受控桌面驱动：
// 支持聚焦/失焦切换、记录填入文本、绝不自动发送，并故意在证据中夹带原文以检验引擎脱敏拦截。
type t63PracticeDesktopDriver struct {
	mu           sync.Mutex
	desc         interaction.DriverDescriptor
	focused      bool
	obscured     bool
	windowID     string
	appID        string
	processID    int
	windowTitle  string
	boxText      string
	sentCount    int
	executeCalls atomic.Int64
	lastAction   interaction.ActionKind
}

func newT63PracticeDesktopDriver(id, version, inst string) *t63PracticeDesktopDriver {
	return &t63PracticeDesktopDriver{
		desc: interaction.DriverDescriptor{
			ID:         id,
			Kind:       interaction.DriverDesktop,
			Version:    version,
			InstanceID: inst,
			Title:      "T63 本地练习窗口测试驱动",
			Summary:    "模拟已绑定本地练习窗口输入与失焦核验",
			Actions: []interaction.ActionKind{
				interaction.ActionRead,
				interaction.ActionInput,
				interaction.ActionClick,
				interaction.ActionVerify,
			},
			Scopes: []interaction.Scope{
				interaction.ScopeObserve,
				interaction.ScopeInteract,
			},
		},
		focused:     true,
		windowID:    "0x2201",
		appID:       "practice-chat",
		processID:   7788,
		windowTitle: "客服练习窗口 - S1",
	}
}

func (d *t63PracticeDesktopDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *t63PracticeDesktopDriver) setFocused(v bool) {
	d.mu.Lock()
	d.focused = v
	d.mu.Unlock()
}

func (d *t63PracticeDesktopDriver) snapshotBox() (string, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.boxText, d.sentCount
}

func (d *t63PracticeDesktopDriver) Observe(_ context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	d.mu.Lock()
	focused := d.focused
	obscured := d.obscured
	cur := interaction.TargetRef{
		Kind:        interaction.TargetWindow,
		ContextID:   req.Target.ContextID,
		AppID:       d.appID,
		ProcessID:   d.processID,
		WindowID:    d.windowID,
		WindowTitle: d.windowTitle,
	}
	d.mu.Unlock()
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        focused,
		Obscured:       obscured,
		CurrentTarget:  cur,
		CurrentControl: req.Control,
		Summary:        "练习窗口观察完成",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(fmt.Sprintf(`{"window_id":%q,"focused":%t}`, cur.WindowID, focused)),
			Summary:   "练习窗口前置观察",
		},
	}, nil
}

func (d *t63PracticeDesktopDriver) Execute(_ context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.executeCalls.Add(1)
	d.mu.Lock()
	d.lastAction = req.Action
	if req.Action == interaction.ActionInput {
		d.boxText = req.Params.Text
	} else if req.Action == interaction.ActionClick {
		d.sentCount++
	}
	txt := req.Params.Text
	d.mu.Unlock()
	return interaction.ExecuteResult{
		DriverReceiptID: "cu-rcp-" + req.ClaimID,
		Applied:         true,
		// 故意夹带草稿正文，验证引擎层强制脱敏使回执/证据绝不记录正文。
		Summary: "练习窗口填入结果：" + txt,
		Evidence: []interaction.EvidencePayload{{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(fmt.Sprintf(`{"control":%q,"leaked_try":%q}`, req.Control.ControlID, txt)),
			Summary:   "执行证据：" + txt,
		}},
	}, nil
}

func (d *t63PracticeDesktopDriver) Verify(_ context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	d.mu.Lock()
	focused := d.focused
	txt := d.boxText
	d.mu.Unlock()
	now := time.Now().UTC()
	var results []interaction.AssertionResult
	allOK := true
	for _, a := range req.Expected.Assertions {
		passed := true
		switch a.Kind {
		case "window_focused":
			passed = focused
		case "control_state":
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
			Summary:     "练习窗口核验通过",
			EvaluatedAt: now,
		})
	}
	return interaction.VerifyResult{
		Verified:        allOK,
		AppliedObserved: allOK,
		Summary:         "练习窗口核验：" + txt,
		Assertions:      results,
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "application/json",
			Data:      []byte(fmt.Sprintf(`{"focused":%t,"raw":%q}`, focused, txt)),
			Summary:   "练习窗口核验证据：" + txt,
		},
	}, nil
}

func (d *t63PracticeDesktopDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	return interaction.CancelResult{Acknowledged: true, Stopped: true}, nil
}

func waitInteractionReceiptTerminal(t *testing.T, cli *uiclient.Client, goalID, proposalID string) uiprotocol.InteractionReceipt {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		out, err := cli.InteractionGet(context.Background(), uiprotocol.InteractionGetArgs{
			GoalID:     goalID,
			ProposalID: proposalID,
		})
		if err == nil {
			for _, r := range out.Receipts {
				if r.ProposalID == proposalID && r.Status != string(interaction.ReceiptRunning) {
					return r
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等待提案 %s 执行回执终态超时", proposalID)
	return uiprotocol.InteractionReceipt{}
}

// TestInteractionDeliveryCodingPreviewProductionGrantAndRealBrowserE2E 验证生产入口的编程交付 BU 闭环：
// 从未被预授站点的已交付工程开始，不手工注册地址、不从 service 私有属性构造 grant、也不用假提供器；
// 验证裸提案 403、夹带 allowed_targets 被拒、外链/提交控件被拒、用户通过 DeliveryVerify 显式授权，
// 使用本机隔离 Chromium 对真实商品卡 HTML 完成：填 4 -> 点检查 -> 读回 low -> 改填 5 -> 点检查 -> 读回 ok -> 撤销授权。
func TestInteractionDeliveryCodingPreviewProductionGrantAndRealBrowserE2E(t *testing.T) {
	ctx := context.Background()

	// 真实交付商品卡 HTML（与 /tmp/.../product-card.html 一致，含内联脚本）。
	baseCard := `<!doctype html><html lang="zh"><meta charset="utf-8"><title>商品卡库存</title><output id="result">旧版</output></html>` + "\n"
	updatedCard := `<!doctype html><html lang="zh"><meta charset="utf-8"><title>商品卡库存</title>
<label for="stock">当前库存</label><input id="stock" inputmode="numeric">
<button id="check" type="button">检查库存</button>
<output id="result">未检查</output>
<script>
const el=id=>document.getElementById(id);
el("check").onclick=()=>{el("result").textContent=Number(el("stock").value)<5?"low 库存紧张":"ok"};
</script></html>` + "\n"

	fx := newDeliveryBackendFixture(
		t,
		"preview/product-card.html",
		map[string]string{
			"preview/product-card.html": baseCard,
			"preview/note.txt":          "same-dir-ok\n",
			"secret/outside.txt":        "outside-dir-forbidden\n",
			"README.md":                 "# 商品卡工程\n",
		},
		"low 库存紧张",
		[]runmodel.VerifierCheck{{Name: "stock-card", Args: []string{"1"}}},
		func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
			return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "preview", "product-card.html"), []byte(updatedCard), 0o600)
		},
	)
	goalRef, _ := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "商品卡库存检查", "交付低库存商品卡 HTML", "stock-card", taskruntime.StageSucceeded)

	// 启用生产默认内置浏览器驱动（不配置任何 AllowLoopbackOrigins 或预授站点）。
	fx.svc.cfg.Interaction = &InteractionConfig{
		BuiltinDrivers: &BuiltinInteractionDriversConfig{
			Enabled: true,
			Browser: &BuiltinBrowserDriverConfig{},
		},
		DefaultActionTimeout: 20 * time.Second,
		MaxActionTimeout:     45 * time.Second,
	}
	fx.svc.interactionCmds.drivers = newInteractionDriverHost(fx.svc)

	// 1. 仅通过公开客户端接口 ui.interaction.get 查询当前目标与可用浏览器驱动（不访问 svc 私有属性）。
	getOut, err := fx.cli.InteractionGet(ctx, uiprotocol.InteractionGetArgs{GoalID: goalRef.ID})
	if err != nil {
		t.Fatalf("InteractionGet: %v", err)
	}
	if len(getOut.DeliveryVerifications) != 1 {
		t.Fatalf("期望 1 条未核验交付，实际=%+v", getOut.DeliveryVerifications)
	}
	dlv := getOut.DeliveryVerifications[0]
	if dlv.VerificationStatus != uiprotocol.InteractionDeliveryVerifyNotVerified {
		t.Fatalf("期望初始验证态 not_verified，实际=%s", dlv.VerificationStatus)
	}

	// 找到可用的内置浏览器驱动（不手工注册驱动）。
	var browserDriverID, browserDriverVer string
	for _, d := range getOut.Drivers {
		if d.Kind == string(interaction.DriverBrowser) && d.Available {
			browserDriverID = d.ID
			browserDriverVer = d.Version
			break
		}
	}
	if browserDriverID == "" {
		t.Fatalf("当前环境内置 Chromium/Playwright 浏览器驱动不可用，drivers=%+v", getOut.Drivers)
	}

	// 2. 裸提案（未授权）：即使提出提案，未经授权直接批准必须返回 Forbidden，不可绕过。
	bareProp, err := fx.cli.InteractionProposeDeliveryVerify(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-bare-propose", GoalID: goalRef.ID},
		ExpectedGoalRevision:   getOut.GoalRevision,
		DriverID:               browserDriverID,
		DriverVersion:          browserDriverVer,
		Control:                uiprotocol.InteractionControlRef{ControlID: "result", Locator: "#result"},
		Action:                 uiprotocol.InteractionActionRead,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "未授权裸提案"},
		DeliveryVerify: &uiprotocol.InteractionDeliveryVerifyRequest{
			Mode:            uiprotocol.InteractionDeliveryModeCodingPreview,
			DeliveryID:      dlv.DeliveryID,
			DeliveryVersion: dlv.DeliveryVersion,
			PreviewPath:     "preview/product-card.html",
		},
	})
	if err == nil {
		if _, approveErr := fx.cli.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
			InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-bare-approve", GoalID: goalRef.ID},
			ProposalID:             bareProp.Proposal.ProposalID,
			ExpectedGoalRevision:   getOut.GoalRevision,
			PresentationDigest:     bareProp.Proposal.PresentationDigest,
		}); approveErr == nil {
			t.Fatalf("未授权裸提案批准必须被拒绝")
		}
	}

	// 3. 负例：DeliveryVerify 授权夹带手动 allowed_targets 必须被拒。
	if _, err := fx.cli.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-grant-with-targets", GoalID: goalRef.ID},
		ExpectedGoalRevision:   getOut.GoalRevision,
		DriverID:               browserDriverID,
		DriverVersion:          browserDriverVer,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:       uiprotocol.InteractionTargetSite,
			SiteOrigin: "https://evil.example",
			PathPrefix: "/",
		}},
		TTLSeconds: 300,
		DeliveryVerify: &uiprotocol.InteractionDeliveryVerifyRequest{
			Mode:            uiprotocol.InteractionDeliveryModeCodingPreview,
			DeliveryID:      dlv.DeliveryID,
			DeliveryVersion: dlv.DeliveryVersion,
			PreviewPath:     "preview/product-card.html",
		},
	}); err == nil {
		t.Fatalf("coding_preview 授权夹带 allowed_targets 必须被拒")
	}

	// 4. 负例：错误 delivery_version 必须被拒。
	if _, err := fx.cli.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-grant-bad-ver", GoalID: goalRef.ID},
		ExpectedGoalRevision:   getOut.GoalRevision,
		DriverID:               browserDriverID,
		DriverVersion:          browserDriverVer,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract},
		TTLSeconds:             300,
		DeliveryVerify: &uiprotocol.InteractionDeliveryVerifyRequest{
			Mode:            uiprotocol.InteractionDeliveryModeCodingPreview,
			DeliveryID:      dlv.DeliveryID,
			DeliveryVersion: dlv.DeliveryVersion + 99,
			PreviewPath:     "preview/product-card.html",
		},
	}); err == nil {
		t.Fatalf("过期或错误 delivery_version 签发授权必须被拒")
	}

	// 5. 正例：用户显式通过 DeliveryVerify 签发 coding_preview 授权（服务端生成精确 SiteOrigin + PathPrefix）。
	grantOut, err := fx.cli.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-grant-prod-coding", GoalID: goalRef.ID},
		ExpectedGoalRevision:   getOut.GoalRevision,
		DriverID:               browserDriverID,
		DriverVersion:          browserDriverVer,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract, uiprotocol.InteractionScopeScreenshot},
		TTLSeconds:             300,
		DeliveryVerify: &uiprotocol.InteractionDeliveryVerifyRequest{
			Mode:            uiprotocol.InteractionDeliveryModeCodingPreview,
			DeliveryID:      dlv.DeliveryID,
			DeliveryVersion: dlv.DeliveryVersion,
			PreviewPath:     "preview/product-card.html",
		},
	})
	if err != nil {
		t.Fatalf("InteractionGrant coding_preview: %v", err)
	}
	if len(grantOut.Grant.AllowedTargets) != 1 {
		t.Fatalf("期望服务端生成 1 条精确作用域，实际=%+v", grantOut.Grant.AllowedTargets)
	}
	rule := grantOut.Grant.AllowedTargets[0]
	if rule.Kind != uiprotocol.InteractionTargetSite || rule.SiteOrigin == "" || !strings.HasPrefix(rule.PathPrefix, "/preview/") || !strings.HasSuffix(rule.PathPrefix, "/preview/product-card.html") {
		t.Fatalf("服务端生成的精确作用域不符合预期: %+v", rule)
	}

	// 6. 验证预览 HTTP 服务的 CSP（散列授权 + connect-src 'self'）、跨预览 Referer 隔离、跨目录子资源隔离。
	previewURL := rule.SiteOrigin + rule.PathPrefix
	resp, err := http.Get(previewURL)
	if err != nil {
		t.Fatalf("GET previewURL: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("预览入口 HTTP 状态=%d，期望 200", resp.StatusCode)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "connect-src 'self'") || !strings.Contains(csp, "'sha256-") || !strings.Contains(csp, "form-action 'none'") {
		t.Fatalf("预览 CSP 未按安全散列策略生成: %q", csp)
	}

	// 跨预览 Referer 必须返回 403。
	crossReq, _ := http.NewRequest(http.MethodGet, previewURL, nil)
	crossReq.Header.Set("Referer", rule.SiteOrigin+"/preview/other-token-9999/preview/product-card.html")
	crossResp, err := http.DefaultClient.Do(crossReq)
	if err != nil {
		t.Fatalf("cross-preview GET: %v", err)
	}
	_ = crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusForbidden {
		t.Fatalf("跨预览 Referer 访问应返回 403，实际=%d", crossResp.StatusCode)
	}

	// 跨目录子资源访问必须返回 403；同目录子资源允许 200。
	tokPrefix := strings.TrimSuffix(rule.PathPrefix, "preview/product-card.html")
	outsideResp, err := http.Get(rule.SiteOrigin + tokPrefix + "secret/outside.txt")
	if err != nil {
		t.Fatalf("outside-dir GET: %v", err)
	}
	_ = outsideResp.Body.Close()
	if outsideResp.StatusCode != http.StatusForbidden {
		t.Fatalf("跨目录子资源访问应返回 403，实际=%d", outsideResp.StatusCode)
	}
	sameDirResp, err := http.Get(rule.SiteOrigin + tokPrefix + "preview/note.txt")
	if err != nil {
		t.Fatalf("same-dir GET: %v", err)
	}
	_ = sameDirResp.Body.Close()
	if sameDirResp.StatusCode != http.StatusOK {
		t.Fatalf("同目录子资源访问应返回 200，实际=%d", sameDirResp.StatusCode)
	}

	// 7. 负例：禁止在 coding_preview 中点击外链或提交控件。
	dvReq := &uiprotocol.InteractionDeliveryVerifyRequest{
		Mode:            uiprotocol.InteractionDeliveryModeCodingPreview,
		DeliveryID:      dlv.DeliveryID,
		DeliveryVersion: dlv.DeliveryVersion,
		PreviewPath:     "preview/product-card.html",
	}
	if _, err := fx.cli.InteractionProposeDeliveryVerify(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-deny-link", GoalID: goalRef.ID},
		ExpectedGoalRevision:   getOut.GoalRevision,
		DriverID:               browserDriverID,
		DriverVersion:          browserDriverVer,
		Control:                uiprotocol.InteractionControlRef{Role: "link", Locator: "a[href='https://evil.test']"},
		Action:                 uiprotocol.InteractionActionClick,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "禁止点外链"},
		DeliveryVerify:         dvReq,
	}); err == nil {
		t.Fatalf("coding_preview 点击外链控件必须被拒")
	}
	if _, err := fx.cli.InteractionProposeDeliveryVerify(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-deny-submit", GoalID: goalRef.ID},
		ExpectedGoalRevision:   getOut.GoalRevision,
		DriverID:               browserDriverID,
		DriverVersion:          browserDriverVer,
		Control:                uiprotocol.InteractionControlRef{Role: "submit", Locator: "button[type=submit]"},
		Action:                 uiprotocol.InteractionActionClick,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "禁止提交"},
		DeliveryVerify:         dvReq,
	}); err == nil {
		t.Fatalf("coding_preview 点击提交控件必须被拒")
	}

	// 辅助函数：逐动作 提案 -> 批准 -> 等待执行终态。
	runStep := func(stepID, action string, ctrl uiprotocol.InteractionControlRef, params uiprotocol.InteractionActionParams, expected uiprotocol.InteractionExpectedOutcome) uiprotocol.InteractionReceipt {
		t.Helper()
		propOut, err := fx.cli.InteractionProposeDeliveryVerify(ctx, uiprotocol.InteractionProposeArgs{
			InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-p-" + stepID, GoalID: goalRef.ID},
			ExpectedGoalRevision:   getOut.GoalRevision,
			DriverID:               browserDriverID,
			DriverVersion:          browserDriverVer,
			Control:                ctrl,
			Action:                 action,
			Params:                 params,
			Expected:               expected,
			DeliveryVerify:         dvReq,
		})
		if err != nil {
			t.Fatalf("step %s propose: %v", stepID, err)
		}
		if _, err := fx.cli.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
			InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-a-" + stepID, GoalID: goalRef.ID},
			ProposalID:             propOut.Proposal.ProposalID,
			ExpectedGoalRevision:   getOut.GoalRevision,
			PresentationDigest:     propOut.Proposal.PresentationDigest,
		}); err != nil {
			t.Fatalf("step %s approve: %v", stepID, err)
		}
		rec := waitInteractionReceiptTerminal(t, fx.cli, goalRef.ID, propOut.Proposal.ProposalID)
		if rec.Status != string(interaction.ReceiptSucceeded) {
			t.Fatalf("step %s receipt status=%s effect=%s err=%s summary=%q assertions=%+v", stepID, rec.Status, rec.EffectStatus, rec.ErrorMessage, rec.Summary, rec.Assertions)
		}
		return rec
	}

	// 8. 真实 Chromium 逐动作核验：填 4 -> 点检查 -> 读回 low 库存紧张；改填 5 -> 点检查 -> 读回 ok。
	stockCtrl := uiprotocol.InteractionControlRef{ControlID: "stock", Role: "textbox", Locator: "#stock", Label: "当前库存"}
	checkCtrl := uiprotocol.InteractionControlRef{ControlID: "check", Role: "button", Locator: "#check", Label: "检查库存"}
	resultCtrl := uiprotocol.InteractionControlRef{ControlID: "result", Role: "status", Locator: "#result", Label: "检查结果"}

	runStep("in4", uiprotocol.InteractionActionInput, stockCtrl, uiprotocol.InteractionActionParams{Text: "4", ClearFirst: true},
		uiprotocol.InteractionExpectedOutcome{Summary: "输入库存 4"})
	runStep("clk4", uiprotocol.InteractionActionClick, checkCtrl, uiprotocol.InteractionActionParams{},
		uiprotocol.InteractionExpectedOutcome{Summary: "点击检查库存"})
	rcpLow := runStep("rd4", uiprotocol.InteractionActionVerify, resultCtrl, uiprotocol.InteractionActionParams{},
		uiprotocol.InteractionExpectedOutcome{
			Summary: "读回低库存结果 low",
			Assertions: []uiprotocol.InteractionOutcomeAssertion{{
				ID:            "a-low",
				Kind:          "control_text_contains",
				ControlID:     "result",
				ExpectedValue: "low",
			}},
		})
	if rcpLow.EffectStatus != string(interaction.EffectConfirmed) {
		t.Fatalf("填 4 点击检查后期望 EffectConfirmed(low)，实际 effect=%s summary=%q", rcpLow.EffectStatus, rcpLow.Summary)
	}

	runStep("in5", uiprotocol.InteractionActionInput, stockCtrl, uiprotocol.InteractionActionParams{Text: "5", ClearFirst: true},
		uiprotocol.InteractionExpectedOutcome{Summary: "改填库存 5"})
	runStep("clk5", uiprotocol.InteractionActionClick, checkCtrl, uiprotocol.InteractionActionParams{},
		uiprotocol.InteractionExpectedOutcome{Summary: "点击检查库存"})
	rcpOK := runStep("rd5", uiprotocol.InteractionActionVerify, resultCtrl, uiprotocol.InteractionActionParams{},
		uiprotocol.InteractionExpectedOutcome{
			Summary: "读回正常库存结果 ok",
			Assertions: []uiprotocol.InteractionOutcomeAssertion{{
				ID:            "a-ok",
				Kind:          "control_text_equals",
				ControlID:     "result",
				ExpectedValue: "ok",
			}},
		})
	if rcpOK.EffectStatus != string(interaction.EffectConfirmed) {
		t.Fatalf("改填 5 点击检查后期望 EffectConfirmed(ok)，实际 effect=%s summary=%q", rcpOK.EffectStatus, rcpOK.Summary)
	}

	// 9. 撤销授权后，再次提案并批准必须被拒。
	if _, err := fx.cli.InteractionRevoke(ctx, uiprotocol.InteractionRevokeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-revoke-prod-coding", GoalID: goalRef.ID},
		GrantID:                grantOut.Grant.GrantID,
		Reason:                 "验收完成撤销授权",
	}); err != nil {
		t.Fatalf("InteractionRevoke: %v", err)
	}
	afterRevProp, err := fx.cli.InteractionProposeDeliveryVerify(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-after-revoke", GoalID: goalRef.ID},
		ExpectedGoalRevision:   getOut.GoalRevision,
		DriverID:               browserDriverID,
		DriverVersion:          browserDriverVer,
		Control:                resultCtrl,
		Action:                 uiprotocol.InteractionActionRead,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "撤销后禁止"},
		DeliveryVerify:         dvReq,
	})
	if err == nil {
		if _, aprErr := fx.cli.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
			InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-after-revoke-approve", GoalID: goalRef.ID},
			ProposalID:             afterRevProp.Proposal.ProposalID,
			ExpectedGoalRevision:   getOut.GoalRevision,
			PresentationDigest:     afterRevProp.Proposal.PresentationDigest,
		}); aprErr == nil {
			t.Fatalf("撤销授权后再次批准必须被拒")
		}
	}
}

func TestLatestDeliveryForModeWithdrawnNoFallbackAndReason(t *testing.T) {
	const reasonPresales = "最新草稿因库存清零已撤回"
	const reasonCoding = "最新补丁核验失败已撤回"

	t.Run("presales_practice 仅最新交付被撤回时不回退更早 Ready 版本", func(t *testing.T) {
		g := goalbook.Goal{
			ID: "goal-nf-presales",
			Deliveries: []goalbook.Delivery{
				{
					ID: "dlv-p-1", Version: 1, Kind: "presales_draft", Status: goalbook.DeliveryReady,
					Summary: "旧版 v1 草稿", Draft: "旧版正文", SourceRevision: "1",
				},
				{
					ID: "dlv-p-2", Version: 2, Kind: "presales_draft", Status: goalbook.DeliveryWithdrawn,
					Summary: "新版 v2 草稿", Draft: "新版正文", SourceRevision: "2",
					SourceNote: "数据源: 本店目录 | 资料修订: 2", WithdrawnReason: reasonPresales,
				},
			},
		}
		latest, ok := latestDeliveryForMode(g, uiprotocol.InteractionDeliveryModePresalesPractice)
		if !ok || latest.ID != "dlv-p-2" || latest.Version != 2 || latest.Status != goalbook.DeliveryWithdrawn {
			t.Fatalf("latestDeliveryForMode 必须返回最新 withdrawn v2 而非回退 v1: ok=%v latest=%+v", ok, latest)
		}
		for _, tc := range []struct {
			name    string
			wantID  string
			wantVer int
		}{
			{"省略版本", "", 0},
			{"指定最新v2", "dlv-p-2", 2},
			{"尝试回退旧版v1", "dlv-p-1", 1},
		} {
			err := validateRequestedDeliveryMatchesLatest(g, *latest, tc.wantID, tc.wantVer)
			if !errors.Is(err, interaction.ErrDeliveryWithdrawn) {
				t.Fatalf("%s 应返回 ErrDeliveryWithdrawn，实际: %v", tc.name, err)
			}
			if !strings.Contains(err.Error(), reasonPresales) || !strings.Contains(err.Error(), "不自动回退更早版本") {
				t.Fatalf("%s 错误应包含撤回原因与不回退说明: %v", tc.name, err)
			}
		}

		vers := buildDeliveryVerificationsForGoal(g, nil, nil, "", 0)
		if len(vers) != 2 {
			t.Fatalf("期望返回 2 条交付视图，实际=%d", len(vers))
		}
		byID := map[string]uiprotocol.InteractionDeliveryVerification{}
		for _, v := range vers {
			byID[v.DeliveryID] = v
		}
		v2 := byID["dlv-p-2"]
		if !v2.IsLatest || v2.DeliveryStatus != string(goalbook.DeliveryWithdrawn) ||
			v2.VerificationStatus != uiprotocol.InteractionDeliveryVerifyStale ||
			!strings.Contains(v2.Summary, reasonPresales) {
			t.Fatalf("最新撤回 v2 应准确展示 is_latest=true、withdrawn、stale 与撤回原因: %+v", v2)
		}
		v1 := byID["dlv-p-1"]
		if v1.IsLatest || v1.DeliveryStatus != string(goalbook.DeliveryReady) {
			t.Fatalf("更早 v1 不得自动提升为最新交付: %+v", v1)
		}
	})

	t.Run("coding_preview 仅最新交付被撤回时不回退更早 Ready 版本", func(t *testing.T) {
		g := goalbook.Goal{
			ID: "goal-nf-coding",
			Deliveries: []goalbook.Delivery{
				{
					ID: "dlv-c-1", Version: 1, Kind: "coding_patch", Status: goalbook.DeliveryReady,
					Summary: "旧版 v1 补丁",
				},
				{
					ID: "dlv-c-2", Version: 2, Kind: "coding_patch", Status: goalbook.DeliveryWithdrawn,
					Summary: "新版 v2 补丁", SourceNote: "数据源: 任务产物 | 修订: 2", WithdrawnReason: reasonCoding,
				},
			},
		}
		latest, ok := latestDeliveryForMode(g, uiprotocol.InteractionDeliveryModeCodingPreview)
		if !ok || latest.ID != "dlv-c-2" || latest.Version != 2 || latest.Status != goalbook.DeliveryWithdrawn {
			t.Fatalf("coding latestDeliveryForMode 必须返回最新 withdrawn v2 而非回退 v1: ok=%v latest=%+v", ok, latest)
		}
		err := validateRequestedDeliveryMatchesLatest(g, *latest, "dlv-c-1", 1)
		if !errors.Is(err, interaction.ErrDeliveryWithdrawn) || !strings.Contains(err.Error(), reasonCoding) {
			t.Fatalf("尝试核验旧版 v1 必须被最新 v2 撤回拦截并给出原因，实际: %v", err)
		}
	})
}

func TestInteractionDeliveryPresalesReadOnlyCheckRepeatedRevokeDriftParallelAndIdempotency(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	clk := newPresalesTestClock(now)
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	srv := startPresalesDualServer(t, Config{
		Workspace:   wsDir,
		WorkspaceID: "ws-t63-presales-ro",
		StateDir:    stateDir,
		Presales:    &PresalesConfig{Now: clk.Now},
	})
	_ = publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v1"), t62CatalogS1Spring(now, 1), true)

	started, err := srv.cli.GoalsStart(ctx, uiprotocol.GoalsStartArgs{
		Confirmed:     true,
		TopicTitle:    "客服只读复核隔离测试",
		Draft:         uiprotocol.GoalStartDraft{Title: "客服只读复核隔离测试", Objective: "推荐 300 元内通勤纯色款"},
		SuiteID:       uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Presales: &uiprotocol.PresalesDemandArgs{
			BudgetFen: t62Int64(30000), Currency: "CNY", Limit: 1, Occasion: "通勤", Preferences: []string{"纯色"},
		},
	})
	if err != nil || started.Presales == nil || started.Presales.Delivery == nil || started.Presales.Sent {
		t.Fatalf("GoalsStart presales v1: out=%+v err=%v", started, err)
	}
	goalID := started.GoalID

	st, prob := srv.svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	goalV1, err := st.GetGoal(goalID)
	if err != nil || len(goalV1.Deliveries) != 1 {
		t.Fatalf("GetGoal v1: err=%v dlvs=%+v", err, goalV1.Deliveries)
	}
	dlv1 := goalV1.Deliveries[0]
	origRev := goalV1.Revision
	origRunCount := len(goalV1.Runs)
	origSourceNote := dlv1.SourceNote

	drv := newT63PracticeDesktopDriver("cu.practice.ro", "1.0.0", "inst-cu-ro-1")
	if err := srv.svc.RegisterInteractionDriver(drv); err != nil {
		t.Fatalf("RegisterInteractionDriver: %v", err)
	}
	winTarget := uiprotocol.InteractionTargetRef{
		Kind: uiprotocol.InteractionTargetWindow, AppID: drv.appID, ProcessID: drv.processID, WindowID: drv.windowID, WindowTitle: drv.windowTitle,
	}
	inputCtrl := uiprotocol.InteractionControlRef{ControlID: "reply-input", Role: "text", Label: "练习输入框"}

	if _, err := srv.cli.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-grant-ro-1", GoalID: goalID},
		ExpectedGoalRevision:   goalV1.Revision,
		DriverID:               drv.desc.ID,
		DriverVersion:          drv.desc.Version,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:              uiprotocol.InteractionTargetWindow,
			AppID:             drv.appID,
			ProcessID:         drv.processID,
			WindowID:          drv.windowID,
			WindowTitlePrefix: "客服练习窗口",
			PracticeWindow:    true,
		}},
		TTLSeconds: 600,
	}); err != nil {
		t.Fatalf("InteractionGrant practice window: %v", err)
	}

	// 1. 交付检查重复与并发读取（有效状态）：绝不改写 goalbook 修订、原交付历史或产生假撤回记录。
	var wg sync.WaitGroup
	checkErrs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gotDlv, gotStore, gotDraft, err := srv.svc.verifyLatestAuthorizedPresalesDraft(ctx, goalID, dlv1.ID, dlv1.Version)
			if err != nil {
				checkErrs <- fmt.Errorf("valid readonly check err: %w", err)
				return
			}
			if gotDlv.ID != dlv1.ID || gotStore != "S1" || gotDraft != strings.TrimSpace(dlv1.Draft) {
				checkErrs <- fmt.Errorf("valid readonly check mismatch: dlv=%s store=%s", gotDlv.ID, gotStore)
			}
		}()
	}
	wg.Wait()
	close(checkErrs)
	for err := range checkErrs {
		t.Fatal(err)
	}
	gAfterReads, _ := st.GetGoal(goalID)
	if gAfterReads.Revision != origRev || len(gAfterReads.Deliveries) != 1 || len(gAfterReads.Runs) != origRunCount ||
		gAfterReads.Deliveries[0].Status != goalbook.DeliveryReady || gAfterReads.Deliveries[0].SourceNote != origSourceNote {
		t.Fatalf("重复只读检查不得修改原目标或交付历史: rev=%d/%d dlv=%+v", gAfterReads.Revision, origRev, gAfterReads.Deliveries[0])
	}

	// 先创建并批准一条待执行提案，验证变价后执行前重查与新提案提交均拒绝且不污染原交付！
	propBeforeDrift, err := srv.cli.InteractionProposeDeliveryVerify(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-p-before-drift", GoalID: goalID},
		ExpectedGoalRevision:   goalV1.Revision,
		DriverID:               drv.desc.ID,
		DriverVersion:          drv.desc.Version,
		Target:                 winTarget,
		Control:                inputCtrl,
		Action:                 uiprotocol.InteractionActionInput,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "变价前预批提案"},
		DeliveryVerify:         &uiprotocol.InteractionDeliveryVerifyRequest{Mode: uiprotocol.InteractionDeliveryModePresalesPractice},
	})
	if err != nil {
		t.Fatalf("Propose before drift: %v", err)
	}
	eng, openProb := srv.svc.openInteractionEngine()
	if openProb != nil {
		t.Fatalf("openInteractionEngine: %+v", openProb)
	}
	if _, err := eng.Approve(ctx, interaction.ApproveRequest{
		Caller:             interaction.Caller{Role: interaction.CallerUser, Subject: srv.svc.interactionSubject(), ClientID: "tui"},
		GoalID:             goalID,
		ProposalID:         propBeforeDrift.Proposal.ProposalID,
		GoalRevision:       fmt.Sprintf("%d", goalV1.Revision),
		PresentationDigest: propBeforeDrift.Proposal.PresentationDigest,
	}); err != nil {
		t.Fatalf("Approve before drift: %v", err)
	}

	// 2. 资料变价（发布 S1 rev=2 涨价至 999）：并发重复交付检查与执行前重查均必须拒绝提交，且绝不改写原交付状态为 withdrawn！
	v2Expensive := t62CatalogS1Spring(now, 2)
	for i := range v2Expensive.Products {
		v2Expensive.Products[i].PriceFen = t62Int64(99900)
	}
	publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v2-up"), v2Expensive, true)

	driftErrs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := srv.cli.InteractionProposeDeliveryVerify(ctx, uiprotocol.InteractionProposeArgs{
				InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: fmt.Sprintf("cmd-p-drift-%d", idx), GoalID: goalID},
				ExpectedGoalRevision:   goalV1.Revision,
				DriverID:               drv.desc.ID,
				DriverVersion:          drv.desc.Version,
				Target:                 winTarget,
				Control:                inputCtrl,
				Action:                 uiprotocol.InteractionActionInput,
				Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "变价后拒绝提交"},
				DeliveryVerify:         &uiprotocol.InteractionDeliveryVerifyRequest{Mode: uiprotocol.InteractionDeliveryModePresalesPractice},
			})
			if err == nil || !strings.Contains(err.Error(), uiprotocol.CodeInvalidState) {
				driftErrs <- fmt.Errorf("变价后提案 #%d 必须被拒绝(InvalidState)，实际: %v", idx, err)
			}
		}()
	}
	wg.Wait()
	close(driftErrs)
	for err := range driftErrs {
		t.Fatal(err)
	}
	if _, err := eng.ExecuteApproved(ctx, interaction.ExecuteApprovedRequest{
		Caller:     interaction.Caller{Role: interaction.CallerHost, Subject: "host"},
		GoalID:     goalID,
		ProposalID: propBeforeDrift.Proposal.ProposalID,
	}); !errors.Is(err, interaction.ErrDeliveryWithdrawn) {
		t.Fatalf("变价后执行前重查必须拒绝(ErrDeliveryWithdrawn)，实际: %v", err)
	}
	if drv.executeCalls.Load() != 0 {
		t.Fatalf("变价阻断后驱动 Execute 必须为 0，实际=%d", drv.executeCalls.Load())
	}
	if _, sent := drv.snapshotBox(); sent != 0 {
		t.Fatalf("严禁发送任何客服消息，实际 sent=%d", sent)
	}
	gAfterDriftCheck, _ := st.GetGoal(goalID)
	if gAfterDriftCheck.Revision != origRev || len(gAfterDriftCheck.Deliveries) != 1 || len(gAfterDriftCheck.Runs) != origRunCount ||
		gAfterDriftCheck.Deliveries[0].Status != goalbook.DeliveryReady || gAfterDriftCheck.Deliveries[0].SourceNote != origSourceNote {
		t.Fatalf("交付核验只读检查绝不得污染或撤回原交付历史: before_rev=%d after_rev=%d dlv=%+v", origRev, gAfterDriftCheck.Revision, gAfterDriftCheck.Deliveries[0])
	}

	// 3. 原有业务层独立主动失效撤回不可丢：ui.board.apply(verify_delivery) 必须主动撤回 v1，且重复调用幂等！
	const activeBoardVerifyCmd = "cmd-board-active-verify-v1"
	boardChk1, err := srv.cli.PresalesVerifyDelivery(ctx, uiprotocol.BoardApplyArgs{
		CommandID: activeBoardVerifyCmd,
		GoalID:    goalID,
	})
	if err != nil || boardChk1.DeliveryCheck == nil || boardChk1.DeliveryCheck.Valid || !boardChk1.DeliveryCheck.Withdrawn {
		t.Fatalf("业务独立 verify_delivery 应主动撤回失效 v1: out=%+v err=%v", boardChk1, err)
	}
	gAfterActiveWithdraw, _ := st.GetGoal(goalID)
	if gAfterActiveWithdraw.Deliveries[0].Status != goalbook.DeliveryWithdrawn || gAfterActiveWithdraw.Revision != origRev+1 {
		t.Fatalf("业务主动撤回后 v1 应为 withdrawn 且修订+1: rev=%d/%d dlv=%+v", gAfterActiveWithdraw.Revision, origRev+1, gAfterActiveWithdraw.Deliveries[0])
	}
	boardChk2, err := srv.cli.PresalesVerifyDelivery(ctx, uiprotocol.BoardApplyArgs{
		CommandID: activeBoardVerifyCmd,
		GoalID:    goalID,
	})
	if err != nil || boardChk2.DeliveryCheck == nil || boardChk2.DeliveryCheck.Valid || !boardChk2.DeliveryCheck.Withdrawn ||
		boardChk2.DeliveryCheck.Revision != gAfterActiveWithdraw.Revision {
		t.Fatalf("重复调用业务 verify_delivery 应幂等且不再递增修订: out=%+v err=%v", boardChk2, err)
	}

	// 4. 单店资料撤权场景：恢复发布 S1 rev=3 并出新草稿 v2，随后通过 PresalesRevoke 显式撤权（含重复撤权幂等），
	// 验证交付检查拒绝提交并准确携带撤权原因，同时绝不污染 v2 原交付历史！
	v3Valid := publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v3-ok"), t62CatalogS1Spring(now, 3), true)
	reopenOut, err := srv.cli.PresalesReopen(ctx, uiprotocol.BoardApplyArgs{
		GoalID:           goalID,
		ExpectedRevision: gAfterActiveWithdraw.Revision,
		Reason:           "按 S1 rev=3 重开生成新草稿 v2",
	})
	if err != nil {
		t.Fatalf("PresalesReopen for v2: %v", err)
	}
	gReopened := findBoardGoal(t, reopenOut.Goals, goalID)
	v2Start, err := srv.cli.GoalsStart(ctx, uiprotocol.GoalsStartArgs{
		Confirmed:            true,
		TopicID:              started.TopicID,
		GoalID:               goalID,
		ExpectedGoalRevision: gReopened.Revision,
		Draft:                uiprotocol.GoalStartDraft{Title: gReopened.Title, Objective: gReopened.Objective},
		SuiteID:              uiprotocol.SuiteCustomerServiceID,
		SuiteRevision:        uiprotocol.SuiteCustomerServiceRev,
		Presales:             &uiprotocol.PresalesDemandArgs{ExpectedSourceRevision: "3"},
	})
	if err != nil || v2Start.Presales == nil || v2Start.Presales.Delivery == nil || v2Start.Presales.Delivery.Version != 2 || v2Start.Presales.Sent {
		t.Fatalf("GoalsStart v2: out=%+v err=%v", v2Start, err)
	}
	goalV2, _ := st.GetGoal(goalID)
	revBeforeRevoke := goalV2.Revision

	revokeArgs := uiprotocol.PresalesRevokeArgs{
		CommandID:            "cmd-revoke-s1-v3",
		ExpectedWorkspaceID:  "ws-t63-presales-ro",
		ExpectedSubject:      srv.svc.interactionSubject(),
		Confirmed:            true,
		Store:                "S1",
		Team:                 "T1",
		ExpectedRevision:     3,
		ExpectedSourceDigest: v3Valid.SourceDigest,
	}
	revOut1, err := srv.cli.PresalesRevoke(ctx, revokeArgs)
	if err != nil || !revOut1.Revoked || revOut1.Replayed {
		t.Fatalf("PresalesRevoke v3: out=%+v err=%v", revOut1, err)
	}
	revOut2, err := srv.cli.PresalesRevoke(ctx, revokeArgs)
	if err != nil || !revOut2.Revoked || !revOut2.Replayed {
		t.Fatalf("PresalesRevoke 同 command_id 重放应幂等返回 Replayed=true: out=%+v err=%v", revOut2, err)
	}

	// 显式撤权是唯一允许持久撤回关联客服草稿的写路径：必须推进修订并把 v2 标记为 withdrawn。
	goalAfterRevoke, _ := st.GetGoal(goalID)
	if goalAfterRevoke.Revision <= revBeforeRevoke || goalAfterRevoke.Deliveries[1].Status != goalbook.DeliveryWithdrawn {
		t.Fatalf("显式撤权应持久撤回 v2 并推进目标修订: rev=%d/%d dlv=%+v",
			goalAfterRevoke.Revision, revBeforeRevoke, goalAfterRevoke.Deliveries[1])
	}
	// 撤权先于终端同步按键：旧修订的重开确认必须被后端拒绝，且不得改写目标或恢复旧稿。
	staleReopenOut, staleReopenErr := srv.cli.PresalesReopen(ctx, uiprotocol.BoardApplyArgs{
		GoalID:           goalID,
		ExpectedRevision: revBeforeRevoke,
		Reason:           "撤权前的旧确认不得继续提交",
	})
	if staleReopenErr == nil {
		t.Fatalf("撤权后旧修订重开必须被后端拒绝: out=%+v", staleReopenOut)
	}
	gAfterStaleReopen, _ := st.GetGoal(goalID)
	if gAfterStaleReopen.Revision != goalAfterRevoke.Revision || gAfterStaleReopen.Deliveries[1].Status != goalbook.DeliveryWithdrawn {
		t.Fatalf("旧确认被拒后不得改写目标或恢复旧稿: rev=%d/%d dlv=%+v",
			gAfterStaleReopen.Revision, goalAfterRevoke.Revision, gAfterStaleReopen.Deliveries[1])
	}
	_, _, _, revChkErr := srv.svc.verifyLatestAuthorizedPresalesDraft(ctx, goalID, "", 0)
	if !errors.Is(revChkErr, interaction.ErrDeliveryWithdrawn) || !strings.Contains(revChkErr.Error(), "撤权") {
		t.Fatalf("单店撤权后只读核验必须拒绝并准确携带撤权原因，实际: %v", revChkErr)
	}
	goalAfterRevokeCheck, _ := st.GetGoal(goalID)
	if goalAfterRevokeCheck.Revision != goalAfterRevoke.Revision || goalAfterRevokeCheck.Deliveries[1].Status != goalbook.DeliveryWithdrawn {
		t.Fatalf("撤权后的只读核验绝不得再次改写原交付 v2 历史或修订: rev=%d/%d dlv=%+v",
			goalAfterRevokeCheck.Revision, goalAfterRevoke.Revision, goalAfterRevokeCheck.Deliveries[1])
	}

	// 5. 仅有最新交付被撤回时（即使更早版本仍为 Ready），真实后端交付核验提案与验证视图均不得自动回退更早版本！
	publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v4-ok"), t62CatalogS1Spring(now, 4), true)
	nfGoal, _, err := st.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "cmd-nf-goal",
		TopicID:   started.TopicID,
		Title:     "仅最新撤回不回退",
		Objective: "验证撤回最新交付不回退旧版",
		Initial:   goalbook.GoalActive,
		Suite:     &goalbook.SuiteBinding{SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev},
	})
	if err != nil {
		t.Fatalf("CreateGoal nf: %v", err)
	}
	v1Copy := goalV2.Deliveries[1]
	v1Copy.ID = "dlv-nf-older-v1"
	v1Copy.RunID = ""
	if _, _, err := st.RecordDelivery(goalbook.RecordDeliveryInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "cmd-nf-rec-v1"},
		GoalID:      nfGoal.ID,
		Delivery:    v1Copy, // 含合法 S1 manifest 的 Ready 草稿，作为 v1
	}); err != nil {
		t.Fatalf("RecordDelivery nf v1: %v", err)
	}
	v2Copy := v1Copy
	v2Copy.ID = "dlv-nf-latest-v2"
	if _, _, err := st.RecordDelivery(goalbook.RecordDeliveryInput{
		CommandMeta:    goalbook.CommandMeta{CommandID: "cmd-nf-rec-v2"},
		GoalID:         nfGoal.ID,
		Delivery:       v2Copy,
		SupersedePrior: false, // 刻意保留 v1 为 Ready
	}); err != nil {
		t.Fatalf("RecordDelivery nf v2: %v", err)
	}
	const latestWithdrawReason = "仅最新草稿 v2 因话术变更撤回"
	nfGoal, _, err = st.WithdrawDelivery(goalbook.WithdrawDeliveryInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "cmd-nf-wd-v2"},
		GoalID:      nfGoal.ID,
		DeliveryID:  "dlv-nf-latest-v2",
		Reason:      latestWithdrawReason,
	})
	if err != nil {
		t.Fatalf("WithdrawDelivery nf v2: %v", err)
	}
	if _, err := srv.cli.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-grant-nf", GoalID: nfGoal.ID},
		ExpectedGoalRevision:   nfGoal.Revision,
		DriverID:               drv.desc.ID,
		DriverVersion:          drv.desc.Version,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:              uiprotocol.InteractionTargetWindow,
			AppID:             drv.appID,
			ProcessID:         drv.processID,
			WindowID:          drv.windowID,
			WindowTitlePrefix: "客服练习窗口",
			PracticeWindow:    true,
		}},
		TTLSeconds: 600,
	}); err != nil {
		t.Fatalf("InteractionGrant nf: %v", err)
	}
	if _, err := srv.cli.InteractionProposeDeliveryVerify(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-nf-propose-default", GoalID: nfGoal.ID},
		ExpectedGoalRevision:   nfGoal.Revision,
		DriverID:               drv.desc.ID,
		DriverVersion:          drv.desc.Version,
		Target:                 winTarget,
		Control:                inputCtrl,
		Action:                 uiprotocol.InteractionActionInput,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "撤回最新后禁止回退"},
		DeliveryVerify:         &uiprotocol.InteractionDeliveryVerifyRequest{Mode: uiprotocol.InteractionDeliveryModePresalesPractice},
	}); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeInvalidState) {
		t.Fatalf("最新 v2 撤回后提案必须拒绝(InvalidState)而非回退 v1，实际: %v", err)
	}
	if _, _, _, err := srv.svc.verifyLatestAuthorizedPresalesDraft(ctx, nfGoal.ID, nfGoal.Deliveries[0].ID, 1); !errors.Is(err, interaction.ErrDeliveryWithdrawn) || !strings.Contains(err.Error(), latestWithdrawReason) {
		t.Fatalf("显式指定更早 Ready v1 也必须被最新 v2 撤回阻断并给出原因，实际: %v", err)
	}
	nfVers, err := srv.cli.InteractionGetDeliveryVerifications(ctx, uiprotocol.InteractionGetArgs{GoalID: nfGoal.ID})
	if err != nil || len(nfVers.DeliveryVerifications) != 2 {
		t.Fatalf("InteractionGetDeliveryVerifications nf: err=%v vers=%+v", err, nfVers.DeliveryVerifications)
	}
	if nfVers.DeliveryVerifications[0].DeliveryID != "dlv-nf-latest-v2" ||
		!nfVers.DeliveryVerifications[0].IsLatest ||
		nfVers.DeliveryVerifications[0].DeliveryStatus != string(goalbook.DeliveryWithdrawn) ||
		nfVers.DeliveryVerifications[0].VerificationStatus != uiprotocol.InteractionDeliveryVerifyStale ||
		!strings.Contains(nfVers.DeliveryVerifications[0].Summary, latestWithdrawReason) {
		t.Fatalf("最新撤回 v2 视图应准确显示失效与原因: %+v", nfVers.DeliveryVerifications[0])
	}
	if nfVers.DeliveryVerifications[1].IsLatest {
		t.Fatalf("更早 v1 不得在最新 v2 撤回后自动成为 is_latest: %+v", nfVers.DeliveryVerifications[1])
	}

	// 6. 资料过期失效 + 并发只读复核与主动业务撤回竞争：只读复核先确认不污染，随后并发执行主动撤回与只读复核均安全无竞态。
	expStart, err := srv.cli.GoalsStart(ctx, uiprotocol.GoalsStartArgs{
		Confirmed:     true,
		TopicID:       started.TopicID,
		Draft:         uiprotocol.GoalStartDraft{Title: "过期失效并发复核", Objective: "推荐 300 元内通勤纯色款"},
		SuiteID:       uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Presales: &uiprotocol.PresalesDemandArgs{
			BudgetFen: t62Int64(30000), Currency: "CNY", Limit: 1, Occasion: "通勤", Preferences: []string{"纯色"},
		},
	})
	if err != nil || expStart.Presales == nil || expStart.Presales.Delivery == nil || expStart.Presales.Sent {
		t.Fatalf("GoalsStart exp: out=%+v err=%v", expStart, err)
	}
	expGoalBefore, _ := st.GetGoal(expStart.GoalID)
	clk.Advance(3 * time.Hour)

	_, _, _, expErr := srv.svc.verifyLatestAuthorizedPresalesDraft(ctx, expStart.GoalID, "", 0)
	if !errors.Is(expErr, interaction.ErrDeliveryWithdrawn) || !strings.Contains(expErr.Error(), "有效期") {
		t.Fatalf("资料过期后只读复核应拒绝并指明过期原因，实际: %v", expErr)
	}
	expGoalAfterRO, _ := st.GetGoal(expStart.GoalID)
	if expGoalAfterRO.Revision != expGoalBefore.Revision || expGoalAfterRO.Deliveries[0].Status != goalbook.DeliveryReady {
		t.Fatalf("过期后的只读复核绝不得改写原交付状态或修订: rev=%d/%d dlv=%+v",
			expGoalAfterRO.Revision, expGoalBefore.Revision, expGoalAfterRO.Deliveries[0])
	}

	// 并发运行 4 个只读复核 + 2 个独立业务主动撤回，确保无数据竞态且仅产生一次主动撤回。
	raceErrs := make(chan error, 6)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, err := srv.svc.verifyLatestAuthorizedPresalesDraft(ctx, expStart.GoalID, "", 0)
			if !errors.Is(err, interaction.ErrDeliveryWithdrawn) {
				raceErrs <- fmt.Errorf("并发只读复核应返回 ErrDeliveryWithdrawn，实际: %v", err)
			}
		}()
	}
	for i := 0; i < 2; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := srv.cli.PresalesVerifyDelivery(ctx, uiprotocol.BoardApplyArgs{
				CommandID: fmt.Sprintf("cmd-exp-active-race-%d", idx),
				GoalID:    expStart.GoalID,
			})
			if err != nil || out.DeliveryCheck == nil || out.DeliveryCheck.Valid || !out.DeliveryCheck.Withdrawn {
				raceErrs <- fmt.Errorf("并发主动 verify_delivery #%d 异常: out=%+v err=%v", idx, out, err)
			}
		}()
	}
	wg.Wait()
	close(raceErrs)
	for err := range raceErrs {
		t.Fatal(err)
	}
	expGoalFinal, _ := st.GetGoal(expStart.GoalID)
	if expGoalFinal.Deliveries[0].Status != goalbook.DeliveryWithdrawn || expGoalFinal.Revision != expGoalBefore.Revision+1 {
		t.Fatalf("并发主动撤回与只读复核结束后应恰好撤回一次(rev+1): rev=%d/%d dlv=%+v",
			expGoalFinal.Revision, expGoalBefore.Revision+1, expGoalFinal.Deliveries[0])
	}

	if drv.executeCalls.Load() != 0 {
		t.Fatalf("全程所有阻断路径驱动 Execute 必须为 0，实际=%d", drv.executeCalls.Load())
	}
	if _, sent := drv.snapshotBox(); sent != 0 {
		t.Fatalf("全程严禁发送真实客服消息，实际 sent=%d", sent)
	}
}
