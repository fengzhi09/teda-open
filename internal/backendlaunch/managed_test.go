//go:build !windows

package backendlaunch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"teda/internal/l2config"
	"teda/internal/uiprotocol"
)

// 合成受管后台：用 shell 脚本冒充同级 teda-backend，只写回观察记录、连接文件与就绪行，
// 握手由测试进程内的 HTTP 服务应答；不调用真实后台、模型或用户服务。
const (
	fakeRecord    = "TEDA_MANAGED_TEST_RECORD"
	fakeAddr      = "TEDA_MANAGED_TEST_ADDR"
	fakeInst      = "TEDA_MANAGED_TEST_INSTANCE"
	fakeMode      = "TEDA_MANAGED_TEST_MODE"
	fakePIDFile   = "TEDA_MANAGED_TEST_PID"
	fakeWorkspace = "TEDA_MANAGED_TEST_WORKSPACE"

	managedTestToken = "managedtesttoken01"
	managedTestInst  = "b-managedtest"
)

type managedFixture struct {
	root   string
	paths  ManagedPaths
	record string
	pid    string
	server net.Listener
	inst   atomic.Value
}

const fakeBackendScript = `#!/bin/sh
printf '%s\n' "$*" >> "$TEDA_MANAGED_TEST_RECORD"
conn=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--connection" ]; then conn="$2"; fi
  shift
done
case "$TEDA_MANAGED_TEST_MODE" in
  exit) printf 'teda-backend: startup refused, token=%s\n' "$TEDA_MANAGED_TEST_TOKEN" >&2; exit 3 ;;
  hang) echo $$ > "$TEDA_MANAGED_TEST_PID"; exec sleep 600 ;;
esac
umask 077
token=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "$conn")
[ -n "$token" ] || { echo 'teda-backend: connection file has no token' >&2; exit 3; }
# 与生产 l2config.WriteConnection 一致：先写同目录临时文件再 rename 原子发布，
# 并发调用者读到的要么是旧连接文件，要么是完整新文件，绝不会是截断的空文件。
conn_tmp="$conn.tmp.$$"
printf '{"url":"http://%s","token":"%s","backend_instance_id":"%s"}' "$TEDA_MANAGED_TEST_ADDR" "$token" "$TEDA_MANAGED_TEST_INSTANCE" > "$conn_tmp"
mv -f "$conn_tmp" "$conn"
printf '{"address":"%s","http_url":"http://%s/api/func_routes","backend_instance_id":"%s"}\n' "$TEDA_MANAGED_TEST_ADDR" "$TEDA_MANAGED_TEST_ADDR" "$TEDA_MANAGED_TEST_INSTANCE"
echo $$ > "$TEDA_MANAGED_TEST_PID"
exec sleep 600
`

func newManagedFixture(t *testing.T) *managedFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("合成后台是 sh 脚本，只在类 Unix 平台运行")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	for _, key := range []string{"TEDA_BACKEND_URL", "TEDA_BACKEND_TOKEN", "TEDA_BACKEND_BINARY"} {
		t.Setenv(key, "")
	}
	root := t.TempDir()
	f := &managedFixture{root: root, record: filepath.Join(t.TempDir(), "spawns.txt"), pid: filepath.Join(t.TempDir(), "pid")}
	paths, err := LocateManaged(root)
	if err != nil {
		t.Fatalf("LocateManaged: %v", err)
	}
	f.paths = paths
	bin := filepath.Join(t.TempDir(), "fake-teda-backend")
	if err := os.WriteFile(bin, []byte(fakeBackendScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEDA_BACKEND_BINARY", bin)
	t.Setenv(fakeRecord, f.record)
	t.Setenv(fakePIDFile, f.pid)
	t.Setenv(fakeInst, managedTestInst)
	t.Setenv(fakeWorkspace, paths.WorkspaceID)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.server = listener
	t.Setenv(fakeAddr, listener.Addr().String())
	return f
}

// serve 让测试进程内的握手服务以指定实例应答；它只接受登记凭据，不接触真实后台。
func (f *managedFixture) serve(instance string) {
	f.inst.Store(instance)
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
			if json.Unmarshal(body, &req) != nil || req.FuncAuth != managedTestToken {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, "{\"api_version\":\"1\",\"request_id\":\"\",\"instance_id\":%q,\"error\":{\"code\":\"Unauthenticated\",\"message\":\"\",\"retryable\":false}}", instance)
				return
			}
			if req.FuncName != uiprotocol.FuncCapabilitiesGet {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			// 合成后台按受管配置显式固定的工作区身份应答；测试可用 TEDA_MANAGED_TEST_WORKSPACE
			// 覆盖为其他值或空串，覆盖工作区缺失、错误与正确三种情况。
			workspace := ""
			if id := os.Getenv(fakeWorkspace); id != "" {
				workspace = fmt.Sprintf(",\"workspace\":{\"workspace_id\":%q,\"label\":\"workspace\",\"status\":\"explicit\",\"project_count\":1}", id)
			}
			fmt.Fprintf(w, "{\"api_version\":\"1\",\"request_id\":%q,\"instance_id\":%q%s}", req.FuncArgs.RequestID, instance, workspace)
		})
		_ = http.Serve(f.server, mux)
	}()
}

func (f *managedFixture) spawnCount(t *testing.T) int {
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

// register 用既有 teda init 登记当前工程，并写入尚未启动的私有连接文件。
func (f *managedFixture) register(t *testing.T, workspaces ...string) *l2config.InitResult {
	t.Helper()
	if len(workspaces) == 0 {
		workspaces = []string{f.root}
	}
	checks := t.TempDir()
	if err := os.WriteFile(filepath.Join(checks, "check.js"), []byte("process.exit(0);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureManagedDir(f.paths); err != nil {
		t.Fatalf("EnsureManagedDir: %v", err)
	}
	res, err := l2config.Init(l2config.InitOptions{Isolation: l2config.IsolationDocker, Base: f.paths.Dir, Workspaces: workspaces, Checks: checks,
		Allow: []string{"a.js"}, Profiles: []string{"mcode"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	return res
}

func (f *managedFixture) writeConnection(t *testing.T, conn l2config.Connection) {
	t.Helper()
	if err := l2config.WriteConnection(f.paths.ConnectionPath, conn); err != nil {
		t.Fatal(err)
	}
}

func (f *managedFixture) opts() ManagedConnectOptions {
	return ManagedConnectOptions{Root: f.root, ReadyTimeout: 5 * time.Second, ProbeTimeout: 300 * time.Millisecond,
		HandshakeTimeout: 2 * time.Second, LockTimeout: 2 * time.Second}
}

// keepHandle 让测试结束时只终止本测试拉起的后台。
func keepHandle(t *testing.T, h *ManagedHandle) *ManagedProcess {
	t.Helper()
	if h == nil || h.process == nil {
		return nil
	}
	proc := h.process
	t.Cleanup(func() { _ = proc.Kill() })
	return proc
}

// 登记端口被身份不明的服务占用：明确失败，不拉起第二个后台，不改动连接登记，也不终止原服务。
func TestConnectManagedRejectsOccupiedPortWithoutReplacingService(t *testing.T) {
	f := newManagedFixture(t)
	// 登记端口上实际应答的是另一个实例，与连接文件固定的实例不一致。
	f.serve("b-occupant")
	f.register(t)
	f.writeConnection(t, l2config.Connection{URL: "http://" + f.server.Addr().String(), Token: managedTestToken, BackendInstanceID: "b-olderinstance"})
	before := readConnectionBytes(t, f.paths.ConnectionPath)

	_, err := DiscoverManaged(context.Background(), f.opts())
	if err == nil || !isUnverifiedManagedListener(err) {
		t.Fatalf("占用端口的其他实例应被识别为身份无法核实，实际 %v", err)
	}
	_, err = ConnectManaged(context.Background(), f.opts())
	if err == nil || !isUnverifiedManagedListener(err) {
		t.Fatalf("身份无法核实时不得拉起新实例，实际 %v", err)
	}
	if n := f.spawnCount(t); n != 0 {
		t.Fatalf("不得拉起第二个后台：%d", n)
	}
	if after := readConnectionBytes(t, f.paths.ConnectionPath); string(after) != string(before) {
		t.Fatal("失败不得覆盖连接登记")
	}
	if !loopbackListening(f.server.Addr().String(), time.Second) {
		t.Fatal("不得终止非本进程创建的监听者")
	}
}

// 登记端口有监听但连接文件未登记实例标识：归属无法核实，同样明确失败。
func TestConnectManagedRejectsListeningPortWithoutInstanceID(t *testing.T) {
	f := newManagedFixture(t)
	f.serve(managedTestInst)
	f.register(t)
	f.writeConnection(t, l2config.Connection{URL: "http://" + f.server.Addr().String(), Token: managedTestToken})

	_, err := ConnectManaged(context.Background(), f.opts())
	if err == nil || !isUnverifiedManagedListener(err) || !strings.Contains(err.Error(), "实例标识") {
		t.Fatalf("缺少实例标识时应明确失败，实际 %v", err)
	}
	if f.spawnCount(t) != 0 {
		t.Fatalf("不得拉起新后台：%d", f.spawnCount(t))
	}
	if !loopbackListening(f.server.Addr().String(), time.Second) {
		t.Fatal("不得终止原监听者")
	}
}

// 服务确实退出（登记端口无人监听）后，默认入口仍应自动拉起同配置的后台并重新登记。

// readConnectionBytes 读取连接登记原文，用于证明失败路径没有覆盖它。
func readConnectionBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// 握手缺少工作区身份、工作区错误时拒绝自动连接；正确身份才允许复用或拉起。

func TestConnectManagedLaunchTimeoutReapsOwnProcess(t *testing.T) {
	f := newManagedFixture(t)
	f.register(t)
	f.writeConnection(t, l2config.Connection{Token: managedTestToken})
	t.Setenv(fakeMode, "hang")
	opt := f.opts()
	opt.ReadyTimeout = 400 * time.Millisecond
	start := time.Now()
	_, err := ConnectManaged(context.Background(), opt)
	if err == nil || !strings.Contains(err.Error(), "未在期限内报告就绪") {
		t.Fatalf("超时应报告就绪失败，实际 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("有界等待只约束启动，耗时 %v", elapsed)
	}
	assertPIDGone(t, f.pid)
}

// assertPIDGone 核对合成后台自己写出的 PID 已退出；只检查本测试拉起的进程。
func assertPIDGone(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("合成后台未写出 PID：%v", err)
	}
	var pid int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &pid); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("本测试启动的后台 PID %d 仍在运行", pid)
}

func TestConnectManagedCancelledWhileWaitingForLock(t *testing.T) {
	f := newManagedFixture(t)
	f.register(t)
	f.writeConnection(t, l2config.Connection{Token: managedTestToken})
	if err := EnsureManagedDir(f.paths); err != nil {
		t.Fatal(err)
	}
	held, err := acquireManagedLock(context.Background(), f.paths.LockPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	_, err = ConnectManaged(ctx, f.opts())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("等待锁期间取消应返回取消，实际 %v", err)
	}
	if f.spawnCount(t) != 0 {
		t.Fatal("取消后不得启动后台")
	}
}
