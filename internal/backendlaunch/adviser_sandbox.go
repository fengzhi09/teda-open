package backendlaunch

import (
	"errors"
	"strings"
)

const (
	AdviserSandboxModeAuto     = "auto"
	AdviserSandboxModeOff      = "off"
	AdviserSandboxModeOptional = "optional"
	AdviserSandboxModeRequired = "required"

	AdviserToolBoundaryCompat = "compat"
	AdviserToolBoundaryStrict = "strict"

	EnvAdviserSandboxMode  = "TEDA_ADVISER_SANDBOX"
	EnvAdviserToolBoundary = "TEDA_ADVISER_TOOL_BOUNDARY"
)

type AdviserSandboxOptions struct {
	Mode         string
	ToolBoundary string
}

func (o *AdviserSandboxOptions) Validate() error {
	if o == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(o.Mode)) {
	case "", AdviserSandboxModeAuto, AdviserSandboxModeOff, AdviserSandboxModeOptional, AdviserSandboxModeRequired:
	default:
		return errors.New("顾问沙箱模式只接受 auto、off、optional 或 required")
	}
	switch strings.ToLower(strings.TrimSpace(o.ToolBoundary)) {
	case "", AdviserToolBoundaryCompat, AdviserToolBoundaryStrict:
		return nil
	default:
		return errors.New("顾问工具边界策略只接受 compat 或 strict")
	}
}

func (o *AdviserSandboxOptions) toCLIArgs() ([]string, error) {
	if o == nil {
		return nil, nil
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}
	var args []string
	if mode := strings.ToLower(strings.TrimSpace(o.Mode)); mode != "" {
		args = append(args, "--adviser-sandbox", mode)
	}
	if boundary := strings.ToLower(strings.TrimSpace(o.ToolBoundary)); boundary != "" {
		args = append(args, "--adviser-tool-boundary", boundary)
	}
	return args, nil
}

func validateAdviserSandboxEnv(getenv func(string) string) error {
	if getenv == nil {
		return nil
	}
	opts := AdviserSandboxOptions{
		Mode: getenv(EnvAdviserSandboxMode), ToolBoundary: getenv(EnvAdviserToolBoundary),
	}
	return opts.Validate()
}
