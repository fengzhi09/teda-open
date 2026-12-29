//go:build windows

package localrecall

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func configureChildProc(_ *exec.Cmd, _ bool) {}

func signalProcessGroup(pid int, _ syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Kill()
}

// Windows 平台暂不支持无额外依赖的跨进程身份安全核验，默认视为不可用并安全降级。
func processAlive(_ int) bool { return false }

func verifyPIDListensOnLoopbackPort(_, _ int) (bool, error) {
	return false, fmt.Errorf("%w: Windows 平台暂不支持安全核验本地推理进程端口归属", ErrRuntimeUnavailable)
}

func readProcIdentity(_ int) (int, string, error) {
	return 0, "", fmt.Errorf("%w: Windows 平台暂不支持读取进程组与启动时钟刻", ErrRuntimeUnavailable)
}

func readProcStartTicks(_ int) (string, error) {
	return "", fmt.Errorf("%w: Windows 平台暂不支持读取进程启动时钟刻", ErrRuntimeUnavailable)
}

func readProcExe(_ int) (string, error) {
	return "", fmt.Errorf("%w: Windows 平台暂不支持读取进程可执行文件路径", ErrRuntimeUnavailable)
}

func readProcCmdline(_ int) ([]string, error) {
	return nil, fmt.Errorf("%w: Windows 平台暂不支持读取进程命令行", ErrRuntimeUnavailable)
}

func verifyProcCommand(_ int, _ string) bool { return false }

func fileIdentity(string) string { return "" }
