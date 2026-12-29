//go:build linux

package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"teda/internal/interaction"
	"teda/internal/interaction/desktop"
	"teda/internal/uiprotocol"
)

const realDesktopGTKFixtureScript = `
import ctypes
import json
import os
import sys
import threading
import gi

gi.require_version("Gtk", "3.0")
gi.require_version("GdkX11", "3.0")
from gi.repository import Gtk, GdkX11, GLib

cfg = json.loads(sys.argv[1])
title = cfg["title"]
pos_x = int(cfg["x"])
pos_y = int(cfg["y"])
width = int(cfg["width"])
height = int(cfg["height"])

x11 = ctypes.CDLL("libX11.so.6")
x11.XOpenDisplay.argtypes = [ctypes.c_char_p]
x11.XOpenDisplay.restype = ctypes.c_void_p
x11.XRaiseWindow.argtypes = [ctypes.c_void_p, ctypes.c_ulong]
x11.XSetInputFocus.argtypes = [ctypes.c_void_p, ctypes.c_ulong, ctypes.c_int, ctypes.c_ulong]
x11.XSync.argtypes = [ctypes.c_void_p, ctypes.c_int]
dpy = x11.XOpenDisplay(os.environ.get("DISPLAY", "").encode("utf-8"))

state = {"win": None, "status": None, "entry": None, "pw": None, "clicks": 0, "xid": 0}

def build_window(win_title, x, y):
    win = Gtk.Window(title=win_title)
    win.set_wmclass("teda-draft-fixture", "TedaDraftFixture")
    win.set_default_size(width, height)
    win.move(x, y)

    box = Gtk.Box(orientation=Gtk.Orientation.VERTICAL, spacing=6)
    win.add(box)

    status = Gtk.Label(label="ready")
    status.get_accessible().set_name("status-label")
    box.pack_start(status, False, False, 0)

    entry = Gtk.Entry()
    entry.get_accessible().set_name("draft-input")
    box.pack_start(entry, False, False, 0)

    pw = Gtk.Entry()
    pw.set_visibility(False)
    pw.set_text("TOP-SECRET-999")
    pw.get_accessible().set_name("secret-password")
    box.pack_start(pw, False, False, 0)

    btn = Gtk.Button(label="Apply Draft")
    btn.get_accessible().set_name("apply-button")
    def on_click(_):
        state["clicks"] += 1
        status.set_text("applied:" + entry.get_text())
    btn.connect("clicked", on_click)
    box.pack_start(btn, False, False, 0)

    mystery = Gtk.DrawingArea()
    mystery.set_size_request(120, 24)
    mystery.get_accessible().set_name("mystery-widget")
    box.pack_start(mystery, False, False, 0)

    win.show_all()
    win.move(x, y)
    state["win"] = win
    state["status"] = status
    state["entry"] = entry
    state["pw"] = pw
    return win

def emit(obj):
    sys.stdout.write(json.dumps(obj, ensure_ascii=False) + "\n")
    sys.stdout.flush()

def snapshot():
    w = state["win"]
    xid = w.get_window().get_xid() if (w and w.get_window()) else 0
    state["xid"] = xid
    return {
        "pid": os.getpid(),
        "xid": hex(xid) if xid else "",
        "title": w.get_title() if w else "",
        "draft_text": state["entry"].get_text() if state["entry"] else "",
        "status_text": state["status"].get_text() if state["status"] else "",
        "click_count": state["clicks"],
    }

build_window(title, pos_x, pos_y)

def announce_ready():
    if state["win"] and state["win"].get_window():
        emit({"event": "ready", **snapshot()})
        return False
    return True

GLib.idle_add(announce_ready)

def handle_cmd(cmd):
    op = cmd.get("op")
    rid = cmd.get("id", 0)
    if op == "state":
        emit({"id": rid, "ok": True, **snapshot()})
    elif op == "focus":
        xid = state["win"].get_window().get_xid()
        x11.XRaiseWindow(dpy, xid)
        x11.XSetInputFocus(dpy, xid, 2, 0)
        x11.XSync(dpy, 0)
        emit({"id": rid, "ok": True, **snapshot()})
    elif op == "raise":
        xid = state["win"].get_window().get_xid()
        x11.XRaiseWindow(dpy, xid)
        x11.XSync(dpy, 0)
        emit({"id": rid, "ok": True, **snapshot()})
    elif op == "move":
        nx = int(cmd.get("x", pos_x))
        ny = int(cmd.get("y", pos_y))
        state["win"].move(nx, ny)
        x11.XSync(dpy, 0)
        emit({"id": rid, "ok": True, **snapshot()})
    elif op == "rebuild":
        old = state["win"]
        if old is not None:
            old.destroy()
        build_window(cmd.get("title", title), int(cmd.get("x", pos_x)), int(cmd.get("y", pos_y)))
        def wait_new():
            if state["win"] and state["win"].get_window():
                x11.XSync(dpy, 0)
                emit({"id": rid, "ok": True, **snapshot()})
                return False
            return True
        GLib.idle_add(wait_new)
    elif op == "quit":
        emit({"id": rid, "ok": True})
        Gtk.main_quit()
    return False

def stdin_loop():
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            cmd = json.loads(line)
        except Exception:
            continue
        GLib.idle_add(handle_cmd, cmd)

t = threading.Thread(target=stdin_loop, daemon=True)
t.start()
Gtk.main()
`

type syncCappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *syncCappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *syncCappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// unsetDesktopHostEnvForTest 彻底移除宿主桌面环境变量（unset 而非仅置空），
// 确保整个测试进程与子进程绝不接触真实用户桌面或系统 DBus。
func unsetDesktopHostEnvForTest(t *testing.T) {
	t.Helper()
	keys := []string{
		"DISPLAY",
		"WAYLAND_DISPLAY",
		"DBUS_SESSION_BUS_ADDRESS",
		"AT_SPI_BUS_ADDRESS",
		"XDG_SESSION_TYPE",
		"XAUTHORITY",
	}
	type savedEnv struct {
		val string
		ok  bool
	}
	prev := make(map[string]savedEnv, len(keys))
	for _, k := range keys {
		v, ok := os.LookupEnv(k)
		prev[k] = savedEnv{val: v, ok: ok}
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("os.Unsetenv(%s): %v", k, err)
		}
	}
	t.Cleanup(func() {
		for _, k := range keys {
			if p := prev[k]; p.ok {
				_ = os.Setenv(k, p.val)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	})
	for _, k := range []string{"DISPLAY", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS", "AT_SPI_BUS_ADDRESS"} {
		if _, exists := os.LookupEnv(k); exists {
			t.Fatalf("环境变量 %s 必须处于 unset 状态", k)
		}
	}
}

type isolatedBackendDesktopEnv struct {
	t         *testing.T
	tmpDir    string
	display   string
	dbusAddr  string
	atspiAddr string
	baseEnv   []string
	procs     []*exec.Cmd
}

func startIsolatedBackendDesktopEnv(t *testing.T) *isolatedBackendDesktopEnv {
	t.Helper()
	unsetDesktopHostEnvForTest(t)

	for _, bin := range []string{"Xvfb", "dbus-daemon", "python3"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("跳过隔离 Xvfb 后台实测：缺少依赖 %s (%v)", bin, err)
		}
	}
	registryd := "/usr/libexec/at-spi2-registryd"
	if _, err := os.Stat(registryd); err != nil {
		t.Skipf("跳过隔离 Xvfb 后台实测：缺少 %s (%v)", registryd, err)
	}
	chk := exec.Command("python3", "-I", "-B", "-c",
		`import gi; gi.require_version("Gtk","3.0"); gi.require_version("Atspi","2.0"); gi.require_version("GdkX11","3.0")`)
	chk.Env = []string{"PATH=/usr/bin:/bin"}
	if out, err := chk.CombinedOutput(); err != nil {
		t.Skipf("跳过隔离 Xvfb 后台实测：缺少 Python GTK3/AT-SPI 绑定: %v (%s)", err, string(out))
	}

	tmpDir := t.TempDir()
	// Unix 套接字路径有长度上限。仅把两条总线置于短路径的私有目录，其他夹具文件仍跟随 TMPDIR。
	busDir, err := os.MkdirTemp("/tmp", "teda-bus-")
	if err != nil {
		t.Fatalf("create private D-Bus socket directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(busDir); err != nil {
			t.Errorf("remove private D-Bus socket directory: %v", err)
		}
	})
	env := &isolatedBackendDesktopEnv{t: t, tmpDir: tmpDir}
	t.Cleanup(env.cleanup)

	// 1. 独立 Xvfb -displayfd（绝不触碰真实桌面或开放 TCP）
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	xvfb := exec.Command("Xvfb", "-displayfd", "3", "-screen", "0", "1024x768x24", "-nolisten", "tcp", "-noreset")
	xvfb.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + tmpDir, "XDG_RUNTIME_DIR=" + tmpDir}
	xvfb.ExtraFiles = []*os.File{wPipe}
	xvfb.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := xvfb.Start(); err != nil {
		_ = rPipe.Close()
		_ = wPipe.Close()
		t.Fatalf("start Xvfb: %v", err)
	}
	env.procs = append(env.procs, xvfb)
	_ = wPipe.Close()

	dispLine, err := readLineWithTimeoutDesktop(bufio.NewReader(rPipe), 5*time.Second)
	_ = rPipe.Close()
	if err != nil || strings.TrimSpace(dispLine) == "" {
		t.Fatalf("read Xvfb displayfd: line=%q err=%v", dispLine, err)
	}
	env.display = ":" + strings.TrimSpace(dispLine)

	// 2. 两条无系统服务的独立 DBus（session + atspi）
	dbusSock := filepath.Join(busDir, "session.bus")
	atspiSock := filepath.Join(busDir, "atspi.bus")
	env.dbusAddr = "unix:path=" + dbusSock
	env.atspiAddr = "unix:path=" + atspiSock

	for i, addr := range []string{env.dbusAddr, env.atspiAddr} {
		confPath := filepath.Join(tmpDir, fmt.Sprintf("dbus-%d.conf", i))
		confXML := fmt.Sprintf(`<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>session</type>
  <listen>%s</listen>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
  </policy>
</busconfig>
`, addr)
		if err := os.WriteFile(confPath, []byte(confXML), 0o600); err != nil {
			t.Fatalf("write dbus conf: %v", err)
		}
		cmd := exec.Command("dbus-daemon", "--config-file="+confPath, "--nofork", "--nopidfile")
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + tmpDir, "XDG_RUNTIME_DIR=" + tmpDir, "GIO_USE_VFS=local", "GVFS_DISABLE_FUSE=1"}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start dbus-daemon (%s): %v", addr, err)
		}
		env.procs = append(env.procs, cmd)
	}
	for _, sock := range []string{dbusSock, atspiSock} {
		if !waitForFileDesktop(sock, 3*time.Second) {
			t.Fatalf("dbus socket %s did not appear in time", sock)
		}
	}

	env.baseEnv = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + tmpDir,
		"XDG_RUNTIME_DIR=" + tmpDir,
		"DISPLAY=" + env.display,
		"GDK_BACKEND=x11",
		"DBUS_SESSION_BUS_ADDRESS=" + env.dbusAddr,
		"AT_SPI_BUS_ADDRESS=" + env.atspiAddr,
		"NO_AT_BRIDGE=0",
		"GTK_A11Y=atspi",
		"GIO_USE_VFS=local",
		"GVFS_DISABLE_FUSE=1",
		"LC_ALL=C.UTF-8",
	}

	// 3. 隔离 AT-SPI registryd
	reg := exec.Command(registryd, "--dbus-name=org.a11y.atspi.Registry")
	reg.Env = env.baseEnv
	reg.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := reg.Start(); err != nil {
		t.Fatalf("start at-spi2-registryd: %v", err)
	}
	env.procs = append(env.procs, reg)
	time.Sleep(250 * time.Millisecond)

	return env
}

func (e *isolatedBackendDesktopEnv) sessionConfig() desktop.SessionConfig {
	sess := desktop.ExplicitX11Session(e.display, e.dbusAddr, e.atspiAddr, true)
	sess.WorkDir = e.tmpDir
	return sess
}

func (e *isolatedBackendDesktopEnv) cleanup() {
	for i := len(e.procs) - 1; i >= 0; i-- {
		p := e.procs[i]
		if p == nil || p.Process == nil {
			continue
		}
		pid := p.Process.Pid
		done := make(chan struct{})
		go func(cmd *exec.Cmd) {
			_ = cmd.Wait()
			close(done)
		}(p)
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(300 * time.Millisecond):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			<-done
		}
		if !waitForPIDGoneDesktop(pid, 2*time.Second) {
			e.t.Errorf("隔离桌面子进程 PID=%d 在测试清理后仍未退出", pid)
		}
	}
}

type backendGTKFixtureWindow struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	pid    int
	xid    string
	seq    int
}

type backendGTKFixtureState struct {
	ID         int    `json:"id"`
	OK         bool   `json:"ok"`
	PID        int    `json:"pid"`
	XID        string `json:"xid"`
	Title      string `json:"title"`
	DraftText  string `json:"draft_text"`
	StatusText string `json:"status_text"`
	ClickCount int    `json:"click_count"`
}

func (e *isolatedBackendDesktopEnv) spawnGTKWindow(title string, x, y, w, h int) *backendGTKFixtureWindow {
	e.t.Helper()
	cfgRaw, _ := json.Marshal(map[string]any{
		"title": title, "x": x, "y": y, "width": w, "height": h,
	})
	cmd := exec.Command("python3", "-I", "-B", "-u", "-c", realDesktopGTKFixtureScript, string(cfgRaw))
	cmd.Env = e.baseEnv
	cmd.Dir = e.tmpDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		e.t.Fatalf("fixture stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		e.t.Fatalf("fixture stdout pipe: %v", err)
	}
	stderrBuf := &syncCappedBuffer{max: 8192}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		e.t.Fatalf("start gtk fixture: %v", err)
	}
	e.procs = append(e.procs, cmd)

	reader := bufio.NewReader(stdout)
	line, err := readLineWithTimeoutDesktop(reader, 5*time.Second)
	if err != nil {
		e.t.Fatalf("wait gtk fixture ready: %v (stderr: %s)", err, stderrBuf.String())
	}
	var ready backendGTKFixtureState
	if err := json.Unmarshal([]byte(line), &ready); err != nil {
		e.t.Fatalf("parse gtk ready line %q: %v", line, err)
	}
	if ready.XID == "" || ready.PID <= 0 {
		e.t.Fatalf("invalid gtk ready state: %+v", ready)
	}
	normXID, err := desktop.NormalizeWindowID(ready.XID)
	if err != nil {
		e.t.Fatalf("normalize xid %q: %v", ready.XID, err)
	}
	return &backendGTKFixtureWindow{
		cmd:    cmd,
		stdin:  stdin,
		reader: reader,
		pid:    ready.PID,
		xid:    normXID,
	}
}

func (f *backendGTKFixtureWindow) call(t *testing.T, payload map[string]any) backendGTKFixtureState {
	t.Helper()
	f.seq++
	payload["id"] = f.seq
	raw, _ := json.Marshal(payload)
	if _, err := f.stdin.Write(append(raw, '\n')); err != nil {
		t.Fatalf("write fixture cmd: %v", err)
	}
	line, err := readLineWithTimeoutDesktop(f.reader, 5*time.Second)
	if err != nil {
		t.Fatalf("read fixture resp: %v", err)
	}
	var st backendGTKFixtureState
	if err := json.Unmarshal([]byte(line), &st); err != nil {
		t.Fatalf("parse fixture resp %q: %v", line, err)
	}
	if st.XID != "" {
		if norm, err := desktop.NormalizeWindowID(st.XID); err == nil {
			f.xid = norm
			st.XID = norm
		}
	}
	return st
}

func waitForFileDesktop(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(30 * time.Millisecond)
	}
	return false
}

func readLineWithTimeoutDesktop(r *bufio.Reader, timeout time.Duration) (string, error) {
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := r.ReadString('\n')
		ch <- res{strings.TrimSpace(s), err}
	}()
	select {
	case out := <-ch:
		return out.line, out.err
	case <-time.After(timeout):
		return "", fmt.Errorf("timeout after %s", timeout)
	}
}

func waitForPIDGoneDesktop(pid int, timeout time.Duration) bool {
	if pid <= 0 {
		return true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// TestInteractionRealDesktopServiceE2E 补齐 B11 T48 + B14 T58 后台原生装配独立验收：
// 在彻底 unset 宿主桌面环境变量、仅使用独立 Xvfb + 双独立无服务 DBus + AT-SPI + GTK3 虚构应用的隔离环境中，
// 经同一真实受管 backend.Service（零合成 desktop.Backend，使用真实 Linux X11/AT-SPI 工作子进程）
// 实测 ui.interaction.grant / propose（不手拼 context_id） / approve / evidence / revoke 全链路与全部安全边界及命令记账。
func TestInteractionRealDesktopServiceE2E(t *testing.T) {
	iso := startIsolatedBackendDesktopEnv(t)
	ctx := context.Background()

	win1 := iso.spawnGTKWindow("TEDA Draft Window", 40, 40, 420, 260)
	win2 := iso.spawnGTKWindow("TEDA Second Window", 520, 40, 420, 260)
	time.Sleep(350 * time.Millisecond)

	sess := iso.sessionConfig()
	h := newBuiltinDriverHarness(t, "", "", "ws-real-desktop-e2e", &BuiltinInteractionDriversConfig{
		Enabled:        true,
		DisableBrowser: true,
		Desktop: &BuiltinDesktopDriverConfig{
			Session:        &sess,
			CommandTimeout: 10 * time.Second,
			// Backend 故意留空，强制装配真实 Linux X11/AT-SPI 受限子进程驱动。
		},
	}, nil, "", nil)

	// 1. 核验真实桌面驱动已通过后台能力发现登记就绪。
	var caps uiprotocol.CapabilitiesOut
	if err := h.tui.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	if caps.Interaction == nil || !caps.Interaction.ExecutionAvailable || caps.Interaction.DriverCount != 1 {
		t.Fatalf("真实桌面驱动装配应就绪：%+v", caps.Interaction)
	}
	if drv := caps.Interaction.Drivers[0]; drv.ID != desktop.DefaultDriverID || drv.Kind != string(interaction.DriverDesktop) {
		t.Fatalf("桌面驱动元信息异常：%+v", drv)
	}

	goalID, rev := h.createGoal("B11 真实桌面窗口受控操作独立验收")
	expectedCtxID, err := DesktopWindowContextID(goalID, win1.xid)
	if err != nil {
		t.Fatalf("DesktopWindowContextID: %v", err)
	}

	// 2. 授权边界前置验证：模糊标题、错误 PID、错误 AppID 与未授权提案均被拒绝。
	_, err = h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-fuzzy-grt", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:              uiprotocol.InteractionTargetWindow,
			AppID:             "TedaDraftFixture",
			WindowTitlePrefix: "TEDA Draft",
		}},
		TTLSeconds: 300,
	})
	requireUIClientCode(t, err, uiprotocol.CodeInvalidArgument)

	_, err = h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-wrong-pid", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:      uiprotocol.InteractionTargetWindow,
			AppID:     "TedaDraftFixture",
			WindowID:  win1.xid,
			ProcessID: win1.pid + 50000,
		}},
		TTLSeconds: 300,
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	_, err = h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-wrong-app", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:      uiprotocol.InteractionTargetWindow,
			AppID:     "WrongDesktopApp",
			WindowID:  win1.xid,
			ProcessID: win1.pid,
		}},
		TTLSeconds: 300,
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	// 未绑定窗口直接提案必须拒绝，且失败命令不占用 command_id。
	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-reuse-after-fail", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target: uiprotocol.InteractionTargetRef{
			Kind:        uiprotocol.InteractionTargetWindow,
			AppID:       "TedaDraftFixture",
			WindowID:    win1.xid,
			ProcessID:   win1.pid,
			WindowTitle: "TEDA Draft Window",
		},
		Action:   uiprotocol.InteractionActionRead,
		Expected: uiprotocol.InteractionExpectedOutcome{Summary: "未授权不可提案"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	// 3. 经 Web 入口授予 observe（传 app_id、window_id、pid），验证命令记账（幂等重放 + 同 command_id 异参冲突）。
	grantObsArgs := uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-rd-grt-obs",
			ExpectedBackendInstanceID: h.svc.InstanceID(),
			GoalID:                    goalID,
		},
		ExpectedGoalRevision: rev,
		DriverID:             desktop.DefaultDriverID,
		Scopes:               []string{uiprotocol.InteractionScopeObserve},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:              uiprotocol.InteractionTargetWindow,
			AppID:             "TedaDraftFixture",
			WindowID:          win1.xid,
			ProcessID:         win1.pid,
			WindowTitlePrefix: "TEDA Draft",
		}},
		TTLSeconds: 600,
	}
	obsGrant := callWebOK[uiprotocol.InteractionGrantOut](h, uiprotocol.FuncInteractionGrant, grantObsArgs)
	if obsGrant.Replayed || obsGrant.Grant.Status != string(interaction.GrantActive) {
		t.Fatalf("Web 授予 observe 失败：%+v", obsGrant)
	}
	obsGrantReplay := callWebOK[uiprotocol.InteractionGrantOut](h, uiprotocol.FuncInteractionGrant, grantObsArgs)
	if !obsGrantReplay.Replayed || obsGrantReplay.Grant.GrantID != obsGrant.Grant.GrantID {
		t.Fatalf("同 command_id 重放授权应命中缓存：%+v", obsGrantReplay)
	}
	conflictGrantArgs := grantObsArgs
	conflictGrantArgs.TTLSeconds = 300
	if st, raw := h.callWebRaw(uiprotocol.FuncInteractionGrant, conflictGrantArgs); st != http.StatusConflict || rawProblemCode(t, raw) != uiprotocol.CodeConflict {
		t.Fatalf("同 command_id 异参授权应报 Conflict，实际 status=%d body=%s", st, raw)
	}

	dDrv := h.svc.driverHost().lookupDesktopDriver(desktop.DefaultDriverID)
	if dDrv == nil {
		t.Fatal("expected mounted real desktop.Driver")
	}
	workerPID := dDrv.WorkerPID()
	if workerPID <= 0 {
		t.Fatalf("expected active real Linux desktop worker subprocess PID > 0, got %d", workerPID)
	}

	getAfterGrant, err := h.tui.InteractionGet(ctx, uiprotocol.InteractionGetArgs{GoalID: goalID})
	if err != nil || len(getAfterGrant.BoundTargets) != 1 ||
		getAfterGrant.BoundTargets[0].ContextID != expectedCtxID ||
		getAfterGrant.BoundTargets[0].WindowID != win1.xid ||
		getAfterGrant.BoundTargets[0].ProcessID != win1.pid {
		t.Fatalf("InteractionGet BoundTargets 异常：%+v err=%v", getAfterGrant.BoundTargets, err)
	}

	// 4. Web 仅传 app_id、window_id、pid、window_title（不传 context_id）发起只读观察提案，
	// 复用先前失败的 command_id 验证失败不占位，并验证重放与冲突记账。
	readProposeArgs := uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-rd-reuse-after-fail",
			ExpectedBackendInstanceID: h.svc.InstanceID(),
			GoalID:                    goalID,
		},
		ExpectedGoalRevision: rev,
		DriverID:             desktop.DefaultDriverID,
		DriverVersion:        desktop.DefaultDriverVersion,
		Target: uiprotocol.InteractionTargetRef{
			Kind:        uiprotocol.InteractionTargetWindow,
			AppID:       "TedaDraftFixture",
			WindowID:    win1.xid,
			ProcessID:   win1.pid,
			WindowTitle: "TEDA Draft Window",
		},
		Action:   uiprotocol.InteractionActionRead,
		Expected: uiprotocol.InteractionExpectedOutcome{Summary: "只读观察窗口并获取安全当前控件引用"},
	}
	readProp := callWebOK[uiprotocol.InteractionProposeOut](h, uiprotocol.FuncInteractionPropose, readProposeArgs)
	if readProp.Replayed || readProp.Proposal.Target.ContextID != expectedCtxID || readProp.Proposal.Target.ProcessID != win1.pid {
		t.Fatalf("后台应自动派生精确 context_id=%s，实际：%+v", expectedCtxID, readProp)
	}
	readPropReplay := callWebOK[uiprotocol.InteractionProposeOut](h, uiprotocol.FuncInteractionPropose, readProposeArgs)
	if !readPropReplay.Replayed || readPropReplay.Proposal.ProposalID != readProp.Proposal.ProposalID {
		t.Fatalf("同 command_id 提案重放应命中缓存：%+v", readPropReplay)
	}
	conflictPropArgs := readProposeArgs
	conflictPropArgs.Expected.Summary = "篡改提案预期摘要"
	if st, raw := h.callWebRaw(uiprotocol.FuncInteractionPropose, conflictPropArgs); st != http.StatusConflict || rawProblemCode(t, raw) != uiprotocol.CodeConflict {
		t.Fatalf("同 command_id 异参提案应报 Conflict，实际 status=%d body=%s", st, raw)
	}

	// 跨端经 TUI 批准只读观察，同时校验批准命令幂等重放与冲突。
	aprReadArgs := uiprotocol.InteractionApproveArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-apr-read", GoalID: goalID},
		ProposalID:             readProp.Proposal.ProposalID,
		ExpectedGoalRevision:   rev,
		PresentationDigest:     readProp.Proposal.PresentationDigest,
		Reason:                 "确认只读观察目标窗口",
	}
	aprRead, err := h.tui.InteractionApprove(ctx, aprReadArgs)
	if err != nil || aprRead.Replayed || !aprRead.Dispatched {
		t.Fatalf("approve read failed: out=%+v err=%v", aprRead, err)
	}
	aprReadReplay, err := h.tui.InteractionApprove(ctx, aprReadArgs)
	if err != nil || !aprReadReplay.Replayed || aprReadReplay.Approval.ApprovalID != aprRead.Approval.ApprovalID {
		t.Fatalf("approve replay failed: out=%+v err=%v", aprReadReplay, err)
	}
	conflictAprArgs := aprReadArgs
	conflictAprArgs.Reason = "不同理由冲突"
	_, err = h.tui.InteractionApprove(ctx, conflictAprArgs)
	requireUIClientCode(t, err, uiprotocol.CodeConflict)

	readRec := waitReceiptTerminal(t, h.tui, goalID, readProp.Proposal.ProposalID, 15*time.Second)
	if readRec.Status != string(interaction.ReceiptSucceeded) || readRec.EffectStatus != string(interaction.EffectConfirmed) ||
		readRec.DriverReceiptID == "" || len(readRec.AfterEvidence) == 0 {
		t.Fatalf("只读观察应返回可信成功回执：%+v", readRec)
	}

	// 读取私有观察证据，获取真实安全的当前控件引用，且密码框正文与敏感控件绝不暴露。
	readEv, err := h.tui.InteractionEvidence(ctx, uiprotocol.InteractionEvidenceArgs{
		GoalID:     goalID,
		EvidenceID: readRec.AfterEvidence[0].EvidenceID,
	})
	if err != nil || readEv.Encoding != uiprotocol.InteractionEvidenceEncodingUTF8 {
		t.Fatalf("读取只读观察证据失败：out=%+v err=%v", readEv, err)
	}
	if strings.Contains(readEv.Text, "TOP-SECRET-999") || strings.Contains(readEv.Text, "secret-password") {
		t.Fatalf("密码框正文或敏感控件泄露至观察证据：%s", readEv.Text)
	}
	var draftCtrl, applyBtnCtrl, statusLabelCtrl uiprotocol.InteractionControlRef
	for _, sc := range readEv.SafeControls {
		if sc.Sensitive || sc.Label == "secret-password" || sc.Label == "mystery-widget" {
			t.Fatalf("SafeControls 不得包含敏感或非安全控件：%+v", sc)
		}
		switch sc.Label {
		case "draft-input":
			draftCtrl = sc
		case "apply-button":
			applyBtnCtrl = sc
		case "status-label":
			statusLabelCtrl = sc
		}
	}
	if draftCtrl.ControlID == "" || applyBtnCtrl.ControlID == "" || statusLabelCtrl.ControlID == "" {
		t.Fatalf("未从真实 GTK 只读观察中获得完整安全控件引用：safe_controls=%+v text=%s", readEv.SafeControls, readEv.Text)
	}

	// 校验 MCP ActionToolHost 提案也能在不手拼 context_id 时从受信绑定派生并拒绝未授 scope。
	toolHost, err := h.svc.ActionToolHost()
	if err != nil {
		t.Fatalf("ActionToolHost: %v", err)
	}
	mcpReadProp, err := toolHost.Propose(ctx, ActionToolCaller{ClientID: "mcp-real-desk"}, ActionToolProposeInput{
		GoalID:        goalID,
		GoalRevision:  rev,
		RunID:         "run-rd-1",
		StepID:        "step-rd-1",
		DriverID:      desktop.DefaultDriverID,
		DriverVersion: desktop.DefaultDriverVersion,
		Target: interaction.TargetRef{
			Kind:        interaction.TargetWindow,
			AppID:       "TedaDraftFixture",
			WindowID:    win1.xid,
			ProcessID:   win1.pid,
			WindowTitle: "TEDA Draft Window",
		},
		Control:  interaction.ControlRef{ControlID: statusLabelCtrl.ControlID, Role: statusLabelCtrl.Role},
		Action:   interaction.ActionRead,
		Expected: interaction.ExpectedOutcome{Summary: "MCP 只读状态标签"},
	})
	if err != nil || mcpReadProp.Target.ContextID != expectedCtxID {
		t.Fatalf("MCP 桌面提案应派生精确 context_id=%s，实际 prop=%+v err=%v", expectedCtxID, mcpReadProp, err)
	}

	// 5. 独立授权边界与伪造/不一致拒绝（当前仅 observe 生效）。
	win1NoCtx := uiprotocol.InteractionTargetRef{
		Kind:        uiprotocol.InteractionTargetWindow,
		AppID:       "TedaDraftFixture",
		WindowID:    win1.xid,
		ProcessID:   win1.pid,
		WindowTitle: "TEDA Draft Window",
	}
	for _, tc := range []struct {
		name     string
		target   uiprotocol.InteractionTargetRef
		ctrl     uiprotocol.InteractionControlRef
		action   string
		params   uiprotocol.InteractionActionParams
		wantCode string
	}{
		{
			name:     "no_screenshot_scope",
			target:   win1NoCtx,
			action:   uiprotocol.InteractionActionScreenshot,
			params:   uiprotocol.InteractionActionParams{Region: &uiprotocol.InteractionRegion{X: 0, Y: 0, Width: 100, Height: 60}},
			wantCode: uiprotocol.CodeAccessDenied,
		},
		{
			name:     "no_interact_scope",
			target:   win1NoCtx,
			ctrl:     draftCtrl,
			action:   uiprotocol.InteractionActionInput,
			params:   uiprotocol.InteractionActionParams{Text: "blocked-no-scope", ClearFirst: true},
			wantCode: uiprotocol.CodeAccessDenied,
		},
		{
			name: "forged_context_id",
			target: uiprotocol.InteractionTargetRef{
				Kind:      uiprotocol.InteractionTargetWindow,
				ContextID: "win:forged-goal:" + win1.xid,
				AppID:     "TedaDraftFixture",
				WindowID:  win1.xid,
				ProcessID: win1.pid,
			},
			action:   uiprotocol.InteractionActionRead,
			wantCode: uiprotocol.CodeAccessDenied,
		},
		{
			name: "unbound_second_window",
			target: uiprotocol.InteractionTargetRef{
				Kind:        uiprotocol.InteractionTargetWindow,
				AppID:       "TedaDraftFixture",
				WindowID:    win2.xid,
				ProcessID:   win2.pid,
				WindowTitle: "TEDA Second Window",
			},
			action:   uiprotocol.InteractionActionRead,
			wantCode: uiprotocol.CodeAccessDenied,
		},
		{
			name: "mismatched_pid",
			target: uiprotocol.InteractionTargetRef{
				Kind:      uiprotocol.InteractionTargetWindow,
				AppID:     "TedaDraftFixture",
				WindowID:  win1.xid,
				ProcessID: win2.pid,
			},
			action:   uiprotocol.InteractionActionRead,
			wantCode: uiprotocol.CodeAccessDenied,
		},
		{
			name: "mismatched_window_title",
			target: uiprotocol.InteractionTargetRef{
				Kind:        uiprotocol.InteractionTargetWindow,
				AppID:       "TedaDraftFixture",
				WindowID:    win1.xid,
				ProcessID:   win1.pid,
				WindowTitle: "TEDA Second Window",
			},
			action:   uiprotocol.InteractionActionRead,
			wantCode: uiprotocol.CodeAccessDenied,
		},
		{
			name: "fuzzy_partial_title_mismatch",
			target: uiprotocol.InteractionTargetRef{
				Kind:        uiprotocol.InteractionTargetWindow,
				AppID:       "TedaDraftFixture",
				WindowID:    win1.xid,
				ProcessID:   win1.pid,
				WindowTitle: "TEDA",
			},
			action:   uiprotocol.InteractionActionRead,
			wantCode: uiprotocol.CodeAccessDenied,
		},
		{
			name: "fuzzy_title_only",
			target: uiprotocol.InteractionTargetRef{
				Kind:        uiprotocol.InteractionTargetWindow,
				AppID:       "TedaDraftFixture",
				WindowTitle: "TEDA Draft Window",
			},
			action:   uiprotocol.InteractionActionRead,
			wantCode: uiprotocol.CodeInvalidArgument,
		},
	} {
		_, err := h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
			InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-bnd-" + tc.name, GoalID: goalID},
			ExpectedGoalRevision:   rev,
			DriverID:               desktop.DefaultDriverID,
			DriverVersion:          desktop.DefaultDriverVersion,
			Target:                 tc.target,
			Control:                tc.ctrl,
			Action:                 tc.action,
			Params:                 tc.params,
			Expected:               uiprotocol.InteractionExpectedOutcome{Summary: tc.name},
		})
		requireUIClientCode(t, err, tc.wantCode)
	}

	// Web 表单从授权预填精确 window_title_prefix（"TEDA Draft"）且省略 context_id 时可正常派生提案。
	prefillProp := callWebOK[uiprotocol.InteractionProposeOut](h, uiprotocol.FuncInteractionPropose, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-rd-prefill-prefix",
			ExpectedBackendInstanceID: h.svc.InstanceID(),
			GoalID:                    goalID,
		},
		ExpectedGoalRevision: rev,
		DriverID:             desktop.DefaultDriverID,
		DriverVersion:        desktop.DefaultDriverVersion,
		Target: uiprotocol.InteractionTargetRef{
			Kind:        uiprotocol.InteractionTargetWindow,
			AppID:       "TedaDraftFixture",
			WindowID:    win1.xid,
			ProcessID:   win1.pid,
			WindowTitle: "TEDA Draft",
		},
		Action:   uiprotocol.InteractionActionRead,
		Expected: uiprotocol.InteractionExpectedOutcome{Summary: "Web 预填标题前缀派生验证"},
	})
	if prefillProp.Proposal.Target.ContextID != expectedCtxID || prefillProp.Proposal.Target.WindowTitle != "TEDA Draft Window" {
		t.Fatalf("预填标题前缀提案应冻结规范实测标题与派生上下文：%+v", prefillProp.Proposal.Target)
	}

	// 跨目标隔离：第二目标禁止绑定或复用第一目标已绑定的原生窗口。
	goal2ID, rev2 := h.createGoal("第二目标跨目标隔离验证")
	_, err = h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-cross-grt", GoalID: goal2ID},
		ExpectedGoalRevision:   rev2,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:      uiprotocol.InteractionTargetWindow,
			AppID:     "TedaDraftFixture",
			WindowID:  win1.xid,
			ProcessID: win1.pid,
		}},
		TTLSeconds: 300,
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)
	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-cross-prp", GoalID: goal2ID},
		ExpectedGoalRevision:   rev2,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target: uiprotocol.InteractionTargetRef{
			Kind:      uiprotocol.InteractionTargetWindow,
			ContextID: expectedCtxID,
			AppID:     "TedaDraftFixture",
			WindowID:  win1.xid,
			ProcessID: win1.pid,
		},
		Action:   uiprotocol.InteractionActionRead,
		Expected: uiprotocol.InteractionExpectedOutcome{Summary: "跨目标提案必须被拒"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	// 辅助执行函数：Web 提案（不传 context_id）+ TUI 批准 + 等待可信终态回执。
	execDesktop := func(prefix string, curRev uint64, target uiprotocol.InteractionTargetRef, ctrl uiprotocol.InteractionControlRef, action string, params uiprotocol.InteractionActionParams, expected uiprotocol.InteractionExpectedOutcome) uiprotocol.InteractionReceipt {
		t.Helper()
		p := callWebOK[uiprotocol.InteractionProposeOut](h, uiprotocol.FuncInteractionPropose, uiprotocol.InteractionProposeArgs{
			InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
				CommandID:                 prefix + "-prp",
				ExpectedBackendInstanceID: h.svc.InstanceID(),
				GoalID:                    goalID,
			},
			ExpectedGoalRevision: curRev,
			DriverID:             desktop.DefaultDriverID,
			DriverVersion:        desktop.DefaultDriverVersion,
			Target:               target,
			Control:              ctrl,
			Action:               action,
			Params:               params,
			Expected:             expected,
		})
		if p.Proposal.Target.ContextID == "" {
			t.Fatalf("%s 提案必须自动派生 context_id：%+v", prefix, p.Proposal.Target)
		}
		apr, err := h.tui.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
			InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: prefix + "-apr", GoalID: goalID},
			ProposalID:             p.Proposal.ProposalID,
			ExpectedGoalRevision:   curRev,
			PresentationDigest:     p.Proposal.PresentationDigest,
		})
		if err != nil || !apr.Dispatched {
			t.Fatalf("%s approve failed: out=%+v err=%v", prefix, apr, err)
		}
		return waitReceiptTerminal(t, h.tui, goalID, p.Proposal.ProposalID, 15*time.Second)
	}

	// 禁止读取剪贴板（执行前返回明确失败且 NotApplied）。
	clipRec := execDesktop("cmd-rd-clip", rev, win1NoCtx, uiprotocol.InteractionControlRef{},
		uiprotocol.InteractionActionRead,
		uiprotocol.InteractionActionParams{Attribute: "clipboard"},
		uiprotocol.InteractionExpectedOutcome{Summary: "拒绝读取剪贴板"})
	if clipRec.Status != string(interaction.ReceiptFailed) || clipRec.EffectStatus != string(interaction.EffectNotApplied) {
		t.Fatalf("读取剪贴板必须失败且未生效：%+v", clipRec)
	}

	// 6. 授予独立 screenshot 权限：实测窗口局部截图、越界/全屏拦截与遮挡拦截。
	shotGrant, err := h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-grt-shot", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeScreenshot},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:      uiprotocol.InteractionTargetWindow,
			AppID:     "TedaDraftFixture",
			WindowID:  win1.xid,
			ProcessID: win1.pid,
		}},
		TTLSeconds: 600,
	})
	if err != nil {
		t.Fatalf("grant screenshot: %v", err)
	}

	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-fullscr", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 win1NoCtx,
		Action:                 uiprotocol.InteractionActionScreenshot,
		Params:                 uiprotocol.InteractionActionParams{FullScreen: true},
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "禁止全屏截图"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-oob-shot", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 win1NoCtx,
		Action:                 uiprotocol.InteractionActionScreenshot,
		Params:                 uiprotocol.InteractionActionParams{Region: &uiprotocol.InteractionRegion{X: 0, Y: 0, Width: 2000, Height: 1200}},
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "禁止越出窗口截图"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	shotRec := execDesktop("cmd-rd-shot", rev, win1NoCtx, uiprotocol.InteractionControlRef{},
		uiprotocol.InteractionActionScreenshot,
		uiprotocol.InteractionActionParams{Region: &uiprotocol.InteractionRegion{X: 12, Y: 12, Width: 180, Height: 90}},
		uiprotocol.InteractionExpectedOutcome{Summary: "截取窗口局部区域"})
	if shotRec.Status != string(interaction.ReceiptSucceeded) || shotRec.EffectStatus != string(interaction.EffectConfirmed) {
		t.Fatalf("局部截图执行失败：%+v", shotRec)
	}
	shotEvID := ""
	for _, ev := range shotRec.AfterEvidence {
		if ev.Kind == string(interaction.EvidenceScreenshot) {
			shotEvID = ev.EvidenceID
			break
		}
	}
	if shotEvID == "" {
		t.Fatalf("局部截图回执缺少 screenshot 证据：%+v", shotRec.AfterEvidence)
	}
	shotEv, err := h.tui.InteractionEvidence(ctx, uiprotocol.InteractionEvidenceArgs{GoalID: goalID, EvidenceID: shotEvID})
	if err != nil || shotEv.Encoding != uiprotocol.InteractionEvidenceEncodingBase64 {
		t.Fatalf("读取局部截图证据失败：out=%+v err=%v", shotEv, err)
	}
	pngBytes, err := base64.StdEncoding.DecodeString(shotEv.ContentBase64)
	if err != nil {
		t.Fatalf("decode screenshot base64: %v", err)
	}
	pngCfg, err := png.DecodeConfig(bytes.NewReader(pngBytes))
	if err != nil || pngCfg.Width != 180 || pngCfg.Height != 90 {
		t.Fatalf("局部截图 PNG 尺寸不符：err=%v got=%dx%d want=180x90", err, pngCfg.Width, pngCfg.Height)
	}

	// 窗口遮挡（win2 移至 win1 上方并置顶）必须拒绝局部截图。
	win2.call(t, map[string]any{"op": "move", "x": 60, "y": 60})
	win2.call(t, map[string]any{"op": "raise"})
	time.Sleep(120 * time.Millisecond)
	occShotProp := callWebOK[uiprotocol.InteractionProposeOut](h, uiprotocol.FuncInteractionPropose, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-rd-occ-shot-prp",
			ExpectedBackendInstanceID: h.svc.InstanceID(),
			GoalID:                    goalID,
		},
		ExpectedGoalRevision: rev,
		DriverID:             desktop.DefaultDriverID,
		DriverVersion:        desktop.DefaultDriverVersion,
		Target:               win1NoCtx,
		Action:               uiprotocol.InteractionActionScreenshot,
		Params:               uiprotocol.InteractionActionParams{Region: &uiprotocol.InteractionRegion{X: 12, Y: 12, Width: 180, Height: 90}},
		Expected:             uiprotocol.InteractionExpectedOutcome{Summary: "遮挡拒绝截图"},
	})
	_, err = h.tui.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-occ-shot-apr", GoalID: goalID},
		ProposalID:             occShotProp.Proposal.ProposalID,
		ExpectedGoalRevision:   rev,
		PresentationDigest:     occShotProp.Proposal.PresentationDigest,
	})
	requireUIClientCode(t, err, uiprotocol.CodeRevisionMismatch)
	win2.call(t, map[string]any{"op": "move", "x": 520, "y": 40})
	time.Sleep(80 * time.Millisecond)

	// 7. 授予独立 interact 权限：受控输入、点击应用、实测回读与原生 GTK 状态验证，拦截敏感/未知控件与凭据特征。
	intGrant, err := h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-grt-int", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeInteract},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:      uiprotocol.InteractionTargetWindow,
			AppID:     "TedaDraftFixture",
			WindowID:  win1.xid,
			ProcessID: win1.pid,
		}},
		TTLSeconds: 600,
	})
	if err != nil {
		t.Fatalf("grant interact: %v", err)
	}

	// 拒绝密码框输入、疑似凭据明文输入与盲打。
	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-pw-input", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 win1NoCtx,
		Control:                uiprotocol.InteractionControlRef{ControlID: "atspi:0/2:password-text", Label: "secret-password"},
		Action:                 uiprotocol.InteractionActionInput,
		Params:                 uiprotocol.InteractionActionParams{Text: "not-allowed"},
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "拒绝密码框输入"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-cred-input", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 win1NoCtx,
		Control:                draftCtrl,
		Action:                 uiprotocol.InteractionActionInput,
		Params:                 uiprotocol.InteractionActionParams{Text: "sk-live-secret-token-123456"},
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "拒绝凭据注入"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-blind-input", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 win1NoCtx,
		Action:                 uiprotocol.InteractionActionInput,
		Params:                 uiprotocol.InteractionActionParams{Text: "blind"},
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "拒绝盲打"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeInvalidArgument)

	// 聚焦 win1，先只读观察拿当前 ObservationRef，再通过安全控件引用写入中文+ASCII草稿并点击应用。
	win1.call(t, map[string]any{"op": "focus"})
	time.Sleep(100 * time.Millisecond)

	focusedReadRec := execDesktop("cmd-rd-focus-read", rev, win1NoCtx, uiprotocol.InteractionControlRef{},
		uiprotocol.InteractionActionRead,
		uiprotocol.InteractionActionParams{},
		uiprotocol.InteractionExpectedOutcome{Summary: "聚焦后获取最新观察修订"})
	if focusedReadRec.Status != string(interaction.ReceiptSucceeded) || len(focusedReadRec.AfterEvidence) == 0 {
		t.Fatalf("focused read failed: %+v", focusedReadRec)
	}
	freshObsRef := focusedReadRec.AfterEvidence[0].ObservationRef
	if freshObsRef.Revision == "" || freshObsRef.Digest == "" {
		t.Fatalf("expected non-empty ObservationRef after focused read: %+v", freshObsRef)
	}

	const draftText = "TEDA受管真实桌面草稿-2026"
	win1WithFreshObs := win1NoCtx
	win1WithFreshObs.ObservationRef = freshObsRef
	inputRec := execDesktop("cmd-rd-input", rev, win1WithFreshObs, draftCtrl,
		uiprotocol.InteractionActionInput,
		uiprotocol.InteractionActionParams{Text: draftText, ClearFirst: true},
		uiprotocol.InteractionExpectedOutcome{
			Summary: "向安全文本框写入草稿并回读一致",
			Assertions: []uiprotocol.InteractionOutcomeAssertion{{
				ID:            "assert-draft-text",
				Kind:          "control_text_equals",
				ControlID:     draftCtrl.ControlID,
				ExpectedValue: draftText,
			}},
		})
	if inputRec.Status != string(interaction.ReceiptSucceeded) || inputRec.EffectStatus != string(interaction.EffectConfirmed) ||
		len(inputRec.Assertions) != 1 || !inputRec.Assertions[0].Passed {
		t.Fatalf("受控草稿输入回执异常：%+v", inputRec)
	}

	// 输入导致窗口观察修订推进后，旧 ObservationRef 必须立即被提案校验拒绝。
	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-stale-obs", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 win1WithFreshObs,
		Control:                draftCtrl,
		Action:                 uiprotocol.InteractionActionInput,
		Params:                 uiprotocol.InteractionActionParams{Text: "stale-obs-rejected", ClearFirst: true},
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "过时观察引用拒提"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeRevisionMismatch)

	clickRec := execDesktop("cmd-rd-click", rev, win1NoCtx, applyBtnCtrl,
		uiprotocol.InteractionActionClick,
		uiprotocol.InteractionActionParams{},
		uiprotocol.InteractionExpectedOutcome{
			Summary: "点击 Apply 按钮更新状态标签",
			Assertions: []uiprotocol.InteractionOutcomeAssertion{{
				ID:            "assert-status-applied",
				Kind:          "control_text_equals",
				ControlID:     statusLabelCtrl.ControlID,
				ExpectedValue: "applied:" + draftText,
			}},
		})
	if clickRec.Status != string(interaction.ReceiptSucceeded) || clickRec.EffectStatus != string(interaction.EffectConfirmed) ||
		len(clickRec.Assertions) != 1 || !clickRec.Assertions[0].Passed {
		t.Fatalf("定向点击按钮回执异常：%+v", clickRec)
	}

	// 直接查询两个原生 GTK3 虚构应用状态：win1 精确生效，win2 零影响。
	st1 := win1.call(t, map[string]any{"op": "state"})
	st2 := win2.call(t, map[string]any{"op": "state"})
	if st1.DraftText != draftText || st1.StatusText != "applied:"+draftText || st1.ClickCount != 1 {
		t.Fatalf("win1 原生 GTK 状态不符：%+v", st1)
	}
	if st2.DraftText != "" || st2.StatusText != "ready" || st2.ClickCount != 0 {
		t.Fatalf("win2 必须完全不受影响：%+v", st2)
	}

	// 点击不可识别/非交互画布控件（mystery-widget）必须明确失败且 NotApplied，不产生副作用。
	mysteryRec := execDesktop("cmd-rd-mystery-click", rev, win1NoCtx,
		uiprotocol.InteractionControlRef{ControlID: "atspi:0/4:drawing-area", Label: "mystery-widget"},
		uiprotocol.InteractionActionClick,
		uiprotocol.InteractionActionParams{},
		uiprotocol.InteractionExpectedOutcome{Summary: "拒绝点击非交互画布控件"})
	if mysteryRec.Status != string(interaction.ReceiptFailed) || mysteryRec.EffectStatus != string(interaction.EffectNotApplied) {
		t.Fatalf("非交互画布控件点击必须失败且未生效：%+v", mysteryRec)
	}

	// 8. 切换前台（win2 抢焦）：批准交互动作立即被拒，win1 与 win2 均零注入。
	win2.call(t, map[string]any{"op": "focus"})
	time.Sleep(120 * time.Millisecond)

	unfocusedProp := callWebOK[uiprotocol.InteractionProposeOut](h, uiprotocol.FuncInteractionPropose, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-rd-unfocus-prp",
			ExpectedBackendInstanceID: h.svc.InstanceID(),
			GoalID:                    goalID,
		},
		ExpectedGoalRevision: rev,
		DriverID:             desktop.DefaultDriverID,
		DriverVersion:        desktop.DefaultDriverVersion,
		Target:               win1NoCtx,
		Control:              draftCtrl,
		Action:               uiprotocol.InteractionActionInput,
		Params:               uiprotocol.InteractionActionParams{Text: "must-not-write-unfocused", ClearFirst: true},
		Expected:             uiprotocol.InteractionExpectedOutcome{Summary: "切换前台后不得注入"},
	})
	_, err = h.tui.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-unfocus-apr", GoalID: goalID},
		ProposalID:             unfocusedProp.Proposal.ProposalID,
		ExpectedGoalRevision:   rev,
		PresentationDigest:     unfocusedProp.Proposal.PresentationDigest,
	})
	requireUIClientCode(t, err, uiprotocol.CodeRevisionMismatch)
	if st1Check := win1.call(t, map[string]any{"op": "state"}); st1Check.DraftText != draftText {
		t.Fatalf("失焦拒注后 win1 不得被改写：%+v", st1Check)
	}
	if st2Check := win2.call(t, map[string]any{"op": "state"}); st2Check.DraftText != "" {
		t.Fatalf("切换前台后 win2 不得收到泄露输入：%+v", st2Check)
	}

	// 9. 窗口重建（同进程、同标题、新原生 XID）：旧绑定待批提案、旧 XID 新提案与未绑定新 XID 提案全部拒绝。
	pendingBeforeRebuild := callWebOK[uiprotocol.InteractionProposeOut](h, uiprotocol.FuncInteractionPropose, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-rd-pre-rebuild-prp",
			ExpectedBackendInstanceID: h.svc.InstanceID(),
			GoalID:                    goalID,
		},
		ExpectedGoalRevision: rev,
		DriverID:             desktop.DefaultDriverID,
		DriverVersion:        desktop.DefaultDriverVersion,
		Target:               win1NoCtx,
		Action:               uiprotocol.InteractionActionRead,
		Expected:             uiprotocol.InteractionExpectedOutcome{Summary: "重建前冻结的待批提案"},
	})

	oldXID := win1.xid
	rebuilt := win1.call(t, map[string]any{"op": "rebuild", "title": "TEDA Draft Window", "x": 40, "y": 40})
	time.Sleep(300 * time.Millisecond)
	if rebuilt.XID == "" || rebuilt.XID == oldXID {
		t.Fatalf("窗口重建后应分配新原生 XID：old=%s new=%s", oldXID, rebuilt.XID)
	}

	_, err = h.tui.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-post-rebuild-apr", GoalID: goalID},
		ProposalID:             pendingBeforeRebuild.Proposal.ProposalID,
		ExpectedGoalRevision:   rev,
		PresentationDigest:     pendingBeforeRebuild.Proposal.PresentationDigest,
	})
	requireUIClientCode(t, err, uiprotocol.CodeRevisionMismatch)

	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-old-xid-prp", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 win1NoCtx,
		Action:                 uiprotocol.InteractionActionRead,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "已销毁旧 XID 不可提案"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeRevisionMismatch)

	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-new-xid-unbound", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target: uiprotocol.InteractionTargetRef{
			Kind:        uiprotocol.InteractionTargetWindow,
			AppID:       "TedaDraftFixture",
			WindowID:    rebuilt.XID,
			ProcessID:   rebuilt.PID,
			WindowTitle: "TEDA Draft Window",
		},
		Action:   uiprotocol.InteractionActionRead,
		Expected: uiprotocol.InteractionExpectedOutcome{Summary: "重建后同名新窗口未绑定不可提案"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)
	if stReb := win1.call(t, map[string]any{"op": "state"}); stReb.DraftText != "" || stReb.StatusText != "ready" {
		t.Fatalf("重建后的窗口必须保持未触碰状态：%+v", stReb)
	}

	// 10. 独立撤权、过期、目标修订漂移与命令记账/审计全量核验。
	// 先撤销 screenshot 权限：旧截图正文立即可拒，其他权限不受误伤。
	revShotOut, err := h.tui.InteractionRevoke(ctx, uiprotocol.InteractionRevokeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-rev-shot", GoalID: goalID},
		GrantID:                shotGrant.Grant.GrantID,
		Reason:                 "撤回截图权限",
	})
	if err != nil || revShotOut.Replayed || revShotOut.Grant.Status != string(interaction.GrantRevoked) {
		t.Fatalf("revoke screenshot failed: out=%+v err=%v", revShotOut, err)
	}
	revShotReplay, err := h.tui.InteractionRevoke(ctx, uiprotocol.InteractionRevokeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-rev-shot", GoalID: goalID},
		GrantID:                shotGrant.Grant.GrantID,
		Reason:                 "撤回截图权限",
	})
	if err != nil || !revShotReplay.Replayed {
		t.Fatalf("revoke replay should hit idempotent cache: out=%+v err=%v", revShotReplay, err)
	}
	_, err = h.tui.InteractionEvidence(ctx, uiprotocol.InteractionEvidenceArgs{GoalID: goalID, EvidenceID: shotEvID})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	// 撤销旧窗口剩余授权，改为绑定重建后的新窗口并测试短 TTL 过期与目标修订变更。
	for i, gid := range []string{obsGrant.Grant.GrantID, intGrant.Grant.GrantID} {
		if _, err := h.tui.InteractionRevoke(ctx, uiprotocol.InteractionRevokeArgs{
			InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: fmt.Sprintf("cmd-rd-rev-old-%d", i), GoalID: goalID},
			GrantID:                gid,
			Reason:                 "清理重建前旧窗口授权",
		}); err != nil {
			t.Fatalf("revoke old grant %s: %v", gid, err)
		}
	}
	_, err = h.tui.InteractionEvidence(ctx, uiprotocol.InteractionEvidenceArgs{GoalID: goalID, EvidenceID: readRec.AfterEvidence[0].EvidenceID})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	rebuiltNoCtx := uiprotocol.InteractionTargetRef{
		Kind:        uiprotocol.InteractionTargetWindow,
		AppID:       "TedaDraftFixture",
		WindowID:    rebuilt.XID,
		ProcessID:   rebuilt.PID,
		WindowTitle: "TEDA Draft Window",
	}
	shortObsGrt, err := h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-grt-rebuilt-short", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:      uiprotocol.InteractionTargetWindow,
			AppID:     "TedaDraftFixture",
			WindowID:  rebuilt.XID,
			ProcessID: rebuilt.PID,
		}},
		TTLSeconds: 30,
	})
	if err != nil {
		t.Fatalf("grant short observe on rebuilt window: %v", err)
	}
	_ = shortObsGrt
	h.clock.Advance(31 * time.Second)
	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-expired-prp", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 rebuiltNoCtx,
		Action:                 uiprotocol.InteractionActionRead,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "过期授权拒提"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeAccessDenied)

	// 重新授权后推进目标修订，验证过时修订无法复用旧绑定。
	rebuiltObsGrt, err := h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-grt-rebuilt-rev", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:      uiprotocol.InteractionTargetWindow,
			AppID:     "TedaDraftFixture",
			WindowID:  rebuilt.XID,
			ProcessID: rebuilt.PID,
		}},
		TTLSeconds: 300,
	})
	if err != nil {
		t.Fatalf("re-grant observe on rebuilt window: %v", err)
	}
	updatedBoard, err := h.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-rd-bump-rev",
		Action:           uiprotocol.BoardActionUpdateGoal,
		GoalID:           goalID,
		ExpectedRevision: rev,
		Note:             "推进目标修订检验旧桌面绑定失效",
	})
	if err != nil {
		t.Fatalf("BoardApply(update_goal) failed: out=%+v err=%v", updatedBoard, err)
	}
	var newRev uint64
	for _, g := range updatedBoard.Goals {
		if g.ID == goalID {
			newRev = g.Revision
			break
		}
	}
	if newRev <= rev {
		t.Fatalf("BoardApply(update_goal) 未找到已推进的目标修订：goalID=%s old=%d new=%d goals=%+v", goalID, rev, newRev, updatedBoard.Goals)
	}
	_, err = h.tui.InteractionPropose(ctx, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-stale-rev-prp", GoalID: goalID},
		ExpectedGoalRevision:   newRev,
		DriverID:               desktop.DefaultDriverID,
		DriverVersion:          desktop.DefaultDriverVersion,
		Target:                 rebuiltNoCtx,
		Action:                 uiprotocol.InteractionActionRead,
		Expected:               uiprotocol.InteractionExpectedOutcome{Summary: "旧修订绑定拒提"},
	})
	requireUIClientCode(t, err, uiprotocol.CodeRevisionMismatch)
	if _, err := h.tui.InteractionRevoke(ctx, uiprotocol.InteractionRevokeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-rd-rev-final", GoalID: goalID},
		GrantID:                rebuiltObsGrt.Grant.GrantID,
		Reason:                 "结束验收",
	}); err != nil {
		t.Fatalf("final revoke: %v", err)
	}

	// 核验命令记账、审计事件与脱敏边界：零重复派发、零凭据/密码泄露。
	finalState, err := h.tui.InteractionGet(ctx, uiprotocol.InteractionGetArgs{
		GoalID:       goalID,
		IncludeAudit: true,
		Limit:        200,
	})
	if err != nil {
		t.Fatalf("final InteractionGet: %v", err)
	}
	if len(finalState.BoundTargets) != 0 {
		t.Fatalf("最终撤权与修订漂移后 BoundTargets 必须为空：%+v", finalState.BoundTargets)
	}
	auditKinds := map[string]int{}
	for _, ev := range finalState.AuditEvents {
		auditKinds[ev.Kind]++
		if strings.Contains(ev.Summary, "TOP-SECRET-999") || strings.Contains(ev.Summary, "sk-live-secret") {
			t.Fatalf("审计事件不得包含敏感内容：%+v", ev)
		}
	}
	for _, wantKind := range []string{"grant_created", "proposal_created", "proposal_approved", "action_claimed", "action_finished", "grant_revoked"} {
		if auditKinds[wantKind] == 0 {
			t.Fatalf("审计记账缺少事件类别 %q：counts=%+v", wantKind, auditKinds)
		}
	}
	metrics, err := h.svc.InteractionMetrics()
	if err != nil {
		t.Fatalf("InteractionMetrics: %v", err)
	}
	// 总计批准并派发 7 次（read, clip, shot, focusedRead, input, click, mysteryClick），重放绝不引起重复派发。
	if metrics.TotalApproved != 7 || metrics.TotalDispatched != 7 || metrics.DuplicateClaimsBlocked != 0 {
		t.Fatalf("命令记账与执行计数不符：%+v", metrics)
	}

	// 11. 关闭后台后，真实 Linux 受限桌面子进程必须彻底回收（零孤儿/僵尸进程）。
	h.close()
	if dDrv.WorkerPID() != 0 {
		t.Fatalf("关闭后台后桌面工作子进程 PID 应为 0，实际=%d", dDrv.WorkerPID())
	}
	if !waitForPIDGoneDesktop(workerPID, 3*time.Second) {
		t.Fatalf("关闭后台后桌面工作子进程 PID=%d 未退出回收", workerPID)
	}
}

// TestInteractionRealDesktopEnvLookupAssembly 验证生产默认配置（不显式传 Session/Backend，
// 仅通过 EnvLookup 读取隔离 X11 + 双 DBus/AT-SPI 会话）下受管后台装配、派生 context_id 与可信回执链路。
func TestInteractionRealDesktopEnvLookupAssembly(t *testing.T) {
	iso := startIsolatedBackendDesktopEnv(t)
	ctx := context.Background()

	win := iso.spawnGTKWindow("TEDA EnvLookup Window", 60, 60, 420, 240)
	time.Sleep(350 * time.Millisecond)

	isoEnv := map[string]string{
		"XDG_SESSION_TYPE":         "x11",
		"DISPLAY":                  iso.display,
		"DBUS_SESSION_BUS_ADDRESS": iso.dbusAddr,
		"AT_SPI_BUS_ADDRESS":       iso.atspiAddr,
	}
	h := newBuiltinDriverHarness(t, "", "", "ws-real-desktop-envlookup", &BuiltinInteractionDriversConfig{
		Enabled:        true,
		DisableBrowser: true,
		Desktop: &BuiltinDesktopDriverConfig{
			CommandTimeout: 10 * time.Second,
			EnvLookup:      func(k string) string { return isoEnv[k] },
		},
	}, nil, "", nil)

	goalID, rev := h.createGoal("EnvLookup 真实桌面装配验证")
	wantCtxID, err := DesktopWindowContextID(goalID, win.xid)
	if err != nil {
		t.Fatalf("DesktopWindowContextID: %v", err)
	}

	_, err = h.tui.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-env-grt", GoalID: goalID},
		ExpectedGoalRevision:   rev,
		DriverID:               desktop.DefaultDriverID,
		Scopes:                 []string{uiprotocol.InteractionScopeObserve},
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{{
			Kind:      uiprotocol.InteractionTargetWindow,
			AppID:     "TedaDraftFixture",
			WindowID:  win.xid,
			ProcessID: win.pid,
		}},
		TTLSeconds: 300,
	})
	if err != nil {
		t.Fatalf("grant via EnvLookup desktop driver: %v", err)
	}

	prop := callWebOK[uiprotocol.InteractionProposeOut](h, uiprotocol.FuncInteractionPropose, uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-env-prp",
			ExpectedBackendInstanceID: h.svc.InstanceID(),
			GoalID:                    goalID,
		},
		ExpectedGoalRevision: rev,
		DriverID:             desktop.DefaultDriverID,
		DriverVersion:        desktop.DefaultDriverVersion,
		Target: uiprotocol.InteractionTargetRef{
			Kind:        uiprotocol.InteractionTargetWindow,
			AppID:       "TedaDraftFixture",
			WindowID:    win.xid,
			ProcessID:   win.pid,
			WindowTitle: "TEDA EnvLookup Window",
		},
		Action:   uiprotocol.InteractionActionRead,
		Expected: uiprotocol.InteractionExpectedOutcome{Summary: "只读观察并派生上下文"},
	})
	if prop.Proposal.Target.ContextID != wantCtxID {
		t.Fatalf("EnvLookup 桌面提案应派生 context_id=%s，实际=%q", wantCtxID, prop.Proposal.Target.ContextID)
	}

	if _, err := h.tui.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{CommandID: "cmd-env-apr", GoalID: goalID},
		ProposalID:             prop.Proposal.ProposalID,
		ExpectedGoalRevision:   rev,
		PresentationDigest:     prop.Proposal.PresentationDigest,
	}); err != nil {
		t.Fatalf("approve via EnvLookup desktop driver: %v", err)
	}
	rec := waitReceiptTerminal(t, h.tui, goalID, prop.Proposal.ProposalID, 15*time.Second)
	if rec.Status != string(interaction.ReceiptSucceeded) || rec.EffectStatus != string(interaction.EffectConfirmed) {
		t.Fatalf("EnvLookup 真实桌面观察回执异常：%+v", rec)
	}
	ev, err := h.tui.InteractionEvidence(ctx, uiprotocol.InteractionEvidenceArgs{
		GoalID:     goalID,
		EvidenceID: rec.AfterEvidence[0].EvidenceID,
	})
	if err != nil || len(ev.SafeControls) == 0 || strings.Contains(ev.Text, "TOP-SECRET-999") {
		t.Fatalf("EnvLookup 观察证据异常：out=%+v err=%v", ev, err)
	}

	dDrv := h.svc.driverHost().lookupDesktopDriver(desktop.DefaultDriverID)
	workerPID := dDrv.WorkerPID()
	h.close()
	if !waitForPIDGoneDesktop(workerPID, 3*time.Second) {
		t.Fatalf("EnvLookup 桌面工作子进程 PID=%d 未退出回收", workerPID)
	}
}
