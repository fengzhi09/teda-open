package personverify

import (
	"context"
	"time"
)

// PersonScope 是受信本人入口完成身份解析后给出的显式范围：本人、原目标及其修订、任务。
// 这些字段必须由宿主从已认证入口解析，不能由模型、reader/admin 角色或普通 Web 登录态补足。
type PersonScope struct {
	PersonID     string `json:"person_id"`
	GoalID       string `json:"goal_id"`
	GoalRevision uint64 `json:"goal_revision"`
	TaskID       string `json:"task_id"`
}

// Projection 是供受信本人入口展示的只读脱敏投影。
// 它只含本人可确认的请求信息与当前可取消标志，不含绑定身份细节、秘密或服务响应。
type Projection struct {
	RequestRef   string    `json:"request_ref"`
	GoalID       string    `json:"goal_id"`
	GoalRevision uint64    `json:"goal_revision"`
	TaskID       string    `json:"task_id"`
	Requester    string    `json:"requester"`
	ServiceName  string    `json:"service_name"`
	Purpose      string    `json:"purpose"`
	Method       string    `json:"method"`
	Status       string    `json:"status"`
	ExpiresAt    time.Time `json:"expires_at"`
	Cancellable  bool      `json:"cancellable"`
}

func validScope(s PersonScope) bool {
	return validID(s.PersonID) && validID(s.GoalID) && s.GoalRevision > 0 && validID(s.TaskID)
}

// Project 通过 ledger.View 只读返回当前授权下与显式本人范围严格匹配的已发布记录。
// 未发布、范围不符、已撤权、换版或记录与当前权威绑定不一致时一律无数据（false）。
// 本方法不写入账本；取消仍只由受信宿主调用 Engine.Cancel 完成。
func (e *Engine) Project(ctx context.Context, scope PersonScope, ref string, now time.Time) (Projection, bool) {
	if e == nil || !validScope(scope) || !validID(ref) {
		return Projection{}, false
	}
	raw, err := e.store.View(ctx)
	if err != nil {
		return Projection{}, false
	}
	st, err := loadState(raw)
	if err != nil {
		return Projection{}, false
	}
	rec := st.Requests[ref]
	if rec == nil || rec.RequestRef != ref || rec.Status == StatusRevoked {
		return Projection{}, false
	}
	h, ok := e.auth.Current()
	if !ok || !matches(rec, h) {
		return Projection{}, false
	}
	b := rec.Binding
	if scope.PersonID != b.PersonID || scope.GoalID != b.GoalID || scope.GoalRevision != b.GoalRevision || scope.TaskID != b.TaskID {
		return Projection{}, false
	}
	v := viewOf(rec, now)
	return Projection{
		RequestRef:   v.RequestRef,
		GoalID:       b.GoalID,
		GoalRevision: b.GoalRevision,
		TaskID:       b.TaskID,
		Requester:    b.Requester,
		ServiceName:  rec.ServiceName,
		Purpose:      b.Purpose,
		Method:       v.Method,
		Status:       v.Status,
		ExpiresAt:    v.ExpiresAt,
		Cancellable:  (v.Status == StatusPending || v.Status == StatusPendingCheck) && now.Before(v.ExpiresAt),
	}, true
}
