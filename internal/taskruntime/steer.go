package taskruntime

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

const (
	maxSteerHistory       = 64
	maxSteerPriorEvidence = 16
)

var (
	steerIDPattern = regexp.MustCompile(`^st-[0-9a-f]{16}$`)
	errSteerReplan = errors.New("taskruntime: confirmed steer requires replanning")
)

// SteerApplyContext 是应用已确认调整前交给宿主的上下文，用于实时复核目标板/授权/档位登记并同步目标修订。
type SteerApplyContext struct {
	TaskID         string
	SteerID        string
	GoalID         string
	CodingGoalID   string
	SourceRoot     string
	BeforeGoal     string
	Addition       string
	AfterGoal      string
	BeforeRuntime  runmodel.RuntimeProfile
	TargetRuntime  *runmodel.RuntimeProfile
	IsCodingSOP    bool
	RequiresReplan bool
}

// SteerApplyResult 是宿主在调整生效前返回的同步结果（如编码目标板的新 GoalRevision）。
type SteerApplyResult struct {
	GoalRevision string
}

// SteerApplyHook 在待生效调整实际生效前由 taskruntime 在锁外调用。
// 返回非 nil 错误时中止本次调整生效，不静默放行已取消、已撤权或配置失效的调整。
type SteerApplyHook func(ctx context.Context, ev SteerApplyContext) (SteerApplyResult, error)

// SteerConfirmInput 是确认长任务补充要求/调整执行档位的内核入参。
type SteerConfirmInput struct {
	SteerID       string
	ExpectedRun   runmodel.RunID
	Addition      string
	Assertions    []runmodel.AcceptanceAssertion
	TargetRuntime *runmodel.RuntimeProfile
	// TargetProfileRef 是可选的已登记档位引用。填写时命令摘要按引用绑定，
	// 使首次确认后即使档位被注销，同参数重试仍能取回原回执；未填写时仍按解析后的档位内容绑定。
	TargetProfileRef       string
	ApplyMode              runmodel.SteerApplyMode
	PreviewDigest          string
	ExpectedConfigRevision string
}

// SteerEditInput 是编辑待生效调整的内核入参。
type SteerEditInput struct {
	ExpectedRun            runmodel.RunID
	Addition               string
	Assertions             []runmodel.AcceptanceAssertion
	TargetRuntime          *runmodel.RuntimeProfile
	ApplyMode              runmodel.SteerApplyMode
	PreviewDigest          string
	ExpectedConfigRevision string
}

const priorEvidenceCodingRetry = "coding_retry"

// PriorRunEvidence 保存已结束运行的阶段交付与验收证据。
type PriorRunEvidence struct {
	Revision                 uint64    `json:"revision,omitempty"`
	Stage                    Stage     `json:"stage,omitempty"`
	StartedAt                time.Time `json:"started_at,omitzero"`
	ProfileDigest            string    `json:"profile_digest,omitempty"`
	VerifierDigest           string    `json:"verifier_digest,omitempty"`
	RegisteredVerifierDigest string    `json:"registered_verifier_digest,omitempty"`

	DispatchStatus  runmodel.DispatchStatus      `json:"dispatch_status,omitempty"`
	Run             runmodel.RunID               `json:"run"`
	Attempt         int                          `json:"attempt"`
	GrantEpoch      uint64                       `json:"grant_epoch"`
	ProfileRef      string                       `json:"profile_ref,omitempty"`
	Model           string                       `json:"model,omitempty"`
	GoalRevision    string                       `json:"goal_revision,omitempty"`
	PlanDigest      string                       `json:"plan_digest,omitempty"`
	GrantID         string                       `json:"grant_id,omitempty"`
	Candidate       *runmodel.Candidate          `json:"candidate,omitempty"`
	Checkpoint      *runmodel.Checkpoint         `json:"checkpoint,omitempty"`
	Verification    *runmodel.VerificationResult `json:"verification,omitempty"`
	ReviewSource    runmodel.VerificationSource  `json:"review_source,omitempty"`
	MachineVerdict  runmodel.Verdict             `json:"machine_verdict,omitempty"`
	CodingSOPStatus string                       `json:"coding_sop_status,omitempty"`
	SnapshotDigest  string                       `json:"snapshot_digest,omitempty"`
	PatchDigest     string                       `json:"patch_digest,omitempty"`
	ChangedPaths    []string                     `json:"changed_paths,omitempty"`
	RecoveryContext *RecoveryContext             `json:"recovery_context,omitempty"`
	ArchivedAt      time.Time                    `json:"archived_at"`
	Reason          string                       `json:"reason,omitempty"`
}

// IsCodingRetry identifies evidence retained for internal comparison after a retry.
func (e PriorRunEvidence) IsCodingRetry() bool {
	return e.Reason == priorEvidenceCodingRetry
}

// SteerRecordView 是单条待生效/历史调整记录的只读投影。
type SteerRecordView struct {
	ID                      string                         `json:"id"`
	Status                  runmodel.SteerStatus           `json:"status"`
	EditCount               int                            `json:"edit_count,omitempty"`
	SourceRun               runmodel.RunID                 `json:"source_run,omitempty"`
	AppliedRun              runmodel.RunID                 `json:"applied_run,omitempty"`
	BaseRevision            uint64                         `json:"base_revision"`
	AppliedRevision         uint64                         `json:"applied_revision,omitempty"`
	BaseGrantEpoch          uint64                         `json:"base_grant_epoch"`
	AppliedGrantEpoch       uint64                         `json:"applied_grant_epoch,omitempty"`
	BaseGoalRevision        string                         `json:"base_goal_revision,omitempty"`
	AppliedGoalRevision     string                         `json:"applied_goal_revision,omitempty"`
	ApplyMode               runmodel.SteerApplyMode        `json:"apply_mode"`
	EffectiveTiming         string                         `json:"effective_timing"`
	SafePoint               string                         `json:"safe_point"`
	DispatchKind            runmodel.SteerDispatchKind     `json:"dispatch_kind"`
	RequiresReplan          bool                           `json:"requires_replan,omitempty"`
	StagedForReplanDispatch bool                           `json:"staged_for_replan_dispatch,omitempty"`
	InvalidatedOldPlan      bool                           `json:"invalidated_old_plan,omitempty"`
	InvalidatedOldApprovals bool                           `json:"invalidated_old_approvals,omitempty"`
	PreservedCheckpointID   runmodel.ArtifactID            `json:"preserved_checkpoint_id,omitempty"`
	BeforeGoal              string                         `json:"before_goal"`
	Addition                string                         `json:"addition,omitempty"`
	AfterGoal               string                         `json:"after_goal"`
	AcceptanceStatus        runmodel.SteerAcceptanceStatus `json:"acceptance_status,omitempty"`
	Assertions              []runmodel.AcceptanceAssertion `json:"assertions,omitempty"`
	AssertionDigest         string                         `json:"assertion_digest,omitempty"`
	BeforeRuntime           runmodel.RuntimeProfile        `json:"before_runtime"`
	TargetRuntime           *runmodel.RuntimeProfile       `json:"target_runtime,omitempty"`
	Reason                  string                         `json:"reason,omitempty"`
	CreatedAt               time.Time                      `json:"created_at"`
	UpdatedAt               time.Time                      `json:"updated_at"`
	AppliedAt               *time.Time                     `json:"applied_at,omitempty"`
	ClosedAt                *time.Time                     `json:"closed_at,omitempty"`
}

// SteerView 是任务级待生效调整、历史记录与保留证据的只读投影。
type SteerView struct {
	Pending       *SteerRecordView              `json:"pending,omitempty"`
	History       []SteerRecordView             `json:"history,omitempty"`
	PriorEvidence []PriorRunEvidence            `json:"prior_evidence,omitempty"`
	Acceptance    *runmodel.SteerAcceptanceSpec `json:"acceptance,omitempty"`
}

type steerState struct {
	Pending       *steerRecord       `json:"pending,omitempty"`
	History       []steerRecord      `json:"history,omitempty"`
	PriorEvidence []PriorRunEvidence `json:"prior_evidence,omitempty"`
}

type steerRecord struct {
	ID                      string                         `json:"id"`
	Status                  runmodel.SteerStatus           `json:"status"`
	EditCount               int                            `json:"edit_count,omitempty"`
	SourceRun               runmodel.RunID                 `json:"source_run,omitempty"`
	AppliedRun              runmodel.RunID                 `json:"applied_run,omitempty"`
	BaseRevision            uint64                         `json:"base_revision"`
	AppliedRevision         uint64                         `json:"applied_revision,omitempty"`
	BaseGrantEpoch          uint64                         `json:"base_grant_epoch"`
	AppliedGrantEpoch       uint64                         `json:"applied_grant_epoch,omitempty"`
	BaseGoalRevision        string                         `json:"base_goal_revision,omitempty"`
	AppliedGoalRevision     string                         `json:"applied_goal_revision,omitempty"`
	ApplyMode               runmodel.SteerApplyMode        `json:"apply_mode"`
	EffectiveTiming         string                         `json:"effective_timing"`
	SafePoint               string                         `json:"safe_point"`
	DispatchKind            runmodel.SteerDispatchKind     `json:"dispatch_kind"`
	RequiresReplan          bool                           `json:"requires_replan,omitempty"`
	StagedForReplanDispatch bool                           `json:"staged_for_replan_dispatch,omitempty"`
	InvalidatedOldPlan      bool                           `json:"invalidated_old_plan,omitempty"`
	InvalidatedOldApprovals bool                           `json:"invalidated_old_approvals,omitempty"`
	PreservedCheckpointID   runmodel.ArtifactID            `json:"preserved_checkpoint_id,omitempty"`
	BeforeGoal              string                         `json:"before_goal"`
	Addition                string                         `json:"addition,omitempty"`
	AfterGoal               string                         `json:"after_goal"`
	AcceptanceStatus        runmodel.SteerAcceptanceStatus `json:"acceptance_status,omitempty"`
	Assertions              []runmodel.AcceptanceAssertion `json:"assertions,omitempty"`
	AssertionDigest         string                         `json:"assertion_digest,omitempty"`
	BeforeRuntime           runmodel.RuntimeProfile        `json:"before_runtime"`
	TargetRuntime           *runmodel.RuntimeProfile       `json:"target_runtime,omitempty"`
	Reason                  string                         `json:"reason,omitempty"`
	CreatedAt               time.Time                      `json:"created_at"`
	UpdatedAt               time.Time                      `json:"updated_at"`
	AppliedAt               *time.Time                     `json:"applied_at,omitempty"`
	ClosedAt                *time.Time                     `json:"closed_at,omitempty"`
}

// SetSteerApplyHook 注册或注销调整实际生效前的宿主回调（在锁外执行）。
func (rt *Runtime) SetSteerApplyHook(fn SteerApplyHook) {
	rt.steerHookMu.Lock()
	rt.onSteerApply = fn
	rt.steerHookMu.Unlock()
}

func (rt *Runtime) invokeSteerApplyHook(ctx context.Context, ev SteerApplyContext) (SteerApplyResult, error) {
	rt.steerHookMu.RLock()
	fn := rt.onSteerApply
	rt.steerHookMu.RUnlock()
	if fn == nil {
		return SteerApplyResult{}, nil
	}
	return fn(ctx, ev)
}

func cloneRuntimeProfile(p runmodel.RuntimeProfile) runmodel.RuntimeProfile {
	cp := p
	cp.Argv = slices.Clone(p.Argv)
	cp.CredentialEnvNames = slices.Clone(p.CredentialEnvNames)
	return cp
}

// cloneVerifierProfile 深拷贝验收档位的切片与目标断言（含 JSONPath、Value），供运行副本与持久化边界使用。
func cloneVerifierProfile(p runmodel.VerifierProfile) runmodel.VerifierProfile {
	cp := p
	cp.Argv = slices.Clone(p.Argv)
	cp.AllowedPaths = slices.Clone(p.AllowedPaths)
	if len(p.Checks) > 0 {
		checks := make([]runmodel.VerifierCheck, len(p.Checks))
		for i, c := range p.Checks {
			checks[i] = runmodel.VerifierCheck{Name: c.Name, Args: slices.Clone(c.Args)}
		}
		cp.Checks = checks
	}
	cp.GoalAssertions = runmodel.CloneGoalAssertions(p.GoalAssertions)
	return cp
}

func cloneRuntimeProfilePtr(p *runmodel.RuntimeProfile) *runmodel.RuntimeProfile {
	if p == nil {
		return nil
	}
	cp := cloneRuntimeProfile(*p)
	return &cp
}

func sameRuntimeProfile(a, b runmodel.RuntimeProfile) bool {
	return a.Ref == b.Ref &&
		a.Digest == b.Digest &&
		a.Image == b.Image &&
		a.Model == b.Model &&
		a.Network == b.Network &&
		slices.Equal(a.Argv, b.Argv) &&
		slices.Equal(a.CredentialEnvNames, b.CredentialEnvNames)
}

func validateTargetRuntimeForTask(t *taskRecord, target *runmodel.RuntimeProfile) (*runmodel.RuntimeProfile, error) {
	if target == nil {
		return nil, nil
	}
	if strings.TrimSpace(target.Ref) == "" || strings.TrimSpace(target.Digest) == "" ||
		strings.TrimSpace(target.Image) == "" || len(target.Argv) == 0 {
		return nil, fmt.Errorf("%w: target runtime profile must specify registered ref, digest, image and argv", ErrInvalid)
	}
	for _, name := range target.CredentialEnvNames {
		if name == "" || strings.ContainsAny(name, "= \t\r\n") {
			return nil, fmt.Errorf("%w: invalid credential env name %q", ErrInvalid, name)
		}
	}
	cur := t.Spec.Runtime
	if sameRuntimeProfile(cur, *target) {
		return nil, nil
	}
	// 不允许运行中静默扩大无网络边界。
	if !cur.Network && target.Network {
		return nil, fmt.Errorf("%w: target runtime enables network where current task has network disabled", ErrInvalid)
	}
	// 当验收器未固定独立镜像时，切换不同镜像的档位会改变验收环境，必须拒绝。
	if strings.TrimSpace(t.Spec.Verification.Image) == "" && target.Image != cur.Image {
		return nil, fmt.Errorf("%w: target runtime image differs from current image while verifier shares runtime image", ErrInvalid)
	}
	return cloneRuntimeProfilePtr(target), nil
}

const steerPendingVerificationReason = "补充要求暂缺可机器核验断言，旧验收通过不代表全目标已核验，需补验或显式用户复核"

// enforceSteerAcceptancePending 是任务运行时的防误报兜底：
// 当已生效的补充要求处于 pending_verification 时，即使底层验收器返回 verified，也绝不放行全目标通过。
func enforceSteerAcceptancePending(spec runmodel.RunSpec, res runmodel.VerificationResult) runmodel.VerificationResult {
	sa := spec.Spec.SteerAcceptance
	if sa == nil {
		return res
	}
	if res.Verdict == runmodel.VerdictVerified && (sa.Status == runmodel.SteerAcceptancePendingVerification || len(sa.PendingSteerIDs) > 0) {
		res.Verdict = runmodel.VerdictInconclusive
		res.Reason = steerPendingVerificationReason
	}
	return res
}

func normalizeSteerAcceptance(add string, assertions []runmodel.AcceptanceAssertion) (runmodel.SteerAcceptanceStatus, []runmodel.AcceptanceAssertion, string, error) {
	if add == "" {
		if len(assertions) > 0 {
			return "", nil, "", fmt.Errorf("%w: assertions require non-empty goal addition", ErrInvalid)
		}
		return runmodel.SteerAcceptanceNotRequired, nil, "", nil
	}
	norm, digest, err := runmodel.NormalizeAcceptanceAssertions(assertions)
	if err != nil {
		return "", nil, "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if len(norm) == 0 {
		return runmodel.SteerAcceptancePendingVerification, nil, "", nil
	}
	return runmodel.SteerAcceptanceBound, norm, digest, nil
}

// mergeSteerAcceptance 将本次生效的调整记录合并到任务级的补充验收配置中。
// 仅切换模型/档位（Addition 为空）时保持原有配置不变，不误伤。
func mergeSteerAcceptance(
	existing *runmodel.SteerAcceptanceSpec,
	rec steerRecord,
	goalRev string,
	appliedRun runmodel.RunID,
	appliedRev uint64,
	appliedAt time.Time,
) *runmodel.SteerAcceptanceSpec {
	if strings.TrimSpace(rec.Addition) == "" {
		return existing.Clone()
	}
	out := existing.Clone()
	if out == nil {
		out = &runmodel.SteerAcceptanceSpec{}
	}
	out.SteerID = rec.ID
	if goalRev != "" {
		out.GoalRevision = goalRev
	}
	if len(rec.Assertions) > 0 {
		combined := append(runmodel.CloneAcceptanceAssertions(out.Assertions), runmodel.CloneAcceptanceAssertions(rec.Assertions)...)
		if norm, digest, err := runmodel.NormalizeAcceptanceAssertions(combined); err == nil {
			out.Assertions = norm
			out.AssertionDigest = digest
		}
	} else {
		if !slices.Contains(out.PendingSteerIDs, rec.ID) {
			out.PendingSteerIDs = append(out.PendingSteerIDs, rec.ID)
		}
		item := runmodel.SteerUnverifiedItem{
			SteerID:      rec.ID,
			Addition:     rec.Addition,
			GoalRevision: goalRev,
			AppliedRun:   appliedRun,
			AppliedRev:   appliedRev,
			AppliedAt:    appliedAt,
		}
		replaced := false
		for i := range out.PendingItems {
			if out.PendingItems[i].SteerID == rec.ID {
				out.PendingItems[i] = item
				replaced = true
				break
			}
		}
		if !replaced {
			out.PendingItems = append(out.PendingItems, item)
		}
	}
	switch {
	case len(out.PendingSteerIDs) > 0:
		out.Status = runmodel.SteerAcceptancePendingVerification
	case len(out.Assertions) > 0:
		out.Status = runmodel.SteerAcceptanceBound
	default:
		out.Status = runmodel.SteerAcceptanceNotRequired
	}
	return out
}

func (rt *Runtime) normalizeSteerChanges(t *taskRecord, addition string, targetRuntime *runmodel.RuntimeProfile) (string, string, *runmodel.RuntimeProfile, error) {
	add := strings.TrimSpace(addition)
	if strings.IndexByte(add, 0) >= 0 {
		return "", "", nil, fmt.Errorf("%w: addition contains NUL byte", ErrInvalid)
	}
	afterGoal := t.Spec.Goal
	if add != "" {
		afterGoal = t.Spec.Goal + "\n" + add
		if len(afterGoal) > rt.cfg.MaxGoalBytes {
			return "", "", nil, fmt.Errorf("%w: goal exceeds %d bytes", ErrLimit, rt.cfg.MaxGoalBytes)
		}
	}
	normTarget, err := validateTargetRuntimeForTask(t, targetRuntime)
	if err != nil {
		return "", "", nil, err
	}
	if add == "" && normTarget == nil {
		return "", "", nil, fmt.Errorf("%w: steer must change goal or runtime profile", ErrInvalid)
	}
	return add, afterGoal, normTarget, nil
}

func isCodingSOPTask(t *taskRecord) bool {
	return t != nil && t.Spec.CodingSOP != nil && t.Spec.CodingSOP.Enabled
}

func currentRunIDOf(t *taskRecord) runmodel.RunID {
	if t.Active != nil {
		return t.Active.Spec.Run
	}
	if t.LastRun != nil {
		return t.LastRun.Spec.Run
	}
	return ""
}

func codingGoalIDOf(t *taskRecord) string {
	if isCodingSOPTask(t) && strings.TrimSpace(t.Spec.CodingSOP.GoalID) != "" {
		return strings.TrimSpace(t.Spec.CodingSOP.GoalID)
	}
	if t != nil && t.CodingSOP != nil && strings.TrimSpace(t.CodingSOP.GoalID) != "" {
		return strings.TrimSpace(t.CodingSOP.GoalID)
	}
	return ""
}

func codingGoalRevOf(t *taskRecord) string {
	if t.CodingSOP != nil && strings.TrimSpace(t.CodingSOP.GoalRevision) != "" {
		return strings.TrimSpace(t.CodingSOP.GoalRevision)
	}
	if t.Spec.CodingSOP != nil {
		return strings.TrimSpace(t.Spec.CodingSOP.GoalRevision)
	}
	return ""
}

func computeSteerPlanMeta(t *taskRecord, mode runmodel.SteerApplyMode) (requiresReplan bool, effectiveTiming, safePoint string, dispatchKind runmodel.SteerDispatchKind) {
	requiresReplan = isCodingSOPTask(t)
	if t.Stage == StagePaused {
		if requiresReplan {
			dispatchKind = runmodel.SteerDispatchReplanNewRun
			if mode == runmodel.SteerApplyReplanDispatch {
				return true, "immediate", "paused_replan_dispatch", dispatchKind
			}
			return true, "next_safe_point", "paused_pending_replan", dispatchKind
		}
		return false, "on_resume", "paused_resume_checkpoint", runmodel.SteerDispatchContinueFromCheckpoint
	}
	if requiresReplan {
		return true, "next_safe_point", "next_dag_safe_point", runmodel.SteerDispatchReplanNewRun
	}
	if t.Stage == StageStarting {
		return false, "next_safe_point", "before_execute", runmodel.SteerDispatchSafePointHandoff
	}
	return false, "next_safe_point", "after_execute_safe_point", runmodel.SteerDispatchSafePointHandoff
}

// steerEffectiveApplyMode 返回本次调整真正生效时使用的模式。
// 暂停中的编码套件任务没有运行中的 DAG 安全点：safe_point 确认只会暂存待生效记录，
// 必须随后以 replan_dispatch 重规划派发为新运行，绝不能当作检查点恢复。
func steerEffectiveApplyMode(t *taskRecord, mode runmodel.SteerApplyMode) runmodel.SteerApplyMode {
	if t != nil && t.Stage == StagePaused && isCodingSOPTask(t) && mode == runmodel.SteerApplySafePoint {
		return runmodel.SteerApplyReplanDispatch
	}
	return mode
}

// steerStagedForReplanDispatch 报告本次确认是否只暂存、必须显式 replan_dispatch 派发。
func steerStagedForReplanDispatch(t *taskRecord, mode runmodel.SteerApplyMode) bool {
	return steerEffectiveApplyMode(t, mode) != mode
}

// steerNextActions 给出暂存型重规划调整的后续动作，避免客户端把“已确认”误当成“已生效”。
func steerNextActions(staged bool) []string {
	if !staged {
		return nil
	}
	return []string{"replan_dispatch", "edit", "cancel"}
}

// hasPendingBlockingBudgetAlert 报告任务当前是否存在仍待用户决定的阻塞预算提醒。
// 与 hasActiveBlockingBudgetAlert 不同：本判定不要求活跃运行，暂停后残留的待核对提醒同样不得被绕过。
func hasPendingBlockingBudgetAlert(t *taskRecord) bool {
	if t == nil || t.Budget == nil || t.Budget.Pending == nil {
		return false
	}
	p := t.Budget.Pending
	return p.Blocking && p.Status == BudgetAlertPending
}

func checkSteerStageAllowed(t *taskRecord) error {
	switch t.Stage {
	case StageReconciling:
		return fmt.Errorf("%w: task is reconciling unconfirmed stop; reconcile before steering", ErrStopUnconfirmed)
	case StageCancelRequested, StagePauseRequested:
		return fmt.Errorf("%w: task has higher-priority %s in progress", ErrStage, t.Stage)
	case StageStarting, StageRunning, StageFreezing, StageVerifying, StagePaused:
		return nil
	default:
		return fmt.Errorf("%w: steer requires running or paused task, got %s", ErrStage, t.Stage)
	}
}

func hasOpenCodingApproval(t *taskRecord) bool {
	if t == nil || t.Active == nil {
		return false
	}
	for i := range t.Pending {
		p := &t.Pending[i]
		if p.Decision == nil && p.Reason == "" &&
			p.Request.Run == t.Active.Spec.Run &&
			strings.HasPrefix(string(p.Request.Command), "codingsop-approve-") {
			return true
		}
	}
	return false
}

func (rt *Runtime) closePendingSteer(t *taskRecord, status runmodel.SteerStatus, reason string, now time.Time) {
	if t == nil || t.Steer == nil || t.Steer.Pending == nil {
		return
	}
	rec := *t.Steer.Pending
	rec.Status = status
	rec.Reason = truncate(reason, 512)
	rec.UpdatedAt = now
	ts := now
	rec.ClosedAt = &ts
	t.Steer.Pending = nil
	t.Steer.History = appendSteerHistory(t.Steer.History, rec)
}

func appendSteerHistory(hist []steerRecord, rec steerRecord) []steerRecord {
	hist = append(hist, rec)
	if len(hist) > maxSteerHistory {
		hist = append([]steerRecord(nil), hist[len(hist)-maxSteerHistory:]...)
	}
	return hist
}

func appendPriorEvidence(list []PriorRunEvidence, ev PriorRunEvidence) []PriorRunEvidence {
	list = append(list, ev)
	if len(list) > maxSteerPriorEvidence {
		list = append([]PriorRunEvidence(nil), list[len(list)-maxSteerPriorEvidence:]...)
	}
	return list
}

func archiveRunEvidence(t *taskRecord, r *runRecord, ckpt *runmodel.Checkpoint, cand *runmodel.Candidate, ver *runmodel.VerificationResult, sop *CodingSOPSummary, now time.Time, reason string) {
	if t == nil || r == nil {
		return
	}
	if ckpt == nil && cand == nil && ver == nil && sop == nil && r.Recovery == nil && !isCodingSOPTask(t) {
		return
	}
	if t.Steer == nil {
		t.Steer = &steerState{}
	}
	ev := PriorRunEvidence{
		Run:             r.Spec.Run,
		DispatchStatus:  r.DispatchStatus,
		Attempt:         r.Spec.Attempt,
		GrantEpoch:      r.Spec.GrantEpoch,
		ProfileRef:      r.Spec.Spec.Runtime.Ref,
		Model:           r.Spec.Spec.Runtime.Model,
		ArchivedAt:      now,
		Reason:          truncate(reason, 256),
		RecoveryContext: cloneRecovery(r.Recovery),
	}
	if ev.IsCodingRetry() {
		run := runView(r)
		ev.Revision, ev.Stage, ev.StartedAt = t.Revision, t.Stage, run.StartedAt
		ev.ProfileDigest, ev.VerifierDigest, ev.RegisteredVerifierDigest = run.ProfileDigest, run.VerifierDigest, run.RegisteredVerifierDigest
	}
	if ckpt != nil {
		c := *ckpt
		ev.Checkpoint = &c
	}
	if cand != nil {
		c := *cand
		ev.Candidate = &c
		ev.PatchDigest = c.PatchDigest
	}
	if ver != nil {
		v := *ver
		ev.Verification = &v
	}
	if sop != nil {
		ev.GoalRevision = sop.GoalRevision
		ev.PlanDigest = sop.PlanDigest
		ev.GrantID = sop.GrantID
		ev.CodingSOPStatus = string(sop.Status)
		ev.SnapshotDigest = sop.SnapshotDigest
		if sop.PatchDigest != "" {
			ev.PatchDigest = sop.PatchDigest
		}
		ev.ChangedPaths = slices.Clone(sop.ChangedPaths)
	}
	// The final task verdict can have been updated by a human decision.
	// Keep its source and the preceding machine verdict with this frozen run.
	if review := t.AcceptanceReview; ev.IsCodingRetry() && review != nil && cand != nil && ver != nil &&
		review.DecidedAt != nil && review.MachinePassed && runmodel.ValidateSteerAcceptanceReview(review) == nil &&
		review.TaskID == cand.Task && cand.Task == runmodel.TaskID(t.ID) && review.Run == ev.Run && cand.Run == ev.Run &&
		review.GrantEpoch == ev.GrantEpoch && review.GoalRevision == ev.GoalRevision &&
		review.CandidateID == cand.ID && review.PatchDigest == ev.PatchDigest && review.SnapshotDigest == ev.SnapshotDigest &&
		review.BaselineDigest == cand.BaselineDigest && review.TreeDigest == cand.TreeDigest &&
		ver.BelongsTo(*cand) && review.VerifierDigest == ver.VerifierDigest {
		switch {
		case review.Source == runmodel.VerificationSourceHumanApproved && review.Status == runmodel.SteerReviewApproved && review.Decision == "approved":
			ev.ReviewSource, ev.MachineVerdict = review.Source, review.MachineVerdict
		case review.Source == runmodel.VerificationSourceHumanRejected && review.Status == runmodel.SteerReviewRejected && review.Decision == "rejected":
			ev.ReviewSource, ev.MachineVerdict = review.Source, review.MachineVerdict
		}
	}
	t.Steer.PriorEvidence = appendPriorEvidence(t.Steer.PriorEvidence, ev)
}

// steerTargetDigestPart 返回命令摘要中的档位绑定部分：优先按已登记 profile_ref 绑定，
// 这样档位注销后同引用重试仍能复算同一摘要；未提供引用时退回解析后的档位内容。
func steerTargetDigestPart(ref string, target *runmodel.RuntimeProfile) any {
	ref = strings.TrimSpace(ref)
	if ref != "" {
		return "profile_ref:" + ref
	}
	return target
}

func steerConfirmArgs(taskID string, expectedRevision uint64, in SteerConfirmInput, mode runmodel.SteerApplyMode) []any {
	return []any{taskID, expectedRevision, in.SteerID, in.ExpectedRun, strings.TrimSpace(in.Addition), in.Assertions, steerTargetDigestPart(in.TargetProfileRef, in.TargetRuntime), mode, strings.TrimSpace(in.PreviewDigest), strings.TrimSpace(in.ExpectedConfigRevision)}
}

func steerEditArgs(taskID, steerID string, expectedRevision uint64, in SteerEditInput, mode runmodel.SteerApplyMode) []any {
	return []any{taskID, steerID, expectedRevision, in.ExpectedRun, strings.TrimSpace(in.Addition), in.Assertions, in.TargetRuntime, mode, strings.TrimSpace(in.PreviewDigest), strings.TrimSpace(in.ExpectedConfigRevision)}
}

func steerCancelArgs(taskID, steerID string, expectedRevision uint64, expectedRun runmodel.RunID) []any {
	return []any{taskID, steerID, expectedRevision, expectedRun}
}

// ReplaySteerConfirm 只读核对同一 commandID 是否已有确认调整回执：同参数返回原任务视图（replayed=true），
// 同 commandID 不同参数返回 ErrConflict，未登记返回 replayed=false。
func (rt *Runtime) ReplaySteerConfirm(ctx context.Context, commandID, taskID string, expectedRevision uint64, in SteerConfirmInput) (TaskView, bool, error) {
	mode := in.ApplyMode
	if mode == "" {
		mode = runmodel.SteerApplySafePoint
	}
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, false, err
	}
	digest := argsDigest(append([]any{"steer_confirm"}, steerConfirmArgs(taskID, expectedRevision, in, mode)...)...)
	return rt.checkCommandReplay(ctx, commandID, digest)
}

// ReplaySteerEdit 只读核对同一 commandID 是否已有编辑待生效调整回执。
func (rt *Runtime) ReplaySteerEdit(ctx context.Context, commandID, taskID, steerID string, expectedRevision uint64, in SteerEditInput) (TaskView, bool, error) {
	mode := in.ApplyMode
	if mode == "" {
		mode = runmodel.SteerApplySafePoint
	}
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, false, err
	}
	digest := argsDigest(append([]any{"steer_edit"}, steerEditArgs(taskID, steerID, expectedRevision, in, mode)...)...)
	return rt.checkCommandReplay(ctx, commandID, digest)
}

// ReplaySteerCancel 只读核对同一 commandID 是否已有取消待生效调整回执。
func (rt *Runtime) ReplaySteerCancel(ctx context.Context, commandID, taskID, steerID string, expectedRevision uint64, expectedRun runmodel.RunID) (TaskView, bool, error) {
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, false, err
	}
	digest := argsDigest(append([]any{"steer_cancel"}, steerCancelArgs(taskID, steerID, expectedRevision, expectedRun)...)...)
	return rt.checkCommandReplay(ctx, commandID, digest)
}

// CheckSteerTargetProfile 只读校验目标执行档位是否与任务当前安全与验收边界兼容，不与任务阶段或待生效调整混同。
// 返回 changed=true 表示目标档位相对当前档位有变化。
func (rt *Runtime) CheckSteerTargetProfile(taskID string, target runmodel.RuntimeProfile) (bool, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		return false, ErrNotFound
	}
	norm, err := validateTargetRuntimeForTask(t, &target)
	if err != nil {
		return false, err
	}
	return norm != nil, nil
}

// ConfirmSteer 幂等确认并持久化补充要求和/或允许模型档位调整。
//   - 运行中或普通暂停任务：落盘待生效调整（pending），单任务同时仅允许一条待生效调整；
//     若编码任务正等待旧计划审批，则立即撤销旧审批并唤醒安全点重规划。
//   - 暂停中的编码任务且 ApplyMode == SteerApplyReplanDispatch：保留旧检查点与交付证据，
//     令旧计划与旧审批失效，作为全新 run 重派发（绝不标记为检查点恢复）。
func (rt *Runtime) ConfirmSteer(ctx context.Context, commandID, taskID string, expectedRevision uint64, in SteerConfirmInput) (TaskView, error) {
	mode := in.ApplyMode
	if mode == "" {
		mode = runmodel.SteerApplySafePoint
	}
	if !mode.Known() {
		return TaskView{}, fmt.Errorf("%w: unknown steer apply_mode %q", ErrInvalid, mode)
	}
	if in.SteerID != "" && !steerIDPattern.MatchString(in.SteerID) {
		return TaskView{}, fmt.Errorf("%w: invalid steer_id %q", ErrInvalid, in.SteerID)
	}
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, err
	}

	// 检查幂等重放，避免对已执行的 replan_dispatch 再次触发宿主 hook。
	cmdArgs := steerConfirmArgs(taskID, expectedRevision, in, mode)
	digest := argsDigest(append([]any{"steer_confirm"}, cmdArgs...)...)
	if view, replayed, err := rt.checkCommandReplay(ctx, commandID, digest); err != nil || replayed {
		return view, err
	}

	if mode == runmodel.SteerApplyReplanDispatch {
		return rt.confirmSteerReplanDispatch(ctx, commandID, taskID, expectedRevision, in, cmdArgs)
	}
	if in.SteerID != "" {
		return TaskView{}, fmt.Errorf("%w: steer_id is only accepted with replan_dispatch; use EditSteer to edit a pending steer", ErrInvalid)
	}

	view, _, err := rt.execute(ctx, commandID, "steer_confirm", cmdArgs, func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if err := checkSteerStageAllowed(t); err != nil {
			return "", err
		}
		if in.ExpectedRun != "" && currentRunIDOf(t) != in.ExpectedRun {
			return "", fmt.Errorf("%w: expected run %s, current %s", ErrRevision, in.ExpectedRun, currentRunIDOf(t))
		}
		if t.Steer != nil && t.Steer.Pending != nil {
			return "", fmt.Errorf("%w: task already has pending steer %s; edit or cancel it first", ErrConflict, t.Steer.Pending.ID)
		}
		add, afterGoal, normTarget, err := rt.normalizeSteerChanges(t, in.Addition, in.TargetRuntime)
		if err != nil {
			return "", err
		}
		accStatus, normAssertions, accDigest, err := normalizeSteerAcceptance(add, in.Assertions)
		if err != nil {
			return "", err
		}
		steerID, err := newID("st")
		if err != nil {
			return "", err
		}
		now := rt.now()
		reqReplan, timing, safePoint, dispatchKind := computeSteerPlanMeta(t, mode)
		rec := &steerRecord{
			ID:               steerID,
			Status:           runmodel.SteerStatusPending,
			SourceRun:        currentRunIDOf(t),
			BaseRevision:     t.Revision,
			BaseGrantEpoch:   t.GrantEpoch,
			BaseGoalRevision: codingGoalRevOf(t),
			ApplyMode:        mode,
			EffectiveTiming:  timing,
			SafePoint:        safePoint,
			DispatchKind:     dispatchKind,
			RequiresReplan:   reqReplan,
			// 暂停中的编码任务没有可到达的 DAG 安全点：safe_point 确认只暂存，必须显式 replan_dispatch。
			StagedForReplanDispatch: steerStagedForReplanDispatch(t, mode),
			BeforeGoal:              t.Spec.Goal,
			Addition:                add,
			AfterGoal:               afterGoal,
			AcceptanceStatus:        accStatus,
			Assertions:              normAssertions,
			AssertionDigest:         accDigest,
			BeforeRuntime:           cloneRuntimeProfile(t.Spec.Runtime),
			TargetRuntime:           normTarget,
			CreatedAt:               now,
			UpdatedAt:               now,
		}
		if t.Steer == nil {
			t.Steer = &steerState{}
		}
		t.Steer.Pending = rec
		t.Revision++
		t.UpdatedAt = now

		// 若编码套件任务正停在旧计划审批节点，立即使旧审批失效并唤醒安全点重规划，绝不放行过期审批。
		if reqReplan && hasOpenCodingApproval(t) {
			oldEpoch := t.Active.Spec.GrantEpoch
			t.GrantEpoch++
			rt.resolvePending(t, t.Active.Spec.Run, oldEpoch, "invalidated by confirmed steer; replanning required")
		}
		return taskID, rt.appendEvent(st, t, currentRunIDOf(t), t.GrantEpoch, EventSteerStaged, fmt.Sprintf("steer %s confirmed (timing=%s safe_point=%s replan=%t)", steerID, timing, safePoint, reqReplan))
	})
	return view, err
}

func (rt *Runtime) confirmSteerReplanDispatch(
	ctx context.Context,
	commandID, taskID string,
	expectedRevision uint64,
	in SteerConfirmInput,
	cmdArgs []any,
) (TaskView, error) {
	if !rt.steerApplyMu.TryLock() {
		return TaskView{}, fmt.Errorf("%w: steer is being applied at a safe point", ErrConflict)
	}
	defer rt.steerApplyMu.Unlock()
	// 锁外预先快照并校验，准备调用宿主 SteerApplyHook（更新目标板、复核授权与档位）。
	var (
		hookCtx    SteerApplyContext
		hasPending bool
	)
	rt.mu.Lock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		rt.mu.Unlock()
		return TaskView{}, ErrNotFound
	}
	if t.Revision != expectedRevision {
		have := t.Revision
		rt.mu.Unlock()
		return TaskView{}, fmt.Errorf("%w: have %d", ErrRevision, have)
	}
	if err := rt.checkProtectedProjectDispatch(t.Spec); err != nil {
		rt.mu.Unlock()
		return TaskView{}, err
	}
	if err := checkSteerStageAllowed(t); err != nil {
		rt.mu.Unlock()
		return TaskView{}, err
	}
	if err := checkPreviousDispatch(t); err != nil {
		rt.mu.Unlock()
		return TaskView{}, err
	}
	if t.Stage != StagePaused {
		stage := t.Stage
		rt.mu.Unlock()
		return TaskView{}, fmt.Errorf("%w: replan_dispatch requires paused task, current stage is %s", ErrStage, stage)
	}
	if !isCodingSOPTask(t) {
		rt.mu.Unlock()
		return TaskView{}, fmt.Errorf("%w: replan_dispatch is only for coding_sop tasks; use Resume for plain paused tasks", ErrStage)
	}
	if in.ExpectedRun != "" && currentRunIDOf(t) != in.ExpectedRun {
		curRun := currentRunIDOf(t)
		rt.mu.Unlock()
		return TaskView{}, fmt.Errorf("%w: expected run %s, current %s", ErrRevision, in.ExpectedRun, curRun)
	}
	if rt.st.ActiveTask != "" {
		rt.mu.Unlock()
		return TaskView{}, ErrBusy
	}
	if hasPendingBlockingBudgetAlert(t) {
		rt.mu.Unlock()
		return TaskView{}, fmt.Errorf("%w: pending budget alert requires an explicit user decision before replan dispatch", ErrStage)
	}

	var steerID, add, afterGoal, accDigest string
	var accStatus runmodel.SteerAcceptanceStatus
	var normAssertions []runmodel.AcceptanceAssertion
	var normTarget *runmodel.RuntimeProfile
	if in.SteerID != "" {
		if t.Steer == nil || t.Steer.Pending == nil || t.Steer.Pending.ID != in.SteerID {
			rt.mu.Unlock()
			return TaskView{}, fmt.Errorf("%w: pending steer %s not found", ErrNotFound, in.SteerID)
		}
		if strings.TrimSpace(in.Addition) != "" || in.TargetRuntime != nil || len(in.Assertions) > 0 {
			rt.mu.Unlock()
			return TaskView{}, fmt.Errorf("%w: cannot pass inline changes when dispatching existing steer_id; edit it first", ErrInvalid)
		}
		hasPending = true
		p := t.Steer.Pending
		steerID, add, afterGoal = p.ID, p.Addition, p.AfterGoal
		accStatus, normAssertions, accDigest = p.AcceptanceStatus, runmodel.CloneAcceptanceAssertions(p.Assertions), p.AssertionDigest
		normTarget = cloneRuntimeProfilePtr(p.TargetRuntime)
	} else {
		if t.Steer != nil && t.Steer.Pending != nil {
			pid := t.Steer.Pending.ID
			rt.mu.Unlock()
			return TaskView{}, fmt.Errorf("%w: task already has pending steer %s; dispatch it by steer_id, edit or cancel it first", ErrConflict, pid)
		}
		var err error
		add, afterGoal, normTarget, err = rt.normalizeSteerChanges(t, in.Addition, in.TargetRuntime)
		if err != nil {
			rt.mu.Unlock()
			return TaskView{}, err
		}
		accStatus, normAssertions, accDigest, err = normalizeSteerAcceptance(add, in.Assertions)
		if err != nil {
			rt.mu.Unlock()
			return TaskView{}, err
		}
		steerID, err = newID("st")
		if err != nil {
			rt.mu.Unlock()
			return TaskView{}, err
		}
	}
	hookCtx = SteerApplyContext{
		TaskID:         t.ID,
		SteerID:        steerID,
		GoalID:         t.GoalID,
		CodingGoalID:   codingGoalIDOf(t),
		SourceRoot:     t.Spec.Workspace.Root,
		BeforeGoal:     t.Spec.Goal,
		Addition:       add,
		AfterGoal:      afterGoal,
		BeforeRuntime:  cloneRuntimeProfile(t.Spec.Runtime),
		TargetRuntime:  cloneRuntimeProfilePtr(normTarget),
		IsCodingSOP:    true,
		RequiresReplan: true,
	}
	rt.mu.Unlock()

	hookRes, err := rt.invokeSteerApplyHook(ctx, hookCtx)
	if err != nil {
		return TaskView{}, err
	}

	view, fresh, err := rt.execute(ctx, commandID, "steer_confirm", cmdArgs, func(st *persisted) (string, error) {
		if err := rt.checkDispatchLocked(taskID); err != nil {
			return "", err
		}
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if err := rt.checkProtectedProjectDispatch(t.Spec); err != nil {
			return "", err
		}
		if err := checkSteerStageAllowed(t); err != nil {
			return "", err
		}
		if t.Stage != StagePaused || !isCodingSOPTask(t) {
			return "", fmt.Errorf("%w: replan_dispatch requires paused coding_sop task", ErrStage)
		}
		if in.ExpectedRun != "" && currentRunIDOf(t) != in.ExpectedRun {
			return "", fmt.Errorf("%w: expected run %s, current %s", ErrRevision, in.ExpectedRun, currentRunIDOf(t))
		}
		if st.ActiveTask != "" {
			return "", ErrBusy
		}
		if hasPendingBlockingBudgetAlert(t) {
			return "", fmt.Errorf("%w: pending budget alert requires an explicit user decision before replan dispatch", ErrStage)
		}
		if hasPending {
			if t.Steer == nil || t.Steer.Pending == nil || t.Steer.Pending.ID != in.SteerID {
				return "", fmt.Errorf("%w: pending steer %s no longer active", ErrRevision, in.SteerID)
			}
		} else if t.Steer != nil && t.Steer.Pending != nil {
			return "", fmt.Errorf("%w: task already has pending steer %s", ErrConflict, t.Steer.Pending.ID)
		}
		runID, err := newID("r")
		if err != nil {
			return "", err
		}
		now := rt.now()
		var prevCkptID runmodel.ArtifactID
		if t.Checkpoint != nil {
			prevCkptID = t.Checkpoint.ID
		}
		archiveRunEvidence(t, t.LastRun, t.Checkpoint, t.Candidate, t.Verification, t.CodingSOP, now, "replan_dispatch_preserved")

		var rec steerRecord
		if hasPending {
			rec = *t.Steer.Pending
			t.Steer.Pending = nil
		} else {
			rec = steerRecord{
				ID:               steerID,
				SourceRun:        currentRunIDOf(t),
				BaseRevision:     t.Revision,
				BaseGrantEpoch:   t.GrantEpoch,
				BaseGoalRevision: codingGoalRevOf(t),
				BeforeGoal:       t.Spec.Goal,
				Addition:         add,
				AfterGoal:        afterGoal,
				AcceptanceStatus: accStatus,
				Assertions:       normAssertions,
				AssertionDigest:  accDigest,
				BeforeRuntime:    cloneRuntimeProfile(t.Spec.Runtime),
				TargetRuntime:    cloneRuntimeProfilePtr(normTarget),
				CreatedAt:        now,
			}
		}

		t.Spec.Goal = rec.AfterGoal
		if rec.TargetRuntime != nil {
			t.Spec.Runtime = cloneRuntimeProfile(*rec.TargetRuntime)
		}
		// 令旧计划与旧审批彻底失效；保留之前交付与证据、保留已花费账本。
		sopCopy := *t.Spec.CodingSOP
		sopCopy.PlanJSON = ""
		sopCopy.Approval = nil
		if rev := strings.TrimSpace(hookRes.GoalRevision); rev != "" {
			sopCopy.GoalRevision = rev
		} else {
			sopCopy.GoalRevision = fmt.Sprintf("%s-r%d", t.ID, t.Revision+1)
		}
		t.Spec.CodingSOP = &sopCopy
		t.Spec.SteerAcceptance = mergeSteerAcceptance(t.Spec.SteerAcceptance, rec, sopCopy.GoalRevision, runmodel.RunID(runID), t.Revision+1, now)
		t.AcceptanceReview = nil
		t.CandidateContentDigest = ""

		t.GrantEpoch++
		t.Revision++
		t.Attempts++
		t.Stage = StageStarting
		t.UpdatedAt = now
		t.Candidate, t.Verification, t.CodingSOP, t.Failure, t.Pending = nil, nil, nil, nil, []pendingRecord{}
		t.Active = rt.newRun(t, runID, commandID)
		// 严禁把重派发当作恢复：显式保持 Checkpoint 为空（旧 Checkpoint 已保留为证据）。
		t.Active.Spec.Checkpoint = runmodel.Checkpoint{}
		if t.Budget != nil {
			t.Budget.IdleBaselineAt = now
			t.Budget.CallBaselineAt = time.Time{}
		}
		st.ActiveTask = taskID

		ts := now
		rec.Status = runmodel.SteerStatusApplied
		rec.ApplyMode = runmodel.SteerApplyReplanDispatch
		rec.EffectiveTiming = "immediate"
		rec.SafePoint = "paused_replan_dispatch"
		rec.DispatchKind = runmodel.SteerDispatchReplanNewRun
		rec.RequiresReplan = true
		// 已显式派发为重规划新运行，不再是“仅暂存待派发”状态。
		rec.StagedForReplanDispatch = false
		rec.InvalidatedOldPlan = true
		rec.InvalidatedOldApprovals = true
		rec.PreservedCheckpointID = prevCkptID
		rec.AppliedRun = runmodel.RunID(runID)
		rec.AppliedRevision = t.Revision
		rec.AppliedGrantEpoch = t.GrantEpoch
		rec.AppliedGoalRevision = sopCopy.GoalRevision
		rec.UpdatedAt = now
		rec.AppliedAt = &ts
		if t.Steer == nil {
			t.Steer = &steerState{}
		}
		t.Steer.History = appendSteerHistory(t.Steer.History, rec)

		if err := t.startCodingRecovery(t.LastRun, t.Checkpoint, &rec); err != nil {
			return "", err
		}
		if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventSteerApplied, fmt.Sprintf("steer %s applied via replan new run %s (old plan/approvals invalidated; not a resume)", rec.ID, runID)); err != nil {
			return "", err
		}
		return taskID, rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, fmt.Sprintf("replan attempt %d starting as new run %s", t.Attempts, runID), LifecycleReplanned)
	})
	if err != nil {
		return TaskView{}, err
	}
	if fresh {
		rt.launch(view.ID)
	}
	return view, nil
}

// EditSteer 幂等编辑尚未生效（pending）的调整记录；已生效/已取消的调整不可编辑。
func (rt *Runtime) EditSteer(ctx context.Context, commandID, taskID, steerID string, expectedRevision uint64, in SteerEditInput) (TaskView, error) {
	if !rt.steerApplyMu.TryLock() {
		return TaskView{}, fmt.Errorf("%w: steer is being applied at a safe point", ErrConflict)
	}
	defer rt.steerApplyMu.Unlock()
	if !steerIDPattern.MatchString(steerID) {
		return TaskView{}, fmt.Errorf("%w: invalid steer_id %q", ErrInvalid, steerID)
	}
	mode := in.ApplyMode
	if mode == "" {
		mode = runmodel.SteerApplySafePoint
	}
	if mode != runmodel.SteerApplySafePoint {
		return TaskView{}, fmt.Errorf("%w: edit only supports safe_point mode", ErrInvalid)
	}
	view, _, err := rt.execute(ctx, commandID, "steer_edit", steerEditArgs(taskID, steerID, expectedRevision, in, mode), func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if err := checkSteerStageAllowed(t); err != nil {
			return "", err
		}
		if in.ExpectedRun != "" && currentRunIDOf(t) != in.ExpectedRun {
			return "", fmt.Errorf("%w: expected run %s, current %s", ErrRevision, in.ExpectedRun, currentRunIDOf(t))
		}
		if t.Steer == nil || t.Steer.Pending == nil || t.Steer.Pending.ID != steerID {
			return "", fmt.Errorf("%w: pending steer %s not found or already applied", ErrNotFound, steerID)
		}
		add, afterGoal, normTarget, err := rt.normalizeSteerChanges(t, in.Addition, in.TargetRuntime)
		if err != nil {
			return "", err
		}
		accStatus, normAssertions, accDigest, err := normalizeSteerAcceptance(add, in.Assertions)
		if err != nil {
			return "", err
		}
		now := rt.now()
		reqReplan, timing, safePoint, dispatchKind := computeSteerPlanMeta(t, mode)
		p := t.Steer.Pending
		p.EditCount++
		p.BeforeGoal = t.Spec.Goal
		p.Addition = add
		p.AfterGoal = afterGoal
		p.AcceptanceStatus = accStatus
		p.Assertions = normAssertions
		p.AssertionDigest = accDigest
		p.BeforeRuntime = cloneRuntimeProfile(t.Spec.Runtime)
		p.TargetRuntime = normTarget
		p.ApplyMode = mode
		p.EffectiveTiming = timing
		p.SafePoint = safePoint
		p.DispatchKind = dispatchKind
		p.RequiresReplan = reqReplan
		p.StagedForReplanDispatch = steerStagedForReplanDispatch(t, mode)
		p.UpdatedAt = now
		t.Revision++
		t.UpdatedAt = now
		return taskID, rt.appendEvent(st, t, currentRunIDOf(t), t.GrantEpoch, EventSteerEdited, fmt.Sprintf("pending steer %s edited (edit #%d)", steerID, p.EditCount))
	})
	return view, err
}

// CancelSteer 幂等取消尚未生效（pending）的调整记录；已生效的调整不可取消。
func (rt *Runtime) CancelSteer(ctx context.Context, commandID, taskID, steerID string, expectedRevision uint64, expectedRun runmodel.RunID) (TaskView, error) {
	if !rt.steerApplyMu.TryLock() {
		return TaskView{}, fmt.Errorf("%w: steer is being applied at a safe point", ErrConflict)
	}
	defer rt.steerApplyMu.Unlock()
	if !steerIDPattern.MatchString(steerID) {
		return TaskView{}, fmt.Errorf("%w: invalid steer_id %q", ErrInvalid, steerID)
	}
	view, _, err := rt.execute(ctx, commandID, "steer_cancel", steerCancelArgs(taskID, steerID, expectedRevision, expectedRun), func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if err := checkSteerStageAllowed(t); err != nil {
			return "", err
		}
		if expectedRun != "" && currentRunIDOf(t) != expectedRun {
			return "", fmt.Errorf("%w: expected run %s, current %s", ErrRevision, expectedRun, currentRunIDOf(t))
		}
		if t.Steer == nil || t.Steer.Pending == nil || t.Steer.Pending.ID != steerID {
			return "", fmt.Errorf("%w: pending steer %s not found or already applied", ErrNotFound, steerID)
		}
		now := rt.now()
		rt.closePendingSteer(t, runmodel.SteerStatusCanceled, "canceled by user", now)
		t.Revision++
		t.UpdatedAt = now
		return taskID, rt.appendEvent(st, t, currentRunIDOf(t), t.GrantEpoch, EventSteerCanceled, fmt.Sprintf("pending steer %s canceled before taking effect", steerID))
	})
	return view, err
}

func (rt *Runtime) checkCommandReplay(ctx context.Context, commandID, digest string) (TaskView, bool, error) {
	rt.mu.Lock()
	rec := rt.st.Commands[commandID]
	var recCopy *commandRecord
	if rec != nil {
		cp := *rec
		recCopy = &cp
	}
	rt.mu.Unlock()
	if recCopy == nil {
		return TaskView{}, false, nil
	}
	if recCopy.ArgsDigest != digest {
		return TaskView{}, false, fmt.Errorf("%w: command %s was %s with other arguments", ErrConflict, commandID, recCopy.Op)
	}
	view, err := rt.Get(ctx, recCopy.Task)
	return view, true, err
}

func (rt *Runtime) hasPendingSteer(taskID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	return t != nil && t.Steer != nil && t.Steer.Pending != nil
}

func (rt *Runtime) snapshotPendingSteerForHook(taskID string) (SteerApplyContext, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil || t.Steer == nil || t.Steer.Pending == nil {
		return SteerApplyContext{}, false
	}
	p := t.Steer.Pending
	return SteerApplyContext{
		TaskID:         t.ID,
		SteerID:        p.ID,
		GoalID:         t.GoalID,
		CodingGoalID:   codingGoalIDOf(t),
		SourceRoot:     t.Spec.Workspace.Root,
		BeforeGoal:     t.Spec.Goal,
		Addition:       p.Addition,
		AfterGoal:      p.AfterGoal,
		BeforeRuntime:  cloneRuntimeProfile(t.Spec.Runtime),
		TargetRuntime:  cloneRuntimeProfilePtr(p.TargetRuntime),
		IsCodingSOP:    isCodingSOPTask(t),
		RequiresReplan: p.RequiresReplan,
	}, true
}

// applyPendingSteerBeforeExecute 在普通（非 CodingSOP）任务启动 Execute 前的安全点直接应用待生效调整，
// 递增授权代次并把更新后的目标与执行档位同步给即将启动的 Execute。
func (rt *Runtime) applyPendingSteerBeforeExecute(ctx context.Context, taskID string, spec *runmodel.RunSpec, run *runRecord) error {
	rt.steerApplyMu.Lock()
	defer rt.steerApplyMu.Unlock()
	hookCtx, ok := rt.snapshotPendingSteerForHook(taskID)
	if !ok {
		return nil
	}
	if hookCtx.RequiresReplan {
		// 需要重规划的编码调整绝不能在普通安全点按检查点继续；保持 pending 等待显式 replan_dispatch。
		return fmt.Errorf("%w: pending steer %s requires replan dispatch; refusing safe-point apply", ErrStage, hookCtx.SteerID)
	}
	if _, err := rt.invokeSteerApplyHook(ctx, hookCtx); err != nil {
		_ = rt.mutate(func(st *persisted) error {
			t := st.Tasks[taskID]
			if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
				return nil
			}
			now := rt.now()
			rt.closePendingSteer(t, runmodel.SteerStatusInterrupted, "blocked before apply: "+err.Error(), now)
			t.UpdatedAt = now
			return rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventSteerInterrupted, "steer apply blocked before execute")
		})
		return err
	}
	return rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
			return errStaleRun
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
			return errStopIntent
		}
		if t.Stage == StageReconciling {
			return ErrStopUnconfirmed
		}
		if t.Steer == nil || t.Steer.Pending == nil || t.Steer.Pending.ID != hookCtx.SteerID {
			return nil
		}
		p := *t.Steer.Pending
		t.Steer.Pending = nil
		now := rt.now()
		ts := now

		t.Spec.Goal = p.AfterGoal
		if p.TargetRuntime != nil {
			t.Spec.Runtime = cloneRuntimeProfile(*p.TargetRuntime)
		}
		t.Spec.SteerAcceptance = mergeSteerAcceptance(t.Spec.SteerAcceptance, p, "", spec.Run, t.Revision+1, now)
		t.GrantEpoch++
		t.Revision++
		t.UpdatedAt = now
		rt.resolvePending(t, spec.Run, t.Active.Spec.GrantEpoch, "superseded by steer before execute")

		t.Active.Spec.GrantEpoch = t.GrantEpoch
		t.Active.Spec.Spec.Goal = t.Spec.Goal
		t.Active.Spec.Spec.Runtime = cloneRuntimeProfile(t.Spec.Runtime)
		t.Active.Spec.Spec.SteerAcceptance = t.Spec.SteerAcceptance.Clone()
		t.Active.Identity.GrantEpoch = t.GrantEpoch

		spec.GrantEpoch = t.GrantEpoch
		spec.Spec.Goal = t.Spec.Goal
		spec.Spec.Runtime = cloneRuntimeProfile(t.Spec.Runtime)
		spec.Spec.SteerAcceptance = t.Spec.SteerAcceptance.Clone()
		run.Spec = t.Active.Spec
		run.Identity = t.Active.Identity

		p.Status = runmodel.SteerStatusApplied
		p.AppliedRun = spec.Run
		p.AppliedRevision = t.Revision
		p.AppliedGrantEpoch = t.GrantEpoch
		p.SafePoint = "before_execute"
		p.DispatchKind = runmodel.SteerDispatchSafePointHandoff
		p.InvalidatedOldApprovals = true
		p.UpdatedAt = now
		p.AppliedAt = &ts
		t.Steer.History = appendSteerHistory(t.Steer.History, p)
		return rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventSteerApplied, fmt.Sprintf("steer %s applied before execute on run %s", p.ID, spec.Run))
	})
}

// handoffPendingSteerAfterRun 在普通任务写入者确认停机后的安全点接管并派发新 run：
// 若验收器支持检查点则先冻结部分成果并基于检查点继续；同时保留已花费账本与此前证据。
// 返回 true 表示已接管并启动新 run，调用方应直接返回。
func (rt *Runtime) handoffPendingSteerAfterRun(taskID string, spec runmodel.RunSpec, priorCand *runmodel.Candidate, priorVer *runmodel.VerificationResult) bool {
	rt.steerApplyMu.Lock()
	defer rt.steerApplyMu.Unlock()
	hookCtx, ok := rt.snapshotPendingSteerForHook(taskID)
	if !ok || rt.dispatchPending(taskID) {
		return false
	}
	if rt.stopRequested(taskID) {
		rt.settleStop(taskID, spec)
		return true
	}
	if hookCtx.RequiresReplan {
		// 需要重规划的编码调整绝不能在普通安全点按检查点继续；拒绝并失败，不静默套用旧目标。
		rt.settle(taskID, spec, StageFailed, failure(FailureSOPBlocked, "pending steer requires replan dispatch; refusing checkpoint handoff"), "steer handoff refused", nil)
		return true
	}

	var frozenCkpt *runmodel.Checkpoint
	if cp, canCkpt := rt.ver.(runmodel.Checkpointer); canCkpt {
		cctx, ccancel := context.WithTimeout(context.Background(), rt.cfg.VerifyTimeout)
		ckpt, err := cp.Checkpoint(cctx, spec)
		ccancel()
		if err == nil && ckpt.ID != "" && ckpt.TreeDigest != "" && ckpt.Task == spec.Task && ckpt.Run == spec.Run && ckpt.Baseline == spec.Baseline {
			frozenCkpt = &ckpt
		}
	}

	if _, err := rt.invokeSteerApplyHook(context.Background(), hookCtx); err != nil {
		_ = rt.mutate(func(st *persisted) error {
			t := st.Tasks[taskID]
			if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
				return nil
			}
			now := rt.now()
			rt.closePendingSteer(t, runmodel.SteerStatusInterrupted, "blocked at safe point: "+err.Error(), now)
			t.UpdatedAt = now
			return rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventSteerInterrupted, "steer apply blocked at safe point")
		})
		rt.settle(taskID, spec, StageFailed, failure(FailureSOPBlocked, err.Error()), "steer apply blocked at safe point", nil)
		return true
	}

	launched := false
	err := rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
			return errStaleRun
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
			return errStopIntent
		}
		if t.Stage == StageReconciling {
			return ErrStopUnconfirmed
		}
		if err := rt.checkDispatchLocked(taskID); err != nil {
			return err
		}
		if err := rt.checkProtectedProjectDispatch(t.Spec); err != nil {
			return err
		}
		if t.Steer == nil || t.Steer.Pending == nil || t.Steer.Pending.ID != hookCtx.SteerID {
			return nil
		}
		runID, err := newID("r")
		if err != nil {
			return err
		}
		now := rt.now()
		ts := now
		p := *t.Steer.Pending
		t.Steer.Pending = nil

		rt.resolvePending(t, spec.Run, t.Active.Spec.GrantEpoch, "superseded by steer handoff")
		rt.finishBudgetRun(t, spec.Run, StageRunning, now)
		if err := rt.finishUsageRun(t, spec.Run); err != nil {
			return err
		}
		prevRun := *t.Active
		archiveRunEvidence(t, &prevRun, frozenCkpt, priorCand, priorVer, nil, now, "safe_point_steer_handoff")
		t.LastRun = &prevRun
		if frozenCkpt != nil {
			c := *frozenCkpt
			t.Checkpoint = &c
		}

		t.Spec.Goal = p.AfterGoal
		if p.TargetRuntime != nil {
			t.Spec.Runtime = cloneRuntimeProfile(*p.TargetRuntime)
		}
		t.Spec.SteerAcceptance = mergeSteerAcceptance(t.Spec.SteerAcceptance, p, "", runmodel.RunID(runID), t.Revision+1, now)
		t.AcceptanceReview = nil
		t.CandidateContentDigest = ""
		t.GrantEpoch++
		t.Revision++
		t.Attempts++
		t.Stage = StageStarting
		t.UpdatedAt = now
		t.Candidate, t.Verification, t.Failure, t.Pending = nil, nil, nil, []pendingRecord{}
		t.Active = rt.newRun(t, runID, p.ID)
		dispatchKind := runmodel.SteerDispatchSafePointHandoff
		var ckptID runmodel.ArtifactID
		if frozenCkpt != nil {
			t.Active.CodingPrompts = prevRun.CodingPrompts
			t.Active.Spec.Checkpoint = *frozenCkpt
			t.Active.Spec.Baseline = frozenCkpt.Baseline
			dispatchKind = runmodel.SteerDispatchContinueFromCheckpoint
			ckptID = frozenCkpt.ID
		}
		if t.Budget != nil {
			t.Budget.IdleBaselineAt = now
			t.Budget.CallBaselineAt = time.Time{}
		}
		st.ActiveTask = taskID

		p.Status = runmodel.SteerStatusApplied
		p.AppliedRun = runmodel.RunID(runID)
		p.AppliedRevision = t.Revision
		p.AppliedGrantEpoch = t.GrantEpoch
		p.SafePoint = "after_execute_safe_point"
		p.DispatchKind = dispatchKind
		p.InvalidatedOldApprovals = true
		p.PreservedCheckpointID = ckptID
		p.UpdatedAt = now
		p.AppliedAt = &ts
		t.Steer.History = appendSteerHistory(t.Steer.History, p)

		if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventSteerApplied, fmt.Sprintf("steer %s applied at safe point; handing off to new run %s", p.ID, runID)); err != nil {
			return err
		}
		launched = true
		return rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, fmt.Sprintf("steered attempt %d starting as run %s", t.Attempts, runID), LifecycleReplanned)
	})
	if errors.Is(err, errStopIntent) {
		rt.settleStop(taskID, spec)
		return true
	}
	if err != nil {
		rt.recordError(err)
		return false
	}
	if launched {
		rt.launch(taskID)
		return true
	}
	return false
}

// handoffCodingSOPReplan 在编码套件 DAG 安全点执行重规划交接：
// 保留旧交付、冻结产物、检查点与已花费账本，令旧计划与旧审批彻底失效，
// 并启动全新 run 重走规划、审批与独立三项验收（绝不标记为检查点恢复）。
func (s *sopSession) handoffCodingSOPReplan(report codingsop.RunReport) bool {
	s.rt.steerApplyMu.Lock()
	defer s.rt.steerApplyMu.Unlock()
	hookCtx, ok := s.rt.snapshotPendingSteerForHook(s.taskID)
	if !ok || s.rt.dispatchPending(s.taskID) {
		return false
	}
	if s.rt.stopRequested(s.taskID) {
		s.rt.settleStop(s.taskID, s.spec)
		return true
	}

	s.mu.Lock()
	cand := s.frozenCand
	ver := s.realVer
	planDigest := s.planDigest
	grantID := s.grantID
	s.mu.Unlock()
	summary := buildCodingSOPSummary(s.sopCfg.GoalID, s.goalRev, planDigest, grantID, report)

	// 若写入者已执行且尚未冻结候选，尝试保存一份检查点作为历史证据（绝不用于重规划恢复）。
	var frozenCkpt *runmodel.Checkpoint
	if s.w.launched && cand == nil {
		if cp, canCkpt := s.rt.ver.(runmodel.Checkpointer); canCkpt {
			cctx, ccancel := context.WithTimeout(context.Background(), s.rt.cfg.VerifyTimeout)
			ckpt, err := cp.Checkpoint(cctx, s.spec)
			ccancel()
			if err == nil && ckpt.ID != "" && ckpt.TreeDigest != "" && ckpt.Task == s.spec.Task && ckpt.Run == s.spec.Run && ckpt.Baseline == s.spec.Baseline {
				frozenCkpt = &ckpt
			}
		}
	}

	hookRes, err := s.rt.invokeSteerApplyHook(context.Background(), hookCtx)
	if err != nil {
		_ = s.rt.mutate(func(st *persisted) error {
			t := st.Tasks[s.taskID]
			if t == nil || t.Active == nil || t.Active.Spec.Run != s.spec.Run {
				return nil
			}
			now := s.rt.now()
			s.rt.closePendingSteer(t, runmodel.SteerStatusInterrupted, "blocked before replan: "+err.Error(), now)
			t.UpdatedAt = now
			return s.rt.appendEvent(st, t, s.spec.Run, t.GrantEpoch, EventSteerInterrupted, "coding sop replan steer blocked")
		})
		s.rt.settle(s.taskID, s.spec, StageFailed, failure(FailureSOPBlocked, err.Error()), "coding sop replan blocked", func(t *taskRecord) {
			t.CodingSOP = cloneCodingSOPSummary(summary)
		})
		return true
	}

	launched := false
	err = s.rt.mutate(func(st *persisted) error {
		t, err := activeTaskForRun(st, s.taskID, s.spec.Run)
		if err != nil {
			return err
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
			return errStopIntent
		}
		if t.Stage == StageReconciling {
			return ErrStopUnconfirmed
		}
		if err := s.rt.checkDispatchLocked(s.taskID); err != nil {
			return err
		}
		if err := s.rt.checkProtectedProjectDispatch(t.Spec); err != nil {
			return err
		}
		if t.Steer == nil || t.Steer.Pending == nil || t.Steer.Pending.ID != hookCtx.SteerID {
			return nil
		}
		runID, err := newID("r")
		if err != nil {
			return err
		}
		now := s.rt.now()
		ts := now
		p := *t.Steer.Pending
		t.Steer.Pending = nil

		s.rt.resolvePending(t, s.spec.Run, t.Active.Spec.GrantEpoch, "invalidated by replan steer")
		s.rt.finishBudgetRun(t, s.spec.Run, StageRunning, now)
		if err := s.rt.finishUsageRun(t, s.spec.Run); err != nil {
			return err
		}
		prevRun := *t.Active
		archiveRunEvidence(t, &prevRun, frozenCkpt, cand, ver, summary, now, "coding_sop_replan_preserved")
		t.LastRun = &prevRun
		if frozenCkpt != nil {
			c := *frozenCkpt
			t.Checkpoint = &c
		}

		t.Spec.Goal = p.AfterGoal
		if p.TargetRuntime != nil {
			t.Spec.Runtime = cloneRuntimeProfile(*p.TargetRuntime)
		}
		sopCopy := *t.Spec.CodingSOP
		sopCopy.PlanJSON = ""
		sopCopy.Approval = nil
		if rev := strings.TrimSpace(hookRes.GoalRevision); rev != "" {
			sopCopy.GoalRevision = rev
		} else {
			sopCopy.GoalRevision = fmt.Sprintf("%s-r%d", t.ID, t.Revision+1)
		}
		t.Spec.CodingSOP = &sopCopy
		t.Spec.SteerAcceptance = mergeSteerAcceptance(t.Spec.SteerAcceptance, p, sopCopy.GoalRevision, runmodel.RunID(runID), t.Revision+1, now)
		t.AcceptanceReview = nil
		t.CandidateContentDigest = ""

		t.GrantEpoch++
		t.Revision++
		t.Attempts++
		t.Stage = StageStarting
		t.UpdatedAt = now
		t.Candidate, t.Verification, t.CodingSOP, t.Failure, t.Pending = nil, nil, nil, nil, []pendingRecord{}
		t.Active = s.rt.newRun(t, runID, p.ID)
		// 重规划严禁当作检查点恢复。
		t.Active.Spec.Checkpoint = runmodel.Checkpoint{}
		if t.Budget != nil {
			t.Budget.IdleBaselineAt = now
			t.Budget.CallBaselineAt = time.Time{}
		}
		st.ActiveTask = s.taskID

		var ckptID runmodel.ArtifactID
		if frozenCkpt != nil {
			ckptID = frozenCkpt.ID
		}
		p.Status = runmodel.SteerStatusApplied
		p.AppliedRun = runmodel.RunID(runID)
		p.AppliedRevision = t.Revision
		p.AppliedGrantEpoch = t.GrantEpoch
		p.AppliedGoalRevision = sopCopy.GoalRevision
		p.SafePoint = "coding_sop_safe_point"
		p.DispatchKind = runmodel.SteerDispatchReplanNewRun
		p.RequiresReplan = true
		p.StagedForReplanDispatch = false
		p.InvalidatedOldPlan = true
		p.InvalidatedOldApprovals = true
		p.PreservedCheckpointID = ckptID
		p.UpdatedAt = now
		p.AppliedAt = &ts
		t.Steer.History = appendSteerHistory(t.Steer.History, p)

		if err := t.startCodingRecovery(&prevRun, frozenCkpt, &p); err != nil {
			return err
		}
		if err := s.rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventSteerApplied, fmt.Sprintf("steer %s applied via coding_sop replan new run %s (old plan/approvals invalidated; prior evidence preserved)", p.ID, runID)); err != nil {
			return err
		}
		launched = true
		return s.rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, fmt.Sprintf("replan attempt %d starting as new run %s", t.Attempts, runID), LifecycleReplanned)
	})
	if errors.Is(err, errStopIntent) {
		s.rt.settleStop(s.taskID, s.spec)
		return true
	}
	if err != nil {
		s.rt.recordError(err)
		return false
	}
	if launched {
		s.rt.launch(s.taskID)
		return true
	}
	return false
}

func steerView(t *taskRecord) *SteerView {
	if t == nil || (t.Steer == nil && t.Spec.SteerAcceptance == nil) {
		return nil
	}
	if (t.Steer == nil || (t.Steer.Pending == nil && len(t.Steer.History) == 0 && len(t.Steer.PriorEvidence) == 0)) && t.Spec.SteerAcceptance == nil {
		return nil
	}
	out := &SteerView{
		Acceptance: t.Spec.SteerAcceptance.Clone(),
	}
	if t.Steer != nil && t.Steer.Pending != nil {
		v := toSteerRecordView(*t.Steer.Pending)
		out.Pending = &v
	}
	if t.Steer != nil && len(t.Steer.History) > 0 {
		out.History = make([]SteerRecordView, 0, len(t.Steer.History))
		for _, rec := range t.Steer.History {
			out.History = append(out.History, toSteerRecordView(rec))
		}
	}
	if t.Steer != nil && len(t.Steer.PriorEvidence) > 0 {
		out.PriorEvidence = make([]PriorRunEvidence, 0, len(t.Steer.PriorEvidence))
		for _, ev := range t.Steer.PriorEvidence {
			out.PriorEvidence = append(out.PriorEvidence, clonePriorEvidence(ev))
		}
	}
	return out
}

func toSteerRecordView(r steerRecord) SteerRecordView {
	out := SteerRecordView{
		ID:                      r.ID,
		Status:                  r.Status,
		EditCount:               r.EditCount,
		SourceRun:               r.SourceRun,
		AppliedRun:              r.AppliedRun,
		BaseRevision:            r.BaseRevision,
		AppliedRevision:         r.AppliedRevision,
		BaseGrantEpoch:          r.BaseGrantEpoch,
		AppliedGrantEpoch:       r.AppliedGrantEpoch,
		BaseGoalRevision:        r.BaseGoalRevision,
		AppliedGoalRevision:     r.AppliedGoalRevision,
		ApplyMode:               r.ApplyMode,
		EffectiveTiming:         r.EffectiveTiming,
		SafePoint:               r.SafePoint,
		DispatchKind:            r.DispatchKind,
		RequiresReplan:          r.RequiresReplan,
		StagedForReplanDispatch: r.StagedForReplanDispatch,
		InvalidatedOldPlan:      r.InvalidatedOldPlan,
		InvalidatedOldApprovals: r.InvalidatedOldApprovals,
		PreservedCheckpointID:   r.PreservedCheckpointID,
		BeforeGoal:              r.BeforeGoal,
		Addition:                r.Addition,
		AfterGoal:               r.AfterGoal,
		AcceptanceStatus:        r.AcceptanceStatus,
		Assertions:              runmodel.CloneAcceptanceAssertions(r.Assertions),
		AssertionDigest:         r.AssertionDigest,
		BeforeRuntime:           cloneRuntimeProfile(r.BeforeRuntime),
		TargetRuntime:           cloneRuntimeProfilePtr(r.TargetRuntime),
		Reason:                  r.Reason,
		CreatedAt:               r.CreatedAt,
		UpdatedAt:               r.UpdatedAt,
	}
	if r.AppliedAt != nil {
		ts := *r.AppliedAt
		out.AppliedAt = &ts
	}
	if r.ClosedAt != nil {
		ts := *r.ClosedAt
		out.ClosedAt = &ts
	}
	return out
}

func clonePriorEvidence(ev PriorRunEvidence) PriorRunEvidence {
	cp := ev
	cp.ChangedPaths = slices.Clone(ev.ChangedPaths)
	if ev.Candidate != nil {
		c := *ev.Candidate
		cp.Candidate = &c
	}
	if ev.Checkpoint != nil {
		c := *ev.Checkpoint
		cp.Checkpoint = &c
	}
	if ev.Verification != nil {
		v := *ev.Verification
		cp.Verification = &v
	}
	return cp
}

func validateSteerState(taskID string, t *taskRecord) error {
	if t.Steer == nil {
		return nil
	}
	checkRec := func(r steerRecord, expectPending bool) error {
		if !steerIDPattern.MatchString(r.ID) || !r.Status.Known() {
			return fmt.Errorf("%w: task %q invalid steer record %q", ErrCorrupt, taskID, r.ID)
		}
		if expectPending && r.Status != runmodel.SteerStatusPending {
			return fmt.Errorf("%w: task %q pending steer %q has status %q", ErrCorrupt, taskID, r.ID, r.Status)
		}
		if !expectPending && r.Status == runmodel.SteerStatusPending {
			return fmt.Errorf("%w: task %q steer history %q cannot be pending", ErrCorrupt, taskID, r.ID)
		}
		if strings.TrimSpace(r.AfterGoal) == "" {
			return fmt.Errorf("%w: task %q steer %q missing after_goal", ErrCorrupt, taskID, r.ID)
		}
		if r.ApplyMode != "" && !r.ApplyMode.Known() {
			return fmt.Errorf("%w: task %q steer %q invalid apply_mode %q", ErrCorrupt, taskID, r.ID, r.ApplyMode)
		}
		if r.DispatchKind != "" && !r.DispatchKind.Known() {
			return fmt.Errorf("%w: task %q steer %q invalid dispatch_kind %q", ErrCorrupt, taskID, r.ID, r.DispatchKind)
		}
		return nil
	}
	if t.Steer.Pending != nil {
		if err := checkRec(*t.Steer.Pending, true); err != nil {
			return err
		}
	}
	for _, h := range t.Steer.History {
		if err := checkRec(h, false); err != nil {
			return err
		}
	}
	return nil
}

// SteerPreviewInput 是只读预览长任务补充要求/执行档位调整的内核入参，不持久化任何状态。
type SteerPreviewInput struct {
	SteerID       string
	ExpectedRun   runmodel.RunID
	Addition      string
	Assertions    []runmodel.AcceptanceAssertion
	TargetRuntime *runmodel.RuntimeProfile
	ApplyMode     runmodel.SteerApplyMode
}

// SteerPreviewView 是只读预览结果：结构化差异、生效时机、安全点、派发语义与可执行动作，
// 复用与 ConfirmSteer/EditSteer 相同的规范化与规划元数据计算，不另造一套判定。
type SteerPreviewView struct {
	TaskID           string
	Revision         uint64
	Stage            Stage
	GrantEpoch       uint64
	ActiveRun        runmodel.RunID
	LastRun          runmodel.RunID
	CurrentPending   *SteerRecordView
	CanApply         bool
	CanEdit          bool
	CanCancel        bool
	BlockedReason    string
	ApplyMode        runmodel.SteerApplyMode
	EffectiveTiming  string
	SafePoint        string
	DispatchKind     runmodel.SteerDispatchKind
	RequiresReplan   bool
	HasOpenApproval  bool
	GoalChanged      bool
	RuntimeChanged   bool
	BeforeGoal       string
	Addition         string
	AfterGoal        string
	AcceptanceStatus runmodel.SteerAcceptanceStatus
	Assertions       []runmodel.AcceptanceAssertion
	AssertionDigest  string
	MaxGoalBytes     int
	BeforeRuntime    runmodel.RuntimeProfile
	TargetRuntime    *runmodel.RuntimeProfile
	// EffectiveApplyMode 是本次调整真正生效时使用的模式。暂停中的编码套件任务没有运行中的
	// DAG 安全点，safe_point 确认只会暂存待生效记录，必须随后以 replan_dispatch 重规划派发。
	EffectiveApplyMode runmodel.SteerApplyMode
	// StagedForReplanDispatch 为 true 表示确认只暂存、不会自动恢复，也不能通过 Resume 生效。
	StagedForReplanDispatch bool
	// NextActions 列出确认后必须由用户显式选择的后续动作，供客户端直接展示。
	NextActions []string
}

// SteerPreview 只读预览：不写入、不触发 hook、不改变修订。SteerID 非空时按编辑待生效调整预览，
// 否则按新建调整预览；ApplyMode 为 replan_dispatch 时按暂停编码任务重派发语义预览。
func (rt *Runtime) SteerPreview(taskID string, in SteerPreviewInput) (SteerPreviewView, error) {
	mode := in.ApplyMode
	if mode == "" {
		mode = runmodel.SteerApplySafePoint
	}
	if !mode.Known() {
		return SteerPreviewView{}, fmt.Errorf("%w: unknown steer apply_mode %q", ErrInvalid, mode)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		return SteerPreviewView{}, ErrNotFound
	}
	if in.ExpectedRun != "" && currentRunIDOf(t) != in.ExpectedRun {
		return SteerPreviewView{}, fmt.Errorf("%w: expected run %s, current %s", ErrRevision, in.ExpectedRun, currentRunIDOf(t))
	}
	var activeRun runmodel.RunID
	if t.Active != nil {
		activeRun = t.Active.Spec.Run
	}
	out := SteerPreviewView{
		TaskID: t.ID, Revision: t.Revision, Stage: t.Stage, GrantEpoch: t.GrantEpoch,
		ActiveRun: activeRun, LastRun: lastRunIDOf(t),
		ApplyMode: mode, MaxGoalBytes: rt.cfg.MaxGoalBytes,
		BeforeGoal: t.Spec.Goal, AfterGoal: t.Spec.Goal, BeforeRuntime: cloneRuntimeProfile(t.Spec.Runtime),
		HasOpenApproval: hasOpenCodingApproval(t),
	}
	if t.Steer != nil && t.Steer.Pending != nil {
		pv := toSteerRecordView(*t.Steer.Pending)
		out.CurrentPending = &pv
		out.CanCancel = true
	}
	blocked := ""
	if err := checkSteerStageAllowed(t); err != nil {
		blocked = err.Error()
		out.CanCancel = false
	}
	dispatchExisting := false
	if in.SteerID != "" {
		if !steerIDPattern.MatchString(in.SteerID) {
			return SteerPreviewView{}, fmt.Errorf("%w: invalid steer_id %q", ErrInvalid, in.SteerID)
		}
		hasMatchingPending := t.Steer != nil && t.Steer.Pending != nil && t.Steer.Pending.ID == in.SteerID
		if mode == runmodel.SteerApplyReplanDispatch {
			// 按 steer_id 预览直接重派发已持久化的待生效调整，绝不当作编辑或恢复。
			dispatchExisting = true
			out.CanApply = blocked == ""
			if !hasMatchingPending {
				if blocked == "" {
					blocked = fmt.Sprintf("pending steer %s not found or already closed", in.SteerID)
				}
				out.CanApply, out.CanCancel = false, false
			}
		} else {
			out.CanEdit = blocked == ""
			if !hasMatchingPending {
				if blocked == "" {
					blocked = fmt.Sprintf("pending steer %s not found or already closed", in.SteerID)
				}
				out.CanEdit, out.CanCancel = false, false
			}
		}
	} else {
		out.CanApply = blocked == ""
		if t.Steer != nil && t.Steer.Pending != nil {
			if blocked == "" {
				blocked = fmt.Sprintf("task already has pending steer %s; edit or cancel it first", t.Steer.Pending.ID)
			}
			out.CanApply = false
		}
	}
	if blocked == "" && mode == runmodel.SteerApplyReplanDispatch {
		if t.Stage != StagePaused {
			blocked = fmt.Sprintf("replan_dispatch requires paused task, current stage is %s", t.Stage)
		} else if !isCodingSOPTask(t) {
			blocked = "replan_dispatch is only for coding_sop tasks; use Resume for plain paused tasks"
		} else if rt.st.ActiveTask != "" {
			blocked = "another run is active in this runtime"
		}
		if blocked != "" {
			out.CanApply = false
		}
	}
	// 预算提醒仍待用户核对时，绝不通过重规划派发擅自继续；只读预览同样明确阻断。
	if blocked == "" && mode == runmodel.SteerApplyReplanDispatch && hasPendingBlockingBudgetAlert(t) {
		blocked = "budget alert pending; resolve or adjust it before replan dispatch"
		out.CanApply = false
	}
	out.EffectiveApplyMode = steerEffectiveApplyMode(t, mode)
	out.StagedForReplanDispatch = steerStagedForReplanDispatch(t, mode)
	out.NextActions = steerNextActions(out.StagedForReplanDispatch)
	out.BlockedReason = strings.TrimPrefix(blocked, "taskruntime: ")

	// 与 ConfirmSteer/EditSteer 共用同一套规范化：差异、校验失败原因与规划元数据完全一致。
	var (
		add, afterGoal, accDigest string
		accStatus                 runmodel.SteerAcceptanceStatus
		normAssertions            []runmodel.AcceptanceAssertion
		normTarget                *runmodel.RuntimeProfile
		err                       error
	)
	if dispatchExisting && t.Steer != nil && t.Steer.Pending != nil && t.Steer.Pending.ID == in.SteerID {
		// 按 steer_id 派发待生效调整：差异直接取自已持久化的待生效记录，不接受内联改写。
		if strings.TrimSpace(in.Addition) != "" || in.TargetRuntime != nil || len(in.Assertions) > 0 {
			if out.BlockedReason == "" {
				out.BlockedReason = "cannot pass inline changes when dispatching existing steer_id; edit it first"
			}
			out.CanApply = false
		}
		p := t.Steer.Pending
		add, afterGoal, normTarget = p.Addition, p.AfterGoal, cloneRuntimeProfilePtr(p.TargetRuntime)
		accStatus, normAssertions, accDigest = p.AcceptanceStatus, runmodel.CloneAcceptanceAssertions(p.Assertions), p.AssertionDigest
	} else {
		add, afterGoal, normTarget, err = rt.normalizeSteerChanges(t, in.Addition, in.TargetRuntime)
		if err != nil {
			if out.BlockedReason == "" {
				out.BlockedReason = strings.TrimPrefix(err.Error(), "taskruntime: ")
			}
			out.CanApply, out.CanEdit = false, false
		} else {
			accStatus, normAssertions, accDigest, err = normalizeSteerAcceptance(add, in.Assertions)
			if err != nil {
				if out.BlockedReason == "" {
					out.BlockedReason = strings.TrimPrefix(err.Error(), "taskruntime: ")
				}
				out.CanApply, out.CanEdit = false, false
			}
		}
	}
	out.Addition, out.AfterGoal, out.TargetRuntime = add, afterGoal, normTarget
	out.AcceptanceStatus, out.Assertions, out.AssertionDigest = accStatus, normAssertions, accDigest
	out.GoalChanged = afterGoal != t.Spec.Goal
	out.RuntimeChanged = normTarget != nil
	out.RequiresReplan, out.EffectiveTiming, out.SafePoint, out.DispatchKind = computeSteerPlanMeta(t, mode)
	return out, nil
}

func lastRunIDOf(t *taskRecord) runmodel.RunID {
	if t.LastRun != nil {
		return t.LastRun.Spec.Run
	}
	return ""
}

// SteerStageBlockReason 返回当前阶段对补充要求/调整操作的阻塞原因；空字符串表示阶段允许。
// 与 checkSteerStageAllowed 使用同一判定，供宿主投影只读状态，不复制一套阶段规则。
func SteerStageBlockReason(stage Stage) string {
	t := &taskRecord{Stage: stage}
	if err := checkSteerStageAllowed(t); err != nil {
		return strings.TrimPrefix(err.Error(), "taskruntime: ")
	}
	return ""
}
