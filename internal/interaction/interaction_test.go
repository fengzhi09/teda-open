package interaction

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestEngine(t *testing.T, clk *fakeClock, gcp GoalContextProvider) (*Engine, string) {
	t.Helper()
	root := t.TempDir()
	cfg := Config{
		RootDir:      root,
		GoalContexts: gcp,
	}
	if clk != nil {
		cfg.Now = clk.Now
	}
	eng, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, root
}

func mustGrant(t *testing.T, eng *Engine, req GrantRequest) Grant {
	t.Helper()
	g, err := eng.GrantScope(context.Background(), req)
	if err != nil {
		t.Fatalf("GrantScope: %v", err)
	}
	return g
}

func mustPropose(t *testing.T, eng *Engine, req ProposeRequest) Proposal {
	t.Helper()
	p, err := eng.Propose(context.Background(), req)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	return p
}

func mustApprove(t *testing.T, eng *Engine, user Caller, p Proposal) ApprovalReceipt {
	t.Helper()
	apr, err := eng.Approve(context.Background(), ApproveRequest{
		Caller:             user,
		GoalID:             p.GoalID,
		ProposalID:         p.ProposalID,
		GoalRevision:       p.GoalRevision,
		PresentationDigest: p.PresentationDigest,
	})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	return apr
}

func TestScopeSeparationAndTargetIsolation(t *testing.T) {
	eng, _ := newTestEngine(t, nil, nil)
	bu := newSyntheticBrowserDriver("bu", "1.0.0", "i1")
	cu := newSyntheticDesktopDriver("cu", "1.0.0", "i2")
	_ = eng.RegisterDriver(bu)
	_ = eng.RegisterDriver(cu)

	user := Caller{Role: CallerUser, Subject: "alice", ClientID: "tui"}
	tool := Caller{Role: CallerTool, Subject: "suite", ClientID: "mcp"}
	host := Caller{Role: CallerHost, Subject: "host", ClientID: "backend"}

	// 1. 仅授只读权限 ScopeObserve：不能输入文字、不能点击、不能导航、不能截图。
	mustGrant(t, eng, GrantRequest{
		Caller:       user,
		GoalID:       "goal-readonly",
		GoalRevision: "r1",
		ProjectID:    "p1",
		Subject:      "alice",
		DriverID:     "bu",
		Scopes:       []Scope{ScopeObserve},
		AllowedTargets: []TargetScopeRule{{
			Kind:       TargetSite,
			SiteOrigin: "https://shop.test",
			PathPrefix: "/items",
		}},
		TTL: 10 * time.Minute,
	})

	site := TargetRef{Kind: TargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/items/1"}
	for _, tc := range []struct {
		name   string
		action ActionKind
		ctrl   ControlRef
		params ActionParams
	}{
		{"input_denied_by_observe", ActionInput, ControlRef{ControlID: "box"}, ActionParams{Text: "hello"}},
		{"click_denied_by_observe", ActionClick, ControlRef{ControlID: "btn"}, ActionParams{}},
		{"navigate_denied_by_observe", ActionNavigate, ControlRef{}, ActionParams{URL: "https://shop.test/items/2"}},
		{"screenshot_denied_by_observe", ActionScreenshot, ControlRef{}, ActionParams{}},
	} {
		p := mustPropose(t, eng, ProposeRequest{
			Caller:        tool,
			GoalID:        "goal-readonly",
			GoalRevision:  "r1",
			Subject:       "alice",
			ProjectID:     "p1",
			RunID:         "run-1",
			StepID:        tc.name,
			DriverID:      "bu",
			DriverVersion: "1.0.0",
			Target:        site,
			Control:       tc.ctrl,
			Action:        tc.action,
			Params:        tc.params,
			Expected:      ExpectedOutcome{Summary: tc.name},
		})
		if _, err := eng.Approve(context.Background(), ApproveRequest{
			Caller:             user,
			GoalID:             p.GoalID,
			ProposalID:         p.ProposalID,
			GoalRevision:       p.GoalRevision,
			PresentationDigest: p.PresentationDigest,
		}); !errors.Is(err, ErrScopeDenied) {
			t.Fatalf("%s: want ErrScopeDenied, got %v", tc.name, err)
		}
	}
	if bu.executeCalls.Load() != 0 {
		t.Fatalf("read-only scope must never call driver.Execute, got %d", bu.executeCalls.Load())
	}

	// 2. 跨目标不能继承授权。
	mustGrant(t, eng, GrantRequest{
		Caller:       user,
		GoalID:       "goal-A",
		GoalRevision: "r1",
		ProjectID:    "p1",
		Subject:      "alice",
		DriverID:     "bu",
		Scopes:       []Scope{ScopeObserve, ScopeInteract, ScopeScreenshot},
		AllowedTargets: []TargetScopeRule{{
			Kind:       TargetSite,
			SiteOrigin: "https://shop.test",
			PathPrefix: "/items",
		}},
		TTL: 10 * time.Minute,
	})
	pGoalB := mustPropose(t, eng, ProposeRequest{
		Caller:        tool,
		GoalID:        "goal-B",
		GoalRevision:  "r1",
		Subject:       "alice",
		ProjectID:     "p1",
		RunID:         "run-b",
		StepID:        "step-1",
		DriverID:      "bu",
		DriverVersion: "1.0.0",
		Target:        site,
		Control:       ControlRef{ControlID: "btn"},
		Action:        ActionClick,
		Expected:      ExpectedOutcome{Summary: "跨目标尝试"},
	})
	if _, err := eng.Approve(context.Background(), ApproveRequest{
		Caller:             user,
		GoalID:             "goal-B",
		ProposalID:         pGoalB.ProposalID,
		GoalRevision:       "r1",
		PresentationDigest: pGoalB.PresentationDigest,
	}); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("cross-goal inherit must be denied, got %v", err)
	}
	// 用 goal-A 身份查询 goal-B 提案必须报 ErrCrossGoal。
	if _, err := eng.GetProposal(context.Background(), user, "goal-A", pGoalB.ProposalID); !errors.Is(err, ErrCrossGoal) {
		t.Fatalf("cross-goal GetProposal want ErrCrossGoal, got %v", err)
	}

	// 3. 路径前缀边界与跨站导航拦截。
	for _, badURL := range []string{
		"https://evil.test/items/1",
		"https://shop.test/items-evil/1",
		"https://shop.test/admin",
	} {
		pNav := mustPropose(t, eng, ProposeRequest{
			Caller:        tool,
			GoalID:        "goal-A",
			GoalRevision:  "r1",
			Subject:       "alice",
			ProjectID:     "p1",
			RunID:         "run-nav",
			StepID:        "bad-nav",
			DriverID:      "bu",
			DriverVersion: "1.0.0",
			Target:        site,
			Action:        ActionNavigate,
			Params:        ActionParams{URL: badURL},
			Expected:      ExpectedOutcome{Summary: "越权导航"},
		})
		if _, err := eng.Approve(context.Background(), ApproveRequest{
			Caller:             user,
			GoalID:             "goal-A",
			ProposalID:         pNav.ProposalID,
			GoalRevision:       "r1",
			PresentationDigest: pNav.PresentationDigest,
		}); !errors.Is(err, ErrTargetOutOfScope) {
			t.Fatalf("url %s: want ErrTargetOutOfScope, got %v", badURL, err)
		}
	}

	// 4. 越权窗口与通配符规则拒绝。
	if _, err := eng.GrantScope(context.Background(), GrantRequest{
		Caller:       user,
		GoalID:       "goal-cu",
		GoalRevision: "r1",
		ProjectID:    "p1",
		Subject:      "alice",
		DriverID:     "cu",
		Scopes:       []Scope{ScopeInteract},
		AllowedTargets: []TargetScopeRule{{
			Kind:  TargetWindow,
			AppID: "*",
		}},
		TTL: 10 * time.Minute,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wildcard app_id rule must fail, got %v", err)
	}

	mustGrant(t, eng, GrantRequest{
		Caller:       user,
		GoalID:       "goal-cu",
		GoalRevision: "r1",
		ProjectID:    "p1",
		Subject:      "alice",
		DriverID:     "cu",
		Scopes:       []Scope{ScopeInteract},
		AllowedTargets: []TargetScopeRule{{
			Kind:     TargetWindow,
			AppID:    "notes.app",
			WindowID: "win-1",
		}},
		TTL: 10 * time.Minute,
	})
	pWrongWin := mustPropose(t, eng, ProposeRequest{
		Caller:        tool,
		GoalID:        "goal-cu",
		GoalRevision:  "r1",
		Subject:       "alice",
		ProjectID:     "p1",
		RunID:         "run-cu",
		StepID:        "wrong-win",
		DriverID:      "cu",
		DriverVersion: "1.0.0",
		Target:        TargetRef{Kind: TargetWindow, AppID: "notes.app", WindowID: "win-2", WindowTitle: "同名窗口"},
		Control:       ControlRef{ControlID: "draft"},
		Action:        ActionInput,
		Params:        ActionParams{Text: "hello"},
		Expected:      ExpectedOutcome{Summary: "越权窗口"},
	})
	if _, err := eng.Approve(context.Background(), ApproveRequest{
		Caller:             user,
		GoalID:             "goal-cu",
		ProposalID:         pWrongWin.ProposalID,
		GoalRevision:       "r1",
		PresentationDigest: pWrongWin.PresentationDigest,
	}); !errors.Is(err, ErrTargetOutOfScope) {
		t.Fatalf("wrong window want ErrTargetOutOfScope, got %v", err)
	}
	if _, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller:     host,
		GoalID:     "goal-cu",
		ProposalID: pWrongWin.ProposalID,
	}); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("unapproved execute want ErrNotApproved, got %v", err)
	}
	if cu.executeCalls.Load() != 0 {
		t.Fatalf("cu executeCalls want 0, got %d", cu.executeCalls.Load())
	}
}

func TestCallerTrustBoundaryApprovalBindingAndReject(t *testing.T) {
	eng, _ := newTestEngine(t, nil, nil)
	bu := newSyntheticBrowserDriver("bu", "1.0.0", "i1")
	_ = eng.RegisterDriver(bu)

	userWeb := Caller{Role: CallerUser, Subject: "alice", ClientID: "web"}
	userTUI := Caller{Role: CallerUser, Subject: "alice", ClientID: "tui"}
	tool := Caller{Role: CallerTool, Subject: "mcp-client", ClientID: "mcp-http"}
	host := Caller{Role: CallerHost, Subject: "backend", ClientID: "host"}

	// 工具调用方不能授权。
	if _, err := eng.GrantScope(context.Background(), GrantRequest{
		Caller:         tool,
		GoalID:         "g1",
		GoalRevision:   "r1",
		ProjectID:      "p1",
		Subject:        "mcp-client",
		DriverID:       "bu",
		Scopes:         []Scope{ScopeInteract},
		AllowedTargets: []TargetScopeRule{{Kind: TargetSite, SiteOrigin: "https://shop.test"}},
		TTL:            10 * time.Minute,
	}); !errors.Is(err, ErrUntrustedCaller) {
		t.Fatalf("tool GrantScope want ErrUntrustedCaller, got %v", err)
	}

	grant := mustGrant(t, eng, GrantRequest{
		Caller:         userWeb,
		GoalID:         "g1",
		GoalRevision:   "r1",
		ProjectID:      "p1",
		Subject:        "alice",
		DriverID:       "bu",
		Scopes:         []Scope{ScopeObserve, ScopeInteract},
		AllowedTargets: []TargetScopeRule{{Kind: TargetSite, SiteOrigin: "https://shop.test"}},
		TTL:            10 * time.Minute,
	})

	// 工具调用方不能撤权。
	if _, err := eng.RevokeGrant(context.Background(), RevokeGrantRequest{
		Caller:  tool,
		GoalID:  "g1",
		GrantID: grant.GrantID,
	}); !errors.Is(err, ErrUntrustedCaller) {
		t.Fatalf("tool RevokeGrant want ErrUntrustedCaller, got %v", err)
	}

	p1 := mustPropose(t, eng, ProposeRequest{
		Caller:        tool,
		GoalID:        "g1",
		GoalRevision:  "r1",
		Subject:       "alice",
		ProjectID:     "p1",
		RunID:         "run-1",
		StepID:        "step-1",
		DriverID:      "bu",
		DriverVersion: "1.0.0",
		Target:        TargetRef{Kind: TargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/p"},
		Control:       ControlRef{ControlID: "qty-input", Role: "textbox"},
		Action:        ActionInput,
		Params:        ActionParams{Text: "4"},
		Expected:      ExpectedOutcome{Summary: "填入 4"},
	})
	p2 := mustPropose(t, eng, ProposeRequest{
		Caller:        tool,
		GoalID:        "g1",
		GoalRevision:  "r1",
		Subject:       "alice",
		ProjectID:     "p1",
		RunID:         "run-1",
		StepID:        "step-1",
		DriverID:      "bu",
		DriverVersion: "1.0.0",
		Target:        TargetRef{Kind: TargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/p"},
		Control:       ControlRef{ControlID: "qty-input", Role: "textbox"},
		Action:        ActionInput,
		Params:        ActionParams{Text: "5"},
		Expected:      ExpectedOutcome{Summary: "填入 4"},
	})
	if p1.ParamsDigest == p2.ParamsDigest || p1.PresentationDigest == p2.PresentationDigest {
		t.Fatalf("changing params must change ParamsDigest and PresentationDigest")
	}

	// 工具调用方与宿主均不能自行批准。
	for _, untrusted := range []Caller{tool, host} {
		if _, err := eng.Approve(context.Background(), ApproveRequest{
			Caller:             untrusted,
			GoalID:             "g1",
			ProposalID:         p1.ProposalID,
			GoalRevision:       "r1",
			PresentationDigest: p1.PresentationDigest,
		}); !errors.Is(err, ErrUntrustedCaller) {
			t.Fatalf("role %s Approve want ErrUntrustedCaller, got %v", untrusted.Role, err)
		}
	}

	// 改参数/旧摘要/错修订绑定必须被拒。
	if _, err := eng.Approve(context.Background(), ApproveRequest{
		Caller:             userWeb,
		GoalID:             "g1",
		ProposalID:         p2.ProposalID,
		GoalRevision:       "r1",
		PresentationDigest: p1.PresentationDigest, // 旧参数摘要
	}); !errors.Is(err, ErrApprovalBindingMismatch) {
		t.Fatalf("stale presentation digest want ErrApprovalBindingMismatch, got %v", err)
	}
	if _, err := eng.Approve(context.Background(), ApproveRequest{
		Caller:             userWeb,
		GoalID:             "g1",
		ProposalID:         p2.ProposalID,
		GoalRevision:       "r2", // 错目标修订
		PresentationDigest: p2.PresentationDigest,
	}); !errors.Is(err, ErrApprovalBindingMismatch) {
		t.Fatalf("wrong revision want ErrApprovalBindingMismatch, got %v", err)
	}

	// Web 端拒绝 p1 后，TUI 端不能再批准，宿主不能执行，驱动调用为 0。
	rej, err := eng.Reject(context.Background(), RejectRequest{
		Caller:     userWeb,
		GoalID:     "g1",
		ProposalID: p1.ProposalID,
		Reason:     "不需要执行",
	})
	if err != nil || rej.Decision != DecisionRejected {
		t.Fatalf("Reject failed: %v %+v", err, rej)
	}
	if _, err := eng.Approve(context.Background(), ApproveRequest{
		Caller:             userTUI,
		GoalID:             "g1",
		ProposalID:         p1.ProposalID,
		GoalRevision:       "r1",
		PresentationDigest: p1.PresentationDigest,
	}); !errors.Is(err, ErrProposalRejected) {
		t.Fatalf("TUI approve after web reject want ErrProposalRejected, got %v", err)
	}
	if _, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller:     host,
		GoalID:     "g1",
		ProposalID: p1.ProposalID,
	}); !errors.Is(err, ErrProposalRejected) {
		t.Fatalf("execute after reject want ErrProposalRejected, got %v", err)
	}

	// 工具调用方即使在用户批准后，也绝不能直接触发 ExecuteApproved 或 RequestStop。
	mustApprove(t, eng, userTUI, p2)
	if _, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller:     tool,
		GoalID:     "g1",
		ProposalID: p2.ProposalID,
	}); !errors.Is(err, ErrUntrustedCaller) {
		t.Fatalf("tool ExecuteApproved want ErrUntrustedCaller, got %v", err)
	}
	if _, err := eng.RequestStop(context.Background(), StopRequest{
		Caller: tool,
		GoalID: "g1",
	}); !errors.Is(err, ErrUntrustedCaller) {
		t.Fatalf("tool RequestStop want ErrUntrustedCaller, got %v", err)
	}
	if bu.executeCalls.Load() != 0 || bu.observeCalls.Load() != 0 {
		t.Fatalf("driver must not be invoked, got obs=%d exec=%d", bu.observeCalls.Load(), bu.executeCalls.Load())
	}
}

func TestDisconnectTimeoutDuplicateReceiptAndReconcile(t *testing.T) {
	eng, _ := newTestEngine(t, nil, nil)
	bu := newSyntheticBrowserDriver("bu", "1.0.0", "i1")
	bu.SetGoalState("g-dc", &syntheticTargetState{
		SiteOrigin: "https://shop.test",
		URL:        "https://shop.test/items",
		Revision:   "r1",
		Focused:    true,
		Controls:   map[string]string{"qty-input": "5", "verify-btn": "核验", "result-box": "", "btn-to": "超时按钮"},
	})
	_ = eng.RegisterDriver(bu)

	user := Caller{Role: CallerUser, Subject: "alice", ClientID: "web"}
	tool := Caller{Role: CallerTool, Subject: "suite", ClientID: "mcp"}
	host := Caller{Role: CallerHost, Subject: "host", ClientID: "backend"}

	mustGrant(t, eng, GrantRequest{
		Caller: user, GoalID: "g-dc", GoalRevision: "r1", ProjectID: "p1", Subject: "alice",
		DriverID: "bu", Scopes: []Scope{ScopeObserve, ScopeInteract},
		AllowedTargets: []TargetScopeRule{{Kind: TargetSite, SiteOrigin: "https://shop.test"}},
		TTL:            10 * time.Minute,
	})
	site := TargetRef{Kind: TargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/items"}

	// 1. 执行后断线：Execute 已经生效，Verify 断线 -> 标记未知不重放，事后只读 Reconcile 确认生效且不承诺撤销。
	pDC := mustPropose(t, eng, ProposeRequest{
		Caller: tool, GoalID: "g-dc", GoalRevision: "r1", Subject: "alice", ProjectID: "p1",
		RunID: "run1", StepID: "s-dc", DriverID: "bu", DriverVersion: "1.0.0",
		Target: site, Control: ControlRef{ControlID: "verify-btn", Role: "button"}, Action: ActionClick,
		Expected: ExpectedOutcome{
			Summary: "结果框为 ok",
			Assertions: []OutcomeAssertion{{
				ID: "a1", Kind: "control_text_equals", ControlID: "result-box", ExpectedValue: "ok",
			}},
		},
	})
	mustApprove(t, eng, user, pDC)

	bu.mu.Lock()
	bu.onVerify = func(_ context.Context, _ VerifyRequest, _ *syntheticTargetState) (VerifyResult, bool, error) {
		return VerifyResult{}, true, ErrDriverDisconnected
	}
	bu.mu.Unlock()

	rcpDC, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller: host, GoalID: "g-dc", ProposalID: pDC.ProposalID,
	})
	if !errors.Is(err, ErrDriverDisconnected) {
		t.Fatalf("post-execute disconnect want ErrDriverDisconnected, got %v", err)
	}
	if rcpDC.Status != ReceiptDisconnected || rcpDC.EffectStatus != EffectUnknown || !rcpDC.NeedsReconcile {
		t.Fatalf("unexpected disconnect receipt: %+v", rcpDC)
	}
	if bu.executeCalls.Load() != 1 {
		t.Fatalf("execute must run exactly once, got %d", bu.executeCalls.Load())
	}

	// 禁止重放已消耗提案。
	if _, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller: host, GoalID: "g-dc", ProposalID: pDC.ProposalID,
	}); !errors.Is(err, ErrAlreadyClaimed) {
		t.Fatalf("replaying disconnected proposal want ErrAlreadyClaimed, got %v", err)
	}

	// 驱动恢复连接后执行只读核对（不重放 Execute）。
	bu.mu.Lock()
	bu.onVerify = nil
	bu.mu.Unlock()
	reconciled, err := eng.Reconcile(context.Background(), ReconcileRequest{
		Caller:    user,
		GoalID:    "g-dc",
		ReceiptID: rcpDC.ReceiptID,
	})
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if reconciled.EffectStatus != EffectReconciledApplied || reconciled.NeedsReconcile || reconciled.RollbackPromised {
		t.Fatalf("unexpected reconciled receipt: %+v", reconciled)
	}
	if len(reconciled.Reconciliations) != 1 || bu.executeCalls.Load() != 1 {
		t.Fatalf("reconcile must record check without replaying Execute, exec=%d rec=%+v", bu.executeCalls.Load(), reconciled.Reconciliations)
	}

	// 2. 重复回执幂等去重。
	dupRcp, dup, err := eng.IngestDriverReceipt(context.Background(), host, "g-dc", rcpDC.ClaimID, rcpDC.DriverReceiptID)
	if err != nil || !dup || dupRcp.DuplicateReceiptHits != 1 {
		t.Fatalf("duplicate receipt ingest unexpected: dup=%t err=%v hits=%d", dup, err, dupRcp.DuplicateReceiptHits)
	}
	if eng.Metrics().DuplicateReceiptsIgnored != 1 {
		t.Fatalf("DuplicateReceiptsIgnored want 1, got %d", eng.Metrics().DuplicateReceiptsIgnored)
	}

	// 3. 动作超时：必须触发 Cancel，标记 ReceiptTimedOut + EffectUnknown（绝不把超时当未执行），
	// 只读核对证实未生效后，原提案仍不可重放。
	pTO := mustPropose(t, eng, ProposeRequest{
		Caller: tool, GoalID: "g-dc", GoalRevision: "r1", Subject: "alice", ProjectID: "p1",
		RunID: "run1", StepID: "s-to", DriverID: "bu", DriverVersion: "1.0.0",
		Target: site, Control: ControlRef{ControlID: "btn-to", Role: "button"}, Action: ActionClick,
		Params: ActionParams{TimeoutMS: 60},
		Expected: ExpectedOutcome{
			Summary: "超时动作",
			Assertions: []OutcomeAssertion{{
				ID: "a-to", Kind: "control_text_equals", ControlID: "btn-to_clicked", ExpectedValue: "true",
			}},
		},
	})
	mustApprove(t, eng, user, pTO)

	bu.mu.Lock()
	bu.onExecute = func(ctx context.Context, _ ExecuteRequest, _ *syntheticTargetState) (ExecuteResult, bool, error) {
		<-ctx.Done()
		return ExecuteResult{}, true, ctx.Err()
	}
	bu.mu.Unlock()

	cancelBefore := bu.cancelCalls.Load()
	rcpTO, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller: host, GoalID: "g-dc", ProposalID: pTO.ProposalID,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout want DeadlineExceeded, got %v", err)
	}
	if rcpTO.Status != ReceiptTimedOut || rcpTO.EffectStatus != EffectUnknown || !rcpTO.NeedsReconcile {
		t.Fatalf("timeout receipt must be unknown + needs_reconcile: %+v", rcpTO)
	}
	if bu.cancelCalls.Load() <= cancelBefore {
		t.Fatalf("timeout must invoke driver.Cancel")
	}

	// 只读核对证实超时动作未生效，但原领取依然不可重放。
	recTO, err := eng.Reconcile(context.Background(), ReconcileRequest{
		Caller: user, GoalID: "g-dc", ReceiptID: rcpTO.ReceiptID,
	})
	if err != nil || recTO.EffectStatus != EffectReconciledNotApplied || recTO.NeedsReconcile {
		t.Fatalf("reconcile timeout unexpected: err=%v %+v", err, recTO)
	}
	if _, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller: host, GoalID: "g-dc", ProposalID: pTO.ProposalID,
	}); !errors.Is(err, ErrAlreadyClaimed) {
		t.Fatalf("reconciled not_applied proposal must still forbid replay, got %v", err)
	}
}

func TestConcurrentDualClientApproveAndClaimRace(t *testing.T) {
	eng, _ := newTestEngine(t, nil, nil)
	bu := newSyntheticBrowserDriver("bu", "1.0.0", "i1")
	bu.onExecute = func(_ context.Context, req ExecuteRequest, st *syntheticTargetState) (ExecuteResult, bool, error) {
		time.Sleep(15 * time.Millisecond)
		st.Controls[req.Control.ControlID+"_clicked"] = "true"
		return ExecuteResult{DriverReceiptID: "rcp_" + req.ClaimID, Applied: true, Summary: "ok"}, true, nil
	}
	_ = eng.RegisterDriver(bu)

	userWeb := Caller{Role: CallerUser, Subject: "alice", ClientID: "web"}
	userTUI := Caller{Role: CallerUser, Subject: "alice", ClientID: "tui"}
	tool := Caller{Role: CallerTool, Subject: "suite", ClientID: "mcp"}
	hostWeb := Caller{Role: CallerHost, Subject: "host", ClientID: "web-backend"}
	hostTUI := Caller{Role: CallerHost, Subject: "host", ClientID: "tui-backend"}

	mustGrant(t, eng, GrantRequest{
		Caller: userWeb, GoalID: "g-race", GoalRevision: "r1", ProjectID: "p1", Subject: "alice",
		DriverID: "bu", Scopes: []Scope{ScopeObserve, ScopeInteract},
		AllowedTargets: []TargetScopeRule{{Kind: TargetSite, SiteOrigin: "https://shop.test"}},
		TTL:            10 * time.Minute,
	})
	p := mustPropose(t, eng, ProposeRequest{
		Caller: tool, GoalID: "g-race", GoalRevision: "r1", Subject: "alice", ProjectID: "p1",
		RunID: "run1", StepID: "s-race", DriverID: "bu", DriverVersion: "1.0.0",
		Target:   TargetRef{Kind: TargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/"},
		Control:  ControlRef{ControlID: "btn"},
		Action:   ActionClick,
		Expected: ExpectedOutcome{Summary: "双端并发领取"},
	})

	// 1. 20 并发 goroutine 双端同时批准：最多 1 个成功。
	const approveWorkers = 20
	var approveOK atomic.Int64
	var approveWG sync.WaitGroup
	startApprove := make(chan struct{})
	for i := 0; i < approveWorkers; i++ {
		approveWG.Add(1)
		caller := userWeb
		if i%2 == 1 {
			caller = userTUI
		}
		go func(c Caller) {
			defer approveWG.Done()
			<-startApprove
			_, err := eng.Approve(context.Background(), ApproveRequest{
				Caller:             c,
				GoalID:             "g-race",
				ProposalID:         p.ProposalID,
				GoalRevision:       "r1",
				PresentationDigest: p.PresentationDigest,
			})
			if err == nil {
				approveOK.Add(1)
			}
		}(caller)
	}
	close(startApprove)
	approveWG.Wait()
	if approveOK.Load() != 1 {
		t.Fatalf("concurrent dual-client Approve must succeed exactly once, got %d", approveOK.Load())
	}

	// 2. 24 并发 goroutine 双端同时领取执行同一已批准提案：驱动 Execute 必须严格只调用 1 次！
	const execWorkers = 24
	var execOK atomic.Int64
	var alreadyClaimed atomic.Int64
	var execWG sync.WaitGroup
	startExec := make(chan struct{})
	for i := 0; i < execWorkers; i++ {
		execWG.Add(1)
		caller := hostWeb
		if i%2 == 1 {
			caller = hostTUI
		}
		go func(c Caller) {
			defer execWG.Done()
			<-startExec
			_, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
				Caller:     c,
				GoalID:     "g-race",
				ProposalID: p.ProposalID,
			})
			if err == nil {
				execOK.Add(1)
			} else if errors.Is(err, ErrAlreadyClaimed) {
				alreadyClaimed.Add(1)
			} else {
				t.Errorf("unexpected concurrent execute error: %v", err)
			}
		}(caller)
	}
	close(startExec)
	execWG.Wait()

	if execOK.Load() != 1 || alreadyClaimed.Load() != execWorkers-1 {
		t.Fatalf("concurrent claim results want 1 ok / %d blocked, got %d ok / %d blocked",
			execWorkers-1, execOK.Load(), alreadyClaimed.Load())
	}
	if bu.executeCalls.Load() != 1 {
		t.Fatalf("driver.Execute must be invoked strictly once under concurrency, got %d", bu.executeCalls.Load())
	}
	m := eng.Metrics()
	if m.DuplicateExecutions != 0 {
		t.Fatalf("DuplicateExecutions must be 0, got %d", m.DuplicateExecutions)
	}
}

func TestProcessRestartRecoveryNoReplayAndPersistence(t *testing.T) {
	root := t.TempDir()
	eng1, err := Open(Config{RootDir: root})
	if err != nil {
		t.Fatalf("Open eng1: %v", err)
	}

	bu1 := newSyntheticBrowserDriver("bu", "1.0.0", "inst-before-crash")
	bu1.SetGoalState("g-crash", &syntheticTargetState{
		SiteOrigin:     "https://shop.test",
		URL:            "https://shop.test/items",
		Revision:       "r1",
		Focused:        true,
		Controls:       map[string]string{"draft": ""},
		LastScreenshot: []byte("RESTART-SHOT-BYTES"),
	})
	_ = eng1.RegisterDriver(bu1)

	user := Caller{Role: CallerUser, Subject: "alice", ClientID: "web"}
	tool := Caller{Role: CallerTool, Subject: "suite", ClientID: "mcp"}
	host := Caller{Role: CallerHost, Subject: "host", ClientID: "backend"}
	site := TargetRef{Kind: TargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/items"}

	gShot := mustGrant(t, eng1, GrantRequest{
		Caller: user, GoalID: "g-crash", GoalRevision: "r1", ProjectID: "p1", Subject: "alice",
		DriverID: "bu", Scopes: []Scope{ScopeScreenshot},
		AllowedTargets: []TargetScopeRule{{Kind: TargetSite, SiteOrigin: "https://shop.test"}},
		TTL:            30 * time.Minute,
	})
	mustGrant(t, eng1, GrantRequest{
		Caller: user, GoalID: "g-crash", GoalRevision: "r1", ProjectID: "p1", Subject: "alice",
		DriverID: "bu", Scopes: []Scope{ScopeObserve, ScopeInteract},
		AllowedTargets: []TargetScopeRule{{Kind: TargetSite, SiteOrigin: "https://shop.test"}},
		TTL:            30 * time.Minute,
	})

	// 先采一张截图并立即撤销截图授权，验证重启后依然不可取回截图正文。
	pShot := mustPropose(t, eng1, ProposeRequest{
		Caller: tool, GoalID: "g-crash", GoalRevision: "r1", Subject: "alice", ProjectID: "p1",
		RunID: "run1", StepID: "shot", DriverID: "bu", DriverVersion: "1.0.0",
		Target: site, Action: ActionScreenshot, Expected: ExpectedOutcome{Summary: "截图"},
	})
	mustApprove(t, eng1, user, pShot)
	rcpShot, err := eng1.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller: host, GoalID: "g-crash", ProposalID: pShot.ProposalID,
	})
	if err != nil {
		t.Fatalf("shot before crash: %v", err)
	}
	var shotEvID string
	for _, ev := range rcpShot.AfterEvidence {
		if ev.Kind == EvidenceScreenshot {
			shotEvID = ev.EvidenceID
		}
	}
	if _, err := eng1.RevokeGrant(context.Background(), RevokeGrantRequest{
		Caller: user, GoalID: "g-crash", GrantID: gShot.GrantID, Reason: "撤销截图权限",
	}); err != nil {
		t.Fatalf("RevokeGrant shot: %v", err)
	}

	// 启动一个在途输入动作并在落盘领取进入 driver.Execute 后模拟进程强杀。
	pCrash := mustPropose(t, eng1, ProposeRequest{
		Caller: tool, GoalID: "g-crash", GoalRevision: "r1", Subject: "alice", ProjectID: "p1",
		RunID: "run1", StepID: "crash-input", DriverID: "bu", DriverVersion: "1.0.0",
		Target:  site,
		Control: ControlRef{ControlID: "draft", Role: "textbox"},
		Action:  ActionInput,
		Params:  ActionParams{Text: "已生效但进程崩溃", ClearFirst: true},
		Expected: ExpectedOutcome{
			Summary: "草稿已写入",
			Assertions: []OutcomeAssertion{{
				ID: "a-draft", Kind: "control_text_equals", ControlID: "draft", ExpectedValue: "已生效但进程崩溃",
			}},
		},
	})
	mustApprove(t, eng1, user, pCrash)

	inExecute := make(chan struct{})
	releaseOld := make(chan struct{})
	bu1.mu.Lock()
	bu1.onExecute = func(_ context.Context, req ExecuteRequest, st *syntheticTargetState) (ExecuteResult, bool, error) {
		// 模拟外部目标状态其实已经改变，但随后宿主进程在写终态前崩溃。
		st.Controls[req.Control.ControlID] = req.Params.Text
		close(inExecute)
		<-releaseOld
		return ExecuteResult{Applied: true}, true, nil
	}
	bu1.mu.Unlock()

	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		_, _ = eng1.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
			Caller: host, GoalID: "g-crash", ProposalID: pCrash.ProposalID,
		})
	}()
	<-inExecute

	// 模拟进程突然强杀：直接关闭底层存储使旧进程无法写入终态，同时释放旧 goroutine。
	_ = eng1.store.close()
	close(releaseOld)
	<-oldDone

	// 模拟进程重启：重新 Open 同一 RootDir。
	eng2, err := Open(Config{RootDir: root})
	if err != nil {
		t.Fatalf("Open eng2 after restart: %v", err)
	}
	defer eng2.Close()

	// 重启后重新登记驱动（新实例），目标侧保留崩溃前已实际生效的状态。
	bu2 := newSyntheticBrowserDriver("bu", "1.0.0", "inst-after-restart")
	bu2.SetGoalState("g-crash", &syntheticTargetState{
		SiteOrigin: "https://shop.test",
		URL:        "https://shop.test/items",
		Revision:   "r1",
		Focused:    true,
		Controls:   map[string]string{"draft": "已生效但进程崩溃"},
	})
	_ = eng2.RegisterDriver(bu2)

	// 1. 重启恢复后，在途回执自动收敛为 ReceiptInterrupted + EffectUnknown + NeedsReconcile，不自动重放。
	recovered, err := eng2.GetReceiptByProposal(context.Background(), user, "g-crash", pCrash.ProposalID)
	if err != nil {
		t.Fatalf("GetReceiptByProposal after restart: %v", err)
	}
	if recovered.Status != ReceiptInterrupted || recovered.EffectStatus != EffectUnknown || !recovered.NeedsReconcile || recovered.RollbackPromised {
		t.Fatalf("unexpected recovered receipt: %+v", recovered)
	}
	if bu2.executeCalls.Load() != 0 {
		t.Fatalf("restart must never auto-replay Execute, got %d", bu2.executeCalls.Load())
	}

	// 2. 重启后再次尝试执行旧提案必须返回 ErrAlreadyClaimed。
	if _, err := eng2.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller: host, GoalID: "g-crash", ProposalID: pCrash.ProposalID,
	}); !errors.Is(err, ErrAlreadyClaimed) {
		t.Fatalf("replay after restart want ErrAlreadyClaimed, got %v", err)
	}
	if bu2.executeCalls.Load() != 0 {
		t.Fatalf("blocked replay must not call Execute, got %d", bu2.executeCalls.Load())
	}

	// 3. 重启后通过 Reconcile 只读核对确认外部变化已生效，仍不调用 Execute。
	reconciled, err := eng2.Reconcile(context.Background(), ReconcileRequest{
		Caller:    user,
		GoalID:    "g-crash",
		ReceiptID: recovered.ReceiptID,
	})
	if err != nil {
		t.Fatalf("Reconcile after restart failed: %v", err)
	}
	if reconciled.EffectStatus != EffectReconciledApplied || reconciled.NeedsReconcile || reconciled.RollbackPromised {
		t.Fatalf("unexpected reconciled receipt after restart: %+v", reconciled)
	}
	if bu2.executeCalls.Load() != 0 || bu2.verifyCalls.Load() != 1 {
		t.Fatalf("reconcile should only call Verify once, got exec=%d verify=%d", bu2.executeCalls.Load(), bu2.verifyCalls.Load())
	}

	// 4. 重启前撤销的截图权限跨重启继续生效，仍无法取回截图正文。
	if _, err := eng2.ReadEvidence(context.Background(), ReadEvidenceRequest{
		Caller: user, GoalID: "g-crash", EvidenceID: shotEvID,
	}); !errors.Is(err, ErrPermissionRevoked) {
		t.Fatalf("revoked screenshot grant must persist across restart, got %v", err)
	}

	// 5. 验证历史查询接口（ListGrants/ListReceipts/ListAuditEvents/GetModelReceipt）均可用且目标隔离。
	grants, err := eng2.ListGrants(context.Background(), user, "g-crash")
	if err != nil || len(grants) < 2 {
		t.Fatalf("ListGrants after restart failed: err=%v len=%d", err, len(grants))
	}
	receipts, err := eng2.ListReceipts(context.Background(), user, ListReceiptsFilter{GoalID: "g-crash"})
	if err != nil || len(receipts) != 2 {
		t.Fatalf("ListReceipts after restart want 2, got err=%v len=%d", err, len(receipts))
	}
	audits, err := eng2.ListAuditEvents(context.Background(), user, ListAuditFilter{GoalID: "g-crash"})
	if err != nil || len(audits) == 0 {
		t.Fatalf("ListAuditEvents after restart failed: err=%v len=%d", err, len(audits))
	}
	if _, err := eng2.GetModelReceipt(context.Background(), tool, "other-goal", recovered.ReceiptID); !errors.Is(err, ErrCrossGoal) {
		t.Fatalf("cross-goal GetModelReceipt want ErrCrossGoal, got %v", err)
	}
}

func TestMultiGoalConcurrentIsolationAndUnregister(t *testing.T) {
	eng, _ := newTestEngine(t, nil, nil)
	bu := newSyntheticBrowserDriver("bu", "1.0.0", "i1")
	_ = eng.RegisterDriver(bu)

	const goals = 6
	var wg sync.WaitGroup
	for i := 0; i < goals; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			goalID := "goal-conc-" + string(rune('a'+idx))
			user := Caller{Role: CallerUser, Subject: "user-" + string(rune('a'+idx)), ClientID: "web"}
			tool := Caller{Role: CallerTool, Subject: "suite", ClientID: "mcp"}
			host := Caller{Role: CallerHost, Subject: "host", ClientID: "backend"}
			site := TargetRef{Kind: TargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/items/" + goalID}

			g, err := eng.GrantScope(context.Background(), GrantRequest{
				Caller:         user,
				GoalID:         goalID,
				GoalRevision:   "r1",
				ProjectID:      "p1",
				Subject:        user.Subject,
				DriverID:       "bu",
				Scopes:         []Scope{ScopeObserve, ScopeInteract, ScopeScreenshot},
				AllowedTargets: []TargetScopeRule{{Kind: TargetSite, SiteOrigin: "https://shop.test", PathPrefix: "/items"}},
				TTL:            10 * time.Minute,
			})
			if err != nil {
				t.Errorf("%s GrantScope: %v", goalID, err)
				return
			}
			p, err := eng.Propose(context.Background(), ProposeRequest{
				Caller:        tool,
				GoalID:        goalID,
				GoalRevision:  "r1",
				Subject:       user.Subject,
				ProjectID:     "p1",
				RunID:         "run-" + goalID,
				StepID:        "step-1",
				DriverID:      "bu",
				DriverVersion: "1.0.0",
				Target:        site,
				Action:        ActionScreenshot,
				Expected:      ExpectedOutcome{Summary: "目标独立截图"},
			})
			if err != nil {
				t.Errorf("%s Propose: %v", goalID, err)
				return
			}
			if _, err := eng.Approve(context.Background(), ApproveRequest{
				Caller:             user,
				GoalID:             goalID,
				ProposalID:         p.ProposalID,
				GoalRevision:       "r1",
				PresentationDigest: p.PresentationDigest,
			}); err != nil {
				t.Errorf("%s Approve: %v", goalID, err)
				return
			}
			rcp, err := eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
				Caller:     host,
				GoalID:     goalID,
				ProposalID: p.ProposalID,
			})
			if err != nil || rcp.Status != ReceiptSucceeded {
				t.Errorf("%s ExecuteApproved: err=%v status=%s", goalID, err, rcp.Status)
				return
			}
			var shotID string
			for _, ev := range rcp.AfterEvidence {
				if ev.Kind == EvidenceScreenshot {
					shotID = ev.EvidenceID
				}
			}
			if shotID == "" {
				t.Errorf("%s missing screenshot evidence", goalID)
				return
			}
			ev, err := eng.ReadEvidence(context.Background(), ReadEvidenceRequest{
				Caller: user, GoalID: goalID, EvidenceID: shotID,
			})
			if err != nil || !strings.Contains(string(ev.Payload), goalID) {
				t.Errorf("%s ReadEvidence mismatch: err=%v payload=%q", goalID, err, string(ev.Payload))
			}
			if idx%2 == 0 {
				if _, err := eng.RevokeGrant(context.Background(), RevokeGrantRequest{
					Caller: user, GoalID: goalID, GrantID: g.GrantID, Reason: "清理",
				}); err != nil {
					t.Errorf("%s RevokeGrant: %v", goalID, err)
				}
			}
		}(i)
	}
	wg.Wait()

	if err := eng.UnregisterDriver("bu"); err != nil {
		t.Fatalf("UnregisterDriver: %v", err)
	}
	if len(eng.ListDrivers()) != 0 {
		t.Fatalf("expected 0 drivers after UnregisterDriver")
	}
	if eng.Metrics().DuplicateExecutions != 0 || eng.Metrics().DispatchesAfterStop != 0 {
		t.Fatalf("metrics invariants violated: %+v", eng.Metrics())
	}
}
