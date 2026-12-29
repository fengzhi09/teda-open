package backend

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"teda/internal/budget"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/verification"
)

type subagentStack struct {
	mu           sync.Mutex
	block        chan struct{}
	announced    chan struct{}
	announceOnce sync.Once
	stopOK       bool
	reconcile    runmodel.ObservedState
	emitUsage    bool
	sourcePath   string
	verdict      runmodel.Verdict
}

func (f *subagentStack) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	dir := filepath.Join(filepath.Dir(spec.Spec.Workspace.Root), "prepared", string(spec.Run))
	if err := os.MkdirAll(filepath.Join(dir, "ws"), 0o700); err != nil {
		return runmodel.Preparation{}, err
	}
	return runmodel.Preparation{TaskDir: dir, Workspace: filepath.Join(dir, "ws"), Baseline: runmodel.ArtifactID("base-" + spec.Run)}, nil
}

func (f *subagentStack) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	now := time.Now().UTC()
	id := runmodel.RunIdentity{
		Task:       spec.Task,
		Run:        spec.Run,
		GrantEpoch: spec.GrantEpoch,
		Container:  taskruntime.ContainerPrefix + string(spec.Run),
		Session:    "root-sess-1",
	}
	dl := now.Add(5 * time.Minute)
	goalID := spec.Spec.GoalID
	if goalID == "" {
		goalID = string(spec.Task)
	}
	saCancel := runmodel.SubagentState{
		GoalID:              goalID,
		Task:                spec.Task,
		ParentRun:           spec.Run,
		GrantEpoch:          spec.GrantEpoch,
		LaunchIdentity:      id.Container,
		RootSession:         id.Session,
		SessionID:           "child-cancel",
		ParentSessionID:     id.Session,
		Depth:               1,
		Title:               "检查 " + f.sourcePath + "/app.go",
		Lifecycle:           runmodel.SubagentStateRunning,
		Observable:          true,
		Cancelable:          true,
		ControlMode:         runmodel.SubagentControlCancelable,
		CancelScope:         runmodel.SubagentCancelScopeSessionAndContainer,
		InheritedDeadlineAt: &dl,
		InheritedBudgetRef:  goalID,
		CancelState:         runmodel.SubagentCancelNotRequested,
		ReconcileState:      runmodel.SubagentReconcileActive,
		FirstSeenAt:         now,
		UpdatedAt:           now,
	}
	saObs := runmodel.SubagentState{
		GoalID:              goalID,
		Task:                spec.Task,
		ParentRun:           spec.Run,
		GrantEpoch:          spec.GrantEpoch,
		LaunchIdentity:      id.Container,
		RootSession:         id.Session,
		SessionID:           "child-obs",
		ParentSessionID:     id.Session,
		Depth:               1,
		Title:               "只读观察子运行",
		Lifecycle:           runmodel.SubagentStateRunning,
		Observable:          true,
		Cancelable:          false,
		ControlMode:         runmodel.SubagentControlObservedOnly,
		CancelScope:         runmodel.SubagentCancelScopeRunContainerOnly,
		InheritedDeadlineAt: &dl,
		InheritedBudgetRef:  goalID,
		CancelState:         runmodel.SubagentCancelNotRequested,
		ReconcileState:      runmodel.SubagentReconcileActive,
		FirstSeenAt:         now,
		UpdatedAt:           now,
	}
	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventNativeSubagent, Text: "subagent=child-cancel", Subagent: &saCancel, At: now})
	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventNativeSubagent, Text: "subagent=child-obs", Subagent: &saObs, At: now})

	if f.emitUsage {
		rootCtx, rootWin := int64(3200), int64(64000)
		_ = obs.Emit(runmodel.ProgressEvent{
			Run: spec.Run, Kind: runmodel.EventUsage, At: now,
			Usage: &runmodel.UsageEvidence{
				Run: spec.Run, Phase: taskruntime.UsagePhaseExecute, ReceiptID: "rcpt-be-root",
				Input: runmodel.ReceiptTokens(1000, "sdk"), Output: runmodel.ReceiptTokens(500, "sdk"),
				ContextTokens: &rootCtx, WindowTokens: &rootWin, Source: "sdk", At: now,
			},
		})
		_ = obs.Emit(runmodel.ProgressEvent{
			Run: spec.Run, Kind: runmodel.EventUsage, At: now,
			Usage: &runmodel.UsageEvidence{
				Run: spec.Run, Phase: taskruntime.UsagePhaseExecute, SubagentSession: "child-cancel", IncludedInParent: true,
				ReceiptID: "rcpt-be-child-inc",
				Input:     runmodel.ReceiptTokens(400, "sdk"), Output: runmodel.ReceiptTokens(200, "sdk"),
				Source: "sdk", At: now,
			},
		})
		subCtx, subWin := int64(200), int64(8000)
		_ = obs.Emit(runmodel.ProgressEvent{
			Run: spec.Run, Kind: runmodel.EventUsage, At: now,
			Usage: &runmodel.UsageEvidence{
				Run: spec.Run, Phase: taskruntime.UsagePhaseExecute, SubagentSession: "child-obs",
				Input:         runmodel.UsageTokens{Kind: runmodel.UsageTokenContext, Source: "acp.subagent.usage_update", Reason: "子会话仅报告上下文窗口"},
				Output:        runmodel.UnknownUsageTokens("子会话不含输出用量回执"),
				ContextTokens: &subCtx, WindowTokens: &subWin, Cumulative: true, Source: "acp.subagent.usage_update", At: now,
			},
		})
	}

	if f.announced != nil {
		f.announceOnce.Do(func() { close(f.announced) })
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			reqAt := time.Now().UTC()
			saCancel.CancelState = runmodel.SubagentCancelRequested
			saCancel.CancelAttempts = 1
			saCancel.CancelRequestedAt = &reqAt
			saObs.CancelState = runmodel.SubagentCancelSkippedUnsupported
			f.mu.Lock()
			ok := f.stopOK
			f.mu.Unlock()
			if ok {
				saCancel.ReconcileState = runmodel.SubagentReconcileTerminated
				saCancel.ContainerState = runmodel.ObservedMissing
				saObs.ReconcileState = runmodel.SubagentReconcileTerminated
				saObs.ContainerState = runmodel.ObservedMissing
			} else {
				saCancel.ReconcileState = runmodel.SubagentReconcileUnconfirmed
				saCancel.ContainerState = runmodel.ObservedUnknown
				saObs.ReconcileState = runmodel.SubagentReconcileUnconfirmed
				saObs.ContainerState = runmodel.ObservedUnknown
			}
			return runmodel.ExecutionOutcome{
				Identity:  id,
				Status:    runmodel.StatusStopped,
				EndReason: "stop",
				Subagents: []runmodel.SubagentState{saCancel, saObs},
			}, nil
		}
	}
	saCancel.Lifecycle = runmodel.SubagentStateIdle
	saCancel.StopReason = "end_turn"
	saCancel.ReconcileState = runmodel.SubagentReconcileTerminated
	saCancel.ContainerState = runmodel.ObservedMissing
	saObs.Lifecycle = runmodel.SubagentStateIdle
	saObs.StopReason = "end_turn"
	saObs.ReconcileState = runmodel.SubagentReconcileTerminated
	saObs.ContainerState = runmodel.ObservedMissing
	return runmodel.ExecutionOutcome{
		Identity:  id,
		Status:    runmodel.StatusClaimedComplete,
		EndReason: "end_turn",
		Subagents: []runmodel.SubagentState{saCancel, saObs},
	}, nil
}

func (f *subagentStack) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	f.mu.Lock()
	ok := f.stopOK
	f.mu.Unlock()
	return runmodel.StopReceipt{Identity: id, Stopped: ok, Reason: "synthetic stop", At: time.Now()}, nil
}

func (f *subagentStack) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	f.mu.Lock()
	st := f.reconcile
	f.mu.Unlock()
	if st == "" {
		st = runmodel.ObservedMissing
	}
	return runmodel.Observation{Identity: id, State: st, Detail: string(st), At: time.Now()}, nil
}

func (f *subagentStack) Freeze(_ context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return runmodel.Candidate{ID: testCandID, Task: spec.Task, Run: spec.Run,
		Baseline: spec.Baseline, BaselineDigest: "base-d", TreeDigest: "tree-d", PatchDigest: "patch-d"}, nil
}

func (f *subagentStack) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	v := f.verdict
	if v == "" {
		v = runmodel.VerdictVerified
	}
	return runmodel.VerificationResult{Candidate: cand.ID, Run: spec.Run, VerifierDigest: spec.Spec.Verification.Digest,
		Verdict: v, Report: "report/" + string(cand.ID)}, nil
}

func (f *subagentStack) ReadArtifact(_ context.Context, taskID, ref string, offset uint64) (verification.ArtifactPage, error) {
	return verification.ArtifactPage{Data: []byte(`{"ok":true}`), Next: offset + 11, EOF: true}, nil
}

func TestRebuildScopedGoalUsagePreservesCoversAndUnknownSubagentPhases(t *testing.T) {
	now := time.Now().UTC()
	end := now.Add(2 * time.Second)
	price := budget.PriceRevision{
		ID: "p-1", Currency: "USD", InputRate: 1_000_000, OutputRate: 2_000_000, Source: "test", EffectiveAt: now,
	}
	views := []taskruntime.UsageView{
		{
			TaskID: "t-0123456789abcdef",
			GoalID: "goal-scoped",
			Attempts: []taskruntime.AttemptUsageView{
				{
					ID:        "u-r-0123456789abcdef-execute",
					Run:       "r-0123456789abcdef",
					Phase:     "execute",
					Covers:    []string{"u-r-0123456789abcdef-execute-sa-111111111111"},
					Model:     budget.Model{Requested: "m1", Pricing: "ref-model"},
					Price:     price,
					Usage:     budget.Usage{Input: budget.KnownTokens(1000, "sdk"), Output: budget.KnownTokens(500, "sdk")},
					StartedAt: now, EndedAt: &end,
				},
				{
					ID:              "u-r-0123456789abcdef-execute-sa-111111111111",
					Run:             "r-0123456789abcdef",
					Phase:           "execute:sa:111111111111",
					ParentAttemptID: "u-r-0123456789abcdef-execute",
					Model:           budget.Model{Requested: "m1", Pricing: "ref-model"},
					Price:           price,
					Usage:           budget.Usage{Input: budget.KnownTokens(400, "sdk"), Output: budget.KnownTokens(200, "sdk")},
					StartedAt:       now, EndedAt: &end,
				},
				{
					ID:              "u-r-0123456789abcdef-execute-sa-222222222222",
					Run:             "r-0123456789abcdef",
					Phase:           "execute:sa:222222222222",
					ParentAttemptID: "u-r-0123456789abcdef-execute",
					Model:           budget.Model{Requested: "m1", Pricing: "ref-model"},
					Price:           price,
					Usage:           budget.Usage{Input: budget.UnknownTokens("子运行未知"), Output: budget.UnknownTokens("子运行未知")},
					StartedAt:       now, EndedAt: &end,
				},
			},
		},
	}
	gu := rebuildScopedGoalUsage("goal-scoped", views)
	if gu.UnknownPhases != 1 || gu.Summary.CoveredAttempts != 1 {
		t.Fatalf("rebuildScopedGoalUsage unknown/covered mismatch: %+v", gu)
	}
	if len(gu.Summary.ByCurrency) != 1 || gu.Summary.ByCurrency[0].KnownMicros != 2000 {
		t.Fatalf("rebuildScopedGoalUsage must not double count covered subagent: %+v", gu.Summary.ByCurrency)
	}
}
