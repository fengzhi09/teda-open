package taskruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

const (
	defaultReviewTTL = 24 * time.Hour

	steerReviewPermissionPrefix = "steer-review-"
)

// SteerReviewAction 描述用户在待人工复核阶段可对同一冻结候选执行的正式动作。
type SteerReviewAction string

const (
	SteerReviewActionReverify SteerReviewAction = "reverify"
	SteerReviewActionApprove  SteerReviewAction = "approve"
	SteerReviewActionReject   SteerReviewAction = "reject"
)

// Known 报告复核动作是否属于封闭集合。
func (a SteerReviewAction) Known() bool {
	return a == SteerReviewActionReverify || a == SteerReviewActionApprove || a == SteerReviewActionReject
}

// SteerReviewInput 是 ResolveSteerReview 的内核入参，严格绑定冻结候选、运行、目标修订、补丁摘要与补充要求。
type SteerReviewInput struct {
	Action                SteerReviewAction
	PermissionRef         runmodel.CommandID
	ExpectedRun           runmodel.RunID
	ExpectedGrantEpoch    uint64
	ExpectedGoalRevision  string
	ExpectedPatchDigest   string
	ExpectedCandidateID   runmodel.ArtifactID
	ExpectedBindingDigest string
	ExpectedSteerIDs      []string
	Assertions            []runmodel.AcceptanceAssertion
	Reason                string
	Approver              string
}

func (rt *Runtime) reviewTTL() time.Duration {
	return defaultDuration(rt.cfg.ReviewTTL, defaultReviewTTL)
}

func hasPendingSteerVerification(sa *runmodel.SteerAcceptanceSpec) bool {
	return sa != nil && (sa.Status == runmodel.SteerAcceptancePendingVerification || len(sa.PendingSteerIDs) > 0)
}

// isPendingSteerVerificationResult 仅当既有机器检查全部通过且唯一未核验项是暂缺声明式断言的补充要求时返回 true。
// 任何真实机器失败（rejected）或真实环境/防篡改错误（其他 inconclusive 原因）均返回 false，绝不转入人工放行。
func isPendingSteerVerificationResult(spec runmodel.RunSpec, res runmodel.VerificationResult) bool {
	if !hasPendingSteerVerification(spec.Spec.SteerAcceptance) {
		return false
	}
	return res.Verdict == runmodel.VerdictVerified ||
		(res.Verdict == runmodel.VerdictInconclusive && res.Reason == steerPendingVerificationReason)
}

func frozenCandidateDir(taskDir, wsRoot string) (string, bool) {
	if strings.TrimSpace(taskDir) == "" {
		return "", false
	}
	candDir := filepath.Join(taskDir, "candidate")
	if candDir == wsRoot {
		return "", false
	}
	if ensureRealDir(candDir) != nil {
		return "", false
	}
	return candDir, true
}

// computeFrozenDirDigest 计算冻结候选目录所有普通文件内容与相对路径的规范 SHA-256 摘要，
// 拒绝符号链接与路径逃逸，用于在补断言复验与人工核准前核对候选未被篡改。
func computeFrozenDirDigest(ctx context.Context, candDir string, budget runmodel.TreeBudget) (string, error) {
	files, err := scanWorkspaceDir(ctx, candDir, budget)
	if err != nil {
		return "", err
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		content := files[p]
		h.Write([]byte(strconv.Itoa(len(p))))
		h.Write([]byte{':'})
		h.Write([]byte(p))
		h.Write([]byte{0})
		h.Write([]byte(strconv.Itoa(len(content))))
		h.Write([]byte{':'})
		h.Write([]byte(content))
		h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func verifyFrozenCandidateIntegrity(ctx context.Context, taskDir, wsRoot, expectedDigest string, budget runmodel.TreeBudget) error {
	if strings.TrimSpace(expectedDigest) == "" {
		return nil
	}
	candDir, ok := frozenCandidateDir(taskDir, wsRoot)
	if !ok {
		return fmt.Errorf("frozen candidate directory is missing")
	}
	got, err := computeFrozenDirDigest(ctx, candDir, budget)
	if err != nil {
		return fmt.Errorf("scan frozen candidate: %w", err)
	}
	if got != expectedDigest {
		return fmt.Errorf("frozen candidate content digest mismatch (tampered after freeze)")
	}
	return nil
}

// enforceBoundSteerAssertions 在冻结候选目录存在且已绑定声明式断言时执行纵深求值，
// 防止未实现补充断言校验的自定义 Verifier 把遗漏补充要求的候选误判为通过。
func enforceBoundSteerAssertions(ctx context.Context, taskDir string, spec runmodel.RunSpec, res runmodel.VerificationResult, budget runmodel.TreeBudget) runmodel.VerificationResult {
	sa := spec.Spec.SteerAcceptance
	if sa == nil || len(sa.Assertions) == 0 {
		return res
	}
	if res.Verdict != runmodel.VerdictVerified && !(res.Verdict == runmodel.VerdictInconclusive && res.Reason == steerPendingVerificationReason) {
		return res
	}
	candDir, ok := frozenCandidateDir(taskDir, spec.Spec.Workspace.Root)
	if !ok {
		return res
	}
	if err := ctx.Err(); err != nil {
		res.Verdict = runmodel.VerdictInconclusive
		res.Reason = err.Error()
		return res
	}
	_, firstFail, err := runmodel.EvaluateAcceptanceAssertions(candDir, budget.MaxFileBytes, sa.Assertions)
	if err != nil {
		res.Verdict = runmodel.VerdictInconclusive
		res.Reason = "steer assertion evaluation error: " + err.Error()
		return res
	}
	if firstFail != "" {
		res.Verdict = runmodel.VerdictRejected
		res.Reason = firstFail
	}
	return res
}

// steerReviewMachineChecksPassed 从真实验收报告与编码套件检查复核 MachinePassed，绝不只相信持久化布尔值。
// 只有既有机器结论为 verified（或唯一原因为“补充要求待核验”的 inconclusive）、验收器摘要一致、
// 且编码套件 spec/standards 非行为检查通过时，才允许进入人工复核或复验。
func steerReviewMachineChecksPassed(rev *runmodel.SteerAcceptanceReview, ver *runmodel.VerificationResult, sop *CodingSOPSummary) bool {
	if rev == nil || !rev.MachinePassed || ver == nil {
		return false
	}
	if !(ver.Verdict == runmodel.VerdictVerified ||
		(ver.Verdict == runmodel.VerdictInconclusive && ver.Reason == steerPendingVerificationReason)) {
		return false
	}
	switch rev.MachineVerdict {
	case "", runmodel.VerdictVerified:
		// 真实报告为 verified，或唯一未核验项就是补充要求待核验。
	case runmodel.VerdictInconclusive:
		if ver.Reason != steerPendingVerificationReason {
			return false
		}
	default:
		// rejected 或未知结论绝不允许进入人工复核/复验。
		return false
	}
	if rev.VerifierDigest != "" && ver.VerifierDigest != "" && rev.VerifierDigest != ver.VerifierDigest {
		return false
	}
	if sop != nil && !codingSOPSummaryNonBehaviorChecksPassed(sop) {
		return false
	}
	return true
}

// SteerReviewMachinePassed 供宿主只读投影复核同一冻结候选的真实机器结论；不代替写路径的再次校验。
func SteerReviewMachinePassed(view TaskView) bool {
	if view.AcceptanceReview == nil {
		return false
	}
	return steerReviewMachineChecksPassed(view.AcceptanceReview, view.Verification, view.CodingSOP)
}

func codingSOPNonBehaviorChecksPassed(v *codingsop.Verdict) bool {
	if v == nil || strings.TrimSpace(v.SnapshotDigest) == "" || strings.TrimSpace(v.PatchDigest) == "" {
		return false
	}
	for _, kind := range []string{"spec", "standards"} {
		chk := v.Checks[kind]
		if chk == nil || chk.Status != codingsop.CheckStatusPass {
			return false
		}
		if chk.SnapshotDigest != v.SnapshotDigest || chk.PatchDigest != v.PatchDigest {
			return false
		}
	}
	return true
}

func codingSOPSummaryNonBehaviorChecksPassed(sop *CodingSOPSummary) bool {
	if sop == nil || strings.TrimSpace(sop.SnapshotDigest) == "" || strings.TrimSpace(sop.PatchDigest) == "" {
		return false
	}
	for _, kind := range []string{"spec", "standards"} {
		chk := sop.Checks[kind]
		if chk == nil || chk.Status != codingsop.CheckStatusPass {
			return false
		}
		if chk.SnapshotDigest != sop.SnapshotDigest || chk.PatchDigest != sop.PatchDigest {
			return false
		}
	}
	return true
}

func collectPendingSteerItems(t *taskRecord) []runmodel.SteerUnverifiedItem {
	sa := t.Spec.SteerAcceptance
	if sa == nil {
		return nil
	}
	byID := make(map[string]runmodel.SteerUnverifiedItem, len(sa.PendingItems))
	for _, item := range sa.PendingItems {
		if id := strings.TrimSpace(item.SteerID); id != "" {
			byID[id] = item
		}
	}
	if t.Steer != nil {
		for _, rec := range t.Steer.History {
			if _, exists := byID[rec.ID]; !exists && strings.TrimSpace(rec.Addition) != "" {
				var appliedAt time.Time
				if rec.AppliedAt != nil {
					appliedAt = *rec.AppliedAt
				}
				byID[rec.ID] = runmodel.SteerUnverifiedItem{
					SteerID:      rec.ID,
					Addition:     rec.Addition,
					GoalRevision: rec.AppliedGoalRevision,
					AppliedRun:   rec.AppliedRun,
					AppliedRev:   rec.AppliedRevision,
					AppliedAt:    appliedAt,
				}
			}
		}
	}
	var out []runmodel.SteerUnverifiedItem
	seen := map[string]bool{}
	for _, id := range sa.PendingSteerIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if item, ok := byID[id]; ok {
			out = append(out, item)
		} else {
			out = append(out, runmodel.SteerUnverifiedItem{
				SteerID:      id,
				Addition:     t.Spec.Goal,
				GoalRevision: sa.GoalRevision,
			})
		}
	}
	if len(out) == 0 && len(sa.PendingItems) > 0 {
		out = append(out, sa.PendingItems...)
	}
	return out
}

func reviewGoalRevisionForTask(t *taskRecord, sopSummary *CodingSOPSummary) string {
	if sopSummary != nil && strings.TrimSpace(sopSummary.GoalRevision) != "" {
		return strings.TrimSpace(sopSummary.GoalRevision)
	}
	if t.Spec.CodingSOP != nil && strings.TrimSpace(t.Spec.CodingSOP.GoalRevision) != "" {
		return strings.TrimSpace(t.Spec.CodingSOP.GoalRevision)
	}
	if t.Spec.SteerAcceptance != nil && strings.TrimSpace(t.Spec.SteerAcceptance.GoalRevision) != "" {
		return strings.TrimSpace(t.Spec.SteerAcceptance.GoalRevision)
	}
	return fmt.Sprintf("%s-r%d", t.ID, t.Revision)
}

func buildSteerReviewPermArgv(rev *runmodel.SteerAcceptanceReview) []string {
	argv := []string{"steer.acceptance.review", codingsop.ShortDigest(rev.PatchDigest), rev.GoalRevision}
	for _, item := range rev.UnverifiedItems {
		argv = append(argv, item.SteerID)
	}
	return argv
}

func buildSteerReviewPermPurpose(rev *runmodel.SteerAcceptanceReview) string {
	parts := make([]string, 0, len(rev.UnverifiedItems))
	for _, item := range rev.UnverifiedItems {
		text := strings.TrimSpace(item.Addition)
		if len(text) > 64 {
			text = text[:64] + "..."
		}
		if text != "" {
			parts = append(parts, fmt.Sprintf("%s(%s)", item.SteerID, text))
		} else {
			parts = append(parts, item.SteerID)
		}
	}
	detail := strings.Join(parts, "；")
	if detail == "" {
		detail = "未绑定声明式断言的补充要求"
	}
	return fmt.Sprintf("待人工复核补充要求（补丁 %s，目标修订 %s）：%s；既有机器验收已通过，可补充断言复验或显式核准/驳回",
		codingsop.ShortDigest(rev.PatchDigest), rev.GoalRevision, detail)
}

// settlePendingReview 在既有机器验收全部通过但补充要求暂缺声明式断言时，将任务转入待人工复核（StagePendingReview）而非伪装环境故障。
// 冻结候选与机器验收结果完整保留，释放活跃执行名额，重启后保持可读且无需重跑 L2。
func (rt *Runtime) settlePendingReview(
	taskID string,
	spec runmodel.RunSpec,
	cand runmodel.Candidate,
	ver runmodel.VerificationResult,
	sopSummary *CodingSOPSummary,
	candContentDigest string,
) {
	machinePassed := isPendingSteerVerificationResult(spec, ver) &&
		(sopSummary == nil || codingSOPSummaryNonBehaviorChecksPassed(sopSummary))
	if !machinePassed {
		// 真实验收报告未通过时绝不创建带 MachinePassed=true 的待人工复核，避免人工转绿。
		rt.settle(taskID, spec, StageFailed, failure(FailureVerificationInconclusive, "machine checks did not pass on frozen candidate; refusing pending review"), "pending review refused", nil)
		return
	}
	err := rt.mutate(func(st *persisted) error {
		t, err := activeTaskForRun(st, taskID, spec.Run)
		if err != nil {
			return err
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
			return errStopIntent
		}
		if t.Stage == StageReconciling {
			return ErrStopUnconfirmed
		}
		now := rt.now()
		unverified := collectPendingSteerItems(t)
		goalRev := reviewGoalRevisionForTask(t, sopSummary)
		snapDigest := ""
		machineSummary := "既有独立验收已在冻结候选上通过；但补充要求暂缺可机器核验断言，旧验收通过不代表全目标已核验，需补充声明式断言复验或显式人工复核。"
		if sopSummary != nil {
			snapDigest = sopSummary.SnapshotDigest
			machineSummary = "独立机器验收（旧行为验收、范围复核、工程规范复核）已在冻结候选上通过；但补充要求暂缺可机器核验断言，旧验收通过不代表全目标已核验，需补充声明式断言复验或显式人工复核。"
		}

		review := &runmodel.SteerAcceptanceReview{
			Status:          runmodel.SteerReviewPending,
			Source:          runmodel.VerificationSourcePendingReview,
			TaskID:          runmodel.TaskID(t.ID),
			WorkspaceRoot:   t.Spec.Workspace.Root,
			Run:             spec.Run,
			GrantEpoch:      t.GrantEpoch,
			GoalRevision:    goalRev,
			GoalText:        t.Spec.Goal,
			CandidateID:     cand.ID,
			BaselineDigest:  cand.BaselineDigest,
			TreeDigest:      cand.TreeDigest,
			PatchDigest:     cand.PatchDigest,
			SnapshotDigest:  snapDigest,
			VerifierDigest:  ver.VerifierDigest,
			MachinePassed:   machinePassed,
			MachineVerdict:  ver.Verdict,
			MachineSummary:  machineSummary,
			UnverifiedItems: unverified,
			CreatedAt:       now,
			ExpiresAt:       now.Add(rt.reviewTTL()),
		}
		review.BindingDigest = runmodel.ComputeSteerReviewBindingDigest(*review)
		shortBind := strings.TrimPrefix(review.BindingDigest, "sr-")
		if len(shortBind) > 8 {
			shortBind = shortBind[:8]
		}
		review.PermissionRef = runmodel.CommandID(steerReviewPermissionPrefix + string(spec.Run) + "-" + shortBind)

		verCopy := ver
		verCopy.Verdict = runmodel.VerdictInconclusive
		verCopy.Reason = steerPendingVerificationReason

		rt.resolvePending(t, spec.Run, t.Active.Spec.GrantEpoch, "entered pending review")
		permReq := runmodel.PermissionRequest{
			Run:        spec.Run,
			GrantEpoch: t.GrantEpoch,
			Command:    review.PermissionRef,
			Argv:       buildSteerReviewPermArgv(review),
			Purpose:    buildSteerReviewPermPurpose(review),
		}
		t.Pending = append(t.Pending, pendingRecord{Request: permReq, At: now})
		if len(t.UsedPermissions) < 256 && !slices.Contains(t.UsedPermissions, string(review.PermissionRef)) {
			t.UsedPermissions = append(t.UsedPermissions, string(review.PermissionRef))
		}

		cCopy := cand
		t.Candidate = &cCopy
		t.CandidateContentDigest = candContentDigest
		t.Verification = &verCopy
		t.CodingSOP = cloneCodingSOPSummary(sopSummary)
		t.AcceptanceReview = review
		t.Failure = nil
		t.Stage = StagePendingReview
		t.UpdatedAt = now

		rt.finishBudgetRun(t, spec.Run, StagePendingReview, now)
		if err := rt.finishUsageRun(t, spec.Run); err != nil {
			return err
		}
		last := *t.Active
		t.LastRun = &last
		t.Active = nil
		if st.ActiveTask == taskID {
			st.ActiveTask = ""
		}

		if err := rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventPermissionRequested, fmt.Sprintf("permission %s requested: %s", review.PermissionRef, permReq.Purpose)); err != nil {
			return err
		}
		if err := rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventSteerReviewRequested, fmt.Sprintf("steer review %s pending on candidate %s (patch=%s binding=%s)", review.PermissionRef, cand.ID, codingsop.ShortDigest(cand.PatchDigest), review.BindingDigest)); err != nil {
			return err
		}
		return rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventStageChanged, "pending_review: machine checks passed on frozen candidate; awaiting assertion reverify or explicit human review")
	})
	if errors.Is(err, errStopIntent) {
		rt.settleStop(taskID, spec)
		return
	}
	if err != nil {
		rt.settle(taskID, spec, StageFailed, failure(FailureCheckError, "commit pending review: "+err.Error()), "commit pending review failed", nil)
	}
}

func normalizeSteerReviewInput(in SteerReviewInput) (SteerReviewInput, error) {
	out := SteerReviewInput{
		Action:                in.Action,
		PermissionRef:         runmodel.CommandID(strings.TrimSpace(string(in.PermissionRef))),
		ExpectedRun:           runmodel.RunID(strings.TrimSpace(string(in.ExpectedRun))),
		ExpectedGrantEpoch:    in.ExpectedGrantEpoch,
		ExpectedGoalRevision:  strings.TrimSpace(in.ExpectedGoalRevision),
		ExpectedPatchDigest:   strings.TrimSpace(in.ExpectedPatchDigest),
		ExpectedCandidateID:   runmodel.ArtifactID(strings.TrimSpace(string(in.ExpectedCandidateID))),
		ExpectedBindingDigest: strings.TrimSpace(in.ExpectedBindingDigest),
		Reason:                strings.TrimSpace(in.Reason),
		Approver:              strings.TrimSpace(in.Approver),
	}
	if !out.Action.Known() {
		return SteerReviewInput{}, fmt.Errorf("%w: unsupported review action %q", ErrInvalid, in.Action)
	}
	if len(out.Reason) > 1024 {
		return SteerReviewInput{}, fmt.Errorf("%w: review reason exceeds 1024 bytes", ErrInvalid)
	}
	if len(out.Approver) > 128 {
		return SteerReviewInput{}, fmt.Errorf("%w: approver exceeds 128 bytes", ErrInvalid)
	}
	if out.Approver == "" {
		out.Approver = "user"
	}
	if len(in.ExpectedSteerIDs) > 0 {
		ids := make([]string, 0, len(in.ExpectedSteerIDs))
		for _, id := range in.ExpectedSteerIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				return SteerReviewInput{}, fmt.Errorf("%w: empty expected_steer_ids entry", ErrInvalid)
			}
			ids = append(ids, id)
		}
		out.ExpectedSteerIDs = ids
	}
	switch out.Action {
	case SteerReviewActionReverify:
		if len(in.Assertions) == 0 {
			return SteerReviewInput{}, fmt.Errorf("%w: reverify requires at least one declarative assertion", ErrInvalid)
		}
		norm, _, err := runmodel.NormalizeAcceptanceAssertions(in.Assertions)
		if err != nil {
			return SteerReviewInput{}, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		out.Assertions = norm
	default:
		if len(in.Assertions) > 0 {
			return SteerReviewInput{}, fmt.Errorf("%w: assertions are only allowed for reverify action", ErrInvalid)
		}
	}
	return out, nil
}

func steerReviewArgs(taskID string, expectedRevision uint64, in SteerReviewInput) []any {
	return []any{
		taskID,
		expectedRevision,
		in.Action,
		in.PermissionRef,
		in.ExpectedRun,
		in.ExpectedGrantEpoch,
		in.ExpectedGoalRevision,
		in.ExpectedPatchDigest,
		in.ExpectedCandidateID,
		in.ExpectedBindingDigest,
		in.ExpectedSteerIDs,
		in.Assertions,
		in.Reason,
		in.Approver,
	}
}

// ReplaySteerReview 仅检查同 commandID 的复核命令回执（不含副作用），供后台在重放时跨修订与重启恢复回执。
func (rt *Runtime) ReplaySteerReview(ctx context.Context, commandID, taskID string, expectedRevision uint64, in SteerReviewInput) (TaskView, bool, error) {
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, false, err
	}
	norm, err := normalizeSteerReviewInput(in)
	if err != nil {
		return TaskView{}, false, err
	}
	digest := argsDigest(append([]any{"steer_review"}, steerReviewArgs(taskID, expectedRevision, norm)...)...)
	return rt.checkCommandReplay(ctx, commandID, digest)
}

type precomputedReverify struct {
	combinedAssertions []runmodel.AcceptanceAssertion
	combinedDigest     string
	addedDigest        string
	checks             []runmodel.AcceptanceAssertionResult
	firstFail          string
	tamperErr          string
	verifierReport     string
	verifierDigest     string
}

func validatePendingReviewBindings(t *taskRecord, expectedRevision uint64, in SteerReviewInput, now time.Time, requireBindingDigest bool) (*runmodel.SteerAcceptanceReview, int, error) {
	if t == nil {
		return nil, -1, ErrNotFound
	}
	if t.Revision != expectedRevision {
		return nil, -1, fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
	}
	if t.Stage != StagePendingReview || t.Active != nil || t.LastRun == nil || t.Candidate == nil || t.Verification == nil || t.AcceptanceReview == nil {
		return nil, -1, fmt.Errorf("%w: task is %s, not awaiting steer acceptance review", ErrStage, t.Stage)
	}
	rev := t.AcceptanceReview
	if rev.Status != runmodel.SteerReviewPending {
		return nil, -1, fmt.Errorf("%w: steer review already resolved (%s)", ErrStage, rev.Status)
	}
	if err := runmodel.ValidateSteerAcceptanceReview(rev); err != nil {
		return nil, -1, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if rev.TaskID != runmodel.TaskID(t.ID) ||
		rev.Run != t.LastRun.Spec.Run ||
		rev.CandidateID != t.Candidate.ID ||
		rev.PatchDigest != t.Candidate.PatchDigest ||
		rev.GrantEpoch != t.GrantEpoch {
		return nil, -1, fmt.Errorf("%w: steer review no longer matches current frozen candidate or grant epoch", ErrRevision)
	}
	if in.PermissionRef == "" || in.PermissionRef != rev.PermissionRef {
		return nil, -1, fmt.Errorf("%w: permission_ref %s does not match pending review %s", ErrRevision, in.PermissionRef, rev.PermissionRef)
	}
	if in.ExpectedRun != "" && in.ExpectedRun != rev.Run {
		return nil, -1, fmt.Errorf("%w: expected_run %s does not match review run %s", ErrRevision, in.ExpectedRun, rev.Run)
	}
	if in.ExpectedGrantEpoch != 0 && in.ExpectedGrantEpoch != t.GrantEpoch {
		return nil, -1, fmt.Errorf("%w: expected_grant_epoch %d does not match current %d", ErrRevision, in.ExpectedGrantEpoch, t.GrantEpoch)
	}
	if in.ExpectedGoalRevision != "" && in.ExpectedGoalRevision != rev.GoalRevision {
		return nil, -1, fmt.Errorf("%w: expected_goal_revision %s does not match review goal_revision %s", ErrRevision, in.ExpectedGoalRevision, rev.GoalRevision)
	}
	if in.ExpectedPatchDigest != "" && in.ExpectedPatchDigest != rev.PatchDigest {
		return nil, -1, fmt.Errorf("%w: expected_patch_digest mismatch", ErrRevision)
	}
	if in.ExpectedCandidateID != "" && in.ExpectedCandidateID != rev.CandidateID {
		return nil, -1, fmt.Errorf("%w: expected_candidate_id %s does not match %s", ErrRevision, in.ExpectedCandidateID, rev.CandidateID)
	}
	if requireBindingDigest {
		if in.ExpectedBindingDigest == "" || in.ExpectedBindingDigest != rev.BindingDigest {
			return nil, -1, fmt.Errorf("%w: review_digest does not match current pending review binding", ErrRevision)
		}
	} else if in.ExpectedBindingDigest != "" && in.ExpectedBindingDigest != rev.BindingDigest {
		return nil, -1, fmt.Errorf("%w: review_digest does not match current pending review binding", ErrRevision)
	}
	if len(in.ExpectedSteerIDs) > 0 {
		wantIDs := make([]string, 0, len(rev.UnverifiedItems))
		for _, item := range rev.UnverifiedItems {
			wantIDs = append(wantIDs, item.SteerID)
		}
		gotSorted := slices.Clone(in.ExpectedSteerIDs)
		wantSorted := slices.Clone(wantIDs)
		sort.Strings(gotSorted)
		sort.Strings(wantSorted)
		if !slices.Equal(gotSorted, wantSorted) {
			return nil, -1, fmt.Errorf("%w: expected_steer_ids do not match pending unverified requirements", ErrRevision)
		}
	}

	permIdx := -1
	for i := range t.Pending {
		if t.Pending[i].Request.Command == rev.PermissionRef {
			permIdx = i
		}
	}
	if permIdx < 0 {
		return nil, -1, fmt.Errorf("%w: pending review permission %s not found", ErrNotFound, rev.PermissionRef)
	}
	if t.Pending[permIdx].Decision != nil || t.Pending[permIdx].Reason != "" {
		return nil, -1, fmt.Errorf("%w: review permission %s already resolved", ErrStage, rev.PermissionRef)
	}

	if in.Action == SteerReviewActionApprove || in.Action == SteerReviewActionReverify {
		// 从真实验收报告与编码套件检查重新核对 MachinePassed，禁止只相信持久化布尔值。
		if !steerReviewMachineChecksPassed(rev, t.Verification, t.CodingSOP) {
			return nil, -1, fmt.Errorf("%w: cannot approve or reverify when machine checks on the frozen candidate did not pass or no longer match", ErrStage)
		}
	}
	if in.Action == SteerReviewActionApprove && rev.IsExpiredAt(now) {
		return nil, -1, fmt.Errorf("%w: steer review approval %s expired at %s", ErrPermission, rev.PermissionRef, rev.ExpiresAt.Format(time.RFC3339))
	}
	return rev, permIdx, nil
}

// ResolveSteerReview 对处于 pending_review 的同一冻结候选执行：
// 1) reverify：补充声明式断言并在同一冻结候选上机器复验（绝不重跑 L2）；
// 2) approve：既有机器检查全部通过且审批未过期时，显式人工核准放行（严格标明人工复核而非全量机器断言通过）；
// 3) reject：显式驳回候选，进入 verification_failed 供用户重试。
func (rt *Runtime) ResolveSteerReview(ctx context.Context, commandID, taskID string, expectedRevision uint64, in SteerReviewInput) (TaskView, error) {
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, err
	}
	norm, err := normalizeSteerReviewInput(in)
	if err != nil {
		return TaskView{}, err
	}
	args := steerReviewArgs(taskID, expectedRevision, norm)
	digest := argsDigest(append([]any{"steer_review"}, args...)...)
	if view, replayed, err := rt.checkCommandReplay(ctx, commandID, digest); err != nil || replayed {
		return view, err
	}

	// 在锁外快照冻结候选并完成必要的防篡改校验与断言复验，绝不持锁执行 I/O。
	var (
		snapLastRun      *runRecord
		snapCand         *runmodel.Candidate
		snapCandDigest   string
		snapExistingAsrt []runmodel.AcceptanceAssertion
		snapReviewDigest string
	)
	rt.mu.Lock()
	t := rt.st.Tasks[taskID]
	if _, _, err := validatePendingReviewBindings(t, expectedRevision, norm, rt.now(), true); err != nil {
		rt.mu.Unlock()
		return TaskView{}, err
	}
	lr := *t.LastRun
	snapLastRun = &lr
	cc := *t.Candidate
	snapCand = &cc
	snapCandDigest = t.CandidateContentDigest
	snapReviewDigest = t.AcceptanceReview.BindingDigest
	if t.Spec.SteerAcceptance != nil {
		snapExistingAsrt = runmodel.CloneAcceptanceAssertions(t.Spec.SteerAcceptance.Assertions)
	}
	rt.mu.Unlock()

	var (
		preReverify *precomputedReverify
		approveErr  string
	)
	switch norm.Action {
	case SteerReviewActionApprove:
		if err := verifyFrozenCandidateIntegrity(ctx, snapLastRun.TaskDir, snapLastRun.Spec.Spec.Workspace.Root, snapCandDigest, rt.cfg.TreeBudget); err != nil {
			approveErr = err.Error()
		}
	case SteerReviewActionReverify:
		pre, err := rt.runFrozenAssertionReverify(ctx, snapLastRun, *snapCand, snapCandDigest, snapExistingAsrt, norm.Assertions)
		if err != nil {
			return TaskView{}, err
		}
		preReverify = pre
	}

	view, _, err := rt.execute(ctx, commandID, "steer_review", args, func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		now := rt.now()
		rev, permIdx, err := validatePendingReviewBindings(t, expectedRevision, norm, now, true)
		if err != nil {
			return "", err
		}
		if rev.BindingDigest != snapReviewDigest {
			return "", fmt.Errorf("%w: pending review changed concurrently", ErrRevision)
		}
		switch norm.Action {
		case SteerReviewActionApprove:
			if err := rt.applySteerReviewApproveInTx(st, t, permIdx, commandID, norm.Approver, norm.Reason, approveErr, now); err != nil {
				return "", err
			}
		case SteerReviewActionReject:
			if err := rt.applySteerReviewRejectInTx(st, t, permIdx, commandID, norm.Approver, norm.Reason, now); err != nil {
				return "", err
			}
		case SteerReviewActionReverify:
			if err := rt.applySteerReviewReverifyInTx(st, t, permIdx, commandID, norm.Approver, norm.Reason, norm.Assertions, preReverify, now); err != nil {
				return "", err
			}
		}
		return taskID, nil
	})
	return view, err
}

func (rt *Runtime) runFrozenAssertionReverify(
	ctx context.Context,
	lastRun *runRecord,
	cand runmodel.Candidate,
	candContentDigest string,
	existingAssertions []runmodel.AcceptanceAssertion,
	addedAssertions []runmodel.AcceptanceAssertion,
) (*precomputedReverify, error) {
	_, addedDigest, err := runmodel.NormalizeAcceptanceAssertions(addedAssertions)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	combined := append(runmodel.CloneAcceptanceAssertions(existingAssertions), runmodel.CloneAcceptanceAssertions(addedAssertions)...)
	normCombined, combinedDigest, err := runmodel.NormalizeAcceptanceAssertions(combined)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	out := &precomputedReverify{
		combinedAssertions: normCombined,
		combinedDigest:     combinedDigest,
		addedDigest:        addedDigest,
	}

	// 优先直接针对冻结候选目录做防篡改摘要核对与纯数据声明式断言求值（不重跑 L2，也不覆盖只读旧报告）。
	if candContentDigest != "" {
		if err := verifyFrozenCandidateIntegrity(ctx, lastRun.TaskDir, lastRun.Spec.Spec.Workspace.Root, candContentDigest, rt.cfg.TreeBudget); err != nil {
			out.tamperErr = err.Error()
			return out, nil
		}
		candDir, ok := frozenCandidateDir(lastRun.TaskDir, lastRun.Spec.Spec.Workspace.Root)
		if !ok {
			out.tamperErr = "frozen candidate directory is missing"
			return out, nil
		}
		checks, firstFail, evalErr := runmodel.EvaluateAcceptanceAssertions(candDir, rt.cfg.TreeBudget.MaxFileBytes, normCombined)
		if evalErr != nil {
			out.tamperErr = evalErr.Error()
			return out, nil
		}
		out.checks = checks
		out.firstFail = firstFail
		return out, nil
	}

	// 若未产出磁盘 candidate 目录（例如轻量合成 Verifier 测试），以更新后的 SteerAcceptance 在同一冻结候选上调用 Verifier.Check。
	checkSpec := lastRun.Spec
	sa := checkSpec.Spec.SteerAcceptance.Clone()
	if sa == nil {
		sa = &runmodel.SteerAcceptanceSpec{}
	}
	sa.Status = runmodel.SteerAcceptanceBound
	sa.Assertions = runmodel.CloneAcceptanceAssertions(normCombined)
	sa.AssertionDigest = combinedDigest
	sa.PendingSteerIDs = nil
	sa.PendingItems = nil
	checkSpec.Spec.SteerAcceptance = sa

	verifyCtx, cancel := context.WithTimeout(ctx, rt.cfg.VerifyTimeout)
	defer cancel()
	res, err := rt.ver.Check(verifyCtx, checkSpec, cand)
	if err != nil {
		out.tamperErr = "reverify check error: " + err.Error()
		return out, nil
	}
	if !res.BelongsTo(cand) || !res.Verdict.Known() || (checkSpec.Spec.Verification.Digest != "" && res.VerifierDigest != checkSpec.Spec.Verification.Digest) {
		out.tamperErr = fmt.Sprintf("reverify result not bound to frozen candidate %s", cand.ID)
		return out, nil
	}
	out.verifierReport = res.Report
	out.verifierDigest = res.VerifierDigest
	checks := make([]runmodel.AcceptanceAssertionResult, 0, len(normCombined))
	for i, a := range normCombined {
		label := strings.TrimSpace(a.Name)
		if label == "" {
			label = fmt.Sprintf("%s:%s", a.Kind, a.Path)
		}
		item := runmodel.AcceptanceAssertionResult{
			Name: fmt.Sprintf("steer:%d:%s", i+1, label),
			Kind: a.Kind,
			Path: a.Path,
			OK:   res.Verdict == runmodel.VerdictVerified,
		}
		if res.Verdict != runmodel.VerdictVerified {
			item.Reason = res.Reason
		}
		checks = append(checks, item)
	}
	out.checks = checks
	switch res.Verdict {
	case runmodel.VerdictVerified:
	case runmodel.VerdictRejected:
		out.firstFail = nonEmptyTrimmed(res.Reason, "reverify assertions failed")
	default:
		out.tamperErr = nonEmptyTrimmed(res.Reason, "reverify inconclusive")
	}
	return out, nil
}

func (rt *Runtime) applySteerReviewApproveInTx(
	st *persisted,
	t *taskRecord,
	permIdx int,
	commandID string,
	approver string,
	reason string,
	tamperErr string,
	now time.Time,
) error {
	rev := t.AcceptanceReview
	if tamperErr != "" {
		// 候选被篡改：绝不核准放行，立即按不可判定失败阻断。
		p := &t.Pending[permIdx]
		p.Reason = "candidate tampered"
		rev.Status = runmodel.SteerReviewSuperseded
		rev.Reason = tamperErr
		ts := now
		rev.DecidedAt = &ts
		t.Stage = StageFailed
		t.Failure = failure(FailureVerificationInconclusive, tamperErr)
		if t.Verification != nil {
			t.Verification.Verdict = runmodel.VerdictInconclusive
			t.Verification.Reason = tamperErr
		}
		t.Revision++
		t.UpdatedAt = now
		_ = rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventSteerReviewResolved, "steer review blocked: "+tamperErr)
		return rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventStageChanged, "failed: frozen candidate tampered before human approval")
	}

	d := runmodel.PermissionDecision{
		Run:        rev.Run,
		GrantEpoch: t.GrantEpoch,
		Command:    rev.PermissionRef,
		Allow:      true,
	}
	t.Pending[permIdx].Decision = &d
	t.Pending[permIdx].Reason = "human_approved"

	ts := now
	rev.Status = runmodel.SteerReviewApproved
	rev.Source = runmodel.VerificationSourceHumanApproved
	rev.Decision = "approved"
	rev.Approver = nonEmptyTrimmed(approver, "user")
	rev.Reason = nonEmptyTrimmed(reason, "用户已完成人工复核并明确核准放行（旧机器验收已通过，补充要求以人工复核为准）")
	rev.CommandID = runmodel.CommandID(commandID)
	rev.DecidedAt = &ts

	if t.Spec.SteerAcceptance != nil {
		sa := t.Spec.SteerAcceptance.Clone()
		sa.Status = runmodel.SteerAcceptanceHumanApproved
		sa.PendingSteerIDs = nil
		sa.PendingItems = nil
		t.Spec.SteerAcceptance = sa
	}
	// 保持 Verification.Verdict 为 inconclusive（诚实反映补充要求未经机器断言核验，不把旧验收绿色伪装为全量机器通过）。
	if t.Verification != nil {
		t.Verification.Verdict = runmodel.VerdictInconclusive
		t.Verification.Reason = "旧独立验收已通过；补充要求暂缺可机器核验断言，已由用户显式人工复核核准放行（非全量机器断言核验）"
	}
	if t.CodingSOP != nil {
		sop := cloneCodingSOPSummary(t.CodingSOP)
		sop.Status = codingsop.StatusHumanApproved
		sop.Deliverable = true
		sop.AutoMerged = false
		sop.Summary = "独立机器验收（旧行为验收、范围复核、工程规范复核）已通过，补充要求已由用户显式人工复核核准放行"
		if sop.Checks == nil {
			sop.Checks = map[string]*codingsop.CheckReport{}
		}
		if beh := sop.Checks["behavior"]; beh != nil {
			beh.Status = codingsop.CheckStatusHumanApproved
			beh.Summary = "旧独立机器验收已通过；补充要求无声明式断言，已由用户人工复核核准（" + string(rev.PermissionRef) + "）"
		}
		updateCodingSOPVerdictNode(sop, codingsop.NodeStatusPassed, string(codingsop.StatusHumanApproved), sop.Summary)
		t.CodingSOP = sop
	}
	t.Stage = StageSucceeded
	t.Failure = nil
	t.Revision++
	t.UpdatedAt = now
	if err := rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventPermissionResolved, fmt.Sprintf("permission %s allowed (human review approved)", rev.PermissionRef)); err != nil {
		return err
	}
	if err := rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventSteerReviewResolved, fmt.Sprintf("steer review %s approved by %s on candidate %s (patch=%s)", rev.PermissionRef, rev.Approver, rev.CandidateID, codingsop.ShortDigest(rev.PatchDigest))); err != nil {
		return err
	}
	return rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventStageChanged, "succeeded (human_approved): legacy machine checks passed and user explicitly approved unverified steer requirements")
}

func (rt *Runtime) applySteerReviewRejectInTx(
	st *persisted,
	t *taskRecord,
	permIdx int,
	commandID string,
	approver string,
	reason string,
	now time.Time,
) error {
	rev := t.AcceptanceReview
	d := runmodel.PermissionDecision{
		Run:        rev.Run,
		GrantEpoch: t.GrantEpoch,
		Command:    rev.PermissionRef,
		Allow:      false,
	}
	t.Pending[permIdx].Decision = &d
	t.Pending[permIdx].Reason = "human_rejected"

	rejectMsg := nonEmptyTrimmed(reason, "用户在人工复核中明确驳回该冻结候选")
	ts := now
	rev.Status = runmodel.SteerReviewRejected
	rev.Source = runmodel.VerificationSourceHumanRejected
	rev.Decision = "rejected"
	rev.Approver = nonEmptyTrimmed(approver, "user")
	rev.Reason = rejectMsg
	rev.CommandID = runmodel.CommandID(commandID)
	rev.DecidedAt = &ts

	if t.Spec.SteerAcceptance != nil {
		sa := t.Spec.SteerAcceptance.Clone()
		sa.Status = runmodel.SteerAcceptanceHumanRejected
		t.Spec.SteerAcceptance = sa
	}
	if t.Verification != nil {
		t.Verification.Verdict = runmodel.VerdictRejected
		t.Verification.Reason = "人工复核驳回：" + rejectMsg
	}
	if t.CodingSOP != nil {
		sop := cloneCodingSOPSummary(t.CodingSOP)
		sop.Status = codingsop.StatusVerifyFailed
		sop.Deliverable = false
		sop.AutoMerged = false
		sop.Summary = "人工复核驳回：" + rejectMsg
		if beh := sop.Checks["behavior"]; beh != nil {
			beh.Status = codingsop.CheckStatusFail
			beh.Summary = "人工复核驳回：" + rejectMsg
			beh.Findings = append(beh.Findings, rejectMsg)
		}
		updateCodingSOPVerdictNode(sop, codingsop.NodeStatusFailed, "human_rejected", sop.Summary)
		t.CodingSOP = sop
	}
	t.Stage = StageVerificationFail
	t.Failure = failure(FailureHumanReviewRejected, rejectMsg)
	t.Revision++
	t.UpdatedAt = now
	if err := rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventPermissionResolved, fmt.Sprintf("permission %s denied (human review rejected)", rev.PermissionRef)); err != nil {
		return err
	}
	if err := rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventSteerReviewResolved, fmt.Sprintf("steer review %s rejected by %s: %s", rev.PermissionRef, rev.Approver, rejectMsg)); err != nil {
		return err
	}
	return rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventStageChanged, "verification_failed (human_rejected): "+rejectMsg)
}

func (rt *Runtime) applySteerReviewReverifyInTx(
	st *persisted,
	t *taskRecord,
	permIdx int,
	commandID string,
	approver string,
	reason string,
	addedAssertions []runmodel.AcceptanceAssertion,
	pre *precomputedReverify,
	now time.Time,
) error {
	rev := t.AcceptanceReview
	ts := now
	rev.Approver = nonEmptyTrimmed(approver, "user")
	rev.CommandID = runmodel.CommandID(commandID)
	rev.AddedAssertions = runmodel.CloneAcceptanceAssertions(addedAssertions)
	rev.AssertionDigest = pre.addedDigest
	rev.AssertionChecks = slices.Clone(pre.checks)
	rev.DecidedAt = &ts

	if pre.tamperErr != "" {
		t.Pending[permIdx].Reason = "reverify_inconclusive"
		rev.Status = runmodel.SteerReviewSuperseded
		rev.Source = runmodel.VerificationSourceMachineReverified
		rev.MachinePassed = false
		rev.Reason = pre.tamperErr
		t.Stage = StageFailed
		t.Failure = failure(FailureVerificationInconclusive, pre.tamperErr)
		if t.Verification != nil {
			t.Verification.Verdict = runmodel.VerdictInconclusive
			t.Verification.Reason = pre.tamperErr
		}
		if t.CodingSOP != nil {
			sop := cloneCodingSOPSummary(t.CodingSOP)
			sop.Status = codingsop.StatusEnvError
			sop.Deliverable = false
			sop.Summary = pre.tamperErr
			if beh := sop.Checks["behavior"]; beh != nil {
				beh.Status = codingsop.CheckStatusEnvError
				beh.Summary = pre.tamperErr
			}
			updateCodingSOPVerdictNode(sop, codingsop.NodeStatusFailed, string(codingsop.StatusEnvError), pre.tamperErr)
			t.CodingSOP = sop
		}
		t.Revision++
		t.UpdatedAt = now
		_ = rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventSteerReviewResolved, "steer assertion reverify inconclusive: "+pre.tamperErr)
		return rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventStageChanged, "failed: "+pre.tamperErr)
	}

	// 将补充的声明式断言永久绑定到任务 Spec，后续若重试也会继续自动机验。
	sa := t.Spec.SteerAcceptance.Clone()
	if sa == nil {
		sa = &runmodel.SteerAcceptanceSpec{}
	}
	sa.Status = runmodel.SteerAcceptanceBound
	sa.Assertions = runmodel.CloneAcceptanceAssertions(pre.combinedAssertions)
	sa.AssertionDigest = pre.combinedDigest
	sa.PendingSteerIDs = nil
	sa.PendingItems = nil
	t.Spec.SteerAcceptance = sa

	if pre.firstFail != "" {
		d := runmodel.PermissionDecision{
			Run:        rev.Run,
			GrantEpoch: t.GrantEpoch,
			Command:    rev.PermissionRef,
			Allow:      false,
		}
		t.Pending[permIdx].Decision = &d
		t.Pending[permIdx].Reason = "reverify_assertions_failed"

		rev.Status = runmodel.SteerReviewReverifyFail
		rev.Source = runmodel.VerificationSourceMachineReverified
		rev.Decision = "reverify_failed"
		rev.MachinePassed = false
		rev.MachineVerdict = runmodel.VerdictRejected
		rev.MachineSummary = pre.firstFail
		rev.Reason = nonEmptyTrimmed(reason, pre.firstFail)

		if t.Verification != nil {
			t.Verification.Verdict = runmodel.VerdictRejected
			t.Verification.Reason = pre.firstFail
			if pre.verifierReport != "" {
				t.Verification.Report = pre.verifierReport
			}
		}
		if t.CodingSOP != nil {
			sop := cloneCodingSOPSummary(t.CodingSOP)
			sop.Status = codingsop.StatusVerifyFailed
			sop.Deliverable = false
			sop.AutoMerged = false
			sop.Summary = "补充声明式断言在冻结候选上复验未通过：" + pre.firstFail
			if beh := sop.Checks["behavior"]; beh != nil {
				beh.Status = codingsop.CheckStatusFail
				beh.Summary = pre.firstFail
				for _, chk := range pre.checks {
					if !chk.OK {
						beh.Findings = append(beh.Findings, fmt.Sprintf("%s: %s", chk.Name, chk.Reason))
					}
				}
			}
			updateCodingSOPVerdictNode(sop, codingsop.NodeStatusFailed, string(codingsop.StatusVerifyFailed), sop.Summary)
			t.CodingSOP = sop
		}
		t.Stage = StageVerificationFail
		t.Failure = failure(FailureVerificationRejected, pre.firstFail)
		t.Revision++
		t.UpdatedAt = now
		if err := rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventPermissionResolved, fmt.Sprintf("permission %s closed (reverify assertions failed)", rev.PermissionRef)); err != nil {
			return err
		}
		if err := rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventSteerReviewResolved, fmt.Sprintf("steer assertion reverify failed on candidate %s: %s", rev.CandidateID, pre.firstFail)); err != nil {
			return err
		}
		return rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventStageChanged, "verification_failed: supplemented steer assertions failed on frozen candidate")
	}

	// 全部补充声明式断言在同一冻结候选上机器复验通过！
	d := runmodel.PermissionDecision{
		Run:        rev.Run,
		GrantEpoch: t.GrantEpoch,
		Command:    rev.PermissionRef,
		Allow:      true,
	}
	t.Pending[permIdx].Decision = &d
	t.Pending[permIdx].Reason = "reverified_by_assertions"

	rev.Status = runmodel.SteerReviewReverified
	rev.Source = runmodel.VerificationSourceMachineReverified
	rev.Decision = "reverified"
	rev.MachinePassed = true
	rev.MachineVerdict = runmodel.VerdictVerified
	rev.MachineSummary = fmt.Sprintf("原有机器验收及 %d 条补充声明式断言均已在同一冻结候选上通过（%s）", len(pre.combinedAssertions), codingsop.ShortDigest(pre.combinedDigest))
	rev.Reason = nonEmptyTrimmed(reason, rev.MachineSummary)

	if t.Verification != nil {
		t.Verification.Verdict = runmodel.VerdictVerified
		t.Verification.Reason = rev.MachineSummary
		if pre.verifierReport != "" {
			t.Verification.Report = pre.verifierReport
		}
	}
	if t.CodingSOP != nil {
		sop := cloneCodingSOPSummary(t.CodingSOP)
		sop.Status = codingsop.StatusPassed
		sop.Deliverable = true
		sop.AutoMerged = false
		sop.Summary = fmt.Sprintf("all 3 independent checks (behavior + %d steer assertion(s), spec, standards) passed on bound snapshot", len(pre.combinedAssertions))
		if beh := sop.Checks["behavior"]; beh != nil {
			beh.Status = codingsop.CheckStatusPass
			beh.Summary = rev.MachineSummary
			beh.Findings = nil
		}
		updateCodingSOPVerdictNode(sop, codingsop.NodeStatusPassed, string(codingsop.StatusPassed), sop.Summary)
		t.CodingSOP = sop
	}
	t.Stage = StageSucceeded
	t.Failure = nil
	t.Revision++
	t.UpdatedAt = now
	if err := rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventPermissionResolved, fmt.Sprintf("permission %s resolved (reverified by %d assertions)", rev.PermissionRef, len(pre.combinedAssertions))); err != nil {
		return err
	}
	if err := rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventSteerReviewResolved, fmt.Sprintf("steer assertion reverify passed on candidate %s (%d assertions, digest=%s)", rev.CandidateID, len(pre.combinedAssertions), codingsop.ShortDigest(pre.combinedDigest))); err != nil {
		return err
	}
	return rt.appendEvent(st, t, rev.Run, t.GrantEpoch, EventStageChanged, "succeeded (machine_reverified): all legacy and supplemented declarative assertions passed on same frozen candidate")
}

func updateCodingSOPVerdictNode(sop *CodingSOPSummary, status codingsop.NodeStatus, result, summary string) {
	if sop == nil {
		return
	}
	for i := range sop.Nodes {
		if sop.Nodes[i].ID == "verdict" {
			sop.Nodes[i].Status = status
			sop.Nodes[i].Result = result
			sop.Nodes[i].Summary = summary
			sop.Nodes[i].Error = ""
			return
		}
	}
}

// respondPendingReviewInTx 让既有任务审批入口 Runtime.Respond 复用同一待复核审批模型（不新建平行审批系统）。
func (rt *Runtime) respondPendingReviewInTx(
	st *persisted,
	t *taskRecord,
	commandID string,
	expectedRevision uint64,
	decision runmodel.PermissionDecision,
	tamperErr string,
) error {
	action := SteerReviewActionReject
	if decision.Allow {
		action = SteerReviewActionApprove
	}
	in := SteerReviewInput{
		Action:             action,
		PermissionRef:      decision.Command,
		ExpectedRun:        decision.Run,
		ExpectedGrantEpoch: decision.GrantEpoch,
		Approver:           "permission:" + string(decision.Command),
	}
	now := rt.now()
	_, permIdx, err := validatePendingReviewBindings(t, expectedRevision, in, now, false)
	if err != nil {
		return err
	}
	if !decision.Matches(t.Pending[permIdx].Request) {
		return fmt.Errorf("%w: decision does not match pending review request", ErrRevision)
	}
	if decision.Allow {
		return rt.applySteerReviewApproveInTx(st, t, permIdx, commandID, in.Approver, "", tamperErr, now)
	}
	return rt.applySteerReviewRejectInTx(st, t, permIdx, commandID, in.Approver, "用户通过任务审批入口驳回该冻结候选", now)
}

// resetSteerAcceptanceForRetry 在任务重试创建新 run 前重置上次复核状态：
// 旧人工核准/驳回仅绑定旧候选，绝不能沿用到新运行；已绑定的声明式断言则保留并在新运行继续自动机验。
func resetSteerAcceptanceForRetry(t *taskRecord) {
	if t == nil {
		return
	}
	prevReview := t.AcceptanceReview
	t.AcceptanceReview = nil
	t.CandidateContentDigest = ""
	if t.Spec.SteerAcceptance == nil {
		return
	}
	sa := t.Spec.SteerAcceptance.Clone()
	if sa.Status == runmodel.SteerAcceptanceHumanApproved || sa.Status == runmodel.SteerAcceptanceHumanRejected {
		if prevReview != nil && len(prevReview.UnverifiedItems) > 0 {
			sa.PendingItems = slices.Clone(prevReview.UnverifiedItems)
			ids := make([]string, 0, len(prevReview.UnverifiedItems))
			for _, item := range prevReview.UnverifiedItems {
				if id := strings.TrimSpace(item.SteerID); id != "" && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
			sa.PendingSteerIDs = ids
		}
		sa.Status = runmodel.SteerAcceptancePendingVerification
	}
	t.Spec.SteerAcceptance = sa
}
