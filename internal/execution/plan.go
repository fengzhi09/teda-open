package execution

import (
	"context"
	"fmt"
	"os"
	"strings"

	"teda/internal/runmodel"
)

const (
	maxPlanPromptBytes = 512 << 10
	planEventTextLimit = 64 << 10
)

// ExecutePlan 在独立受限容器内以同一真实 ACP 档位执行单轮只读规划：
// 要求工作目录为空目录且不挂载任何 ReadOnly 输入，关闭全部工具扩展与权限批准，
// 仅发送已校验的规划 System/User prompt（不套用修改引导 buildPrompt），不向 EventAssistantText 注入额外文本。
func (e *Executor) ExecutePlan(ctx context.Context, spec runmodel.RunSpec, systemPrompt, userPrompt string, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	if strings.TrimSpace(systemPrompt) == "" || strings.TrimSpace(userPrompt) == "" {
		e.noteNeverStartedIfIdle(spec)
		return runmodel.ExecutionOutcome{}, fmt.Errorf("%w: plan system and user prompts are required", runmodel.ErrInvalid)
	}
	if len(spec.Spec.Workspace.ReadOnly) != 0 {
		e.noteNeverStartedIfIdle(spec)
		return runmodel.ExecutionOutcome{}, fmt.Errorf("%w: plan mode forbids read-only input mounts", runmodel.ErrInvalid)
	}
	if err := validateEmptyPlanRoot(spec.Spec.Workspace.Root); err != nil {
		e.noteNeverStartedIfIdle(spec)
		return runmodel.ExecutionOutcome{}, err
	}
	rawPrompt := buildPlanPrompt(systemPrompt, userPrompt)
	limit := maxPlanPromptBytes
	if e.cfg.FrameLimit > 0 && e.cfg.FrameLimit < limit {
		limit = e.cfg.FrameLimit
	}
	if len(rawPrompt) > limit {
		e.noteNeverStartedIfIdle(spec)
		return runmodel.ExecutionOutcome{}, fmt.Errorf("%w: plan prompt exceeds %d bytes (config: %s)", runmodel.ErrInvalid, limit, diagKeyFrameLimit)
	}
	return e.execute(ctx, spec, obs, execOptions{planMode: true, rawPrompt: rawPrompt})
}

func buildPlanPrompt(systemPrompt, userPrompt string) string {
	return strings.TrimSpace(systemPrompt) + "\n\n" + strings.TrimSpace(userPrompt) + "\n"
}

func validateEmptyPlanRoot(path string) error {
	real, err := validateMountRoot(path)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(real)
	if err != nil {
		return fmt.Errorf("execution: read plan workspace %q: %w", truncate(real, 128), err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("%w: plan workspace %q must be empty", runmodel.ErrInvalid, truncate(real, 128))
	}
	return nil
}
