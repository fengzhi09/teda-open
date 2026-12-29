package backendlaunch

// 受管共享后台的发现、核对与复用。
//
// 本文件只读取用户私有数据目录中由本应用登记的 config.yaml 与 connection.json，
// 不从工程目录加载配置或执行文件，也不接受 HTTP 参数作为受信路径。工程根先经
// 符号链接解析并绝对化，再生成与后台 boardWorkspaceID 一致的稳定摘要，从而把
// 当前工程唯一绑定到用户专属目录下的一份受管配置。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"teda/internal/l2config"
	"teda/internal/privatepath"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	// DefaultManagedReadyTimeout 是等待受管后台报告就绪的期限；只用于启动服务。
	DefaultManagedReadyTimeout = 30 * time.Second
	// DefaultManagedProbeTimeout 是判断受管端口是否有进程监听的期限。
	DefaultManagedProbeTimeout = 500 * time.Millisecond
	// DefaultManagedHandshakeTimeout 是受管服务能力握手的期限。
	DefaultManagedHandshakeTimeout = 5 * time.Second
	// DefaultManagedLockTimeout 是等待其他启动者释放文件锁的期限。
	DefaultManagedLockTimeout = 10 * time.Second

	managedDataApp       = "teda"
	managedDataSection   = "managed"
	managedConfigFile    = "config.yaml"
	managedConnectionExt = "connection.json"
	managedLockName      = "backend.lock"
	managedStdoutName    = "backend.stdout.log"
	managedStderrName    = "backend.stderr.log"
	managedMaxFailure    = 64 << 10
)

var (
	// ErrNoManagedConfig 表示当前工程没有已登记的受管服务配置；调用方应保留普通入口。
	ErrNoManagedConfig = errors.New("当前工程没有已登记的受管服务配置")
	// ErrManagedNotRunning 表示受管配置有效但服务未运行；ConnectManaged 会尝试拉起。
	ErrManagedNotRunning = errors.New("受管服务已登记但尚未运行")
)

// ManagedPaths 是当前工程在用户私有数据目录中的受管服务位置。
// 所有字段都是绝对路径；Root 已解析符号链接，WorkspaceID 与后台 boardWorkspaceID 一致。
type ManagedPaths struct {
	Root           string
	WorkspaceID    string
	DataRoot       string
	ManagedRoot    string
	Dir            string
	ConfigPath     string
	ConnectionPath string
	LockPath       string
	StdoutPath     string
	StderrPath     string
}

// ManagedConnectOptions 是发现、复用或拉起受管服务的可选参数。
type ManagedConnectOptions struct {
	// Root 是工程根；为空时取当前目录。
	Root string
	// Binary 是显式受信的后台可执行文件绝对路径；为空时用同级 teda-backend 或 TEDA_BACKEND_BINARY。
	Binary string
	// ReadyTimeout 只约束启动服务等待就绪，不约束任何目标执行。
	ReadyTimeout time.Duration
	// ProbeTimeout 是判断端口是否有进程监听的期限。
	ProbeTimeout time.Duration
	// HandshakeTimeout 是能力握手的期限。
	HandshakeTimeout time.Duration
	// LockTimeout 是等待并发启动者释放文件锁的期限。
	LockTimeout time.Duration
	// AdviserSandbox 可选：拉起受管后台时显式传递的受信顾问沙箱与工具边界策略（绝不含令牌或代理凭据）。
	AdviserSandbox *AdviserSandboxOptions
}

// ManagedHandle 是一次受管服务连接。Release 只释放本地资源，不终止共享后台。
type ManagedHandle struct {
	Paths      ManagedPaths
	Config     *l2config.Config
	Client     *uiclient.Client
	Caps       uiprotocol.CapabilitiesOut
	InstanceID string
	Started    bool
	// Prepared 仅由 PrepareManaged 填写，说明本次自动准备登记与验收的实际状态；其他入口为 nil。
	Prepared *PreparedInfo

	conn    l2config.Connection
	process *ManagedProcess
}

// LocateManaged 计算当前工程的受管服务确定路径；不创建文件，也不读取工程内容。
// 后续初始化器用 EnsureManagedDir 创建私有目录后，把 config.yaml 与 connection.json 写到该目录。
func LocateManaged(root string) (ManagedPaths, error) {
	var paths ManagedPaths
	real, err := canonicalRoot(rootOrCwd(root))
	if err != nil {
		return paths, err
	}
	data, err := managedDataRoot()
	if err != nil {
		return paths, err
	}
	id, err := WorkspaceID(real)
	if err != nil {
		return paths, err
	}
	dataRoot := filepath.Join(data, managedDataApp)
	managedRoot := filepath.Join(dataRoot, managedDataSection)
	dir := filepath.Join(managedRoot, id)
	return ManagedPaths{
		Root:           real,
		WorkspaceID:    id,
		DataRoot:       dataRoot,
		ManagedRoot:    managedRoot,
		Dir:            dir,
		ConfigPath:     filepath.Join(dir, managedConfigFile),
		ConnectionPath: filepath.Join(dir, managedConnectionExt),
		LockPath:       filepath.Join(dir, managedLockName),
		StdoutPath:     filepath.Join(dir, managedStdoutName),
		StderrPath:     filepath.Join(dir, managedStderrName),
	}, nil
}

// WorkspaceID 返回与后台 boardWorkspaceID 一致的工程摘要：ws- 加 sha256(规范路径)前 16 字节的 hex。
func WorkspaceID(root string) (string, error) {
	real, err := canonicalRoot(root)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(real))
	return "ws-" + hex.EncodeToString(sum[:16]), nil
}

// EnsureManagedDir 创建并校验受管服务的私有目录。初始化器在写入 config.yaml 前调用；
// 已存在但权限过宽、属于符号链接或其他用户时拒绝，不自动放宽。
func EnsureManagedDir(paths ManagedPaths) error {
	for _, dir := range []string{paths.DataRoot, paths.ManagedRoot, paths.Dir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return errors.New("无法创建受管服务目录")
		}
	}
	// DataRoot 与 goalbook、history 等既有组件共享，可能是既有 0755 目录；只强约束
	// managed 根与单工程目录为当前用户私有。
	if err := checkPrivateDir(paths.ManagedRoot); err != nil {
		return err
	}
	return checkPrivateDir(paths.Dir)
}

// DiscoverManaged 只发现并核对已运行的受管服务，不启动任何进程。
// 没有登记配置时返回 ErrNoManagedConfig；配置有效但服务未运行时返回 ErrManagedNotRunning。
func DiscoverManaged(ctx context.Context, opt ManagedConnectOptions) (*ManagedHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	binding, err := loadManagedBinding(rootOrCwd(opt.Root))
	if err != nil {
		return nil, err
	}
	return discoverBinding(ctx, binding, opt)
}

// ConnectManaged 发现并复用已运行的受管服务；服务未运行时在文件锁保护下拉起一个
// 同级 teda-backend serve --config，并核对实例与工作区身份。调用方退出时只 Release，
// 不终止共享后台；显式 --backend/--backend-config 不经过本函数。
//
// 登记端口已有进程监听却无法核实身份时（凭据不符、实例不符或响应缺少工作区身份），
// 本函数明确失败：不更换服务、不启动新后台、不覆盖连接登记，也不终止原监听者。
// 只有登记端口确实无人监听时才自动拉起。
func ConnectManaged(ctx context.Context, opt ManagedConnectOptions) (*ManagedHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opt.AdviserSandbox != nil {
		if err := opt.AdviserSandbox.Validate(); err != nil {
			return nil, err
		}
	}
	root := rootOrCwd(opt.Root)
	binding, err := loadManagedBinding(root)
	if err != nil {
		return nil, err
	}
	handle, err := discoverBinding(ctx, binding, opt)
	if err == nil {
		return handle, nil
	}
	// 端口仍在监听却无法核实身份：它可能属于其他实例或仍在启动，归属不明。
	// 此时不得拉起第二个后台，也不得改动连接登记或终止原监听者，只如实失败。
	if !errors.Is(err, ErrManagedNotRunning) {
		return nil, err
	}

	lock, err := acquireManagedLock(ctx, binding.paths.LockPath, durationOr(opt.LockTimeout, DefaultManagedLockTimeout))
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Release() }()

	// 拿到锁后重新读取：另一个调用者可能已经完成启动，也可能改动了配置或连接文件。
	binding, err = loadManagedBinding(root)
	if err != nil {
		return nil, err
	}
	handle, err = discoverBinding(ctx, binding, opt)
	if err == nil {
		return handle, nil
	}
	// 锁内再次发现时端口已被其他进程占用且身份无法核实，同样不得拉起或覆盖登记。
	if !errors.Is(err, ErrManagedNotRunning) {
		return nil, err
	}

	if opt.AdviserSandbox != nil {
		if err := opt.AdviserSandbox.Validate(); err != nil {
			return nil, err
		}
	} else if err := validateAdviserSandboxEnv(os.Getenv); err != nil {
		return nil, err
	}
	proc, instance, baseURL, err := launchManaged(ctx, managedLaunchSpec{
		paths:          binding.paths,
		conn:           binding.conn,
		binary:         opt.Binary,
		readyTimeout:   durationOr(opt.ReadyTimeout, DefaultManagedReadyTimeout),
		adviserSandbox: opt.AdviserSandbox,
	})
	if err != nil {
		return nil, err
	}
	client, caps, err := handshakeManaged(ctx, baseURL, binding.conn.Token, instance,
		durationOr(opt.HandshakeTimeout, DefaultManagedHandshakeTimeout))
	if err != nil {
		_ = proc.Kill()
		proc.removeLogs()
		return nil, err
	}
	if err := verifyManagedCaps(&caps, binding, instance); err != nil {
		_ = proc.Kill()
		proc.removeLogs()
		return nil, err
	}
	proc.instanceID = instance
	return &ManagedHandle{
		Paths: binding.paths, Config: binding.cfg, Client: client, Caps: caps,
		InstanceID: instance, Started: true, conn: binding.conn, process: proc,
	}, nil
}

// Release 释放本地句柄；不终止共享后台。重复调用安全。
func (h *ManagedHandle) Release() error {
	if h == nil || h.process == nil {
		return nil
	}
	proc := h.process
	h.process = nil
	return proc.Release()
}

// Format 让任何格式化动词都不输出连接凭据。
func (h *ManagedHandle) Format(f fmt.State, _ rune) {
	if h == nil {
		fmt.Fprint(f, "backendlaunch.ManagedHandle{<nil>}")
		return
	}
	fmt.Fprintf(f, "backendlaunch.ManagedHandle{InstanceID:%s WorkspaceID:%s Started:%t}",
		h.InstanceID, h.Paths.WorkspaceID, h.Started)
}

// GoString 让 %#v 同样不输出凭据。
func (h *ManagedHandle) GoString() string { return fmt.Sprintf("%v", h) }

type managedBinding struct {
	paths ManagedPaths
	cfg   *l2config.Config
	conn  l2config.Connection
}

func discoverBinding(ctx context.Context, binding *managedBinding, opt ManagedConnectOptions) (*ManagedHandle, error) {
	if strings.TrimSpace(binding.conn.URL) == "" {
		return nil, ErrManagedNotRunning
	}
	if err := validateManagedURL(binding.conn.URL); err != nil {
		return nil, err
	}
	hostport := managedHostPort(binding.conn.URL)
	if !loopbackListening(hostport, durationOr(opt.ProbeTimeout, DefaultManagedProbeTimeout)) {
		return nil, ErrManagedNotRunning
	}
	// 端口已被占用时必须有可核实的受信实例身份；没有登记实例就无法判断监听者归属。
	if strings.TrimSpace(binding.conn.BackendInstanceID) == "" {
		return nil, &unverifiedManagedListener{cause: errors.New("连接文件没有登记后台实例标识")}
	}
	client, caps, err := handshakeManaged(ctx, binding.conn.URL, binding.conn.Token, binding.conn.BackendInstanceID,
		durationOr(opt.HandshakeTimeout, DefaultManagedHandshakeTimeout))
	if err != nil {
		return nil, &unverifiedManagedListener{cause: err}
	}
	if err := verifyManagedCaps(&caps, binding, binding.conn.BackendInstanceID); err != nil {
		return nil, err
	}
	return &ManagedHandle{
		Paths: binding.paths, Config: binding.cfg, Client: client, Caps: caps,
		InstanceID: caps.InstanceID, Started: false, conn: binding.conn,
	}, nil
}

// unverifiedManagedListener 表示登记端口有进程监听，但无法核实它就是连接文件固定的受管实例：
// 凭据被拒绝、实例标识不符或响应不合规。监听者归属不明，调用方必须明确失败，
// 不得更换服务、启动新后台、覆盖连接登记或终止原监听者。
type unverifiedManagedListener struct{ cause error }

func (e *unverifiedManagedListener) Error() string {
	return "受管连接登记的端口已有服务在监听，但无法核实其身份，已停止连接：" + e.cause.Error()
}

func (e *unverifiedManagedListener) Unwrap() error { return e.cause }

func isUnverifiedManagedListener(err error) bool {
	var unverified *unverifiedManagedListener
	return errors.As(err, &unverified)
}

func loadManagedBinding(root string) (*managedBinding, error) {
	paths, err := LocateManaged(root)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(paths.ConfigPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoManagedConfig
		}
		return nil, errors.New("无法检查受管配置文件")
	}
	if err := checkPrivateDir(paths.ManagedRoot); err != nil {
		return nil, err
	}
	if err := checkPrivateDir(paths.Dir); err != nil {
		return nil, err
	}
	if err := checkPrivateFile(paths.ConfigPath, "配置文件"); err != nil {
		return nil, err
	}
	cfg, err := l2config.Load(paths.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("受管配置不合法：%w", err)
	}
	if err := verifyManagedWorkspace(cfg, paths); err != nil {
		return nil, err
	}
	if err := checkPrivateFile(paths.ConnectionPath, "连接文件"); err != nil {
		return nil, err
	}
	conn, err := l2config.ReadConnection(paths.ConnectionPath)
	if err != nil {
		return nil, fmt.Errorf("受管连接文件不合法：%w", err)
	}
	if strings.TrimSpace(conn.URL) != "" {
		if err := validateManagedURL(conn.URL); err != nil {
			return nil, err
		}
	}
	return &managedBinding{paths: paths, cfg: cfg, conn: conn}, nil
}

// verifyManagedWorkspace 以配置内容核对当前工程，不按同名目录推断。
// 受管后台把 cfg.Workspaces[0].Path 作为固定工作区，因此只接受恰好登记当前工程的配置；
// 多工程配置不能由默认入口盲选首位。
func verifyManagedWorkspace(cfg *l2config.Config, paths ManagedPaths) error {
	if filepath.Clean(cfg.Base()) != filepath.Clean(paths.Dir) {
		return errors.New("受管配置不在当前工程的私有目录中")
	}
	if len(cfg.Workspaces) != 1 {
		return errors.New("受管配置必须且只能登记当前工程；多工程配置不能由默认入口猜测绑定")
	}
	real, err := canonicalRoot(cfg.Workspaces[0].Path)
	if err != nil {
		return errors.New("受管配置登记的工程无法解析")
	}
	if real != paths.Root {
		return errors.New("受管配置登记的工程与当前目录不一致")
	}
	return nil
}

// verifyManagedCaps 核对握手结果与当前受信身份及受管配置完全匹配；任何一项缺失或不符都拒绝自动连接与执行。
// instance 是连接登记或本进程拉起结果给出的受信实例标识；工作区身份必须由服务明确报告，
// 且同时等于当前工程摘要与受管配置解析出的工作区，不能按缺省或旧数据推断。
func verifyManagedCaps(caps *uiprotocol.CapabilitiesOut, binding *managedBinding, instance string) error {
	if caps == nil || strings.TrimSpace(caps.InstanceID) == "" {
		return errors.New("受管服务响应缺少实例标识")
	}
	if strings.TrimSpace(instance) == "" || caps.InstanceID != instance {
		return errors.New("受管服务响应的实例标识与连接登记不一致，已拒绝复用")
	}
	if caps.Workspace == nil {
		return errors.New("受管服务未报告工作区身份，已拒绝自动连接与执行")
	}
	if caps.Workspace.WorkspaceID != binding.paths.WorkspaceID {
		return errors.New("受管服务的工作区身份与当前工程不一致，已拒绝复用")
	}
	if configured := binding.cfg.ResolveWorkspace().ID; configured == "" || caps.Workspace.WorkspaceID != configured {
		return errors.New("受管服务的工作区身份与受管配置不一致，已拒绝复用")
	}
	if caps.Workspace.Status == uiprotocol.WorkspaceStatusAmbiguousLegacy {
		return errors.New("受管服务的工作区身份存在旧数据歧义，已拒绝复用")
	}
	switch caps.Workspace.Status {
	case uiprotocol.WorkspaceStatusExplicit, uiprotocol.WorkspaceStatusSingleProject:
	default:
		return errors.New("受管服务的工作区不是由受管配置显式固定的，已拒绝复用")
	}
	if caps.Workspace.ReadOnly {
		return errors.New("受管服务的工作区是只读的，已拒绝复用")
	}
	return nil
}

func handshakeManaged(ctx context.Context, baseURL, token, pin string, timeout time.Duration) (*uiclient.Client, uiprotocol.CapabilitiesOut, error) {
	probe, err := uiclient.New(uiclient.Config{URL: baseURL, Token: token, InstanceID: pin})
	if err != nil {
		return nil, uiprotocol.CapabilitiesOut{}, fmt.Errorf("受管连接配置不合法：%w", err)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var caps uiprotocol.CapabilitiesOut
	if err := probe.Call(callCtx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		return nil, caps, fmt.Errorf("受管服务握手失败：%w", err)
	}
	client, err := uiclient.New(uiclient.Config{URL: baseURL, Token: token, InstanceID: caps.InstanceID})
	if err != nil {
		return nil, caps, fmt.Errorf("无法固定受管服务实例：%w", err)
	}
	return client, caps, nil
}

func validateManagedURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.Opaque != "" ||
		u.RawPath != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" {
		return errors.New("受管连接地址不合法：只允许 http 回环地址")
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return errors.New("受管连接地址必须是回环字面 IP")
	}
	if _, err := strconv.Atoi(u.Port()); err != nil {
		return errors.New("受管连接地址缺少端口")
	}
	return nil
}

func managedHostPort(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return u.Host
}

func loopbackListening(hostport string, timeout time.Duration) bool {
	if hostport == "" {
		return false
	}
	conn, err := net.DialTimeout("tcp", hostport, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func canonicalRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New("工程根目录不能为空")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", errors.New("工程根目录无法解析")
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", errors.New("工程根目录不存在或无法解析")
	}
	real, err = filepath.Abs(real)
	if err != nil {
		return "", errors.New("工程根目录无法解析")
	}
	return filepath.Clean(real), nil
}

func managedDataRoot() (string, error) {
	if value := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); value != "" {
		if !filepath.IsAbs(value) {
			return "", errors.New("XDG_DATA_HOME 必须是绝对路径")
		}
		return filepath.Clean(value), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("无法确定用户数据目录")
	}
	return filepath.Join(home, ".local", "share"), nil
}

func rootOrCwd(root string) string {
	if strings.TrimSpace(root) != "" {
		return root
	}
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}

func checkPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("受管服务目录不存在或不可读")
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("受管服务目录必须是真实目录，不能是符号链接")
	}
	if !privatepath.Owned(path, info) {
		return errors.New("受管服务目录所有者不符或权限过宽，要求仅当前用户可访问")
	}
	return nil
}

func checkPrivateFile(path, role string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("受管%s不存在或不可读", role)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("受管%s必须是普通文件，不能是符号链接", role)
	}
	if !privatepath.Owned(path, info) {
		return fmt.Errorf("受管%s所有者不符或权限过宽，要求仅当前用户可读写", role)
	}
	return nil
}

func readBoundedFile(path string, limit int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, limit))
	return data
}
