package tui

import (
	"context"
	"errors"

	"teda/internal/uiprotocol"
)

type fakeL3GoalHost struct {
	selectedL2 string
	source     string
	autoErr    error
	clearErr   error
	planCalls  []uiprotocol.ChatGoalOffer
	startCalls []fakeGoalStartCall
}

func (h *fakeL3GoalHost) SelectExecutionAgent(agent string) error {
	if agent == uiprotocol.ChatAgentRefL3Model {
		return errors.New("l3-model 不能作为 L2 执行器")
	}
	h.selectedL2 = agent
	h.source = "session"
	return nil
}

func (h *fakeL3GoalHost) SelectedExecutionAgent() string { return h.selectedL2 }

func (h *fakeL3GoalHost) ExecutionAgentSource() string { return h.source }

func (h *fakeL3GoalHost) SelectExecutionAgentAuto() error {
	if h.autoErr != nil {
		return h.autoErr
	}
	h.selectedL2 = ""
	h.source = "auto"
	return nil
}

func (h *fakeL3GoalHost) ClearExecutionAgent() error {
	if h.clearErr != nil {
		return h.clearErr
	}
	h.selectedL2 = ""
	h.source = "auto"
	return nil
}

func (h *fakeL3GoalHost) Plan(_ context.Context, offer uiprotocol.ChatGoalOffer) (GoalPlan, error) {
	h.planCalls = append(h.planCalls, offer)
	plan := GoalPlan{
		Offer:      offer,
		PlanDigest: "digest-" + h.selectedL2,
		Preview: uiprotocol.GoalsPreviewOut{
			Suggestion: &uiprotocol.SuiteSuggestion{
				Recommended:    uiprotocol.SuiteCodingID,
				RecommendedRev: uiprotocol.SuiteCodingRevision,
				Status:         uiprotocol.GoalsPreviewReady,
			},
			ManualOptions: []uiprotocol.GoalsPreviewManualOption{{
				SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision, Name: "编程套件", Status: uiprotocol.GoalsPreviewReady,
			}},
		},
		StartArgs: uiprotocol.GoalsStartArgs{
			SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision,
			Draft: offer.Draft,
		},
	}
	if h.selectedL2 == "" {
		plan.Ready = false
		plan.Gaps = []string{"当前由 L3 独立模型担任顾问，尚未选定 L2 编程执行器；请回复“执行器选 mcode”或“执行器选 codex”。"}
		return plan, nil
	}
	plan.Ready = true
	plan.StartArgs.ProfileRef = "prof-" + h.selectedL2
	plan.StartArgs.WorkspaceRef = "ws-1"
	plan.StartArgs.VerifierRef = "ver-1"
	plan.Preview.Execution = &uiprotocol.GoalsPreviewExecutionOut{
		Available: true,
		Profiles: []uiprotocol.TaskProfileOut{{
			Ref: "prof-" + h.selectedL2, Agent: h.selectedL2, Model: "gpt-5.3-codex", ModelRef: "openai/gpt-5.3-codex", Available: true,
		}},
	}
	return plan, nil
}

func (h *fakeL3GoalHost) Start(_ context.Context, plan GoalPlan, cmdID string) (GoalStarted, error) {
	h.startCalls = append(h.startCalls, fakeGoalStartCall{plan: plan, commandID: cmdID})
	return GoalStarted{
		Result: uiprotocol.GoalsStartOut{
			CommandID: cmdID, TopicID: "t-1", GoalID: "g-1", GoalRevision: 1,
			SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision, TaskID: "task-l2-1",
		},
	}, nil
}
