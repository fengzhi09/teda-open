package backend

import (
	"context"
	"testing"

	"teda/internal/governance"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

type unsealedCodingVerifier struct{ *codingStoreVerifier }

func (v unsealedCodingVerifier) Check(ctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	result, err := v.codingStoreVerifier.Check(ctx, spec, cand)
	result.ReportDigest = ""
	return result, err
}

func TestGovernanceOptimizationWatchReceivesBoundIndependentRejection(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		sealed bool
	}{
		{name: "sealed rejection", sealed: true},
		{name: "rejection lacks proof"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			env := newCodingTaskEnv(t, writeBuggyMain)
			var verifier runmodel.Verifier = env.verify
			if !scenario.sealed {
				verifier = unsealedCodingVerifier{env.verify}
			}
			b := env.startWithTaskAdapters(t, env.rtDir, env.exec, verifier)
			_, goal := createCodingBoardGoal(t, b.svc, "watch-rejection", "修复库存检查")
			taskID := submitBoundCoding(t, b.cli, b.svc, goal, "watch-rejection-first")
			approveCodingPermission(t, b.cli, b.svc, taskID, "watch-rejection-allow", waitOpenCodingPermission(t, b.svc, taskID))
			waitCodingTaskState(t, b.cli, taskID, func(d uiprotocol.TaskDetailOut) bool {
				return d.Stage == string(taskruntime.StageVerificationFail)
			})
			getBoardOut(t, b.cli)
			observed := callOK[uiprotocol.ObservationListOut](t, b.cli, uiprotocol.FuncObservationList, uiprotocol.ObservationListArgs{
				ExpectedBackendInstanceID: b.svc.InstanceID(), WorkspaceID: b.svc.WorkspaceID(), WorkspaceRef: "ws-main",
				ProjectBinding: projectBinding(env.wsDir), Source: uiprotocol.ObservationTaskRuntime,
			})
			want := 0
			if scenario.sealed {
				want = 1
			}
			got := 0
			for _, event := range observed.Events {
				signal, ok := governance.LifecycleOptimization(event)
				if ok && signal.Kind == "verification_rejected" && signal.Layer == "L3" && event.TaskID == taskID {
					got++
				}
			}
			list, _, _ := openOptimizationComparisonWeb(t, b, env)
			out := list(goal.ID, 200)
			if got != want || len(out.Opportunities) != want {
				t.Fatalf("expected %d rejection observations and opportunities, got %d and %+v", want, got, out.Opportunities)
			}
		})
	}
}
