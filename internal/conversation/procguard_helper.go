package conversation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"teda/internal/l3model"
)

// ProcGuardHelperSubcommand 是独立进程树看护 helper 的固定子命令入口名。
// 仅用于受管顾问进程树看护，不暴露为普通用户命令，也不继承任何后台凭据或 L2 权限。
const ProcGuardHelperSubcommand = "__procguard-helper"

// ProcGuardHelperExitUnconfirmed 表示看护 helper 已执行清理但未能在有界时间内确认全部后代退出。
const ProcGuardHelperExitUnconfirmed = 42

const (
	procGuardSpecVersion    = 1
	procGuardSpecMaxBytes   = 512 * 1024
	procGuardMaxArgs        = 512
	procGuardMaxArgsBytes   = 256 * 1024
	procGuardMaxEnvEntries  = 1024
	procGuardMaxEnvBytes    = 512 * 1024
	procGuardMaxTimeoutMS   = 30 * 1000
	procGuardReadyTimeoutMS = 5 * 1000
)

// ErrProcGuardHelperUnconfirmed 表示进程看护 helper 未能确认目标进程树已彻底退出。
var ErrProcGuardHelperUnconfirmed = errors.New("conversation: procguard helper stop unconfirmed")

// ProcGuardHelperConfig 描述宿主显式登记的独立进程看护 helper 启动入口。
// 必须指向真实存在的绝对路径可执行文件，绝不从不受控环境变量隐式接管。
type ProcGuardHelperConfig struct {
	Executable string
	Args       []string
}

type procGuardLaunchSpec struct {
	Version    int      `json:"version"`
	OwnerPID   int      `json:"owner_pid"`
	Program    string   `json:"program"`
	Args       []string `json:"args,omitempty"`
	Dir        string   `json:"dir"`
	Env        []string `json:"env,omitempty"`
	GraceMS    int64    `json:"grace_ms"`
	KillWaitMS int64    `json:"kill_wait_ms"`
}

type procGuardReadyMsg struct {
	OK                   bool   `json:"ok"`
	Error                string `json:"error,omitempty"`
	SupervisorPID        int    `json:"supervisor_pid,omitempty"`
	SupervisorPGID       int    `json:"supervisor_pgid,omitempty"`
	SupervisorStartTicks uint64 `json:"supervisor_start_ticks,omitempty"`
	ChildPID             int    `json:"child_pid,omitempty"`
	ChildPGID            int    `json:"child_pgid,omitempty"`
	ChildStartTicks      uint64 `json:"child_start_ticks,omitempty"`
	SubreaperVerified    bool   `json:"subreaper_verified,omitempty"`
	IdentityVerification string `json:"identity_verification,omitempty"`
	OwnerDeathGuard      string `json:"owner_death_guard,omitempty"`
	Backend              string `json:"backend,omitempty"`
}

type procGuardCtrlCmd struct {
	Action     string `json:"action"`
	GraceMS    int64  `json:"grace_ms,omitempty"`
	KillWaitMS int64  `json:"kill_wait_ms,omitempty"`
}

var (
	defaultHelperMu  sync.RWMutex
	defaultHelperCfg ProcGuardHelperConfig
)

func cloneProcGuardHelperConfig(cfg ProcGuardHelperConfig) ProcGuardHelperConfig {
	out := ProcGuardHelperConfig{Executable: strings.TrimSpace(cfg.Executable)}
	if len(cfg.Args) > 0 {
		out.Args = append([]string(nil), cfg.Args...)
	}
	return out
}

// ValidateProcGuardHelperConfig 严格校验进程看护 helper 配置，拒绝相对路径、setuid/setgid 与非法参数。
func ValidateProcGuardHelperConfig(cfg ProcGuardHelperConfig) error {
	exe := strings.TrimSpace(cfg.Executable)
	if exe == "" {
		return errors.New("procguard helper 可执行路径不能为空")
	}
	if strings.ContainsAny(exe, "\x00\r\n") || !filepath.IsAbs(exe) {
		return errors.New("procguard helper 可执行路径必须为合法绝对路径")
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return fmt.Errorf("解析 procguard helper 可执行路径失败: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("检查 procguard helper 可执行文件失败: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("procguard helper 必须是普通可执行文件")
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return errors.New("拒绝使用带 setuid/setgid 权限的 procguard helper")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return errors.New("procguard helper 缺少可执行权限")
	}
	if len(cfg.Args) > 16 {
		return errors.New("procguard helper 前置参数数量超限")
	}
	for _, a := range cfg.Args {
		if strings.ContainsAny(a, "\x00\r\n") {
			return errors.New("procguard helper 前置参数包含非法控制字符")
		}
	}
	return nil
}

// RegisterDefaultProcGuardHelper 为当前进程内所有 Owner 登记默认的独立进程看护 helper 入口；
// 传入零值配置将清除默认登记。
func RegisterDefaultProcGuardHelper(cfg ProcGuardHelperConfig) error {
	if strings.TrimSpace(cfg.Executable) == "" && len(cfg.Args) == 0 {
		defaultHelperMu.Lock()
		defaultHelperCfg = ProcGuardHelperConfig{}
		defaultHelperMu.Unlock()
		return nil
	}
	if err := ValidateProcGuardHelperConfig(cfg); err != nil {
		return err
	}
	cp := cloneProcGuardHelperConfig(cfg)
	if resolved, err := filepath.EvalSymlinks(cp.Executable); err == nil {
		cp.Executable = filepath.Clean(resolved)
	}
	defaultHelperMu.Lock()
	defaultHelperCfg = cp
	defaultHelperMu.Unlock()
	return nil
}

func defaultProcGuardHelper() (ProcGuardHelperConfig, bool) {
	defaultHelperMu.RLock()
	defer defaultHelperMu.RUnlock()
	if defaultHelperCfg.Executable == "" {
		return ProcGuardHelperConfig{}, false
	}
	return cloneProcGuardHelperConfig(defaultHelperCfg), true
}

// ConfigureProcGuardHelper 为单个 Owner 配置（或传零值清除）独立进程看护 helper 入口。
func (o *Owner) ConfigureProcGuardHelper(cfg ProcGuardHelperConfig) error {
	if strings.TrimSpace(cfg.Executable) == "" && len(cfg.Args) == 0 {
		o.mu.Lock()
		o.procGuardHelper = ProcGuardHelperConfig{}
		o.procGuardHelperSet = true
		o.mu.Unlock()
		return nil
	}
	if err := ValidateProcGuardHelperConfig(cfg); err != nil {
		return err
	}
	cp := cloneProcGuardHelperConfig(cfg)
	if resolved, err := filepath.EvalSymlinks(cp.Executable); err == nil {
		cp.Executable = filepath.Clean(resolved)
	}
	o.mu.Lock()
	o.procGuardHelper = cp
	o.procGuardHelperSet = true
	o.mu.Unlock()
	return nil
}

// ProcGuardHelper 返回当前 Owner 生效的进程看护 helper 配置副本。
func (o *Owner) ProcGuardHelper() (ProcGuardHelperConfig, bool) {
	o.mu.Lock()
	set := o.procGuardHelperSet
	local := cloneProcGuardHelperConfig(o.procGuardHelper)
	o.mu.Unlock()
	if set {
		if local.Executable == "" {
			return ProcGuardHelperConfig{}, false
		}
		return local, true
	}
	return defaultProcGuardHelper()
}

// RunProcGuardHelper 运行独立的受管顾问进程树看护 helper 入口。
// 严格要求由拥有者通过私有管道 FD 启动，拒绝缺失依据的权限、非法参数、敏感/代理环境变量与越权配置。
func RunProcGuardHelper(args []string) error {
	return runProcGuardHelperPlatform(args)
}

func validateProcGuardLaunchSpec(spec procGuardLaunchSpec) error {
	if spec.Version != procGuardSpecVersion {
		return fmt.Errorf("不支持的 procguard 启动规格版本：%d", spec.Version)
	}
	if spec.OwnerPID <= 1 {
		return errors.New("procguard 启动规格缺少合法 owner_pid")
	}
	if spec.Program == "" || strings.ContainsAny(spec.Program, "\x00\r\n") || !filepath.IsAbs(spec.Program) {
		return errors.New("procguard 目标程序必须为合法绝对路径")
	}
	progInfo, err := os.Stat(spec.Program)
	if err != nil {
		return fmt.Errorf("procguard 目标程序不可访问: %w", err)
	}
	if !progInfo.Mode().IsRegular() {
		return errors.New("procguard 目标程序必须是普通文件")
	}
	if progInfo.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return errors.New("拒绝通过 procguard 启动带 setuid/setgid 权限的程序")
	}
	if runtime.GOOS != "windows" && progInfo.Mode().Perm()&0o111 == 0 {
		return errors.New("procguard 目标程序不可执行")
	}
	if spec.Dir == "" || strings.ContainsAny(spec.Dir, "\x00\r\n") || !filepath.IsAbs(spec.Dir) {
		return errors.New("procguard 工作目录必须为合法绝对路径")
	}
	dirInfo, err := os.Stat(spec.Dir)
	if err != nil || !dirInfo.IsDir() {
		return errors.New("procguard 工作目录不存在或不是目录")
	}
	if len(spec.Args) > procGuardMaxArgs {
		return errors.New("procguard 参数数量超限")
	}
	totalArgBytes := 0
	for _, a := range spec.Args {
		if strings.ContainsRune(a, '\x00') {
			return errors.New("procguard 参数包含非法空字节")
		}
		totalArgBytes += len(a)
		if totalArgBytes > procGuardMaxArgsBytes {
			return errors.New("procguard 参数总长度超限")
		}
	}
	if len(spec.Env) > procGuardMaxEnvEntries {
		return errors.New("procguard 环境变量数量超限")
	}
	totalEnvBytes := 0
	for _, kv := range spec.Env {
		if strings.ContainsRune(kv, '\x00') {
			return errors.New("procguard 环境变量包含非法空字节")
		}
		totalEnvBytes += len(kv)
		if totalEnvBytes > procGuardMaxEnvBytes {
			return errors.New("procguard 环境变量总长度超限")
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return errors.New("procguard 环境变量格式非法")
		}
		upper := strings.ToUpper(strings.TrimSpace(k))
		if strings.HasPrefix(upper, "TEDA_") || l3model.IsSecretEnvKey(upper) || isProxyEnvKey(upper) {
			return fmt.Errorf("拒绝向 procguard 子进程传递受限环境变量：%s", upper)
		}
		if upper == "LD_PRELOAD" {
			return errors.New("拒绝向 procguard 子进程传递 LD_PRELOAD")
		}
		if upper == strings.ToUpper(codexModeEnv) && strings.TrimSpace(v) != codexReadOnly {
			return errors.New("拒绝通过 procguard 传递非只读 INITIAL_AGENT_MODE")
		}
	}
	if spec.GraceMS < 0 || spec.GraceMS > procGuardMaxTimeoutMS {
		return errors.New("procguard grace_ms 超出允许范围")
	}
	if spec.KillWaitMS < 0 || spec.KillWaitMS > procGuardMaxTimeoutMS {
		return errors.New("procguard kill_wait_ms 超出允许范围")
	}
	return nil
}

// minimalHelperEnv 为看护 helper 自身构建最小无害环境，绝不传递 TEDA_*、凭据或代理变量。
func minimalHelperEnv(environ []string) []string {
	allowed := map[string]bool{
		"PATH":     true,
		"LANG":     true,
		"LC_ALL":   true,
		"LC_CTYPE": true,
		"TERM":     true,
	}
	out := make([]string, 0, len(allowed))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if allowed[strings.ToUpper(strings.TrimSpace(k))] {
			out = append(out, kv)
		}
	}
	return out
}
