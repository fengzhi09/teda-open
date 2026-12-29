package taskruntime

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"teda/internal/budget"
	"teda/internal/runmodel"
)

func testPriceRevision() UsagePricing {
	return UsagePricing{
		Model: "ref-model-v1",
		Price: budget.PriceRevision{
			ID:          "price-v1",
			Currency:    "CNY",
			InputRate:   1_000_000, // 1 元 / 百万输入
			OutputRate:  2_000_000, // 2 元 / 百万输出
			Source:      "synthetic-test",
			EffectiveAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
	}
}

func newUsageTestRuntime(t *testing.T, ex *fakeExecutor, ver runmodel.Verifier, dir string, now func() time.Time) *Runtime {
	t.Helper()
	if ver == nil {
		ver = &fakeVer{verdict: runmodel.VerdictVerified}
	}
	rt, err := New(Config{
		Dir:               dir,
		Executor:          ex,
		Preparer:          &fakePrep{root: t.TempDir()},
		Verifier:          ver,
		PermissionTimeout: time.Second,
		StopGrace:         time.Second,
		VerifyTimeout:     2 * time.Second,
		Now:               now,
		ResolvePricing: func(runmodel.RunSpec) (UsagePricing, error) {
			return testPriceRevision(), nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	return rt
}

func TestUsageReceiptIncrementalCumulativeAndReplayIdempotent(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	clock := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(time.Second)
		return clock
	}

	evAt := time.Date(2026, 12, 14, 10, 0, 5, 0, time.UTC)
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			// 第一次增量回执
			ev1 := runmodel.UsageEvidence{
				Run:            spec.Run,
				Phase:          UsagePhaseExecute,
				Provider:       "synthetic-provider",
				RequestedModel: "req-model",
				ActualModel:    "actual-model-1",
				Input:          runmodel.ReceiptTokens(1000, "sdk.receipt"),
				Output:         runmodel.ReceiptTokens(500, "sdk.receipt"),
				Cumulative:     false,
				Source:         "sdk",
				At:             evAt,
			}
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: evAt, Usage: &ev1}); err != nil {
				t.Errorf("emit ev1: %v", err)
			}
			// 幂等重放同一证据：必须只计一次
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: evAt, Usage: &ev1}); err != nil {
				t.Errorf("replay ev1: %v", err)
			}
			// 第二次增量回执：累加
			ev2 := ev1
			ev2.At = evAt.Add(time.Second)
			ev2.Input = runmodel.ReceiptTokens(2000, "sdk.receipt")
			ev2.Output = runmodel.ReceiptTokens(1500, "sdk.receipt")
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev2.At, Usage: &ev2}); err != nil {
				t.Errorf("emit ev2: %v", err)
			}
			// 随后的上下文窗口证据不能把已有回执降级为未知
			ctxTok := int64(8000)
			winTok := int64(32000)
			evCtx := runmodel.UsageEvidence{
				Run:           spec.Run,
				Phase:         UsagePhaseExecute,
				Input:         runmodel.UsageTokens{Kind: runmodel.UsageTokenContext, Source: "acp.usage_update", Reason: "context only"},
				Output:        runmodel.UnknownUsageTokens("no output"),
				ContextTokens: &ctxTok,
				WindowTokens:  &winTok,
				Cumulative:    true,
				Source:        "acp.usage_update",
				At:            evAt.Add(2 * time.Second),
			}
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: evCtx.At, Usage: &evCtx}); err != nil {
				t.Errorf("emit evCtx: %v", err)
			}
		},
	}

	dir := stateDir(t)
	rt := newUsageTestRuntime(t, ex, nil, dir, now)
	spec := testSpec(t.TempDir())
	spec.GoalID = "goal-usage-1"
	spec.Runtime.Model = "req-model"

	v, err := rt.Submit(ctx, "cmd-u1", spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	done := waitStage(t, rt, v.ID, StageSucceeded)
	if done.Usage == nil {
		t.Fatalf("TaskView.Usage is nil")
	}
	u, err := rt.Usage(ctx, v.ID)
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if u.GoalID != "goal-usage-1" || u.Runs != 1 || u.Phases != 1 || u.UnknownPhases != 0 {
		t.Fatalf("unexpected usage summary header: %+v", u)
	}
	if len(u.Attempts) != 1 {
		t.Fatalf("want 1 attempt, got %d", len(u.Attempts))
	}
	a := u.Attempts[0]
	if a.Usage.Input.Count != 3000 || a.Usage.Output.Count != 2000 || !a.Usage.Input.Known || !a.Usage.Output.Known {
		t.Fatalf("unexpected tokens: %+v", a.Usage)
	}
	if a.Model.Requested != "req-model" || a.Model.Actual != "actual-model-1" || a.Model.Pricing != "ref-model-v1" {
		t.Fatalf("model attribution mismatch: %+v", a.Model)
	}
	if a.EndedAt == nil || a.WallClock <= 0 {
		t.Fatalf("expected closed wall clock, got ended=%v wall=%v", a.EndedAt, a.WallClock)
	}
	// (3000 * 1_000_000 + 2000 * 2_000_000) / 1_000_000 = 7_000 micros = 0.007 CNY
	if !a.Reference.Known || a.Reference.Currency != "CNY" || a.Reference.Micros != 7_000 {
		t.Fatalf("unexpected reference amount: %+v", a.Reference)
	}
}

// startUsageRun 提交任务并等待进入 running，返回活跃 run。
func startUsageRun(t *testing.T, rt *Runtime, commandID string, spec runmodel.TaskSpec) (TaskView, runmodel.RunID) {
	t.Helper()
	v, err := rt.Submit(context.Background(), commandID, spec)
	if err != nil {
		t.Fatalf("Submit %s: %v", commandID, err)
	}
	v = waitStage(t, rt, v.ID, StageRunning)
	if v.ActiveRun == nil {
		t.Fatalf("task %s has no active run", v.ID)
	}
	return v, v.ActiveRun.Run
}

func TestUsageReplayProtectionBeyond512AndAcrossRestart(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	dir := stateDir(t)
	const total = 520

	ex1 := &fakeExecutor{stopOK: true, block: make(chan struct{})}
	rt := newUsageTestRuntime(t, ex1, nil, dir, func() time.Time { return now })
	spec := testSpec(t.TempDir())
	spec.GoalID = "goal-512"
	task, runID := startUsageRun(t, rt, "c-512", spec)

	var firstEv runmodel.UsageEvidence
	for i := 0; i < total; i++ {
		ev := runmodel.UsageEvidence{
			Run: runID, Phase: UsagePhaseExecute, ReceiptID: fmt.Sprintf("rcpt-%04d", i),
			Provider: "prov", ActualModel: "m",
			Input:  runmodel.ReceiptTokens(10, "prov"),
			Output: runmodel.ReceiptTokens(5, "prov"),
			At:     now.Add(time.Duration(i) * time.Millisecond),
		}
		if i == 0 {
			firstEv = ev
		}
		if err := rt.recordUsage(task.ID, runID, UsagePhaseExecute, ev); err != nil {
			t.Fatalf("recordUsage %d: %v", i, err)
		}
	}
	// 超过 512 条后重放第 1 条（换时间戳），绝不能再次累加
	replay := firstEv
	replay.At = now.Add(time.Hour)
	if err := rt.recordUsage(task.ID, runID, UsagePhaseExecute, replay); err != nil {
		t.Fatalf("replay first after 520: %v", err)
	}
	u, _ := rt.Usage(ctx, task.ID)
	if u.Attempts[0].Usage.Input.Count != total*10 || u.Attempts[0].Usage.Output.Count != total*5 {
		t.Fatalf("replay protection lost after 512: got %+v", u.Attempts[0].Usage)
	}

	close(ex1.block)
	waitStage(t, rt, task.ID, StageSucceeded)
	if err := rt.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 重启 Runtime 后，账本与重放保护仍然持久化有效
	ex2 := &fakeExecutor{stopOK: true, block: make(chan struct{})}
	rt2 := newUsageTestRuntime(t, ex2, nil, dir, func() time.Time { return now.Add(2 * time.Hour) })
	uAfter, err := rt2.Usage(ctx, task.ID)
	if err != nil {
		t.Fatalf("Usage after restart: %v", err)
	}
	if uAfter.Attempts[0].Usage.Input.Count != total*10 || uAfter.Attempts[0].Usage.Output.Count != total*5 {
		t.Fatalf("usage lost across restart: %+v", uAfter.Attempts[0].Usage)
	}

	// 重启后同目标新任务重放旧 ReceiptID，仍必须幂等跳过
	spec2 := testSpec(t.TempDir())
	spec2.GoalID = "goal-512"
	task2, run2 := startUsageRun(t, rt2, "c-512-after", spec2)
	replayAfterRestart := firstEv
	replayAfterRestart.Run = run2
	if err := rt2.recordUsage(task2.ID, run2, UsagePhaseExecute, replayAfterRestart); err != nil {
		t.Fatalf("replay after restart: %v", err)
	}
	u2, _ := rt2.Usage(ctx, task2.ID)
	if u2.Attempts[0].Usage.Input.Known {
		t.Fatalf("replayed receipt across restart must not be counted: %+v", u2.Attempts[0].Usage)
	}
}
