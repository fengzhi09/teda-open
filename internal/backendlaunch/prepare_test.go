//go:build !windows

package backendlaunch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/l2config"
	"teda/internal/uiprotocol"
)

func prepareAssertions() []AcceptanceAssertion {
	return []AcceptanceAssertion{
		{Kind: AssertFileContains, Path: "README.md", Text: "# 示例"},
		{Kind: AssertFileNotContains, Path: "README.md", Text: "TODO"},
		{Kind: AssertJSONEquals, Path: "package.json", JSONPath: []string{"name"}, Value: json.RawMessage(`"demo"`)},
		{Kind: AssertFileRefs, Path: "package.json", JSONPath: []string{"files"}, Value: nil},
	}
}

// writeSyntheticMcodeConfig 在当前测试隔离 HOME 下写入最小真实合成 mcode 宿主配置，不触碰真实用户配置。
func writeSyntheticMcodeConfig(t *testing.T, provider, model, baseURL string, reasoning bool) {
	t.Helper()
	home := os.Getenv("HOME")
	if home == "" {
		t.Fatal("HOME 未隔离")
	}
	dir := filepath.Join(home, ".minimax")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`defaultModel: custom_provider:%s/%s
custom_provider:
  %s:
    api: openai-compatible
    options:
      baseURL: %s
      apiKey: synthetic-test-key-not-real
    models:
      %s:
        reasoning: %t
`, provider, model, provider, baseURL, model, reasoning)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func prepareFixtureProject(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"README.md":    "# 示例\n",
		"package.json": `{"name":"demo","files":["README.md","src/a.js"]}`,
		"src/a.js":     "module.exports = 1;\n",
	}
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// prepareServe 用测试进程内的握手服务替代固定凭据的 fixture 服务：Init 生成的凭据是随机的，
// 这里按私有连接文件中登记的凭据核对，仍不接触真实后台。
func prepareServe(t *testing.T, f *managedFixture) {
	t.Helper()
	prepareServeWithConfigRev(t, f, nil)
}

func prepareServeWithConfigRev(t *testing.T, f *managedFixture, configRevFn func() string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv(fakeAddr, listener.Addr().String())
	f.inst.Store(managedTestInst)
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/api/func_routes", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				FuncName string `json:"func_name"`
				FuncAuth string `json:"func_auth"`
				FuncArgs struct {
					RequestID string `json:"request_id"`
				} `json:"func_args"`
			}
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			w.Header().Set("Content-Type", "application/json")
			instance, _ := f.inst.Load().(string)
			conn, _ := l2config.ReadConnection(f.paths.ConnectionPath)
			if json.Unmarshal(body, &req) != nil || conn.Token == "" || req.FuncAuth != conn.Token {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, "{\"api_version\":\"1\",\"request_id\":\"\",\"instance_id\":%q,\"error\":{\"code\":\"Unauthenticated\",\"message\":\"\",\"retryable\":false}}", instance)
				return
			}
			if req.FuncName != uiprotocol.FuncCapabilitiesGet {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			workspace := ""
			if id := f.paths.WorkspaceID; id != "" {
				revField := ""
				if configRevFn != nil {
					if rev := strings.TrimSpace(configRevFn()); rev != "" {
						revField = fmt.Sprintf(",\"config_revision\":%q", rev)
					}
				}
				workspace = fmt.Sprintf(",\"workspace\":{\"workspace_id\":%q,\"label\":\"workspace\",\"status\":\"explicit\",\"project_count\":1%s}", id, revField)
			}
			fmt.Fprintf(w, "{\"api_version\":\"1\",\"request_id\":%q,\"instance_id\":%q%s}", req.FuncArgs.RequestID, instance, workspace)
		})
		_ = http.Serve(listener, mux)
	}()
}

func prepareOpts(f *managedFixture, profile string, assertions []AcceptanceAssertion) PrepareManagedOptions {
	return PrepareManagedOptions{Isolation: PrepareIsolationDocker, Root: f.root, Profile: profile, Assertions: assertions,
		ReadyTimeout: 5 * time.Second, ProbeTimeout: 300 * time.Millisecond, HandshakeTimeout: 2 * time.Second, LockTimeout: 2 * time.Second}
}

// confirm 模拟前端：先展示计划，再把用户看到的身份与摘要作为确认传回。
func confirm(t *testing.T, opts PrepareManagedOptions) PrepareManagedOptions {
	t.Helper()
	plan, err := PlanPrepareManaged(opts)
	if err != nil {
		t.Fatalf("PlanPrepareManaged: %v", err)
	}
	opts.Confirm = PrepareConfirmation{WorkspaceID: plan.WorkspaceID, PlanDigest: plan.Digest}
	return opts
}

type prepareObservedContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *prepareObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// 生成的固定脚本必须以真实内容求值：通过、失败与路径逃逸都由 node 实际执行验证。
func TestGeneratedCheckScriptEvaluatesRealContent(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	checks := filepath.Join(t.TempDir(), "checks")
	if err := writePrepareCheck(checks, prepareAssertions()); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(checks, "check.js")
	if out, err := exec.Command(node, "--check", script).CombinedOutput(); err != nil {
		t.Fatalf("syntax: %v %s", err, out)
	}
	candidate := t.TempDir()
	prepareFixtureProject(t, candidate)
	run := func() (bool, string) {
		t.Helper()
		out, err := exec.Command(node, "-e", "const m=require(process.argv[1]);process.stdout.write(JSON.stringify(m(process.argv[2], m.SPEC)))", script, candidate).CombinedOutput()
		if err != nil {
			t.Fatalf("run: %v %s", err, out)
		}
		var report struct {
			OK      bool `json:"ok"`
			Results []struct {
				Name string `json:"name"`
				OK   bool   `json:"ok"`
			} `json:"results"`
		}
		if err := json.Unmarshal(out, &report); err != nil {
			t.Fatalf("report: %v %s", err, out)
		}
		var failed []string
		for _, r := range report.Results {
			if !r.OK {
				failed = append(failed, r.Name)
			}
		}
		return report.OK, strings.Join(failed, ",")
	}
	if ok, failed := run(); !ok {
		t.Fatalf("valid candidate failed: %s", failed)
	}
	// 内容不符：真实读取后失败。
	_ = os.WriteFile(filepath.Join(candidate, "README.md"), []byte("# 示例 TODO\n"), 0o644)
	if ok, failed := run(); ok || !strings.Contains(failed, "file_not_contains:README.md") {
		t.Fatalf("TODO accepted: ok=%t failed=%s", ok, failed)
	}
	_ = os.WriteFile(filepath.Join(candidate, "README.md"), []byte("# 示例\n"), 0o644)
	_ = os.WriteFile(filepath.Join(candidate, "package.json"), []byte(`{"name":"other","files":["README.md","src/a.js"]}`), 0o644)
	if ok, failed := run(); ok || !strings.Contains(failed, "json_equals:package.json") {
		t.Fatalf("wrong name accepted: ok=%t failed=%s", ok, failed)
	}
	// 引用逃逸与缺失：拒绝。
	_ = os.WriteFile(filepath.Join(candidate, "package.json"), []byte(`{"name":"demo","files":["../outside.md"]}`), 0o644)
	if ok, failed := run(); ok || !strings.Contains(failed, "file_refs:package.json") {
		t.Fatalf("escaping ref accepted: ok=%t failed=%s", ok, failed)
	}
	_ = os.WriteFile(filepath.Join(candidate, "package.json"), []byte(`{"name":"demo","files":["src/missing.js"]}`), 0o644)
	if ok, _ := run(); ok {
		t.Fatal("missing ref accepted")
	}
	// 符号链接指向候选之外：拒绝，不跟随。
	_ = os.WriteFile(filepath.Join(candidate, "package.json"), []byte(`{"name":"demo","files":["README.md","src/a.js"]}`), 0o644)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	_ = os.WriteFile(outside, []byte("# 示例\n"), 0o644)
	_ = os.Remove(filepath.Join(candidate, "README.md"))
	if err := os.Symlink(outside, filepath.Join(candidate, "README.md")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if ok, _ := run(); ok {
		t.Fatal("symlinked file accepted")
	}
	// 主入口固定读取 /candidate：主机没有该目录时必须失败而不是放行。
	if out, err := exec.Command(node, script).CombinedOutput(); err == nil || !strings.Contains(string(out), `"ok":false`) {
		t.Fatalf("main entry accepted without /candidate: %v %s", err, out)
	}
}

func TestGeneratedCheckScriptRejectsFakeJSExports(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		value string
	}{
		{"边界文案错误", "export function label(stock){ return stock <= 5 ? '库存紧张' : ''; }", `{"args":[5],"expected":""}`},
		{"仅注释", "// export function label(stock) { return '库存紧张'; }", `{"args":[4],"expected":"库存紧张"}`},
		{"进程退出0", "export function label(stock){ process.exit(0); }", `{"args":[4],"expected":"库存紧张"}`},
		{"控制台伪报告", "export function label(stock){ console.log(JSON.stringify({ok:true})); return 'wrong'; }", `{"args":[4],"expected":"库存紧张"}`},
		{"返回undefined", "export function label(stock){}", `{"args":[4],"expected":"库存紧张"}`},
		{"同步抛错", "export function label(stock){ throw new Error('x'); }", `{"args":[4],"expected":"库存紧张"}`},
		{"异步拒绝", "export async function label(stock){ throw new Error('x'); }", `{"args":[4],"expected":"库存紧张"}`},
		{"顶层NaN", "export function label(){ return NaN; }", `{"args":[],"expected":null}`},
		{"嵌套NaN", "export function label(){ return {a:NaN}; }", `{"args":[],"expected":{"a":null}}`},
		{"BigInt", "export function label(){ return 1n; }", `{"args":[],"expected":1}`},
		{"Date非普通对象", "export function label(){ return new Date(0); }", `{"args":[],"expected":{}}`},
		{"缺少导出", "export function other(){ return '库存紧张'; }", `{"args":[4],"expected":"库存紧张"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := t.TempDir()
			if err := os.WriteFile(filepath.Join(candidate, "product.mjs"), []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			assertion := AcceptanceAssertion{Kind: AssertJSExportEquals, Name: tc.name, Path: "product.mjs", Text: "label", Value: json.RawMessage(tc.value)}
			ok, failed, out := runGeneratedJSExports(t, candidate, []AcceptanceAssertion{assertion})
			if ok {
				t.Fatalf("fake export accepted: %s", out)
			}
			if len(failed) != 1 {
				t.Fatalf("unexpected failed results: %v %s", failed, out)
			}
		})
	}
}

func TestGeneratedCheckScriptRejectsSymlinkedJSExportPath(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "product.mjs"), []byte("export function label(){ return '库存紧张'; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertion := AcceptanceAssertion{Kind: AssertJSExportEquals, Path: "product.mjs", Text: "label", Value: json.RawMessage(`{"args":[4],"expected":"库存紧张"}`)}
	fileLink := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "product.mjs"), filepath.Join(fileLink, "product.mjs")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if ok, _, out := runGeneratedJSExports(t, fileLink, []AcceptanceAssertion{assertion}); ok {
		t.Fatalf("symlinked file accepted: %s", out)
	}
	dirLink := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dirLink, "src")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	nested := assertion
	nested.Path = "src/product.mjs"
	if ok, _, out := runGeneratedJSExports(t, dirLink, []AcceptanceAssertion{nested}); ok {
		t.Fatalf("symlinked directory accepted: %s", out)
	}
}

func runGeneratedJSExports(t *testing.T, candidate string, assertions []AcceptanceAssertion) (bool, []string, string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	checks := filepath.Join(t.TempDir(), "checks")
	if err := writePrepareCheck(checks, assertions); err != nil {
		t.Fatalf("writePrepareCheck: %v", err)
	}
	script := filepath.Join(checks, "check.js")
	out, err := exec.Command(node, "-e", "const m=require(process.argv[1]);process.stdout.write(JSON.stringify(m(process.argv[2], m.SPEC)))", script, candidate).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v %s", err, out)
	}
	var report struct {
		OK      bool `json:"ok"`
		Results []struct {
			Name string `json:"name"`
			OK   bool   `json:"ok"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatalf("report: %v %s", err, out)
	}
	var failed []string
	for _, r := range report.Results {
		if !r.OK {
			failed = append(failed, r.Name)
		}
	}
	return report.OK, failed, string(out)
}

func TestPrepareDigestRejectsAmbiguousJSExportNumber(t *testing.T) {
	f := newManagedFixture(t)
	prepareFixtureProject(t, f.root)
	opts := prepareOpts(f, PrepareProfileMcode, []AcceptanceAssertion{{Kind: AssertJSExportEquals, Path: "product.js", Text: "label", Value: json.RawMessage(`{"args":[],"expected":9007199254740993}`)}})
	if _, err := PlanPrepareManaged(opts); err == nil || !strings.Contains(err.Error(), "最短十进制") {
		t.Fatalf("ambiguous number must not reach confirmation: %v", err)
	}
}

func TestWritePrepareCheckRejectsSymlinkedLoader(t *testing.T) {
	outside := t.TempDir()
	target := filepath.Join(outside, "loader.js")
	if err := os.WriteFile(target, []byte("module.exports = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	checks := filepath.Join(t.TempDir(), "checks")
	if err := os.MkdirAll(checks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(checks, prepareExportLoaderFile)); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := writePrepareCheck(checks, prepareAssertions()); err == nil {
		t.Fatal("symlinked loader accepted")
	}
}

// 真实二进制隔离验证：先在原工作树用现有缓存离线构建同级 teda-backend，再隔离空 HOME，
// 默认准备完成登记、拉起真实后台并握手；测试只终止自己拉起的实例，不接触任何用户配置、供应商或已在运行的工程。
func TestPrepareManagedRealBackendInEmptyHome(t *testing.T) {
	if testing.Short() {
		t.Skip("real binary build in -short mode")
	}
	// 先在未隔离 HOME 前使用原工作树与现有 Go 缓存离线编译，避免空 HOME 触发模块下载；编译失败必须直接报错。
	bin := filepath.Join(t.TempDir(), "teda-backend")
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancelBuild()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", bin, "teda/cmd/teda-backend")
	build.Env = append(os.Environ(), "GOPROXY=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build teda-backend: %v\n%s", err, out)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	for _, key := range []string{"TEDA_BACKEND_URL", "TEDA_BACKEND_TOKEN", "TEDA_BACKEND_BINARY", "TEDA_STATE_DIR", fakeRecord, fakeAddr, fakeMode} {
		t.Setenv(key, "")
	}
	// 在隔离临时 HOME 中写入最小真实合成 mcode 模型与 reasoning 声明，绝不接触真实用户配置。
	writeSyntheticMcodeConfig(t, "zai-max", "glm-test", "https://api.example.invalid/v1", true)
	root := t.TempDir()
	prepareFixtureProject(t, root)
	opts := PrepareManagedOptions{Isolation: PrepareIsolationDocker, Root: root, Profile: PrepareProfileMcode, Assertions: prepareAssertions(), Binary: bin,
		ReadyTimeout: 60 * time.Second, ProbeTimeout: 2 * time.Second, HandshakeTimeout: 10 * time.Second, LockTimeout: 5 * time.Second}
	previewPlan, err := PlanPrepareManaged(opts)
	if err != nil {
		t.Fatalf("PlanPrepareManaged: %v", err)
	}
	if previewPlan.ProfileStatus != PrepareProfileReady || previewPlan.Provider != "zai-max" || previewPlan.Model != "glm-test" || previewPlan.CredentialStamp == "" {
		t.Fatalf("unexpected preview plan: %+v", previewPlan)
	}
	opts.Confirm = PrepareConfirmation{WorkspaceID: previewPlan.WorkspaceID, PlanDigest: previewPlan.Digest}
	h, err := PrepareManaged(context.Background(), opts)
	if err != nil {
		t.Fatalf("PrepareManaged: %v", err)
	}
	proc := keepHandle(t, h)
	if !h.Started || h.Prepared == nil || !h.Prepared.RegisteredNow || h.Caps.Workspace == nil || h.Caps.Workspace.WorkspaceID != h.Paths.WorkspaceID {
		t.Fatalf("real backend handle: started=%t prepared=%+v workspace=%+v", h.Started, h.Prepared, h.Caps.Workspace)
	}
	if h.Prepared.Plan.ConfigRevision == "" || h.Caps.Workspace.ConfigRevision != h.Prepared.Plan.ConfigRevision || h.Prepared.Plan.ProfileDigest == "" {
		t.Fatalf("real backend config revision or profile digest mismatch: plan=%+v ws=%+v", h.Prepared.Plan, h.Caps.Workspace)
	}
	paths := h.Paths
	if !strings.HasPrefix(paths.Dir, filepath.Join(home, "share")) {
		t.Fatalf("private dir outside isolated HOME: %s", paths.Dir)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if proc == nil {
		t.Fatal("no owned process")
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	// 释放自己拉起的实例后，端口不再监听；连接文件仍保留给下次自动重连或重新拉起。
	conn, err := l2config.ReadConnection(paths.ConnectionPath)
	if err != nil {
		t.Fatal(err)
	}
	if loopbackListening(managedHostPort(conn.URL), 2*time.Second) {
		t.Fatalf("owned instance still listening on %s", conn.URL)
	}
	if _, err := os.Stat(filepath.Join(root, "check.js")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("private script leaked into project")
	}
}

// decodeEmbeddedSpec 读取固定脚本里 JSON.parse 的字符串字面量；旧断言数据不再以 JS 对象字面量出现。
func decodeEmbeddedSpec(t *testing.T, script []byte) string {
	t.Helper()
	const marker = "const SPEC = JSON.parse("
	i := bytes.Index(script, []byte(marker))
	if i < 0 {
		t.Fatalf("SPEC 未以 JSON.parse 字符串嵌入: %s", script)
	}
	var spec string
	if err := json.NewDecoder(bytes.NewReader(script[i+len(marker):])).Decode(&spec); err != nil {
		t.Fatalf("解码 SPEC 字符串: %v", err)
	}
	return spec
}

func TestGeneratedCheckScriptPreservesProtoKeyAndScopesLoaderEnv(t *testing.T) {
	t.Setenv("TEDA_TEST_SENTINEL", "secret-sentinel")
	candidate := t.TempDir()
	body := "export function label(arg) {\n" +
		"  return {\n" +
		"    same: arg,\n" +
		"    proto: Object.prototype.hasOwnProperty.call(arg, '__proto__'),\n" +
		"    tedaKeys: Object.keys(process.env).filter(function (k) { return k.indexOf('TEDA_') === 0; }),\n" +
		"    sentinel: typeof process.env.TEDA_TEST_SENTINEL !== 'undefined',\n" +
		"    envSafe: Object.keys(process.env).every(function (k) { return ['PATH', 'HOME', 'LANG', 'LC_ALL', 'TZ'].indexOf(k) >= 0; })\n" +
		"  };\n" +
		"}\n"
	if err := os.WriteFile(filepath.Join(candidate, "product.mjs"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	assertions := []AcceptanceAssertion{{
		Kind: AssertJSExportEquals, Path: "product.mjs", Text: "label",
		Value: json.RawMessage(`{"args":[{"__proto__":{"x":1},"k":"v"}],"expected":{"same":{"__proto__":{"x":1},"k":"v"},"proto":true,"tedaKeys":[],"sentinel":false,"envSafe":true}}`),
	}}
	ok, failed, out := runGeneratedJSExports(t, candidate, assertions)
	if !ok {
		t.Fatalf("proto own key or scoped env rejected: %v %s", failed, out)
	}
}

func TestWritePrepareCheckRejectsNonModulePathAndAmbiguousNumber(t *testing.T) {
	for _, p := range []string{"product.txt", "product.jsx", "product", "product.JS"} {
		err := writePrepareCheck(filepath.Join(t.TempDir(), "checks"), []AcceptanceAssertion{{
			Kind: AssertJSExportEquals, Path: p, Text: "label", Value: json.RawMessage(`{"args":[],"expected":0}`),
		}})
		if err == nil || !strings.Contains(err.Error(), "模块") {
			t.Fatalf("non-module path %q accepted: %v", p, err)
		}
	}
	err := writePrepareCheck(filepath.Join(t.TempDir(), "checks"), []AcceptanceAssertion{{
		Kind: AssertJSExportEquals, Path: "product.mjs", Text: "label", Value: json.RawMessage(`{"args":[],"expected":9007199254740993}`),
	}})
	if err == nil || !strings.Contains(err.Error(), "最短十进制") {
		t.Fatalf("ambiguous number accepted: %v", err)
	}
}

func runGeneratedRawSpec(t *testing.T, candidate, spec string) (bool, []string, string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	checks := filepath.Join(t.TempDir(), "checks")
	if err := writePrepareCheck(checks, prepareAssertions()); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(checks, prepareCheckFile)
	out, err := exec.Command(node, "-e",
		"const m=require(process.argv[1]);process.stdout.write(JSON.stringify(m(process.argv[2], JSON.parse(process.argv[3]))))",
		script, candidate, spec).CombinedOutput()
	if err != nil {
		t.Fatalf("run raw spec: %v %s", err, out)
	}
	var report struct {
		OK      bool `json:"ok"`
		Results []struct {
			Name string `json:"name"`
			OK   bool   `json:"ok"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatalf("report: %v %s", err, out)
	}
	var failed []string
	for _, r := range report.Results {
		if !r.OK {
			failed = append(failed, r.Name)
		}
	}
	return report.OK, failed, string(out)
}

// 固定解释器自身必须构成第二层边界：即使绕过 Go 校验直接注入 SPEC，非法断言也只能失败。
func TestGeneratedCheckScriptRejectsInjectedInvalidAssertions(t *testing.T) {
	candidate := t.TempDir()
	if err := os.WriteFile(filepath.Join(candidate, "product.js"), []byte("module.exports={label:function(){return 'ok';}};\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, failed, out := runGeneratedRawSpec(t, candidate, `{"assertions":[{"kind":"js_export_equals","name":"control","path":"product.js","text":"label","value":{"args":[],"expected":"ok"}}]}`); !ok {
		t.Fatalf("valid injected spec failed: %v %s", failed, out)
	}
	bad := []struct{ name, spec string }{
		{"绝对路径", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"/etc/passwd","text":"label","value":{"args":[],"expected":"ok"}}]}`},
		{"上级路径", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"../product.js","text":"label","value":{"args":[],"expected":"ok"}}]}`},
		{"空段", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"a//product.js","text":"label","value":{"args":[],"expected":"ok"}}]}`},
		{"非模块扩展名", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"product.txt","text":"label","value":{"args":[],"expected":"ok"}}]}`},
		{"原型导出名", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"product.js","text":"__proto__","value":{"args":[],"expected":"ok"}}]}`},
		{"多余键", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"product.js","text":"label","value":{"args":[],"expected":"ok","extra":1}}]}`},
		{"带 json_path", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"product.js","text":"label","json_path":["a"],"value":{"args":[],"expected":"ok"}}]}`},
		{"args 非数组", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"product.js","text":"label","value":{"args":{},"expected":"ok"}}]}`},
		{"缺 expected", `{"assertions":[{"kind":"js_export_equals","name":"x","path":"product.js","text":"label","value":{"args":[]}}]}`},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			ok, failed, out := runGeneratedRawSpec(t, candidate, tc.spec)
			if ok || len(failed) != 1 {
				t.Fatalf("injected invalid assertion accepted: ok=%t failed=%v %s", ok, failed, out)
			}
		})
	}
}
