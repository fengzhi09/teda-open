//go:build !linux && !windows

package localrecall

import (
	"fmt"
	"os/exec"
	"syscall"
)

func configureChildProc(cmd *exec.Cmd, _ bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func signalProcessGroup(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	return syscall.Kill(-pid, sig)
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// 非 Linux Unix 无法通过 /proc 安全核验端口归属与进程身份，拒绝假装通过，安全降级为本地 Q8 不可用。
func verifyPIDListensOnLoopbackPort(_, _ int) (bool, error) {
	return false, fmt.Errorf("%w: 当前平台不支持安全核验本地推理进程端口归属", ErrRuntimeUnavailable)
}

func readProcIdentity(_ int) (int, string, error) {
	return 0, "", fmt.Errorf("%w: 当前平台不支持读取进程组与启动时钟刻", ErrRuntimeUnavailable)
}

func readProcStartTicks(_ int) (string, error) {
	return "", fmt.Errorf("%w: 当前平台不支持读取进程启动时钟刻", ErrRuntimeUnavailable)
}

func readProcExe(_ int) (string, error) {
	return "", fmt.Errorf("%w: 当前平台不支持读取进程可执行文件路径", ErrRuntimeUnavailable)
}

func readProcCmdline(_ int) ([]string, error) {
	return nil, fmt.Errorf("%w: 当前平台不支持读取进程命令行", ErrRuntimeUnavailable)
}

func verifyProcCommand(_ int, _ string) bool { return false }

func fileIdentity(string) string { return "" }
