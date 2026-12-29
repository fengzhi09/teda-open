package conversation

import (
	"maps"
	"strings"
)

const (
	// AdviserSandboxModeOff 使用宿主受控进程组，并在状态中如实披露未隔离风险与推荐独立模型。
	AdviserSandboxModeOff = "off"
	// AdviserSandboxModeOptional 优先启用可信 BoxLite 操作系统沙箱；若驱动未就绪或启动失败则回落宿主受控进程组并披露真实原因。
	AdviserSandboxModeOptional = "optional"
	// AdviserSandboxModeRequired 强制要求可信 BoxLite 操作系统沙箱；无驱动、未就绪或启动失败一律硬拒绝，绝不静默降级。
	AdviserSandboxModeRequired = "required"
)

// AdviserSandboxConfig 描述顾问/基础 Agent 进程可选的可信操作系统沙箱边界。
// 沙箱内采用独立空工作目录、私有空 HOME/TMP 与最小白名单环境：绝不默认复制宿主代理、独立 L3 令牌或本机私有配置。
type AdviserSandboxConfig struct {
	BoxLiteAgents map[string]BoxLiteAdviser

	// Mode 为显式沙箱策略模式（"off" | "optional" | "required"）；留空时按 Required 推导以兼容旧调用。
	Mode string
	// Required 为 true 时，若沙箱不可用、无驱动或启动失败则硬拒绝，绝不静默降级到宿主裸进程。
	// Required 为 false 时，若沙箱不可用或启动失败则回落宿主受控进程组，并在状态中如实披露未隔离风险与推荐独立模型。
	Required bool
	// UnavailableReason 记录预检阶段已发现的沙箱未就绪脱敏原因（如无驱动、非 Linux 平台、摘要不符或缺少后端）。
	// 当 Mode 为 required（或 Required=true）时，非空即在启动任何进程前硬拒绝；optional 时作为真实回落原因披露。
	UnavailableReason string
	// RequireVerifiedToolBoundary 为 true 时，若既未核实操作系统沙箱隔离（!osVerified）且 ACP Agent 又未核实
	// 只读/plan 工具边界（如 mcode 未公开 permissionMode 或不含 plan），则在发送任何 prompt 前硬拒绝。
	RequireVerifiedToolBoundary bool
	// WorkspaceRoot 为可选工程绝对路径；配置后将显式列入沙箱 DeniedPaths 禁止顾问读写工程。
	WorkspaceRoot string
	// ReadOnlyPaths 为可选附加只读路径（仅用于 Agent 二进制或受信只读依赖，禁止传入工程或用户凭据目录）。
	ReadOnlyPaths []string
	// ExtraDeniedPaths 为可选附加禁止路径。
	ExtraDeniedPaths []string
	// AllowedEnvKeys 为可选附加安全环境变量白名单键名；仍受 TEDA_*、自定义 L3 APIKeyEnv、代理与保留键过滤约束。
	AllowedEnvKeys []string
}

// EffectiveMode 返回规范化后的顾问沙箱策略模式（"off" | "optional" | "required"）。
func (c AdviserSandboxConfig) EffectiveMode() string {
	if c.Required {
		return AdviserSandboxModeRequired
	}
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case AdviserSandboxModeRequired:
		return AdviserSandboxModeRequired
	case AdviserSandboxModeOptional:
		return AdviserSandboxModeOptional
	case AdviserSandboxModeOff:
		return AdviserSandboxModeOff
	}
	return AdviserSandboxModeOff
}

func cloneAdviserSandboxConfig(src AdviserSandboxConfig) AdviserSandboxConfig {
	dst := src
	dst.BoxLiteAgents = maps.Clone(src.BoxLiteAgents)
	dst.Mode = src.EffectiveMode()
	dst.Required = dst.Mode == AdviserSandboxModeRequired
	dst.UnavailableReason = strings.TrimSpace(src.UnavailableReason)
	if len(src.ReadOnlyPaths) > 0 {
		dst.ReadOnlyPaths = append([]string(nil), src.ReadOnlyPaths...)
	}
	if len(src.ExtraDeniedPaths) > 0 {
		dst.ExtraDeniedPaths = append([]string(nil), src.ExtraDeniedPaths...)
	}
	if len(src.AllowedEnvKeys) > 0 {
		dst.AllowedEnvKeys = append([]string(nil), src.AllowedEnvKeys...)
	}
	return dst
}

// ConfigureAdviserSandbox 配置顾问/基础 Agent 可选的可信 BoxLite 操作系统沙箱边界；
// 应在对话启动前调用，传零值恢复默认宿主受控进程组模式。
func (o *Owner) ConfigureAdviserSandbox(cfg AdviserSandboxConfig) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sandboxCfg = cloneAdviserSandboxConfig(cfg)
}

// AdviserSandbox 返回当前 Owner 生效的沙箱配置只读副本。
func (o *Owner) AdviserSandbox() AdviserSandboxConfig {
	o.mu.Lock()
	defer o.mu.Unlock()
	return cloneAdviserSandboxConfig(o.sandboxCfg)
}
