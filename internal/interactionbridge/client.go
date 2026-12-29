package interactionbridge

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"teda/internal/interaction"
	"teda/internal/interactionmcp"
	"teda/internal/resourceapi"
)

const (
	defaultClientTimeout = 10 * time.Second
	connectTimeout       = 3 * time.Second
	driversCallTimeout   = 5 * time.Second
)

// ErrRedirectRefused 表示桥接客户端明确拒绝了任意 HTTP 重定向响应。
var ErrRedirectRefused = errors.New("interactionbridge: 拒绝跟随 HTTP 重定向")

// ValidateLoopbackURL 严格校验桥接地址：仅允许 http + 字面回环 IP（127.0.0.1 或 [::1]）+ 具体端口（1..65535），
// 拒绝外部域名、非回环 IP、缺端口、用户信息、查询参数、片段以及 / 以外的路径。
func ValidateLoopbackURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, resourceapi.NewProblem("InvalidQuery", "后台桥接地址不能为空。")
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.Opaque != "" ||
		u.RawPath != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" {
		return nil, resourceapi.NewProblem("AccessDenied", "后台桥接地址不合法：仅允许 http://127.0.0.1:<port> 或 http://[::1]:<port>，且禁止携带凭据、路径或查询参数。")
	}
	host := u.Hostname()
	portStr := u.Port()
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, resourceapi.NewProblem("AccessDenied", "后台桥接地址必须使用字面回环 IP（127.0.0.1 或 ::1），禁止外部地址或域名解析。")
	}
	if !validConcretePort(portStr) {
		return nil, resourceapi.NewProblem("InvalidQuery", "后台桥接地址必须指定有效端口（1..65535）。")
	}
	if net.JoinHostPort(host, portStr) != u.Host {
		return nil, resourceapi.NewProblem("InvalidQuery", "后台桥接地址主机端口格式不规范。")
	}
	return u, nil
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

func validateSafeID(raw, label string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", resourceapi.NewProblem("InvalidQuery", label+" 不能为空。")
	}
	if len(s) > 160 || s == "." || s == ".." || strings.Contains(s, "..") {
		return "", resourceapi.NewProblem("InvalidQuery", label+" 格式非法或超出长度上限。")
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return "", resourceapi.NewProblem("InvalidQuery", label+" 包含非法字符。")
		}
	}
	return s, nil
}

func normalizeDriversList(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		clean, err := validateSafeID(raw, "allowed_drivers")
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	slices.Sort(out)
	return out, nil
}

// ValidateConnectionFile 校验受控动作桥接连接文件的结构与安全边界。
func ValidateConnectionFile(cf ConnectionFile) error {
	if _, err := ValidateLoopbackURL(cf.URL); err != nil {
		return err
	}
	for _, f := range []struct{ val, name string }{
		{cf.BackendInstanceID, "backend_instance_id"},
		{cf.WorkspaceID, "workspace_id"},
		{cf.LeaseID, "lease_id"},
		{cf.GoalID, "goal_id"},
		{cf.Subject, "subject"},
	} {
		if _, err := validateSafeID(f.val, f.name); err != nil {
			return err
		}
	}
	if cf.GoalRevision == 0 {
		return resourceapi.NewProblem("InvalidQuery", "goal_revision 必须大于 0。")
	}
	if cf.AllowPropose {
		if _, err := validateSafeID(cf.RunID, "run_id"); err != nil {
			return err
		}
		if _, err := validateSafeID(cf.StepID, "step_id"); err != nil {
			return err
		}
	} else {
		if strings.TrimSpace(cf.RunID) != "" {
			if _, err := validateSafeID(cf.RunID, "run_id"); err != nil {
				return err
			}
		}
		if strings.TrimSpace(cf.StepID) != "" {
			if _, err := validateSafeID(cf.StepID, "step_id"); err != nil {
				return err
			}
		}
	}
	if strings.TrimSpace(cf.ClientID) != "" {
		if _, err := validateSafeID(cf.ClientID, "client_id"); err != nil {
			return err
		}
	}
	if strings.EqualFold(strings.TrimSpace(cf.TokenEnv), BackendNativeTokenEnv) {
		return resourceapi.NewProblem("AccessDenied", "受控动作桥接连接文件禁止引用后台原生凭据环境变量 "+BackendNativeTokenEnv+"。")
	}
	if _, err := normalizeDriversList(cf.AllowedDrivers); err != nil {
		return err
	}
	return nil
}

// ResolveConnectionToken 按严格一致规则解析受控动作桥接令牌；
// 拒绝引用 TEDA_BACKEND_TOKEN，若多处同时提供且值不一致则立即失败关闭。
func ResolveConnectionToken(cf ConnectionFile, explicitToken, explicitTokenEnv string) (string, error) {
	if env := strings.TrimSpace(explicitTokenEnv); env != "" && strings.EqualFold(env, BackendNativeTokenEnv) {
		return "", resourceapi.NewProblem("AccessDenied", "禁止将后台原生凭据环境变量 "+BackendNativeTokenEnv+" 用作受控动作桥接凭据。")
	}
	if env := strings.TrimSpace(cf.TokenEnv); env != "" && strings.EqualFold(env, BackendNativeTokenEnv) {
		return "", resourceapi.NewProblem("AccessDenied", "桥接连接文件禁止引用后台原生凭据环境变量 "+BackendNativeTokenEnv+"。")
	}

	var resolved string
	absorb := func(val string) error {
		v := strings.TrimSpace(val)
		if v == "" {
			return nil
		}
		if resolved == "" {
			resolved = v
			return nil
		}
		if subtle.ConstantTimeCompare([]byte(resolved), []byte(v)) != 1 {
			return resourceapi.NewProblem("AccessDenied", "受控动作桥接凭据在文件与环境变量之间不一致，已拒绝连接。")
		}
		return nil
	}

	if err := absorb(explicitToken); err != nil {
		return "", err
	}
	if env := strings.TrimSpace(explicitTokenEnv); env != "" {
		v := strings.TrimSpace(os.Getenv(env))
		if v == "" {
			return "", resourceapi.NewProblem("AccessDenied", fmt.Sprintf("受控动作桥接凭据环境变量 %s 未设置。", env)).WithStatus(http.StatusUnauthorized, "未认证")
		}
		if err := absorb(v); err != nil {
			return "", err
		}
	}
	if env := strings.TrimSpace(cf.TokenEnv); env != "" {
		v := strings.TrimSpace(os.Getenv(env))
		if v == "" {
			return "", resourceapi.NewProblem("AccessDenied", fmt.Sprintf("桥接连接文件引用的环境变量 %s 未设置。", env)).WithStatus(http.StatusUnauthorized, "未认证")
		}
		if err := absorb(v); err != nil {
			return "", err
		}
	}
	if err := absorb(cf.Token); err != nil {
		return "", err
	}
	if resolved == "" {
		return "", resourceapi.NewProblem("AccessDenied", "缺少受控动作专用桥接凭据，禁止匿名访问后台桥接接口。").WithStatus(http.StatusUnauthorized, "未认证")
	}
	return resolved, nil
}

// ResolveFileToken 供 CLI 启动器提前读取桥接令牌以加入日志脱敏集合，绝不暴露原生凭据。
func ResolveFileToken(filePath, explicitTokenEnv string) (string, error) {
	cf, err := ReadConnectionFile(filePath)
	if err != nil {
		return "", err
	}
	return ResolveConnectionToken(cf, "", explicitTokenEnv)
}

func newLoopbackHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultClientTimeout
	}
	dialer := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil, // 严禁继承 HTTP_PROXY/ALL_PROXY，杜绝经代理出网
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil || !validConcretePort(port) {
				return nil, errors.New("非法的回环目标地址")
			}
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return nil, errors.New("拒绝连接非回环地址")
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		},
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirectRefused
		},
	}
}

func postJSON(ctx context.Context, hc *http.Client, base *url.URL, routePath, bearerToken string, reqBody, dst any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rawReq, err := json.Marshal(reqBody)
	if err != nil {
		return resourceapi.NewProblem("InvalidQuery", "请求体序列化失败。")
	}
	endpoint := base.Scheme + "://" + base.Host + routePath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawReq))
	if err != nil {
		return resourceapi.NewProblem("InvalidQuery", "构造回环桥接请求失败。")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearerToken)

	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(err, ErrRedirectRefused) {
			return resourceapi.NewProblem("AccessDenied", "本机后台桥接接口返回了重定向响应，已拒绝跟随。")
		}
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return resourceapi.NewProblem("DependencyUnavailable", "受控动作桥接请求已取消。")
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return resourceapi.NewProblem("DependencyUnavailable", "受控动作桥接请求超时。")
		}
		return resourceapi.NewProblem("DependencyUnavailable", "无法连接本机后台受控动作桥接接口。")
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resourceapi.NewProblem("AccessDenied", "本机后台桥接接口返回了重定向响应，已拒绝跟随。")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return resourceapi.NewProblem("DependencyUnavailable", "读取本机后台桥接响应失败。")
	}
	if int64(len(body)) > maxResponseBytes {
		return resourceapi.NewProblem("BudgetExceeded", "本机后台桥接响应超出安全体积上限。")
	}
	if resp.StatusCode != http.StatusOK {
		return mapBridgeHTTPError(resp.StatusCode, body)
	}
	if dst == nil {
		return nil
	}
	if err := resourceapi.StrictDecodeJSON(body, dst); err != nil {
		return resourceapi.NewProblem("DependencyUnavailable", "本机后台桥接响应不符合协议格式。")
	}
	return nil
}

func mapBridgeHTTPError(status int, body []byte) error {
	var er ErrorResponse
	if err := resourceapi.StrictDecodeJSON(body, &er); err == nil && strings.TrimSpace(er.Code) != "" {
		msg := strings.TrimSpace(er.Message)
		if msg == "" {
			msg = "本机后台拒绝了受控动作桥接请求。"
		}
		switch er.Code {
		case "Unauthenticated":
			return resourceapi.NewProblem("AccessDenied", msg).WithStatus(http.StatusUnauthorized, "未认证")
		case "AccessDenied", "DriverDisabled":
			return resourceapi.NewProblem("AccessDenied", msg)
		case "InvalidQuery":
			return resourceapi.NewProblem("InvalidQuery", msg)
		case "EvidenceUnavailable":
			return resourceapi.NewProblem("EvidenceUnavailable", msg)
		case "RevisionConflict", "BackendChanged", "DriverMismatch":
			return resourceapi.NewProblem("RevisionConflict", msg)
		case "BudgetExceeded":
			return resourceapi.NewProblem("BudgetExceeded", msg)
		case "RateLimited":
			return resourceapi.NewProblem("RateLimited", msg)
		case "DriverUnavailable", "DependencyUnavailable":
			return resourceapi.NewProblem("DependencyUnavailable", msg)
		}
	}
	switch status {
	case http.StatusUnauthorized:
		return resourceapi.NewProblem("AccessDenied", "受控动作桥接凭据无效、已过期或已撤销。").WithStatus(http.StatusUnauthorized, "未认证")
	case http.StatusForbidden:
		return resourceapi.NewProblem("AccessDenied", "受控动作桥接请求被后台拒绝。")
	case http.StatusNotFound:
		return resourceapi.NewProblem("EvidenceUnavailable", "目标记录或桥接路由不存在。")
	case http.StatusConflict:
		return resourceapi.NewProblem("RevisionConflict", "后台实例或目标修订已变化，旧桥接绑定已失效。")
	case http.StatusBadRequest:
		return resourceapi.NewProblem("InvalidQuery", "受控动作桥接请求参数非法。")
	case http.StatusTooManyRequests:
		return resourceapi.NewProblem("RateLimited", "后台受控动作桥接并发已达上限。")
	default:
		return resourceapi.NewProblem("DependencyUnavailable", "本机后台受控动作桥接暂时不可用。")
	}
}

// --- 受信启动器辅助入口（凭原生后台连接文件换取或撤销专用桥接租约，绝不向模型暴露原生凭据） ---

// IssueLease 由受信启动器凭后台原生凭据向 /internal/interaction-mcp/issue 申请目标级桥接租约。
func IssueLease(ctx context.Context, baseURL, nativeToken string, req IssueLeaseRequest) (IssueLeaseResponse, error) {
	base, err := ValidateLoopbackURL(baseURL)
	if err != nil {
		return IssueLeaseResponse{}, err
	}
	tok := strings.TrimSpace(nativeToken)
	if len(tok) < 12 || len(tok) > 24 {
		return IssueLeaseResponse{}, resourceapi.NewProblem("AccessDenied", "后台原生凭据格式不合法。")
	}
	hc := newLoopbackHTTPClient(defaultClientTimeout)
	var out IssueLeaseResponse
	if err := postJSON(ctx, hc, base, PathIssue, tok, req, &out); err != nil {
		return IssueLeaseResponse{}, err
	}
	if strings.TrimSpace(out.Token) == "" || strings.TrimSpace(out.LeaseID) == "" {
		return IssueLeaseResponse{}, resourceapi.NewProblem("DependencyUnavailable", "后台返回的桥接租约不完整。")
	}
	if subtle.ConstantTimeCompare([]byte(out.Token), []byte(tok)) == 1 {
		return IssueLeaseResponse{}, resourceapi.NewProblem("AccessDenied", "后台返回的桥接令牌与原生凭据未分离，已拒绝使用。")
	}
	if strings.TrimSpace(req.ExpectedBackendInstanceID) != "" && out.BackendInstanceID != req.ExpectedBackendInstanceID {
		return IssueLeaseResponse{}, resourceapi.NewProblem("RevisionConflict", "后台返回实例标识与预期不一致。")
	}
	return out, nil
}

// IssueLeaseFromConnectionFile 读取受信启动器持有的 0600 connection.json（l2config.Connection 契约），
// 核对实例钉扎后签发与原生凭据严格分离的受控动作桥接租约。
func IssueLeaseFromConnectionFile(ctx context.Context, nativeConnPath string, req IssueLeaseRequest) (IssueLeaseResponse, ConnectionFile, error) {
	nc, err := ReadNativeConnectionFile(nativeConnPath)
	if err != nil {
		return IssueLeaseResponse{}, ConnectionFile{}, err
	}
	if strings.TrimSpace(req.ExpectedBackendInstanceID) == "" {
		req.ExpectedBackendInstanceID = nc.BackendInstanceID
	} else if req.ExpectedBackendInstanceID != nc.BackendInstanceID {
		return IssueLeaseResponse{}, ConnectionFile{}, resourceapi.NewProblem("RevisionConflict", "预期后台实例与本机连接文件不一致。")
	}
	resp, err := IssueLease(ctx, nc.URL, nc.Token, req)
	if err != nil {
		return IssueLeaseResponse{}, ConnectionFile{}, err
	}
	return resp, resp.ToConnectionFile(nc.URL, ""), nil
}

// RevokeLease 由受信启动器凭后台原生凭据立即撤销指定租约或目标下的全部桥接租约。
func RevokeLease(ctx context.Context, baseURL, nativeToken string, req RevokeLeaseRequest) (RevokeLeaseResponse, error) {
	base, err := ValidateLoopbackURL(baseURL)
	if err != nil {
		return RevokeLeaseResponse{}, err
	}
	tok := strings.TrimSpace(nativeToken)
	if len(tok) < 12 || len(tok) > 24 {
		return RevokeLeaseResponse{}, resourceapi.NewProblem("AccessDenied", "后台原生凭据格式不合法。")
	}
	hc := newLoopbackHTTPClient(defaultClientTimeout)
	var out RevokeLeaseResponse
	if err := postJSON(ctx, hc, base, PathRevoke, tok, req, &out); err != nil {
		return RevokeLeaseResponse{}, err
	}
	return out, nil
}

// RevokeLeaseFromConnectionFile 读取 0600 connection.json 并撤销指定桥接租约。
func RevokeLeaseFromConnectionFile(ctx context.Context, nativeConnPath string, req RevokeLeaseRequest) (RevokeLeaseResponse, error) {
	nc, err := ReadNativeConnectionFile(nativeConnPath)
	if err != nil {
		return RevokeLeaseResponse{}, err
	}
	if strings.TrimSpace(req.ExpectedBackendInstanceID) == "" {
		req.ExpectedBackendInstanceID = nc.BackendInstanceID
	} else if req.ExpectedBackendInstanceID != nc.BackendInstanceID {
		return RevokeLeaseResponse{}, resourceapi.NewProblem("RevisionConflict", "预期后台实例与本机连接文件不一致。")
	}
	return RevokeLease(ctx, nc.URL, nc.Token, req)
}

// --- MCP 进程侧桥接客户端（仅持专用桥接租约令牌，实现 interactionmcp 三接口） ---

// ClientConfig 控制 MCP 进程连接本机后台窄桥接接口的启动参数。
type ClientConfig struct {
	// ConnectionFile 是受信启动器维护的 0600 桥接连接 JSON 文件（必填）。
	ConnectionFile string
	// Token 可选：直接由调用方注入的专用桥接令牌（若文件也含 token 或 token_env，必须完全一致）。
	Token string
	// TokenEnv 可选：环境变量名，覆盖或配合连接文件读取专用桥接令牌。
	TokenEnv string
	// MCPToken 可选（目标模式必填）：模型 MCP 令牌；若与桥接令牌相同则立即拒绝启动。
	MCPToken string
	// Timeout 控制单次本机回环调用超时，默认 10s。
	Timeout time.Duration
	// Now 可选时钟注入，默认 time.Now。
	Now func() time.Time
}

// Client 是面向 suitemcp / interactionmcp 的本机回环受控动作桥接客户端。
// 它同时实现 interactionmcp.Backend、interactionmcp.ContextResolver 与 interaction.GoalContextProvider，
// 每次调用都会重新核对本地 0600 桥接连接文件与服务端实时活动目标状态。
type Client struct {
	filePath       string
	explicitToken  string
	explicitEnv    string
	baseURL        *url.URL
	token          string
	tokenDigest    [32]byte
	locked         ConnectionFile // 不含明文 Token，仅保存锁定的规范元数据
	allowedDrivers []string
	httpClient     *http.Client
	nowFn          func() time.Time
}

// Format 确保格式化输出绝不泄漏桥接令牌。
func (c *Client) Format(f fmt.State, _ rune) {
	if c == nil {
		fmt.Fprint(f, "interactionbridge.Client{<nil>}")
		return
	}
	fmt.Fprintf(f, "interactionbridge.Client{URL:%s Instance:%s Workspace:%s Lease:%s Goal:%s@%d Token:已隐藏}",
		c.locked.URL, c.locked.BackendInstanceID, c.locked.WorkspaceID, c.locked.LeaseID, c.locked.GoalID, c.locked.GoalRevision)
}

// GoString 确保 %#v 绝不泄漏桥接令牌。
func (c *Client) GoString() string { return fmt.Sprintf("%v", c) }

// OpenClient 读取并校验 0600 桥接连接文件，核验凭据分离并向后台执行实时握手，锁定初始绑定快照。
func OpenClient(ctx context.Context, cfg ClientConfig) (*Client, error) {
	rawPath := strings.TrimSpace(cfg.ConnectionFile)
	if rawPath == "" {
		return nil, resourceapi.NewProblem("InvalidQuery", "必须提供受控动作桥接连接文件路径。")
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return nil, resourceapi.NewProblem("InvalidQuery", "受控动作桥接连接文件路径非法。")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	cf, err := ReadConnectionFile(absPath)
	if err != nil {
		return nil, err
	}
	if err := checkLocalActive(cf, now); err != nil {
		return nil, err
	}
	baseURL, err := ValidateLoopbackURL(cf.URL)
	if err != nil {
		return nil, err
	}
	token, err := ResolveConnectionToken(cf, cfg.Token, cfg.TokenEnv)
	if err != nil {
		return nil, err
	}
	tokDigest := resourceapi.HashToken(token)
	if mcpTok := strings.TrimSpace(cfg.MCPToken); mcpTok != "" {
		mcpDigest := resourceapi.HashToken(mcpTok)
		if subtle.ConstantTimeCompare(tokDigest[:], mcpDigest[:]) == 1 {
			return nil, resourceapi.NewProblem("AccessDenied", "模型 MCP 令牌与后台受控动作桥接凭据必须严格分离，禁止复用同一令牌。")
		}
	}
	normDrivers, err := normalizeDriversList(cf.AllowedDrivers)
	if err != nil {
		return nil, err
	}

	locked := cf
	locked.URL = baseURL.Scheme + "://" + baseURL.Host
	locked.Token = ""
	locked.AllowedDrivers = slices.Clone(normDrivers)
	if strings.TrimSpace(locked.ClientID) == "" {
		locked.ClientID = "teda-mcp"
	}

	c := &Client{
		filePath:       absPath,
		explicitToken:  strings.TrimSpace(cfg.Token),
		explicitEnv:    strings.TrimSpace(cfg.TokenEnv),
		baseURL:        baseURL,
		token:          token,
		tokenDigest:    tokDigest,
		locked:         locked,
		allowedDrivers: normDrivers,
		httpClient:     newLoopbackHTTPClient(cfg.Timeout),
		nowFn:          nowFn,
	}

	// 启动即向真实后台执行一次完整上下文核验，防止使用过期、已撤销、原生凭据或参数篡改的连接文件。
	if _, err := c.FetchContext(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Snapshot 返回启动时经后台核实并锁定的脱敏连接元数据（不含明文令牌）。
func (c *Client) Snapshot() ConnectionFile {
	out := c.locked
	out.Token = ""
	out.AllowedDrivers = slices.Clone(c.allowedDrivers)
	return out
}

func (c *Client) scopeCheck() ScopeCheck {
	return ScopeCheck{
		ExpectedBackendInstanceID: c.locked.BackendInstanceID,
		ExpectedWorkspaceID:       c.locked.WorkspaceID,
		ExpectedGoalID:            c.locked.GoalID,
		ExpectedGoalRevision:      c.locked.GoalRevision,
	}
}

func checkLocalActive(cf ConnectionFile, now time.Time) error {
	if cf.Revoked {
		return resourceapi.NewProblem("AccessDenied", "受控动作桥接连接文件已标记撤销。").WithStatus(http.StatusUnauthorized, "授权已撤销")
	}
	if !cf.ExpiresAt.IsZero() && !now.Before(cf.ExpiresAt) {
		return resourceapi.NewProblem("AccessDenied", "受控动作桥接连接文件已过期。").WithStatus(http.StatusUnauthorized, "授权已过期")
	}
	return nil
}

// verifyLocalFile 在每次工具调用时重新读取 0600 连接文件，拦截撤权、过期、权限放宽、符号链接替换及任何字段篡改。
func (c *Client) verifyLocalFile() error {
	now := c.nowFn()
	if err := checkLocalActive(c.locked, now); err != nil {
		return err
	}
	cur, err := ReadConnectionFile(c.filePath)
	if err != nil {
		return err
	}
	if err := checkLocalActive(cur, now); err != nil {
		return err
	}
	curURL, err := ValidateLoopbackURL(cur.URL)
	if err != nil {
		return err
	}
	if curURL.Scheme+"://"+curURL.Host != c.locked.URL {
		return resourceapi.NewProblem("AccessDenied", "桥接连接文件后台地址已被修改，旧会话已失效。")
	}
	if cur.BackendInstanceID != c.locked.BackendInstanceID ||
		cur.WorkspaceID != c.locked.WorkspaceID ||
		cur.LeaseID != c.locked.LeaseID ||
		cur.GoalID != c.locked.GoalID ||
		cur.GoalRevision != c.locked.GoalRevision ||
		cur.Subject != c.locked.Subject ||
		cur.RunID != c.locked.RunID ||
		cur.StepID != c.locked.StepID ||
		cur.AllowPropose != c.locked.AllowPropose ||
		cur.AllowReceipt != c.locked.AllowReceipt {
		return resourceapi.NewProblem("AccessDenied", "桥接连接文件绑定参数已变更，已拒绝继续使用。")
	}
	curClientID := strings.TrimSpace(cur.ClientID)
	if curClientID == "" {
		curClientID = "teda-mcp"
	}
	if curClientID != c.locked.ClientID {
		return resourceapi.NewProblem("AccessDenied", "桥接连接文件客户端标识已变更，已拒绝继续使用。")
	}
	if !c.locked.ExpiresAt.IsZero() && (cur.ExpiresAt.IsZero() || cur.ExpiresAt.After(c.locked.ExpiresAt)) {
		return resourceapi.NewProblem("AccessDenied", "桥接连接文件有效期被篡改延长，已拒绝继续使用。")
	}
	curDrivers, err := normalizeDriversList(cur.AllowedDrivers)
	if err != nil {
		return err
	}
	if !slices.Equal(curDrivers, c.allowedDrivers) {
		return resourceapi.NewProblem("AccessDenied", "桥接连接文件允许驱动白名单已变更，已拒绝继续使用。")
	}
	curToken, err := ResolveConnectionToken(cur, c.explicitToken, c.explicitEnv)
	if err != nil {
		return err
	}
	curDigest := resourceapi.HashToken(curToken)
	if subtle.ConstantTimeCompare(curDigest[:], c.tokenDigest[:]) != 1 {
		return resourceapi.NewProblem("AccessDenied", "桥接连接文件凭据已变更，旧会话已失效。")
	}
	return nil
}

func (c *Client) verifyServerContext(resp ContextResponse) error {
	if resp.BackendInstanceID != c.locked.BackendInstanceID {
		return resourceapi.NewProblem("RevisionConflict", "后台实例标识已变更，旧受控动作桥接绑定已失效。")
	}
	if resp.WorkspaceID != c.locked.WorkspaceID || resp.ProjectID != c.locked.WorkspaceID {
		return resourceapi.NewProblem("AccessDenied", "后台工作空间与当前受控动作桥接绑定不一致。")
	}
	if resp.LeaseID != c.locked.LeaseID {
		return resourceapi.NewProblem("AccessDenied", "后台租约标识与本地桥接绑定不一致。")
	}
	if resp.GoalID != c.locked.GoalID {
		return resourceapi.NewProblem("AccessDenied", "后台目标标识与当前桥接绑定不一致。")
	}
	if resp.GoalRevision != c.locked.GoalRevision {
		return resourceapi.NewProblem("RevisionConflict", "后台目标修订与当前桥接绑定不一致。")
	}
	if resp.Subject != c.locked.Subject {
		return resourceapi.NewProblem("AccessDenied", "后台主体标识与当前桥接绑定不一致。")
	}
	if resp.RunID != c.locked.RunID || resp.StepID != c.locked.StepID {
		return resourceapi.NewProblem("AccessDenied", "后台 run/step 绑定与本地桥接连接文件不一致。")
	}
	if resp.AllowPropose != c.locked.AllowPropose || resp.AllowReceipt != c.locked.AllowReceipt {
		return resourceapi.NewProblem("AccessDenied", "后台租约权限能力与本地桥接连接文件不一致。")
	}
	srvDrivers, err := normalizeDriversList(resp.AllowedDrivers)
	if err != nil {
		return err
	}
	if !slices.Equal(srvDrivers, c.allowedDrivers) {
		return resourceapi.NewProblem("AccessDenied", "后台租约允许驱动白名单与本地桥接连接文件不一致。")
	}
	if !resp.ExpiresAt.IsZero() && !c.nowFn().Before(resp.ExpiresAt) {
		return resourceapi.NewProblem("AccessDenied", "后台受控动作桥接租约已过期。").WithStatus(http.StatusUnauthorized, "授权已过期")
	}

	gc := resp.GoalContext
	wantRevStr := strconv.FormatUint(c.locked.GoalRevision, 10)
	if gc.GoalID != c.locked.GoalID || gc.ProjectID != c.locked.WorkspaceID || gc.Subject != c.locked.Subject {
		return resourceapi.NewProblem("AccessDenied", "服务端实时目标上下文与当前绑定不一致。")
	}
	if gc.GoalRevision != wantRevStr {
		return resourceapi.NewProblem("RevisionConflict", "服务端目标修订已变化，旧受控动作上下文已失效。")
	}
	if gc.Canceled || gc.Paused || !gc.Active {
		return resourceapi.NewProblem("AccessDenied", "服务端目标未激活、已暂停或已取消，已拒绝受控动作访问。")
	}
	return nil
}

// FetchContext 先校验本地 0600 桥接文件，再向真实后台请求并核对实时租约与活动目标上下文。
func (c *Client) FetchContext(ctx context.Context) (ContextResponse, error) {
	if err := c.verifyLocalFile(); err != nil {
		return ContextResponse{}, err
	}
	var resp ContextResponse
	if err := postJSON(ctx, c.httpClient, c.baseURL, PathContext, c.token, ContextRequest{ScopeCheck: c.scopeCheck()}, &resp); err != nil {
		return ContextResponse{}, err
	}
	if err := c.verifyServerContext(resp); err != nil {
		return ContextResponse{}, err
	}
	return resp, nil
}

// Resolve 实现 interactionmcp.ContextResolver，每次调用实时取自服务端活动目标与已核实租约。
func (c *Client) Resolve(ctx context.Context, binding resourceapi.Binding) (interactionmcp.TrustedContext, error) {
	if strings.TrimSpace(binding.GoalID) != "" && strings.TrimSpace(binding.GoalID) != c.locked.GoalID {
		return interactionmcp.TrustedContext{}, resourceapi.NewProblem("AccessDenied", "认证绑定目标与受控动作桥接目标不一致。")
	}
	if strings.TrimSpace(binding.Caller.WorkspaceID) != "" && strings.TrimSpace(binding.Caller.WorkspaceID) != c.locked.WorkspaceID {
		return interactionmcp.TrustedContext{}, resourceapi.NewProblem("AccessDenied", "认证绑定工作空间与受控动作桥接工作空间不一致。")
	}
	if strings.TrimSpace(binding.SubjectID) != "" && strings.TrimSpace(binding.SubjectID) != c.locked.Subject {
		return interactionmcp.TrustedContext{}, resourceapi.NewProblem("AccessDenied", "认证绑定主体与受控动作桥接主体不一致。")
	}
	resp, err := c.FetchContext(ctx)
	if err != nil {
		return interactionmcp.TrustedContext{}, err
	}
	expiresAt := resp.ExpiresAt
	if !c.locked.ExpiresAt.IsZero() && (expiresAt.IsZero() || c.locked.ExpiresAt.Before(expiresAt)) {
		expiresAt = c.locked.ExpiresAt
	}
	return interactionmcp.TrustedContext{
		GoalID:         resp.GoalID,
		GoalRevision:   strconv.FormatUint(resp.GoalRevision, 10),
		ProjectID:      resp.ProjectID,
		Subject:        resp.Subject,
		RunID:          resp.RunID,
		StepID:         resp.StepID,
		ClientID:       resp.ClientID,
		AllowPropose:   resp.AllowPropose,
		AllowReceipt:   resp.AllowReceipt,
		AllowedDrivers: slices.Clone(resp.AllowedDrivers),
		ExpiresAt:      expiresAt,
	}, nil
}

// GetGoalContext 实现 interaction.GoalContextProvider，从真实后台服务端获取活动目标状态。
func (c *Client) GetGoalContext(ctx context.Context, goalID string) (interaction.GoalContext, error) {
	if strings.TrimSpace(goalID) != c.locked.GoalID {
		return interaction.GoalContext{}, resourceapi.NewProblem("AccessDenied", "禁止跨目标查询受控动作上下文。")
	}
	resp, err := c.FetchContext(ctx)
	if err != nil {
		return interaction.GoalContext{}, err
	}
	return resp.GoalContext, nil
}

// ListDrivers 实现 interactionmcp.Backend，向真实后台只读查询已登记驱动状态（无驱动返回空切片）。
func (c *Client) ListDrivers() []interaction.DriverStatus {
	if err := c.verifyLocalFile(); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), driversCallTimeout)
	defer cancel()
	var resp DriversResponse
	if err := postJSON(ctx, c.httpClient, c.baseURL, PathDrivers, c.token, DriversRequest{ScopeCheck: c.scopeCheck()}, &resp); err != nil {
		return nil
	}
	if resp.BackendInstanceID != c.locked.BackendInstanceID || resp.WorkspaceID != c.locked.WorkspaceID {
		return nil
	}
	if resp.Drivers == nil {
		return []interaction.DriverStatus{}
	}
	return resp.Drivers
}

// Propose 实现 interactionmcp.Backend，将结构化受控动作提案提交到同一本机后台（确认前零驱动调用）。
func (c *Client) Propose(ctx context.Context, req interaction.ProposeRequest) (interaction.Proposal, error) {
	if err := c.verifyLocalFile(); err != nil {
		return interaction.Proposal{}, err
	}
	wantRevStr := strconv.FormatUint(c.locked.GoalRevision, 10)
	if req.Caller.Role != interaction.CallerTool ||
		req.GoalID != c.locked.GoalID ||
		req.GoalRevision != wantRevStr ||
		req.ProjectID != c.locked.WorkspaceID ||
		req.Subject != c.locked.Subject ||
		req.RunID != c.locked.RunID ||
		req.StepID != c.locked.StepID {
		return interaction.Proposal{}, resourceapi.NewProblem("AccessDenied", "提案上下文与当前受控动作桥接绑定不一致，已拒绝提交。")
	}
	if !c.locked.AllowPropose {
		return interaction.Proposal{}, resourceapi.NewProblem("AccessDenied", "当前受控动作桥接凭据未授予提案资格。")
	}
	ttlSec := 0
	if req.TTL > 0 {
		ttlSec = int(req.TTL / time.Second)
		if ttlSec <= 0 {
			ttlSec = 1
		}
	}
	wireReq := ProposeRequest{
		ScopeCheck:    c.scopeCheck(),
		DriverID:      req.DriverID,
		DriverVersion: req.DriverVersion,
		Target:        req.Target,
		Control:       req.Control,
		Action:        req.Action,
		Params:        req.Params,
		Expected:      req.Expected,
		TTLSeconds:    ttlSec,
	}
	var resp ProposeResponse
	if err := postJSON(ctx, c.httpClient, c.baseURL, PathPropose, c.token, wireReq, &resp); err != nil {
		return interaction.Proposal{}, err
	}
	if resp.BackendInstanceID != c.locked.BackendInstanceID || resp.WorkspaceID != c.locked.WorkspaceID {
		return interaction.Proposal{}, resourceapi.NewProblem("RevisionConflict", "后台响应的实例或工作空间与当前绑定不一致。")
	}
	return resp.Proposal, nil
}

// GetModelReceipt 实现 interactionmcp.Backend，从同一本机后台查询当前绑定目标的脱敏模型回执。
func (c *Client) GetModelReceipt(ctx context.Context, caller interaction.Caller, goalID, receiptID string) (interaction.ModelReceipt, error) {
	if err := c.verifyLocalFile(); err != nil {
		return interaction.ModelReceipt{}, err
	}
	if caller.Role != interaction.CallerTool || strings.TrimSpace(goalID) != c.locked.GoalID {
		return interaction.ModelReceipt{}, resourceapi.NewProblem("AccessDenied", "禁止跨目标或非工具角色查询受控动作回执。")
	}
	if !c.locked.AllowPropose && !c.locked.AllowReceipt {
		return interaction.ModelReceipt{}, resourceapi.NewProblem("AccessDenied", "当前受控动作桥接凭据未授予回执查询资格。")
	}
	wireReq := ReceiptRequest{
		ScopeCheck: c.scopeCheck(),
		ReceiptID:  strings.TrimSpace(receiptID),
	}
	var resp ReceiptResponse
	if err := postJSON(ctx, c.httpClient, c.baseURL, PathReceipt, c.token, wireReq, &resp); err != nil {
		return interaction.ModelReceipt{}, err
	}
	if resp.BackendInstanceID != c.locked.BackendInstanceID || resp.WorkspaceID != c.locked.WorkspaceID {
		return interaction.ModelReceipt{}, resourceapi.NewProblem("RevisionConflict", "后台响应的实例或工作空间与当前绑定不一致。")
	}
	if resp.Receipt.GoalID != c.locked.GoalID {
		return interaction.ModelReceipt{}, resourceapi.NewProblem("AccessDenied", "后台返回回执归属目标与当前绑定不一致。")
	}
	return resp.Receipt, nil
}
