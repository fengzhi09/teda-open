//go:build unix

package conversation

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readChildPIDLine(t *testing.T, r *bufio.Reader) int {
	t.Helper()
	ch := make(chan string, 1)
	go func() {
		line, _ := r.ReadString('\n')
		ch <- line
	}()
	select {
	case line := <-ch:
		line = strings.TrimSpace(line)
		val, ok := strings.CutPrefix(line, "CHILD_PID=")
		if !ok {
			t.Fatalf("未收到预期的 CHILD_PID 行，实际 %q", line)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil || pid <= 0 {
			t.Fatalf("解析 CHILD_PID 失败：%q err=%v", line, err)
		}
		return pid
	case <-time.After(5 * time.Second):
		t.Fatal("等待合成子进程输出 CHILD_PID 超时")
		return 0
	}
}

func waitPIDDead(t *testing.T, pid int, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("进程 pid=%d 在 %s 内仍存活，存在子进程残留", pid, limit)
}

func TestProcGuardWrapperEarlyExitReapsOrphanDescendants(t *testing.T) {
	bystander := startBystanderProcess(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	p, err := startHostPeerProcess(context.Background(), exe,
		[]string{"-test.run=^TestProcGuardHelperProcess$", "--", "--procguard-helper", "wrapper_exit_early"},
		dir, filteredEnv())
	if err != nil {
		t.Fatalf("startHostPeerProcess: %v", err)
	}
	defer p.Terminate(100*time.Millisecond, 2*time.Second)

	childPID := readChildPIDLine(t, bufio.NewReader(p.Stdout()))
	// 包装进程立刻退出后，后台孤儿清扫应自动回收同组孙进程，不留下孤儿 /bin/sleep。
	waitPIDDead(t, childPID, 3*time.Second)
	if err := syscall.Kill(bystander.Process.Pid, 0); err != nil {
		t.Fatalf("无关旁观进程被误杀: %v", err)
	}
}

type stubUnconfirmedProcess struct {
	pid   int
	alive bool
}

func (s *stubUnconfirmedProcess) PID() int                     { return s.pid }
func (s *stubUnconfirmedProcess) PGID() int                    { return s.pid }
func (s *stubUnconfirmedProcess) Backend() string              { return "stub" }
func (s *stubUnconfirmedProcess) Stdin() io.WriteCloser        { return nil }
func (s *stubUnconfirmedProcess) Stdout() io.ReadCloser        { return nil }
func (s *stubUnconfirmedProcess) SignalTerminate()             {}
func (s *stubUnconfirmedProcess) ProbeAlive() bool             { return s.alive }
func (s *stubUnconfirmedProcess) BoundaryMeta() (bool, string) { return false, "" }
func (s *stubUnconfirmedProcess) GuardMeta() processGuardMeta {
	return processGuardMeta{
		IdentityVerification: IdentityVerificationUnverified,
		OwnerDeathGuard:      OwnerDeathGuardUnverified,
	}
}
func (s *stubUnconfirmedProcess) Terminate(_, _ time.Duration) StopReceipt {
	if s.alive {
		return StopReceipt{Confirmed: false, Detail: "模拟不可中断进程未退出"}
	}
	return StopReceipt{Confirmed: true, Detail: "模拟进程已退出"}
}
func (s *stubUnconfirmedProcess) ReconcileStop(g, k time.Duration) StopReceipt {
	return s.Terminate(g, k)
}

func TestProcGuardHelperProcess(t *testing.T) {
	mode := ""
	for i, a := range os.Args {
		if a == "--procguard-helper" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	if mode == "" {
		return
	}
	signal.Ignore(syscall.SIGHUP)
	switch mode {
	case "child_sighup":
		child := exec.Command("/bin/sleep", "365")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Printf("CHILD_PID=%d\n", child.Process.Pid)
		_ = os.Stdout.Sync()
		select {}
	case "child_ignore_term":
		signal.Ignore(syscall.SIGTERM)
		// 使用 sh 子进程显式 trap '' TERM HUP 后 sleep，确保孙进程也忽略 SIGTERM 与 SIGHUP。
		child := exec.Command("/bin/sh", "-c", "trap '' TERM HUP; exec /bin/sleep 365")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Printf("CHILD_PID=%d\n", child.Process.Pid)
		_ = os.Stdout.Sync()
		select {}
	case "wrapper_exit_early":
		child := exec.Command("/bin/sleep", "365")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Printf("CHILD_PID=%d\n", child.Process.Pid)
		_ = os.Stdout.Sync()
		os.Exit(0)
	}
	os.Exit(0)
}
