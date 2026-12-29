//go:build unix && !linux

package conversation

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

func enableHelperSubreaper() bool { return false }

func prepareSupervisorCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func prepareSupervisedChildCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func readSelfSupervisorIdentity() (pid, pgid int, startTicks uint64, uid uint32, hasUID bool) {
	return os.Getpid(), syscall.Getpgrp(), 0, uint32(os.Geteuid()), true
}

func buildSupervisedReadyMsg(childGuard *platformProcGuard, _ bool, supPID, supPGID int, _ uint64) procGuardReadyMsg {
	ownerGuard := OwnerDeathGuardUnverified
	if childGuard != nil && childGuard.ownGroup {
		// 非 Linux Unix 无 PR_SET_CHILD_SUBREAPER，拥有者强杀时仅能通过父死管道清理同进程组。
		ownerGuard = OwnerDeathGuardVerifiedPGID
	}
	childPID := 0
	childPGID := 0
	if childGuard != nil {
		childPID = childGuard.pid
		childPGID = childGuard.pgidValue()
	}
	return procGuardReadyMsg{
		OK:                   true,
		SupervisorPID:        supPID,
		SupervisorPGID:       supPGID,
		ChildPID:             childPID,
		ChildPGID:            childPGID,
		SubreaperVerified:    false,
		IdentityVerification: IdentityVerificationUnverified,
		OwnerDeathGuard:      ownerGuard,
		Backend:              "host-supervisor-unix",
	}
}

func buildOwnerChildVerifyGuard(ready procGuardReadyMsg) *platformProcGuard {
	if ready.ChildPID <= 1 {
		return nil
	}
	hostPGID := syscall.Getpgrp()
	selfPID := os.Getpid()
	ownGroup := ready.ChildPGID > 1 && ready.ChildPGID == ready.ChildPID && ready.ChildPGID != hostPGID && ready.ChildPGID != selfPID
	pgid := 0
	if ownGroup {
		pgid = ready.ChildPGID
	}
	return &platformProcGuard{
		pid:      ready.ChildPID,
		pgid:     pgid,
		ownGroup: ownGroup,
		hostPGID: hostPGID,
		selfPID:  selfPID,
	}
}

func reapSubreapedZombies(_ bool) bool { return false }

func hasSupervisedDescendants(childGuard *platformProcGuard, _ bool, _ int, _ uint64, _ uint32, _ bool) bool {
	return childGuard != nil && childGuard.isGroupAlive(true)
}

func signalSupervisedTree(childGuard *platformProcGuard, _ bool, _ int, _ uint64, _ uint32, _ bool, sig syscall.Signal) {
	if childGuard == nil {
		return
	}
	childGuard.signalChecked(sig)
}

func cleanupSupervisedTree(
	childGuard *platformProcGuard,
	childDone <-chan struct{},
	_ bool,
	_ int,
	_ uint64,
	_ uint32,
	_ bool,
	grace, killWait time.Duration,
) bool {
	if childGuard == nil {
		return true
	}
	confirmed, _ := childGuard.terminateTree(childDone, grace, killWait)
	return confirmed
}
