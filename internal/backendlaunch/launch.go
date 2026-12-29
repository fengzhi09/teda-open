// Package backendlaunch 负责自动模式：启动并托管 teda-backend 子进程，直到本进程退出。
// 凭据只经环境传递，不进 argv、stdout 与日志；父进程持有 stdin 管道写端，关闭后后台自行退出。
// 本包不读取会话内容，不导入业务内核，只依赖 uiprotocol 与 uiclient。
package backendlaunch

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// TokenEnv 是后台凭据唯一的环境变量名。
const TokenEnv = "TEDA_BACKEND_TOKEN"

const (
	// DefaultReadyTimeout 是等待后台报告就绪的期限。
	DefaultReadyTimeout = 15 * time.Second
	// DefaultStopTimeout 是关闭 stdin 后等待后台自行退出的期限，超时才终止本进程创建的后台。
	DefaultStopTimeout = 5 * time.Second
	// killWait 是发出终止信号后等待进程退出的期限。
	killWait = 5 * time.Second
	// maxReadinessBytes 是就绪单行的字节上限。
	maxReadinessBytes = 4096
	// readyPath 是就绪信息里 http_url 必须带有的入口路径。
	readyPath = "/api/func_routes"
)

// Options 是一次自动启动的受信配置。
type Options struct {
	// Workspace 是后台固定工作区根目录，缺省为当前目录。
	Workspace string
	// SessionPath 是精确单文件授权；为空时不追加 --allow-file。只做 Stat，不读内容。
	SessionPath string
	// Binary 是显式受信的可执行文件绝对路径；为空时用同级 teda-backend。
	Binary string
	// L3ConfigPath 可选：显式指定 L3 独立模型或固定顾问配置文件路径（仅路径，绝不传凭据或令牌）。
	L3ConfigPath string
	// AdviserSandbox 可选：显式传递受信顾问沙箱与工具边界策略（绝不含令牌或代理凭据）。
	AdviserSandbox *AdviserSandboxOptions
	// ReadyTimeout 与 StopTimeout 为 0 时取默认值。
	ReadyTimeout time.Duration
	StopTimeout  time.Duration
}

// Backend 是本进程创建并托管的后台。关闭即结束该后台，不涉及任何其他进程。
type Backend struct {
	cfg          *uiclient.Config
	readyTimeout time.Duration
	stopTimeout  time.Duration
	stderrBytes  atomic.Int64

	cmd       *exec.Cmd
	stdin     io.WriteCloser
	exited    chan struct{}
	drained   chan struct{}
	waitErr   chan error
	closeOnce sync.Once
	closeErr  error
}

// generateToken 生成 12 到 24 个不透明字符；测试可替换为固定值。
var generateToken = func() (string, error) {
	buf := make([]byte, 9)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// Start 启动后台、等待就绪并返回固定了实例标识的连接配置。
// 失败时已终止本进程创建的子进程，返回的错误只含本包自带的中文说明。
func Start(ctx context.Context, opt Options) (*Backend, error) {
	if opt.Binary == "" {
		opt.Binary = os.Getenv("TEDA_BACKEND_BINARY")
	}
	binary, err := resolveBinary(opt.Binary)
	if err != nil {
		return nil, err
	}
	workspace := strings.TrimSpace(opt.Workspace)
	if workspace == "" {
		workspace, err = os.Getwd()
		if err != nil {
			return nil, errors.New("无法确定当前目录")
		}
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return nil, errors.New("workspace 路径无法解析")
	}
	allowFile := ""
	if strings.TrimSpace(opt.SessionPath) != "" {
		allowFile, err = filepath.Abs(opt.SessionPath)
		if err != nil {
			return nil, errors.New("会话路径无法解析")
		}
		info, err := os.Stat(allowFile)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("会话文件不存在或不是普通文件")
		}
	}
	if opt.AdviserSandbox != nil {
		if err := opt.AdviserSandbox.Validate(); err != nil {
			return nil, err
		}
	} else if err := validateAdviserSandboxEnv(os.Getenv); err != nil {
		return nil, err
	}
	adviserArgs, err := opt.AdviserSandbox.toCLIArgs()
	if err != nil {
		return nil, err
	}
	token, err := generateToken()
	if err != nil {
		return nil, errors.New("无法生成后台凭据")
	}
	if len(token) < 12 || len(token) > 24 {
		return nil, errors.New("后台凭据长度不合法")
	}

	args := []string{"serve", "--workspace", workspace, "--listen", "127.0.0.1:0", "--parent-control"}
	if allowFile != "" {
		args = append(args, "--allow-file", allowFile)
	}
	if l3Path := strings.TrimSpace(opt.L3ConfigPath); l3Path != "" {
		args = append(args, "--l3-config", l3Path)
	}
	if len(adviserArgs) > 0 {
		args = append(args, adviserArgs...)
	}
	cmd := exec.Command(binary, args...)
	cmd.Dir = workspace
	// 其余环境原样继承，后台自己读取已受信的模型、知识库与技能根配置。
	cmd.Env = append(withoutEnv(os.Environ(), TokenEnv), TokenEnv+"="+token)
	b := &Backend{
		readyTimeout: durationOr(opt.ReadyTimeout, DefaultReadyTimeout),
		stopTimeout:  durationOr(opt.StopTimeout, DefaultStopTimeout),
		cmd:          cmd,
		exited:       make(chan struct{}),
		drained:      make(chan struct{}),
		waitErr:      make(chan error, 1),
	}
	// 后台 stderr 只计数不落日志：原始错误文本可能含路径与环境密钥。
	cmd.Stderr = countWriter{n: &b.stderrBytes}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errors.New("无法建立后台输出管道")
	}
	b.stdin, err = cmd.StdinPipe()
	if err != nil {
		return nil, errors.New("无法建立后台控制管道")
	}
	if err := cmd.Start(); err != nil {
		return nil, errors.New("无法启动后台进程")
	}
	go func() {
		b.waitErr <- cmd.Wait()
		close(b.exited)
	}()
	ready := make(chan string, 1)
	go b.pump(stdout, ready)

	line, err := b.awaitReadiness(ctx, ready)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	address, instance, err := parseReadiness(line, token)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	b.cfg = &uiclient.Config{URL: "http://" + address, Token: token, InstanceID: instance}
	return b, nil
}

// Config 返回固定了实例标识的连接配置。Token 只应交给 uiclient.New。
func (b *Backend) Config() uiclient.Config { return *b.cfg }

// InstanceID 返回就绪信息给出的后台实例标识。
func (b *Backend) InstanceID() string { return b.cfg.InstanceID }

// Client 创建固定了实例标识的 JSON 客户端。
func (b *Backend) Client() (*uiclient.Client, error) { return uiclient.New(b.Config()) }

// StderrBytes 返回后台写入 stderr 的字节数；内容不保留。
func (b *Backend) StderrBytes() int64 { return b.stderrBytes.Load() }

// Close 关闭控制管道并等待后台自行退出；超时才终止本进程创建的后台。可重复调用。
func (b *Backend) Close() error {
	b.closeOnce.Do(func() { b.closeErr = b.stop() })
	return b.closeErr
}

// Format 让任何格式化动词都不输出凭据。
func (b *Backend) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "backendlaunch.Backend{%v StderrBytes:%d}", b.cfg, b.StderrBytes())
}

// GoString 让 %#v 同样不输出凭据。
func (b *Backend) GoString() string { return fmt.Sprintf("%v", b) }

func (b *Backend) stop() error {
	_ = b.stdin.Close()
	killed := false
	if !awaitSignal(b.exited, b.stopTimeout) {
		killed = true
		if b.cmd.Process != nil {
			_ = b.cmd.Process.Kill()
		}
		if !awaitSignal(b.exited, killWait) {
			return errors.New("后台进程无法终止")
		}
	}
	awaitSignal(b.drained, killWait)
	switch err := <-b.waitErr; {
	case killed:
		return errors.New("后台未在期限内退出，已终止本进程创建的后台")
	case err == nil:
		return nil
	default:
		return errors.New("后台异常退出")
	}
}

// pump 读取就绪单行后把其余 stdout 全部丢弃，避免后台因管道写满而无法退出。
func (b *Backend) pump(stdout io.ReadCloser, ready chan<- string) {
	defer close(b.drained)
	reader := bufio.NewReaderSize(stdout, maxReadinessBytes)
	line, err := reader.ReadSlice('\n')
	if err == nil {
		ready <- string(line)
	} else {
		ready <- ""
	}
	_, _ = io.Copy(io.Discard, reader)
	_, _ = io.Copy(io.Discard, stdout)
	_ = stdout.Close()
}

func (b *Backend) awaitReadiness(ctx context.Context, ready <-chan string) (string, error) {
	timer := time.NewTimer(b.readyTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return "", fmt.Errorf("等待后台就绪已中止：%w", ctx.Err())
	case <-timer.C:
		return "", errors.New("后台未在期限内报告就绪")
	case line := <-ready:
		if strings.TrimSpace(line) == "" {
			return "", errors.New("后台未按合同输出就绪信息")
		}
		return line, nil
	}
}

// readiness 是后台 stdout 首行的合同字段；字段集合固定，不新增全局字段。
type readiness struct {
	Address    string `json:"address"`
	HTTPURL    string `json:"http_url"`
	InstanceID string `json:"backend_instance_id"`
}

// parseReadiness 核对就绪信息：只接受回环地址、指向同一地址的入口 URL 与有界的实例标识，
// 并且任何字段都不得夹带凭据。返回的 address 供 uiclient.Config.URL 使用。
func parseReadiness(line, token string) (address, instance string, err error) {
	bad := errors.New("后台就绪信息不符合合同")
	if token != "" && strings.Contains(line, token) {
		return "", "", errors.New("后台就绪信息含凭据，已拒绝")
	}
	var ready readiness
	if err := uiprotocol.DecodeStrict([]byte(strings.TrimSpace(line)), &ready); err != nil {
		return "", "", bad
	}
	host, port, err := net.SplitHostPort(ready.Address)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		return "", "", bad
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", bad
	}
	entry, err := url.Parse(ready.HTTPURL)
	if err != nil || entry.Scheme != "http" || entry.Host != ready.Address || entry.Path != readyPath ||
		entry.User != nil || entry.Opaque != "" || entry.RawPath != "" || entry.RawQuery != "" ||
		entry.ForceQuery || entry.Fragment != "" || entry.RawFragment != "" {
		return "", "", bad
	}
	if ready.InstanceID == "" || ready.InstanceID != strings.TrimSpace(ready.InstanceID) ||
		len(ready.InstanceID) > uiclient.MaxInstanceIDLen {
		return "", "", bad
	}
	return ready.Address, ready.InstanceID, nil
}

// resolveBinary 解析受信的后台可执行文件：显式配置必须是绝对路径，否则用同级 teda-backend。
func resolveBinary(explicit string) (string, error) {
	if explicit != "" {
		if !filepath.IsAbs(explicit) {
			return "", errors.New("TEDA_BACKEND_BINARY 必须是可执行文件的绝对路径")
		}
		return checkBinary(explicit)
	}
	return SiblingBackend()
}

// SiblingBackend 查找与当前程序一同安装的后台，不搜索 PATH。
func SiblingBackend() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", errors.New("无法定位当前可执行文件")
	}
	return checkBinary(siblingPath(self, "teda-backend"))
}

func siblingPath(self, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(self), name)
}

func checkBinary(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("找不到后台可执行文件：需要同级 teda-backend，或用 TEDA_BACKEND_BINARY 指定")
	}
	return path, nil
}

func durationOr(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func awaitSignal(ch <-chan struct{}, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func withoutEnv(env []string, key string) []string {
	out := make([]string, 0, len(env))
	prefix := key + "="
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	return out
}

// countWriter 只统计字节数，不保留内容。
type countWriter struct{ n *atomic.Int64 }

func (w countWriter) Write(p []byte) (int, error) {
	w.n.Add(int64(len(p)))
	return len(p), nil
}
