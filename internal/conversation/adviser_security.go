package conversation

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"teda/internal/l3model"
)

// 顾问与基础 Agent 的真实边界级别；绝不把提示词、空目录或拒绝 ACP 权限请求算作已隔离。
const (
	BoundaryIsolatedOS       = "os_sandbox_verified"
	BoundaryProtocolReadOnly = "protocol_readonly_unisolated"
	BoundaryUnverifiedHost   = "unverified_host_process"
	BoundaryIndependentModel = "independent_model_no_local_tools"

	CLIBoundaryVerifiedReadOnly = "verified_readonly"
	CLIBoundaryVerifiedPlan     = "verified_plan"
	CLIBoundaryUnverified       = "unverified"
	CLIBoundaryNoneNeeded       = "none_needed"
)

// errSandboxRequired 表示宿主强制要求可信操作系统沙箱但不可用或启动失败，拒绝静默降级到宿主裸进程。
var errSandboxRequired = errors.New("conversation: trusted os sandbox unavailable")

type sandboxRequiredError struct {
	detail string
}

func (e sandboxRequiredError) Error() string {
	if e.detail == "" {
		return errSandboxRequired.Error()
	}
	return errSandboxRequired.Error() + ": " + e.detail
}

func (e sandboxRequiredError) Unwrap() error { return errSandboxRequired }

func newSandboxRequiredError(detail string) error {
	return sandboxRequiredError{detail: strings.TrimSpace(detail)}
}

// errUnverifiedToolBoundary 表示策略要求已核实工具边界或操作系统沙箱，但当前 Agent 两者均未核实，拒绝在无边界保护下发请求。
var errUnverifiedToolBoundary = errors.New("conversation: unverified adviser tool boundary")

// BoundaryStatus 描述某次顾问/对话入口实际核实的安全边界事实，绝不虚报隔离。
type BoundaryStatus struct {
	Level                string `json:"level"`
	OSSandboxVerified    bool   `json:"os_sandbox_verified"`
	OSSandboxBackend     string `json:"os_sandbox_backend,omitempty"`
	CLIToolBoundary      string `json:"cli_tool_boundary"`
	ProtocolPermRejected bool   `json:"protocol_perm_rejected"`
	EmptyWorkDir         bool   `json:"empty_work_dir"`
	RiskSummary          string `json:"risk_summary,omitempty"`
	RecommendIndependent bool   `json:"recommend_independent,omitempty"`
}

// cloneBoundaryStatus 返回 BoundaryStatus 的值拷贝指针。
func cloneBoundaryStatus(src *BoundaryStatus) *BoundaryStatus {
	if src == nil {
		return nil
	}
	cp := *src
	return &cp
}

func cloneProcessRecord(src *ProcessRecord) *ProcessRecord {
	if src == nil {
		return nil
	}
	cp := *src
	return &cp
}

// independentModelBoundary 返回独立 L3 模型的边界事实：直连推理接口，不启动本地工具型 Agent 进程。
func independentModelBoundary() BoundaryStatus {
	return BoundaryStatus{
		Level:                BoundaryIndependentModel,
		OSSandboxVerified:    false,
		CLIToolBoundary:      CLIBoundaryNoneNeeded,
		ProtocolPermRejected: false,
		EmptyWorkDir:         false,
		RecommendIndependent: false,
	}
}

// staticAgentBoundary 返回启动前对登记 Agent 的保守静态边界评估；启动前绝不宣称已通过 OS 沙箱核实。
func staticAgentBoundary(agentRef string, sandboxConfigured bool) BoundaryStatus {
	if sandboxConfigured {
		return staticAgentBoundaryForState(agentRef, AdviserSandboxModeOptional, true, "")
	}
	return staticAgentBoundaryForState(agentRef, AdviserSandboxModeOff, false, "")
}

// staticAgentBoundaryWithSandbox 根据当前生效的顾问沙箱配置返回启动前保守边界评估；
// 启动前绝不宣称已通过操作系统沙箱核实，对必需沙箱未就绪或可选沙箱未就绪均如实披露风险与独立模型建议。
func staticAgentBoundaryWithSandbox(agentRef string, sb AdviserSandboxConfig) BoundaryStatus {
	mode := sb.EffectiveMode()
	reason := strings.TrimSpace(sb.UnavailableReason)
	return staticAgentBoundaryForState(agentRef, mode, false, reason)
}

func staticAgentBoundaryForState(agentRef, mode string, sandboxReady bool, reason string) BoundaryStatus {
	if agentRef == AgentRefL3Model {
		return independentModelBoundary()
	}

	if agentRef == codexRef {
		risk := "Codex 适配器将在会话握手阶段强制核实 read-only 只读模式，但默认运行在宿主进程、未核实操作系统沙箱隔离；如需更高安全边界，推荐配置独立 L3 模型（l3-model）。"
		switch {
		case mode == AdviserSandboxModeRequired && !sandboxReady:
			if reason != "" {
				risk = "已设为必需可信 BoxLite 操作系统沙箱，但当前未就绪（" + reason + "），启动 Codex 时将硬拒绝且不降级到宿主进程；请修复 BoxLite 环境或改用独立 L3 模型（l3-model）。"
			} else {
				risk = "已设为必需可信 BoxLite 操作系统沙箱，但当前未装配可用驱动，启动 Codex 时将硬拒绝且不降级到宿主进程；请修复 BoxLite 环境或改用独立 L3 模型（l3-model）。"
			}
		case mode == AdviserSandboxModeRequired && sandboxReady:
			risk = "已配置必需可信 BoxLite 操作系统沙箱策略，将在启动时现场核验沙箱与 read-only 只读模式；未启动前不视为已隔离。"
		case mode == AdviserSandboxModeOptional && sandboxReady:
			risk = "已配置可信 BoxLite 操作系统沙箱策略，将在启动时现场核验沙箱与 read-only 只读模式；未启动前不视为已隔离。"
		case mode == AdviserSandboxModeOptional && !sandboxReady:
			risk = "已配置可选可信 BoxLite 沙箱但当前未就绪（" + adviserSandboxUnavailable(reason) + "），Codex 虽会核实 read-only 模式但仍在宿主进程运行；推荐配置独立 L3 模型（l3-model）。"
		case reason != "":
			risk = "Codex 适配器将在会话握手阶段强制核实 read-only 只读模式，当前未启用操作系统沙箱隔离（" + reason + "）；如需更高安全边界，推荐配置独立 L3 模型（l3-model）。"
		}
		return BoundaryStatus{
			Level:                BoundaryProtocolReadOnly,
			OSSandboxVerified:    false,
			CLIToolBoundary:      CLIBoundaryVerifiedReadOnly,
			ProtocolPermRejected: true,
			EmptyWorkDir:         true,
			RiskSummary:          risk,
			RecommendIndependent: true,
		}
	}

	risk := "mcode acp CLI 无已核实的只读或禁用工具启动参数，且默认运行在宿主进程、无操作系统沙箱隔离；提示词、空目录与拒绝 ACP 权限请求不能阻断模型自跑宿主工具，推荐配置独立 L3 模型（l3-model）。"
	switch {
	case mode == AdviserSandboxModeRequired && !sandboxReady:
		if reason != "" {
			risk = "已设为必需可信 BoxLite 操作系统沙箱，但当前未就绪（" + reason + "），启动 mcode 时将硬拒绝且不降级到宿主进程；请修复 BoxLite 环境或改用独立 L3 模型（l3-model）。"
		} else {
			risk = "已设为必需可信 BoxLite 操作系统沙箱，但当前未装配可用驱动，启动 mcode 时将硬拒绝且不降级到宿主进程；请修复 BoxLite 环境或改用独立 L3 模型（l3-model）。"
		}
	case mode == AdviserSandboxModeRequired && sandboxReady:
		risk = "已配置必需可信 BoxLite 操作系统沙箱策略，将在启动时现场核验；mcode acp CLI 本身无已核实只读参数，未启动前不视为已隔离。"
	case mode == AdviserSandboxModeOptional && sandboxReady:
		risk = "已配置可信 BoxLite 操作系统沙箱策略，将在启动时现场核验；mcode acp CLI 本身无已核实只读参数，未启动前不视为已隔离。"
	case mode == AdviserSandboxModeOptional && !sandboxReady:
		risk = "已配置可选可信 BoxLite 沙箱但当前未就绪（" + adviserSandboxUnavailable(reason) + "）；mcode acp CLI 无已核实只读参数且无操作系统沙箱隔离，推荐配置独立 L3 模型（l3-model）。"
	case reason != "":
		risk = "mcode acp CLI 无已核实的只读或禁用工具启动参数，当前未启用操作系统沙箱隔离（" + reason + "）；提示词、空目录与拒绝 ACP 权限请求不能阻断模型自跑宿主工具，推荐配置独立 L3 模型（l3-model）。"
	}
	return BoundaryStatus{
		Level:                BoundaryUnverifiedHost,
		OSSandboxVerified:    false,
		CLIToolBoundary:      CLIBoundaryUnverified,
		ProtocolPermRejected: true,
		EmptyWorkDir:         true,
		RiskSummary:          risk,
		RecommendIndependent: true,
	}
}

// permissionModeOutcome 表示 ACP 握手时核实的协议模式事实。
const (
	permOutcomeCodexReadOnly = "codex_readonly"
	permOutcomePlan          = "plan"
	permOutcomeNoPlan        = "no_plan"
	permOutcomeNotAdvertised = "not_advertised"
)

// evaluateRuntimeBoundary 根据本次真实启动的 OS 沙箱核实结果与 ACP 模式核实结果计算真实边界状态与可见提示文案。
func evaluateRuntimeBoundary(osVerified bool, osBackend, fallbackNote, permOutcome string) (BoundaryStatus, string) {
	b := BoundaryStatus{
		OSSandboxVerified:    osVerified,
		OSSandboxBackend:     osBackend,
		ProtocolPermRejected: true,
		EmptyWorkDir:         true,
	}
	switch permOutcome {
	case permOutcomeCodexReadOnly:
		b.CLIToolBoundary = CLIBoundaryVerifiedReadOnly
	case permOutcomePlan:
		b.CLIToolBoundary = CLIBoundaryVerifiedPlan
	default:
		b.CLIToolBoundary = CLIBoundaryUnverified
	}

	if osVerified {
		b.Level = BoundaryIsolatedOS
		b.RecommendIndependent = false
		switch permOutcome {
		case permOutcomeCodexReadOnly:
			return b, "Codex 会话已核实为 read-only 只读模式，并由可信操作系统沙箱（" + osBackend + "）隔离运行（保护工程、家目录与宿主令牌），未授原生工具权限。"
		case permOutcomePlan:
			return b, "已请求 plan 模式，并由可信操作系统沙箱（" + osBackend + "）隔离运行（保护工程、家目录与宿主令牌），未授原生工具权限。"
		case permOutcomeNoPlan:
			b.RiskSummary = "Agent 公开了 permissionMode 但不含 plan，未核实 CLI 只读能力；当前仅由可信操作系统沙箱（" + osBackend + "）提供隔离边界。"
			return b, "已由可信操作系统沙箱（" + osBackend + "）隔离运行（保护工程、家目录与宿主令牌），但 Agent 公开了 permissionMode 但不含 plan，未核实 CLI 只读能力；未授原生工具权限。"
		default:
			b.RiskSummary = "Agent 未公开 permissionMode 选项，未核实 CLI 只读能力；当前仅由可信操作系统沙箱（" + osBackend + "）提供隔离边界。"
			return b, "已由可信操作系统沙箱（" + osBackend + "）隔离运行（保护工程、家目录与宿主令牌），但 Agent 未公开 permissionMode 选项，未核实 CLI 只读能力；未授原生工具权限。"
		}
	}

	// 未核实 OS 操作系统沙箱：绝不声称已隔离，如实披露风险并推荐独立 L3 模型。
	b.RecommendIndependent = true
	notePrefix := ""
	if strings.TrimSpace(fallbackNote) != "" {
		notePrefix = "（" + strings.TrimSpace(fallbackNote) + "）"
	}
	switch permOutcome {
	case permOutcomeCodexReadOnly:
		b.Level = BoundaryProtocolReadOnly
		b.RiskSummary = "未启用操作系统沙箱隔离" + notePrefix + "：Codex 虽已核实 read-only 模式，但仍在宿主进程运行，提示词、空目录与拒绝 ACP 权限请求不构成操作系统沙箱；推荐配置独立 L3 模型（l3-model）。"
		return b, "Codex 会话已核实为 read-only 只读模式。风险提示：未启用操作系统沙箱隔离" + notePrefix + "（仍在宿主进程运行，提示词、空目录与拒绝 ACP 权限请求不构成操作系统沙箱）；为保护工程、家目录与本机令牌，推荐配置独立 L3 模型（l3-model）。"
	case permOutcomePlan:
		b.Level = BoundaryProtocolReadOnly
		b.RiskSummary = "未启用操作系统沙箱隔离" + notePrefix + "：已请求 plan 模式但仍在宿主进程运行，提示词、空目录与拒绝 ACP 权限请求不构成操作系统沙箱；推荐配置独立 L3 模型（l3-model）。"
		return b, "已请求 plan 模式。风险提示：未启用操作系统沙箱隔离" + notePrefix + "（仍在宿主进程运行，提示词、空目录与拒绝 ACP 权限请求不构成操作系统沙箱）；为保护工程、家目录与本机令牌，推荐配置独立 L3 模型（l3-model）。"
	case permOutcomeNoPlan:
		b.Level = BoundaryUnverifiedHost
		b.RiskSummary = "未核实只读/禁用工具能力且无操作系统沙箱隔离" + notePrefix + "：Agent 公开了 permissionMode 但不含 plan，当前以宿主用户身份运行，仅靠提示词、空目录或拒绝 ACP 授权无法阻断模型自跑宿主工具；推荐配置独立 L3 模型（l3-model）。"
		return b, "风险提示：Agent 公开了 permissionMode 但不含 plan，未核实只读/禁用工具能力，且无操作系统沙箱隔离" + notePrefix + "（以当前宿主用户身份运行，提示词、空目录与拒绝 ACP 授权无法阻断模型自跑宿主工具，可能访问工程、家目录与本机配置）；推荐配置独立 L3 模型（l3-model）。"
	default:
		b.Level = BoundaryUnverifiedHost
		b.RiskSummary = "未核实只读/禁用工具能力且无操作系统沙箱隔离" + notePrefix + "：Agent 未公开 permissionMode 选项，当前以宿主用户身份运行，仅靠提示词、空目录或拒绝 ACP 授权无法阻断模型自跑宿主工具；推荐配置独立 L3 模型（l3-model）。"
		return b, "风险提示：Agent 未公开 permissionMode 选项，未核实只读/禁用工具能力，且无操作系统沙箱隔离" + notePrefix + "（以当前宿主用户身份运行，提示词、空目录与拒绝 ACP 授权无法阻断模型自跑宿主工具，可能访问工程、家目录与本机配置）；推荐配置独立 L3 模型（l3-model）。"
	}
}

// proxyEnvKeys 为不应默认复制到顾问/基础 Agent 子进程的代理变量（大小写不敏感匹配）。
var proxyEnvKeys = map[string]bool{
	"HTTP_PROXY":  true,
	"HTTPS_PROXY": true,
	"ALL_PROXY":   true,
	"NO_PROXY":    true,
	"FTP_PROXY":   true,
	"SOCKS_PROXY": true,
	"GRPC_PROXY":  true,
}

func isProxyEnvKey(name string) bool {
	return proxyEnvKeys[strings.ToUpper(strings.TrimSpace(name))]
}

func isBlockedControlEnvKey(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return true
	}
	if strings.HasPrefix(upper, "TEDA_") || l3model.IsSecretEnvKey(upper) {
		return true
	}
	if upper == strings.ToUpper(codexModeEnv) || upper == strings.ToUpper(codexPathEnv) {
		return true
	}
	return false
}

// collectSensitiveEnvNames 汇总需要从子进程环境中剥离的全部敏感变量名（含用户自定义的独立 L3 APIKeyEnv）。
// 仅做只读检查，绝不修改用户配置或触发网络请求。
func collectSensitiveEnvNames(cfg l3model.Config, getenv func(string) string) map[string]bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	blocked := map[string]bool{}
	add := func(name string) {
		name = strings.ToUpper(strings.TrimSpace(name))
		if name != "" {
			blocked[name] = true
		}
	}
	add(cfg.Model.APIKeyEnv)
	add(getenv(l3model.EnvModelKeyEnv))
	for _, k := range readL3APIKeyEnvsFromDisk(getenv) {
		add(k)
	}
	return blocked
}

// readL3APIKeyEnvsFromDisk 只读解析 TEDA_L3_CONFIG 或 XDG l3_model.json 中的 model.api_key_env，
// 确保即使 Owner 尚未调用 ConfigureL3，用户自定义的独立模型密钥环境变量也不会泄露给 ACP 子进程。
func readL3APIKeyEnvsFromDisk(getenv func(string) string) []string {
	var paths []string
	if explicit := strings.TrimSpace(getenv(l3model.EnvConfigPath)); explicit != "" {
		paths = append(paths, explicit)
	}
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
		paths = append(paths, filepath.Join(xdg, l3model.DefaultConfigRelPath))
	} else if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		paths = append(paths, filepath.Join(dir, l3model.DefaultConfigRelPath))
	}
	var out []string
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) > 256*1024 {
			continue
		}
		var doc struct {
			Model struct {
				APIKeyEnv string `json:"api_key_env"`
			} `json:"model"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			if k := strings.TrimSpace(doc.Model.APIKeyEnv); k != "" {
				out = append(out, k)
			}
		}
	}
	return out
}

// filterProcessEnv 过滤传递给宿主基础 Agent 子进程的环境变量：
// 1. 剥离全部 TEDA_*（含后台令牌、L3 配置与诊断模型变量）；
// 2. 剥离独立 L3 模型自定义 APIKeyEnv（无论是否以 TEDA_ 开头，大小写不敏感）及精确匹配的明文 L3 APIKey；
// 3. 剥离外部传入的 INITIAL_AGENT_MODE / CODEX_PATH；
// 4. 剥离宿主代理变量（HTTP_PROXY / HTTPS_PROXY / ALL_PROXY / NO_PROXY 等），避免代理与凭据被默认复制。
func filterProcessEnv(environ []string, cfg l3model.Config, getenv func(string) string) []string {
	secretNames := collectSensitiveEnvNames(cfg, getenv)
	secretVal := strings.TrimSpace(cfg.Model.APIKey)
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		key, val, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(strings.TrimSpace(key))
		if isBlockedControlEnvKey(upper) || isProxyEnvKey(upper) || secretNames[upper] {
			continue
		}
		if len(secretVal) >= 8 && strings.TrimSpace(val) == secretVal {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func adviserSandboxUnavailable(reason string) string {
	if reason == "" {
		reason = "顾问 BoxLite 会话尚未接入"
	}
	return "顾问 BoxLite 会话尚未接入，当前使用已选的宿主受控进程模式（" + reason + "）"
}
