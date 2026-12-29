package taskruntime

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"teda/internal/budget"
	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

const maxBudgetAlertHistory = 64

var budgetAlertIDPattern = regexp.MustCompile(`^ba-[0-9a-f]{16}$`)

// BudgetAlertStatus 是预算提醒记录的封闭生命周期状态。
type BudgetAlertStatus string

const (
	BudgetAlertPending     BudgetAlertStatus = "pending"
	BudgetAlertContinued   BudgetAlertStatus = "continued"
	BudgetAlertExtended    BudgetAlertStatus = "extended"
	BudgetAlertPaused      BudgetAlertStatus = "paused"
	BudgetAlertStopped     BudgetAlertStatus = "stopped"
	BudgetAlertInterrupted BudgetAlertStatus = "interrupted"
)

// Known 报告预算提醒状态是否属于封闭集合。
func (s BudgetAlertStatus) Known() bool {
	switch s {
	case BudgetAlertPending, BudgetAlertContinued, BudgetAlertExtended,
		BudgetAlertPaused, BudgetAlertStopped, BudgetAlertInterrupted:
		return true
	}
	return false
}

// BudgetPolicyUpdate 描述用户对任务 opt-in 预算策略的配置或调整。
// Bind 指定绑定对象：
//   - BudgetBindRun：绑定到当前活跃的 TargetRun，运行结束后自动失效，不泄漏到后续运行；
//   - BudgetBindNextStep：暂存到该任务下一个安全步骤或下一次 Resume/Retry 派发前生效，不打断当前在途步骤；
//   - BudgetBindTask（默认）：绑定到当前任务及其后续步骤。
type BudgetPolicyUpdate struct {
	Bind      runmodel.BudgetBindScope `json:"bind,omitempty"`
	TargetRun runmodel.RunID           `json:"target_run,omitempty"`
	Policy    runmodel.BudgetPolicy    `json:"policy"`
}

// BudgetDecision 是用户对一条待处理预算提醒的显式决定。
// 绑定 AlertID、Run、GrantEpoch（及可选 PolicyRevision）；绝不代答业务审批、不隐式换模型、不启动新目标。
type BudgetDecision struct {
	AlertID        string                 `json:"alert_id"`
	Run            runmodel.RunID         `json:"run,omitempty"`
	GrantEpoch     uint64                 `json:"grant_epoch"`
	PolicyRevision uint64                 `json:"policy_revision,omitempty"`
	Action         runmodel.BudgetAction  `json:"action"`
	Policy         *runmodel.BudgetPolicy `json:"policy,omitempty"`
}

// BudgetAlertView 是单条预算提醒及其解决回执的只读投影，供 backend、TUI 与 Web 共用。
type BudgetAlertView struct {
	ID                string                 `json:"id"`
	Run               runmodel.RunID         `json:"run,omitempty"`
	Step              string                 `json:"step,omitempty"`
	GrantEpoch        uint64                 `json:"grant_epoch"`
	PolicyRevision    uint64                 `json:"policy_revision"`
	Status            BudgetAlertStatus      `json:"status"`
	Blocking          bool                   `json:"blocking,omitempty"`
	Triggers          []budget.TriggerDetail `json:"triggers"`
	ByCurrency        []budget.CurrencyTotal `json:"by_currency,omitempty"`
	ForeignCurrencies []budget.CurrencyTotal `json:"foreign_currencies,omitempty"`
	UnknownAttemptIDs []string               `json:"unknown_attempt_ids,omitempty"`
	UnknownReasons    []string               `json:"unknown_reasons,omitempty"`
	CumulativeWall    time.Duration          `json:"cumulative_wall,omitempty"`
	IdleElapsed       time.Duration          `json:"idle_elapsed,omitempty"`
	CallElapsed       time.Duration          `json:"call_elapsed,omitempty"`
	CreatedAt         time.Time              `json:"created_at"`
	UpdatedAt         time.Time              `json:"updated_at"`
	ResolvedAt        *time.Time             `json:"resolved_at,omitempty"`
	ResolvedAction    runmodel.BudgetAction  `json:"resolved_action,omitempty"`
	ResolvedReason    string                 `json:"resolved_reason,omitempty"`
}

// CallTimingScope 标明 BudgetView.CallElapsed 所对应的真实可观测粒度，绝不倒推虚构单次模型请求。
type CallTimingScope string

const (
	CallTimingScopeNone   CallTimingScope = ""        // 无在途调用或缺少可证明起点
	CallTimingScopeL2Call CallTimingScope = "l2_call" // 受管 L2 执行器单阶段调用（plan/implement/execute）
	CallTimingScopeStep   CallTimingScope = "step"    // 宿主步骤/节点级别（prepare/freeze/verify/SOP 节点）
)

// BudgetView 是任务级预算策略、实时观测、待处理提醒与历史记录的只读投影。
type BudgetView struct {
	PolicyRevision  uint64                   `json:"policy_revision"`
	Policy          *runmodel.BudgetPolicy   `json:"policy,omitempty"`
	PolicyScope     runmodel.BudgetBindScope `json:"policy_scope,omitempty"`
	BoundRun        runmodel.RunID           `json:"bound_run,omitempty"`
	PolicySetAt     time.Time                `json:"policy_set_at,omitempty"`
	NextPolicy      *runmodel.BudgetPolicy   `json:"next_policy,omitempty"`
	NextPolicySetAt time.Time                `json:"next_policy_set_at,omitempty"`
	LastProgressAt  time.Time                `json:"last_progress_at,omitempty"`
	IdleElapsed     time.Duration            `json:"idle_elapsed,omitempty"`
	CallElapsed     time.Duration            `json:"call_elapsed,omitempty"`
	CallScope       CallTimingScope          `json:"call_scope,omitempty"`
	CallPhase       string                   `json:"call_phase,omitempty"`
	CumulativeWall  time.Duration            `json:"cumulative_wall,omitempty"`
	WaitingUser     bool                     `json:"waiting_user,omitempty"`
	PendingAlert    *BudgetAlertView         `json:"pending_alert,omitempty"`
	AlertHistory    []BudgetAlertView        `json:"alert_history,omitempty"`
}

// workerTimingSnapshot 捕获当前 runWorker 上的只读流式活动与阶段信息，用于防过期 run/epoch 串入。
type workerTimingSnapshot struct {
	streamProgressUnixNano int64
	streamActivity         *ActivityView
	phase                  string
}

func snapshotWorkerTiming(w *runWorker) workerTimingSnapshot {
	if w == nil {
		return workerTimingSnapshot{}
	}
	return workerTimingSnapshot{
		streamProgressUnixNano: w.lastStreamProgress.Load(),
		streamActivity:         w.lastStreamActivity.Load(),
		phase:                  w.getBudgetPhase(),
	}
}

// budgetContinueGrant 记录用户对累计时长或截止时间提醒执行“本次继续”时的单次放行范围。
// 它不修改策略与期限，也不永久放行：步骤边界继续仅覆盖当前 (Run, Step) 及其单次执行阶段；
// 在途非阻塞继续仅覆盖当时仍在途的开放阶段，阶段结束或进入下一安全步骤边界即失效。
type budgetContinueGrant struct {
	PolicyRevision uint64         `json:"policy_revision"`
	Run            runmodel.RunID `json:"run"`
	Blocking       bool           `json:"blocking,omitempty"`
	Step           string         `json:"step,omitempty"`
	AttemptIDs     []string       `json:"attempt_ids,omitempty"`
	Cumulative     bool           `json:"cumulative,omitempty"`
	Deadline       bool           `json:"deadline,omitempty"`
}

// budgetState 持久化在 taskRecord.Budget 中；未配置 opt-in 策略时保持 nil。
type budgetState struct {
	PolicyRevision  uint64                   `json:"policy_revision,omitempty"`
	Policy          *runmodel.BudgetPolicy   `json:"policy,omitempty"`
	PolicyScope     runmodel.BudgetBindScope `json:"policy_scope,omitempty"`
	BoundRun        runmodel.RunID           `json:"bound_run,omitempty"`
	PolicySetAt     time.Time                `json:"policy_set_at,omitempty"`
	NextPolicy      *runmodel.BudgetPolicy   `json:"next_policy,omitempty"`
	NextPolicySetAt time.Time                `json:"next_policy_set_at,omitempty"`
	Ack             *budget.ControlAck       `json:"ack,omitempty"`
	ContinueGrant   *budgetContinueGrant     `json:"continue_grant,omitempty"`
	IdleBaselineAt  time.Time                `json:"idle_baseline_at,omitempty"`
	// ProgressAt 只记录 touchBudgetProgress 观测到的真实进展，供只读计时投影使用；
	// 策略生效、继续、续期等仅调整 IdleBaselineAt，绝不写入该字段。
	ProgressAt     time.Time           `json:"progress_at,omitempty"`
	CallBaselineAt time.Time           `json:"call_baseline_at,omitempty"`
	ReportedPhases []string            `json:"reported_phases,omitempty"`
	Pending        *budgetAlertRecord  `json:"pending,omitempty"`
	History        []budgetAlertRecord `json:"history,omitempty"`
}

type budgetAlertRecord struct {
	ID                string                 `json:"id"`
	Run               runmodel.RunID         `json:"run,omitempty"`
	Step              string                 `json:"step,omitempty"`
	GrantEpoch        uint64                 `json:"grant_epoch"`
	PolicyRevision    uint64                 `json:"policy_revision"`
	Status            BudgetAlertStatus      `json:"status"`
	Blocking          bool                   `json:"blocking,omitempty"`
	Triggers          []budget.TriggerDetail `json:"triggers"`
	ByCurrency        []budget.CurrencyTotal `json:"by_currency,omitempty"`
	ForeignCurrencies []budget.CurrencyTotal `json:"foreign_currencies,omitempty"`
	UnknownAttemptIDs []string               `json:"unknown_attempt_ids,omitempty"`
	UnknownReasons    []string               `json:"unknown_reasons,omitempty"`
	CumulativeWall    time.Duration          `json:"cumulative_wall,omitempty"`
	IdleElapsed       time.Duration          `json:"idle_elapsed,omitempty"`
	CallElapsed       time.Duration          `json:"call_elapsed,omitempty"`
	CreatedAt         time.Time              `json:"created_at"`
	UpdatedAt         time.Time              `json:"updated_at"`
	ResolvedAt        *time.Time             `json:"resolved_at,omitempty"`
	ResolvedAction    runmodel.BudgetAction  `json:"resolved_action,omitempty"`
	ResolvedReason    string                 `json:"resolved_reason,omitempty"`
	ResolvedByCommand runmodel.CommandID     `json:"resolved_by_command,omitempty"`
}

func budgetWaiterKey(alertID string) string { return "budget:" + alertID }

func normalizeBudgetPolicy(p runmodel.BudgetPolicy) runmodel.BudgetPolicy {
	if p.Deadline != nil {
		d := p.Deadline.UTC()
		p.Deadline = &d
	}
	return p
}

func initTaskBudget(t *taskRecord, policy *runmodel.BudgetPolicy, runID runmodel.RunID, now time.Time) {
	if policy == nil {
		return
	}
	norm := normalizeBudgetPolicy(*policy)
	scope := norm.Scope
	if scope == "" {
		scope = runmodel.BudgetBindTask
	}
	norm.Scope = scope
	b := &budgetState{
		IdleBaselineAt: now,
	}
	switch scope {
	case runmodel.BudgetBindNextStep:
		b.NextPolicy = norm.Clone()
		b.NextPolicySetAt = now
	case runmodel.BudgetBindRun:
		b.PolicyRevision = 1
		b.Policy = norm.Clone()
		b.PolicyScope = runmodel.BudgetBindRun
		b.BoundRun = runID
		b.PolicySetAt = now
	default:
		b.PolicyRevision = 1
		b.Policy = norm.Clone()
		b.PolicyScope = runmodel.BudgetBindTask
		b.PolicySetAt = now
	}
	t.Budget = b
}

func ensureBudgetState(t *taskRecord, now time.Time, snap workerTimingSnapshot) *budgetState {
	if t.Budget == nil {
		b := &budgetState{}
		if base := effectiveIdleBaselineWithTiming(t, snap); !base.IsZero() {
			b.IdleBaselineAt = base
		} else if hasValidActiveRun(t) {
			b.IdleBaselineAt = now
		}
		if callBase, _, _ := resolveActiveCallBaseline(t, snap, false); !callBase.IsZero() {
			b.CallBaselineAt = callBase
		}
		t.Budget = b
		return t.Budget
	}
	if t.Budget.IdleBaselineAt.IsZero() {
		if base := effectiveIdleBaselineWithTiming(t, snap); !base.IsZero() {
			t.Budget.IdleBaselineAt = base
		} else if hasValidActiveRun(t) {
			t.Budget.IdleBaselineAt = now
		}
	}
	if t.Budget.CallBaselineAt.IsZero() {
		if callBase, _, _ := resolveActiveCallBaseline(t, snap, false); !callBase.IsZero() {
			t.Budget.CallBaselineAt = callBase
		}
	}
	return t.Budget
}

func hasOpenUsageAttempt(t *taskRecord) bool {
	if t == nil || t.Active == nil || t.Ledger == nil {
		return false
	}
	for _, a := range t.Ledger.Attempts() {
		if a.RunID == string(t.Active.Spec.Run) && a.EndedAt == nil {
			return true
		}
	}
	return false
}

func hasActiveInFlightPhase(t *taskRecord, workerPhase string) bool {
	if !hasValidActiveRun(t) {
		return false
	}
	if hasOpenUsageAttempt(t) {
		return true
	}
	if taskWaitingUser(t) {
		return false
	}
	if workerPhase != "" && workerPhase != "approve" {
		return true
	}
	return t.Stage == StageFreezing || t.Stage == StageVerifying
}

func touchBudgetProgress(t *taskRecord, at time.Time) {
	if t == nil || t.Budget == nil || at.IsZero() {
		return
	}
	if at.After(t.Budget.IdleBaselineAt) || t.Budget.IdleBaselineAt.IsZero() {
		t.Budget.IdleBaselineAt = at
	}
	if at.After(t.Budget.ProgressAt) || t.Budget.ProgressAt.IsZero() {
		t.Budget.ProgressAt = at
	}
}

func touchBudgetPhaseStart(t *taskRecord, at time.Time) {
	if t == nil || t.Budget == nil || at.IsZero() {
		return
	}
	touchBudgetProgress(t, at)
	t.Budget.CallBaselineAt = at
}

func markBudgetPhaseReported(t *taskRecord, attemptID string) {
	if t == nil || t.Budget == nil || attemptID == "" {
		return
	}
	if !slices.Contains(t.Budget.ReportedPhases, attemptID) {
		t.Budget.ReportedPhases = append(t.Budget.ReportedPhases, attemptID)
	}
}

func toControlPolicy(p *runmodel.BudgetPolicy) budget.ControlPolicy {
	if p == nil {
		return budget.ControlPolicy{}
	}
	cp := budget.ControlPolicy{
		Enabled: p.Enabled,
		Cost: budget.CostPolicy{
			Enabled:     p.CostEnabled,
			Currency:    p.Currency,
			LimitMicros: p.CostLimitMicros,
		},
		Time: budget.TimeBudget{
			CallTimeout:   p.CallTimeout,
			IdleTimeout:   p.IdleTimeout,
			MaxCumulative: p.MaxCumulative,
		},
	}
	if p.Deadline != nil {
		d := p.Deadline.UTC()
		cp.Time.Deadline = &d
	}
	return cp
}

func isTimingActiveStage(stage Stage) bool {
	switch stage {
	case StageStarting, StageRunning, StageFreezing, StageVerifying:
		return true
	default:
		return false
	}
}

func hasValidActiveRun(t *taskRecord) bool {
	if t == nil || t.Active == nil || !isTimingActiveStage(t.Stage) {
		return false
	}
	if t.Active.Spec.Run == "" || t.Active.Spec.GrantEpoch == 0 {
		return false
	}
	if t.GrantEpoch != 0 && t.Active.Spec.GrantEpoch != t.GrantEpoch {
		return false
	}
	return true
}

func hasOpenActivePermission(t *taskRecord) bool {
	if t == nil || t.Active == nil {
		return false
	}
	runID := t.Active.Spec.Run
	epoch := t.Active.Spec.GrantEpoch
	for i := range t.Pending {
		p := &t.Pending[i]
		if p.Decision != nil || p.Reason != "" {
			continue
		}
		if p.Request.Run == runID && p.Request.GrantEpoch == epoch {
			return true
		}
	}
	return false
}

func hasActiveBlockingBudgetAlert(t *taskRecord) bool {
	if t == nil || t.Active == nil || t.Budget == nil || t.Budget.Pending == nil || !t.Budget.Pending.Blocking {
		return false
	}
	p := t.Budget.Pending
	return p.Run == t.Active.Spec.Run &&
		p.GrantEpoch == t.Active.Spec.GrantEpoch &&
		p.PolicyRevision == t.Budget.PolicyRevision
}

func taskWaitingUser(t *taskRecord) bool {
	if t == nil {
		return false
	}
	if t.Stage == StagePendingReview {
		if t.AcceptanceReview != nil && t.AcceptanceReview.Status == runmodel.SteerReviewPending {
			return true
		}
		if open, _ := openPermissions(t); open > 0 {
			return true
		}
		return false
	}
	if !hasValidActiveRun(t) {
		return false
	}
	if hasOpenActivePermission(t) {
		return true
	}
	// Coding SOP 的审批节点运行期间是在等待审批决定（含宿主注入审批器），
	// 不是受管在途调用，也不是可计入无进展的模型活动。
	if isCodingSOPApproveRunning(t) {
		return true
	}
	return hasActiveBlockingBudgetAlert(t)
}

func isForwardStageChangedText(text string) bool {
	switch {
	case text == "starting",
		text == "verified",
		strings.HasPrefix(text, "retry attempt "),
		strings.HasPrefix(text, "resume attempt "),
		strings.HasPrefix(text, "replan attempt "),
		strings.HasPrefix(text, "steered attempt "),
		strings.HasPrefix(text, "prepared private copy"),
		strings.HasPrefix(text, "executor launched "),
		strings.HasPrefix(text, "executor claimed complete"),
		strings.HasPrefix(text, "succeeded"),
		strings.HasPrefix(text, "pending_review:"):
		return true
	case strings.HasPrefix(text, "candidate ") && strings.Contains(text, "frozen; verifying"):
		return true
	default:
		return false
	}
}

func isProgressEvent(e eventRecord) bool {
	switch e.Kind {
	case string(runmodel.EventRunStarted),
		string(runmodel.EventRunEnded),
		string(runmodel.EventCommandStarted),
		string(runmodel.EventCommandFinished),
		string(runmodel.EventAssistantText),
		string(runmodel.EventNativeSubagent),
		EventPermissionResolved:
		return true
	case EventSOPStep:
		return strings.Contains(e.Text, "] passed (") || strings.Contains(e.Text, "] skipped (")
	case EventStageChanged:
		return isForwardStageChangedText(e.Text)
	default:
		return false
	}
}

func effectiveIdleBaseline(t *taskRecord, streamProgressUnixNano int64) time.Time {
	return effectiveIdleBaselineWithTiming(t, workerTimingSnapshot{streamProgressUnixNano: streamProgressUnixNano})
}

func effectiveIdleBaselineWithTiming(t *taskRecord, snap workerTimingSnapshot) time.Time {
	return effectiveIdleBaselineForEval(t, snap, true)
}

// effectiveIdleBaselineForProjection 只按当前绑定 run/epoch 的可信活动证据推导最近一次真实进展时间，
// 绝不把策略设置、继续、关闭等提醒参考时点当作真实进展。确无证据返回零值。
func effectiveIdleBaselineForProjection(t *taskRecord, snap workerTimingSnapshot) time.Time {
	return effectiveIdleBaselineForEval(t, snap, false)
}

// effectiveIdleBaselineForEval 基于当前绑定 run/epoch 的可信事件、流式活动、SOP 节点、用量账本
// 以及可选的显式预算基线，推导最近一次有效进展时间。绝不采信过期 run/epoch 或非进展事件，确无证据返回零值。
// includePolicyBaseline 仅供预算提醒评估保留策略宽限与继续确认语义；只读计时投影必须传 false。
func effectiveIdleBaselineForEval(t *taskRecord, snap workerTimingSnapshot, includePolicyBaseline bool) time.Time {
	if t == nil {
		return time.Time{}
	}
	cur := t.Active
	if cur == nil {
		cur = t.LastRun
	}
	if cur == nil || cur.Spec.Run == "" || cur.Spec.GrantEpoch == 0 {
		return time.Time{}
	}
	runID := cur.Spec.Run
	epoch := cur.Spec.GrantEpoch
	runStarted := cur.Started
	activeValid := hasValidActiveRun(t)

	var best time.Time
	consider := func(at time.Time) {
		if at.IsZero() {
			return
		}
		if !runStarted.IsZero() && at.Before(runStarted) {
			return
		}
		if best.IsZero() || at.After(best) {
			best = at
		}
	}

	// 1. 显式预算基线（仅活跃运行生效，避免暂停/终态后调整策略覆盖历史最后进展时间）。
	// 该基线是提醒评估的宽限/继续参考时点，不是真实进展；只读投影只采信其中由真实进展写入的部分。
	if activeValid && t.Budget != nil {
		if includePolicyBaseline && !t.Budget.IdleBaselineAt.IsZero() {
			consider(t.Budget.IdleBaselineAt)
		}
		if !includePolicyBaseline && !t.Budget.ProgressAt.IsZero() {
			consider(t.Budget.ProgressAt)
		}
	}

	// 2. 持久化且绑定当前 run/epoch 的最近可见活动（tool / assistant / subagent）
	if t.LastActivity != nil && t.LastActivity.Kind != "" &&
		t.LastActivity.Run == string(runID) && t.LastActivity.GrantEpoch == epoch {
		consider(t.LastActivity.At)
	}

	// 3. 活跃运行中的实时流式活动（如 plan 阶段）；若携带 run/epoch 但不匹配则严格丢弃。
	if activeValid {
		if snap.streamActivity != nil {
			if snap.streamActivity.Kind != "" &&
				snap.streamActivity.Run == string(runID) &&
				snap.streamActivity.GrantEpoch == epoch {
				consider(snap.streamActivity.At)
			}
		} else if snap.streamProgressUnixNano > 0 {
			consider(time.Unix(0, snap.streamProgressUnixNano))
		}
	}

	// 4. 持久化事件流中绑定当前 run/epoch 的可信进展事件（排除告警、恢复、失败、撤权等非进展记录）
	for i := len(t.Events) - 1; i >= 0; i-- {
		e := t.Events[i]
		if e.Run != runID || e.Epoch != epoch {
			continue
		}
		if isProgressEvent(e) {
			consider(e.At)
		}
	}

	// 5. Coding SOP 节点推进记录（approve 节点开始代表等待用户，仅统计其完成时刻）
	if t.CodingSOP != nil {
		for _, n := range t.CodingSOP.Nodes {
			if n.ID != "approve" {
				consider(n.StartedAt)
			}
			if n.Status == codingsop.NodeStatusPassed && !n.StartedAt.IsZero() && n.Duration > 0 {
				consider(n.StartedAt.Add(n.Duration))
			}
		}
	}

	// 6. 当前 run 在用量账本中的真实阶段启动时间（不把取消/暂停关闭的 EndedAt 当作有效进展）
	if t.Ledger != nil {
		runIDStr := string(runID)
		for _, a := range t.Ledger.Attempts() {
			if a.RunID == runIDStr {
				consider(a.StartedAt)
			}
		}
	}

	return best
}

func activeOpenUsageAttempt(t *taskRecord) (budget.Attempt, bool) {
	if t == nil || t.Active == nil || t.Ledger == nil || t.Active.Spec.Run == "" {
		return budget.Attempt{}, false
	}
	runID := string(t.Active.Spec.Run)
	runStarted := t.Active.Started
	var primary budget.Attempt
	var hasPrimary bool
	var fallback budget.Attempt
	var hasFallback bool
	for _, a := range t.Ledger.Attempts() {
		if a.RunID != runID || a.EndedAt != nil || a.StartedAt.IsZero() {
			continue
		}
		if !runStarted.IsZero() && a.StartedAt.Before(runStarted) {
			continue
		}
		if a.ParentAttemptID == "" {
			if !hasPrimary || a.StartedAt.After(primary.StartedAt) {
				primary = a
				hasPrimary = true
			}
		} else {
			if !hasFallback || a.StartedAt.After(fallback.StartedAt) {
				fallback = a
				hasFallback = true
			}
		}
	}
	if hasPrimary {
		return primary, true
	}
	if hasFallback {
		return fallback, true
	}
	return budget.Attempt{}, false
}

func activeRunningSOPNode(t *taskRecord) (codingsop.NodeTrace, bool) {
	if t == nil || t.Active == nil || t.CodingSOP == nil {
		return codingsop.NodeTrace{}, false
	}
	runStarted := t.Active.Started
	var best codingsop.NodeTrace
	var found bool
	for _, n := range t.CodingSOP.Nodes {
		if n.Status != codingsop.NodeStatusRunning || n.StartedAt.IsZero() {
			continue
		}
		if !runStarted.IsZero() && n.StartedAt.Before(runStarted) {
			continue
		}
		if !found || n.StartedAt.After(best.StartedAt) {
			best = n
			found = true
		}
	}
	if !found || best.ID == "approve" {
		return codingsop.NodeTrace{}, false
	}
	return best, true
}

func isCodingSOPApproveRunning(t *taskRecord) bool {
	if t == nil || t.CodingSOP == nil {
		return false
	}
	for _, n := range t.CodingSOP.Nodes {
		if n.Status == codingsop.NodeStatusRunning && n.ID == "approve" {
			return true
		}
	}
	return false
}

func activeStandardStepBaseline(t *taskRecord, workerPhase string) (time.Time, string, bool) {
	if t == nil || t.Active == nil || t.CodingSOP != nil {
		return time.Time{}, "", false
	}
	runID := t.Active.Spec.Run
	epoch := t.Active.Spec.GrantEpoch
	runStarted := t.Active.Started
	switch t.Stage {
	case StageFreezing:
		for i := len(t.Events) - 1; i >= 0; i-- {
			e := t.Events[i]
			if e.Run == runID && e.Epoch == epoch && e.Kind == EventStageChanged &&
				strings.HasPrefix(e.Text, "executor claimed complete") && !e.At.IsZero() {
				if runStarted.IsZero() || !e.At.Before(runStarted) {
					return e.At, "freeze", true
				}
			}
		}
	case StageVerifying:
		for i := len(t.Events) - 1; i >= 0; i-- {
			e := t.Events[i]
			if e.Run == runID && e.Epoch == epoch && e.Kind == EventStageChanged &&
				strings.HasPrefix(e.Text, "candidate ") && strings.Contains(e.Text, "frozen; verifying") && !e.At.IsZero() {
				if runStarted.IsZero() || !e.At.Before(runStarted) {
					return e.At, "verify", true
				}
			}
		}
	case StageStarting:
		if !t.Active.Prepared && workerPhase == "prepare" && !runStarted.IsZero() {
			return runStarted, "prepare", true
		}
	}
	return time.Time{}, "", false
}

func fallbackActiveStepPhase(t *taskRecord, workerPhase string) string {
	if p := strings.TrimSpace(workerPhase); p != "" && p != "approve" {
		return p
	}
	if t == nil {
		return ""
	}
	switch t.Stage {
	case StageFreezing:
		return "freeze"
	case StageVerifying:
		return "verify"
	case StageStarting:
		if t.Active != nil && !t.Active.Prepared {
			return "prepare"
		}
	}
	return ""
}

// resolveActiveCallBaseline 推导当前活跃 run 真实在途单次调用的可证明起点与粒度。
// 优先采用受管 L2 调用级别（open Ledger attempt），其次采用明确运行中的步骤/节点级别；
// 绝不拿累计墙钟伪装单次调用，也不倒推虚构模型单次请求，确无数据返回零值与 CallTimingScopeNone。
func resolveActiveCallBaseline(
	t *taskRecord,
	snap workerTimingSnapshot,
	forPolicyEval bool,
) (time.Time, CallTimingScope, string) {
	if !hasValidActiveRun(t) {
		return time.Time{}, CallTimingScopeNone, ""
	}
	if hasActiveBlockingBudgetAlert(t) {
		return time.Time{}, CallTimingScopeNone, ""
	}
	runStarted := t.Active.Started
	openAttempt, hasOpenAttempt := activeOpenUsageAttempt(t)

	// 等待用户答复期间（如 approve 节点、或未配置 CallTimeout 时的业务权限等待）不错误累加单次调用时长；
	// 若用户显式启用了 CallTimeout 策略且该调用已有策略计时基线，保留显式策略语义。
	if taskWaitingUser(t) {
		// 只读投影在等待用户期间绝无在途受管调用，不得把策略提醒基线伪装成调用已用时。
		if !forPolicyEval {
			return time.Time{}, CallTimingScopeNone, ""
		}
		pol := activePolicyForTask(t)
		explicitCallTimeout := pol != nil && pol.Enabled && pol.CallTimeout > 0
		if !explicitCallTimeout {
			return time.Time{}, CallTimingScopeNone, ""
		}
		if t.Budget == nil || t.Budget.CallBaselineAt.IsZero() {
			return time.Time{}, CallTimingScopeNone, ""
		}
		if !runStarted.IsZero() && t.Budget.CallBaselineAt.Before(runStarted) {
			return time.Time{}, CallTimingScopeNone, ""
		}
		if hasOpenAttempt {
			return t.Budget.CallBaselineAt, CallTimingScopeL2Call, openAttempt.PhaseID
		}
		return t.Budget.CallBaselineAt, CallTimingScopeStep, fallbackActiveStepPhase(t, snap.phase)
	}

	var naturalBase time.Time
	var scope CallTimingScope
	var phase string

	if hasOpenAttempt {
		naturalBase = openAttempt.StartedAt
		scope = CallTimingScopeL2Call
		phase = openAttempt.PhaseID
	} else if node, ok := activeRunningSOPNode(t); ok {
		naturalBase = node.StartedAt
		scope = CallTimingScopeStep
		phase = node.ID
	} else if t.CodingSOP == nil {
		if stepBase, stepPhase, ok := activeStandardStepBaseline(t, snap.phase); ok {
			naturalBase = stepBase
			scope = CallTimingScopeStep
			phase = stepPhase
		}
	}

	// 显式策略基线只用于提醒评估的宽限/继续参考，绝不能覆盖已证实的真实在途调用起点。
	// 只读投影缺少真实证据时保持未知，绝不把提醒起算点当作调用起点。
	if t.Budget != nil && !t.Budget.CallBaselineAt.IsZero() {
		cb := t.Budget.CallBaselineAt
		if runStarted.IsZero() || !cb.Before(runStarted) {
			if naturalBase.IsZero() {
				if !forPolicyEval {
					// 只读投影缺少真实在途证据时保持未知，绝不把提醒起算点当作调用起点。
					return time.Time{}, CallTimingScopeNone, ""
				}
				if isCodingSOPApproveRunning(t) || snap.phase == "approve" {
					return time.Time{}, CallTimingScopeNone, ""
				}
				return cb, CallTimingScopeStep, fallbackActiveStepPhase(t, snap.phase)
			}
			if forPolicyEval && cb.After(naturalBase) {
				naturalBase = cb
			}
		}
	}

	if naturalBase.IsZero() {
		return time.Time{}, CallTimingScopeNone, ""
	}
	return naturalBase, scope, phase
}

func resolveActiveCallTiming(
	t *taskRecord,
	now time.Time,
	snap workerTimingSnapshot,
	forPolicyEval bool,
) (time.Duration, CallTimingScope, string) {
	baseline, scope, phase := resolveActiveCallBaseline(t, snap, forPolicyEval)
	if baseline.IsZero() || now.IsZero() {
		return 0, CallTimingScopeNone, ""
	}
	if !now.After(baseline) {
		return 0, scope, phase
	}
	return now.Sub(baseline), scope, phase
}

func unreportedInFlightAttempts(t *taskRecord) []string {
	if t == nil || t.Ledger == nil || t.Budget == nil {
		return nil
	}
	var out []string
	for _, a := range t.Ledger.Attempts() {
		if a.EndedAt != nil {
			continue
		}
		if slices.Contains(t.Budget.ReportedPhases, a.ID) {
			continue
		}
		if a.Usage.Input.Kind == budget.EvidenceUnknown &&
			a.Usage.Output.Kind == budget.EvidenceUnknown &&
			a.Usage.Input.Reason == defaultUnreportedUsageReason &&
			a.Usage.Output.Reason == defaultUnreportedUsageReason {
			out = append(out, a.ID)
		}
	}
	return out
}

func buildControlObservation(t *taskRecord, now time.Time, snap workerTimingSnapshot) budget.ControlObservation {
	obs := budget.ControlObservation{
		Time: budget.TimeObservation{Now: now},
	}
	if t == nil || t.Budget == nil {
		return obs
	}
	if t.Budget.Ack != nil && t.Budget.Ack.PolicyRevision == t.Budget.PolicyRevision {
		obs.Ack = t.Budget.Ack
	}
	if hasValidActiveRun(t) {
		// 只读投影口径：真实最近进展时刻，绝不采用策略窗口/继续确认的参考时点；等待用户期间同样保留事实。
		obs.Time.LastProgressAt = effectiveIdleBaselineForProjection(t, snap)
		if !taskWaitingUser(t) {
			if base := effectiveIdleBaselineWithTiming(t, snap); !base.IsZero() && now.After(base) {
				obs.Time.IdleElapsed = now.Sub(base)
				// 提醒口径：本段策略计时窗口的起点（策略生效/延长、继续或运行切换后重新计时）。
				obs.Time.IdleWindowStartedAt = base
			}
		}
	}
	if callElapsed, _, _ := resolveActiveCallTiming(t, now, snap, true); callElapsed > 0 {
		obs.Time.CallElapsed = callElapsed
	}
	obs.IgnoreUnreportedInFlight = unreportedInFlightAttempts(t)
	return obs
}

func activePolicyForTask(t *taskRecord) *runmodel.BudgetPolicy {
	if t == nil || t.Budget == nil || t.Budget.Policy == nil {
		return nil
	}
	if t.Budget.PolicyScope == runmodel.BudgetBindRun {
		if t.Active == nil || t.Active.Spec.Run != t.Budget.BoundRun {
			return nil
		}
	}
	return t.Budget.Policy
}

// budgetFilterForScope 按策略绑定作用域构造账本筛选器：
//   - BudgetBindRun 仅统计当前绑定运行，绝不混入同任务历史 run 的消耗与墙钟；
//   - BudgetBindTask 统计该任务下全部运行的累计消耗与墙钟，绝不少计。
func budgetFilterForScope(t *taskRecord, scope runmodel.BudgetBindScope, boundRun runmodel.RunID) budget.Filter {
	if t == nil {
		return budget.Filter{}
	}
	f := budget.Filter{GoalID: t.GoalID}
	if scope == runmodel.BudgetBindRun && boundRun != "" {
		f.RunID = string(boundRun)
	}
	return f
}

func activeBudgetFilter(t *taskRecord) budget.Filter {
	if t == nil {
		return budget.Filter{}
	}
	if t.Budget != nil && t.Budget.PolicyScope == runmodel.BudgetBindRun && t.Budget.BoundRun != "" {
		if t.Active != nil && t.Active.Spec.Run == t.Budget.BoundRun {
			return budget.Filter{GoalID: t.GoalID, RunID: string(t.Budget.BoundRun)}
		}
	}
	return budget.Filter{GoalID: t.GoalID}
}

func hasOpenUsageAttemptForFilter(t *taskRecord, filter budget.Filter) bool {
	if t == nil || t.Ledger == nil {
		return false
	}
	for _, a := range t.Ledger.Attempts() {
		if a.EndedAt != nil {
			continue
		}
		if filter.GoalID != "" && a.GoalID != filter.GoalID {
			continue
		}
		if filter.RunID != "" && a.RunID != filter.RunID {
			continue
		}
		if filter.PhaseID != "" && a.PhaseID != filter.PhaseID {
			continue
		}
		return true
	}
	return false
}

func openUsageAttemptIDs(t *taskRecord, run runmodel.RunID) []string {
	if t == nil || t.Ledger == nil || run == "" {
		return nil
	}
	var out []string
	for _, a := range t.Ledger.Attempts() {
		if a.RunID == string(run) && a.EndedAt == nil {
			out = append(out, a.ID)
		}
	}
	return out
}

func clearBudgetContinueForPhase(t *taskRecord, run runmodel.RunID, phase, attemptID string) {
	if t == nil || t.Budget == nil || t.Budget.ContinueGrant == nil {
		return
	}
	g := t.Budget.ContinueGrant
	if g.Run != run {
		return
	}
	if g.Step == phase || (attemptID != "" && slices.Contains(g.AttemptIDs, attemptID)) {
		t.Budget.ContinueGrant = nil
	}
}

func continueGrantCovers(t *taskRecord, forBlockingGate bool, step string) (coverCumulative, coverDeadline bool) {
	if t == nil || t.Budget == nil || t.Budget.ContinueGrant == nil || t.Active == nil {
		return false, false
	}
	g := t.Budget.ContinueGrant
	if g.PolicyRevision != t.Budget.PolicyRevision || g.Run != t.Active.Spec.Run {
		return false, false
	}
	if forBlockingGate {
		if g.Blocking && g.Step != "" && g.Step == step {
			return g.Cumulative, g.Deadline
		}
		return false, false
	}
	if g.Blocking {
		if g.Step != "" && (step == "" || step == g.Step || step == "check" || step == "policy_update") {
			return g.Cumulative, g.Deadline
		}
		return false, false
	}
	if len(g.AttemptIDs) == 0 {
		return g.Cumulative, g.Deadline
	}
	openIDs := openUsageAttemptIDs(t, t.Active.Spec.Run)
	for _, id := range g.AttemptIDs {
		if slices.Contains(openIDs, id) {
			return g.Cumulative, g.Deadline
		}
	}
	return false, false
}

// evaluateTaskBudget 仅做纯评估（不修改状态），使用已有 Ledger 证据、策略对应作用域与当前时钟。
func evaluateTaskBudget(t *taskRecord, now time.Time, snap workerTimingSnapshot) (budget.ControlEvaluation, error) {
	pol := activePolicyForTask(t)
	ctrl := toControlPolicy(pol)
	obs := buildControlObservation(t, now, snap)
	return budget.EvaluateControl(ctrl, t.Ledger, activeBudgetFilter(t), obs)
}

// evaluateTaskBudgetForContext 在纯评估基础上叠加“本次继续”单步/单阶段放行（不修改持久化水位基线）。
func evaluateTaskBudgetForContext(t *taskRecord, now time.Time, snap workerTimingSnapshot, forBlockingGate bool, step string) (budget.ControlEvaluation, error) {
	pol := activePolicyForTask(t)
	ctrl := toControlPolicy(pol)
	filter := activeBudgetFilter(t)
	obs := buildControlObservation(t, now, snap)
	coverCum, coverDL := continueGrantCovers(t, forBlockingGate, step)
	if coverCum || coverDL {
		var ackCopy budget.ControlAck
		if obs.Ack != nil {
			ackCopy = *obs.Ack
			if len(obs.Ack.AckUnknownAttemptIDs) > 0 {
				ackCopy.AckUnknownAttemptIDs = slices.Clone(obs.Ack.AckUnknownAttemptIDs)
			}
			if len(obs.Ack.AckForeignTotals) > 0 {
				ackCopy.AckForeignTotals = cloneBudgetCurrencyTotals(obs.Ack.AckForeignTotals)
			}
		} else if t != nil && t.Budget != nil {
			ackCopy.PolicyRevision = t.Budget.PolicyRevision
		}
		if coverCum {
			ackCopy.AckCumulative = true
			var wall time.Duration
			if t != nil && t.Ledger != nil {
				if d, err := t.Ledger.WallClock(now, filter); err == nil {
					wall = d
				}
			}
			if pol != nil && pol.MaxCumulative > wall {
				wall = pol.MaxCumulative
			}
			if wall > ackCopy.AckCumulativeWall {
				ackCopy.AckCumulativeWall = wall
			}
		}
		if coverDL {
			ackCopy.AckDeadline = true
			if !now.IsZero() && (ackCopy.AckDeadlineAt.IsZero() || now.After(ackCopy.AckDeadlineAt)) {
				ackCopy.AckDeadlineAt = now
			}
		}
		obs.Ack = &ackCopy
	}
	return budget.EvaluateControl(ctrl, t.Ledger, filter, obs)
}

// promoteNextPolicyLocked 在安全步骤边界把暂存的 NextPolicy 晋升为当前生效策略，
// 同时关闭旧策略修订下的任何待处理提醒并清空旧确认基线，防止旧决定作用于新策略。
func (rt *Runtime) promoteNextPolicyLocked(st *persisted, t *taskRecord, step string, now time.Time) (bool, error) {
	if t == nil || t.Budget == nil || t.Budget.NextPolicy == nil {
		return false, nil
	}
	next := t.Budget.NextPolicy.Clone()
	scope := next.Scope
	var boundRun runmodel.RunID
	if scope == runmodel.BudgetBindRun && t.Active != nil {
		boundRun = t.Active.Spec.Run
	} else {
		scope = runmodel.BudgetBindTask
	}
	next.Scope = scope
	nextRev := t.Budget.PolicyRevision + 1
	if t.Budget.Pending != nil {
		rt.closeBudgetAlert(t, BudgetAlertInterrupted, "", fmt.Sprintf("superseded by next-step policy rev %d", nextRev), now)
	}
	t.Budget.Policy = next
	t.Budget.PolicyScope = scope
	t.Budget.BoundRun = boundRun
	t.Budget.PolicyRevision = nextRev
	t.Budget.PolicySetAt = now
	t.Budget.NextPolicy = nil
	t.Budget.NextPolicySetAt = time.Time{}
	t.Budget.Ack = nil
	t.Budget.ContinueGrant = nil
	t.Budget.IdleBaselineAt = now
	t.UpdatedAt = now
	var runID runmodel.RunID
	if t.Active != nil {
		runID = t.Active.Spec.Run
	}
	msg := fmt.Sprintf("next-step budget policy activated at step %s (policy_rev=%d enabled=%v)", step, t.Budget.PolicyRevision, next.Enabled)
	if err := rt.appendEvent(st, t, runID, t.GrantEpoch, EventBudgetPolicyUpdated, msg); err != nil {
		return false, err
	}
	return true, nil
}

// recordOrMergeBudgetAlertLocked 根据评估结果在事务内创建、刷新或收拢待处理预算提醒。
// 同一次策略修订下的非阻塞提醒按当前真实触发实时同步（移除已过期触发，全部消除时自动收拢）；
// 旧策略修订下的待处理提醒绝不沿用或合并到新策略。返回 (alertID, timeStopReason, err)。
func (rt *Runtime) recordOrMergeBudgetAlertLocked(
	st *persisted,
	t *taskRecord,
	step string,
	blocking bool,
	now time.Time,
	streamProgressUnixNano int64,
) (string, string, error) {
	snap := workerTimingSnapshot{streamProgressUnixNano: streamProgressUnixNano}
	if t != nil {
		if w := rt.workers[t.ID]; w != nil {
			live := snapshotWorkerTiming(w)
			snap.streamActivity = live.streamActivity
			snap.phase = live.phase
			if live.streamProgressUnixNano > snap.streamProgressUnixNano {
				snap.streamProgressUnixNano = live.streamProgressUnixNano
			}
		}
	}
	return rt.recordOrMergeBudgetAlertWithTimingLocked(st, t, step, blocking, now, snap)
}

func (rt *Runtime) recordOrMergeBudgetAlertWithTimingLocked(
	st *persisted,
	t *taskRecord,
	step string,
	blocking bool,
	now time.Time,
	snap workerTimingSnapshot,
) (string, string, error) {
	if !hasValidActiveRun(t) {
		return "", "", nil
	}
	if t.Budget != nil && t.Budget.Pending != nil {
		// 策略修订已变化时，旧修订提醒立即作废收拢，绝不与新策略合并。
		if t.Budget.Pending.PolicyRevision != t.Budget.PolicyRevision {
			rt.closeBudgetAlert(t, BudgetAlertInterrupted, "", fmt.Sprintf("superseded by policy rev %d", t.Budget.PolicyRevision), now)
			t.UpdatedAt = now
		} else if t.Budget.Pending.Blocking {
			// 同一策略修订下已阻塞等待用户显式决定的提醒，保持等待态不被只读复查误清或误触发硬停。
			return t.Budget.Pending.ID, "", nil
		}
	}
	pol := activePolicyForTask(t)
	if pol == nil || !pol.Enabled {
		if t.Budget != nil && t.Budget.Pending != nil {
			oldID := t.Budget.Pending.ID
			rt.closeBudgetAlert(t, BudgetAlertInterrupted, "", "budget policy disabled or expired", now)
			t.UpdatedAt = now
			if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventBudgetResolved, fmt.Sprintf("budget alert %s cleared: policy disabled or expired", oldID)); err != nil {
				return "", "", err
			}
		}
		return "", "", nil
	}
	eval, err := evaluateTaskBudgetForContext(t, now, snap, blocking, step)
	if err != nil {
		return "", "", err
	}
	if !eval.Triggered {
		if t.Budget != nil && t.Budget.Pending != nil {
			oldID := t.Budget.Pending.ID
			rt.closeBudgetAlert(t, BudgetAlertInterrupted, "", "budget triggers cleared by newer evidence", now)
			t.UpdatedAt = now
			if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventBudgetResolved, fmt.Sprintf("budget alert %s cleared: triggers no longer active", oldID)); err != nil {
				return "", "", err
			}
		}
		return "", "", nil
	}

	var timeStopReason string
	if pol.StopInFlightOnTimeLimit && !blocking {
		if reason := hardTimeStopReason(eval); reason != "" {
			timeStopReason = reason
		}
	}

	if t.Budget.Pending != nil {
		prev := t.Budget.Pending
		changed := !sameTriggerKinds(prev.Triggers, eval.Triggers)
		prev.Triggers = slices.Clone(eval.Triggers)
		prev.ByCurrency = cloneBudgetCurrencyTotals(eval.ByCurrency)
		prev.ForeignCurrencies = cloneBudgetCurrencyTotals(eval.ForeignCurrencies)
		prev.UnknownAttemptIDs = slices.Clone(eval.UnknownAttemptIDs)
		prev.UnknownReasons = slices.Clone(eval.UnknownReasons)
		prev.CumulativeWall = eval.CumulativeWall
		prev.IdleElapsed = eval.IdleElapsed
		prev.CallElapsed = eval.CallElapsed
		if blocking && !prev.Blocking {
			prev.Blocking = true
			if step != "" {
				prev.Step = step
			}
			changed = true
		}
		if changed {
			prev.UpdatedAt = now
			t.UpdatedAt = now
			if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventBudgetAlert, formatBudgetAlertEvent(prev)); err != nil {
				return "", "", err
			}
		}
		return prev.ID, timeStopReason, nil
	}

	alertID, err := newID("ba")
	if err != nil {
		return "", "", err
	}
	rec := &budgetAlertRecord{
		ID:                alertID,
		Run:               t.Active.Spec.Run,
		Step:              step,
		GrantEpoch:        t.GrantEpoch,
		PolicyRevision:    t.Budget.PolicyRevision,
		Status:            BudgetAlertPending,
		Blocking:          blocking,
		Triggers:          slices.Clone(eval.Triggers),
		ByCurrency:        cloneBudgetCurrencyTotals(eval.ByCurrency),
		ForeignCurrencies: cloneBudgetCurrencyTotals(eval.ForeignCurrencies),
		UnknownAttemptIDs: slices.Clone(eval.UnknownAttemptIDs),
		UnknownReasons:    slices.Clone(eval.UnknownReasons),
		CumulativeWall:    eval.CumulativeWall,
		IdleElapsed:       eval.IdleElapsed,
		CallElapsed:       eval.CallElapsed,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	t.Budget.Pending = rec
	t.UpdatedAt = now
	if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventBudgetAlert, formatBudgetAlertEvent(rec)); err != nil {
		return "", "", err
	}
	return rec.ID, timeStopReason, nil
}

func hardTimeStopReason(eval budget.ControlEvaluation) string {
	var parts []string
	for _, tr := range eval.Triggers {
		switch tr.Kind {
		case budget.TriggerCallTimeout, budget.TriggerCumulativeTime, budget.TriggerDeadline:
			parts = append(parts, string(tr.Kind)+": "+tr.Summary)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "; ")
}

func sameTriggerKinds(a, b []budget.TriggerDetail) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Kind != b[i].Kind {
			return false
		}
	}
	return true
}

func formatBudgetAlertEvent(rec *budgetAlertRecord) string {
	kinds := make([]string, len(rec.Triggers))
	for i, tr := range rec.Triggers {
		kinds[i] = string(tr.Kind)
	}
	mode := "advisory"
	if rec.Blocking {
		mode = "step_boundary_paused"
	}
	return fmt.Sprintf("budget alert %s (%s step=%s policy_rev=%d): %s", rec.ID, mode, rec.Step, rec.PolicyRevision, strings.Join(kinds, ","))
}

// closeBudgetAlert 在取消、暂停、重启或运行结束时收拢当前待处理预算提醒并唤醒等待者。
func (rt *Runtime) closeBudgetAlert(t *taskRecord, status BudgetAlertStatus, cmd runmodel.CommandID, reason string, now time.Time) {
	if t == nil || t.Budget == nil || t.Budget.Pending == nil {
		return
	}
	rec := *t.Budget.Pending
	rec.Status = status
	rec.Blocking = false
	rec.UpdatedAt = now
	resolvedAt := now
	rec.ResolvedAt = &resolvedAt
	rec.ResolvedReason = reason
	rec.ResolvedByCommand = cmd
	switch status {
	case BudgetAlertContinued:
		rec.ResolvedAction = runmodel.BudgetActionContinue
	case BudgetAlertExtended:
		rec.ResolvedAction = runmodel.BudgetActionExtend
	case BudgetAlertPaused:
		rec.ResolvedAction = runmodel.BudgetActionPause
	case BudgetAlertStopped:
		rec.ResolvedAction = runmodel.BudgetActionStop
	}
	t.Budget.Pending = nil
	t.Budget.History = appendBudgetAlertHistory(t.Budget.History, rec)
	rt.queueWake(budgetWaiterKey(rec.ID))
}

func appendBudgetAlertHistory(history []budgetAlertRecord, rec budgetAlertRecord) []budgetAlertRecord {
	history = append(history, rec)
	if len(history) > maxBudgetAlertHistory {
		history = append([]budgetAlertRecord(nil), history[len(history)-maxBudgetAlertHistory:]...)
	}
	return history
}

// finishBudgetRun 在运行终结或暂停提交时清理单次运行绑定的策略与调用计时基线。
func (rt *Runtime) finishBudgetRun(t *taskRecord, run runmodel.RunID, stage Stage, now time.Time) {
	if t == nil || t.Budget == nil {
		return
	}
	switch stage {
	case StageCanceled:
		rt.closeBudgetAlert(t, BudgetAlertStopped, "", "run canceled", now)
	case StagePaused:
		rt.closeBudgetAlert(t, BudgetAlertPaused, "", "run paused", now)
	case StageReconciling:
		rt.closeBudgetAlert(t, BudgetAlertInterrupted, "", "stop unconfirmed; reconciling", now)
	default:
		rt.closeBudgetAlert(t, BudgetAlertInterrupted, "", "run ended ("+string(stage)+")", now)
	}
	t.Budget.CallBaselineAt = time.Time{}
	t.Budget.ContinueGrant = nil
	if stage != StageReconciling && t.Budget.PolicyScope == runmodel.BudgetBindRun && t.Budget.BoundRun == run {
		t.Budget.Policy = nil
		t.Budget.PolicyScope = ""
		t.Budget.BoundRun = ""
		t.Budget.Ack = nil
	}
}

// UpdateBudgetPolicy 按 commandID 幂等更新任务的 opt-in 预算策略，只对新选定的策略生效。
// 支持绑定到同一活跃运行（BudgetBindRun + TargetRun）、该任务下一个安全步骤（BudgetBindNextStep）或整个任务（BudgetBindTask）。
// 绝不启动新运行、不改写目标、不切换模型，也不代答业务审批或待处理预算提醒。
func (rt *Runtime) UpdateBudgetPolicy(
	ctx context.Context,
	commandID, taskID string,
	expectedRevision uint64,
	update BudgetPolicyUpdate,
) (TaskView, error) {
	if update.Bind != "" && !update.Bind.Known() {
		return TaskView{}, fmt.Errorf("%w: unknown budget bind scope %q", ErrInvalid, update.Bind)
	}
	update.Policy = normalizeBudgetPolicy(update.Policy)
	if err := update.Policy.Validate(); err != nil {
		return TaskView{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	bind := update.Bind
	if bind == "" {
		if update.Policy.Scope != "" {
			bind = update.Policy.Scope
		} else {
			bind = runmodel.BudgetBindTask
		}
	}
	if bind == runmodel.BudgetBindRun && update.TargetRun == "" {
		return TaskView{}, fmt.Errorf("%w: target_run is required when bind is %q", ErrInvalid, runmodel.BudgetBindRun)
	}
	if update.TargetRun != "" && !idPattern.MatchString(string(update.TargetRun)) {
		return TaskView{}, fmt.Errorf("%w: invalid target_run %q", ErrInvalid, update.TargetRun)
	}
	update.Bind = bind

	var pokeWorker bool
	var timeStopReason string
	var snap workerTimingSnapshot
	rt.mu.Lock()
	snap = snapshotWorkerTiming(rt.workers[taskID])
	rt.mu.Unlock()
	workerPhase := snap.phase
	view, fresh, err := rt.execute(ctx, commandID, "budget_policy", []any{taskID, expectedRevision, update}, func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested || t.Stage == StageReconciling {
			return "", fmt.Errorf("%w: cannot update budget policy while task is %s", ErrStage, t.Stage)
		}
		now := rt.now()
		liveSnap := snapshotWorkerTiming(rt.workers[taskID])
		if liveSnap.phase == "" {
			liveSnap.phase = workerPhase
		}
		b := ensureBudgetState(t, now, liveSnap)

		switch bind {
		case runmodel.BudgetBindRun:
			if t.Active == nil || !t.Stage.Active() {
				return "", fmt.Errorf("%w: run-bound budget policy requires an active run, task is %s", ErrStage, t.Stage)
			}
			if t.Active.Spec.Run != update.TargetRun {
				return "", fmt.Errorf("%w: policy bound to run %s, current active run is %s", ErrRevision, update.TargetRun, t.Active.Spec.Run)
			}
			if b.Pending != nil {
				return "", fmt.Errorf("%w: pending budget alert %s exists; resolve it with ResolveBudgetAlert", ErrStage, b.Pending.ID)
			}
			pol := update.Policy.Clone()
			pol.Scope = runmodel.BudgetBindRun
			b.Policy = pol
			b.PolicyScope = runmodel.BudgetBindRun
			b.BoundRun = t.Active.Spec.Run
			b.PolicyRevision++
			b.PolicySetAt = now
			b.Ack = nil
			b.ContinueGrant = nil
			b.IdleBaselineAt = now
			if hasActiveInFlightPhase(t, liveSnap.phase) {
				b.CallBaselineAt = now
			}
			t.Revision++
			t.UpdatedAt = now
			pokeWorker = true
			msg := fmt.Sprintf("budget policy updated for run %s (policy_rev=%d enabled=%v)", t.Active.Spec.Run, b.PolicyRevision, pol.Enabled)
			if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventBudgetPolicyUpdated, msg); err != nil {
				return "", err
			}
			_, reason, err := rt.recordOrMergeBudgetAlertWithTimingLocked(st, t, "policy_update", false, now, liveSnap)
			if err != nil {
				return "", err
			}
			timeStopReason = reason
			return taskID, nil

		case runmodel.BudgetBindNextStep:
			if update.TargetRun != "" {
				var curRun runmodel.RunID
				switch {
				case t.Active != nil:
					curRun = t.Active.Spec.Run
				case t.LastRun != nil:
					curRun = t.LastRun.Spec.Run
				}
				if curRun != update.TargetRun {
					return "", fmt.Errorf("%w: next-step policy target_run %s does not match current run %s", ErrRevision, update.TargetRun, curRun)
				}
			}
			pol := update.Policy.Clone()
			if pol.Scope == "" {
				pol.Scope = runmodel.BudgetBindNextStep
			}
			b.NextPolicy = pol
			b.NextPolicySetAt = now
			t.Revision++
			t.UpdatedAt = now
			var runID runmodel.RunID
			if t.Active != nil {
				runID = t.Active.Spec.Run
			}
			msg := fmt.Sprintf("next-step budget policy staged (enabled=%v)", pol.Enabled)
			if err := rt.appendEvent(st, t, runID, t.GrantEpoch, EventBudgetPolicyUpdated, msg); err != nil {
				return "", err
			}
			return taskID, nil

		default: // BudgetBindTask
			if update.TargetRun != "" && (t.Active == nil || t.Active.Spec.Run != update.TargetRun) {
				var curRun runmodel.RunID
				if t.Active != nil {
					curRun = t.Active.Spec.Run
				}
				return "", fmt.Errorf("%w: policy target_run %s does not match active run %s", ErrRevision, update.TargetRun, curRun)
			}
			if b.Pending != nil {
				return "", fmt.Errorf("%w: pending budget alert %s exists; resolve it with ResolveBudgetAlert", ErrStage, b.Pending.ID)
			}
			pol := update.Policy.Clone()
			pol.Scope = runmodel.BudgetBindTask
			b.Policy = pol
			b.PolicyScope = runmodel.BudgetBindTask
			b.BoundRun = ""
			b.NextPolicy = nil
			b.NextPolicySetAt = time.Time{}
			b.PolicyRevision++
			b.PolicySetAt = now
			b.Ack = nil
			b.ContinueGrant = nil
			b.IdleBaselineAt = now
			if hasActiveInFlightPhase(t, liveSnap.phase) {
				b.CallBaselineAt = now
			}
			t.Revision++
			t.UpdatedAt = now
			pokeWorker = t.Active != nil
			var runID runmodel.RunID
			if t.Active != nil {
				runID = t.Active.Spec.Run
			}
			msg := fmt.Sprintf("task budget policy updated (policy_rev=%d enabled=%v)", b.PolicyRevision, pol.Enabled)
			if err := rt.appendEvent(st, t, runID, t.GrantEpoch, EventBudgetPolicyUpdated, msg); err != nil {
				return "", err
			}
			if t.Active != nil && t.Stage.Active() {
				_, reason, err := rt.recordOrMergeBudgetAlertWithTimingLocked(st, t, "policy_update", false, now, liveSnap)
				if err != nil {
					return "", err
				}
				timeStopReason = reason
			}
			return taskID, nil
		}
	})
	if err != nil {
		return TaskView{}, err
	}
	if fresh {
		if timeStopReason != "" {
			rt.mu.Lock()
			w := rt.workers[taskID]
			rt.mu.Unlock()
			if w != nil {
				w.triggerBudgetStop(timeStopReason)
			}
		} else if pokeWorker {
			rt.pokeBudgetWorker(taskID)
		}
	}
	return view, nil
}

// ResolveBudgetAlert 按 commandID 幂等提交用户对当前待处理预算提醒的决定（继续、延长、暂停或停止）。
// 严格校验 task revision、alert_id、run、grant_epoch 与可选 policy_revision；
// 绝不代答业务 Permission、不切换实际模型、不启动新目标；暂停与停止严格复用现有停机核对与检查点契约。
func (rt *Runtime) ResolveBudgetAlert(
	ctx context.Context,
	commandID, taskID string,
	expectedRevision uint64,
	decision BudgetDecision,
) (TaskView, error) {
	if !budgetAlertIDPattern.MatchString(decision.AlertID) {
		return TaskView{}, fmt.Errorf("%w: invalid alert_id %q", ErrInvalid, decision.AlertID)
	}
	if !decision.Action.Known() {
		return TaskView{}, fmt.Errorf("%w: unknown budget action %q", ErrInvalid, decision.Action)
	}
	if decision.GrantEpoch == 0 {
		return TaskView{}, fmt.Errorf("%w: grant_epoch must be set", ErrInvalid)
	}
	if decision.Action == runmodel.BudgetActionExtend {
		if decision.Policy == nil {
			return TaskView{}, fmt.Errorf("%w: extend action requires policy", ErrInvalid)
		}
		norm := normalizeBudgetPolicy(*decision.Policy)
		if err := norm.Validate(); err != nil {
			return TaskView{}, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if norm.Scope == runmodel.BudgetBindNextStep {
			return TaskView{}, fmt.Errorf("%w: extend policy scope cannot be %q", ErrInvalid, runmodel.BudgetBindNextStep)
		}
		decision.Policy = &norm
	} else if decision.Policy != nil {
		return TaskView{}, fmt.Errorf("%w: policy is only allowed for action %q", ErrInvalid, runmodel.BudgetActionExtend)
	}
	if decision.Action == runmodel.BudgetActionPause {
		if _, ok := rt.ver.(runmodel.Checkpointer); !ok {
			return TaskView{}, fmt.Errorf("%w: verifier cannot freeze checkpoints; pause is unsupported", ErrUnavailable)
		}
	}

	var shouldSignalStop bool
	var shouldPokeBudget bool
	view, fresh, err := rt.execute(ctx, commandID, "budget_resolve", []any{taskID, expectedRevision, decision}, func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if t.Active == nil || !t.Stage.Active() {
			return "", fmt.Errorf("%w: task is %s, no active run", ErrStage, t.Stage)
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested || t.Stage == StageReconciling {
			return "", fmt.Errorf("%w: cannot resolve budget alert while task is %s", ErrStage, t.Stage)
		}
		if t.Budget == nil || t.Budget.Pending == nil {
			if t.Budget != nil {
				for _, h := range t.Budget.History {
					if h.ID == decision.AlertID {
						return "", fmt.Errorf("%w: budget alert %s already resolved (%s)", ErrStage, decision.AlertID, h.Status)
					}
				}
			}
			return "", fmt.Errorf("%w: no pending budget alert %s", ErrNotFound, decision.AlertID)
		}
		alert := t.Budget.Pending
		if alert.ID != decision.AlertID {
			return "", fmt.Errorf("%w: alert %s does not match active alert %s", ErrRevision, decision.AlertID, alert.ID)
		}
		if decision.Run != "" && decision.Run != alert.Run {
			return "", fmt.Errorf("%w: decision bound to run %s, alert run is %s", ErrRevision, decision.Run, alert.Run)
		}
		if alert.Run != t.Active.Spec.Run {
			return "", fmt.Errorf("%w: alert run %s does not match active run %s", ErrRevision, alert.Run, t.Active.Spec.Run)
		}
		if decision.GrantEpoch != t.GrantEpoch || decision.GrantEpoch != alert.GrantEpoch {
			return "", fmt.Errorf("%w: decision bound to grant_epoch %d, current %d", ErrRevision, decision.GrantEpoch, t.GrantEpoch)
		}
		if alert.PolicyRevision != t.Budget.PolicyRevision {
			return "", fmt.Errorf("%w: alert policy_revision %d is stale, current policy_revision is %d", ErrRevision, alert.PolicyRevision, t.Budget.PolicyRevision)
		}
		if decision.PolicyRevision != 0 && (decision.PolicyRevision != alert.PolicyRevision || decision.PolicyRevision != t.Budget.PolicyRevision) {
			return "", fmt.Errorf("%w: decision bound to policy_revision %d, alert is %d", ErrRevision, decision.PolicyRevision, alert.PolicyRevision)
		}

		now := rt.now()
		runID := t.Active.Spec.Run

		switch decision.Action {
		case runmodel.BudgetActionContinue:
			eval, err := evaluateTaskBudget(t, now, snapshotWorkerTiming(rt.workers[taskID]))
			if err != nil {
				return "", err
			}
			// 合并提醒快照与当前评估中的已触发水位，避免相同证据反复弹，同时保留新增消耗/时长与后续步骤的再触发能力。
			ackEval := mergeAlertIntoEval(alert, eval, now)
			ack := budget.AcknowledgeEvaluation(t.Budget.PolicyRevision, toControlPolicy(activePolicyForTask(t)), ackEval, t.Budget.Ack)
			t.Budget.Ack = &ack
			ackCum := ackEval.TimeStatus.CumulativeExceeded || ackEval.HasTrigger(budget.TriggerCumulativeTime)
			ackDL := ackEval.TimeStatus.DeadlineExceeded || ackEval.HasTrigger(budget.TriggerDeadline)
			if ackCum || ackDL {
				t.Budget.ContinueGrant = &budgetContinueGrant{
					PolicyRevision: t.Budget.PolicyRevision,
					Run:            runID,
					Blocking:       alert.Blocking,
					Step:           alert.Step,
					AttemptIDs:     openUsageAttemptIDs(t, runID),
					Cumulative:     ackCum,
					Deadline:       ackDL,
				}
			} else {
				t.Budget.ContinueGrant = nil
			}
			t.Budget.IdleBaselineAt = now
			if !t.Budget.CallBaselineAt.IsZero() {
				t.Budget.CallBaselineAt = now
			}
			rt.closeBudgetAlert(t, BudgetAlertContinued, runmodel.CommandID(commandID), "confirmed continue", now)
			t.Revision++
			t.UpdatedAt = now
			shouldPokeBudget = true
			return taskID, rt.appendEvent(st, t, runID, t.GrantEpoch, EventBudgetResolved, fmt.Sprintf("budget alert %s continued (policy_rev=%d)", alert.ID, alert.PolicyRevision))

		case runmodel.BudgetActionExtend:
			nextPol := decision.Policy.Clone()
			scope := t.Budget.PolicyScope
			boundRun := t.Budget.BoundRun
			if nextPol.Scope == runmodel.BudgetBindTask {
				scope = runmodel.BudgetBindTask
				boundRun = ""
			} else if nextPol.Scope == runmodel.BudgetBindRun {
				scope = runmodel.BudgetBindRun
				boundRun = runID
			} else if scope == "" {
				scope = runmodel.BudgetBindTask
			}
			if scope == runmodel.BudgetBindRun {
				boundRun = runID
			}
			extendFilter := budgetFilterForScope(t, scope, boundRun)
			if err := validateExtendedPolicy(t, nextPol, extendFilter, now); err != nil {
				return "", err
			}
			nextPol.Scope = scope
			t.Budget.Policy = nextPol
			t.Budget.PolicyScope = scope
			t.Budget.BoundRun = boundRun
			t.Budget.PolicyRevision++
			t.Budget.PolicySetAt = now
			t.Budget.Ack = nil
			t.Budget.ContinueGrant = nil
			t.Budget.IdleBaselineAt = now
			if !t.Budget.CallBaselineAt.IsZero() {
				t.Budget.CallBaselineAt = now
			}
			// 若延长后仍存在此前已在本次提醒中确认过的旧未知项或旧外币项，将其计入新修订的基线，
			// 使当前步骤得以放行，同时保留对后续新增未知项/外币项的严格提醒。
			if nextPol.Enabled && nextPol.CostEnabled {
				ackEval := budget.ControlEvaluation{
					UnknownAttemptIDs: slices.Clone(alert.UnknownAttemptIDs),
					ForeignCurrencies: cloneBudgetCurrencyTotals(alert.ForeignCurrencies),
				}
				if len(ackEval.UnknownAttemptIDs) > 0 || len(ackEval.ForeignCurrencies) > 0 {
					ack := budget.AcknowledgeEvaluation(t.Budget.PolicyRevision, toControlPolicy(nextPol), ackEval, nil)
					t.Budget.Ack = &ack
				}
			}
			rt.closeBudgetAlert(t, BudgetAlertExtended, runmodel.CommandID(commandID), "extended policy", now)
			t.Revision++
			t.UpdatedAt = now
			shouldPokeBudget = true
			return taskID, rt.appendEvent(st, t, runID, t.GrantEpoch, EventBudgetResolved, fmt.Sprintf("budget alert %s extended (policy_rev=%d enabled=%v)", alert.ID, t.Budget.PolicyRevision, nextPol.Enabled))

		case runmodel.BudgetActionPause:
			if t.Stage != StageStarting && t.Stage != StageRunning && t.Stage != StageFreezing && t.Stage != StageVerifying {
				return "", fmt.Errorf("%w: cannot pause while %s", ErrStage, t.Stage)
			}
			rt.closeBudgetAlert(t, BudgetAlertPaused, runmodel.CommandID(commandID), "pause requested", now)
			t.Stage = StagePauseRequested
			t.GrantEpoch++
			t.Revision++
			t.UpdatedAt = now
			rt.resolvePending(t, runID, t.Active.Spec.GrantEpoch, "paused")
			shouldSignalStop = true
			if err := rt.appendEvent(st, t, runID, t.GrantEpoch, EventBudgetResolved, fmt.Sprintf("budget alert %s resolved with pause", alert.ID)); err != nil {
				return "", err
			}
			return taskID, rt.appendEvent(st, t, runID, t.GrantEpoch, EventStageChanged, "pause requested via budget alert; permissions revoked, stopping executor before checkpoint")

		case runmodel.BudgetActionStop:
			rt.closeBudgetAlert(t, BudgetAlertStopped, runmodel.CommandID(commandID), "stop requested", now)
			t.Stage = StageCancelRequested
			t.GrantEpoch++
			t.Revision++
			t.UpdatedAt = now
			rt.resolvePending(t, runID, t.Active.Spec.GrantEpoch, "canceled")
			shouldSignalStop = true
			if err := rt.appendEvent(st, t, runID, t.GrantEpoch, EventBudgetResolved, fmt.Sprintf("budget alert %s resolved with stop", alert.ID)); err != nil {
				return "", err
			}
			return taskID, rt.appendEvent(st, t, runID, t.GrantEpoch, EventStageChanged, "stop requested via budget alert; permissions revoked, stopping executor")
		}
		return "", ErrInvalid
	})
	if err != nil {
		return TaskView{}, err
	}
	if fresh {
		if shouldSignalStop {
			rt.signalStop(taskID)
		} else if shouldPokeBudget {
			rt.pokeBudgetWorker(taskID)
		}
	}
	return view, nil
}

func mergeAlertIntoEval(alert *budgetAlertRecord, eval budget.ControlEvaluation, now time.Time) budget.ControlEvaluation {
	if !now.IsZero() && (eval.EvaluatedAt.IsZero() || now.After(eval.EvaluatedAt)) {
		eval.EvaluatedAt = now
	}
	if alert == nil {
		return eval
	}
	if len(alert.UnknownAttemptIDs) > 0 {
		seen := make(map[string]struct{}, len(eval.UnknownAttemptIDs)+len(alert.UnknownAttemptIDs))
		for _, id := range eval.UnknownAttemptIDs {
			seen[id] = struct{}{}
		}
		for _, id := range alert.UnknownAttemptIDs {
			if _, ok := seen[id]; !ok {
				eval.UnknownAttemptIDs = append(eval.UnknownAttemptIDs, id)
				seen[id] = struct{}{}
			}
		}
		slices.Sort(eval.UnknownAttemptIDs)
	}
	if len(alert.ForeignCurrencies) > 0 {
		byCur := make(map[string]budget.CurrencyTotal, len(eval.ForeignCurrencies)+len(alert.ForeignCurrencies))
		for _, ct := range eval.ForeignCurrencies {
			byCur[ct.Currency] = ct
		}
		for _, ct := range alert.ForeignCurrencies {
			if cur, ok := byCur[ct.Currency]; ok {
				if ct.Attempts > cur.Attempts {
					cur.Attempts = ct.Attempts
				}
				if ct.KnownAttempts > cur.KnownAttempts {
					cur.KnownAttempts = ct.KnownAttempts
				}
				if ct.UnknownAttempts > cur.UnknownAttempts {
					cur.UnknownAttempts = ct.UnknownAttempts
				}
				if ct.KnownMicros > cur.KnownMicros || (ct.KnownMicros == cur.KnownMicros && ct.KnownNanoMicros > cur.KnownNanoMicros) {
					cur.KnownMicros = ct.KnownMicros
					cur.KnownNanoMicros = ct.KnownNanoMicros
				}
				byCur[ct.Currency] = cur
			} else {
				byCur[ct.Currency] = ct
			}
		}
		merged := make([]budget.CurrencyTotal, 0, len(byCur))
		for _, ct := range byCur {
			merged = append(merged, ct)
		}
		slices.SortFunc(merged, func(a, b budget.CurrencyTotal) int {
			return strings.Compare(a.Currency, b.Currency)
		})
		eval.ForeignCurrencies = merged
	}
	for _, tr := range alert.Triggers {
		if tr.Kind == budget.TriggerCumulativeTime {
			eval.TimeStatus.CumulativeExceeded = true
			if alert.CumulativeWall > eval.CumulativeWall {
				eval.CumulativeWall = alert.CumulativeWall
			}
		}
		if tr.Kind == budget.TriggerDeadline {
			eval.TimeStatus.DeadlineExceeded = true
		}
	}
	return eval
}

// validateExtendedPolicy 按延长后的有效作用域（单次 run 或整个任务累计）校验新策略确实覆盖已发生的数字阈值，
// 避免提交已经过期的截止时间或更低限额，同时避免 run 级续额被历史 run 消耗误拦截。
func validateExtendedPolicy(t *taskRecord, next *runmodel.BudgetPolicy, filter budget.Filter, now time.Time) error {
	if next == nil || !next.Enabled {
		return nil
	}
	if next.Deadline != nil && !next.Deadline.After(now) {
		return fmt.Errorf("%w: extended deadline %s must be after current time %s", ErrInvalid, next.Deadline.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if next.MaxCumulative > 0 && t.Ledger != nil {
		wall, err := t.Ledger.WallClock(now, filter)
		if err != nil {
			return fmt.Errorf("%w: compute wall clock: %v", ErrInvalid, err)
		}
		if wall >= next.MaxCumulative {
			return fmt.Errorf("%w: extended max_cumulative %s must exceed current cumulative wall clock %s", ErrInvalid, next.MaxCumulative, wall)
		}
	}
	if next.CostEnabled && t.Ledger != nil {
		sum, err := t.Ledger.Summary(filter)
		if err != nil {
			return fmt.Errorf("%w: compute usage summary: %v", ErrInvalid, err)
		}
		for _, ct := range sum.ByCurrency {
			if ct.Currency == next.Currency && ct.KnownAttempts > 0 {
				if ct.KnownMicros > next.CostLimitMicros || (ct.KnownMicros == next.CostLimitMicros && ct.KnownNanoMicros > 0) {
					return fmt.Errorf("%w: extended cost_limit_micros %d must cover current known %s reference cost", ErrInvalid, next.CostLimitMicros, next.Currency)
				}
			}
		}
	}
	return nil
}

// Budget 返回任务当前的预算策略、实时观测、待处理提醒与审计历史。
// 即使任务未配置 opt-in 预算策略（t.Budget == nil），仍基于当前绑定 run/epoch 的可信活动、步骤与账本证据返回实时计时观测。
// 该方法为纯只读查询，不修改状态，也不刷新无进展计时器。
func (rt *Runtime) Budget(ctx context.Context, taskID string) (BudgetView, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		return BudgetView{}, ErrNotFound
	}
	snap := snapshotWorkerTiming(rt.workers[taskID])
	return budgetObservation(t, rt.now(), snap), nil
}

// CheckBudget 按当前时钟与已有用量证据检查任务的 opt-in 预算策略；
// 若活跃运行命中新的提醒条件，则持久化记录待处理提醒（若启用 StopInFlightOnTimeLimit 且命中时间限制，则发起受控停机核对）；
// 检查本身绝不刷新无进展计时器，也不把超时直接当作已停。
func (rt *Runtime) CheckBudget(ctx context.Context, taskID string) (TaskView, error) {
	rt.mu.Lock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		rt.mu.Unlock()
		return TaskView{}, ErrNotFound
	}
	active := hasValidActiveRun(t)
	pol := activePolicyForTask(t)
	blockingSameRev := t.Budget != nil && t.Budget.Pending != nil && t.Budget.Pending.Blocking && t.Budget.Pending.PolicyRevision == t.Budget.PolicyRevision
	hasNonBlockingPending := t.Budget != nil && t.Budget.Pending != nil && !blockingSameRev
	needsEval := active && !blockingSameRev && ((pol != nil && pol.Enabled && pol.HasLimits()) || hasNonBlockingPending)
	w := rt.workers[taskID]
	snap := snapshotWorkerTiming(w)
	if !needsEval {
		v := toViewWithTiming(t, rt.now(), snap)
		rt.mu.Unlock()
		return v, nil
	}
	runID := t.Active.Spec.Run
	rt.mu.Unlock()

	var timeStopReason string
	err := rt.mutate(func(st *persisted) error {
		cur := st.Tasks[taskID]
		if cur == nil || cur.Active == nil || cur.Active.Spec.Run != runID {
			return nil
		}
		liveSnap := snapshotWorkerTiming(rt.workers[taskID])
		_, reason, err := rt.recordOrMergeBudgetAlertWithTimingLocked(st, cur, "check", false, rt.now(), liveSnap)
		timeStopReason = reason
		return err
	})
	if err != nil {
		return TaskView{}, err
	}
	if timeStopReason != "" && w != nil {
		w.triggerBudgetStop(timeStopReason)
	}
	return rt.Get(ctx, taskID)
}

// awaitBudgetGate 在安全步骤边界（派发新步骤/执行器之前）晋升暂存的 next-step 策略并评估预算；
// 若触发预算提醒或已有待处理提醒，则立即停止新派发并阻塞等待用户决定（继续/延长/暂停/停止）、取消或关闭。
func (rt *Runtime) awaitBudgetGate(ctx context.Context, taskID string, spec runmodel.RunSpec, step string, w *runWorker) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 快速路径：未配置任何预算策略、暂存策略或待处理提醒时零额外写盘。
		rt.mu.Lock()
		if rt.closing {
			rt.mu.Unlock()
			return ErrClosed
		}
		t0 := rt.st.Tasks[taskID]
		if t0 == nil || t0.Active == nil || t0.Active.Spec.Run != spec.Run {
			rt.mu.Unlock()
			return errStaleRun
		}
		if t0.Stage == StageCancelRequested || t0.Stage == StagePauseRequested {
			rt.mu.Unlock()
			return errStopIntent
		}
		if t0.GrantEpoch != spec.GrantEpoch {
			rt.mu.Unlock()
			return errStaleRun
		}
		b0 := t0.Budget
		needsWork := b0 != nil && (b0.Pending != nil || b0.NextPolicy != nil || b0.ContinueGrant != nil || (activePolicyForTask(t0) != nil && activePolicyForTask(t0).Enabled && activePolicyForTask(t0).HasLimits()))
		snap := snapshotWorkerTiming(w)
		rt.mu.Unlock()
		if !needsWork {
			return nil
		}

		var alertID string
		err := rt.mutate(func(st *persisted) error {
			t := st.Tasks[taskID]
			if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
				return errStaleRun
			}
			if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
				return errStopIntent
			}
			if t.GrantEpoch != spec.GrantEpoch {
				return errStaleRun
			}
			now := rt.now()
			if _, err := rt.promoteNextPolicyLocked(st, t, step, now); err != nil {
				return err
			}
			if t.Budget != nil && t.Budget.ContinueGrant != nil {
				g := t.Budget.ContinueGrant
				if g.PolicyRevision != t.Budget.PolicyRevision || g.Run != spec.Run || !g.Blocking || g.Step != step {
					t.Budget.ContinueGrant = nil
				}
			}
			id, _, err := rt.recordOrMergeBudgetAlertWithTimingLocked(st, t, step, true, now, snap)
			alertID = id
			return err
		})
		if err != nil {
			return err
		}
		if alertID == "" {
			return nil
		}

		// 在同一把锁下复查提醒仍未决并登记 waiter，杜绝丢失唤醒竞态。
		waitKey := budgetWaiterKey(alertID)
		ch := make(chan struct{})
		rt.mu.Lock()
		if rt.closing {
			rt.mu.Unlock()
			return ErrClosed
		}
		cur := rt.st.Tasks[taskID]
		if cur == nil || cur.Active == nil || cur.Active.Spec.Run != spec.Run {
			rt.mu.Unlock()
			return errStaleRun
		}
		if cur.Stage == StageCancelRequested || cur.Stage == StagePauseRequested {
			rt.mu.Unlock()
			return errStopIntent
		}
		if cur.GrantEpoch != spec.GrantEpoch {
			rt.mu.Unlock()
			return errStaleRun
		}
		if cur.Budget == nil || cur.Budget.Pending == nil || cur.Budget.Pending.ID != alertID {
			rt.mu.Unlock()
			continue
		}
		rt.waiters[waitKey] = ch
		rt.mu.Unlock()

		var stopCh <-chan struct{}
		if w != nil {
			stopCh = w.stopCh
		}
		select {
		case <-ch:
		case <-stopCh:
		case <-rt.closeCh:
		case <-ctx.Done():
		}

		rt.mu.Lock()
		if rt.waiters[waitKey] == ch {
			delete(rt.waiters, waitKey)
		}
		rt.mu.Unlock()
	}
}

func (rt *Runtime) pokeBudgetWorker(taskID string) {
	rt.mu.Lock()
	w := rt.workers[taskID]
	rt.mu.Unlock()
	if w != nil {
		w.pokeBudget()
	}
}

func (w *runWorker) pokeBudget() {
	if w == nil || w.budgetCh == nil {
		return
	}
	select {
	case w.budgetCh <- struct{}{}:
	default:
	}
}

func (w *runWorker) triggerBudgetStop(reason string) {
	if w == nil || reason == "" {
		return
	}
	w.budgetStopMu.Lock()
	if w.budgetStopReason == "" {
		w.budgetStopReason = reason
	}
	w.budgetStopMu.Unlock()
	w.budgetStopOnce.Do(func() {
		if w.budgetStopCh != nil {
			close(w.budgetStopCh)
		}
	})
}

func (w *runWorker) getBudgetStopReason() string {
	if w == nil {
		return ""
	}
	w.budgetStopMu.Lock()
	defer w.budgetStopMu.Unlock()
	return w.budgetStopReason
}

func (w *runWorker) setBudgetPhase(phase string) {
	if w == nil {
		return
	}
	w.budgetPhaseMu.Lock()
	w.budgetPhase = phase
	w.budgetPhaseMu.Unlock()
}

func (w *runWorker) getBudgetPhase() string {
	if w == nil {
		return ""
	}
	w.budgetPhaseMu.Lock()
	defer w.budgetPhaseMu.Unlock()
	return w.budgetPhase
}

func (rt *Runtime) hasBudgetTracking(taskID string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	return t != nil && t.Budget != nil
}

func (rt *Runtime) setBudgetCallBaseline(taskID string, run runmodel.RunID, active bool) {
	if !rt.hasBudgetTracking(taskID) {
		return
	}
	_ = rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Budget == nil || t.Active == nil || t.Active.Spec.Run != run {
			return nil
		}
		if active {
			t.Budget.CallBaselineAt = rt.now()
		} else {
			t.Budget.CallBaselineAt = time.Time{}
		}
		return nil
	})
}

// startBudgetWatcher 在单次在途执行期间按需监控显式时间提醒（无进展、调用超时、累计墙钟、目标截止时间）。
// 未配置时间限制时不创建任何定时器，零轮询开销；支持运行中途动态通过 UpdateBudgetPolicy 唤醒并重算定时器。
func (rt *Runtime) startBudgetWatcher(ctx context.Context, taskID string, spec runmodel.RunSpec, phase string, w *runWorker) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			curPhase := phase
			if w != nil {
				if p := w.getBudgetPhase(); p != "" {
					curPhase = p
				}
			}
			wait, fireNow, keepAlive := rt.nextBudgetWait(taskID, spec.Run, curPhase, w)
			if !keepAlive {
				return
			}
			if fireNow {
				var timeStopReason string
				snap := snapshotWorkerTiming(w)
				err := rt.mutate(func(st *persisted) error {
					t := st.Tasks[taskID]
					if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
						return nil
					}
					_, reason, err := rt.recordOrMergeBudgetAlertWithTimingLocked(st, t, curPhase, false, rt.now(), snap)
					timeStopReason = reason
					return err
				})
				if err != nil {
					if errors.Is(err, ErrClosed) {
						return
					}
					select {
					case <-ctx.Done():
						return
					case <-rt.closeCh:
						return
					case <-time.After(50 * time.Millisecond):
					}
					continue
				}
				if timeStopReason != "" {
					w.triggerBudgetStop(timeStopReason)
					return
				}
				// 触发并记录提醒后重新计算剩余未触发的时间项，避免空转。
				continue
			}
			var timer *time.Timer
			var realTimerC <-chan time.Time
			if wait > 0 {
				timer = time.NewTimer(wait)
				realTimerC = timer.C
			}
			var budgetCh <-chan struct{}
			var stopCh <-chan struct{}
			if w != nil {
				budgetCh = w.budgetCh
				stopCh = w.stopCh
			}
			select {
			case <-ctx.Done():
				if timer != nil {
					timer.Stop()
				}
				return
			case <-stopCh:
				if timer != nil {
					timer.Stop()
				}
				return
			case <-rt.closeCh:
				if timer != nil {
					timer.Stop()
				}
				return
			case <-budgetCh:
				if timer != nil {
					timer.Stop()
				}
			case <-realTimerC:
				if timer != nil {
					timer.Stop()
				}
			}
		}
	}()
	return done
}

// nextBudgetWait 计算下一次需要唤醒检查的时间间隔。已存在于 Pending 提醒中的同类时间触发不会重复空转，
// 步骤边界阻塞等待用户决定期间不误触发在途硬停。
func (rt *Runtime) nextBudgetWait(taskID string, run runmodel.RunID, phase string, w *runWorker) (wait time.Duration, fireNow bool, keepAlive bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closing {
		return 0, false, false
	}
	t := rt.st.Tasks[taskID]
	if t == nil || t.Active == nil || t.Active.Spec.Run != run || !t.Stage.Active() ||
		t.Stage == StageCancelRequested || t.Stage == StagePauseRequested || t.Stage == StageReconciling {
		return 0, false, false
	}
	if t.Budget != nil && t.Budget.Pending != nil && t.Budget.Pending.Blocking && t.Budget.Pending.PolicyRevision == t.Budget.PolicyRevision {
		return 0, false, true
	}
	pol := activePolicyForTask(t)
	if pol == nil || !pol.Enabled {
		return 0, false, true
	}
	if pol.Deadline == nil && pol.MaxCumulative <= 0 && pol.IdleTimeout <= 0 && pol.CallTimeout <= 0 {
		return 0, false, true
	}

	now := rt.now()
	var ack *budget.ControlAck
	if t.Budget != nil && t.Budget.Ack != nil && t.Budget.Ack.PolicyRevision == t.Budget.PolicyRevision {
		ack = t.Budget.Ack
	}
	coverCum, coverDL := continueGrantCovers(t, false, phase)
	alreadyPending := func(k budget.TriggerKind) bool {
		if t.Budget == nil || t.Budget.Pending == nil || t.Budget.Pending.PolicyRevision != t.Budget.PolicyRevision {
			return false
		}
		for _, tr := range t.Budget.Pending.Triggers {
			if tr.Kind == k {
				return true
			}
		}
		return false
	}

	hasMin := false
	var minWait time.Duration
	consider := func(rem time.Duration) {
		if !hasMin || rem < minWait {
			minWait = rem
			hasMin = true
		}
	}

	filter := activeBudgetFilter(t)

	if pol.Deadline != nil && !coverDL && (!alreadyPending(budget.TriggerDeadline) || pol.StopInFlightOnTimeLimit) {
		if ack != nil && ack.AckDeadline && !ack.AckDeadlineAt.IsZero() && !ack.AckDeadlineAt.Before(*pol.Deadline) {
			if now.After(ack.AckDeadlineAt) {
				consider(0)
			} else {
				consider(ack.AckDeadlineAt.Sub(now) + 5*time.Millisecond)
			}
		} else {
			consider(pol.Deadline.Sub(now))
		}
	}
	if pol.MaxCumulative > 0 && !coverCum && (!alreadyPending(budget.TriggerCumulativeTime) || pol.StopInFlightOnTimeLimit) {
		var wall time.Duration
		if t.Ledger != nil {
			if d, err := t.Ledger.WallClock(now, filter); err == nil {
				wall = d
			}
		}
		openAttempt := hasOpenUsageAttemptForFilter(t, filter)
		if ack != nil && ack.AckCumulative && ack.AckCumulativeWall >= pol.MaxCumulative {
			if wall > ack.AckCumulativeWall {
				consider(0)
			} else if openAttempt {
				consider(ack.AckCumulativeWall - wall + 5*time.Millisecond)
			}
		} else {
			if wall >= pol.MaxCumulative {
				consider(0)
			} else if openAttempt {
				consider(pol.MaxCumulative - wall)
			}
		}
	}
	if pol.IdleTimeout > 0 && !taskWaitingUser(t) && !alreadyPending(budget.TriggerIdle) {
		snap := snapshotWorkerTiming(w)
		base := effectiveIdleBaselineWithTiming(t, snap)
		if !base.IsZero() {
			consider(pol.IdleTimeout - now.Sub(base))
		}
	}
	if pol.CallTimeout > 0 && (!alreadyPending(budget.TriggerCallTimeout) || pol.StopInFlightOnTimeLimit) {
		snap := snapshotWorkerTiming(w)
		if base, _, _ := resolveActiveCallBaseline(t, snap, true); !base.IsZero() {
			consider(pol.CallTimeout - now.Sub(base))
		}
	}

	if !hasMin {
		return 0, false, true
	}
	if minWait <= 0 {
		return 0, true, true
	}
	return minWait, false, true
}

// budgetObservation 为任意任务（含默认未配置 opt-in 策略、t.Budget == nil 的任务）构建只读预算与活动计时投影。
// 绝不凭空生成预算策略或限制，仅基于当前绑定 run/epoch 的可信活动、步骤与账本证据以及可信时钟计算观测值。
func budgetObservation(t *taskRecord, now time.Time, snap workerTimingSnapshot) BudgetView {
	if t == nil {
		return BudgetView{}
	}
	v := BudgetView{
		LastProgressAt: effectiveIdleBaselineForProjection(t, snap),
		WaitingUser:    taskWaitingUser(t),
	}
	if b := t.Budget; b != nil {
		v.PolicyRevision = b.PolicyRevision
		v.Policy = b.Policy.Clone()
		v.PolicyScope = b.PolicyScope
		v.BoundRun = b.BoundRun
		v.PolicySetAt = b.PolicySetAt
		v.NextPolicy = b.NextPolicy.Clone()
		v.NextPolicySetAt = b.NextPolicySetAt
		if b.Pending != nil {
			av := budgetAlertView(*b.Pending)
			v.PendingAlert = &av
		}
		if len(b.History) > 0 {
			v.AlertHistory = make([]BudgetAlertView, len(b.History))
			for i, h := range b.History {
				v.AlertHistory[i] = budgetAlertView(h)
			}
		}
	}
	if t.Ledger != nil && !now.IsZero() {
		if d, err := t.Ledger.WallClock(now, activeBudgetFilter(t)); err == nil {
			v.CumulativeWall = d
		}
	}
	if hasValidActiveRun(t) && !v.WaitingUser && !v.LastProgressAt.IsZero() && now.After(v.LastProgressAt) {
		v.IdleElapsed = now.Sub(v.LastProgressAt)
	}
	if callElapsed, callScope, callPhase := resolveActiveCallTiming(t, now, snap, false); callScope != CallTimingScopeNone {
		v.CallElapsed = callElapsed
		v.CallScope = callScope
		v.CallPhase = callPhase
	}
	return v
}

func budgetView(t *taskRecord, now time.Time) *BudgetView {
	return budgetViewWithTiming(t, now, workerTimingSnapshot{})
}

func budgetViewWithStream(t *taskRecord, now time.Time, streamProgressUnixNano int64) *BudgetView {
	return budgetViewWithTiming(t, now, workerTimingSnapshot{streamProgressUnixNano: streamProgressUnixNano})
}

func budgetViewWithTiming(t *taskRecord, now time.Time, snap workerTimingSnapshot) *BudgetView {
	if t == nil || t.Budget == nil {
		return nil
	}
	v := budgetObservation(t, now, snap)
	return &v
}

func budgetAlertView(r budgetAlertRecord) BudgetAlertView {
	v := BudgetAlertView{
		ID:                r.ID,
		Run:               r.Run,
		Step:              r.Step,
		GrantEpoch:        r.GrantEpoch,
		PolicyRevision:    r.PolicyRevision,
		Status:            r.Status,
		Blocking:          r.Blocking,
		Triggers:          slices.Clone(r.Triggers),
		ByCurrency:        cloneBudgetCurrencyTotals(r.ByCurrency),
		ForeignCurrencies: cloneBudgetCurrencyTotals(r.ForeignCurrencies),
		UnknownAttemptIDs: slices.Clone(r.UnknownAttemptIDs),
		UnknownReasons:    slices.Clone(r.UnknownReasons),
		CumulativeWall:    r.CumulativeWall,
		IdleElapsed:       r.IdleElapsed,
		CallElapsed:       r.CallElapsed,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
		ResolvedAction:    r.ResolvedAction,
		ResolvedReason:    r.ResolvedReason,
	}
	if r.ResolvedAt != nil {
		at := *r.ResolvedAt
		v.ResolvedAt = &at
	}
	return v
}

func cloneBudgetCurrencyTotals(in []budget.CurrencyTotal) []budget.CurrencyTotal {
	if len(in) == 0 {
		return nil
	}
	out := make([]budget.CurrencyTotal, len(in))
	for i := range in {
		ct := in[i]
		if len(ct.Reasons) > 0 {
			ct.Reasons = slices.Clone(ct.Reasons)
		}
		out[i] = ct
	}
	return out
}

func validateBudgetState(taskID string, t *taskRecord) error {
	if t.Budget == nil {
		return nil
	}
	b := t.Budget
	if b.Policy != nil {
		if err := b.Policy.Validate(); err != nil {
			return fmt.Errorf("%w: task %q budget policy invalid: %v", ErrCorrupt, taskID, err)
		}
	}
	if b.NextPolicy != nil {
		if err := b.NextPolicy.Validate(); err != nil {
			return fmt.Errorf("%w: task %q budget next_policy invalid: %v", ErrCorrupt, taskID, err)
		}
	}
	if b.PolicyScope != "" && !b.PolicyScope.Known() {
		return fmt.Errorf("%w: task %q budget policy_scope %q invalid", ErrCorrupt, taskID, b.PolicyScope)
	}
	if b.BoundRun != "" && !idPattern.MatchString(string(b.BoundRun)) {
		return fmt.Errorf("%w: task %q budget bound_run %q invalid", ErrCorrupt, taskID, b.BoundRun)
	}
	if b.Policy != nil && b.PolicyScope == runmodel.BudgetBindRun && b.BoundRun == "" {
		return fmt.Errorf("%w: task %q run-bound budget policy missing bound_run", ErrCorrupt, taskID)
	}
	if b.ContinueGrant != nil {
		if b.ContinueGrant.PolicyRevision == 0 || !idPattern.MatchString(string(b.ContinueGrant.Run)) {
			return fmt.Errorf("%w: task %q budget continue_grant invalid", ErrCorrupt, taskID)
		}
	}
	if b.Pending != nil {
		if err := validateBudgetAlertRecord(taskID, *b.Pending, true); err != nil {
			return err
		}
		if b.Pending.PolicyRevision == 0 {
			return fmt.Errorf("%w: task %q pending budget alert %q missing policy_revision", ErrCorrupt, taskID, b.Pending.ID)
		}
		if t.Active == nil || !t.Stage.Active() || t.Stage == StageCancelRequested || t.Stage == StagePauseRequested || t.Stage == StageReconciling {
			return fmt.Errorf("%w: task %q has pending budget alert in stage %s", ErrCorrupt, taskID, t.Stage)
		}
		if b.Pending.Run != t.Active.Spec.Run {
			return fmt.Errorf("%w: task %q pending budget alert run %q != active run %q", ErrCorrupt, taskID, b.Pending.Run, t.Active.Spec.Run)
		}
	}
	for _, h := range b.History {
		if err := validateBudgetAlertRecord(taskID, h, false); err != nil {
			return err
		}
	}
	return nil
}

func validateBudgetAlertRecord(taskID string, rec budgetAlertRecord, mustBePending bool) error {
	if !budgetAlertIDPattern.MatchString(rec.ID) {
		return fmt.Errorf("%w: task %q budget alert id %q invalid", ErrCorrupt, taskID, rec.ID)
	}
	if !rec.Status.Known() {
		return fmt.Errorf("%w: task %q budget alert status %q invalid", ErrCorrupt, taskID, rec.Status)
	}
	if mustBePending && rec.Status != BudgetAlertPending {
		return fmt.Errorf("%w: task %q pending budget alert status is %q", ErrCorrupt, taskID, rec.Status)
	}
	if !mustBePending && rec.Status == BudgetAlertPending {
		return fmt.Errorf("%w: task %q history budget alert status must not be pending", ErrCorrupt, taskID)
	}
	if rec.Run != "" && !idPattern.MatchString(string(rec.Run)) {
		return fmt.Errorf("%w: task %q budget alert run %q invalid", ErrCorrupt, taskID, rec.Run)
	}
	if len(rec.Triggers) == 0 {
		return fmt.Errorf("%w: task %q budget alert %q has no triggers", ErrCorrupt, taskID, rec.ID)
	}
	for _, tr := range rec.Triggers {
		if !tr.Kind.Known() {
			return fmt.Errorf("%w: task %q budget alert %q unknown trigger %q", ErrCorrupt, taskID, rec.ID, tr.Kind)
		}
	}
	return nil
}

// 接口方法表达式固定预算运行时新增的公开 Go 签名，供后续 backend、UI 单元直接接入。
var (
	_ func(*Runtime, context.Context, string, string, uint64, BudgetPolicyUpdate) (TaskView, error) = (*Runtime).UpdateBudgetPolicy
	_ func(*Runtime, context.Context, string, string, uint64, BudgetDecision) (TaskView, error)     = (*Runtime).ResolveBudgetAlert
	_ func(*Runtime, context.Context, string) (BudgetView, error)                                   = (*Runtime).Budget
	_ func(*Runtime, context.Context, string) (TaskView, error)                                     = (*Runtime).CheckBudget
)
