package taskruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	"teda/internal/runmodel"
)

type fakeCkpt struct {
	fakeVer
	ckptCalls int
}

func (f *fakeCkpt) Checkpoint(ctx context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	f.ckptCalls++
	return runmodel.Checkpoint{ID: "ckpt-0123456789abcdef0123456789abcdef", Task: spec.Task, Run: spec.Run, Baseline: spec.Baseline, TreeDigest: "tree-" + string(spec.Run)}, nil
}

type recPrep struct {
	fakePrep
	seen map[runmodel.RunID]runmodel.ArtifactID
}

func (p *recPrep) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	p.seen[spec.Run] = spec.Checkpoint.ID
	return p.fakePrep.Prepare(ctx, spec)
}

func waitStage(t *testing.T, rt *Runtime, id string, want Stage) TaskView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, _ := rt.Get(context.Background(), id)
		if v.Stage == want {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	v, _ := rt.Get(context.Background(), id)
	t.Fatalf("stage %s not reached, got %s (%+v)", want, v.Stage, v.Failure)
	return v
}

// TestCancelPausedDiscardsCheckpoint 验证暂停后取消直接终止且不再派发。
func TestCancelPausedDiscardsCheckpoint(t *testing.T) {
	ex := &fakeExecutor{block: make(chan struct{}), stopOK: true}
	ver := &fakeCkpt{fakeVer: fakeVer{verdict: runmodel.VerdictVerified}}
	rt := newTestRuntime(t, ex, fakePrep{root: t.TempDir()}, ver, stateDir(t))
	v, _ := rt.Submit(context.Background(), "c1", testSpec(t.TempDir()))
	pv, err := rt.Pause(context.Background(), "p1", v.ID, v.Revision)
	if err != nil {
		t.Fatal(err)
	}
	close(ex.block)
	paused := waitStage(t, rt, v.ID, StagePaused)
	cv, err := rt.Cancel(context.Background(), "c2", v.ID, paused.Revision)
	if err != nil || cv.Stage != StageCanceled || cv.Checkpoint != nil {
		t.Fatalf("cancel paused: %v %+v", err, cv)
	}
	if _, err := rt.Resume(context.Background(), "s1", v.ID, cv.Revision); !errors.Is(err, ErrStage) {
		t.Fatalf("resume after cancel: %v", err)
	}
	_ = pv
}
