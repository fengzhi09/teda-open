// Package personverify 是本人验证（短信验证码等）的唯一权威状态写入点。
// 记录保存在协作账本快照的 person_verify 键下，全部状态变化在同一 ledger.Update 事务内按
// 宿主提供的当前受信绑定比较。模型与 MCP 只能发布或查询待办；取消由受信本人入口提交；
// 服务结果由宿主核对固定登记服务后提交。原始服务响应、验证码、链接、令牌不进入本包。
package personverify

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"teda/internal/collab/ledger"
)

const (
	MethodSMS     = "sms"
	MethodEmail   = "email"
	MethodQRCode  = "qrcode"
	MethodWebAuth = "web_auth"
	// Tool* 是四种本人验证方式的封闭对外工具名。
	ToolSMS     = "ask_sms_code"
	ToolEmail   = "ask_email_code"
	ToolQRCode  = "ask_scan_qrcode"
	ToolWebAuth = "ask_web_auth"

	StatusPending      = "pending"
	StatusPendingCheck = "pending_check"
	StatusVerified     = "verified"
	StatusRejected     = "rejected"
	StatusCancelled    = "cancelled"
	StatusExpired      = "expired"
	StatusRevoked      = "revoked"

	ReasonCancelled       = "person_cancelled"
	ReasonExpired         = "expired"
	ReasonRevoked         = "authority_changed"
	ReasonRejected        = "service_rejected"
	ReasonServiceMismatch = "service_mismatch"
	stateKey              = "person_verify"
	maxRefLen             = 128
	maxServiceBody        = 8 << 10
	defaultRequestTTL     = 10 * time.Minute
)

var (
	ErrDenied      = errors.New("personverify: denied")
	ErrInvalid     = errors.New("personverify: invalid argument")
	ErrNotFound    = errors.New("personverify: not found")
	ErrConflict    = errors.New("personverify: conflict")
	ErrExpired     = errors.New("personverify: expired")
	ErrClosed      = errors.New("personverify: closed")
	ErrUnavailable = errors.New("personverify: service unavailable")
	ErrMismatch    = errors.New("personverify: receipt mismatch")
)

// Binding 是受信宿主从已认证入口确定的完整本人验证绑定，不能由模型提供。
// GoalRevision 是任务规格 CodingGoalRevision 的固定左半，不随目标记录修订推进，发布时须与网关从目标簿
// 受信回执独立还原的固定值精确相等（见 gatewayAllowed）；TaskLinkGoalRevision 与 SpecRevision 是宿主
// 登记的现任委托事实：目标簿现任 TaskLink.GoalRevision 与生效规格修订。
type Binding struct {
	WorkspaceID          string    `json:"workspace_id"`
	SpaceID              string    `json:"space_id"`
	ProjectID            string    `json:"project_id"`
	GoalID               string    `json:"goal_id"`
	GoalRevision         uint64    `json:"goal_revision"`
	TaskLinkGoalRevision uint64    `json:"task_link_goal_revision"`
	SpecRevision         uint64    `json:"spec_revision"`
	TaskID               string    `json:"task_id"`
	Agent                string    `json:"agent"`
	InvocationID         string    `json:"invocation_id"`
	PersonID             string    `json:"person_id"`
	Requester            string    `json:"requester"`
	Role                 string    `json:"role"`
	RoleRevision         uint64    `json:"role_revision"`
	DelegationID         string    `json:"delegation_id"`
	AuthGeneration       uint64    `json:"auth_generation"`
	Method               string    `json:"method"`
	Purpose              string    `json:"purpose"`
	RequestRef           string    `json:"request_ref"`
	ExpiresAt            time.Time `json:"expires_at,omitempty"`
	Revoked              bool      `json:"revoked,omitempty"`
}

// Service 是宿主预登记的本机服务；URL 和版本只来自宿主配置。
type Service struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Version   string `json:"version"`
	Purpose   string `json:"purpose"`
	StatusURL string `json:"status_url"`
	Method    string `json:"method"`
}

// HostConfig 是宿主提供的当前受信绑定和登记服务。每次状态提交都重新读取并比较。
type HostConfig struct {
	Binding           Binding `json:"binding"`
	Service           Service `json:"service"`
	RequestTTLSeconds int     `json:"request_ttl_seconds,omitempty"`
}

// Authority 返回当前受信绑定。实现必须反映撤权与迭代变化。
type Authority interface {
	Current() (HostConfig, bool)
}

// PinnedAuthority 固定网关进程启动时核实的账本空间、工作区、工程与现任委托。当前权威配置更换了
// 空间、工作区、工程或委托身份时返回 false：须重新登记并重启，不得继续写入已打开的原账本。
type PinnedAuthority struct {
	Inner                       Authority
	SpaceID, WorkspaceID        string
	TaskID, Agent, InvocationID string
	ProjectID                   string
}

// Current 实现 Authority。
func (p *PinnedAuthority) Current() (HostConfig, bool) {
	if p == nil || p.Inner == nil {
		return HostConfig{}, false
	}
	h, ok := p.Inner.Current()
	if !ok {
		return HostConfig{}, false
	}
	b := h.Binding
	if b.SpaceID != p.SpaceID || b.WorkspaceID != p.WorkspaceID || b.ProjectID != p.ProjectID ||
		b.TaskID != p.TaskID || b.Agent != p.Agent || b.InvocationID != p.InvocationID {
		return HostConfig{}, false
	}
	return h, true
}

// Record 是一条持久化验证记录，只含绑定、固定状态和不敏感原因类别。
type Record struct {
	RequestRef     string     `json:"request_ref"`
	Binding        Binding    `json:"binding"`
	ServiceID      string     `json:"service_id"`
	ServiceVersion string     `json:"service_version"`
	ServiceName    string     `json:"service_name"`
	Status         string     `json:"status"`
	Reason         string     `json:"reason,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	ConsumedAt     *time.Time `json:"consumed_at,omitempty"`
}

// View 是模型与入口可读的脱敏状态，不含绑定身份细节或服务响应。
type View struct {
	RequestRef string    `json:"request_ref"`
	Status     string    `json:"status"`
	Method     string    `json:"method"`
	Reason     string    `json:"reason,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

func viewOf(r *Record, now time.Time) View {
	status := r.Status
	reason := r.Reason
	if (status == StatusPending || status == StatusPendingCheck) && !now.Before(r.ExpiresAt) {
		status, reason = StatusExpired, ReasonExpired
	}
	return View{RequestRef: r.RequestRef, Status: status, Method: r.Binding.Method, Reason: reason, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt}
}

type state struct {
	Requests map[string]*Record `json:"requests,omitempty"`
}

// Engine 绑定账本与当前受信绑定来源。
type Engine struct {
	store *ledger.Store
	auth  Authority
	Now   func() time.Time
}

// New 构造验证引擎。store 与 auth 均不能为空。
func New(store *ledger.Store, auth Authority) (*Engine, error) {
	if store == nil || auth == nil {
		return nil, ErrInvalid
	}
	return &Engine{store: store, auth: auth, Now: time.Now}, nil
}

func validID(s string) bool {
	if s == "" || len(s) > maxRefLen {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == '?' || r == '#' || r == '/' || r == '\\' || r == '%' {
			return false
		}
	}
	return true
}

// ValidMethod 只接受封闭映射中登记过的四种本人验证方式。
func ValidMethod(m string) bool {
	switch m {
	case MethodSMS, MethodEmail, MethodQRCode, MethodWebAuth:
		return true
	default:
		return false
	}
}

// validBinding 拒绝任何缺失维度，避免把目录 ID、工作区 ID 或普通角色当作本人。
// 现任链接与规格事实缺失、或固定任务修订晚于现任委托时同样拒绝。
func validBinding(b Binding) bool {
	return !b.Revoked && validID(b.WorkspaceID) && validID(b.SpaceID) && validID(b.ProjectID) && validID(b.GoalID) &&
		b.GoalRevision > 0 && validID(b.TaskID) && validID(b.Agent) && validID(b.InvocationID) && validID(b.PersonID) && validID(b.Requester) && validID(b.Role) &&
		b.RoleRevision > 0 && validID(b.DelegationID) && b.AuthGeneration > 0 && ValidMethod(b.Method) && validID(b.Purpose) && validID(b.RequestRef) &&
		b.TaskLinkGoalRevision > 0 && b.SpecRevision > 0 && b.GoalRevision <= b.TaskLinkGoalRevision
}

func validService(s Service) bool {
	if !validID(s.ID) || !validID(s.Name) || !validID(s.Version) || !validID(s.Purpose) || !ValidMethod(s.Method) {
		return false
	}
	_, ok := parseLoopbackURL(s.StatusURL)
	return ok
}

func loadState(raw json.RawMessage) (*state, error) {
	st := &state{}
	root := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, ledger.ErrCorrupt
	}
	if body, ok := root[stateKey]; ok && len(body) > 0 && string(body) != "null" {
		if err := json.Unmarshal(body, st); err != nil {
			return nil, ledger.ErrCorrupt
		}
	}
	if st.Requests == nil {
		st.Requests = map[string]*Record{}
	}
	return st, nil
}

func saveState(raw json.RawMessage, st *state) (json.RawMessage, error) {
	root := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, ledger.ErrCorrupt
	}
	body, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	root[stateKey] = body
	return json.Marshal(root)
}

func bindingEqual(a, b Binding) bool {
	ae, be := a.ExpiresAt, b.ExpiresAt
	a.ExpiresAt, b.ExpiresAt = time.Time{}, time.Time{}
	if a != b {
		return false
	}
	return ae.Equal(be)
}

// SameHostConfig 比较两次实时读取是否仍为同一登记：完整绑定（期限按时刻比较）与登记服务均须一致。
// 只读投影在检查与投影之间、网关发布在事务前后都用它拒绝登记已变化的宿主配置。
func SameHostConfig(a, b HostConfig) bool {
	return bindingEqual(a.Binding, b.Binding) && a.Service == b.Service
}

// matches 比较记录与当前受信绑定及服务登记版本。
func matches(rec *Record, h HostConfig) bool {
	b := h.Binding
	s := h.Service
	return validBinding(b) && validService(s) &&
		bindingEqual(rec.Binding, b) &&
		rec.ServiceID == s.ID && rec.ServiceVersion == s.Version &&
		rec.Binding.Method == s.Method && rec.Binding.Purpose == s.Purpose
}

func sameScope(rec *Record, b Binding, s Service) bool {
	r := rec.Binding
	return r.SpaceID == b.SpaceID && r.ProjectID == b.ProjectID && r.TaskID == b.TaskID &&
		r.PersonID == b.PersonID && r.AuthGeneration == b.AuthGeneration &&
		r.Method == b.Method && r.Purpose == b.Purpose &&
		rec.ServiceID == s.ID && rec.ServiceVersion == s.Version
}

func slotActive(r *Record) bool {
	return r.Status == StatusPending || r.Status == StatusPendingCheck
}

// PublishOrGet 首次调用发布当前本人验证待办，后续只读返回原记录。
func (e *Engine) PublishOrGet(ctx context.Context, ref string, now time.Time) (View, error) {
	return e.publishOrGet(ctx, ref, now, nil)
}

// publishOrGet 是发布路径的唯一实现。qualified 非空时，事务内实际写入的 HostConfig 还须通过该复核，
// 供 MCP 网关路径重核已通过的网关绑定；为空即公开 PublishOrGet 的原有行为。
func (e *Engine) publishOrGet(ctx context.Context, ref string, now time.Time, qualified func(HostConfig) bool) (View, error) {
	if !validID(ref) {
		return View{}, ErrInvalid
	}
	var out View
	err := e.store.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		st, err := loadState(raw)
		if err != nil {
			return nil, err
		}
		h, ok := e.auth.Current()
		if !ok || !validBinding(h.Binding) || !validService(h.Service) || h.Binding.Method != h.Service.Method {
			return nil, ErrDenied
		}
		if qualified != nil && !qualified(h) {
			return nil, ErrDenied
		}
		// 只有宿主在当前权威绑定中预先登记的唯一引用才能发布或读取；未知值统一拒绝且不写入。
		if ref != h.Binding.RequestRef {
			return nil, ErrDenied
		}
		if rec, exists := st.Requests[ref]; exists {
			if !bindingEqual(rec.Binding, h.Binding) || rec.ServiceID != h.Service.ID || rec.ServiceVersion != h.Service.Version {
				return nil, ErrDenied
			}
			if (rec.Status == StatusPending || rec.Status == StatusPendingCheck) && !now.Before(rec.ExpiresAt) {
				rec.Status, rec.Reason, rec.UpdatedAt = StatusExpired, ReasonExpired, now
				out = viewOf(rec, now)
				return saveState(raw, st)
			}
			if rec.Status == StatusRevoked {
				return nil, ErrDenied
			}
			out = viewOf(rec, now)
			return raw, nil
		}
		if !now.Before(h.Binding.ExpiresAt) {
			return nil, ErrExpired
		}
		for _, other := range st.Requests {
			if other.RequestRef != ref && sameScope(other, h.Binding, h.Service) && slotActive(other) && now.Before(other.ExpiresAt) {
				return nil, ErrConflict
			}
		}
		ttl := defaultRequestTTL
		if h.RequestTTLSeconds > 0 {
			ttl = time.Duration(h.RequestTTLSeconds) * time.Second
		}
		rec := &Record{
			RequestRef: ref, Binding: h.Binding,
			ServiceID: h.Service.ID, ServiceVersion: h.Service.Version, ServiceName: h.Service.Name,
			Status: StatusPending, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(ttl),
		}
		if !h.Binding.ExpiresAt.IsZero() && h.Binding.ExpiresAt.Before(rec.ExpiresAt) {
			rec.ExpiresAt = h.Binding.ExpiresAt
		}
		st.Requests[ref] = rec
		out = viewOf(rec, now)
		return saveState(raw, st)
	})
	if err != nil {
		return View{}, err
	}
	return out, nil
}

// Get 只读查询当前授权下的记录；撤权、换版或越界不返回旧内容。
func (e *Engine) Get(ctx context.Context, ref string, now time.Time) (View, error) {
	if !validID(ref) {
		return View{}, ErrInvalid
	}
	raw, err := e.store.View(ctx)
	if err != nil {
		return View{}, err
	}
	st, err := loadState(raw)
	if err != nil {
		return View{}, err
	}
	rec := st.Requests[ref]
	if rec == nil {
		return View{}, ErrNotFound
	}
	h, ok := e.auth.Current()
	if !ok || !matches(rec, h) {
		return View{}, ErrDenied
	}
	if rec.Status == StatusRevoked {
		return View{}, ErrDenied
	}
	if rec.RequestRef != ref {
		return View{}, ErrDenied
	}
	return viewOf(rec, now), nil
}

// Cancel 由受信本人入口取消活跃待办，返回最新状态；终态重复取消不再改变。
func (e *Engine) Cancel(ctx context.Context, ref string, now time.Time) (View, error) {
	if !validID(ref) {
		return View{}, ErrInvalid
	}
	var out View
	err := e.store.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		st, err := loadState(raw)
		if err != nil {
			return nil, err
		}
		rec := st.Requests[ref]
		if rec == nil {
			return nil, ErrNotFound
		}
		h, ok := e.auth.Current()
		if !ok || !matches(rec, h) || rec.RequestRef != ref || !hostAuthorized(h, now) {
			return nil, ErrDenied
		}
		next, view, changed, err := cancelRecord(raw, st, rec, now)
		if err != nil {
			return nil, err
		}
		out = view
		if changed {
			return next, nil
		}
		return raw, nil
	})
	if err != nil {
		return View{}, err
	}
	return out, nil
}

// Ticket 是宿主向登记服务核对时使用的快照，不含任何秘密。
type Ticket struct {
	RequestRef     string
	PersonID       string
	Method         string
	Purpose        string
	ServiceVersion string
	ExpiresAt      time.Time
	Service        Service
}

// BeginCheck 将待办置为待核对，供宿主向登记服务查询；终态或撤权不开始核对。
func (e *Engine) BeginCheck(ctx context.Context, ref string, now time.Time) (Ticket, View, error) {
	if !validID(ref) {
		return Ticket{}, View{}, ErrInvalid
	}
	var t Ticket
	var out View
	err := e.store.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		st, err := loadState(raw)
		if err != nil {
			return nil, err
		}
		rec := st.Requests[ref]
		if rec == nil {
			return nil, ErrNotFound
		}
		h, ok := e.auth.Current()
		if !ok || !matches(rec, h) {
			return nil, ErrDenied
		}
		if !now.Before(rec.ExpiresAt) && (rec.Status == StatusPending || rec.Status == StatusPendingCheck) {
			rec.Status, rec.Reason, rec.UpdatedAt = StatusExpired, ReasonExpired, now
			out = viewOf(rec, now)
			return saveState(raw, st)
		}
		switch rec.Status {
		case StatusPending:
			rec.Status, rec.UpdatedAt = StatusPendingCheck, now
			st.Requests[ref] = rec
			next, err := saveState(raw, st)
			if err != nil {
				return nil, err
			}
			out = viewOf(rec, now)
			t = Ticket{RequestRef: rec.RequestRef, PersonID: rec.Binding.PersonID, Method: rec.Binding.Method,
				Purpose: rec.Binding.Purpose, ServiceVersion: rec.ServiceVersion, ExpiresAt: rec.ExpiresAt, Service: h.Service}
			return next, nil
		case StatusPendingCheck:
			out = viewOf(rec, now)
			t = Ticket{RequestRef: rec.RequestRef, PersonID: rec.Binding.PersonID, Method: rec.Binding.Method,
				Purpose: rec.Binding.Purpose, ServiceVersion: rec.ServiceVersion, ExpiresAt: rec.ExpiresAt, Service: h.Service}
			return raw, nil
		default:
			out = viewOf(rec, now)
			return raw, nil
		}
	})
	if err != nil {
		return Ticket{}, View{}, err
	}
	return t, out, nil
}

// Receipt 是登记服务固定结果，字段严格限定，不含原始载荷。
type Receipt struct {
	RequestRef     string    `json:"request_ref"`
	PersonID       string    `json:"person_id"`
	Method         string    `json:"method"`
	Purpose        string    `json:"purpose"`
	ServiceVersion string    `json:"service_version"`
	ExpiresAt      time.Time `json:"expires_at"`
	State          string    `json:"state"`
}

// CommitCheck 在权威事务内比较当前绑定、服务版本、期限和状态后提交服务结果；
// 重复、迟到、换版、撤权或取消均不能再次生效。
func (e *Engine) CommitCheck(ctx context.Context, receipt Receipt, now time.Time) (View, error) {
	if !validID(receipt.RequestRef) || (receipt.State != "completed" && receipt.State != "rejected") {
		return View{}, ErrMismatch
	}
	var out View
	err := e.store.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		st, err := loadState(raw)
		if err != nil {
			return nil, err
		}
		rec := st.Requests[receipt.RequestRef]
		if rec == nil {
			return nil, ErrNotFound
		}
		h, ok := e.auth.Current()
		if !ok || !matches(rec, h) {
			return nil, ErrDenied
		}
		if rec.Status != StatusPendingCheck {
			out = viewOf(rec, now)
			return nil, ErrClosed
		}
		if !now.Before(rec.ExpiresAt) {
			rec.Status, rec.Reason, rec.UpdatedAt = StatusExpired, ReasonExpired, now
			out = viewOf(rec, now)
			next, err := saveState(raw, st)
			if err != nil {
				return nil, err
			}
			return next, ErrClosed
		}
		if receipt.PersonID != rec.Binding.PersonID || receipt.Method != rec.Binding.Method ||
			receipt.Purpose != rec.Binding.Purpose || receipt.ServiceVersion != rec.ServiceVersion ||
			!receipt.ExpiresAt.Equal(rec.ExpiresAt) {
			return nil, ErrMismatch
		}
		switch receipt.State {
		case "completed":
			rec.Status, rec.Reason = StatusVerified, ""
		case "rejected":
			rec.Status, rec.Reason = StatusRejected, ReasonRejected
		}
		rec.UpdatedAt = now
		out = viewOf(rec, now)
		return saveState(raw, st)
	})
	if err != nil {
		return View{}, err
	}
	return out, nil
}

// Consume 在原业务步骤消费已核验结果时调用：同一事务内再次检查当前授权及代次，
// 只允许首个有效调用消费一次。
func (e *Engine) Consume(ctx context.Context, ref string, now time.Time) (bool, error) {
	if !validID(ref) {
		return false, ErrInvalid
	}
	now = e.Now()
	consumed := false
	err := e.store.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		st, err := loadState(raw)
		if err != nil {
			return nil, err
		}
		rec := st.Requests[ref]
		if rec == nil {
			return nil, ErrNotFound
		}
		h, ok := e.auth.Current()
		if !ok || !matches(rec, h) || rec.RequestRef != ref || !hostAuthorized(h, now) {
			return nil, ErrDenied
		}
		next, ok, err := consumeRecord(raw, st, rec, now)
		if err != nil {
			return nil, err
		}
		consumed = ok
		if !ok {
			return raw, nil
		}
		return next, nil
	})
	if err != nil {
		return false, err
	}
	return consumed, nil
}
