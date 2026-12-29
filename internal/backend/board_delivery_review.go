package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const (
	codingDeliveryKind        = "coding_patch"
	codingSnapshotArtifact    = "snapshot"
	codingReviewEvidenceScope = "独立验收只覆盖这版冻结补丁及报告列出的检查。请逐项核对原目标、约束和验收条件，确认报告未覆盖的要求是否满足。"
)

type nativeBoardReviewKey struct{}

func boardReviewProjectionEnabled(ctx context.Context) bool {
	optedIn, nativeHTTP := ctx.Value(nativeBoardReviewKey{}).(bool)
	return responseViewOf(ctx) != viewLegacy && (!nativeHTTP || optedIn)
}

func (s *Service) boardReviewDelivery(
	ctx context.Context, st *goalbook.Store, args uiprotocol.BoardApplyArgs, meta goalbook.CommandMeta, goalID, action string,
) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	in := goalbook.ReviewDeliveryInput{
		CommandMeta: meta, GoalID: goalID, DeliveryID: strings.TrimSpace(args.DeliveryID),
		DeliveryVersion: args.DeliveryVersion, Decision: goalbook.DeliveryAccepted,
		Reason: strings.TrimSpace(args.Reason), ReviewDigest: strings.TrimSpace(args.ReviewDigest),
		CheckedCriteria: args.CheckedCriteria,
	}
	if action == uiprotocol.BoardActionReturnDelivery {
		in.Decision = goalbook.DeliveryReturned
		if in.Reason == "" {
			return uiprotocol.BoardOut{}, taskInvalid("请填写退回原因。")
		}
	}
	if goalID == "" || in.DeliveryID == "" || meta.ExpectedRevision == 0 || in.DeliveryVersion < 1 ||
		!verification.IsSHA256Hex(in.ReviewDigest) || len(in.Reason) > 4096 {
		return uiprotocol.BoardOut{}, taskInvalid("请提供有效的目标修订、交付版本和核对摘要。退回原因最多 4096 字节。")
	}

	rec, prob := s.commitBoardDeliveryReview(ctx, st, in)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	receipt := &uiprotocol.BoardReceipt{
		CommandID: rec.CommandID, Operation: rec.Operation, TargetID: rec.TargetID,
		ResultID: rec.ResultID, Revision: rec.Revision, Replayed: rec.Replayed, Summary: rec.Summary,
	}
	checks := s.verifyBoardPresalesDeliveries(ctx, st, "", goalID, true)
	return s.projectBoard(ctx, st, "", "", true, receipt, s.snapshotBoardCodingGoals(ctx, st), checks)
}

func (s *Service) commitBoardDeliveryReview(
	ctx context.Context, st *goalbook.Store, in goalbook.ReviewDeliveryInput,
) (goalbook.CommandReceipt, *uiprotocol.Problem) {
	// 同一目标的任务重开、续跑、关联与终态写回共用这把锁。
	unlock := lockCodingGoal(s.boardWorkspaceID() + ":" + in.GoalID)
	defer unlock()
	var rec goalbook.CommandReceipt
	g, err := st.GetGoal(in.GoalID)
	if err != nil {
		return rec, boardProblem(err)
	}
	idx := slices.IndexFunc(g.Deliveries, func(d goalbook.Delivery) bool { return d.ID == in.DeliveryID })
	if idx < 0 {
		return rec, problem(uiprotocol.CodeNotFound, "原目标中找不到指定交付。", false)
	}
	d := g.Deliveries[idx]
	if d.Kind == goalbook.PresalesDraftKind {
		return s.commitPresalesDeliveryReview(ctx, st, in)
	}
	in.TaskID = d.TaskID
	if d.Kind != codingDeliveryKind || in.TaskID == "" {
		return rec, problem(uiprotocol.CodeInvalidState, "此操作仅适用于原目标的受管编程交付。", false)
	}
	_, rec, err = st.ReplayDeliveryReview(in)
	if err == nil {
		return rec, nil
	}
	if !errors.Is(err, goalbook.ErrNotFound) {
		return rec, boardProblem(err)
	}
	if g.Revision != in.ExpectedRevision || d.Version != in.DeliveryVersion {
		return rec, errBoardRevisionMismatch()
	}
	snap := &boardCodingSnapshot{views: map[string]taskruntime.TaskView{}}
	if s.tasks != nil && s.tasks.cfg.Runtime != nil {
		view, err := s.tasks.cfg.Runtime.Get(ctx, d.TaskID)
		if err == nil {
			snap.views[d.TaskID] = view
		}
	}
	review, criteria, blocked := s.assessCodingDeliveryReview(ctx, g, d, snap)
	if !review.CanReturn {
		return rec, blocked
	}
	if review.ReviewDigest != in.ReviewDigest {
		return rec, problem(uiprotocol.CodeRevisionMismatch, "交付核对依据已变化，请刷新原目标。", false)
	}
	if prob := s.recheckCodingBusinessSuite(ctx, snap.views[d.TaskID].CodingSuiteTarget); prob != nil {
		return rec, prob
	}
	if in.Decision == goalbook.DeliveryAccepted {
		if blocked != nil {
			return rec, blocked
		}
		if prob := s.verifyBoardReviewArtifacts(ctx, snap.views[d.TaskID], *review.Evidence); prob != nil {
			return rec, prob
		}
		guard, prob := s.validateDeliveryGuard(ctx, deliveryGuardInput{
			taskID: d.TaskID, expectedRun: review.Evidence.RunID, expectedGoalID: g.ID,
			expectedCandidateID: review.Evidence.CandidateID, expectedPatchDigest: review.Evidence.PatchDigest,
			expectedVerifierDigest: review.Evidence.VerifierDigest,
		})
		if prob != nil {
			return rec, prob
		}
		if guard.dc.CandidateContentDigest == "" || guard.snapshotDigest != review.Evidence.SnapshotDigest {
			return rec, problem(uiprotocol.CodeEvidenceUnavailable, "冻结候选缺少可信的内容摘要，或快照记录已变化。", false)
		}
	}
	if err := ctx.Err(); err != nil {
		return rec, mapError(ctx, err, "交付核对未提交。")
	}
	in.Criteria = criteria
	_, rec, err = st.ReviewDelivery(in)
	if err != nil {
		return rec, boardProblem(err)
	}
	return rec, nil
}

func (s *Service) projectBoardDeliveryReviews(
	ctx context.Context, g goalbook.Goal, projected *uiprotocol.BoardGoal, snap *boardCodingSnapshot, checkArtifacts bool,
) {
	for i, d := range g.Deliveries {
		if d.Kind != codingDeliveryKind {
			continue
		}
		if d.Review != nil {
			projected.Deliveries[i].Review = &uiprotocol.BoardDeliveryReview{
				Status: d.Review.Decision, Reason: d.Review.Reason, ReviewDigest: d.Review.ReviewDigest,
				Acceptance: d.Review.Acceptance, CheckedCriteria: d.Review.CheckedCriteria,
				ReviewedAt: &d.Review.ReviewedAt, Evidence: codingDeliveryReviewEvidence(d),
				Criteria:    projectDeliveryCriteria(d.Review.Criteria),
				Limitations: []string{codingReviewEvidenceScope},
			}
			continue
		}
		review, _, blocked := s.assessCodingDeliveryReview(ctx, g, d, snap)
		// 只对指定目标的最新交付读取有界的报告与补丁。看板总览重用已落盘绑定和只读任务快照。
		if checkArtifacts && blocked == nil {
			blocked = s.verifyBoardReviewArtifacts(ctx, snap.views[d.TaskID], *review.Evidence)
		}
		if blocked != nil {
			review.Status, review.CanAccept, review.Reason = uiprotocol.BoardDeliveryReviewBlocked, false, blocked.Message
		}
		projected.Deliveries[i].Review = &review
	}
}

func (s *Service) assessCodingDeliveryReview(
	ctx context.Context, g goalbook.Goal, d goalbook.Delivery, snap *boardCodingSnapshot,
) (uiprotocol.BoardDeliveryReview, []goalbook.DeliveryCriterionReview, *uiprotocol.Problem) {
	review := uiprotocol.BoardDeliveryReview{
		Status: uiprotocol.BoardDeliveryReviewPending, Evidence: codingDeliveryReviewEvidence(d),
		Limitations: []string{codingReviewEvidenceScope},
	}
	view, ws, blocked := s.codingDeliveryReviewTarget(g, d, snap)
	if blocked != nil {
		return review, nil, blocked
	}
	return s.assessCodingDeliveryEvidence(ctx, g, d, snap, view, ws, review)
}

// 独验事实也供 PR 核对。原目标的签收状态只在签收入口限制，PR 不代替签收。
func (s *Service) assessCodingDeliveryEvidence(
	ctx context.Context, g goalbook.Goal, d goalbook.Delivery, snap *boardCodingSnapshot,
	view taskruntime.TaskView, ws *TaskWorkspace, review uiprotocol.BoardDeliveryReview,
) (uiprotocol.BoardDeliveryReview, []goalbook.DeliveryCriterionReview, *uiprotocol.Problem) {
	if prob := snap.ensureCodingAuth(ctx, s); prob != nil {
		return review, nil, prob
	}
	review.CanReturn = true
	criteria := s.assessDeliveryCriteria(g, d, ws, view)
	review.Criteria = projectDeliveryCriteria(criteria)
	review.ReviewDigest = codingReviewDigest(s.boardWorkspaceID(), ws.Ref, g, d, view, criteria)
	if prob := deliveryCriteriaProblem(criteria); prob != nil {
		return review, criteria, prob
	}
	policy, prob := requiredEvidencePolicy(ws, view.VerifierRef, g.RequiredChecks)
	if prob != nil || policy != d.EvidencePolicyDigest || policy != view.CodingEvidencePolicyDigest {
		return review, criteria, problem(uiprotocol.CodeRegistrationChanged, "独立验收范围或验收器登记已变化，请重新确认目标执行。", false)
	}
	if prob := codingDeliveryEvidenceProblem(g, d, view, review.Evidence); prob != nil {
		return review, criteria, prob
	}
	if _, ok := s.tasks.cfg.Artifacts.(verification.BoundArtifactReader); !ok {
		return review, criteria, problem(uiprotocol.CodeEvidenceUnavailable, "当前后台无法读取冻结补丁和验收报告。", false)
	}
	if !s.tasks.deliveryVerifierRegistered(ws, view.LastRun.RegisteredVerifierDigest, view.LastRun.VerifierDigest) {
		return review, criteria, problem(uiprotocol.CodeRegistrationChanged, "原验收器已不在当前工程登记，无法接受这版交付。", false)
	}
	review.CanAccept = true
	return review, criteria, nil
}

func (s *Service) codingDeliveryReviewTarget(
	g goalbook.Goal, d goalbook.Delivery, snap *boardCodingSnapshot,
) (taskruntime.TaskView, *TaskWorkspace, *uiprotocol.Problem) {
	var view taskruntime.TaskView
	if g.Status != goalbook.GoalActive || d.Review != nil || d.Status != goalbook.DeliveryReady ||
		len(g.Deliveries) == 0 || g.Deliveries[len(g.Deliveries)-1].ID != d.ID {
		return view, nil, problem(uiprotocol.CodeInvalidState, "这版交付当前无法作出决定。请核对原目标状态及最新交付。", false)
	}
	return s.codingDeliveryEvidenceTarget(g, d, snap)
}

func (s *Service) codingDeliveryEvidenceTarget(
	g goalbook.Goal, d goalbook.Delivery, snap *boardCodingSnapshot,
) (taskruntime.TaskView, *TaskWorkspace, *uiprotocol.Problem) {
	var view taskruntime.TaskView
	if snap != nil {
		view = snap.views[d.TaskID]
	}
	if view.ID == "" || !codingTaskOwnedByGoal(view, g.ID) {
		return view, nil, problem(uiprotocol.CodeRegistrationChanged, "当前工作区无法核对原目标与交付任务的归属。", false)
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil {
		return view, nil, problem(uiprotocol.CodeRegistrationChanged, "当前工作区未登记交付对应的工程。", false)
	}
	if !goalcheck.EqualRequiredChecks(g.RequiredChecks, d.RequiredChecks) {
		return view, nil, problem(uiprotocol.CodeRevisionMismatch, "这版交付的冻结分项与当前目标不同，请核对分项标识、名称、范围和验收器。", false)
	}
	if !codingGoalAcceptsSync(g, view) || view.LastRun == nil || codingGoalRunID(view) != d.RunID {
		return view, nil, problem(uiprotocol.CodeRevisionMismatch, "原目标修订或当前任务运行已变化，这版交付已失效。", false)
	}
	link, linked := g.ActiveTaskLink()
	run, hasRun := latestPersistedTaskRun(g, d.TaskID)
	if !linked || link.TaskID != view.ID || link.InvocationID != d.InvocationID ||
		view.CodingInvocationID != d.InvocationID || !hasRun || run.RunID != d.RunID ||
		run.InvocationID != d.InvocationID || run.Kind != "coding_sop" || run.SpecRevision != g.SpecRevision ||
		run.FinishedAt == nil || !isCodingRunSucceededStatus(run.Status) {
		return view, nil, problem(uiprotocol.CodeRevisionMismatch, "看板记录与当前任务的成功运行不一致。", false)
	}
	if view.Stage != taskruntime.StageSucceeded || view.ActiveRun != nil {
		return view, nil, problem(uiprotocol.CodeInvalidState, "当前任务尚未结束或已有后续运行。", false)
	}
	if _, pending := firstOpenPermission(view); pending {
		return view, nil, problem(uiprotocol.CodeInvalidState, "当前任务仍有待处理权限审批。", false)
	}
	return view, ws, nil
}

func codingDeliveryEvidenceProblem(
	g goalbook.Goal, d goalbook.Delivery, view taskruntime.TaskView, evidence *uiprotocol.BoardDeliveryReviewEvidence,
) *uiprotocol.Problem {
	if g.PendingQuestion != nil {
		return errBoardPendingQuestion()
	}
	if slices.ContainsFunc(g.Approvals, func(a goalbook.ApprovalRecord) bool { return a.Decision == goalbook.ApprovalPending }) {
		return problem(uiprotocol.CodeInvalidState, "目标仍有待处理审批。", false)
	}
	if len(d.PendingChecks) > 0 || len(d.Conflicts) > 0 {
		return problem(uiprotocol.CodeInvalidState, "交付仍有待检查项或证据冲突。", false)
	}
	if !verification.IsSHA256Hex(d.SourceDigest) {
		return problem(uiprotocol.CodeEvidenceUnavailable, "缺少归档时的独立报告内容摘要。可退回此版本，之后请明确确认新的执行和验收。", false)
	}
	if !codingDeliverable(view) || view.Verification.Verdict != runmodel.VerdictVerified {
		return problem(uiprotocol.CodeEvidenceUnavailable, "当前冻结候选缺少完整通过的独立验收。", false)
	}
	cand, ver := view.Candidate, view.Verification
	expectedEvidence := codingDeliveryEvidence(view)
	if evidence.RunID != string(view.LastRun.Run) || cand.Task != runmodel.TaskID(view.ID) ||
		cand.Run != view.LastRun.Run || cand.ID != runmodel.ArtifactID(evidence.CandidateID) ||
		cand.PatchDigest != evidence.PatchDigest || view.CodingSOP.PatchDigest != evidence.PatchDigest ||
		view.CodingSOP.SnapshotDigest != evidence.SnapshotDigest || d.SourceNote != view.CodingSOP.ReleaseRef ||
		!ver.BelongsTo(*cand) || ver.Report != evidence.ReportRef || ver.VerifierDigest == "" ||
		ver.VerifierDigest != evidence.VerifierDigest ||
		!slices.Equal(d.Evidence, expectedEvidence) {
		return problem(uiprotocol.CodeEvidenceUnavailable, "交付记录和当前冻结候选、补丁或独立验收证据不一致。", false)
	}
	return nil
}

func codingDeliveryReviewEvidence(d goalbook.Delivery) *uiprotocol.BoardDeliveryReviewEvidence {
	out := &uiprotocol.BoardDeliveryReviewEvidence{RunID: d.SourceRevision, ReportDigest: d.SourceDigest}
	for _, art := range d.Artifacts {
		switch art.Kind {
		case "patch":
			kind, candidate, ok := verification.ParseArtifactRef(art.Path)
			if ok && kind == "patch" {
				out.CandidateID, out.PatchDigest = string(candidate), art.Digest
			}
		case "report":
			out.ReportRef, out.VerifierDigest = art.Path, art.Digest
		case codingSnapshotArtifact:
			out.SnapshotDigest = art.Digest
		}
	}
	if verification.IsSHA256Hex(out.ReportDigest) {
		out.Verdict = string(runmodel.VerdictVerified)
	}
	return out
}

func codingReviewDigest(workspaceID, projectRef string, g goalbook.Goal, d goalbook.Delivery, view taskruntime.TaskView, criteria []goalbook.DeliveryCriterionReview) string {
	data, _ := json.Marshal(struct {
		Workspace, Project, GoalID, Title, Objective string
		Revision, SpecRevision                       uint64
		Constraints, Acceptance                      []string
		Delivery                                     goalbook.Delivery
		Run                                          runmodel.RunID
		Candidate                                    *runmodel.Candidate
		Criteria                                     []goalbook.DeliveryCriterionReview `json:",omitempty"`
	}{
		workspaceID, projectRef, g.ID, g.Title, g.Objective, g.Revision, g.SpecRevision,
		g.Constraints, g.Acceptance, d, view.LastRun.Run, view.Candidate, criteria,
	})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *Service) verifyBoardReviewArtifacts(
	ctx context.Context, view taskruntime.TaskView, evidence uiprotocol.BoardDeliveryReviewEvidence,
) *uiprotocol.Problem {
	patch, prob := s.readCodingReviewArtifact(ctx, view, "patch/"+evidence.CandidateID)
	if prob != nil {
		return prob
	}
	report, prob := s.readCodingReviewArtifact(ctx, view, evidence.ReportRef)
	if prob != nil {
		return prob
	}
	if patch.ContentDigest != evidence.PatchDigest || report.ContentDigest != evidence.ReportDigest ||
		report.ReportVerdict != runmodel.VerdictVerified {
		return problem(uiprotocol.CodeEvidenceUnavailable, "补丁或独立验收报告与归档时的内容不一致。", false)
	}
	return nil
}

func (s *Service) readCodingReviewArtifact(
	ctx context.Context, view taskruntime.TaskView, ref string,
) (verification.VerifiedArtifactPage, *uiprotocol.Problem) {
	reader, ok := s.tasks.cfg.Artifacts.(verification.BoundArtifactReader)
	if !ok {
		return verification.VerifiedArtifactPage{}, problem(uiprotocol.CodeEvidenceUnavailable, "当前后台无法读取冻结补丁和验收报告。", false)
	}
	target, prob := resolveArtifactTarget(view, uiprotocol.ArtifactsGetArgs{Ref: ref})
	if prob != nil {
		return verification.VerifiedArtifactPage{}, prob
	}
	target.binding.MaxBytes = 1
	artifact, err := reader.ReadBoundArtifact(ctx, target.binding, 0)
	if err != nil {
		return verification.VerifiedArtifactPage{}, artifactReadProblem(ctx, err)
	}
	return artifact, nil
}

// pinCodingDeliveryReport 在新交付写入时封存独立报告内容的摘要。旧记录沿用原有事实。
func (s *Service) pinCodingDeliveryReport(ctx context.Context, view taskruntime.TaskView, d *goalbook.Delivery) {
	if view.LastRun == nil || view.Verification == nil || view.Verification.Verdict != runmodel.VerdictVerified {
		return
	}
	report, prob := s.readCodingReviewArtifact(ctx, view, view.Verification.Report)
	if prob != nil || report.ReportVerdict != runmodel.VerdictVerified || !verification.IsSHA256Hex(report.ContentDigest) {
		return
	}
	d.SourceRevision = string(view.LastRun.Run)
	d.SourceDigest = report.ContentDigest
	d.Artifacts = append(d.Artifacts, goalbook.ArtifactRef{Kind: codingSnapshotArtifact, Digest: view.CodingSOP.SnapshotDigest})
}
