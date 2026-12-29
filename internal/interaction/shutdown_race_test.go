package interaction

import (
	"context"
	"errors"
	"testing"
	"time"
)

type shutdownRaceFixture struct {
	eng  *Engine
	root string
	drv  *syntheticDriver
	user Caller
	tool Caller
	host Caller
}

func newShutdownRaceFixture(t *testing.T, id, instance string) *shutdownRaceFixture {
	t.Helper()
	eng, root := newTestEngine(t, nil, nil)
	drv := newSyntheticBrowserDriver(id, "1.0.0", instance)
	drv.SetGoalState("g-close", &syntheticTargetState{
		SiteOrigin: "https://shop.test",
		URL:        "https://shop.test/items",
		Revision:   "r1",
		Focused:    true,
		Controls:   map[string]string{"btn": "ok"},
	})
	if err := eng.RegisterDriver(drv); err != nil {
		t.Fatalf("RegisterDriver: %v", err)
	}
	return &shutdownRaceFixture{
		eng:  eng,
		root: root,
		drv:  drv,
		user: Caller{Role: CallerUser, Subject: "alice", ClientID: "web"},
		tool: Caller{Role: CallerTool, Subject: "suite", ClientID: "mcp"},
		host: Caller{Role: CallerHost, Subject: "host", ClientID: "backend"},
	}
}

func (f *shutdownRaceFixture) approveClick(t *testing.T, goalID, revision string) Proposal {
	t.Helper()
	mustGrant(t, f.eng, GrantRequest{
		Caller: f.user, GoalID: goalID, GoalRevision: revision, ProjectID: "p1", Subject: "alice",
		DriverID: f.drv.desc.ID, Scopes: []Scope{ScopeObserve, ScopeInteract},
		AllowedTargets: []TargetScopeRule{{Kind: TargetSite, SiteOrigin: "https://shop.test"}},
		TTL:            10 * time.Minute,
	})
	p := mustPropose(t, f.eng, ProposeRequest{
		Caller: f.tool, GoalID: goalID, GoalRevision: revision, Subject: "alice", ProjectID: "p1",
		RunID: "run1", StepID: "step1", DriverID: f.drv.desc.ID, DriverVersion: "1.0.0",
		Target:  TargetRef{Kind: TargetSite, SiteOrigin: "https://shop.test", URL: "https://shop.test/items"},
		Control: ControlRef{ControlID: "btn"},
		Action:  ActionClick,
		Expected: ExpectedOutcome{
			Summary: "关闭竞态测试",
		},
	})
	mustApprove(t, f.eng, f.user, p)
	return p
}

func (f *shutdownRaceFixture) reopen(t *testing.T, instance string) (*Engine, *syntheticDriver) {
	t.Helper()
	eng, err := Open(Config{RootDir: f.root})
	if err != nil {
		t.Fatalf("Open after close: %v", err)
	}
	drv := newSyntheticBrowserDriver(f.drv.desc.ID, "1.0.0", instance)
	drv.SetGoalState("g-close", &syntheticTargetState{
		SiteOrigin: "https://shop.test",
		URL:        "https://shop.test/items",
		Revision:   "r1",
		Focused:    true,
		Controls:   map[string]string{"btn": ""},
	})
	drv.onVerify = func(_ context.Context, _ VerifyRequest, _ *syntheticTargetState) (VerifyResult, bool, error) {
		return VerifyResult{
			Verified:           true,
			NotAppliedObserved: true,
			Summary:            "只读核对确认目标页面未产生副作用",
		}, true, nil
	}
	if err := eng.RegisterDriver(drv); err != nil {
		t.Fatalf("RegisterDriver after reopen: %v", err)
	}
	return eng, drv
}

// TestHostCloseWhileDriverInFlightPersistsInterrupted 固定复现：
// 驱动 Execute 阻塞时宿主直接关闭引擎，回执必须收敛为 interrupted + unknown + needs_reconcile，
// 不得写成 canceled/stopped_in_flight 或 failed/driver_execute_failed，且重启后只读核对恰一次。
func TestHostCloseWhileDriverInFlightPersistsInterrupted(t *testing.T) {
	f := newShutdownRaceFixture(t, "bu-close", "inst-before-close")
	p := f.approveClick(t, "g-close", "r1")

	entered := make(chan struct{})
	f.drv.mu.Lock()
	f.drv.onExecute = func(ctx context.Context, _ ExecuteRequest, _ *syntheticTargetState) (ExecuteResult, bool, error) {
		close(entered)
		<-ctx.Done()
		return ExecuteResult{}, true, ctx.Err()
	}
	f.drv.mu.Unlock()

	done := make(chan struct{})
	var rcp Receipt
	go func() {
		defer close(done)
		rcp, _ = f.eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
			Caller: f.host, GoalID: "g-close", ProposalID: p.ProposalID,
		})
	}()
	<-entered

	if err := f.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	<-done

	if rcp.Status != ReceiptInterrupted || rcp.EffectStatus != EffectUnknown || !rcp.NeedsReconcile || rcp.RollbackPromised {
		t.Fatalf("宿主关闭在途回执必须为 interrupted/unknown/needs_reconcile：%+v", rcp)
	}
	if rcp.StopState != StopNone {
		t.Fatalf("宿主生命周期退出不得伪造用户停止状态：%+v", rcp)
	}
	if f.drv.verifyCalls.Load() != 0 || f.drv.cancelCalls.Load() != 0 {
		t.Fatalf("关闭不得自动核对或调用驱动 Cancel：verify=%d cancel=%d", f.drv.verifyCalls.Load(), f.drv.cancelCalls.Load())
	}

	eng2, drv2 := f.reopen(t, "inst-after-close")
	defer eng2.Close()
	rec, err := eng2.GetReceiptByProposal(context.Background(), f.user, "g-close", p.ProposalID)
	if err != nil {
		t.Fatalf("GetReceiptByProposal after reopen: %v", err)
	}
	if rec.Status != ReceiptInterrupted || rec.EffectStatus != EffectUnknown || !rec.NeedsReconcile || rec.RollbackPromised {
		t.Fatalf("重启后回执必须保持 interrupted/unknown/needs_reconcile：%+v", rec)
	}
	if rec.ErrorCode != hostShutdownInterruptSpec.errorCode {
		t.Fatalf("重启后错误码应为宿主关闭：%q", rec.ErrorCode)
	}
	if drv2.executeCalls.Load() != 0 || drv2.verifyCalls.Load() != 0 {
		t.Fatalf("重启不得自动重放或自动核对：exec=%d verify=%d", drv2.executeCalls.Load(), drv2.verifyCalls.Load())
	}

	reconciled, err := eng2.Reconcile(context.Background(), ReconcileRequest{
		Caller: f.user, GoalID: "g-close", ReceiptID: rec.ReceiptID,
	})
	if err != nil {
		t.Fatalf("Reconcile after reopen: %v", err)
	}
	if reconciled.EffectStatus != EffectReconciledNotApplied || reconciled.NeedsReconcile {
		t.Fatalf("只读核对结果异常：%+v", reconciled)
	}
	if drv2.executeCalls.Load() != 0 || drv2.verifyCalls.Load() != 1 {
		t.Fatalf("只读核对应仅调用 Verify 1 次且 Execute 为 0：exec=%d verify=%d", drv2.executeCalls.Load(), drv2.verifyCalls.Load())
	}
}

// TestContextCanceledBeforeEngineCloseIsInterrupted 固定复现 backend stopInteraction
// 先以 ErrHostShutdown 取消 interactionCtx、后调用 Engine.Close 的窗口：驱动因上下文取消返回时
// 引擎尚未标记关闭，仍必须收敛为 interrupted，而不是 failed/driver_execute_failed。
// 取消原因必须显式标记宿主退出，不能仅依赖“先取消后关闭”的调用顺序。
func TestContextCanceledBeforeEngineCloseIsInterrupted(t *testing.T) {
	f := newShutdownRaceFixture(t, "bu-cancel-first", "inst-cancel-first")
	p := f.approveClick(t, "g-close", "r1")

	entered := make(chan struct{})
	f.drv.mu.Lock()
	f.drv.onExecute = func(ctx context.Context, _ ExecuteRequest, _ *syntheticTargetState) (ExecuteResult, bool, error) {
		close(entered)
		<-ctx.Done()
		// 故意返回非 context.Canceled 的驱动错误，复现旧实现误判为
		// failed/driver_execute_failed 的路径；宿主取消仍必须收敛为 interrupted。
		return ExecuteResult{}, true, errors.New("synthetic driver aborted by host cancellation")
	}
	f.drv.mu.Unlock()

	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	var rcp Receipt
	var execErr error
	go func() {
		defer close(done)
		rcp, execErr = f.eng.ExecuteApproved(ctx, ExecuteApprovedRequest{
			Caller: f.host, GoalID: "g-close", ProposalID: p.ProposalID,
		})
	}()
	<-entered
	cancel(ErrHostShutdown)
	<-done

	if rcp.Status != ReceiptInterrupted || rcp.EffectStatus != EffectUnknown || !rcp.NeedsReconcile || rcp.RollbackPromised {
		t.Fatalf("上下文先取消时回执必须为 interrupted/unknown/needs_reconcile：%+v", rcp)
	}
	if rcp.StopState != StopNone {
		t.Fatalf("宿主取消不得伪造用户停止状态：%+v", rcp)
	}
	if !errors.Is(execErr, ErrClosed) {
		t.Fatalf("宿主生命周期退出应返回 ErrClosed，实际 %v", execErr)
	}
	if f.drv.verifyCalls.Load() != 0 {
		t.Fatalf("取消路径不得自动核对：verify=%d", f.drv.verifyCalls.Load())
	}

	if err := f.eng.Close(); err != nil {
		t.Fatalf("Close after cancel: %v", err)
	}
	eng2, drv2 := f.reopen(t, "inst-after-cancel-first")
	defer eng2.Close()
	rec, err := eng2.GetReceiptByProposal(context.Background(), f.user, "g-close", p.ProposalID)
	if err != nil {
		t.Fatalf("GetReceiptByProposal after cancel-first close: %v", err)
	}
	if rec.Status != ReceiptInterrupted || rec.EffectStatus != EffectUnknown || !rec.NeedsReconcile {
		t.Fatalf("重启后回执必须保持 interrupted/unknown/needs_reconcile：%+v", rec)
	}
	if drv2.executeCalls.Load() != 0 || drv2.verifyCalls.Load() != 0 {
		t.Fatalf("重启不得自动重放或自动核对：exec=%d verify=%d", drv2.executeCalls.Load(), drv2.verifyCalls.Load())
	}
}

// TestHostClosePreservesConfirmedTerminalReceipts 验证关闭只收敛 running 回执：
// 已确认成功与已确认未生效失败都必须原样保留，不得被盲目改写成 interrupted。
func TestHostClosePreservesConfirmedTerminalReceipts(t *testing.T) {
	f := newShutdownRaceFixture(t, "bu-terminal", "inst-terminal")
	f.drv.mu.Lock()
	f.drv.onExecute = func(_ context.Context, req ExecuteRequest, _ *syntheticTargetState) (ExecuteResult, bool, error) {
		if req.GoalID == "g-ok" {
			return ExecuteResult{Applied: true}, true, nil
		}
		return ExecuteResult{NotApplied: true}, true, errors.New("synthetic driver rejected before side effect")
	}
	f.drv.mu.Unlock()

	ok := f.approveClick(t, "g-ok", "r1")
	okRcp, okErr := f.eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller: f.host, GoalID: "g-ok", ProposalID: ok.ProposalID,
	})
	if okErr != nil || okRcp.Status != ReceiptSucceeded || okRcp.EffectStatus != EffectConfirmed || okRcp.NeedsReconcile {
		t.Fatalf("已确认成功回执异常：err=%v %+v", okErr, okRcp)
	}

	fail := f.approveClick(t, "g-fail", "r1")
	failRcp, failErr := f.eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
		Caller: f.host, GoalID: "g-fail", ProposalID: fail.ProposalID,
	})
	if failErr == nil || failRcp.Status != ReceiptFailed || failRcp.EffectStatus != EffectNotApplied || failRcp.NeedsReconcile {
		t.Fatalf("已确认未生效失败回执异常：err=%v %+v", failErr, failRcp)
	}

	if err := f.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eng2, _ := f.reopen(t, "inst-after-terminal")
	defer eng2.Close()

	okAgain, err := eng2.GetReceiptByProposal(context.Background(), f.user, "g-ok", ok.ProposalID)
	if err != nil || okAgain.Status != ReceiptSucceeded || okAgain.EffectStatus != EffectConfirmed || okAgain.NeedsReconcile {
		t.Fatalf("关闭不得改写已确认成功回执：err=%v %+v", err, okAgain)
	}
	failAgain, err := eng2.GetReceiptByProposal(context.Background(), f.user, "g-fail", fail.ProposalID)
	if err != nil || failAgain.Status != ReceiptFailed || failAgain.EffectStatus != EffectNotApplied || failAgain.NeedsReconcile {
		t.Fatalf("关闭不得把已确认失败改写为 interrupted：err=%v %+v", err, failAgain)
	}
}
