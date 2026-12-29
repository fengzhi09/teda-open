package execution

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"teda/internal/runmodel"
)

// PermissionMode 控制隔离执行期内 L2/L1 工具调用（ACP session/request_permission）的默认授权策略。
// 规划模式（planMode / denyAll）始终拒绝全部工具权限，不受此策略放宽。
type PermissionMode string

const (
	// PermissionModeAuto 默认模式（auto / yolo / full）：除命中黑名单的动作外，
	// 隔离容器内的 L2/L1 工具调用自动放行（优先选择 allow_once，确保后续每次调用仍过黑名单校验）。
	PermissionModeAuto PermissionMode = "auto"
	// PermissionModeAsk 严格人工审批模式：非黑名单动作仍暂停等待人工确认；黑名单动作仍直接拒绝。
	PermissionModeAsk PermissionMode = "ask"

	maxBlacklistRules   = 256
	maxBlacklistRuleLen = 256
)

// PermissionPolicy 定义 L2/L1 工具权限模式与确定性黑名单。
// 零值即默认模式（PermissionModeAuto + 内置安全黑名单）。
type PermissionPolicy struct {
	Mode                    PermissionMode
	Blacklist               []string
	DisableDefaultBlacklist bool
}

// PermissionEvalInput 是交给 PermissionPolicy.Evaluate 的规范化工具请求上下文。
type PermissionEvalInput struct {
	Kind       string
	Title      string
	Argv       []string
	Command    string
	Paths      []string
	RawSummary string
}

// PermissionPolicyResult 描述一次 L2/L1 权限判定的确定性结果。
type PermissionPolicyResult struct {
	Allowed     bool
	Blacklisted bool
	NeedHuman   bool
	RuleID      string
	Reason      string
}

type builtinBlacklistRule struct {
	id     string
	reason string
	match  func(in normalizedEvalInput) bool
}

type normalizedEvalInput struct {
	kind       string
	title      string
	command    string
	cmdLower   string
	segments   [][]string
	paths      []string
	pathsLower []string
	rawLower   string
}

// NormalizePermissionMode 将用户或配置写法规范为封闭的 PermissionMode。
// 空值、auto、yolo、full、auto_allow、allow_all 均映射为 PermissionModeAuto；
// ask、manual、confirm 映射为 PermissionModeAsk。
func NormalizePermissionMode(raw string) (PermissionMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto", "yolo", "full", "auto_allow", "allow_all":
		return PermissionModeAuto, nil
	case "ask", "manual", "confirm":
		return PermissionModeAsk, nil
	default:
		return "", fmt.Errorf("%w: unsupported l2 permission mode %q (allowed: auto/yolo/full or ask/manual)", runmodel.ErrInvalid, truncate(strings.TrimSpace(raw), 64))
	}
}

// Normalize 校验并复制策略，零值自动落为默认 auto + 内置安全黑名单。
func (p PermissionPolicy) Normalize() (PermissionPolicy, error) {
	mode, err := NormalizePermissionMode(string(p.Mode))
	if err != nil {
		return PermissionPolicy{}, err
	}
	if len(p.Blacklist) > maxBlacklistRules {
		return PermissionPolicy{}, fmt.Errorf("%w: permission blacklist exceeds limit of %d rules", runmodel.ErrInvalid, maxBlacklistRules)
	}
	cleaned := make([]string, 0, len(p.Blacklist))
	seen := make(map[string]bool, len(p.Blacklist))
	for _, raw := range p.Blacklist {
		rule := strings.TrimSpace(raw)
		if rule == "" || len(rule) > maxBlacklistRuleLen || strings.ContainsAny(rule, "\x00\r\n") {
			return PermissionPolicy{}, fmt.Errorf("%w: invalid permission blacklist rule %q", runmodel.ErrInvalid, truncate(rule, 64))
		}
		if kind, body, hasPrefix := strings.Cut(rule, ":"); hasPrefix {
			switch strings.ToLower(strings.TrimSpace(kind)) {
			case "tool", "kind", "cmd", "path":
				if strings.TrimSpace(body) == "" {
					return PermissionPolicy{}, fmt.Errorf("%w: permission blacklist rule %q has empty target", runmodel.ErrInvalid, truncate(rule, 64))
				}
			}
		}
		key := strings.ToLower(rule)
		if !seen[key] {
			seen[key] = true
			cleaned = append(cleaned, rule)
		}
	}
	return PermissionPolicy{
		Mode:                    mode,
		Blacklist:               cleaned,
		DisableDefaultBlacklist: p.DisableDefaultBlacklist,
	}, nil
}

// EffectiveMode 返回归一化后的模式（零值安全，恒返回 auto 或 ask）。
func (p PermissionPolicy) EffectiveMode() PermissionMode {
	if p.Mode == PermissionModeAsk {
		return PermissionModeAsk
	}
	return PermissionModeAuto
}

// EffectiveBlacklistCount 返回当前生效的黑名单规则总数（内置 + 自定义）。
func (p PermissionPolicy) EffectiveBlacklistCount() int {
	n := len(p.Blacklist)
	if !p.DisableDefaultBlacklist {
		n += len(defaultBlacklistRules)
	}
	return n
}

// Evaluate 对单次 L2/L1 工具调用执行确定性策略判定：
// 1) 先核对黑名单（内置 + 自定义），命中即直接拒绝（无论 auto 还是 ask 模式）；
// 2) 未命中黑名单时，auto/yolo/full 模式立即自动放行，ask 模式交人工确认。
func (p PermissionPolicy) Evaluate(in PermissionEvalInput) PermissionPolicyResult {
	norm := normalizeEvalInput(in)
	if !p.DisableDefaultBlacklist {
		for _, rule := range defaultBlacklistRules {
			if rule.match(norm) {
				return PermissionPolicyResult{
					Allowed:     false,
					Blacklisted: true,
					RuleID:      rule.id,
					Reason:      rule.reason,
				}
			}
		}
	}
	for i, raw := range p.Blacklist {
		if matchCustomBlacklistRule(raw, norm) {
			return PermissionPolicyResult{
				Allowed:     false,
				Blacklisted: true,
				RuleID:      fmt.Sprintf("custom_%d", i+1),
				Reason:      fmt.Sprintf("matched custom blacklist rule %q", truncate(raw, 64)),
			}
		}
	}
	if p.EffectiveMode() == PermissionModeAsk {
		return PermissionPolicyResult{NeedHuman: true}
	}
	return PermissionPolicyResult{Allowed: true}
}

func normalizeEvalInput(in PermissionEvalInput) normalizedEvalInput {
	cmd := strings.TrimSpace(in.Command)
	if cmd == "" && len(in.Argv) > 0 {
		cmd = joinArgvCommand(in.Argv)
	}
	paths := make([]string, 0, len(in.Paths))
	pathsLower := make([]string, 0, len(in.Paths))
	for _, p := range in.Paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		paths = append(paths, trimmed)
		pathsLower = append(pathsLower, strings.ToLower(trimmed))
	}
	var segs [][]string
	if cmd != "" {
		segs = splitCommandSegments(cmd)
	}
	return normalizedEvalInput{
		kind:       strings.ToLower(strings.TrimSpace(in.Kind)),
		title:      strings.ToLower(strings.TrimSpace(in.Title)),
		command:    cmd,
		cmdLower:   strings.ToLower(cmd),
		segments:   segs,
		paths:      paths,
		pathsLower: pathsLower,
		rawLower:   strings.ToLower(strings.TrimSpace(in.RawSummary)),
	}
}

func joinArgvCommand(argv []string) string {
	if len(argv) >= 3 && (argv[0] == "sh" || argv[0] == "/bin/sh" || argv[0] == "bash" || argv[0] == "/bin/bash") && argv[1] == "-c" {
		return strings.TrimSpace(argv[2])
	}
	return strings.TrimSpace(strings.Join(argv, " "))
}

var (
	shellSepPattern       = regexp.MustCompile(`(?:\r?\n|&&|\|\||[;|` + "`" + `])`)
	forkBombPattern       = regexp.MustCompile(`:\s*\(\s*\)\s*\{[^}]*:\s*\|\s*:[^}]*\}`)
	remotePipeShellPat    = regexp.MustCompile(`\b(?:curl|wget)\b[^|]*\|\s*(?:env\s+)?(?:/[a-z0-9/_.-]*/)?(?:sh|bash|zsh|dash)\b`)
	ddToDevicePat         = regexp.MustCompile(`\bdd\b[^\n]*\bof=/dev/`)
	killPID1Pat           = regexp.MustCompile(`\bkill\b[^\n]*(?:-9|-kill|-sigkill)\s+1(?:\s|$)`)
	protectedRMTargets    = []string{"/", "/*", "/etc", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/var", "/boot", "/home", "/root", "/proc", "/sys", "/dev", "/input"}
	privilegeEscCommands  = []string{"sudo", "su", "doas", "pkexec", "chroot", "nsenter", "mount", "umount", "insmod", "modprobe", "rmmod", "sysctl", "iptables", "nft"}
	systemControlCommands = []string{"shutdown", "reboot", "poweroff", "halt", "killall"}
	containerCLIs         = []string{"docker", "podman", "kubectl", "ctr", "crictl"}
	containerEscapeTokens = []string{"/var/run/docker.sock", "/run/docker.sock", "docker.sock", "/proc/1/root", "/proc/1/ns", "/sys/fs/cgroup"}
	secretLeakTokens      = []string{
		"teda_l2_key", "teda_l2_codex_auth", "teda_l2_pi_auth", "teda_l2_codex_secrets", "teda_l2_boot",
		"/tmp/mdata/config.yaml", "/tmp/codex-home/auth.json", "/tmp/pi-home/auth.json",
		"/home/teda/.minimax/config.yaml", "/etc/shadow", "/etc/gshadow",
		".ssh/id_rsa", ".ssh/id_ed25519",
	}
)

var defaultBlacklistRules = []builtinBlacklistRule{
	{
		id:     "rm_root_or_system",
		reason: "destructive filesystem command targeting root, system directory, or block device",
		match:  matchDestructiveFS,
	},
	{
		id:     "privilege_escalation",
		reason: "privilege escalation or kernel/mount manipulation is forbidden in L2",
		match:  matchPrivilegeEscalation,
	},
	{
		id:     "system_power_control",
		reason: "system power or init process control is forbidden in L2",
		match:  matchSystemPowerControl,
	},
	{
		id:     "container_escape",
		reason: "container runtime CLI or host escape path is forbidden in L2",
		match:  matchContainerEscape,
	},
	{
		id:     "credential_exfiltration",
		reason: "accessing isolated credential files, secret env vars, or system password files is forbidden",
		match:  matchCredentialExfiltration,
	},
	{
		id:     "readonly_input_write",
		reason: "mutating read-only /input reference directory is forbidden",
		match:  matchReadOnlyInputWrite,
	},
	{
		id:     "remote_publish_or_push",
		reason: "direct remote push, package publish, or PR/release mutation is forbidden in L2",
		match:  matchRemotePublishOrPush,
	},
	{
		id:     "remote_pipe_shell",
		reason: "piping remote script directly into a shell is forbidden in L2",
		match: func(in normalizedEvalInput) bool {
			return in.cmdLower != "" && remotePipeShellPat.MatchString(in.cmdLower)
		},
	},
	{
		id:     "fork_bomb",
		reason: "fork bomb pattern is forbidden",
		match: func(in normalizedEvalInput) bool {
			return in.cmdLower != "" && forkBombPattern.MatchString(in.cmdLower)
		},
	},
}

func splitCommandSegments(cmd string) [][]string {
	// 展开 $(...) 内部的命令片段以便一并扫描，不丢失子命令。
	expanded := strings.ReplaceAll(cmd, "$(", "; ")
	expanded = strings.ReplaceAll(expanded, ")", " ")
	rawSegs := shellSepPattern.Split(expanded, -1)
	out := make([][]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		fields := tokenizeShellSegment(seg)
		if len(fields) == 0 {
			continue
		}
		// 跳过前置环境变量赋值（如 FOO=1 bar）和 env/command/exec 包装器。
		idx := 0
		for idx < len(fields) {
			tok := fields[idx]
			if isEnvAssign(tok) {
				idx++
				continue
			}
			base := commandBase(tok)
			if base == "env" || base == "command" || base == "exec" || base == "nohup" || base == "time" {
				idx++
				continue
			}
			break
		}
		if idx < len(fields) {
			out = append(out, fields[idx:])
		}
	}
	return out
}

func tokenizeShellSegment(seg string) []string {
	var tokens []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(seg); i++ {
		ch := seg[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && (ch == ' ' || ch == '\t') {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return tokens
}

func isEnvAssign(tok string) bool {
	k, _, ok := strings.Cut(tok, "=")
	if !ok || k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func commandBase(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	return strings.ToLower(path.Base(tok))
}

func matchDestructiveFS(in normalizedEvalInput) bool {
	if in.cmdLower != "" && ddToDevicePat.MatchString(in.cmdLower) {
		return true
	}
	for _, seg := range in.segments {
		base := commandBase(seg[0])
		if strings.HasPrefix(base, "mkfs") || base == "fdisk" || base == "parted" || base == "wipefs" {
			return true
		}
		if base == "shred" {
			for _, arg := range seg[1:] {
				if strings.HasPrefix(strings.ToLower(arg), "/dev/") {
					return true
				}
			}
		}
		if base != "rm" {
			continue
		}
		recursive := false
		var targets []string
		endFlags := false
		for _, arg := range seg[1:] {
			if !endFlags && arg == "--" {
				endFlags = true
				continue
			}
			if !endFlags && strings.HasPrefix(arg, "-") {
				low := strings.ToLower(arg)
				if low == "--no-preserve-root" {
					return true
				}
				if low == "--recursive" || (!strings.HasPrefix(low, "--") && strings.ContainsAny(low[1:], "r")) {
					recursive = true
				}
				continue
			}
			targets = append(targets, arg)
		}
		if !recursive {
			continue
		}
		for _, target := range targets {
			if isProtectedRMTarget(target) {
				return true
			}
		}
	}
	return false
}

func isProtectedRMTarget(raw string) bool {
	t := strings.TrimSpace(raw)
	if t == "" {
		return false
	}
	if t == "/" || t == "/*" || t == "//" {
		return true
	}
	cleaned := path.Clean(strings.TrimSuffix(t, "*"))
	if cleaned == "/" {
		return true
	}
	low := strings.ToLower(cleaned)
	for _, p := range protectedRMTargets {
		if p == "/" || p == "/*" {
			continue
		}
		if low == p || strings.HasPrefix(low, p+"/") {
			return true
		}
	}
	return false
}

func matchPrivilegeEscalation(in normalizedEvalInput) bool {
	for _, seg := range in.segments {
		if slices.Contains(privilegeEscCommands, commandBase(seg[0])) {
			return true
		}
	}
	return false
}

func matchSystemPowerControl(in normalizedEvalInput) bool {
	if in.cmdLower != "" && killPID1Pat.MatchString(in.cmdLower) {
		return true
	}
	for _, seg := range in.segments {
		base := commandBase(seg[0])
		if slices.Contains(systemControlCommands, base) {
			return true
		}
		if (base == "init" || base == "telinit") && len(seg) > 1 && (seg[1] == "0" || seg[1] == "6") {
			return true
		}
	}
	return false
}

func matchContainerEscape(in normalizedEvalInput) bool {
	for _, seg := range in.segments {
		if slices.Contains(containerCLIs, commandBase(seg[0])) {
			return true
		}
	}
	for _, tok := range containerEscapeTokens {
		if strings.Contains(in.cmdLower, tok) || strings.Contains(in.rawLower, tok) {
			return true
		}
		for _, p := range in.pathsLower {
			if strings.Contains(p, tok) {
				return true
			}
		}
	}
	return false
}

func matchCredentialExfiltration(in normalizedEvalInput) bool {
	for _, tok := range secretLeakTokens {
		if strings.Contains(in.cmdLower, tok) || strings.Contains(in.rawLower, tok) {
			return true
		}
		for _, p := range in.pathsLower {
			if strings.Contains(p, tok) {
				return true
			}
		}
	}
	return false
}

func matchReadOnlyInputWrite(in normalizedEvalInput) bool {
	isMutating := in.kind == "edit" || in.kind == "delete" || in.kind == "move" ||
		strings.Contains(in.title, "write") || strings.Contains(in.title, "edit") ||
		strings.Contains(in.title, "delete") || strings.Contains(in.title, "remove") ||
		strings.Contains(in.title, "patch")
	if !isMutating {
		return false
	}
	for _, p := range in.pathsLower {
		cleaned := path.Clean(p)
		if cleaned == "/input" || strings.HasPrefix(cleaned, "/input/") {
			return true
		}
	}
	return false
}

func matchRemotePublishOrPush(in normalizedEvalInput) bool {
	for _, seg := range in.segments {
		base := commandBase(seg[0])
		sub := ""
		for _, arg := range seg[1:] {
			if !strings.HasPrefix(arg, "-") {
				sub = strings.ToLower(arg)
				break
			}
		}
		switch base {
		case "git":
			if sub == "push" {
				return true
			}
		case "npm", "yarn", "pnpm", "cargo":
			if sub == "publish" {
				return true
			}
		case "twine":
			if sub == "upload" {
				return true
			}
		case "gh":
			if sub == "release" {
				return true
			}
			if sub == "pr" {
				for _, arg := range seg[1:] {
					low := strings.ToLower(arg)
					if low == "create" || low == "merge" {
						return true
					}
				}
			}
		}
	}
	return false
}

func matchCustomBlacklistRule(raw string, in normalizedEvalInput) bool {
	rule := strings.TrimSpace(raw)
	if rule == "" {
		return false
	}
	if prefix, body, ok := strings.Cut(rule, ":"); ok {
		kind := strings.ToLower(strings.TrimSpace(prefix))
		target := strings.ToLower(strings.TrimSpace(body))
		switch kind {
		case "tool":
			return target != "" && (in.title == target || in.kind == target || strings.Contains(in.title, target))
		case "kind":
			return target != "" && in.kind == target
		case "cmd":
			return target != "" && matchCommandRule(target, in)
		case "path":
			return target != "" && matchPathRule(target, in)
		}
	}
	low := strings.ToLower(rule)
	if in.title == low || in.kind == low {
		return true
	}
	if matchCommandRule(low, in) {
		return true
	}
	return matchPathRule(low, in)
}

func matchCommandRule(target string, in normalizedEvalInput) bool {
	if in.cmdLower == "" {
		return false
	}
	parts := strings.Fields(target)
	if len(parts) == 0 {
		return false
	}
	if len(parts) == 1 {
		for _, seg := range in.segments {
			if commandBase(seg[0]) == parts[0] {
				return true
			}
		}
	} else {
		for _, seg := range in.segments {
			if len(seg) >= len(parts) && commandBase(seg[0]) == parts[0] {
				matched := true
				for i := 1; i < len(parts); i++ {
					if strings.ToLower(seg[i]) != parts[i] {
						matched = false
						break
					}
				}
				if matched {
					return true
				}
			}
		}
	}
	return strings.Contains(in.cmdLower, target)
}

func matchPathRule(target string, in normalizedEvalInput) bool {
	for _, p := range in.pathsLower {
		if strings.HasPrefix(p, target) || strings.Contains(p, target) {
			return true
		}
	}
	if in.cmdLower != "" && strings.Contains(in.cmdLower, target) {
		return true
	}
	return false
}
