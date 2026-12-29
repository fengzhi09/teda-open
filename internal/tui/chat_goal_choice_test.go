package tui

import (
	"context"
	"sync"

	"teda/internal/uiprotocol"
)

type fakeGoalChooserHost struct {
	*fakeGoalHost
	mu          sync.Mutex
	choiceCalls []fakeGoalChoiceCall
	chooseFn    func(context.Context, uiprotocol.ChatGoalOffer, GoalExecutionChoiceSelection) (GoalPlan, error)
}

type fakeGoalChoiceCall struct {
	offer     uiprotocol.ChatGoalOffer
	selection GoalExecutionChoiceSelection
}

var _ GoalExecutionChooser = (*fakeGoalChooserHost)(nil)

func (h *fakeGoalChooserHost) ChooseExecutionModel(
	ctx context.Context,
	offer uiprotocol.ChatGoalOffer,
	selection GoalExecutionChoiceSelection,
) (GoalPlan, error) {
	h.mu.Lock()
	h.choiceCalls = append(h.choiceCalls, fakeGoalChoiceCall{offer: offer, selection: selection})
	fn := h.chooseFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, offer, selection)
	}
	return sampleReadyGoalPlan(offer), nil
}

func (h *fakeGoalChooserHost) choiceCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.choiceCalls)
}
