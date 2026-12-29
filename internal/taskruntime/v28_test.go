package taskruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"teda/internal/runmodel"
)

// v28Prep 把第一次 Prepare 停在门上直到测试放行，且不理会 ctx：模拟一次阻塞后才返回的 Prepare。
// 之后每次调用立即成功，供 Retry / Resume 的新 run 使用。
type v28Prep struct {
	fakePrep
	entered chan struct{}
	release chan struct{}
	err     error
	calls   atomic.Int32
}

func (p *v28Prep) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	if p.calls.Add(1) > 1 {
		return p.fakePrep.Prepare(ctx, spec)
	}
	p.entered <- struct{}{}
	<-p.release
	if p.err != nil {
		return runmodel.Preparation{}, p.err
	}
	return p.fakePrep.Prepare(ctx, spec)
}

type v28Ver struct {
	fakeVer
	ckpts atomic.Int32
}

func (v *v28Ver) Checkpoint(ctx context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	v.ckpts.Add(1)
	return runmodel.Checkpoint{ID: "ckpt-0123456789abcdef0123456789abcdef", Task: spec.Task, Run: spec.Run, Baseline: spec.Baseline, TreeDigest: "tree"}, nil
}

// submitBlockedInPrepare 提交任务并等到 Prepare 确实阻塞，之后由测试提交 Cancel / Pause 再放行 Prepare。
func submitBlockedInPrepare(t *testing.T, prepErr error) (*Runtime, *fakeExecutor, *v28Prep, *v28Ver, TaskView) {
	t.Helper()
	ex := &fakeExecutor{stopOK: true}
	prep := &v28Prep{fakePrep: fakePrep{root: t.TempDir()}, entered: make(chan struct{}, 1), release: make(chan struct{}), err: prepErr}
	ver := &v28Ver{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}}
	rt := newTestRuntime(t, ex, prep, ver, stateDir(t))
	v, err := rt.Submit(context.Background(), "s1", testSpec(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	<-prep.entered
	return rt, ex, prep, ver, v
}

func requireNoRun(t *testing.T, ex *fakeExecutor, ver *v28Ver) {
	t.Helper()
	if execs, _ := ex.counts(); execs != 0 {
		t.Fatalf("executor must never start, got %d executions", execs)
	}
	if n := ver.ckpts.Load(); n != 0 {
		t.Fatalf("an unprepared work copy must not be checkpointed, got %d checkpoints", n)
	}
}

// TestV28CancelDuringPrepareThenErrorEndsCanceled：取消先于失败的 Prepare 结果持久化，终态是 canceled 而不是 failed，
// 不带 Prepare 失败结论，执行器未启动，也没有检查点。
func TestV28CancelDuringPrepareThenErrorEndsCanceled(t *testing.T) {
	rt, ex, prep, ver, v := submitBlockedInPrepare(t, errors.New("copy: disk full"))
	ctx := context.Background()
	cur, _ := rt.Get(ctx, v.ID)
	cv, err := rt.Cancel(ctx, "c1", v.ID, cur.Revision)
	if err != nil || cv.Stage != StageCancelRequested {
		t.Fatalf("cancel must be accepted while prepare is blocked: %v %s", err, cv.Stage)
	}
	close(prep.release)
	done := waitStage(t, rt, v.ID, StageCanceled)
	if done.Failure != nil {
		t.Fatalf("canceled task must not carry the prepare failure: %+v", done.Failure)
	}
	requireNoRun(t, ex, ver)
	if again, _ := rt.Get(ctx, v.ID); again.Revision != cv.Revision {
		t.Fatalf("late prepare result must not rewrite the task after cancel: revision %d, want %d", again.Revision, cv.Revision)
	}
}

// TestV28CancelDuringPrepareThenLateSuccessEndsCanceled：晚到的成功 Prepare 结果同样不能推进已取消的任务。
func TestV28CancelDuringPrepareThenLateSuccessEndsCanceled(t *testing.T) {
	rt, ex, prep, ver, v := submitBlockedInPrepare(t, nil)
	ctx := context.Background()
	cur, _ := rt.Get(ctx, v.ID)
	if _, err := rt.Cancel(ctx, "c1", v.ID, cur.Revision); err != nil {
		t.Fatal(err)
	}
	close(prep.release)
	done := waitStage(t, rt, v.ID, StageCanceled)
	if done.Failure != nil || done.ActiveRun != nil {
		t.Fatalf("late success must end canceled without an active run: %+v", done)
	}
	requireNoRun(t, ex, ver)
}
