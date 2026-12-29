package runmodel

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 接口方法表达式固定本包对外的精确签名。
var (
	_ func(Executor, context.Context, RunSpec, Observer) (ExecutionOutcome, error)    = Executor.Execute
	_ func(Executor, context.Context, RunIdentity) (StopReceipt, error)               = Executor.Stop
	_ func(Executor, context.Context, RunIdentity) (Observation, error)               = Executor.Reconcile
	_ func(Observer, ProgressEvent) error                                             = Observer.Emit
	_ func(Observer, context.Context, PermissionRequest) (PermissionDecision, error)  = Observer.Permission
	_ func(Verifier, context.Context, RunSpec) (Candidate, error)                     = Verifier.Freeze
	_ func(Verifier, context.Context, RunSpec, Candidate) (VerificationResult, error) = Verifier.Check
)

func validSpec() RunSpec {
	return RunSpec{
		Task: "t1", Run: "r1", Attempt: 1, Command: "c1", GrantEpoch: 1, Baseline: "base-1",
		Spec: TaskSpec{
			Goal: "库存小于5时显示库存紧张", GoalMode: GoalHost, Deadline: 10 * time.Minute,
			Workspace: WorkspaceGrant{Root: "/tmp/task-1/workspace"},
			Runtime: RuntimeProfile{
				Ref: "profile-mcode", Image: "mcode@sha256:abc", Argv: []string{"mcode", "acp"},
				Model: "fixed-model", CredentialEnvNames: []string{"MCODE_API_KEY"},
			},
			Verification: VerifierProfile{Ref: "verify-stock-v1", Argv: []string{"go", "test", "./..."}},
		},
	}
}

func TestValidateAcceptsCompleteSpec(t *testing.T) {
	for _, mode := range []GoalMode{GoalHost, GoalNativeRequired} {
		s := validSpec()
		s.Spec.GoalMode = mode
		if err := s.Validate(); err != nil {
			t.Fatalf("mode %s: %v", mode, err)
		}
	}
}

func TestValidateRejectsBoundaryViolations(t *testing.T) {
	cases := map[string]func(*RunSpec){
		"missing run":       func(s *RunSpec) { s.Run = "" },
		"missing command":   func(s *RunSpec) { s.Command = "" },
		"attempt zero":      func(s *RunSpec) { s.Attempt = 0 },
		"missing baseline":  func(s *RunSpec) { s.Baseline = "" },
		"empty goal":        func(s *RunSpec) { s.Spec.Goal = " " },
		"unknown goal mode": func(s *RunSpec) { s.Spec.GoalMode = "native" },
		"negative deadline": func(s *RunSpec) { s.Spec.Deadline = -time.Second },
		"relative root":     func(s *RunSpec) { s.Spec.Workspace.Root = "workspace" },
		"no image":          func(s *RunSpec) { s.Spec.Runtime.Image = "" },
		"caller argv":       func(s *RunSpec) { s.Spec.Runtime.Argv = nil },
		"credential value":  func(s *RunSpec) { s.Spec.Runtime.CredentialEnvNames = []string{"KEY=secret"} },
		"no verifier":       func(s *RunSpec) { s.Spec.Verification.Argv = nil },
	}
	for name, mutate := range cases {
		s := validSpec()
		mutate(&s)
		if err := s.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

func TestEnumsAreClosed(t *testing.T) {
	if !EventNativeSubagent.Known() || !StatusClaimedComplete.Known() || !VerdictInconclusive.Known() || !ObservedUnknown.Known() {
		t.Fatal("declared constants must be known")
	}
	if GoalMode("paused").Known() || ExecutionStatus("verified").Known() || ExecutionStatus("succeeded").Known() || ObservedState("done").Known() {
		t.Fatal("values outside the closed sets must be rejected")
	}
}
