package taskruntime

import (
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

func samplePendingReviewTask(now time.Time) (*taskRecord, *runRecord) {
	runID := runmodel.RunID("r-0123456789abcdef")
	candID := runmodel.ArtifactID("cand-0123456789abcdef0123456789abcdef")
	patch := "1111111111111111111111111111111111111111111111111111111111111111"
	tree := "2222222222222222222222222222222222222222222222222222222222222222"
	snap := "3333333333333333333333333333333333333333333333333333333333333333"
	base := "4444444444444444444444444444444444444444444444444444444444444444"
	ver := "5555555555555555555555555555555555555555555555555555555555555555"
	r := &runRecord{Spec: runmodel.RunSpec{Run: runID}}
	cand := &runmodel.Candidate{ID: candID, Task: runmodel.TaskID("t-0123456789abcdef"), Run: runID, Baseline: "base", BaselineDigest: base, TreeDigest: tree, PatchDigest: patch}
	t := &taskRecord{
		ID: "t-0123456789abcdef", Stage: StagePendingReview, LastRun: r, Candidate: cand,
		Verification: &runmodel.VerificationResult{Candidate: candID, Run: runID, Verdict: runmodel.VerdictInconclusive, Reason: steerPendingVerificationReason, VerifierDigest: ver},
		CodingSOP: &CodingSOPSummary{ReleaseRef: "rel", Status: codingsop.StatusPendingReview, SnapshotDigest: snap, PatchDigest: patch,
			Checks: map[string]*codingsop.CheckReport{
				"behavior":  {CheckKind: "behavior", Status: codingsop.CheckStatusPendingReview, SnapshotDigest: snap, PatchDigest: patch},
				"spec":      {CheckKind: "spec", Status: codingsop.CheckStatusPass, SnapshotDigest: snap, PatchDigest: patch},
				"standards": {CheckKind: "standards", Status: codingsop.CheckStatusPass, SnapshotDigest: snap, PatchDigest: patch},
			}},
		AcceptanceReview: &runmodel.SteerAcceptanceReview{Status: runmodel.SteerReviewPending, TaskID: runmodel.TaskID("t-0123456789abcdef"), Run: runID,
			CandidateID: candID, PatchDigest: patch, TreeDigest: tree, BaselineDigest: base, VerifierDigest: ver, MachinePassed: true, MachineVerdict: runmodel.VerdictVerified, ExpiresAt: now.Add(time.Hour)},
	}
	return t, r
}

func TestPendingReviewReadableRequiresBoundCandidateAndActiveReview(t *testing.T) {
	now := time.Now()
	task, run := samplePendingReviewTask(now)
	if !isTaskPendingReviewReadable(task, run, now) {
		t.Fatal("qualified pending-review candidate must be readable")
	}
	// 过期复核不得读取。
	if isTaskPendingReviewReadable(task, run, now.Add(2*time.Hour)) {
		t.Fatal("expired pending review must be rejected")
	}
	// 不同候选/补丁或非终态复核不得读取。
	task.Candidate = &runmodel.Candidate{ID: "cand-ffffffffffffffffffffffffffffffff", Task: "t-0123456789abcdef", Run: run.Spec.Run, PatchDigest: task.Candidate.PatchDigest, TreeDigest: task.Candidate.TreeDigest, BaselineDigest: task.Candidate.BaselineDigest}
	if isTaskPendingReviewReadable(task, run, now) {
		t.Fatal("different candidate must be rejected")
	}
	task, run = samplePendingReviewTask(now)
	task.Stage = StageFailed
	if isTaskPendingReviewReadable(task, run, now) {
		t.Fatal("failed task must be rejected")
	}
	task, run = samplePendingReviewTask(now)
	task.AcceptanceReview.Status = runmodel.SteerReviewRejected
	if isTaskPendingReviewReadable(task, run, now) {
		t.Fatal("decided review must be rejected")
	}
	task, run = samplePendingReviewTask(now)
	task.CodingSOP.Checks["spec"].Status = codingsop.CheckStatusPendingReview
	if isTaskPendingReviewReadable(task, run, now) {
		t.Fatal("incomplete original checks must be rejected")
	}
}
