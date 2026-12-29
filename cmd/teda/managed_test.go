//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"teda/internal/backendlaunch"
	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// 合成受管后台：sh 脚本冒充同级 teda-backend；握手由 diagnose_test 的 fakeBackend 应答。
// 自动模式若误启动同一个脚本，会写出 AUTO_SENTINEL 并失败，用来证明默认入口没有另起服务。
const cmdFakeBackendScript = `#!/bin/sh
managed=0
conn=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--connection" ]; then conn="$arg"; fi
  if [ "$arg" = "--config" ]; then managed=1; fi
  prev="$arg"
done
if [ "$managed" != "1" ]; then
  echo "$*" > "$TEDA_CMD_TEST_AUTO_SENTINEL"
  exit 1
fi
printf '%s\n' "$*" >> "$TEDA_CMD_TEST_RECORD"
umask 077
token=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "$conn")
printf '{"url":"http://%s","token":"%s","backend_instance_id":"%s"}' "$TEDA_CMD_TEST_ADDR" "$token" "$TEDA_CMD_TEST_INSTANCE" > "$conn"
printf '{"address":"%s","http_url":"http://%s/api/func_routes","backend_instance_id":"%s"}\n' "$TEDA_CMD_TEST_ADDR" "$TEDA_CMD_TEST_ADDR" "$TEDA_CMD_TEST_INSTANCE"
echo $$ > "$TEDA_CMD_TEST_PID"
exec sleep 600
`

type cmdManagedFixture struct {
	root     string
	paths    backendlaunch.ManagedPaths
	sentinel string
	record   string
	pid      string
	server   *httptest.Server
}

func newCmdManagedFixture(t *testing.T) *cmdManagedFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	for _, key := range []string{"TEDA_BACKEND_URL", "TEDA_BACKEND_TOKEN"} {
		t.Setenv(key, "")
	}
	f := &cmdManagedFixture{root: t.TempDir()}
	dir := t.TempDir()
	f.sentinel = filepath.Join(dir, "auto-sentinel")
	f.record = filepath.Join(dir, "spawns.txt")
	f.pid = filepath.Join(dir, "pid")
	bin := filepath.Join(dir, "fake-teda-backend")
	if err := os.WriteFile(bin, []byte(cmdFakeBackendScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEDA_BACKEND_BINARY", bin)
	t.Setenv("TEDA_CMD_TEST_AUTO_SENTINEL", f.sentinel)
	t.Setenv("TEDA_CMD_TEST_RECORD", f.record)
	t.Setenv("TEDA_CMD_TEST_PID", f.pid)
	f.server = newCmdManagedCapsServer()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(f.server.URL, "http://"))
	t.Setenv("TEDA_CMD_TEST_ADDR", net.JoinHostPort("127.0.0.1", port))
	t.Setenv("TEDA_CMD_TEST_INSTANCE", "b-fake")
	paths, err := backendlaunch.LocateManaged(f.root)
	if err != nil {
		t.Fatal(err)
	}
	f.paths = paths
	// 受管握手必须报告与当前工程一致的工作区身份；默认按正确身份应答。
	t.Setenv("TEDA_CMD_TEST_WORKSPACE", paths.WorkspaceID)
	t.Cleanup(f.stopOwnBackend)
	return f
}

// newCmdManagedCapsServer 是默认入口测试专用的受管握手服务：只应答能力查询，
// 并按受管配置显式固定的格式报告工作区身份；凭据不正确时拒绝。
func newCmdManagedCapsServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			FuncName string `json:"func_name"`
			FuncAuth string `json:"func_auth"`
			FuncArgs struct {
				RequestID string `json:"request_id"`
			} `json:"func_args"`
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		w.Header().Set("Content-Type", "application/json")
		if json.Unmarshal(body, &req) != nil || req.FuncAuth != testToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"api_version":"1","request_id":"","instance_id":"b-fake","error":{"code":"Unauthenticated","message":"","retryable":false}}`)
			return
		}
		if req.FuncName != uiprotocol.FuncCapabilitiesGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		workspace := ""
		if id := os.Getenv("TEDA_CMD_TEST_WORKSPACE"); id != "" {
			workspace = fmt.Sprintf(",\"workspace\":{\"workspace_id\":%q,\"label\":\"workspace\",\"status\":\"explicit\",\"project_count\":1}", id)
		}
		_, _ = fmt.Fprintf(w, "{\"api_version\":\"1\",\"request_id\":%q,\"instance_id\":\"b-fake\"%s,\"semantic\":{\"model_configured\":true}}",
			req.FuncArgs.RequestID, workspace)
	}))
}

// stopOwnBackend 只终止本测试通过合成脚本拉起的后台进程。
func (f *cmdManagedFixture) stopOwnBackend() {
	raw, err := os.ReadFile(f.pid)
	if err != nil {
		return
	}
	var pid int
	if _, err := fmt.Sscanf(string(raw), "%d", &pid); err != nil {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func (f *cmdManagedFixture) register(t *testing.T, workspaces ...string) {
	t.Helper()
	if len(workspaces) == 0 {
		workspaces = []string{f.root}
	}
	checks := t.TempDir()
	if err := os.WriteFile(filepath.Join(checks, "check.js"), []byte("process.exit(0);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := backendlaunch.EnsureManagedDir(f.paths); err != nil {
		t.Fatal(err)
	}
	if _, err := l2config.Init(l2config.InitOptions{Isolation: l2config.IsolationDocker, Base: f.paths.Dir, Workspaces: workspaces, Checks: checks,
		Allow: []string{"a.js"}, Profiles: []string{"mcode"}}); err != nil {
		t.Fatal(err)
	}
	if err := l2config.WriteConnection(f.paths.ConnectionPath, l2config.Connection{Token: testToken}); err != nil {
		t.Fatal(err)
	}
}

func (f *cmdManagedFixture) spawns(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(f.record)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimSpace(string(data)), "\n"))
}

func (f *cmdManagedFixture) autoStarted(t *testing.T) bool {
	t.Helper()
	_, err := os.Stat(f.sentinel)
	return err == nil
}

// chdir 把默认入口的工程根切到临时目录，不触碰用户当前目录。
func chdir(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
}

type chatRecord struct {
	called int
	inst   string
}

func recordChat(t *testing.T) *chatRecord {
	t.Helper()
	rec := &chatRecord{}
	old := chatEntry
	chatEntry = func(client *uiclient.Client, caps uiprotocol.CapabilitiesOut) error {
		rec.called++
		rec.inst = caps.InstanceID
		return nil
	}
	t.Cleanup(func() { chatEntry = old })
	return rec
}

// stderrCapture 在写端关闭前持续读取管道，读取结果只在锁内可见，
// 避免测试断言与读取协程并发访问同一字符串。
type stderrCapture struct {
	mu   sync.Mutex
	buf  strings.Builder
	old  *os.File
	r, w *os.File
	done chan struct{}
	once sync.Once
}

func captureStderr(t *testing.T) *stderrCapture {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	c := &stderrCapture{old: old, r: r, w: w, done: make(chan struct{})}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := r.Read(buf)
			c.mu.Lock()
			c.buf.Write(buf[:n])
			c.mu.Unlock()
			if err != nil {
				break
			}
		}
		close(c.done)
	}()
	t.Cleanup(c.stop)
	return c
}

// stop 恢复标准错误、关闭写端并等待读取协程排空到 EOF，之后 String 才返回完整内容。
func (c *stderrCapture) stop() {
	c.once.Do(func() {
		os.Stderr = c.old
		_ = c.w.Close()
		<-c.done
		_ = c.r.Close()
	})
}

func (c *stderrCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func TestDefaultChatReusesRegisteredManagedBackend(t *testing.T) {
	f := newCmdManagedFixture(t)
	f.register(t)
	chdir(t, f.root)
	rec := recordChat(t)

	if err := run(nil); err != nil {
		t.Fatalf("默认 teda 应连接受管共享后台：%v", err)
	}
	if rec.called != 1 || rec.inst != "b-fake" {
		t.Fatalf("界面应收到受管后台实例，实际 called=%d inst=%q", rec.called, rec.inst)
	}
	if f.autoStarted(t) || f.spawns(t) != 1 {
		t.Fatalf("不得另起自动模式后台：auto=%v spawns=%d", f.autoStarted(t), f.spawns(t))
	}

	// 界面关闭后重新运行默认命令：服务仍在运行，直接重连，不再拉起。
	if err := run([]string{"chat"}); err != nil {
		t.Fatalf("重开应复用受管后台：%v", err)
	}
	if rec.called != 2 || f.spawns(t) != 1 {
		t.Fatalf("重开不得重复拉起：called=%d spawns=%d", rec.called, f.spawns(t))
	}
}

func TestDefaultChatWithoutRegistrationKeepsAutoMode(t *testing.T) {
	f := newCmdManagedFixture(t)
	chdir(t, f.root)
	rec := recordChat(t)
	err := run(nil)
	if err == nil || !strings.Contains(err.Error(), "启动后台失败") {
		t.Fatalf("无登记时应走原自动模式并如实报告其失败，实际 %v", err)
	}
	if !f.autoStarted(t) || f.spawns(t) != 0 {
		t.Fatalf("无登记不得拉起受管服务：auto=%v spawns=%d", f.autoStarted(t), f.spawns(t))
	}
	if rec.called != 0 {
		t.Fatal("自动后台失败时不得进入界面")
	}
}

func TestDefaultChatMisconfigurationKeepsPlainEntryWithStatus(t *testing.T) {
	f := newCmdManagedFixture(t)
	other := filepath.Join(t.TempDir(), filepath.Base(f.root))
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	f.register(t, other)
	chdir(t, f.root)
	rec := recordChat(t)
	stderr := captureStderr(t)

	err := run(nil)
	if err == nil || !strings.Contains(err.Error(), "启动后台失败") {
		t.Fatalf("误配应回退普通入口并报告自动模式真实结果，实际 %v", err)
	}
	stderr.stop()
	status := stderr.String()
	if !strings.Contains(status, "受管共享后台不可用") || !strings.Contains(status, "普通咨询入口") {
		t.Fatalf("进入界面前应写出真实状态，实际 %q", status)
	}
	if strings.Contains(status, testToken) {
		t.Fatal("状态不得泄漏凭据")
	}
	if f.spawns(t) != 0 || rec.called != 0 {
		t.Fatalf("误配不得拉起受管服务：spawns=%d called=%d", f.spawns(t), rec.called)
	}
}

func TestDefaultChatRejectsManagedBackendWithoutWorkspaceIdentity(t *testing.T) {
	f := newCmdManagedFixture(t)
	f.register(t)
	// 登记一个正在监听的实例，验证默认入口发现身份不符时不会改拉第二个后台。
	if err := l2config.WriteConnection(f.paths.ConnectionPath, l2config.Connection{
		URL: f.server.URL, Token: testToken, BackendInstanceID: "b-fake"}); err != nil {
		t.Fatal(err)
	}
	chdir(t, f.root)
	rec := recordChat(t)
	stderr := captureStderr(t)
	t.Setenv("TEDA_CMD_TEST_WORKSPACE", "ws-0000000000000000")

	err := run(nil)
	if err == nil || !strings.Contains(err.Error(), "启动后台失败") {
		t.Fatalf("工作区身份不符时应拒绝受管连接并回退普通入口，实际 %v", err)
	}
	stderr.stop()
	status := stderr.String()
	if !strings.Contains(status, "受管共享后台不可用") || !strings.Contains(status, "工作区") {
		t.Fatalf("应写出拒绝的真实状态，实际 %q", status)
	}
	if strings.Contains(status, testToken) {
		t.Fatal("状态不得泄漏凭据")
	}
	// 普通入口按既有自动模式尝试并如实失败；不得拉起受管共享后台，也不得进入受管界面。
	if f.spawns(t) != 0 {
		t.Fatalf("拒绝受管身份不得拉起受管服务：%d", f.spawns(t))
	}
	if rec.called != 0 {
		t.Fatalf("受管身份被拒且自动后台失败时不得进入界面，实际 called=%d", rec.called)
	}
}

func TestExplicitBackendNeverFallsBackToManaged(t *testing.T) {
	f := newCmdManagedFixture(t)
	f.register(t)
	chdir(t, f.root)
	rec := recordChat(t)
	t.Setenv("TEDA_BACKEND_TOKEN", testToken)

	cases := [][]string{
		{"--backend", "http://127.0.0.1:1"},
		{"--backend-config", filepath.Join(t.TempDir(), "missing.json")},
	}
	for _, args := range cases {
		err := run(args)
		if err == nil {
			t.Fatalf("显式连接 %v 失败必须报错", args)
		}
		if strings.Contains(err.Error(), "受管") {
			t.Fatalf("显式连接不得换用受管服务：%v", err)
		}
	}
	if f.spawns(t) != 0 || f.autoStarted(t) || rec.called != 0 {
		t.Fatalf("显式连接失败不得默默换服务：spawns=%d auto=%v called=%d", f.spawns(t), f.autoStarted(t), rec.called)
	}
}

func TestManagedDefaultWaitsOnlyForStartup(t *testing.T) {
	f := newCmdManagedFixture(t)
	f.register(t)
	chdir(t, f.root)
	start := time.Now()
	handle, err := backendlaunch.ConnectManaged(context.Background(), backendlaunch.ManagedConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Release() }()
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("默认连接只应有界等待启动，耗时 %v", elapsed)
	}
	var caps uiprotocol.CapabilitiesOut
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := handle.Client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		t.Fatalf("复用的客户端应可直接请求：%v", err)
	}
}
