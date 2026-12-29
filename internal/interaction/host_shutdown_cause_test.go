package interaction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// TestCallerCancelIsNotHostShutdown 固定反例：普通调用方取消上下文不等于宿主关闭。
// 引擎仍在运行时，回执必须按明确的驱动执行失败契约处理，不得写 host_shutdown、
// 不得返回 ErrClosed，且引擎仍可查询。
func TestCallerCancelIsNotHostShutdown(t *testing.T) {
	f := newShutdownRaceFixture(t, "bu-caller-cancel", "inst-caller-cancel")
	p := f.approveClick(t, "g-close", "r1")

	entered := make(chan struct{})
	f.drv.mu.Lock()
	f.drv.onExecute = func(ctx context.Context, _ ExecuteRequest, _ *syntheticTargetState) (ExecuteResult, bool, error) {
		close(entered)
		<-ctx.Done()
		return ExecuteResult{NotApplied: true}, true, ctx.Err()
	}
	f.drv.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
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
	cancel()
	<-done

	if errors.Is(execErr, ErrClosed) {
		t.Fatalf("普通调用方取消不得返回 ErrClosed：%v", execErr)
	}
	if rcp.Status != ReceiptFailed || rcp.ErrorCode != "driver_execute_failed" {
		t.Fatalf("普通调用方取消应按驱动执行失败处理：status=%s errCode=%s", rcp.Status, rcp.ErrorCode)
	}
	if rcp.ErrorCode == hostShutdownInterruptSpec.errorCode {
		t.Fatalf("普通调用方取消被误标为宿主关闭：errCode=%s", rcp.ErrorCode)
	}
	if rcp.EffectStatus != EffectNotApplied || rcp.NeedsReconcile {
		t.Fatalf("驱动已确认未生效时失败回执异常：effect=%s needsReconcile=%t", rcp.EffectStatus, rcp.NeedsReconcile)
	}
	if f.eng.closing.Load() {
		t.Fatalf("引擎未关闭却处于 closing 状态")
	}
	requireNoHostShutdownAudit(t, f.root)

	rec, err := f.eng.GetReceiptByProposal(context.Background(), f.user, "g-close", p.ProposalID)
	if err != nil {
		t.Fatalf("引擎仍应可查询：%v", err)
	}
	if rec.Status != ReceiptFailed || rec.ErrorCode != "driver_execute_failed" {
		t.Fatalf("持久回执应保持执行失败语义：status=%s errCode=%s", rec.Status, rec.ErrorCode)
	}
	if rec.ErrorCode == hostShutdownInterruptSpec.errorCode {
		t.Fatalf("持久回执被误标为宿主关闭：errCode=%s", rec.ErrorCode)
	}
}

// TestDriverInternalCancelIsExecuteFailure 固定反例：驱动在宿主上下文仍有效时自行返回
// context.Canceled（含包装错误），只代表驱动执行失败，不得被误判为宿主退出。
func TestDriverInternalCancelIsExecuteFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "raw", err: context.Canceled},
		{name: "wrapped", err: fmt.Errorf("driver internal abort: %w", context.Canceled)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newShutdownRaceFixture(t, "bu-driver-cancel", "inst-driver-cancel-"+tc.name)
			p := f.approveClick(t, "g-close", "r1")

			f.drv.mu.Lock()
			f.drv.onExecute = func(_ context.Context, _ ExecuteRequest, _ *syntheticTargetState) (ExecuteResult, bool, error) {
				return ExecuteResult{}, true, tc.err
			}
			f.drv.mu.Unlock()

			rcp, execErr := f.eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
				Caller: f.host, GoalID: "g-close", ProposalID: p.ProposalID,
			})
			if errors.Is(execErr, ErrClosed) {
				t.Fatalf("驱动内部取消不得返回 ErrClosed：%v", execErr)
			}
			if rcp.Status != ReceiptFailed || rcp.ErrorCode != "driver_execute_failed" {
				t.Fatalf("驱动内部取消应按驱动执行失败处理：status=%s errCode=%s", rcp.Status, rcp.ErrorCode)
			}
			if rcp.ErrorCode == hostShutdownInterruptSpec.errorCode {
				t.Fatalf("驱动内部取消被误判为宿主关闭：errCode=%s", rcp.ErrorCode)
			}
			if rcp.EffectStatus != EffectUnknown || !rcp.NeedsReconcile {
				t.Fatalf("驱动未确认未生效时结果必须未知待核对：effect=%s needsReconcile=%t", rcp.EffectStatus, rcp.NeedsReconcile)
			}
			if f.eng.closing.Load() {
				t.Fatalf("引擎未关闭却处于 closing 状态")
			}
			requireNoHostShutdownAudit(t, f.root)

			rec, err := f.eng.GetReceiptByProposal(context.Background(), f.user, "g-close", p.ProposalID)
			if err != nil {
				t.Fatalf("引擎仍应可查询：%v", err)
			}
			if rec.Status != ReceiptFailed || rec.ErrorCode != "driver_execute_failed" {
				t.Fatalf("持久回执应保持执行失败语义：status=%s errCode=%s", rec.Status, rec.ErrorCode)
			}
		})
	}
}

// TestHostCloseDuringVerifyInterruptsReceipt 固定复现：只读核验期间宿主关闭，
// 内存不得报告尚未持久化的成功，必须与落盘一致收敛为 interrupted + unknown + needs_reconcile。
func TestHostCloseDuringVerifyInterruptsReceipt(t *testing.T) {
	f := newShutdownRaceFixture(t, "bu-verify-close", "inst-verify-close")
	p := f.approveClick(t, "g-close", "r1")

	verifyEntered := make(chan struct{})
	releaseVerify := make(chan struct{})
	f.drv.mu.Lock()
	f.drv.onExecute = func(_ context.Context, _ ExecuteRequest, _ *syntheticTargetState) (ExecuteResult, bool, error) {
		return ExecuteResult{Applied: true, DriverReceiptID: "drv-verify-1"}, true, nil
	}
	f.drv.onVerify = func(_ context.Context, _ VerifyRequest, _ *syntheticTargetState) (VerifyResult, bool, error) {
		close(verifyEntered)
		<-releaseVerify
		return VerifyResult{Verified: true, Summary: "核验通过"}, true, nil
	}
	f.drv.mu.Unlock()

	done := make(chan struct{})
	var rcp Receipt
	var execErr error
	go func() {
		defer close(done)
		rcp, execErr = f.eng.ExecuteApproved(context.Background(), ExecuteApprovedRequest{
			Caller: f.host, GoalID: "g-close", ProposalID: p.ProposalID,
		})
	}()
	<-verifyEntered
	if err := f.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(releaseVerify)
	<-done

	if !errors.Is(execErr, ErrClosed) {
		t.Fatalf("核验期间宿主关闭应返回 ErrClosed：%v", execErr)
	}
	if rcp.Status != ReceiptInterrupted || rcp.EffectStatus != EffectUnknown || !rcp.NeedsReconcile {
		t.Fatalf("核验期间宿主关闭的内存回执必须为 interrupted/unknown/needs_reconcile：%+v", rcp)
	}
	if rcp.Status == ReceiptSucceeded {
		t.Fatalf("内存不得报告未持久化的成功：%+v", rcp)
	}
	if rcp.ErrorCode != hostShutdownInterruptSpec.errorCode {
		t.Fatalf("错误码应为宿主关闭：%s", rcp.ErrorCode)
	}
	rec, colStatus := readShutdownRawReceipt(t, f.root, p.ProposalID)
	if rec.Status != ReceiptInterrupted || colStatus != string(ReceiptInterrupted) {
		t.Fatalf("落盘回执必须为 interrupted：receipt=%s col=%s", rec.Status, colStatus)
	}
	if rec.Status != rcp.Status || rec.EffectStatus != rcp.EffectStatus || rec.NeedsReconcile != rcp.NeedsReconcile {
		t.Fatalf("内存与落盘终态不一致：内存=%s/%s/%t 落盘=%s/%s/%t",
			rcp.Status, rcp.EffectStatus, rcp.NeedsReconcile, rec.Status, rec.EffectStatus, rec.NeedsReconcile)
	}
}

// TestHostCancelCauseDuringVerifyInterruptsReceipt 固定复现：宿主先以 ErrHostShutdown
// 取消上下文、Engine.Close 尚未调用的窗口里核验返回，仍必须收敛为 interrupted，
// 不得报告未持久化的成功，也不得依赖调用顺序猜测宿主退出。
func TestHostCancelCauseDuringVerifyInterruptsReceipt(t *testing.T) {
	f := newShutdownRaceFixture(t, "bu-verify-cancel", "inst-verify-cancel")
	p := f.approveClick(t, "g-close", "r1")

	verifyEntered := make(chan struct{})
	releaseVerify := make(chan struct{})
	f.drv.mu.Lock()
	f.drv.onExecute = func(_ context.Context, _ ExecuteRequest, _ *syntheticTargetState) (ExecuteResult, bool, error) {
		return ExecuteResult{Applied: true, DriverReceiptID: "drv-verify-2"}, true, nil
	}
	f.drv.onVerify = func(_ context.Context, _ VerifyRequest, _ *syntheticTargetState) (VerifyResult, bool, error) {
		close(verifyEntered)
		<-releaseVerify
		return VerifyResult{Verified: true, Summary: "核验通过"}, true, nil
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
	<-verifyEntered
	cancel(ErrHostShutdown)
	close(releaseVerify)
	<-done

	if !errors.Is(execErr, ErrClosed) {
		t.Fatalf("宿主取消原因先于关闭时应返回 ErrClosed：%v", execErr)
	}
	if rcp.Status != ReceiptInterrupted || rcp.EffectStatus != EffectUnknown || !rcp.NeedsReconcile {
		t.Fatalf("宿主取消原因先于关闭时回执必须为 interrupted/unknown/needs_reconcile：%+v", rcp)
	}
	if rcp.Status == ReceiptSucceeded {
		t.Fatalf("内存不得报告未持久化的成功：%+v", rcp)
	}
	rec, colStatus := readShutdownRawReceipt(t, f.root, p.ProposalID)
	if rec.Status != ReceiptInterrupted || colStatus != string(ReceiptInterrupted) {
		t.Fatalf("落盘回执必须为 interrupted：receipt=%s col=%s", rec.Status, colStatus)
	}
	if rec.Status != rcp.Status {
		t.Fatalf("内存与落盘终态不一致：内存=%s 落盘=%s", rcp.Status, rec.Status)
	}
}

func requireNoHostShutdownAudit(t *testing.T, root string) {
	t.Helper()
	for _, kind := range shutdownAuditKinds(t, root) {
		if kind == hostShutdownInterruptSpec.auditKind {
			t.Fatalf("宿主未关闭却写入宿主关闭审计事件：kind=%s", kind)
		}
	}
}

func shutdownAuditKinds(t *testing.T, root string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, "interaction.db"))
	if err != nil {
		t.Fatalf("open audit db: %v", err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT event_json FROM audit_events ORDER BY created_at")
	if err != nil {
		t.Fatalf("query audit events: %v", err)
	}
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan audit event: %v", err)
		}
		var ev struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			t.Fatalf("unmarshal audit event: %v", err)
		}
		kinds = append(kinds, ev.Kind)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit events: %v", err)
	}
	return kinds
}

func readShutdownRawReceipt(t *testing.T, root, proposalID string) (Receipt, string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, "interaction.db"))
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer db.Close()
	var raw string
	var colStatus string
	row := db.QueryRow("SELECT receipt_json, status FROM receipts WHERE proposal_id = ?", proposalID)
	if err := row.Scan(&raw, &colStatus); err != nil {
		t.Fatalf("scan raw receipt: %v", err)
	}
	var r Receipt
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("unmarshal raw receipt: %v", err)
	}
	return r, colStatus
}
