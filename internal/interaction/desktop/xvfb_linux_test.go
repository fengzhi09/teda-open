//go:build linux

package desktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"teda/internal/interaction"
)

const gtkFixtureScript = `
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

type isolatedDesktopEnv struct {
	t         *testing.T
	tmpDir    string
	display   string
	dbusAddr  string
	atspiAddr string
	baseEnv   []string
	procs     []*exec.Cmd
}

func startIsolatedDesktopEnv(t *testing.T) *isolatedDesktopEnv {
	t.Helper()
	for _, bin := range []string{"Xvfb", "dbus-daemon", "python3"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("跳过隔离 Xvfb 实测：缺少依赖 %s (%v)", bin, err)
		}
	}
	registryd := "/usr/libexec/at-spi2-registryd"
	if _, err := os.Stat(registryd); err != nil {
		t.Skipf("跳过隔离 Xvfb 实测：缺少 %s (%v)", registryd, err)
	}
	// 检查 PyGObject GTK3 + Atspi 可用性（在完全清空的隔离环境中检查，不碰真实桌面）
	chk := exec.Command("python3", "-I", "-B", "-c",
		`import gi; gi.require_version("Gtk","3.0"); gi.require_version("Atspi","2.0"); gi.require_version("GdkX11","3.0")`)
	chk.Env = []string{"PATH=/usr/bin:/bin"}
	if out, err := chk.CombinedOutput(); err != nil {
		t.Skipf("跳过隔离 Xvfb 实测：缺少 Python GTK3/AT-SPI 绑定: %v (%s)", err, string(out))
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
	env := &isolatedDesktopEnv{t: t, tmpDir: tmpDir}
	t.Cleanup(env.cleanup)

	// 1. 启动隔离 Xvfb（使用 -displayfd 自动分配空闲显示号，绝不触碰真实桌面）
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

	dispLine, err := readLineWithTimeout(bufio.NewReader(rPipe), 5*time.Second)
	_ = rPipe.Close()
	if err != nil || strings.TrimSpace(dispLine) == "" {
		t.Fatalf("read Xvfb displayfd: line=%q err=%v", dispLine, err)
	}
	env.display = ":" + strings.TrimSpace(dispLine)

	// 2. 启动完全隔离的 session DBus 与 AT-SPI DBus（不加载系统 servicedirs，杜绝触发 gvfs/keyring 等宿主服务）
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
		if !waitForFile(sock, 3*time.Second) {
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

	// 3. 启动隔离 AT-SPI registryd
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

func (e *isolatedDesktopEnv) cleanup() {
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
	}
}

type gtkFixtureWindow struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	pid    int
	xid    string
	seq    int
}

type gtkFixtureState struct {
	ID         int    `json:"id"`
	OK         bool   `json:"ok"`
	PID        int    `json:"pid"`
	XID        string `json:"xid"`
	Title      string `json:"title"`
	DraftText  string `json:"draft_text"`
	StatusText string `json:"status_text"`
	ClickCount int    `json:"click_count"`
}

func (e *isolatedDesktopEnv) spawnGTKWindow(title string, x, y, w, h int) *gtkFixtureWindow {
	e.t.Helper()
	cfgRaw, _ := json.Marshal(map[string]any{
		"title": title, "x": x, "y": y, "width": w, "height": h,
	})
	cmd := exec.Command("python3", "-I", "-B", "-u", "-c", gtkFixtureScript, string(cfgRaw))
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
	stderrBuf := &cappedBuffer{max: 8192}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		e.t.Fatalf("start gtk fixture: %v", err)
	}
	e.procs = append(e.procs, cmd)

	reader := bufio.NewReader(stdout)
	line, err := readLineWithTimeout(reader, 5*time.Second)
	if err != nil {
		e.t.Fatalf("wait gtk fixture ready: %v (stderr: %s)", err, stderrBuf.String())
	}
	var ready gtkFixtureState
	if err := json.Unmarshal([]byte(line), &ready); err != nil {
		e.t.Fatalf("parse gtk ready line %q: %v", line, err)
	}
	if ready.XID == "" || ready.PID <= 0 {
		e.t.Fatalf("invalid gtk ready state: %+v", ready)
	}
	normXID, err := NormalizeWindowID(ready.XID)
	if err != nil {
		e.t.Fatalf("normalize xid %q: %v", ready.XID, err)
	}
	return &gtkFixtureWindow{
		cmd:    cmd,
		stdin:  stdin,
		reader: reader,
		pid:    ready.PID,
		xid:    normXID,
	}
}

func (f *gtkFixtureWindow) call(t *testing.T, payload map[string]any) gtkFixtureState {
	t.Helper()
	f.seq++
	payload["id"] = f.seq
	raw, _ := json.Marshal(payload)
	if _, err := f.stdin.Write(append(raw, '\n')); err != nil {
		t.Fatalf("write fixture cmd: %v", err)
	}
	line, err := readLineWithTimeout(f.reader, 5*time.Second)
	if err != nil {
		t.Fatalf("read fixture resp: %v", err)
	}
	var st gtkFixtureState
	if err := json.Unmarshal([]byte(line), &st); err != nil {
		t.Fatalf("parse fixture resp %q: %v", line, err)
	}
	if st.XID != "" {
		if norm, err := NormalizeWindowID(st.XID); err == nil {
			f.xid = norm
			st.XID = norm
		}
	}
	return st
}

func waitForFile(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(30 * time.Millisecond)
	}
	return false
}

func readLineWithTimeout(r *bufio.Reader, timeout time.Duration) (string, error) {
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

func waitForProcessGone(pid int, timeout time.Duration) bool {
	if pid <= 0 {
		return true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

func TestRealIsolatedXvfbSameTitleSeparateProcessAndUnreachableDisplay(t *testing.T) {
	iso := startIsolatedDesktopEnv(t)
	ctx := context.Background()

	// 1. 两个独立进程打开完全同名的原生窗口，验证无法通过同名窗口替换注入另一进程窗口
	winA := iso.spawnGTKWindow("Duplicate Draft Title", 40, 40, 420, 260)
	winB := iso.spawnGTKWindow("Duplicate Draft Title", 520, 40, 420, 260)
	time.Sleep(350 * time.Millisecond)

	session := ExplicitX11Session(iso.display, iso.dbusAddr, iso.atspiAddr, true)
	session.WorkDir = iso.tmpDir
	drv, err := NewDriver(Config{
		Session:        session,
		CommandTimeout: 8 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	bindingA, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:        "goal-dup-title",
		ContextID:     "ctx-a",
		WindowID:      winA.xid,
		ExpectedPID:   winA.pid,
		ExpectedTitle: "Duplicate Draft Title",
		GrantedScopes: allScopes(),
		AllowFocus:    true,
		SelectedBy:    userCaller(),
	})
	if err != nil {
		t.Fatalf("BindWindow(winA): %v", err)
	}

	// 聚焦 winB（同名不同进程），尝试按旧绑定写入或用 winB 替换 -> 全部拒绝且 winB 保持空
	winB.call(t, map[string]any{"op": "focus"})
	time.Sleep(100 * time.Millisecond)

	spoofB := bindingA.TargetRef()
	spoofB.WindowID = winB.xid
	spoofB.ProcessID = winB.pid
	if res, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "dup-spoof-b",
		GoalID:  "goal-dup-title",
		Target:  spoofB,
		Control: interaction.ControlRef{Label: "draft-input", Role: "text"},
		Action:  interaction.ActionInput,
		Params:  interaction.ActionParams{Text: "spoof-text"},
	}); !errors.Is(err, interaction.ErrTargetOutOfScope) || !res.NotApplied {
		t.Fatalf("expected ErrTargetOutOfScope replacing with separate same-title window: res=%+v err=%v", res, err)
	}
	if res, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "dup-unfocused-a",
		GoalID:  "goal-dup-title",
		Target:  bindingA.TargetRef(),
		Control: interaction.ControlRef{Label: "draft-input", Role: "text"},
		Action:  interaction.ActionInput,
		Params:  interaction.ActionParams{Text: "blocked"},
	}); !errors.Is(err, interaction.ErrContextDrifted) || !res.NotApplied {
		t.Fatalf("expected ErrContextDrifted while same-title winB holds focus: res=%+v err=%v", res, err)
	}
	if stB := winB.call(t, map[string]any{"op": "state"}); stB.DraftText != "" {
		t.Fatalf("same-title second process window must stay empty, got %+v", stB)
	}

	// 验证手动回收受限子进程后 Close 无残留
	pidBeforeClose := drv.WorkerPID()
	if err := drv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !waitForProcessGone(pidBeforeClose, 2*time.Second) {
		t.Fatalf("worker PID %d leaked after Close", pidBeforeClose)
	}

	// 2. 指向不存在的 X11 显示号：明确返回不可用，且不残留子进程
	badSession := ExplicitX11Session(":249", iso.dbusAddr, iso.atspiAddr, true)
	badSession.WorkDir = iso.tmpDir
	badDrv, err := NewDriver(Config{
		Session:        badSession,
		CommandTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewDriver(bad display): %v", err)
	}
	if _, err := badDrv.Probe(ctx); !errors.Is(err, interaction.ErrDriverUnavailable) {
		t.Fatalf("expected ErrDriverUnavailable for unreachable display :249, got %v", err)
	}
	if st := badDrv.Status(ctx); st.Available {
		t.Fatalf("expected Available=false for unreachable display")
	}
	badPID := badDrv.WorkerPID()
	if err := badDrv.Close(); err != nil {
		t.Fatalf("badDrv.Close: %v", err)
	}
	if badPID > 0 && !waitForProcessGone(badPID, 2*time.Second) {
		t.Fatalf("bad display worker PID %d leaked", badPID)
	}
}
