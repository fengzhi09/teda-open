package l2config

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"teda/internal/boxlite"
	"teda/internal/conversation"
)

const (
	AdviserSandboxModeAuto     = "auto"
	AdviserSandboxModeOff      = conversation.AdviserSandboxModeOff
	AdviserSandboxModeOptional = conversation.AdviserSandboxModeOptional
	AdviserSandboxModeRequired = conversation.AdviserSandboxModeRequired
	AdviserToolBoundaryCompat  = "compat"
	AdviserToolBoundaryStrict  = "strict"
)

type AdviserSandboxConfig struct {
	Models                      map[string]BoxLiteModel `yaml:"models,omitempty" json:"models,omitempty"`
	Mode                        string                  `yaml:"mode,omitempty" json:"mode,omitempty"`
	RequireVerifiedToolBoundary bool                    `yaml:"require_verified_tool_boundary,omitempty" json:"require_verified_tool_boundary,omitempty"`
}

type AdviserSandboxResolveOptions struct {
	Mode                        string
	WorkspaceRoot               string
	DeniedPaths                 []string
	RequireVerifiedToolBoundary bool
}

func ValidAdviserSandboxMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", AdviserSandboxModeAuto, AdviserSandboxModeOff, AdviserSandboxModeOptional, AdviserSandboxModeRequired:
		return true
	default:
		return false
	}
}

func ValidAdviserToolBoundary(policy string) bool {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", AdviserToolBoundaryCompat, AdviserToolBoundaryStrict:
		return true
	default:
		return false
	}
}

func validateAdviserSandboxConfig(c *Config, _ map[string]bool) error {
	if c.AdviserSandbox == nil {
		return nil
	}
	if !ValidAdviserSandboxMode(c.AdviserSandbox.Mode) {
		return configErr("顾问沙箱模式只接受 auto、off、optional 或 required")
	}
	for ref, model := range c.AdviserSandbox.Models {
		agent := adviserGuestAgent(ref)
		if c.BoxLite == nil || agent == "" || !boxLiteModelName.MatchString(model.Model) {
			return configErr("顾问模型需要 BoxLite 运行登记以及 mcode 或 codex-acp 的精确模型")
		}
		if err := model.validate(agent); err != nil {
			return err
		}
		for _, executor := range c.BoxLite.Models {
			if model.KeyEnv != "" && model.KeyEnv == executor.KeyEnv {
				return configErr("顾问和 L2 不得共用宿主凭据登记")
			}
		}
	}
	return nil
}

func adviserSandboxRegistryLines(c *Config) []string {
	if c.AdviserSandbox == nil {
		return nil
	}
	lines := []string{"adviser_mode=" + c.AdviserSandbox.Mode}
	if c.AdviserSandbox.RequireVerifiedToolBoundary {
		lines = append(lines, "adviser_strict=true")
	}
	if len(c.AdviserSandbox.Models) > 0 {
		data, _ := json.Marshal(c.AdviserSandbox.Models)
		lines = append(lines, fmt.Sprintf("adviser_models=%x", sha256.Sum256(data)))
	}
	return lines
}

func ResolveAdviserSandbox(_ context.Context, opts AdviserSandboxResolveOptions) (conversation.AdviserSandboxConfig, error) {
	if !ValidAdviserSandboxMode(opts.Mode) {
		return conversation.AdviserSandboxConfig{}, configErr("顾问沙箱模式无效")
	}
	result := conversation.AdviserSandboxConfig{
		Mode: opts.Mode, WorkspaceRoot: opts.WorkspaceRoot, ExtraDeniedPaths: opts.DeniedPaths,
		RequireVerifiedToolBoundary: opts.RequireVerifiedToolBoundary,
	}
	if result.EffectiveMode() != AdviserSandboxModeOff {
		result.UnavailableReason = "顾问 BoxLite 会话尚未接入"
	}
	return result, nil
}

func (o *Opened) ResolveAdviserSandbox(ctx context.Context, override *AdviserSandboxResolveOptions) (conversation.AdviserSandboxConfig, error) {
	var opts AdviserSandboxResolveOptions
	if override != nil {
		opts = *override
	}
	if !ValidAdviserSandboxMode(opts.Mode) {
		return conversation.AdviserSandboxConfig{}, configErr("顾问沙箱模式无效")
	}
	if o != nil && o.Config != nil {
		opts.WorkspaceRoot = o.Config.ResolveWorkspace().Root
		if registered := o.Config.AdviserSandbox; registered != nil {
			if strings.EqualFold(strings.TrimSpace(registered.Mode), AdviserSandboxModeRequired) ||
				strings.TrimSpace(opts.Mode) == "" || strings.EqualFold(strings.TrimSpace(opts.Mode), AdviserSandboxModeAuto) {
				opts.Mode = registered.Mode
			}
			if len(registered.Models) > 0 &&
				(strings.TrimSpace(opts.Mode) == "" || strings.EqualFold(strings.TrimSpace(opts.Mode), AdviserSandboxModeAuto)) {
				opts.Mode = AdviserSandboxModeRequired
			}
			opts.RequireVerifiedToolBoundary = opts.RequireVerifiedToolBoundary || registered.RequireVerifiedToolBoundary
		}
	}
	sb, err := ResolveAdviserSandbox(ctx, opts)
	if err != nil || o == nil || o.Config == nil || o.Config.AdviserSandbox == nil ||
		len(o.Config.AdviserSandbox.Models) == 0 {
		return sb, err
	}
	if strings.EqualFold(strings.TrimSpace(opts.Mode), AdviserSandboxModeOff) {
		return sb, nil
	}
	if o.Config.BoxLite == nil {
		return sb, configErr("顾问缺少 BoxLite 运行登记")
	}
	runner, err := boxlite.New(o.Config.BoxLite.Runtime, filepath.Join(o.Config.Base(), "adviser-boxlite-state"))
	if err != nil {
		return sb, err
	}
	sb.BoxLiteAgents = make(map[string]conversation.BoxLiteAdviser)
	ready := false
	for ref, model := range o.Config.AdviserSandbox.Models {
		agent := adviserGuestAgent(ref)
		if agent == "" || model.validate(agent) != nil {
			continue
		}
		scope, _ := json.Marshal([]any{model, o.Config.BoxLite.Runtime})
		spec := conversation.BoxLiteAdviser{Agent: agent, Model: model.Model, ScopeRevision: fmt.Sprintf("%x", sha256.Sum256(scope))}
		spec.Forward, err = openAdviserBoxLiteGateway(agent, model)
		if err == nil {
			spec.Run = runner.Run
			spec.CheckNoGuest = runner.CheckNoGuest
			ready = true
		}
		sb.BoxLiteAgents[ref] = spec
	}
	if ready {
		sb.UnavailableReason = ""
	} else {
		sb.UnavailableReason = "独立顾问模型登记或宿主凭据不可用"
	}
	return sb, nil
}

func adviserGuestAgent(ref string) string {
	switch ref {
	case "codex-acp":
		return AgentCodex
	case "mcode":
		return AgentMcode
	default:
		return ""
	}
}
