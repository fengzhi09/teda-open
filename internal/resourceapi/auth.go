package resourceapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/resource"
)

// Binding 表示由受信启动器或认证层解析并固定的调用者授权、业务作用域与目标边界。
type Binding struct {
	SubjectID        string             `json:"subject_id"`
	Caller           resource.Caller    `json:"caller"`
	TaskID           string             `json:"task_id,omitempty"`
	GoalRevision     uint64             `json:"goal_revision,omitempty"`
	GoalID           string             `json:"goal_id,omitempty"`
	AllowedSources   []string           `json:"allowed_sources,omitempty"`
	AllowedPackages  []string           `json:"allowed_packages,omitempty"`
	PinnedRevisions  map[string]int     `json:"pinned_revisions,omitempty"`
	MaxFetchBytes    int                `json:"max_fetch_bytes,omitempty"`
	ExpiresAt        time.Time          `json:"expires_at,omitempty"`
	Revoked          bool               `json:"revoked,omitempty"`
	AllowAdmin       bool               `json:"allow_admin,omitempty"`
	SuitePin         *resource.SuitePin `json:"suite_pin,omitempty"`
	BusinessBindings []string           `json:"business_bindings,omitempty"`
	SuiteRefs        []resource.Ref     `json:"suite_refs,omitempty"`

	// TaskLinkGoalRevision 与 GoalSpecRevision 只在目标模式已核实现任任务委托时填入：前者是目标簿现任
	// TaskLink.GoalRevision，后者是当前 Goal.SpecRevision。GoalRevision 保持 project-file 的公共语义不变。
	TaskLinkGoalRevision uint64 `json:"task_link_goal_revision,omitempty"`
	GoalSpecRevision     uint64 `json:"goal_spec_revision,omitempty"`
	// TaskPinnedGoalRevision 是编码任务启动时的固定修订，由网关从目标簿 coding-link:<cmd> 受信回执独立
	// 还原（回执 Revision-1），不取自现任 TaskLink.GoalRevision，也不取自宿主登记值；无法核实时为 0。
	// 只供本人验证工具核对宿主登记的固定修订，不改变 GoalRevision 的 project-file 语义。
	TaskPinnedGoalRevision uint64 `json:"task_pinned_goal_revision,omitempty"`
}

// Clone 深拷贝 Binding，避免调用方修改影响共享授权表。
func (b Binding) Clone() Binding {
	out := b
	out.AllowedSources = slices.Clone(b.AllowedSources)
	out.AllowedPackages = slices.Clone(b.AllowedPackages)
	out.PinnedRevisions = maps.Clone(b.PinnedRevisions)
	out.BusinessBindings = slices.Clone(b.BusinessBindings)
	out.SuiteRefs = slices.Clone(b.SuiteRefs)
	if b.SuitePin != nil {
		pin := *b.SuitePin
		out.SuitePin = &pin
	}
	return out
}

// IsAdmin 仅当角色为 admin 且显式授予 AllowAdmin 时返回 true。
func (b Binding) IsAdmin() bool {
	return b.Caller.Role == resource.RoleAdmin && b.AllowAdmin
}

// Validate 检查基础身份与时效边界。
func (b Binding) Validate(now time.Time) error {
	switch {
	case b.Revoked:
		return deniedStatus(http.StatusUnauthorized, "授权已撤销", "当前凭据或委托已被撤销。")
	case !b.ExpiresAt.IsZero() && !now.Before(b.ExpiresAt):
		return deniedStatus(http.StatusUnauthorized, "授权已过期", "当前凭据或委托已过期。")
	case strings.TrimSpace(b.SubjectID) == "":
		return deniedStatus(http.StatusUnauthorized, "未认证", "缺少受信主体标识。")
	case strings.TrimSpace(b.Caller.WorkspaceID) == "":
		return deniedStatus(http.StatusForbidden, "缺少工作区", "缺少受信工作区标识。")
	case b.Caller.Role != resource.RoleAdmin && b.Caller.Role != resource.RoleReader:
		return deniedStatus(http.StatusForbidden, "非法角色", "未知调用角色。")
	default:
		return nil
	}
}

// AllowsSource 检查 source 是否在当前目标限定的来源范围内。
func (b Binding) AllowsSource(source string) bool {
	return len(b.AllowedSources) == 0 || slices.Contains(b.AllowedSources, source)
}

// AllowsPackage 检查 source/packageID 是否在目标限定包范围内。
func (b Binding) AllowsPackage(source, packageID string) bool {
	if !b.AllowsSource(source) {
		return false
	}
	return len(b.AllowedPackages) == 0 ||
		slices.Contains(b.AllowedPackages, source+"/"+packageID) ||
		slices.Contains(b.AllowedPackages, packageID)
}

// PinnedRevision 返回目标针对 source/packageID 固定的修订号；0 表示未额外固定。
func (b Binding) PinnedRevision(source, packageID string) int {
	for _, key := range [2]string{source + "/" + packageID, packageID} {
		if rev := b.PinnedRevisions[key]; rev > 0 {
			return rev
		}
	}
	return 0
}

// Authorizer 抽象受信身份解析与执行后复核，支持静态表、固定委托及热重载实现。
type Authorizer interface {
	ResolveToken(ctx context.Context, token string) (Binding, [32]byte, error)
	Reverify(ctx context.Context, digest [32]byte, expected Binding) (Binding, error)
}

// HashToken 返回不透明凭据的 SHA-256 摘要，内存和配置文件中均不保存明文。
func HashToken(token string) [32]byte { return sha256.Sum256([]byte(token)) }

// ParseTokenHash 解析十六进制 SHA-256 摘要。
func ParseTokenHash(hexDigest string) ([32]byte, error) {
	var out [32]byte
	raw, err := hex.DecodeString(strings.TrimSpace(hexDigest))
	if err != nil || len(raw) != len(out) {
		return out, NewProblem("InvalidQuery", "token_sha256 必须为 64 位十六进制 SHA-256 摘要。")
	}
	copy(out[:], raw)
	return out, nil
}

// StaticAuthorizer 是并发安全的内存授权表，仅保存凭据 SHA-256 摘要，支持运行时撤权与改绑。
type StaticAuthorizer struct {
	mu      sync.RWMutex
	entries map[[32]byte]Binding
	nowFn   func() time.Time
}

// NewStaticAuthorizer 创建空的内存授权表。
func NewStaticAuthorizer() *StaticAuthorizer {
	return &StaticAuthorizer{entries: make(map[[32]byte]Binding), nowFn: time.Now}
}

// RegisterToken 用明文凭据登记一条授权（内部立即转为 SHA-256 摘要保存）。
func (a *StaticAuthorizer) RegisterToken(token string, b Binding) error {
	if strings.TrimSpace(token) == "" {
		return NewProblem("InvalidQuery", "token 不能为空。")
	}
	a.RegisterHash(HashToken(token), b)
	return nil
}

// RegisterHash 直接按凭据 SHA-256 摘要登记授权。
func (a *StaticAuthorizer) RegisterHash(digest [32]byte, b Binding) {
	a.mu.Lock()
	a.entries[digest] = b.Clone()
	a.mu.Unlock()
}

// RevokeToken 立即撤销指定明文凭据。
func (a *StaticAuthorizer) RevokeToken(token string) { a.RevokeHash(HashToken(token)) }

// RevokeHash 立即撤销指定摘要对应的凭据。
func (a *StaticAuthorizer) RevokeHash(digest [32]byte) {
	a.mu.Lock()
	if b, ok := a.entries[digest]; ok {
		b.Revoked = true
		a.entries[digest] = b
	}
	a.mu.Unlock()
}

// RevokeSubject 立即撤销指定主体的所有凭据。
func (a *StaticAuthorizer) RevokeSubject(subjectID string) {
	a.mu.Lock()
	for k, b := range a.entries {
		if b.SubjectID == subjectID {
			b.Revoked = true
			a.entries[k] = b
		}
	}
	a.mu.Unlock()
}

// SetNowFunc 仅用于测试控制时钟验证过期行为。
func (a *StaticAuthorizer) SetNowFunc(fn func() time.Time) {
	a.mu.Lock()
	if fn == nil {
		fn = time.Now
	}
	a.nowFn = fn
	a.mu.Unlock()
}

func (a *StaticAuthorizer) lookup(digest [32]byte) (Binding, bool, time.Time) {
	a.mu.RLock()
	b, ok := a.entries[digest]
	now := a.nowFn()
	a.mu.RUnlock()
	return b, ok, now
}

// ResolveToken 解析并校验 Bearer/func_auth 凭据。
func (a *StaticAuthorizer) ResolveToken(_ context.Context, token string) (Binding, [32]byte, error) {
	var zero [32]byte
	if strings.TrimSpace(token) == "" {
		return Binding{}, zero, deniedStatus(http.StatusUnauthorized, "未认证", "缺少受信凭据。")
	}
	digest := HashToken(token)
	b, ok, now := a.lookup(digest)
	if !ok {
		return Binding{}, zero, deniedStatus(http.StatusUnauthorized, "未认证", "凭据无效或未登记。")
	}
	if err := b.Validate(now); err != nil {
		return Binding{}, zero, err
	}
	return b.Clone(), digest, nil
}

// Reverify 在执行后再次核对同一凭据是否仍然有效且关键作用域未漂移。
func (a *StaticAuthorizer) Reverify(_ context.Context, digest [32]byte, expected Binding) (Binding, error) {
	b, ok, now := a.lookup(digest)
	if !ok {
		return Binding{}, deniedStatus(http.StatusUnauthorized, "授权失效", "凭据在请求期间已被移除。")
	}
	return verifyRebound(b, expected, now, "授权作用域在请求期间已变更，结果已丢弃。")
}

// FixedAuthorizer 面向 stdio 启动器或嵌入式后台，直接绑定固定授权并支持随时撤权/刷新。
type FixedAuthorizer struct {
	mu          sync.RWMutex
	binding     Binding
	tokenDigest [32]byte
	checkToken  bool
	nowFn       func() time.Time
}

// NewFixedAuthorizer 构造固定授权器；可选绑定 token 摘要（如 TEDA_MCP_TOKEN）。
func NewFixedAuthorizer(b Binding, token string) *FixedAuthorizer {
	fa := &FixedAuthorizer{binding: b.Clone(), nowFn: time.Now}
	if token != "" {
		fa.tokenDigest = HashToken(token)
		fa.checkToken = true
	}
	return fa
}

func (f *FixedAuthorizer) snapshot() (Binding, [32]byte, bool, time.Time) {
	f.mu.RLock()
	b, digest, check, now := f.binding.Clone(), f.tokenDigest, f.checkToken, f.nowFn()
	f.mu.RUnlock()
	return b, digest, check, now
}

// Current 返回当前有效授权，每次调用都会实时核验撤权与过期。
func (f *FixedAuthorizer) Current() (Binding, [32]byte, error) {
	b, digest, _, now := f.snapshot()
	if err := b.Validate(now); err != nil {
		return Binding{}, [32]byte{}, err
	}
	return b, digest, nil
}

// Update 原子更新固定授权（例如切换目标、更新固定修订或变更店铺）。
func (f *FixedAuthorizer) Update(b Binding) {
	f.mu.Lock()
	f.binding = b.Clone()
	f.mu.Unlock()
}

// Revoke 立即撤销当前固定授权，后续请求及正在进行的复核立即失败。
func (f *FixedAuthorizer) Revoke() {
	f.mu.Lock()
	f.binding.Revoked = true
	f.mu.Unlock()
}

// ResolveToken 实现 Authorizer 接口；当 checkToken 为 true 时要求匹配启动期凭据。
func (f *FixedAuthorizer) ResolveToken(_ context.Context, token string) (Binding, [32]byte, error) {
	b, expected, check, now := f.snapshot()
	if check && (strings.TrimSpace(token) == "" || HashToken(token) != expected) {
		return Binding{}, [32]byte{}, deniedStatus(http.StatusUnauthorized, "未认证", "凭据不匹配。")
	}
	if err := b.Validate(now); err != nil {
		return Binding{}, [32]byte{}, err
	}
	return b, expected, nil
}

// Reverify 实现 Authorizer 接口，执行后再次核验撤权、过期与作用域一致性。
func (f *FixedAuthorizer) Reverify(_ context.Context, digest [32]byte, expected Binding) (Binding, error) {
	b, curDigest, check, now := f.snapshot()
	if check && digest != curDigest {
		return Binding{}, deniedStatus(http.StatusUnauthorized, "授权失效", "凭据摘要不匹配。")
	}
	return verifyRebound(b, expected, now, "授权作用域已变更，结果已丢弃。")
}

func deniedStatus(status int, title, detail string) *Problem {
	return NewProblem("AccessDenied", detail).WithStatus(status, title)
}

func verifyRebound(b, expected Binding, now time.Time, scopeMsg string) (Binding, error) {
	if err := b.Validate(now); err != nil {
		return Binding{}, err
	}
	if b.SubjectID != expected.SubjectID || b.Caller != expected.Caller ||
		b.projectFileScope() != expected.projectFileScope() || b.AllowAdmin != expected.AllowAdmin ||
		b.MaxFetchBytes != expected.MaxFetchBytes ||
		!slices.Equal(b.AllowedSources, expected.AllowedSources) || !slices.Equal(b.AllowedPackages, expected.AllowedPackages) ||
		!maps.Equal(b.PinnedRevisions, expected.PinnedRevisions) || !slices.Equal(b.BusinessBindings, expected.BusinessBindings) ||
		!sameSuitePin(b.SuitePin, expected.SuitePin) || !slices.Equal(b.SuiteRefs, expected.SuiteRefs) {
		return Binding{}, deniedStatus(http.StatusForbidden, "授权变更", scopeMsg)
	}
	return b.Clone(), nil
}

func sameSuitePin(a, b *resource.SuitePin) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
