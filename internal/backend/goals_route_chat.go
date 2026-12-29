package backend

import (
	"context"
	"slices"
	"strings"
	"time"

	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

func (s *Service) chatSendRouted(ctx context.Context, a uiprotocol.ChatSendArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	var zero uiprotocol.ChatOut
	if a.RecoveryRetry && a.GoalRouteRef == "" {
		return zero, goalRoutingAccessDenied()
	}
	if p := guardInstance(s.instanceID, a.ExpectedBackendInstanceID); p != nil {
		return zero, p
	}
	if p := s.guardGoalNotTrashed(strings.TrimSpace(a.GoalID)); p != nil {
		return zero, p
	}
	if s.chat != nil && a.ConversationRef != "" {
		if snap, err := s.chat.Get(a.ConversationRef); err == nil && snap.VisibleInScope(managerChatScope(ctx)) && snap.GoalID != a.GoalID {
			if p := s.guardGoalNotTrashed(snap.GoalID); p != nil {
				return zero, p
			}
		}
	}
	record, _ := s.goalRoutes.command(strings.TrimSpace(a.CommandID), nil)
	if a.GoalRouteRef == "" {
		if record != nil {
			return zero, goalRoutingAccessDenied()
		}
		recorded, p := s.goalRouteRecorded(strings.TrimSpace(a.CommandID))
		if p != nil {
			return zero, p
		}
		if recorded {
			return zero, goalRoutingAccessDenied()
		}
		if binding, ok := s.goalRoutes.chat(a.ConversationRef); ok {
			if a.DraftAnswer == nil || !binding.owner.sameChatOwner(goalRoutingOwner(ctx, a.RouteWindowID)) ||
				binding.goal != a.GoalID || binding.agent != a.AgentRef {
				return zero, goalRoutingAccessDenied()
			}
			return s.chatSendBudgeted(ctx, a, false, s.sendRoutedDraftAnswer)
		}
		if a.RouteWindowID != "" {
			return zero, taskInvalid("窗口标识需要有效的目标归属回执。")
		}
		return s.chatSendBudgeted(ctx, a, false, s.sendChatWithOptions)
	}
	if !s.cfg.ChatGoalAdviser || responseViewOf(ctx) == viewLegacy {
		return zero, problem(uiprotocol.CodeCapabilityUnavailable, "目标对话需要启用当前界面的只读顾问。", false)
	}
	if a.WorkOfferID != "" || a.DraftAnswer != nil || a.PlanInGoal || a.ProposeGoal ||
		a.PlanningAction != "" || a.RetestSelectionID != "" || a.ExpectedGoalRevision != 0 {
		return zero, taskInvalid("目标归属回执只用于发送原始消息。")
	}
	if record == nil || record.owner != goalRoutingOwner(ctx, a.RouteWindowID) {
		return zero, goalRoutingAccessDenied()
	}
	if p := record.lock(ctx); p != nil {
		return zero, p
	}
	defer record.unlock()

	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	if !record.journaled || record.out.GoalRouteRef != a.GoalRouteRef || record.out.GoalID != a.GoalID ||
		record.agent != a.AgentRef || record.text != goalRouteText(a.Text) {
		return zero, goalRoutingAccessDenied()
	}
	if record.chatRefSet && a.ConversationRef != record.chatConversationRef {
		return zero, problem(uiprotocol.CodeConflict, "重试必须保持首次消息和会话绑定。", false)
	}
	binding := goalRouteChatBinding{owner: record.owner, goal: a.GoalID, agent: a.AgentRef}
	if a.ConversationRef != "" {
		if current, ok := s.goalRoutes.chat(a.ConversationRef); !ok || current.goal != binding.goal ||
			current.agent != binding.agent || !current.owner.sameChatOwner(binding.owner) {
			return zero, goalRoutingAccessDenied()
		}
	}

	digest := chatBudgetRequestDigest(a)
	if record.chatInput != nil && *record.chatInput != digest {
		return zero, problem(uiprotocol.CodeConflict, "重试必须保持首次消息和会话绑定。", false)
	}
	if record.accepted != nil {
		if a.BudgetApproval != "" && a.BudgetApproval != record.approved {
			return zero, budgetApprovalProblem()
		}
		if p := s.retryRoutedSupplement(record); p != nil {
			return zero, p
		}
		return *record.accepted, nil
	}
	if a.RecoveryRetry {
		// 锁内再次确认恢复重试没有越过任何潜在发送/费用或已受理状态。
		if record.chatAttempted || record.chatEntered || record.chatInput != nil || time.Now().After(record.deadline) {
			return zero, problem(uiprotocol.CodeConflict, "原发送已进入受理或费用流程，不能作为恢复重试再次派发。", false)
		}
	}
	if time.Now().After(record.deadline) {
		return zero, errBoardRevisionMismatch()
	}
	goal, p := s.checkRoutedChatTarget(ctx, a, record)
	if p != nil {
		return zero, p
	}
	record.chatAttempted = true
	record.chatRefSet = true
	record.chatConversationRef = a.ConversationRef

	var supplementProblem *uiprotocol.Problem
	out, p := s.chatSendBudgeted(ctx, a, false, func(ctx context.Context, args uiprotocol.ChatSendArgs, opts conversation.SendOptions, replay bool) (uiprotocol.ChatOut, *uiprotocol.Problem) {
		if replay {
			return zero, goalRoutingAccessDenied()
		}
		// 原聊天进入可能发往上游的确定点；此后即使丢失回执也只能只读 unknown，不得推断未发送。
		record.chatEntered = true
		record.chatRefSet = true
		record.chatConversationRef = args.ConversationRef
		turn, p := s.sendAndRememberRoutedDraft(ctx, args, goal, record, func() (uiprotocol.ChatOut, *uiprotocol.Problem) {
			return s.sendRoutedChatTurn(ctx, args, opts, goal, func(ctx context.Context) bool {
				_, p := s.checkRoutedChatTarget(ctx, args, record)
				return p == nil
			})
		})
		if p != nil && turn.ConversationRef != "" {
			// The turn was admitted. Remember that outcome before returning the
			// storage problem so a same-command retry only saves the supplement.
			supplementProblem = p
			return turn, nil
		}
		return turn, p
	})
	if p != nil {
		return zero, p
	}
	record.chatInput = &digest
	if out.Budget == nil {
		out.GoalRouteRef = a.GoalRouteRef
		s.goalRoutes.bindChat(out.ConversationRef, binding)
		record.accepted, record.approved = &out, a.BudgetApproval
	}
	if supplementProblem != nil {
		return zero, supplementProblem
	}
	return out, nil
}

func (s *Service) checkRoutedChatTarget(ctx context.Context, a uiprotocol.ChatSendArgs, record *goalRouteRecord) (goalbook.Goal, *uiprotocol.Problem) {
	var zero goalbook.Goal
	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	g, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), record.out.WorkspaceID, a.GoalID, s.cfg.BoardOptions...)
	if err != nil {
		return zero, boardProblem(err)
	}
	if g.Revision != record.out.GoalRevision || !goalRouteEligible(g) {
		return zero, errBoardRevisionMismatch()
	}
	scope, err := s.chatGoalOfferScope(ctx, g, a.AgentRef)
	if err != nil {
		return zero, goalTurnStorageProblem()
	}
	if scope != record.scope {
		return zero, goalRoutingAccessDenied()
	}
	return g, nil
}

func (s *Service) sendRoutedChatTurn(ctx context.Context, a uiprotocol.ChatSendArgs, opts conversation.SendOptions, goal goalbook.Goal, active func(context.Context) bool) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	if goal.Status == goalbook.GoalActive {
		opts.ActionContext, _ = s.buildAdviserActionContext(ctx, goal.ID)
	}
	consultation, p := s.prepareChatGoalConsultation(ctx, goal, a.AgentRef, "", false)
	if p != nil {
		return uiprotocol.ChatOut{}, p
	}
	items := s.goalConsultationItems(ctx, goal)
	webAdmission, _ := ctx.Value(chatWebAdmissionKey{}).(func() bool)
	consultation.Admit = func(ctx context.Context) bool {
		return (webAdmission == nil || webAdmission()) && active(ctx) && slices.Equal(items, s.goalConsultationItems(ctx, goal))
	}
	opts.GoalContext = consultation
	opts.RouteScope = a.RouteWindowID
	if !consultation.Admit(ctx) {
		return uiprotocol.ChatOut{}, goalRoutingAccessDenied()
	}
	return s.sendChatWithOptions(ctx, a, opts, true)
}

func (s *Service) sendRoutedDraftAnswer(ctx context.Context, a uiprotocol.ChatSendArgs, opts conversation.SendOptions, replay bool) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	snap, err := s.chat.Get(a.ConversationRef)
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return uiprotocol.ChatOut{}, p
	}
	opts.RouteScope = a.RouteWindowID
	if !replay && (snap.GoalContext == nil || !snap.GoalContext.Admit(ctx)) {
		return uiprotocol.ChatOut{}, errBoardRevisionMismatch()
	}
	opts.GoalContext = snap.GoalContext
	return s.sendChatWithOptions(ctx, a, opts, true)
}

func (o goalRouteOwner) sameChatOwner(other goalRouteOwner) bool {
	return o.channel == other.channel && o.session == other.session && o.generation == other.generation && o.window == other.window
}

func (s *Service) guardRoutedChatRead(ctx context.Context, ref, goal string) *uiprotocol.Problem {
	if binding, ok := s.goalRoutes.chat(ref); ok {
		owner := goalRoutingOwner(ctx, binding.owner.window)
		if !binding.owner.sameChatOwner(owner) || (goal != "" && goal != binding.goal) {
			return goalRoutingAccessDenied()
		}
	}
	return nil
}

func (r *goalRouteRuntime) chat(ref string) (goalRouteChatBinding, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	binding, ok := r.chats[ref]
	return binding, ok
}

func (r *goalRouteRuntime) bindChat(ref string, binding goalRouteChatBinding) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.chats == nil {
		r.chats = make(map[string]goalRouteChatBinding)
	}
	r.chats[ref] = binding
}
