//go:build unix

package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type isolatedOwnerReport struct {
	OwnerPID             int    `json:"owner_pid"`
	SupervisorPID        int    `json:"supervisor_pid"`
	WrapperPID           int    `json:"wrapper_pid"`
	WrapperPGID          int    `json:"wrapper_pgid"`
	GrandchildPID        int    `json:"grandchild_pid"`
	EscapedGrandchildPID int    `json:"escaped_grandchild_pid,omitempty"`
	Backend              string `json:"backend"`
	IdentityVerification string `json:"identity_verification"`
	OwnerDeathGuard      string `json:"owner_death_guard"`
}

// TestProcGuardIsolatedOwnerProcess 作为完全隔离的临时测试拥有者进程，
// 仅在设置 "--procguard-isolated-owner" 时运行；外部测试可对其发送 SIGKILL 验证孙进程清扫，绝不触碰任何真实进程。
func TestProcGuardIsolatedOwnerProcess(t *testing.T) {
	mode := ""
	workDir := ""
	for i, a := range os.Args {
		if a == "--procguard-isolated-owner" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
		}
		if a == "--procguard-workdir" && i+1 < len(os.Args) {
			workDir = os.Args[i+1]
		}
	}
	if mode == "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	helperCfg := ProcGuardHelperConfig{
		Executable: exe,
		Args:       []string{"-test.run=^TestProcGuardSupervisorEntry$", "--", ProcGuardHelperSubcommand},
	}
	p, err := startHostPeerProcessWithHelper(
		context.Background(),
		helperCfg,
		exe,
		[]string{"-test.run=^TestProcGuardGrandchildHelperProcess$", "--", "--procguard-tree-mode", mode},
		workDir,
		filteredEnv(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start supervised failed: %v\n", err)
		os.Exit(3)
	}

	line, err := bufio.NewReader(p.Stdout()).ReadString('\n')
	if err != nil {
		_ = p.Terminate(100*time.Millisecond, time.Second)
		fmt.Fprintf(os.Stderr, "read TREE_PIDS failed: %v\n", err)
		os.Exit(4)
	}
	vals, ok := strings.CutPrefix(strings.TrimSpace(line), "TREE_PIDS=")
	if !ok {
		_ = p.Terminate(100*time.Millisecond, time.Second)
		fmt.Fprintf(os.Stderr, "unexpected line: %q\n", line)
		os.Exit(5)
	}
	parts := strings.Split(vals, ",")
	if len(parts) != 2 {
		_ = p.Terminate(100*time.Millisecond, time.Second)
		os.Exit(6)
	}
	grandPID, _ := strconv.Atoi(parts[0])
	escapedPID, _ := strconv.Atoi(parts[1])
	meta := p.GuardMeta()
	rep := isolatedOwnerReport{
		OwnerPID:             os.Getpid(),
		SupervisorPID:        meta.SupervisorPID,
		WrapperPID:           p.PID(),
		WrapperPGID:          p.PGID(),
		GrandchildPID:        grandPID,
		EscapedGrandchildPID: escapedPID,
		Backend:              p.Backend(),
		IdentityVerification: meta.IdentityVerification,
		OwnerDeathGuard:      meta.OwnerDeathGuard,
	}
	_ = json.NewEncoder(os.Stdout).Encode(rep)
	_ = os.Stdout.Sync()

	// 阻塞等待父测试发送 SIGKILL（或正常关闭 stdin）。
	_, _ = bufio.NewReader(os.Stdin).ReadByte()
	_ = p.Terminate(100*time.Millisecond, 2*time.Second)
	os.Exit(0)
}

func testSupervisorHelperConfig(t *testing.T) ProcGuardHelperConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return ProcGuardHelperConfig{
		Executable: exe,
		Args:       []string{"-test.run=^TestProcGuardSupervisorEntry$", "--", ProcGuardHelperSubcommand},
	}
}

func TestProcGuardSupervisorWaitsForTreeEvidence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("需要 Linux subreaper 整树证据")
	}
	for _, variant := range []struct {
		mode string
		tree bool
	}{
		{"delayed-clean-exit", true},
		{"unconfirmed-exit", false},
		{"abnormal-exit", false},
	} {
		t.Run(variant.mode, func(t *testing.T) {
			helper := testSupervisorHelperConfig(t)
			helper.Args = slices.Insert(helper.Args, len(helper.Args)-1, variant.mode)
			p, err := startHostPeerProcessWithHelper(context.Background(), helper, helper.Executable,
				[]string{"-test.run=^TestProcGuardGrandchildHelperProcess$", "--", "--procguard-tree-mode", "wrapper_tree_scope"},
				t.TempDir(), filteredEnv())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { p.Terminate(120*time.Millisecond, 5*time.Second) })
			same, escaped := readTreePIDsLine(t, bufio.NewReader(p.Stdout()))
			if p.GuardMeta().OwnerDeathGuard != OwnerDeathGuardVerifiedTree {
				t.Fatal("本用例需要确认已登记 Linux subreaper")
			}

			receipt := p.Terminate(120*time.Millisecond, 5*time.Second)
			tree := receipt.Confirmed && strings.Contains(receipt.Detail, "进程树")
			if tree != variant.tree {
				t.Fatalf("不能丢失可信整树回执或把异常退出当作整树确认：%+v", receipt)
			}
			if !variant.tree && receipt.Confirmed && !strings.Contains(receipt.Detail, "组外后代状态未核实") {
				t.Fatalf("仅确认登记组的回执须声明证明边界：%+v", receipt)
			}
			waitPIDDead(t, same, 2*time.Second)
			waitPIDDead(t, escaped, 2*time.Second)
			if again := p.ReconcileStop(120*time.Millisecond, 5*time.Second); again != receipt {
				t.Fatalf("复核不得改变已确认范围：first=%+v again=%+v", receipt, again)
			}
		})
	}
}

func readTreePIDsLine(t *testing.T, r *bufio.Reader) (grandPID, escapedPID int) {
	t.Helper()
	ch := make(chan string, 1)
	go func() {
		line, _ := r.ReadString('\n')
		ch <- line
	}()
	select {
	case line := <-ch:
		vals, ok := strings.CutPrefix(strings.TrimSpace(line), "TREE_PIDS=")
		if !ok {
			t.Fatalf("未收到预期的 TREE_PIDS 行，实际 %q", line)
		}
		parts := strings.Split(vals, ",")
		if len(parts) != 2 {
			t.Fatalf("解析 TREE_PIDS 失败：%q", line)
		}
		g, err1 := strconv.Atoi(parts[0])
		e, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || g <= 0 {
			t.Fatalf("TREE_PIDS 数值非法：%q", line)
		}
		return g, e
	case <-time.After(8 * time.Second):
		t.Fatal("等待合成树进程输出 TREE_PIDS 超时")
		return 0, 0
	}
}

func TestProcGuardHelperRejectsUngroundedPermissionsAndInvalidInputs(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "ok.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	nonExec := filepath.Join(dir, "noexec.sh")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. ValidateProcGuardHelperConfig 拒绝相对路径、不可执行文件与非法字符。
	for name, cfg := range map[string]ProcGuardHelperConfig{
		"empty":         {},
		"relative":      {Executable: "bin/helper"},
		"nonexec":       {Executable: nonExec},
		"missing":       {Executable: filepath.Join(dir, "does-not-exist")},
		"bad_arg_crlf":  {Executable: script, Args: []string{"bad\narg"}},
		"too_many_args": {Executable: script, Args: make([]string, 17)},
	} {
		if err := ValidateProcGuardHelperConfig(cfg); err == nil {
			t.Fatalf("ValidateProcGuardHelperConfig(%s) 必须拒绝非法配置：%+v", name, cfg)
		}
	}

	// 2. validateProcGuardLaunchSpec 拒绝无依据权限、敏感/代理环境变量与写模式覆盖。
	baseSpec := procGuardLaunchSpec{
		Version:    procGuardSpecVersion,
		OwnerPID:   os.Getpid(),
		Program:    script,
		Dir:        dir,
		Env:        []string{"PATH=/usr/bin:/bin", "INITIAL_AGENT_MODE=read-only"},
		GraceMS:    200,
		KillWaitMS: 2000,
	}
	if err := validateProcGuardLaunchSpec(baseSpec); err != nil {
		t.Fatalf("合法规格不应被拒: %v", err)
	}

	badSpecs := map[string]func(*procGuardLaunchSpec){
		"bad_version":     func(s *procGuardLaunchSpec) { s.Version = 99 },
		"bad_owner_pid":   func(s *procGuardLaunchSpec) { s.OwnerPID = 1 },
		"rel_program":     func(s *procGuardLaunchSpec) { s.Program = "sh" },
		"nonexec_program": func(s *procGuardLaunchSpec) { s.Program = nonExec },
		"rel_dir":         func(s *procGuardLaunchSpec) { s.Dir = "." },
		"missing_dir":     func(s *procGuardLaunchSpec) { s.Dir = filepath.Join(dir, "missing") },
		"teda_token":      func(s *procGuardLaunchSpec) { s.Env = []string{"TEDA_BACKEND_TOKEN=secret"} },
		"l3_secret":       func(s *procGuardLaunchSpec) { s.Env = []string{"TEDA_L3_MODEL_API_KEY=sk-123"} },
		"http_proxy":      func(s *procGuardLaunchSpec) { s.Env = []string{"HTTP_PROXY=http://127.0.0.1:8888"} },
		"ld_preload":      func(s *procGuardLaunchSpec) { s.Env = []string{"LD_PRELOAD=/tmp/evil.so"} },
		"write_mode":      func(s *procGuardLaunchSpec) { s.Env = []string{"INITIAL_AGENT_MODE=full-access"} },
		"nul_in_arg":      func(s *procGuardLaunchSpec) { s.Args = []string{"a\x00b"} },
		"huge_grace":      func(s *procGuardLaunchSpec) { s.GraceMS = 999999 },
	}
	for name, mutate := range badSpecs {
		cp := baseSpec
		cp.Args = append([]string(nil), baseSpec.Args...)
		cp.Env = append([]string(nil), baseSpec.Env...)
		mutate(&cp)
		if err := validateProcGuardLaunchSpec(cp); err == nil {
			t.Fatalf("validateProcGuardLaunchSpec(%s) 必须拒绝非法或越权规格", name)
		}
	}

	// 3. RunProcGuardHelper 拒绝直接调用、多余参数、错误 FD 与非管道 FD。
	for name, args := range map[string][]string{
		"no_args":     nil,
		"extra_pos":   {"--spec-fd=3", "--ctrl-fd=4", "--ready-fd=5", "/bin/sh"},
		"unknown_flg": {"--spec-fd=3", "--ctrl-fd=4", "--ready-fd=5", "--allow-write"},
		"wrong_fds":   {"--spec-fd=9", "--ctrl-fd=10", "--ready-fd=11"},
	} {
		if err := RunProcGuardHelper(args); err == nil {
			t.Fatalf("RunProcGuardHelper(%s) 必须拒绝非法入口参数", name)
		}
	}

	// 4. 通过子进程验证：把普通文件而非匿名管道挂到 fd 3/4/5 时必须硬拒绝。
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	regFile, err := os.CreateTemp(dir, "not-a-pipe-*")
	if err != nil {
		t.Fatal(err)
	}
	defer regFile.Close()
	badHelper := exec.Command(exe, "-test.run=^TestProcGuardSupervisorEntry$", "--", ProcGuardHelperSubcommand, "--spec-fd=3", "--ctrl-fd=4", "--ready-fd=5")
	badHelper.ExtraFiles = []*os.File{regFile, regFile, regFile}
	out, err := badHelper.CombinedOutput()
	if err == nil {
		t.Fatalf("非管道 FD 调用 helper 必须失败，实际成功 output=%s", string(out))
	}
	if !strings.Contains(string(out), "不是私有匿名管道") {
		t.Fatalf("错误提示应明确指出拒绝非管道 FD，实际：%s", string(out))
	}
}

func TestProcGuardSupervisorEntry(t *testing.T) {
	for i, a := range os.Args {
		if a == ProcGuardHelperSubcommand {
			err := RunProcGuardHelper(os.Args[i+1:])
			if err == nil {
				switch {
				case slices.Contains(os.Args[:i], "delayed-clean-exit"):
					time.Sleep(2800 * time.Millisecond)
				case slices.Contains(os.Args[:i], "unconfirmed-exit"):
					os.Exit(ProcGuardHelperExitUnconfirmed)
				case slices.Contains(os.Args[:i], "abnormal-exit"):
					os.Exit(1)
				}
				os.Exit(0)
			}
			if errors.Is(err, ErrProcGuardHelperUnconfirmed) {
				os.Exit(ProcGuardHelperExitUnconfirmed)
			}
			fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
	}
}

func TestProcGuardGrandchildHelperProcess(t *testing.T) {
	mode := ""
	for i, a := range os.Args {
		if a == "--procguard-tree-mode" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	if mode == "" {
		return
	}
	signal.Ignore(syscall.SIGHUP, syscall.SIGTERM)
	exe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}

	switch mode {
	case "escaped_sleep":
		if _, err := syscall.Setsid(); err != nil {
			os.Exit(5)
		}
		_, _ = os.Stdout.WriteString("ESCAPED_READY\n")
		_ = os.Stdout.Sync()
		select {}
	case "wrapper_tree", "wrapper_tree_scope", "wrapper_early_setsid":
		// 孙进程 1：留在同进程组中，显式安装 SIGTERM/SIGHUP 忽略并确认就绪后再由包装进程上报 PID。
		sameGroup := exec.Command("/bin/sh", "-c", "trap '' TERM HUP; echo SAME_READY; exec /bin/sleep 365")
		sameOut, err := sameGroup.StdoutPipe()
		if err != nil {
			os.Exit(3)
		}
		if err := sameGroup.Start(); err != nil {
			os.Exit(3)
		}
		if line, rErr := bufio.NewReader(sameOut).ReadString('\n'); rErr != nil || strings.TrimSpace(line) != "SAME_READY" {
			_ = syscall.Kill(sameGroup.Process.Pid, syscall.SIGKILL)
			os.Exit(3)
		}
		_ = sameOut.Close()

		escapedPID := 0
		if runtime.GOOS == "linux" || mode == "wrapper_tree_scope" {
			// 孙进程 2：调用 setsid() 主动脱离原进程组并忽略 SIGTERM/SIGHUP，等其确认已脱离原 PGID 后再上报。
			escaped := exec.Command(exe, "-test.run=^TestProcGuardGrandchildHelperProcess$", "--", "--procguard-tree-mode", "escaped_sleep")
			escOut, err := escaped.StdoutPipe()
			if err != nil {
				_ = syscall.Kill(sameGroup.Process.Pid, syscall.SIGKILL)
				os.Exit(4)
			}
			if err := escaped.Start(); err != nil {
				_ = syscall.Kill(sameGroup.Process.Pid, syscall.SIGKILL)
				os.Exit(4)
			}
			if line, rErr := bufio.NewReader(escOut).ReadString('\n'); rErr != nil || strings.TrimSpace(line) != "ESCAPED_READY" {
				_ = syscall.Kill(sameGroup.Process.Pid, syscall.SIGKILL)
				_ = syscall.Kill(escaped.Process.Pid, syscall.SIGKILL)
				os.Exit(4)
			}
			_ = escOut.Close()
			escapedPID = escaped.Process.Pid
		}
		fmt.Printf("TREE_PIDS=%d,%d\n", sameGroup.Process.Pid, escapedPID)
		_ = os.Stdout.Sync()
		if mode == "wrapper_early_setsid" {
			os.Exit(0)
		}
		select {}
	}
	os.Exit(0)
}
