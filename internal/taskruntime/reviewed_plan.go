package taskruntime

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"teda/internal/codingsop"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
)

type reviewedPlanClaim struct {
	Task  string         `json:"task"`
	Run   runmodel.RunID `json:"run"`
	Epoch uint64         `json:"epoch"`
}

// BindReviewedPlan attaches a trusted host receipt after the final task spec is built.
// It does not authorize any operation. Submit claims the receipt atomically and the
// coding approval node checks it against the live run, workspace and verifier.
func BindReviewedPlan(spec *runmodel.TaskSpec, review runmodel.ReviewedCodingPlan) error {
	if spec == nil {
		return fmt.Errorf("%w: missing reviewed task spec", ErrInvalid)
	}
	if spec.CodingSOP != nil && spec.CodingSOP.ReviewedPlan != nil {
		return fmt.Errorf("%w: task already has a reviewed plan", ErrConflict)
	}
	if err := validateReviewedPlan(*spec, review); err != nil {
		return err
	}
	review.AllowedPaths = slices.Clone(review.AllowedPaths)
	review.BoundSpecDigest = reviewedSpecDigest(*spec)
	sop := *spec.CodingSOP
	sop.ReviewedPlan = &review
	spec.CodingSOP = &sop
	return nil
}

// ReviewedPlanDigest checks that the structured plan covers exactly the reviewed file
// list and returns the digest used by the coding SOP.
func ReviewedPlanDigest(plan codingsop.PlanResponse, allowed []string) (string, error) {
	raw, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	proposal, err := parseReviewedPlan(string(raw), allowed)
	if err != nil {
		return "", err
	}
	return proposal.PlanDigest, nil
}

func parseReviewedPlan(raw string, allowed []string) (codingsop.PlanProposal, error) {
	if len(raw) > maxPlanOutputBytes {
		return codingsop.PlanProposal{}, fmt.Errorf("%w: reviewed plan exceeds %d bytes", ErrLimit, maxPlanOutputBytes)
	}
	proposal, err := codingsop.DecodePlanProposal(raw, allowed)
	if err != nil {
		return codingsop.PlanProposal{}, err
	}
	if len(proposal.Plan.TargetFiles) != len(allowed) {
		return codingsop.PlanProposal{}, fmt.Errorf("%w: plan target files differ from the reviewed file list", ErrInvalid)
	}
	for _, p := range allowed {
		if codingsop.IsGitMetadataPath(p) || codingsop.IsSensitiveFileName(path.Base(p)) {
			return codingsop.PlanProposal{}, fmt.Errorf("%w: forbidden reviewed file %q", ErrInvalid, p)
		}
	}
	return proposal, nil
}

func validateReviewedPlan(spec runmodel.TaskSpec, review runmodel.ReviewedCodingPlan) error {
	sop := spec.CodingSOP
	if sop == nil || !sop.Enabled || sop.Approval != nil || sop.PlanJSON != "" {
		return fmt.Errorf("%w: reviewed plan requires an enabled coding SOP without another approval or plan", ErrInvalid)
	}
	if !commandChars.MatchString(review.ReviewRef) || !commandChars.MatchString(review.CommandID) ||
		strings.TrimSpace(review.Approver) == "" || review.IssuedAt.IsZero() {
		return fmt.Errorf("%w: reviewed plan requires a confirmation reference, command, approver and issue time", ErrInvalid)
	}
	if review.NoAdditionalDeadline {
		if !review.ExpiresAt.IsZero() || spec.Deadline > 0 ||
			(spec.Budget != nil && spec.Budget.Enabled && spec.Budget.Deadline != nil && !spec.Budget.Deadline.IsZero()) {
			return fmt.Errorf("%w: reviewed plan without an additional deadline conflicts with a task deadline", ErrInvalid)
		}
	} else if !review.ExpiresAt.After(review.IssuedAt) {
		return fmt.Errorf("%w: reviewed plan requires an explicit validity window", ErrInvalid)
	}
	if review.GoalID == "" || review.GoalID != sop.GoalID ||
		review.GoalRevision == "" || review.GoalRevision != sop.GoalRevision ||
		!filepath.IsAbs(review.WorkspaceRoot) || review.WorkspaceRoot != spec.Workspace.Root {
		return fmt.Errorf("%w: reviewed plan does not bind the exact goal revision and workspace", ErrInvalid)
	}
	if review.VerifierRef == "" || review.VerifierRef != spec.Verification.Ref ||
		review.VerifierDigest == "" || review.VerifierDigest != spec.Verification.Digest {
		return fmt.Errorf("%w: reviewed plan does not bind the exact verifier", ErrInvalid)
	}
	if digest, err := hex.DecodeString(review.BaselineDigest); err != nil || len(digest) != 32 {
		return fmt.Errorf("%w: reviewed plan requires a baseline digest", ErrInvalid)
	}
	proposal, err := parseReviewedPlan(review.PlanJSON, review.AllowedPaths)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if proposal.PlanDigest != review.PlanDigest {
		return fmt.Errorf("%w: reviewed plan digest mismatch", ErrInvalid)
	}
	if err := codingsop.ValidateAllowedPaths(review.AllowedPaths, spec.Verification.AllowedPaths); err != nil {
		return fmt.Errorf("%w: reviewed files exceed verifier scope: %v", ErrInvalid, err)
	}
	if len(sop.AllowedPaths) != 0 {
		if err := codingsop.ValidateAllowedPaths(review.AllowedPaths, sop.AllowedPaths); err != nil {
			return fmt.Errorf("%w: reviewed files exceed coding SOP scope: %v", ErrInvalid, err)
		}
	}
	return nil
}

func reviewedSpecDigest(spec runmodel.TaskSpec) string {
	spec = normalizeSubmitSpec(spec)
	sop := *spec.CodingSOP
	sop.ReviewedPlan = nil
	spec.CodingSOP = &sop
	return argsDigest(spec)
}

// ReviewedRunInputs reads the original user-reviewed plan and its public goal assertions.
func (rt *Runtime) ReviewedRunInputs(ctx context.Context, taskID string, run runmodel.RunID, revision, epoch uint64) (runmodel.ReviewedCodingPlan, []goalcheck.Assertion, error) {
	if err := ctx.Err(); err != nil {
		return runmodel.ReviewedCodingPlan{}, nil, err
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil || t.Revision != revision || t.GrantEpoch != epoch || !t.Stage.Terminal() || t.Stage == StageCanceled ||
		t.Active != nil || t.LastRun == nil || t.LastRun.Spec.Run != run || t.LastRun.Spec.GrantEpoch != epoch {
		return runmodel.ReviewedCodingPlan{}, nil, ErrRevision
	}
	spec := t.LastRun.Spec
	sop := spec.Spec.CodingSOP
	if sop == nil || sop.ReviewedPlan == nil || spec.Spec.SteerAcceptance != nil || spec.Attempt != 1 {
		return runmodel.ReviewedCodingPlan{}, nil, ErrUnavailable
	}
	plan := *sop.ReviewedPlan
	if rt.st.ReviewedPlans[plan.ReviewRef] != (reviewedPlanClaim{Task: taskID, Run: run, Epoch: epoch}) || plan.CommandID != string(spec.Command) {
		return runmodel.ReviewedCodingPlan{}, nil, ErrRevision
	}
	plan.AllowedPaths = slices.Clone(plan.AllowedPaths)
	return plan, runmodel.CloneGoalAssertions(spec.Spec.Verification.GoalAssertions), nil
}

// ReviewedBaseline snapshots the contents of a host-authorized workspace root
// using the coding SOP's tree limits. Only the content digest leaves this call.
func ReviewedBaseline(ctx context.Context, root string, budget runmodel.TreeBudget) (string, error) {
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%w: reviewed workspace root must be absolute", ErrInvalid)
	}
	if err := budget.Validate(); err != nil {
		return "", err
	}
	files, err := scanWorkspaceDir(ctx, root, budget)
	if err != nil {
		return "", err
	}
	snapshot, err := codingsop.BuildBaselineSnapshot(root, files)
	return snapshot.Digest, err
}

// ReviewedBaseline uses the runtime's configured copy limits.
// 受保护原工程必须走独立逐根投影，旧审核入口拒绝。
func (rt *Runtime) ReviewedBaseline(ctx context.Context, root string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%w: reviewed workspace root must be absolute", ErrInvalid)
	}
	rule, overlap, err := rt.protectedProjectRuleFor(root)
	if err != nil {
		return "", err
	}
	if overlap {
		return "", fmt.Errorf("%w: protected project %s requires verified isolation projection before reviewed baseline", ErrUnavailable, rule.Root)
	}
	return ReviewedBaseline(ctx, root, rt.cfg.TreeBudget)
}

// SetReviewedPlanGuard installs the host's current goal and suite authorization
// check. Reviewed runs require the check at approval and subsequent SOP nodes.
func (rt *Runtime) SetReviewedPlanGuard(guard func(context.Context, runmodel.RunSpec) error) {
	rt.steerHookMu.Lock()
	defer rt.steerHookMu.Unlock()
	rt.reviewedPlanGuard = guard
}

func (s *sopSession) checkReviewedPlan(ctx context.Context) error {
	if err := s.rt.checkReviewedPlanTime(s.spec); err != nil {
		return err
	}
	review := s.sopCfg.ReviewedPlan
	s.rt.mu.Lock()
	claim := s.rt.st.ReviewedPlans[review.ReviewRef]
	s.rt.mu.Unlock()
	want := reviewedPlanClaim{Task: s.taskID, Run: s.spec.Run, Epoch: s.spec.GrantEpoch}
	if claim != want || s.spec.Attempt != 1 || string(s.spec.Command) != review.CommandID {
		return fmt.Errorf("%w: reviewed plan authorization does not belong to this run and grant epoch", ErrRevision)
	}
	s.rt.steerHookMu.RLock()
	guard := s.rt.reviewedPlanGuard
	s.rt.steerHookMu.RUnlock()
	if guard == nil {
		return fmt.Errorf("%w: host authorization check for reviewed plans is unavailable", ErrUnavailable)
	}
	guardCtx, cancel := ctxWithWorkerStop(ctx, s.w, 0)
	defer cancel()
	_, err := runBoundedSOPCall(s, guardCtx, cancel, "reviewed plan authorization", func() (struct{}, error) {
		return struct{}{}, guard(guardCtx, cloneRunSpec(s.spec))
	})
	if err != nil {
		return err
	}
	return s.rt.checkReviewedPlanTime(s.spec)
}

func (s *sopSession) approveReviewedPlan(ctx context.Context, req codingsop.ApprovalRequest) (codingsop.ApprovalDecision, error) {
	review := s.sopCfg.ReviewedPlan
	if req.RunID != string(s.spec.Run) || review.GoalID != s.sopCfg.GoalID ||
		review.GoalRevision != req.Goal.GoalRevision || review.WorkspaceRoot != s.origSourceRoot ||
		req.WorkspaceRef != s.spec.Spec.Workspace.Root ||
		review.BaselineDigest != req.BaselineDigest || review.PlanDigest != req.Plan.PlanDigest ||
		review.VerifierRef != req.Verifier.ID || review.VerifierDigest != req.Verifier.Version ||
		len(review.AllowedPaths) != len(req.Plan.Plan.TargetFiles) ||
		codingsop.ValidateAllowedPaths(req.Plan.Plan.TargetFiles, review.AllowedPaths) != nil {
		return codingsop.ApprovalDecision{}, fmt.Errorf("%w: reviewed plan, workspace, baseline, goal or verifier changed", ErrRevision)
	}
	if err := s.checkReviewedPlan(ctx); err != nil {
		return codingsop.ApprovalDecision{}, err
	}
	if err := s.checkActiveNode(ctx, "approve"); err != nil {
		return codingsop.ApprovalDecision{}, err
	}
	return codingsop.ApprovalDecision{
		Approved:             true,
		Approver:             review.Approver,
		ExpiresAt:            review.ExpiresAt,
		NoAdditionalDeadline: review.NoAdditionalDeadline,
	}, nil
}

func claimReviewedPlan(st *persisted, spec runmodel.RunSpec, now time.Time) error {
	sop := spec.Spec.CodingSOP
	if sop == nil || sop.ReviewedPlan == nil {
		return nil
	}
	review := sop.ReviewedPlan
	if _, ok := st.ReviewedPlans[review.ReviewRef]; ok {
		return fmt.Errorf("%w: reviewed plan confirmation already used", ErrConflict)
	}
	if err := reviewedPlanValidAt(review, now); err != nil {
		return err
	}
	if st.ReviewedPlans == nil {
		st.ReviewedPlans = make(map[string]reviewedPlanClaim)
	}
	st.ReviewedPlans[review.ReviewRef] = reviewedPlanClaim{Task: string(spec.Task), Run: spec.Run, Epoch: spec.GrantEpoch}
	return nil
}

func (rt *Runtime) checkReviewedPlanTime(spec runmodel.RunSpec) error {
	if sop := spec.Spec.CodingSOP; sop != nil && sop.ReviewedPlan != nil {
		return reviewedPlanValidAt(sop.ReviewedPlan, rt.now())
	}
	return nil
}

func reviewedPlanValidAt(review *runmodel.ReviewedCodingPlan, now time.Time) error {
	if review.IssuedAt.IsZero() || now.Before(review.IssuedAt) ||
		(!review.NoAdditionalDeadline && !now.Before(review.ExpiresAt)) ||
		(review.NoAdditionalDeadline && !review.ExpiresAt.IsZero()) {
		return fmt.Errorf("%w: reviewed plan authorization is outside its validity window", ErrConflict)
	}
	return nil
}
