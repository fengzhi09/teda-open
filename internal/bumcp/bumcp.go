// Package bumcp 封装宿主机受控 Browser Use MCP 服务（bu-mcp）。
//
// 安全边界：
//   - 仅 verifier、observer、presales 三种 Bot 角色允许注册与调用；l4_router、l3_adviser 及其他角色一律返回 ErrRoleDenied；
//   - observer 与 presales 仅开放只读检查工具（bu_open_url、bu_snapshot、bu_console_errors、bu_screenshot），禁止点击与输入；
//   - 严格 URL Origin 白名单：默认仅放行 http://127.0.0.1 与 http://localhost，拒绝 file://、未白名单外部域名、
//     元数据/链路本地 IP 以及内嵌 userinfo 凭据的 URL；
//   - 每次工具调用生成结构化脱敏 ActionReceipt（Origin 仅含 scheme://host[:port]，不携带路径、查询参数或凭据）。
package bumcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	RoleVerifier  = "verifier"
	RoleObserver  = "observer"
	RolePresales  = "presales"
	RoleL4Router  = "l4_router"
	RoleL3Adviser = "l3_adviser"

	ToolOpenURL       = "bu_open_url"
	ToolSnapshot      = "bu_snapshot"
	ToolConsoleErrors = "bu_console_errors"
	ToolScreenshot    = "bu_screenshot"
	ToolClick         = "bu_click"
	ToolType          = "bu_type"

	defaultTimeout = 20 * time.Second
)

var (
	ErrRoleDenied   = errors.New("bumcp: bot role denied for bu-mcp")
	ErrActionDenied = errors.New("bumcp: interactive action denied for read-only bot role")
	ErrOriginDenied = errors.New("bumcp: url origin denied by allowlist")
)

// DefaultAllowedOrigins 是未显式配置 AllowedOrigins 时使用的最小回环白名单。
func DefaultAllowedOrigins() []string {
	return []string{"http://127.0.0.1", "http://localhost"}
}

// ValidateBotRole 校验 Bot 角色是否有资格挂载并调用 bu-mcp。
func ValidateBotRole(role string) error {
	switch strings.TrimSpace(role) {
	case RoleVerifier, RoleObserver, RolePresales:
		return nil
	default:
		return fmt.Errorf("%w: role %q", ErrRoleDenied, role)
	}
}

// HTTPDoer 抽象 HTTP 状态检查，默认使用带重定向白名单复核的 http.Client。
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Config 配置 bu-mcp 服务实例。
type Config struct {
	AllowedOrigins []string
	BotRole        string
	Driver         Driver
	ScreenshotDir  string
	SessionName    string
	Timeout        time.Duration
	HTTPDoer       HTTPDoer
}

// ActionReceipt 是单次工具调用的结构化脱敏回执。
type ActionReceipt struct {
	Tool           string   `json:"tool"`
	Origin         string   `json:"origin"`
	Role           string   `json:"role"`
	OK             bool     `json:"ok"`
	ConsoleErrors  []string `json:"console_errors,omitempty"`
	ScreenshotPath string   `json:"screenshot_path,omitempty"`
	DurationMS     int64    `json:"duration_ms"`
	Error          string   `json:"error,omitempty"`
}

// Driver 抽象底层浏览器操作内核（默认 agent-browser 命令实现，测试可用 FakeDriver）。
type Driver interface {
	Open(ctx context.Context, rawURL string) (OpenResult, error)
	Snapshot(ctx context.Context) (string, error)
	HasSelector(ctx context.Context, selector string) (bool, error)
	ConsoleErrors(ctx context.Context) ([]string, error)
	Screenshot(ctx context.Context, path string) (string, error)
	Click(ctx context.Context, selector string) error
	Type(ctx context.Context, selector, text string) error
}

// OpenResult 是 Driver.Open 的基础结果。
type OpenResult struct {
	StatusCode int    `json:"status_code,omitempty"`
	FinalURL   string `json:"final_url,omitempty"`
	Title      string `json:"title,omitempty"`
}

type OpenURLInput struct {
	URL string `json:"url"`
}

type OpenURLOutput struct {
	URL        string        `json:"url"`
	StatusCode int           `json:"status_code,omitempty"`
	Snapshot   string        `json:"snapshot,omitempty"`
	Receipt    ActionReceipt `json:"receipt"`
}

type SnapshotInput struct{}

type SnapshotOutput struct {
	Snapshot string        `json:"snapshot"`
	Receipt  ActionReceipt `json:"receipt"`
}

type ConsoleErrorsInput struct{}

type ConsoleErrorsOutput struct {
	ConsoleErrors []string      `json:"console_errors"`
	Receipt       ActionReceipt `json:"receipt"`
}

type ScreenshotInput struct {
	Name string `json:"name,omitempty"`
}

type ScreenshotOutput struct {
	ScreenshotPath string        `json:"screenshot_path"`
	Receipt        ActionReceipt `json:"receipt"`
}

type ClickInput struct {
	Selector string `json:"selector"`
}

type TypeInput struct {
	Selector string `json:"selector"`
	Text     string `json:"text"`
}

type ActionOutput struct {
	OK      bool          `json:"ok"`
	Receipt ActionReceipt `json:"receipt"`
}

type originRule struct {
	scheme   string
	host     string
	port     string // 空表示不限定端口
	pathPref string // 非 "/" 时按路径段边界做前缀约束
	raw      string
}

// Server 是宿主侧 bu-mcp 封装服务。
type Server struct {
	role     string
	rules    []originRule
	rawRules []string
	driver   Driver
	timeout  time.Duration
	shotDir  string
	httpDoer HTTPDoer

	mu         sync.Mutex
	receipts   []ActionReceipt
	lastOrigin string
	seq        int
	mcp        *mcp.Server
}

// New 等价于 NewServer。
func New(cfg Config) (*Server, error) { return NewServer(cfg) }

// NewServer 校验角色与 Origin 白名单后构造 bu-mcp 服务；非法角色返回 ErrRoleDenied。
func NewServer(cfg Config) (*Server, error) {
	if err := ValidateBotRole(cfg.BotRole); err != nil {
		return nil, err
	}
	rawOrigins := cfg.AllowedOrigins
	if len(rawOrigins) == 0 {
		rawOrigins = DefaultAllowedOrigins()
	}
	rules := make([]originRule, 0, len(rawOrigins))
	cleanRaw := make([]string, 0, len(rawOrigins))
	for _, raw := range rawOrigins {
		rule, err := parseOriginRule(raw)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
		cleanRaw = append(cleanRaw, rule.raw)
	}
	shotDir := strings.TrimSpace(cfg.ScreenshotDir)
	if shotDir == "" {
		shotDir = filepath.Join(os.TempDir(), "teda-bu-mcp", strings.TrimSpace(cfg.BotRole))
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	driver := cfg.Driver
	if driver == nil {
		driver = NewCommandDriver(cfg.SessionName)
	}
	s := &Server{
		role:     strings.TrimSpace(cfg.BotRole),
		rules:    rules,
		rawRules: cleanRaw,
		driver:   driver,
		timeout:  timeout,
		shotDir:  shotDir,
	}
	if cfg.HTTPDoer != nil {
		s.httpDoer = cfg.HTTPDoer
	} else {
		s.httpDoer = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("bumcp: too many redirects")
				}
				if _, err := s.validateURLOrigin(req.URL.String()); err != nil {
					return err
				}
				return nil
			},
		}
	}
	s.mcp = s.buildMCPServer()
	return s, nil
}

// MCPServer 返回已注册 6 个受控 bu_* 工具的 MCP Server。
func (s *Server) MCPServer() *mcp.Server { return s.mcp }

// ServeStdio 通过 stdio 对外提供 bu-mcp 服务。
func (s *Server) ServeStdio(ctx context.Context) error {
	return s.mcp.Run(ctx, &mcp.StdioTransport{})
}

// Role 返回当前实例绑定的 Bot 角色。
func (s *Server) Role() string { return s.role }

// Receipts 返回已记录回执的深拷贝快照。
func (s *Server) Receipts() []ActionReceipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ActionReceipt, len(s.receipts))
	for i, r := range s.receipts {
		r.ConsoleErrors = append([]string(nil), r.ConsoleErrors...)
		out[i] = r
	}
	return out
}

func (s *Server) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.timeout)
}

func (s *Server) recordReceipt(r ActionReceipt) ActionReceipt {
	r.ConsoleErrors = append([]string(nil), r.ConsoleErrors...)
	s.mu.Lock()
	s.receipts = append(s.receipts, r)
	s.mu.Unlock()
	return r
}

func (s *Server) currentOrigin() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastOrigin
}

func (s *Server) setLastOrigin(origin string) {
	if origin == "" {
		return
	}
	s.mu.Lock()
	s.lastOrigin = origin
	s.mu.Unlock()
}

func (s *Server) nextSeq() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return s.seq
}

func (s *Server) checkCallRole() error {
	return ValidateBotRole(s.role)
}

// checkInteractiveRole 在每次调用时复核交互权限（verifier 独占 bu_click / bu_type）。
func (s *Server) checkInteractiveRole(tool string) error {
	if err := s.checkCallRole(); err != nil {
		return err
	}
	if s.role != RoleVerifier {
		return fmt.Errorf("%w: %w: tool %s is forbidden for role %q", ErrActionDenied, ErrRoleDenied, tool, s.role)
	}
	return nil
}

func (s *Server) validateURLOrigin(raw string) (string, error) {
	target, err := parseOriginRule(raw)
	if err != nil {
		return "", err
	}
	for _, rule := range s.rules {
		if target.scheme != rule.scheme || target.host != rule.host {
			continue
		}
		if rule.port != "" && target.effectivePort() != rule.port {
			continue
		}
		if rule.pathPref != "" {
			p := targetPathOnly(raw)
			if p != rule.pathPref && !strings.HasPrefix(p, strings.TrimRight(rule.pathPref, "/")+"/") {
				continue
			}
		}
		return target.originString(), nil
	}
	return "", fmt.Errorf("%w: origin %s is not allowlisted", ErrOriginDenied, target.originString())
}

func targetPathOnly(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return u.Path
}

func parseOriginRule(raw string) (originRule, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n\\") {
		return originRule{}, fmt.Errorf("%w: malformed url", ErrOriginDenied)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return originRule{}, fmt.Errorf("%w: %v", ErrOriginDenied, err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return originRule{}, fmt.Errorf("%w: scheme %q is forbidden", ErrOriginDenied, u.Scheme)
	}
	if u.User != nil {
		return originRule{}, fmt.Errorf("%w: userinfo credentials in URL are forbidden", ErrOriginDenied)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return originRule{}, fmt.Errorf("%w: empty host", ErrOriginDenied)
	}
	port := u.Port()
	if strings.HasSuffix(u.Host, ":") && port == "" {
		return originRule{}, fmt.Errorf("%w: invalid empty port", ErrOriginDenied)
	}
	if port != "" {
		n, pErr := strconv.Atoi(port)
		if pErr != nil || n < 1 || n > 65535 {
			return originRule{}, fmt.Errorf("%w: invalid port %q", ErrOriginDenied, port)
		}
	}
	if ip := net.ParseIP(host); ip != nil {
		if blockedIP(ip) {
			return originRule{}, fmt.Errorf("%w: metadata or link-local ip %s is forbidden", ErrOriginDenied, host)
		}
	}
	return originRule{
		scheme:   u.Scheme,
		host:     host,
		port:     port,
		pathPref: u.Path,
		raw:      u.Scheme + "://" + u.Host,
	}, nil
}

func (r originRule) effectivePort() string {
	if r.port != "" {
		return r.port
	}
	if r.scheme == "https" {
		return "443"
	}
	return "80"
}

func (r originRule) originString() string {
	host := r.host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if r.port != "" {
		return r.scheme + "://" + host + ":" + r.port
	}
	return r.scheme + "://" + host
}

func blockedIP(ip net.IP) bool {
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return true
	}
	// 常见云元数据地址（AWS/Azure/GCP/阿里云等）与 IPv6 元数据地址。
	if ip.Equal(net.ParseIP("100.100.100.200")) || ip.Equal(net.ParseIP("fd00:ec2::254")) {
		return true
	}
	return false
}

var userinfoRe = regexp.MustCompile(`(https?://)[^\s/@]+@`)

func redactText(s string) string {
	return userinfoRe.ReplaceAllString(s, "${1}[REDACTED]@")
}

func (s *Server) safeScreenshotPath(name string) (string, error) {
	if err := os.MkdirAll(s.shotDir, 0o700); err != nil {
		return "", fmt.Errorf("bumcp: create screenshot dir failed: %w", err)
	}
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = fmt.Sprintf("bu-%d.png", s.nextSeq())
	}
	if !strings.HasSuffix(strings.ToLower(base), ".png") {
		base += ".png"
	}
	return filepath.Join(s.shotDir, base), nil
}

// OpenURL 打开白名单内 URL（只读角色同样允许）。
func (s *Server) OpenURL(ctx context.Context, in OpenURLInput) (OpenURLOutput, error) {
	start := time.Now()
	origin := ""
	if err := s.checkCallRole(); err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolOpenURL, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return OpenURLOutput{}, err
	}
	var err error
	origin, err = s.validateURLOrigin(in.URL)
	if err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolOpenURL, Origin: origin, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return OpenURLOutput{}, err
	}
	s.setLastOrigin(origin)

	opCtx, cancel := s.withTimeout(ctx)
	defer cancel()
	res, err := s.driver.Open(opCtx, in.URL)
	if err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolOpenURL, Origin: origin, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return OpenURLOutput{}, err
	}
	snap, snapErr := s.driver.Snapshot(opCtx)
	if snapErr != nil {
		snap = ""
	}
	rec := s.recordReceipt(ActionReceipt{
		Tool:          ToolOpenURL,
		Origin:        origin,
		Role:          s.role,
		OK:            true,
		ConsoleErrors: s.bestEffortConsoleErrors(opCtx),
		DurationMS:    time.Since(start).Milliseconds(),
	})
	return OpenURLOutput{URL: in.URL, StatusCode: res.StatusCode, Snapshot: snap, Receipt: rec}, nil
}

// Snapshot 读取当前页面可访问性树与文本快照。
func (s *Server) Snapshot(ctx context.Context, _ SnapshotInput) (SnapshotOutput, error) {
	start := time.Now()
	if err := s.checkCallRole(); err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolSnapshot, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return SnapshotOutput{}, err
	}
	origin := s.currentOrigin()
	opCtx, cancel := s.withTimeout(ctx)
	defer cancel()
	snap, err := s.driver.Snapshot(opCtx)
	if err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolSnapshot, Origin: origin, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return SnapshotOutput{}, err
	}
	rec := s.recordReceipt(ActionReceipt{
		Tool:          ToolSnapshot,
		Origin:        origin,
		Role:          s.role,
		OK:            true,
		ConsoleErrors: s.bestEffortConsoleErrors(opCtx),
		DurationMS:    time.Since(start).Milliseconds(),
	})
	return SnapshotOutput{Snapshot: snap, Receipt: rec}, nil
}

// ConsoleErrors 读取当前页面错误与 console.error 输出。
func (s *Server) ConsoleErrors(ctx context.Context, _ ConsoleErrorsInput) (ConsoleErrorsOutput, error) {
	start := time.Now()
	if err := s.checkCallRole(); err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolConsoleErrors, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return ConsoleErrorsOutput{}, err
	}
	origin := s.currentOrigin()
	opCtx, cancel := s.withTimeout(ctx)
	defer cancel()
	errs, err := s.driver.ConsoleErrors(opCtx)
	if err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolConsoleErrors, Origin: origin, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return ConsoleErrorsOutput{}, err
	}
	cleaned := make([]string, 0, len(errs))
	for _, e := range errs {
		if t := strings.TrimSpace(e); t != "" {
			cleaned = append(cleaned, redactText(t))
		}
	}
	rec := s.recordReceipt(ActionReceipt{
		Tool:          ToolConsoleErrors,
		Origin:        origin,
		Role:          s.role,
		OK:            len(cleaned) == 0,
		ConsoleErrors: cleaned,
		DurationMS:    time.Since(start).Milliseconds(),
	})
	return ConsoleErrorsOutput{ConsoleErrors: cleaned, Receipt: rec}, nil
}

// Screenshot 将截图保存到宿主受控目录内（拒绝越界路径穿越）。
func (s *Server) Screenshot(ctx context.Context, in ScreenshotInput) (ScreenshotOutput, error) {
	start := time.Now()
	if err := s.checkCallRole(); err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolScreenshot, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return ScreenshotOutput{}, err
	}
	path, err := s.safeScreenshotPath(in.Name)
	if err != nil {
		return ScreenshotOutput{}, err
	}
	origin := s.currentOrigin()
	opCtx, cancel := s.withTimeout(ctx)
	defer cancel()
	shotPath, err := s.driver.Screenshot(opCtx, path)
	if err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolScreenshot, Origin: origin, Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return ScreenshotOutput{}, err
	}
	if shotPath == "" {
		shotPath = path
	}
	rec := s.recordReceipt(ActionReceipt{
		Tool:           ToolScreenshot,
		Origin:         origin,
		Role:           s.role,
		OK:             true,
		ConsoleErrors:  s.bestEffortConsoleErrors(opCtx),
		ScreenshotPath: shotPath,
		DurationMS:     time.Since(start).Milliseconds(),
	})
	return ScreenshotOutput{ScreenshotPath: shotPath, Receipt: rec}, nil
}

// Click 执行受控点击，仅 verifier 可用；observer/presales 返回 ErrActionDenied/ErrRoleDenied 且不触发 Driver。
func (s *Server) Click(ctx context.Context, in ClickInput) (ActionOutput, error) {
	start := time.Now()
	if err := s.checkInteractiveRole(ToolClick); err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolClick, Origin: s.currentOrigin(), Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return ActionOutput{}, err
	}
	sel := strings.TrimSpace(in.Selector)
	if sel == "" || len(sel) > 512 || strings.ContainsRune(sel, '\x00') {
		return ActionOutput{}, errors.New("bumcp: invalid selector")
	}
	opCtx, cancel := s.withTimeout(ctx)
	defer cancel()
	err := s.driver.Click(opCtx, sel)
	rec := s.finishActionReceipt(ToolClick, opCtx, start, err)
	if err != nil {
		return ActionOutput{}, err
	}
	return ActionOutput{OK: true, Receipt: rec}, nil
}

// Type 执行受控文本输入，仅 verifier 可用。
func (s *Server) Type(ctx context.Context, in TypeInput) (ActionOutput, error) {
	start := time.Now()
	if err := s.checkInteractiveRole(ToolType); err != nil {
		s.recordReceipt(ActionReceipt{Tool: ToolType, Origin: s.currentOrigin(), Role: s.role, OK: false, DurationMS: time.Since(start).Milliseconds(), Error: err.Error()})
		return ActionOutput{}, err
	}
	sel := strings.TrimSpace(in.Selector)
	if sel == "" || len(sel) > 512 || strings.ContainsRune(sel, '\x00') || len(in.Text) > 8192 {
		return ActionOutput{}, errors.New("bumcp: invalid type input")
	}
	opCtx, cancel := s.withTimeout(ctx)
	defer cancel()
	err := s.driver.Type(opCtx, sel, in.Text)
	rec := s.finishActionReceipt(ToolType, opCtx, start, err)
	if err != nil {
		return ActionOutput{}, err
	}
	return ActionOutput{OK: true, Receipt: rec}, nil
}

func (s *Server) finishActionReceipt(tool string, ctx context.Context, start time.Time, actionErr error) ActionReceipt {
	rec := ActionReceipt{
		Tool:          tool,
		Origin:        s.currentOrigin(),
		Role:          s.role,
		OK:            actionErr == nil,
		ConsoleErrors: s.bestEffortConsoleErrors(ctx),
		DurationMS:    time.Since(start).Milliseconds(),
	}
	if actionErr != nil {
		rec.Error = redactText(actionErr.Error())
	}
	return s.recordReceipt(rec)
}

func (s *Server) bestEffortConsoleErrors(ctx context.Context) []string {
	errs, err := s.driver.ConsoleErrors(ctx)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		if t := strings.TrimSpace(e); t != "" {
			out = append(out, redactText(t))
		}
	}
	return out
}

func mcpToolError(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: redactText(err.Error())}},
	}
}

func (s *Server) buildMCPServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "bu-mcp", Version: "0.1.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolOpenURL, Description: "打开 Origin 白名单内的网页（只读检查工具）"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in OpenURLInput) (*mcp.CallToolResult, OpenURLOutput, error) {
			out, err := s.OpenURL(ctx, in)
			if err != nil {
				return mcpToolError(err), OpenURLOutput{}, nil
			}
			return nil, out, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolSnapshot, Description: "读取当前页面可访问性快照（只读检查工具）"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in SnapshotInput) (*mcp.CallToolResult, SnapshotOutput, error) {
			out, err := s.Snapshot(ctx, in)
			if err != nil {
				return mcpToolError(err), SnapshotOutput{}, nil
			}
			return nil, out, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolConsoleErrors, Description: "读取页面错误与 console 错误（只读检查工具）"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in ConsoleErrorsInput) (*mcp.CallToolResult, ConsoleErrorsOutput, error) {
			out, err := s.ConsoleErrors(ctx, in)
			if err != nil {
				return mcpToolError(err), ConsoleErrorsOutput{}, nil
			}
			return nil, out, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolScreenshot, Description: "截取当前页面并保存至宿主受控目录（只读检查工具）"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in ScreenshotInput) (*mcp.CallToolResult, ScreenshotOutput, error) {
			out, err := s.Screenshot(ctx, in)
			if err != nil {
				return mcpToolError(err), ScreenshotOutput{}, nil
			}
			return nil, out, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolClick, Description: "点击指定选择器（仅 verifier 角色可用）"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in ClickInput) (*mcp.CallToolResult, ActionOutput, error) {
			out, err := s.Click(ctx, in)
			if err != nil {
				return mcpToolError(err), ActionOutput{}, nil
			}
			return nil, out, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolType, Description: "向指定输入框输入文本（仅 verifier 角色可用）"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in TypeInput) (*mcp.CallToolResult, ActionOutput, error) {
			out, err := s.Type(ctx, in)
			if err != nil {
				return mcpToolError(err), ActionOutput{}, nil
			}
			return nil, out, nil
		})
	return srv
}

// SmokeGateOptions 描述两步极简冒烟验收输入。
type SmokeGateOptions struct {
	URL               string   `json:"url"`
	ExpectedStatus    int      `json:"expected_status,omitempty"`
	RequiredSelectors []string `json:"required_selectors,omitempty"`
	RequiredTexts     []string `json:"required_texts,omitempty"`
	ScreenshotName    string   `json:"screenshot_name,omitempty"`
}

// SmokeStepCheck 是 Step 1 的单项确定性断言结果。
type SmokeStepCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// SmokeGateResult 是 RunLeanSmokeGate 的结构化结果；Step 1 失败时 Step2Receipt 必为 nil。
type SmokeGateResult struct {
	Origin         string           `json:"origin"`
	Passed         bool             `json:"passed"`
	FailedStep     int              `json:"failed_step,omitempty"`
	FailReason     string           `json:"fail_reason,omitempty"`
	Step1Checks    []SmokeStepCheck `json:"step1_checks"`
	Step2Receipt   *ActionReceipt   `json:"step2_receipt,omitempty"`
	ScreenshotPath string           `json:"screenshot_path,omitempty"`
}

// RunLeanSmokeGate 是包级便捷封装，等价于 srv.RunLeanSmokeGate(ctx, opts)。
func RunLeanSmokeGate(ctx context.Context, srv *Server, opts SmokeGateOptions) (SmokeGateResult, error) {
	if srv == nil {
		return SmokeGateResult{}, errors.New("bumcp: nil server for lean smoke gate")
	}
	return srv.RunLeanSmokeGate(ctx, opts)
}

// RunLeanSmokeGate 执行零 Token 两步极简冒烟门控：
// Step 1 一次性顺序执行 HTTP 状态码、Driver.Open、零 console 错误、必需选择器与文本断言，任一失败立即短路；
// 仅当 Step 1 全部通过时才进入 Step 2 截取最终视觉回执。无多模型投票、无重复循环与重复加载。
func (s *Server) RunLeanSmokeGate(ctx context.Context, opts SmokeGateOptions) (SmokeGateResult, error) {
	if err := s.checkCallRole(); err != nil {
		return SmokeGateResult{}, err
	}
	res := SmokeGateResult{Step1Checks: []SmokeStepCheck{}}
	origin, err := s.validateURLOrigin(opts.URL)
	if err != nil {
		res.FailedStep = 1
		res.FailReason = err.Error()
		return res, err
	}
	res.Origin = origin
	s.setLastOrigin(origin)

	expected := opts.ExpectedStatus
	if expected == 0 {
		expected = http.StatusOK
	}
	failStep1 := func(name, detail string, err error) (SmokeGateResult, error) {
		res.Passed = false
		res.FailedStep = 1
		res.FailReason = detail
		res.Step1Checks = append(res.Step1Checks, SmokeStepCheck{Name: name, OK: false, Detail: detail})
		return res, err
	}

	// 1. HTTP 状态断言（0 Token、0 浏览器动作）。
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opts.URL, nil)
	if err != nil {
		return failStep1("http_status", err.Error(), nil)
	}
	resp, err := s.httpDoer.Do(req)
	if err != nil {
		return failStep1("http_status", err.Error(), nil)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != expected {
		return failStep1("http_status", fmt.Sprintf("status=%d want=%d", resp.StatusCode, expected), nil)
	}
	res.Step1Checks = append(res.Step1Checks, SmokeStepCheck{Name: "http_status", OK: true, Detail: fmt.Sprintf("%d", resp.StatusCode)})

	// 2. 浏览器打开入口一次（后续选择器/文本均基于当前页检查，不重复打开 URL）。
	opCtx, cancel := s.withTimeout(ctx)
	defer cancel()
	if _, err := s.driver.Open(opCtx, opts.URL); err != nil {
		return failStep1("open_url", err.Error(), nil)
	}
	res.Step1Checks = append(res.Step1Checks, SmokeStepCheck{Name: "open_url", OK: true})

	// 3. 零 console / 页面错误断言，失败立即失败退出，绝不进入 Step 2。
	consoleErrs, err := s.driver.ConsoleErrors(opCtx)
	if err != nil {
		return failStep1("console_errors", err.Error(), nil)
	}
	var nonEmpty []string
	for _, e := range consoleErrs {
		if t := strings.TrimSpace(e); t != "" {
			nonEmpty = append(nonEmpty, redactText(t))
		}
	}
	if len(nonEmpty) > 0 {
		msg := fmt.Sprintf("console errors (%d): %s", len(nonEmpty), strings.Join(nonEmpty, "; "))
		res.Step1Checks = append(res.Step1Checks, SmokeStepCheck{Name: "console_errors", OK: false, Detail: msg})
		res.Passed = false
		res.FailedStep = 1
		res.FailReason = msg
		return res, nil
	}
	res.Step1Checks = append(res.Step1Checks, SmokeStepCheck{Name: "console_errors", OK: true})

	// 4. 必需选择器断言。
	for _, sel := range opts.RequiredSelectors {
		sel = strings.TrimSpace(sel)
		if sel == "" {
			return failStep1("selector", "empty required selector", nil)
		}
		found, err := s.driver.HasSelector(opCtx, sel)
		if err != nil || !found {
			detail := fmt.Sprintf("selector not found: %s", sel)
			if err != nil {
				detail += " (" + err.Error() + ")"
			}
			return failStep1("selector", detail, nil)
		}
		res.Step1Checks = append(res.Step1Checks, SmokeStepCheck{Name: "selector:" + sel, OK: true})
	}

	// 5. 必需文本断言（仅在配置了文本要求时读取一次快照）。
	if len(opts.RequiredTexts) > 0 {
		snap, err := s.driver.Snapshot(opCtx)
		if err != nil {
			return failStep1("required_text", err.Error(), nil)
		}
		for _, want := range opts.RequiredTexts {
			if !strings.Contains(snap, want) {
				return failStep1("required_text", fmt.Sprintf("required text missing: %q", want), nil)
			}
			res.Step1Checks = append(res.Step1Checks, SmokeStepCheck{Name: "text:" + want, OK: true})
		}
	}

	// Step 2：仅在 Step 1 全绿后采集最终视觉回执。
	step2Start := time.Now()
	shotPath, err := s.safeScreenshotPath(opts.ScreenshotName)
	if err != nil {
		res.FailedStep = 2
		res.FailReason = err.Error()
		return res, nil
	}
	savedPath, shotErr := s.driver.Screenshot(opCtx, shotPath)
	if savedPath == "" {
		savedPath = shotPath
	}
	rec := ActionReceipt{
		Tool:           "bu_smoke_gate_step2",
		Origin:         origin,
		Role:           s.role,
		OK:             shotErr == nil,
		ScreenshotPath: savedPath,
		DurationMS:     time.Since(step2Start).Milliseconds(),
	}
	if shotErr != nil {
		rec.Error = redactText(shotErr.Error())
	}
	receipt := s.recordReceipt(rec)
	if shotErr != nil {
		res.FailedStep = 2
		res.FailReason = shotErr.Error()
		res.Step2Receipt = &receipt
		return res, nil
	}
	res.Passed = true
	res.FailedStep = 0
	res.Step2Receipt = &receipt
	res.ScreenshotPath = savedPath
	return res, nil
}

// CommandDriver 是默认浏览器驱动实现，通过宿主 agent-browser CLI（Playwright 内核）执行。
type CommandDriver struct {
	Binary      string
	SessionName string
}

// NewCommandDriver 构造绑定独立会话名的 agent-browser 驱动。
func NewCommandDriver(sessionName string) *CommandDriver {
	if strings.TrimSpace(sessionName) == "" {
		sessionName = "teda-bu-mcp"
	}
	return &CommandDriver{Binary: "agent-browser", SessionName: sessionName}
}

func (d *CommandDriver) run(ctx context.Context, args ...string) (string, error) {
	bin := d.Binary
	if bin == "" {
		bin = "agent-browser"
	}
	full := append([]string{"--session", d.SessionName}, args...)
	cmd := exec.CommandContext(ctx, bin, full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("agent-browser %s failed: %s", args[0], redactText(msg))
		}
		return "", fmt.Errorf("agent-browser %s failed: %w", args[0], err)
	}
	return stdout.String(), nil
}

func (d *CommandDriver) Open(ctx context.Context, rawURL string) (OpenResult, error) {
	out, err := d.run(ctx, "open", rawURL)
	if err != nil {
		return OpenResult{}, err
	}
	res := OpenResult{FinalURL: rawURL}
	trimmed := strings.TrimSpace(out)
	if strings.HasPrefix(trimmed, "{") {
		var parsed map[string]any
		if json.Unmarshal([]byte(trimmed), &parsed) == nil {
			if data, ok := parsed["data"].(map[string]any); ok {
				if u, ok := data["url"].(string); ok && u != "" {
					res.FinalURL = u
				}
				if title, ok := data["title"].(string); ok {
					res.Title = title
				}
			}
		}
	}
	return res, nil
}

func (d *CommandDriver) Snapshot(ctx context.Context) (string, error) {
	return d.run(ctx, "snapshot")
}

func (d *CommandDriver) HasSelector(ctx context.Context, selector string) (bool, error) {
	out, err := d.run(ctx, "get", "count", selector)
	if err != nil {
		return false, err
	}
	n, ok := parseCountOutput(out)
	if !ok {
		return false, nil
	}
	return n > 0, nil
}

func parseCountOutput(out string) (int, bool) {
	trimmed := strings.TrimSpace(out)
	if strings.HasPrefix(trimmed, "{") {
		var raw any
		if json.Unmarshal([]byte(trimmed), &raw) == nil {
			stack := []any{raw}
			for len(stack) > 0 {
				v := stack[0]
				stack = stack[1:]
				switch x := v.(type) {
				case map[string]any:
					if c, ok := x["count"]; ok {
						if n, ok := c.(float64); ok {
							return int(n), true
						}
					}
					for _, sub := range x {
						stack = append(stack, sub)
					}
				case []any:
					stack = append(stack, x...)
				}
			}
		}
	}
	fields := strings.Fields(trimmed)
	if len(fields) > 0 {
		if n, err := strconv.Atoi(fields[0]); err == nil {
			return n, true
		}
	}
	return 0, false
}

func (d *CommandDriver) ConsoleErrors(ctx context.Context) ([]string, error) {
	pageErrs, err := d.run(ctx, "errors", "--json")
	if err != nil {
		return nil, err
	}
	consoleOut, err := d.run(ctx, "console", "--json")
	if err != nil {
		return nil, err
	}
	out := extractJSONErrors(pageErrs, true)
	for _, e := range extractJSONErrors(consoleOut, false) {
		out = append(out, e)
	}
	return out, nil
}

func extractJSONErrors(out string, allEntries bool) []string {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil
	}
	var decoded any
	if json.Unmarshal([]byte(trimmed), &decoded) != nil {
		if strings.EqualFold(trimmed, "no errors") || strings.HasPrefix(strings.ToLower(trimmed), "no ") {
			return nil
		}
		var lines []string
		for _, line := range strings.Split(trimmed, "\n") {
			if l := strings.TrimSpace(line); l != "" {
				lines = append(lines, l)
			}
		}
		return lines
	}
	var result []string
	var walk func(v any, keep bool)
	walk = func(v any, keep bool) {
		switch x := v.(type) {
		case map[string]any:
			if rawSuccess, exists := x["success"]; exists {
				if b, isBool := rawSuccess.(bool); isBool && !b {
					return
				}
			}
			k := keep
			if level, ok := x["type"].(string); ok {
				k = strings.EqualFold(level, "error")
			}
			if level, ok := x["level"].(string); ok {
				k = strings.EqualFold(level, "error")
			}
			if k {
				for _, key := range []string{"message", "text", "error", "description"} {
					if s, ok := x[key].(string); ok && strings.TrimSpace(s) != "" {
						result = append(result, s)
						return
					}
				}
			}
			for _, sub := range x {
				walk(sub, keep)
			}
		case []any:
			for _, sub := range x {
				walk(sub, keep)
			}
		case string:
			if keep && strings.TrimSpace(x) != "" {
				result = append(result, x)
			}
		}
	}
	walk(decoded, allEntries)
	return result
}

func (d *CommandDriver) Screenshot(ctx context.Context, path string) (string, error) {
	_, err := d.run(ctx, "screenshot", path)
	if err != nil {
		return "", err
	}
	return path, nil
}

func (d *CommandDriver) Click(ctx context.Context, selector string) error {
	_, err := d.run(ctx, "click", selector)
	return err
}

func (d *CommandDriver) Type(ctx context.Context, selector, text string) error {
	_, err := d.run(ctx, "type", selector, text)
	return err
}

// FakeDriver 是零外部依赖的确定性内存 Driver，记录有序调用序列供测试断言步数与短路行为。
type FakeDriver struct {
	mu sync.Mutex

	OpenRes     OpenResult
	OpenErr     error
	SnapText    string
	SnapErr     error
	Selectors   map[string]bool
	SelectErr   error
	ConsoleList []string
	ConsoleErr  error
	ShotPath    string
	ShotErr     error
	ClickErr    error
	TypeErr     error

	calls []string
}

func (f *FakeDriver) appendCall(name string) {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	f.mu.Unlock()
}

// CallLog 返回按顺序记录的驱动方法名列表。
func (f *FakeDriver) CallLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *FakeDriver) Open(_ context.Context, rawURL string) (OpenResult, error) {
	f.appendCall("open")
	f.mu.Lock()
	defer f.mu.Unlock()
	res := f.OpenRes
	if res.FinalURL == "" {
		res.FinalURL = rawURL
	}
	return res, f.OpenErr
}

func (f *FakeDriver) Snapshot(_ context.Context) (string, error) {
	f.appendCall("snapshot")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.SnapText, f.SnapErr
}

func (f *FakeDriver) HasSelector(_ context.Context, selector string) (bool, error) {
	f.appendCall("has_selector:" + selector)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Selectors == nil {
		return true, f.SelectErr
	}
	return f.Selectors[selector], f.SelectErr
}

func (f *FakeDriver) ConsoleErrors(_ context.Context) ([]string, error) {
	f.appendCall("console_errors")
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ConsoleList...), f.ConsoleErr
}

func (f *FakeDriver) Screenshot(_ context.Context, path string) (string, error) {
	f.appendCall("screenshot")
	f.mu.Lock()
	shotErr, shotOverride := f.ShotErr, f.ShotPath
	f.mu.Unlock()
	if shotErr != nil {
		return "", shotErr
	}
	p := shotOverride
	if p == "" {
		p = path
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	_ = os.WriteFile(p, []byte("fake-png"), 0o600)
	return p, nil
}

func (f *FakeDriver) Click(_ context.Context, selector string) error {
	f.appendCall("click:" + selector)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ClickErr
}

func (f *FakeDriver) Type(_ context.Context, selector, _ string) error {
	f.appendCall("type:" + selector)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.TypeErr
}
