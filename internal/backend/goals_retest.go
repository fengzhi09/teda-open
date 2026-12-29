package backend

import (
	"context"
	"reflect"
	"slices"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/uiprotocol"
)

const goalRetestNotice = "本次沿用原目标已批准的交付文件、检查原文与预期值。顾问建议仅用于修正步骤；本轮需要重新授权。"

type goalRetestBasis struct {
	assertions  []goalcheck.Assertion
	baseline    string
	profileRef  string
	workspace   string
	verifierRef string
	verifier    string
}

func (s *Service) readGoalRetestBasis(ctx context.Context, g goalbook.Goal, id string) (goalRetestBasis, *uiprotocol.Problem) {
	scope := uiprotocol.OptimizationScope{ExpectedBackendInstanceID: s.instanceID, WorkspaceID: s.boardWorkspaceID(), GoalID: g.ID}
	selected, p := s.loadOptimizationSelection(ctx, scope, id)
	if p != nil {
		return goalRetestBasis{}, p
	}
	if selected.Selection.GoalRevision != g.Revision || selected.Evidence.SpecRevision != g.SpecRevision {
		return goalRetestBasis{}, optimizationChanged()
	}
	e := selected.Evidence
	view, p := s.tasks.loadTask(ctx, e.Source.TaskID)
	if p != nil {
		return goalRetestBasis{}, p
	}
	plan, assertions, err := s.tasks.cfg.Runtime.ReviewedRunInputs(ctx, view.ID, runmodel.RunID(e.Source.Run), e.Source.Revision, e.Source.GrantEpoch)
	if err != nil || len(assertions) == 0 || !slices.Equal(plan.AllowedPaths, goalcheck.AssertionPaths(assertions)) {
		return goalRetestBasis{}, problem(uiprotocol.CodeEvidenceUnavailable, "原运行缺少可重新核对的公开验收与文件授权，请单独审阅新方案。", false)
	}
	command, ok := strings.CutPrefix(view.CodingInvocationID, "coding:")
	if !ok || plan.CommandID != command || view.LastRun == nil || string(view.LastRun.Run) != e.Source.Run ||
		plan.GoalID != g.ID || plan.WorkspaceRoot != view.SourceRoot || plan.VerifierDigest != e.VerifierDigest {
		return goalRetestBasis{}, optimizationChanged()
	}
	receipt, found, p := s.loadGoalStartReceipt(command)
	if p != nil {
		return goalRetestBasis{}, p
	}
	if !found || !receipt.Completed || receipt.Review == nil || receipt.GoalID != g.ID || receipt.TaskID != view.ID ||
		receipt.WorkspaceID != scope.WorkspaceID || receipt.VerifierDigest != e.VerifierDigest ||
		receipt.Review.SuiteGrant != e.SuiteGrant || receipt.Review.SuiteDigest != goalReviewHash(e.SuiteTarget) ||
		receipt.Review.Plan.ReviewRef != plan.ReviewRef || receipt.Review.Plan.PlanDigest != plan.PlanDigest ||
		receipt.Review.Plan.BaselineDigest != plan.BaselineDigest || !slices.Equal(receipt.Review.Plan.AllowedPaths, plan.AllowedPaths) {
		return goalRetestBasis{}, optimizationChanged()
	}
	return goalRetestBasis{assertions: assertions, baseline: plan.BaselineDigest, profileRef: view.LastRun.ProfileRef,
		workspace: e.WorkspaceRef, verifierRef: view.VerifierRef, verifier: e.VerifierDigest}, nil
}

func goalRetestDraft(g goalbook.Goal) (uiprotocol.GoalStartDraft, *uiprotocol.Problem) {
	return mergeReviewedGoalDraft(g, uiprotocol.GoalStartDraft{Title: g.Title, Objective: g.Objective})
}

func (basis goalRetestBasis) keepsRegistration(profile, workspace, verifier string) bool {
	return (profile == "" || profile == basis.profileRef) && (workspace == "" || workspace == basis.workspace) &&
		(verifier == "" || verifier == basis.verifierRef)
}

func (s *Service) checkGoalRetestStart(ctx context.Context, g goalbook.Goal, req *preparedGoalStart, id string) (string, *uiprotocol.Problem) {
	basis, p := s.readGoalRetestBasis(ctx, g, id)
	if p != nil {
		return "", p
	}
	draft, p := goalRetestDraft(g)
	if p != nil {
		return "", p
	}
	if !reflect.DeepEqual(draft, req.draft) || goalReviewAssertionDigest(req.assertions) != goalReviewAssertionDigest(basis.assertions) ||
		!basis.keepsRegistration(req.profileRef, req.workspaceRef, req.verifierRef) {
		return "", problem(uiprotocol.CodePlanMismatch, "复测仅能使用原批准的目标、交付文件及独立检查。", false)
	}
	return basis.verifier, nil
}

func goalRetestVerifierDigestMatches(original, computed string) *uiprotocol.Problem {
	if original == "" || computed == "" || original != computed {
		return problem(uiprotocol.CodePlanMismatch, "复测仅能使用原批准的目标、交付文件及独立检查。", false)
	}
	return nil
}

func projectGoalRetestAssertions(assertions []goalcheck.Assertion) []uiprotocol.ChatGoalAssertion {
	out := make([]uiprotocol.ChatGoalAssertion, 0, len(assertions))
	for _, assertion := range assertions {
		out = append(out, uiprotocol.ChatGoalAssertion{Kind: assertion.Kind, Name: assertion.Name, Path: assertion.Path,
			Text: assertion.Text, JSONPath: assertion.JSONPath, Value: assertion.Value})
	}
	return out
}
