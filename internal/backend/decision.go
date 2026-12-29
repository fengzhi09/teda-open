package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"teda/internal/decision"
	"teda/internal/uiprotocol"
)

type decisionCaller interface {
	Propose(ctx context.Context, in decision.Input) (decision.Result, error)
	Close()
}

// decisionPropose 处理 ui.decision.propose：核对后台实例后原样透传问题和候选给决策引擎。
// 返回的是概率提案，不触发授权、写入或工具执行。
func (s *Service) decisionPropose(ctx context.Context, args uiprotocol.DecisionProposeArgs) (uiprotocol.DecisionProposeOut, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.DecisionProposeOut{}, prob
	}
	if s.isClosed() {
		return uiprotocol.DecisionProposeOut{}, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	if prob := validateDecisionArgs(args); prob != nil {
		return uiprotocol.DecisionProposeOut{}, prob
	}
	res, err := s.proposeDecision(ctx, decisionInput(args))
	if err != nil {
		return uiprotocol.DecisionProposeOut{}, decisionProblem(ctx, err)
	}
	return decisionOut(res), nil
}

func (s *Service) proposeDecision(ctx context.Context, in decision.Input) (decision.Result, error) {
	if s.decisionTestCaller != nil {
		return s.decisionTestCaller.Propose(ctx, in)
	}
	if s.decision == nil {
		return decision.Result{}, decision.ErrUnavailable
	}
	return s.decision.Propose(ctx, in)
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func validateDecisionArgs(args uiprotocol.DecisionProposeArgs) *uiprotocol.Problem {
	if strings.TrimSpace(args.State) == "" {
		return problem(uiprotocol.CodeInvalidArgument, "state 不能为空。", false)
	}
	if len(args.Questions) == 0 {
		return problem(uiprotocol.CodeInvalidArgument, "questions 不能为空。", false)
	}
	for id, q := range args.Questions {
		if strings.TrimSpace(id) == "" {
			return problem(uiprotocol.CodeInvalidArgument, "问题标识不能为空。", false)
		}
		if strings.TrimSpace(q.Instructions) == "" {
			return problem(uiprotocol.CodeInvalidArgument, "问题 instructions 不能为空。", false)
		}
		switch q.Type {
		case "choice":
			if !validChoiceCriteria(q.Criteria) {
				return problem(uiprotocol.CodeInvalidArgument, "choice 题目的 criteria 必须是非空字符串映射对象。", false)
			}
		case "score":
			if !validScoreCriteria(q.Criteria) {
				return problem(uiprotocol.CodeInvalidArgument, "score 题目的 criteria 必须是 2 到 10 个非空字符串的数组。", false)
			}
		case "noul":
			if len(bytes.TrimSpace(q.Criteria)) > 0 {
				return problem(uiprotocol.CodeInvalidArgument, "noul 题目不得包含 criteria。", false)
			}
		default:
			return problem(uiprotocol.CodeInvalidArgument, "不支持的决策题型。", false)
		}
	}
	return nil
}

func validChoiceCriteria(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &entries); err != nil || len(entries) == 0 {
		return false
	}
	for key, val := range entries {
		if strings.TrimSpace(key) == "" || !validJSONNonEmptyString(val) {
			return false
		}
	}
	return true
}

func validScoreCriteria(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil || len(items) < 2 || len(items) > 10 {
		return false
	}
	for _, item := range items {
		if !validJSONNonEmptyString(item) {
			return false
		}
	}
	return true
}

func validJSONNonEmptyString(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return false
	}
	return strings.TrimSpace(s) != ""
}

func decisionInput(args uiprotocol.DecisionProposeArgs) decision.Input {
	questions := make(map[string]decision.Question, len(args.Questions))
	for id, q := range args.Questions {
		var criteria json.RawMessage
		if len(q.Criteria) > 0 {
			criteria = bytes.Clone(q.Criteria)
		}
		questions[id] = decision.Question{Type: q.Type, Instructions: q.Instructions, Criteria: criteria}
	}
	return decision.Input{State: args.State, Questions: questions}
}

func decisionOut(res decision.Result) uiprotocol.DecisionProposeOut {
	answers := make(map[string]uiprotocol.DecisionAnswer, len(res.Answers))
	for id, ans := range res.Answers {
		var prob *float64
		if ans.Probability != nil {
			v := *ans.Probability
			prob = &v
		}
		answers[id] = uiprotocol.DecisionAnswer{Distribution: maps.Clone(ans.Distribution), Probability: prob}
	}
	return uiprotocol.DecisionProposeOut{
		Provider: res.Provider, Model: res.Model, FallbackReason: res.FallbackReason, Answers: answers,
	}
}

var decisionProblemTable = []errorProblemRow{
	{decision.ErrInvalid, uiprotocol.CodeInvalidArgument, "决策入参不合法。", false},
	{decision.ErrUnavailable, uiprotocol.CodeDependencyUnavailable, "决策服务当前不可用。", true},
}

// decisionProblem 把决策引擎错误映射为稳定协议错误，不泄漏底层错误文本、路径或凭据。
func decisionProblem(ctx context.Context, err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, context.Canceled), ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled):
		return problem(uiprotocol.CodeCanceled, "请求已取消。", true)
	case errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return problem(uiprotocol.CodeTimeout, "决策请求已超过操作截止时间。", true)
	default:
		return matchErrorProblem(err, decisionProblemTable, uiprotocol.CodeInternal, "决策服务返回了未知错误。", false)
	}
}
