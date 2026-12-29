package taskruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/runmodel"
)

// gateVer 把 Freeze / Check 停在关键时点。它像真实 Verifier 一样尊重 ctx：取消到达即记录并放行。
type gateVer struct {
	fakeVer
	freezeIn, checkIn chan struct{}
	freezeGo, checkGo chan struct{}
	checkCtxErr       atomic.Value
	ckptCalls         int32
}

func (g *gateVer) Freeze(ctx context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	if g.freezeIn != nil {
		g.freezeIn <- struct{}{}
		select {
		case <-g.freezeGo:
		case <-ctx.Done():
		}
	}
	return g.fakeVer.Freeze(ctx, spec)
}

func (g *gateVer) Check(ctx context.Context, spec runmodel.RunSpec, c runmodel.Candidate) (runmodel.VerificationResult, error) {
	g.checkIn <- struct{}{}
	select {
	case <-g.checkGo:
	case <-ctx.Done():
		g.checkCtxErr.Store(ctx.Err())
	}
	return g.fakeVer.Check(ctx, spec, c)
}

func (g *gateVer) Checkpoint(ctx context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	atomic.AddInt32(&g.ckptCalls, 1)
	return runmodel.Checkpoint{ID: "ckpt-0123456789abcdef0123456789abcdef", Task: spec.Task, Run: spec.Run, Baseline: spec.Baseline, TreeDigest: "tree-" + string(spec.Run)}, nil
}

func newGateVer(gateFreeze bool) *gateVer {
	g := &gateVer{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}, checkIn: make(chan struct{}, 1), checkGo: make(chan struct{})}
	if gateFreeze {
		g.freezeIn, g.freezeGo = make(chan struct{}, 1), make(chan struct{})
	}
	return g
}

// TestC22CancelDuringFreezeCancelsFreezeAndEndsCanceled：Freeze 阻塞期间提交的 Cancel 让 Freeze 收到取消，
// 任务归 canceled，候选与成功结论都不落地。
func TestC22CancelDuringFreezeCancelsFreezeAndEndsCanceled(t *testing.T) {
	ver := newGateVer(true)
	rt := newTestRuntime(t, &fakeExecutor{stopOK: true}, fakePrep{root: t.TempDir()}, ver, stateDir(t))
	ctx := context.Background()
	v, err := rt.Submit(ctx, "s1", testSpec(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ver.freezeIn:
	case <-time.After(3 * time.Second):
		t.Fatal("freeze not entered")
	}
	cv, err := rt.Cancel(ctx, "c1", v.ID, v.Revision)
	if err != nil || cv.Stage != StageCancelRequested || cv.GrantEpoch != v.GrantEpoch+1 {
		t.Fatalf("cancel during freeze: %v %+v", err, cv)
	}
	end := waitStage(t, rt, v.ID, StageCanceled)
	if end.Failure != nil || end.ActiveRun != nil || end.Candidate != nil || end.Verification != nil {
		t.Fatalf("cancel must win over late freeze result: %+v", end)
	}
	if ver.checkIn != nil && len(ver.checkIn) != 0 {
		t.Fatal("Check must not run after cancel")
	}
	if _, err := rt.Reconcile(ctx, v.ID); !errors.Is(err, ErrStage) {
		t.Fatalf("canceled task must not be reconcilable, got %v", err)
	}
}

// TestC22CancelDuringCheckCancelsCheckAndEndsCanceled：Check 阻塞期间提交的 Cancel 必须让 Check 的 ctx 收到取消，
// 任务归 canceled，迟到的 verified 不落地。
func TestC22CancelDuringCheckCancelsCheckAndEndsCanceled(t *testing.T) {
	ver := newGateVer(false)
	rt := newTestRuntime(t, &fakeExecutor{stopOK: true}, fakePrep{root: t.TempDir()}, ver, stateDir(t))
	ctx := context.Background()
	v, err := rt.Submit(ctx, "s1", testSpec(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ver.checkIn:
	case <-time.After(3 * time.Second):
		t.Fatal("check not entered")
	}
	cv, err := rt.Cancel(ctx, "c1", v.ID, v.Revision)
	if err != nil || cv.Stage != StageCancelRequested {
		t.Fatalf("cancel during check: %v %+v", err, cv)
	}
	end := waitStage(t, rt, v.ID, StageCanceled)
	if end.Failure != nil || end.ActiveRun != nil || end.Verification != nil {
		t.Fatalf("cancel must win over late verified result: %+v", end)
	}
	if ver.checkCtxErr.Load() == nil {
		t.Fatal("Check ctx must receive cancellation after Cancel")
	}
	if _, err := rt.Respond(ctx, "a9", v.ID, end.Revision, runmodel.PermissionDecision{Run: v.ActiveRun.Run, GrantEpoch: v.GrantEpoch, Command: "perm-x", Allow: true}); !errors.Is(err, ErrStage) {
		t.Fatalf("stale executor decision must be refused, got %v", err)
	}
}

// TestC22SucceededThenCancelIsRefused：成功已提交后 Cancel 返回 ErrStage，状态、revision、epoch 都不变；Close 幂等。
func TestC22SucceededThenCancelIsRefused(t *testing.T) {
	rt := newTestRuntime(t, &fakeExecutor{stopOK: true}, fakePrep{root: t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
	ctx := context.Background()
	v, err := rt.Submit(ctx, "s1", testSpec(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	done := waitStage(t, rt, v.ID, StageSucceeded)
	if _, err := rt.Cancel(ctx, "c1", v.ID, done.Revision); !errors.Is(err, ErrStage) {
		t.Fatalf("cancel after success must be refused with ErrStage, got %v", err)
	}
	after, err := rt.Get(ctx, v.ID)
	if err != nil || after.Stage != StageSucceeded || after.Revision != done.Revision || after.GrantEpoch != done.GrantEpoch {
		t.Fatalf("refused cancel must not mutate: %v %+v", err, after)
	}
	if _, err := rt.Cancel(ctx, "c2", v.ID, done.Revision); !errors.Is(err, ErrStage) {
		t.Fatalf("second cancel with new id must also be refused, got %v", err)
	}
	cc, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := rt.Close(cc); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(cc); err != nil {
		t.Fatalf("close must be idempotent: %v", err)
	}
}
