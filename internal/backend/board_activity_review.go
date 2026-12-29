package backend

import (
	"context"
	"path/filepath"
	"strings"

	"teda/internal/codingsop"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
)

var activityHumanReviewLabels = map[runmodel.VerificationSource][2]string{
	runmodel.VerificationSourceHumanApproved: {"任务人工复核已通过", "查看人工复核及补充要求的独立缺证"},
	runmodel.VerificationSourceHumanRejected: {"任务人工复核已驳回", "查看人工驳回记录和同版机器证据"},
}

func activityTaskReviewSource(view taskruntime.TaskView) runmodel.VerificationSource {
	if review := view.AcceptanceReview; review != nil {
		switch review.Source {
		case runmodel.VerificationSourceHumanApproved, runmodel.VerificationSourceHumanRejected:
			return review.Source
		}
	}
	if view.Failure != nil && view.Failure.Kind == taskruntime.FailureHumanReviewRejected {
		return runmodel.VerificationSourceHumanRejected
	}
	return ""
}

func activityTaskReview(view taskruntime.TaskView, native *taskruntime.RunView) *runmodel.SteerAcceptanceReview {
	review := view.AcceptanceReview
	candidate, result := view.Candidate, view.Verification
	if native == nil || native.GrantEpoch != view.GrantEpoch || review == nil || candidate == nil || result == nil ||
		review.DecidedAt == nil || !review.MachinePassed || !review.MachineVerdict.Known() || review.MachineVerdict == runmodel.VerdictRejected ||
		review.TaskID != runmodel.TaskID(view.ID) || review.TaskID != candidate.Task ||
		review.Run != native.Run || review.Run != candidate.Run || review.GrantEpoch != native.GrantEpoch ||
		review.WorkspaceRoot == "" || filepath.Clean(review.WorkspaceRoot) != filepath.Clean(view.SourceRoot) ||
		review.GoalRevision == "" || review.GoalRevision != codingTaskGoalRevision(view) ||
		review.CandidateID != candidate.ID || review.BaselineDigest != candidate.BaselineDigest || review.TreeDigest != candidate.TreeDigest ||
		review.PatchDigest != candidate.PatchDigest || review.SnapshotDigest != activityCandidateSnapshot(view) ||
		!result.BelongsTo(*candidate) || review.VerifierDigest != result.VerifierDigest || review.VerifierDigest != native.VerifierDigest ||
		runmodel.ValidateSteerAcceptanceReview(review) != nil {
		return nil
	}
	switch {
	case review.Source == runmodel.VerificationSourceHumanApproved && review.Status == runmodel.SteerReviewApproved &&
		review.Decision == "approved" && view.Stage == taskruntime.StageSucceeded:
		return review
	case review.Source == runmodel.VerificationSourceHumanRejected && review.Status == runmodel.SteerReviewRejected &&
		review.Decision == "rejected" && view.Stage == taskruntime.StageVerificationFail:
		return review
	default:
		return nil
	}
}

func (r *boardActivityReader) taskVerificationRows(ctx context.Context, view taskruntime.TaskView, native *taskruntime.RunView, review *runmodel.SteerAcceptanceReview, base activityEvidence, label string) []activityEvidence {
	snapshot := activityCandidateSnapshot(view)
	if activityTaskReviewSource(view) == "" {
		return r.reportRows(ctx, view, native, view.Candidate, view.Verification, snapshot, base, label, false, false)
	}
	if review == nil {
		row := base
		row.Layer, row.Kind, row.Label, row.Status, row.Source = "L3", "independent_verification", label, "missing", "taskruntime.verification"
		row.DelegationID, row.Summary = "", "任务复核证据无法与候选绑定，独立验收结果待核对。"
		return []activityEvidence{row}
	}

	// Human decisions update the task verdict, while the bound artifact still
	// contains the machine verdict for the frozen candidate.
	machine := *view.Verification
	machine.Verdict = review.MachineVerdict
	reportLabel := "既有独立验收"
	if base.Historical {
		reportLabel = "历史独立验收"
	}
	rows := r.reportRows(ctx, view, native, view.Candidate, &machine, snapshot, base, reportLabel, false, true)
	if rows[0].Status == "missing" {
		rows[0].Summary = "运行时记录既有机器验收通过，报告明细无法核对。"
	}

	return append(rows, activityHumanReviewRows(base, review.Source, view.Candidate, review.SnapshotDigest)...)
}

func activityHumanReviewRows(base activityEvidence, source runmodel.VerificationSource, candidate *runmodel.Candidate, snapshot string) []activityEvidence {
	decision := base
	decision.Layer, decision.Kind, decision.Label, decision.Status, decision.Source = "L4", "human_review", "任务人工复核", string(source), "taskruntime.acceptance_review"
	decision.DelegationID = ""
	decision.CandidateID, decision.PatchDigest, decision.SnapshotDigest = string(candidate.ID), candidate.PatchDigest, snapshot
	decision.Summary = activityHumanReviewLabels[source][0] + "。"
	gap := decision
	gap.Layer, gap.Kind, gap.Label, gap.Status = "L3", "review_verification_gap", "补充要求的独立核验", "missing"
	gap.Summary = "补充要求缺少独立机器核验证据。"
	return []activityEvidence{decision, gap}
}

func activityArchivedReview(view taskruntime.TaskView, prior taskruntime.PriorRunEvidence) (runmodel.VerificationSource, runmodel.Verdict) {
	candidate, result := prior.Candidate, prior.Verification
	if !prior.IsCodingRetry() || candidate == nil || result == nil || prior.GrantEpoch != view.GrantEpoch ||
		candidate.Task != runmodel.TaskID(view.ID) || candidate.Run != prior.Run ||
		candidate.PatchDigest != prior.PatchDigest || !result.BelongsTo(*candidate) || result.VerifierDigest != prior.VerifierDigest {
		return "", ""
	}
	if _, human := activityHumanReviewLabels[prior.ReviewSource]; human {
		if prior.MachineVerdict == runmodel.VerdictVerified || prior.MachineVerdict == runmodel.VerdictInconclusive {
			return prior.ReviewSource, prior.MachineVerdict
		}
	}
	// Older histories only retained the composite verdict and its reason.
	// Use those markers to require the bound artifact for a machine conclusion.
	// A free-text reason alone does not establish a human decision.
	if prior.CodingSOPStatus == string(codingsop.StatusHumanApproved) ||
		(prior.Stage == taskruntime.StageVerificationFail && result.Verdict == runmodel.VerdictRejected &&
			strings.HasPrefix(result.Reason, "人工复核驳回：")) {
		return "", runmodel.VerdictInconclusive
	}
	return "", ""
}
