//go:build linux

package conversation

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type linuxProcStat struct {
	pid        int
	ppid       int
	pgid       int
	state      byte
	startTicks uint64
	uid        uint32
	hasUID     bool
}

type linuxSignalTarget struct {
	pid        int
	startTicks uint64
	isLeader   bool
}

type platformProcGuard struct {
	mu               sync.Mutex
	pid              int
	pgid             int
	ownGroup         bool
	startTicks       uint64
	uid              uint32
	hasUID           bool
	identityVerified bool
	hostPGID         int
	selfPID          int
	pidfd            int // -1 表示未持有或已关闭

	snapshotTaken       bool
	emptyBeforeReap     bool
	mainReaped          bool
	leaderRecycled      bool
	groupConfirmedEmpty bool
	trackedMembers      map[int]uint64 // 已核实归属的活后代 pid -> starttime
}

func prepareHostCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}

func attachPlatformProcGuard(cmd *exec.Cmd) *platformProcGuard {
	pid := 0
	if cmd != nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	return attachLinuxProcGuard(
		pid,
		os.Getpid(),
		syscall.Getpgrp(),
		readLinuxProcStat,
		syscall.Getpgid,
		func(p int) (int, error) { return unix.PidfdOpen(p, 0) },
	)
}

func attachLinuxProcGuard(
	pid, selfPID, hostPGID int,
	readStat func(int) (linuxProcStat, error),
	getpgid func(int) (int, error),
	openPidfd func(int) (int, error),
) *platformProcGuard {
	g := &platformProcGuard{
		pid:            pid,
		hostPGID:       hostPGID,
		selfPID:        selfPID,
		pidfd:          -1,
		trackedMembers: map[int]uint64{},
	}
	if pid <= 1 || pid == selfPID {
		return g
	}
	// 严格核实子进程 /proc/<pid>/stat 的 pid、ppid 与 starttime，禁止凭同 PID 或乐观假设认领。
	st, statErr := readStat(pid)
	if statErr == nil && st.pid == pid && st.startTicks > 0 && st.ppid == selfPID {
		g.identityVerified = true
		g.startTicks = st.startTicks
		g.uid = st.uid
		g.hasUID = st.hasUID
	}
	// 只有在实测 Getpgid 与 /proc stat 一致且确为独立进程组（不等于宿主进程组或自身 PID）时才认组；
	// 严禁在 Getpgid 失败或不匹配时乐观置 ownGroup=true。
	if g.identityVerified {
		if pgid, err := getpgid(pid); err == nil && pgid == pid && st.pgid == pid && pgid > 1 && pgid != hostPGID && pgid != selfPID {
			g.pgid = pgid
			g.ownGroup = true
		}
		if openPidfd != nil {
			if fd, err := openPidfd(pid); err == nil && fd >= 0 {
				g.pidfd = fd
			}
		}
	}
	return g
}

// probeVerifiedChildPGID 核实直接子进程的真实 OS PGID；
// 绝不把 PID 盲填为 PGID，无法核实时返回 (0, false)。
func probeVerifiedChildPGID(pid int) (int, bool) {
	return probeVerifiedLinuxChildPGID(pid, os.Getpid(), syscall.Getpgrp(), readLinuxProcStat, syscall.Getpgid)
}

func probeVerifiedLinuxChildPGID(
	pid, selfPID, hostPGID int,
	readStat func(int) (linuxProcStat, error),
	getpgid func(int) (int, error),
) (int, bool) {
	if pid <= 1 || pid == selfPID {
		return 0, false
	}
	st, statErr := readStat(pid)
	if statErr != nil || st.pid != pid || st.startTicks == 0 || st.ppid != selfPID {
		return 0, false
	}
	pgid, pgErr := getpgid(pid)
	if pgErr != nil || pgid <= 1 || pgid != st.pgid || pgid == hostPGID || pgid == selfPID {
		return 0, true
	}
	return pgid, true
}

func (g *platformProcGuard) pgidValue() int {
	if g == nil || !g.ownGroup {
		return 0
	}
	return g.pgid
}

func (g *platformProcGuard) backendName() string {
	return "host-pgid-linux"
}

func (g *platformProcGuard) guardMeta() processGuardMeta {
	if g == nil || !g.identityVerified {
		return processGuardMeta{
			IdentityVerification: IdentityVerificationUnverified,
			OwnerDeathGuard:      OwnerDeathGuardUnverified,
		}
	}
	idStatus := IdentityVerificationVerified
	if !g.ownGroup {
		idStatus = IdentityVerificationUnverified
	}
	// 无监督器时 Linux Pdeathsig 只覆盖直接子进程，拥有者被 SIGKILL 时孙进程可能遗留，如实披露。
	return processGuardMeta{
		IdentityVerification: idStatus,
		OwnerDeathGuard:      OwnerDeathGuardDirectChildOnly,
	}
}

func (g *platformProcGuard) canConfirmCleanExit() bool {
	return g != nil && g.identityVerified && g.ownGroup
}

// waitMainBeforeReap 在 cmd.Wait() 真正回收僵尸前以 WNOWAIT 等待直接子进程退出，
// 趁原 PID 仍由内核锁定、不可复用时快照同组及直接子孙成员，彻底消除直接子早退与 PID 复用的竞态窗口。
func (g *platformProcGuard) waitMainBeforeReap() {
	if g == nil || g.pid <= 1 || !g.identityVerified {
		return
	}
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, g.pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return
		}
		break
	}
	g.snapshotBeforeReap()
}

func (g *platformProcGuard) snapshotBeforeReap() {
	st, err := readLinuxProcStat(g.pid)
	if err != nil || st.pid != g.pid || st.startTicks != g.startTicks {
		g.mu.Lock()
		g.snapshotTaken = true
		if err == nil && st.startTicks != g.startTicks {
			g.leaderRecycled = true
			g.emptyBeforeReap = true
			g.groupConfirmedEmpty = true
			clear(g.trackedMembers)
		}
		g.mu.Unlock()
		return
	}
	snap, scanErr := scanAllLinuxProcStats()
	if scanErr != nil {
		return
	}
	verified := discoverLinuxDescendants(snap, g.pid, g.pgid, g.ownGroup, g.startTicks, g.uid, g.hasUID, g.selfPID, g.hostPGID, true, nil)
	g.mu.Lock()
	g.snapshotTaken = true
	g.trackedMembers = verified
	if len(verified) == 0 {
		g.emptyBeforeReap = true
		if g.ownGroup {
			g.groupConfirmedEmpty = true
		}
	}
	g.mu.Unlock()
}

func (g *platformProcGuard) onMainReaped() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.mainReaped = true
	if g.pidfd >= 0 {
		_ = unix.Close(g.pidfd)
		g.pidfd = -1
	}
	g.mu.Unlock()
}

func (g *platformProcGuard) collectVerifiedTargets() (targets []linuxSignalTarget, recycled bool, unverified bool) {
	if g == nil || g.pid <= 1 {
		return nil, false, false
	}
	g.mu.Lock()
	if !g.identityVerified || g.startTicks == 0 {
		g.mu.Unlock()
		return nil, false, true
	}
	if g.leaderRecycled {
		g.mu.Unlock()
		return nil, true, false
	}
	if g.emptyBeforeReap || g.groupConfirmedEmpty {
		g.mu.Unlock()
		return nil, false, false
	}
	prevTracked := maps.Clone(g.trackedMembers)
	g.mu.Unlock()

	leaderOwned := false
	leaderAlive := false
	leaderStat, lErr := readLinuxProcStat(g.pid)
	switch {
	case lErr == nil:
		if leaderStat.startTicks != g.startTicks {
			// PID 已被操作系统复用给新进程：内核只有在原进程与原进程组全部消亡后才会复用该 PID，
			// 因此原受管树已结束，绝不得向该 PID 或其进程组发任何信号。
			g.mu.Lock()
			g.leaderRecycled = true
			g.groupConfirmedEmpty = true
			clear(g.trackedMembers)
			g.mu.Unlock()
			return nil, true, false
		}
		leaderOwned = true
		leaderAlive = leaderStat.state != 'Z'
	case os.IsNotExist(lErr) || errors.Is(lErr, syscall.ESRCH):
		// 直接子进程已退出并被回收，继续按已核实组与追踪后代检查是否仍有孙进程存活。
	default:
		return nil, false, true
	}

	snap, scanErr := scanAllLinuxProcStats()
	if scanErr != nil {
		return nil, false, true
	}
	if st, ok := snap[g.pid]; ok && st.startTicks != g.startTicks {
		g.mu.Lock()
		g.leaderRecycled = true
		g.groupConfirmedEmpty = true
		clear(g.trackedMembers)
		g.mu.Unlock()
		return nil, true, false
	}

	verified := discoverLinuxDescendants(snap, g.pid, g.pgid, g.ownGroup, g.startTicks, g.uid, g.hasUID, g.selfPID, g.hostPGID, leaderOwned, prevTracked)

	g.mu.Lock()
	if !g.emptyBeforeReap && !g.groupConfirmedEmpty && !g.leaderRecycled {
		g.trackedMembers = verified
	}
	g.mu.Unlock()

	targets = make([]linuxSignalTarget, 0, len(verified)+1)
	if leaderAlive {
		targets = append(targets, linuxSignalTarget{pid: g.pid, startTicks: g.startTicks, isLeader: true})
	}
	for mpid, mTicks := range verified {
		targets = append(targets, linuxSignalTarget{pid: mpid, startTicks: mTicks})
	}
	return targets, false, false
}

func discoverLinuxDescendants(
	snap map[int]linuxProcStat,
	leaderPID, pgid int,
	ownGroup bool,
	leaderStartTicks uint64,
	uid uint32,
	hasUID bool,
	selfPID, hostPGID int,
	leaderOwned bool,
	prevTracked map[int]uint64,
) map[int]uint64 {
	verified := make(map[int]uint64)
	eligible := func(st linuxProcStat) bool {
		if st.pid <= 1 || st.pid == selfPID || st.pid == leaderPID || st.state == 'Z' {
			return false
		}
		if hasUID && (!st.hasUID || st.uid != uid) {
			return false
		}
		return true
	}

	// 1. 保留先前已核实且 starttime 仍完全匹配的存活后代（跨直接子退出场景）。
	for mpid, mTicks := range prevTracked {
		if mTicks == 0 {
			continue
		}
		if st, ok := snap[mpid]; ok && eligible(st) && st.startTicks == mTicks {
			verified[mpid] = mTicks
		}
	}

	// 2. 仅当已核实独立进程组（ownGroup==true 且不等于宿主组与自身 PID）时，纳入同组且启动时间不早于主进程的成员。
	if ownGroup && pgid > 1 && pgid != hostPGID && pgid != selfPID && leaderStartTicks > 0 {
		for _, st := range snap {
			if !eligible(st) {
				continue
			}
			if st.pgid == pgid && st.startTicks >= leaderStartTicks {
				verified[st.pid] = st.startTicks
			}
		}
	}

	// 3. 沿已核实父子关系（ppid + starttime 单调不早于父进程）做不动点扩展，覆盖修改了 PGID 的后代。
	for {
		added := false
		for _, st := range snap {
			if !eligible(st) {
				continue
			}
			if _, exists := verified[st.pid]; exists {
				continue
			}
			if leaderOwned && st.ppid == leaderPID && st.startTicks >= leaderStartTicks {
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
	return verified
}

func (g *platformProcGuard) signalTarget(t linuxSignalTarget, sig syscall.Signal) {
	if t.pid <= 1 || t.pid == g.selfPID || t.startTicks == 0 {
		return
	}
	if t.isLeader {
		g.mu.Lock()
		fd := g.pidfd
		if fd >= 0 {
			st, err := readLinuxProcStat(t.pid)
			if err == nil && st.pid == t.pid && st.startTicks == t.startTicks && (!g.hasUID || (st.hasUID && st.uid == g.uid)) {
				_ = unix.PidfdSendSignal(fd, sig, nil, 0)
			}
			g.mu.Unlock()
			return
		}
		g.mu.Unlock()
	}
	signalVerifiedLinuxPID(t.pid, t.startTicks, g.uid, g.hasUID, sig)
}

// signalVerifiedLinuxPID 优先使用 pidfd_open + 二次核验 /proc/<pid>/stat starttime 与 UID 后再发信号，
// 彻底杜绝 PID 复用引起的 TOCTOU 误杀，且即时关闭临时 pidfd 防止句柄泄漏。
func signalVerifiedLinuxPID(pid int, expectedStartTicks uint64, expectedUID uint32, hasUID bool, sig syscall.Signal) {
	if pid <= 1 || pid == os.Getpid() || expectedStartTicks == 0 {
		return
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err == nil {
		defer unix.Close(fd)
		st, sErr := readLinuxProcStat(pid)
		if sErr != nil || st.pid != pid || st.startTicks != expectedStartTicks {
			return
		}
		if hasUID && (!st.hasUID || st.uid != expectedUID) {
			return
		}
		_ = unix.PidfdSendSignal(fd, sig, nil, 0)
		return
	}
	if !errors.Is(err, syscall.ENOSYS) {
		return
	}
	st, sErr := readLinuxProcStat(pid)
	if sErr != nil || st.pid != pid || st.startTicks != expectedStartTicks {
		return
	}
	if hasUID && (!st.hasUID || st.uid != expectedUID) {
		return
	}
	_ = syscall.Kill(pid, sig)
}

func (g *platformProcGuard) signalVerified(sig syscall.Signal) {
	targets, recycled, unverified := g.collectVerifiedTargets()
	if recycled || unverified || len(targets) == 0 {
		return
	}
	for _, t := range targets {
		g.signalTarget(t, sig)
	}
}

func (g *platformProcGuard) signalSoft() {
	if g == nil || g.pid <= 1 {
		return
	}
	g.signalVerified(syscall.SIGTERM)
}

func (g *platformProcGuard) signalHard() {
	if g == nil || g.pid <= 1 {
		return
	}
	g.signalVerified(syscall.SIGKILL)
}

func (g *platformProcGuard) isGroupAlive(mainExited bool) bool {
	if g == nil || g.pid <= 1 {
		return false
	}
	targets, recycled, unverified := g.collectVerifiedTargets()
	if recycled {
		return false
	}
	if unverified {
		return true
	}
	if len(targets) > 0 {
		return true
	}
	if mainExited && g.ownGroup {
		g.mu.Lock()
		g.groupConfirmedEmpty = true
		clear(g.trackedMembers)
		g.mu.Unlock()
		return false
	}
	return false
}

func (g *platformProcGuard) terminateTree(mainDone <-chan struct{}, grace, killWait time.Duration) (bool, string) {
	if g == nil || g.pid <= 1 {
		return true, "进程未启动或已退出"
	}
	if !g.identityVerified {
		return false, "未核实受管进程归属身份（pid/ppid/starttime），拒绝盲发信号"
	}
	g.signalSoft()
	if g.waitExit(mainDone, grace, false) {
		if !g.ownGroup {
			return false, "主进程已退出，但未核实独立进程组归属，无法确认无子进程残留"
		}
		return true, "进程与同组子进程已在 SIGTERM 后确认退出"
	}
	g.signalHard()
	if g.waitExit(mainDone, killWait, true) {
		if !g.ownGroup {
			return false, "主进程已退出，但未核实独立进程组归属，无法确认无子进程残留"
		}
		return true, "进程与同组子进程已在 SIGKILL 后确认退出"
	}
	return false, "进程组在 SIGKILL 后仍未确认退出"
}

func (g *platformProcGuard) waitExit(mainDone <-chan struct{}, limit time.Duration, hardPhase bool) bool {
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
				mainDone = nil
			default:
			}
		}
		if hardPhase {
			// 在 SIGKILL 阶段如发现已核实后代新派生的孙进程，立即补发核验后的 SIGKILL。
			g.signalHard()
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
			mainDone = nil
			if hardPhase {
				g.signalHard()
			}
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

func (g *platformProcGuard) release() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.pidfd >= 0 {
		_ = unix.Close(g.pidfd)
		g.pidfd = -1
	}
	clear(g.trackedMembers)
	g.mu.Unlock()
}

func readLinuxProcStat(pid int) (linuxProcStat, error) {
	if pid <= 0 {
		return linuxProcStat{}, errors.New("invalid pid")
	}
	procDir := fmt.Sprintf("/proc/%d", pid)
	raw, err := os.ReadFile(procDir + "/stat")
	if err != nil {
		return linuxProcStat{}, err
	}
	st, err := parseLinuxProcStat(string(raw))
	if err != nil {
		return linuxProcStat{}, err
	}
	if st.pid != pid {
		return linuxProcStat{}, errors.New("proc stat pid mismatch")
	}
	if fi, sErr := os.Stat(procDir); sErr == nil {
		if sys, ok := fi.Sys().(*syscall.Stat_t); ok {
			st.uid = sys.Uid
			st.hasUID = true
		}
	}
	return st, nil
}

func parseLinuxProcStat(s string) (linuxProcStat, error) {
	lparen := strings.IndexByte(s, '(')
	rparen := strings.LastIndexByte(s, ')')
	if lparen <= 0 || rparen < lparen || rparen+2 >= len(s) {
		return linuxProcStat{}, errors.New("invalid proc stat")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(s[:lparen]))
	if err != nil || pid <= 0 {
		return linuxProcStat{}, errors.New("invalid proc stat pid")
	}
	fields := strings.Fields(s[rparen+2:])
	if len(fields) <= 19 || len(fields[0]) == 0 {
		return linuxProcStat{}, errors.New("short proc stat")
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return linuxProcStat{}, errors.New("invalid proc stat ppid")
	}
	pgid, err := strconv.Atoi(fields[2])
	if err != nil {
		return linuxProcStat{}, errors.New("invalid proc stat pgid")
	}
	startTicks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil || startTicks == 0 {
		return linuxProcStat{}, errors.New("invalid proc stat starttime")
	}
	return linuxProcStat{
		pid:        pid,
		ppid:       ppid,
		pgid:       pgid,
		state:      fields[0][0],
		startTicks: startTicks,
	}, nil
}

func scanAllLinuxProcStats() (map[int]linuxProcStat, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	out := make(map[int]linuxProcStat, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 1 {
			continue
		}
		st, err := readLinuxProcStat(pid)
		if err != nil {
			continue
		}
		out[pid] = st
	}
	return out, nil
}
