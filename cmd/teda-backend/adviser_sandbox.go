package main

import (
	"context"
	"errors"
	"os"
	"strings"

	"teda/internal/backend"
	"teda/internal/conversation"
	"teda/internal/l2config"
)

const (
	envAdviserSandboxMode  = "TEDA_ADVISER_SANDBOX"
	envAdviserToolBoundary = "TEDA_ADVISER_TOOL_BOUNDARY"
)

type adviserSandboxCLIOptions struct {
	Mode         string
	ToolBoundary string
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, value := range values {
		if s := strings.TrimSpace(value); s != "" {
			return s
		}
	}
	return ""
}

func prepareBackendAdviserSandbox(
	ctx context.Context, opened *l2config.Opened, cfg *backend.Config, cli adviserSandboxCLIOptions, getenv func(string) string,
) (conversation.AdviserSandboxConfig, error) {
	if cfg == nil {
		return conversation.AdviserSandboxConfig{}, errors.New("后台配置为空")
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	boundary := strings.ToLower(firstNonEmptyTrimmed(cli.ToolBoundary, getenv(envAdviserToolBoundary)))
	if !l2config.ValidAdviserToolBoundary(boundary) {
		return conversation.AdviserSandboxConfig{}, errors.New("顾问工具边界策略只接受 compat 或 strict")
	}
	mode := firstNonEmptyTrimmed(cli.Mode, getenv(envAdviserSandboxMode))
	if !l2config.ValidAdviserSandboxMode(mode) {
		return conversation.AdviserSandboxConfig{}, errors.New("顾问沙箱模式无效")
	}
	if cfg.SuiteBilling != nil {
		mode = l2config.AdviserSandboxModeRequired
	}
	override := l2config.AdviserSandboxResolveOptions{
		Mode:          mode,
		WorkspaceRoot: cfg.Workspace, RequireVerifiedToolBoundary: boundary == l2config.AdviserToolBoundaryStrict,
	}
	resolved, err := opened.ResolveAdviserSandbox(ctx, &override)
	if err != nil {
		return conversation.AdviserSandboxConfig{}, err
	}
	cfg.AdviserSandbox = &resolved
	return resolved, nil
}
