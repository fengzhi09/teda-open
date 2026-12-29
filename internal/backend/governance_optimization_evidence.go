package backend

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"teda/internal/codingsop"
	"teda/internal/feedback"
	"teda/internal/governance"
	"teda/internal/resourceapi"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func (s *Service) goalOptimizationPoints(ctx context.Context, scope optimizationGoalScope) ([]optimizationPoint, *uiprotocol.Problem) {
	g := scope.goal
	link, linked := g.LatestTaskLink(codingSuiteID)
	if !linked || !isCodingSuiteBound(g) {
		return nil, nil
	}
	view, p := s.tasks.loadTask(ctx, link.TaskID)
	if p != nil {
		return nil, p
	}
	if filepath.Clean(view.SourceRoot) != scope.root || !s.codingTaskBelongsToGoal(view, g.ID) {
		return nil, problem(uiprotocol.CodeAccessDenied, "任务回执不属于当前目标和工程。", false)
	}
	if !codingGoalAcceptsSync(g, view) || !s.registeredRecoveryInputs(view) ||
		link.InvocationID != view.CodingInvocationID || link.SuiteRevision != g.Suite.SuiteRevision {
		return nil, nil
	}
	_, specRev, ok := parseCodingGoalRevision(view.CodingGoalRevision)
	run := view.LastRun
	if !ok || specRev == 0 || specRev != g.SpecRevision || run == nil || view.ActiveRun != nil ||
		!taskRunIDPattern.MatchString(string(run.Run)) || run.GrantEpoch != view.GrantEpoch ||
		!view.Stage.Terminal() || view.Stage == taskruntime.StageCanceled {
		return nil, nil
	}
	profile := s.tasks.profiles[run.ProfileRef]
	if profile == nil || !profile.Available || profile.Runtime.Digest != run.ProfileDigest ||
		!s.tasks.deliveryVerifierRegistered(scope.workspace, run.RegisteredVerifierDigest, run.VerifierDigest) {
		return nil, problem(uiprotocol.CodeRegistrationChanged, "原运行档位或独立验收登记已变化。", false)
	}
	if p := s.checkCodingSuiteAccess(ctx); p != nil {
		return nil, p
	}
	if p := s.recheckCodingBusinessSuite(ctx, view.CodingSuiteTarget); p != nil {
		return nil, p
	}
	_, grant, p := s.reviewedGoalSuite(ctx)
	if p != nil {
		return nil, p
	}
	// A reviewed run already has a grant receipt. Reissuing its permission cannot restore the old grant generation.
	if command, ok := strings.CutPrefix(view.CodingInvocationID, "coding:"); ok {
		receipt, found, p := s.loadGoalStartReceipt(command)
		if p != nil {
			return nil, p
		}
		if found && receipt.Review != nil &&
			(receipt.GoalID != g.ID || receipt.TaskID != view.ID || receipt.Review.SuiteGrant != grant ||
				receipt.Review.SuiteDigest != goalReviewHash(view.CodingSuiteTarget)) {
			return nil, problem(uiprotocol.CodeAccessDenied, "原运行的套件授权或固定版本已变化。", false)
		}
	}
	base := governance.OptimizationEvidence{
		WorkspaceID: s.boardWorkspaceID(), WorkspaceRef: scope.workspace.Ref, ProjectBinding: projectBinding(scope.root),
		GoalID: g.ID, SpecRevision: g.SpecRevision, SuiteTarget: view.CodingSuiteTarget, SuiteGrant: grant,
		ReleaseRef: codingReleaseRef, ProfileDigest: run.ProfileDigest, VerifierDigest: run.VerifierDigest,
		Source: governance.SourceVersion{TaskID: view.ID, Run: string(run.Run), Revision: view.Revision, GrantEpoch: view.GrantEpoch},
	}
	if view.Candidate != nil && view.Candidate.Task == runmodel.TaskID(view.ID) && view.Candidate.Run == run.Run {
		base.BaselineDigest = view.Candidate.BaselineDigest
	}
	if sop := view.CodingSOP; sop != nil && sop.ReleaseRef == codingReleaseRef && sop.GoalID == g.ID && sop.GoalRevision == view.CodingGoalRevision {
		base.PlanDigest, base.SnapshotDigest, base.PatchDigest = sop.PlanDigest, sop.SnapshotDigest, sop.PatchDigest
	}
	signals, err := s.optimizationRunSignals(ctx, view, run)
	if err != nil {
		return nil, mapError(ctx, err, "当前任务的执行回执暂不可核对。")
	}
	if signal, ok := s.optimizationVerificationSignal(ctx, view, run); ok {
		signals = append(signals, signal)
	}
	if signal, ok := s.optimizationRouteSignal(ctx, scope, view, run); ok {
		signals = append(signals, signal)
	}
	if len(signals) == 0 {
		return nil, nil
	}
	latest, err := scope.board.GetGoal(g.ID)
	if err != nil || latest.Revision != g.Revision {
		return nil, errBoardRevisionMismatch()
	}
	confirmed, err := s.tasks.cfg.Runtime.Get(ctx, view.ID)
	if err != nil || confirmed.Revision != view.Revision || confirmed.GrantEpoch != view.GrantEpoch ||
		confirmed.Stage != view.Stage || confirmed.LastRun == nil || confirmed.LastRun.Run != run.Run {
		return nil, optimizationChanged()
	}
	_, grantNow, p := s.reviewedGoalSuite(ctx)
	if p != nil {
		return nil, p
	}
	if grantNow != grant || s.tasks.registeredObservationRoot(scope.workspace) != scope.root {
		return nil, optimizationChanged()
	}
	if p := s.recheckCodingBusinessSuite(ctx, view.CodingSuiteTarget); p != nil {
		return nil, p
	}
	points := make([]optimizationPoint, 0, len(signals))
	for _, signal := range signals {
		evidence := base
		evidence.Signal = signal
		id := optimizationDigest([]any{"teda.optimization.v1", base.WorkspaceID, base.ProjectBinding, g.ID, view.ID, run.Run, signal.Kind})
		digest := optimizationDigest(struct {
			GoalRevision uint64
			Evidence     governance.OptimizationEvidence
		}{g.Revision, evidence})
		pinned := evidence.SuiteTarget.Pin.InstallationID != "" && evidence.SuiteTarget.PackageDigest != ""
		points = append(points, optimizationPoint{
			public: uiprotocol.OptimizationOpportunity{
				ID: id, Layer: signal.Layer, Kind: signal.Kind, Summary: signal.Summary(), Step: signal.Step,
				TaskID: view.ID, RunID: string(run.Run), SuiteID: g.Suite.SuiteID, SuiteRevision: g.Suite.SuiteRevision,
				EvidenceDigest: digest, VersionPinned: pinned,
			},
			evidence: evidence,
		})
	}
	return points, nil
}

func (s *Service) optimizationRunSignals(ctx context.Context, view taskruntime.TaskView, run *taskruntime.RunView) ([]governance.OptimizationSignal, error) {
	var signals []governance.OptimizationSignal
	seen := map[string]bool{}
	add := func(signal governance.OptimizationSignal) {
		if !seen[signal.Kind] {
			seen[signal.Kind] = true
			signals = append(signals, signal)
		}
	}
	// A bounded read can prove a retained receipt. Absence from these pages proves nothing.
	var after uint64
	for range 4 {
		page, err := s.tasks.cfg.Runtime.Events(ctx, view.ID, after, 200)
		if err != nil {
			return nil, err
		}
		for _, event := range page.Events {
			if event.Run != run.Run || event.Epoch != run.GrantEpoch || event.At.Before(run.StartedAt) {
				continue
			}
			if tool := event.Tool; tool != nil &&
				(tool.ValidFor(runmodel.TaskID(view.ID), run.Run, "plan") || tool.ValidFor(runmodel.TaskID(view.ID), run.Run, "execute")) &&
				slices.Contains([]runmodel.ToolStatus{runmodel.ToolMissingID, runmodel.ToolOrphaned, runmodel.ToolConflict}, tool.Status) {
				add(governance.OptimizationSignal{
					Layer: "L1", Kind: "tool_receipt_unlinked", Sequence: event.Seq, Receipt: optimizationDigest(tool),
				})
			}
		}
		if !page.HasMore || page.NextSeq <= after {
			break
		}
		after = page.NextSeq
	}
	if view.Stage == taskruntime.StageFailed && view.Failure != nil &&
		slices.Contains([]taskruntime.FailureKind{taskruntime.FailureRunError, taskruntime.FailureRunFailed, taskruntime.FailureFreezeError}, view.Failure.Kind) {
		if step := optimizationFailedStep(view); step != "" {
			add(governance.OptimizationSignal{Layer: "L2", Kind: "step_execution_failed", Step: step, Receipt: optimizationDigest(step)})
		}
	}
	lifecycle, err := s.tasks.cfg.Runtime.RunLifecycle(view.SourceRoot, view.ID, run.Run, run.GrantEpoch, 200)
	if err != nil {
		return nil, err
	}
	for _, event := range lifecycle {
		if event.At.Before(run.StartedAt) {
			continue
		}
		signal, ok := governance.LifecycleOptimization(taskLifecycleObservation(event))
		if ok && signal.Layer != "L3" {
			add(signal)
		}
	}

	return signals, nil
}

func optimizationFailedStep(view taskruntime.TaskView) string {
	sop := view.CodingSOP
	if sop == nil || sop.ReleaseRef != codingReleaseRef || sop.GoalID != view.CodingGoalID || sop.GoalRevision != view.CodingGoalRevision {
		return ""
	}
	for _, node := range sop.Nodes {
		switch node.ID {
		case "plan", "implement", "freeze":
			if node.Status == codingsop.NodeStatusFailed {
				return node.ID
			}
		}
	}
	return ""
}

func (s *Service) optimizationVerificationSignal(ctx context.Context, view taskruntime.TaskView, run *taskruntime.RunView) (governance.OptimizationSignal, bool) {
	signal := governance.OptimizationSignal{Layer: "L3", Step: "verdict"}
	result, candidate := view.Verification, view.Candidate
	if result == nil || candidate == nil || candidate.Task != runmodel.TaskID(view.ID) || candidate.Run != run.Run ||
		!result.BelongsTo(*candidate) || result.VerifierDigest == "" || result.VerifierDigest != run.VerifierDigest ||
		(view.Stage != taskruntime.StageVerificationFail && view.Stage != taskruntime.StageFailed) {
		return signal, false
	}
	switch {
	case result.RequiredCheckSkipped:
		signal.Kind = "required_check_missing"
	case result.Verdict == runmodel.VerdictRejected && view.Stage == taskruntime.StageVerificationFail:
		signal.Kind = "verification_rejected"
	case result.Verdict == runmodel.VerdictInconclusive:
		signal.Kind = "verification_inconclusive"
	default:
		return signal, false
	}
	if !s.readOptimizationReport(ctx, view, run, *candidate, result) {
		return governance.OptimizationSignal{}, false
	}
	signal.Receipt = optimizationDigest([]any{candidate.ID, candidate.PatchDigest, result.VerifierDigest, result.Verdict, result.RequiredCheckSkipped, result.ReportDigest})
	return signal, true
}

func (s *Service) optimizationRouteSignal(ctx context.Context, scope optimizationGoalScope, view taskruntime.TaskView, run *taskruntime.RunView) (governance.OptimizationSignal, bool) {
	roots := slices.Clone(s.roots)
	for _, workspace := range s.tasks.cfg.Workspaces {
		roots = append(roots, workspace.Root)
		for _, readable := range workspace.ReadOnly {
			roots = append(roots, readable.Path)
		}
	}
	host := feedback.HostIdentity{WorkspaceID: s.boardWorkspaceID(), ProjectID: scope.workspace.Ref, ProjectRoot: scope.root, ReadRoots: roots}
	var (
		after   uint64
		through *uint64
		binding string
	)
	// A domain consultation decline is distinct from gateway denial and ambiguous timeout receipts.
	for range 4 {
		page, err := feedback.PageHostWindow(ctx, host, binding, after, through, 128)
		if err != nil {
			return governance.OptimizationSignal{}, false
		}
		binding, after, through = page.Binding, page.NextSeq, &page.ThroughSeq
		for _, row := range page.Receipts {
			fact := row.Fact
			ask := fact.Ask
			if ask == nil || ask.Phase != "declined" || ask.Tool != resourceapi.ToolAskL3 ||
				ask.SourceProof == "" || fact.At.Before(run.StartedAt) {
				continue
			}
			found, exists, err := feedback.LookupHostHandling(ctx, host, ask.HandlingID)
			if err != nil || !exists {
				continue
			}
			h := found.Handling
			if found.Transfer != nil {
				h = &found.Transfer.Receiver
			}
			if h == nil || h.Layer != "L4" || h.TaskID != view.ID || h.RunID != string(run.Run) || h.GoalRevision != view.CodingGoalRevision ||
				h.BSPID != codingBillableEntry.SuiteID || h.BSPRevision != scope.goal.Suite.SuiteRevision {
				continue
			}
			proof := feedback.AskSourceProof(h.ID, h.TaskID, h.ActorID, h.ActorVersion, h.GoalRevision)
			if !constantTimeEqual(proof, ask.SourceProof) {
				continue
			}
			verified, err := feedback.PageHostWindow(ctx, host, binding, 0, nil, 0)
			if err != nil || verified.Binding != binding {
				return governance.OptimizationSignal{}, false
			}
			return governance.OptimizationSignal{
				Layer: "L4", Kind: "route_consultation_declined", Sequence: uint64(row.Sequence),
				Receipt: optimizationDigest([]string{fact.EventID, fact.EvidenceID, h.ID}), SourceBinding: binding,
			}, true
		}
		if !page.HasMore {
			break
		}
	}
	return governance.OptimizationSignal{}, false
}
