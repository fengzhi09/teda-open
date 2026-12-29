package taskruntime

import (
	"context"

	"teda/internal/roleprompt"
	"teda/internal/runmodel"
)

type codingPromptExecutor struct {
	*fakeExecutor
	prompts chan string
}

func (e *codingPromptExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	e.prompts <- roleprompt.WithCodingGuide(ctx, roleprompt.CodingExecute, "host execute contract")
	return e.fakeExecutor.Execute(ctx, spec, obs)
}
