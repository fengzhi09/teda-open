package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

// 长任务补充要求与调整模型的后台接线：只接受已登记档位引用，预览与确认复用 taskruntime 的同一套规范化与规划判定，
// 预览摘要绑定实例、工作区、目标、运行、修订与配置修订，确认后由运行时在安全点或重派发时实际交给后续 L2 执行。

func taskSteerIDShape(s string) bool {
	const prefix = "st-"
	if !strings.HasPrefix(s, prefix) || len(s) != len(prefix)+16 {
		return false
	}
	for _, c := range s[len(prefix):] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *Service) initTaskSteerHook() {
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return
	}
	s.tasks.cfg.Runtime.SetSteerApplyHook(s.applySteerHook)
}

func (s *Service) stopTaskSteerHook() {
	if s.tasks != nil && s.tasks.cfg.Runtime != nil {
		s.tasks.cfg.Runtime.SetSteerApplyHook(nil)
	}
}

// --- 档位登记与兼容性 ---

// steerProfileSummary 输出已登记档位的脱敏摘要，绝不包含镜像、argv、环境变量名或宿主路径。
func (t *taskService) steerProfileSummary(p *TaskProfile) uiprotocol.TaskSteerProfileSummary {
	if p == nil {
		return uiprotocol.TaskSteerProfileSummary{Available: false, UnavailableReason: "档位未登记。"}
	}
	out := uiprotocol.TaskSteerProfileSummary{
		ProfileRef:        p.Ref,
		ProfileLabel:      p.Label,
		ProfileDigest:     p.Runtime.Digest,
		Agent:             p.Agent,
		Model:             p.Model,
		ModelRef:          p.ModelRef,
		Network:           p.Runtime.Network,
		NetworkMode:       p.NetworkMode,
		Destination:       p.Destination,
		Available:         p.Available,
		UnavailableReason: p.UnavailableReason,
	}
	if !out.Available && out.UnavailableReason == "" {
		out.UnavailableReason = "档位当前不可用。"
	}
	return out
}

// steerProfileByRuntime 按运行时实际使用的档位引用与摘要找回登记项；找不到即视为未登记。
func (t *taskService) steerProfileByRuntime(ref, digest string) *TaskProfile {
	if p := t.profiles[strings.TrimSpace(ref)]; p != nil && (digest == "" || p.Runtime.Digest == digest) {
		return p
	}
	return nil
}

// steerRuntimeSummary 把任务当前或目标的运行时档位投影为脱敏摘要；未登记时不猜测模型名。
func (t *taskService) steerRuntimeSummary(p runmodel.RuntimeProfile) uiprotocol.TaskSteerProfileSummary {
	if reg := t.steerProfileByRuntime(p.Ref, p.Digest); reg != nil {
		return t.steerProfileSummary(reg)
	}
	out := uiprotocol.TaskSteerProfileSummary{
		ProfileRef: p.Ref, ProfileDigest: p.Digest, Network: p.Network, Available: false,
		UnavailableReason: "运行时档位未在当前后台登记，不能作为调整目标。",
	}
	if p.Model != "" {
		out.Model = p.Model
	}
	return out
}

// lookupSteerProfile 按登记表解析 profile_ref（用于幂等重放参数构造，不做阶段或兼容性拦截）。
func (t *taskService) lookupSteerProfile(ref string) (*runmodel.RuntimeProfile, *uiprotocol.Problem) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, nil
	}
	p := t.profiles[ref]
	if p == nil {
		return nil, taskInvalid("profile_ref 未登记，不能切换到未知模型或档位。")
	}
	target := p.Runtime
	return &target, nil
}

// resolveSteerProfile 只允许选择已登记、可用且与当前任务兼容的档位；不猜模型名，不接受镜像或 argv。
func (t *taskService) resolveSteerProfile(view taskruntime.TaskView, ref string) (*runmodel.RuntimeProfile, *uiprotocol.Problem) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, nil
	}
	p := t.profiles[ref]
	if p == nil {
		return nil, taskInvalid("profile_ref 未登记，不能切换到未知模型或档位。")
	}
	if !p.Available {
		return nil, problem(uiprotocol.CodeInvalidState, "目标档位当前不可用："+firstOr(p.UnavailableReason, "未说明原因"), false)
	}
	target := p.Runtime
	if _, err := t.cfg.Runtime.CheckSteerTargetProfile(view.ID, target); err != nil {
		return nil, taskInvalid("目标档位与当前任务不兼容：" + strings.TrimPrefix(err.Error(), "taskruntime: "))
	}
	return &target, nil
}

// steerProfileOptions 列出全部已登记档位及其相对当前任务的兼容性；兼容判定由运行时边界独立给出，不与阶段或待生效调整混同。
func (t *taskService) steerProfileOptions(view taskruntime.TaskView) []uiprotocol.TaskSteerProfileOption {
	refs := make([]string, 0, len(t.profiles))
	for ref := range t.profiles {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	out := make([]uiprotocol.TaskSteerProfileOption, 0, len(refs))
	for _, ref := range refs {
		p := t.profiles[ref]
		opt := uiprotocol.TaskSteerProfileOption{TaskSteerProfileSummary: t.steerProfileSummary(p), Compatible: true}
		if p.Ref == view.ProfileRef && p.Runtime.Digest == view.ProfileDigest {
			opt.Current = true
		}
		if !p.Available {
			opt.Compatible = false
			opt.IncompatibleReason = firstOr(p.UnavailableReason, "档位当前不可用。")
			out = append(out, opt)
			continue
		}
		if opt.Current {
			out = append(out, opt)
			continue
		}
		if _, err := t.cfg.Runtime.CheckSteerTargetProfile(view.ID, p.Runtime); err != nil {
			opt.Compatible = false
			opt.IncompatibleReason = firstOr(strings.TrimPrefix(err.Error(), "taskruntime: "), "目标档位与当前任务的验收器或网络边界不兼容。")
		}
		out = append(out, opt)
	}
	return out
}

func firstOr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

// --- 所有权、绑定与预览摘要 ---

// validateSteerOwnership 核对工作空间、工作区与目标绑定，拒绝跨工程或跨目标调整任务。
func (s *Service) validateSteerOwnership(view taskruntime.TaskView, expectedWorkspaceID, expectedWorkspaceRef, expectedGoalID string) (*TaskWorkspace, *uiprotocol.Problem) {
	if expWSID := strings.TrimSpace(expectedWorkspaceID); expWSID != "" && s.workspaceIdentity().WorkspaceID != expWSID {
		return nil, problem(uiprotocol.CodeAccessDenied, "当前工作空间身份与 expected_workspace_id 不一致，拒绝跨工作空间调整任务。", false)
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil {
		return nil, problem(uiprotocol.CodeAccessDenied, "任务不属于当前授权工作区，拒绝访问或调整。", false)
	}
	if expWSRef := strings.TrimSpace(expectedWorkspaceRef); expWSRef != "" && ws.Ref != expWSRef {
		return nil, problem(uiprotocol.CodeAccessDenied, "任务所属工程与 expected_workspace_ref 不一致，拒绝跨工程调整。", false)
	}
	goalID := taskCanonicalGoalID(view)
	if expGoal := strings.TrimSpace(expectedGoalID); expGoal != "" && goalID != expGoal {
		return nil, problem(uiprotocol.CodeAccessDenied, "任务所属目标与 expected_goal_id 不一致，拒绝跨目标调整。", false)
	}
	return ws, nil
}

func (s *Service) validateSteerBinding(view taskruntime.TaskView, expectedRun string, expectedRevision uint64, expectedConfigRevision string) *uiprotocol.Problem {
	if expRun := strings.TrimSpace(expectedRun); expRun != "" && expRun != steerCurrentRun(view) {
		return problem(uiprotocol.CodeRevisionMismatch, "任务运行已变化，请刷新后重新预览。", false)
	}
	if expectedRevision != 0 && expectedRevision != view.Revision {
		return problem(uiprotocol.CodeRevisionMismatch, "任务修订已变化，请刷新后重新预览。", false)
	}
	if expCfg := strings.TrimSpace(expectedConfigRevision); expCfg != "" && expCfg != s.tasks.configRevision {
		return problem(uiprotocol.CodeRevisionMismatch, "后台执行配置已变化，旧预览失效，请重新预览。", false)
	}
	return nil
}

func steerCurrentRun(view taskruntime.TaskView) string {
	if view.ActiveRun != nil {
		return string(view.ActiveRun.Run)
	}
	if view.LastRun != nil {
		return string(view.LastRun.Run)
	}
	return ""
}

// steerPreviewDigest 把只读预览绑定到实例、工作区、目标、运行、任务修订、授权代次、配置修订与规范化后的调整内容。
// 确认时用同一算法重算并比对，任何一项变化都要求重新预览；不依赖后台内存，重启与跨端同样成立。
func (s *Service) steerPreviewDigest(view taskruntime.TaskView, pv taskruntime.SteerPreviewView, wsRef string) string {
	h := sha256.New()
	writeField := func(parts ...string) {
		for _, p := range parts {
			h.Write([]byte(p))
			h.Write([]byte{0})
		}
	}
	writeField(s.instanceID, wsRef, taskCanonicalGoalID(view), view.ID)
	writeField(string(view.Stage), u64String(view.Revision), u64String(view.GrantEpoch), steerCurrentRun(view), s.tasks.configRevision)
	writeField(string(pv.ApplyMode), pv.EffectiveTiming, pv.SafePoint, string(pv.DispatchKind))
	writeField(pv.BeforeGoal, pv.Addition, pv.AfterGoal, u64String(uint64(pv.MaxGoalBytes)))
	writeField(string(pv.AcceptanceStatus), pv.AssertionDigest)
	writeField(pv.BeforeRuntime.Ref, pv.BeforeRuntime.Digest)
	if pv.TargetRuntime != nil {
		writeField(pv.TargetRuntime.Ref, pv.TargetRuntime.Digest, pv.TargetRuntime.Model, boolString(pv.TargetRuntime.Network))
	} else {
		writeField("-")
	}
	if pv.CurrentPending != nil {
		writeField(pv.CurrentPending.ID, u64String(uint64(pv.CurrentPending.EditCount)), string(pv.CurrentPending.Status))
	}
	return "pv-" + hex.EncodeToString(h.Sum(nil)[:16])
}

func u64String(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func boolString(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func steerAssertionsFromProtocol(in []uiprotocol.TaskSteerAssertion) []runmodel.AcceptanceAssertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]runmodel.AcceptanceAssertion, len(in))
	for i, a := range in {
		out[i] = runmodel.AcceptanceAssertion{
			Kind:     a.Kind,
			Name:     a.Name,
			Path:     a.Path,
			Text:     a.Text,
			JSONPath: append([]string(nil), a.JSONPath...),
			Value:    append([]byte(nil), a.Value...),
		}
	}
	return out
}

func steerAssertionsToProtocol(in []runmodel.AcceptanceAssertion) []uiprotocol.TaskSteerAssertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]uiprotocol.TaskSteerAssertion, len(in))
	for i, a := range in {
		out[i] = uiprotocol.TaskSteerAssertion{
			Kind:     a.Kind,
			Name:     a.Name,
			Path:     a.Path,
			Text:     a.Text,
			JSONPath: append([]string(nil), a.JSONPath...),
			Value:    append([]byte(nil), a.Value...),
		}
	}
	return out
}

func steerAcceptanceSummary(status runmodel.SteerAcceptanceStatus, count int) string {
	switch status {
	case runmodel.SteerAcceptanceBound:
		return fmt.Sprintf("已绑定 %d 条可机器核验的声明式补充断言，将针对同一冻结候选逐条验收。", count)
	case runmodel.SteerAcceptancePendingVerification:
		return "补充要求暂缺可机器核验断言；旧验收通过不代表全目标已核验，可补充断言复验或显式人工复核。"
	case runmodel.SteerAcceptanceHumanApproved:
		return "既有机器验收已通过，暂缺声明式断言的补充要求已由用户人工复核核准放行（非全量机器断言核验）。"
	case runmodel.SteerAcceptanceHumanRejected:
		return "用户在人工复核中明确驳回该冻结候选。"
	default:
		return "未新增目标需求，无需额外补充验收标准。"
	}
}

func steerUnverifiedItemsToProtocol(in []runmodel.SteerUnverifiedItem) []uiprotocol.TaskSteerUnverifiedItemOut {
	if len(in) == 0 {
		return nil
	}
	out := make([]uiprotocol.TaskSteerUnverifiedItemOut, len(in))
	for i, item := range in {
		out[i] = uiprotocol.TaskSteerUnverifiedItemOut{
			SteerID:         item.SteerID,
			Addition:        item.Addition,
			GoalRevision:    item.GoalRevision,
			AppliedRun:      string(item.AppliedRun),
			AppliedRevision: item.AppliedRev,
			AppliedAt:       stamp(item.AppliedAt),
		}
	}
	return out
}

func steerAssertionChecksToProtocol(in []runmodel.AcceptanceAssertionResult) []uiprotocol.TaskSteerAssertionCheckOut {
	if len(in) == 0 {
		return nil
	}
	out := make([]uiprotocol.TaskSteerAssertionCheckOut, len(in))
	for i, c := range in {
		out[i] = uiprotocol.TaskSteerAssertionCheckOut{
			Name:   c.Name,
			Kind:   c.Kind,
			Path:   c.Path,
			OK:     c.OK,
			Reason: sanitizePublicText(c.Reason),
		}
	}
	return out
}

func (s *Service) projectSteerReview(view taskruntime.TaskView, ws *TaskWorkspace) *uiprotocol.TaskSteerReviewOut {
	rev := view.AcceptanceReview
	if rev == nil {
		return nil
	}
	wsRef := ""
	if ws != nil {
		wsRef = ws.Ref
	}
	expired := view.ReviewExpired
	isPending := view.Stage == taskruntime.StagePendingReview && rev.Status == runmodel.SteerReviewPending
	// MachinePassed 必须由真实验收报告与编码套件检查重新核对，不能只读持久化布尔值。
	// 仅对待复核（尚未决定）记录执行严格复核；已核准/驳回/复验记录保留历史机器结论。
	machinePassed := rev.MachinePassed
	if isPending {
		machinePassed = taskruntime.SteerReviewMachinePassed(view)
	}
	status := string(rev.Status)
	if isPending && expired {
		status = uiprotocol.TaskSteerReviewStatusExpired
	}
	canReverify := isPending && machinePassed
	canApprove := isPending && machinePassed && !expired
	canReject := isPending
	blockedReason := ""
	expiredReason := ""
	continueActions := []string(nil)
	if isPending && expired {
		expiredReason = fmt.Sprintf("人工复核审批已于 %s 过期；过期审批不得用于放行，只能机器复验、驳回或取消。", rev.ExpiresAt.Format(time.RFC3339))
		blockedReason = expiredReason
		continueActions = append(continueActions, uiprotocol.TaskSteerReviewActionReject, "cancel")
		if machinePassed {
			continueActions = append([]string{uiprotocol.TaskSteerReviewActionReverify}, continueActions...)
		}
	} else if isPending && !machinePassed {
		blockedReason = "既有机器检查未通过或与真实验收报告不一致，禁止人工确认放行。"
	}
	if isPending && !expired && machinePassed {
		continueActions = []string{uiprotocol.TaskSteerReviewActionReverify, uiprotocol.TaskSteerReviewActionApprove, uiprotocol.TaskSteerReviewActionReject}
	} else if isPending && !machinePassed {
		continueActions = []string{uiprotocol.TaskSteerReviewActionReject, "cancel"}
	}
	out := &uiprotocol.TaskSteerReviewOut{
		Status:          status,
		Source:          string(rev.Source),
		PermissionRef:   string(rev.PermissionRef),
		ReviewDigest:    rev.BindingDigest,
		TaskID:          string(rev.TaskID),
		WorkspaceRef:    wsRef,
		GoalID:          taskCanonicalGoalID(view),
		GoalRevision:    sanitizeUsageText(rev.GoalRevision, "", s.cfg.Workspace),
		Run:             string(rev.Run),
		GrantEpoch:      rev.GrantEpoch,
		CandidateID:     string(rev.CandidateID),
		BaselineDigest:  rev.BaselineDigest,
		TreeDigest:      rev.TreeDigest,
		PatchDigest:     rev.PatchDigest,
		SnapshotDigest:  rev.SnapshotDigest,
		VerifierDigest:  rev.VerifierDigest,
		MachinePassed:   machinePassed,
		MachineVerdict:  string(rev.MachineVerdict),
		MachineSummary:  sanitizePublicText(rev.MachineSummary),
		UnverifiedItems: steerUnverifiedItemsToProtocol(rev.UnverifiedItems),
		Decision:        rev.Decision,
		Approver:        sanitizePublicText(rev.Approver),
		Reason:          sanitizeUsageText(rev.Reason, "", s.cfg.Workspace),
		CommandID:       string(rev.CommandID),
		AddedAssertions: steerAssertionsToProtocol(rev.AddedAssertions),
		AssertionDigest: rev.AssertionDigest,
		AssertionChecks: steerAssertionChecksToProtocol(rev.AssertionChecks),
		CreatedAt:       stamp(rev.CreatedAt),
		ExpiresAt:       stamp(rev.ExpiresAt),
		Expired:         expired,
		CanReverify:     canReverify,
		CanApprove:      canApprove,
		CanReject:       canReject,
		BlockedReason:   blockedReason,
		ExpiredReason:   expiredReason,
		ContinueActions: continueActions,
	}
	if rev.DecidedAt != nil {
		out.DecidedAt = stamp(*rev.DecidedAt)
	}
	return out
}

func steerAcceptanceOut(status runmodel.SteerAcceptanceStatus, assertions []runmodel.AcceptanceAssertion, digest string, pendingIDs []string) uiprotocol.TaskSteerAcceptanceOut {
	if status == "" {
		status = runmodel.SteerAcceptanceNotRequired
	}
	return uiprotocol.TaskSteerAcceptanceOut{
		Status:          string(status),
		AssertionCount:  len(assertions),
		AssertionDigest: digest,
		Assertions:      steerAssertionsToProtocol(assertions),
		PendingSteerIDs: append([]string(nil), pendingIDs...),
		Summary:         steerAcceptanceSummary(status, len(assertions)),
	}
}

func steerApplyModeFromProtocol(raw string) (runmodel.SteerApplyMode, *uiprotocol.Problem) {
	mode := runmodel.SteerApplyMode(strings.TrimSpace(raw))
	if mode == "" {
		mode = runmodel.SteerApplySafePoint
	}
	if !mode.Known() {
		return "", taskInvalid("apply_mode 仅支持 safe_point 或 replan_dispatch。")
	}
	return mode, nil
}

func taskSteerPriorityAction(stage taskruntime.Stage) string {
	switch stage {
	case taskruntime.StageReconciling:
		return uiprotocol.TaskSteerPriorityReconcile
	case taskruntime.StageCancelRequested:
		return uiprotocol.TaskSteerPriorityStopPending
	case taskruntime.StagePauseRequested:
		return uiprotocol.TaskSteerPriorityPausePending
	default:
		return uiprotocol.TaskSteerPriorityNone
	}
}

// --- 预览 ---

func (s *Service) tasksSteerPreview(ctx context.Context, args uiprotocol.TasksSteerPreviewArgs) (uiprotocol.TasksSteerPreviewOut, *uiprotocol.Problem) {
	if prob := s.tasks.require(); prob != nil {
		return uiprotocol.TasksSteerPreviewOut{}, prob
	}
	if !taskIDPattern.MatchString(args.TaskID) {
		return uiprotocol.TasksSteerPreviewOut{}, taskInvalid("task_id 不合法。")
	}
	steerID := strings.TrimSpace(args.SteerID)
	if steerID != "" && !taskSteerIDShape(steerID) {
		return uiprotocol.TasksSteerPreviewOut{}, taskInvalid("steer_id 不合法。")
	}
	mode, prob := steerApplyModeFromProtocol(args.ApplyMode)
	if prob != nil {
		return uiprotocol.TasksSteerPreviewOut{}, prob
	}
	view, prob := s.tasks.loadTask(ctx, args.TaskID)
	if prob != nil {
		return uiprotocol.TasksSteerPreviewOut{}, prob
	}
	ws, prob := s.validateSteerOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID)
	if prob != nil {
		return uiprotocol.TasksSteerPreviewOut{}, prob
	}
	if prob := s.validateSteerBinding(view, args.ExpectedRun, args.ExpectedRevision, ""); prob != nil {
		return uiprotocol.TasksSteerPreviewOut{}, prob
	}
	target, prob := s.tasks.resolveSteerProfile(view, args.ProfileRef)
	if prob != nil {
		return uiprotocol.TasksSteerPreviewOut{}, prob
	}
	pv, err := s.tasks.cfg.Runtime.SteerPreview(view.ID, taskruntime.SteerPreviewInput{
		SteerID: steerID, ExpectedRun: runmodel.RunID(strings.TrimSpace(args.ExpectedRun)),
		Addition: args.Addition, Assertions: steerAssertionsFromProtocol(args.Assertions), TargetRuntime: target, ApplyMode: mode,
	})
	if err != nil {
		return uiprotocol.TasksSteerPreviewOut{}, taskProblem(err)
	}
	out := s.buildSteerPreviewOut(ctx, view, pv, ws)
	out.PreviewDigest = s.steerPreviewDigest(view, pv, ws.Ref)
	return out, nil
}

func (s *Service) buildSteerPreviewOut(ctx context.Context, view taskruntime.TaskView, pv taskruntime.SteerPreviewView, ws *TaskWorkspace) uiprotocol.TasksSteerPreviewOut {
	blocked := pv.BlockedReason
	stageBlocked := taskruntime.SteerStageBlockReason(view.Stage) != ""
	if stageBlocked {
		blocked = steerBlockedMessage(view.Stage, blocked)
	}
	out := uiprotocol.TasksSteerPreviewOut{
		TaskID: view.ID, Revision: view.Revision, Stage: string(view.Stage), GrantEpoch: view.GrantEpoch,
		ActiveRun: string(pv.ActiveRun), LastRun: string(pv.LastRun), GoalID: taskCanonicalGoalID(view),
		WorkspaceID: s.workspaceIdentity().WorkspaceID, WorkspaceRef: ws.Ref, ConfigRevision: s.tasks.configRevision,
		PriorityAction: taskSteerPriorityAction(view.Stage), CanApply: pv.CanApply, CanEdit: pv.CanEdit, CanCancel: pv.CanCancel,
		CanDispatchAfterConfirm: pv.StagedForReplanDispatch && pv.CanApply,
		BlockedReason:           blocked,
		NextActions:             append([]string(nil), pv.NextActions...),
		FollowUpSummary:         steerFollowUpSummary(pv),
		AvailableProfiles:       s.tasks.steerProfileOptions(view), Capabilities: s.tasks.capabilities(),
	}
	out.Diff = uiprotocol.TaskSteerDiffOut{
		Goal: uiprotocol.TaskSteerGoalDiffOut{
			Changed: pv.GoalChanged, BeforeGoal: pv.BeforeGoal, Addition: pv.Addition, AfterGoal: pv.AfterGoal,
			BeforeBytes: len(pv.BeforeGoal), AfterBytes: len(pv.AfterGoal), MaxGoalBytes: pv.MaxGoalBytes,
		},
		Profile: uiprotocol.TaskSteerProfileDiffOut{
			Changed: pv.RuntimeChanged,
			Before:  s.tasks.steerRuntimeSummary(pv.BeforeRuntime),
		},
		Acceptance:     steerAcceptanceOut(pv.AcceptanceStatus, pv.Assertions, pv.AssertionDigest, nil),
		ScopeUnchanged: true, VerifierUnchanged: true,
		WorkspaceRef: ws.Ref, VerifierRef: s.tasks.verifierRefForTask(view), VerifierDigest: view.VerifierDigest,
		AllowedPaths: append([]string(nil), view.AllowedPaths...),
	}
	if pv.TargetRuntime != nil {
		out.Diff.Profile.After = s.tasks.steerRuntimeSummary(*pv.TargetRuntime)
	} else {
		out.Diff.Profile.After = out.Diff.Profile.Before
	}
	effectiveTiming := pv.EffectiveTiming
	if stageBlocked {
		effectiveTiming = uiprotocol.TaskSteerTimingBlocked
	}
	out.Timing = uiprotocol.TaskSteerTimingOut{
		ApplyMode: string(pv.ApplyMode), EffectiveApplyMode: string(pv.EffectiveApplyMode),
		EffectiveTiming: effectiveTiming, SafePoint: pv.SafePoint,
		SafePointSummary: steerSafePointSummary(view.Stage, pv), DispatchKind: string(pv.DispatchKind),
		TreatedAsResume: pv.DispatchKind == runmodel.SteerDispatchContinueFromCheckpoint,
		RequiresReplan:  pv.RequiresReplan, StagedForReplanDispatch: pv.StagedForReplanDispatch,
		RequiresReapproval: pv.RequiresReplan, RequiresFinalVerify: true,
		InvalidatesOldPlan: pv.RequiresReplan, InvalidatesOldApprovals: pv.RequiresReplan, InvalidatesStaleContext: pv.RequiresReplan,
		PreservesCheckpoint: pv.DispatchKind != runmodel.SteerDispatchReplanNewRun, PreservesPriorEvidence: true, PreservesSpentUsage: true,
		NextActions:     append([]string(nil), pv.NextActions...),
		FollowUpSummary: steerFollowUpSummary(pv),
	}
	if pv.RequiresReplan {
		out.Timing.ReplanNodes = []string{"plan", "approve", "implement", "freeze", "verify"}
	}
	out.CostImpact = s.steerCostImpact(ctx, view, pv)
	if pv.CurrentPending != nil {
		rec := s.projectSteerRecord(view, *pv.CurrentPending, ws)
		out.CurrentPending = &rec
	}
	if st := view.Steer; st != nil {
		for i := len(st.History) - 1; i >= 0; i-- {
			if st.History[i].Status == runmodel.SteerStatusApplied {
				rec := s.projectSteerRecord(view, st.History[i], ws)
				out.LastApplied = &rec
				break
			}
		}
	}
	return out
}

func steerSafePointSummary(stage taskruntime.Stage, pv taskruntime.SteerPreviewView) string {
	if reason := taskruntime.SteerStageBlockReason(stage); reason != "" {
		return steerBlockedMessage(stage, reason)
	}
	if pv.StagedForReplanDispatch {
		return "任务已暂停：本次确认只暂存调整，不会自动恢复，也不能用 Resume 生效；需在待生效调整中按 steer_id 以 replan_dispatch 重规划派发为新运行（重走审批与独立验收），或取消。"
	}
	switch pv.DispatchKind {
	case runmodel.SteerDispatchReplanNewRun:
		if pv.EffectiveTiming == uiprotocol.TaskSteerTimingImmediate {
			return "任务已暂停：确认后作为新运行重新规划并重走审批与独立验收，不是从检查点恢复。"
		}
		return "编码套件任务：在下一个 DAG 安全点停止旧计划，保留已交付证据后作为新运行重新规划、审批与独立验收。"
	case runmodel.SteerDispatchContinueFromCheckpoint:
		return "任务已暂停：继续时从保留的检查点启动新运行，使用补充后的目标与档位，并重新走独立验收。"
	default:
		return "运行中：当前步骤完成后的安全点冻结检查点，新运行按补充后的目标与档位继续，并重新走独立验收。"
	}
}

// steerFollowUpSummary 返回暂存型重规划调整确认后的后续动作说明；非暂存场景返回空。
func steerFollowUpSummary(pv taskruntime.SteerPreviewView) string {
	if !pv.StagedForReplanDispatch {
		return ""
	}
	return "确认后仅暂存，不会自动恢复：请在待生效调整中以 replan_dispatch 重规划派发（重走审批与独立验收），或取消。"
}

// steerCostImpact 给出参考费用影响：切换模型时按登记的计价参照说明，已花费按币种保留，缺价格时明确未知，不按零元放行。
func (s *Service) steerCostImpact(ctx context.Context, view taskruntime.TaskView, pv taskruntime.SteerPreviewView) uiprotocol.TaskSteerCostImpactOut {
	out := uiprotocol.TaskSteerCostImpactOut{ReferenceOnly: true, AutoCharge: false, CurrentModel: pv.BeforeRuntime.Model}
	if pv.TargetRuntime != nil {
		out.TargetModel = pv.TargetRuntime.Model
	}
	priceOut, pricingModel, prob := s.currentPricingProjection(ctx)
	if prob == nil {
		out.Pricing, out.PricingModel = priceOut, pricingModel
	}
	if priceOut == nil {
		out.UnknownReasons = append(out.UnknownReasons, "未配置参考价格，无法估算调整后的参考费用。")
	}
	if pricingModel != "" && out.TargetModel != "" && pricingModel != out.TargetModel {
		out.PricingModelMismatch = true
		out.Notes = append(out.Notes, "参考价格按计价参照模型估算，与实际执行模型不同，金额仅供比较规模。")
	}
	if usage := s.projectTaskUsage(ctx, view); usage != nil {
		out.SpentByCurrency = usage.ByCurrency
		out.UnknownReasons = append(out.UnknownReasons, usage.UnknownReasons...)
	}
	if view.Budget != nil && view.Budget.Policy != nil {
		out.BudgetPolicyEnabled = true
	}
	out.Budget = s.steerBudgetImpact(ctx, view, pv, out.Pricing != nil)
	if pv.RuntimeChanged {
		out.Notes = append(out.Notes, "切换档位只影响后续步骤；已花费用量与检查点保留，不重复计费。")
	}
	if pv.RequiresReplan {
		out.Notes = append(out.Notes, "需要重新规划与审批，重走必要节点会产生新的模型用量。")
	}
	return out
}

// steerBudgetImpact 对接现有按目标累计的参考用量与任务预算提醒：换模型或重跑不重置已累计的用量与时长；
// 未知计价、跨币种与未决提醒原样保留，金额只是参考价而非账单，调整预算走独立入口。
func (s *Service) steerBudgetImpact(ctx context.Context, view taskruntime.TaskView, pv taskruntime.SteerPreviewView, priceKnown bool) *uiprotocol.TaskSteerBudgetImpactOut {
	out := &uiprotocol.TaskSteerBudgetImpactOut{
		ReferenceOnly:      true,
		NextStepPriceKnown: priceKnown,
		AdjustEntry: []string{
			uiprotocol.FuncTaskBudgetGet, uiprotocol.FuncTaskBudgetPolicy, uiprotocol.FuncTaskBudgetResolve,
		},
	}
	if usage := s.projectTaskUsage(ctx, view); usage != nil {
		out.SpentByCurrency = usage.ByCurrency
		out.GoalUsage = usage.Goal
		out.UnknownReasons = append(out.UnknownReasons, usage.UnknownReasons...)
		out.CumulativeWallMs = usage.WallClockMs
	}
	if budget := s.projectTaskBudget(ctx, view); budget != nil {
		out.CumulativeWallMs = budget.CumulativeWallMs
		out.PendingAlert = budget.PendingAlert
		out.AllowedActions = budget.AllowedActions
		if budget.Policy != nil {
			out.PolicyEnabled = budget.Policy.Enabled
			out.Currency = budget.Policy.Currency
			out.CostLimitMicros = budget.Policy.CostLimitMicros
			out.MaxCumulativeMs = budget.Policy.MaxCumulativeMs
			out.Deadline = budget.Policy.Deadline
		}
		out.RequiresUserDecision = budget.PendingAlert != nil && budget.PendingAlert.Blocking
		if budget.Policy != nil && budget.Policy.Enabled && budget.Policy.MaxCumulativeMs > 0 {
			remaining := budget.Policy.MaxCumulativeMs - budget.CumulativeWallMs
			out.RemainingTimeMs = &remaining
			out.BudgetExceeded = out.BudgetExceeded || remaining < 0
		}
		if budget.Policy != nil && budget.Policy.Enabled && budget.Policy.Deadline != "" {
			if deadline, err := time.Parse(time.RFC3339Nano, budget.Policy.Deadline); err == nil && time.Now().After(deadline) {
				out.BudgetExceeded = true
			}
		}
	}
	if out.Currency != "" && out.CostLimitMicros > 0 {
		known, complete := false, true
		var spent int64
		for _, c := range out.SpentByCurrency {
			if c.Currency != out.Currency {
				continue
			}
			complete = complete && c.Complete
			if c.KnownMicros != nil {
				spent += *c.KnownMicros
				known = true
			}
			if c.UnknownAttempts > 0 {
				complete = false
			}
		}
		if known && complete {
			remaining := out.CostLimitMicros - spent
			out.RemainingMicros = &remaining
			out.BudgetExceeded = out.BudgetExceeded || remaining < 0
		} else {
			out.BudgetUnknown = true
			out.UnknownReasons = append(out.UnknownReasons, "预算币种存在未知用量，无法判断剩余额度；未知用量不按零元处理。")
		}
	}
	if !priceKnown {
		out.UnknownReasons = append(out.UnknownReasons, "未配置参考价格，下一步参考费用未知。")
	}
	out.Notes = append(out.Notes,
		"参考价不是账单，不自动扣费；实际用量与套餐账单可能不同。",
		"已花费用量与累计时长按目标保留，换模型、重跑或重规划都不会清零。",
	)
	if out.RequiresUserDecision {
		out.Notes = append(out.Notes, "存在待核对的预算提醒：请先在预算入口继续、调整、暂停或停止，本次调整不会代为决定。")
	}
	if view.Stage == taskruntime.StagePaused {
		out.Notes = append(out.Notes, "任务已暂停：确认调整不会自动恢复运行。")
	}
	if out.BudgetUnknown {
		out.Notes = append(out.Notes, "预算存在未知用量或未知价格，不能据此认定仍有余量。")
	}
	return out
}

// --- 确认 / 编辑 / 取消 ---

func (s *Service) tasksSteerConfirm(ctx context.Context, args uiprotocol.TasksSteerConfirmArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	steerID := strings.TrimSpace(args.SteerID)
	if prob := s.steerCommandGuard(args.CommandID, args.TaskID, args.ExpectedBackendInstanceID, steerID, false); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if args.ExpectedRevision == 0 {
		return uiprotocol.TaskDetailOut{}, taskInvalid("expected_revision 必填。")
	}
	mode, prob := steerApplyModeFromProtocol(args.ApplyMode)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	view, prob := s.tasks.loadTask(ctx, args.TaskID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	ws, prob := s.validateSteerOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	confirmIn := taskruntime.SteerConfirmInput{
		SteerID:                steerID,
		ExpectedRun:            runmodel.RunID(strings.TrimSpace(args.ExpectedRun)),
		Addition:               args.Addition,
		Assertions:             steerAssertionsFromProtocol(args.Assertions),
		TargetProfileRef:       strings.TrimSpace(args.ProfileRef),
		ApplyMode:              mode,
		PreviewDigest:          strings.TrimSpace(args.PreviewDigest),
		ExpectedConfigRevision: strings.TrimSpace(args.ExpectedConfigRevision),
	}
	// 先按 profile_ref 绑定命令摘要核对同 command_id 跨端幂等重放：
	// 即使首次确认后档位已注销，同参数重试仍返回原回执；参数变造与其他实例仍被拒绝。
	// 重放检查必须早于档位登记查询，否则丢回执重试会被“档位已注销”提前挡住。
	if replayedView, replayed, err := s.tasks.cfg.Runtime.ReplaySteerConfirm(ctx, args.CommandID, args.TaskID, args.ExpectedRevision, confirmIn); err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	} else if replayed {
		return s.enrichTaskDetail(ctx, replayedView, true), nil
	}
	if view.Stage == taskruntime.StageReconciling {
		return uiprotocol.TaskDetailOut{}, problem(uiprotocol.CodeDependencyUnavailable, steerBlockedMessage(view.Stage, ""), true)
	}
	if prob := s.validateSteerBinding(view, args.ExpectedRun, args.ExpectedRevision, args.ExpectedConfigRevision); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if confirmIn.PreviewDigest == "" {
		return uiprotocol.TaskDetailOut{}, taskInvalid("preview_digest 必填，请先预览并核对结构化差异。")
	}
	target, prob := s.tasks.resolveSteerProfile(view, args.ProfileRef)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	pv, err := s.tasks.cfg.Runtime.SteerPreview(view.ID, taskruntime.SteerPreviewInput{
		SteerID: steerID, ExpectedRun: confirmIn.ExpectedRun,
		Addition: args.Addition, Assertions: confirmIn.Assertions, TargetRuntime: target, ApplyMode: mode,
	})
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	if digest := s.steerPreviewDigest(view, pv, ws.Ref); digest != confirmIn.PreviewDigest {
		return uiprotocol.TaskDetailOut{}, problem(uiprotocol.CodeRevisionMismatch, "预览已过期或与当前任务状态不一致，请重新预览后确认；未做任何更改。", false)
	}
	if !pv.CanApply {
		return uiprotocol.TaskDetailOut{}, problem(uiprotocol.CodeInvalidState, "当前不能提交该调整："+firstOr(steerBlockedMessage(view.Stage, pv.BlockedReason), "请刷新后重试"), false)
	}
	confirmIn.TargetRuntime = target
	updated, err := s.tasks.cfg.Runtime.ConfirmSteer(ctx, args.CommandID, args.TaskID, args.ExpectedRevision, confirmIn)
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	s.syncTaskBudgetTracking(updated)
	return s.enrichTaskDetail(ctx, updated, true), nil
}

func (s *Service) tasksSteerEdit(ctx context.Context, args uiprotocol.TasksSteerEditArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	steerID := strings.TrimSpace(args.SteerID)
	if prob := s.steerCommandGuard(args.CommandID, args.TaskID, args.ExpectedBackendInstanceID, steerID, true); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if args.ExpectedRevision == 0 {
		return uiprotocol.TaskDetailOut{}, taskInvalid("expected_revision 必填。")
	}
	mode, prob := steerApplyModeFromProtocol(args.ApplyMode)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if mode != runmodel.SteerApplySafePoint {
		return uiprotocol.TaskDetailOut{}, taskInvalid("编辑待生效调整仅支持 safe_point 模式。")
	}
	view, prob := s.tasks.loadTask(ctx, args.TaskID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	ws, prob := s.validateSteerOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	rawTarget, prob := s.tasks.lookupSteerProfile(args.ProfileRef)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	editIn := taskruntime.SteerEditInput{
		ExpectedRun:            runmodel.RunID(strings.TrimSpace(args.ExpectedRun)),
		Addition:               args.Addition,
		Assertions:             steerAssertionsFromProtocol(args.Assertions),
		TargetRuntime:          rawTarget,
		ApplyMode:              mode,
		PreviewDigest:          strings.TrimSpace(args.PreviewDigest),
		ExpectedConfigRevision: strings.TrimSpace(args.ExpectedConfigRevision),
	}
	if replayedView, replayed, err := s.tasks.cfg.Runtime.ReplaySteerEdit(ctx, args.CommandID, args.TaskID, steerID, args.ExpectedRevision, editIn); err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	} else if replayed {
		return s.enrichTaskDetail(ctx, replayedView, true), nil
	}
	if view.Stage == taskruntime.StageReconciling {
		return uiprotocol.TaskDetailOut{}, problem(uiprotocol.CodeDependencyUnavailable, steerBlockedMessage(view.Stage, ""), true)
	}
	if prob := s.validateSteerBinding(view, args.ExpectedRun, args.ExpectedRevision, args.ExpectedConfigRevision); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if editIn.PreviewDigest == "" {
		return uiprotocol.TaskDetailOut{}, taskInvalid("preview_digest 必填，请先预览编辑差异。")
	}
	target, prob := s.tasks.resolveSteerProfile(view, args.ProfileRef)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	pv, err := s.tasks.cfg.Runtime.SteerPreview(view.ID, taskruntime.SteerPreviewInput{
		SteerID: steerID, ExpectedRun: editIn.ExpectedRun,
		Addition: args.Addition, Assertions: editIn.Assertions, TargetRuntime: target, ApplyMode: mode,
	})
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	if digest := s.steerPreviewDigest(view, pv, ws.Ref); digest != editIn.PreviewDigest {
		return uiprotocol.TaskDetailOut{}, problem(uiprotocol.CodeRevisionMismatch, "预览已过期或与当前待生效调整不一致，请重新预览后编辑；未做任何更改。", false)
	}
	if !pv.CanEdit {
		return uiprotocol.TaskDetailOut{}, problem(uiprotocol.CodeInvalidState, "当前不能编辑该调整："+firstOr(steerBlockedMessage(view.Stage, pv.BlockedReason), "请刷新后重试"), false)
	}
	editIn.TargetRuntime = target
	updated, err := s.tasks.cfg.Runtime.EditSteer(ctx, args.CommandID, args.TaskID, steerID, args.ExpectedRevision, editIn)
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	return s.enrichTaskDetail(ctx, updated, true), nil
}

func (s *Service) tasksSteerCancel(ctx context.Context, args uiprotocol.TasksSteerCancelArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	steerID := strings.TrimSpace(args.SteerID)
	if prob := s.steerCommandGuard(args.CommandID, args.TaskID, args.ExpectedBackendInstanceID, steerID, true); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if args.ExpectedRevision == 0 {
		return uiprotocol.TaskDetailOut{}, taskInvalid("expected_revision 必填。")
	}
	view, prob := s.tasks.loadTask(ctx, args.TaskID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if _, prob := s.validateSteerOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	expRun := runmodel.RunID(strings.TrimSpace(args.ExpectedRun))
	if replayedView, replayed, err := s.tasks.cfg.Runtime.ReplaySteerCancel(ctx, args.CommandID, args.TaskID, steerID, args.ExpectedRevision, expRun); err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	} else if replayed {
		return s.enrichTaskDetail(ctx, replayedView, true), nil
	}
	if view.Stage == taskruntime.StageReconciling {
		return uiprotocol.TaskDetailOut{}, problem(uiprotocol.CodeDependencyUnavailable, steerBlockedMessage(view.Stage, ""), true)
	}
	if prob := s.validateSteerBinding(view, args.ExpectedRun, args.ExpectedRevision, ""); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	updated, err := s.tasks.cfg.Runtime.CancelSteer(ctx, args.CommandID, args.TaskID, steerID, args.ExpectedRevision, expRun)
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	return s.enrichTaskDetail(ctx, updated, true), nil
}

func (s *Service) tasksSteerReview(ctx context.Context, args uiprotocol.TasksSteerReviewArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	if prob := s.tasks.require(); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if prob := validTaskCommand(args.CommandID, args.TaskID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if args.ExpectedRevision == 0 {
		return uiprotocol.TaskDetailOut{}, taskInvalid("expected_revision 必填。")
	}
	action := taskruntime.SteerReviewAction(strings.TrimSpace(args.Action))
	if !action.Known() {
		return uiprotocol.TaskDetailOut{}, taskInvalid("action 仅支持 reverify、approve 或 reject。")
	}
	permRef := strings.TrimSpace(args.PermissionRef)
	reviewDigest := strings.TrimSpace(args.ReviewDigest)
	if permRef == "" || reviewDigest == "" {
		return uiprotocol.TaskDetailOut{}, taskInvalid("permission_ref 与 review_digest 必填。")
	}

	view, prob := s.tasks.loadTask(ctx, args.TaskID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if _, prob := s.validateSteerOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}

	reviewIn := taskruntime.SteerReviewInput{
		Action:                action,
		PermissionRef:         runmodel.CommandID(permRef),
		ExpectedRun:           runmodel.RunID(strings.TrimSpace(args.ExpectedRun)),
		ExpectedGrantEpoch:    args.ExpectedGrantEpoch,
		ExpectedGoalRevision:  strings.TrimSpace(args.ExpectedGoalRevision),
		ExpectedPatchDigest:   strings.TrimSpace(args.ExpectedPatchDigest),
		ExpectedCandidateID:   runmodel.ArtifactID(strings.TrimSpace(args.ExpectedCandidateID)),
		ExpectedBindingDigest: reviewDigest,
		ExpectedSteerIDs:      append([]string(nil), args.ExpectedSteerIDs...),
		Assertions:            steerAssertionsFromProtocol(args.Assertions),
		Reason:                strings.TrimSpace(args.Reason),
		Approver:              "user",
	}

	// 先核对同 command_id 丢回执重放（含重启后恢复回执），避免修订已前进时误报 RevisionMismatch 或重复执行。
	if replayedView, replayed, err := s.tasks.cfg.Runtime.ReplaySteerReview(ctx, args.CommandID, args.TaskID, args.ExpectedRevision, reviewIn); err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	} else if replayed {
		if replayedView.Stage.Terminal() {
			s.syncCodingTaskToBoard(replayedView)
		}
		return s.enrichTaskDetail(ctx, replayedView, true), nil
	}

	var unlockGoal func()
	if action == taskruntime.SteerReviewActionApprove || action == taskruntime.SteerReviewActionReverify {
		if prob := s.tasks.guardRegistration(args.TaskID); prob != nil {
			return uiprotocol.TaskDetailOut{}, prob
		}
		if isBoundCodingTask(view) {
			unlockGoal = lockCodingGoal(s.boardWorkspaceID() + ":" + strings.TrimSpace(view.CodingSOP.GoalID))
			if prob := s.validateBoundCodingGoalActive(ctx, view); prob != nil {
				unlockGoal()
				return uiprotocol.TaskDetailOut{}, prob
			}
		}
	}

	updated, err := s.tasks.cfg.Runtime.ResolveSteerReview(ctx, args.CommandID, args.TaskID, args.ExpectedRevision, reviewIn)
	if unlockGoal != nil {
		unlockGoal()
	}
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	s.syncTaskBudgetTracking(updated)
	if updated.Stage.Terminal() {
		s.syncCodingTaskToBoard(updated)
	}
	return s.enrichTaskDetail(ctx, updated, true), nil
}

func (s *Service) steerCommandGuard(commandID, taskID, instanceID, steerID string, requireSteerID bool) *uiprotocol.Problem {
	if prob := s.tasks.require(); prob != nil {
		return prob
	}
	if prob := guardInstance(s.instanceID, instanceID); prob != nil {
		return prob
	}
	if prob := validTaskCommand(commandID, taskID); prob != nil {
		return prob
	}
	if requireSteerID {
		if !taskSteerIDShape(steerID) {
			return taskInvalid("steer_id 必填且格式须为 st- 开头的 16 位十六进制标识。")
		}
	} else if steerID != "" && !taskSteerIDShape(steerID) {
		return taskInvalid("steer_id 不合法。")
	}
	return nil
}

// --- 任务详情中的只读状态投影 ---

func (t *taskService) verifierRefForTask(view taskruntime.TaskView) string {
	ws := t.workspaceForRoot(view.SourceRoot)
	if ws == nil {
		return ""
	}
	// 目标断言运行的 VerifierDigest 是绑定摘要；工作区归属必须按稳定的原登记摘要核对。
	registered := strings.TrimSpace(view.VerifierDigest)
	if run := currentTaskRun(view); run != nil && strings.TrimSpace(run.RegisteredVerifierDigest) != "" {
		registered = strings.TrimSpace(run.RegisteredVerifierDigest)
	}
	for _, ref := range t.boundVerifiers[ws.Ref] {
		v := t.verifiers[ref]
		if v == nil {
			continue
		}
		if candidate := verifierRegisteredDigest(v.Profile); candidate != "" && candidate == registered {
			return ref
		}
	}
	return ""
}

// projectTaskSteer 让客户端在同一任务详情里读到待生效与已生效差异、可用动作与保留证据。
func (s *Service) projectTaskSteer(view taskruntime.TaskView) *uiprotocol.TaskSteerStateOut {
	if s == nil || s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return nil
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil {
		return nil
	}
	out := &uiprotocol.TaskSteerStateOut{
		PriorityAction:   taskSteerPriorityAction(view.Stage),
		EffectiveProfile: s.tasks.steerRuntimeSummary(runmodel.RuntimeProfile{Ref: view.ProfileRef, Digest: view.ProfileDigest, Model: view.RuntimeModel, Network: view.RuntimeNetwork}),
		History:          []uiprotocol.TaskSteerRecordOut{},
	}
	if blocked := taskruntime.SteerStageBlockReason(view.Stage); blocked != "" {
		out.BlockedReason = steerBlockedMessage(view.Stage, blocked)
	}
	st := view.Steer
	pending := st != nil && st.Pending != nil
	out.CanSteer = out.BlockedReason == "" && !pending
	out.CanEdit = out.BlockedReason == "" && pending
	out.CanCancel = out.BlockedReason == "" && pending
	out.CanDispatch = out.BlockedReason == "" && pending && view.Stage == taskruntime.StagePaused && view.IsCodingSOP
	if st == nil && view.AcceptanceReview == nil {
		return out
	}
	if st != nil && st.Acceptance != nil {
		acc := steerAcceptanceOut(st.Acceptance.Status, st.Acceptance.Assertions, st.Acceptance.AssertionDigest, st.Acceptance.PendingSteerIDs)
		acc.UnverifiedItems = steerUnverifiedItemsToProtocol(st.Acceptance.PendingItems)
		acc.Review = s.projectSteerReview(view, ws)
		if len(acc.UnverifiedItems) == 0 && acc.Review != nil && len(acc.Review.UnverifiedItems) > 0 {
			acc.UnverifiedItems = acc.Review.UnverifiedItems
		}
		out.Acceptance = &acc
	} else if view.AcceptanceReview != nil {
		acc := steerAcceptanceOut(runmodel.SteerAcceptancePendingVerification, nil, "", nil)
		acc.Review = s.projectSteerReview(view, ws)
		if acc.Review != nil {
			acc.UnverifiedItems = acc.Review.UnverifiedItems
		}
		out.Acceptance = &acc
	}
	if st == nil {
		return out
	}
	if st.Pending != nil {
		rec := s.projectSteerRecord(view, *st.Pending, ws)
		out.Pending = &rec
	}
	for i := len(st.History) - 1; i >= 0; i-- {
		if st.History[i].Status == runmodel.SteerStatusApplied {
			rec := s.projectSteerRecord(view, st.History[i], ws)
			out.LastApplied = &rec
			break
		}
	}
	history := st.History
	if len(history) > uiprotocolMaxSteerHistoryOut {
		out.HistoryOmitted = len(history) - uiprotocolMaxSteerHistoryOut
		history = history[out.HistoryOmitted:]
	}
	for _, h := range history {
		out.History = append(out.History, s.projectSteerRecord(view, h, ws))
	}
	for _, ev := range st.PriorEvidence {
		if ev.IsCodingRetry() {
			continue
		}
		if len(out.PriorEvidence) >= uiprotocolMaxSteerHistoryOut {
			break
		}
		out.PriorEvidence = append(out.PriorEvidence, s.projectSteerEvidence(ev))
	}
	return out
}

const uiprotocolMaxSteerHistoryOut = 16

func steerBlockedMessage(stage taskruntime.Stage, blocked string) string {
	switch stage {
	case taskruntime.StageReconciling:
		return "停止尚未确认，只能核对原任务；核对完成前不能补充要求或调整模型。"
	case taskruntime.StageCancelRequested, taskruntime.StagePauseRequested:
		return "暂停或停止优先处理中，完成后再补充要求或调整模型。"
	case taskruntime.StagePendingReview:
		return "任务处于待人工复核阶段，请先补充断言复验、明确核准/驳回或取消后再调整。"
	default:
		return blocked
	}
}

func (s *Service) projectSteerRecord(view taskruntime.TaskView, r taskruntime.SteerRecordView, ws *TaskWorkspace) uiprotocol.TaskSteerRecordOut {
	out := uiprotocol.TaskSteerRecordOut{
		SteerID: r.ID, Status: string(r.Status), EditCount: r.EditCount,
		SourceRun: string(r.SourceRun), AppliedRun: string(r.AppliedRun),
		BaseRevision: r.BaseRevision, AppliedRevision: r.AppliedRevision,
		BaseGrantEpoch: r.BaseGrantEpoch, AppliedGrantEpoch: r.AppliedGrantEpoch,
		BaseGoalRevision: sanitizeUsageText(r.BaseGoalRevision, "", s.cfg.Workspace), AppliedGoalRevision: sanitizeUsageText(r.AppliedGoalRevision, "", s.cfg.Workspace),
		ApplyMode: string(r.ApplyMode), EffectiveTiming: r.EffectiveTiming, SafePoint: r.SafePoint, DispatchKind: string(r.DispatchKind),
		EffectiveApplyMode:      string(r.ApplyMode),
		RequiresReplan:          r.RequiresReplan,
		StagedForReplanDispatch: r.StagedForReplanDispatch,
		InvalidatedOldPlan:      r.InvalidatedOldPlan, InvalidatedOldApprovals: r.InvalidatedOldApprovals,
		PreservedCheckpointID: string(r.PreservedCheckpointID), Reason: sanitizeUsageText(r.Reason, "", s.cfg.Workspace),
		CreatedAt: stamp(r.CreatedAt), UpdatedAt: stamp(r.UpdatedAt),
	}
	if r.StagedForReplanDispatch {
		out.EffectiveApplyMode = string(runmodel.SteerApplyReplanDispatch)
	}
	if r.AppliedAt != nil {
		out.AppliedAt = stamp(*r.AppliedAt)
	}
	if r.ClosedAt != nil {
		out.ClosedAt = stamp(*r.ClosedAt)
	}
	before := s.tasks.steerRuntimeSummary(r.BeforeRuntime)
	out.Diff = uiprotocol.TaskSteerDiffOut{
		Goal: uiprotocol.TaskSteerGoalDiffOut{
			Changed: r.AfterGoal != r.BeforeGoal, BeforeGoal: r.BeforeGoal, Addition: r.Addition, AfterGoal: r.AfterGoal,
			BeforeBytes: len(r.BeforeGoal), AfterBytes: len(r.AfterGoal),
		},
		Profile:        uiprotocol.TaskSteerProfileDiffOut{Before: before, After: before},
		Acceptance:     steerAcceptanceOut(r.AcceptanceStatus, r.Assertions, r.AssertionDigest, nil),
		ScopeUnchanged: true, VerifierUnchanged: true, WorkspaceRef: ws.Ref,
		VerifierRef: s.tasks.verifierRefForTask(view), VerifierDigest: view.VerifierDigest,
		AllowedPaths: append([]string(nil), view.AllowedPaths...),
	}
	if r.TargetRuntime != nil {
		out.Diff.Profile.Changed = true
		out.Diff.Profile.After = s.tasks.steerRuntimeSummary(*r.TargetRuntime)
	}
	return out
}

func (s *Service) projectSteerEvidence(ev taskruntime.PriorRunEvidence) uiprotocol.TaskSteerEvidenceOut {
	out := uiprotocol.TaskSteerEvidenceOut{
		RecoveryContext: projectRecoveryContext(ev.RecoveryContext), DispatchStatus: string(ev.DispatchStatus),
		Run: string(ev.Run), Attempt: ev.Attempt, GrantEpoch: ev.GrantEpoch,
		ProfileRef: sanitizeUsageText(ev.ProfileRef, "", s.cfg.Workspace), Model: sanitizeUsageText(ev.Model, "", s.cfg.Workspace),
		GoalRevision: sanitizeUsageText(ev.GoalRevision, "", s.cfg.Workspace), PlanDigest: ev.PlanDigest, GrantID: sanitizeUsageText(ev.GrantID, "", s.cfg.Workspace),
		CodingSOPStatus: ev.CodingSOPStatus, SnapshotDigest: ev.SnapshotDigest, PatchDigest: ev.PatchDigest,
		ChangedPaths: append([]string(nil), ev.ChangedPaths...), ArchivedAt: stamp(ev.ArchivedAt), Reason: sanitizeUsageText(ev.Reason, "", s.cfg.Workspace),
	}
	if ev.Checkpoint != nil {
		out.CheckpointID = string(ev.Checkpoint.ID)
	}
	if ev.Candidate != nil {
		out.CandidateRef = "patch/" + string(ev.Candidate.ID)
	}
	if ev.Verification != nil {
		out.ReportRef = ev.Verification.Report
		out.Verdict = string(ev.Verification.Verdict)
	}
	return out
}

// --- 调整生效前实时复核登记/授权并同步目标板 ---

// applySteerHook 是 taskruntime 的 SteerApplyHook：在待生效调整实际交给后续 L2 执行前：
//  1. 实时复核工作区、验收器与目标（或当前）执行档位仍在当前后台登记且可用，绝不带入过期模型/权限；
//  2. 对编码任务复核套件授权；对绑定目标板的编码任务加锁核验目标仍活跃且无待答，把补充要求写入持久 Goal，
//     并按目标最新任务关联修订返回新的 GoalRevision（保持与 goalbook/syncCodingTaskToBoard 一致）。
func (s *Service) applySteerHook(ctx context.Context, ev taskruntime.SteerApplyContext) (taskruntime.SteerApplyResult, error) {
	view, err := s.tasks.cfg.Runtime.Get(ctx, ev.TaskID)
	if err != nil {
		return taskruntime.SteerApplyResult{}, err
	}
	if ws := s.tasks.workspaceForRoot(ev.SourceRoot); ws == nil {
		return taskruntime.SteerApplyResult{}, steerHookProblem(uiprotocol.CodeRegistrationChanged, "任务所属工程已不在当前后台授权登记中，调整未生效。")
	}
	if view.VerifierDigest != "" && s.tasks.verifierRefForTask(view) == "" {
		return taskruntime.SteerApplyResult{}, steerHookProblem(uiprotocol.CodeRegistrationChanged, "任务绑定的独立验收器已变更或注销，调整未生效。")
	}
	// 无论是否编码套件任务，调整生效前必须复核目标（或延续使用的）执行档位仍已登记且可用，防止重启后带入过期模型。
	effectiveProfile := ev.BeforeRuntime
	if ev.TargetRuntime != nil {
		effectiveProfile = *ev.TargetRuntime
	}
	regProfile := s.tasks.steerProfileByRuntime(effectiveProfile.Ref, effectiveProfile.Digest)
	if regProfile == nil {
		return taskruntime.SteerApplyResult{}, steerHookProblem(uiprotocol.CodeRegistrationChanged, "执行档位已注销或配置已变更，过期模型档位不得带入，调整未生效。")
	}
	if !regProfile.Available {
		return taskruntime.SteerApplyResult{}, steerHookProblem(uiprotocol.CodeInvalidState, "执行档位当前不可用："+firstOr(regProfile.UnavailableReason, "未说明原因"))
	}

	if !ev.IsCodingSOP {
		return taskruntime.SteerApplyResult{}, nil
	}
	if prob := s.verifyCodingSuiteAuthorized(ctx); prob != nil {
		return taskruntime.SteerApplyResult{}, &steerHookError{prob: prob}
	}
	codingGoalID := strings.TrimSpace(ev.CodingGoalID)
	if codingGoalID == "" && view.CodingSOP != nil {
		codingGoalID = strings.TrimSpace(view.CodingSOP.GoalID)
	}
	if codingGoalID == "" {
		return taskruntime.SteerApplyResult{}, nil
	}
	if prob := s.guardBoardWritable(); prob != nil {
		return taskruntime.SteerApplyResult{}, &steerHookError{prob: prob}
	}

	unlock := lockCodingGoal(s.boardWorkspaceID() + ":" + codingGoalID)
	defer unlock()

	st, prob := s.openBoardStore()
	if prob != nil {
		return taskruntime.SteerApplyResult{}, &steerHookError{prob: prob}
	}
	g, err := st.GetGoal(codingGoalID)
	if err != nil {
		return taskruntime.SteerApplyResult{}, &steerHookError{prob: boardProblem(err)}
	}
	if g.Status != goalbook.GoalActive {
		return taskruntime.SteerApplyResult{}, steerHookProblem(uiprotocol.CodeInvalidState, "目标状态已变更或已取消，补充要求未生效，请刷新目标板后重新确认。")
	}
	if g.PendingQuestion != nil {
		return taskruntime.SteerApplyResult{}, steerHookProblem(uiprotocol.CodeInvalidState, "目标存在待答复问题，补充要求未生效，请先答复。")
	}
	if !isCodingSuiteBound(g) {
		return taskruntime.SteerApplyResult{}, steerHookProblem(uiprotocol.CodeInvalidState, "目标已变更绑定套件，补充要求未生效。")
	}
	before, after := strings.TrimSpace(ev.BeforeGoal), strings.TrimSpace(ev.AfterGoal)
	cur := strings.TrimSpace(codingGoalText(g))
	switch {
	case after == cur:
		// 幂等或仅调整执行档位：目标正文已一致，无需重复修改 Objective。
	case cur != before:
		return taskruntime.SteerApplyResult{}, steerHookProblem(uiprotocol.CodeRevisionMismatch, "目标内容已被另行修订，与本次调整的基线不一致，补充要求未生效。")
	default:
		objective := after
		updated, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "steer-goal:" + ev.SteerID, ExpectedRevision: g.Revision},
			GoalID:      g.ID,
			Objective:   &objective,
			AppendNote:  "长任务补充要求（调整 " + ev.SteerID + "）",
			Author:      "teda-task-steer",
		})
		if err != nil {
			return taskruntime.SteerApplyResult{}, &steerHookError{prob: boardProblem(err)}
		}
		g = updated
	}
	agent := strings.TrimSpace(regProfile.Agent)
	// 若当前最新任务关联已指向同一任务、同一规格修订与同一 Agent，则直接复用该关联修订，保证异常重试幂等。
	if latest, ok := g.LatestTaskLink(codingSuiteID); ok && latest.TaskID == ev.TaskID && latest.SpecRevision == g.SpecRevision && (agent == "" || latest.Agent == agent) {
		return taskruntime.SteerApplyResult{GoalRevision: formatCodingGoalRevision(latest.GoalRevision, g.SpecRevision)}, nil
	}
	linked, _, err := st.LinkTask(goalbook.LinkTaskInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "steer-link:" + ev.SteerID, ExpectedRevision: g.Revision},
		GoalID:      g.ID, TaskID: ev.TaskID, Agent: agent,
	})
	if err != nil {
		return taskruntime.SteerApplyResult{}, &steerHookError{prob: boardProblem(err)}
	}
	linkRev := linked.Revision
	if latest, ok := linked.LatestTaskLink(codingSuiteID); ok && latest.TaskID == ev.TaskID {
		linkRev = latest.GoalRevision
	}
	return taskruntime.SteerApplyResult{GoalRevision: formatCodingGoalRevision(linkRev, linked.SpecRevision)}, nil
}

type steerHookError struct{ prob *uiprotocol.Problem }

func (e *steerHookError) Error() string {
	if e == nil || e.prob == nil {
		return "steer apply blocked"
	}
	return "taskruntime: " + e.prob.Message
}

func steerHookProblem(code, message string) error {
	return &steerHookError{prob: problem(code, message, false)}
}
