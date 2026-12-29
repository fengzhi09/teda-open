package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func detachedTestProcStat(pid int) (state, startTick string, err error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", "", err
	}
	stat := string(raw)
	end := strings.LastIndexByte(stat, ')')
	fields := strings.Fields(stat[end+1:])
	if end < 0 || len(fields) <= 19 {
		return "", "", fmt.Errorf("无法解析进程 %d 状态", pid)
	}
	return fields[0], fields[19], nil
}

func detachedTestProcessExited(pid int, originalTick string) (bool, error) {
	state, tick, err := detachedTestProcStat(pid)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// 同一 PID 可被重用。原进程的僵尸状态表示已经退出，可以尚未被父进程回收。
	return tick != originalTick || state == "Z" || state == "X", nil
}

func TestCLIStopAssertionDistinguishesLiveZombieAndReusedPID(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("需要 Linux /proc")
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
	_, tick, err := detachedTestProcStat(pid)
	if err != nil {
		t.Fatal(err)
	}
	if exited, err := detachedTestProcessExited(pid, tick); err != nil || exited {
		t.Fatalf("原进程仍运行，误判退出: %v", err)
	}
	if exited, err := detachedTestProcessExited(pid, tick+"0"); err != nil || !exited {
		t.Fatalf("进程 PID 相同但启动时钟不同，误判为原进程: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	// 暂不 Wait，明确观察原进程已退出但 /proc 条目仍在的窗口。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		state, current, err := detachedTestProcStat(pid)
		if err != nil || current != tick {
			t.Fatalf("原进程应仍待回收: state=%s: %v", state, err)
		}
		if state == "Z" {
			if exited, err := detachedTestProcessExited(pid, tick); err != nil || !exited {
				t.Fatalf("原进程已退出待回收，误判仍运行: %v", err)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等待合成进程进入待回收状态超时")
}
