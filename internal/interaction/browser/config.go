package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"teda/internal/feedback"
)

const (
	// DefaultDriverID 是注册到动作引擎的默认浏览器驱动标识。
	DefaultDriverID = "browser-playwright"
	// DriverVersion 是当前浏览器驱动契约版本。
	DriverVersion = "0.6.0"

	defaultViewportWidth  = 1280
	defaultViewportHeight = 800
	defaultStartTimeout   = 20 * time.Second
	defaultActionTimeout  = 15 * time.Second
	defaultStopTimeout    = 5 * time.Second
	defaultMaxReadBytes   = 16 * 1024
	maxAllowedReadBytes   = 64 * 1024
	maxAllowedInputLen    = 4096
)

// Config 配置受控浏览器驱动的运行时参数与安全边界。
type Config struct {
	// DriverID 为驱动登记标识，默认 DefaultDriverID。
	DriverID string
	// PythonPath 为 Python3 解释器路径，留空时自动探测 python3。
	PythonPath string
	// WorkDir 为受限子进程临时隔离根目录，留空时在 os.TempDir() 下创建私有目录。
	WorkDir string
	// PlaywrightBrowsersPath 可选指定 Playwright 浏览器缓存目录；留空时自动解析。
	PlaywrightBrowsersPath string
	// Headless 控制是否以无头模式运行 Chromium，默认 true。
	Headless *bool
	// LoopbackOnly 若为 true，仅允许访问本地回环地址（127.0.0.1 / localhost / [::1]）。
	LoopbackOnly bool
	// AllowedOrigins 可选静态站点来源白名单（格式如 "http://127.0.0.1:8080"）；
	// 非空时，所有目标必须同时命中白名单且与 Target.SiteOrigin 严格一致。
	AllowedOrigins []string
	// AllowOriginFn 可选动态来源白名单检查（如服务端受控独立副本预览回环端口）。
	AllowOriginFn func(origin string) bool
	// ViewportWidth 与 ViewportHeight 为隔离浏览器上下文视口尺寸。
	ViewportWidth  int
	ViewportHeight int
	// StartTimeout 为启动独立浏览器工作进程超时，默认 20 秒。
	StartTimeout time.Duration
	// DefaultActionTimeout 为未指定 ActionParams.TimeoutMS 时的单次操作超时，默认 15 秒。
	DefaultActionTimeout time.Duration
	// StopTimeout 为优雅停止工作进程等待超时，超时后强制终止进程组，默认 5 秒。
	StopTimeout time.Duration
	// Now 为可选时钟注入，默认使用 time.Now。
	Now func() time.Time
}

func (c Config) normalized() Config {
	out := c
	if strings.TrimSpace(out.DriverID) == "" {
		out.DriverID = DefaultDriverID
	}
	if out.ViewportWidth <= 0 {
		out.ViewportWidth = defaultViewportWidth
	}
	if out.ViewportHeight <= 0 {
		out.ViewportHeight = defaultViewportHeight
	}
	if out.StartTimeout <= 0 {
		out.StartTimeout = defaultStartTimeout
	}
	if out.DefaultActionTimeout <= 0 {
		out.DefaultActionTimeout = defaultActionTimeout
	}
	if out.StopTimeout <= 0 {
		out.StopTimeout = defaultStopTimeout
	}
	if out.Now == nil {
		out.Now = time.Now
	}
	if out.Headless == nil {
		h := true
		out.Headless = &h
	}
	return out
}

func (c Config) headless() bool {
	if c.Headless == nil {
		return true
	}
	return *c.Headless
}

// Availability 报告当前宿主运行受控浏览器驱动的可用性与前置条件检查结果。
type Availability struct {
	Available               bool     `json:"available"`
	Platform                string   `json:"platform"`
	PlatformSupported       bool     `json:"platform_supported"`
	PythonPath              string   `json:"python_path,omitempty"`
	PythonVersion           string   `json:"python_version,omitempty"`
	PlaywrightVersion       string   `json:"playwright_version,omitempty"`
	RouteWebSocketSupported bool     `json:"route_web_socket_supported"`
	ChromiumPath            string   `json:"chromium_path,omitempty"`
	ChromiumVersion         string   `json:"chromium_version,omitempty"`
	UserSitePath            string   `json:"user_site_path,omitempty"`
	BrowsersPath            string   `json:"browsers_path,omitempty"`
	MissingPrereqs          []string `json:"missing_prereqs,omitempty"`
	Reason                  string   `json:"reason,omitempty"`
}

// Metrics 记录浏览器驱动启动、动作、停止耗时与安全拦截计数。
type Metrics struct {
	StartCount   int64 `json:"start_count"`
	LastStartMS  int64 `json:"last_start_ms"`
	MaxStartMS   int64 `json:"max_start_ms"`
	ActionCount  int64 `json:"action_count"`
	LastActionMS int64 `json:"last_action_ms"`
	MaxActionMS  int64 `json:"max_action_ms"`
	StopCount    int64 `json:"stop_count"`
	LastStopMS   int64 `json:"last_stop_ms"`
	MaxStopMS    int64 `json:"max_stop_ms"`
	ActiveGoals  int   `json:"active_goals"`
	// BlockedRequests 为越界请求拦截总数，恒等于 BlockedNetworkRequests + BlockedPolicyRequests。
	BlockedRequests int64 `json:"blocked_requests"`
	// BlockedNetworkRequests 统计浏览器路由/WebSocket 拦截层实际阻断的越界网络请求数。
	BlockedNetworkRequests int64 `json:"blocked_network_requests"`
	// BlockedPolicyRequests 统计本地策略层（未发起网络请求或上下文/静态检查阶段）拒绝的越界请求数。
	BlockedPolicyRequests int64 `json:"blocked_policy_requests"`
	BlockedPopups         int64 `json:"blocked_popups"`
	BlockedDownloads      int64 `json:"blocked_downloads"`
	BlockedUploads        int64 `json:"blocked_uploads"`
	BlockedSensitive      int64 `json:"blocked_sensitive"`
	BlockedCredentials    int64 `json:"blocked_credentials"`
	BlockedSubmits        int64 `json:"blocked_submits"`
}

// isPlatformSupported 检查当前操作系统和架构是否支持本驱动。
func isPlatformSupported(goos, goarch string) bool {
	switch goos {
	case "linux", "darwin", "windows":
		return goarch == "amd64" || goarch == "arm64"
	default:
		return false
	}
}

const probePythonSnippet = `
import inspect, json, os, site, sys
out = {
    "python_version": "%d.%d.%d" % sys.version_info[:3],
    "user_site": "",
    "playwright_version": "",
    "chromium_path": "",
    "browsers_path": os.environ.get("PLAYWRIGHT_BROWSERS_PATH", ""),
    "route_web_socket_supported": False,
    "route_web_socket_error": "",
    "error": "",
}
def _check_ws_hook(cls, fn, label):
    if cls is None or not callable(fn):
        return False, label + " 缺少可用的 route_web_socket 钩子"
    try:
        sig = inspect.signature(fn)
        if isinstance(cls, type):
            try:
                sig.bind(object(), "**/*", lambda _ws: None)
            except TypeError:
                sig.bind("**/*", lambda _ws: None)
        else:
            sig.bind("**/*", lambda _ws: None)
    except ValueError:
        pass
    except TypeError as exc:
        return False, label + ".route_web_socket 签名不兼容: " + str(exc)
    return True, ""
try:
    out["user_site"] = site.getusersitepackages() or ""
except Exception:
    pass
try:
    import importlib.metadata as md
    import playwright
    import playwright.sync_api as sync_api
    pw_ver = getattr(playwright, "__version__", "") or ""
    if not pw_ver:
        try:
            pw_ver = md.version("playwright")
        except Exception:
            pw_ver = "installed"
    out["playwright_version"] = pw_ver
    bc_cls = getattr(sync_api, "BrowserContext", None)
    ws_ok, ws_err = _check_ws_hook(bc_cls, getattr(bc_cls, "route_web_socket", None), "BrowserContext")
    if ws_ok:
        try:
            import playwright._impl._browser_context as impl_bc_mod
        except ImportError:
            impl_bc_mod = None
        if impl_bc_mod is not None:
            impl_bc_cls = getattr(impl_bc_mod, "BrowserContext", None)
            if impl_bc_cls is not None:
                ws_ok, ws_err = _check_ws_hook(
                    impl_bc_cls,
                    getattr(impl_bc_cls, "route_web_socket", None),
                    "底层 BrowserContext",
                )
    if ws_ok:
        ws_route_cls = getattr(sync_api, "WebSocketRoute", None)
        if ws_route_cls is not None:
            if not callable(getattr(ws_route_cls, "close", None)) or not callable(getattr(ws_route_cls, "connect_to_server", None)):
                ws_ok = False
                ws_err = "WebSocketRoute 缺少 close/connect_to_server 方法"
    out["route_web_socket_supported"] = bool(ws_ok)
    out["route_web_socket_error"] = ws_err
    sync_playwright = getattr(sync_api, "sync_playwright", None)
    if not callable(sync_playwright):
        raise RuntimeError("playwright.sync_api 缺少 sync_playwright")
    with sync_playwright() as p:
        exe = p.chromium.executable_path
        out["chromium_path"] = exe or ""
        if exe and not out["browsers_path"]:
            # 通常位于 <browsers_path>/chromium-XXXX/chrome-linux/chrome
            cur = os.path.dirname(exe)
            for _ in range(4):
                base = os.path.basename(cur)
                if base.startswith("chromium"):
                    out["browsers_path"] = os.path.dirname(cur)
                    break
                parent = os.path.dirname(cur)
                if parent == cur:
                    break
                cur = parent
except Exception as e:
    out["error"] = str(e)
print(json.dumps(out))
`

type probePayload struct {
	PythonVersion           string `json:"python_version"`
	UserSite                string `json:"user_site"`
	PlaywrightVersion       string `json:"playwright_version"`
	ChromiumPath            string `json:"chromium_path"`
	BrowsersPath            string `json:"browsers_path"`
	RouteWebSocketSupported bool   `json:"route_web_socket_supported"`
	RouteWebSocketError     string `json:"route_web_socket_error"`
	Error                   string `json:"error"`
}

// Probe 执行非侵入式运行环境探测，不启动用户浏览器、不访问外部网络。
func Probe(ctx context.Context, cfg Config) Availability {
	return probeForPlatform(ctx, cfg, runtime.GOOS, runtime.GOARCH)
}

func probeForPlatform(ctx context.Context, cfg Config, goos, goarch string) Availability {
	cfg = cfg.normalized()
	avail := Availability{
		Platform:          goos + "/" + goarch,
		PlatformSupported: isPlatformSupported(goos, goarch),
	}
	if !avail.PlatformSupported {
		avail.MissingPrereqs = []string{"supported_platform"}
		avail.Reason = fmt.Sprintf("当前平台 %s 暂不支持受控浏览器驱动（仅支持 linux/darwin/windows 的 amd64/arm64）", avail.Platform)
		return avail
	}

	pythonPath := strings.TrimSpace(cfg.PythonPath)
	if pythonPath == "" {
		found, err := exec.LookPath("python3")
		if err != nil {
			avail.MissingPrereqs = []string{"python3"}
			avail.Reason = "未检测到 python3 运行时，请先安装 Python 3 及 Playwright"
			return avail
		}
		pythonPath = found
	} else {
		if _, err := os.Stat(pythonPath); err != nil {
			avail.MissingPrereqs = []string{"python3"}
			avail.Reason = fmt.Sprintf("指定的 Python 解释器不可用: %v", err)
			return avail
		}
	}
	avail.PythonPath = pythonPath

	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, pythonPath, "-B", "-c", probePythonSnippet)
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return strings.EqualFold(key, feedback.HostConfigEnv)
	})
	if strings.TrimSpace(cfg.PlaywrightBrowsersPath) != "" {
		env = append(env, "PLAYWRIGHT_BROWSERS_PATH="+cfg.PlaywrightBrowsersPath)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		avail.MissingPrereqs = []string{"playwright", "chromium"}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		avail.Reason = fmt.Sprintf("探测 Python Playwright 环境失败: %s", truncateText(errMsg, 240))
		return avail
	}

	var parsed probePayload
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	rawLine := ""
	if len(lines) > 0 {
		rawLine = strings.TrimSpace(lines[len(lines)-1])
	}
	if err := json.Unmarshal([]byte(rawLine), &parsed); err != nil {
		avail.MissingPrereqs = []string{"playwright"}
		avail.Reason = fmt.Sprintf("解析 Playwright 探测结果失败: %v", err)
		return avail
	}

	avail.PythonVersion = parsed.PythonVersion
	avail.UserSitePath = parsed.UserSite
	avail.PlaywrightVersion = parsed.PlaywrightVersion
	avail.RouteWebSocketSupported = parsed.RouteWebSocketSupported
	avail.ChromiumPath = parsed.ChromiumPath
	avail.BrowsersPath = parsed.BrowsersPath
	if strings.TrimSpace(cfg.PlaywrightBrowsersPath) != "" {
		avail.BrowsersPath = cfg.PlaywrightBrowsersPath
	}

	if parsed.PlaywrightVersion == "" {
		avail.MissingPrereqs = append(avail.MissingPrereqs, "playwright")
	} else if !parsed.RouteWebSocketSupported {
		avail.MissingPrereqs = append(avail.MissingPrereqs, "BrowserContext.route_web_socket")
	}
	if parsed.ChromiumPath == "" {
		avail.MissingPrereqs = append(avail.MissingPrereqs, "chromium")
	} else if st, err := os.Stat(parsed.ChromiumPath); err != nil || st.IsDir() {
		avail.MissingPrereqs = append(avail.MissingPrereqs, "chromium")
	}
	if len(avail.MissingPrereqs) == 0 && strings.TrimSpace(parsed.Error) != "" {
		avail.MissingPrereqs = append(avail.MissingPrereqs, "playwright")
	}

	if len(avail.MissingPrereqs) > 0 {
		detail := strings.TrimSpace(parsed.Error)
		wsErr := strings.TrimSpace(parsed.RouteWebSocketError)
		if detail == "" {
			detail = wsErr
		} else if wsErr != "" && !strings.Contains(detail, wsErr) {
			detail += "; " + wsErr
		}
		if detail != "" {
			avail.Reason = fmt.Sprintf("缺少浏览器驱动前置条件(%s): %s", strings.Join(avail.MissingPrereqs, ", "), truncateText(detail, 240))
		} else if parsed.PlaywrightVersion != "" && !parsed.RouteWebSocketSupported {
			avail.Reason = fmt.Sprintf("缺少浏览器驱动前置条件(%s): 当前 Playwright 不支持 BrowserContext.route_web_socket，无法保证 WebSocket 同源隔离", strings.Join(avail.MissingPrereqs, ", "))
		} else {
			avail.Reason = fmt.Sprintf("缺少浏览器驱动前置条件: %s（请安装 Playwright Python 与 Chromium）", strings.Join(avail.MissingPrereqs, ", "))
		}
		return avail
	}

	if avail.BrowsersPath == "" && avail.ChromiumPath != "" {
		avail.BrowsersPath = filepath.Dir(filepath.Dir(filepath.Dir(avail.ChromiumPath)))
	}
	avail.Available = true
	return avail
}
