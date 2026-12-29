//go:build unix

package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	expectedSpecFD  = 3
	expectedCtrlFD  = 4
	expectedReadyFD = 5
)

func verifyPipeFD(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("管道描述符 fd=%d 不可用: %w", fd, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFIFO {
		return fmt.Errorf("描述符 fd=%d 不是私有匿名管道，拒绝执行", fd)
	}
	unix.CloseOnExec(fd)
	return nil
}

func redirectStdioToDevNull() {
	devNull, err := unix.Open(os.DevNull, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer unix.Close(devNull)
	_ = unix.Dup2(devNull, 0)
	_ = unix.Dup2(devNull, 1)
}

func runProcGuardHelperPlatform(args []string) error {
	// 拒绝在非等价权限（setuid/setgid）下执行任意子进程。
	if os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() {
		return errors.New("拒绝在 setuid/setgid 权限提升状态下运行 procguard helper")
	}

	fs := flag.NewFlagSet(ProcGuardHelperSubcommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	specFD := fs.Int("spec-fd", -1, "")
	ctrlFD := fs.Int("ctrl-fd", -1, "")
	readyFD := fs.Int("ready-fd", -1, "")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("procguard helper 参数不合法: %w", err)
	}
	if fs.NArg() != 0 {
		return errors.New("procguard helper 拒绝多余位置参数")
	}
	if *specFD != expectedSpecFD || *ctrlFD != expectedCtrlFD || *readyFD != expectedReadyFD {
		return errors.New("procguard helper 必须由受管宿主通过固定私有管道 FD 启动")
	}
	for _, fd := range []int{*specFD, *ctrlFD, *readyFD} {
		if err := verifyPipeFD(fd); err != nil {
			return err
		}
	}

	specFile := os.NewFile(uintptr(*specFD), "procguard-spec")
	ctrlFile := os.NewFile(uintptr(*ctrlFD), "procguard-ctrl")
	readyFile := os.NewFile(uintptr(*readyFD), "procguard-ready")
	defer func() {
		if specFile != nil {
			_ = specFile.Close()
		}
		if ctrlFile != nil {
			_ = ctrlFile.Close()
		}
		if readyFile != nil {
			_ = readyFile.Close()
		}
	}()

	writeReady := func(msg procGuardReadyMsg) {
		if readyFile == nil {
			return
		}
		if data, err := json.Marshal(msg); err == nil {
			_, _ = readyFile.Write(append(data, '\n'))
		}
		_ = readyFile.Close()
		readyFile = nil
	}

	var spec procGuardLaunchSpec
	dec := json.NewDecoder(io.LimitReader(specFile, procGuardSpecMaxBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		writeReady(procGuardReadyMsg{OK: false, Error: "解析启动规格失败"})
		return fmt.Errorf("解析 procguard 启动规格失败: %w", err)
	}
	_ = specFile.Close()
	specFile = nil

	if err := validateProcGuardLaunchSpec(spec); err != nil {
		writeReady(procGuardReadyMsg{OK: false, Error: err.Error()})
		return err
	}
	if os.Getppid() != spec.OwnerPID {
		writeReady(procGuardReadyMsg{OK: false, Error: "拥有者进程身份与父进程不符或已退出"})
		return errors.New("拥有者进程身份与父进程不符或已退出")
	}

	grace := time.Duration(spec.GraceMS) * time.Millisecond
	if grace <= 0 {
		grace = 300 * time.Millisecond
	}
	killWait := time.Duration(spec.KillWaitMS) * time.Millisecond
	if killWait <= 0 {
		killWait = 3 * time.Second
	}

	subreaperVerified := enableHelperSubreaper()
	supPID, supPGID, supStartTicks, supUID, supHasUID := readSelfSupervisorIdentity()

	// 监督器拦截 SIGHUP/SIGTERM/SIGINT，避免在清理后代前被直接中断。
	signal.Ignore(syscall.SIGHUP)
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	type childStartResult struct {
		cmd   *exec.Cmd
		guard *platformProcGuard
		err   error
	}
	startCh := make(chan childStartResult, 1)
	childDone := make(chan struct{})
	releaseChildThread := make(chan struct{})
	defer close(releaseChildThread)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		childCmd := exec.Command(spec.Program, spec.Args...)
		childCmd.Dir = spec.Dir
		childCmd.Env = spec.Env
		childCmd.Stdin = os.Stdin
		childCmd.Stdout = os.Stdout
		childCmd.Stderr = io.Discard
		prepareSupervisedChildCmd(childCmd)

		if err := childCmd.Start(); err != nil {
			startCh <- childStartResult{err: err}
			close(childDone)
			return
		}
		// 子进程已继承 stdin/stdout；立即把监督器自身 fd 0/1 重定向到 /dev/null，保证直连管道精确 EOF。
		redirectStdioToDevNull()
		childGuard := attachPlatformProcGuard(childCmd)
		startCh <- childStartResult{cmd: childCmd, guard: childGuard}

		childGuard.waitMainBeforeReap()
		_ = childCmd.Wait()
		childGuard.onMainReaped()
		close(childDone)

		// 保持绑定 OS 线程存活直到 helper 退出，避免 Linux Pdeathsig 因 Go 线程退出误触发。
		<-releaseChildThread
	}()

	started := <-startCh
	if started.err != nil {
		writeReady(procGuardReadyMsg{OK: false, Error: started.err.Error()})
		return started.err
	}
	childGuard := started.guard
	defer childGuard.release()

	readyMsg := buildSupervisedReadyMsg(childGuard, subreaperVerified, supPID, supPGID, supStartTicks)
	writeReady(readyMsg)

	// 监听控制/父死管道：拥有者任何关闭、崩溃或 SIGKILL 都会立刻关闭写端并触发 EOF。
	type stopBudget struct{ grace, killWait time.Duration }
	defaultBudget := stopBudget{grace: grace, killWait: killWait}
	softCh := make(chan struct{}, 1)
	stopCh := make(chan stopBudget, 1)
	go func() {
		sc := bufio.NewScanner(ctrlFile)
		sc.Buffer(make([]byte, 4096), 64*1024)
		for sc.Scan() {
			var cmd procGuardCtrlCmd
			if json.Unmarshal(sc.Bytes(), &cmd) != nil {
				continue
			}
			switch cmd.Action {
			case "soft":
				select {
				case softCh <- struct{}{}:
				default:
				}
			case "stop":
				budget := defaultBudget
				if cmd.GraceMS > 0 && cmd.GraceMS <= procGuardMaxTimeoutMS {
					budget.grace = time.Duration(cmd.GraceMS) * time.Millisecond
				}
				if cmd.KillWaitMS > 0 && cmd.KillWaitMS <= procGuardMaxTimeoutMS {
					budget.killWait = time.Duration(cmd.KillWaitMS) * time.Millisecond
				}
				select {
				case stopCh <- budget:
				default:
				}
				return
			}
		}
		select {
		case stopCh <- defaultBudget:
		default:
		}
	}()

	// 若拥有者在发送 ready 前极短窗口已退出，立刻执行整树清理。
	if os.Getppid() != spec.OwnerPID {
		if !cleanupSupervisedTree(childGuard, childDone, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, grace, killWait) {
			return ErrProcGuardHelperUnconfirmed
		}
		return nil
	}

	for {
		select {
		case <-softCh:
			signalSupervisedTree(childGuard, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, syscall.SIGTERM)
		case budget := <-stopCh:
			if !cleanupSupervisedTree(childGuard, childDone, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, budget.grace, budget.killWait) {
				return ErrProcGuardHelperUnconfirmed
			}
			return nil
		case <-sigCh:
			if !cleanupSupervisedTree(childGuard, childDone, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, grace, killWait) {
				return ErrProcGuardHelperUnconfirmed
			}
			return nil
		case <-childDone:
			// 直接子进程（可能是包装进程）已退出；若无残留后代则立刻退出，否则立即清理残留孙进程。
			if !hasSupervisedDescendants(childGuard, subreaperVerified, supPID, supStartTicks, supUID, supHasUID) {
				reapSubreapedZombies(subreaperVerified)
				return nil
			}
			if !cleanupSupervisedTree(childGuard, childDone, subreaperVerified, supPID, supStartTicks, supUID, supHasUID, grace, killWait) {
				return ErrProcGuardHelperUnconfirmed
			}
			return nil
		}
	}
}

func startSupervisedHostPeerProcess(
	ctx context.Context,
	helperCfg ProcGuardHelperConfig,
	program string,
	args []string,
	dir string,
	env []string,
) (*hostPeerProcess, error) {
	if err := ValidateProcGuardHelperConfig(helperCfg); err != nil {
		return nil, err
	}
	progAbs := strings.TrimSpace(program)
	if !filepath.IsAbs(progAbs) {
		found, err := exec.LookPath(progAbs)
		if err != nil {
			return nil, err
		}
		progAbs, err = filepath.Abs(found)
		if err != nil {
			return nil, err
		}
	}
	dirAbs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}

	grace := procTermGrace
	if grace <= 0 {
		grace = 300 * time.Millisecond
	}
	killWait := joinTimeout
	if killWait <= 0 {
		killWait = 3 * time.Second
	}
	spec := procGuardLaunchSpec{
		Version:    procGuardSpecVersion,
		OwnerPID:   os.Getpid(),
		Program:    progAbs,
		Args:       append([]string(nil), args...),
		Dir:        dirAbs,
		Env:        append([]string(nil), env...),
		GraceMS:    minInt64(grace.Milliseconds(), procGuardMaxTimeoutMS),
		KillWaitMS: minInt64(killWait.Milliseconds(), procGuardMaxTimeoutMS),
	}
	if err := validateProcGuardLaunchSpec(spec); err != nil {
		return nil, err
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, err
	}
	specR, specW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}
	ctrlR, ctrlW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = specR.Close()
		_ = specW.Close()
		return nil, err
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = specR.Close()
		_ = specW.Close()
		_ = ctrlR.Close()
		_ = ctrlW.Close()
		return nil, err
	}

	helperArgs := make([]string, 0, len(helperCfg.Args)+3)
	helperArgs = append(helperArgs, helperCfg.Args...)
	helperArgs = append(helperArgs,
		fmt.Sprintf("--spec-fd=%d", expectedSpecFD),
		fmt.Sprintf("--ctrl-fd=%d", expectedCtrlFD),
		fmt.Sprintf("--ready-fd=%d", expectedReadyFD),
	)
	cmd := exec.Command(helperCfg.Executable, helperArgs...)
	cmd.Dir = dirAbs
	cmd.Env = minimalHelperEnv(os.Environ())
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = io.Discard
	cmd.ExtraFiles = []*os.File{specR, ctrlR, readyW}
	prepareSupervisorCmd(cmd)

	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = specR.Close()
		_ = specW.Close()
		_ = ctrlR.Close()
		_ = ctrlW.Close()
		_ = readyR.Close()
		_ = readyW.Close()
		return nil, err
	}
	// 子进程已继承这些端，父进程立刻关闭不需要的端，确保精确 EOF 与零句柄泄漏。
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = specR.Close()
	_ = ctrlR.Close()
	_ = readyW.Close()

	supGuard := attachPlatformProcGuard(cmd)
	abortStartup := func(cause error) error {
		_ = specW.Close()
		_ = readyR.Close()
		_ = ctrlW.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		done := make(chan struct{})
		go func() {
			supGuard.waitMainBeforeReap()
			_ = cmd.Wait()
			supGuard.onMainReaped()
			close(done)
		}()
		_, _ = supGuard.terminateTree(done, 100*time.Millisecond, time.Second)
		supGuard.release()
		return cause
	}

	specBytes, err := json.Marshal(spec)
	if err != nil {
		return nil, abortStartup(err)
	}
	if _, err := specW.Write(append(specBytes, '\n')); err != nil {
		return nil, abortStartup(fmt.Errorf("写入 procguard 启动规格失败: %w", err))
	}
	_ = specW.Close()

	type readyRes struct {
		msg procGuardReadyMsg
		err error
	}
	readyCh := make(chan readyRes, 1)
	go func() {
		var msg procGuardReadyMsg
		dec := json.NewDecoder(io.LimitReader(readyR, 64*1024))
		err := dec.Decode(&msg)
		readyCh <- readyRes{msg: msg, err: err}
	}()

	var ready procGuardReadyMsg
	select {
	case res := <-readyCh:
		_ = readyR.Close()
		if res.err != nil {
			return nil, abortStartup(fmt.Errorf("读取 procguard 启动回执失败: %w", res.err))
		}
		ready = res.msg
	case <-time.After(time.Duration(procGuardReadyTimeoutMS) * time.Millisecond):
		_ = readyR.Close()
		return nil, abortStartup(errors.New("等待 procguard 启动回执超时"))
	}

	if !ready.OK || ready.ChildPID <= 1 || ready.SupervisorPID != cmd.Process.Pid {
		msg := strings.TrimSpace(ready.Error)
		if msg == "" {
			msg = "procguard 启动受管子进程失败"
		}
		return nil, abortStartup(errors.New(msg))
	}

	childVerifyGuard := buildOwnerChildVerifyGuard(ready)
	meta := processGuardMeta{
		SupervisorPID:        cmd.Process.Pid,
		IdentityVerification: ready.IdentityVerification,
		OwnerDeathGuard:      ready.OwnerDeathGuard,
	}
	if meta.IdentityVerification == "" {
		meta.IdentityVerification = IdentityVerificationUnverified
	}
	if meta.OwnerDeathGuard == "" {
		meta.OwnerDeathGuard = OwnerDeathGuardUnverified
	}
	backend := ready.Backend
	if backend == "" {
		backend = supGuard.backendName()
	}

	p := &hostPeerProcess{
		cmd:               cmd,
		pid:               ready.ChildPID,
		guard:             supGuard,
		stdin:             newOwnedWritePipe(stdinW),
		stdout:            newOwnedReadPipe(stdoutR),
		mainDone:          make(chan struct{}),
		supervised:        true,
		ctrlW:             ctrlW,
		childVerifyGuard:  childVerifyGuard,
		supervisedPGID:    ready.ChildPGID,
		supervisedBackend: backend,
		supervisedMeta:    meta,
	}

	go func() {
		supGuard.waitMainBeforeReap()
		waitErr := cmd.Wait()
		supGuard.onMainReaped()
		p.mu.Lock()
		p.waitErr = waitErr
		p.mainExited = true
		p.mu.Unlock()
		close(p.mainDone)
		p.closeCtrlPipe()
		p.reapOrphanDescendants()
	}()

	if ctx != nil {
		go func() {
			select {
			case <-p.mainDone:
			case <-ctx.Done():
				p.SignalTerminate()
			}
		}()
	}

	return p, nil
}

func minInt64(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if a < b {
		return a
	}
	return b
}
