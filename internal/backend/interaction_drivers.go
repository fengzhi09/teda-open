package backend

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/interaction/browser"
	"teda/internal/interaction/desktop"
	"teda/internal/uiprotocol"
)

const (
	defaultBuiltinProbeTimeout = 5 * time.Second
	defaultBrowserLookupWait   = 2 * time.Second
	interactionSingleFileMsg   = "诊断单文件只读模式不启用受控动作驱动，仅支持只读诊断与查看。"
)

var (
	localX11DisplayPattern = regexp.MustCompile(`^:[0-9]+(\.[0-9]+)?$`)

	disallowedBrowserCIDRs = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
)

// BuiltinInteractionDriversConfig 控制内置真实 BU/CU 驱动的受信按需装配策略。
// HTTP 请求、普通工具调用与页面内容均无法修改其中任何字段。
type BuiltinInteractionDriversConfig struct {
	// Enabled 为 true 时按需探测并登记满足平台、依赖与主机信任边界的内置 BU/CU 驱动。
	Enabled bool
	// ListenAddress 为当前 TEDA 后台监听地址（如 "127.0.0.1:43210"），
	// 用于核验回环主机可信边界，并永久禁止浏览器驱动访问当前 TEDA 后台。
	ListenAddress string
	// UntrustedHost 显式标记当前运行主机不可信；为 true 时绝不启动任何内置驱动。
	UntrustedHost bool
	// DisableBrowser 与 DisableDesktop 可分别按需禁用单类内置驱动，不影响另一类与基础能力。
	DisableBrowser bool
	DisableDesktop bool
	// Browser 为可选受控浏览器驱动的受信装配覆盖参数。
	Browser *BuiltinBrowserDriverConfig
	// Desktop 为可选受控桌面驱动的受信装配覆盖参数。
	Desktop *BuiltinDesktopDriverConfig
}

// BuiltinBrowserDriverConfig 配置内置 Playwright 浏览器驱动的安全边界与探测参数。
type BuiltinBrowserDriverConfig struct {
	DriverID               string
	PythonPath             string
	WorkDir                string
	PlaywrightBrowsersPath string
	// AllowLoopbackOrigins 仅用于明确受信的合成回环测试页白名单；
	// 默认为空时严禁访问任何回环地址、私有网络地址与当前 TEDA 后台。
	// 即使非空，当前 TEDA 后台监听地址仍无条件禁止。
	AllowLoopbackOrigins []string
	// LoopbackOnly 为 true 时仅允许访问 AllowLoopbackOrigins 中的回环合成页。
	LoopbackOnly bool
	// StartTimeout、DefaultActionTimeout 与 StopTimeout 透传给 browser.Config。
	StartTimeout         time.Duration
	DefaultActionTimeout time.Duration
	StopTimeout          time.Duration
	// ProbeFn 可选覆写环境探测逻辑（默认为 browser.Probe），供确定性测试使用。
	ProbeFn func(ctx context.Context, cfg browser.Config) browser.Availability
	// LookupIP 可选覆写 DNS 解析逻辑（默认为 net.DefaultResolver.LookupIPAddr），
	// 用于核验目标域名不解析至本机回环、私有网络或链路本地地址。
	LookupIP func(ctx context.Context, host string) ([]net.IPAddr, error)
}

// BuiltinDesktopDriverConfig 配置内置 Linux X11/AT-SPI 桌面驱动的受信会话与依赖参数。
type BuiltinDesktopDriverConfig struct {
	DriverID         string
	PythonExecutable string
	CommandTimeout   time.Duration
	// Session 可选显式指定受控显示会话；为空时仅从当前进程环境读取非 Wayland 的本机 X11 + DBus/AT-SPI 会话，
	// 启动阶段绝不连 X11、读屏或接触任何用户窗口。
	Session *desktop.SessionConfig
	// Backend 可选注入受控桌面后端（仅用于测试合成后端，生产留空使用平台受限 X11/AT-SPI 子进程）。
	Backend desktop.Backend
	// PlatformSupportedFn 与 EnvLookup 可选用于确定性平台与环境缺口测试。
	PlatformSupportedFn func() desktop.PlatformInfo
	EnvLookup           func(string) string
}

// DesktopWindowContextID 为单个目标与规范化原生窗口 ID 生成唯一的精确上下文标识。
// 前端与工具提案对桌面驱动操作时必须显式提供该上下文，拒绝模糊标题或空上下文。
func DesktopWindowContextID(goalID, windowID string) (string, error) {
	gid := strings.TrimSpace(goalID)
	if gid == "" {
		return "", fmt.Errorf("%w: goal_id 不能为空", interaction.ErrInvalidInput)
	}
	normWID, err := desktop.NormalizeWindowID(windowID)
	if err != nil {
		return "", err
	}
	return "win:" + gid + ":" + normWID, nil
}

// SetInteractionSelfAddress 在监听端口确定后登记当前 TEDA 后台地址，
// 用于永久禁止浏览器驱动的 origin、导航、重定向或子请求触及当前后台。
func (s *Service) SetInteractionSelfAddress(addr string) {
	h := s.driverHost()
	if h == nil {
		return
	}
	h.setSelfAddress(addr)
}

// interactionDriverHost 管理内置 BU/CU 驱动的按需装配、安全边界、桌面窗口绑定表与退出释放。
type interactionDriverHost struct {
	svc *Service
	cfg *BuiltinInteractionDriversConfig

	provisionMu sync.Mutex

	mu                   sync.Mutex
	closed               bool
	selfAddr             string
	selfPort             string
	provisioned          bool
	hostUntrustedReason  string
	browserGuard         *browserOriginGuard
	browserDriver        *guardedBrowserDriver
	browserGap           string
	desktopDriver        *desktop.Driver
	desktopGap           string
	builtinDrivers       []interaction.Driver
	registeredEng        *interaction.Engine
	managedClosers       []io.Closer
	desktopGrantBindings map[string][]desktopGrantBindingRef
	desktopCleanedGoals  map[string]bool
}

type desktopGrantBindingRef struct {
	GoalID       string
	GoalRevision string
	ContextID    string
	WindowID     string
	AppID        string
	ProcessID    int
	Scopes       []interaction.Scope
	ExpiresAt    time.Time
}

func (h *interactionDriverHost) now() time.Time {
	if h != nil && h.svc != nil && h.svc.cfg.Interaction != nil && h.svc.cfg.Interaction.Now != nil {
		return h.svc.cfg.Interaction.Now().UTC()
	}
	return time.Now().UTC()
}

func newInteractionDriverHost(s *Service) *interactionDriverHost {
	var builtin *BuiltinInteractionDriversConfig
	var listenAddr string
	if s.cfg.Interaction != nil && s.cfg.Interaction.BuiltinDrivers != nil {
		builtin = s.cfg.Interaction.BuiltinDrivers
		listenAddr = strings.TrimSpace(builtin.ListenAddress)
	}
	h := &interactionDriverHost{
		svc:                  s,
		cfg:                  builtin,
		desktopGrantBindings: map[string][]desktopGrantBindingRef{},
		desktopCleanedGoals:  map[string]bool{},
	}
	if listenAddr != "" {
		h.setSelfAddress(listenAddr)
	}
	return h
}

func (s *Service) driverHost() *interactionDriverHost {
	if s.interactionCmds == nil {
		return nil
	}
	return s.interactionCmds.drivers
}

func (s *Service) isInteractionReadOnly() (bool, string) {
	wsIdentity := s.workspaceIdentity()
	if wsIdentity.ReadOnly {
		return true, wsIdentity.Reason
	}
	if len(s.cfg.AllowFiles) > 0 {
		return true, interactionSingleFileMsg
	}
	return false, ""
}

func (s *Service) guardInteractionWritable() *uiprotocol.Problem {
	if ro, reason := s.isInteractionReadOnly(); ro {
		return problem(uiprotocol.CodeInvalidState, reason, false)
	}
	return nil
}

func (s *Service) shouldOpenInteractionEngineOnStart(explicitDrivers []interaction.Driver) bool {
	if ro, _ := s.isInteractionReadOnly(); ro {
		return false
	}
	if len(explicitDrivers) > 0 {
		return true
	}
	if s.cfg.Interaction != nil && s.cfg.Interaction.BuiltinDrivers == nil {
		return true
	}
	// 仅启用按需内置驱动时，启动阶段保持零探测、零落盘；
	// 仅当持久化 interaction.db 已存在时打开引擎，及时将上次崩溃遗留的在途回执收敛为未知终态。
	if s.cfg.Interaction != nil && s.cfg.Interaction.BuiltinDrivers != nil && s.cfg.Interaction.BuiltinDrivers.Enabled {
		if st, err := os.Stat(filepath.Join(s.interactionRootDir(), "interaction.db")); err == nil && st.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func (h *interactionDriverHost) setSelfAddress(addr string) {
	trimmed := strings.TrimSpace(addr)
	port := extractAddressPort(trimmed)
	h.mu.Lock()
	h.selfAddr = trimmed
	h.selfPort = port
	h.mu.Unlock()
}

func (h *interactionDriverHost) currentSelfPort() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.selfPort
}

func (h *interactionDriverHost) currentSelfAddr() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.selfAddr
}

func (h *interactionDriverHost) builtinEnabled() bool {
	return h != nil && h.cfg != nil && h.cfg.Enabled
}

// evaluateHostTrust 检查当前后台实例是否满足启用内置本机 BU/CU 驱动的信任边界。
func (h *interactionDriverHost) evaluateHostTrust() (bool, string) {
	if !h.builtinEnabled() {
		return false, ""
	}
	if ro, reason := h.svc.isInteractionReadOnly(); ro {
		return false, reason
	}
	if h.cfg.UntrustedHost {
		return false, "当前主机未通过可信校验，未启用本机受控动作驱动。"
	}
	if addr := h.currentSelfAddr(); addr != "" && !loopbackHost(addr) {
		return false, "当前后台监听地址非本机回环，未启用本机受控动作驱动。"
	}
	// 非共享受信配置模式（无 Tasks）下，拦截文件系统根目录、用户主目录及系统目录等过宽工作区。
	if h.svc.cfg.Tasks == nil && isOverbroadLocalWorkRoot(h.svc.cfg.Workspace) {
		return false, "当前工作区范围过宽，未启用本机受控动作驱动。"
	}
	return true, ""
}

// ensureBuiltinDriversProvisioned 在首次查询能力或使用引擎时按需检查依赖与平台，
// 登记真正可用的 BU/CU 驱动；不会在 backend.New 启动时阻塞，也绝不打开浏览器或接触用户窗口。
func (s *Service) ensureBuiltinDriversProvisioned(ctx context.Context) {
	h := s.driverHost()
	if h == nil || !h.builtinEnabled() {
		return
	}
	h.provisionMu.Lock()
	defer h.provisionMu.Unlock()

	h.mu.Lock()
	if h.closed || h.provisioned {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()

	trusted, untrustedReason := h.evaluateHostTrust()
	if !trusted {
		h.mu.Lock()
		h.hostUntrustedReason = untrustedReason
		h.provisioned = true
		h.mu.Unlock()
		return
	}

	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultBuiltinProbeTimeout)
	defer cancel()

	var (
		browserGuard  *browserOriginGuard
		browserDrv    *guardedBrowserDriver
		browserGap    string
		desktopDrv    *desktop.Driver
		desktopGap    string
		assembled     []interaction.Driver
		managedCloser []io.Closer
	)

	if !h.cfg.DisableBrowser {
		bDrv, bGuard, bGap := h.assembleBrowserDriver(probeCtx)
		if bDrv != nil {
			browserDrv = bDrv
			browserGuard = bGuard
			assembled = append(assembled, bDrv)
			managedCloser = append(managedCloser, bDrv)
		} else {
			browserGap = bGap
		}
	}

	if !h.cfg.DisableDesktop {
		dDrv, dGap := h.assembleDesktopDriver()
		if dDrv != nil {
			desktopDrv = dDrv
			assembled = append(assembled, dDrv)
			managedCloser = append(managedCloser, dDrv)
		} else {
			desktopGap = dGap
		}
	}

	// 若探测因调用方取消而中断，且未就绪，则立即清理并留待后续重试。
	if ctx.Err() != nil {
		for _, c := range managedCloser {
			_ = c.Close()
		}
		return
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		for _, c := range managedCloser {
			_ = c.Close()
		}
		return
	}
	h.browserGuard = browserGuard
	h.browserDriver = browserDrv
	h.browserGap = browserGap
	h.desktopDriver = desktopDrv
	h.desktopGap = desktopGap
	h.builtinDrivers = assembled
	h.managedClosers = append(h.managedClosers, managedCloser...)
	h.provisioned = true
	h.mu.Unlock()
}

func (s *Service) registerBuiltinDriversIfNeeded(eng *interaction.Engine) error {
	h := s.driverHost()
	if h == nil || eng == nil {
		return nil
	}
	h.mu.Lock()
	if h.closed || h.registeredEng == eng || len(h.builtinDrivers) == 0 {
		h.mu.Unlock()
		return nil
	}
	drivers := append([]interaction.Driver(nil), h.builtinDrivers...)
	h.mu.Unlock()

	existing := map[string]bool{}
	for _, st := range eng.ListDrivers() {
		existing[st.Descriptor.ID] = true
	}
	for _, drv := range drivers {
		if drv == nil {
			continue
		}
		if existing[drv.Descriptor().ID] {
			continue
		}
		if err := eng.RegisterDriver(drv); err != nil {
			return err
		}
	}

	h.mu.Lock()
	if !h.closed {
		h.registeredEng = eng
	}
	h.mu.Unlock()
	return nil
}

func (s *Service) provisionedBuiltinDriverStatuses() []interaction.DriverStatus {
	h := s.driverHost()
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.builtinDrivers) == 0 {
		return nil
	}
	out := make([]interaction.DriverStatus, 0, len(h.builtinDrivers))
	for _, drv := range h.builtinDrivers {
		if drv == nil {
			continue
		}
		out = append(out, interaction.DriverStatus{
			Descriptor: drv.Descriptor(),
			Enabled:    true,
			Available:  true,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Descriptor.ID < out[j].Descriptor.ID
	})
	return out
}

func (s *Service) builtinDriverGapSummary(enabledCount int) string {
	h := s.driverHost()
	if h == nil || !h.builtinEnabled() {
		if enabledCount == 0 {
			return "当前未登记可用的受控动作驱动，可查看能力说明与历史记录，不能执行动作。"
		}
		return ""
	}
	h.mu.Lock()
	untrusted := h.hostUntrustedReason
	bGap := h.browserGap
	dGap := h.desktopGap
	h.mu.Unlock()

	if untrusted != "" {
		return untrusted
	}
	var gaps []string
	if bGap != "" {
		gaps = append(gaps, bGap)
	}
	if dGap != "" {
		gaps = append(gaps, dGap)
	}
	if len(gaps) == 0 {
		if enabledCount == 0 {
			return "当前未登记可用的受控动作驱动，可查看能力说明与历史记录，不能执行动作。"
		}
		return ""
	}
	if enabledCount == 0 {
		return "当前未启用可用受控动作驱动：" + strings.Join(gaps, "；")
	}
	return "部分能力存在缺口：" + strings.Join(gaps, "；")
}

func (s *Service) closeManagedInteractionDrivers() {
	h := s.driverHost()
	if h == nil {
		return
	}
	h.mu.Lock()
	h.closed = true
	closers := append([]io.Closer(nil), h.managedClosers...)
	h.managedClosers = nil
	h.builtinDrivers = nil
	h.browserDriver = nil
	h.desktopDriver = nil
	h.desktopGrantBindings = map[string][]desktopGrantBindingRef{}
	h.mu.Unlock()

	for _, c := range closers {
		if c != nil {
			_ = c.Close()
		}
	}
}

// --- 浏览器驱动（BU）装配与安全边界 ---

func (h *interactionDriverHost) assembleBrowserDriver(ctx context.Context) (*guardedBrowserDriver, *browserOriginGuard, string) {
	bOpt := h.cfg.Browser
	if bOpt == nil {
		bOpt = &BuiltinBrowserDriverConfig{}
	}
	guard, err := newBrowserOriginGuard(bOpt, h.currentSelfPort, h.svc.isTrustedCodingPreviewOrigin)
	if err != nil {
		return nil, nil, "浏览器驱动不可用：受信站点边界配置不合法"
	}

	bCfg := browser.Config{
		DriverID:               strings.TrimSpace(bOpt.DriverID),
		PythonPath:             strings.TrimSpace(bOpt.PythonPath),
		WorkDir:                strings.TrimSpace(bOpt.WorkDir),
		PlaywrightBrowsersPath: strings.TrimSpace(bOpt.PlaywrightBrowsersPath),
		StartTimeout:           bOpt.StartTimeout,
		DefaultActionTimeout:   bOpt.DefaultActionTimeout,
		StopTimeout:            bOpt.StopTimeout,
		AllowOriginFn: func(origin string) bool {
			return guard.previewOriginFn != nil && guard.previewOriginFn(origin)
		},
	}
	if h.svc.cfg.Interaction != nil && h.svc.cfg.Interaction.Now != nil {
		bCfg.Now = h.svc.cfg.Interaction.Now
	}
	if bOpt.LoopbackOnly {
		bCfg.LoopbackOnly = true
		bCfg.AllowedOrigins = guard.loopbackOriginList()
		if len(bCfg.AllowedOrigins) == 0 {
			return nil, nil, "浏览器驱动不可用：回环受限模式缺少明确受信的合成站点白名单"
		}
	} else if len(bOpt.AllowLoopbackOrigins) > 0 {
		// 仅明确受信合成测试配置允许回环页；默认同时限定仅访问列表内回环页。
		bCfg.LoopbackOnly = true
		bCfg.AllowedOrigins = guard.loopbackOriginList()
	}

	probeFn := bOpt.ProbeFn
	if probeFn == nil {
		probeFn = browser.Probe
		// 轻量快速预检：避免缺少 python3 或指定路径不存在时启动任何子进程。
		if !isSupportedBrowserPlatform(runtime.GOOS, runtime.GOARCH) {
			return nil, nil, "浏览器驱动不可用：当前运行平台不受支持"
		}
		if bCfg.PythonPath == "" {
			if _, err := exec.LookPath("python3"); err != nil {
				return nil, nil, "浏览器驱动不可用：缺少 python3 运行环境"
			}
		} else if st, err := os.Stat(bCfg.PythonPath); err != nil || st.IsDir() {
			return nil, nil, "浏览器驱动不可用：配置的 Python 解释器不可用"
		}
		if bCfg.PlaywrightBrowsersPath != "" {
			if st, err := os.Stat(bCfg.PlaywrightBrowsersPath); err != nil || !st.IsDir() {
				return nil, nil, "浏览器驱动不可用：未找到可用的 Chromium 浏览器目录"
			}
		}
	}

	avail := probeFn(ctx, bCfg)
	if !avail.Available {
		return nil, nil, sanitizeBrowserGapReason(avail)
	}
	if bCfg.PythonPath == "" && strings.TrimSpace(avail.PythonPath) != "" {
		bCfg.PythonPath = avail.PythonPath
	}
	if bCfg.PlaywrightBrowsersPath == "" && strings.TrimSpace(avail.BrowsersPath) != "" {
		bCfg.PlaywrightBrowsersPath = avail.BrowsersPath
	}

	inner, err := browser.New(bCfg)
	if err != nil {
		return nil, nil, "浏览器驱动不可用：初始化受控浏览器配置失败"
	}
	return &guardedBrowserDriver{inner: inner, guard: guard}, guard, ""
}

func isSupportedBrowserPlatform(goos, goarch string) bool {
	switch goos {
	case "linux", "darwin", "windows":
		return goarch == "amd64" || goarch == "arm64"
	default:
		return false
	}
}

func sanitizeBrowserGapReason(avail browser.Availability) string {
	if !avail.PlatformSupported {
		return "浏览器驱动不可用：当前平台不受支持"
	}
	if len(avail.MissingPrereqs) > 0 {
		clean := make([]string, 0, len(avail.MissingPrereqs))
		for _, p := range avail.MissingPrereqs {
			p = strings.TrimSpace(p)
			if p != "" {
				clean = append(clean, p)
			}
		}
		if len(clean) > 0 {
			return "浏览器驱动不可用：缺少前置依赖（" + strings.Join(clean, ", ") + "）"
		}
	}
	return "浏览器驱动不可用：Playwright 或 Chromium 运行环境未就绪"
}

type browserOriginGuard struct {
	allowLoopback   map[string]struct{}
	loopbackOnly    bool
	selfPortFn      func() string
	previewOriginFn func(origin string) bool
	lookupIP        func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func newBrowserOriginGuard(opt *BuiltinBrowserDriverConfig, selfPortFn func() string, previewOriginFn ...func(string) bool) (*browserOriginGuard, error) {
	allow := make(map[string]struct{}, len(opt.AllowLoopbackOrigins))
	for _, raw := range opt.AllowLoopbackOrigins {
		origin, u, err := browser.NormalizeOrigin(raw)
		if err != nil {
			return nil, err
		}
		if !isLoopbackHostname(u.Hostname()) {
			return nil, fmt.Errorf("%w: AllowLoopbackOrigins 仅允许本机回环测试 origin", interaction.ErrInvalidInput)
		}
		allow[origin] = struct{}{}
	}
	lookup := opt.LookupIP
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	var pvFn func(string) bool
	if len(previewOriginFn) > 0 {
		pvFn = previewOriginFn[0]
	}
	loopbackOnly := opt.LoopbackOnly || len(allow) > 0
	return &browserOriginGuard{
		allowLoopback:   allow,
		loopbackOnly:    loopbackOnly,
		selfPortFn:      selfPortFn,
		previewOriginFn: pvFn,
		lookupIP:        lookup,
	}, nil
}

func (g *browserOriginGuard) loopbackOriginList() []string {
	out := make([]string, 0, len(g.allowLoopback))
	for o := range g.allowLoopback {
		out = append(out, o)
	}
	sort.Strings(out)
	return out
}

// ValidateOriginOrURL 阻止浏览器触及当前 TEDA 后台与任意本机私有/回环/链路本地接口；
// 仅当明确受信合成配置了 AllowLoopbackOrigins 时放行列表中的精确回环页（且依然永不放行当前 TEDA 后台）。
func (g *browserOriginGuard) ValidateOriginOrURL(ctx context.Context, raw string) error {
	origin, u, err := browser.NormalizeOrigin(raw)
	if err != nil {
		return err
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	port := effectiveURLPort(u)

	// 1. 无论是否处于回环合成测试配置，均绝对禁止访问当前 TEDA 后台监听端口。
	if g.selfPortFn != nil {
		if selfPort := strings.TrimSpace(g.selfPortFn()); selfPort != "" && port == selfPort {
			if isLoopbackHostname(host) || g.resolvesToLoopback(ctx, host) {
				return fmt.Errorf("%w: 禁止受控浏览器访问当前 TEDA 后台地址", interaction.ErrTargetOutOfScope)
			}
		}
	}

	// 2. 服务端受控的独立副本商品卡只读预览回环端口，或明确受信的合成回环测试配置白名单。
	if g.previewOriginFn != nil && g.previewOriginFn(origin) {
		if !isLoopbackHostname(host) {
			return fmt.Errorf("%w: 受控独立副本预览仅允许回环主机", interaction.ErrTargetOutOfScope)
		}
		return nil
	}
	if _, allowed := g.allowLoopback[origin]; allowed {
		if !isLoopbackHostname(host) {
			return fmt.Errorf("%w: 回环白名单仅允许回环主机", interaction.ErrTargetOutOfScope)
		}
		return nil
	}
	if g.loopbackOnly {
		return fmt.Errorf("%w: 当前受控浏览器仅允许访问明确受信的合成回环页面，拒绝 %s", interaction.ErrTargetOutOfScope, origin)
	}

	// 3. 生产默认安全策略：拦截全部本机回环、内网保留域名、私有 IP 与解析到私网/回环的域名。
	if isBlockedPrivateHostname(host) {
		return fmt.Errorf("%w: 禁止受控浏览器访问本机或私有主机 %q", interaction.ErrTargetOutOfScope, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isDisallowedBrowserAddr(addr) {
			return fmt.Errorf("%w: 禁止受控浏览器访问本机回环、链路本地或私有网络地址", interaction.ErrTargetOutOfScope)
		}
		return nil
	}

	addrs, err := g.resolveHostIPs(ctx, host)
	if err != nil || len(addrs) == 0 {
		return fmt.Errorf("%w: 无法核验目标站点网络地址归属，拒绝访问", interaction.ErrTargetOutOfScope)
	}
	for _, a := range addrs {
		if isDisallowedBrowserAddr(a) {
			return fmt.Errorf("%w: 目标站点解析到本机或私有网络地址，已拒绝", interaction.ErrTargetOutOfScope)
		}
	}
	return nil
}

func (g *browserOriginGuard) resolvesToLoopback(ctx context.Context, host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().IsLoopback()
	}
	addrs, err := g.resolveHostIPs(ctx, host)
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if a.Unmap().IsLoopback() {
			return true
		}
	}
	return false
}

func (g *browserOriginGuard) resolveHostIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(ctx, defaultBrowserLookupWait)
	defer cancel()
	ips, err := g.lookupIP(lookupCtx, host)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		if addr, ok := netip.AddrFromSlice(ip.IP); ok {
			out = append(out, addr.Unmap())
		}
	}
	return out, nil
}

func effectiveURLPort(u *url.URL) string {
	if p := strings.TrimSpace(u.Port()); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func extractAddressPort(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil {
			return effectiveURLPort(u)
		}
	}
	if _, port, err := net.SplitHostPort(raw); err == nil {
		return strings.TrimSpace(port)
	}
	return ""
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Unmap().IsLoopback()
	}
	return false
}

func isBlockedPrivateHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.Trim(strings.TrimSpace(host), "[]"), "."))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".localdomain") ||
		strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".home.arpa") {
		return true
	}
	// 无点单标签主机名通常是本机 /etc/hosts 或局域网私有主机名（且排除字面 IPv6）。
	if !strings.Contains(h, ".") && !strings.Contains(h, ":") {
		return true
	}
	return false
}

func isDisallowedBrowserAddr(addr netip.Addr) bool {
	a := addr.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsUnspecified() || a.IsMulticast() || a.IsInterfaceLocalMulticast() {
		return true
	}
	for _, p := range disallowedBrowserCIDRs {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// guardedBrowserDriver 为现有 browser.Driver 叠加本机私有接口与当前 TEDA 后台隔离防线，
// 全部页面隔离、同源路由、重定向与子请求拦截及动作执行均直接委托给 internal/interaction/browser。
type guardedBrowserDriver struct {
	inner *browser.Driver
	guard *browserOriginGuard
}

var _ interaction.Driver = (*guardedBrowserDriver)(nil)

func (d *guardedBrowserDriver) Descriptor() interaction.DriverDescriptor {
	return d.inner.Descriptor()
}

func (d *guardedBrowserDriver) Observe(ctx context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	if err := d.validateTarget(ctx, req.Target); err != nil {
		return interaction.ObserveResult{}, err
	}
	res, err := d.inner.Observe(ctx, req)
	if err != nil {
		return res, err
	}
	if u := strings.TrimSpace(res.CurrentTarget.URL); u != "" && u != "about:blank" {
		if err := d.guard.ValidateOriginOrURL(ctx, u); err != nil {
			return interaction.ObserveResult{}, err
		}
	}
	return res, nil
}

func (d *guardedBrowserDriver) Execute(ctx context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	if err := d.validateTarget(ctx, req.Target); err != nil {
		return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
	}
	if req.Action == interaction.ActionNavigate && strings.TrimSpace(req.Params.URL) != "" {
		if err := d.guard.ValidateOriginOrURL(ctx, req.Params.URL); err != nil {
			return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
		}
	}
	return d.inner.Execute(ctx, req)
}

func (d *guardedBrowserDriver) Verify(ctx context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	if err := d.validateTarget(ctx, req.Target); err != nil {
		return interaction.VerifyResult{}, err
	}
	return d.inner.Verify(ctx, req)
}

func (d *guardedBrowserDriver) Cancel(ctx context.Context, req interaction.CancelRequest) (interaction.CancelResult, error) {
	return d.inner.Cancel(ctx, req)
}

func (d *guardedBrowserDriver) ReleaseGoal(goalID string) error {
	return d.inner.ReleaseGoal(goalID)
}

func (d *guardedBrowserDriver) Close() error {
	return d.inner.Close()
}

func (d *guardedBrowserDriver) validateTarget(ctx context.Context, target interaction.TargetRef) error {
	if strings.TrimSpace(target.SiteOrigin) != "" {
		if err := d.guard.ValidateOriginOrURL(ctx, target.SiteOrigin); err != nil {
			return err
		}
	}
	if strings.TrimSpace(target.URL) != "" {
		if err := d.guard.ValidateOriginOrURL(ctx, target.URL); err != nil {
			return err
		}
	}
	return nil
}

// --- 桌面驱动（CU）装配、BindWindow/RevokeBinding 与重启不可恢复 ---

func (h *interactionDriverHost) assembleDesktopDriver() (*desktop.Driver, string) {
	dOpt := h.cfg.Desktop
	if dOpt == nil {
		dOpt = &BuiltinDesktopDriverConfig{}
	}

	platformFn := dOpt.PlatformSupportedFn
	if platformFn == nil {
		platformFn = desktop.CurrentPlatformInfo
	}
	if dOpt.Backend == nil {
		pInfo := platformFn()
		if !pInfo.Supported {
			return nil, "桌面驱动不可用：当前运行平台不支持 Linux X11/AT-SPI 受限桌面操作"
		}
	}

	var sess desktop.SessionConfig
	if dOpt.Session != nil {
		sess = *dOpt.Session
	} else {
		var gap string
		sess, gap = resolveLocalDesktopSession(dOpt.EnvLookup)
		if gap != "" {
			return nil, gap
		}
	}

	if dOpt.Backend == nil {
		if err := desktop.ValidateSessionConfig(sess); err != nil {
			if strings.EqualFold(strings.TrimSpace(sess.SessionType), "wayland") {
				return nil, "桌面驱动不可用：不支持 Wayland 显示会话，仅支持受限 X11/AT-SPI 会话"
			}
			return nil, "桌面驱动不可用：缺少有效的受限 X11 与 DBus/AT-SPI 显示会话配置"
		}
		if !localX11DisplayPattern.MatchString(strings.TrimSpace(sess.Display)) {
			return nil, "桌面驱动不可用：仅允许本机 X11 显示编号（如 :0 或隔离 Xvfb），拒绝远程显示地址"
		}
		pyExe := strings.TrimSpace(dOpt.PythonExecutable)
		if pyExe == "" {
			if _, err := exec.LookPath("python3"); err != nil {
				return nil, "桌面驱动不可用：缺少 python3 运行环境"
			}
		} else if st, err := os.Stat(pyExe); err != nil || st.IsDir() {
			return nil, "桌面驱动不可用：配置的 Python 解释器不可用"
		}
	}

	dCfg := desktop.Config{
		DriverID:         strings.TrimSpace(dOpt.DriverID),
		Session:          sess,
		PythonExecutable: strings.TrimSpace(dOpt.PythonExecutable),
		CommandTimeout:   dOpt.CommandTimeout,
		Backend:          dOpt.Backend,
	}
	if h.svc.cfg.Interaction != nil && h.svc.cfg.Interaction.Now != nil {
		dCfg.Now = h.svc.cfg.Interaction.Now
	}
	drv, err := desktop.NewDriver(dCfg)
	if err != nil {
		return nil, "桌面驱动不可用：初始化受限原生桌面驱动失败"
	}
	return drv, ""
}

// resolveLocalDesktopSession 仅做轻量环境变量核对，绝不启动子进程、连接 X11/DBus 或接触任何用户窗口。
func resolveLocalDesktopSession(envLookup func(string) string) (desktop.SessionConfig, string) {
	getenv := envLookup
	if getenv == nil {
		getenv = os.Getenv
	}
	waylandDisplay := strings.TrimSpace(getenv("WAYLAND_DISPLAY"))
	xdgType := strings.ToLower(strings.TrimSpace(getenv("XDG_SESSION_TYPE")))
	if waylandDisplay != "" || xdgType == "wayland" {
		return desktop.SessionConfig{}, "桌面驱动不可用：不支持 Wayland 显示会话（需独立 X11/AT-SPI 会话）"
	}
	if xdgType != "" && xdgType != "x11" {
		return desktop.SessionConfig{}, "桌面驱动不可用：当前显示会话类型不受支持"
	}
	display := strings.TrimSpace(getenv("DISPLAY"))
	if display == "" {
		return desktop.SessionConfig{}, "桌面驱动不可用：当前未检测到受支持的 X11 显示会话"
	}
	if !localX11DisplayPattern.MatchString(display) {
		return desktop.SessionConfig{}, "桌面驱动不可用：拒绝非本机 X11 显示地址"
	}
	dbusAddr := strings.TrimSpace(getenv("DBUS_SESSION_BUS_ADDRESS"))
	atspiAddr := strings.TrimSpace(getenv("AT_SPI_BUS_ADDRESS"))
	if dbusAddr == "" && atspiAddr == "" {
		return desktop.SessionConfig{}, "桌面驱动不可用：缺少独立 DBus 或 AT-SPI 可访问性会话总线，无法安全识别控件角色"
	}
	return desktop.SessionConfig{
		SessionType:     "x11",
		Display:         display,
		DBusAddress:     dbusAddr,
		ATSPIBusAddress: atspiAddr,
		XAuthority:      strings.TrimSpace(getenv("XAUTHORITY")),
	}, ""
}

// --- 授权、提案、审批、撤销、停止与重启失效钩子 ---

func (h *interactionDriverHost) lookupBrowserDriver(driverID string) *guardedBrowserDriver {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.browserDriver != nil && h.browserDriver.Descriptor().ID == driverID {
		return h.browserDriver
	}
	return nil
}

func (h *interactionDriverHost) lookupDesktopDriver(driverID string) *desktop.Driver {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.desktopDriver != nil && h.desktopDriver.Descriptor().ID == driverID {
		return h.desktopDriver
	}
	return nil
}

func (h *interactionDriverHost) browserDriverID() string {
	if h == nil {
		return browser.DefaultDriverID
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.browserDriver != nil {
		return h.browserDriver.Descriptor().ID
	}
	if h.cfg != nil && h.cfg.Browser != nil && strings.TrimSpace(h.cfg.Browser.DriverID) != "" {
		return strings.TrimSpace(h.cfg.Browser.DriverID)
	}
	return browser.DefaultDriverID
}

func (h *interactionDriverHost) desktopDriverID() string {
	if h == nil {
		return desktop.DefaultDriverID
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.desktopDriverIDLocked()
}

func (h *interactionDriverHost) desktopDriverIDLocked() string {
	if h.desktopDriver != nil {
		return h.desktopDriver.Descriptor().ID
	}
	if h.cfg != nil && h.cfg.Desktop != nil && strings.TrimSpace(h.cfg.Desktop.DriverID) != "" {
		return strings.TrimSpace(h.cfg.Desktop.DriverID)
	}
	return desktop.DefaultDriverID
}

// invalidateStaleDesktopGrants 确保进程重启后，持久化数据库中遗留的旧进程桌面窗口活跃授权立即失效，
// 绝不允许在重启后恢复旧窗口权限、继续批准动作或借旧权读取受保护证据。
func (s *Service) invalidateStaleDesktopGrants(ctx context.Context, eng *interaction.Engine, goalID string) {
	h := s.driverHost()
	if h == nil || eng == nil || strings.TrimSpace(goalID) == "" {
		return
	}
	gid := strings.TrimSpace(goalID)
	h.mu.Lock()
	if h.closed || h.desktopCleanedGoals[gid] {
		h.mu.Unlock()
		return
	}
	activeInProc := make(map[string]bool, len(h.desktopGrantBindings))
	for grantID := range h.desktopGrantBindings {
		activeInProc[grantID] = true
	}
	deskID := h.desktopDriverIDLocked()
	h.mu.Unlock()

	caller := interaction.Caller{
		Role:     interaction.CallerUser,
		Subject:  s.interactionSubject(),
		ClientID: "backend-restart",
	}
	grants, err := eng.ListGrants(ctx, caller, gid)
	if err != nil {
		return
	}
	for _, g := range grants {
		if g.Status != interaction.GrantActive {
			continue
		}
		if activeInProc[g.GrantID] {
			continue
		}
		if !isNativeDesktopGrant(g, deskID) {
			continue
		}
		_, _ = eng.RevokeGrant(ctx, interaction.RevokeGrantRequest{
			Caller:  caller,
			GoalID:  gid,
			GrantID: g.GrantID,
			Reason:  "后台重启后原原生窗口绑定授权已自动失效，请重新选择窗口并授予权限",
		})
	}

	h.mu.Lock()
	if !h.closed {
		h.desktopCleanedGoals[gid] = true
	}
	h.mu.Unlock()
}

func isNativeDesktopGrant(g interaction.Grant, configuredDesktopID string) bool {
	isDeskID := g.DriverID == desktop.DefaultDriverID || (configuredDesktopID != "" && g.DriverID == configuredDesktopID)
	if !isDeskID {
		return false
	}
	for _, r := range g.AllowedTargets {
		if r.Kind == interaction.TargetWindow {
			return true
		}
	}
	return false
}

// prepareDriverGrant 在写入权威引擎授权前执行驱动级安全核验与桌面真实选窗 BindWindow。
// 若后续引擎持久化失败，调用方必须执行返回的 rollback 以保证零脏状态；成功后执行 commit。
func (s *Service) prepareDriverGrant(
	ctx context.Context,
	eng *interaction.Engine,
	goal goalbook.Goal,
	expectedRev uint64,
	caller interaction.Caller,
	driverID string,
	scopes []interaction.Scope,
	rules []interaction.TargetScopeRule,
) ([]interaction.TargetScopeRule, func(grant interaction.Grant), func(), error) {
	noopCommit := func(interaction.Grant) {}
	noopRollback := func() {}

	h := s.driverHost()
	if h == nil {
		return rules, noopCommit, noopRollback, nil
	}
	if caller.Role != interaction.CallerUser {
		return nil, noopCommit, noopRollback, fmt.Errorf("%w: 仅受信用户可授予受控动作权限", interaction.ErrUntrustedCaller)
	}

	// 1. 浏览器驱动授权前校验：拒绝停用/不可用与本机私有接口/当前 TEDA 后台。
	if bDrv := h.lookupBrowserDriver(driverID); bDrv != nil {
		if err := ensureDriverUsableInEngine(eng, driverID); err != nil {
			return nil, noopCommit, noopRollback, err
		}
		if len(rules) == 0 {
			return nil, noopCommit, noopRollback, fmt.Errorf("%w: allowed_targets 不能为空", interaction.ErrInvalidInput)
		}
		for _, r := range rules {
			if r.Kind != interaction.TargetSite {
				return nil, noopCommit, noopRollback, fmt.Errorf("%w: 浏览器驱动仅允许授予 site 目标范围", interaction.ErrInvalidInput)
			}
			if err := bDrv.guard.ValidateOriginOrURL(ctx, r.SiteOrigin); err != nil {
				return nil, noopCommit, noopRollback, err
			}
		}
		return rules, noopCommit, noopRollback, nil
	}

	// 2. 桌面驱动授权前校验与实测 BindWindow。
	dDrv := h.lookupDesktopDriver(driverID)
	if dDrv == nil {
		// 若启用内置驱动装配但请求的内置 BU/CU 驱动不可用，拒绝写入无驱动依据的假授权。
		if h.builtinEnabled() && (driverID == h.browserDriverID() || driverID == h.desktopDriverID()) {
			if err := ensureDriverUsableInEngine(eng, driverID); err != nil {
				return nil, noopCommit, noopRollback, err
			}
		}
		return rules, noopCommit, noopRollback, nil
	}
	if err := ensureDriverUsableInEngine(eng, driverID); err != nil {
		return nil, noopCommit, noopRollback, err
	}
	if goal.Status != goalbook.GoalActive {
		return nil, noopCommit, noopRollback, fmt.Errorf("%w: 目标当前非活跃状态，无法绑定原生窗口", interaction.ErrGoalStopped)
	}
	if goal.Revision != expectedRev {
		return nil, noopCommit, noopRollback, fmt.Errorf("%w: 目标修订已变更，请刷新后重新选窗授权", interaction.ErrRevisionConflict)
	}
	normScopes, err := desktop.ValidateGrantedScopes(scopes)
	if err != nil {
		return nil, noopCommit, noopRollback, err
	}
	if len(rules) == 0 {
		return nil, noopCommit, noopRollback, fmt.Errorf("%w: 桌面授权必须显式指定目标窗口", interaction.ErrInvalidInput)
	}

	type stagedBind struct {
		ref         desktopGrantBindingRef
		hadExisting bool
		addedScopes []interaction.Scope
		prevScopes  []interaction.Scope
	}
	staged := make([]stagedBind, 0, len(rules))
	updatedRules := make([]interaction.TargetScopeRule, len(rules))
	seenContext := make(map[string]bool, len(rules))

	rollbackStaged := func() {
		for i := len(staged) - 1; i >= 0; i-- {
			st := staged[i]
			if !st.hadExisting {
				_ = dDrv.RevokeBinding(st.ref.GoalID, st.ref.ContextID, "授权写入失败回滚窗口绑定")
				continue
			}
			for _, sc := range st.addedScopes {
				_ = dDrv.RevokeScope(st.ref.GoalID, st.ref.ContextID, sc, "授权写入失败回滚新增作用域")
			}
		}
	}

	for i, rule := range rules {
		if rule.Kind != interaction.TargetWindow {
			rollbackStaged()
			return nil, noopCommit, noopRollback, fmt.Errorf("%w: 桌面驱动仅支持 window 类型授权规则", interaction.ErrInvalidInput)
		}
		appID := strings.TrimSpace(rule.AppID)
		if appID == "" || appID == "*" {
			rollbackStaged()
			return nil, noopCommit, noopRollback, fmt.Errorf("%w: 桌面授权必须显式指定精确 app_id，不能只靠窗口标题", interaction.ErrInvalidInput)
		}
		if strings.TrimSpace(rule.WindowID) == "" || strings.TrimSpace(rule.WindowID) == "*" {
			rollbackStaged()
			return nil, noopCommit, noopRollback, fmt.Errorf("%w: 桌面授权必须显式指定精确原生 window_id，不能只靠模糊标题", interaction.ErrInvalidInput)
		}
		if rule.ProcessID < 0 {
			rollbackStaged()
			return nil, noopCommit, noopRollback, fmt.Errorf("%w: process_id 不能为负数", interaction.ErrInvalidInput)
		}
		normWID, err := desktop.NormalizeWindowID(rule.WindowID)
		if err != nil {
			rollbackStaged()
			return nil, noopCommit, noopRollback, err
		}
		ctxID, err := DesktopWindowContextID(goal.ID, normWID)
		if err != nil {
			rollbackStaged()
			return nil, noopCommit, noopRollback, err
		}
		if seenContext[ctxID] {
			rollbackStaged()
			return nil, noopCommit, noopRollback, fmt.Errorf("%w: 单次授权包含重复的目标窗口 %s", interaction.ErrInvalidInput, normWID)
		}
		seenContext[ctxID] = true

		goalRevStr := strconv.FormatUint(goal.Revision, 10)
		prevScopes := h.activeDesktopScopesForContext(goal.ID, goalRevStr, ctxID)
		mergedScopes, addedScopes := mergeInteractionScopes(prevScopes, normScopes)

		binding, err := dDrv.BindWindow(ctx, desktop.BindWindowRequest{
			GoalID:        goal.ID,
			ContextID:     ctxID,
			WindowID:      normWID,
			ExpectedAppID: appID,
			ExpectedPID:   rule.ProcessID,
			GrantedScopes: mergedScopes,
			AllowFocus:    false,
			SelectedBy:    caller,
		})
		if err != nil {
			rollbackStaged()
			return nil, noopCommit, noopRollback, err
		}

		// 若授权规则附带了标题前缀，校验实测窗口标题匹配；失配则立即撤销刚创建的绑定。
		titlePrefix := strings.TrimSpace(rule.WindowTitlePrefix)
		if titlePrefix != "" && !strings.HasPrefix(binding.WindowTitle, titlePrefix) {
			if len(prevScopes) == 0 {
				_ = dDrv.RevokeBinding(goal.ID, ctxID, "实测窗口标题与授权前缀不符")
			} else {
				for _, sc := range addedScopes {
					_ = dDrv.RevokeScope(goal.ID, ctxID, sc, "实测窗口标题与授权前缀不符")
				}
			}
			rollbackStaged()
			return nil, noopCommit, noopRollback, fmt.Errorf("%w: 原生窗口标题与授权前缀不匹配", interaction.ErrTargetOutOfScope)
		}

		staged = append(staged, stagedBind{
			ref: desktopGrantBindingRef{
				GoalID:       goal.ID,
				GoalRevision: goalRevStr,
				ContextID:    ctxID,
				WindowID:     binding.WindowID,
				AppID:        binding.AppID,
				ProcessID:    binding.ProcessID,
				Scopes:       slices.Clone(normScopes),
			},
			hadExisting: len(prevScopes) > 0,
			addedScopes: addedScopes,
			prevScopes:  prevScopes,
		})

		updatedRules[i] = interaction.TargetScopeRule{
			Kind:              interaction.TargetWindow,
			AppID:             binding.AppID,
			ProcessID:         binding.ProcessID,
			WindowID:          binding.WindowID,
			WindowTitlePrefix: rule.WindowTitlePrefix,
			PracticeWindow:    rule.PracticeWindow,
		}
	}

	commit := func(grant interaction.Grant) {
		refs := make([]desktopGrantBindingRef, 0, len(staged))
		for _, st := range staged {
			ref := st.ref
			if strings.TrimSpace(grant.GoalRevision) != "" {
				ref.GoalRevision = strings.TrimSpace(grant.GoalRevision)
			}
			ref.ExpiresAt = grant.ExpiresAt.UTC()
			refs = append(refs, ref)
		}
		h.mu.Lock()
		if !h.closed {
			h.desktopGrantBindings[grant.GrantID] = refs
			h.desktopCleanedGoals[goal.ID] = true
		}
		h.mu.Unlock()
	}

	return updatedRules, commit, rollbackStaged, nil
}

func (s *Service) onDriverGrantRevoked(ctx context.Context, eng *interaction.Engine, grant interaction.Grant, reason string) {
	h := s.driverHost()
	if h == nil {
		return
	}
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "受信用户已撤销授权"
	}

	// 1. 桌面驱动撤权联动：按剩余活跃独立权限调用 RevokeBinding 或 RevokeScope。
	if dDrv := h.lookupDesktopDriver(grant.DriverID); dDrv != nil {
		now := h.now()
		h.mu.Lock()
		removedRefs := h.desktopGrantBindings[grant.GrantID]
		delete(h.desktopGrantBindings, grant.GrantID)
		remainingByCtx := make(map[string][]interaction.Scope, len(removedRefs))
		for _, ref := range removedRefs {
			remainingByCtx[ref.ContextID] = h.activeDesktopScopesForContextLocked(ref.GoalID, ref.GoalRevision, ref.ContextID, now)
		}
		h.mu.Unlock()

		for _, ref := range removedRefs {
			remaining := remainingByCtx[ref.ContextID]
			if len(remaining) == 0 {
				_ = dDrv.RevokeBinding(ref.GoalID, ref.ContextID, cleanReason)
				continue
			}
			for _, sc := range ref.Scopes {
				if !slices.Contains(remaining, sc) {
					_ = dDrv.RevokeScope(ref.GoalID, ref.ContextID, sc, cleanReason)
				}
			}
		}

		// 若该授权未在本进程绑定表（例如极端竞态），仍按规则兜底尝试撤销对应窗口上下文。
		if len(removedRefs) == 0 {
			for _, r := range grant.AllowedTargets {
				if r.Kind != interaction.TargetWindow || strings.TrimSpace(r.WindowID) == "" {
					continue
				}
				if ctxID, err := DesktopWindowContextID(grant.GoalID, r.WindowID); err == nil {
					if len(h.activeDesktopScopesForContext(grant.GoalID, grant.GoalRevision, ctxID)) == 0 {
						_ = dDrv.RevokeBinding(grant.GoalID, ctxID, cleanReason)
					}
				}
			}
		}
		return
	}

	// 2. 浏览器驱动撤权联动：若目标已无任何活跃浏览器授权，立即释放专属临时上下文与进程组。
	if bDrv := h.lookupBrowserDriver(grant.DriverID); bDrv != nil && eng != nil {
		caller := interaction.Caller{
			Role:     interaction.CallerUser,
			Subject:  s.interactionSubject(),
			ClientID: "backend-revoke",
		}
		grants, err := eng.ListGrants(ctx, caller, grant.GoalID)
		if err != nil {
			_ = bDrv.ReleaseGoal(grant.GoalID)
			return
		}
		hasActiveBrowser := false
		for _, g := range grants {
			if g.DriverID == grant.DriverID && g.Status == interaction.GrantActive {
				hasActiveBrowser = true
				break
			}
		}
		if !hasActiveBrowser {
			_ = bDrv.ReleaseGoal(grant.GoalID)
		}
	}
}

func (s *Service) onDriverGoalStopped(goalID string) {
	h := s.driverHost()
	if h == nil || strings.TrimSpace(goalID) == "" {
		return
	}
	h.mu.Lock()
	bDrv := h.browserDriver
	h.mu.Unlock()
	if bDrv != nil {
		_ = bDrv.ReleaseGoal(strings.TrimSpace(goalID))
	}
}

// validateDriverProposalInput 在引擎冻结提案前检查真实 BU/CU 的目标精确性与网络隔离边界。
// 对原生桌面驱动，从当前进程受信已绑定窗口中唯一核实并派生 context_id，
// 严格拒绝不一致、伪造、未绑定、重建、过期、过时修订与缺少独立 scope 的提案。
func (s *Service) validateDriverProposalInput(
	ctx context.Context,
	eng *interaction.Engine,
	goal goalbook.Goal,
	expectedGoalRevision uint64,
	driverID string,
	driverVersion string,
	target interaction.TargetRef,
	action interaction.ActionKind,
	params interaction.ActionParams,
) (interaction.TargetRef, error) {
	h := s.driverHost()
	if h == nil {
		return target, nil
	}
	if bDrv := h.lookupBrowserDriver(driverID); bDrv != nil {
		if target.Kind != interaction.TargetSite {
			return target, fmt.Errorf("%w: 浏览器驱动仅支持 site 类型目标", interaction.ErrInvalidInput)
		}
		if strings.TrimSpace(target.SiteOrigin) != "" {
			if err := bDrv.guard.ValidateOriginOrURL(ctx, target.SiteOrigin); err != nil {
				return target, err
			}
		}
		if strings.TrimSpace(target.URL) != "" {
			if err := bDrv.guard.ValidateOriginOrURL(ctx, target.URL); err != nil {
				return target, err
			}
		}
		if action == interaction.ActionNavigate && strings.TrimSpace(params.URL) != "" {
			if err := bDrv.guard.ValidateOriginOrURL(ctx, params.URL); err != nil {
				return target, err
			}
		}
		return target, nil
	}

	if dDrv := h.lookupDesktopDriver(driverID); dDrv != nil {
		if err := ensureDriverUsableInEngine(eng, driverID); err != nil {
			return target, err
		}
		if target.Kind != interaction.TargetWindow {
			return target, fmt.Errorf("%w: 桌面驱动仅支持 window 类型目标", interaction.ErrInvalidInput)
		}
		if action == interaction.ActionNavigate {
			return target, fmt.Errorf("%w: 原生桌面驱动不支持导航动作", interaction.ErrCapabilityUnsupported)
		}
		reqScope, ok := action.RequiredScope()
		if !ok {
			return target, fmt.Errorf("%w: 不支持的桌面动作类型 %q", interaction.ErrInvalidInput, action)
		}
		if params.FullScreen {
			return target, fmt.Errorf("%w: 禁止整屏截图", interaction.ErrSensitiveTargetRejected)
		}
		if params.Sensitive {
			return target, fmt.Errorf("%w: 拒绝发送敏感输入明文", interaction.ErrSensitiveTargetRejected)
		}
		appID := strings.TrimSpace(target.AppID)
		if appID == "" || appID == "*" {
			return target, fmt.Errorf("%w: 桌面提案必须指定精确 app_id，不能仅靠窗口标题", interaction.ErrInvalidInput)
		}
		rawWID := strings.TrimSpace(target.WindowID)
		if rawWID == "" || rawWID == "*" {
			return target, fmt.Errorf("%w: 桌面提案必须指定精确原生 window_id，不能仅靠模糊标题", interaction.ErrInvalidInput)
		}
		if target.ProcessID < 0 {
			return target, fmt.Errorf("%w: process_id 不能为负数", interaction.ErrInvalidInput)
		}
		normWID, err := desktop.NormalizeWindowID(rawWID)
		if err != nil {
			return target, err
		}
		wantCtxID, err := DesktopWindowContextID(goal.ID, normWID)
		if err != nil {
			return target, err
		}
		gotCtxID := strings.TrimSpace(target.ContextID)
		if gotCtxID != "" && gotCtxID != wantCtxID {
			return target, fmt.Errorf("%w: 桌面提案 target.context_id 与目标窗口绑定上下文不符", interaction.ErrTargetOutOfScope)
		}
		if goal.Status != goalbook.GoalActive {
			return target, fmt.Errorf("%w: 目标当前非活跃状态，无法提出原生窗口动作", interaction.ErrGoalStopped)
		}
		if expectedGoalRevision == 0 {
			return target, fmt.Errorf("%w: expected_goal_revision 必须大于 0", interaction.ErrInvalidInput)
		}
		if goal.Revision != expectedGoalRevision {
			return target, fmt.Errorf("%w: 目标修订已变更，请刷新后重新提出", interaction.ErrRevisionConflict)
		}

		s.invalidateStaleDesktopGrants(ctx, eng, goal.ID)
		wantRevStr := strconv.FormatUint(expectedGoalRevision, 10)
		bound, matchedRule, err := s.resolveDesktopTargetBinding(
			ctx, eng, dDrv, goal.ID, wantRevStr, driverID, strings.TrimSpace(driverVersion),
			target, normWID, wantCtxID, reqScope,
		)
		if err != nil {
			return target, err
		}

		// 从受信绑定唯一派生规范目标，并实时核验原生窗口与所属进程身份（拒绝已关闭/重建/PID 变更/过期观察）。
		derived := target
		derived.Kind = interaction.TargetWindow
		derived.ContextID = bound.ContextID
		derived.WindowID = bound.WindowID
		derived.AppID = bound.AppID
		derived.ProcessID = bound.ProcessID

		_, liveSnap, _, err := dDrv.VerifyBindingLive(ctx, desktop.VerifyBindingRequest{
			GoalID:        goal.ID,
			Target:        derived,
			RequiredScope: reqScope,
		})
		if err != nil {
			return target, err
		}

		titlePrefix := strings.TrimSpace(matchedRule.WindowTitlePrefix)
		if titlePrefix != "" && !strings.HasPrefix(liveSnap.WindowTitle, titlePrefix) {
			return target, fmt.Errorf("%w: 原生窗口当前实测标题已偏离授权前缀", interaction.ErrContextDrifted)
		}
		if reqTitle := strings.TrimSpace(target.WindowTitle); reqTitle != "" {
			prefixMatch := titlePrefix != "" && reqTitle == titlePrefix && strings.HasPrefix(liveSnap.WindowTitle, reqTitle)
			if reqTitle != liveSnap.WindowTitle && !prefixMatch {
				return target, fmt.Errorf("%w: 桌面提案 window_title 与受信绑定窗口实测标题不一致", interaction.ErrTargetOutOfScope)
			}
		}
		if action == interaction.ActionScreenshot && params.Region != nil {
			if err := desktop.ValidateRegionInWindow(params.Region, liveSnap.Bounds); err != nil {
				return target, err
			}
		}
		derived.WindowTitle = liveSnap.WindowTitle
		return derived, nil
	}
	return target, nil
}

// verifyDriverApprovalPreconditions 在受信用户批准前复核真实驱动当前进程内的有效授权边界，
// 确保重启后绝不借旧窗口权限批准，实时校验原生窗口存活/进程/焦点/遮挡/控件安全，
// 且浏览器目标始终符合私有网络与后台隔离策略。
func (s *Service) verifyDriverApprovalPreconditions(ctx context.Context, eng *interaction.Engine, goal goalbook.Goal, prop interaction.Proposal) error {
	h := s.driverHost()
	if h == nil {
		return nil
	}
	if bDrv := h.lookupBrowserDriver(prop.DriverID); bDrv != nil {
		if strings.TrimSpace(prop.Target.SiteOrigin) != "" {
			if err := bDrv.guard.ValidateOriginOrURL(ctx, prop.Target.SiteOrigin); err != nil {
				return err
			}
		}
		if strings.TrimSpace(prop.Target.URL) != "" {
			if err := bDrv.guard.ValidateOriginOrURL(ctx, prop.Target.URL); err != nil {
				return err
			}
		}
		if prop.Action == interaction.ActionNavigate && strings.TrimSpace(prop.NormalizedParams.URL) != "" {
			if err := bDrv.guard.ValidateOriginOrURL(ctx, prop.NormalizedParams.URL); err != nil {
				return err
			}
		}
		return nil
	}

	if dDrv := h.lookupDesktopDriver(prop.DriverID); dDrv != nil {
		if goal.Status != goalbook.GoalActive {
			return fmt.Errorf("%w: 目标当前非活跃状态，拒绝批准桌面动作", interaction.ErrGoalStopped)
		}
		if strconv.FormatUint(goal.Revision, 10) != prop.GoalRevision {
			return fmt.Errorf("%w: 目标修订已变更，请刷新后重新提出与确认", interaction.ErrRevisionConflict)
		}
		ctxID := strings.TrimSpace(prop.Target.ContextID)
		if ctxID == "" {
			return fmt.Errorf("%w: 桌面提案缺少精确窗口绑定上下文", interaction.ErrTargetOutOfScope)
		}
		normWID, err := desktop.NormalizeWindowID(prop.Target.WindowID)
		if err != nil {
			return fmt.Errorf("%w: 提案目标窗口标识无效", interaction.ErrTargetOutOfScope)
		}
		wantCtxID, err := DesktopWindowContextID(goal.ID, normWID)
		if err != nil || ctxID != wantCtxID {
			return fmt.Errorf("%w: 提案目标上下文与窗口绑定身份不符", interaction.ErrTargetOutOfScope)
		}

		bound, matchedRule, err := s.resolveDesktopTargetBinding(
			ctx, eng, dDrv, goal.ID, prop.GoalRevision, prop.DriverID, prop.DriverVersion,
			prop.Target, normWID, wantCtxID, prop.RequiredScope,
		)
		if err != nil {
			return err
		}

		needControls := prop.Action == interaction.ActionClick ||
			prop.Action == interaction.ActionInput ||
			hasDesktopControlQuery(prop.Control)
		_, liveSnap, _, err := dDrv.VerifyBindingLive(ctx, desktop.VerifyBindingRequest{
			GoalID:          goal.ID,
			Target:          prop.Target,
			RequiredScope:   prop.RequiredScope,
			IncludeControls: needControls,
		})
		if err != nil {
			return err
		}

		titlePrefix := strings.TrimSpace(matchedRule.WindowTitlePrefix)
		if titlePrefix != "" && !strings.HasPrefix(liveSnap.WindowTitle, titlePrefix) {
			return fmt.Errorf("%w: 原生窗口当前实测标题已偏离授权前缀", interaction.ErrContextDrifted)
		}
		if prop.Action == interaction.ActionScreenshot {
			if liveSnap.Obscured {
				return fmt.Errorf("%w: 目标窗口被上方窗口遮挡，拒绝批准局部截图", interaction.ErrContextDrifted)
			}
			if err := desktop.ValidateRegionInWindow(prop.NormalizedParams.Region, liveSnap.Bounds); err != nil {
				return err
			}
		}
		if prop.Action == interaction.ActionClick || prop.Action == interaction.ActionInput {
			if liveSnap.Obscured {
				return fmt.Errorf("%w: 目标窗口被上方窗口遮挡，拒绝批准交互操作", interaction.ErrContextDrifted)
			}
			if !liveSnap.Focused {
				return fmt.Errorf("%w: 目标窗口当前失焦或已切换前台，拒绝批准交互注入", interaction.ErrContextDrifted)
			}
		}
		if needControls {
			ctrl, ok, reason := desktop.MatchControl(prop.Control, liveSnap.Controls)
			if !ok {
				return fmt.Errorf("%w: 目标控件定位失败：%s", interaction.ErrContextDrifted, reason)
			}
			sens, unknown, sReason := desktop.ClassifyControlSensitivity(prop.Control, ctrl)
			if sens {
				return fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, sReason)
			}
			if unknown {
				return fmt.Errorf("%w: %s", interaction.ErrContextDrifted, sReason)
			}
			if !desktop.ControlWithinWindow(ctrl.Bounds, liveSnap.Bounds) {
				return fmt.Errorf("%w: 目标控件几何边界越出目标窗口", interaction.ErrContextDrifted)
			}
			if len(bound.AllowedControls) > 0 && !slices.Contains(bound.AllowedControls, ctrl.ControlID) {
				return fmt.Errorf("%w: 目标控件不在受信绑定白名单内", interaction.ErrTargetOutOfScope)
			}
		}
	}
	return nil
}

// resolveDesktopTargetBinding 在当前后台实例的受信窗口绑定表与权威持久化授权间交叉核验，
// 仅当目标窗口在当前进程有唯一未撤销绑定、应用与进程一致、且对应目标修订存在有效未过期授权与所需 scope 时放行。
func (s *Service) resolveDesktopTargetBinding(
	ctx context.Context,
	eng *interaction.Engine,
	dDrv *desktop.Driver,
	goalID string,
	goalRevStr string,
	driverID string,
	driverVersion string,
	target interaction.TargetRef,
	normWID string,
	wantCtxID string,
	reqScope interaction.Scope,
) (desktop.WindowBinding, interaction.TargetScopeRule, error) {
	h := s.driverHost()
	if h == nil || dDrv == nil {
		return desktop.WindowBinding{}, interaction.TargetScopeRule{}, interaction.ErrDriverUnavailable
	}

	bindings := dDrv.ListBindings(goalID)
	var matchedBindings []desktop.WindowBinding
	for _, b := range bindings {
		if b.WindowID == normWID || b.ContextID == wantCtxID {
			matchedBindings = append(matchedBindings, b)
		}
	}
	if len(matchedBindings) > 1 {
		return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 目标窗口存在多个重复绑定上下文，拒绝操作", interaction.ErrContextDrifted)
	}

	var bound *desktop.WindowBinding
	if len(matchedBindings) == 1 {
		b := matchedBindings[0]
		bound = &b
		if b.ContextID != wantCtxID || b.WindowID != normWID || b.ProcessID <= 0 {
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 目标窗口与受信绑定上下文身份不符", interaction.ErrTargetOutOfScope)
		}
		if !strings.EqualFold(strings.TrimSpace(target.AppID), b.AppID) {
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 桌面提案 app_id 与受信绑定窗口不一致", interaction.ErrTargetOutOfScope)
		}
		if target.ProcessID > 0 && target.ProcessID != b.ProcessID {
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 桌面提案 process_id 与受信绑定窗口进程不一致", interaction.ErrTargetOutOfScope)
		}
	}

	if eng == nil {
		return desktop.WindowBinding{}, interaction.TargetScopeRule{}, interaction.ErrDriverUnavailable
	}
	grants, err := eng.ListGrants(ctx, s.userInteractionCaller(ctx), goalID)
	if err != nil {
		return desktop.WindowBinding{}, interaction.TargetScopeRule{}, err
	}

	subject := s.interactionSubject()
	projectID := s.boardWorkspaceID()
	now := h.now()
	var (
		matchedGrant       *interaction.Grant
		matchedRule        interaction.TargetScopeRule
		seenTargetMismatch bool
		seenRevisionDrift  bool
		seenExpired        bool
		seenRevoked        bool
		seenScopeDenied    bool
		seenDriverVerDrift bool
	)

	for i := range grants {
		g := grants[i]
		if g.GoalID != goalID || g.ProjectID != projectID || g.Subject != subject || g.DriverID != driverID {
			continue
		}
		rule, foundWindowRule := findDesktopWindowRule(g.AllowedTargets, normWID)
		if !foundWindowRule {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(target.AppID), rule.AppID) {
			seenTargetMismatch = true
			continue
		}
		if rule.ProcessID > 0 && target.ProcessID > 0 && target.ProcessID != rule.ProcessID {
			seenTargetMismatch = true
			continue
		}
		if bound != nil && rule.ProcessID > 0 && rule.ProcessID != bound.ProcessID {
			seenTargetMismatch = true
			continue
		}
		if g.DriverVersion != "" && driverVersion != "" && g.DriverVersion != driverVersion {
			seenDriverVerDrift = true
			continue
		}
		hasScope := slices.Contains(g.Scopes, reqScope)
		if g.Status == interaction.GrantRevoked {
			if hasScope {
				seenRevoked = true
			}
			continue
		}
		if g.Status == interaction.GrantExpired || !now.Before(g.ExpiresAt) {
			if hasScope {
				seenExpired = true
			}
			continue
		}
		if g.GoalRevision != goalRevStr {
			if hasScope {
				seenRevisionDrift = true
			}
			continue
		}
		if !h.hasActiveDesktopGrantRef(g.GrantID, goalID, goalRevStr, wantCtxID, now) {
			if hasScope {
				seenRevoked = true
			}
			continue
		}
		if !hasScope {
			seenScopeDenied = true
			continue
		}
		matchedGrant = &g
		matchedRule = rule
		break
	}

	if matchedGrant == nil {
		if seenExpired && bound != nil {
			s.syncExpiredDesktopBinding(goalID, goalRevStr, wantCtxID, dDrv)
		}
		switch {
		case seenTargetMismatch:
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 目标窗口身份与受信授权不一致", interaction.ErrTargetOutOfScope)
		case seenRevisionDrift:
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 原生窗口授权绑定于过时目标修订，请刷新后重新选窗授权", interaction.ErrRevisionConflict)
		case seenExpired:
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 原生窗口所需权限授权已过期，请重新选窗授权", interaction.ErrGrantExpired)
		case seenRevoked || (bound != nil && bound.Revoked):
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 原生窗口绑定或授权已撤销（重启或撤权后需重新选窗授权）", interaction.ErrPermissionRevoked)
		case seenScopeDenied:
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 当前绑定窗口缺少执行该动作所需的独立权限作用域 %s", interaction.ErrScopeDenied, reqScope)
		case seenDriverVerDrift:
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 授权绑定的桌面驱动版本与提案不一致", interaction.ErrDriverMismatch)
		default:
			return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 目标原生窗口 %s 尚未在当前后台完成受信选窗绑定", interaction.ErrTargetOutOfScope, normWID)
		}
	}

	if bound == nil {
		return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 当前后台实例中未找到有效的原生窗口绑定（重启后需重新选窗授权）", interaction.ErrPermissionRevoked)
	}
	if bound.Revoked {
		return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 原生窗口绑定已撤销", interaction.ErrPermissionRevoked)
	}
	if !slices.Contains(bound.GrantedScopes, reqScope) {
		return desktop.WindowBinding{}, interaction.TargetScopeRule{}, fmt.Errorf("%w: 当前原生窗口绑定缺少所需权限作用域 %s", interaction.ErrScopeDenied, reqScope)
	}
	return *bound, matchedRule, nil
}

func findDesktopWindowRule(rules []interaction.TargetScopeRule, normWID string) (interaction.TargetScopeRule, bool) {
	for _, r := range rules {
		if r.Kind != interaction.TargetWindow {
			continue
		}
		rw, err := desktop.NormalizeWindowID(r.WindowID)
		if err == nil && rw == normWID {
			return r, true
		}
	}
	return interaction.TargetScopeRule{}, false
}

func hasDesktopControlQuery(c interaction.ControlRef) bool {
	return strings.TrimSpace(c.ControlID) != "" ||
		strings.TrimSpace(c.Locator) != "" ||
		strings.TrimSpace(c.Label) != ""
}

func (s *Service) syncExpiredDesktopBinding(goalID, goalRevStr, contextID string, dDrv *desktop.Driver) {
	h := s.driverHost()
	if h == nil || dDrv == nil {
		return
	}
	now := h.now()
	h.mu.Lock()
	var expiredScopes []interaction.Scope
	for grantID, refs := range h.desktopGrantBindings {
		allExpired := len(refs) > 0
		for _, ref := range refs {
			if ref.ExpiresAt.IsZero() || now.Before(ref.ExpiresAt) {
				allExpired = false
				continue
			}
			if ref.GoalID == goalID && ref.ContextID == contextID {
				expiredScopes = append(expiredScopes, ref.Scopes...)
			}
		}
		if allExpired {
			delete(h.desktopGrantBindings, grantID)
		}
	}
	remaining := h.activeDesktopScopesForContextLocked(goalID, goalRevStr, contextID, now)
	h.mu.Unlock()

	if len(expiredScopes) == 0 {
		return
	}
	if len(remaining) == 0 {
		_ = dDrv.RevokeBinding(goalID, contextID, "原生窗口授权已过期")
		return
	}
	for _, sc := range expiredScopes {
		if !slices.Contains(remaining, sc) {
			_ = dDrv.RevokeScope(goalID, contextID, sc, "原生窗口权限作用域已过期")
		}
	}
}

func (s *Service) activeBoundTargetsForGoal(goal goalbook.Goal, grants []interaction.Grant) []uiprotocol.InteractionTargetRef {
	if goal.Status != goalbook.GoalActive {
		return nil
	}
	h := s.driverHost()
	if h == nil {
		return nil
	}
	h.mu.Lock()
	dDrv := h.desktopDriver
	h.mu.Unlock()
	if dDrv == nil {
		return nil
	}

	deskID := dDrv.Descriptor().ID
	wantRev := strconv.FormatUint(goal.Revision, 10)
	now := h.now()
	activeCtxs := map[string]bool{}
	for _, g := range grants {
		if g.Status != interaction.GrantActive || g.DriverID != deskID || g.GoalRevision != wantRev || !now.Before(g.ExpiresAt) {
			continue
		}
		for _, r := range g.AllowedTargets {
			if r.Kind != interaction.TargetWindow || strings.TrimSpace(r.WindowID) == "" {
				continue
			}
			ctxID, err := DesktopWindowContextID(goal.ID, r.WindowID)
			if err != nil {
				continue
			}
			if h.hasActiveDesktopGrantRef(g.GrantID, goal.ID, wantRev, ctxID, now) {
				activeCtxs[ctxID] = true
			}
		}
	}
	if len(activeCtxs) == 0 {
		return nil
	}

	bindings := dDrv.ListBindings(goal.ID)
	out := make([]uiprotocol.InteractionTargetRef, 0, len(activeCtxs))
	for _, b := range bindings {
		if b.Revoked || !activeCtxs[b.ContextID] {
			continue
		}
		obsRef := b.InitialObservation
		if cur, ok := dDrv.CurrentObservation(goal.ID, b.ContextID); ok {
			obsRef = cur
		}
		out = append(out, uiprotocol.InteractionTargetRef{
			Kind:           uiprotocol.InteractionTargetWindow,
			ContextID:      b.ContextID,
			AppID:          b.AppID,
			ProcessID:      b.ProcessID,
			WindowID:       b.WindowID,
			WindowTitle:    b.WindowTitle,
			ObservationRef: fromInteractionObservationRef(obsRef),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ContextID < out[j].ContextID
	})
	if len(out) == 0 {
		return nil
	}
	return out
}

func (h *interactionDriverHost) hasActiveDesktopGrantRef(grantID, goalID, goalRev, contextID string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	refs := h.desktopGrantBindings[grantID]
	for _, ref := range refs {
		if ref.GoalID != goalID || ref.ContextID != contextID {
			continue
		}
		if goalRev != "" && ref.GoalRevision != "" && ref.GoalRevision != goalRev {
			continue
		}
		if !ref.ExpiresAt.IsZero() && !now.Before(ref.ExpiresAt) {
			continue
		}
		return true
	}
	return false
}

func (h *interactionDriverHost) activeDesktopScopesForContext(goalID, goalRev, contextID string) []interaction.Scope {
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activeDesktopScopesForContextLocked(goalID, goalRev, contextID, now)
}

func (h *interactionDriverHost) activeDesktopScopesForContextLocked(goalID, goalRev, contextID string, now time.Time) []interaction.Scope {
	seen := map[interaction.Scope]bool{}
	var out []interaction.Scope
	for _, refs := range h.desktopGrantBindings {
		for _, ref := range refs {
			if ref.GoalID != goalID || ref.ContextID != contextID {
				continue
			}
			if goalRev != "" && ref.GoalRevision != "" && ref.GoalRevision != goalRev {
				continue
			}
			if !ref.ExpiresAt.IsZero() && !now.Before(ref.ExpiresAt) {
				continue
			}
			for _, sc := range ref.Scopes {
				if !seen[sc] {
					seen[sc] = true
					out = append(out, sc)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func mergeInteractionScopes(existing, incoming []interaction.Scope) (merged []interaction.Scope, added []interaction.Scope) {
	seen := make(map[interaction.Scope]bool, len(existing)+len(incoming))
	for _, sc := range existing {
		if !seen[sc] {
			seen[sc] = true
			merged = append(merged, sc)
		}
	}
	for _, sc := range incoming {
		if !seen[sc] {
			seen[sc] = true
			merged = append(merged, sc)
			added = append(added, sc)
		}
	}
	slices.Sort(merged)
	slices.Sort(added)
	return merged, added
}

func ensureDriverUsableInEngine(eng *interaction.Engine, driverID string) error {
	if eng == nil {
		return interaction.ErrDriverUnavailable
	}
	for _, st := range eng.ListDrivers() {
		if st.Descriptor.ID == driverID {
			if !st.Enabled {
				return fmt.Errorf("%w: 驱动 %q 已停用", interaction.ErrDriverDisabled, driverID)
			}
			if !st.Available {
				return fmt.Errorf("%w: 驱动 %q 当前不可用", interaction.ErrDriverUnavailable, driverID)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: 驱动 %q 未登记", interaction.ErrDriverUnavailable, driverID)
}
