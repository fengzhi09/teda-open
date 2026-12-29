package localrecall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"teda/internal/recall"
)

type fakeEmbedder struct {
	mu      sync.Mutex
	running bool
	starts  int
	stops   int
	inputs  []string
	dim     int
	fn      func(input string) []float32
}

func newFakeEmbedder(dim int, fn func(string) []float32) *fakeEmbedder {
	return &fakeEmbedder{dim: dim, fn: fn}
}

func (f *fakeEmbedder) Start(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = true
	f.starts++
	return nil
}

func (f *fakeEmbedder) Stop(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running {
		f.stops++
	}
	f.running = false
	return nil
}

func (f *fakeEmbedder) Running() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *fakeEmbedder) Info() RuntimeInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.running {
		return RuntimeInfo{}
	}
	return RuntimeInfo{Running: true, Host: "127.0.0.1", Port: 19999}
}

func (f *fakeEmbedder) Embed(ctx context.Context, input string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.inputs = append(f.inputs, input)
	fn := f.fn
	dim := f.dim
	f.mu.Unlock()
	if fn != nil {
		return NormalizeL2(fn(input))
	}
	v := make([]float32, dim)
	v[0] = 1
	return v, nil
}

func (f *fakeEmbedder) recordedInputs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.inputs))
	copy(out, f.inputs)
	return out
}

func (f *fakeEmbedder) resetInputs() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inputs = nil
}

func writeSyntheticWeight(t *testing.T, content string) (string, ModelSpec) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "synthetic-q8.gguf")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	spec := ModelSpec{
		Name:      "Synthetic-Q8",
		Revision:  "rev-001",
		Filename:  "synthetic-q8.gguf",
		SHA256:    hex.EncodeToString(sum[:]),
		SizeBytes: int64(len(content)),
		Dim:       4,
	}
	return p, spec
}

func makeSnapshot(subject, store, authRev, catRev string, entries []recall.Entry, allowedIDs []string) recall.Snapshot {
	return recall.Snapshot{
		ID: "snap-1",
		Revision: recall.SnapshotRevision{
			CatalogRevision:  catRev,
			AuthRevision:     authRev,
			TaxonomyRevision: "tax-v1",
		},
		Grant: recall.Grant{
			SubjectID:            subject,
			AllowedPurposes:      []string{"recall"},
			Scope:                map[string]string{"store": store},
			AllowedEntryIDs:      allowedIDs,
			TrustSnapshotEntries: len(allowedIDs) == 0,
		},
		Entries: entries,
	}
}

func TestInstallVerifyAndLifecycle(t *testing.T) {
	srcPath, spec := writeSyntheticWeight(t, "synthetic-gguf-payload-v1")
	dataDir := t.TempDir()
	fake := newFakeEmbedder(spec.Dim, nil)
	mgr, err := Open(Config{DataDir: dataDir, Spec: &spec, Embedder: fake})
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer mgr.Close()

	// 1. 未安装状态
	st, err := mgr.Status(context.Background(), false)
	if err != nil {
		t.Fatalf("Status 失败: %v", err)
	}
	if st.Installed || st.Ready {
		t.Fatalf("未安装时状态错误: %+v", st)
	}

	// 2. 拒绝远程 URL（离线安装禁联网）
	for _, remote := range []string{"https://example.com/m.gguf", "http://127.0.0.1/m.gguf", "hf://Qwen/model.gguf"} {
		if _, err := mgr.Install(context.Background(), remote, InstallOptions{}); !errors.Is(err, ErrOfflineOnly) {
			t.Fatalf("远程路径 %s 应返回 ErrOfflineOnly，实际: %v", remote, err)
		}
	}

	// 3. 拒绝错误长度和错误摘要
	wrongLen := filepath.Join(t.TempDir(), "bad-len.gguf")
	_ = os.WriteFile(wrongLen, []byte("short"), 0o600)
	if _, err := mgr.Install(context.Background(), wrongLen, InstallOptions{}); !errors.Is(err, ErrWeightCorrupted) {
		t.Fatalf("长度不匹配应返回 ErrWeightCorrupted，实际: %v", err)
	}
	wrongHash := filepath.Join(t.TempDir(), "bad-hash.gguf")
	_ = os.WriteFile(wrongHash, []byte("synthetic-gguf-payload-XX"), 0o600)
	if _, err := mgr.Install(context.Background(), wrongHash, InstallOptions{}); !errors.Is(err, ErrWeightCorrupted) {
		t.Fatalf("摘要不匹配应返回 ErrWeightCorrupted，实际: %v", err)
	}

	// 4. 正常复制模式离线安装
	st, err = mgr.Install(context.Background(), srcPath, InstallOptions{})
	if err != nil {
		t.Fatalf("Install 失败: %v", err)
	}
	if !st.Installed || !st.Enabled || !st.Verified || !st.Ready || st.ReferenceOnly {
		t.Fatalf("安装后状态不符合预期: %+v", st)
	}
	if st.WeightPath == srcPath {
		t.Fatalf("复制模式不应直接指向源路径: %s", st.WeightPath)
	}
	vst, err := mgr.Verify(context.Background())
	if err != nil || !vst.Verified || vst.ActualSHA256 != spec.SHA256 {
		t.Fatalf("Verify 失败: %+v err=%v", vst, err)
	}

	// 5. 启停与关闭状态
	st, err = mgr.Start(context.Background())
	if err != nil || !st.Running {
		t.Fatalf("Start 失败: %+v err=%v", st, err)
	}
	st, err = mgr.Disable(context.Background())
	if err != nil || st.Enabled || st.Running || st.Ready {
		t.Fatalf("Disable 后应停止并关闭: %+v err=%v", st, err)
	}
	st, err = mgr.Enable(context.Background())
	if err != nil || !st.Enabled || !st.Ready {
		t.Fatalf("Enable 失败: %+v err=%v", st, err)
	}

	// 6. 磁盘权重损坏检测（同长度篡改 1 字节）
	_ = os.Chmod(st.WeightPath, 0o600)
	_ = os.WriteFile(st.WeightPath, []byte("synthetic-gguf-payload-v2"), 0o600)
	if _, err := mgr.Start(context.Background()); !errors.Is(err, ErrWeightCorrupted) {
		t.Fatalf("权重损坏后 Start 应返回 ErrWeightCorrupted，实际: %v", err)
	}
	vst, err = mgr.Verify(context.Background())
	if err != nil || vst.Verified {
		t.Fatalf("损坏权重 Verify 应报告 Verified=false: %+v err=%v", vst, err)
	}

	// 7. 只读引用模式不修改源文件
	origInfo, _ := os.Stat(srcPath)
	st, err = mgr.Install(context.Background(), srcPath, InstallOptions{ReferenceOnly: true})
	if err != nil || !st.ReferenceOnly || st.WeightPath != srcPath {
		t.Fatalf("ReferenceOnly 安装失败: %+v err=%v", st, err)
	}
	afterInfo, _ := os.Stat(srcPath)
	if origInfo.Size() != afterInfo.Size() || !origInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("只读引用安装不得修改原始权重文件")
	}
}

func TestIdleTimeoutAndConcurrentSearch(t *testing.T) {
	srcPath, spec := writeSyntheticWeight(t, "synthetic-gguf-payload-v1")
	fake := newFakeEmbedder(spec.Dim, func(in string) []float32 {
		if strings.Contains(in, "alpha") {
			return []float32{1, 0, 0, 0}
		}
		return []float32{0, 1, 0, 0}
	})
	mgr, err := Open(Config{
		DataDir:     t.TempDir(),
		Spec:        &spec,
		Embedder:    fake,
		MinScore:    0.5,
		IdleTimeout: 80 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer mgr.Close()
	if _, err := mgr.Install(context.Background(), srcPath, InstallOptions{ReferenceOnly: true}); err != nil {
		t.Fatalf("Install 失败: %v", err)
	}

	snap := makeSnapshot("u1", "s1", "a1", "c1", []recall.Entry{
		{ID: "e1", Kind: "tool", Revision: "r1", Title: "alpha", Text: "alpha task"},
		{ID: "e2", Kind: "tool", Revision: "r1", Title: "beta", Text: "beta task"},
	}, nil)

	// 并发搜索无竞态
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, serr := mgr.Search(context.Background(), snap, "alpha", "", 2)
			if serr != nil {
				errs <- serr
				return
			}
			if len(res.Hits) != 1 || res.Hits[0].EntryID != "e1" {
				errs <- errors.New("并发搜索命中结果异常")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("并发 Search 出错: %v", e)
	}

	// 等待空闲超时自动回收
	deadline := time.Now().Add(1 * time.Second)
	for fake.Running() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if fake.Running() {
		t.Fatal("超过 IdleTimeout 后本地推理进程应自动回收")
	}

	// 回收后再次查询应按需重新拉起
	res, err := mgr.Search(context.Background(), snap, "alpha", "", 2)
	if err != nil || len(res.Hits) != 1 || !fake.Running() {
		t.Fatalf("自动回收后按需重启失败: res=%+v err=%v running=%v", res, err, fake.Running())
	}
}

const fakeLlamaServerSrc = `package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
)

func main() {
	var port, keyFile string
	args := os.Args[1:]
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--port":
			port = args[i+1]
		case "--api-key-file":
			keyFile = args[i+1]
		}
	}
	var key string
	if keyFile != "" {
		if raw, err := os.ReadFile(keyFile); err == nil {
			key = strings.TrimSpace(string(raw))
		}
	}
	mux := http.NewServeMux()
	authOK := func(w http.ResponseWriter, r *http.Request) bool {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		_, _ = w.Write([]byte("{\"status\":\"ok\"}"))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		_, _ = w.Write([]byte("{\"data\":[{\"id\":\"local\"}]}"))
	})
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": []float32{1, 0, 0, 0}}},
		})
	})
	_ = http.ListenAndServe("127.0.0.1:"+port, mux)
}
`

func buildFakeLlamaELF(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "main.go")
	binPath := filepath.Join(dir, name)
	if err := os.WriteFile(srcPath, []byte(fakeLlamaServerSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", binPath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译合成假服务失败: %v\n%s", err, out)
	}
	return binPath
}

func TestWaitDetachedExitChecksOriginalProcessIndependentlyOfOwnership(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("仅在 Linux 核验启动时钟与待回收状态")
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	ticks, err := readProcStartTicks(pid)
	if err != nil {
		t.Fatal(err)
	}
	// 没有可供发信号的完整权限证据，仍能核验此实例存活。
	rec := detachedRuntimeRecord{PID: pid, ProcStartTick: ticks}
	if detachedMatchesOwnedProcess(rec) || waitDetachedExit(rec, 10*time.Millisecond) {
		t.Fatal("无法核验命令身份不能视作退出")
	}
	other := rec
	other.ProcStartTick += "0"
	if !waitDetachedExit(other, 10*time.Millisecond) {
		t.Fatal("同 PID 有不同的启动时钟，原实例不应视作存活")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if !waitDetachedExit(rec, 2*time.Second) {
		t.Fatal("原实例已退出，父进程尚未 Wait 不应阻塞停止判断")
	}
}

func TestStopDetachedNeverKillsUnrelatedProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("仅在 Linux 上验证进程身份防误杀")
	}
	// 启动一个无关后台进程并伪造 runtime.json 指向其 PID，验证 Inspect 与 Stop 绝不误杀。
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动无关子进程失败: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	unrelatedPID := cmd.Process.Pid
	ticks, _ := readProcStartTicks(unrelatedPID)

	recPath := filepath.Join(t.TempDir(), "runtime.json")
	rec := detachedRuntimeRecord{
		PID:           unrelatedPID,
		Port:          19991,
		WeightPath:    "/tmp/fake.gguf",
		ServerBinary:  "/tmp/fake-embed-server",
		ProcExe:       "/tmp/fake-embed-server",
		ProcStartTick: ticks,
	}
	if err := writeJSONAtomic(recPath, rec, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := InspectDetachedRuntime(recPath); ok {
		t.Fatal("无关进程不应被 InspectDetachedRuntime 误判为存活服务")
	}
	if err := StopDetachedRuntime(context.Background(), recPath); err != nil {
		t.Fatalf("StopDetachedRuntime 清理陈旧记录失败: %v", err)
	}
	if !processAlive(unrelatedPID) {
		t.Fatal("StopDetachedRuntime 误杀了无关进程")
	}
}

func TestStatusDoesNotReportVerifiedWithoutHashCheck(t *testing.T) {
	srcPath, spec := writeSyntheticWeight(t, "synthetic-gguf-payload-v1")
	mgr, err := Open(Config{DataDir: t.TempDir(), Spec: &spec, Embedder: newFakeEmbedder(spec.Dim, nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	st, err := mgr.Install(context.Background(), srcPath, InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Verified || st.ActualSHA256 != spec.SHA256 {
		t.Fatalf("Install 刚完成摘要校验应报 Verified=true: %+v", st)
	}
	// 默认 Status(false) 未复核摘要，不得报 Verified=true。
	plain, err := mgr.Status(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Verified || plain.ActualSHA256 != "" || !plain.Ready {
		t.Fatalf("未复核摘要时应报 Verified=false 且 ActualSHA256 为空: %+v", plain)
	}

	// 等长篡改后，Status(false) 仍不可报 Verified=true，Verify 必须检出不匹配。
	_ = os.Chmod(st.WeightPath, 0o600)
	if err := os.WriteFile(st.WeightPath, []byte("synthetic-gguf-payload-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	tampered, err := mgr.Status(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if tampered.Verified {
		t.Fatalf("等长篡改后未复核的 Status 不得报 Verified=true: %+v", tampered)
	}
	strict, err := mgr.Verify(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strict.Verified || strict.Ready {
		t.Fatalf("等长篡改后 Verify 必须报 Verified=false 且 Ready=false: %+v", strict)
	}
}

func TestIdleTimerGenerationAndRealRuntimeConcurrency(t *testing.T) {
	// 1. 显式验证旧代数 idle timer 回调绝不会杀掉新启动的进程。
	srcPath, spec := writeSyntheticWeight(t, "synthetic-gguf-payload-v1")
	fake := newFakeEmbedder(spec.Dim, nil)
	mgr, err := Open(Config{DataDir: t.TempDir(), Spec: &spec, Embedder: fake, IdleTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err := mgr.Install(context.Background(), srcPath, InstallOptions{ReferenceOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	mgr.mu.Lock()
	staleGen := mgr.idleGen - 1
	mgr.mu.Unlock()
	mgr.reapIdle(staleGen)
	if !fake.Running() {
		t.Fatal("旧代数空闲定时器回调误杀了当前已启动进程")
	}

	// 2. 真实运行时路径 + 极短 IdleTimeout=2ms 下并发检索不得在检索途中被误杀。
	if runtime.GOOS != "linux" {
		return
	}
	serverBin := buildFakeLlamaELF(t, "embed-idle-race")
	mgrRT, err := Open(Config{
		DataDir:      t.TempDir(),
		ServerBinary: serverBin,
		Spec:         &spec,
		MinScore:     0.1,
		IdleTimeout:  2 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgrRT.Close()
	if _, err := mgrRT.Install(context.Background(), srcPath, InstallOptions{ReferenceOnly: true}); err != nil {
		t.Fatal(err)
	}
	snap := makeSnapshot("u1", "s1", "a1", "c1", []recall.Entry{
		{ID: "e1", Kind: "tool", Revision: "r1", Title: "t1", Text: "alpha body"},
	}, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 8 {
				if _, serr := mgrRT.Search(context.Background(), snap, "alpha", "", 3); serr != nil {
					errs <- serr
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for serr := range errs {
		t.Fatalf("IdleTimeout=2ms 并发检索因空闲回收竞态失败: %v", serr)
	}
}

func TestSearchEnforcesScopeBeforeEncodeAndBeforeReturn(t *testing.T) {
	srcPath, spec := writeSyntheticWeight(t, "synthetic-gguf-payload-v1")
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	expiring := time.Now().Add(time.Hour)

	var (
		fake *fakeEmbedder
		snap recall.Snapshot
	)
	fake = newFakeEmbedder(spec.Dim, func(input string) []float32 {
		// 模拟编码期间条目有效期失效，验证返回前复核会拦截该条目。
		if strings.Contains(input, "临期条目") {
			expiring = time.Now().Add(-time.Second)
		}
		return []float32{1, 0, 0, 0}
	})
	mgr, err := Open(Config{DataDir: t.TempDir(), Spec: &spec, Embedder: fake, MinScore: 0.1})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err := mgr.Install(context.Background(), srcPath, InstallOptions{ReferenceOnly: true}); err != nil {
		t.Fatal(err)
	}

	snap = recall.Snapshot{
		ID:       "snap-scope",
		Revision: recall.SnapshotRevision{CatalogRevision: "c1", AuthRevision: "a1", TaxonomyRevision: "t1"},
		Grant: recall.Grant{
			SubjectID:            "user-1",
			AllowedPurposes:      []string{"recall"},
			Scope:                map[string]string{"store": "s1"},
			TrustSnapshotEntries: true,
		},
		Entries: []recall.Entry{
			{ID: "ok-entry", Kind: "tool", Revision: "r1", Title: "合法", Text: "合法内容"},
			{ID: "expiring-during-encode", Kind: "tool", Revision: "r1", Title: "临期", Text: "临期条目", ValidUntil: &expiring},
			{ID: "bad-scope", Kind: "tool", Revision: "r1", Title: "跨店", Text: "跨店敏感内容", Scope: map[string]string{"store": "s2"}},
			{ID: "bad-purpose", Kind: "tool", Revision: "r1", Title: "跨用途", Text: "跨用途内容", AllowedPurposes: []string{"audit"}},
			{ID: "bad-subject", Kind: "tool", Revision: "r1", Title: "跨主体", Text: "跨主体内容", AllowedSubjects: []string{"user-2"}},
			{ID: "inactive", Kind: "tool", Revision: "r1", Title: "停用", Text: "停用内容", Status: "disabled"},
			{ID: "expired", Kind: "tool", Revision: "r1", Title: "过期", Text: "过期内容", ValidUntil: &past},
			{ID: "not-yet-valid", Kind: "tool", Revision: "r1", Title: "未生效", Text: "未生效内容", ValidFrom: &future},
		},
	}
	resp, err := mgr.Search(context.Background(), snap, "查询", "", 10)
	if err != nil {
		t.Fatalf("Search 失败: %v", err)
	}
	// 编码前只应编码 ok-entry + expiring-during-encode + 1 次 query = 3 次，越界条目绝不进入编码与缓存。
	if got := len(fake.recordedInputs()); got != 3 {
		t.Fatalf("越界条目不应进入编码，期望 3 次 Embed，实际 %d: %v", got, fake.recordedInputs())
	}
	// 返回前复查应过滤掉编码期间刚过期的 expiring-during-encode，仅返回 ok-entry。
	if len(resp.Hits) != 1 || resp.Hits[0].EntryID != "ok-entry" {
		t.Fatalf("期望仅返回 ok-entry，实际: %+v", resp.Hits)
	}
}

func buildDegradedFakeServer(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	srcPath := filepath.Join(binDir, "main.go")
	binPath := filepath.Join(binDir, "degraded-llama-server")
	const src = `package main

import (
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

func main() {
	var port, keyFile string
	for i := 1; i+1 < len(os.Args); i++ {
		if os.Args[i] == "--port" {
			port = os.Args[i+1]
		} else if os.Args[i] == "--api-key-file" {
			keyFile = os.Args[i+1]
		}
	}
	var key string
	if raw, err := os.ReadFile(keyFile); err == nil {
		key = strings.TrimSpace(string(raw))
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(2)
	}
	var closeOnce sync.Once
	mux := http.NewServeMux()
	h := func(body string, dropAfter bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(body))
			if dropAfter {
				closeOnce.Do(func() {
					go func() {
						time.Sleep(150 * time.Millisecond)
						_ = ln.Close()
					}()
				})
			}
		}
	}
	mux.HandleFunc("/health", h("{\"status\":\"ok\"}", false))
	mux.HandleFunc("/v1/models", h("{\"data\":[]}", true))
	_ = (&http.Server{Handler: mux}).Serve(ln)
	select {}
}
`
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", binPath, srcPath).CombinedOutput(); err != nil {
		t.Fatalf("编译降级合成服务失败: %v\n%s", err, out)
	}
	return binPath
}

func TestDetachedDegradedProcessReclaimedOnStopAndRestart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("仅在 Linux 上验证分离进程降级回收与重启去重")
	}
	bin := buildDegradedFakeServer(t)
	weight, spec := writeSyntheticWeight(t, "degraded-weight-payload")
	rtDir := filepath.Join(t.TempDir(), "runtime")
	recPath := filepath.Join(rtDir, "runtime.json")
	rt := NewLlamaRuntime(RuntimeConfig{
		ServerBinary:   bin,
		RuntimeDir:     rtDir,
		ExpectedDim:    spec.Dim,
		StartupTimeout: 10 * time.Second,
		RequestTimeout: 3 * time.Second,
	})
	defer func() { _ = StopDetachedRuntime(context.Background(), recPath) }()

	waitListenerDrop := func(pid int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := InspectDetachedRuntime(recPath); !ok {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("等待进程 %d 关闭监听超时", pid)
	}

	// 1) 停止已不再监听的自有进程：必须回收且清理记录与密钥，不留孤儿。
	info1, err := rt.StartDetached(context.Background(), weight, "degraded@v1", spec.SHA256, recPath)
	if err != nil {
		t.Fatalf("首次 StartDetached 失败: %v", err)
	}
	rec1, ok := readDetachedRecord(recPath)
	if !ok {
		t.Fatal("缺少运行记录")
	}
	waitListenerDrop(info1.PID)
	if !processAlive(info1.PID) {
		t.Fatalf("降级进程 %d 应仍存活", info1.PID)
	}
	unverified := rec1
	unverified.ProcExe += "-mismatch"
	if err := writeJSONAtomic(recPath, unverified, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StopDetachedRuntime(context.Background(), recPath); !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("原实例仍存活但完整身份不符，不应发送信号或宣告停止: %v", err)
	}
	_, recorded := readDetachedRecord(recPath)
	if !recorded || !processAlive(info1.PID) {
		t.Fatal("无法核权时须保留原进程和运行记录")
	}
	if err := writeJSONAtomic(recPath, rec1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StopDetachedRuntime(context.Background(), recPath); err != nil {
		t.Fatalf("StopDetachedRuntime 回收降级进程失败: %v", err)
	}
	if processAlive(info1.PID) {
		t.Fatalf("降级自有进程 %d 未被回收", info1.PID)
	}
	if _, err := os.Stat(recPath); !os.IsNotExist(err) {
		t.Fatalf("运行记录未清理: %v", err)
	}
	if _, err := os.Stat(rec1.KeyFile); !os.IsNotExist(err) {
		t.Fatalf("密钥文件未清理: %v", err)
	}

	// 2) 降级后直接重启：必须先回收旧进程，不得留下重复进程。
	info2, err := rt.StartDetached(context.Background(), weight, "degraded@v1", spec.SHA256, recPath)
	if err != nil {
		t.Fatalf("第二次 StartDetached 失败: %v", err)
	}
	waitListenerDrop(info2.PID)
	info3, err := rt.StartDetached(context.Background(), weight, "degraded@v1", spec.SHA256, recPath)
	if err != nil {
		t.Fatalf("降级后重启 StartDetached 失败: %v", err)
	}
	if processAlive(info2.PID) {
		t.Fatalf("重启后旧降级进程 %d 仍存活，存在重复进程", info2.PID)
	}
	if info3.PID <= 0 || info3.PID == info2.PID {
		t.Fatalf("重启后应为新进程，old=%d new=%d", info2.PID, info3.PID)
	}
}
