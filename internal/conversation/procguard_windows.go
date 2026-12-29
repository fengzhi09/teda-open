//go:build windows

package conversation

import (
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type platformProcGuard struct {
	mu         sync.Mutex
	pid        int
	job        windows.Handle
	procHandle windows.Handle
	hasJob     bool
	released   bool
}

func prepareHostCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
}

func attachPlatformProcGuard(cmd *exec.Cmd) *platformProcGuard {
	pid := 0
	if cmd != nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	g := &platformProcGuard{pid: pid}
	if pid <= 0 {
		return g
	}
	// 先获取受管进程内核句柄（免疫 PID 复用），再挂载 KILL_ON_JOB_CLOSE Job Object。
	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		uint32(pid),
	)
	if err != nil {
		return g
	}
	g.procHandle = procHandle

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return g
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return g
	}
	if err := windows.AssignProcessToJobObject(job, procHandle); err != nil {
		_ = windows.CloseHandle(job)
		return g
	}
	g.job = job
	g.hasJob = true
	return g
}

// probeVerifiedChildPGID 在 Windows 上不存在 Unix PGID，恒返回 (0, false)。
func probeVerifiedChildPGID(_ int) (int, bool) { return 0, false }

func (g *platformProcGuard) pgidValue() int { return 0 }

func (g *platformProcGuard) backendName() string {
	if g != nil && g.hasJob {
		return "host-job-windows"
	}
	return "host-proc-windows"
}

func (g *platformProcGuard) guardMeta() processGuardMeta {
	if g == nil {
		return processGuardMeta{
			IdentityVerification: IdentityVerificationUnverified,
			OwnerDeathGuard:      OwnerDeathGuardUnverified,
		}
	}
	g.mu.Lock()
	hasJob := g.hasJob
	hasHandle := g.procHandle != 0
	g.mu.Unlock()
	if hasJob {
		return processGuardMeta{
			IdentityVerification: IdentityVerificationVerified,
			OwnerDeathGuard:      OwnerDeathGuardVerifiedTree,
		}
	}
	idStatus := IdentityVerificationUnverified
	if hasHandle {
		idStatus = IdentityVerificationVerified
	}
	return processGuardMeta{
		IdentityVerification: idStatus,
		OwnerDeathGuard:      OwnerDeathGuardUnverified,
	}
}

func (g *platformProcGuard) canConfirmCleanExit() bool {
	return g != nil && g.hasJob
}

func (g *platformProcGuard) waitMainBeforeReap() {}

func (g *platformProcGuard) onMainReaped() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.procHandle != 0 {
		_ = windows.CloseHandle(g.procHandle)
		g.procHandle = 0
	}
	g.mu.Unlock()
}

func (g *platformProcGuard) signalSoft() {
	g.signalHard()
}

func (g *platformProcGuard) signalHard() {
	if g == nil || g.pid <= 0 {
		return
	}
	g.mu.Lock()
	job, hasJob, released, procHandle := g.job, g.hasJob, g.released, g.procHandle
	g.mu.Unlock()
	if hasJob && !released && job != 0 {
		_ = windows.TerminateJobObject(job, 1)
		return
	}
	// 只通过启动时获取的内核进程句柄终止，绝不按 PID 重新查找防止 PID 复用误杀。
	if procHandle != 0 {
		_ = windows.TerminateProcess(procHandle, 1)
	}
}

// jobObjectBasicAccountingInformation 对应 Win32 JOBOBJECT_BASIC_ACCOUNTING_INFORMATION 固定 ABI 布局（48 字节）。
type jobObjectBasicAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

func (g *platformProcGuard) isGroupAlive(mainExited bool) bool {
	if g == nil || g.pid <= 0 {
		return false
	}
	g.mu.Lock()
	job, hasJob, released := g.job, g.hasJob, g.released
	g.mu.Unlock()
	if hasJob && !released && job != 0 {
		var acct jobObjectBasicAccountingInformation
		var retLen uint32
		if err := windows.QueryInformationJobObject(
			job,
			windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&acct)),
			uint32(unsafe.Sizeof(acct)),
			&retLen,
		); err == nil {
			return acct.ActiveProcesses > 0
		}
		return true
	}
	return !mainExited
}

func (g *platformProcGuard) terminateTree(mainDone <-chan struct{}, grace, killWait time.Duration) (bool, string) {
	if g == nil || g.pid <= 0 {
		return true, "进程未启动或已退出"
	}
	g.signalHard()
	limit := grace + killWait
	if limit <= 0 {
		limit = time.Second
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()

	mainExited := false
	check := func() bool {
		if !mainExited {
			select {
			case <-mainDone:
				mainExited = true
			default:
			}
		}
		return mainExited && !g.isGroupAlive(true)
	}
	if check() {
		if g.hasJob {
			return true, "进程树已通过 Windows Job Object 确认终止"
		}
		return false, "主进程已退出，但未获得 Windows Job Object 句柄，无法核实外部孙进程状态"
	}
	for {
		select {
		case <-mainDone:
			mainExited = true
			if !g.isGroupAlive(true) {
				if g.hasJob {
					return true, "进程树已通过 Windows Job Object 确认终止"
				}
				return false, "主进程已退出，但未获得 Windows Job Object 句柄，无法核实外部孙进程状态"
			}
		case <-ticker.C:
			if check() {
				if g.hasJob {
					return true, "进程树已通过 Windows Job Object 确认终止"
				}
				return false, "主进程已退出，但未获得 Windows Job Object 句柄，无法核实外部孙进程状态"
			}
		case <-deadline.C:
			if check() {
				if g.hasJob {
					return true, "进程树已通过 Windows Job Object 确认终止"
				}
				return false, "主进程已退出，但未获得 Windows Job Object 句柄，无法核实外部孙进程状态"
			}
			return false, "Windows 进程树终止未确认"
		}
	}
}

func (g *platformProcGuard) release() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.procHandle != 0 {
		_ = windows.CloseHandle(g.procHandle)
		g.procHandle = 0
	}
	if g.hasJob && !g.released && g.job != 0 {
		_ = windows.CloseHandle(g.job)
		g.job = 0
		g.released = true
	}
}
