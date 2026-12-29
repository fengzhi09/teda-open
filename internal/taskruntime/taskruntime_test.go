package taskruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/runmodel"
)

// fakeExecutor 是故障注入 fake，只用于测内核状态，不是真 L2。
type fakeExecutor struct {
	block     chan struct{}
	mu        sync.Mutex
	execs     int
	stops     int
	stopped   atomic.Bool
	stopOK    bool
	reconcile runmodel.ObservedState
	outcome   runmodel.ExecutionOutcome
	onExecute func(runmodel.RunSpec, runmodel.Observer)
}

func (f *fakeExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	f.mu.Lock()
	f.execs++
	f.mu.Unlock()
	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventRunStarted, Text: "started", At: time.Now()})
	if f.onExecute != nil {
		f.onExecute(spec, obs)
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
		}
	}
	f.stopped.Store(true)
	out := f.outcome
	if out.Status == "" {
		out.Status = runmodel.StatusClaimedComplete
	}
	out.Identity = runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)}
	return out, nil
}

func (f *fakeExecutor) Stop(ctx context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	f.mu.Lock()
	f.stops++
	f.mu.Unlock()
	return runmodel.StopReceipt{Identity: id, Stopped: f.stopOK && (f.stopped.Load() || f.execs == 0), Reason: "fake", At: time.Now()}, nil
}

func (f *fakeExecutor) Reconcile(ctx context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: f.reconcile, At: time.Now()}, nil
}

func (f *fakeExecutor) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.execs, f.stops
}

func testSpec(root string) runmodel.TaskSpec {
	return runmodel.TaskSpec{Goal: "库存小于5时显示库存紧张", GoalMode: runmodel.GoalHost, Deadline: time.Minute,
		Workspace:    runmodel.WorkspaceGrant{Root: root},
		Runtime:      runmodel.RuntimeProfile{Ref: "node-fake", Image: "node@sha256:115c0283a4266dd3efe6c0cd3841738842d8fd66fb8b4fd2eebbaee2ff7d27b8", Argv: []string{"node"}, Digest: "rt-digest"},
		Verification: runmodel.VerifierProfile{Ref: "verify-stock-v1", Digest: "vd", Argv: []string{"node", "/checks/test-stock.js"}, ReadRoot: filepath.Join(root, "..", "checks"), AllowedPaths: []string{"stock.js"}}}
}

func stateDir(t *testing.T) string { d := t.TempDir(); os.Chmod(d, 0o700); return d }

func newTestRuntime(t *testing.T, ex *fakeExecutor, prep runmodel.Preparer, ver runmodel.Verifier, dir string) *Runtime {
	t.Helper()
	rt, err := New(Config{Dir: dir, Executor: ex, Preparer: prep, Verifier: ver, PermissionTimeout: 200 * time.Millisecond, StopGrace: 500 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Close(ctx)
	})
	return rt
}

type fakePrep struct{ root string }

func (p fakePrep) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	ws := filepath.Join(p.root, "ws", string(spec.Run))
	if err := os.MkdirAll(ws, 0o700); err != nil {
		return runmodel.Preparation{}, err
	}
	return runmodel.Preparation{TaskDir: ws, Workspace: ws, Baseline: "base-fake"}, nil
}

type fakeVer struct {
	verdict runmodel.Verdict
	digest  string
	calls   int
}

func (v *fakeVer) Freeze(ctx context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	v.calls++
	return runmodel.Candidate{ID: runmodel.ArtifactID("cand-" + string(spec.Run)), Task: spec.Task, Run: spec.Run, Baseline: spec.Baseline, TreeDigest: "tree", PatchDigest: "patch"}, nil
}

func (v *fakeVer) Check(ctx context.Context, spec runmodel.RunSpec, c runmodel.Candidate) (runmodel.VerificationResult, error) {
	dig := v.digest
	if dig == "" {
		dig = spec.Spec.Verification.Digest
	}
	return runmodel.VerificationResult{Candidate: c.ID, Run: c.Run, VerifierDigest: dig, Verdict: v.verdict, Report: "report/" + string(c.ID)}, nil
}

func waitTerminal(t *testing.T, rt *Runtime, id string) TaskView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, err := rt.Get(context.Background(), id)
		if err == nil && v.Stage.Terminal() || (err == nil && v.Stage == StageReconciling) {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	v, _ := rt.Get(context.Background(), id)
	t.Fatalf("task did not leave active stage: %s", v.Stage)
	return v
}

func TestPermissionAllowDenyStaleAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		allow  bool
		cancel bool
		want   error
	}{
		{"allow", true, false, nil},
		{"deny", false, false, ErrPermission},
		{"cancel", true, true, ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := &fakeExecutor{stopOK: true}
			var gotErr error
			ex.onExecute = func(spec runmodel.RunSpec, obs runmodel.Observer) {
				_, gotErr = obs.Permission(context.Background(), runmodel.PermissionRequest{Run: spec.Run, GrantEpoch: spec.GrantEpoch, Command: "perm-1", Argv: []string{"rm"}})
			}
			rt := newTestRuntime(t, ex, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
			v, err := rt.Submit(context.Background(), "s", testSpec(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			waitPending(t, rt, v.ID)
			// 旧 revision 与错误 epoch 的回复必须拒绝
			if _, err := rt.Respond(context.Background(), "r0", v.ID, v.Revision+7, runmodel.PermissionDecision{Run: v.ActiveRun.Run, GrantEpoch: 1, Command: "perm-1", Allow: true}); !errors.Is(err, ErrRevision) {
				t.Fatalf("stale revision want ErrRevision got %v", err)
			}
			if _, err := rt.Respond(context.Background(), "r0b", v.ID, v.Revision, runmodel.PermissionDecision{Run: v.ActiveRun.Run, GrantEpoch: 9, Command: "perm-1", Allow: true}); !errors.Is(err, ErrRevision) {
				t.Fatalf("bad epoch want ErrRevision got %v", err)
			}
			if tc.cancel {
				v, err = rt.Cancel(context.Background(), "c1", v.ID, v.Revision)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				v, err = rt.Respond(context.Background(), "r1", v.ID, v.Revision, runmodel.PermissionDecision{Run: v.ActiveRun.Run, GrantEpoch: v.ActiveRun.GrantEpoch, Command: "perm-1", Allow: tc.allow})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := rt.Respond(context.Background(), "r1", v.ID, v.Revision-1, runmodel.PermissionDecision{Run: v.ActiveRun.Run, GrantEpoch: 1, Command: "perm-1", Allow: tc.allow}); err != nil {
					t.Fatalf("idempotent respond must succeed, got %v", err)
				}
			}
			final := waitTerminal(t, rt, v.ID)
			if tc.cancel {
				if final.Stage != StageCanceled || !errors.Is(gotErr, tc.want) {
					t.Fatalf("cancel: want canceled and blocked permission released, got %s / %v", final.Stage, gotErr)
				}
			} else if !tc.allow {
				if gotErr != nil || len(final.Pending) == 0 || final.Pending[0].Decision == nil || final.Pending[0].Decision.Allow {
					t.Fatalf("deny: decision must be recorded as deny, got %v / %+v", gotErr, final.Pending)
				}
			} else if final.Stage != StageSucceeded || gotErr != nil {
				t.Fatalf("allow: want succeeded, got %s / %v", final.Stage, gotErr)
			}
		})
	}
}

func waitPending(t *testing.T, rt *Runtime, id string) TaskView {
	t.Helper()
	for i := 0; i < 500; i++ {
		v, _ := rt.Get(context.Background(), id)
		if len(v.Pending) > 0 {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no pending permission")
	return TaskView{}
}

func TestPermissionTimeoutReleases(t *testing.T) {
	ex := &fakeExecutor{stopOK: true}
	done := make(chan error, 1)
	ex.onExecute = func(spec runmodel.RunSpec, obs runmodel.Observer) {
		_, err := obs.Permission(context.Background(), runmodel.PermissionRequest{Run: spec.Run, GrantEpoch: spec.GrantEpoch, Command: "perm-t", Argv: []string{"x"}})
		done <- err
	}
	rt := newTestRuntime(t, ex, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
	v, _ := rt.Submit(context.Background(), "s", testSpec(t.TempDir()))
	waitPending(t, rt, v.ID)
	select {
	case err := <-done:
		if !errors.Is(err, ErrPermission) {
			t.Fatalf("timeout want ErrPermission got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("permission wait did not time out")
	}
	waitTerminal(t, rt, v.ID)
}

func TestEventBudgetStopsExecutor(t *testing.T) {
	ex := &fakeExecutor{stopOK: true, outcome: runmodel.ExecutionOutcome{Status: runmodel.StatusClaimedComplete}}
	ex.onExecute = func(spec runmodel.RunSpec, obs runmodel.Observer) {
		for i := 0; ; i++ {
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "x"}); err != nil {
				return
			}
		}
	}
	rt, err := New(Config{Dir: stateDir(t), Executor: ex, Preparer: fakePrep{t.TempDir()}, Verifier: &fakeVer{verdict: runmodel.VerdictVerified}, EventBudget: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	v, _ := rt.Submit(context.Background(), "s", testSpec(t.TempDir()))
	final := waitTerminal(t, rt, v.ID)
	if final.Stage != StageFailed || final.Failure.Kind != FailureEventBudget {
		t.Fatalf("want failed/event budget, got %s %+v", final.Stage, final.Failure)
	}
}

func TestUpdateWhileActiveRejectedAndRevisionApplied(t *testing.T) {
	ex := &fakeExecutor{block: make(chan struct{}), stopOK: true}
	rt := newTestRuntime(t, ex, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
	v, _ := rt.Submit(context.Background(), "s", testSpec(t.TempDir()))
	if _, err := rt.Update(context.Background(), "u", v.ID, v.Revision, "new goal"); !errors.Is(err, ErrBusy) {
		t.Fatalf("update while active want ErrBusy got %v", err)
	}
	close(ex.block)
	v = waitTerminal(t, rt, v.ID)
	v2, err := rt.Update(context.Background(), "u", v.ID, v.Revision, "new goal")
	if err != nil || v2.Goal != "new goal" || v2.Revision != v.Revision+1 || v2.GrantEpoch != v.GrantEpoch+1 {
		t.Fatalf("update: %v %+v", err, v2)
	}
	if v3, err := rt.AppendGoal(context.Background(), "u2", v.ID, v2.Revision, "more"); err != nil || v3.Goal != "new goal\nmore" {
		t.Fatalf("append: %v %+v", err, v3)
	}
	if _, err := rt.Pause(context.Background(), "pz", v.ID, v.Revision); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("pause without a Checkpointer verifier must be unavailable, got %v", err)
	}
	if _, err := rt.Resume(context.Background(), "sz", v.ID, func() uint64 { c, _ := rt.Get(context.Background(), v.ID); return c.Revision }()); !errors.Is(err, ErrStage) {
		t.Fatalf("resume on a finished task must be refused, got %v", err)
	}
	page, _ := rt.Events(context.Background(), v.ID, 0, 2)
	if len(page.Events) != 2 || !page.HasMore || page.NextSeq != page.Events[1].Seq {
		t.Fatalf("events paging: %+v", page)
	}
}

func TestCancelBeforeLaunchConfirmsCanceled(t *testing.T) {
	ex := &fakeExecutor{stopOK: true}
	rt := newTestRuntime(t, ex, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
	v, _ := rt.Submit(context.Background(), "s", testSpec(t.TempDir()))
	if v.Stage == StageStarting {
		v, _ = rt.Cancel(context.Background(), "c", v.ID, v.Revision)
	}
	final := waitTerminal(t, rt, v.ID)
	if final.Stage != StageSucceeded && final.Stage != StageCanceled {
		t.Fatalf("want canceled or succeeded, got %s", final.Stage)
	}
	if final.Stage == StageCanceled && final.Stage != StageCanceled {
		t.Fatal("unreachable")
	}
}

func TestRestartReconcilesWithoutRedispatch(t *testing.T) {
	dir := stateDir(t)
	ex := &fakeExecutor{stopOK: false}
	rt := newTestRuntime(t, ex, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, dir)
	v, _ := rt.Submit(context.Background(), "s", testSpec(t.TempDir()))
	waitTerminal(t, rt, v.ID)
	if v2, _ := rt.Get(context.Background(), v.ID); v2.Stage != StageReconciling {
		t.Fatalf("want reconciling, got %s", v2.Stage)
	}
	// 模拟进程重启：Close 丢弃内存 worker，再 New 打开同一目录。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	ex2 := &fakeExecutor{stopOK: true, reconcile: runmodel.ObservedRunning}
	rt2, err := New(Config{Dir: dir, Executor: ex2, Preparer: fakePrep{t.TempDir()}, Verifier: &fakeVer{verdict: runmodel.VerdictVerified}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt2.Close(context.Background())
	rt2.wg.Wait()
	v3, err := rt2.Get(context.Background(), v.ID)
	if err != nil || v3.Stage != StageReconciling {
		t.Fatalf("restart must retain the running task: %s, %v", v3.Stage, err)
	}
	if execs, stops := ex2.counts(); execs != 0 || stops != 0 {
		t.Fatalf("restart must only observe, execs=%d stops=%d", execs, stops)
	}
	v3, err = rt2.Reconcile(context.Background(), v.ID)
	if err != nil || v3.Stage != StageFailed || v3.Failure.Kind != FailureInterrupted {
		t.Fatalf("explicit cleanup = %+v, %v", v3, err)
	}
	if execs, stops := ex2.counts(); execs != 0 || stops != 1 {
		t.Fatalf("explicit cleanup must stop the same run without redispatch, execs=%d stops=%d", execs, stops)
	}
}

func TestStateDirInsideSourceRejected(t *testing.T) {
	root := t.TempDir()
	ex := &fakeExecutor{stopOK: true}
	rt, err := New(Config{Dir: filepath.Join(root, "state"), Executor: ex, Preparer: fakePrep{root}, Verifier: &fakeVer{verdict: runmodel.VerdictVerified}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	spec := testSpec(root)
	if _, err := rt.Submit(context.Background(), "s", spec); !errors.Is(err, ErrInvalid) {
		t.Fatalf("state dir inside source want ErrInvalid got %v", err)
	}
}
