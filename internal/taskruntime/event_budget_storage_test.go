package taskruntime

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/runmodel"
)

func collectAllEvents(t *testing.T, rt *Runtime, taskID string, pageSize int) ([]EventView, uint64, uint64) {
	t.Helper()
	ctx := context.Background()
	var (
		all            []EventView
		afterSeq       uint64
		archivedEvents uint64
		archivedBefore uint64
	)
	for rounds := 0; rounds < 500; rounds++ {
		page, err := rt.Events(ctx, taskID, afterSeq, pageSize)
		if err != nil {
			t.Fatalf("Events(after=%d, limit=%d): %v", afterSeq, pageSize, err)
		}
		archivedEvents = page.ArchivedEvents
		archivedBefore = page.ArchivedBeforeSeq
		for _, ev := range page.Events {
			if ev.Seq <= afterSeq {
				t.Fatalf("event seq did not advance: seq=%d after=%d", ev.Seq, afterSeq)
			}
			if len(all) > 0 && ev.Seq <= all[len(all)-1].Seq {
				t.Fatalf("non-monotonic event seq: prev=%d cur=%d", all[len(all)-1].Seq, ev.Seq)
			}
			all = append(all, ev)
		}
		if len(page.Events) > 0 {
			if page.NextSeq != page.Events[len(page.Events)-1].Seq {
				t.Fatalf("NextSeq=%d want last event seq %d", page.NextSeq, page.Events[len(page.Events)-1].Seq)
			}
			afterSeq = page.NextSeq
		} else if page.NextSeq != afterSeq {
			t.Fatalf("empty page NextSeq=%d want afterSeq=%d", page.NextSeq, afterSeq)
		}
		if !page.HasMore {
			break
		}
		if len(page.Events) == 0 {
			t.Fatalf("HasMore=true with empty page at afterSeq=%d", afterSeq)
		}
	}
	// 追平后再查询一次，必须返回空页且 NextSeq 不倒退。
	tail, err := rt.Events(ctx, taskID, afterSeq, pageSize)
	if err != nil {
		t.Fatalf("tail Events(after=%d): %v", afterSeq, err)
	}
	if len(tail.Events) != 0 || tail.HasMore || tail.NextSeq != afterSeq {
		t.Fatalf("tail page want empty/!HasMore/NextSeq=%d, got len=%d hasMore=%v next=%d", afterSeq, len(tail.Events), tail.HasMore, tail.NextSeq)
	}
	return all, archivedEvents, archivedBefore
}

func copyDirRecursive(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." || rel == lockFile {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
	if err != nil {
		t.Fatalf("copyDirRecursive(%s -> %s): %v", src, dst, err)
	}
}

func TestEventDefaultNoImplicitLimitOver2000AndIncrementalPaging(t *testing.T) {
	ctx := context.Background()

	t.Run("default config runs >2000 events with permission and succeeds with compact state.json", func(t *testing.T) {
		dir := stateDir(t)
		const streamEvents = 2300
		var permAsked atomic.Bool
		permDone := make(chan struct{})
		ex := &fakeExecutor{stopOK: true}
		ex.onExecute = func(spec runmodel.RunSpec, obs runmodel.Observer) {
			for i := 1; i <= streamEvents; i++ {
				kind := runmodel.EventAssistantText
				text := fmt.Sprintf("chunk-%04d", i)
				if i%250 == 0 {
					kind = runmodel.EventCommandStarted
					text = fmt.Sprintf("step-%04d", i)
				} else if i%250 == 1 && i > 1 {
					kind = runmodel.EventCommandFinished
					text = fmt.Sprintf("done-%04d", i)
				}
				if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: kind, Text: text}); err != nil {
					t.Errorf("Emit #%d failed unexpectedly under default config: %v", i, err)
					return
				}
				if i == 1000 {
					permAsked.Store(true)
					dec, err := obs.Permission(ctx, runmodel.PermissionRequest{
						Run: spec.Run, GrantEpoch: spec.GrantEpoch, Command: "perm-mid-1000",
						Argv: []string{"go", "test"}, Purpose: "run unit checks",
					})
					if err != nil || !dec.Allow {
						t.Errorf("Permission mid-stream failed: dec=%+v err=%v", dec, err)
						return
					}
					close(permDone)
				}
			}
		}
		rt, err := New(Config{
			Dir:               dir,
			Executor:          ex,
			Preparer:          fakePrep{t.TempDir()},
			Verifier:          &fakeVer{verdict: runmodel.VerdictVerified},
			PermissionTimeout: 5 * time.Second,
			StopGrace:         time.Second,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer rt.Close(context.Background())

		sub, err := rt.Submit(ctx, "cmd-over-2000", testSpec(t.TempDir()))
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		// 等待中段权限请求并批准。
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			cur, err := rt.Get(ctx, sub.ID)
			if err == nil && len(cur.Pending) > 0 && cur.Pending[0].Decision == nil {
				if _, err := rt.Respond(ctx, "cmd-perm-allow", sub.ID, cur.Revision, runmodel.PermissionDecision{
					Run: cur.Pending[0].Run, GrantEpoch: cur.Pending[0].GrantEpoch,
					Command: runmodel.CommandID(cur.Pending[0].Ref), Allow: true,
				}); err != nil {
					t.Fatalf("Respond: %v", err)
				}
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		select {
		case <-permDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for permission round-trip")
		}

		final := waitTerminal(t, rt, sub.ID)
		if final.Stage != StageSucceeded || final.Failure != nil {
			t.Fatalf("want StageSucceeded with no failure after %d events, got stage=%s failure=%+v", streamEvents, final.Stage, final.Failure)
		}

		// 验证 state.json 保持紧凑：不含大量普通流式事件，只保留必要事件。
		rawState, err := os.ReadFile(filepath.Join(dir, stateFile))
		if err != nil {
			t.Fatalf("read state.json: %v", err)
		}
		if len(rawState) > 64<<10 {
			t.Fatalf("state.json bloated to %d bytes; stream events must be persisted in segmented log", len(rawState))
		}
		if strings.Contains(string(rawState), "chunk-2300") {
			t.Fatalf("stream event leaked into state.json")
		}

		// 验证不同分页大小读取全量事件，完整一致、严格单调递增。
		all200, arch200, _ := collectAllEvents(t, rt, sub.ID, 200)
		all373, _, _ := collectAllEvents(t, rt, sub.ID, 373)
		if arch200 != 0 {
			t.Fatalf("default 16MiB state capacity should not prune 2300 small events, got archived=%d", arch200)
		}
		if len(all200) != len(all373) {
			t.Fatalf("page size mismatch: 200->%d vs 373->%d", len(all200), len(all373))
		}
		var sawStream, sawPermReq, sawPermRes, sawVerified int
		for i, ev := range all200 {
			if all373[i].Seq != ev.Seq || all373[i].Kind != ev.Kind || all373[i].Text != ev.Text {
				t.Fatalf("event #%d differs between page sizes: %+v vs %+v", i, ev, all373[i])
			}
			switch ev.Kind {
			case string(runmodel.EventAssistantText), string(runmodel.EventCommandStarted), string(runmodel.EventCommandFinished):
				sawStream++
			case EventPermissionRequested:
				sawPermReq++
			case EventPermissionResolved:
				sawPermRes++
			case EventStageChanged:
				if ev.Text == "verified" {
					sawVerified++
				}
			}
		}
		if sawStream != streamEvents {
			t.Fatalf("want %d stream events, got %d", streamEvents, sawStream)
		}
		if sawPermReq != 1 || sawPermRes != 1 || sawVerified != 1 {
			t.Fatalf("missing essential evidence: permReq=%d permRes=%d verified=%d", sawPermReq, sawPermRes, sawVerified)
		}

		// 验证 EssentialEvents 直接返回全部必要事件且不含流式事件。
		ess, err := rt.EssentialEvents(ctx, sub.ID, 0, 500)
		if err != nil {
			t.Fatalf("EssentialEvents: %v", err)
		}
		if ess.HasMore || len(ess.Events) == 0 {
			t.Fatalf("unexpected EssentialEvents page: len=%d hasMore=%v", len(ess.Events), ess.HasMore)
		}
		for _, ev := range ess.Events {
			if isExecutorStreamEvent(ev.Kind) {
				t.Fatalf("EssentialEvents must exclude stream event %+v", ev)
			}
		}
	})

	t.Run("terminal stages after >2000 events: failed, canceled, reconciling", func(t *testing.T) {
		// 1. 超过 2000 事件后业务失败 -> StageFailed(FailureRunFailed)
		exFail := &fakeExecutor{stopOK: true, outcome: runmodel.ExecutionOutcome{Status: runmodel.StatusFailed, ExitCode: 2, Detail: "build failed"}}
		exFail.onExecute = func(spec runmodel.RunSpec, obs runmodel.Observer) {
			for i := 0; i < 2050; i++ {
				_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: fmt.Sprintf("f-%d", i)})
			}
		}
		rtFail := newTestRuntime(t, exFail, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
		vFail, err := rtFail.Submit(ctx, "cmd-fail-2050", testSpec(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		doneFail := waitTerminal(t, rtFail, vFail.ID)
		if doneFail.Stage != StageFailed || doneFail.Failure == nil || doneFail.Failure.Kind != FailureRunFailed {
			t.Fatalf("want failed/run_failed, got %s %+v", doneFail.Stage, doneFail.Failure)
		}

		// 2. 超过 2000 事件后请求取消 -> StageCanceled，保留取消证据
		reached2050 := make(chan struct{})
		exCancel := &fakeExecutor{stopOK: true, block: make(chan struct{})}
		exCancel.onExecute = func(spec runmodel.RunSpec, obs runmodel.Observer) {
			for i := 0; i < 2050; i++ {
				if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: fmt.Sprintf("c-%d", i)}); err != nil {
					return
				}
			}
			close(reached2050)
		}
		rtCancel := newTestRuntime(t, exCancel, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
		vCancel, err := rtCancel.Submit(ctx, "cmd-cancel-2050", testSpec(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		<-reached2050
		curCancel, err := rtCancel.Get(ctx, vCancel.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rtCancel.Cancel(ctx, "cmd-do-cancel", vCancel.ID, curCancel.Revision); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		doneCancel := waitTerminal(t, rtCancel, vCancel.ID)
		if doneCancel.Stage != StageCanceled {
			t.Fatalf("want StageCanceled, got %s (%+v)", doneCancel.Stage, doneCancel.Failure)
		}
		allCancel, _, _ := collectAllEvents(t, rtCancel, vCancel.ID, 500)
		var sawCancelReq, sawCanceled bool
		for _, ev := range allCancel {
			if ev.Kind == EventStageChanged && strings.Contains(ev.Text, "cancel requested") {
				sawCancelReq = true
			}
			if ev.Kind == EventStageChanged && strings.Contains(ev.Text, "canceled") {
				sawCanceled = true
			}
		}
		if !sawCancelReq || !sawCanceled {
			t.Fatalf("missing cancel evidence after >2000 events: req=%v done=%v", sawCancelReq, sawCanceled)
		}

		// 3. 超过 2000 事件后停止未确认 -> StageReconciling -> Reconcile -> StageFailed
		exRec := &fakeExecutor{stopOK: false, reconcile: runmodel.ObservedRunning}
		exRec.onExecute = func(spec runmodel.RunSpec, obs runmodel.Observer) {
			for i := 0; i < 2050; i++ {
				_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: fmt.Sprintf("r-%d", i)})
			}
		}
		rtRec := newTestRuntime(t, exRec, fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}, stateDir(t))
		vRec, err := rtRec.Submit(ctx, "cmd-rec-2050", testSpec(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		reconciling := waitStage(t, rtRec, vRec.ID, StageReconciling)
		if reconciling.Failure == nil || reconciling.Failure.Kind != FailureStopUnconfirmed {
			t.Fatalf("want reconciling/stop_unconfirmed, got %s %+v", reconciling.Stage, reconciling.Failure)
		}
		exRec.reconcile = runmodel.ObservedTerminated
		settled, err := rtRec.Reconcile(ctx, vRec.ID)
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if settled.Stage != StageFailed || settled.Failure == nil || settled.Failure.Kind != FailureInterrupted {
			t.Fatalf("want failed/interrupted after reconcile, got %s %+v", settled.Stage, settled.Failure)
		}
	})
}
