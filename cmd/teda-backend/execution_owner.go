package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"teda/internal/backend"
	"teda/internal/filelock"
	"teda/internal/l2config"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const (
	exitIncompatibleTaskState = 78
	ownerControlPath          = "/__teda_execution_owner"
	ownerAuthHeader           = "Teda-Execution-Owner"
	ownerInstanceHeader       = "Teda-Execution-Instance"
	ownerLease                = "owner.lock"
	ownerRelayLease           = "relay.lock"
	ownerDiscovery            = "owner.json"
	ownerSocket               = "owner.sock"
	ownerTempPrefix           = "teda-owner-"
)

type executionOwnerBinding struct {
	dir, config, connection, token string
	workspace, digest              string
	configHash                     [sha256.Size]byte
}

type executionOwnerRecord struct {
	Config    string `json:"config"`
	Workspace string `json:"workspace"`
	Binding   string `json:"binding"`
	Address   string `json:"address"`
	Instance  string `json:"instance"`
	Socket    string `json:"socket"`
	Nonce     string `json:"nonce"`
	PID       int    `json:"pid"`
}

type executionOwner struct {
	binding   executionOwnerBinding
	record    executionOwnerRecord
	lease     *os.File
	listener  net.Listener
	socketDir string
	published bool
}

func loadExecutionOwnerBinding(cfg *l2config.Config, connPath, token string, flags *flag.FlagSet) (executionOwnerBinding, error) {
	var b executionOwnerBinding
	b.config, b.token = cfg.Path(), token
	var err error
	b.connection, err = filepath.Abs(connPath)
	if err != nil {
		return b, err
	}
	b.configHash = cfg.SourceHash()
	if !b.current() {
		return b, errors.New("加载执行所有者绑定时配置已变化")
	}
	b.workspace = cfg.ResolveWorkspace().ID
	hash := sha256.New()
	fmt.Fprintf(hash, "%q\n%q\n%x\n", b.config, b.connection, b.configHash)
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config", "connection", "listen", "execution-owner-address":
		default:
			fmt.Fprintf(hash, "%q=%q\n", f.Name, f.Value.String())
		}
	})
	fmt.Fprintf(hash, "%q\n", os.Getenv("TEDA_PROMPT_DIR"))
	b.digest = hex.EncodeToString(hash.Sum(nil))
	b.dir = filepath.Join(cfg.Base(), "execution-owner")
	if _, err := os.Lstat(b.dir); errors.Is(err, os.ErrNotExist) {
		// Validate legacy state before creating ownership files. Runtime startup checks it again under its lease.
		if err := taskruntime.CheckPersistedState(filepath.Join(cfg.Base(), "runtime")); err != nil {
			return b, fmt.Errorf("任务运行时无法启动：%w", err)
		}
	}
	if err := os.Mkdir(b.dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return b, err
	}
	if err := checkSharedPrivateDir(b.dir); err != nil {
		return b, err
	}
	return b, nil
}

func executionConfigHash(path string) ([sha256.Size]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return [sha256.Size]byte{}, errors.New("执行所有者无法核对受管配置")
	}
	return sha256.Sum256(raw), nil
}

func (b executionOwnerBinding) current() bool {
	hash, err := executionConfigHash(b.config)
	if err != nil || hash != b.configHash {
		return false
	}
	conn, err := l2config.ReadConnection(b.connection)
	return err == nil && subtle.ConstantTimeCompare([]byte(conn.Token), []byte(b.token)) == 1
}

func tryExecutionOwnerLease(dir, name string) (*os.File, error) {
	path := filepath.Join(dir, name)
	if err := checkSharedPrivateRegularFile(path, "执行所有者锁"); err != nil {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := filelock.TryLockExclusive(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func readExecutionOwnerRecord(dir string) (executionOwnerRecord, error) {
	var rec executionOwnerRecord
	path := filepath.Join(dir, ownerDiscovery)
	fi, err := os.Lstat(path)
	if err != nil {
		return rec, err
	}
	if err := checkSharedPrivateRegularFile(path, "执行所有者登记"); err != nil || fi.Size() > 4096 {
		return rec, errors.New("执行所有者登记不可读")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(data, &rec); err != nil || rec.PID <= 0 || len(rec.Nonce) != 24 ||
		rec.Instance == "" || rec.Workspace == "" || len(rec.Binding) != 64 || !filepath.IsAbs(rec.Config) ||
		!loopbackOwnerAddress(rec.Address) || !filepath.IsAbs(rec.Socket) ||
		filepath.Base(rec.Socket) != ownerSocket || !strings.HasPrefix(filepath.Base(filepath.Dir(rec.Socket)), ownerTempPrefix) {
		return rec, errors.New("执行所有者登记身份不合法")
	}
	return rec, nil
}

func loopbackOwnerAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	n, err := strconv.Atoi(port)
	return ip != nil && ip.IsLoopback() && err == nil && n > 0 && n <= 65535
}

func openExecutionOwner(binding executionOwnerBinding, address string) (*executionOwner, error) {
	if !loopbackOwnerAddress(address) || !binding.current() {
		return nil, errors.New("执行所有者绑定已经变化")
	}
	lease, err := tryExecutionOwnerLease(binding.dir, ownerLease)
	if err != nil {
		return nil, fmt.Errorf("无法取得执行所有者锁：%w", err)
	}
	o := &executionOwner{binding: binding, lease: lease}
	started := false
	defer func() {
		if !started {
			o.close()
		}
	}()
	// 回收已退出的所有者留在私有临时目录中的套接字。
	if prior, err := readExecutionOwnerRecord(binding.dir); err == nil {
		dir := filepath.Dir(prior.Socket)
		if checkSharedPrivateDir(dir) == nil {
			_ = os.Remove(prior.Socket)
			_ = os.Remove(dir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	o.socketDir, err = os.MkdirTemp("", ownerTempPrefix)
	if err != nil {
		return nil, err
	}
	nonce, err := l2config.NewToken()
	if err != nil {
		return nil, err
	}
	o.record = executionOwnerRecord{
		Config: binding.config, Workspace: binding.workspace, Binding: binding.digest, Address: address,
		Socket: filepath.Join(o.socketDir, ownerSocket), Nonce: nonce, PID: os.Getpid(),
	}
	o.listener, err = net.Listen("unix", o.record.Socket)
	if err != nil {
		return nil, fmt.Errorf("无法监听执行所有者私有通道：%w", err)
	}
	started = true
	return o, nil
}

func (o *executionOwner) close() {
	if o.listener != nil {
		_ = o.listener.Close()
	}
	if o.published {
		_ = os.Remove(filepath.Join(o.binding.dir, ownerDiscovery))
	}
	if o.socketDir != "" {
		_ = os.Remove(o.socketDir)
	}
	_ = o.lease.Close()
}

func (o *executionOwner) publish(instance string) error {
	if !o.binding.current() {
		return errors.New("执行所有者启动时受管配置已变化")
	}
	o.record.Instance = instance
	raw, err := json.Marshal(o.record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(o.binding.dir, ".owner-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(o.binding.dir, ownerDiscovery)); err != nil {
		return err
	}
	o.published = true
	return nil
}

func (o *executionOwner) watchBinding(ctx context.Context, cancel context.CancelFunc) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !o.binding.current() {
				cancel()
				return
			}
		}
	}
}

func (o *executionOwner) handler(next http.Handler, instance string, cancel context.CancelFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(ownerAuthHeader)), []byte(o.record.Nonce)) != 1 {
			http.Error(w, "invalid execution owner", http.StatusUnauthorized)
			return
		}
		r.Header.Del(ownerAuthHeader)
		if r.URL.Path == ownerControlPath {
			if r.Header.Get(ownerInstanceHeader) != instance {
				http.Error(w, "execution owner identity changed", http.StatusConflict)
				return
			}
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusAccepted)
				cancel()
				return
			}
		}
		if !o.binding.current() {
			http.Error(w, "execution owner binding changed", http.StatusConflict)
			cancel()
			return
		}
		if r.URL.Path == ownerControlPath {
			_, _ = io.WriteString(w, instance)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func executionOwnerTransport(rec executionOwnerRecord) (*http.Transport, error) {
	if err := checkSharedPrivateDir(filepath.Dir(rec.Socket)); err != nil {
		return nil, err
	}
	info, err := os.Lstat(rec.Socket)
	if err != nil || info.Mode().Type() != os.ModeSocket {
		return nil, errors.New("执行所有者私有通道缺失")
	}
	dialer := net.Dialer{Timeout: time.Second}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", rec.Socket)
		},
		IdleConnTimeout: 30 * time.Second,
	}, nil
}

func ownerControl(ctx context.Context, transport *http.Transport, rec executionOwnerRecord, method string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, "http://localhost"+ownerControlPath, nil)
	if err != nil {
		return err
	}
	r.Header.Set(ownerAuthHeader, rec.Nonce)
	r.Header.Set(ownerInstanceHeader, rec.Instance)
	resp, err := transport.RoundTrip(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if method == http.MethodPost && resp.StatusCode == http.StatusAccepted {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil || resp.StatusCode != http.StatusOK || string(raw) != rec.Instance {
		return errors.New("执行所有者进程身份或授权不匹配")
	}
	return nil
}

func serveExecutionRelay(binding executionOwnerBinding, argv []string, listen string, secretFD int) error {
	if !strings.HasPrefix(listen, "127.0.0.1:") && !strings.HasPrefix(listen, "[::1]:") && !strings.HasPrefix(listen, "localhost:") {
		return errors.New("只允许回环监听地址")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	relayLease, err := tryExecutionOwnerLease(binding.dir, ownerRelayLease)
	if err != nil {
		return fmt.Errorf("无法取得受管连接代理锁：%w", err)
	}
	defer relayLease.Close()

	lease, err := tryExecutionOwnerLease(binding.dir, ownerLease)
	startOwner := err == nil
	if startOwner {
		_ = lease.Close()
	} else if !errors.Is(err, filelock.ErrWouldBlock) {
		return err
	}
	var rec executionOwnerRecord
	if !startOwner {
		rec, err = readExecutionOwnerRecord(binding.dir)
		if err != nil {
			return fmt.Errorf("原执行所有者存活，但登记不可核对：%w", err)
		}
		if rec.Config != binding.config || rec.Workspace != binding.workspace || rec.Binding != binding.digest || !binding.current() {
			return errors.New("执行所有者工作区、配置或授权已变化，拒绝接入")
		}
		host, port, err := net.SplitHostPort(listen)
		ownerHost, ownerPort, _ := net.SplitHostPort(rec.Address)
		if err != nil || (host != ownerHost && host != "localhost") || (port != "0" && port != ownerPort) {
			return errors.New("原执行所有者已绑定不同公开监听地址")
		}
		listen = rec.Address
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("无法监听执行所有者的公开回环地址：%w", err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	if startOwner {
		rec, err = launchExecutionOwner(ctx, binding, argv, address, secretFD)
		if err != nil {
			return err
		}
	}
	transport, err := executionOwnerTransport(rec)
	if err != nil {
		return err
	}
	defer transport.CloseIdleConnections()
	if err := ownerControl(ctx, transport, rec, http.MethodGet); err != nil {
		return fmt.Errorf("原执行所有者身份不可核对：%w", err)
	}
	conn, err := l2config.ReadConnection(binding.connection)
	if err != nil || !binding.current() {
		return errors.New("连接登记或授权已变化，拒绝接入")
	}
	conn.URL, conn.BackendInstanceID = "http://"+address, rec.Instance
	if err := l2config.WriteConnection(binding.connection, conn); err != nil {
		return err
	}
	return runExecutionRelay(ctx, listener, binding.dir, rec, transport)
}

func runExecutionRelay(ctx context.Context, listener net.Listener, dir string, rec executionOwnerRecord, transport *http.Transport) error {
	relay := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(&url.URL{Scheme: "http", Host: "localhost"})
			req.Out.Host = req.In.Host
			req.Out.URL.RawQuery = req.In.URL.RawQuery
			req.Out.Header.Set(ownerAuthHeader, rec.Nonce)
			// 禁止本机 HTTP transport 根据客户端自报的幂等键重试请求。
			req.Out.Header.Del("Idempotency-Key")
			req.Out.Header.Del("X-Idempotency-Key")
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
				APIVersion: uiprotocol.APIVersion, InstanceID: rec.Instance,
				Error: uiprotocol.Problem{Code: uiprotocol.CodeCapabilityUnavailable, Message: "执行所有者连接中断，请按原操作和运行编号核对。", Retryable: true},
			})
		},
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 私有管理请求只能经由所有者套接字提交。
			if r.Method == http.MethodConnect || r.URL.Path == ownerControlPath {
				http.NotFound(w, r)
				return
			}
			relay.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: backend.ReadTimeout, ReadTimeout: backend.ReadTimeout,
		IdleTimeout: 60 * time.Second,
	}
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(listener) }()
	defer server.Close()
	_ = json.NewEncoder(os.Stdout).Encode(readiness{
		Address: rec.Address, HTTPURL: "http://" + rec.Address + "/api/func_routes", BackendInstanceID: rec.Instance,
	})
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errs:
			return err
		case <-ticker.C:
			// A slow or suspended owner still holds its lease and keeps the public endpoint.
			lease, err := tryExecutionOwnerLease(dir, ownerLease)
			if errors.Is(err, filelock.ErrWouldBlock) {
				continue
			}
			if err != nil {
				return fmt.Errorf("执行所有者租约无法核对：%w", err)
			}
			_ = lease.Close()
			if _, err := os.Lstat(filepath.Join(dir, ownerDiscovery)); errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return errors.New("执行所有者异常退出，原委托待核对")
		}
	}
}

func launchExecutionOwner(ctx context.Context, b executionOwnerBinding, argv []string, address string, secretFD int) (executionOwnerRecord, error) {
	var rec executionOwnerRecord
	exe, err := os.Executable()
	if err != nil {
		return rec, err
	}
	args := append(append([]string(nil), argv...), "--execution-owner-address", address)
	cmd := exec.Command(exe, args...)
	detachExecutionOwner(cmd)
	if secretFD >= 3 {
		if secretFD > 1024 {
			return rec, errors.New("受信凭据管道文件描述符超限")
		}
		cmd.ExtraFiles = make([]*os.File, secretFD-2)
		fd := os.NewFile(uintptr(secretFD), "trusted-secret")
		if fd == nil {
			return rec, errors.New("受信凭据管道不存在")
		}
		defer fd.Close()
		cmd.ExtraFiles[secretFD-3] = fd
	}
	log, err := os.CreateTemp(b.dir, ".startup-")
	if err != nil {
		return rec, err
	}
	defer log.Close()
	defer os.Remove(log.Name())
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		return rec, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	ctx, cancel := context.WithTimeout(ctx, 29*time.Second)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		rec, err = readExecutionOwnerRecord(b.dir)
		if err == nil && rec.PID == cmd.Process.Pid && rec.Address == address && rec.Binding == b.digest && rec.Workspace == b.workspace {
			return rec, nil
		}
		select {
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGTERM)
			return rec, fmt.Errorf("执行所有者启动未确认：%w", ctx.Err())
		case err := <-exited:
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == exitIncompatibleTaskState {
				return rec, errors.New("任务状态版本不兼容，执行所有者未启动")
			}
			return rec, errors.New("执行所有者在报告就绪前退出")
		case <-ticker.C:
		}
	}
}

func stopExecutionOwner(args []string) error {
	if !executionOwnerSupported {
		return errors.New("此平台未使用独立执行所有者")
	}
	fs := flag.NewFlagSet("stop-owner", flag.ContinueOnError)
	config := fs.String("config", "", "受管配置路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *config == "" || fs.NArg() != 0 {
		return errors.New("用法：teda-backend stop-owner --config PATH")
	}
	path, err := filepath.Abs(*config)
	if err != nil {
		return err
	}
	dir := filepath.Join(filepath.Dir(path), "execution-owner")
	if err := checkSharedPrivateDir(dir); err != nil {
		return err
	}
	rec, err := readExecutionOwnerRecord(dir)
	if err != nil {
		return err
	}
	if rec.Config != path {
		return errors.New("执行所有者配置身份不匹配")
	}
	transport, err := executionOwnerTransport(rec)
	if err != nil {
		return err
	}
	defer transport.CloseIdleConnections()
	if err := ownerControl(context.Background(), transport, rec, http.MethodPost); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()
	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(dir, ownerLease))
	if err != nil {
		return fmt.Errorf("执行所有者退出待核对：%w", err)
	}
	return lock.Close()
}
