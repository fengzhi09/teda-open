package backendlaunch

// 未登记工程的同用户同工程共享临时后台发现、核验、拉起与持有者生命周期管理。
//
// 本文件仅在用户私有数据目录（<XDG_DATA_HOME>/teda/ephemeral/<workspaceID>/）中
// 维护当前工程专属的运行时互斥锁、持有者共享锁、服务存活排他锁与私有发现文件；
// 绝不写入用户工程目录，绝不创建受管 config.yaml，也绝不静默授权 L2 编码执行。
//
// 生命周期与安全不变量：
//   - 客户端加入前必须先以非阻塞 LOCK_SH 锁定 holders-<holderID>.lock，再核验
//     server-<holderID>.lock 仍被后端以 LOCK_EX 持有且回环 capabilities 握手与
//     实例/工作区/非受管能力完全匹配，彻底消除加入与排空退出的竞态；
//   - 首个客户端退出而仍有其他客户端持有 LOCK_SH 时后台继续存活；
//   - 最后持有者释放（或进程崩溃由内核自动回收 fd）时后台看门狗独占 LOCK_EX 并优雅退出与清理；
//   - 严防符号链接、权限过宽、非当前用户属主、非回环地址、跨工程端口及伪造发现文件。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"teda/internal/privatepath"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	// DefaultSharedEphemeralReadyTimeout 是等待共享临时后台报告就绪的期限。
	DefaultSharedEphemeralReadyTimeout = DefaultManagedReadyTimeout
	// DefaultSharedEphemeralProbeTimeout 是探测回环监听端口的期限。
	DefaultSharedEphemeralProbeTimeout = DefaultManagedProbeTimeout
	// DefaultSharedEphemeralHandshakeTimeout 是能力握手的期限。
	DefaultSharedEphemeralHandshakeTimeout = DefaultManagedHandshakeTimeout
	// DefaultSharedEphemeralLockTimeout 是等待并发启动者释放 runtime.lock 的期限。
	DefaultSharedEphemeralLockTimeout = DefaultManagedLockTimeout
	// DefaultSharedEphemeralDrainWaitTimeout 是等待排空中旧实例释放 server 锁的期限。
	DefaultSharedEphemeralDrainWaitTimeout = 5 * time.Second
	// DefaultSharedEphemeralReleaseTimeout 是最后持有者释放后等待后台优雅退出的期限。
	DefaultSharedEphemeralReleaseTimeout = DefaultStopTimeout

	sharedEphemeralSection         = "ephemeral"
	sharedEphemeralRuntimeLockName = "runtime.lock"
	sharedEphemeralDiscoveryName   = "connection.json"
	sharedEphemeralStdoutName      = "backend.stdout.log"
	sharedEphemeralStderrName      = "backend.stderr.log"
	sharedEphemeralMaxDiscovery    = 16 << 10
	sharedEphemeralPollTick        = 20 * time.Millisecond
)

var (
	// ErrSharedEphemeralNotRunning 表示当前工程没有可复用的运行中共享临时后台。
	ErrSharedEphemeralNotRunning = errors.New("当前工程没有运行中的未登记共享临时后台")

	sharedHolderIDPattern         = regexp.MustCompile(`^h-[0-9a-f]{16}$`)
	sharedHolderLockFileNameRegex = regexp.MustCompile(`^holders-(h-[0-9a-f]{16})\.lock$`)
	sharedServerLockFileNameRegex = regexp.MustCompile(`^server-(h-[0-9a-f]{16})\.lock$`)
)

// sharedDiscoveryRecord 与 cmd/teda-backend/shared_lifecycle.go 写入的私有发现文件严格同构。
type sharedDiscoveryRecord struct {
	URL                   string `json:"url"`
	Token                 string `json:"token"`
	BackendInstanceID     string `json:"backend_instance_id"`
	WorkspaceID           string `json:"workspace_id"`
	HolderID              string `json:"holder_id"`
	BoxLiteRegistrationID string `json:"boxlite_registration_id,omitempty"`
}

// SharedEphemeralPaths 是未登记工程在用户私有数据目录中的共享临时后台确定路径。
// 所有字段均为绝对路径；Root 已解析符号链接，WorkspaceID 与后台 WorkspaceID 一致。
type SharedEphemeralPaths struct {
	Root            string
	WorkspaceID     string
	DataRoot        string
	EphemeralRoot   string
	Dir             string
	RuntimeLockPath string
	DiscoveryPath   string
	StdoutPath      string
	StderrPath      string
}

// SharedEphemeralConnectOptions 是发现、复用或启动未登记共享临时后台的受信参数。
type SharedEphemeralConnectOptions struct {
	// Root 是工程根目录；为空时取当前工作目录。
	Root string
	// Binary 是显式受信的后台可执行文件绝对路径；为空时用同级 teda-backend 或 TEDA_BACKEND_BINARY。
	Binary string
	// L3ConfigPath 可选：显式指定 L3 独立模型或固定顾问配置文件路径（仅路径，不含凭据）。
	L3ConfigPath string
	// BoxLiteRegistration is the host-selected registration file for Web managed preparation.
	BoxLiteRegistration string
	// AdviserSandbox 可选：显式传递受信顾问沙箱与工具边界策略（绝不含令牌或代理凭据）。
	AdviserSandbox *AdviserSandboxOptions
	// ReadyTimeout、ProbeTimeout、HandshakeTimeout、LockTimeout、StopTimeout 为 0 时取默认值。
	ReadyTimeout     time.Duration
	ProbeTimeout     time.Duration
	HandshakeTimeout time.Duration
	LockTimeout      time.Duration
	StopTimeout      time.Duration
}

// SharedEphemeralHandle 是未登记共享临时后台的一次活跃客户端持有句柄。
// 持有期间通过内核文件共享锁（LOCK_SH）保活后台；调用 Release 释放本端持有，
// 当仍有其他活跃端时后台保持存活，当本端为最后持有者时等待后台优雅退出并清理。
type SharedEphemeralHandle struct {
	Paths      SharedEphemeralPaths
	Client     *uiclient.Client
	Caps       uiprotocol.CapabilitiesOut
	InstanceID string
	HolderID   string
	Started    bool

	holderPath  string
	serverPath  string
	stopTimeout time.Duration

	mu         sync.Mutex
	holderFile *os.File
	process    *ManagedProcess
	released   bool
}

type sharedEphemeralDrainingError struct {
	serverPath string
}

func (e *sharedEphemeralDrainingError) Error() string {
	return "未登记共享临时后台正在排空退出"
}

func (e *sharedEphemeralDrainingError) Unwrap() error {
	return ErrSharedEphemeralNotRunning
}

type sharedEphemeralStaleError struct{}

func (e *sharedEphemeralStaleError) Error() string {
	return "未登记共享临时后台发现记录已陈旧（对应进程已退出）"
}

func (e *sharedEphemeralStaleError) Unwrap() error {
	return ErrSharedEphemeralNotRunning
}

// LocateSharedEphemeral 计算当前工程在用户私有数据目录中的共享临时后台路径，不创建任何文件。
func LocateSharedEphemeral(root string) (SharedEphemeralPaths, error) {
	var paths SharedEphemeralPaths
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
	ephemeralRoot := filepath.Join(dataRoot, sharedEphemeralSection)
	dir := filepath.Join(ephemeralRoot, id)
	return SharedEphemeralPaths{
		Root:            real,
		WorkspaceID:     id,
		DataRoot:        dataRoot,
		EphemeralRoot:   ephemeralRoot,
		Dir:             dir,
		RuntimeLockPath: filepath.Join(dir, sharedEphemeralRuntimeLockName),
		DiscoveryPath:   filepath.Join(dir, sharedEphemeralDiscoveryName),
		StdoutPath:      filepath.Join(dir, sharedEphemeralStdoutName),
		StderrPath:      filepath.Join(dir, sharedEphemeralStderrName),
	}, nil
}

// EnsureSharedEphemeralDir 逐级创建并严格核验未登记共享临时后台的 0700 私有目录，
// 绝不跟随符号链接创建子目录，也绝不放宽权限。
func EnsureSharedEphemeralDir(paths SharedEphemeralPaths) error {
	if err := os.MkdirAll(paths.DataRoot, 0o700); err != nil {
		return errors.New("无法创建应用数据目录")
	}
	if err := ensureSharedPrivateSubdir(paths.EphemeralRoot); err != nil {
		return err
	}
	return ensureSharedPrivateSubdir(paths.Dir)
}

func ensureSharedPrivateSubdir(dir string) error {
	if _, err := os.Lstat(dir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return errors.New("无法检查未登记共享后台私有目录")
		}
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return errors.New("无法创建未登记共享后台私有目录")
		}
	}
	return checkSharedPrivateDir(dir)
}

// DiscoverSharedEphemeral 只发现、核验并持有运行中的未登记共享临时后台，不创建文件也不启动任何进程。
// 没有可复用实例时返回 ErrSharedEphemeralNotRunning；发现篡改、越权权限、跨工程或身份无法核实时返回明确错误。
func DiscoverSharedEphemeral(ctx context.Context, opt SharedEphemeralConnectOptions) (*SharedEphemeralHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	paths, err := LocateSharedEphemeral(opt.Root)
	if err != nil {
		return nil, err
	}
	return discoverSharedEphemeral(ctx, paths, opt)
}

// ConnectSharedEphemeral 发现并加入当前未登记工程已运行的唯一共享临时后台；
// 若尚未运行（或前实例已崩溃/排空退出），在 runtime.lock 互斥保护下启动一个 detached 的
// 同级 teda-backend（不生成受管配置、不开启 L2 编码执行），核验工作区与实例身份后返回活跃持有句柄。
func ConnectSharedEphemeral(ctx context.Context, opt SharedEphemeralConnectOptions) (*SharedEphemeralHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opt.AdviserSandbox != nil {
		if err := opt.AdviserSandbox.Validate(); err != nil {
			return nil, err
		}
	}
	paths, err := LocateSharedEphemeral(opt.Root)
	if err != nil {
		return nil, err
	}

	// 1. 无锁快速发现路径：已有健康共享实例时立即持锁加入，无需等待 runtime.lock。
	handle, err := discoverSharedEphemeral(ctx, paths, opt)
	if err == nil {
		return handle, nil
	}
	var draining *sharedEphemeralDrainingError
	if errors.As(err, &draining) {
		waitForSharedServerExit(ctx, draining.serverPath, DefaultSharedEphemeralDrainWaitTimeout)
		if handle, retryErr := discoverSharedEphemeral(ctx, paths, opt); retryErr == nil {
			return handle, nil
		} else if !errors.Is(retryErr, ErrSharedEphemeralNotRunning) {
			return nil, retryErr
		}
	} else if !errors.Is(err, ErrSharedEphemeralNotRunning) {
		return nil, err
	}

	if err := EnsureSharedEphemeralDir(paths); err != nil {
		return nil, err
	}
	lockTimeout := durationOr(opt.LockTimeout, DefaultSharedEphemeralLockTimeout)

	// 2. 在 runtime.lock 保护下二次核对并在需要时启动唯一共享临时后台；
	//    若锁内撞见旧实例正排空退出，先释放 runtime.lock 等待其完成清理后再重试，避免与旧实例 cleanup 死锁。
	for attempt := 0; attempt < 2; attempt++ {
		lock, err := acquireSharedRuntimeLock(ctx, paths.RuntimeLockPath, lockTimeout)
		if err != nil {
			return nil, err
		}

		handle, dErr := discoverSharedEphemeral(ctx, paths, opt)
		if dErr == nil {
			_ = lock.Release()
			return handle, nil
		}
		var drainingLocked *sharedEphemeralDrainingError
		if errors.As(dErr, &drainingLocked) && attempt == 0 {
			_ = lock.Release()
			waitForSharedServerExit(ctx, drainingLocked.serverPath, DefaultSharedEphemeralDrainWaitTimeout)
			continue
		}
		if !errors.Is(dErr, ErrSharedEphemeralNotRunning) {
			_ = lock.Release()
			return nil, dErr
		}

		if cleanErr := cleanupStaleSharedArtifactsLocked(paths); cleanErr != nil {
			_ = lock.Release()
			return nil, cleanErr
		}
		if opt.AdviserSandbox == nil {
			if envErr := validateAdviserSandboxEnv(os.Getenv); envErr != nil {
				_ = lock.Release()
				return nil, envErr
			}
		}
		started, launchErr := launchSharedEphemeralLocked(ctx, paths, opt)
		_ = lock.Release()
		return started, launchErr
	}

	return nil, errors.New("等待旧共享临时后台退出后仍无法建立连接")
}

// Release 释放本客户端对共享临时后台的内核共享锁。
// 若仍有其他客户端持有该后台，立即返回且后台保持存活；
// 若本端为最后持有者，有界等待后台看门狗优雅退出并清理自身文件，但不强杀后台。可重复调用。
func (h *SharedEphemeralHandle) Release() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return nil
	}
	h.released = true
	hf := h.holderFile
	h.holderFile = nil
	proc := h.process
	h.process = nil
	holderPath := h.holderPath
	serverPath := h.serverPath
	stopTimeout := h.stopTimeout
	h.mu.Unlock()

	var releaseErr error
	if hf != nil {
		releaseErr = errors.Join(unlockExclusive(hf), hf.Close())
	}
	if proc != nil {
		_ = proc.Release()
	}
	if serverPath != "" {
		waitIfLastSharedHolder(holderPath, serverPath, durationOr(stopTimeout, DefaultSharedEphemeralReleaseTimeout))
	}
	return releaseErr
}

// Format 确保任何格式化动词都不会泄露凭据。
func (h *SharedEphemeralHandle) Format(f fmt.State, _ rune) {
	if h == nil {
		fmt.Fprint(f, "backendlaunch.SharedEphemeralHandle{<nil>}")
		return
	}
	fmt.Fprintf(f, "backendlaunch.SharedEphemeralHandle{InstanceID:%s WorkspaceID:%s HolderID:%s Started:%t}",
		h.InstanceID, h.Paths.WorkspaceID, h.HolderID, h.Started)
}

// GoString 确保 %#v 同样不泄露凭据。
func (h *SharedEphemeralHandle) GoString() string { return fmt.Sprintf("%v", h) }

func discoverSharedEphemeral(ctx context.Context, paths SharedEphemeralPaths, opt SharedEphemeralConnectOptions) (*SharedEphemeralHandle, error) {
	if _, err := os.Lstat(paths.EphemeralRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSharedEphemeralNotRunning
		}
		return nil, errors.New("无法检查未登记共享后台根目录")
	}
	if err := checkSharedPrivateDir(paths.EphemeralRoot); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(paths.Dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSharedEphemeralNotRunning
		}
		return nil, errors.New("无法检查未登记共享后台工程目录")
	}
	if err := checkSharedPrivateDir(paths.Dir); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(paths.DiscoveryPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSharedEphemeralNotRunning
		}
		return nil, errors.New("无法检查未登记共享后台发现文件")
	}
	if err := checkSharedPrivateFile(paths.DiscoveryPath, "发现文件"); err != nil {
		return nil, err
	}

	rec, notFound, err := readSharedDiscoveryFile(paths.DiscoveryPath, paths.WorkspaceID)
	if notFound {
		return nil, ErrSharedEphemeralNotRunning
	}
	if err != nil {
		return nil, err
	}

	holderPath := filepath.Join(paths.Dir, "holders-"+rec.HolderID+".lock")
	serverPath := filepath.Join(paths.Dir, "server-"+rec.HolderID+".lock")

	for _, item := range []struct {
		path string
		role string
	}{
		{holderPath, "持有者锁文件"},
		{serverPath, "服务存活锁文件"},
	} {
		if _, statErr := os.Lstat(item.path); statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				// 核对是否刚好撞见旧实例 cleanup 刚删完 discovery 与锁文件；
				// 若发现文件仍在且仍指向同一 holder_id 却缺失锁文件，则属损坏或伪造，必须拒绝。
				if sameDiscoveryStillPresent(paths.DiscoveryPath, rec.HolderID) {
					return nil, errors.New("未登记共享后台发现文件缺少对应的内核锁文件，疑似损坏或伪造，已拒绝连接")
				}
				return nil, ErrSharedEphemeralNotRunning
			}
			return nil, fmt.Errorf("无法检查未登记共享后台%s", item.role)
		}
		if err := checkSharedPrivateFile(item.path, item.role); err != nil {
			return nil, err
		}
	}

	// 先对 holders-<hid>.lock 获取非阻塞 LOCK_SH，再校验 inode、server 排他锁与 HTTP 能力握手：
	// 若后端已抢占 LOCK_EX 进入排空，tryLockShared 立即返回 errLockHeld，彻底消除加入/退出竞态。
	holderFile, err := os.OpenFile(holderPath, os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSharedEphemeralNotRunning
		}
		return nil, errors.New("无法打开未登记共享后台持有者锁文件")
	}
	releaseHolder := func() {
		_ = unlockExclusive(holderFile)
		_ = holderFile.Close()
	}
	if !sameRegularFile(holderFile, holderPath) {
		_ = holderFile.Close()
		return nil, ErrSharedEphemeralNotRunning
	}
	if err := tryLockShared(holderFile); err != nil {
		_ = holderFile.Close()
		if errors.Is(err, errLockHeld) {
			if isFileExclusivelyLocked(serverPath) {
				return nil, &sharedEphemeralDrainingError{serverPath: serverPath}
			}
			return nil, &sharedEphemeralStaleError{}
		}
		return nil, errors.New("无法持有未登记共享后台持有者锁")
	}
	if !sameRegularFile(holderFile, holderPath) {
		releaseHolder()
		return nil, ErrSharedEphemeralNotRunning
	}

	// 内核级后端存活证明：server-<hid>.lock 必须正被后端以 LOCK_EX 持有。
	// 若无人持有该排他锁，绝不向发现文件里的 URL 发起任何连接或发送凭据。
	serverLocked, serverMissing, serverErr := probeServerLockHeld(serverPath)
	if serverErr != nil {
		releaseHolder()
		return nil, serverErr
	}
	if serverMissing {
		releaseHolder()
		return nil, ErrSharedEphemeralNotRunning
	}
	if !serverLocked {
		releaseHolder()
		return nil, &sharedEphemeralStaleError{}
	}

	hostport := managedHostPort(rec.URL)
	if !loopbackListening(hostport, durationOr(opt.ProbeTimeout, DefaultSharedEphemeralProbeTimeout)) {
		releaseHolder()
		if isFileExclusivelyLocked(serverPath) {
			return nil, &sharedEphemeralDrainingError{serverPath: serverPath}
		}
		return nil, ErrSharedEphemeralNotRunning
	}

	client, caps, err := handshakeManaged(ctx, rec.URL, rec.Token, rec.BackendInstanceID,
		durationOr(opt.HandshakeTimeout, DefaultSharedEphemeralHandshakeTimeout))
	if err != nil {
		releaseHolder()
		if !isFileExclusivelyLocked(serverPath) {
			return nil, ErrSharedEphemeralNotRunning
		}
		return nil, fmt.Errorf("未登记共享后台服务锁仍被占用但身份握手失败，已拒绝连接：%w", err)
	}
	if err := verifySharedEphemeralCaps(&caps, paths, rec.BackendInstanceID); err != nil {
		releaseHolder()
		return nil, err
	}

	if err := verifySharedBoxLiteRegistration(rec, opt.BoxLiteRegistration); err != nil {
		releaseHolder()
		return nil, err
	}

	return &SharedEphemeralHandle{
		Paths:       paths,
		Client:      client,
		Caps:        caps,
		InstanceID:  caps.InstanceID,
		HolderID:    rec.HolderID,
		Started:     false,
		holderPath:  holderPath,
		serverPath:  serverPath,
		stopTimeout: durationOr(opt.StopTimeout, DefaultSharedEphemeralReleaseTimeout),
		holderFile:  holderFile,
	}, nil
}

func launchSharedEphemeralLocked(ctx context.Context, paths SharedEphemeralPaths, opt SharedEphemeralConnectOptions) (*SharedEphemeralHandle, error) {
	binary, err := resolveBinary(managedBinary(opt.Binary))
	if err != nil {
		return nil, err
	}
	adviserArgs, err := opt.AdviserSandbox.toCLIArgs()
	if err != nil {
		return nil, err
	}
	holderID, err := generateSharedHolderID()
	if err != nil {
		return nil, errors.New("无法生成共享临时后台持有者标识")
	}
	token, err := generateToken()
	if err != nil {
		return nil, errors.New("无法生成共享临时后台凭据")
	}
	if len(token) < 12 || len(token) > 24 {
		return nil, errors.New("共享临时后台凭据长度不合法")
	}

	holderPath := filepath.Join(paths.Dir, "holders-"+holderID+".lock")
	serverPath := filepath.Join(paths.Dir, "server-"+holderID+".lock")

	holderFile, err := os.OpenFile(holderPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.New("无法创建未登记共享后台持有者锁文件")
	}
	serverFile, err := os.OpenFile(serverPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		_ = holderFile.Close()
		_ = os.Remove(holderPath)
		return nil, errors.New("无法创建未登记共享后台服务存活锁文件")
	}
	_ = serverFile.Close()

	cleanupFailed := func(proc *ManagedProcess) {
		if proc != nil {
			_ = proc.Kill()
		}
		if holderFile != nil {
			_ = unlockExclusive(holderFile)
			_ = holderFile.Close()
			holderFile = nil
		}
		removeDiscoveryIfOwned(paths.DiscoveryPath, holderID)
		_ = os.Remove(holderPath)
		_ = os.Remove(serverPath)
		if proc != nil {
			proc.removeLogs()
		}
	}

	// 启动子进程前即持有 LOCK_SH，确保后端看门狗启动瞬间即可感知至少一个活跃持有者。
	if err := tryLockShared(holderFile); err != nil {
		cleanupFailed(nil)
		return nil, errors.New("无法锁定未登记共享后台持有者锁文件")
	}

	for _, p := range []string{paths.StdoutPath, paths.StderrPath} {
		if err := prepareManagedLog(p); err != nil {
			cleanupFailed(nil)
			return nil, err
		}
	}
	stdoutFile, err := os.OpenFile(paths.StdoutPath, os.O_WRONLY, 0o600)
	if err != nil {
		cleanupFailed(nil)
		return nil, errors.New("无法打开共享临时后台标准输出文件")
	}
	stderrFile, err := os.OpenFile(paths.StderrPath, os.O_WRONLY, 0o600)
	if err != nil {
		_ = stdoutFile.Close()
		cleanupFailed(nil)
		return nil, errors.New("无法打开共享临时后台错误输出文件")
	}

	args := []string{
		"serve",
		"--workspace", paths.Root,
		"--listen", "127.0.0.1:0",
		"--holder-lock", holderPath,
		"--server-lock", serverPath,
		"--runtime-lock", paths.RuntimeLockPath,
		"--discovery-file", paths.DiscoveryPath,
	}
	if l3Path := strings.TrimSpace(opt.L3ConfigPath); l3Path != "" {
		args = append(args, "--l3-config", l3Path)
	}
	if len(adviserArgs) > 0 {
		args = append(args, adviserArgs...)
	}

	cmd := exec.Command(binary, args...)
	cmd.Dir = paths.Root
	cmd.Env = append(withoutEnv(os.Environ(), TokenEnv), TokenEnv+"="+token)
	if opt.BoxLiteRegistration != "" {
		cmd.Env = append(withoutEnv(cmd.Env, "TEDA_BOXLITE_REGISTRATION"), "TEDA_BOXLITE_REGISTRATION="+opt.BoxLiteRegistration)
	}
	detachManagedCommand(cmd)
	cmd.Stdin = nil
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	if err := cmd.Start(); err != nil {
		_ = stdoutFile.Close()
		_ = stderrFile.Close()
		cleanupFailed(nil)
		return nil, errors.New("无法启动未登记共享临时后台进程")
	}
	_ = stdoutFile.Close()
	_ = stderrFile.Close()

	proc := &ManagedProcess{
		cmd:        cmd,
		pid:        cmd.Process.Pid,
		stdoutPath: paths.StdoutPath,
		stderrPath: paths.StderrPath,
		finished:   make(chan struct{}),
	}
	go func() {
		waitErr := cmd.Wait()
		proc.mu.Lock()
		proc.waitErr = waitErr
		proc.mu.Unlock()
		close(proc.finished)
	}()

	line, err := proc.awaitReadiness(ctx, durationOr(opt.ReadyTimeout, DefaultSharedEphemeralReadyTimeout))
	if err != nil {
		detail := startupFailureDetail(proc.stderrPath, token)
		cleanupFailed(proc)
		if detail != "" {
			return nil, fmt.Errorf("未登记共享临时后台启动失败：%s（%v）", detail, err)
		}
		return nil, fmt.Errorf("未登记共享临时后台启动失败：%v", err)
	}
	address, instance, err := parseReadiness(line, token)
	if err != nil {
		cleanupFailed(proc)
		return nil, fmt.Errorf("未登记共享临时后台就绪信息不合规：%w", err)
	}
	proc.instanceID = instance

	if err := checkSharedPrivateFile(paths.DiscoveryPath, "发现文件"); err != nil {
		cleanupFailed(proc)
		return nil, err
	}
	rec, notFound, err := readSharedDiscoveryFile(paths.DiscoveryPath, paths.WorkspaceID)
	if notFound || err != nil {
		cleanupFailed(proc)
		return nil, errors.New("未登记共享临时后台未按合同写入有效发现文件")
	}
	baseURL := "http://" + address
	if err := verifySharedBoxLiteRegistration(rec, opt.BoxLiteRegistration); err != nil {
		cleanupFailed(proc)
		return nil, err
	}
	if rec.URL != baseURL || rec.Token != token || rec.BackendInstanceID != instance ||
		rec.WorkspaceID != paths.WorkspaceID || rec.HolderID != holderID {
		cleanupFailed(proc)
		return nil, errors.New("未登记共享临时后台写入的发现文件与就绪信息不一致，已终止本进程启动的后台")
	}
	if !isFileExclusivelyLocked(serverPath) {
		cleanupFailed(proc)
		return nil, errors.New("未登记共享临时后台未持续持有服务存活锁，已终止本进程启动的后台")
	}

	client, caps, err := handshakeManaged(ctx, baseURL, token, instance,
		durationOr(opt.HandshakeTimeout, DefaultSharedEphemeralHandshakeTimeout))
	if err != nil {
		cleanupFailed(proc)
		return nil, err
	}
	if err := verifySharedEphemeralCaps(&caps, paths, instance); err != nil {
		cleanupFailed(proc)
		return nil, err
	}

	_ = os.Truncate(paths.StdoutPath, 0)
	_ = os.Truncate(paths.StderrPath, 0)

	return &SharedEphemeralHandle{
		Paths:       paths,
		Client:      client,
		Caps:        caps,
		InstanceID:  instance,
		HolderID:    holderID,
		Started:     true,
		holderPath:  holderPath,
		serverPath:  serverPath,
		stopTimeout: durationOr(opt.StopTimeout, DefaultSharedEphemeralReleaseTimeout),
		holderFile:  holderFile,
		process:     proc,
	}, nil
}

func readSharedDiscoveryFile(path, expectedWorkspaceID string) (sharedDiscoveryRecord, bool, error) {
	var rec sharedDiscoveryRecord
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return rec, true, nil
		}
		return rec, false, errors.New("无法读取未登记共享后台发现文件")
	}
	defer f.Close()
	pathInfo, statErr := os.Lstat(path)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return rec, true, nil
		}
		return rec, false, errors.New("无法检查未登记共享后台发现文件")
	}
	if !pathInfo.Mode().IsRegular() || !privatepath.Owned(path, pathInfo) {
		return rec, false, errors.New("未登记共享后台发现文件权限异常或为符号链接，已拒绝")
	}
	fdInfo, fstatErr := f.Stat()
	if fstatErr != nil || !fdInfo.Mode().IsRegular() {
		return rec, false, errors.New("未登记共享后台发现文件不是普通文件，已拒绝")
	}
	if !os.SameFile(fdInfo, pathInfo) {
		// 合法的新发现文件正在原子替换旧文件，交由上层重新发现。
		return rec, true, nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, sharedEphemeralMaxDiscovery+1))
	if err != nil {
		return rec, false, errors.New("读取未登记共享后台发现文件失败")
	}
	if len(raw) == 0 || len(raw) > sharedEphemeralMaxDiscovery {
		return rec, false, errors.New("未登记共享后台发现文件大小不合法，已拒绝")
	}
	if err := uiprotocol.DecodeStrict(raw, &rec); err != nil {
		return rec, false, errors.New("未登记共享后台发现文件格式不合法，疑似损坏或伪造，已拒绝")
	}
	if err := validateSharedDiscoveryRecord(rec, expectedWorkspaceID); err != nil {
		return rec, false, err
	}
	return rec, false, nil
}

// SharedBoxLiteRegistrationID identifies a host registration path without exposing it in discovery.
func SharedBoxLiteRegistrationID(path string) string {
	if path == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(path))
	return hex.EncodeToString(digest[:])
}

func verifySharedBoxLiteRegistration(rec sharedDiscoveryRecord, path string) error {
	if want := SharedBoxLiteRegistrationID(path); want != "" && rec.BoxLiteRegistrationID != want {
		return errors.New("本机临时后台的 BoxLite 登记与工作台配置不一致，请先关闭旧的同工程临时后台")
	}
	return nil
}

func validateSharedDiscoveryRecord(rec sharedDiscoveryRecord, expectedWorkspaceID string) error {
	if err := validateManagedURL(rec.URL); err != nil {
		return errors.New("未登记共享后台发现文件地址不合法：只允许本机回环 http 地址")
	}
	if len(rec.Token) < 12 || len(rec.Token) > 24 || rec.Token != strings.TrimSpace(rec.Token) {
		return errors.New("未登记共享后台发现文件凭据字段不合法，已拒绝")
	}
	if rec.BackendInstanceID == "" || rec.BackendInstanceID != strings.TrimSpace(rec.BackendInstanceID) ||
		len(rec.BackendInstanceID) > uiclient.MaxInstanceIDLen {
		return errors.New("未登记共享后台发现文件缺少有效实例标识，已拒绝")
	}
	if rec.WorkspaceID == "" || rec.WorkspaceID != expectedWorkspaceID {
		return errors.New("未登记共享后台发现文件的工作区标识与当前工程不一致，已拒绝跨工程连接")
	}
	if !sharedHolderIDPattern.MatchString(rec.HolderID) {
		return errors.New("未登记共享后台发现文件的持有者标识不合法，已拒绝")
	}
	return nil
}

// verifySharedEphemeralCaps 核对握手响应属于当前工程的未登记临时实例：
// 绝不允许连接到其他工程、只读歧义空间或已启用 L2 受管配置的后台实例。
func verifySharedEphemeralCaps(caps *uiprotocol.CapabilitiesOut, paths SharedEphemeralPaths, expectedInstance string) error {
	if caps == nil || strings.TrimSpace(caps.InstanceID) == "" {
		return errors.New("未登记共享后台响应缺少实例标识")
	}
	if strings.TrimSpace(expectedInstance) == "" || caps.InstanceID != expectedInstance {
		return errors.New("未登记共享后台响应的实例标识与发现记录不一致，已拒绝复用")
	}
	if caps.Workspace == nil {
		return errors.New("未登记共享后台未报告工作区身份，已拒绝复用")
	}
	if caps.Workspace.WorkspaceID != paths.WorkspaceID {
		return errors.New("未登记共享后台的工作区身份与当前工程不一致，已拒绝跨工程复用")
	}
	if caps.Workspace.Status == uiprotocol.WorkspaceStatusAmbiguousLegacy {
		return errors.New("未登记共享后台的工作区存在旧数据歧义，已拒绝复用")
	}
	if caps.Workspace.ReadOnly {
		return errors.New("未登记共享后台的工作区为只读状态，已拒绝复用")
	}
	if strings.TrimSpace(caps.Workspace.ConfigRevision) != "" {
		return errors.New("发现记录指向了带受管配置修订的后台实例，未登记共享入口已拒绝连接")
	}
	if caps.Tasks.ExecutionAvailable {
		return errors.New("发现记录指向了已开启 L2 编码执行的后台实例，未登记共享入口已拒绝连接")
	}
	if mode := strings.TrimSpace(caps.Tasks.Mode); mode != "" && mode != uiprotocol.TaskModeNone {
		return errors.New("发现记录指向了持久化任务模式的受管后台实例，未登记共享入口已拒绝连接")
	}
	return nil
}

func acquireSharedRuntimeLock(ctx context.Context, path string, timeout time.Duration) (*ManagedLock, error) {
	if _, err := os.Lstat(path); err == nil {
		if err := checkSharedPrivateFile(path, "运行时锁文件"); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("无法检查未登记共享后台运行时锁文件")
	}
	lock, err := acquireManagedLock(ctx, path, timeout)
	if err != nil {
		return nil, err
	}
	if err := checkSharedPrivateFile(path, "运行时锁文件"); err != nil {
		_ = lock.Release()
		return nil, err
	}
	return lock, nil
}

func cleanupStaleSharedArtifactsLocked(paths SharedEphemeralPaths) error {
	if _, err := os.Lstat(paths.DiscoveryPath); err == nil {
		if err := checkSharedPrivateFile(paths.DiscoveryPath, "发现文件"); err != nil {
			return err
		}
		rec, notFound, readErr := readSharedDiscoveryFile(paths.DiscoveryPath, paths.WorkspaceID)
		if readErr != nil {
			return readErr
		}
		if !notFound {
			serverPath := filepath.Join(paths.Dir, "server-"+rec.HolderID+".lock")
			if !isFileExclusivelyLocked(serverPath) {
				_ = os.Remove(paths.DiscoveryPath)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("无法检查未登记共享后台发现文件")
	}

	entries, err := os.ReadDir(paths.Dir)
	if err != nil {
		return nil
	}
	holders := map[string]string{}
	servers := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		if m := sharedHolderLockFileNameRegex.FindStringSubmatch(name); len(m) == 2 {
			holders[m[1]] = filepath.Join(paths.Dir, name)
		} else if m := sharedServerLockFileNameRegex.FindStringSubmatch(name); len(m) == 2 {
			servers[m[1]] = filepath.Join(paths.Dir, name)
		}
	}
	seen := map[string]bool{}
	for hid := range holders {
		seen[hid] = true
	}
	for hid := range servers {
		seen[hid] = true
	}
	for hid := range seen {
		sp := servers[hid]
		hp := holders[hid]
		if sp != "" && isFileExclusivelyLocked(sp) {
			continue
		}
		if sp != "" && checkSharedPrivateFile(sp, "服务存活锁文件") == nil {
			tryRemoveUnlockedLockFile(sp)
		}
		if hp != "" && checkSharedPrivateFile(hp, "持有者锁文件") == nil {
			tryRemoveUnlockedLockFile(hp)
		}
	}
	return nil
}

func tryRemoveUnlockedLockFile(path string) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	if err := tryLockExclusive(f); err != nil {
		_ = f.Close()
		return
	}
	_ = unlockExclusive(f)
	_ = f.Close()
	_ = os.Remove(path)
}

func removeDiscoveryIfOwned(discoveryPath, holderID string) {
	if checkSharedPrivateFile(discoveryPath, "发现文件") != nil {
		return
	}
	raw, err := os.ReadFile(discoveryPath)
	if err != nil {
		return
	}
	var rec sharedDiscoveryRecord
	if err := uiprotocol.DecodeStrict(raw, &rec); err != nil {
		return
	}
	if rec.HolderID == holderID {
		_ = os.Remove(discoveryPath)
	}
}

func sameDiscoveryStillPresent(discoveryPath, holderID string) bool {
	if checkSharedPrivateFile(discoveryPath, "发现文件") != nil {
		return false
	}
	raw, err := os.ReadFile(discoveryPath)
	if err != nil {
		return false
	}
	var rec sharedDiscoveryRecord
	if err := uiprotocol.DecodeStrict(raw, &rec); err != nil {
		return false
	}
	return rec.HolderID == holderID
}

func probeServerLockHeld(serverPath string) (locked, missing bool, err error) {
	f, openErr := os.OpenFile(serverPath, os.O_RDWR, 0o600)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return false, true, nil
		}
		return false, false, errors.New("无法打开未登记共享后台服务存活锁文件")
	}
	defer f.Close()
	if !sameRegularFile(f, serverPath) {
		return false, true, nil
	}
	lockErr := tryLockExclusive(f)
	if lockErr == nil {
		_ = unlockExclusive(f)
		return false, false, nil
	}
	if errors.Is(lockErr, errLockHeld) {
		return true, false, nil
	}
	return false, false, errors.New("无法检测未登记共享后台服务存活锁状态")
}

func isFileExclusivelyLocked(path string) bool {
	if checkSharedPrivateFile(path, "锁文件") != nil {
		return false
	}
	locked, missing, err := probeServerLockHeld(path)
	return err == nil && !missing && locked
}

func waitForSharedServerExit(ctx context.Context, serverPath string, limit time.Duration) {
	if strings.TrimSpace(serverPath) == "" || limit <= 0 {
		return
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(sharedEphemeralPollTick)
	defer tick.Stop()
	for {
		if !isFileExclusivelyLocked(serverPath) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// waitIfLastSharedHolder 在本客户端释放 LOCK_SH 后快速判断后台是否仍有其他持有者：
// 若仍有活跃持有者则立即返回；若已归零且后台正在排空，则有界等待其释放 server 锁并清理完成。
func waitIfLastSharedHolder(holderPath, serverPath string, limit time.Duration) {
	if limit <= 0 {
		return
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(sharedEphemeralPollTick)
	defer tick.Stop()
	unlockedGraceUsed := false
	for {
		if _, err := os.Lstat(serverPath); errors.Is(err, os.ErrNotExist) {
			return
		}
		if !isFileExclusivelyLocked(serverPath) {
			// 给后端 cleanup() 中 Unlock(sf) 到 os.Remove(serverPath) 的极短窗口留出一次节拍，
			// 避免调用方返回瞬间目录中仍短暂残留待删锁文件。
			if unlockedGraceUsed {
				return
			}
			unlockedGraceUsed = true
		} else if holderPath != "" {
			if otherHolderActive(holderPath) {
				return
			}
		}
		select {
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// otherHolderActive 探测 holders-<hid>.lock 当前是否正被其他客户端以 LOCK_SH 持有。
// 若已被后端独占 LOCK_EX（排空中）、已删除或当前无人持有，返回 false。
func otherHolderActive(holderPath string) bool {
	f, err := os.OpenFile(holderPath, os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if !sameRegularFile(f, holderPath) {
		return false
	}
	if err := tryLockShared(f); err != nil {
		// errLockHeld 说明后端已持 LOCK_EX 进入排空。
		return false
	}
	_ = unlockExclusive(f)
	if err := tryLockExclusive(f); err == nil {
		// 无人持锁，后端看门狗即将抢占 LOCK_EX 退出。
		_ = unlockExclusive(f)
		return false
	} else if !errors.Is(err, errLockHeld) {
		return false
	}
	// 再次非阻塞试探 LOCK_SH：成功说明其他客户端持有 LOCK_SH；失败说明后端刚转入 LOCK_EX 排空。
	if err := tryLockShared(f); err == nil {
		_ = unlockExclusive(f)
		return true
	}
	return false
}

func sameRegularFile(f *os.File, path string) bool {
	fdInfo, err := f.Stat()
	if err != nil || !fdInfo.Mode().IsRegular() {
		return false
	}
	pathInfo, err := os.Lstat(path)
	if err != nil || !pathInfo.Mode().IsRegular() {
		return false
	}
	return os.SameFile(fdInfo, pathInfo)
}

func checkSharedPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("未登记共享后台私有目录不存在或不可读")
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("未登记共享后台私有目录必须是真实目录，不能是符号链接")
	}
	if !privatepath.Owned(path, info) {
		return errors.New("未登记共享后台私有目录所有者不符或权限过宽，要求仅当前用户可访问")
	}
	return nil
}

func checkSharedPrivateFile(path, role string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("未登记共享后台%s不存在或不可读", role)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("未登记共享后台%s必须是普通文件，不能是符号链接", role)
	}
	if !privatepath.Owned(path, info) {
		return fmt.Errorf("未登记共享后台%s所有者不符或权限过宽，要求仅当前用户可读写", role)
	}
	return nil
}

func generateSharedHolderID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "h-" + hex.EncodeToString(buf), nil
}
