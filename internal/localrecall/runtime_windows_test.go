//go:build windows

package localrecall

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestWindowsRuntimeIdentityFailsClosed(t *testing.T) {
	if processAlive(os.Getpid()) {
		t.Fatalf("Windows 平台在未实现安全进程核验前不应判定外部进程存活")
	}

	owned, err := verifyPIDListensOnLoopbackPort(os.Getpid(), 18080)
	if owned {
		t.Fatalf("Windows 不应无条件认为端口归属验证通过")
	}
	if !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("期望 ErrRuntimeUnavailable，实际: %v", err)
	}

	ticks, err := readProcStartTicks(os.Getpid())
	if ticks != "" || !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("期望空 ticks 与 ErrRuntimeUnavailable，实际: %q, %v", ticks, err)
	}

	if verifyProcCommand(os.Getpid(), "llama-server") {
		t.Fatalf("Windows 不应无条件认为进程命令校验通过")
	}

	if detachedMatchesLive(detachedRuntimeRecord{PID: os.Getpid(), Port: 18080}) {
		t.Fatalf("Windows 无法安全判定进程身份时，detachedMatchesLive 必须返回 false 防止误杀")
	}
}

func TestWindowsChildProcHelpers(t *testing.T) {
	cmd := exec.Command("cmd")
	configureChildProc(cmd, false)
	if err := signalProcessGroup(0, syscall.SIGTERM); err != nil {
		t.Fatalf("pid<=0 应忽略信号，实际: %v", err)
	}
	if err := signalProcessGroup(-1, syscall.SIGTERM); err != nil {
		t.Fatalf("pid<=0 应忽略信号，实际: %v", err)
	}
}
