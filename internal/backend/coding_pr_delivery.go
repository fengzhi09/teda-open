package backend

import (
	"context"
	"encoding/json"
	"errors"

	"teda/internal/codingforge"
	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

type frozenChangeReader interface {
	ReadFrozenChanges(context.Context, runmodel.RunSpec, runmodel.Candidate) (verification.FrozenChanges, error)
}

// 只认原目标当前的交付。用户单独签收同一版本后仍可查看 PR，退回、撤销或重跑均使旧版失效。
func (s *Service) codingPRDelivery(ctx context.Context, g goalbook.Goal, out *uiprotocol.CodingPROut) (codingforge.Candidate, *uiprotocol.Problem) {
	var empty codingforge.Candidate
	if len(g.Deliveries) == 0 || s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return empty, problem(uiprotocol.CodeInvalidState, "等待本目标的编程任务完成并通过独立验收。", false)
	}
	d := g.Deliveries[len(g.Deliveries)-1]
	pending := g.Status == goalbook.GoalActive && d.Review == nil
	accepted := g.Status == goalbook.GoalCompleted && d.Review != nil && d.Review.Decision == goalbook.DeliveryAccepted
	if (!pending && !accepted) || d.Kind != codingDeliveryKind || d.Status != goalbook.DeliveryReady || d.SuiteID != codingSuiteID || d.SuiteRevision != codingSuiteRevision || d.TaskID == "" {
		return empty, problem(uiprotocol.CodeInvalidState, "当前没有可提交的编程交付，请先核对最新目标和交付版本。", false)
	}
	view, err := s.tasks.cfg.Runtime.Get(ctx, d.TaskID)
	if err != nil {
		return empty, deliveryProblem(ctx, err)
	}
	snap := &boardCodingSnapshot{views: map[string]taskruntime.TaskView{d.TaskID: view}}
	_, ws, p := s.codingDeliveryEvidenceTarget(g, d, snap)
	if p != nil {
		return empty, p
	}
	evidence := codingDeliveryReviewEvidence(d)
	review, _, p := s.assessCodingDeliveryEvidence(ctx, g, d, snap, view, ws, uiprotocol.BoardDeliveryReview{Evidence: evidence})
	if p != nil {
		return empty, p
	}
	if p := s.recheckCodingBusinessSuite(ctx, view.CodingSuiteTarget); p != nil {
		return empty, p
	}
	if p := s.verifyBoardReviewArtifacts(ctx, view, *evidence); p != nil {
		return empty, p
	}
	guard, p := s.validateDeliveryGuard(ctx, deliveryGuardInput{
		expectedBackendInstanceID: s.instanceID, taskID: d.TaskID, expectedRun: evidence.RunID,
		expectedGoalID: g.ID, expectedWorkspaceRef: ws.Ref, expectedCandidateID: evidence.CandidateID,
		expectedPatchDigest: evidence.PatchDigest, expectedVerifierDigest: evidence.VerifierDigest,
	})
	if p != nil {
		return empty, p
	}
	reader, ok := s.tasks.cfg.Artifacts.(frozenChangeReader)
	if !ok || guard.dc.CandidateContentDigest == "" || guard.snapshotDigest == "" || guard.snapshotDigest != evidence.SnapshotDigest {
		return empty, problem(uiprotocol.CodeEvidenceUnavailable, "无法核对本次运行的冻结快照和文件内容。", false)
	}
	changes, err := reader.ReadFrozenChanges(ctx, guard.dc.Spec, guard.dc.Candidate)
	if errors.Is(err, verification.ErrUnsupported) {
		return empty, problem(uiprotocol.CodeBudgetExceeded, "工作台仅可提交完整文本变更，当前补丁含二进制文件或超过预览上限。", false)
	}
	if err != nil {
		return empty, deliveryProblem(ctx, err)
	}
	candidate := codingforge.Candidate{
		GoalID: g.ID, TaskID: d.TaskID, RunID: evidence.RunID, CandidateID: evidence.CandidateID,
		PatchDigest: evidence.PatchDigest, VerifierDigest: evidence.VerifierDigest, Title: g.Title,
	}
	candidate.Baseline = make(map[string]string, len(changes.Baseline.Files))
	for _, entry := range changes.Baseline.Files {
		candidate.Baseline[entry.Path] = entry.SHA256
	}
	payload := *out
	payload.Delivery = &uiprotocol.CodingPRDelivery{
		DeliveryID: d.ID, Version: d.Version, TaskID: d.TaskID, RunID: evidence.RunID, CandidateID: evidence.CandidateID,
		PatchDigest: evidence.PatchDigest, ReportDigest: evidence.ReportDigest, VerifierDigest: evidence.VerifierDigest,
		Verdict: evidence.Verdict, Summary: d.Summary,
	}
	payload.Diff = string(changes.Patch)
	for _, path := range changes.Paths {
		before, exists := changes.Before[path]
		after, remains := changes.After[path]
		file := codingforge.File{Path: path, Delete: !remains, Data: after.Data, Executable: after.Mode&0111 != 0}
		file.BeforeSHA256 = candidate.Baseline[path]
		candidate.Files = append(candidate.Files, file)
		kind := "modify"
		if !exists {
			kind = "add"
		} else if !remains {
			kind = "delete"
		}
		payload.Files = append(payload.Files, uiprotocol.CodingPRFile{Path: path, Kind: kind, Before: string(before.Data), After: string(after.Data)})
	}
	// 为托管回执及公共响应头预留空间，避免超过 Dispatch 的 1 MiB 上限后仍发出写请求。
	if raw, err := json.Marshal(payload); err != nil || len(raw) > 960<<10 {
		return empty, problem(uiprotocol.CodeBudgetExceeded, "文件超过编程工作台的完整预览上限，未提交任何内容。", false)
	}
	payload.Binding = review.ReviewDigest
	*out = payload
	return candidate, nil
}
