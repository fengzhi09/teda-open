package localrecall

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Embedder interface {
	Embed(ctx context.Context, input string) ([]float32, error)
	Running() bool
	Start(ctx context.Context, weightPath string) error
	Stop(ctx context.Context) error
	Info() RuntimeInfo
}

type RuntimeConfig struct {
	ServerBinary   string
	RuntimeDir     string
	Threads        int
	ContextSize    int
	ExpectedDim    int
	StartupTimeout time.Duration
	RequestTimeout time.Duration
}

// LlamaRuntime 负责本机按需启停 llama-server，强制 127.0.0.1 回环、随机端口、每进程随机密钥与禁代理/禁重定向。
type LlamaRuntime struct {
	cfg            RuntimeConfig
	mu, reqMu      sync.Mutex
	proc           *serverProc
	weightPath     string
	weightFileID   string
	serverBinaryID string
	startedAt      time.Time
}

type serverProc struct {
	cmd     *exec.Cmd
	doneCh  chan struct{}
	port    int
	apiKey  string
	keyFile string
	client  *http.Client
}

type detachedRuntimeRecord struct {
	PID            int       `json:"pid"`
	Port           int       `json:"port"`
	KeyFile        string    `json:"key_file"`
	WeightPath     string    `json:"weight_path"`
	WeightRealPath string    `json:"weight_real_path,omitempty"`
	WeightFileID   string    `json:"weight_file_id,omitempty"`
	ModelID        string    `json:"model_id"`
	ModelSHA256    string    `json:"model_sha256"`
	ServerBinary   string    `json:"server_binary"`
	ServerRealPath string    `json:"server_real_path,omitempty"`
	ServerBinaryID string    `json:"server_binary_id,omitempty"`
	ProcExe        string    `json:"proc_exe,omitempty"`
	ProcStartTick  string    `json:"proc_start_tick,omitempty"`
	StartedAt      time.Time `json:"started_at"`
}

func NewLlamaRuntime(cfg RuntimeConfig) *LlamaRuntime {
	cfg.ServerBinary = absCleanPath(strOrDefault(cfg.ServerBinary, DefaultServerBinary()))
	cfg.Threads = orDefault(cfg.Threads, DefaultThreads)
	cfg.ContextSize = orDefault(cfg.ContextSize, DefaultContextSize)
	cfg.ExpectedDim = orDefault(cfg.ExpectedDim, DefaultEmbeddingDim)
	cfg.StartupTimeout = orDefault(cfg.StartupTimeout, DefaultStartupTimeout)
	cfg.RequestTimeout = orDefault(cfg.RequestTimeout, DefaultRequestTimeout)
	return &LlamaRuntime{cfg: cfg}
}

func absCleanPath(p string) string {
	p = strings.TrimSpace(p)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func resolveFileIdentity(p string) (abs, realPath, id string) {
	abs = absCleanPath(p)
	realPath = abs
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		realPath = r
	}
	return abs, realPath, fileIdentity(abs)
}

func CheckServerBinary(binPath string) error {
	info, err := os.Stat(strings.TrimSpace(binPath))
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("%w: %s 不可用或不可执行", ErrServerBinaryMissing, binPath)
	}
	return nil
}

func (r *LlamaRuntime) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.liveProcLocked() != nil
}

func (r *LlamaRuntime) Info() RuntimeInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.liveProcLocked()
	if p == nil {
		return RuntimeInfo{}
	}
	return RuntimeInfo{Running: true, PID: p.cmd.Process.Pid, Host: "127.0.0.1", Port: p.port, WeightPath: r.weightPath, StartedAt: r.startedAt}
}

func (r *LlamaRuntime) liveProcLocked() *serverProc {
	if r.proc == nil {
		return nil
	}
	select {
	case <-r.proc.doneCh:
		return nil
	default:
		return r.proc
	}
}

func (r *LlamaRuntime) Start(ctx context.Context, weightPath string) error {
	ctx = bgCtx(ctx)
	wAbs, _, wID := resolveFileIdentity(weightPath)
	bID := fileIdentity(r.cfg.ServerBinary)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.liveProcLocked() != nil && r.weightPath == wAbs && r.weightFileID == wID && r.serverBinaryID == bID {
		return nil
	}
	r.stopLocked(ctx)
	p, err := r.launchAndWait(ctx, wAbs, false)
	if err != nil {
		return err
	}
	r.proc, r.weightPath, r.weightFileID, r.serverBinaryID, r.startedAt = p, wAbs, wID, bID, time.Now().UTC()
	return nil
}

// StartDetached 启动或复用与目标权重实际摘要、身份和真实可执行文件完全一致的分离进程。
func (r *LlamaRuntime) StartDetached(ctx context.Context, weightPath, modelID, modelSHA256, recordPath string) (RuntimeInfo, error) {
	ctx = bgCtx(ctx)
	wAbs, wReal, wID := resolveFileIdentity(weightPath)
	sAbs, sReal, sID := resolveFileIdentity(r.cfg.ServerBinary)
	actualSHA := strings.TrimSpace(modelSHA256)
	if actualSHA == "" {
		_, sum, err := copyAndHashFile(ctx, io.Discard, wAbs, 0)
		if err != nil {
			return RuntimeInfo{}, fmt.Errorf("%w: 计算目标权重摘要失败: %v", ErrWeightCorrupted, err)
		}
		actualSHA = sum
	}
	want := detachedRuntimeRecord{
		WeightPath: wAbs, WeightRealPath: wReal, WeightFileID: wID,
		ModelID: strings.TrimSpace(modelID), ModelSHA256: actualSHA,
		ServerBinary: sAbs, ServerRealPath: sReal, ServerBinaryID: sID,
	}
	if rec, ok := readDetachedRecord(recordPath); ok && detachedMatchesTarget(ctx, rec, want) {
		return rec.runtimeInfo(), nil
	}
	if err := StopDetachedRuntime(ctx, recordPath); err != nil {
		return RuntimeInfo{}, err
	}
	p, err := r.launchAndWait(ctx, wAbs, true)
	if err != nil {
		return RuntimeInfo{}, err
	}
	pid := p.cmd.Process.Pid
	startTick, tickErr := readProcStartTicks(pid)
	procExe, exeErr := readProcExe(pid)
	if tickErr != nil || exeErr != nil || startTick == "" || procExe == "" {
		terminateChild(context.Background(), pid, p.doneCh)
		_ = os.Remove(p.keyFile)
		return RuntimeInfo{}, fmt.Errorf("%w: 无法记录分离进程身份，拒绝留下不可回收进程", ErrRuntimeUnavailable)
	}
	want.PID, want.Port, want.KeyFile = pid, p.port, p.keyFile
	want.ProcExe, want.ProcStartTick, want.StartedAt = procExe, startTick, time.Now().UTC()
	if err := writeJSONAtomic(recordPath, want, 0o600); err != nil {
		terminateChild(context.Background(), pid, p.doneCh)
		_ = os.Remove(p.keyFile)
		return RuntimeInfo{}, err
	}
	return want.runtimeInfo(), nil
}

func (r *LlamaRuntime) Stop(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked(bgCtx(ctx))
	return nil
}

func (r *LlamaRuntime) stopLocked(ctx context.Context) {
	p := r.proc
	r.proc, r.weightPath, r.weightFileID, r.serverBinaryID, r.startedAt = nil, "", "", "", time.Time{}
	if p != nil {
		terminateChild(ctx, p.cmd.Process.Pid, p.doneCh)
		_ = os.Remove(p.keyFile)
	}
}

func (r *LlamaRuntime) Embed(ctx context.Context, input string) ([]float32, error) {
	ctx = bgCtx(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.reqMu.Lock()
	defer r.reqMu.Unlock()

	r.mu.Lock()
	p := r.liveProcLocked()
	r.mu.Unlock()
	if p == nil {
		return nil, fmt.Errorf("%w: 本地推理进程未运行", ErrRuntimeUnavailable)
	}
	return postLocalEmbedding(ctx, p.client, p.port, p.apiKey, input, r.cfg.ExpectedDim, p.doneCh)
}

func (r *LlamaRuntime) launchAndWait(ctx context.Context, weightPath string, detached bool) (*serverProc, error) {
	if err := CheckServerBinary(r.cfg.ServerBinary); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(r.cfg.RuntimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建运行时目录失败: %w", err)
	}
	var lastErr error
	for range 3 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p, err := r.launchOnce(ctx, weightPath, detached)
		if err == nil {
			return p, nil
		}
		lastErr = err
		if isCtxErr(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%w: 本地推理服务就绪失败: %v", ErrRuntimeUnavailable, lastErr)
}

func (r *LlamaRuntime) launchOnce(ctx context.Context, weightPath string, detached bool) (*serverProc, error) {
	port, err := pickLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("分配随机回环端口失败: %w", err)
	}
	apiKey, keyFile, err := createAPIKeyFile(r.cfg.RuntimeDir)
	if err != nil {
		return nil, err
	}
	t, c := strconv.Itoa(r.cfg.Threads), strconv.Itoa(r.cfg.ContextSize)
	args := []string{
		"-m", weightPath, "-a", "local", "--device", "none",
		"--embedding", "--pooling", "last",
		"-t", t, "-tb", t, "-np", "1", "-c", c, "-b", c, "-ub", c, "-ngl", "0",
		"--no-webui", "--offline", "--log-disable",
		"--host", "127.0.0.1", "--port", strconv.Itoa(port), "--api-key-file", keyFile,
	}
	cmd := exec.Command(r.cfg.ServerBinary, args...)
	cmd.Env = cleanChildEnv()
	// 标准输入输出保持 nil 由 os/exec 直连 /dev/null，既不泄露推理内容又避免分离进程写管道触发 SIGPIPE。
	configureChildProc(cmd, detached)
	if err := cmd.Start(); err != nil {
		_ = os.Remove(keyFile)
		return nil, fmt.Errorf("%w: 启动 llama-server 失败: %v", ErrRuntimeUnavailable, err)
	}
	p := &serverProc{
		cmd: cmd, doneCh: make(chan struct{}),
		port: port, apiKey: apiKey, keyFile: keyFile,
		client: newLoopbackHTTPClient(port, r.cfg.RequestTimeout),
	}
	go func() {
		_ = cmd.Wait()
		close(p.doneCh)
	}()

	waitCtx, cancel := context.WithTimeout(ctx, r.cfg.StartupTimeout)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-p.doneCh:
			_ = os.Remove(keyFile)
			return nil, errors.New("llama-server 进程提前退出")
		case <-waitCtx.Done():
			terminateChild(context.Background(), cmd.Process.Pid, p.doneCh)
			_ = os.Remove(keyFile)
			return nil, waitCtx.Err()
		case <-ticker.C:
			if owned, err := verifyPIDListensOnLoopbackPort(cmd.Process.Pid, port); err == nil && owned && checkServerEndpoints(waitCtx, p.client, port, apiKey) {
				return p, nil
			}
		}
	}
}

func doLocalHTTP(ctx context.Context, client *http.Client, method, url, apiKey string, body []byte, maxRead int64) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: 本地向量请求失败: %v", ErrRuntimeUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("%w: 本地向量服务返回异常状态码 %d", ErrRuntimeUnavailable, resp.StatusCode)
	}
	if maxRead <= 0 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRead))
	if err != nil {
		return nil, fmt.Errorf("%w: 读取本地向量响应失败: %v", ErrRuntimeUnavailable, err)
	}
	return raw, nil
}

func checkServerEndpoints(ctx context.Context, client *http.Client, port int, apiKey string) bool {
	for _, ep := range []string{"/health", "/v1/models"} {
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := doLocalHTTP(reqCtx, client, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, ep), apiKey, nil, 0)
		cancel()
		if err != nil {
			return false
		}
	}
	return true
}

func postLocalEmbedding(ctx context.Context, client *http.Client, port int, apiKey, input string, expectedDim int, doneCh <-chan struct{}) ([]float32, error) {
	if doneCh != nil {
		select {
		case <-doneCh:
			return nil, fmt.Errorf("%w: 本地推理进程已退出", ErrRuntimeUnavailable)
		default:
		}
	}
	body, err := json.Marshal(struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}{Model: "local", Input: input})
	if err != nil {
		return nil, err
	}
	raw, err := doLocalHTTP(ctx, client, http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/embeddings", port), apiKey, body, 2*1024*1024)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: 解析本地向量响应失败: %v", ErrRuntimeUnavailable, err)
	}
	if len(parsed.Data) == 0 || len(parsed.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("%w: 本地向量响应缺少 embedding 数据", ErrRuntimeUnavailable)
	}
	emb := parsed.Data[0].Embedding
	if expectedDim > 0 && len(emb) != expectedDim {
		return nil, fmt.Errorf("%w: 本地向量维度不匹配（期望 %d，实际 %d）", ErrRuntimeUnavailable, expectedDim, len(emb))
	}
	return NormalizeL2(emb)
}

// newLoopbackHTTPClient 构造禁止代理、禁止重定向且只允许拨号指定 127.0.0.1:<port> 的客户端。
func newLoopbackHTTPClient(port int, reqTimeout time.Duration) *http.Client {
	allowedAddr := fmt.Sprintf("127.0.0.1:%d", port)
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return &http.Client{
		Timeout: reqTimeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				if addr != allowedAddr {
					return nil, fmt.Errorf("%w: 拒绝连接非预期地址 %s", ErrOfflineOnly, addr)
				}
				return dialer.DialContext(ctx, "tcp4", allowedAddr)
			},
			MaxIdleConns:          2,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: reqTimeout,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func cleanChildEnv() []string {
	env := []string{
		"CUDA_VISIBLE_DEVICES=",
		"NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost",
		"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=",
		"http_proxy=", "https_proxy=", "all_proxy=",
	}
	for _, k := range []string{"PATH", "HOME", "LD_LIBRARY_PATH"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func pickLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port <= 0 {
		return 0, errors.New("获取回环端口失败")
	}
	return addr.Port, nil
}

func createAPIKeyFile(dir string) (string, string, error) {
	var keyRaw, nameRaw [32]byte
	if _, err := rand.Read(keyRaw[:]); err != nil {
		return "", "", fmt.Errorf("生成随机密钥失败: %w", err)
	}
	_, _ = rand.Read(nameRaw[:])
	key := hex.EncodeToString(keyRaw[:])
	name := filepath.Join(dir, "api-"+hex.EncodeToString(nameRaw[:8])+".key")
	if err := writeFileAtomic(name, 0o600, func(w io.Writer) error {
		_, err := w.Write([]byte(key + "\n"))
		return err
	}); err != nil {
		return "", "", fmt.Errorf("创建密钥文件失败: %w", err)
	}
	return key, name, nil
}

func terminateChild(ctx context.Context, pid int, doneCh <-chan struct{}) {
	_ = signalProcessGroup(pid, syscall.SIGTERM)
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-doneCh:
		return
	case <-timer.C:
	case <-ctx.Done():
	}
	_ = signalProcessGroup(pid, syscall.SIGKILL)
	<-doneCh
}

// 核验已发出停止信号的原实例时，不以监听、可执行文件或命令行消失代替退出。
func detachedInstanceAlive(rec detachedRuntimeRecord) bool {
	_, ticks, err := readProcIdentity(rec.PID)
	if err == nil {
		return ticks == rec.ProcStartTick
	}
	// 即使无法读到身份，不能把仍可探测的活进程当作已退出。
	return processAlive(rec.PID)
}

func waitDetachedExit(rec detachedRuntimeRecord, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for detachedInstanceAlive(rec) {
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		time.Sleep(min(50*time.Millisecond, left))
	}
	return true
}

// InspectDetachedRuntime 核验 recordPath 记录的分离进程是否仍是当初拉起的存活实例。
func InspectDetachedRuntime(recordPath string) (RuntimeInfo, bool) {
	rec, ok := readDetachedRecord(recordPath)
	if !ok || !detachedMatchesLive(rec) {
		return RuntimeInfo{}, false
	}
	return rec.runtimeInfo(), true
}

func (rec detachedRuntimeRecord) runtimeInfo() RuntimeInfo {
	return RuntimeInfo{
		Running: true, Detached: true, PID: rec.PID, Host: "127.0.0.1", Port: rec.Port,
		WeightPath: rec.WeightPath, StartedAt: rec.StartedAt,
	}
}

// StopDetachedRuntime 停止记录对应的自有分离进程；仅在进程组、启动时钟、可执行文件与启动参数全部核验吻合时发信号，
// 即使服务已停止监听端口也能回收；若进程仍存活则保留记录文件防止孤儿泄漏。
func StopDetachedRuntime(_ context.Context, recordPath string) error {
	rec, ok := readDetachedRecord(recordPath)
	if !ok {
		_ = os.Remove(recordPath)
		return nil
	}
	if detachedMatchesOwnedProcess(rec) {
		_ = signalProcessGroup(rec.PID, syscall.SIGTERM)
		if !waitDetachedExit(rec, 3*time.Second) && detachedMatchesOwnedProcess(rec) {
			_ = signalProcessGroup(rec.PID, syscall.SIGKILL)
			waitDetachedExit(rec, time.Second)
		}
	}
	if rec.hasProcessIdentity() && detachedInstanceAlive(rec) {
		return fmt.Errorf("%w: 分离进程 %d 未能确认退出，保留运行记录以便重试回收", ErrRuntimeUnavailable, rec.PID)
	}
	if rec.KeyFile != "" && isWithinDir(filepath.Dir(recordPath), rec.KeyFile) {
		_ = os.Remove(rec.KeyFile)
	}
	_ = os.Remove(recordPath)
	return nil
}

func isWithinDir(dir, target string) bool {
	rel, err := filepath.Rel(absCleanPath(dir), absCleanPath(target))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func readDetachedRecord(recordPath string) (detachedRuntimeRecord, bool) {
	raw, err := os.ReadFile(recordPath)
	if err != nil {
		return detachedRuntimeRecord{}, false
	}
	var rec detachedRuntimeRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.PID <= 0 || rec.Port <= 0 || rec.ServerBinary == "" {
		return detachedRuntimeRecord{}, false
	}
	return rec, true
}

func (rec detachedRuntimeRecord) hasProcessIdentity() bool {
	return rec.PID > 0 && rec.Port > 0 && rec.ProcStartTick != "" && rec.ServerBinary != "" &&
		rec.ProcExe != "" && rec.WeightPath != "" && rec.KeyFile != ""
}

// detachedMatchesOwnedProcess 仅核验 PID 仍是当初由本运行时拉起的自有进程组，不依赖其当前是否仍在监听端口。
func detachedMatchesOwnedProcess(rec detachedRuntimeRecord) bool {
	if !rec.hasProcessIdentity() {
		return false
	}
	pgrp, curTick, err := readProcIdentity(rec.PID)
	if err != nil || pgrp != rec.PID || curTick != rec.ProcStartTick {
		return false
	}
	if curExe, err := readProcExe(rec.PID); err != nil || (curExe != rec.ProcExe && curExe != rec.ProcExe+" (deleted)") {
		return false
	}
	args, err := readProcCmdline(rec.PID)
	if err != nil || !cmdlineHeadMatches(args, rec.ServerBinary) ||
		!hasFlagPair(args, "-m", rec.WeightPath) ||
		!hasFlagPair(args, "--host", "127.0.0.1") ||
		!hasFlagPair(args, "--port", strconv.Itoa(rec.Port)) ||
		!hasFlagPair(args, "--api-key-file", rec.KeyFile) ||
		!slices.Contains(args, "--embedding") ||
		!slices.Contains(args, "--offline") ||
		!slices.Contains(args, "--no-webui") {
		return false
	}
	return true
}

// detachedMatchesLive 核验 PID 既是本运行时拉起的自有服务进程，也仍在监听记录的回环端口。
func detachedMatchesLive(rec detachedRuntimeRecord) bool {
	if !detachedMatchesOwnedProcess(rec) {
		return false
	}
	owned, err := verifyPIDListensOnLoopbackPort(rec.PID, rec.Port)
	return err == nil && owned
}

// detachedMatchesTarget 在复用分离进程前，比对同一份目标权重文件与实际摘要、模型身份、真实可执行文件、启动时钟、端口及健康接口。
func detachedMatchesTarget(ctx context.Context, rec, want detachedRuntimeRecord) bool {
	if !detachedMatchesLive(rec) {
		return false
	}
	if curExe, err := readProcExe(rec.PID); err != nil || curExe != rec.ProcExe {
		return false
	}
	if rec.WeightPath != want.WeightPath || rec.WeightRealPath == "" || rec.WeightRealPath != want.WeightRealPath ||
		rec.WeightFileID == "" || rec.WeightFileID != want.WeightFileID ||
		rec.ModelID == "" || rec.ModelID != want.ModelID ||
		rec.ModelSHA256 == "" || !strings.EqualFold(rec.ModelSHA256, want.ModelSHA256) ||
		rec.ServerBinary != want.ServerBinary || rec.ServerRealPath == "" || rec.ServerRealPath != want.ServerRealPath ||
		rec.ServerBinaryID == "" || rec.ServerBinaryID != want.ServerBinaryID || rec.KeyFile == "" {
		return false
	}
	keyRaw, err := os.ReadFile(rec.KeyFile)
	if err != nil {
		return false
	}
	apiKey := strings.TrimSpace(string(keyRaw))
	return apiKey != "" && checkServerEndpoints(ctx, newLoopbackHTTPClient(rec.Port, 2*time.Second), rec.Port, apiKey)
}

func cmdlineHeadMatches(args []string, expected string) bool {
	head := args
	if idx := slices.Index(args, "-m"); idx >= 0 {
		head = args[:idx]
	}
	return slices.Contains(head, expected)
}

func hasFlagPair(args []string, flag, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == val {
			return true
		}
	}
	return false
}
