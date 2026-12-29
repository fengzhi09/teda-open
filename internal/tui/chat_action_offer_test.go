package tui

import (
	"context"
	"sync"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type syntheticChatActionServer struct {
	mu sync.Mutex

	instanceID  string
	workspaceID string
	convRef     string

	chatStage string
	entries   []uiprotocol.ChatEntry
	offer     *uiprotocol.ChatActionOffer
	offerFn   func(goalID string) *uiprotocol.ChatActionOffer

	drivers   []uiprotocol.InteractionDriverStatus
	grants    []uiprotocol.InteractionGrant
	proposals []uiprotocol.InteractionProposal
	receipts  []uiprotocol.InteractionReceipt
	topics    []uiprotocol.BoardTopic
	goals     []uiprotocol.BoardGoal

	calls        []string
	lastChatGet  uiprotocol.ChatGetArgs
	lastPropose  *uiprotocol.InteractionProposeArgs
	lastGrant    *uiprotocol.InteractionGrantArgs
	lastApprove  *uiprotocol.InteractionApproveArgs
	lastReject   *uiprotocol.InteractionRejectArgs
	boardApplies []uiprotocol.BoardApplyArgs

	proposeErrOnce  error
	boardErrOnce    error
	proposeCount    int
	approveCount    int
	rejectCount     int
	grantCount      int
	boardApplyCount int

	// 忠实模拟真实后台的 ActionOffer 一次性消费回执，绝不放宽校验。
	consumedOffers        map[string]string
	consumedByCmd         map[string]string
	proposalByCmd         map[string]uiprotocol.InteractionProposal
	keepOfferAfterConsume bool
}

func (s *syntheticChatActionServer) currentOfferLocked(goalID string) *uiprotocol.ChatActionOffer {
	var offer *uiprotocol.ChatActionOffer
	if s.offerFn != nil {
		offer = s.offerFn(goalID)
	} else if s.offer != nil {
		offer = cloneChatActionOffer(s.offer)
	}
	if offer == nil {
		return nil
	}
	if !s.keepOfferAfterConsume && s.consumedOffers[offer.OfferID] != "" {
		return nil
	}
	return offer
}

func runChatCmd(m *model, cmd tea.Cmd) {
	for step := 0; cmd != nil && step < 12; step++ {
		msg := cmd()
		if msg == nil {
			return
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				runChatCmd(m, sub)
			}
			return
		}
		if _, isPoll := msg.(interactionPollMsg); isPoll {
			return
		}
		_, cmd = m.Update(msg)
	}
}

type stubActionHost struct {
	resolveFn func(ctx context.Context) (ActionOfferServiceBinding, error)
	createFn  func(ctx context.Context, offer uiprotocol.ChatActionOffer, commandID string) (ActionOfferGoalCreated, error)
	proposeFn func(ctx context.Context, offer uiprotocol.ChatActionOffer, commandID string) (ActionOfferProposalResult, error)
}

func (s *stubActionHost) Plan(context.Context, uiprotocol.ChatGoalOffer) (GoalPlan, error) {
	return GoalPlan{}, nil
}
func (s *stubActionHost) Start(context.Context, GoalPlan, string) (GoalStarted, error) {
	return GoalStarted{}, nil
}
func (s *stubActionHost) ResolveActionService(ctx context.Context) (ActionOfferServiceBinding, error) {
	return s.resolveFn(ctx)
}
func (s *stubActionHost) CreateActionGoal(ctx context.Context, offer uiprotocol.ChatActionOffer, commandID string) (ActionOfferGoalCreated, error) {
	return s.createFn(ctx, offer, commandID)
}
func (s *stubActionHost) ProposeAction(ctx context.Context, offer uiprotocol.ChatActionOffer, commandID string) (ActionOfferProposalResult, error) {
	return s.proposeFn(ctx, offer, commandID)
}

type fakeActionOfferMCPHost struct {
	*stubActionHost
	mu           sync.Mutex
	brief        ActionOfferMCPBrief
	refreshCalls []string
	refreshErr   error
}

func (f *fakeActionOfferMCPHost) CurrentActionMCPBrief() ActionOfferMCPBrief {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.brief
}

func (f *fakeActionOfferMCPHost) RefreshActionMCPContext(ctx context.Context, goalID string, goalRevision uint64) (ActionOfferMCPBrief, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCalls = append(f.refreshCalls, goalID)
	return f.brief, f.refreshErr
}
