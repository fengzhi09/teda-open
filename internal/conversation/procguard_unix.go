//go:build unix && !linux

package conversation

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type platformProcGuard struct {
	mu             sync.Mutex
	pid            int
	pgid           int
	ownGroup       bool
	hostPGID       int
	selfPID        int
	mainReaped     bool
	confirmedEmpty bool
}

func prepareHostCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func attachPlatformProcGuard(cmd *exec.Cmd) *platformProcGuard {
	pid := 0
	if cmd != nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	return attachUnixProcGuard(pid, os.Getpid(), syscall.Getpgrp(), syscall.Getpgid)
}

func attachUnixProcGuard(pid, selfPID, hostPGID int, getpgid func(int) (int, error)) *platformProcGuard {
	g := &platformProcGuard{
		pid:      pid,
		hostPGID: hostPGID,
		selfPID:  selfPID,
	}
	if pid <= 1 || pid == selfPID {
		return g
	}
	// 仅在 Getpgid 实测成功且确为独立进程组时认组，禁止失败或不匹配时乐观置 ownGroup=true。
	if pgid, err := getpgid(pid); err == nil && pgid == pid && pgid > 1 && pgid != hostPGID && pgid != selfPID {
		g.pgid = pgid
		g.ownGroup = true
	}
	return g
}

// probeVerifiedChildPGID 在非 Linux Unix 仅实测 Getpgid，无法核对 /proc starttime 时标明 identityVerified=false。
func probeVerifiedChildPGID(pid int) (int, bool) {
	selfPID := os.Getpid()
	hostPGID := syscall.Getpgrp()
	if pid <= 1 || pid == selfPID {
		return 0, false
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid <= 1 || pgid == hostPGID || pgid == selfPID {
		return 0, false
	}
	return pgid, false
}

func (g *platformProcGuard) pgidValue() int {
	if g == nil || !g.ownGroup {
		return 0
	}
	return g.pgid
}

func (g *platformProcGuard) backendName() string {
	return "host-pgid-unix"
}

func (g *platformProcGuard) guardMeta() processGuardMeta {
	// 非 Linux Unix 缺少 /proc starttime 核验与内核 Pdeathsig，无监督器时均明确标为未核实。
	return processGuardMeta{
		IdentityVerification: IdentityVerificationUnverified,
		OwnerDeathGuard:      OwnerDeathGuardUnverified,
	}
}

func (g *platformProcGuard) canConfirmCleanExit() bool {
	return g != nil && g.ownGroup
}

func (g *platformProcGuard) waitMainBeforeReap() {}

func (g *platformProcGuard) onMainReaped() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.mainReaped = true
	g.mu.Unlock()
}

func (g *platformProcGuard) signalChecked(sig syscall.Signal) {
	if g == nil || g.pid <= 1 {
		return
	}
	g.mu.Lock()
	reaped := g.mainReaped
	confirmedEmpty := g.confirmedEmpty
	g.mu.Unlock()
	if confirmedEmpty {
		return
	}
	if g.ownGroup && g.pgid > 1 && g.pgid != g.hostPGID && g.pgid != g.selfPID {
		if !reaped {
			// 主进程尚未回收时，发信号前再次核对主进程仍在原独立进程组中。
			if curPGID, err := syscall.Getpgid(g.pid); err == nil && curPGID == g.pgid {
				_ = syscall.Kill(-g.pgid, sig)
				return
			}
			// 主进程已切组或 Getpgid 异常，拒绝按未确认组号发组信号，只发给尚未回收的直接子进程。
			_ = syscall.Kill(g.pid, sig)
			return
		}
		_ = syscall.Kill(-g.pgid, sig)
		return
	}
	if !reaped {
		_ = syscall.Kill(g.pid, sig)
	}
}

func (g *platformProcGuard) signalSoft() {
	g.signalChecked(syscall.SIGTERM)
}

func (g *platformProcGuard) signalHard() {
	g.signalChecked(syscall.SIGKILL)
}

func (g *platformProcGuard) isGroupAlive(mainExited bool) bool {
	if g == nil || g.pid <= 1 {
		return false
	}
	g.mu.Lock()
	confirmedEmpty := g.confirmedEmpty
	g.mu.Unlock()
	if confirmedEmpty {
		return false
	}
	if g.ownGroup && g.pgid > 1 && g.pgid != g.hostPGID && g.pgid != g.selfPID {
		err := syscall.Kill(-g.pgid, 0)
		if err == nil || errors.Is(err, syscall.EPERM) {
			return true
		}
		if !mainExited {
			err = syscall.Kill(g.pid, 0)
			return err == nil || errors.Is(err, syscall.EPERM)
		}
		g.mu.Lock()
		g.confirmedEmpty = true
		g.mu.Unlock()
		return false
	}
	if mainExited {
		return false
	}
	err := syscall.Kill(g.pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (g *platformProcGuard) terminateTree(mainDone <-chan struct{}, grace, killWait time.Duration) (bool, string) {
	if g == nil || g.pid <= 1 {
		return true, "进程未启动或已退出"
	}
	g.signalSoft()
	if g.waitExit(mainDone, grace) {
		if !g.ownGroup {
			return false, "主进程已退出，但未核实独立进程组归属，无法确认无子进程残留"
		}
		return true, "进程与同组子进程已在 SIGTERM 后确认退出，组外后代状态未核实"
	}
	g.signalHard()
	if g.waitExit(mainDone, killWait) {
		if !g.ownGroup {
			return false, "主进程已退出，但未核实独立进程组归属，无法确认无子进程残留"
		}
		return true, "进程与同组子进程已在 SIGKILL 后确认退出，组外后代状态未核实"
	}
	return false, "进程组在 SIGKILL 后仍未确认退出"
}

func (g *platformProcGuard) waitExit(mainDone <-chan struct{}, limit time.Duration) bool {
	if limit <= 0 {
		return false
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
		return true
	}
	for {
		select {
		case <-mainDone:
			mainExited = true
			if !g.isGroupAlive(true) {
				return true
			}
		case <-ticker.C:
			if check() {
				return true
			}
		case <-deadline.C:
			return check()
		}
	}
}

func (g *platformProcGuard) release() {}
