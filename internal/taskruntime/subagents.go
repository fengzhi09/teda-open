package taskruntime

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"teda/internal/runmodel"
)

const maxPersistedSubagents = 64

func sanitizeRuntimeLabel(s string, max int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return truncate(strings.TrimSpace(b.String()), max)
}

func inheritedDeadlineForTask(t *taskRecord, r *runRecord) *time.Time {
	if r == nil {
		return nil
	}
	var dl *time.Time
	if r.Spec.Spec.Deadline > 0 && !r.Started.IsZero() {
		d := r.Started.Add(r.Spec.Spec.Deadline).UTC()
		dl = &d
	}
	if t != nil {
		if pol := activePolicyForTask(t); pol != nil && pol.Enabled && pol.Deadline != nil && !pol.Deadline.IsZero() {
			bd := pol.Deadline.UTC()
			if dl == nil || bd.Before(*dl) {
				dl = &bd
			}
		}
	}
	return dl
}

// validateRunSubagents 在状态持久化与恢复边界校验运行记录上的全部子运行归属。
func validateRunSubagents(taskID, goalID string, r *runRecord) error {
	if r == nil || len(r.Subagents) == 0 {
		return nil
	}
	if len(r.Subagents) > maxPersistedSubagents {
		return fmt.Errorf("%w: task %q run %q exceeds max subagents %d", ErrCorrupt, taskID, r.Spec.Run, maxPersistedSubagents)
	}
	seen := make(map[string]struct{}, len(r.Subagents))
	rootSession := r.Identity.Session
	for i := range r.Subagents {
		sa := r.Subagents[i]
		if err := sa.Validate(); err != nil {
			return fmt.Errorf("%w: task %q subagent %q invalid: %v", ErrCorrupt, taskID, sa.SessionID, err)
		}
		if _, dup := seen[sa.SessionID]; dup {
			return fmt.Errorf("%w: task %q duplicate subagent %q", ErrCorrupt, taskID, sa.SessionID)
		}
		seen[sa.SessionID] = struct{}{}
		if !sa.BelongsTo(r.Identity, goalID) {
			return fmt.Errorf("%w: task %q subagent %q does not belong to run %q", ErrCorrupt, taskID, sa.SessionID, r.Spec.Run)
		}
		if rootSession == "" {
			rootSession = sa.RootSession
		} else if sa.RootSession != rootSession {
			return fmt.Errorf("%w: task %q subagent %q root_session %q mismatches %q", ErrCorrupt, taskID, sa.SessionID, sa.RootSession, rootSession)
		}
	}
	return nil
}

// upsertRunSubagentLocked 严格按目标、任务、父运行、授权代次、启动身份与受控会话核对后更新子运行状态。
func upsertRunSubagentLocked(t *taskRecord, r *runRecord, incoming runmodel.SubagentState) error {
	if t == nil || r == nil {
		return errStaleRun
	}
	if err := incoming.Validate(); err != nil {
		return fmt.Errorf("%w: subagent state: %v", ErrInvalid, err)
	}
	if !incoming.BelongsTo(r.Identity, t.GoalID) {
		return fmt.Errorf("%w: subagent %q ownership does not match active run %s epoch %d", ErrRevision, incoming.SessionID, r.Spec.Run, r.Spec.GrantEpoch)
	}
	if r.Identity.Session != "" && incoming.RootSession != r.Identity.Session {
		return fmt.Errorf("%w: subagent %q root session %q does not match %q", ErrRevision, incoming.SessionID, incoming.RootSession, r.Identity.Session)
	}
	cp := incoming.Clone()
	cp.GoalID = t.GoalID
	cp.InheritedBudgetRef = t.GoalID
	if cp.InheritedDeadlineAt == nil {
		cp.InheritedDeadlineAt = inheritedDeadlineForTask(t, r)
	}
	if r.Identity.Session == "" {
		r.Identity.Session = cp.RootSession
	}
	for i := range r.Subagents {
		cur := &r.Subagents[i]
		if cur.SessionID != cp.SessionID {
			continue
		}
		if cur.ParentSessionID != cp.ParentSessionID || cur.RootSession != cp.RootSession || cur.Depth != cp.Depth {
			return fmt.Errorf("%w: subagent %q ownership topology changed", ErrRevision, cp.SessionID)
		}
		if !cur.FirstSeenAt.IsZero() && (cp.FirstSeenAt.IsZero() || cur.FirstSeenAt.Before(cp.FirstSeenAt)) {
			cp.FirstSeenAt = cur.FirstSeenAt
		}
		if cur.CancelAttempts > cp.CancelAttempts {
			cp.CancelAttempts = cur.CancelAttempts
		}
		if cp.CancelRequestedAt == nil && cur.CancelRequestedAt != nil {
			ts := *cur.CancelRequestedAt
			cp.CancelRequestedAt = &ts
		}
		if cp.CancelState == runmodel.SubagentCancelNotRequested && cur.CancelState != runmodel.SubagentCancelNotRequested {
			cp.CancelState = cur.CancelState
		}
		*cur = cp
		return nil
	}
	if cp.Depth > 1 && !hasConfirmedSubagent(r, cp.ParentSessionID) {
		return fmt.Errorf("%w: subagent %q parent session %q is unannounced", ErrRevision, cp.SessionID, cp.ParentSessionID)
	}
	if len(r.Subagents) >= maxPersistedSubagents {
		return fmt.Errorf("%w: subagent limit %d exhausted for run %s", ErrLimit, maxPersistedSubagents, r.Spec.Run)
	}
	r.Subagents = append(r.Subagents, cp)
	return nil
}

// mergeRunSubagentsLocked 合并执行器在结束、停止或对账时带回的子运行快照，
// 仅吸收严格通过归属核对的条目，忽略任何越权、旧代次或错绑记录。
func mergeRunSubagentsLocked(t *taskRecord, r *runRecord, list []runmodel.SubagentState) {
	if t == nil || r == nil || len(list) == 0 {
		return
	}
	ordered := runmodel.CloneSubagents(list)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Depth != ordered[j].Depth {
			return ordered[i].Depth < ordered[j].Depth
		}
		return ordered[i].FirstSeenAt.Before(ordered[j].FirstSeenAt)
	})
	for _, sa := range ordered {
		_ = upsertRunSubagentLocked(t, r, sa)
	}
}

// reconcileRunSubagentsLocked 结合容器/沙箱回收核对结果更新全部已登记子运行的最终核对状态。
func reconcileRunSubagentsLocked(r *runRecord, confirmed bool, containerState runmodel.ObservedState, detail string, now time.Time) {
	if r == nil || len(r.Subagents) == 0 {
		return
	}
	cleanDetail := sanitizeRuntimeLabel(detail, 320)
	for i := range r.Subagents {
		sa := &r.Subagents[i]
		if containerState != "" {
			sa.ContainerState = containerState
		}
		if !now.IsZero() {
			sa.UpdatedAt = now
		}
		if confirmed {
			sa.ReconcileState = runmodel.SubagentReconcileTerminated
			if sa.ReconcileDetail == "" || strings.Contains(sa.ReconcileDetail, "未确认") || strings.Contains(sa.ReconcileDetail, "待对账") {
				switch sa.CancelState {
				case runmodel.SubagentCancelConfirmed:
					sa.ReconcileDetail = "子会话已确认取消且执行容器已回收终止"
				case runmodel.SubagentCancelRequested:
					sa.ReconcileDetail = "已发送子会话取消通知（无协议回执），执行容器对账确认已终止"
				case runmodel.SubagentCancelSendFailed:
					sa.ReconcileDetail = "子会话取消通知发送失败，但执行容器对账确认已终止"
				case runmodel.SubagentCancelSkippedUnsupported:
					sa.ReconcileDetail = "子运行仅观察/不支持单独取消，已随执行容器对账确认终止"
				case runmodel.SubagentCancelSkippedTerminated:
					sa.ReconcileDetail = "子运行停止前已处于 idle，执行容器对账确认已终止"
				default:
					if cleanDetail != "" {
						sa.ReconcileDetail = sanitizeRuntimeLabel("执行容器对账确认已终止（"+cleanDetail+"）", 512)
					} else {
						sa.ReconcileDetail = "执行容器对账确认已终止"
					}
				}
			}
			continue
		}
		sa.ReconcileState = runmodel.SubagentReconcileUnconfirmed
		prefix := "停止或回收尚未确认，保留未确认状态并阻止重发"
		switch sa.CancelState {
		case runmodel.SubagentCancelSendFailed:
			prefix = "子会话取消通知发送失败且执行容器未确认停止，阻止重发"
		case runmodel.SubagentCancelRequested:
			prefix = "已发子会话取消但无回执且执行容器未确认停止，阻止重发"
		case runmodel.SubagentCancelSkippedUnsupported:
			prefix = "子运行仅观察/不支持单独取消且执行容器未确认停止，阻止重发"
		case runmodel.SubagentCancelSkippedTerminated:
			prefix = "子运行上次报告 idle，但执行容器未确认停止，阻止重发"
		}
		if cleanDetail != "" {
			sa.ReconcileDetail = sanitizeRuntimeLabel(prefix+"（"+cleanDetail+"）", 512)
		} else {
			sa.ReconcileDetail = prefix
		}
	}
}

func hasConfirmedSubagent(r *runRecord, sessionID string) bool {
	if r == nil || sessionID == "" {
		return false
	}
	for i := range r.Subagents {
		if r.Subagents[i].SessionID == sessionID {
			return true
		}
	}
	return false
}

// syncRunSubagentsFromOutcome 在执行器返回后持久化经过归属核对的子运行快照与受控根会话 ID。
func (rt *Runtime) syncRunSubagentsFromOutcome(taskID string, spec runmodel.RunSpec, outcome runmodel.ExecutionOutcome) {
	if outcome.Identity.Run != "" && !sameIdentity(outcome.Identity, spec) {
		return
	}
	if outcome.Identity.Session == "" && len(outcome.Subagents) == 0 {
		return
	}
	_ = rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run || t.Active.Spec.GrantEpoch != spec.GrantEpoch {
			return nil
		}
		if outcome.Identity.Session != "" && t.Active.Identity.Session == "" {
			t.Active.Identity.Session = outcome.Identity.Session
		}
		mergeRunSubagentsLocked(t, t.Active, outcome.Subagents)
		t.UpdatedAt = rt.now()
		return nil
	})
}

// syncRunSubagentsFromStop 把 Stop 回执中的子运行核对状态合并进活跃 run（含未确认保留）。
func (rt *Runtime) syncRunSubagentsFromStop(taskID string, spec runmodel.RunSpec, receipt runmodel.StopReceipt, confirmed bool, detail string) {
	if receipt.Identity.Run != "" && !sameIdentity(receipt.Identity, spec) {
		return
	}
	_ = rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run || t.Active.Spec.GrantEpoch != spec.GrantEpoch {
			return nil
		}
		if receipt.Identity.Session != "" && t.Active.Identity.Session == "" {
			t.Active.Identity.Session = receipt.Identity.Session
		}
		mergeRunSubagentsLocked(t, t.Active, receipt.Subagents)
		cState := runmodel.ObservedUnknown
		if confirmed {
			cState = runmodel.ObservedTerminated
			if len(t.Active.Subagents) > 0 && t.Active.Subagents[0].ContainerState == runmodel.ObservedMissing {
				cState = runmodel.ObservedMissing
			}
		}
		reconcileRunSubagentsLocked(t.Active, confirmed, cState, detail, rt.now())
		t.UpdatedAt = rt.now()
		return nil
	})
}
