package backend

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Web 直达模式与短时会话的公开约定常量，供后续静态界面与受信入口单元对接。
const (
	// WebCSRFHeader 是浏览器提交受限调用与注销时必须携带的防伪请求头。
	WebCSRFHeader = "X-TEDA-CSRF"

	// WebSessionTTL 是直达网页会话的固定有效期（不因刷新延长）。
	WebSessionTTL = 30 * time.Minute

	// WebMaxSessions 限制内存中的活跃会话数量。
	WebMaxSessions = 16

	webCookiePrefix = "teda_web_"
	webCookiePath   = "/web/"
)

// WebOpenOut 是 POST /web/open 的成功输出；不含原生凭据。
type WebOpenOut struct {
	InstanceID string `json:"instance_id"`
}

// WebSessionOut 是 POST /web/session 的成功输出；不含 Cookie 值与原生凭据。
type WebSessionOut struct {
	CSRF       string          `json:"csrf"`
	ExpiresAt  time.Time       `json:"expires_at"`
	InstanceID string          `json:"instance_id"`
	PersonPort string          `json:"person_port,omitempty"`
	Handoff    *WebHandoffHint `json:"handoff,omitempty"`
}

// WebLogoutOut 是 POST /web/logout 的成功输出。
type WebLogoutOut struct {
	Revoked    bool   `json:"revoked"`
	InstanceID string `json:"instance_id"`
}

type webEndpoint struct {
	host       string
	origin     string
	cookieName string
}

// parseWebEndpoint 校验 HandlerOptions.Address 是否为具体的本机回环地址与有效端口（1..65535）。
// 仅当地址规范且为实际回环监听点时返回 true；未指定端口、端口为 0 或非回环地址一律不注册网页 API。
func parseWebEndpoint(addr, instanceID string) (webEndpoint, bool) {
	if addr == "" || strings.TrimSpace(addr) != addr {
		return webEndpoint{}, false
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil || host == "" || portStr == "" {
		return webEndpoint{}, false
	}
	if !validConcretePort(portStr) {
		return webEndpoint{}, false
	}
	switch host {
	case "127.0.0.1", "localhost", "::1":
	default:
		return webEndpoint{}, false
	}
	// 要求与规范 host:port 形式完全一致（例如 IPv6 必须是 [::1]:port）。
	if net.JoinHostPort(host, portStr) != addr {
		return webEndpoint{}, false
	}
	return webEndpoint{
		host:       addr,
		origin:     "http://" + addr,
		cookieName: webSessionCookieName(instanceID),
	}, true
}

func validConcretePort(portStr string) bool {
	if len(portStr) == 0 || len(portStr) > 5 || portStr[0] == '0' {
		return false
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return false
		}
	}
	port, err := strconv.Atoi(portStr)
	return err == nil && port >= 1 && port <= 65535
}

func webSessionCookieName(instanceID string) string {
	return webCookiePrefix + instanceID
}

type webRuntimeOptions struct {
	now             func() time.Time
	sessionTTL      time.Duration
	maxSess         int
	transcribeVoice func(context.Context, []byte) (string, error)
	openResource    func(context.Context, string) error
}

func defaultWebRuntimeOptions() webRuntimeOptions {
	return webRuntimeOptions{
		now:        time.Now,
		sessionTTL: WebSessionTTL,
		maxSess:    WebMaxSessions,
	}
}

type webSessionRecord struct {
	csrf          string
	instanceID    string
	origin        string
	createdAt     time.Time
	expiresAt     time.Time
	managed       WebManagedSession
	handoffPaused bool
	fixedInstance bool
}

var (
	errWebAuthInvalid        = errors.New("web auth invalid")
	errWebAuthBackendChanged = errors.New("web auth backend changed")
	errWebAuthOriginMismatch = errors.New("web auth origin mismatch")
)

// webSessionStore 仅在内存中管理本实例的直达开关与短时网页会话，不落盘持久化。
type webSessionStore struct {
	instanceID string
	sessionTTL time.Duration
	maxSess    int

	mu       sync.Mutex
	now      func() time.Time
	enabled  bool
	sessions map[[32]byte]webSessionRecord
}

func newWebSessionStore(instanceID string, opts webRuntimeOptions) *webSessionStore {
	if opts.now == nil {
		opts.now = time.Now
	}
	if opts.sessionTTL <= 0 {
		opts.sessionTTL = WebSessionTTL
	}
	if opts.maxSess <= 0 {
		opts.maxSess = WebMaxSessions
	}
	return &webSessionStore{
		instanceID: instanceID,
		sessionTTL: opts.sessionTTL,
		maxSess:    opts.maxSess,
		now:        opts.now,
		sessions:   map[[32]byte]webSessionRecord{},
	}
}

// open 在同一把锁内开启本实例直达模式并返回实例 ID；重复开启幂等，且不签发任何网页凭据。
func (st *webSessionStore) open() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.enabled = true
	return st.instanceID
}

// createSession 在同一把锁内核对直达权限、清理过期会话并签发短时会话。
// verifiedNative 仅供专用内部入口在核验原生凭据和目标实例后使用。
func (st *webSessionStore) createSession(origin string, verifiedNative, fixedInstance bool) (string, webSessionRecord, time.Time, error) {
	st.mu.Lock()
	now := st.now().UTC()
	stale := st.purgeExpiredLocked(now)
	if !st.enabled && !verifiedNative {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return "", webSessionRecord{}, now, errWebAuthInvalid
	}

	stale = append(stale, st.evictSessionsLocked()...)
	sessionID := randomWebToken(32)
	sessDigest := sha256.Sum256([]byte(sessionID))
	rec := webSessionRecord{
		csrf:          randomWebToken(32),
		instanceID:    st.instanceID,
		fixedInstance: fixedInstance,
		origin:        origin,
		createdAt:     now,
		expiresAt:     now.Add(st.sessionTTL).UTC(),
	}
	st.sessions[sessDigest] = rec
	st.mu.Unlock()
	logoutManagedSessionsAsync(stale)
	return sessionID, rec, now, nil
}

func (st *webSessionStore) matchesBoundInstance(rec webSessionRecord) bool {
	if rec.managed == nil {
		return rec.instanceID == st.instanceID
	}
	target := rec.managed.Target()
	return target.InstanceID != "" && rec.instanceID == target.InstanceID
}

// lookupSession 校验当前实例的有效会话，不延长其过期时间。
func (st *webSessionStore) lookupSession(sessionID, origin string) (webSessionRecord, error) {
	digest := sha256.Sum256([]byte(sessionID))

	st.mu.Lock()
	now := st.now().UTC()
	stale := st.purgeExpiredLocked(now)
	rec, ok := st.sessions[digest]
	if !ok {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, errWebAuthInvalid
	}
	if !now.Before(rec.expiresAt) {
		delete(st.sessions, digest)
		if rec.managed != nil {
			stale = append(stale, rec.managed)
		}
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, errWebAuthInvalid
	}
	if !st.matchesBoundInstance(rec) {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, errWebAuthBackendChanged
	}
	if rec.origin != origin {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, errWebAuthOriginMismatch
	}
	st.mu.Unlock()
	logoutManagedSessionsAsync(stale)
	return rec, nil
}

// confirmSessionSnapshot 在派发前复核会话授权快照仍与当前绑定完全一致：
// 同一会话记录、同一实例、同一 CSRF，且受管会话对象未被切换或撤回替换。
// 仅做内存校验，绝不持锁执行网络操作；用于阻止切换/撤回后仍按旧快照向旧实例迟到写入。
func (st *webSessionStore) confirmSessionSnapshot(sessionID string, snapshot webSessionRecord) bool {
	digest := sha256.Sum256([]byte(sessionID))

	st.mu.Lock()
	defer st.mu.Unlock()
	rec, ok := st.sessions[digest]
	if !ok {
		return false
	}
	if !st.now().UTC().Before(rec.expiresAt) {
		return false
	}
	return rec.managed == snapshot.managed &&
		rec.instanceID == snapshot.instanceID &&
		constantTimeEqual(rec.csrf, snapshot.csrf)
}

// revokeManagedLocal 立即标记受管会话本地授权失效，阻断尚未发出的旧写入；
// 注销网络请求仍由锁外的 Logout 完成。未实现该可选接口的会话保持原语义。
func revokeManagedLocal(sess WebManagedSession) {
	if revoker, ok := sess.(webManagedSessionRevoker); ok {
		revoker.RevokeLocal()
	}
}

// switchToManaged 在单把锁内验证会话、来源与当前 CSRF 后，原子切换到已核验的同工程受管会话：
// 立即轮换全新 CSRF（阻断旧实例在途写）、绝不延长会话总寿命，并返回需在锁外释放的旧受管会话。
func (st *webSessionStore) switchToManaged(sessionID, origin, presentedCSRF string, next WebManagedSession) (webSessionRecord, string, WebManagedSession, error) {
	if next == nil || strings.TrimSpace(next.Target().InstanceID) == "" {
		return webSessionRecord{}, "", nil, errWebAuthInvalid
	}
	digest := sha256.Sum256([]byte(sessionID))

	st.mu.Lock()
	now := st.now().UTC()
	stale := st.purgeExpiredLocked(now)
	rec, ok := st.sessions[digest]
	if !ok {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, "", nil, errWebAuthInvalid
	}
	if !now.Before(rec.expiresAt) {
		delete(st.sessions, digest)
		if rec.managed != nil {
			stale = append(stale, rec.managed)
		}
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, "", nil, errWebAuthInvalid
	}
	if rec.fixedInstance || !st.matchesBoundInstance(rec) {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, "", nil, errWebAuthBackendChanged
	}
	if rec.origin != origin || !constantTimeEqual(presentedCSRF, rec.csrf) {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, "", nil, errWebAuthOriginMismatch
	}
	prevInst := rec.instanceID
	oldManaged := rec.managed
	if oldManaged != nil {
		revokeManagedLocal(oldManaged)
	}
	rec.csrf = randomWebToken(32)
	rec.instanceID = next.Target().InstanceID
	rec.managed = next
	rec.handoffPaused = false
	if nextExp := next.ExpiresAt().UTC(); !nextExp.IsZero() && nextExp.Before(rec.expiresAt) {
		rec.expiresAt = nextExp
	}
	st.sessions[digest] = rec
	st.mu.Unlock()
	logoutManagedSessionsAsync(stale)
	return rec, prevInst, oldManaged, nil
}

// revokeManaged 显式撤回受管交接（并标记暂停自动交接）：
// 若原已绑定受管实例，立即轮换 CSRF 阻断发往受管实例的在途写并切回本地实例，返回待注销的旧受管会话。
func (st *webSessionStore) revokeManaged(sessionID, origin, presentedCSRF string) (webSessionRecord, string, WebManagedSession, bool, error) {
	digest := sha256.Sum256([]byte(sessionID))

	st.mu.Lock()
	now := st.now().UTC()
	stale := st.purgeExpiredLocked(now)
	rec, ok := st.sessions[digest]
	if !ok {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, "", nil, false, errWebAuthInvalid
	}
	if !now.Before(rec.expiresAt) {
		delete(st.sessions, digest)
		if rec.managed != nil {
			stale = append(stale, rec.managed)
		}
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, "", nil, false, errWebAuthInvalid
	}
	if !st.matchesBoundInstance(rec) {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, "", nil, false, errWebAuthBackendChanged
	}
	if rec.origin != origin || !constantTimeEqual(presentedCSRF, rec.csrf) {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return webSessionRecord{}, "", nil, false, errWebAuthOriginMismatch
	}
	prevInst := rec.instanceID
	oldManaged := rec.managed
	switched := oldManaged != nil
	if switched {
		revokeManagedLocal(oldManaged)
		rec.csrf = randomWebToken(32)
		rec.instanceID = st.instanceID
		rec.managed = nil
	}
	rec.handoffPaused = true
	st.sessions[digest] = rec
	st.mu.Unlock()
	logoutManagedSessionsAsync(stale)
	return rec, prevInst, oldManaged, switched, nil
}

// invalidateManagedSession 当目标受管实例已重启/失效/配置变更时，立即作废整个网页会话，
// 绝不静默切回本地临时实例或静默切往新受管实例，避免任何跨实例或旧窗口授权复用。
func (st *webSessionStore) invalidateManagedSession(sessionID string, expected WebManagedSession) WebManagedSession {
	digest := sha256.Sum256([]byte(sessionID))
	st.mu.Lock()
	rec, ok := st.sessions[digest]
	if !ok || rec.managed == nil || (expected != nil && rec.managed != expected) {
		st.mu.Unlock()
		return nil
	}
	old := rec.managed
	revokeManagedLocal(old)
	delete(st.sessions, digest)
	st.mu.Unlock()
	return old
}

// revokeSession 在核对会话与防伪令牌后原子作废该会话，并返回其关联的受管会话以便同步注销。
func (st *webSessionStore) revokeSession(sessionID, origin, presentedCSRF string) (WebManagedSession, error) {
	digest := sha256.Sum256([]byte(sessionID))

	st.mu.Lock()
	now := st.now().UTC()
	stale := st.purgeExpiredLocked(now)
	rec, ok := st.sessions[digest]
	if !ok {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return nil, errWebAuthInvalid
	}
	if !now.Before(rec.expiresAt) {
		delete(st.sessions, digest)
		if rec.managed != nil {
			stale = append(stale, rec.managed)
		}
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return nil, errWebAuthInvalid
	}
	if !st.matchesBoundInstance(rec) {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return nil, errWebAuthBackendChanged
	}
	if rec.origin != origin {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return nil, errWebAuthOriginMismatch
	}
	if !constantTimeEqual(presentedCSRF, rec.csrf) {
		st.mu.Unlock()
		logoutManagedSessionsAsync(stale)
		return nil, errWebAuthOriginMismatch
	}
	managed := rec.managed
	revokeManagedLocal(managed)
	delete(st.sessions, digest)
	st.mu.Unlock()
	logoutManagedSessionsAsync(stale)
	return managed, nil
}

func (st *webSessionStore) closeAllManaged() {
	st.mu.Lock()
	var list []WebManagedSession
	for k, v := range st.sessions {
		if v.managed != nil {
			revokeManagedLocal(v.managed)
			list = append(list, v.managed)
		}
		delete(st.sessions, k)
	}
	st.mu.Unlock()
	for _, m := range list {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = m.Logout(ctx)
		cancel()
	}
}

func logoutManagedSessionsAsync(list []WebManagedSession) {
	if len(list) == 0 {
		return
	}
	go func() {
		for _, m := range list {
			if m == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = m.Logout(ctx)
			cancel()
		}
	}()
}

func (st *webSessionStore) purgeExpiredLocked(now time.Time) []WebManagedSession {
	var stale []WebManagedSession
	for k, v := range st.sessions {
		if !now.Before(v.expiresAt) {
			if v.managed != nil {
				revokeManagedLocal(v.managed)
				stale = append(stale, v.managed)
			}
			delete(st.sessions, k)
		}
	}
	return stale
}

func (st *webSessionStore) evictSessionsLocked() []WebManagedSession {
	var evicted []WebManagedSession
	for len(st.sessions) >= st.maxSess {
		var oldestKey [32]byte
		var oldest time.Time
		found := false
		for k, v := range st.sessions {
			if !found || v.createdAt.Before(oldest) {
				oldestKey, oldest, found = k, v.createdAt, true
			}
		}
		if !found {
			break
		}
		if v := st.sessions[oldestKey]; v.managed != nil {
			revokeManagedLocal(v.managed)
			evicted = append(evicted, v.managed)
		}
		delete(st.sessions, oldestKey)
	}
	return evicted
}

func randomWebToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("随机数不可用：%v", err))
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func constantTimeEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
