package taskruntime

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
	"teda/internal/verification"
)

var deliveryRequiredSOPChecks = [...]string{"behavior", "spec", "standards"}

// DeliveryContext 描述任务当前已封存运行的受信交付上下文（仅供服务端内部调用，严禁将宿主路径暴露给网页或客户端）。
type DeliveryContext struct {
	TaskID                 string
	Revision               uint64
	GrantEpoch             uint64
	Stage                  Stage
	IsCodingSOP            bool
	CodingGoalID           string
	CodingGoalRevision     string
	SourceRoot             string // 原始工程根目录（只读核验基线漂移与零写回，绝不写入、绝不外泄）
	TaskDir                string // 私有运行目录（仅内核内部核验，绝不外泄）
	Spec                   runmodel.RunSpec
	Candidate              runmodel.Candidate
	Verification           *runmodel.VerificationResult
	CodingSOP              *CodingSOPSummary
	CandidateContentDigest string
	Deliverable            bool
	// ReadOnlyCandidate 表示该冻结候选允许只读取件（现有可交付态，或终态待人工复核且原机器检查真实通过）。
	// 只影响只读取件资格，绝不改变 Deliverable、复核/签收或交付复测条件。
	ReadOnlyCandidate bool
}

// DeliveryVerifyRequest 是 VerifyDeliveryInIsolatedCopy 的受信入参，所有路径均从内核状态解析。
type DeliveryVerifyRequest struct {
	TaskID                 string
	ExpectedRun            runmodel.RunID
	ExpectedCandidateID    runmodel.ArtifactID
	ExpectedPatchDigest    string
	ExpectedVerifierDigest string
	ApplyID                string
	ReuseFrozenCopy        bool
}

func cloneRunSpec(in runmodel.RunSpec) runmodel.RunSpec {
	cp := in
	cp.Spec.Workspace.ReadOnly = slices.Clone(in.Spec.Workspace.ReadOnly)
	cp.Spec.Runtime = cloneRuntimeProfile(in.Spec.Runtime)
	cp.Spec.Verification = cloneVerifierProfile(in.Spec.Verification)
	cp.Spec.Budget = in.Spec.Budget.Clone()
	if in.Spec.CodingSOP != nil {
		sop := *in.Spec.CodingSOP
		sop.Exclusions = slices.Clone(in.Spec.CodingSOP.Exclusions)
		sop.AllowedPaths = slices.Clone(in.Spec.CodingSOP.AllowedPaths)
		sop.AnswerRefs = slices.Clone(in.Spec.CodingSOP.AnswerRefs)
		sop.Rules = slices.Clone(in.Spec.CodingSOP.Rules)
		if in.Spec.CodingSOP.Approval != nil {
			ap := *in.Spec.CodingSOP.Approval
			ap.AllowedPaths = slices.Clone(in.Spec.CodingSOP.Approval.AllowedPaths)
			sop.Approval = &ap
		}
		if in.Spec.CodingSOP.ReviewedPlan != nil {
			review := *in.Spec.CodingSOP.ReviewedPlan
			review.AllowedPaths = slices.Clone(review.AllowedPaths)
			sop.ReviewedPlan = &review
		}
		cp.Spec.CodingSOP = &sop
	}
	if in.Spec.SteerAcceptance != nil {
		sa := *in.Spec.SteerAcceptance
		sa.Assertions = runmodel.CloneAcceptanceAssertions(in.Spec.SteerAcceptance.Assertions)
		sa.PendingSteerIDs = slices.Clone(in.Spec.SteerAcceptance.PendingSteerIDs)
		cp.Spec.SteerAcceptance = &sa
	}
	return cp
}

func isTaskDeliverable(t *taskRecord, r *runRecord) bool {
	if t == nil || r == nil || t.Stage != StageSucceeded || t.Active != nil {
		return false
	}
	if t.Candidate == nil || t.Candidate.Task != runmodel.TaskID(t.ID) || t.Candidate.Run != r.Spec.Run {
		return false
	}
	if t.Verification == nil || t.Verification.Candidate != t.Candidate.ID ||
		t.Verification.Run != t.Candidate.Run || t.Verification.Verdict != runmodel.VerdictVerified {
		return false
	}
	if isCodingSOPTask(t) {
		sop := t.CodingSOP
		if sop == nil || sop.Status != codingsop.StatusPassed || !sop.Deliverable || sop.AutoMerged {
			return false
		}
		if strings.TrimSpace(sop.SnapshotDigest) == "" || strings.TrimSpace(sop.PatchDigest) == "" {
			return false
		}
		if sop.PatchDigest != t.Candidate.PatchDigest {
			return false
		}
		for _, kind := range deliveryRequiredSOPChecks {
			chk := sop.Checks[kind]
			if chk == nil || chk.Status != codingsop.CheckStatusPass {
				return false
			}
			if chk.SnapshotDigest != sop.SnapshotDigest || chk.PatchDigest != sop.PatchDigest {
				return false
			}
		}
	}
	return true
}

// isTaskPendingReviewReadable 判断任务是否处于终态待人工复核且原三项检查真实通过、绑定同一冻结候选。
// 过期、已决定、被替代或检查未真实通过的复核态一律不授予只读资格。
func isTaskPendingReviewReadable(t *taskRecord, r *runRecord, now time.Time) bool {
	if t == nil || r == nil || t.Stage != StagePendingReview || t.Active != nil || t.LastRun != r {
		return false
	}
	cand := t.Candidate
	if cand == nil || cand.Task != runmodel.TaskID(t.ID) || cand.Run != r.Spec.Run ||
		!verification.IsSHA256Hex(cand.PatchDigest) || strings.TrimSpace(cand.TreeDigest) == "" || strings.TrimSpace(cand.BaselineDigest) == "" {
		return false
	}
	ver := t.Verification
	if ver == nil || ver.Candidate != cand.ID || ver.Run != cand.Run {
		return false
	}
	rev := t.AcceptanceReview
	if rev == nil || rev.Status != runmodel.SteerReviewPending || rev.TaskID != runmodel.TaskID(t.ID) ||
		rev.Run != r.Spec.Run || rev.CandidateID != cand.ID || rev.PatchDigest != cand.PatchDigest ||
		rev.TreeDigest != "" && rev.TreeDigest != cand.TreeDigest ||
		rev.BaselineDigest != "" && rev.BaselineDigest != cand.BaselineDigest {
		return false
	}
	if rev.ExpiresAt.IsZero() || !rev.ExpiresAt.After(now) {
		return false
	}
	if !steerReviewMachineChecksPassed(rev, ver, t.CodingSOP) {
		return false
	}
	sop := t.CodingSOP
	if sop == nil || strings.TrimSpace(sop.SnapshotDigest) == "" || strings.TrimSpace(sop.PatchDigest) == "" ||
		sop.PatchDigest != cand.PatchDigest || sop.AutoMerged || sop.ReleaseRef == "" && sop.Status != codingsop.StatusPendingReview {
		return false
	}
	if sop.Status == codingsop.StatusPassed || sop.Status == codingsop.StatusHumanApproved {
		// 已可交付态由 isTaskDeliverable 决定，这里不额外放宽。
		return false
	}
	if sop.Status != codingsop.StatusPendingReview {
		return false
	}
	beh := sop.Checks["behavior"]
	if beh == nil || (beh.Status != codingsop.CheckStatusPass && beh.Status != codingsop.CheckStatusPendingReview) ||
		beh.SnapshotDigest != sop.SnapshotDigest || beh.PatchDigest != sop.PatchDigest {
		return false
	}
	if beh.Status == codingsop.CheckStatusPendingReview && rev.MachinePassed != true {
		return false
	}
	return true
}

// DeliveryContext 返回任务当前运行的受信交付上下文，并校验运行绑定与已封存候选完整性。
// 若任务不存在、尚无已封存候选、处于活跃未完成态或期望运行与当前运行不符，一律拒绝。
func (rt *Runtime) DeliveryContext(ctx context.Context, taskID string, expectedRun runmodel.RunID) (DeliveryContext, error) {
	if err := ctx.Err(); err != nil {
		return DeliveryContext{}, err
	}
	if !goalID.MatchString(taskID) {
		return DeliveryContext{}, fmt.Errorf("%w: invalid task id", ErrInvalid)
	}
	rt.mu.Lock()
	if rt.closing {
		rt.mu.Unlock()
		return DeliveryContext{}, ErrClosed
	}
	t := rt.st.Tasks[taskID]
	if t == nil {
		rt.mu.Unlock()
		return DeliveryContext{}, ErrNotFound
	}
	r := t.Active
	if r == nil {
		r = t.LastRun
	}
	if r == nil {
		rt.mu.Unlock()
		return DeliveryContext{}, fmt.Errorf("%w: task has no run", ErrStage)
	}
	if expectedRun != "" && r.Spec.Run != expectedRun {
		rt.mu.Unlock()
		return DeliveryContext{}, fmt.Errorf("%w: expected run %s does not match current run %s", ErrRevision, expectedRun, r.Spec.Run)
	}
	if t.Candidate == nil || t.Candidate.Task != runmodel.TaskID(t.ID) || t.Candidate.Run != r.Spec.Run {
		rt.mu.Unlock()
		return DeliveryContext{}, fmt.Errorf("%w: current run has no bound frozen candidate", ErrStage)
	}
	dc := DeliveryContext{
		TaskID:                 t.ID,
		Revision:               t.Revision,
		GrantEpoch:             t.GrantEpoch,
		Stage:                  t.Stage,
		IsCodingSOP:            isCodingSOPTask(t),
		CodingGoalID:           codingGoalIDOf(t),
		CodingGoalRevision:     codingGoalRevOf(t),
		SourceRoot:             t.Spec.Workspace.Root,
		TaskDir:                r.TaskDir,
		Spec:                   cloneRunSpec(r.Spec),
		Candidate:              *t.Candidate,
		CodingSOP:              cloneCodingSOPSummary(t.CodingSOP),
		CandidateContentDigest: t.CandidateContentDigest,
		Deliverable:            isTaskDeliverable(t, r),
		ReadOnlyCandidate:      isTaskDeliverable(t, r) || isTaskPendingReviewReadable(t, r, rt.now()),
	}
	if t.Verification != nil {
		v := *t.Verification
		dc.Verification = &v
	}
	rt.mu.Unlock()

	if err := verifyFrozenCandidateIntegrity(ctx, dc.TaskDir, dc.Spec.Spec.Workspace.Root, dc.CandidateContentDigest, rt.cfg.TreeBudget); err != nil {
		return DeliveryContext{}, fmt.Errorf("%w: %v", verification.ErrTampered, err)
	}
	return dc, nil
}

// VerifyDeliveryInIsolatedCopy 严格核对任务可交付态与运行/候选/摘要绑定后，
// 委托 DeliveryApplier 在独立副本上应用冻结补丁、复测并产出报告，保留原验收结论且绝不写回原工程。
func (rt *Runtime) VerifyDeliveryInIsolatedCopy(
	ctx context.Context,
	req DeliveryVerifyRequest,
	applier verification.DeliveryApplier,
) (verification.DeliveryApplyResult, error) {
	if applier == nil {
		if a, ok := rt.ver.(verification.DeliveryApplier); ok {
			applier = a
		}
	}
	if applier == nil {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: delivery applier unavailable", ErrUnavailable)
	}
	dc, err := rt.DeliveryContext(ctx, req.TaskID, req.ExpectedRun)
	if err != nil {
		return verification.DeliveryApplyResult{}, err
	}
	if !dc.Deliverable {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: task %s is not in a verified deliverable state (stage=%s)", ErrStage, dc.TaskID, dc.Stage)
	}
	if req.ExpectedCandidateID != "" && req.ExpectedCandidateID != dc.Candidate.ID {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: expected candidate %s does not match %s", ErrRevision, req.ExpectedCandidateID, dc.Candidate.ID)
	}
	if req.ExpectedPatchDigest != "" && req.ExpectedPatchDigest != dc.Candidate.PatchDigest {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: expected patch digest mismatch", ErrRevision)
	}
	verDigest := strings.TrimSpace(dc.Spec.Spec.Verification.Digest)
	if dc.Verification != nil && strings.TrimSpace(dc.Verification.VerifierDigest) != "" {
		verDigest = strings.TrimSpace(dc.Verification.VerifierDigest)
	}
	if req.ExpectedVerifierDigest != "" && req.ExpectedVerifierDigest != verDigest {
		return verification.DeliveryApplyResult{}, fmt.Errorf("%w: expected verifier digest mismatch", ErrRevision)
	}

	return applier.ApplyAndRetest(ctx, verification.DeliveryApplyRequest{
		Spec:                   dc.Spec,
		Candidate:              dc.Candidate,
		OriginalSourceRoot:     dc.SourceRoot,
		ExpectedPatchDigest:    dc.Candidate.PatchDigest,
		ExpectedVerifierDigest: verDigest,
		ApplyID:                req.ApplyID,
		ReuseFrozenCopy:        req.ReuseFrozenCopy,
	})
}
