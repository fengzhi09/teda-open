package personverify

import (
	"encoding/json"
	"time"
)

// ActionScope 是可信宿主在阶段二完成本人与动作确认后解析出的显式范围。
// 字段只能来自已验证本人会话和原任务记录，不能由模型、普通 Web 登录态或 DTO 补足。
type ActionScope struct {
	PersonID       string `json:"person_id"`
	WorkspaceID    string `json:"workspace_id"`
	SpaceID        string `json:"space_id"`
	ProjectID      string `json:"project_id"`
	GoalID         string `json:"goal_id"`
	GoalRevision   uint64 `json:"goal_revision"`
	TaskID         string `json:"task_id"`
	Role           string `json:"role"`
	RoleRevision   uint64 `json:"role_revision"`
	Purpose        string `json:"purpose"`
	AuthGeneration uint64 `json:"auth_generation"`
}

func validActionScope(s ActionScope) bool {
	return validID(s.PersonID) && validID(s.WorkspaceID) && validID(s.SpaceID) && validID(s.ProjectID) && validID(s.GoalID) &&
		s.GoalRevision > 0 && validID(s.TaskID) && validID(s.Role) && s.RoleRevision > 0 && validID(s.Purpose) && s.AuthGeneration > 0
}

func scopeMatchesBinding(s ActionScope, b Binding) bool {
	return s.PersonID == b.PersonID && s.WorkspaceID == b.WorkspaceID && s.SpaceID == b.SpaceID && s.ProjectID == b.ProjectID &&
		s.GoalID == b.GoalID && s.GoalRevision == b.GoalRevision && s.TaskID == b.TaskID &&
		s.Role == b.Role && s.RoleRevision == b.RoleRevision && s.Purpose == b.Purpose && s.AuthGeneration == b.AuthGeneration
}

// hostAuthorized 只核对宿主传入的当前受信绑定和服务快照，不读取 Authority，也不做任何 I/O。
// T316 负责在进入共同 ledger.Update 前解析 verifiedPerson，并保证授权版本比较与提交同序。
func hostAuthorized(h HostConfig, now time.Time) bool {
	if !validBinding(h.Binding) || !validService(h.Service) {
		return false
	}
	if !h.Binding.ExpiresAt.IsZero() && !now.Before(h.Binding.ExpiresAt) {
		return false
	}
	return true
}

func checkSnapshotAction(raw json.RawMessage, scope ActionScope, host HostConfig, ref string, now time.Time) (*state, *Record, error) {
	if !validID(ref) || !validActionScope(scope) {
		return nil, nil, ErrInvalid
	}
	st, err := loadState(raw)
	if err != nil {
		return nil, nil, err
	}
	rec := st.Requests[ref]
	if rec == nil {
		return nil, nil, ErrNotFound
	}
	if rec.RequestRef != ref || host.Binding.RequestRef != ref {
		return nil, nil, ErrDenied
	}
	if !hostAuthorized(host, now) || !matches(rec, host) || !scopeMatchesBinding(scope, rec.Binding) {
		return nil, nil, ErrDenied
	}
	return st, rec, nil
}

// CancelInSnapshot 在调用方已打开的 ledger.Update 内取消当前已登记且经确认的引用。
// 仅使用当前快照做内存计算，只替换 person_verify 键并保留其他顶层字段；不开启事务或 I/O。
func CancelInSnapshot(raw json.RawMessage, scope ActionScope, host HostConfig, ref string, now time.Time) (json.RawMessage, View, bool, error) {
	st, rec, err := checkSnapshotAction(raw, scope, host, ref, now)
	if err != nil {
		return nil, View{}, false, err
	}
	return cancelRecord(raw, st, rec, now)
}

func cancelRecord(raw json.RawMessage, st *state, rec *Record, now time.Time) (json.RawMessage, View, bool, error) {
	if !now.Before(rec.ExpiresAt) && slotActive(rec) {
		rec.Status, rec.Reason, rec.UpdatedAt = StatusExpired, ReasonExpired, now
		next, err := saveState(raw, st)
		if err != nil {
			return nil, View{}, false, err
		}
		return next, viewOf(rec, now), true, nil
	}
	switch rec.Status {
	case StatusPending, StatusPendingCheck:
		rec.Status, rec.Reason, rec.UpdatedAt = StatusCancelled, ReasonCancelled, now
		next, err := saveState(raw, st)
		if err != nil {
			return nil, View{}, false, err
		}
		return next, viewOf(rec, now), true, nil
	case StatusVerified, StatusRejected, StatusCancelled, StatusExpired, StatusRevoked:
		return raw, viewOf(rec, now), false, nil
	default:
		return nil, View{}, false, ErrClosed
	}
}

// ConsumeOnceInSnapshot 在调用方已打开的 ledger.Update 内消费已核验结果一次。
// 仅使用当前快照做内存计算，只替换 person_verify 键并保留其他顶层字段；不开启事务或 I/O。
func ConsumeOnceInSnapshot(raw json.RawMessage, scope ActionScope, host HostConfig, ref string, now time.Time) (json.RawMessage, bool, error) {
	st, rec, err := checkSnapshotAction(raw, scope, host, ref, now)
	if err != nil {
		return nil, false, err
	}
	return consumeRecord(raw, st, rec, now)
}

func consumeRecord(raw json.RawMessage, st *state, rec *Record, now time.Time) (json.RawMessage, bool, error) {
	if rec.Status != StatusVerified {
		return nil, false, ErrClosed
	}
	if !now.Before(rec.ExpiresAt) {
		return nil, false, ErrExpired
	}
	if rec.ConsumedAt != nil {
		return raw, false, nil
	}
	t := now
	rec.ConsumedAt = &t
	rec.UpdatedAt = now
	next, err := saveState(raw, st)
	if err != nil {
		return nil, false, err
	}
	return next, true, nil
}
