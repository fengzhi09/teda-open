//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/filelock"
	"teda/internal/interaction"
	"teda/internal/interaction/desktop"
	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// sharedTestDesktopBackend 是仅用于测试的合成 Linux X11/AT-SPI 桌面后端，
// 绝不接触宿主机真实 X11/DBus 或任何用户窗口，专门验证原生窗口绑定授权在共享后台期间保持有效、
// 以及在真实后台重启后严格失效（"后台重启后原原生窗口绑定授权已自动失效"）。
type sharedTestDesktopBackend struct{}

func (sharedTestDesktopBackend) Probe(context.Context) (desktop.SessionInfo, error) {
	return desktop.SessionInfo{
		Available:      true,
		SessionType:    "x11",
		Display:        ":99",
		ATSPIAvailable: true,
	}, nil
}

func (sharedTestDesktopBackend) InspectWindow(_ context.Context, req desktop.InspectWindowRequest) (desktop.WindowSnapshot, error) {
	winID := strings.TrimSpace(req.WindowID)
	if winID == "" {
		winID = "0x400003"
	}
	return desktop.WindowSnapshot{
		Exists:            true,
		Viewable:          true,
		WindowID:          winID,
		AppID:             "TedaDraftFixture",
		WMClass:           "TedaDraftFixture",
		WindowTitle:       "TEDA Draft Window",
		ProcessID:         424242,
		ProcessStartTicks: 12345,
		ProcessComm:       "python3",
		Bounds:            interaction.Region{X: 10, Y: 10, Width: 640, Height: 480},
		Focused:           true,
		ATSPIAvailable:    true,
		ATSPIMatched:      true,
	}, nil
}

func (sharedTestDesktopBackend) CaptureWindow(context.Context, desktop.CaptureWindowRequest) (desktop.CapturedImage, error) {
	return desktop.CapturedImage{}, errors.New("not implemented in synthetic test")
}

func (sharedTestDesktopBackend) FocusWindow(ctx context.Context, req desktop.FocusWindowRequest) (desktop.WindowSnapshot, error) {
	return (sharedTestDesktopBackend{}).InspectWindow(ctx, desktop.InspectWindowRequest{WindowID: req.WindowID})
}

func (sharedTestDesktopBackend) ClickControl(context.Context, desktop.ClickControlRequest) (desktop.BackendActionResult, error) {
	return desktop.BackendActionResult{}, errors.New("not implemented in synthetic test")
}

func (sharedTestDesktopBackend) InputText(context.Context, desktop.InputTextRequest) (desktop.BackendActionResult, error) {
	return desktop.BackendActionResult{}, errors.New("not implemented in synthetic test")
}

func (sharedTestDesktopBackend) AbortInFlight() error { return nil }
func (sharedTestDesktopBackend) Close() error         { return nil }

type sharedSubprocStatus struct {
	InstanceID      string   `json:"instance_id"`
	WorkspaceID     string   `json:"workspace_id"`
	ExecutionAvail  bool     `json:"execution_available"`
	BoardTopics     []string `json:"board_topics,omitempty"`
	ActiveGrantIDs  []string `json:"active_grant_ids,omitempty"`
	RevokedReasons  []string `json:"revoked_reasons,omitempty"`
	WebURL          string   `json:"web_url,omitempty"`
	WebMode         string   `json:"web_mode,omitempty"`
	WebEphemeral    bool     `json:"web_ephemeral,omitempty"`
	WebOutput       string   `json:"web_output,omitempty"`
	BackendPIDsSeen []int    `json:"backend_pids_seen,omitempty"`
	Error           string   `json:"error,omitempty"`
}

// TestCmdSharedEphemeralHelper 是跨进程测试的子进程入口（仅在环境变量指定角色时激活）。
func TestCmdSharedEphemeralHelper(t *testing.T) {
	role := os.Getenv("TEDA_2P_ROLE")
	if role == "" {
		return
	}
	switch role {
	case "tui":
		runSharedHelperTUI()
	case "web":
		runSharedHelperWeb()
	case "web-backend":
		runSharedHelperWebBackend()
	default:
		os.Exit(99)
	}
}

func writeJSONAtomicFile(path string, v any) {
	raw, _ := json.Marshal(v)
	tmp := path + ".tmp"
	_ = os.WriteFile(tmp, raw, 0o600)
	_ = os.Rename(tmp, path)
}

func runSharedHelperTUI() {
	root := os.Getenv("TEDA_2P_ROOT")
	statusPath := os.Getenv("TEDA_2P_STATUS")
	releasePath := os.Getenv("TEDA_2P_RELEASE")
	refreshPath := os.Getenv("TEDA_2P_REFRESH")
	refreshOutPath := os.Getenv("TEDA_2P_REFRESH_OUT")
	goalID := os.Getenv("TEDA_2P_CHECK_GOAL")
	startGate := os.Getenv("TEDA_2P_START_GATE")
	argsRaw := os.Getenv("TEDA_2P_ARGS")

	if startGate != "" {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startGate); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if err := os.Chdir(root); err != nil {
		writeJSONAtomicFile(statusPath, sharedSubprocStatus{Error: "chdir: " + err.Error()})
		os.Exit(2)
	}

	oldEntry := chatEntry
	chatEntry = func(client *uiclient.Client, caps uiprotocol.CapabilitiesOut) error {
		st := sharedSubprocStatus{
			InstanceID:     caps.InstanceID,
			ExecutionAvail: caps.Tasks.ExecutionAvailable,
		}
		if caps.Workspace != nil {
			st.WorkspaceID = caps.Workspace.WorkspaceID
		}
		if topics, err := fetchTopicTitles(client); err == nil {
			st.BoardTopics = topics
		}
		if goalID != "" {
			act, rev, gErr := fetchGoalGrants(client, goalID)
			if gErr != nil {
				st.Error = gErr.Error()
			} else {
				st.ActiveGrantIDs = act
				st.RevokedReasons = rev
			}
		}
		writeJSONAtomicFile(statusPath, st)

		if releasePath != "" {
			refreshed := false
			deadline := time.Now().Add(45 * time.Second)
			for time.Now().Before(deadline) {
				if refreshPath != "" && !refreshed {
					if _, err := os.Stat(refreshPath); err == nil {
						refreshed = true
						rst := sharedSubprocStatus{InstanceID: caps.InstanceID}
						if topics, err := fetchTopicTitles(client); err != nil {
							rst.Error = err.Error()
						} else {
							rst.BoardTopics = topics
						}
						writeJSONAtomicFile(refreshOutPath, rst)
					}
				}
				if _, err := os.Stat(releasePath); err == nil {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
		}
		return nil
	}
	defer func() { chatEntry = oldEntry }()

	var runArgs []string
	if strings.TrimSpace(argsRaw) != "" {
		runArgs = strings.Fields(argsRaw)
	}
	if err := run(runArgs); err != nil {
		writeJSONAtomicFile(statusPath, sharedSubprocStatus{Error: err.Error()})
		os.Exit(3)
	}
	os.Exit(0)
}

func runSharedHelperWeb() {
	root := os.Getenv("TEDA_2P_ROOT")
	statusPath := os.Getenv("TEDA_2P_STATUS")
	bin := os.Getenv("TEDA_2P_BACKEND_BIN")
	startGate := os.Getenv("TEDA_2P_START_GATE")

	if startGate != "" {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startGate); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var out bytes.Buffer
	err := runWebWithOptions(ctx, nil, webRunOptions{
		Root:   root,
		Out:    &out,
		Binary: bin,
		OnReady: func(info uiclient.WebAccessInfo, mode string, ephemeral bool) {
			writeJSONAtomicFile(statusPath, sharedSubprocStatus{
				InstanceID:   info.InstanceID,
				WebURL:       info.URL,
				WebMode:      mode,
				WebEphemeral: ephemeral,
				WebOutput:    out.String(),
			})
		},
	})
	if err != nil {
		writeJSONAtomicFile(statusPath, sharedSubprocStatus{Error: err.Error()})
		os.Exit(4)
	}
	os.Exit(0)
}

// runSharedHelperWebBackend 运行真实 backend.Service（含合成 WebStaticFS 与合成桌面驱动）+
// 与 cmd/teda-backend/shared_lifecycle.go 完全一致的内核文件锁与发现协议，供真实双进程
// teda web + teda 验收测试在无需 web/dist 静态构建与 Xvfb 的情况下完整验证跨端共享与原生窗口授权语义。
func runSharedHelperWebBackend() {
	// 解析与 teda-backend serve 一致的 CLI 参数（os.Args 中前面为 -test.run=... -- ...）
	argv := os.Args[1:]
	for i, a := range argv {
		if a == "serve" {
			argv = argv[i+1:]
			break
		}
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspace := fs.String("workspace", "", "")
	listen := fs.String("listen", "127.0.0.1:0", "")
	holderLock := fs.String("holder-lock", "", "")
	serverLock := fs.String("server-lock", "", "")
	runtimeLock := fs.String("runtime-lock", "", "")
	discoveryFile := fs.String("discovery-file", "", "")
	if err := fs.Parse(argv); err != nil {
		fmt.Fprintln(os.Stderr, "teda-backend: "+err.Error())
		os.Exit(2)
	}
	token := os.Getenv("TEDA_BACKEND_TOKEN")
	if token == "" || *workspace == "" || *holderLock == "" || *serverLock == "" || *runtimeLock == "" || *discoveryFile == "" {
		fmt.Fprintln(os.Stderr, "teda-backend: 缺少必需参数")
		os.Exit(2)
	}

	holderRe := regexp.MustCompile(`^holders-(h-[0-9a-f]{16})\.lock$`)
	m := holderRe.FindStringSubmatch(filepath.Base(*holderLock))
	if len(m) != 2 {
		fmt.Fprintln(os.Stderr, "teda-backend: 非法 holder-lock")
		os.Exit(2)
	}
	holderID := m[1]

	sf, err := os.OpenFile(*serverLock, os.O_RDWR, 0o600)
	if err != nil || filelock.TryLockExclusive(sf) != nil {
		fmt.Fprintln(os.Stderr, "teda-backend: 无法锁定 server-lock")
		os.Exit(2)
	}
	hf, err := os.OpenFile(*holderLock, os.O_RDWR, 0o600)
	if err != nil {
		_ = filelock.Unlock(sf)
		_ = sf.Close()
		os.Exit(2)
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		_ = hf.Close()
		_ = filelock.Unlock(sf)
		_ = sf.Close()
		os.Exit(2)
	}
	addr := ln.Addr().String()
	sess := desktop.ExplicitX11Session(":99", "unix:path=/tmp/fake-dbus", "unix:path=/tmp/fake-atspi", true)
	svc, err := backend.New(backend.Config{
		Workspace:       *workspace,
		Token:           token,
		ChatGoalAdviser: true,
		Interaction: &backend.InteractionConfig{
			BuiltinDrivers: &backend.BuiltinInteractionDriversConfig{
				Enabled:        true,
				ListenAddress:  addr,
				DisableBrowser: true,
				Desktop: &backend.BuiltinDesktopDriverConfig{
					Session: &sess,
					Backend: sharedTestDesktopBackend{},
					PlatformSupportedFn: func() desktop.PlatformInfo {
						return desktop.PlatformInfo{GOOS: "linux", GOARCH: "amd64", Supported: true, BackendKind: "x11-atspi"}
					},
				},
			},
		},
	})
	if err != nil {
		_ = ln.Close()
		_ = hf.Close()
		_ = filelock.Unlock(sf)
		_ = sf.Close()
		fmt.Fprintln(os.Stderr, "teda-backend: "+err.Error())
		os.Exit(2)
	}

	srv := &http.Server{
		Handler: svc.Handler(backend.HandlerOptions{
			Address:     addr,
			WebStaticFS: newWebCmdTestFS(),
		}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	discRaw, _ := json.Marshal(map[string]string{
		"url":                 "http://" + addr,
		"token":               token,
		"backend_instance_id": svc.InstanceID(),
		"workspace_id":        svc.WorkspaceID(),
		"holder_id":           holderID,
	})
	tmp := *discoveryFile + ".tmp"
	_ = os.WriteFile(tmp, discRaw, 0o600)
	_ = os.Chmod(tmp, 0o600)
	_ = os.Rename(tmp, *discoveryFile)

	readyRaw, _ := json.Marshal(map[string]string{
		"address":             addr,
		"http_url":            "http://" + addr + "/api/func_routes",
		"backend_instance_id": svc.InstanceID(),
	})
	fmt.Fprintln(os.Stdout, string(readyRaw))

	go func() {
		tick := time.NewTicker(40 * time.Millisecond)
		defer tick.Stop()
		for {
			if filelock.TryLockExclusive(hf) == nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()

	select {
	case <-ctx.Done():
	case <-errCh:
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = srv.Shutdown(shutCtx)
	shutCancel()
	_ = srv.Close()
	svc.Close()

	lkCtx, lkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	rtLk, _ := filelock.AcquireExclusive(lkCtx, *runtimeLock)
	lkCancel()
	if raw, err := os.ReadFile(*discoveryFile); err == nil {
		var rec struct {
			BackendInstanceID string `json:"backend_instance_id"`
			HolderID          string `json:"holder_id"`
		}
		if json.Unmarshal(raw, &rec) == nil && rec.BackendInstanceID == svc.InstanceID() && rec.HolderID == holderID {
			_ = os.Remove(*discoveryFile)
		}
	}
	_ = filelock.Unlock(hf)
	_ = hf.Close()
	_ = os.Remove(*holderLock)
	_ = filelock.Unlock(sf)
	_ = sf.Close()
	_ = os.Remove(*serverLock)
	if rtLk != nil {
		_ = rtLk.Close()
	}
	os.Exit(0)
}

func fetchTopicTitles(client *uiclient.Client) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var board uiprotocol.BoardOut
	if err := client.Call(ctx, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{}, &board); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(board.Topics))
	for _, tp := range board.Topics {
		out = append(out, tp.Title)
	}
	return out, nil
}

func fetchGoalGrants(client *uiclient.Client, goalID string) (activeIDs, revokedReasons []string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out uiprotocol.InteractionGetOut
	if err := client.Call(ctx, uiprotocol.FuncInteractionGet, uiprotocol.InteractionGetArgs{
		GoalID: goalID,
	}, &out); err != nil {
		return nil, nil, err
	}
	for _, g := range out.Grants {
		switch g.Status {
		case "active":
			activeIDs = append(activeIDs, g.GrantID)
		case "revoked":
			revokedReasons = append(revokedReasons, g.RevokedReason)
		}
	}
	return activeIDs, revokedReasons, nil
}

func findBackendPIDsForHome(home string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	needle := []byte("HOME=" + home)
	var pids []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != "teda-backend" {
			continue
		}
		envRaw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil {
			continue
		}
		for _, kv := range bytes.Split(envRaw, []byte{0}) {
			if bytes.Equal(kv, needle) {
				pids = append(pids, pid)
				break
			}
		}
	}
	sort.Ints(pids)
	return pids
}

func waitJSONStatus(t *testing.T, path string, done <-chan struct{}, label string) sharedSubprocStatus {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
			var st sharedSubprocStatus
			if json.Unmarshal(raw, &st) == nil {
				return st
			}
		}
		select {
		case <-done:
			if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
				var st sharedSubprocStatus
				if json.Unmarshal(raw, &st) == nil {
					return st
				}
			}
			t.Fatalf("%s 提前退出且未写出状态文件 %s", label, path)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("等待 %s 状态超时：%s", label, path)
	return sharedSubprocStatus{}
}

func startHelperSubproc(t *testing.T, baseEnv []string, extraEnv ...string) (*exec.Cmd, chan error, *bytes.Buffer) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCmdSharedEphemeralHelper$")
	cmd.Env = append(append([]string(nil), baseEnv...), extraEnv...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动子进程失败：%v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-done
		}
	})
	return cmd, done, &out
}

func buildRealTedaBackendBin(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "teda-backend")
	cmd := exec.Command("go", "build", "-o", bin, "teda/cmd/teda-backend")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build teda-backend 失败：%v\n%s", err, string(out))
	}
	return bin
}

func makeIsolatedSubprocEnv(home, backendBin string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_DATA_HOME=" + filepath.Join(home, "share"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"TEDA_BACKEND_BINARY=" + backendBin,
		"TEDA_BACKEND_URL=",
		"TEDA_BACKEND_TOKEN=",
	}
}

func TestCmdSharedEphemeralRealBackendTwoProcessesUpgradeAndIsolation(t *testing.T) {
	backendBin := buildRealTedaBackendBin(t)
	home := t.TempDir()
	baseEnv := makeIsolatedSubprocEnv(home, backendBin)
	// 同时把测试进程自身环境指向同一隔离 HOME，方便调用 ConnectManaged / LocateSharedEphemeral 核对。
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("TEDA_BACKEND_BINARY", backendBin)
	t.Setenv("TEDA_BACKEND_URL", "")
	t.Setenv("TEDA_BACKEND_TOKEN", "")

	projA := filepath.Join(t.TempDir(), "app")
	projB := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(projA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projB, 0o700); err != nil {
		t.Fatal(err)
	}
	linkA := filepath.Join(t.TempDir(), "app-link")
	if err := os.Symlink(projA, linkA); err != nil {
		t.Fatal(err)
	}
	ctrlDir := t.TempDir()

	// 1. 两个真实独立进程并发启动同工程：必须收敛到唯一 teda-backend 进程与实例
	gate := filepath.Join(ctrlDir, "concurrent.go")
	st1Path := filepath.Join(ctrlDir, "st1.json")
	rel1Path := filepath.Join(ctrlDir, "rel1.flag")
	st2Path := filepath.Join(ctrlDir, "st2.json")
	rel2Path := filepath.Join(ctrlDir, "rel2.flag")
	ref2Path := filepath.Join(ctrlDir, "ref2.flag")
	ref2OutPath := filepath.Join(ctrlDir, "ref2.json")

	_, done1, out1 := startHelperSubproc(t, baseEnv,
		"TEDA_2P_ROLE=tui", "TEDA_2P_ROOT="+projA, "TEDA_2P_STATUS="+st1Path,
		"TEDA_2P_RELEASE="+rel1Path, "TEDA_2P_START_GATE="+gate,
	)
	_, done2, out2 := startHelperSubproc(t, baseEnv,
		"TEDA_2P_ROLE=tui", "TEDA_2P_ROOT="+linkA, "TEDA_2P_STATUS="+st2Path,
		"TEDA_2P_RELEASE="+rel2Path, "TEDA_2P_REFRESH="+ref2Path, "TEDA_2P_REFRESH_OUT="+ref2OutPath,
		"TEDA_2P_START_GATE="+gate,
	)
	time.Sleep(120 * time.Millisecond)
	_ = os.WriteFile(gate, []byte("go"), 0o600)

	done1Sig := make(chan struct{})
	go func() { <-done1; close(done1Sig) }()
	done2Sig := make(chan struct{})
	go func() { <-done2; close(done2Sig) }()

	st1 := waitJSONStatus(t, st1Path, done1Sig, "并发进程1")
	st2 := waitJSONStatus(t, st2Path, done2Sig, "并发进程2")
	if st1.Error != "" || st2.Error != "" {
		t.Fatalf("并发进程出错：st1=%+v st2=%+v out1=%s out2=%s", st1, st2, out1.String(), out2.String())
	}
	if st1.InstanceID == "" || st1.InstanceID != st2.InstanceID || st1.WorkspaceID != st2.WorkspaceID {
		t.Fatalf("同规范工程（含符号链接）并发双进程必须共享同一实例：st1=%+v st2=%+v", st1, st2)
	}
	if st1.ExecutionAvail || st2.ExecutionAvail {
		t.Fatal("未登记工程绝不得静默开启 L2 编码执行")
	}
	pids := findBackendPIDsForHome(home)
	if len(pids) != 1 {
		t.Fatalf("并发双进程只应启动 1 个真实 teda-backend 进程，实际 PID=%v", pids)
	}
	ephemPID := pids[0]

	// 2. 同名不同目录工程 B 必须隔离（启动独立 teda-backend 进程）
	stBPath := filepath.Join(ctrlDir, "stB.json")
	relBPath := filepath.Join(ctrlDir, "relB.flag")
	_, doneB, _ := startHelperSubproc(t, baseEnv,
		"TEDA_2P_ROLE=tui", "TEDA_2P_ROOT="+projB, "TEDA_2P_STATUS="+stBPath, "TEDA_2P_RELEASE="+relBPath,
	)
	doneBSig := make(chan struct{})
	go func() { <-doneB; close(doneBSig) }()
	stB := waitJSONStatus(t, stBPath, doneBSig, "工程B进程")
	if stB.Error != "" || stB.InstanceID == st1.InstanceID || stB.WorkspaceID == st1.WorkspaceID {
		t.Fatalf("工程 B 必须与工程 A 严格隔离：A=%+v B=%+v", st1, stB)
	}
	_ = os.WriteFile(relBPath, []byte("done"), 0o600)
	<-doneBSig
	// 等待工程 B 后台退出后应只剩工程 A 的 ephemPID
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur := findBackendPIDsForHome(home)
		if len(cur) == 1 && cur[0] == ephemPID {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if cur := findBackendPIDsForHome(home); len(cur) != 1 || cur[0] != ephemPID {
		t.Fatalf("工程 B 释放后应仅剩工程 A 后台 %d，实际=%v", ephemPID, cur)
	}

	// 3. 首端进程 1 退出而进程 2 仍存活 -> 真实 teda-backend 必须保持同一 PID 存活！
	_ = os.WriteFile(rel1Path, []byte("done"), 0o600)
	<-done1Sig
	time.Sleep(180 * time.Millisecond)
	if cur := findBackendPIDsForHome(home); len(cur) != 1 || cur[0] != ephemPID {
		t.Fatalf("首端退出后仍有活跃端，原后台 %d 必须存活，实际=%v", ephemPID, cur)
	}

	// 4. 升级至受管实例 M（模拟首次开工 PrepareManaged）：不得与旧临时后台争用/误杀/覆盖，两端均可继续刷新！
	mPaths, err := backendlaunch.LocateManaged(projA)
	if err != nil {
		t.Fatal(err)
	}
	if err := backendlaunch.EnsureManagedDir(mPaths); err != nil {
		t.Fatal(err)
	}
	if _, err := l2config.Init(l2config.InitOptions{Isolation: l2config.IsolationDocker,
		Base:       mPaths.Dir,
		Workspaces: []string{projA},
	}); err != nil {
		t.Fatalf("l2config.Init: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	managed, err := backendlaunch.ConnectManaged(ctx, backendlaunch.ManagedConnectOptions{Root: projA, Binary: backendBin})
	if err != nil {
		t.Fatalf("升级 ConnectManaged 失败：%v", err)
	}
	t.Cleanup(func() {
		// 仅终止本测试受管后台进程
		for _, pid := range findBackendPIDsForHome(home) {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		_ = managed.Release()
	})
	if managed.InstanceID == st1.InstanceID {
		t.Fatalf("升级后的受管实例必须与旧临时实例独立：%s", managed.InstanceID)
	}
	// 在受管后台 M 上写入新议题
	var applyOut uiprotocol.BoardOut
	if err := managed.Client.Call(ctx, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		CommandID:                 "cmd-2p-managed-topic",
		ExpectedBackendInstanceID: managed.InstanceID,
		Action:                    "create_topic",
		Title:                     "双进程升级后议题",
	}, &applyOut); err != nil {
		t.Fatalf("受管实例 M 写议题失败：%v", err)
	}
	// 通知仍连在旧临时后台 E 上的进程 2 刷新看板 -> 必须未报错且立即看到 M 写入的新议题！
	_ = os.WriteFile(ref2Path, []byte("refresh"), 0o600)
	ref2 := waitJSONStatus(t, ref2OutPath, done2Sig, "旧临时端进程2刷新")
	if ref2.Error != "" || !strings.Contains(strings.Join(ref2.BoardTopics, ","), "双进程升级后议题") {
		t.Fatalf("升级后旧临时端必须能继续刷新并看到有效状态：%+v", ref2)
	}

	// 新启动的默认 teda 进程必须直接接入受管实例 M
	stAfterPath := filepath.Join(ctrlDir, "stAfter.json")
	_, doneAfter, _ := startHelperSubproc(t, baseEnv,
		"TEDA_2P_ROLE=tui", "TEDA_2P_ROOT="+projA, "TEDA_2P_STATUS="+stAfterPath,
	)
	doneAfterSig := make(chan struct{})
	go func() { <-doneAfter; close(doneAfterSig) }()
	stAfter := waitJSONStatus(t, stAfterPath, doneAfterSig, "升级后新开TUI")
	if stAfter.Error != "" || stAfter.InstanceID != managed.InstanceID {
		t.Fatalf("升级后新开默认 teda 必须接入受管实例 %s，实际 %+v", managed.InstanceID, stAfter)
	}

	// 5. 释放旧临时后台 E 的最后持有者进程 2 -> E 必须优雅退出并清理 ephemeral 目录，M 保持存活！
	_ = os.WriteFile(rel2Path, []byte("done"), 0o600)
	<-done2Sig
	ephemPaths, err := backendlaunch.LocateSharedEphemeral(projA)
	if err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ephemPaths.DiscoveryPath); os.IsNotExist(err) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, err := os.Stat(ephemPaths.DiscoveryPath); !os.IsNotExist(err) {
		t.Fatalf("旧临时后台最后持有者退出后应清理发现文件：%v", err)
	}
	// 受管实例 M 仍健康可查
	var mBoard uiprotocol.BoardOut
	if err := managed.Client.Call(ctx, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{}, &mBoard); err != nil {
		t.Fatalf("旧临时后台退出后受管后台 M 必须继续存活：%v", err)
	}

	// 6. 验证 inspect 保留自有 --parent-control 语义（不写入新工程 ephemeral 目录）
	inspectProj := t.TempDir()
	inspectPaths, err := backendlaunch.LocateSharedEphemeral(inspectProj)
	if err != nil {
		t.Fatal(err)
	}
	chdir(t, inspectProj)
	if err := runConnected("", "", func(client *uiclient.Client, caps uiprotocol.CapabilitiesOut) error {
		if caps.InstanceID == "" {
			return errors.New("missing instance")
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect 自动模式 runConnected 失败：%v", err)
	}
	if _, err := os.Stat(inspectPaths.DiscoveryPath); !os.IsNotExist(err) {
		t.Fatalf("inspect 自动模式绝不应创建共享发现文件：%s", inspectPaths.DiscoveryPath)
	}

	// 7. 验证显式 --backend-config 保留原语义：即使其他工程存在共享临时后台，仍严格连接指定 connection.json
	stExpPath := filepath.Join(ctrlDir, "stExplicit.json")
	_, doneExp, outExp := startHelperSubproc(t, baseEnv,
		"TEDA_2P_ROLE=tui", "TEDA_2P_ROOT="+inspectProj, "TEDA_2P_STATUS="+stExpPath,
		"TEDA_2P_ARGS=--backend-config "+mPaths.ConnectionPath,
	)
	doneExpSig := make(chan struct{})
	go func() { <-doneExp; close(doneExpSig) }()
	stExp := waitJSONStatus(t, stExpPath, doneExpSig, "显式 --backend-config")
	<-doneExpSig
	if stExp.Error != "" || stExp.InstanceID != managed.InstanceID {
		t.Fatalf("--backend-config 必须严格连接指定共享后台 %s，实际 %+v out=%s", managed.InstanceID, stExp, outExp.String())
	}
	if _, err := os.Stat(inspectPaths.DiscoveryPath); !os.IsNotExist(err) {
		t.Fatalf("--backend-config 不得在当前未登记目录创建共享临时发现文件：%s", inspectPaths.DiscoveryPath)
	}
}
