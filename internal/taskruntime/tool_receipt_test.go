package taskruntime

import (
	"context"
	"errors"
	"testing"

	"teda/internal/runmodel"
)

type receiptLookupExecutor struct {
	fakeExecutor
	hasReceipt         bool
	incompleteIdentity bool
}

func (e *receiptLookupExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	obs := runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}
	if e.incompleteIdentity {
		obs.Identity.Task = ""
	}
	if e.hasReceipt {
		obs.Dispatch = &runmodel.DispatchReceipt{ID: id.Dispatch, Status: runmodel.DispatchReported}
	}
	return obs, nil
}

func TestDispatchToolReceiptsSurviveRestartAndBlockUnknownReplay(t *testing.T) {
	for _, found := range []bool{false, true} {
		name := "receipt missing"
		if found {
			name = "receipt recovered from original executor"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := stateDir(t)
			first := &fakeExecutor{onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
				tool := runmodel.NewToolReceipt(spec, "execute", "synthetic-session", "synthetic-call")
				tool.Status = runmodel.ToolStarted
				for _, event := range []runmodel.ProgressEvent{
					{Run: spec.Run, Kind: runmodel.EventRunStarted, Dispatch: &runmodel.DispatchReceipt{ID: tool.Dispatch, Status: runmodel.DispatchAccepted}},
					{Run: spec.Run, Kind: runmodel.EventCommandStarted, Tool: &tool, Command: "synthetic-approval-command"},
				} {
					if err := obs.Emit(event); err != nil {
						t.Error(err)
					}
				}
			}}
			prep, ver := fakePrep{t.TempDir()}, &fakeVer{verdict: runmodel.VerdictVerified}
			rt := newTestRuntime(t, first, prep, ver, dir)
			submitted, err := rt.Submit(ctx, "original-user-command", testSpec(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			before := waitTerminal(t, rt, submitted.ID)
			if before.Stage != StageReconciling || before.ActiveRun.DispatchStatus != runmodel.DispatchAccepted {
				t.Fatalf("before restart = %+v", before)
			}
			if err := rt.Close(ctx); err != nil {
				t.Fatal(err)
			}
			restarted := &receiptLookupExecutor{hasReceipt: found}
			rt2, err := New(Config{Dir: dir, Executor: restarted, Preparer: prep, Verifier: ver})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt2.Close(ctx) })
			rt2.wg.Wait()

			view, err := rt2.Get(ctx, submitted.ID)
			want := runmodel.DispatchUnknown
			if found {
				want = runmodel.DispatchReported
			}
			if err != nil || view.Stage != StageFailed || view.LastRun == nil ||
				view.LastRun.DispatchStatus != want || view.LastRun.Dispatch != before.ActiveRun.Dispatch {
				t.Fatalf("after restart = %+v, %v, want %s for the original dispatch", view, err, want)
			}
			page, err := rt2.Events(ctx, submitted.ID, 0, 500)
			if err != nil {
				t.Fatal(err)
			}
			var toolFound, dispatchFound bool
			for _, event := range page.Events {
				if event.Tool != nil {
					toolFound = event.Tool.Call != "" && event.Tool.Dispatch == view.LastRun.Dispatch &&
						event.Command == "synthetic-approval-command"
				}
				if event.Dispatch != nil && event.Dispatch.Status == want {
					dispatchFound = event.Dispatch.ID == view.LastRun.Dispatch && event.Command == "original-user-command"
				}
			}
			if !toolFound || !dispatchFound {
				t.Fatalf("persisted receipts = %+v", page.Events)
			}
			original, err := rt2.Submit(ctx, "original-user-command", testSpec(view.SourceRoot))
			if err != nil || original.ID != view.ID {
				t.Fatalf("original command lookup = %s, %v", original.ID, err)
			}
			if !found {
				if _, err := rt2.Retry(ctx, "new-command", view.ID, view.Revision); !errors.Is(err, ErrDispatchUnknown) {
					t.Fatalf("retry with missing receipt returned %v", err)
				}
				pending, err := rt2.Reconcile(ctx, view.ID)
				if err != nil || pending.LastRun.DispatchStatus != runmodel.DispatchUnknown {
					t.Fatalf("read-only miss = %+v, %v", pending, err)
				}
				restarted.hasReceipt, restarted.incompleteIdentity = true, true
				unbound, err := rt2.Reconcile(ctx, view.ID)
				if err != nil || unbound.LastRun.DispatchStatus != runmodel.DispatchUnknown {
					t.Fatalf("lookup accepted incompletely bound evidence: %+v, %v", unbound, err)
				}
				restarted.incompleteIdentity = false
				confirmed, err := rt2.Reconcile(ctx, view.ID)
				if err != nil || confirmed.LastRun.DispatchStatus != runmodel.DispatchReported {
					t.Fatalf("read-only recovery = %+v, %v", confirmed, err)
				}
			}
			if execs, stops := restarted.counts(); execs != 0 || stops != 0 {
				t.Fatalf("lookup performed side effects, execs=%d stops=%d", execs, stops)
			}
		})
	}
}
