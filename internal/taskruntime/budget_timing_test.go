package taskruntime

import (
	"context"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

// TestBudgetTimingRealWallClockAndConcurrentPolling 使用真实系统时钟并发读写验证无策略长任务的实时计时更新与竞态安全。
func TestBudgetTimingRealWallClockAndConcurrentPolling(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	emitTickerDone := make(chan struct{})

	ex := &fakeExecutor{
		stopOK: true,
		block:  release,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			started <- struct{}{}
			go func() {
				defer close(emitTickerDone)
				tk := time.NewTicker(35 * time.Millisecond)
				defer tk.Stop()
				for i := 0; i < 3; i++ {
					select {
					case <-release:
						return
					case <-tk.C:
						_ = obs.Emit(runmodel.ProgressEvent{
							Run: spec.Run, Kind: runmodel.EventCommandStarted, Text: "tick", At: time.Now(),
						})
						_ = obs.Emit(runmodel.ProgressEvent{
							Run: spec.Run, Kind: runmodel.EventCommandFinished, ExitCode: 0, Text: "tick-done", At: time.Now(),
						})
					}
				}
			}()
		},
	}

	rt := newUsageTestRuntime(t, ex, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t), time.Now)
	v, err := rt.Submit(ctx, "realtime-nopol-1", budgetSpecWithModel(t.TempDir(), nil))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	waitStage(t, rt, v.ID, StageRunning)

	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		sawCall     bool
		sawProgress bool
		maxCall     time.Duration
		firstProgAt time.Time
		lastProgAt  time.Time
		stopPoll    = make(chan struct{})
	)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stopPoll:
					return
				default:
				}
				bv, err := rt.Budget(ctx, v.ID)
				if err != nil {
					t.Errorf("worker %d Budget err: %v", id, err)
					return
				}
				if bv.Policy != nil || bv.PendingAlert != nil {
					t.Errorf("worker %d unexpected policy/alert on no-policy task: %+v", id, bv)
					return
				}
				gv, err := rt.Get(ctx, v.ID)
				if err == nil && gv.Budget != nil {
					t.Errorf("worker %d TaskView.Budget must remain nil without policy", id)
					return
				}
				if id%2 == 0 {
					_, _ = rt.CheckBudget(ctx, v.ID)
				}
				mu.Lock()
				if bv.CallElapsed > 0 && bv.CallScope == CallTimingScopeL2Call {
					sawCall = true
					if bv.CallElapsed > maxCall {
						maxCall = bv.CallElapsed
					}
				}
				if !bv.LastProgressAt.IsZero() {
					sawProgress = true
					if firstProgAt.IsZero() || bv.LastProgressAt.Before(firstProgAt) {
						firstProgAt = bv.LastProgressAt
					}
					if bv.LastProgressAt.After(lastProgAt) {
						lastProgAt = bv.LastProgressAt
					}
				}
				mu.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		}(g)
	}

	<-emitTickerDone
	// 短暂静默，确保能观测到非零 IdleElapsed
	time.Sleep(35 * time.Millisecond)
	bvSilent, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bvSilent.IdleElapsed < 15*time.Millisecond {
		t.Fatalf("expected real-clock IdleElapsed >= 15ms after silence, got %v", bvSilent.IdleElapsed)
	}

	close(stopPoll)
	wg.Wait()

	mu.Lock()
	gotCall, gotProg, gotMaxCall, gotFirst, gotLast := sawCall, sawProgress, maxCall, firstProgAt, lastProgAt
	mu.Unlock()
	if !gotCall || gotMaxCall < 80*time.Millisecond {
		t.Fatalf("expected real-clock CallElapsed >= 80ms with l2_call scope, got saw=%v max=%v", gotCall, gotMaxCall)
	}
	if !gotProg || !gotLast.After(gotFirst) {
		t.Fatalf("expected LastProgressAt to advance under real-clock events: saw=%v first=%v last=%v", gotProg, gotFirst, gotLast)
	}

	close(release)
	waitStage(t, rt, v.ID, StageSucceeded)
	time.Sleep(25 * time.Millisecond)
	bvEnd, err := rt.Budget(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bvEnd.CallElapsed != 0 || bvEnd.IdleElapsed != 0 || bvEnd.CallScope != CallTimingScopeNone {
		t.Fatalf("terminal real-clock task must stop accumulating call/idle: %+v", bvEnd)
	}
}
