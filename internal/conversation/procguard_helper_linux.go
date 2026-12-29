//go:build linux

package conversation

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func enableHelperSubreaper() bool {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return false
	}
	var enabled int32
	if err := unix.Prctl(unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(&enabled)), 0, 0, 0); err != nil {
		return false
	}
	return enabled == 1
}

func prepareSupervisorCmd(cmd *exec.Cmd) {
	// 监督器故意不设 Pdeathsig=SIGKILL，而是通过 ctrlR EOF 感知拥有者强杀并完成全进程树回收后再退出。
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func prepareSupervisedChildCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}

func readSelfSupervisorIdentity() (pid, pgid int, startTicks uint64, uid uint32, hasUID bool) {
	pid = os.Getpid()
	pgid = syscall.Getpgrp()
	if st, err := readLinuxProcStat(pid); err == nil {
		startTicks = st.startTicks
		uid = st.uid
		hasUID = st.hasUID
		if st.pgid > 0 {
			pgid = st.pgid
		}
	}
	return pid, pgid, startTicks, uid, hasUID
}

func buildSupervisedReadyMsg(childGuard *platformProcGuard, subreaperVerified bool, supPID, supPGID int, supStartTicks uint64) procGuardReadyMsg {
	idStatus := IdentityVerificationUnverified
	if childGuard != nil && childGuard.identityVerified && childGuard.ownGroup {
		idStatus = IdentityVerificationVerified
	}
	ownerGuard := OwnerDeathGuardUnverified
	backend := "host-supervisor-linux"
	switch {
	case subreaperVerified && childGuard != nil && childGuard.identityVerified:
		ownerGuard = OwnerDeathGuardVerifiedTree
		backend = "host-subreaper-linux"
	case childGuard != nil && childGuard.identityVerified && childGuard.ownGroup:
		ownerGuard = OwnerDeathGuardVerifiedPGID
	}
	childPID := 0
	childPGID := 0
	var childTicks uint64
	if childGuard != nil {
		childPID = childGuard.pid
		childPGID = childGuard.pgidValue()
		childTicks = childGuard.startTicks
	}
	return procGuardReadyMsg{
		OK:                   true,
		SupervisorPID:        supPID,
		SupervisorPGID:       supPGID,
		SupervisorStartTicks: supStartTicks,
		ChildPID:             childPID,
		ChildPGID:            childPGID,
		ChildStartTicks:      childTicks,
		SubreaperVerified:    subreaperVerified,
		IdentityVerification: idStatus,
		OwnerDeathGuard:      ownerGuard,
		Backend:              backend,
	}
}

func buildOwnerChildVerifyGuard(ready procGuardReadyMsg) *platformProcGuard {
	if ready.ChildPID <= 1 || ready.ChildStartTicks == 0 {
		return nil
	}
	uid := uint32(os.Geteuid())
	hostPGID := syscall.Getpgrp()
	selfPID := os.Getpid()
	ownGroup := ready.ChildPGID > 1 && ready.ChildPGID == ready.ChildPID && ready.ChildPGID != hostPGID && ready.ChildPGID != selfPID
	pgid := 0
	if ownGroup {
		pgid = ready.ChildPGID
	}
	return &platformProcGuard{
		pid:              ready.ChildPID,
		pgid:             pgid,
		ownGroup:         ownGroup,
		startTicks:       ready.ChildStartTicks,
		uid:              uid,
		hasUID:           true,
		identityVerified: true,
		hostPGID:         hostPGID,
		selfPID:          selfPID,
		pidfd:            -1,
		trackedMembers:   map[int]uint64{},
	}
}

// collectSubreapedDescendants 扫描所有挂到当前 Linux subreaper 下的后代进程（含脱离原进程组或 setsid 的孙进程），
// 严格核对 ppid 链、starttime >= supStartTicks 与 UID，绝不伤害无关进程。
func collectSubreapedDescendants(supPID, childPID int, supStartTicks uint64, supUID uint32, supHasUID bool) ([]linuxSignalTarget, bool) {
	if supPID <= 1 || supStartTicks == 0 {
		return nil, false
	}
	snap, err := scanAllLinuxProcStats()
	if err != nil {
		return nil, false
	}
	verified := map[int]uint64{}
	eligible := func(st linuxProcStat) bool {
		if st.pid <= 1 || st.pid == supPID || st.pid == childPID || st.state == 'Z' {
			return false
		}
		if supHasUID && (!st.hasUID || st.uid != supUID) {
			return false
		}
		return st.startTicks >= supStartTicks
	}
	for {
		added := false
		for _, st := range snap {
			if !eligible(st) {
				continue
			}
			if _, exists := verified[st.pid]; exists {
				continue
			}
			if st.ppid == supPID {
				verified[st.pid] = st.startTicks
				added = true
				continue
			}
			if pTicks, ok := verified[st.ppid]; ok && st.startTicks >= pTicks {
				verified[st.pid] = st.startTicks
				added = true
			}
		}
		if !added {
			break
		}
	}
	out := make([]linuxSignalTarget, 0, len(verified))
	for pid, ticks := range verified {
		out = append(out, linuxSignalTarget{pid: pid, startTicks: ticks})
	}
	return out, true
}

func reapSubreapedZombies(subreaperVerified bool) (anyChildrenLeft bool) {
	if !subreaperVerified {
		return false
	}
	for {
		var ws unix.WaitStatus
		wpid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.ECHILD) {
			return false
		}
		if wpid > 0 {
			continue
		}
		// wpid == 0 表示仍有未退出的子/重托管孙进程。
		return true
	}
}

func hasSupervisedDescendants(
	childGuard *platformProcGuard,
	subreaperVerified bool,
	supPID int,
	supStartTicks uint64,
	supUID uint32,
	supHasUID bool,
) bool {
	if childGuard != nil && childGuard.isGroupAlive(true) {
		return true
	}
	if subreaperVerified {
		if reapSubreapedZombies(true) {
			return true
		}
		childPID := 0
		if childGuard != nil {
			childPID = childGuard.pid
		}
		targets, ok := collectSubreapedDescendants(supPID, childPID, supStartTicks, supUID, supHasUID)
		if !ok || len(targets) > 0 {
			return true
		}
	}
	return false
}

func signalSupervisedTree(
	childGuard *platformProcGuard,
	subreaperVerified bool,
	supPID int,
	supStartTicks uint64,
	supUID uint32,
	supHasUID bool,
	sig syscall.Signal,
) {
	if childGuard != nil {
		childGuard.signalVerified(sig)
	}
	if subreaperVerified {
		childPID := 0
		if childGuard != nil {
			childPID = childGuard.pid
		}
		targets, ok := collectSubreapedDescendants(supPID, childPID, supStartTicks, supUID, supHasUID)
		if ok {
			for _, t := range targets {
				signalVerifiedLinuxPID(t.pid, t.startTicks, supUID, supHasUID, sig)
			}
		}
	}
}

func cleanupSupervisedTree(
	childGuard *platformProcGuard,
	childDone <-chan struct{},
	subreaperVerified bool,
	supPID int,
	supStartTicks uint64,
	supUID uint32,
	supHasUID bool,
	grace, killWait time.Duration,
) bool {
	if grace <= 0 {
		grace = 300 * time.Millisecond
	}
	if killWait <= 0 {
		killWait = 3 * time.Second
	}

	signalSupervisedTree(childGuard, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, syscall.SIGTERM)
	if waitSupervisedExit(childGuard, childDone, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, grace, false) {
		return true
	}

	signalSupervisedTree(childGuard, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, syscall.SIGKILL)
	return waitSupervisedExit(childGuard, childDone, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, killWait, true)
}

func waitSupervisedExit(
	childGuard *platformProcGuard,
	childDone <-chan struct{},
	subreaperVerified bool,
	supPID int,
	supStartTicks uint64,
	supUID uint32,
	supHasUID bool,
	limit time.Duration,
	hardPhase bool,
) bool {
	if limit <= 0 {
		return false
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()

	childExited := false
	check := func() bool {
		if !childExited {
			select {
			case <-childDone:
				childExited = true
				childDone = nil
			default:
			}
		}
		if hardPhase {
			signalSupervisedTree(childGuard, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, syscall.SIGKILL)
		}
		if !childExited {
			return false
		}
		// 仅在 childDone 关闭后再 Wait4(-1, WNOHANG)，确保绝不抢占 childCmd.Wait() 的回收状态。
		if hasSupervisedDescendants(childGuard, subreaperVerified, supPID, supStartTicks, supUID, supHasUID) {
			return false
		}
		if childGuard != nil && !childGuard.canConfirmCleanExit() && !subreaperVerified {
			return false
		}
		return true
	}

	if check() {
		return true
	}
	for {
		select {
		case <-childDone:
			childExited = true
			childDone = nil
			if check() {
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
