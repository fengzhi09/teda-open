package uiprotocol

import "encoding/json"

// FuncDecisionPropose 是系统决策提案函数的固定函数名。
const FuncDecisionPropose = "ui.decision.propose"

// DecisionQuestion 描述一条待评估的独立问题。
// choice 的 criteria 为候选标识到描述的对象；score 的 criteria 为 2 到 10 个字符串的有序数组；noul 无 criteria。
type DecisionQuestion struct {
	Type         string          `json:"type"`
	Instructions string          `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria,omitempty"`
}

// DecisionProposeArgs 是 ui.decision.propose 的入参。
// 服务地址、模型与凭据由后台宿主决定，入参只携带允许用于判断的 state、questions 与 expected_backend_instance_id。
type DecisionProposeArgs struct {
	baseArgs
	ExpectedBackendInstanceID string                      `json:"expected_backend_instance_id"`
	State                     string                      `json:"state"`
	Questions                 map[string]DecisionQuestion `json:"questions"`
}

// DecisionAnswer 是一道题的概率提案；未经业务校准，不能当成验收分或批准标记。
type DecisionAnswer struct {
	Distribution map[string]float64 `json:"distribution,omitempty"`
	Probability  *float64           `json:"probability,omitempty"`
}

// DecisionProposeOut 是 ui.decision.propose 的输出，在响应根对象直接展开 provider、model、fallback_reason 与 answers。
type DecisionProposeOut struct {
	Base
	Provider       string                    `json:"provider"`
	Model          string                    `json:"model"`
	FallbackReason string                    `json:"fallback_reason,omitempty"`
	Answers        map[string]DecisionAnswer `json:"answers"`
}
