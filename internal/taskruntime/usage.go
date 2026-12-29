package taskruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"teda/internal/budget"
	"teda/internal/runmodel"
)

// 用量核算的阶段标识。阶段与运行共同确定一条 Attempt；同一运行内的规划与实现分别计量。
const (
	UsagePhaseExecute   = "execute"
	UsagePhasePlan      = "plan"
	UsagePhaseImplement = "implement"
)

// defaultUnreportedUsageReason 是阶段刚启动、尚未收到任何用量事件时的默认占位原因。
const defaultUnreportedUsageReason = "执行器尚未报告用量"

// UsagePricing 是一次运行可选的参考计价信息。Model 是用户选定的计价参照模型名，
// 只用于核算，不切换实际模型；Price 是对应的单价修订。
type UsagePricing struct {
	Model string
	Price budget.PriceRevision
}

// AttemptUsageView 是一条按运行与阶段关联的用量记录。
type AttemptUsageView struct {
	ID              string               `json:"id,omitempty"`
	Run             runmodel.RunID       `json:"run"`
	Attempt         int                  `json:"attempt"`
	Phase           string               `json:"phase"`
	ParentAttemptID string               `json:"parent_attempt_id,omitempty"`
	Covers          []string             `json:"covers,omitempty"`
	Provider        string               `json:"provider,omitempty"`
	Model           budget.Model         `json:"model"`
	Price           budget.PriceRevision `json:"price"`
	Usage           budget.Usage         `json:"usage"`
	ContextTokens   *int64               `json:"context_tokens,omitempty"`
	WindowTokens    *int64               `json:"window_tokens,omitempty"`
	Reference       budget.ExactAmount   `json:"reference"`
	StartedAt       time.Time            `json:"started_at"`
	EndedAt         *time.Time           `json:"ended_at,omitempty"`
	WallClock       time.Duration        `json:"wall_clock"`
}

// UsageView 是任务级用量与墙钟汇总，供 backend、TUI 与 Web 共用。
// 金额只是按参考单价的核算，不是实扣，也不构成执行限制。
type UsageView struct {
	TaskID           string                  `json:"task_id"`
	GoalID           string                  `json:"goal_id"`
	ProfileRef       string                  `json:"profile_ref,omitempty"`
	ProfileDigest    string                  `json:"profile_digest,omitempty"`
	Runs             int                     `json:"runs"`
	Phases           int                     `json:"phases"`
	UnknownPhases    int                     `json:"unknown_phases"`
	WallClock        time.Duration           `json:"wall_clock"`
	WallClockByPhase []budget.PhaseWallClock `json:"wall_clock_by_phase,omitempty"`
	Summary          budget.Summary          `json:"summary"`
	Attempts         []AttemptUsageView      `json:"attempts"`
}

// GoalUsageView 是同一目标下多个 Task 的用量与墙钟汇总。跨 Task 只合计已知部分，
// 任何缺口都保留在 UnknownPhases 与 Summary 中，不按零元处理。
type GoalUsageView struct {
	GoalID        string         `json:"goal_id"`
	Tasks         []string       `json:"tasks"`
	Runs          int            `json:"runs"`
	Phases        int            `json:"phases"`
	UnknownPhases int            `json:"unknown_phases"`
	WallClock     time.Duration  `json:"wall_clock"`
	Summary       budget.Summary `json:"summary"`
}

// goalIDForSpec 运行时的目标归属：优先使用显式 GoalID，其次编码套件登记的目标，
// 否则以 TaskID 标识该任务自身的目标，不从目标文本推断同一目标。
func goalIDForSpec(spec runmodel.TaskSpec, taskID string) string {
	if spec.GoalID != "" {
		return spec.GoalID
	}
	if spec.CodingSOP != nil && spec.CodingSOP.GoalID != "" {
		return spec.CodingSOP.GoalID
	}
	return taskID
}

func validGoalID(id string) bool {
	if id == "" || strings.TrimSpace(id) != id || !utf8.ValidString(id) || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func usageAttemptID(run runmodel.RunID, phase string) string {
	return "u-" + string(run) + "-" + phase
}

func subagentSessionKey(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:6])
}

func usageSubagentAttemptID(run runmodel.RunID, phase, subagentSession string) string {
	return "u-" + string(run) + "-" + phase + "-sa-" + subagentSessionKey(subagentSession)
}

func subagentUsagePhase(phase, subagentSession string) string {
	base := phase
	if len(base) > 40 {
		base = base[:40]
	}
	return base + ":sa:" + subagentSessionKey(subagentSession)
}

// ensureLedger 返回任务账本，必要时创建。调用方必须处于 mutate 事务内。
func ensureLedger(t *taskRecord) *budget.Ledger {
	if t.Ledger == nil {
		t.Ledger = budget.NewLedger()
	}
	return t.Ledger
}

// replaceLedgerAttempt 以相同 ID 替换账本记录，其余记录保持原顺序。
// budget.Ledger 只提供幂等 Add，没有更新接口，因此在账本重建时完成替换，不另造账本。
func replaceLedgerAttempt(l *budget.Ledger, next budget.Attempt) error {
	attempts := l.Attempts()
	out := budget.NewLedger()
	replaced := false
	for _, a := range attempts {
		if a.ID == next.ID {
			if err := out.Add(next); err != nil {
				return err
			}
			replaced = true
			continue
		}
		if err := out.Add(a); err != nil {
			return err
		}
	}
	if !replaced {
		return l.Add(next)
	}
	*l = *out
	return nil
}

// toBudgetTokens 把执行器证据映射为核算证据。非回执证据保持 Known == false。
func toBudgetTokens(u runmodel.UsageTokens) budget.Tokens {
	switch u.Kind {
	case runmodel.UsageTokenReceipt:
		return budget.KnownTokens(u.Count, u.Source)
	case runmodel.UsageTokenContext:
		return budget.NonReceiptTokens(budget.EvidenceContextUsage, u.Source, u.Reason)
	case runmodel.UsageTokenWindow:
		return budget.NonReceiptTokens(budget.EvidenceMaxWindow, u.Source, u.Reason)
	default:
		return budget.UnknownTokens(u.Reason)
	}
}

// usageStrength 表明证据的可信程度：回执高于窗口证据，窗口证据高于未知。
func usageStrength(u runmodel.UsageTokens) int {
	switch u.Kind {
	case runmodel.UsageTokenReceipt:
		return 3
	case runmodel.UsageTokenContext, runmodel.UsageTokenWindow:
		return 2
	default:
		return 1
	}
}

// mergeUsage 把新证据并入已有用量：累计证据替换旧值，增量回执累加；
// 已知回执不会被后来的未知或窗口证据降级。
func mergeUsage(cur budget.Usage, ev runmodel.UsageEvidence) budget.Usage {
	next := budget.Usage{Input: toBudgetTokens(ev.Input), Output: toBudgetTokens(ev.Output)}
	if ev.Cumulative {
		// 累计证据只有在更强或同等可信时才替换，避免用窗口证据覆盖已有回执。
		if strengthOf(cur.Input) > usageStrength(ev.Input) {
			next.Input = cur.Input
		}
		if strengthOf(cur.Output) > usageStrength(ev.Output) {
			next.Output = cur.Output
		}
		return next
	}
	if cur.Input.Kind == budget.EvidenceReceipt && ev.Input.Kind == runmodel.UsageTokenReceipt {
		next.Input = budget.KnownTokens(cur.Input.Count+ev.Input.Count, ev.Input.Source)
	} else if strengthOf(cur.Input) > usageStrength(ev.Input) {
		next.Input = cur.Input
	}
	if cur.Output.Kind == budget.EvidenceReceipt && ev.Output.Kind == runmodel.UsageTokenReceipt {
		next.Output = budget.KnownTokens(cur.Output.Count+ev.Output.Count, ev.Output.Source)
	} else if strengthOf(cur.Output) > usageStrength(ev.Output) {
		next.Output = cur.Output
	}
	return next
}

func strengthOf(t budget.Tokens) int {
	switch {
	case t.Kind == budget.EvidenceReceipt:
		return 3
	case t.Kind == budget.EvidenceContextUsage || t.Kind == budget.EvidenceMaxWindow:
		return 2
	default:
		return 1
	}
}

// upsertUsageAttempt 创建或更新运行阶段的核算记录。首次创建时用量保持未知并说明缺项，
// 绝不从模型文本或上下文窗口推断本次消耗。
func (rt *Runtime) upsertUsageAttempt(t *taskRecord, spec runmodel.RunSpec, phase string, apply func(*budget.Attempt)) error {
	return rt.upsertUsageAttemptByID(t, spec, usageAttemptID(spec.Run, phase), phase, "", apply)
}

func (rt *Runtime) upsertUsageAttemptByID(t *taskRecord, spec runmodel.RunSpec, id, phase, parentAttemptID string, apply func(*budget.Attempt)) error {
	if !runmodel.ValidUsagePhase(phase) {
		return fmt.Errorf("%w: usage phase %q", ErrInvalid, phase)
	}
	l := ensureLedger(t)
	existing, ok := l.Get(id)
	next := existing
	next.ID, next.GoalID, next.RunID, next.PhaseID = id, t.GoalID, string(spec.Run), phase
	if parentAttemptID != "" {
		next.ParentAttemptID = parentAttemptID
	}
	if !ok {
		next.StartedAt = rt.now()
		next.Model = budget.Model{Requested: spec.Spec.Runtime.Model}
		next.Usage = budget.Usage{Input: budget.UnknownTokens(defaultUnreportedUsageReason), Output: budget.UnknownTokens(defaultUnreportedUsageReason)}
	}
	if next.Model.Requested == "" {
		next.Model.Requested = spec.Spec.Runtime.Model
	}
	if rt.cfg.ResolvePricing != nil {
		if p, err := rt.cfg.ResolvePricing(spec); err == nil {
			if p.Model != "" {
				next.Model.Pricing = p.Model
			}
			if p.Price.Validate() == nil {
				next.Price = p.Price
			}
		}
	}
	if apply != nil {
		apply(&next)
	}
	if next.StartedAt.IsZero() {
		next.StartedAt = rt.now()
	}
	if err := next.Validate(); err != nil {
		return fmt.Errorf("%w: usage attempt: %v", ErrCorrupt, err)
	}
	if !ok {
		return l.Add(next)
	}
	return replaceLedgerAttempt(l, next)
}

func addCoverUnique(covers []string, childID string) []string {
	for _, c := range covers {
		if c == childID {
			return covers
		}
	}
	return append(covers, childID)
}

// beginUsageAttempt 在事务内登记一个执行阶段的开始。没有执行就不会有用量记录。
func (rt *Runtime) beginUsageAttempt(st *persisted, taskID string, spec runmodel.RunSpec, phase string) error {
	t := st.Tasks[taskID]
	if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
		return errStaleRun
	}
	if err := rt.upsertUsageAttempt(t, spec, phase, nil); err != nil {
		return err
	}
	touchBudgetPhaseStart(t, rt.now())
	return nil
}

// beginExecutionPhase 原子地推进执行阶段并登记该阶段的用量记录。
func (rt *Runtime) beginExecutionPhase(taskID string, spec runmodel.RunSpec, phase string, stage Stage, text string) error {
	return rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
			return errStaleRun
		}
		if (t.Stage == StageCancelRequested || t.Stage == StagePauseRequested) && stage != t.Stage && stage != StageCanceled && stage != StagePaused {
			return nil
		}
		setRunDispatch(t.Active, phase)
		if phase == UsagePhaseImplement {
			t.Active.retainCheckpointInputs()
		}
		t.Stage = stage
		t.UpdatedAt = rt.now()
		if err := rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventStageChanged, text); err != nil {
			return err
		}
		return rt.beginUsageAttempt(st, taskID, spec, phase)
	})
}

// beginUsagePhase 只登记阶段开始，不改变任务阶段（编码套件的规划节点在 running 之前执行）。
func (rt *Runtime) beginUsagePhase(taskID string, spec runmodel.RunSpec, phase string) error {
	return rt.mutate(func(st *persisted) error {
		if err := rt.beginUsageAttempt(st, taskID, spec, phase); err != nil {
			return err
		}
		setRunDispatch(st.Tasks[taskID].Active, phase)
		return nil
	})
}

type usagePayloadCanonical struct {
	SubagentSession  string               `json:"subagentSession,omitempty"`
	IncludedInParent bool                 `json:"includedInParent,omitempty"`
	Provider         string               `json:"provider,omitempty"`
	RequestedModel   string               `json:"requestedModel,omitempty"`
	ActualModel      string               `json:"actualModel,omitempty"`
	Input            runmodel.UsageTokens `json:"input"`
	Output           runmodel.UsageTokens `json:"output"`
	ContextTokens    *int64               `json:"contextTokens,omitempty"`
	WindowTokens     *int64               `json:"windowTokens,omitempty"`
	Cumulative       bool                 `json:"cumulative,omitempty"`
	Source           string               `json:"source,omitempty"`
}

// usagePayloadDigest 计算回执稳定业务载荷的摘要（严格排除物理时间 At、Run、Phase、ReceiptID）。
func usagePayloadDigest(ev runmodel.UsageEvidence) string {
	b, err := json.Marshal(usagePayloadCanonical{
		SubagentSession:  ev.SubagentSession,
		IncludedInParent: ev.IncludedInParent,
		Provider:         ev.Provider,
		RequestedModel:   ev.RequestedModel,
		ActualModel:      ev.ActualModel,
		Input:            ev.Input,
		Output:           ev.Output,
		ContextTokens:    ev.ContextTokens,
		WindowTokens:     ev.WindowTokens,
		Cumulative:       ev.Cumulative,
		Source:           ev.Source,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// usageEvidenceKey 生成去重键：有稳定 ReceiptID 时按 ID 去重（在同 Goal 内跨运行与父子生效），
// 无 ID 时按 Run + Phase + SubagentSession + 稳定业务载荷去重（排除 At，并保留不同 Run 的独立重试计量）。
func usageEvidenceKey(ev runmodel.UsageEvidence, phase, payloadDigest string) (string, bool) {
	if ev.ReceiptID != "" {
		return "id:" + ev.ReceiptID, true
	}
	b, err := json.Marshal(struct {
		Run             runmodel.RunID `json:"run"`
		Phase           string         `json:"phase"`
		SubagentSession string         `json:"subagentSession,omitempty"`
		Payload         string         `json:"payload"`
	}{Run: ev.Run, Phase: phase, SubagentSession: ev.SubagentSession, Payload: payloadDigest})
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(b)
	return "no-id:" + hex.EncodeToString(sum[:]), false
}

func legacyUsageEvidenceDigest(ev runmodel.UsageEvidence) string {
	b, err := json.Marshal(ev)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func seenLegacyUsage(t *taskRecord, digest string) bool {
	if digest == "" {
		return false
	}
	for _, d := range t.UsageSeen {
		if d == digest {
			return true
		}
	}
	return false
}

func lookupUsageReceipt(st *persisted, t *taskRecord, key string, byID bool) (string, bool) {
	if key == "" {
		return "", false
	}
	if byID {
		for _, other := range st.Tasks {
			if other == nil || other.GoalID != t.GoalID {
				continue
			}
			if d, ok := other.UsageReceipts[key]; ok {
				return d, true
			}
		}
		return "", false
	}
	if d, ok := t.UsageReceipts[key]; ok {
		return d, true
	}
	return "", false
}

func rememberUsageReceipt(t *taskRecord, key, payloadDigest string) {
	if key == "" {
		return
	}
	if t.UsageReceipts == nil {
		t.UsageReceipts = make(map[string]string)
	}
	t.UsageReceipts[key] = payloadDigest
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// recordUsage 把执行器报告的用量证据写入运行账本。
// 有 ReceiptID 时在同目标内按 ID 幂等去重、载荷不同报错冲突、不同 ID 即使同值独立计量；
// 无 ReceiptID 时按不含 At 的稳定业务字段去重，同时保留不同运行的独立重试计量。
func (rt *Runtime) recordUsage(taskID string, run runmodel.RunID, phase string, ev runmodel.UsageEvidence) error {
	if ev.Run != "" && ev.Run != run {
		return fmt.Errorf("%w: usage evidence bound to run %s, observer is %s", ErrStage, ev.Run, run)
	}
	ev.Run = run
	if phase == "" {
		phase = ev.Phase
	}
	if phase == "" {
		return fmt.Errorf("%w: usage evidence phase missing", ErrInvalid)
	}
	if err := ev.Validate(); err != nil {
		return fmt.Errorf("%w: usage evidence: %v", ErrInvalid, err)
	}
	payloadDigest := usagePayloadDigest(ev)
	key, byID := usageEvidenceKey(ev, phase, payloadDigest)
	legacyDigest := legacyUsageEvidenceDigest(ev)
	rt.mu.Lock()
	w := rt.workers[taskID]
	var streamNano int64
	if w != nil {
		streamNano = w.lastStreamProgress.Load()
	}
	rt.mu.Unlock()
	var timeStopReason string
	err := rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != run {
			return errStaleRun
		}
		if ev.SubagentSession != "" && !hasConfirmedSubagent(t.Active, ev.SubagentSession) {
			return fmt.Errorf("%w: usage evidence subagent %q is not confirmed on active run %s", ErrStage, ev.SubagentSession, run)
		}
		if existingDigest, ok := lookupUsageReceipt(st, t, key, byID); ok {
			if byID && existingDigest != payloadDigest {
				return fmt.Errorf("%w: usage receipt %q payload conflict", budget.ErrRecordConflict, ev.ReceiptID)
			}
			return nil
		}
		if !byID && seenLegacyUsage(t, legacyDigest) {
			rememberUsageReceipt(t, key, payloadDigest)
			return nil
		}
		applyEv := func(a *budget.Attempt) {
			if ev.Provider != "" {
				a.Provider = ev.Provider
			}
			if ev.RequestedModel != "" {
				a.Model.Requested = ev.RequestedModel
			}
			if ev.ActualModel != "" {
				a.Model.Actual = ev.ActualModel
			}
			if ev.ContextTokens != nil {
				a.ContextTokens = cloneInt64Ptr(ev.ContextTokens)
			}
			if ev.WindowTokens != nil {
				a.WindowTokens = cloneInt64Ptr(ev.WindowTokens)
			}
			a.Usage = mergeUsage(a.Usage, ev)
		}
		reportedAttemptID := usageAttemptID(run, phase)
		if ev.SubagentSession != "" {
			parentID := usageAttemptID(run, phase)
			childID := usageSubagentAttemptID(run, phase, ev.SubagentSession)
			childPhase := subagentUsagePhase(phase, ev.SubagentSession)
			reportedAttemptID = childID
			// 先确保父阶段 Attempt 存在，保证子运行按同一 GoalID 挂载在父运行下。
			if err := rt.upsertUsageAttempt(t, activeSpec(t), phase, nil); err != nil {
				return err
			}
			if err := rt.upsertUsageAttemptByID(t, activeSpec(t), childID, childPhase, parentID, applyEv); err != nil {
				return err
			}
			if ev.IncludedInParent {
				if err := rt.upsertUsageAttempt(t, activeSpec(t), phase, func(parent *budget.Attempt) {
					parent.Covers = addCoverUnique(parent.Covers, childID)
				}); err != nil {
					return err
				}
			}
		} else {
			if err := rt.upsertUsageAttempt(t, activeSpec(t), phase, applyEv); err != nil {
				return err
			}
		}
		rememberUsageReceipt(t, key, payloadDigest)
		if t.Budget != nil {
			now := rt.now()
			markBudgetPhaseReported(t, reportedAttemptID)
			if ev.HasReceipt() {
				touchBudgetProgress(t, now)
			}
			_, reason, err := rt.recordOrMergeBudgetAlertLocked(st, t, phase, false, now, streamNano)
			if err != nil {
				return err
			}
			timeStopReason = reason
		}
		return nil
	})
	if err == nil && timeStopReason != "" && w != nil {
		w.triggerBudgetStop(timeStopReason)
	}
	return err
}

func activeSpec(t *taskRecord) runmodel.RunSpec {
	if t.Active == nil {
		return runmodel.RunSpec{}
	}
	return t.Active.Spec
}

// finishUsagePhase 在单阶段（如规划节点）确认停止后关闭该阶段及其挂载子运行的核算区间。
func (rt *Runtime) finishUsagePhase(taskID string, run runmodel.RunID, phase string) error {
	return rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Ledger == nil {
			return nil
		}
		id := usageAttemptID(run, phase)
		at := rt.now()
		for _, a := range t.Ledger.Attempts() {
			if a.ID != id && !(a.RunID == string(run) && a.ParentAttemptID == id) {
				continue
			}
			if a.EndedAt != nil {
				pruneBudgetReportedPhase(t, a.ID)
				continue
			}
			end := at
			if end.Before(a.StartedAt) {
				end = a.StartedAt
			}
			a.EndedAt = &end
			if err := replaceLedgerAttempt(t.Ledger, a); err != nil {
				return err
			}
			pruneBudgetReportedPhase(t, a.ID)
		}
		if t.Budget != nil {
			t.Budget.CallBaselineAt = time.Time{}
			clearBudgetContinueForPhase(t, run, phase, id)
		}
		return nil
	})
}

// finishUsageRun 在运行结束或暂停提交时关闭该运行全部未结束的核算区间。
// 停止未确认时不调用：容器可能仍在运行，区间保持开放直到对账确认。
func (rt *Runtime) finishUsageRun(t *taskRecord, run runmodel.RunID) error {
	if t.Ledger == nil {
		return nil
	}
	at := rt.now()
	for _, a := range t.Ledger.Attempts() {
		if a.RunID != string(run) || a.EndedAt != nil {
			continue
		}
		if at.Before(a.StartedAt) {
			at = a.StartedAt
		}
		ended := at
		a.EndedAt = &ended
		if err := replaceLedgerAttempt(t.Ledger, a); err != nil {
			return err
		}
		pruneBudgetReportedPhase(t, a.ID)
	}
	return nil
}

func pruneBudgetReportedPhase(t *taskRecord, attemptID string) {
	if t == nil || t.Budget == nil || len(t.Budget.ReportedPhases) == 0 {
		return
	}
	out := t.Budget.ReportedPhases[:0]
	for _, id := range t.Budget.ReportedPhases {
		if id != attemptID {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		t.Budget.ReportedPhases = nil
	} else {
		t.Budget.ReportedPhases = out
	}
}

// usageView 计算任务级用量视图。调用方必须持有 rt.mu 或正在读取已提交的快照。
func usageView(t *taskRecord, now time.Time) *UsageView {
	v := &UsageView{TaskID: t.ID, GoalID: t.GoalID, ProfileRef: t.Spec.Runtime.Ref, ProfileDigest: t.Spec.Runtime.Digest}
	if t.Ledger == nil {
		return v
	}
	attempts := t.Ledger.Attempts()
	runOrder := make(map[string]int, len(attempts))
	for _, a := range attempts {
		if _, ok := runOrder[a.RunID]; !ok {
			runOrder[a.RunID] = len(runOrder) + 1
		}
	}
	covered := coveredAttemptSet(attempts)
	v.Runs, v.Phases = len(runOrder), len(attempts)
	v.Attempts = make([]AttemptUsageView, 0, len(attempts))
	for _, a := range attempts {
		av := AttemptUsageView{ID: a.ID, Run: runmodel.RunID(a.RunID), Attempt: runOrder[a.RunID], Phase: a.PhaseID,
			ParentAttemptID: a.ParentAttemptID,
			Covers:          append([]string(nil), a.Covers...),
			Provider:        a.Provider, Model: a.Model, Price: a.Price, Usage: a.Usage,
			ContextTokens: cloneInt64Ptr(a.ContextTokens), WindowTokens: cloneInt64Ptr(a.WindowTokens),
			StartedAt: a.StartedAt, EndedAt: a.EndedAt}
		av.Reference, _ = a.Actual()
		if a.EndedAt != nil {
			av.WallClock = a.EndedAt.Sub(a.StartedAt)
		} else if !now.IsZero() && now.After(a.StartedAt) {
			av.WallClock = now.Sub(a.StartedAt)
		}
		if _, isCovered := covered[a.ID]; !isCovered && (!a.Usage.Input.Known || !a.Usage.Output.Known) {
			v.UnknownPhases++
		}
		v.Attempts = append(v.Attempts, av)
	}
	filter := budget.Filter{GoalID: t.GoalID}
	if s, err := t.Ledger.Summary(filter); err == nil {
		v.Summary = s
	}
	if !now.IsZero() {
		if d, err := t.Ledger.WallClock(now, filter); err == nil {
			v.WallClock = d
		}
		if p, err := t.Ledger.WallClockByPhase(now, filter); err == nil {
			v.WallClockByPhase = p
		}
	}
	return v
}

// Usage 返回任务的用量与墙钟汇总。金额按参考单价核算，未知项保持未知。
func (rt *Runtime) Usage(ctx context.Context, taskID string) (UsageView, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		return UsageView{}, ErrNotFound
	}
	v := usageView(t, rt.now())
	if v == nil {
		return UsageView{}, nil
	}
	return *v, nil
}

// GoalUsage 汇总同一目标下全部 Task 的用量与墙钟。多个 Task 归属同一 Goal 时按目标合计，
// 已知部分按币种分别累计，任何 Task 的缺口都保留为未知。
func (rt *Runtime) GoalUsage(ctx context.Context, goalID string) (GoalUsageView, error) {
	if !validGoalID(goalID) {
		return GoalUsageView{}, fmt.Errorf("%w: goal id", ErrInvalid)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	out := GoalUsageView{GoalID: goalID, Tasks: []string{}}
	combined := budget.NewLedger()
	runs := map[string]struct{}{}
	for id, t := range rt.st.Tasks {
		if t == nil || t.GoalID != goalID || t.Ledger == nil {
			continue
		}
		out.Tasks = append(out.Tasks, id)
		attempts := t.Ledger.Attempts()
		if len(attempts) == 0 {
			continue
		}
		for _, a := range attempts {
			runs[a.RunID] = struct{}{}
			if err := combined.Add(a); err != nil {
				return GoalUsageView{}, fmt.Errorf("%w: goal usage: %v", ErrCorrupt, err)
			}
		}
		out.Phases += len(attempts)
	}
	allCombined := combined.Attempts()
	coveredAll := coveredAttemptSet(allCombined)
	for _, a := range allCombined {
		if _, isCovered := coveredAll[a.ID]; !isCovered && (!a.Usage.Input.Known || !a.Usage.Output.Known) {
			out.UnknownPhases++
		}
	}
	sort.Strings(out.Tasks)
	out.Runs = len(runs)
	filter := budget.Filter{GoalID: goalID}
	if s, err := combined.Summary(filter); err == nil {
		out.Summary = s
	}
	if d, err := combined.WallClock(rt.now(), filter); err == nil {
		out.WallClock = d
	}
	return out, nil
}

func coveredAttemptSet(attempts []budget.Attempt) map[string]struct{} {
	present := make(map[string]struct{}, len(attempts))
	for _, a := range attempts {
		present[a.ID] = struct{}{}
	}
	covered := make(map[string]struct{})
	for _, a := range attempts {
		for _, cid := range a.Covers {
			if _, ok := present[cid]; ok {
				covered[cid] = struct{}{}
			}
		}
	}
	return covered
}
