package taskruntime

import (
	"context"
	"fmt"
	"strings"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

type PlanningAnswerResolver func(context.Context, runmodel.RunSpec) (codingsop.RuleItem, error)

func (rt *Runtime) SetPlanningAnswerResolver(resolve PlanningAnswerResolver) {
	rt.steerHookMu.Lock()
	defer rt.steerHookMu.Unlock()
	rt.resolvePlanningAnswer = resolve
}

func (s *sopSession) planningAnswer(ctx context.Context) (codingsop.RuleItem, error) {
	if s.sopCfg.PlanningAnswer.QuestionID == "" {
		return codingsop.RuleItem{}, nil
	}
	s.rt.steerHookMu.RLock()
	resolve := s.rt.resolvePlanningAnswer
	s.rt.steerHookMu.RUnlock()
	if resolve == nil {
		return codingsop.RuleItem{}, fmt.Errorf("%w: 缺少原目标规划答复核验器", ErrInvalid)
	}
	answer, err := resolve(ctx, s.spec)
	if err == nil && strings.TrimSpace(answer.Text) == "" {
		return codingsop.RuleItem{}, s.fail(&s.execFailure, FailureRequirementMissing, "已绑定的目标答复缺少正文，不能继续规划")
	}
	return answer, err
}

func (s *sopSession) checkPlanningAnswer(next codingsop.ModelCaller) codingsop.ModelCaller {
	return func(ctx context.Context, prompt codingsop.RenderedPrompt) (string, error) {
		if _, err := s.planningAnswer(ctx); err != nil {
			return "", err
		}
		return next(ctx, prompt)
	}
}
