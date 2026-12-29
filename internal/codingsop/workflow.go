package codingsop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"teda/internal/patchtext"
)

const ArtifactTypeReviewablePatch = "reviewable_patch@1"

var requiredCheckKinds = [...]string{"behavior", "spec", "standards"}

// CheckFunc 表示针对绑定快照执行的一项独立只读检查。
type CheckFunc func(ctx context.Context, snap VerificationSnapshot) (CheckReport, error)

type sopStep struct {
	spec    NodeSpec
	handler NodeHandler[workflowState]
}

// executeSteps 与 verifySteps 将节点定义与处理器注册统一在一处，避免 Ref 字符串重复与漂移。
var (
	executeSteps = [...]sopStep{
		{NodeSpec{ID: "brief", Kind: "rule", Ref: "goal.require_brief@1"}, handleBrief},
		{NodeSpec{ID: "baseline", Kind: "capability", Ref: "workspace.inspect@1", DependsOn: []string{"brief"}}, handleBaseline},
		{NodeSpec{ID: "rules", Kind: "capability", Ref: "context.fetch_rules@1", DependsOn: []string{"brief"}}, handleRules},
		{NodeSpec{ID: "plan", Kind: "model", Ref: "l2.plan_slice@1", DependsOn: []string{"brief", "baseline", "rules"}}, handlePlan},
		{NodeSpec{ID: "approve", Kind: "human", Ref: "permission.approve_change@1", DependsOn: []string{"plan", "baseline", "brief"}}, handleApprove},
		{NodeSpec{ID: "before", Kind: "capability", Ref: "verification.check_baseline@1", DependsOn: []string{"approve", "baseline"}}, requireGrant(handleBefore)},
		{NodeSpec{ID: "implement", Kind: "capability", Ref: "l2.change_and_self_test@1", DependsOn: []string{"approve", "before", "plan"}}, requireGrant(handleImplement)},
		{NodeSpec{ID: "freeze", Kind: "capability", Ref: "workspace.freeze@1", DependsOn: []string{"implement", "approve", "baseline"}}, requireGrant(handleFreeze)},
	}
	verifySteps = [...]sopStep{
		{NodeSpec{ID: "bind", Kind: "rule", Ref: "verification.bind_candidate@1"}, handleBind},
		{NodeSpec{ID: "behavior", Kind: "capability", Ref: "verification.isolated_tests@1", DependsOn: []string{"bind"}}, checkNode("behavior", func(d Deps) CheckFunc { return d.RunBehavior })},
		{NodeSpec{ID: "spec", Kind: "capability", Ref: "review.goal_and_scope@1", DependsOn: []string{"bind"}}, checkNode("spec", func(d Deps) CheckFunc { return d.ReviewSpec })},
		{NodeSpec{ID: "standards", Kind: "capability", Ref: "review.project_standards@1", DependsOn: []string{"bind"}}, checkNode("standards", func(d Deps) CheckFunc { return d.ReviewStandards })},
		{NodeSpec{ID: "verdict", Kind: "rule", Ref: "verification.combine@1", DependsOn: []string{"bind", "behavior", "spec", "standards"}}, handleVerdict},
	}
)

func cloneStepSpecs(steps []sopStep) []NodeSpec {
	out := make([]NodeSpec, len(steps))
	for i, st := range steps {
		out[i] = cloneNodeSpec(st.spec)
	}
	return out
}

// ExecuteStepSpecs 返回与 draft/suites/coding.execute.json 对齐的 8 个执行节点定义。
func ExecuteStepSpecs() []NodeSpec { return cloneStepSpecs(executeSteps[:]) }

// VerifyStepSpecs 返回与 draft/suites/coding.verify.json 对齐的 5 个验收节点定义。
func VerifyStepSpecs() []NodeSpec { return cloneStepSpecs(verifySteps[:]) }

// AllStepSpecs 返回串联后的 13 个完整编码 SOP 节点（8 执行 + 5 验收）。
func AllStepSpecs() []NodeSpec {
	verify := VerifyStepSpecs()
	verify[0].DependsOn = []string{"freeze"}
	return append(ExecuteStepSpecs(), verify...)
}

func buildHandlers() map[string]NodeHandler[workflowState] {
	h := make(map[string]NodeHandler[workflowState], len(executeSteps)+len(verifySteps))
	for _, st := range slices.Concat(executeSteps[:], verifySteps[:]) {
		h[st.spec.Ref] = st.handler
	}
	return h
}

func requireGrant(next NodeHandler[workflowState]) NodeHandler[workflowState] {
	return func(ctx context.Context, s *workflowState) (NodeOutcome, error) {
		if err := s.grant.IsValidAt(s.now()); err != nil {
			return s.deny("denied", err)
		}
		return next(ctx, s)
	}
}

// Deps 注入编码 SOP 所需的外部适配器；三类独立验收检查缺失时均阻断交付，不以默认通过替代。
type Deps struct {
	InspectWorkspace func(ctx context.Context, brief GoalBrief, workspaceRef string) (BaselineSnapshot, error)
	FetchRules       func(ctx context.Context, brief GoalBrief, sourceRefs []string) (RuleSnapshot, error)
	PlanModel        ModelCaller
	ReviewedPlanJSON string // Strictly decoded host snapshot. Approval remains a separate node.
	Approve          func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
	CheckBaseline    func(ctx context.Context, baseline BaselineSnapshot, grant ChangeGrant, verifier VerifierRef) (BaselineEvidence, error)
	Implement        func(ctx context.Context, req ImplementRequest) (ImplementResult, error)
	Freeze           func(ctx context.Context, req FreezeRequest) (ReviewablePatch, error)

	RunBehavior     CheckFunc
	ReviewSpec      CheckFunc
	ReviewStandards CheckFunc

	BeforeNode func(ctx context.Context, node NodeSpec) error
	AfterNode  func(node NodeSpec, trace NodeTrace)

	Now func() time.Time
}

type workflowState struct {
	req  RunRequest
	deps Deps

	brief    GoalBrief
	baseline BaselineSnapshot
	rules    RuleSnapshot
	plan     PlanProposal
	grant    ChangeGrant
	before   BaselineEvidence
	impl     ImplementResult
	artifact ReviewablePatch

	hasArtifact bool
	snapshot    VerificationSnapshot
	reports     map[string]*CheckReport
	verdict     *Verdict

	terminalStatus  RunStatus
	terminalSummary string
}

func (s *workflowState) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now()
	}
	return time.Now()
}

func (s *workflowState) setTerminal(status RunStatus, summary string) {
	if s.terminalStatus == "" {
		s.terminalStatus = status
		s.terminalSummary = summary
	}
}

func (s *workflowState) pass(result, summary string) (NodeOutcome, error) {
	return NodeOutcome{Status: NodeStatusPassed, Result: result, Summary: summary}, nil
}

func (s *workflowState) stop(runStatus RunStatus, nodeStatus NodeStatus, result string, err error) (NodeOutcome, error) {
	msg := result
	if err != nil {
		msg = err.Error()
	}
	s.setTerminal(runStatus, msg)
	return NodeOutcome{Status: nodeStatus, Result: result, Summary: msg}, err
}

func (s *workflowState) block(result string, err error) (NodeOutcome, error) {
	return s.stop(StatusBlocked, NodeStatusBlocked, result, err)
}

func (s *workflowState) deny(result string, err error) (NodeOutcome, error) {
	return s.stop(StatusDenied, NodeStatusBlocked, result, err)
}

func (s *workflowState) envFail(result string, err error) (NodeOutcome, error) {
	return s.stop(StatusEnvError, NodeStatusFailed, result, err)
}

func (s *workflowState) stopErr(ctx context.Context, runStatus RunStatus, nodeStatus NodeStatus, result, label string, err error) (NodeOutcome, error) {
	if ctxErr := CancelOrTimeout(ctx, err); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return s.stop(StatusTimedOut, NodeStatusTimedOut, "timed_out", ctxErr)
		}
		return s.stop(StatusCanceled, NodeStatusCanceled, "canceled", ctxErr)
	}
	if label != "" {
		err = fmt.Errorf("%s: %w", label, err)
	}
	return s.stop(runStatus, nodeStatus, result, err)
}

func (s *workflowState) envErr(ctx context.Context, label string, err error) (NodeOutcome, error) {
	return s.stopErr(ctx, StatusEnvError, NodeStatusFailed, "env_error", label, err)
}

// NewFullDAG 构造并校验包含全部 13 个节点的完整编码 SOP 图。
func NewFullDAG() (*DAG[workflowState], error) {
	return NewDAG(AllStepSpecs(), buildHandlers())
}

// Run 执行完整的 13 节点编码 SOP（8 步执行 + 5 步独立验收）并返回可追溯报告。
func Run(ctx context.Context, req RunRequest, deps Deps) (RunReport, error) {
	req.SourceRefs = slices.Clone(req.SourceRefs)
	req.Goal = cloneGoal(req.Goal)
	return runWorkflow(ctx, AllStepSpecs(), &workflowState{req: req, deps: deps})
}

// VerifyRequest 描述仅运行 5 步独立验收子图时传入的绑定上下文与冻结补丁。
type VerifyRequest struct {
	RunID        string
	ReleaseRef   string
	WorkspaceRef string
	Goal         GoalBrief
	Rules        RuleSnapshot
	Verifier     VerifierRef
	Grant        ChangeGrant
	Artifact     ReviewablePatch
}

// RunVerifyOnly 仅执行 5 步独立验收图（bind -> behavior/spec/standards -> verdict）。
func RunVerifyOnly(ctx context.Context, req VerifyRequest, deps Deps) (RunReport, error) {
	goal := cloneGoal(req.Goal)
	return runWorkflow(ctx, VerifyStepSpecs(), &workflowState{
		req: RunRequest{
			RunID:        req.RunID,
			ReleaseRef:   req.ReleaseRef,
			WorkspaceRef: req.WorkspaceRef,
			Goal:         goal,
			Verifier:     req.Verifier,
		},
		deps:        deps,
		brief:       goal,
		rules:       cloneRules(req.Rules),
		grant:       cloneGrant(req.Grant),
		artifact:    clonePatch(req.Artifact),
		hasArtifact: true,
	})
}

func runWorkflow(ctx context.Context, specs []NodeSpec, state *workflowState) (RunReport, error) {
	dag, err := NewDAG(specs, buildHandlers())
	if err != nil {
		return RunReport{RunID: state.req.RunID, ReleaseRef: state.req.ReleaseRef, Status: StatusBlocked, Summary: err.Error()}, err
	}
	if state.reports == nil {
		state.reports = make(map[string]*CheckReport, len(requiredCheckKinds))
	}
	traces, execErr := dag.ExecuteWithHooks(ctx, state, state.now, DAGHooks{
		BeforeNode: state.deps.BeforeNode,
		AfterNode:  state.deps.AfterNode,
	})
	return finalizeReport(state, traces, execErr)
}

func finalizeReport(state *workflowState, traces []NodeTrace, execErr error) (RunReport, error) {
	status, summary := state.terminalStatus, state.terminalSummary
	if status == "" {
		switch {
		case errors.Is(execErr, context.DeadlineExceeded):
			status, summary = StatusTimedOut, execErr.Error()
		case errors.Is(execErr, context.Canceled):
			status, summary = StatusCanceled, execErr.Error()
		case state.verdict != nil:
			status, summary = state.verdict.Status, state.verdict.Summary
		case execErr != nil:
			status, summary = StatusBlocked, execErr.Error()
		default:
			status, summary = StatusBlocked, "workflow did not reach a deliverable verdict"
		}
	}

	report := RunReport{
		RunID:      state.req.RunID,
		ReleaseRef: state.req.ReleaseRef,
		Status:     status,
		Summary:    summary,
		Nodes:      traces,
		Verdict:    state.verdict,
	}
	if state.hasArtifact {
		a := state.artifact
		report.Patch = PatchSummary{
			ChangedPaths:    slices.Clone(a.ChangedPaths),
			BaselineDigest:  a.BaselineDigest,
			CandidateDigest: a.CandidateDigest,
			PatchDigest:     a.PatchDigest,
			ArtifactDigest:  a.ArtifactDigest,
			Patch:           a.Patch,
		}
	}
	return report, execErr
}

func validateBrief(req RunRequest, brief GoalBrief, requireWorkspace bool) ([]string, error) {
	if requireWorkspace && hasBlank(req.RunID, req.ReleaseRef, req.WorkspaceRef) {
		return nil, fmt.Errorf("run_id, release_ref and workspace_ref are required")
	}
	if !requireWorkspace && hasBlank(req.RunID, req.ReleaseRef) {
		return nil, fmt.Errorf("run_id and release_ref are required")
	}
	if hasBlank(brief.GoalRevision, brief.Behavior) {
		return nil, fmt.Errorf("goal_revision and behavior are required")
	}
	return normalizePathSet(brief.AllowedPaths, true)
}

func handleBrief(_ context.Context, s *workflowState) (NodeOutcome, error) {
	allowed, err := validateBrief(s.req, s.req.Goal, true)
	if err != nil {
		return s.block("blocked", err)
	}
	brief := cloneGoal(s.req.Goal)
	brief.AllowedPaths = allowed
	s.brief = brief
	return s.pass("ready", fmt.Sprintf("brief %s locked (allowed: %s)", brief.GoalRevision, strings.Join(allowed, ", ")))
}

func handleBaseline(ctx context.Context, s *workflowState) (NodeOutcome, error) {
	if s.deps.InspectWorkspace == nil {
		return s.envFail("env_error", fmt.Errorf("workspace inspector is not configured"))
	}
	snap, err := s.deps.InspectWorkspace(ctx, cloneGoal(s.brief), s.req.WorkspaceRef)
	if err != nil {
		return s.envErr(ctx, "baseline inspect failed", err)
	}
	if snap.WorkspaceRef != "" && snap.WorkspaceRef != s.req.WorkspaceRef {
		return s.block("blocked", fmt.Errorf("baseline workspace_ref %q does not match %q", snap.WorkspaceRef, s.req.WorkspaceRef))
	}
	rebuilt, err := BuildBaselineSnapshot(s.req.WorkspaceRef, snap.Files)
	if err != nil {
		return s.block("blocked", err)
	}
	if snap.Digest != "" && snap.Digest != rebuilt.Digest {
		return s.block("blocked", fmt.Errorf("baseline digest mismatch: got %s, want %s", snap.Digest, rebuilt.Digest))
	}
	// 保留完整 Files 与 Digest 用于后续冻结 diff 及越权检测，同时将基线摘要收敛至获准边界（RenderPlanPrompt 发送前仍会再次强制过滤）。
	rebuilt.Summaries = filterPromptSummaries(rebuilt.Summaries, s.brief.AllowedPaths)
	s.baseline = rebuilt
	return s.pass("captured", fmt.Sprintf("baseline digest=%s files=%d", ShortDigest(rebuilt.Digest), len(rebuilt.Files)))
}

func handleRules(ctx context.Context, s *workflowState) (NodeOutcome, error) {
	if s.deps.FetchRules == nil {
		s.rules = RuleSnapshot{Digest: sha256Hex("[]")}
		return s.pass("empty", "no external rule sources")
	}
	rules, err := s.deps.FetchRules(ctx, cloneGoal(s.brief), slices.Clone(s.req.SourceRefs))
	if err != nil {
		return s.envErr(ctx, "fetch rules failed", err)
	}
	rules = cloneRules(rules)
	if rules.Digest == "" {
		b, _ := json.Marshal(rules.Items)
		rules.Digest = sha256Hex(string(b))
	}
	s.rules = rules
	return s.pass("loaded", fmt.Sprintf("rules=%d digest=%s", len(rules.Items), ShortDigest(rules.Digest)))
}

func handlePlan(ctx context.Context, s *workflowState) (NodeOutcome, error) {
	var proposal PlanProposal
	var err error
	result := "advisory_plan_ready"
	if s.deps.ReviewedPlanJSON != "" {
		proposal, err = DecodePlanProposal(s.deps.ReviewedPlanJSON, s.brief.AllowedPaths)
		result = "reviewed_plan_loaded"
	} else {
		proposal, err = GeneratePlan(ctx, PlanRequest{
			PromptVersion: PlanPromptID,
			Goal:          cloneGoal(s.brief),
			Baseline:      cloneBaseline(s.baseline),
			Rules:         cloneRules(s.rules),
		}, s.deps.PlanModel)
	}
	if err != nil {
		return s.stopErr(ctx, StatusBlocked, NodeStatusBlocked, "blocked", "plan rejected", err)
	}
	s.plan = proposal
	return s.pass(result, fmt.Sprintf("prompt=%s steps=%d digest=%s", proposal.PromptVersion, len(proposal.Plan.Steps), ShortDigest(proposal.PlanDigest)))
}

func handleApprove(ctx context.Context, s *workflowState) (NodeOutcome, error) {
	wantDigest, digestErr := planDigest(s.plan.Plan)
	for _, err := range []error{
		validateVerifier(s.req.Verifier),
		condErr(!s.plan.AdvisoryOnly, "plan proposal must remain advisory-only"),
		validatePlanResponse(s.plan.Plan, s.brief.AllowedPaths),
		condErr(digestErr != nil || s.plan.PlanDigest == "" || s.plan.PlanDigest != wantDigest, "plan digest mismatch"),
	} {
		if err != nil {
			return s.block("blocked", err)
		}
	}
	planPaths, err := normalizePathSet(s.plan.Plan.TargetFiles, true)
	if err != nil {
		return s.block("blocked", err)
	}
	if s.deps.Approve == nil {
		return s.deny("denied", fmt.Errorf("approval handler is not configured"))
	}

	decision, err := s.deps.Approve(ctx, ApprovalRequest{
		RunID:          s.req.RunID,
		Goal:           cloneGoal(s.brief),
		BaselineDigest: s.baseline.Digest,
		WorkspaceRef:   s.req.WorkspaceRef,
		Plan:           clonePlan(s.plan),
		Verifier:       s.req.Verifier,
	})
	if err != nil {
		return s.stopErr(ctx, StatusDenied, NodeStatusBlocked, "denied", "approval error", err)
	}
	if !decision.Approved {
		return s.deny("denied", fmt.Errorf("approval denied: %s", fallbackStr(decision.Reason, "change rejected by approver")))
	}

	now := s.now()
	exp := decision.ExpiresAt
	if decision.NoAdditionalDeadline && (!exp.IsZero() || decision.TTL != 0) {
		return s.deny("denied", fmt.Errorf("approval has conflicting deadline settings"))
	}
	if exp.IsZero() && !decision.NoAdditionalDeadline {
		ttl := decision.TTL
		if ttl <= 0 {
			ttl = 10 * time.Minute
		}
		exp = now.Add(ttl)
	}
	grant := ChangeGrant{
		GrantID:              "grant-" + ShortDigest(sha256Hex(fmt.Sprintf("%s|%s|%s|%d", s.req.RunID, s.plan.PlanDigest, s.baseline.Digest, now.UnixNano()))),
		RunID:                s.req.RunID,
		GoalRevision:         s.brief.GoalRevision,
		WorkspaceRef:         s.req.WorkspaceRef,
		BaselineDigest:       s.baseline.Digest,
		PlanDigest:           s.plan.PlanDigest,
		AllowedPaths:         planPaths,
		Verifier:             s.req.Verifier,
		Approver:             strings.TrimSpace(decision.Approver),
		IssuedAt:             now,
		ExpiresAt:            exp,
		Approved:             true,
		noAdditionalDeadline: decision.NoAdditionalDeadline,
	}
	if err := grant.IsValidAt(now); err != nil {
		return s.deny("denied", err)
	}
	s.grant = grant
	return s.pass("approved", fmt.Sprintf("grant=%s approver=%s paths=%s", grant.GrantID, grant.Approver, strings.Join(planPaths, ", ")))
}

func handleBefore(ctx context.Context, s *workflowState) (NodeOutcome, error) {
	if s.deps.CheckBaseline == nil {
		return s.envFail("env_error", fmt.Errorf("baseline checker is not configured"))
	}
	ev, err := s.deps.CheckBaseline(ctx, cloneBaseline(s.baseline), cloneGrant(s.grant), s.req.Verifier)
	if err != nil {
		return s.envErr(ctx, "baseline check error", err)
	}
	ev.Details = slices.Clone(ev.Details)
	s.before = ev

	switch ev.Status {
	case BaselineFailedAsExpected:
		if !ev.FailureMatch {
			return s.block("mismatch", fmt.Errorf("baseline failure does not match target goal: %s", ev.Summary))
		}
		return s.pass(string(ev.Status), ev.Summary)
	case BaselineAlreadySatisfied:
		msg := fallbackStr(ev.Summary, "baseline already satisfies target behavior; no change needed")
		s.setTerminal(StatusNoChangeNeeded, msg)
		return NodeOutcome{Status: NodeStatusBlocked, Result: string(ev.Status), Summary: msg}, nil
	case BaselineEnvError:
		return s.envFail(string(ev.Status), fmt.Errorf("baseline check environment error: %s", ev.Summary))
	default:
		return s.block(string(ev.Status), fmt.Errorf("baseline failure mismatch: %s", ev.Summary))
	}
}

func handleImplement(ctx context.Context, s *workflowState) (NodeOutcome, error) {
	if s.before.Status != BaselineFailedAsExpected || !s.before.FailureMatch {
		return s.block("blocked", fmt.Errorf("cannot implement without matching baseline failure"))
	}
	if s.deps.Implement == nil {
		return s.envFail("env_error", fmt.Errorf("implement handler is not configured"))
	}
	beforeCopy := s.before
	beforeCopy.Details = slices.Clone(beforeCopy.Details)
	res, err := s.deps.Implement(ctx, ImplementRequest{
		Goal:     cloneGoal(s.brief),
		Baseline: cloneBaseline(s.baseline),
		Rules:    cloneRules(s.rules),
		Plan:     clonePlan(s.plan),
		Grant:    cloneGrant(s.grant),
		Before:   beforeCopy,
	})
	if err != nil {
		return s.envErr(ctx, "implement failed", err)
	}
	if res.SelfTest.EnvError {
		return s.envFail("env_error", fmt.Errorf("self-test environment error: %s", res.SelfTest.Summary))
	}
	candFiles, err := CloneFiles(res.CandidateFiles)
	if err != nil {
		return s.block("invalid_candidate", err)
	}
	selfTest := res.SelfTest
	selfTest.Details = slices.Clone(selfTest.Details)
	s.impl = ImplementResult{CandidateFiles: candFiles, SelfTest: selfTest}
	return s.pass(fmt.Sprintf("self_test_passed=%t", selfTest.Passed), selfTest.Summary)
}

func handleFreeze(ctx context.Context, s *workflowState) (NodeOutcome, error) {
	if !s.impl.SelfTest.Passed {
		return s.block("self_test_failed", fmt.Errorf("self-test did not pass: %s", s.impl.SelfTest.Summary))
	}

	freezeFn := s.deps.Freeze
	if freezeFn == nil {
		freezeFn = DefaultFreeze
	}
	selfTest := s.impl.SelfTest
	selfTest.Details = slices.Clone(selfTest.Details)
	artifact, err := freezeFn(ctx, FreezeRequest{
		RunID:      s.req.RunID,
		ReleaseRef: s.req.ReleaseRef,
		Goal:       cloneGoal(s.brief),
		Baseline:   cloneBaseline(s.baseline),
		Candidate:  maps.Clone(s.impl.CandidateFiles),
		SelfTest:   selfTest,
		Grant:      cloneGrant(s.grant),
		Verifier:   s.req.Verifier,
	})
	if err != nil {
		return s.stopErr(ctx, StatusBlocked, NodeStatusBlocked, "blocked", "freeze rejected", err)
	}
	artifact = clonePatch(artifact)

	if err := artifact.VerifyIntegrity(); err != nil {
		return s.block("digest_mismatch", err)
	}
	actualChanged, err := changedPaths(s.baseline.Files, artifact.CandidateFiles)
	if err != nil {
		return s.block("blocked", err)
	}
	if len(actualChanged) == 0 || !slices.Equal(actualChanged, artifact.ChangedPaths) {
		return s.block("changed_paths_mismatch", fmt.Errorf("artifact changed_paths %v do not match actual diff %v", artifact.ChangedPaths, actualChanged))
	}
	if err := ValidateAllowedPaths(actualChanged, s.grant.AllowedPaths); err != nil {
		return s.block("unauthorized_path", err)
	}
	if _, err := verifyArtifactBinding(s, artifact); err != nil {
		return s.block("binding_mismatch", fmt.Errorf("frozen artifact metadata does not match active run: %w", err))
	}

	s.artifact = artifact
	s.hasArtifact = true
	return s.pass("frozen", fmt.Sprintf("patch_digest=%s changed=%s", ShortDigest(artifact.PatchDigest), strings.Join(artifact.ChangedPaths, ", ")))
}

// DefaultFreeze 对比基线与候选文件，校验授权路径并生成带完整内容摘要的冻结补丁。
func DefaultFreeze(_ context.Context, req FreezeRequest) (ReviewablePatch, error) {
	bNorm, candNorm, err := cloneFilePair(req.Baseline.Files, req.Candidate)
	if err != nil {
		return ReviewablePatch{}, err
	}
	patch, changed := patchtext.DiffFiles(bNorm, candNorm)
	if len(changed) == 0 {
		return ReviewablePatch{}, fmt.Errorf("candidate has no file changes compared to baseline")
	}
	if err := ValidateAllowedPaths(changed, req.Grant.AllowedPaths); err != nil {
		return ReviewablePatch{}, err
	}
	art := ReviewablePatch{
		ArtifactType:    ArtifactTypeReviewablePatch,
		RunID:           req.RunID,
		ReleaseRef:      req.ReleaseRef,
		GoalRevision:    req.Goal.GoalRevision,
		WorkspaceRef:    req.Baseline.WorkspaceRef,
		BaselineDigest:  req.Baseline.Digest,
		CandidateDigest: snapshotDigestNorm(candNorm),
		PlanDigest:      req.Grant.PlanDigest,
		GrantID:         req.Grant.GrantID,
		Verifier:        req.Verifier,
		ChangedPaths:    changed,
		Patch:           patch,
		PatchDigest:     sha256Hex(patch),
		CandidateFiles:  candNorm,
	}
	art.ArtifactDigest = art.ComputeArtifactDigest()
	return art, nil
}

func condErr(bad bool, msg string) error {
	if bad {
		return errors.New(msg)
	}
	return nil
}

func checkGrantBinding(goalAllowed []string, g ChangeGrant, a ReviewablePatch) error {
	if a.GrantID != g.GrantID {
		return fmt.Errorf("grant_id mismatch with artifact")
	}
	if err := ValidateAllowedPaths(g.AllowedPaths, goalAllowed); err != nil {
		return fmt.Errorf("grant exceeds goal allowed_paths: %w", err)
	}
	if err := ValidateAllowedPaths(a.ChangedPaths, g.AllowedPaths); err != nil {
		return fmt.Errorf("artifact changes exceed grant allowed_paths: %w", err)
	}
	return nil
}

// verifyArtifactBinding 统一校验冻结产物与当前运行、目标修订、工作区、基线、计划、授权及验收器的绑定关系。
func verifyArtifactBinding(s *workflowState, a ReviewablePatch) (string, error) {
	g := s.grant
	for _, c := range [...]struct {
		result string
		err    error
	}{
		{"run_mismatch", condErr(a.RunID != s.req.RunID || g.RunID != s.req.RunID, "run_id mismatch across request/artifact/grant")},
		{"version_mismatch", condErr(a.ReleaseRef != s.req.ReleaseRef || a.GoalRevision != s.brief.GoalRevision || g.GoalRevision != s.brief.GoalRevision, "goal_revision or release_ref mismatch")},
		{"workspace_mismatch", condErr(a.WorkspaceRef != g.WorkspaceRef || (s.req.WorkspaceRef != "" && a.WorkspaceRef != s.req.WorkspaceRef) || (s.baseline.WorkspaceRef != "" && a.WorkspaceRef != s.baseline.WorkspaceRef), "workspace_ref mismatch across request/baseline/grant/artifact")},
		{"plan_mismatch", condErr(a.PlanDigest != g.PlanDigest || (s.plan.PlanDigest != "" && a.PlanDigest != s.plan.PlanDigest), "plan_digest mismatch across plan/grant/artifact")},
		{"baseline_mismatch", condErr(a.BaselineDigest != g.BaselineDigest || (s.baseline.Digest != "" && a.BaselineDigest != s.baseline.Digest), "baseline_digest mismatch across baseline/grant/artifact")},
		{"grant_mismatch", checkGrantBinding(s.brief.AllowedPaths, g, a)},
		{"verifier_mismatch", condErr(a.Verifier != s.req.Verifier || g.Verifier != s.req.Verifier, "verifier mismatch across request/artifact/grant")},
	} {
		if c.err != nil {
			return c.result, c.err
		}
	}
	return "", nil
}

func handleBind(_ context.Context, s *workflowState) (NodeOutcome, error) {
	reject := func(result string, err error) (NodeOutcome, error) {
		return s.block(result, fmt.Errorf("bind rejected: %w", err))
	}
	if !s.hasArtifact {
		return s.block("missing_artifact", fmt.Errorf("missing frozen artifact to bind"))
	}
	if err := s.grant.IsValidAt(s.now()); err != nil {
		return s.deny("permission_expired", fmt.Errorf("bind rejected: %w", err))
	}
	allowed, err := validateBrief(s.req, s.brief, false)
	if err != nil {
		return reject("invalid_request", err)
	}
	s.brief.AllowedPaths = allowed
	if err := validateVerifier(s.req.Verifier); err != nil {
		return reject("untrusted_verifier", err)
	}
	if err := s.artifact.VerifyIntegrity(); err != nil {
		return reject("digest_mismatch", err)
	}
	if result, err := verifyArtifactBinding(s, s.artifact); err != nil {
		return reject(result, err)
	}

	snap := VerificationSnapshot{
		RunID:      s.req.RunID,
		ReleaseRef: s.req.ReleaseRef,
		Goal:       cloneGoal(s.brief),
		Rules:      cloneRules(s.rules),
		Verifier:   s.req.Verifier,
		Grant:      cloneGrant(s.grant),
		Artifact:   clonePatch(s.artifact),
	}
	snap.SnapshotDigest = computeSnapshotDigest(snap)
	s.snapshot = snap
	return s.pass("bound", fmt.Sprintf("snapshot=%s patch=%s", ShortDigest(snap.SnapshotDigest), ShortDigest(snap.Artifact.PatchDigest)))
}

func computeSnapshotDigest(snap VerificationSnapshot) string {
	a := snap.Artifact
	return sha256Hex(fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s",
		a.ArtifactDigest, a.PatchDigest, a.CandidateDigest, a.BaselineDigest, a.PlanDigest,
		a.WorkspaceRef, snap.RunID, snap.ReleaseRef, snap.Goal.GoalRevision, snap.Grant.GrantID,
		snap.Verifier.ID+"@"+snap.Verifier.Version+"|"+snap.Rules.Digest,
	))
}

func checkNode(kind string, pick func(Deps) CheckFunc) NodeHandler[workflowState] {
	return func(ctx context.Context, s *workflowState) (NodeOutcome, error) {
		var rep CheckReport
		if fn := pick(s.deps); fn == nil {
			rep = s.snapshot.NewCheckReport(kind, CheckStatusBlocked, fmt.Sprintf("%s checker is not configured", kind))
		} else {
			snapCopy := s.snapshot
			snapCopy.Goal = cloneGoal(snapCopy.Goal)
			snapCopy.Rules = cloneRules(snapCopy.Rules)
			snapCopy.Grant = cloneGrant(snapCopy.Grant)
			snapCopy.Artifact = clonePatch(snapCopy.Artifact)
			got, err := fn(ctx, snapCopy)
			if err != nil {
				if ctxErr := CancelOrTimeout(ctx, err); ctxErr != nil {
					return s.stopErr(ctx, StatusCanceled, NodeStatusCanceled, "canceled", "", ctxErr)
				}
				rep = s.snapshot.NewCheckReport(kind, CheckStatusEnvError, err.Error())
			} else {
				got.CheckKind = fallbackStr(got.CheckKind, kind)
				got.Findings = slices.Clone(got.Findings)
				rep = got
			}
		}
		s.reports[kind] = &rep
		return s.pass(string(rep.Status), rep.Summary)
	}
}

func handleVerdict(_ context.Context, s *workflowState) (NodeOutcome, error) {
	verdict := &Verdict{
		SnapshotDigest: s.snapshot.SnapshotDigest,
		PatchDigest:    s.snapshot.Artifact.PatchDigest,
		Checks:         CloneCheckReports(s.reports),
	}
	s.verdict = verdict
	failVerdict := func(runStatus RunStatus, prefix string, err error) (NodeOutcome, error) {
		msg := fmt.Sprintf("%s: %v", prefix, err)
		verdict.Status = runStatus
		verdict.Reasons = []string{msg}
		verdict.Summary = msg
		return s.stop(runStatus, NodeStatusBlocked, string(runStatus), err)
	}

	if err := s.grant.IsValidAt(s.now()); err != nil {
		return failVerdict(StatusDenied, "permission expired before verdict", err)
	}
	if err := verifyBoundSnapshotAtVerdict(s); err != nil {
		return failVerdict(StatusBlocked, "frozen snapshot invalid at verdict", err)
	}

	// 严重度优先级：env_error > blocked > verify_failed > pending_review > passed。
	// 任何机器检查失败、阻塞或环境故障都优先阻断，绝不允许被 pending_review 降级或掩盖。
	verdictRank := func(rs RunStatus) int {
		switch rs {
		case StatusPendingReview:
			return 1
		case StatusVerifyFailed:
			return 2
		case StatusBlocked:
			return 3
		case StatusEnvError:
			return 4
		default:
			return 0
		}
	}
	runStatus, nodeStatus := StatusPassed, NodeStatusPassed
	note := func(rs RunStatus, ns NodeStatus, format string, args ...any) {
		verdict.Reasons = append(verdict.Reasons, fmt.Sprintf(format, args...))
		if verdictRank(rs) <= verdictRank(runStatus) {
			return
		}
		runStatus, nodeStatus = rs, ns
	}
	for _, kind := range requiredCheckKinds {
		rep := s.reports[kind]
		switch {
		case rep == nil:
			note(StatusBlocked, NodeStatusBlocked, "missing %s report", kind)
		case rep.CheckKind != kind:
			note(StatusBlocked, NodeStatusBlocked, "%s report kind mismatch: %q", kind, rep.CheckKind)
		case rep.SnapshotDigest != s.snapshot.SnapshotDigest || rep.PatchDigest != s.snapshot.Artifact.PatchDigest:
			note(StatusBlocked, NodeStatusBlocked, "%s report snapshot or patch digest mismatch", kind)
		case rep.Status == CheckStatusPass:
		case rep.Status == CheckStatusPendingReview:
			note(StatusPendingReview, NodeStatusBlocked, "%s pending review: %s", kind, rep.Summary)
		case rep.Status == CheckStatusFail:
			note(StatusVerifyFailed, NodeStatusFailed, "%s failed: %s", kind, rep.Summary)
		case rep.Status == CheckStatusEnvError:
			note(StatusEnvError, NodeStatusFailed, "%s env error: %s", kind, rep.Summary)
		default:
			note(StatusBlocked, NodeStatusBlocked, "%s blocked: %s", kind, rep.Summary)
		}
	}

	verdict.Status = runStatus
	verdict.Deliverable = runStatus == StatusPassed
	if verdict.Deliverable {
		verdict.Summary = "all 3 independent checks (behavior, spec, standards) passed on bound snapshot"
		s.setTerminal(StatusPassed, verdict.Summary)
		return s.pass(string(StatusPassed), verdict.Summary)
	}
	verdict.Summary = strings.Join(verdict.Reasons, "; ")
	if runStatus == StatusPendingReview {
		s.setTerminal(StatusPendingReview, verdict.Summary)
		return NodeOutcome{Status: NodeStatusBlocked, Result: string(StatusPendingReview), Summary: verdict.Summary}, nil
	}
	return s.stop(runStatus, nodeStatus, string(runStatus), errors.New(verdict.Summary))
}

func verifyBoundSnapshotAtVerdict(s *workflowState) error {
	a, sa := s.artifact, s.snapshot.Artifact
	for _, err := range []error{
		a.VerifyIntegrity(),
		sa.VerifyIntegrity(),
		condErr(sa.ArtifactDigest != a.ArtifactDigest || sa.PatchDigest != a.PatchDigest || sa.CandidateDigest != a.CandidateDigest, "bound snapshot no longer matches frozen artifact"),
		condErr(s.snapshot.SnapshotDigest != computeSnapshotDigest(s.snapshot), "snapshot digest mismatch"),
		validateVerifier(s.snapshot.Verifier),
		checkGrantBinding(s.brief.AllowedPaths, s.grant, sa),
	} {
		if err != nil {
			return err
		}
	}
	return nil
}
