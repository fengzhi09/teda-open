package taskruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

func reviewedStockSpec(t *testing.T, commandID string) (runmodel.TaskSpec, runmodel.ReviewedCodingPlan) {
	t.Helper()
	root, rules, checks := setupSyntheticRepo(t, sopStockBaseline)
	spec := codingSOPTaskSpec(root, rules, checks, &runmodel.CodingSOPSpec{
		Enabled:      true,
		GoalID:       "goal-stock",
		GoalRevision: "r1:s1",
		AllowedPaths: []string{"stock.js"},
	})
	files := []string{"stock.js"}
	proposal, err := codingsop.DecodePlanProposal(sopValidPlanJSON, files)
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := ReviewedBaseline(t.Context(), root, runmodel.TreeBudget{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	return spec, runmodel.ReviewedCodingPlan{
		ReviewRef:      "review-stock-1",
		CommandID:      commandID,
		GoalID:         spec.CodingSOP.GoalID,
		GoalRevision:   spec.CodingSOP.GoalRevision,
		WorkspaceRoot:  root,
		BaselineDigest: baseline,
		PlanDigest:     proposal.PlanDigest,
		VerifierRef:    spec.Verification.Ref,
		VerifierDigest: spec.Verification.Digest,
		AllowedPaths:   files,
		PlanJSON:       sopValidPlanJSON,
		Approver:       "trusted-confirmation-receipt",
		IssuedAt:       now.Add(-time.Minute),
		ExpiresAt:      now.Add(time.Minute),
	}
}

func TestReviewedPlanScopeChangesAreRejected(t *testing.T) {
	const command = "reviewed-scope-start"
	for _, tc := range []struct {
		name   string
		change func(*runmodel.TaskSpec, *runmodel.ReviewedCodingPlan)
	}{
		{"goal revision", func(s *runmodel.TaskSpec, _ *runmodel.ReviewedCodingPlan) { s.CodingSOP.GoalRevision = "r2:s2" }},
		{"plan digest", func(_ *runmodel.TaskSpec, r *runmodel.ReviewedCodingPlan) { r.PlanDigest = "other" }},
		{"unlisted extra file", func(_ *runmodel.TaskSpec, r *runmodel.ReviewedCodingPlan) { r.PlanJSON = sopTamperedPlanJSON }},
		{"allowlist superset", func(_ *runmodel.TaskSpec, r *runmodel.ReviewedCodingPlan) {
			r.AllowedPaths = []string{"stock.js", "README.md"}
		}},
		{"verifier changes", func(s *runmodel.TaskSpec, _ *runmodel.ReviewedCodingPlan) { s.Verification.Digest = "other" }},
		{"verifier scope", func(s *runmodel.TaskSpec, _ *runmodel.ReviewedCodingPlan) {
			s.Verification.AllowedPaths = []string{"README.md"}
		}},
		{"workspace changes", func(s *runmodel.TaskSpec, _ *runmodel.ReviewedCodingPlan) { s.Workspace.Root += "-other" }},
		{"legacy approval mixed in", func(s *runmodel.TaskSpec, _ *runmodel.ReviewedCodingPlan) {
			s.CodingSOP.Approval = &runmodel.CodingApprovalBinding{Approved: true}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, review := reviewedStockSpec(t, command)
			tc.change(&spec, &review)
			if err := BindReviewedPlan(&spec, review); !errors.Is(err, ErrInvalid) {
				t.Fatalf("expected rejected scope, got %v", err)
			}
		})
	}
	t.Run("edited goal without a revision after binding", func(t *testing.T) {
		spec, review := reviewedStockSpec(t, command)
		if err := BindReviewedPlan(&spec, review); err != nil {
			t.Fatal(err)
		}
		spec.Goal += " New requirement."
		rt := newCodingTestRuntime(t, &fakeExecutor{stopOK: true}, newRealStoreVerifier(t), nil, time.Second)
		if _, err := rt.Submit(t.Context(), command, spec); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected changed goal to be rejected, got %v", err)
		}
	})
}

func TestReviewedPlanCanceledWhileHostChecksApproval(t *testing.T) {
	const command = "reviewed-canceled-start"
	spec, review := reviewedStockSpec(t, command)
	ex := &fakeExecutor{stopOK: true}
	rt := newCodingTestRuntime(t, ex, newRealStoreVerifier(t), nil, time.Second)
	enter, release := make(chan struct{}), make(chan struct{})
	rt.SetReviewedPlanGuard(func(ctx context.Context, _ runmodel.RunSpec) error {
		close(enter)
		select {
		case <-ctx.Done():
		case <-release:
		}
		return nil
	})
	if err := BindReviewedPlan(&spec, review); err != nil {
		t.Fatal(err)
	}
	view, err := rt.Submit(t.Context(), command, spec)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-enter:
	case <-time.After(3 * time.Second):
		t.Fatal("runtime never reached the live authorization check")
	}
	current, err := rt.Get(t.Context(), view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Cancel(t.Context(), "cancel-reviewed", view.ID, current.Revision); err != nil {
		t.Fatal(err)
	}
	close(release)
	done := waitStageNotActive(t, rt, view.ID)
	if done.Stage != StageCanceled || done.GrantEpoch <= current.GrantEpoch {
		t.Fatalf("authorization was not revoked on cancellation: stage=%s epoch=%d", done.Stage, done.GrantEpoch)
	}
	if calls, _ := ex.counts(); calls != 0 {
		t.Fatalf("canceled reviewed run reached execution %d times", calls)
	}
}

func TestReviewedBaselineRejectsLinksAndBudgetOverflow(t *testing.T) {
	root, _, _ := setupSyntheticRepo(t, sopStockBaseline)
	if _, err := ReviewedBaseline(t.Context(), root, runmodel.TreeBudget{MaxFiles: 1}); !errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
		t.Fatalf("expected budget rejection, got %v", err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "secret"), filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if d, err := ReviewedBaseline(t.Context(), root, runmodel.TreeBudget{}); err == nil || d != "" {
		t.Fatalf("link must fail without returning a digest, got %q (%v)", d, err)
	}
}
