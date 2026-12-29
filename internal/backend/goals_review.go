package backend

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"teda/internal/builtins"
	"teda/internal/codingsop"
	"teda/internal/conversation"
	"teda/internal/execution"
	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/resource"
	"teda/internal/runmodel"
	"teda/internal/selection"
	"teda/internal/suitebilling"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const goalReviewSummary = "在本工程的隔离副本中实现方案，仅改动所列文件。使用登记的独立验收器核对已列断言，交回补丁及验收回执。如已核对的内置执行资料缺失，按同一版本恢复。人工验收、回写原工程、发送和发布另行决定。"

type reviewedGoalPlan struct {
	plan       codingsop.PlanResponse
	digest     string
	baseline   string
	root       string
	suite      resource.SuiteTarget
	suiteGrant string
}

type reviewedGoalSettings struct {
	Budget   *runmodel.BudgetPolicy
	Deadline time.Duration
}

type reviewedGoalSelection struct {
	profile   *TaskProfile
	workspace *TaskWorkspace
	verifier  runmodel.VerifierProfile
}

func (s *Service) previewReviewedGoal(
	ctx context.Context, out uiprotocol.GoalsPreviewOut, args uiprotocol.GoalsPreviewArgs,
) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
	request := args.Review
	review := &uiprotocol.GoalReviewOut{Status: "blocked"}
	out.Review = review
	block := func(p *uiprotocol.Problem) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		review.Code, review.Reason = p.Code, p.Message
		return out, nil
	}
	if request.GoalID == "" || request.ExpectedGoalRevision == 0 || request.ExpectedWorkspaceID == "" {
		return block(taskInvalid("请选择当前工程中的已有目标后再核对方案。"))
	}
	if _, p := validateExpectedWorkspaceID(request.ExpectedWorkspaceID, *out.Workspace); p != nil {
		return block(p)
	}
	g, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), s.boardWorkspaceID(), request.GoalID, s.cfg.BoardOptions...)
	if err != nil {
		return block(boardProblem(err))
	}
	if p := validateReviewGoal(g, request.ExpectedGoalRevision); p != nil {
		return block(p)
	}
	if request.ConfirmCodeChange && request.OfferRef == nil {
		return block(taskInvalid("确认修改本工程代码需要引用原顾问提议，不能在缺少原提议时执行确认。"))
	}
	var basis goalRetestBasis
	var draft uiprotocol.GoalStartDraft
	var p *uiprotocol.Problem
	var verifiedOffer *reviewedGoalOffer
	if request.OfferRef != nil {
		verifiedOffer, review.SourceStatus, p = s.readReviewedGoalOffer(ctx, g, *request.OfferRef, request.RetestSelectionID)
		if p != nil {
			return block(p)
		}
		if request.RetestSelectionID == "" {
			verifiedDraft := verifiedOffer.projected.Draft
			verifiedDraft.Note = ""
			args.Draft = verifiedDraft
			args.Presales = verifiedOffer.projected.Presales
			if verifiedOffer.rawStrict {
				dims := verifiedOffer.rawDims
				out.Dimensions = &dims
			} else if dims := verifiedOffer.projected.Dimensions; !boardDimsEmpty(dims) {
				out.Dimensions = &dims
			} else {
				out.Dimensions = nil
			}
			request.Steps = slices.Clone(verifiedOffer.projected.Steps)
			request.Assertions = slices.Clone(verifiedOffer.projected.Assertions)
		}
	}
	var restoredProof goalReviewProof
	restoredUsed := false
	if verifiedOffer == nil && request.Authorization != "" {
		if p, ok := s.readGoalReviewProof(request.Authorization, "authorization"); ok && goalReviewProofFresh(p) && p.GoalID == g.ID {
			restoredProof, restoredUsed = p, true
		} else {
			return block(problem(uiprotocol.CodePlanMismatch, "原方案范围证明无效或已过期，请回到原目标重新核对方案。", false))
		}
	}
	if request.RetestSelectionID != "" {
		if p := trustedOptimizationWeb(ctx); p != nil {
			return block(p)
		}
		basis, p = s.readGoalRetestBasis(ctx, g, request.RetestSelectionID)
		if p != nil {
			return block(p)
		}
		if !basis.keepsRegistration(request.ProfileRef, request.WorkspaceRef, request.VerifierRef) {
			return block(problem(uiprotocol.CodeRegistrationChanged, "复测需要原批准的执行登记与独立验收器。", false))
		}
		draft, p = goalRetestDraft(g)
		review.RetestSelectionID, review.RetestNotice = request.RetestSelectionID, goalRetestNotice
	} else {
		draft, p = mergeReviewedGoalDraft(g, args.Draft)
	}
	if p != nil {
		return block(p)
	}
	out.Draft = draft
	var offerPlatforms []string
	var offerPlatformsDeclared bool
	var offerBaselinePresetDigest string
	if verifiedOffer != nil {
		if verifiedOffer.raw.ArtifactPlatforms != nil {
			offerPlatforms, offerPlatformsDeclared = slices.Clone(verifiedOffer.raw.ArtifactPlatforms), true
		}
	} else if restoredUsed && restoredProof.ArtifactPlatformsSet {
		offerPlatforms, offerPlatformsDeclared = slices.Clone(restoredProof.ArtifactPlatforms), restoredProof.ArtifactPlatformsDeclared
	}
	if offerPlatformsDeclared {
		review.ArtifactPlatforms, review.ArtifactPlatformsSet = slices.Clone(offerPlatforms), true
	}
	live, catalogErr := s.loadLiveSuites(ctx)
	coverage := s.reviewGoalCoverage(ctx, g, out.Dimensions, args.Presales != nil, live, catalogErr)
	review.Coverage = &coverage.out
	if request.ConfirmCodeChange {
		if verifiedOffer == nil || request.OfferRef == nil || request.RetestSelectionID != "" || g.Suite != nil ||
			coverage.out.Status != uiprotocol.GoalCoverageInsufficient {
			return block(problem(uiprotocol.CodeConflict, "原提议当前不符合确认修改本工程代码的条件，请回到原目标继续核对分类。", false))
		}
		canonicalDims := uiprotocol.BoardDimensions{Deliverable: "code_patch", Intent: "modify_code"}
		canonicalCoverage, eligible := s.reviewedGoalOfferConfirmEligible(ctx, g, request, verifiedOffer, live, catalogErr, canonicalDims)
		if !eligible {
			return block(problem(uiprotocol.CodeConflict, "原提议的分类、检查或授权已不满足确认修改本工程代码的条件，请继续与顾问核对。", false))
		}
		out.Dimensions = &canonicalDims
		coverage = canonicalCoverage
		review.Coverage = &coverage.out
		review.SourceStatus = reviewedGoalSourceUserConfirmed
	} else if coverage.out.Status == uiprotocol.GoalCoverageInsufficient && verifiedOffer != nil && request.OfferRef != nil &&
		request.RetestSelectionID == "" && g.Suite == nil {
		canonicalDims := uiprotocol.BoardDimensions{Deliverable: "code_patch", Intent: "modify_code"}
		if _, eligible := s.reviewedGoalOfferConfirmEligible(ctx, g, request, verifiedOffer, live, catalogErr, canonicalDims); eligible {
			review.CanConfirm = true
		}
	}
	if coverage.out.Status == uiprotocol.GoalCoverageMissing && s.guardBoardWritable() == nil && len(s.cfg.AllowFiles) == 0 {
		s.offerGoalMaintenance(g, &coverage)
	}
	if coverage.out.Status != uiprotocol.GoalCoverageCovered {
		return block(coverage.problem())
	}
	review.SuiteID, review.SuiteRevision = coverage.out.SuiteID, coverage.out.SuiteRevision
	if coverage.out.SuiteID == uiprotocol.SuiteCustomerServiceID {
		material, _, _ := s.resolvePresalesMaterialWithCatalog(ctx, nil, true)
		matOut := materialsOutFromRef(material)
		out.PresalesMaterials = &matOut
		return block(problem(uiprotocol.CodeCapabilityUnavailable, "本目标适用售前推荐草稿流程，请沿用本工程的售前入口。", false))
	}
	out.Execution = s.previewExecution(live)
	if g.Suite != nil {
		out.Dimensions = fromGoalbookDimensions(g.Suite.Dimensions)
	}
	assertions := basis.assertions
	if assertions == nil {
		assertions, p = normalizeGoalStartAssertions(goalCheckAssertionsFromProtocol(request.Assertions))
		if p != nil {
			return block(p)
		}
	}
	var normalizedBudget *uiprotocol.TaskBudgetPolicy
	if request.BudgetPolicy != nil {
		policy, p := taskBudgetPolicyFromProtocol(*request.BudgetPolicy)
		if p != nil {
			return block(p)
		}
		normalizedBudget = taskBudgetPolicyToProtocol(&policy)
	}
	// 先只读取欲登记元数据核对逐根保护，再在任何验收根扫描、固定根读取或基线扫描前决定可读范围。
	if offerPlatformsDeclared && len(offerPlatforms) > 0 && s.tasks.cfg.Runtime == nil {
		review.Reason = "带平台实物的方案需要同工程受保护范围与工具链登记证据；当前没有可核对的受管执行运行时，无法签授权。"
		return out, nil
	}
	var chosenMeta reviewedGoalSelection
	profileRef, workspaceRef, verifierRef := request.ProfileRef, request.WorkspaceRef, request.VerifierRef
	if request.RetestSelectionID != "" {
		profileRef, workspaceRef, verifierRef = basis.profileRef, basis.workspace, basis.verifierRef
	}
	if s.tasks.cfg.Runtime != nil {
		var metaProb *uiprotocol.Problem
		chosenMeta, metaProb = s.selectReviewedGoalRunMeta(profileRef, workspaceRef, verifierRef, draft)
		if metaProb != nil {
			review.Code, review.Reason = metaProb.Code, metaProb.Message
			return out, nil
		}
		spec := runmodel.TaskSpec{Runtime: chosenMeta.profile.Runtime, Workspace: runmodel.WorkspaceGrant{Root: chosenMeta.workspace.Root}, Verification: chosenMeta.verifier}
		projection, projectionErr := s.tasks.cfg.Runtime.ReviewedSourceProjection(ctx, spec)
		if projectionErr != nil {
			review.Code = uiprotocol.CodeDependencyUnavailable
			review.Reason = "受保护工程的只读源投影无法核对，当前不能核对方案或签发授权。"
			return out, nil
		}
		if projection.Scoped {
			targetFiles := slices.Clone(goalcheck.AssertionPaths(assertions))
			review.BaselineDigest = projection.Digest
			var excluded []string
			for _, root := range projection.Roots {
				if root.Role == "workspace" {
					for _, rel := range root.ExcludedFiles {
						if slices.Contains(targetFiles, rel) && !slices.Contains(excluded, rel) {
							excluded = append(excluded, rel)
						}
					}
				}
			}
			if len(excluded) > 0 {
				review.Reason = "只读源投影排除了本方案所需资料；缺少这些资料，无法核对方案或签发执行授权。"
				return out, nil
			}
			review.Digest = goalReviewHash(struct {
				GoalID            string
				SpecRev           uint64
				Profile, Verifier string
				Assertions        []goalcheck.Assertion
				Projection        string
			}{g.ID, g.SpecRevision, chosenMeta.profile.Ref + ":" + chosenMeta.profile.Runtime.Digest, chosenMeta.verifier.Ref + ":" + chosenMeta.verifier.Digest, assertions, projection.Digest})
			review.Reason = "受保护工程已生成只读源投影摘要；在已验证隔离投影接入前不签发执行授权，目标路径需按所列范围独立核对。"
			return out, nil
		}
	}
	if offerPlatformsDeclared && len(offerPlatforms) > 0 {
		targets := goalcheck.AssertionPaths(assertions)
		selectedRoot := s.reviewedGoalRoot()
		if chosenMeta.workspace != nil {
			selectedRoot = cleanRealPath(chosenMeta.workspace.Root)
		}
		if chosenMeta.workspace == nil {
			return block(problem(uiprotocol.CodeDependencyUnavailable, "缺少受信登记的工程工作区，无法核对平台实物事实。", false))
		}
		review.Artifacts, offerBaselinePresetDigest = s.reviewGoalArtifacts(selectedRoot, offerPlatforms, targets, chosenMeta.workspace.Ref)
	}
	plan, p := s.buildReviewedGoalPlan(ctx, g, draft, out.Dimensions, request.Steps, assertions, normalizedBudget, request.DeadlineSeconds, live, offerPlatforms, offerPlatformsDeclared, review.Artifacts)
	if p != nil {
		return block(p)
	}
	if restoredUsed && restoredProof.PlanDigest != "" && restoredProof.PlanDigest != plan.digest {
		return block(problem(uiprotocol.CodePlanMismatch, "当前工程文件、方案或平台实物范围与原签发范围不一致，请回到原目标重新核对方案。", false))
	}
	if request.RetestSelectionID != "" && plan.baseline != basis.baseline {
		return block(problem(uiprotocol.CodePlanMismatch, "工程文件与原授权的冻结基线已有变化，无法按同一输入复测。", false))
	}
	review.Status, review.Digest, review.BaselineDigest = "ready", plan.digest, plan.baseline
	review.SuiteID, review.SuiteRevision = codingSuiteID, codingSuiteRevision
	review.Summary, review.TargetFiles = plan.plan.Summary, plan.plan.TargetFiles
	for _, step := range plan.plan.Steps {
		review.Steps = append(review.Steps, uiprotocol.GoalReviewStep{
			ID: step.ID, Summary: step.Summary, TargetFiles: step.TargetFiles, Verification: step.Verification,
		})
	}
	for _, a := range assertions {
		review.Assertions = append(review.Assertions, uiprotocol.ChatGoalAssertion{
			Kind: a.Kind, Name: a.Name, Path: a.Path, Text: a.Text, JSONPath: a.JSONPath, Value: a.Value,
		})
	}
	settings, p := s.reviewedGoalSettings(ctx, request.BudgetPolicy, request.DeadlineSeconds)
	if p != nil {
		review.Code, review.Reason = p.Code, p.Message
		return out, nil
	}
	review.BudgetPolicy, review.DeadlineSeconds = taskBudgetPolicyToProtocol(settings.Budget), int(settings.Deadline/time.Second)
	review.RunAuthorizationSeconds = review.DeadlineSeconds
	now := time.Now()
	if end := settings.authorizationEnd(now); !end.IsZero() && !end.After(now) {
		review.Reason = "本次任务的预算期限已到，请先核对任务预算。"
		review.Code = uiprotocol.CodeBudgetExceeded
		return out, nil
	}
	proof := goalReviewProof{
		Purpose: "authorization", PlanDigest: plan.digest, EffectivePolicy: goalReviewHash(settings),
		RetestSelectionID: request.RetestSelectionID, ArtifactPlatforms: offerPlatforms, ArtifactPlatformsSet: true, ArtifactPlatformsDeclared: offerPlatformsDeclared, GoalID: g.ID,
		ArtifactFactsDigest: reviewArtifactFactsDigest(review.Artifacts), BaselinePresetDigest: offerBaselinePresetDigest,
		Expires: stamp(time.Now().UTC().Add(goalReviewLifetime)),
	}
	shared := false
	if s.tasks.cfg.Runtime == nil {
		preflight, ok := s.readGoalReviewProof(request.ManagedPreflight, "preflight")
		if !ok || !goalReviewProofFresh(preflight) || preflight.AssertionsDigest != goalReviewAssertionDigest(assertions) {
			review.Reason = "方案可以审阅，执行服务仍需核对同工程的 Agent、模型及隔离范围。"
			return out, nil
		}
		proof.ManagedDigest, proof.AssertionsDigest = preflight.ManagedDigest, preflight.AssertionsDigest
		proof.Agent, proof.Model, proof.ModelRef, proof.Isolation = preflight.Agent, preflight.Model, preflight.ModelRef, preflight.Isolation
		proof.ConfigRevision = preflight.ConfigRevision
		shared = true
	} else {
		profile, workspace, verifier := request.ProfileRef, request.WorkspaceRef, request.VerifierRef
		if request.RetestSelectionID != "" {
			profile, workspace, verifier = basis.profileRef, basis.workspace, basis.verifierRef
		}
		chosen, p := s.selectReviewedGoalRun(profile, workspace, verifier, draft, assertions)
		if p != nil {
			review.Code, review.Reason = p.Code, p.Message
			return out, nil
		}
		if request.RetestSelectionID != "" && chosen.verifier.Digest != basis.verifier {
			return block(problem(uiprotocol.CodeRegistrationChanged, "原独立验收器或断言绑定已变化。", false))
		}
		proof.ConfigRevision = s.tasks.configRevision
		proof.ProfileRef, proof.WorkspaceRef, proof.VerifierRef = chosen.profile.Ref, chosen.workspace.Ref, chosen.verifier.Ref
		proof.VerifierDigest = chosen.verifier.Digest
		proof.Agent, proof.Model, proof.ModelRef = chosen.profile.Agent, chosen.profile.Model, chosen.profile.ModelRef
		proof.Isolation = reviewedGoalIsolation(chosen.profile)
	}
	review.Agent, review.Model, review.ModelRef, review.Isolation = proof.Agent, proof.Model, proof.ModelRef, proof.Isolation
	review.ProfileRef, review.WorkspaceRef, review.VerifierRef = proof.ProfileRef, proof.WorkspaceRef, proof.VerifierRef
	review.ConfigRevision, review.VerifierDigest = proof.ConfigRevision, proof.VerifierDigest
	if reason := reviewArtifactMissingReason(review.Artifacts); reason != "" {
		review.Reason = "平台实物存在缺项，当前不能签发批准授权：" + reason
		return out, nil
	}
	review.Authorization = s.issueGoalReviewProof(proof, shared)
	if review.Authorization == "" {
		review.Reason = "无法核对同工程执行授权，请重新连接执行服务。"
		return out, nil
	}
	review.ExpiresAt = proof.Expires
	return out, nil
}

const (
	reviewedGoalSourceVerified      = "verified"
	reviewedGoalSourceUserConfirmed = "user_confirmed"
	reviewedGoalSourceConflict      = "conflict"
	reviewedGoalSourceStale         = "stale"
	reviewedGoalSourceUnauthorized  = "unauthorized"
	reviewedGoalSourceUnavailable   = "unavailable"
)

type reviewedGoalOffer struct {
	projected *uiprotocol.ChatGoalOffer
	raw       conversation.GoalOffer
	rawDims   uiprotocol.BoardDimensions
	rawStrict bool
}

func reviewedGoalOfferStaleProblem() *uiprotocol.Problem {
	return problem(uiprotocol.CodeRevisionMismatch, "原顾问提议已变化或失效，请回到原目标核对最新回复。", false)
}

// readReviewedGoalOffer rechecks the live adviser offer through the same trusted
// conversation scope used by ui.chat.get and the goal offer projection.
func (s *Service) readReviewedGoalOffer(
	ctx context.Context, g goalbook.Goal, ref uiprotocol.GoalReviewOfferRef, retestID string,
) (*reviewedGoalOffer, string, *uiprotocol.Problem) {
	if ref.ConversationRef == "" || ref.CommandID == "" || ref.OfferID == "" {
		return nil, reviewedGoalSourceStale, taskInvalid("原提议引用需要会话、命令号和提议编号。")
	}
	if s.chat == nil {
		return nil, reviewedGoalSourceUnavailable, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台没有可核对的顾问会话。", false)
	}
	if p := s.guardRoutedChatRead(ctx, ref.ConversationRef, g.ID); p != nil {
		return nil, reviewedGoalSourceUnauthorized, p
	}
	snap, err := s.chat.Get(ref.ConversationRef)
	if err != nil {
		return nil, reviewedGoalSourceStale, reviewedGoalOfferStaleProblem()
	}
	if !snap.VisibleInScope(managerChatScope(ctx)) {
		return nil, reviewedGoalSourceUnauthorized, goalRoutingAccessDenied()
	}
	projected := s.projectChatGoalOffer(ctx, snap, g.ID)
	if projected == nil {
		return nil, reviewedGoalSourceStale, reviewedGoalOfferStaleProblem()
	}
	raw, ok := s.chat.CurrentGoalOffer(ref.ConversationRef, ref.OfferID)
	if !ok {
		return nil, reviewedGoalSourceStale, reviewedGoalOfferStaleProblem()
	}
	if snap.Stage != conversation.StageIdle || snap.LastCommandID != ref.CommandID ||
		raw.OfferID != ref.OfferID || raw.CommandID != ref.CommandID ||
		projected.OfferID != raw.OfferID || projected.CommandID != raw.CommandID ||
		projected.ConversationRef != ref.ConversationRef || projected.AgentRef != snap.AgentRef ||
		(ref.AgentRef != "" && ref.AgentRef != projected.AgentRef) ||
		projected.SourceGoalID != g.ID || projected.SourceGoalRevision != g.Revision ||
		projected.RetestSelectionID != retestID {
		return nil, reviewedGoalSourceStale, reviewedGoalOfferStaleProblem()
	}
	rawDims := uiprotocol.BoardDimensions{
		Deliverable: raw.Dimensions.Deliverable, Intent: raw.Dimensions.Intent,
		Stage: raw.Dimensions.Stage, DomainObject: raw.Dimensions.DomainObject,
	}
	strict, prob := validateBoardDimensions(rawDims)
	rawStrict := prob == nil && !boardDimsEmpty(strict)
	status := reviewedGoalSourceVerified
	if rawStrict {
		rawDims = strict
		if tax, taxErr := selection.DefaultTaxonomy(); taxErr == nil && chatGoalDimensionsMixScenes(tax, rawDims) {
			status = reviewedGoalSourceConflict
		}
	}
	return &reviewedGoalOffer{projected: projected, raw: raw, rawDims: rawDims, rawStrict: rawStrict}, status, nil
}

func (s *Service) reviewedGoalOfferConfirmEligible(
	ctx context.Context, g goalbook.Goal, request *uiprotocol.GoalReviewArgs, offer *reviewedGoalOffer,
	live liveSuiteSnapshot, catalogErr error, canonicalDims uiprotocol.BoardDimensions,
) (goalCoverage, bool) {
	var none goalCoverage
	if offer == nil || offer.projected == nil || g.Suite != nil || request.RetestSelectionID != "" ||
		offer.projected.Presales != nil || offer.raw.Presales != nil || offer.projected.RetestSelectionID != "" ||
		!offer.rawStrict || boardDimsEmpty(offer.rawDims) {
		return none, false
	}
	tax, err := selection.DefaultTaxonomy()
	if err != nil || chatGoalDimensionsMixScenes(tax, offer.rawDims) {
		return none, false
	}
	deliverable, intent := offer.rawDims.Deliverable, offer.rawDims.Intent
	intentCoding := intent != "" && taxonomyUnder(tax, "intent", intent, "develop")
	codeDeliverable := deliverable != "" && taxonomyUnder(tax, "deliverable", deliverable, "code_artifact")
	if deliverable != "" && !codeDeliverable && !(deliverable == "artifact" && intentCoding) {
		return none, false
	}
	if intent != "" && !intentCoding {
		return none, false
	}
	if !codeDeliverable && !intentCoding {
		return none, false
	}
	steps := cleanGoalStartStrings(offer.projected.Steps)
	assertions, p := normalizeGoalStartAssertions(goalCheckAssertionsFromProtocol(offer.projected.Assertions))
	if len(steps) == 0 || len(steps) > 32 || p != nil || len(assertions) == 0 {
		return none, false
	}
	paths := goalcheck.AssertionPaths(assertions)
	if len(paths) == 0 || len(offer.projected.TargetFiles) != len(paths) {
		return none, false
	}
	for _, path := range paths {
		if goalcheck.ValidateRelPath(path) != nil {
			return none, false
		}
	}
	targets := slices.Clone(offer.projected.TargetFiles)
	slices.Sort(targets)
	if !slices.Equal(targets, paths) {
		return none, false
	}
	coverage := s.reviewGoalCoverage(ctx, g, &canonicalDims, false, live, catalogErr)
	if coverage.out.Status != uiprotocol.GoalCoverageCovered || coverage.out.SuiteID != codingSuiteID {
		return none, false
	}
	return coverage, true
}

func validateReviewGoal(g goalbook.Goal, expected uint64) *uiprotocol.Problem {
	switch {
	case g.Revision != expected:
		return errBoardRevisionMismatch()
	case g.Status != goalbook.GoalActive:
		return problem(uiprotocol.CodeInvalidState, "本目标当前无法启动。", false)
	case g.PendingQuestion != nil:
		return problem(uiprotocol.CodeInvalidState, "本目标仍在等待已提出的问题的答复。", false)
	case len(g.QuestionHistory) > 0:
		q := g.QuestionHistory[len(g.QuestionHistory)-1]
		if q.Status == goalbook.QuestionAnswered && q.Continuation != nil && q.SpecRevision == g.SpecRevision && q.GoalRevision+1 == g.Revision {
			return problem(uiprotocol.CodeConsentRequired, "本目标有进行中的规划答复，请先从原规划继续。", false)
		}
	}
	return nil
}

func mergeReviewedGoalDraft(g goalbook.Goal, draft uiprotocol.GoalStartDraft) (uiprotocol.GoalStartDraft, *uiprotocol.Problem) {
	if strings.TrimSpace(g.Title) != strings.TrimSpace(draft.Title) ||
		strings.TrimSpace(g.Objective) != strings.TrimSpace(draft.Objective) || strings.TrimSpace(draft.Note) != "" {
		return draft, problem(uiprotocol.CodePlanMismatch, "方案必须保留原目标的标题和完整正文。", false)
	}
	draft.Title, draft.Objective, draft.Note = strings.TrimSpace(g.Title), strings.TrimSpace(g.Objective), ""
	draft.Constraints = mergeReviewedGoalLines(g.Constraints, draft.Constraints)
	draft.Acceptance = mergeReviewedGoalLines(g.Acceptance, draft.Acceptance)
	checks := slices.Clone(g.RequiredChecks)
	for _, next := range domainRequiredChecks(draft.RequiredChecks) {
		idx := slices.IndexFunc(checks, func(check goalcheck.RequiredCheck) bool { return check.ID == next.ID })
		if idx == -1 {
			checks = append(checks, next)
		} else if checks[idx] != next {
			return draft, problem(uiprotocol.CodePlanMismatch, "方案修改了原目标已确认的独立验收分项。", false)
		}
	}
	if err := goalcheck.ValidateRequiredChecks(checks); err != nil {
		return draft, taskInvalid("独立验收分项无法核对。")
	}
	draft.RequiredChecks = protocolRequiredChecks(checks)
	return draft, nil
}

func mergeReviewedGoalLines(original, proposed []string) []string {
	all := cleanGoalStartStrings(original)
	for _, value := range cleanGoalStartStrings(proposed) {
		if !slices.Contains(all, value) {
			all = append(all, value)
		}
	}
	return all
}

func (s *Service) buildReviewedGoalPlan(
	ctx context.Context, g goalbook.Goal, draft uiprotocol.GoalStartDraft, dimensions *uiprotocol.BoardDimensions,
	steps []string, assertions []goalcheck.Assertion, budget *uiprotocol.TaskBudgetPolicy, deadline int, live liveSuiteSnapshot,
	artifactPlatforms []string, artifactPlatformsSet bool, artifactFacts []uiprotocol.GoalReviewArtifactOut,
) (reviewedGoalPlan, *uiprotocol.Problem) {
	var result reviewedGoalPlan
	files := goalcheck.AssertionPaths(assertions)
	if len(files) == 0 {
		return result, problem(uiprotocol.CodeCapabilityUnavailable, "方案还需要明确交付文件和至少一项可独立核对的断言。", false)
	}
	steps = cleanGoalStartStrings(steps)
	if len(steps) == 0 || len(steps) > 32 {
		return result, taskInvalid("方案需要一至三十二项清楚的实施步骤。")
	}
	plan := codingsop.PlanResponse{PromptVersion: codingsop.PlanPromptID, Summary: goalReviewSummary, TargetFiles: files}
	if len(draft.Constraints) > 0 {
		plan.Summary += "\n约束：" + strings.Join(draft.Constraints, "；")
	}
	if len(draft.Acceptance) > 0 {
		plan.Summary += "\n验收要求：" + strings.Join(draft.Acceptance, "；")
	}
	if artifactPlatformsSet {
		if len(artifactPlatforms) == 0 {
			plan.Summary += "\n本期平台实物：仅交付源码，不承诺 Android 或网页实物。"
		} else {
			plan.Summary += "\n本期平台实物：" + strings.Join(artifactPlatforms, "、") + "；实际能力、责任方与缺项以逐端核对结果为准。"
		}
	}
	for i, step := range steps {
		plan.Steps = append(plan.Steps, codingsop.PlanStep{
			ID: fmt.Sprintf("s%d", i+1), Summary: step, TargetFiles: files,
			Verification: "由独立验收器检查所列文件和明确批准的断言。其余验收要求由用户检查。",
		})
	}
	if _, err := taskruntime.ReviewedPlanDigest(plan, files); err != nil {
		return result, taskInvalid("方案含越界路径、敏感文件或无法核验的步骤。")
	}
	suite, suiteGrant, p := s.reviewedGoalSuite(ctx)
	if p != nil {
		return result, p
	}
	root := s.reviewedGoalRoot()
	if root == "" {
		return result, problem(uiprotocol.CodeRegistrationChanged, "无法把当前看板绑定到已登记的同一工程。", false)
	}
	var baseline string
	var err error
	if s.tasks.cfg.Runtime == nil {
		baseline, err = taskruntime.ReviewedBaseline(ctx, root, runmodel.TreeBudget{})
	} else {
		baseline, err = s.tasks.cfg.Runtime.ReviewedBaseline(ctx, root)
	}
	if err != nil {
		if errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
			return result, problem(uiprotocol.CodeBudgetExceeded, "本工程的文件超出安全核验预算。", false)
		}
		return result, problem(uiprotocol.CodeDependencyUnavailable, "无法安全读取本工程的文件基线，请核对工程目录。", true)
	}
	if err := s.verifyPreviewLiveSnapshot(ctx, live); err != nil {
		return result, suggestGuardProblem(ctx, "", err, true)
	}
	// 零长度切片统一规范为 nil 后再计入摘要：签名 proof 经 omitempty 往返会把显式 [] 还原为 nil，
	// 顾问省略与显式只交源码仍由 ArtifactPlatformsDeclared 区分，摘要输入只保留唯一表达。
	if len(artifactPlatforms) == 0 {
		artifactPlatforms = nil
	}
	if len(artifactFacts) == 0 {
		artifactFacts = nil
	}
	digest := goalReviewHash(struct {
		Domain               string
		Goal                 string
		Revision             uint64
		SpecRevision         uint64
		PriorSuite           *goalbook.SuiteBinding
		References           []goalbook.ResourceRef
		Draft                uiprotocol.GoalStartDraft
		Dimensions           *uiprotocol.BoardDimensions
		Plan                 codingsop.PlanResponse
		Assertions           []goalcheck.Assertion
		RequestedBudget      *uiprotocol.TaskBudgetPolicy
		RequestedTimeout     int
		Suite                resource.SuiteTarget
		SuiteGrant           string
		Authorization        string
		Catalog              string
		Baseline             string
		ArtifactPlatforms    []string
		ArtifactPlatformsSet bool
		ArtifactFacts        []uiprotocol.GoalReviewArtifactOut
	}{
		s.goalReviewDomain(), g.ID, g.Revision, g.SpecRevision, g.Suite, g.Refs, draft, dimensions, plan, assertions,
		budget, deadline, suite, suiteGrant, live.authRev, live.catalogRev, baseline, artifactPlatforms, artifactPlatformsSet, artifactFacts,
	})
	return reviewedGoalPlan{plan: plan, digest: digest, baseline: baseline, root: root, suite: suite, suiteGrant: suiteGrant}, nil
}

func goalReviewHash(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return shortHash("review-", string(raw), 32)
}

func (s *Service) reviewedGoalSettings(ctx context.Context, raw *uiprotocol.TaskBudgetPolicy, seconds int) (reviewedGoalSettings, *uiprotocol.Problem) {
	budget, p := s.resolveStartBudgetPolicy(ctx, raw)
	if p != nil {
		return reviewedGoalSettings{}, p
	}
	deadline, p := s.tasks.deadline(seconds)
	return reviewedGoalSettings{Budget: budget, Deadline: deadline}, p
}

func (settings reviewedGoalSettings) authorizationEnd(issued time.Time) time.Time {
	var end time.Time
	if settings.Deadline > 0 {
		end = issued.Add(settings.Deadline)
	}
	if settings.Budget != nil && settings.Budget.Enabled && settings.Budget.Deadline != nil &&
		!settings.Budget.Deadline.IsZero() && (end.IsZero() || settings.Budget.Deadline.Before(end)) {
		end = *settings.Budget.Deadline
	}
	return end
}

// selectReviewedGoalRunMeta 只按登记元数据选择 profile/workspace/验收档位，不绑定断言、不读取验收根。
func (s *Service) selectReviewedGoalRunMeta(profileRef, workspaceRef, verifierRef string, draft uiprotocol.GoalStartDraft) (reviewedGoalSelection, *uiprotocol.Problem) {
	var chosen reviewedGoalSelection
	root := s.reviewedGoalRoot()
	for _, profile := range s.tasks.profiles {
		if profile.Available && (profileRef == "" || profileRef == profile.Ref) {
			if chosen.profile != nil {
				return chosen, problem(uiprotocol.CodeConflict, "可用执行模型有实质不同的选择，请先确定本次使用的模型。", false)
			}
			chosen.profile = profile
		}
	}
	for _, workspace := range s.tasks.workspaces {
		if (workspaceRef == "" || workspaceRef == workspace.Ref) && s.tasks.workspaceAliasCurrent(workspace) &&
			cleanRealPath(workspace.Root) == root {
			if chosen.workspace != nil {
				return chosen, problem(uiprotocol.CodeConflict, "本工程存在多份有效执行登记，请先核对当前工程。", false)
			}
			chosen.workspace = workspace
		}
	}
	if chosen.profile == nil || chosen.workspace == nil {
		return chosen, problem(uiprotocol.CodeCapabilityUnavailable, "本工程还没有可用的执行模型或隔离工作区。", false)
	}
	for _, verifier := range s.tasks.verifiers {
		if (verifierRef != "" && verifierRef != verifier.Ref) || !s.tasks.isBound(chosen.workspace.Ref, verifier.Ref) {
			continue
		}
		if _, p := requiredEvidencePolicy(chosen.workspace, verifier.Ref, domainRequiredChecks(draft.RequiredChecks)); p != nil {
			continue
		}
		if chosen.verifier.Ref != "" {
			return chosen, problem(uiprotocol.CodeConflict, "存在多个可用验收器，请先确认本目标的验收方式。", false)
		}
		chosen.verifier = verifier.Profile
	}
	if chosen.verifier.Ref == "" {
		return chosen, problem(uiprotocol.CodeCapabilityUnavailable, "本工程没有可独立核对当前计划的验收器。", false)
	}
	return chosen, nil
}

func (s *Service) selectReviewedGoalRun(
	profileRef, workspaceRef, verifierRef string, draft uiprotocol.GoalStartDraft, assertions []goalcheck.Assertion,
) (reviewedGoalSelection, *uiprotocol.Problem) {
	var chosen reviewedGoalSelection
	root := s.reviewedGoalRoot()
	for _, profile := range s.tasks.profiles {
		if profile.Available && (profileRef == "" || profileRef == profile.Ref) {
			if chosen.profile != nil {
				return chosen, problem(uiprotocol.CodeConflict, "可用执行模型有实质不同的选择，请先确定本次使用的模型。", false)
			}
			chosen.profile = profile
		}
	}
	for _, workspace := range s.tasks.workspaces {
		if (workspaceRef == "" || workspaceRef == workspace.Ref) && s.tasks.workspaceAliasCurrent(workspace) &&
			cleanRealPath(workspace.Root) == root {
			if chosen.workspace != nil {
				return chosen, problem(uiprotocol.CodeConflict, "本工程存在多份有效执行登记，请先核对当前工程。", false)
			}
			chosen.workspace = workspace
		}
	}
	if chosen.profile == nil || chosen.workspace == nil {
		return chosen, problem(uiprotocol.CodeCapabilityUnavailable, "本工程还没有可用的执行模型或隔离工作区。", false)
	}
	var rejected *uiprotocol.Problem
	for _, verifier := range s.tasks.verifiers {
		if (verifierRef != "" && verifierRef != verifier.Ref) || !s.tasks.isBound(chosen.workspace.Ref, verifier.Ref) {
			continue
		}
		if _, p := requiredEvidencePolicy(chosen.workspace, verifier.Ref, domainRequiredChecks(draft.RequiredChecks)); p != nil {
			rejected = p
			continue
		}
		fixed, err := verification.BindGoalAssertionsWithBudget(verifier.Profile, assertions, s.tasks.treeBudget())
		if err != nil {
			rejected = goalAssertionProblem(err)
			continue
		}
		if err := codingsop.ValidateAllowedPaths(goalcheck.AssertionPaths(assertions), fixed.AllowedPaths); err != nil {
			rejected = taskInvalid("方案的交付文件超出已登记验收器的范围。")
			continue
		}
		if chosen.verifier.Ref != "" {
			return chosen, problem(uiprotocol.CodeConflict, "存在多个可用验收器，请先确认本目标的验收方式。", false)
		}
		chosen.verifier = fixed
	}
	if chosen.verifier.Ref == "" {
		if rejected != nil {
			return chosen, rejected
		}
		return chosen, problem(uiprotocol.CodeCapabilityUnavailable, "本工程没有可独立核对当前计划的验收器。", false)
	}
	return chosen, nil
}

// Check the installed coding entries and the grant generation. A revoked and
// re-enabled package requires a new review, even if its current files match.
func (s *Service) reviewedGoalSuite(ctx context.Context) (resource.SuiteTarget, string, *uiprotocol.Problem) {
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return resource.SuiteTarget{}, "", suiteTargetProblem(err)
	}
	defer cat.Close()
	docs, err := cat.ListDocs(ctx, codingSuiteID)
	if err != nil {
		return resource.SuiteTarget{}, "", suiteTargetProblem(err)
	}
	i := slices.IndexFunc(docs, func(doc builtins.SuiteDocs) bool { return doc.Revision == codingSuiteRevisionInt })
	if i == -1 {
		return resource.SuiteTarget{}, "", suiteTargetProblem(resource.ErrForbidden)
	}
	doc := docs[i]
	docsGrant, err := cat.Service().WorkspaceGrantStamp(ctx, cat.Caller(), resource.Ref{
		Source: doc.Source, PackageID: doc.PackageID, Revision: doc.Revision, SHA256: doc.ManifestDigest,
	})
	if err != nil {
		return resource.SuiteTarget{}, "", suiteTargetProblem(err)
	}
	release, err := cat.Service().InspectSuite(ctx, cat.Caller(), resource.SuiteInspectRequest{
		Version: codingSuiteHandler.version, Source: builtins.SourceBuiltin,
	})
	if err != nil {
		return resource.SuiteTarget{}, "", suiteTargetProblem(err)
	}
	carrier := release.ManifestRef
	carrier.SHA256 = release.PackageDigest
	manifestGrant, err := cat.Service().WorkspaceGrantStamp(ctx, cat.Caller(), carrier)
	if err != nil {
		return resource.SuiteTarget{}, "", suiteTargetProblem(err)
	}
	grants := [2][32]byte{docsGrant, manifestGrant}
	target, p := s.resolveBusinessSuite(ctx, cat, cat.Caller(), codingSuiteHandler, resource.SuiteTarget{})
	if p != nil {
		return resource.SuiteTarget{}, "", p
	}
	if s.cfg.SuiteBilling == nil {
		return target, goalReviewHash(grants), nil
	}
	key := codingBillableEntry.SuiteKey
	if target.Pin.InstallationID != "" {
		key = target.Pin.Version.SuiteKey
	}
	terms, err := s.cfg.SuiteBilling.Terms(ctx, s.boardWorkspaceID(), key)
	if err != nil {
		return resource.SuiteTarget{}, "", suiteBillingProblem(err)
	}
	return target, goalReviewHash(struct {
		Grants [2][32]byte
		Terms  suitebilling.Holding
	}{grants, terms}), nil
}

// A managed backend can use a private board root while its workspace ID
// identifies the registered project by canonical path. Only that path, or
// the explicitly configured project root for a custom ID, can be reviewed.
func (s *Service) reviewedGoalRoot() string {
	workspaceID := s.boardWorkspaceID()
	for _, ws := range s.tasks.workspaces {
		root := cleanRealPath(ws.Root)
		if root != "" && s.tasks.workspaceAliasCurrent(ws) && workspaceIDForPath(root) == workspaceID {
			return root
		}
	}
	root := cleanRealPath(s.cfg.Workspace)
	if root == "" {
		return ""
	}
	if suffix, ok := strings.CutPrefix(workspaceID, "ws-"); ok && len(suffix) == 32 {
		if _, err := hex.DecodeString(suffix); err == nil && workspaceID != workspaceIDForPath(root) {
			return ""
		}
	}
	if len(s.tasks.workspaces) == 0 && s.tasks.cfg.Runtime == nil {
		return root
	}
	if ws := s.tasks.workspaceForRoot(root); ws != nil && s.tasks.workspaceAliasCurrent(ws) {
		return root
	}
	return ""
}

func reviewedGoalIsolation(profile *TaskProfile) string {
	if profile.Runtime.Image == "" {
		return ""
	}
	if strings.HasPrefix(profile.Runtime.Image, execution.BoxLiteImagePrefix) {
		return "boxlite"
	}
	return "docker"
}
