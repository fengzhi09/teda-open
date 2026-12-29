//go:build linux

package desktop

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"teda/internal/interaction"
)

//go:embed worker_script_linux.py
var linuxWorkerScript string

// CurrentPlatformInfo 返回当前平台对受限原生桌面驱动的支持状态。
func CurrentPlatformInfo() PlatformInfo {
	limitations := []string{
		"仅首验 Linux arm64 隔离 Xvfb + 独立 DBus/AT-SPI 合成窗口",
		"不宣称支持 Wayland、macOS、Windows 或未经单独验收的真实用户桌面",
		"禁止全屏截图、剪贴板读取、密码框/终端操作、跨窗口与凭据注入",
	}
	return PlatformInfo{
		GOOS:              runtime.GOOS,
		GOARCH:            runtime.GOARCH,
		ValidatedPlatform: ValidatedPlatform,
		Supported:         true,
		BackendKind:       "linux-x11-atspi-stdio",
		Limitations:       limitations,
	}
}

func newPlatformBackend(cfg Config) (Backend, error) {
	py := strings.TrimSpace(cfg.PythonExecutable)
	if py == "" {
		py = "python3"
	}
	timeout := cfg.CommandTimeout
	if timeout <= 0 {
		timeout = DefaultCommandTimeout
	}
	if timeout > MaxCommandTimeout {
		timeout = MaxCommandTimeout
	}
	return &linuxWorkerBackend{
		session:        cfg.Session,
		pythonExe:      py,
		commandTimeout: timeout,
	}, nil
}

type workerProcess struct {
	cmd         *exec.Cmd
	pid         int
	writeMu     sync.Mutex
	stdin       io.WriteCloser
	stdinClosed bool
	reader      *bufio.Reader
	stderr      *cappedBuffer
	done        chan struct{}
	waitErr     error
	workDir     string
	ownDir      bool
	stopOnce    sync.Once
}

func (p *workerProcess) writeLine(data []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.stdinClosed || p.stdin == nil {
		return io.ErrClosedPipe
	}
	_, err := p.stdin.Write(data)
	return err
}

func (p *workerProcess) closeStdin() {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if !p.stdinClosed && p.stdin != nil {
		_ = p.stdin.Close()
		p.stdinClosed = true
	}
}

func (p *workerProcess) terminate() {
	p.stopOnce.Do(func() {
		p.closeStdin()
		if p.pid > 0 {
			_ = syscall.Kill(-p.pid, syscall.SIGTERM)
		}
		select {
		case <-p.done:
		case <-time.After(300 * time.Millisecond):
			if p.pid > 0 {
				_ = syscall.Kill(-p.pid, syscall.SIGKILL)
			}
			<-p.done
		}
		if p.ownDir && p.workDir != "" {
			_ = os.RemoveAll(p.workDir)
		}
	})
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

type linuxWorkerBackend struct {
	session        SessionConfig
	pythonExe      string
	commandTimeout time.Duration

	callMu sync.Mutex

	procMu sync.Mutex
	proc   *workerProcess
	closed bool

	nextID atomic.Int64
}

// WorkerPID 返回当前存活受限工作子进程 PID（无存活进程时返回 0），用于生命周期与回收验证。
func (b *linuxWorkerBackend) WorkerPID() int {
	b.procMu.Lock()
	defer b.procMu.Unlock()
	if b.proc == nil {
		return 0
	}
	select {
	case <-b.proc.done:
		return 0
	default:
		return b.proc.pid
	}
}

func (b *linuxWorkerBackend) ensureProcess() (*workerProcess, error) {
	if err := ValidateSessionConfig(b.session); err != nil {
		return nil, err
	}

	b.procMu.Lock()
	if b.closed {
		b.procMu.Unlock()
		return nil, interaction.ErrClosed
	}
	if b.proc != nil {
		select {
		case <-b.proc.done:
			old := b.proc
			b.proc = nil
			b.procMu.Unlock()
			old.terminate()
			b.procMu.Lock()
		default:
			p := b.proc
			b.procMu.Unlock()
			return p, nil
		}
	}
	if b.closed {
		b.procMu.Unlock()
		return nil, interaction.ErrClosed
	}
	b.procMu.Unlock()

	exePath, err := exec.LookPath(b.pythonExe)
	if err != nil {
		return nil, fmt.Errorf("%w: 缺少受限本机工作进程运行时 %q: %v", interaction.ErrDriverUnavailable, b.pythonExe, err)
	}

	workDir := strings.TrimSpace(b.session.WorkDir)
	ownDir := false
	if workDir == "" {
		dir, err := os.MkdirTemp("", "teda-desktop-worker-*")
		if err != nil {
			return nil, fmt.Errorf("%w: 创建受限子进程临时目录失败: %v", interaction.ErrDriverUnavailable, err)
		}
		workDir = dir
		ownDir = true
	}

	pathDirs := "/usr/bin:/bin"
	if exeDir := filepath.Dir(exePath); exeDir != "" && exeDir != "/usr/bin" && exeDir != "/bin" {
		pathDirs = exeDir + ":" + pathDirs
	}
	env := []string{
		"PATH=" + pathDirs,
		"HOME=" + workDir,
		"XDG_RUNTIME_DIR=" + workDir,
		"DISPLAY=" + strings.TrimSpace(b.session.Display),
		"NO_AT_BRIDGE=0",
		"GTK_A11Y=atspi",
		"GIO_USE_VFS=local",
		"GVFS_DISABLE_FUSE=1",
		"LC_ALL=C.UTF-8",
	}
	if addr := strings.TrimSpace(b.session.DBusAddress); addr != "" {
		env = append(env, "DBUS_SESSION_BUS_ADDRESS="+addr)
	}
	if addr := strings.TrimSpace(b.session.ATSPIBusAddress); addr != "" {
		env = append(env, "AT_SPI_BUS_ADDRESS="+addr)
	}
	if xauth := strings.TrimSpace(b.session.XAuthority); xauth != "" {
		env = append(env, "XAUTHORITY="+xauth)
	}

	// 使用 -I 隔离模式与 -B 禁止字节码写入，避免读取用户环境或站点包。
	cmd := exec.Command(exePath, "-I", "-B", "-u", "-c", linuxWorkerScript)
	cmd.Env = env
	cmd.Dir = workDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		if ownDir {
			_ = os.RemoveAll(workDir)
		}
		return nil, fmt.Errorf("%w: 建立受限子进程 stdin 管道失败: %v", interaction.ErrDriverUnavailable, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		if ownDir {
			_ = os.RemoveAll(workDir)
		}
		return nil, fmt.Errorf("%w: 建立受限子进程 stdout 管道失败: %v", interaction.ErrDriverUnavailable, err)
	}
	stderr := &cappedBuffer{max: 8192}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		if ownDir {
			_ = os.RemoveAll(workDir)
		}
		return nil, fmt.Errorf("%w: 启动受限桌面子进程失败: %v", interaction.ErrDriverUnavailable, err)
	}

	proc := &workerProcess{
		cmd:     cmd,
		pid:     cmd.Process.Pid,
		stdin:   stdin,
		reader:  bufio.NewReaderSize(stdout, 64*1024),
		stderr:  stderr,
		done:    make(chan struct{}),
		workDir: workDir,
		ownDir:  ownDir,
	}
	go func() {
		proc.waitErr = cmd.Wait()
		close(proc.done)
	}()

	b.procMu.Lock()
	if b.closed {
		b.procMu.Unlock()
		proc.terminate()
		return nil, interaction.ErrClosed
	}
	b.proc = proc
	b.procMu.Unlock()
	return proc, nil
}

func (b *linuxWorkerBackend) detachAndTerminate(target *workerProcess) {
	b.procMu.Lock()
	if target == nil {
		target = b.proc
		b.proc = nil
	} else if b.proc == target {
		b.proc = nil
	}
	b.procMu.Unlock()
	if target != nil {
		target.terminate()
	}
}

func (b *linuxWorkerBackend) call(ctx context.Context, op string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.callMu.Lock()
	defer b.callMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	proc, err := b.ensureProcess()
	if err != nil {
		return err
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		callCtx, cancel = context.WithTimeout(ctx, b.commandTimeout)
		defer cancel()
	}

	reqID := b.nextID.Add(1)
	rawReq, err := json.Marshal(workerRequest{ID: reqID, Op: op, Params: params})
	if err != nil {
		return fmt.Errorf("%w: 序列化受限操作请求失败: %v", interaction.ErrInvalidInput, err)
	}
	rawReq = append(rawReq, '\n')

	// 若调用方取消或超时，立即强杀独立子进程组以解除阻塞并防止残余操作。
	ioDone := make(chan struct{})
	watchDone := make(chan struct{})
	var canceledByWatch atomic.Bool
	go func() {
		defer close(watchDone)
		select {
		case <-callCtx.Done():
			canceledByWatch.Store(true)
			b.detachAndTerminate(proc)
		case <-ioDone:
		}
	}()

	writeErr := proc.writeLine(rawReq)
	var line []byte
	var readErr error
	if writeErr == nil {
		line, readErr = readLineBounded(proc.reader, 16*1024*1024)
	}
	close(ioDone)
	// 必须等看门狗退出后再返回：正常完成时它经 ioDone 立即返回；超时/取消时等进程组回收完成。
	// 否则上一次调用的 defer cancel 可能在下一次调用期间才唤醒看门狗，误杀共享受限子进程。
	<-watchDone

	if canceledByWatch.Load() {
		if errors.Is(callCtx.Err(), context.Canceled) {
			return context.Canceled
		}
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return fmt.Errorf("%w: 受限桌面子进程已中止", interaction.ErrDriverDisconnected)
	}
	if writeErr != nil || readErr != nil {
		b.detachAndTerminate(proc)
		cause := writeErr
		if cause == nil {
			cause = readErr
		}
		if errText := proc.stderr.String(); errText != "" {
			return fmt.Errorf("%w: 受限桌面子进程通信中断 (%v): %s", interaction.ErrDriverDisconnected, cause, errText)
		}
		return fmt.Errorf("%w: 受限桌面子进程通信中断: %v", interaction.ErrDriverDisconnected, cause)
	}

	var resp workerResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		b.detachAndTerminate(proc)
		return fmt.Errorf("%w: 受限桌面子进程响应格式错误: %v", interaction.ErrDriverDisconnected, err)
	}
	if resp.ID != reqID {
		b.detachAndTerminate(proc)
		return fmt.Errorf("%w: 受限桌面子进程响应序号错位 (%d != %d)", interaction.ErrDriverDisconnected, resp.ID, reqID)
	}
	if !resp.OK {
		return mapWorkerError(resp.Code, resp.Error)
	}
	if out != nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("%w: 解析受限操作结果失败: %v", interaction.ErrDriverDisconnected, err)
		}
	}
	return nil
}

func readLineBounded(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if buf.Len()+len(chunk) > maxBytes {
			return nil, fmt.Errorf("响应超出最大字节限制 %d", maxBytes)
		}
		buf.Write(chunk)
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}

func mapWorkerError(code, msg string) error {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "unavailable":
		return fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, msg)
	case "window_not_found", "drifted", "obscured", "unfocused":
		return fmt.Errorf("%w: %s", interaction.ErrContextDrifted, msg)
	case "sensitive":
		return fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, msg)
	case "invalid":
		return fmt.Errorf("%w: %s", interaction.ErrInvalidInput, msg)
	default:
		return fmt.Errorf("%w: %s", interaction.ErrDriverDisconnected, msg)
	}
}

func (b *linuxWorkerBackend) Probe(ctx context.Context) (SessionInfo, error) {
	if err := ValidateSessionConfig(b.session); err != nil {
		return SessionInfo{
			Available:   false,
			SessionType: b.session.SessionType,
			Display:     b.session.Display,
			Reason:      err.Error(),
		}, err
	}
	var info SessionInfo
	if err := b.call(ctx, "probe", nil, &info); err != nil {
		return SessionInfo{
			Available:   false,
			SessionType: b.session.SessionType,
			Display:     b.session.Display,
			Reason:      err.Error(),
		}, err
	}
	if !info.Available {
		reason := info.Reason
		if reason == "" {
			reason = "X11 或 AT-SPI 可访问性会话不可用"
		}
		return info, fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, reason)
	}
	return info, nil
}

func (b *linuxWorkerBackend) InspectWindow(ctx context.Context, req InspectWindowRequest) (WindowSnapshot, error) {
	var snap WindowSnapshot
	if err := b.call(ctx, "inspect_window", req, &snap); err != nil {
		return WindowSnapshot{}, err
	}
	return SanitizeWindowSnapshot(snap), nil
}

func (b *linuxWorkerBackend) CaptureWindow(ctx context.Context, req CaptureWindowRequest) (CapturedImage, error) {
	var res workerCaptureResult
	if err := b.call(ctx, "capture_window", req, &res); err != nil {
		return CapturedImage{}, err
	}
	pngBytes, err := base64.StdEncoding.DecodeString(res.PNGBase64)
	if err != nil {
		return CapturedImage{}, fmt.Errorf("%w: 局部截图 PNG 解码失败: %v", interaction.ErrDriverDisconnected, err)
	}
	return CapturedImage{
		MediaType: res.MediaType,
		PNG:       pngBytes,
		Width:     res.Width,
		Height:    res.Height,
	}, nil
}

func (b *linuxWorkerBackend) FocusWindow(ctx context.Context, req FocusWindowRequest) (WindowSnapshot, error) {
	var snap WindowSnapshot
	if err := b.call(ctx, "focus_window", req, &snap); err != nil {
		return WindowSnapshot{}, err
	}
	return SanitizeWindowSnapshot(snap), nil
}

func (b *linuxWorkerBackend) ClickControl(ctx context.Context, req ClickControlRequest) (BackendActionResult, error) {
	var res BackendActionResult
	if err := b.call(ctx, "click_control", req, &res); err != nil {
		return BackendActionResult{}, err
	}
	return res, nil
}

func (b *linuxWorkerBackend) InputText(ctx context.Context, req InputTextRequest) (BackendActionResult, error) {
	var res BackendActionResult
	if err := b.call(ctx, "input_text", req, &res); err != nil {
		return BackendActionResult{}, err
	}
	return res, nil
}

// AbortInFlight 立即终止在途受限子进程组，供 Cancel/撤权 实时中止使用。
func (b *linuxWorkerBackend) AbortInFlight() error {
	b.detachAndTerminate(nil)
	return nil
}

// Close 优雅关闭并回收受限子进程组与临时隔离目录。
func (b *linuxWorkerBackend) Close() error {
	b.procMu.Lock()
	if b.closed {
		b.procMu.Unlock()
		return nil
	}
	b.closed = true
	proc := b.proc
	b.proc = nil
	b.procMu.Unlock()

	if proc != nil {
		// 空闲时先尝试通知优雅退出，若正在执行则直接终止并确保进程组完全回收。
		if b.callMu.TryLock() {
			raw, _ := json.Marshal(workerRequest{ID: b.nextID.Add(1), Op: "shutdown"})
			_ = proc.writeLine(append(raw, '\n'))
			b.callMu.Unlock()
		}
		proc.terminate()
	}
	return nil
}
