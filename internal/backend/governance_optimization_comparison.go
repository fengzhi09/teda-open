package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/governance"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

// optimizationComparisonSample retains the private facts used to decide comparability.
type optimizationComparisonSample struct {
	public   uiprotocol.OptimizationSample
	baseline string
	policy   string
	verifier string
	readOnly bool
}

func (s *Service) goalOptimizationComparisons(ctx context.Context, scope optimizationGoalScope) ([]uiprotocol.OptimizationComparison, *uiprotocol.Problem) {
	out := []uiprotocol.OptimizationComparison{}
	g := scope.goal
	if !isCodingSuiteBound(g) || (g.Status != goalbook.GoalActive && g.Status != goalbook.GoalCompleted) {
		return out, nil
	}
	dir, err := s.optimizationStoreDir(scope)
	if err != nil {
		return out, problem(uiprotocol.CodeAccessDenied, "工程可读范围内不能读取私有选取。", false)
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return out, problem(uiprotocol.CodeDependencyUnavailable, "无法读取本工程的私有选取。", true)
	}
	store, err := governance.Open(dir)
	if err != nil {
		return out, problem(uiprotocol.CodeDependencyUnavailable, "无法读取本工程的私有选取。", true)
	}
	selections, err := store.ListOptimizationSelections(g.ID)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(selections) == 0) {
		return out, nil
	}
	if err != nil {
		return out, problem(uiprotocol.CodeDependencyUnavailable, "无法核对本工程的私有选取。", true)
	}
	if p := s.checkCodingSuiteAccess(ctx); p != nil {
		return out, p
	}
	_, grant, p := s.reviewedGoalSuite(ctx)
	if p != nil {
		return out, p
	}
	latest, linked := g.LatestTaskLink(codingSuiteID)
	if !linked {
		return out, nil
	}
	current, p := s.tasks.loadTask(ctx, latest.TaskID)
	if p != nil || !s.optimizationTaskReadable(ctx, scope, latest, current) {
		return out, nil
	}
	for _, selected := range selections {
		if err := ctx.Err(); err != nil {
			return nil, mapError(ctx, err, "已停止核对复测。")
		}
		if report, ok := s.compareOptimizationSelection(ctx, scope, grant, current, selected); ok {
			out = append(out, report)
		}
	}
	if len(out) != 0 {
		confirmed, err := scope.board.GetGoal(g.ID)
		if err != nil || confirmed.Revision != g.Revision {
			return nil, errBoardRevisionMismatch()
		}
		_, grantNow, p := s.reviewedGoalSuite(ctx)
		if p != nil {
			return nil, p
		}
		if grantNow != grant || s.tasks.registeredObservationRoot(scope.workspace) != scope.root {
			return nil, optimizationChanged()
		}
	}
	return out, nil
}

func (s *Service) compareOptimizationSelection(ctx context.Context, scope optimizationGoalScope, grant string, current taskruntime.TaskView, selected governance.SelectedOptimization) (uiprotocol.OptimizationComparison, bool) {
	evidence, selection := selected.Evidence, selected.Selection
	point, g := selection.Opportunity, scope.goal
	if evidence.ProjectBinding != projectBinding(scope.root) || evidence.WorkspaceID != s.boardWorkspaceID() ||
		evidence.WorkspaceRef != scope.workspace.Ref || evidence.GoalID != g.ID || evidence.SpecRevision != g.SpecRevision ||
		evidence.SuiteGrant != grant || evidence.ReleaseRef != codingReleaseRef ||
		point.SuiteID != g.Suite.SuiteID || point.SuiteRevision != g.Suite.SuiteRevision ||
		point.TaskID != evidence.Source.TaskID || point.RunID != evidence.Source.Run ||
		point.EvidenceDigest != optimizationDigest(struct {
			GoalRevision uint64
			Evidence     governance.OptimizationEvidence
		}{selection.GoalRevision, evidence}) {
		return uiprotocol.OptimizationComparison{}, false
	}
	linkIndex := slices.IndexFunc(g.TaskLinks, func(link goalbook.TaskLink) bool { return link.TaskID == point.TaskID })
	if linkIndex < 0 {
		return uiprotocol.OptimizationComparison{}, false
	}
	original := current
	if current.ID != point.TaskID {
		var p *uiprotocol.Problem
		original, p = s.tasks.loadTask(ctx, point.TaskID)
		if p != nil || !s.optimizationTaskReadable(ctx, scope, g.TaskLinks[linkIndex], original) {
			return uiprotocol.OptimizationComparison{}, false
		}
	}
	var source optimizationComparisonSample
	var ok bool
	candidateRun := currentTaskRun(current)
	retried := original.ID == current.ID && candidateRun != nil && string(candidateRun.Run) != point.RunID
	if retried {
		source, ok = s.readOptimizationRetrySource(ctx, scope, original, candidateRun, selected)
	} else {
		source, ok = s.readOptimizationOriginal(ctx, scope, original, selected)
	}
	if !ok || source.baseline != evidence.BaselineDigest {
		return uiprotocol.OptimizationComparison{}, false
	}
	source.public.EvidenceDigest = point.EvidenceDigest
	version := s.optimizationVersion(ctx, evidence.SuiteTarget)
	out := uiprotocol.OptimizationComparison{
		SelectionID: selection.ID, OpportunityID: point.ID, GoalRevision: selection.GoalRevision,
		Opportunity: point, Source: source.public, Attribution: "unproven", Version: &version,
		Status: "pending", Reason: "待按原目标重新审阅并授权复测。",
	}
	if !retried && (current.ID == original.ID || candidateRun == nil || !candidateRun.StartedAt.After(selection.SelectedAt) ||
		!s.optimizationReviewedCandidate(scope, grant, current, candidateRun, selected)) {
		return out, s.optimizationTaskCurrent(ctx, original)
	}

	candidate, ok := s.readOptimizationSample(ctx, scope, current, candidateRun)
	if !ok {
		out.Status, out.Reason = "incomparable", "复测的冻结候选或独立验收证据无法核对。"
		return out, s.optimizationTaskCurrent(ctx, original) && s.optimizationTaskCurrent(ctx, current)
	}
	out.Candidate = &candidate.public
	out.Status, out.Reason = compareOptimizationSamples(source, candidate)
	return out, s.optimizationTaskCurrent(ctx, original) && s.optimizationTaskCurrent(ctx, current)
}

func (s *Service) readOptimizationOriginal(ctx context.Context, scope optimizationGoalScope, original taskruntime.TaskView, selected governance.SelectedOptimization) (optimizationComparisonSample, bool) {
	e := selected.Evidence
	run := original.LastRun
	if run == nil || string(run.Run) != e.Source.Run || original.ActiveRun != nil ||
		original.Revision != e.Source.Revision || run.GrantEpoch != e.Source.GrantEpoch ||
		run.ProfileDigest != e.ProfileDigest || run.VerifierDigest != e.VerifierDigest || original.CodingSuiteTarget != e.SuiteTarget ||
		!original.Stage.Terminal() || original.Stage == taskruntime.StageCanceled ||
		!s.optimizationSignalStillReadable(ctx, scope, original, run, e.Signal) {
		return optimizationComparisonSample{}, false
	}
	return s.readOptimizationSample(ctx, scope, original, run)
}

func (s *Service) readOptimizationRetrySource(ctx context.Context, scope optimizationGoalScope, view taskruntime.TaskView, retry *taskruntime.RunView, selected governance.SelectedOptimization) (optimizationComparisonSample, bool) {
	e := selected.Evidence
	if view.Steer == nil || view.Steer.Acceptance != nil || view.GrantEpoch != e.Source.GrantEpoch || view.CodingSuiteTarget != e.SuiteTarget ||
		retry.GrantEpoch != e.Source.GrantEpoch || retry.FromCheckpoint != "" || !retry.StartedAt.After(selected.Selection.SelectedAt) {
		return optimizationComparisonSample{}, false
	}
	i := slices.IndexFunc(view.Steer.PriorEvidence, func(prior taskruntime.PriorRunEvidence) bool {
		return string(prior.Run) == e.Source.Run && prior.IsCodingRetry() && prior.Revision == e.Source.Revision &&
			prior.GrantEpoch == e.Source.GrantEpoch && prior.ProfileDigest == e.ProfileDigest && prior.VerifierDigest == e.VerifierDigest &&
			prior.Attempt > 0 && prior.Attempt < retry.Attempt && prior.Stage.Terminal() && prior.Stage != taskruntime.StageCanceled &&
			prior.ArchivedAt.After(selected.Selection.SelectedAt)
	})
	if i < 0 {
		return optimizationComparisonSample{}, false
	}
	prior := view.Steer.PriorEvidence[i]
	if !s.optimizationRetryFollowsSelection(ctx, retry, prior.Attempt, selected) {
		return optimizationComparisonSample{}, false
	}
	run := taskruntime.RunView{Run: prior.Run, GrantEpoch: prior.GrantEpoch, ProfileRef: prior.ProfileRef,
		ProfileDigest: prior.ProfileDigest, VerifierDigest: prior.VerifierDigest, RegisteredVerifierDigest: prior.RegisteredVerifierDigest,
		StartedAt: prior.StartedAt}
	if e.Signal.Layer == "L4" {
		current, ok := s.optimizationRouteSignal(ctx, scope, view, &run)
		if !ok || current != e.Signal {
			return optimizationComparisonSample{}, false
		}
	}
	source, ok := s.optimizationSampleHeader(scope, view, &run)
	if !ok {
		return optimizationComparisonSample{}, false
	}
	source.public.State = string(prior.Stage)
	cand, verdict := prior.Candidate, prior.Verification
	if cand == nil {
		return source, true
	}
	if prior.GoalRevision != view.CodingGoalRevision || cand.BaselineDigest != e.BaselineDigest ||
		prior.PatchDigest != e.PatchDigest || prior.SnapshotDigest != e.SnapshotDigest || prior.PlanDigest != e.PlanDigest ||
		cand.PatchDigest != prior.PatchDigest || cand.Task != runmodel.TaskID(view.ID) || cand.Run != run.Run {
		return optimizationComparisonSample{}, false
	}
	source.baseline = cand.BaselineDigest
	verified := s.readOptimizationReport(ctx, view, &run, *cand, verdict)
	if !verified {
		return source, e.Signal.Layer != "L3"
	}
	source.public.VerificationStatus = optimizationVerdict(verdict, prior.Stage, prior.CodingSOPStatus == "passed")
	return source, true
}

func (s *Service) optimizationRetryFollowsSelection(ctx context.Context, retry *taskruntime.RunView, priorAttempt int, selection governance.SelectedOptimization) bool {
	var after uint64
	var edges []taskruntime.EventView
	for range 4 {
		page, err := s.tasks.cfg.Runtime.EssentialEvents(ctx, selection.Evidence.Source.TaskID, after, 200)
		if err != nil {
			return false
		}
		for _, event := range page.Events {
			if event.Kind == taskruntime.EventStageChanged && event.SupersededCodingRun != nil {
				edges = append(edges, event)
			}
		}
		if !page.HasMore || page.NextSeq <= after {
			break
		}
		after = page.NextSeq
	}
	return optimizationRetryChainReaches(edges, retry, priorAttempt, selection)
}

func optimizationRetryChainReaches(edges []taskruntime.EventView, retry *taskruntime.RunView, attempt int, selection governance.SelectedOptimization) bool {
	source := selection.Evidence.Source
	previousRun, previousRevision := source.Run, source.Revision
	for _, edge := range edges {
		prior := edge.SupersededCodingRun
		if prior == nil || prior.Run != previousRun || prior.TaskID != source.TaskID ||
			prior.GrantEpoch != source.GrantEpoch || edge.Epoch != source.GrantEpoch ||
			!prior.Stage.Terminal() || prior.Stage == taskruntime.StageCanceled || !taskRunIDPattern.MatchString(string(edge.Run)) ||
			string(edge.Run) == previousRun || !edge.At.After(selection.Selection.SelectedAt) {
			continue
		}
		if previousRun == source.Run && prior.Revision != source.Revision ||
			previousRun != source.Run && prior.Revision <= previousRevision {
			return false
		}
		attempt++
		if edge.Run == retry.Run {
			return attempt == retry.Attempt
		}
		previousRun, previousRevision = string(edge.Run), prior.Revision
	}
	return false
}

func (s *Service) optimizationTaskReadable(ctx context.Context, scope optimizationGoalScope, link goalbook.TaskLink, view taskruntime.TaskView) bool {
	g := scope.goal
	boundRev, specRev, ok := parseCodingGoalRevision(view.CodingGoalRevision)
	return ok && specRev == g.SpecRevision && link.TaskID == view.ID && link.GoalRevision >= boundRev &&
		(link.SpecRevision == 0 || link.SpecRevision == specRev) && link.SuiteID == g.Suite.SuiteID &&
		link.SuiteRevision == g.Suite.SuiteRevision && link.InvocationID == view.CodingInvocationID &&
		filepath.Clean(view.SourceRoot) == scope.root && s.codingTaskBelongsToGoal(view, g.ID) &&
		strings.TrimSpace(view.Goal) == strings.TrimSpace(codingGoalText(g)) && s.registeredRecoveryInputs(view) &&
		s.recheckCodingBusinessSuite(ctx, view.CodingSuiteTarget) == nil
}

func (s *Service) optimizationSignalStillReadable(ctx context.Context, scope optimizationGoalScope, view taskruntime.TaskView, run *taskruntime.RunView, signal governance.OptimizationSignal) bool {
	switch signal.Layer {
	case "L3":
		current, ok := s.optimizationVerificationSignal(ctx, view, run)
		return ok && current == signal
	case "L4":
		current, ok := s.optimizationRouteSignal(ctx, scope, view, run)
		return ok && current == signal
	default:
		signals, err := s.optimizationRunSignals(ctx, view, run)
		return err == nil && slices.Contains(signals, signal)
	}
}

func (s *Service) optimizationReviewedCandidate(scope optimizationGoalScope, grant string, view taskruntime.TaskView, run *taskruntime.RunView, selected governance.SelectedOptimization) bool {
	command, ok := strings.CutPrefix(view.CodingInvocationID, "coding:")
	if !ok || run.Attempt != 1 || string(run.Command) != command || run.FromCheckpoint != "" {
		return false
	}
	receipt, found, p := s.loadGoalStartReceipt(command)
	return p == nil && found && receipt.Completed && receipt.Review != nil && receipt.CommandID == command &&
		receipt.WorkspaceID == selected.Evidence.WorkspaceID && receipt.GoalID == scope.goal.ID && receipt.TaskID == view.ID &&
		receipt.SuiteID == scope.goal.Suite.SuiteID && receipt.SuiteRevision == scope.goal.Suite.SuiteRevision &&
		receipt.VerifierDigest == run.VerifierDigest && receipt.Review.SuiteGrant == grant &&
		receipt.Review.SuiteDigest == goalReviewHash(view.CodingSuiteTarget) &&
		receipt.Review.Plan.IssuedAt.After(selected.Selection.SelectedAt) && receipt.Review.Plan.WorkspaceRoot == scope.root
}

func (s *Service) optimizationSampleHeader(scope optimizationGoalScope, view taskruntime.TaskView, run *taskruntime.RunView) (optimizationComparisonSample, bool) {
	profile := s.tasks.profiles[run.ProfileRef]
	if !taskRunIDPattern.MatchString(string(run.Run)) || run.GrantEpoch != view.GrantEpoch ||
		profile == nil || !profile.Available || profile.Runtime.Digest != run.ProfileDigest ||
		!s.tasks.deliveryVerifierRegistered(scope.workspace, run.RegisteredVerifierDigest, run.VerifierDigest) {
		return optimizationComparisonSample{}, false
	}
	policy, p := requiredEvidencePolicy(scope.workspace, view.VerifierRef, scope.goal.RequiredChecks)
	if p != nil || policy != view.CodingEvidencePolicyDigest {
		return optimizationComparisonSample{}, false
	}
	row := optimizationComparisonSample{policy: policy, verifier: run.VerifierDigest, readOnly: len(view.SourceReadOnly) > 0}
	row.public = uiprotocol.OptimizationSample{
		TaskID: view.ID, RunID: string(run.Run), SuiteID: scope.goal.Suite.SuiteID, SuiteRevision: scope.goal.Suite.SuiteRevision,
		VersionPinned: view.CodingSuiteTarget.Pin.InstallationID != "" && view.CodingSuiteTarget.PackageDigest != "",
		State:         string(view.Stage), VerificationStatus: "unknown",
	}
	return row, true
}

func (s *Service) readOptimizationSample(ctx context.Context, scope optimizationGoalScope, view taskruntime.TaskView, run *taskruntime.RunView) (optimizationComparisonSample, bool) {
	row, ok := s.optimizationSampleHeader(scope, view, run)
	if !ok {
		return row, false
	}
	if !view.Stage.Terminal() {
		row.public.VerificationStatus = "pending"
		return row, true
	}
	if view.Candidate == nil {
		return row, true
	}
	dc, err := s.tasks.cfg.Runtime.DeliveryContext(ctx, view.ID, run.Run)
	if err != nil || dc.CandidateContentDigest == "" || dc.Revision != view.Revision || dc.Candidate.Task != runmodel.TaskID(view.ID) ||
		!dc.Candidate.BelongsTo(dc.Spec) || dc.Spec.GrantEpoch != run.GrantEpoch ||
		strings.TrimSpace(dc.Spec.Spec.Goal) != strings.TrimSpace(view.Goal) || dc.CodingSOP == nil ||
		dc.CodingSOP.ReleaseRef != codingReleaseRef || dc.CodingSOP.SnapshotDigest == "" ||
		dc.CodingSOP.PatchDigest != dc.Candidate.PatchDigest || dc.Spec.Spec.SteerAcceptance != nil {
		return optimizationComparisonSample{}, false
	}
	row.baseline = dc.Candidate.BaselineDigest
	v := dc.Verification
	if !s.readOptimizationReport(ctx, view, run, dc.Candidate, v) {
		return row, true
	}
	row.public.VerificationStatus = optimizationVerdict(v, view.Stage, dc.Deliverable)
	row.public.EvidenceDigest = optimizationDigest([]any{dc.Candidate, dc.CodingSOP.SnapshotDigest, v.VerifierDigest, v.Verdict, v.RequiredCheckSkipped, v.ReportDigest})
	return row, true
}

func (s *Service) readOptimizationReport(ctx context.Context, view taskruntime.TaskView, run *taskruntime.RunView, cand runmodel.Candidate, verdict *runmodel.VerificationResult) bool {
	if verdict == nil || !verdict.BelongsTo(cand) || verdict.VerifierDigest != run.VerifierDigest ||
		!verdict.Verdict.Known() || !verification.IsSHA256Hex(verdict.ReportDigest) || s.tasks.cfg.Artifacts == nil {
		return false
	}
	kind, _, ok := verification.ParseArtifactRef(verdict.Report)
	if !ok || kind != "report" {
		return false
	}
	args := uiprotocol.ArtifactsGetArgs{TaskID: view.ID, Ref: verdict.Report, ExpectedRun: string(run.Run),
		ExpectedCandidateID: string(cand.ID), ExpectedPatchDigest: cand.PatchDigest, ExpectedVerifierDigest: verdict.VerifierDigest}
	target, p := resolveArtifactTargetFor(view, args, artifactReadOptimizationReport)
	if p != nil {
		return false
	}
	target.binding.MaxBytes = 1
	var report verification.VerifiedArtifactPage
	var err error
	if reader, ok := s.tasks.cfg.Artifacts.(verification.BoundArtifactReader); ok {
		report, err = reader.ReadBoundArtifact(ctx, target.binding, 0)
	} else {
		report, err = readAndVerifyFallbackArtifact(ctx, s.tasks.cfg.Artifacts, target.binding, 0)
	}
	return err == nil && report.ContentDigest == verdict.ReportDigest &&
		(verdict.Verdict != runmodel.VerdictVerified || report.ReportVerdict == runmodel.VerdictVerified)
}

func optimizationVerdict(v *runmodel.VerificationResult, stage taskruntime.Stage, deliverable bool) string {
	switch {
	case v.RequiredCheckSkipped || v.Verdict == runmodel.VerdictInconclusive:
		return "inconclusive"
	case v.Verdict == runmodel.VerdictVerified && stage == taskruntime.StageSucceeded && deliverable:
		return "verified"
	case v.Verdict == runmodel.VerdictRejected && stage == taskruntime.StageVerificationFail:
		return "rejected"
	default:
		return "unknown"
	}
}

func (s *Service) optimizationTaskCurrent(ctx context.Context, view taskruntime.TaskView) bool {
	current, err := s.tasks.cfg.Runtime.Get(ctx, view.ID)
	return err == nil && current.Revision == view.Revision && current.GrantEpoch == view.GrantEpoch && current.Stage == view.Stage &&
		s.recheckCodingBusinessSuite(ctx, current.CodingSuiteTarget) == nil
}

func compareOptimizationSamples(source, candidate optimizationComparisonSample) (string, string) {
	switch {
	case candidate.public.VerificationStatus == "pending":
		return "pending", "复测已获授权，等待独立验收。"
	case source.verifier != candidate.verifier || source.policy != candidate.policy:
		return "incomparable", "两个运行的独立验收器、断言或验收范围不同。"
	case source.readOnly || candidate.readOnly:
		return "incomparable", "无法确认两次运行使用了相同的冻结参考资料。"
	case source.baseline == "" || candidate.baseline == "":
		return "incomparable", "原运行或复测缺少可核对的冻结基线。"
	case source.baseline != candidate.baseline:
		return "incomparable", "两次运行的工程冻结基线不同。"
	}
	before, after := source.public.VerificationStatus, candidate.public.VerificationStatus
	if (before != "verified" && before != "rejected") || (after != "verified" && after != "rejected") {
		return "incomparable", "原运行或复测没有完整且可判定的独立验收。"
	}
	switch {
	case before == after:
		return "unchanged", "同一目标、基线和验收口径下，独立验收结论相同。"
	case after == "verified":
		return "improved", "同一目标、基线和验收口径下，独立验收从拒绝变为通过。"
	default:
		return "regressed", "同一目标、基线和验收口径下，独立验收从通过变为拒绝。"
	}
}
