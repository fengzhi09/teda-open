package personverify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/interactionbridge"
)

// parseLoopbackURL 只接受宿主预登记的显式本机回环 HTTP 固定服务地址：
// 必须有 http scheme、显式回环 IP 主机、具体端口，且无 userinfo、query 或 fragment。
func parseLoopbackURL(raw string) (*url.URL, bool) {
	if !strings.HasPrefix(raw, "http://") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.Host == "" {
		return nil, false
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || strings.ContainsAny(raw, "?#@") {
		return nil, false
	}
	host := u.Hostname()
	port := u.Port()
	if host == "" || port == "" {
		return nil, false
	}
	if p, err := strconv.Atoi(port); err != nil || p <= 0 || p > 65535 {
		return nil, false
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, false
	}
	return u, true
}

// QueryService 只访问宿主登记的本机服务固定状态接口，校对当前引用与固定服务版本。
// 不记录原始响应、自由文本或任意 URL。
func QueryService(ctx context.Context, t Ticket, client *http.Client, now time.Time) (Receipt, error) {
	if !validService(t.Service) {
		return Receipt{}, ErrMismatch
	}
	if !now.Before(t.ExpiresAt) {
		return Receipt{}, ErrExpired
	}
	// 每次核对使用隔离的标准 transport：不复用调用方 Jar、transport 或重定向策略，
	// 禁止代理、重定向和任何自定义 RoundTripper 绕出登记的本机服务。
	timeout := 5 * time.Second
	if client != nil {
		if client.Transport != nil {
			if _, ok := client.Transport.(*http.Transport); !ok {
				return Receipt{}, ErrUnavailable
			}
		}
		if client.Timeout > 0 {
			timeout = client.Timeout
		}
	}
	u, ok := parseLoopbackURL(t.Service.StatusURL)
	if !ok {
		return Receipt{}, ErrMismatch
	}
	q := u.Query()
	q.Set("request_ref", t.RequestRef)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Receipt{}, ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	defer tr.CloseIdleConnections()
	base := &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := base.Do(req)
	if err != nil {
		return Receipt{}, ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Receipt{}, ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxServiceBody+1))
	if err != nil || len(body) > maxServiceBody {
		return Receipt{}, ErrUnavailable
	}
	trimmed := strings.TrimSpace(string(body))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Receipt{}, ErrMismatch
	}
	var r Receipt
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Receipt{}, ErrMismatch
	}
	// 只允许单个封闭 JSON 对象，拒绝尾随数据或第二个对象。
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return Receipt{}, ErrMismatch
	}
	if r.RequestRef != t.RequestRef || r.PersonID != t.PersonID || r.Method != t.Method ||
		r.Purpose != t.Purpose || r.ServiceVersion != t.ServiceVersion || !r.ExpiresAt.Equal(t.ExpiresAt) {
		return Receipt{}, ErrMismatch
	}
	switch r.State {
	case "pending", "completed", "rejected":
		return r, nil
	default:
		return Receipt{}, ErrMismatch
	}
}

// Verify 是宿主核对入口：开始核对、查询登记服务、在当前绑定下提交结果。
// 服务不可达或回执不符时保留待核对；撤权、取消或到期由权威事务裁定。
func (e *Engine) Verify(ctx context.Context, ref string, client *http.Client) (View, error) {
	now := e.Now()
	ticket, view, err := e.BeginCheck(ctx, ref, now)
	if err != nil {
		return View{}, err
	}
	if ticket.RequestRef == "" || !now.Before(ticket.ExpiresAt) {
		return view, nil
	}
	receipt, qErr := QueryService(ctx, ticket, client, now)
	if qErr != nil {
		if errors.Is(qErr, ErrExpired) {
			return e.CommitExpired(ctx, ref, e.Now())
		}
		return view, qErr
	}
	if receipt.State == "pending" {
		return e.Get(ctx, ref, e.Now())
	}
	return e.CommitCheck(ctx, receipt, e.Now())
}

// CommitExpired 在权威事务内把活跃待办落为到期失败。
func (e *Engine) CommitExpired(ctx context.Context, ref string, now time.Time) (View, error) {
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
		if rec.Status == StatusPending || rec.Status == StatusPendingCheck {
			if now.Before(rec.ExpiresAt) {
				return nil, ErrClosed
			}
			rec.Status, rec.Reason, rec.UpdatedAt = StatusExpired, ReasonExpired, now
			out = viewOf(rec, now)
			return saveState(raw, st)
		}
		out = viewOf(rec, now)
		return raw, nil
	})
	if err != nil {
		return View{}, err
	}
	return out, nil
}

// FileAuthority 从宿主维护的 0600 配置文件读取当前受信绑定；文件缺失、不安全、撤权或
// 版本变化立即失败关闭。宿主必须在撤权时原子替换该文件。
type FileAuthority struct {
	Path  string
	Clock func() time.Time
}

// Current 实现 Authority。仅在所有者为当前用户、组与其他用户不可写时读取。
func (f *FileAuthority) Current() (HostConfig, bool) {
	if f == nil || f.Path == "" {
		return HostConfig{}, false
	}
	data, err := interactionbridge.ReadPrivateRegularFile(f.Path, 64<<10, "本人验证权威配置")
	if err != nil {
		return HostConfig{}, false
	}
	var cfg HostConfig
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return HostConfig{}, false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return HostConfig{}, false
	}
	if !validBinding(cfg.Binding) || !validService(cfg.Service) {
		return HostConfig{}, false
	}
	if !cfg.Binding.ExpiresAt.IsZero() {
		now := time.Now()
		if f.Clock != nil {
			now = f.Clock()
		}
		if !now.Before(cfg.Binding.ExpiresAt) {
			return HostConfig{}, false
		}
	}
	return cfg, true
}

// MemoryAuthority 供单元测试使用，可并发更新以模拟撤权与换代。
type MemoryAuthority struct {
	mu  sync.RWMutex
	cfg HostConfig
	ok  bool
}

// NewMemoryAuthority 构造测试用权威源。
func NewMemoryAuthority(cfg HostConfig) *MemoryAuthority {
	return &MemoryAuthority{cfg: cfg, ok: true}
}

// Current 实现 Authority。
func (m *MemoryAuthority) Current() (HostConfig, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg, m.ok
}

// Set 原子替换当前绑定或撤权。
func (m *MemoryAuthority) Set(cfg HostConfig, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg, m.ok = cfg, ok
}
