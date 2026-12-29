package browser

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"teda/internal/interaction"
)

//go:embed worker_script.py
var embeddedWorkerScript []byte

type rpcReadResult struct {
	line []byte
	err  error
}

// goalWorker 管理单一 Goal 专属的受限 Python + Chromium 进程组与隔离临时目录。
type goalWorker struct {
	goalID     string
	tempDir    string
	cmd        *exec.Cmd
	pid        int
	browserPID int

	stdinMu sync.Mutex
	stdin   io.WriteCloser
	respCh  chan rpcReadResult
	doneCh  chan struct{}
	waitErr error

	stderr     *os.File
	stderrDone chan error
	stderrMu   sync.Mutex
	stderrBuf  bytes.Buffer

	callMu sync.Mutex
	seq    atomic.Int64

	closed      atomic.Bool
	closeOnce   sync.Once
	closeErr    error
	stopTimeout time.Duration
}

func startGoalWorker(ctx context.Context, goalID string, cfg Config, avail Availability) (*goalWorker, workerReady, error) {
	if !avail.Available {
		return nil, workerReady{}, fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, avail.Reason)
	}

	workRoot := strings.TrimSpace(cfg.WorkDir)
	if workRoot != "" {
		if err := os.MkdirAll(workRoot, 0o700); err != nil {
			return nil, workerReady{}, fmt.Errorf("创建浏览器隔离根目录失败: %w", err)
		}
	}
	tempDir, err := os.MkdirTemp(workRoot, "teda-bu-goal-*")
	if err != nil {
		return nil, workerReady{}, fmt.Errorf("创建目标隔离临时目录失败: %w", err)
	}

	subDirs := []string{"home", "tmp", "config", "data", "cache", "state"}
	for _, sub := range subDirs {
		if err := os.MkdirAll(filepath.Join(tempDir, sub), 0o700); err != nil {
			_ = os.RemoveAll(tempDir)
			return nil, workerReady{}, fmt.Errorf("初始化目标隔离目录失败: %w", err)
		}
	}

	scriptPath := filepath.Join(tempDir, "worker_script.py")
	if err := os.WriteFile(scriptPath, embeddedWorkerScript, 0o600); err != nil {
		_ = os.RemoveAll(tempDir)
		return nil, workerReady{}, fmt.Errorf("写入受限浏览器脚本失败: %w", err)
	}

	cmd := exec.Command(avail.PythonPath, "-u", "-B", scriptPath)
	cmd.Dir = tempDir
	cmd.Env = buildWorkerEnv(tempDir, cfg, avail)
	configureProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return nil, workerReady{}, fmt.Errorf("建立工作进程 stdin 管道失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = os.RemoveAll(tempDir)
		return nil, workerReady{}, fmt.Errorf("建立工作进程 stdout 管道失败: %w", err)
	}
	// Playwright 的 Node 驱动继承 Python 的 stderr。用独立管道等待最后一个
	// 写端退出，避免 cmd.Wait 在 Python 退出时提前关闭读端。
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = os.RemoveAll(tempDir)
		return nil, workerReady{}, fmt.Errorf("建立工作进程 stderr 管道失败: %w", err)
	}

	cmd.Stderr = stderrWriter
	if err := cmd.Start(); err != nil {
		_ = stderr.Close()
		_ = stderrWriter.Close()
		_ = stdin.Close()
		_ = os.RemoveAll(tempDir)
		return nil, workerReady{}, fmt.Errorf("%w: 启动受限浏览器工作进程失败: %v", interaction.ErrDriverUnavailable, err)
	}

	_ = stderrWriter.Close()
	w := &goalWorker{
		stderr:      stderr,
		stderrDone:  make(chan error, 1),
		stopTimeout: cfg.StopTimeout,
		goalID:      goalID,
		tempDir:     tempDir,
		cmd:         cmd,
		pid:         cmd.Process.Pid,
		stdin:       stdin,
		respCh:      make(chan rpcReadResult, 8),
		doneCh:      make(chan struct{}),
	}

	go w.drainStderr()
	go w.readStdout(stdout)
	go w.waitProcess()

	startCtx, cancel := context.WithTimeout(ctx, cfg.StartTimeout)
	defer cancel()

	select {
	case <-startCtx.Done():
		_ = w.forceKillAndCleanup()
		return nil, workerReady{}, fmt.Errorf("%w: 启动浏览器工作进程超时: %v", interaction.ErrDriverUnavailable, startCtx.Err())
	case item, ok := <-w.respCh:
		if !ok || item.err != nil {
			diag := w.stderrSummary()
			_ = w.forceKillAndCleanup()
			return nil, workerReady{}, fmt.Errorf("%w: 浏览器工作进程启动异常断开(%s)", interaction.ErrDriverDisconnected, diag)
		}
		var ready workerReady
		if err := json.Unmarshal(item.line, &ready); err != nil {
			_ = w.forceKillAndCleanup()
			return nil, workerReady{}, fmt.Errorf("%w: 浏览器工作进程握手格式非法: %v", interaction.ErrDriverUnavailable, err)
		}
		if !ready.Ready {
			_ = w.forceKillAndCleanup()
			if code := strings.TrimSpace(ready.ErrorCode); code != "" {
				return nil, ready, fmt.Errorf("%w: 浏览器启动失败(%s): %s", interaction.ErrDriverUnavailable, code, ready.Error)
			}
			return nil, ready, fmt.Errorf("%w: 浏览器启动失败: %s", interaction.ErrDriverUnavailable, ready.Error)
		}
		if !ready.RouteWebSocketSupported {
			_ = w.forceKillAndCleanup()
			return nil, ready, fmt.Errorf("%w: 浏览器工作进程未确认 BrowserContext.route_web_socket 支持，拒绝启动", interaction.ErrDriverUnavailable)
		}
		w.browserPID = ready.BrowserPID
		return w, ready, nil
	}
}

func buildWorkerEnv(tempDir string, cfg Config, avail Availability) []string {
	tmpPath := filepath.Join(tempDir, "tmp")
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(tempDir, "home"),
		"TMPDIR=" + tmpPath,
		"TEMP=" + tmpPath,
		"TMP=" + tmpPath,
		"XDG_CONFIG_HOME=" + filepath.Join(tempDir, "config"),
		"XDG_DATA_HOME=" + filepath.Join(tempDir, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(tempDir, "cache"),
		"XDG_STATE_HOME=" + filepath.Join(tempDir, "state"),
		"PYTHONDONTWRITEBYTECODE=1",
		"PYTHONUNBUFFERED=1",
		"NO_PROXY=*",
		"no_proxy=*",
		"TEDA_BU_VIEWPORT_W=" + strconv.Itoa(cfg.ViewportWidth),
		"TEDA_BU_VIEWPORT_H=" + strconv.Itoa(cfg.ViewportHeight),
	}
	if lang := os.Getenv("LANG"); lang != "" {
		env = append(env, "LANG="+lang)
	}
	if lc := os.Getenv("LC_ALL"); lc != "" {
		env = append(env, "LC_ALL="+lc)
	}
	if cfg.headless() {
		env = append(env, "TEDA_BU_HEADLESS=1")
	} else {
		env = append(env, "TEDA_BU_HEADLESS=0")
		for _, k := range []string{"DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR"} {
			if v := os.Getenv(k); v != "" {
				env = append(env, k+"="+v)
			}
		}
	}
	if strings.TrimSpace(avail.UserSitePath) != "" {
		env = append(env, "PYTHONPATH="+avail.UserSitePath)
	}
	if strings.TrimSpace(avail.BrowsersPath) != "" {
		env = append(env, "PLAYWRIGHT_BROWSERS_PATH="+avail.BrowsersPath)
	}
	return env
}

func (w *goalWorker) drainStderr() {
	defer w.stderr.Close()
	buf := make([]byte, 2048)
	for {
		n, err := w.stderr.Read(buf)
		if n > 0 {
			w.stderrMu.Lock()
			if w.stderrBuf.Len() < 8192 {
				w.stderrBuf.Write(buf[:n])
			}
			w.stderrMu.Unlock()
		}
		if err != nil {
			w.stderrDone <- err
			return
		}
	}
}

func (w *goalWorker) readStdout(r io.Reader) {
	defer close(w.respCh)
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				cp := make([]byte, len(trimmed))
				copy(cp, trimmed)
				w.respCh <- rpcReadResult{line: cp}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				w.respCh <- rpcReadResult{err: err}
			}
			return
		}
	}
}

func (w *goalWorker) waitProcess() {
	defer close(w.doneCh)
	w.waitErr = w.cmd.Wait()
	w.closed.Store(true)
}

func (w *goalWorker) stderrSummary() string {
	w.stderrMu.Lock()
	defer w.stderrMu.Unlock()
	return truncateText(w.stderrBuf.String(), 320)
}

func (w *goalWorker) alive() bool {
	return !w.closed.Load()
}

// call 发送单条封闭 RPC 指令并等待结果。
// 一旦调用上下文取消、超时或管道断开，立即清理工作进程且绝不自动重试。
func (w *goalWorker) call(ctx context.Context, op string, params map[string]any) (rpcResponse, error) {
	w.callMu.Lock()
	defer w.callMu.Unlock()

	if w.closed.Load() {
		return rpcResponse{}, fmt.Errorf("%w: 浏览器工作进程已断开", interaction.ErrDriverDisconnected)
	}

	reqID := fmt.Sprintf("req-%d", w.seq.Add(1))
	payload, err := json.Marshal(rpcRequest{
		ID:     reqID,
		Op:     op,
		Params: params,
	})
	if err != nil {
		return rpcResponse{}, fmt.Errorf("编码浏览器指令失败: %w", err)
	}
	payload = append(payload, '\n')

	w.stdinMu.Lock()
	_, writeErr := w.stdin.Write(payload)
	w.stdinMu.Unlock()
	if writeErr != nil {
		_ = w.forceKillAndCleanup()
		return rpcResponse{}, fmt.Errorf("%w: 发送指令失败: %v", interaction.ErrDriverDisconnected, writeErr)
	}

	select {
	case <-ctx.Done():
		// 主动中断或超时时，立即断开工作进程，禁止继续派发动作。
		_ = w.forceKillAndCleanup()
		return rpcResponse{}, ctx.Err()
	case item, ok := <-w.respCh:
		if !ok || item.err != nil {
			diag := w.stderrSummary()
			_ = w.forceKillAndCleanup()
			if diag != "" {
				return rpcResponse{}, fmt.Errorf("%w: 浏览器工作进程意外断开(%s)", interaction.ErrDriverDisconnected, diag)
			}
			return rpcResponse{}, fmt.Errorf("%w: 浏览器工作进程意外断开", interaction.ErrDriverDisconnected)
		}
		var resp rpcResponse
		if err := json.Unmarshal(item.line, &resp); err != nil {
			_ = w.forceKillAndCleanup()
			return rpcResponse{}, fmt.Errorf("%w: 浏览器响应解析失败: %v", interaction.ErrDriverDisconnected, err)
		}
		if resp.ID != "" && resp.ID != reqID {
			_ = w.forceKillAndCleanup()
			return rpcResponse{}, fmt.Errorf("%w: 浏览器响应序号失配(%s != %s)", interaction.ErrDriverDisconnected, resp.ID, reqID)
		}
		return resp, nil
	}
}

// shutdownGracefully 通知空闲工作进程关闭，逾期则中断。
func (w *goalWorker) shutdownGracefully(timeout time.Duration) error {
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		req, _ := json.Marshal(rpcRequest{ID: "shutdown", Op: "shutdown"})
		w.stdinMu.Lock()
		_, _ = w.stdin.Write(append(req, '\n'))
		_ = w.stdin.Close()
		w.stdinMu.Unlock()
		select {
		case <-w.doneCh:
		case <-time.After(timeout):
			_ = w.cmd.Process.Kill()
		}
		w.closeErr = w.waitAndCleanup()
	})
	return w.closeErr
}

// forceKillAndCleanup 立即中断 Python，不等待在途动作。Playwright 驱动在
// 断管后会关闭独立进程组中的 Chromium 并等待其退出，不能同时杀掉驱动。
func (w *goalWorker) forceKillAndCleanup() error {
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		_ = w.cmd.Process.Kill()
		_ = w.stdin.Close()
		w.closeErr = w.waitAndCleanup()
	})
	return w.closeErr
}

func (w *goalWorker) waitAndCleanup() error {
	deadline := time.Now().Add(w.stopTimeout)
	timeout := time.NewTimer(w.stopTimeout)
	defer timeout.Stop()
	defer w.stderr.Close()
	select {
	case <-w.doneCh:
	case <-timeout.C:
		_ = killProcessGroup(w.pid)
		return errors.New("浏览器工作进程退出超时")
	}
	select {
	case err := <-w.stderrDone:
		if !errors.Is(err, io.EOF) {
			return fmt.Errorf("无法确认 Playwright 驱动退出: %w", err)
		}
	case <-timeout.C:
		if processGroupAlive(w.pid) {
			_ = killProcessGroup(w.pid)
		}
		return errors.New("Playwright 驱动退出超时")
	}
	if !waitProcessGroupDead(w.pid, time.Until(deadline)) {
		_ = killProcessGroup(w.pid)
		return errors.New("浏览器进程组退出超时")
	}
	// 即使 Python 与 Node 同时崩溃，独立进程组中的浏览器也可能仍在写入缓存。
	// 握手中的 PID 只允许检查存活状态，不向其发出终止信号。
	if !waitProcessGroupDead(w.browserPID, time.Until(deadline)) {
		return errors.New("Chromium 进程组退出超时")
	}
	return os.RemoveAll(w.tempDir)
}

func waitProcessGroupDead(pid int, maxWait time.Duration) bool {
	deadline := time.Now().Add(maxWait)
	for processGroupAlive(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}
