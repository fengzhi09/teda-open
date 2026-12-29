package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

type goalReviewReceipt struct {
	RetestSelectionID string                      `json:"retest_selection_id,omitempty"`
	Plan              runmodel.ReviewedCodingPlan `json:"plan"`
	SuiteGrant        string                      `json:"suite_grant"`
	SuiteDigest       string                      `json:"suite_digest"`
	PolicyDigest      string                      `json:"policy_digest"`
	BindSpec          bool                        `json:"bind_spec,omitempty"`
}

func reviewedGoalBindingCommand(command string) string {
	return shortHash("review-bind:", command, 24)
}

func validateReviewedGoalStartArgs(ctx context.Context, args uiprotocol.GoalsStartArgs, mode goalStartMode, ws, config string, presales bool) *uiprotocol.Problem {
	if args.ReviewedPlan.RetestSelectionID != "" {
		if p := trustedOptimizationWeb(ctx); p != nil {
			return p
		}
	}
	switch {
	case responseViewOf(ctx) != viewCurrent:
		return problem(uiprotocol.CodeVersionUnsupported, "已审阅方案需要当前界面协议。", false)
	case !args.ReviewedPlan.Approved || args.ReviewedPlan.Authorization == "":
		return problem(uiprotocol.CodeConsentRequired, "请先审阅本目标的完整方案，再明确允许执行和核验。", false)
	case mode != goalStartModeExistingGoal || presales || ws == "" || config == "":
		return taskInvalid("已审阅方案只能启动当前工程中配置已核对的原编程目标。")
	case len(args.ReadRefs) != 0 || args.ConfirmedPlanDigest != "":
		return taskInvalid("本次审阅方案的授权不包含外部参考或其他规划流程。")
	}
	return nil
}

func (s *Service) confirmReviewedGoalPlan(ctx context.Context, st *goalbook.Store, req *preparedGoalStart) (goalbook.Goal, *goalReviewReceipt, *uiprotocol.Problem) {
	var g goalbook.Goal
	approval := req.reviewedPlan
	proof, ok := s.readGoalReviewProof(approval.Authorization, "authorization")
	if !ok || proof.PlanDigest != approval.Digest || proof.Expires != approval.ExpiresAt || proof.RetestSelectionID != approval.RetestSelectionID {
		return g, nil, problem(uiprotocol.CodePlanMismatch, "找不到与本次确认相符的目标方案，请重新审阅。", false)
	}
	if !goalReviewProofFresh(proof) {
		return g, nil, problem(uiprotocol.CodeSnapshotExpired, "已审阅方案过期，请刷新后重新确认。", false)
	}
	g, err := st.GetGoal(req.goalID)
	if err != nil {
		return g, nil, boardProblem(err)
	}
	if p := validateReviewGoal(g, req.expectedGoalRev); p != nil {
		return g, nil, p
	}
	if req.topicID != "" && req.topicID != g.TopicID || g.Suite != nil && !isCodingSuiteBound(g) {
		return g, nil, problem(uiprotocol.CodePlanMismatch, "目标当前归属或套件绑定与已审阅方案不一致。", false)
	}
	if link, ok := g.ActiveTaskLink(); ok {
		view, err := s.tasks.cfg.Runtime.Get(ctx, link.TaskID)
		if err != nil || !view.Stage.Terminal() {
			return g, nil, problem(uiprotocol.CodeConflict, "原目标已有待核对的执行任务，请先查看进度或交付回执。", false)
		}
	}
	draft, p := mergeReviewedGoalDraft(g, req.draft)
	if p != nil {
		return g, nil, p
	}
	if !reflect.DeepEqual(draft, req.draft) {
		return g, nil, problem(uiprotocol.CodePlanMismatch, "启动草稿与已审阅的完整目标约束或验收条件不符。", false)
	}
	var retestVerifierDigest string
	if approval.RetestSelectionID != "" {
		digest, p := s.checkGoalRetestStart(ctx, g, req, approval.RetestSelectionID)
		if p != nil {
			return g, nil, p
		}
		retestVerifierDigest = digest
	}
	if g.Suite != nil {
		dims := fromGoalbookDimensions(g.Suite.Dimensions)
		if !reflect.DeepEqual(dims, req.dimensions) {
			return g, nil, problem(uiprotocol.CodePlanMismatch, "启动范围与原目标固定的套件条件不符。", false)
		}
	}
	live, err := s.loadLiveSuites(ctx)
	if err != nil {
		return g, nil, mapError(ctx, err, "无法核对套件授权。")
	}
	if p := s.reviewedGoalProjectionGuard(ctx, s.reviewedGoalRoot(), req); p != nil {
		return g, nil, p
	}
	if p := s.bindReviewedGoalVerification(req); p != nil {
		return g, nil, p
	}
	if approval.RetestSelectionID != "" {
		if p := goalRetestVerifierDigestMatches(retestVerifierDigest, req.verification.Digest); p != nil {
			return g, nil, p
		}
	}
	var artifactFacts []uiprotocol.GoalReviewArtifactOut
	var baselinePresetDigest string
	if proof.ArtifactPlatformsSet && len(proof.ArtifactPlatforms) > 0 {
		if s.tasks.cfg.Runtime == nil {
			return g, nil, problem(uiprotocol.CodeDependencyUnavailable, "带平台实物的方案需要受保护的固定源投影证明，当前无法核对。", false)
		}
		artifactFacts, baselinePresetDigest = s.reviewGoalArtifacts(s.reviewedGoalRoot(), proof.ArtifactPlatforms, reviewedGoalArtifactTargetFiles(req.assertions), req.workspaceRef)
		if proof.ArtifactFactsDigest == "" || reviewArtifactFactsDigest(artifactFacts) != proof.ArtifactFactsDigest || proof.BaselinePresetDigest != baselinePresetDigest {
			return g, nil, problem(uiprotocol.CodePlanMismatch, "工具链登记身份、模板事实或基线预设字节与已审阅方案不一致，旧批准不能沿用，请重新审阅。", false)
		}
	}
	plan, p := s.buildReviewedGoalPlan(ctx, g, draft, req.dimensions, approval.Steps, req.assertions, req.budgetPolicy, req.deadlineSeconds, live, proof.ArtifactPlatforms, proof.ArtifactPlatformsDeclared, artifactFacts)
	if p != nil {
		return g, nil, p
	}
	if plan.digest == "" || plan.digest != approval.Digest {
		return g, nil, problem(uiprotocol.CodePlanMismatch, "目标方案、授权或工程文件已有变化，请重新审阅。", false)
	}
	settings, p := s.reviewedGoalSettings(ctx, req.budgetPolicy, req.deadlineSeconds)
	if p != nil {
		return g, nil, p
	}
	if proof.EffectivePolicy != goalReviewHash(settings) {
		return g, nil, problem(uiprotocol.CodePlanMismatch, "任务预算或期限已变化，请重新审阅。", false)
	}
	if p := s.checkReviewedGoalSelection(req, proof); p != nil {
		return g, nil, p
	}
	if p := s.checkReviewedGoalArtifactScope(ctx, proof, plan.root, req, plan.plan.TargetFiles, artifactFacts, baselinePresetDigest); p != nil {
		return g, nil, p
	}
	if !goalReviewProofFresh(proof) {
		return g, nil, problem(uiprotocol.CodeSnapshotExpired, "已审阅方案过期，请刷新后重新确认。", false)
	}
	if p := s.prepareReviewedCodingFiles(ctx, live); p != nil {
		return g, nil, p
	}
	planJSON, err := json.Marshal(plan.plan)
	if err != nil {
		return g, nil, problem(uiprotocol.CodeInternal, "无法记录已确认的目标方案。", false)
	}
	digest, err := taskruntime.ReviewedPlanDigest(plan.plan, plan.plan.TargetFiles)
	if err != nil {
		return g, nil, taskInvalid("无法核对已确认的目标文件。")
	}
	issued := time.Now().UTC()
	if !goalReviewProofFresh(proof) {
		return g, nil, problem(uiprotocol.CodeSnapshotExpired, "已审阅方案过期，请刷新后重新确认。", false)
	}
	expires := settings.authorizationEnd(issued)
	if !expires.IsZero() && !expires.After(issued) {
		return g, nil, problem(uiprotocol.CodeBudgetExceeded, "本次任务的预算期限已到，请先核对任务预算。", false)
	}
	return g, &goalReviewReceipt{
		RetestSelectionID: approval.RetestSelectionID,
		SuiteDigest:       goalReviewHash(plan.suite), SuiteGrant: plan.suiteGrant, PolicyDigest: proof.EffectivePolicy,
		BindSpec: g.Suite == nil || !slices.Equal(cleanGoalStartStrings(g.Constraints), draft.Constraints) ||
			!slices.Equal(cleanGoalStartStrings(g.Acceptance), draft.Acceptance) ||
			!goalcheck.EqualRequiredChecks(g.RequiredChecks, domainRequiredChecks(draft.RequiredChecks)),
		Plan: runmodel.ReviewedCodingPlan{
			ReviewRef: shortHash("review:", approval.Digest, 24), CommandID: req.cmdID,
			GoalID: g.ID, WorkspaceRoot: plan.root, BaselineDigest: plan.baseline, PlanDigest: digest,
			VerifierRef: req.verification.Ref, VerifierDigest: req.verification.Digest,
			AllowedPaths: plan.plan.TargetFiles, PlanJSON: string(planJSON),
			Approver: "local-user:" + req.workspaceID, IssuedAt: issued, ExpiresAt: expires, NoAdditionalDeadline: expires.IsZero(),
			ArtifactPlatforms: slices.Clone(proof.ArtifactPlatforms), ArtifactPlatformsSet: true,
			ArtifactFactsDigest: proof.ArtifactFactsDigest, BaselinePresetDigest: proof.BaselinePresetDigest,
			ArtifactToolchains: artifactPlatformDigests(artifactFacts, true), ArtifactTemplates: artifactPlatformDigests(artifactFacts, false),
		},
	}, nil
}

func (s *Service) reviewedGoalProjectionGuard(ctx context.Context, root string, req *preparedGoalStart) *uiprotocol.Problem {
	if s.tasks.cfg.Runtime == nil {
		return nil
	}
	chosen, p := s.selectReviewedGoalRunMeta(req.profileRef, req.workspaceRef, req.verifierRef, req.draft)
	if p != nil {
		return problem(uiprotocol.CodeDependencyUnavailable, "无法用受信登记元数据确定本次实际工程、档位与验收根；缺少这些证据不能确认原目标写入或准备执行。", false)
	}
	if cleanRealPath(chosen.workspace.Root) != root {
		return problem(uiprotocol.CodeDependencyUnavailable, "当前工程根与受信登记不唯一或已变化，缺少可核对的保护证据，不能确认原目标写入或准备执行。", false)
	}
	spec := runmodel.TaskSpec{Runtime: chosen.profile.Runtime, Workspace: runmodel.WorkspaceGrant{Root: root}, Verification: chosen.verifier}
	projection, err := s.tasks.cfg.Runtime.ReviewedSourceProjection(ctx, spec)
	if err != nil || projection.Scoped {
		return problem(uiprotocol.CodeDependencyUnavailable, "受保护工程尚无已验证隔离投影或只读源投影无法核对，不能确认原目标写入或准备执行。", false)
	}
	return nil
}

func (s *Service) checkReviewedGoalSelection(req *preparedGoalStart, proof goalReviewProof) *uiprotocol.Problem {
	changed := problem(uiprotocol.CodeRegistrationChanged, "实际执行模型、隔离、验收器或登记与已审核的组合不符，请重查方案。", false)
	if len(req.assertions) == 0 {
		return taskInvalid("一次执行与核验需要已审阅的声明式断言。")
	}
	if proof.ManagedDigest == "" {
		if proof.ConfigRevision != req.expectedConfigRev || proof.ProfileRef != req.profileRef ||
			proof.WorkspaceRef != req.workspaceRef || proof.VerifierRef != req.verifierRef ||
			proof.VerifierDigest != req.verification.Digest {
			return changed
		}
		chosen, p := s.selectReviewedGoalRun(req.profileRef, req.workspaceRef, req.verifierRef, req.draft, req.assertions)
		if p != nil {
			return p
		}
		if chosen.profile.Agent != proof.Agent || chosen.profile.Model != proof.Model || chosen.profile.ModelRef != proof.ModelRef || reviewedGoalIsolation(chosen.profile) != proof.Isolation {
			return changed
		}
		return nil
	}
	configRev := proof.ConfigRevision
	if configRev == "" {
		prepared, ok := s.readGoalReviewProof(req.reviewedPlan.Preparation, "preparation")
		if !ok || !goalReviewProofFresh(prepared) || prepared.ManagedDigest != proof.ManagedDigest ||
			prepared.AssertionsDigest != proof.AssertionsDigest || prepared.Agent != proof.Agent ||
			prepared.Model != proof.Model || prepared.Isolation != proof.Isolation {
			return changed
		}
		configRev = prepared.ConfigRevision
	}
	if configRev != req.expectedConfigRev || proof.AssertionsDigest != goalReviewAssertionDigest(req.assertions) {
		return changed
	}
	chosen, p := s.selectReviewedGoalRun("", "", "", req.draft, req.assertions)
	if p != nil {
		return p
	}
	if chosen.profile.Ref != req.profileRef || chosen.workspace.Ref != req.workspaceRef ||
		chosen.verifier.Ref != req.verifierRef || chosen.verifier.Digest != req.verification.Digest ||
		chosen.profile.Agent != proof.Agent || chosen.profile.Model != proof.Model ||
		(proof.ModelRef != "" && chosen.profile.ModelRef != proof.ModelRef) || reviewedGoalIsolation(chosen.profile) != proof.Isolation {
		return changed
	}
	return nil
}

// bindReviewedGoalVerification 只在保护判定通过后的实际新派发/未链接继续路径绑定本次验收内容；
// 以实际摘要空判断是否尚未绑定，已绑定则保持原值，避免空 req 摘要导致旧回执续跑被误拒。
func (s *Service) bindReviewedGoalVerification(req *preparedGoalStart) *uiprotocol.Problem {
	if req == nil || req.reviewedPlan == nil || strings.TrimSpace(req.verification.Digest) != "" {
		return nil
	}
	meta, p := s.selectReviewedGoalRunMeta(req.profileRef, req.workspaceRef, req.verifierRef, req.draft)
	if p != nil {
		return p
	}
	bound, err := verification.BindGoalAssertionsWithBudget(meta.verifier, req.assertions, s.tasks.treeBudget())
	if err != nil {
		return goalAssertionProblem(err)
	}
	req.verification = bound
	return nil
}

func (s *Service) bindReviewedGoal(ctx context.Context, st *goalbook.Store, req *preparedGoalStart, rec goalStartReceipt) (uint64, *uiprotocol.Problem) {
	confirmed := rec.Review
	if confirmed == nil {
		return 0, problem(uiprotocol.CodePlanMismatch, "原回执缺少已审阅方案绑定，拒绝继续。", false)
	}
	root := s.reviewedGoalRoot()
	if root == "" || rec.GoalID == "" || confirmed.Plan.WorkspaceRoot != root || confirmed.Plan.GoalID != rec.GoalID ||
		(req.goalID != "" && req.goalID != rec.GoalID) {
		return 0, problem(uiprotocol.CodeRegistrationChanged, "原回执的工作区或目标已变化。", false)
	}
	command := reviewedGoalBindingCommand(req.cmdID)
	g, err := st.GetGoal(rec.GoalID)
	if err != nil {
		return 0, boardProblem(err)
	}
	expectedRevision := rec.InitialGoalRev
	goalBound := false
	if persisted, err := st.GetReceipt(command); err == nil {
		if persisted.Operation != "update_goal" || persisted.TargetID != g.ID || persisted.Revision != g.Revision {
			return 0, errBoardRevisionMismatch()
		}
		expectedRevision = persisted.Revision
		goalBound = true
	} else if !errors.Is(err, goalbook.ErrNotFound) {
		return 0, boardProblem(err)
	}
	if p := validateReviewGoal(g, expectedRevision); p != nil {
		return 0, p
	}
	if !confirmed.Plan.NoAdditionalDeadline && !time.Now().Before(confirmed.Plan.ExpiresAt) {
		return 0, problem(uiprotocol.CodeSnapshotExpired, "该次确认已过期，请重新审阅。", false)
	}
	if p := s.reviewedGoalProjectionGuard(ctx, root, req); p != nil {
		return 0, p
	}
	chosenMeta, p := s.selectReviewedGoalRunMeta(req.profileRef, req.workspaceRef, req.verifierRef, req.draft)
	if p != nil {
		return 0, p
	}
	if confirmed.Plan.ArtifactPlatformsSet && len(confirmed.Plan.ArtifactPlatforms) > 0 {
		if s.tasks.cfg.Runtime == nil {
			return 0, problem(uiprotocol.CodeDependencyUnavailable, "带平台实物的方案需要受保护的固定源投影证明，当前无法核对。", false)
		}
		if chosenMeta.workspace == nil {
			return 0, problem(uiprotocol.CodeDependencyUnavailable, "缺少受信登记的工程工作区，无法核对平台实物事实。", false)
		}
		artifactFacts, baselinePresetDigest := s.reviewGoalArtifacts(cleanRealPath(chosenMeta.workspace.Root), confirmed.Plan.ArtifactPlatforms, slices.Clone(confirmed.Plan.AllowedPaths), chosenMeta.workspace.Ref)
		if confirmed.Plan.ArtifactFactsDigest == "" || reviewArtifactFactsDigest(artifactFacts) != confirmed.Plan.ArtifactFactsDigest || confirmed.Plan.BaselinePresetDigest != baselinePresetDigest {
			return 0, problem(uiprotocol.CodePlanMismatch, "工具链登记身份、模板事实或基线预设字节与已审阅方案不一致，旧批准不能沿用，请重新审阅。", false)
		}
	}
	var retestVerifierDigest string
	if confirmed.RetestSelectionID != "" {
		digest, p := s.checkGoalRetestStart(ctx, g, req, confirmed.RetestSelectionID)
		if p != nil {
			return 0, p
		}
		retestVerifierDigest = digest
	}
	if p := s.bindReviewedGoalVerification(req); p != nil {
		return 0, p
	}
	if confirmed.RetestSelectionID != "" {
		if p := goalRetestVerifierDigestMatches(retestVerifierDigest, req.verification.Digest); p != nil {
			return 0, p
		}
	}
	if confirmed.Plan.VerifierDigest != req.verification.Digest {
		return 0, problem(uiprotocol.CodeRegistrationChanged, "原回执的独立验收摘要已变化。", false)
	}
	settings, p := s.reviewedGoalSettings(ctx, req.budgetPolicy, req.deadlineSeconds)
	if p != nil {
		return 0, p
	}
	if confirmed.PolicyDigest != goalReviewHash(settings) {
		return 0, problem(uiprotocol.CodePlanMismatch, "任务预算或期限已变化，请重新审阅。", false)
	}
	suite, grant, p := s.reviewedGoalSuite(ctx)
	if p != nil {
		return 0, p
	}
	if goalReviewHash(suite) != confirmed.SuiteDigest || grant != confirmed.SuiteGrant {
		return 0, problem(uiprotocol.CodeAccessDenied, "已审阅的套件权益或固定资源发生变化。", false)
	}
	baseline, err := s.tasks.cfg.Runtime.ReviewedBaseline(ctx, root)
	if err != nil || baseline != confirmed.Plan.BaselineDigest {
		return 0, problem(uiprotocol.CodePlanMismatch, "工程文件或扫描范围已变化，请重新审阅。", false)
	}
	// 合法既有目标绑定只跳过第二次写目标，不能跳过后续审查与派发前校验。
	if goalBound || !confirmed.BindSpec {
		return g.Revision, nil
	}
	checks := domainRequiredChecks(req.draft.RequiredChecks)
	update := goalbook.UpdateGoalInput{
		CommandMeta: goalbook.CommandMeta{CommandID: command, ExpectedRevision: rec.InitialGoalRev},
		GoalID:      g.ID, Constraints: req.draft.Constraints, ReplaceConstraint: true,
		Acceptance: req.draft.Acceptance, ReplaceAcceptance: true, RequiredChecks: &checks,
	}
	if g.Suite == nil && req.suiteBinding != nil {
		binding := *req.suiteBinding
		binding.SelectionReason = "按已审阅方案与套件规则核对匹配，用户已授权本目标执行与独立核验"
		update.Suite = &binding
	}
	g, receipt, err := st.UpdateGoal(update)
	if err != nil {
		return 0, boardProblem(err)
	}
	if g.Revision != receipt.Revision {
		return 0, errBoardRevisionMismatch()
	}
	return g.Revision, nil
}

func (s *Service) guardReviewedCodingRun(ctx context.Context, run runmodel.RunSpec) error {
	if s.isClosed() || run.Spec.CodingSOP == nil || run.Spec.CodingSOP.ReviewedPlan == nil {
		return errors.New("当前宿主无法核对已审阅的目标")
	}
	unlock, err := lockCodingGoalContext(ctx, s.boardWorkspaceID()+":"+run.Spec.CodingSOP.GoalID)
	if err != nil {
		return err
	}
	defer unlock()
	view, p := s.tasks.loadTask(ctx, string(run.Task))
	if p != nil {
		return errors.New(p.Message)
	}
	profile := s.tasks.profiles[run.Spec.Runtime.Ref]
	workspace := s.tasks.workspaceForRoot(view.SourceRoot)
	verifier := s.tasks.verifiers[run.Spec.Verification.Ref]
	if profile == nil || !profile.Available || profile.Runtime.Digest != run.Spec.Runtime.Digest ||
		workspace == nil || !s.tasks.workspaceAliasCurrent(workspace) || cleanRealPath(workspace.Root) != s.reviewedGoalRoot() ||
		verifier == nil || !s.tasks.isBound(workspace.Ref, verifier.Ref) ||
		verifierRegisteredDigest(verifier.Profile) != verifierRegisteredDigest(run.Spec.Verification) {
		return errors.New("本次执行登记已变化")
	}
	if p := s.validateBoundCodingGoalActive(ctx, view); p != nil {
		return fmt.Errorf("目标授权已失效：%s", strings.TrimSpace(p.Message))
	}
	review := run.Spec.CodingSOP.ReviewedPlan
	receipt, ok, p := s.loadGoalStartReceipt(review.CommandID)
	if p != nil || !ok || receipt.Review == nil || receipt.Review.Plan.ReviewRef != review.ReviewRef {
		return errors.New("找不到与本次执行相符的目标确认回执")
	}
	suite, grant, p := s.reviewedGoalSuite(ctx)
	if p != nil || grant != receipt.Review.SuiteGrant || goalReviewHash(suite) != receipt.Review.SuiteDigest {
		return errors.New("已确认的套件授权代次或商业条款已变化")
	}
	return nil
}
