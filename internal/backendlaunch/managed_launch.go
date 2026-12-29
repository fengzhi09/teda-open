package backendlaunch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"teda/internal/l2config"
	"teda/internal/l3model"
)

// managedLaunchSpec 是一次受管后台拉起所需的全部受信事实；凭据只在内存中传递。
type managedLaunchSpec struct {
	paths          ManagedPaths
	conn           l2config.Connection
	binary         string
	readyTimeout   time.Duration
	adviserSandbox *AdviserSandboxOptions
}

// ManagedProcess 是本进程拉起的受管后台。Release 只释放本地句柄，后台继续运行；
// Kill 只终止本进程创建的后台，不按名字、端口或进程组误杀其他进程。
type ManagedProcess struct {
	cmd        *exec.Cmd
	pid        int
	instanceID string
	stdoutPath string
	stderrPath string

	finished chan struct{}
	mu       sync.Mutex
	waitErr  error

	killOnce sync.Once
	killErr  error
}

// launchManaged 拉起同级 teda-backend serve --config，等待就绪并核对连接文件。
// 失败时已终止本进程创建的后台并清理日志；返回的错误只含本包自带的中文说明与
// 脱敏后的后台错误，不含凭据或原始 stderr。
func launchManaged(ctx context.Context, spec managedLaunchSpec) (*ManagedProcess, string, string, error) {
	binary, err := resolveBinary(managedBinary(spec.binary))
	if err != nil {
		return nil, "", "", err
	}
	for _, path := range []string{spec.paths.StdoutPath, spec.paths.StderrPath} {
		if err := prepareManagedLog(path); err != nil {
			return nil, "", "", err
		}
	}
	stdoutFile, err := os.OpenFile(spec.paths.StdoutPath, os.O_WRONLY, 0o600)
	if err != nil {
		return nil, "", "", errors.New("无法打开受管后台标准输出文件")
	}
	stderrFile, err := os.OpenFile(spec.paths.StderrPath, os.O_WRONLY, 0o600)
	if err != nil {
		_ = stdoutFile.Close()
		return nil, "", "", errors.New("无法打开受管后台错误输出文件")
	}
	defer func() {
		_ = stdoutFile.Close()
		_ = stderrFile.Close()
	}()

	adviserArgs, err := spec.adviserSandbox.toCLIArgs()
	if err != nil {
		return nil, "", "", err
	}
	args := []string{"serve", "--config", spec.paths.ConfigPath, "--connection", spec.paths.ConnectionPath, "--listen", "127.0.0.1:0"}
	if len(adviserArgs) > 0 {
		args = append(args, adviserArgs...)
	}
	cmd := exec.Command(binary, args...)
	cmd.Dir = spec.paths.Dir
	// 受管后台从私有 connection.json 读取凭据；不继承父进程可能存在的临时后台凭据。
	cmd.Env = withoutEnv(os.Environ(), TokenEnv)
	detachManagedCommand(cmd)
	cmd.Stdin = nil
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	if err := cmd.Start(); err != nil {
		return nil, "", "", errors.New("无法启动受管后台进程")
	}
	// 子进程已复制文件描述符，父进程的副本可以立即关闭；后台继续写入私有日志，
	// 不会因界面退出后的管道断开而被 SIGPIPE 终止。
	_ = stdoutFile.Close()
	_ = stderrFile.Close()

	proc := &ManagedProcess{
		cmd:        cmd,
		pid:        cmd.Process.Pid,
		stdoutPath: spec.paths.StdoutPath,
		stderrPath: spec.paths.StderrPath,
		finished:   make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		proc.mu.Lock()
		proc.waitErr = err
		proc.mu.Unlock()
		close(proc.finished)
	}()

	line, err := proc.awaitReadiness(ctx, spec.readyTimeout)
	if err != nil {
		_ = proc.Kill()
		detail := startupFailureDetail(proc.stderrPath, spec.conn.Token)
		proc.removeLogs()
		if detail != "" {
			return nil, "", "", fmt.Errorf("受管后台启动失败：%s（%v）", detail, err)
		}
		return nil, "", "", fmt.Errorf("受管后台启动失败：%v", err)
	}
	address, instance, err := parseReadiness(line, spec.conn.Token)
	if err != nil {
		_ = proc.Kill()
		proc.removeLogs()
		return nil, "", "", fmt.Errorf("受管后台就绪信息不合规：%w", err)
	}
	proc.instanceID = instance
	conn, err := l2config.ReadConnection(spec.paths.ConnectionPath)
	if err != nil {
		_ = proc.Kill()
		proc.removeLogs()
		return nil, "", "", fmt.Errorf("受管后台未更新连接文件：%w", err)
	}
	baseURL := "http://" + address
	if conn.Token != spec.conn.Token || conn.URL != baseURL || conn.BackendInstanceID != instance {
		_ = proc.Kill()
		proc.removeLogs()
		return nil, "", "", errors.New("受管后台写入的连接信息与就绪信息不一致，已终止本进程启动的后台")
	}
	// 启动日志只保留本次诊断所需；成功后回收，避免长期累积。后台文件偏移不受影响。
	_ = os.Truncate(spec.paths.StdoutPath, 0)
	_ = os.Truncate(spec.paths.StderrPath, 0)
	return proc, instance, baseURL, nil
}

// managedBinary 与自动模式一致：未显式指定时允许用 TEDA_BACKEND_BINARY 指定同级后台。
func managedBinary(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	return strings.TrimSpace(os.Getenv("TEDA_BACKEND_BINARY"))
}

// awaitReadiness 轮询私有 stdout 文件中的就绪单行；同时监听进程退出与取消。
func (p *ManagedProcess) awaitReadiness(ctx context.Context, timeout time.Duration) (string, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if data := readBoundedFile(p.stdoutPath, maxReadinessBytes); len(data) > 0 {
			if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
				return string(data[:idx]), nil
			}
		}
		select {
		case <-p.finished:
			if err := p.waitError(); err != nil {
				return "", fmt.Errorf("后台进程异常退出：%v", err)
			}
			return "", errors.New("受管后台在报告就绪前退出")
		case <-ctx.Done():
			return "", ctx.Err()
		case <-deadline.C:
			return "", errors.New("受管后台未在期限内报告就绪")
		case <-tick.C:
		}
	}
}

func (p *ManagedProcess) waitError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

// Kill 只终止本进程创建的受管后台，并等待其退出；可重复调用。
func (p *ManagedProcess) Kill() error {
	p.killOnce.Do(func() {
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		select {
		case <-p.finished:
			p.killErr = nil
		case <-time.After(killWait):
			p.killErr = errors.New("受管后台进程无法终止")
		}
	})
	return p.killErr
}

// Release 释放本地句柄；受管后台继续运行，供同一工程的其他界面重新连接。
func (p *ManagedProcess) Release() error { return nil }

func (p *ManagedProcess) removeLogs() {
	_ = os.Remove(p.stdoutPath)
	_ = os.Remove(p.stderrPath)
}

// Format 让任何格式化动词都不输出凭据或日志内容。
func (p *ManagedProcess) Format(f fmt.State, _ rune) {
	if p == nil {
		fmt.Fprint(f, "backendlaunch.ManagedProcess{<nil>}")
		return
	}
	fmt.Fprintf(f, "backendlaunch.ManagedProcess{PID:%d InstanceID:%s}", p.pid, p.instanceID)
}

// GoString 让 %#v 同样不输出凭据。
func (p *ManagedProcess) GoString() string { return fmt.Sprintf("%v", p) }

// prepareManagedLog 创建或截断私有日志文件，拒绝符号链接并收紧为 0600。
func prepareManagedLog(path string) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("受管后台日志文件必须是普通文件，不能是符号链接")
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return errors.New("无法收紧受管后台日志文件权限")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("无法检查受管后台日志文件")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.New("无法创建受管后台日志文件")
	}
	return f.Close()
}

var managedSecretPattern = regexp.MustCompile(`(?i)(token|api[_-]?key|authorization|secret|password)\s*[=:]\s*[^\s,;]+`)

// startupFailureDetail 只采纳带受控前缀的后台错误行，替换凭据与疑似秘密并截断；
// 不输出原始 stderr、路径堆栈或日志全文。
func startupFailureDetail(path, token string) string {
	data := readBoundedFile(path, managedMaxFailure)
	if len(data) == 0 {
		return ""
	}
	text := string(data)
	if token != "" {
		text = strings.ReplaceAll(text, token, "[已隐藏]")
	}
	for _, secret := range l3SecretValuesFromEnv() {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[已隐藏]")
		}
	}
	text = managedSecretPattern.ReplaceAllString(text, "$1=[已隐藏]")
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "teda-backend:") || strings.HasPrefix(line, "teda-backend ") || strings.HasPrefix(line, "l2config:") || strings.HasPrefix(line, "l3model:") {
			return truncateRunes(sanitizeControl(line), 400)
		}
		return ""
	}
	return ""
}

func l3SecretValuesFromEnv() []string {
	var out []string
	if v := strings.TrimSpace(os.Getenv(l3model.EnvModelAPIKey)); v != "" {
		out = append(out, v)
	}
	if keyEnv := strings.TrimSpace(os.Getenv(l3model.EnvModelKeyEnv)); keyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(keyEnv)); v != "" {
			out = append(out, v)
		}
	}
	if cfg, err := l3model.Load(l3model.LoadOptions{}); err == nil {
		if v := strings.TrimSpace(cfg.Model.APIKey); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func sanitizeControl(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
}

func truncateRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit]) + "…"
}
