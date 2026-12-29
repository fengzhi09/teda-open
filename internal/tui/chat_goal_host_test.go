package tui

import (
	"context"

	"teda/internal/uiprotocol"
)

type stubGoalHost struct {
	planFn  func(context.Context, uiprotocol.ChatGoalOffer) (GoalPlan, error)
	startFn func(context.Context, GoalPlan, string) (GoalStarted, error)
}

func (s *stubGoalHost) Plan(ctx context.Context, offer uiprotocol.ChatGoalOffer) (GoalPlan, error) {
	if s.planFn != nil {
		return s.planFn(ctx, offer)
	}
	return GoalPlan{Offer: offer}, nil
}

func (s *stubGoalHost) Start(ctx context.Context, plan GoalPlan, commandID string) (GoalStarted, error) {
	if s.startFn != nil {
		return s.startFn(ctx, plan, commandID)
	}
	return GoalStarted{Result: uiprotocol.GoalsStartOut{CommandID: commandID}}, nil
}
