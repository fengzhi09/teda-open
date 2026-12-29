//go:build !linux && !windows

package localrecall

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestNonLinuxUnixRuntimeIdentityFailsClosed(t *testing.T) {
	owned, err := verifyPIDListensOnLoopbackPort(os.Getpid(), 18080)
	if owned {
		t.Fatalf("非 Linux Unix 不应无条件认为端口归属验证通过")
	}
	if !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("期望 ErrRuntimeUnavailable，实际: %v", err)
	}

	ticks, err := readProcStartTicks(os.Getpid())
	if ticks != "" || !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("期望空 ticks 与 ErrRuntimeUnavailable，实际: %q, %v", ticks, err)
	}

	if verifyProcCommand(os.Getpid(), "llama-server") {
		t.Fatalf("非 Linux Unix 不应无条件认为进程命令校验通过")
	}

	if detachedMatchesLive(detachedRuntimeRecord{PID: os.Getpid(), Port: 18080}) {
		t.Fatalf("非 Linux Unix 无法安全判定进程身份时，detachedMatchesLive 必须返回 false 防止误杀")
	}
}

func TestNonLinuxUnixChildProcHelpers(t *testing.T) {
	cmd := exec.Command("true")
	configureChildProc(cmd, false)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("非 Linux Unix 应设置 Setpgid=true")
	}
	if err := signalProcessGroup(0, syscall.SIGTERM); err != nil {
		t.Fatalf("pid<=0 应忽略信号，实际: %v", err)
	}
	if err := signalProcessGroup(-1, syscall.SIGTERM); err != nil {
		t.Fatalf("pid<=0 应忽略信号，实际: %v", err)
	}
}
