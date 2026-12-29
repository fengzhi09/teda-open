package backend

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"strings"

	"teda/internal/budget"
	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

func init() {
	// 接管 ui.chat.send 路由以支持草稿期结构化提问声明（supports_draft_question）与答复（draft_answer），
	// 同时保持原有预算确认、旧视图门禁与幂等重放语义完全一致。
	funcRoutes[uiprotocol.FuncChatSend] = typedRoute((*Service).chatSendWithDraftQuestion)
}

func (s *Service) chatSendWithDraftQuestion(ctx context.Context, args uiprotocol.ChatSendArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	return s.chatSendRouted(ctx, args)
}

type budgetedChatSend func(context.Context, uiprotocol.ChatSendArgs, conversation.SendOptions, bool) (uiprotocol.ChatOut, *uiprotocol.Problem)

func (s *Service) chatSendBudgeted(ctx context.Context, args uiprotocol.ChatSendArgs, goalTurn bool, dispatch budgetedChatSend) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	legacy := responseViewOf(ctx) == viewLegacy
	// 旧视图的入参合同没有 budget_approval、work_offer_id、supports_draft_question、supports_data_display、draft_answer 与 goal_id：
	// 手写这些字段按入参不符拒绝，不能借此绕过预算、携带工作授权、提交草稿答复或指定目标。
	if legacy && (args.BudgetApproval != "" || args.WorkOfferID != "" || args.SupportsDraftQuestion || args.SupportsDataDisplay || args.DraftAnswer != nil || args.GoalID != "" || args.PlanInGoal || args.ProposeGoal || args.PlanningAction != "" || args.RetestSelectionID != "" || args.ExpectedGoalRevision != 0 || args.RecoveryRetry) {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeInvalidArgument, "func_args 与该函数的入参合同不符。", false)
	}
	if prob := validateChatGoalIDArg(args.GoalID); prob != nil {
		return uiprotocol.ChatOut{}, prob
	}

	if args.PlanInGoal && (!s.cfg.ChatGoalAdviser ||
		args.ConversationRef != "" || args.GoalID == "" || args.ExpectedGoalRevision == 0 ||
		!args.SupportsDraftQuestion || args.DraftAnswer != nil || args.WorkOfferID != "") ||
		(!args.PlanInGoal && !args.ProposeGoal && args.ExpectedGoalRevision != 0) {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeInvalidArgument, "原目标规划要求当前目标修订，并使用已配置顾问的新受限咨询轮次。", false)
	}

	if args.ProposeGoal && (!s.cfg.ChatGoalAdviser || goalTurn ||
		args.GoalID == "" || args.GoalID != strings.TrimSpace(args.GoalID) || args.ExpectedGoalRevision == 0 ||
		args.PlanInGoal || args.WorkOfferID != "" || args.DraftAnswer != nil || args.SupportsDataDisplay) {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeInvalidArgument, "拟订方案需要明确的原目标和当前修订，并使用独立的顾问请求。", false)
	}

	if args.PlanningAction == "retest" || args.RetestSelectionID != "" {
		if p := trustedOptimizationWeb(ctx); p != nil {
			return uiprotocol.ChatOut{}, p
		}
		if args.PlanningAction != "retest" || !optimizationDigestPattern.MatchString(args.RetestSelectionID) {
			return uiprotocol.ChatOut{}, taskInvalid("复测拟案需要核对原改进选取回执。")
		}
	}
	if args.PlanningAction != "" {
		text, ok := composePlanningAction(args)
		if !ok {
			return uiprotocol.ChatOut{}, problem(uiprotocol.CodeInvalidArgument, "该规划操作需要原目标和有效的规划输入。", false)
		}
		args.Text = text
	}

	commandID := strings.TrimSpace(args.CommandID)
	if commandID == "" || len(commandID) > conversation.CommandIDMaxLen {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrLimit)
	}
	if args.DraftAnswer != nil {
		if prob := validateChatDraftAnswerEnvelope(args); prob != nil {
			return uiprotocol.ChatOut{}, prob
		}
	} else if strings.TrimSpace(args.Text) == "" || len(args.Text) > conversation.TextMaxBytes {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrLimit)
	}

	opts := chatSendOptions(args)
	opts.ManagerScope = managerChatScope(ctx)
	opts.RouteScope = args.RouteWindowID
	key := budgetCommandKey{goalTurn: goalTurn, convRef: args.ConversationRef, agentRef: args.AgentRef, commandID: commandID}
	digest := chatBudgetRequestDigest(args)

	s.budget.mu.Lock()
	defer s.budget.mu.Unlock()

	now := s.budget.now()
	s.budget.pruneLocked(now)

	if args.BudgetApproval != "" {
		approval, ok := s.budget.pending[args.BudgetApproval]
		if !ok || approval.key != key || approval.digest != digest {
			return uiprotocol.ChatOut{}, budgetApprovalProblem()
		}
		if err := ctx.Err(); err != nil {
			return uiprotocol.ChatOut{}, mapError(ctx, err, "请求已取消。")
		}
		if approval.convRef != "" {
			return s.readApprovedChatWithCaps(ctx, approval.convRef, args.AgentRef, args.SupportsDraftQuestion, args.GoalID)
		}
		if out, prob, handled := s.replayConsumedWithCapsLocked(ctx, key, digest, args.AgentRef, args.SupportsDraftQuestion, args.GoalID); handled {
			return out, prob
		}
		settings, err := s.budget.store.Get(ctx)
		if err != nil {
			return uiprotocol.ChatOut{}, budgetProblem(ctx, err)
		}
		if settings != approval.settings {
			return uiprotocol.ChatOut{}, problem(uiprotocol.CodeRevisionMismatch, "预算设置已变化，请重新获取报价。", false)
		}
		replay, _, err := s.chat.PreflightSend(args.AgentRef, args.ConversationRef, commandID, args.Text, opts)
		if err != nil {
			return uiprotocol.ChatOut{}, chatProblem(err)
		}
		out, prob := dispatch(ctx, args, opts, replay)
		if prob != nil {
			return uiprotocol.ChatOut{}, prob
		}
		if goalTurn {
			// The durable goal ledger owns replay once the turn is accepted.
			s.budget.dropUnconsumedForCommandLocked(key, "")
		} else {
			approval.convRef = out.ConversationRef
			s.budget.dropUnconsumedForCommandLocked(key, args.BudgetApproval)
		}
		return out, nil
	}

	if out, prob, handled := s.replayConsumedWithCapsLocked(ctx, key, digest, args.AgentRef, args.SupportsDraftQuestion, args.GoalID); handled {
		return out, prob
	}

	replay, budgetText, err := s.chat.PreflightSend(args.AgentRef, args.ConversationRef, commandID, args.Text, opts)
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	if replay {
		return dispatch(ctx, args, opts, true)
	}
	if args.ProposeGoal {
		g, prob := s.readChatConsultationGoal(args.GoalID, args.ExpectedGoalRevision)
		if prob != nil {
			return uiprotocol.ChatOut{}, prob
		}
		if args.RetestSelectionID != "" {
			if _, p := s.readGoalRetestBasis(ctx, g, args.RetestSelectionID); p != nil {
				return uiprotocol.ChatOut{}, p
			}
		}
	}
	// 明确取消草稿问题不触发模型调用，直接同步结算，不弹出费用预算确认。
	if budgetText == "" {
		return s.sendChatDirectWithOptions(ctx, args, opts, key, dispatch)
	}

	settings, err := s.budget.store.Get(ctx)
	if err != nil {
		return uiprotocol.ChatOut{}, budgetProblem(ctx, err)
	}
	if !settings.Enabled {
		return s.sendChatDirectWithOptions(ctx, args, opts, key, dispatch)
	}
	quote, err := budget.Estimate(settings, budgetText)
	if err != nil {
		return uiprotocol.ChatOut{}, budgetProblem(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return uiprotocol.ChatOut{}, mapError(ctx, err, "请求已取消。")
	}
	if quote.AutoSmall {
		return s.sendChatDirectWithOptions(ctx, args, opts, key, dispatch)
	}
	if legacy {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeVersionUnsupported, "本次发送需要预算确认，当前界面修订不支持。", false)
	}
	approvalID, ok := s.budget.getOrAddApprovalLocked(now, key, digest, settings)
	if !ok {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeBusy, "待确认预算过多，请稍后重试。", true)
	}
	reason := "仅估算输入可见文本与参考输出，不计工具或上下文；金额为参考值，非实际扣款。"
	if !quote.Known {
		reason = "参考模型或单价未填写，价格未知；本次必须确认，仅估算可见输入，非实际扣款。"
	}
	return uiprotocol.ChatOut{
		Base: uiprotocol.Base{APIVersion: args.APIVersion, RequestID: args.RequestID, InstanceID: s.instanceID},
		Budget: &uiprotocol.BudgetQuote{
			Model: settings.Model, Currency: settings.Currency, Reason: reason, ApprovalID: approvalID,
			InputTokens: quote.InputTokens, OutputTokens: quote.OutputTokens, Amount: quote.Amount, Limit: settings.Limit,
			Known: quote.Known, NeedsConfirmation: true,
		},
	}, nil
}

func validateChatDraftAnswerEnvelope(args uiprotocol.ChatSendArgs) *uiprotocol.Problem {
	ans := args.DraftAnswer
	if !args.SupportsDraftQuestion {
		return problem(uiprotocol.CodeInvalidArgument, "提交草稿问题答复必须声明 supports_draft_question=true。", false)
	}
	if args.Text != "" {
		return problem(uiprotocol.CodeInvalidArgument, "draft_answer 不能与 text 正文混用。", false)
	}
	if args.WorkOfferID != "" {
		return problem(uiprotocol.CodeInvalidArgument, "draft_answer 不能与 work_offer_id 混用。", false)
	}
	if strings.TrimSpace(args.ConversationRef) == "" {
		return problem(uiprotocol.CodeInvalidArgument, "draft_answer 必须绑定原会话 conversation_ref。", false)
	}
	if strings.TrimSpace(ans.QuestionID) == "" || ans.QuestionRevision == 0 {
		return problem(uiprotocol.CodeInvalidArgument, "draft_answer 必须提供有效的 question_id 与 question_revision。", false)
	}
	if ans.Cancel && (len(ans.OptionIDs) > 0 || ans.Text != "") {
		return problem(uiprotocol.CodeInvalidArgument, "取消草稿问题时不得同时携带 option_ids 或 text。", false)
	}
	return nil
}

func composePlanningAction(args uiprotocol.ChatSendArgs) (string, bool) {
	if !args.ProposeGoal {
		return "", false
	}
	switch args.PlanningAction {
	case "draft":
		return "请按原目标给出完整方案、交付范围与独立核验办法。请覆盖入口和计划改动的每项交付。", args.Text == ""
	case "repair":
		return "请保留原目标的关键事实，补齐结构化步骤、入口、各项交付及相应的独立核验。", args.Text == "" && args.ConversationRef != ""
	case "retest":
		context := strings.TrimSpace(args.Text)
		return "请根据宿主给出的原验收与文件范围，只提出如何修正。复述固定判据时保留其原文，不添加文件或改变业务要求。待对照的改进点：" + context, context != ""
	default:
		return "", false
	}
}

func chatSendOptions(args uiprotocol.ChatSendArgs) conversation.SendOptions {
	opts := conversation.SendOptions{
		OfferID:               args.WorkOfferID,
		SupportsDraftQuestion: args.SupportsDraftQuestion,
		SupportsDataDisplay:   args.SupportsDataDisplay,
		GoalID:                strings.TrimSpace(args.GoalID),
		PlanningRevision:      args.ExpectedGoalRevision,
		ProposeGoal:           args.ProposeGoal,
		PlanningAction:        args.PlanningAction,
		RetestSelectionID:     args.RetestSelectionID,
	}
	if args.DraftAnswer != nil {
		ans := conversation.DraftAnswer{
			QuestionID:       args.DraftAnswer.QuestionID,
			QuestionRevision: args.DraftAnswer.QuestionRevision,
			Text:             args.DraftAnswer.Text,
			Cancel:           args.DraftAnswer.Cancel,
		}
		if args.DraftAnswer.OptionIDs != nil {
			ans.OptionIDs = append([]string(nil), args.DraftAnswer.OptionIDs...)
		}
		opts.DraftAnswer = &ans
	}
	return opts
}

func (s *Service) sendChatWithOptions(ctx context.Context, args uiprotocol.ChatSendArgs, opts conversation.SendOptions, replay bool) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	if !replay {
		if prob := s.prepareChatTurn(ctx, args, &opts); prob != nil {
			return uiprotocol.ChatOut{}, prob
		}
	}
	profession, prob := s.professionTurn(ctx, args, opts)
	if prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	opts.Profession = profession
	if !replay {
		opts.MCP = s.mcpTurn(ctx, args, opts)
	}
	snap, err := s.chat.SendWithOptions(args.AgentRef, args.ConversationRef, args.CommandID, args.Text, opts)
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	s.persistChatHistorySnapshot(snap)
	return s.chatOutForViewWithOptions(ctx, snap, args.SupportsDraftQuestion, args.GoalID), nil
}

func (s *Service) prepareChatTurn(ctx context.Context, args uiprotocol.ChatSendArgs, opts *conversation.SendOptions) *uiprotocol.Problem {
	if args.PlanInGoal {
		var prob *uiprotocol.Problem
		opts.Planning, prob = s.prepareGoalPlanning(ctx, args)
		return prob
	}
	if !s.cfg.ChatGoalAdviser || responseViewOf(ctx) == viewLegacy || (opts.DraftAnswer != nil && opts.DraftAnswer.Cancel) {
		return nil
	}
	if opts.DraftAnswer != nil {
		snap, err := s.chat.Get(args.ConversationRef)
		if err != nil {
			return chatProblem(err)
		}
		if old := snap.GoalContext; old != nil {
			if opts.GoalID != old.GoalID || !old.Admit(ctx) {
				return chatProblem(conversation.ErrQuestionStale)
			}
			if snap.Proposing {
				opts.GoalContext = old
				return nil
			}
		}
	}
	var selected *goalbook.Goal
	if args.ProposeGoal {
		g, prob := s.readChatConsultationGoal(args.GoalID, args.ExpectedGoalRevision)
		if prob != nil {
			return prob
		}
		selected = &g
	} else {
		opts.ActionContext, selected = s.buildAdviserActionContext(ctx, opts.GoalID)
	}
	if selected == nil {
		return nil
	}
	var prob *uiprotocol.Problem
	opts.GoalContext, prob = s.prepareChatGoalConsultation(ctx, *selected, args.AgentRef, args.RetestSelectionID, args.ProposeGoal)
	return prob
}

func (s *Service) sendChatDirectWithOptions(ctx context.Context, args uiprotocol.ChatSendArgs, opts conversation.SendOptions, key budgetCommandKey, dispatch budgetedChatSend) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	out, prob := dispatch(ctx, args, opts, false)
	if prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	s.budget.dropUnconsumedForCommandLocked(key, "")
	return out, nil
}

func (s *Service) replayConsumedWithCapsLocked(ctx context.Context, key budgetCommandKey, digest [32]byte, agentRef string, supportsDraftQuestion bool, goalID string) (uiprotocol.ChatOut, *uiprotocol.Problem, bool) {
	for _, approval := range s.budget.pending {
		if approval.convRef != "" && approval.key == key {
			if approval.digest != digest {
				return uiprotocol.ChatOut{}, chatProblem(conversation.ErrConflict), true
			}
			out, prob := s.readApprovedChatWithCaps(ctx, approval.convRef, agentRef, supportsDraftQuestion, goalID)
			return out, prob, true
		}
	}
	return uiprotocol.ChatOut{}, nil, false
}

func (s *Service) readApprovedChatWithCaps(ctx context.Context, convRef, agentRef string, supportsDraftQuestion bool, goalID string) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	snap, err := s.chat.Get(convRef)
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	if snap.Stage == conversation.StageClosed {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrClosed)
	}
	if !snap.VisibleInScope(managerChatScope(ctx)) {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrNotFound)
	}
	if snap.AgentRef != agentRef {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrConflict)
	}
	return s.chatOutForViewWithOptions(ctx, snap, supportsDraftQuestion, goalID), nil
}

// chatBudgetRequestDigest 在没有草稿或目标扩展的请求中沿用 budgetRequestDigest；
// 一旦携带 supports_draft_question、draft_answer 或 goal_id，则按域分离并定界纳入全部扩展字段，
// 防止取得预算确认号后篡改草稿答复内容、目标绑定或能力标志。
func chatBudgetRequestDigest(args uiprotocol.ChatSendArgs) [32]byte {
	base := budgetRequestDigest(args)
	goalID := strings.TrimSpace(args.GoalID)
	if !args.SupportsDraftQuestion && args.DraftAnswer == nil && goalID == "" && args.GoalRouteRef == "" {
		return base
	}
	h := sha256.New()
	_, _ = h.Write(base[:])
	_, _ = h.Write([]byte("draft_question_v1"))
	if args.SupportsDraftQuestion {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	var n [8]byte
	writeStr := func(s string) {
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(s))
	}
	if args.DraftAnswer != nil {
		_, _ = h.Write([]byte{1})
		writeStr(args.DraftAnswer.QuestionID)
		binary.BigEndian.PutUint64(n[:], args.DraftAnswer.QuestionRevision)
		_, _ = h.Write(n[:])
		if args.DraftAnswer.Cancel {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
		binary.BigEndian.PutUint64(n[:], uint64(len(args.DraftAnswer.OptionIDs)))
		_, _ = h.Write(n[:])
		for _, id := range args.DraftAnswer.OptionIDs {
			writeStr(id)
		}
		writeStr(args.DraftAnswer.Text)
	} else {
		_, _ = h.Write([]byte{0})
	}
	if goalID != "" {
		_, _ = h.Write([]byte("goal_id_v1"))
		writeStr(goalID)
	}
	if args.RouteWindowID != "" {
		writeStr("goal_route")
		writeStr(args.GoalRouteRef)
		writeStr(args.RouteWindowID)
	}
	if args.PlanInGoal || args.ProposeGoal {
		if args.ProposeGoal {
			_, _ = h.Write([]byte("goal_proposal"))
		} else {
			_, _ = h.Write([]byte("goal_planning"))
		}
		binary.BigEndian.PutUint64(n[:], args.ExpectedGoalRevision)
		_, _ = h.Write(n[:])
	}
	if args.PlanningAction != "" {
		_, _ = h.Write([]byte("planning_action_v1"))
		writeStr(args.PlanningAction)
	}
	if args.RetestSelectionID != "" {
		_, _ = h.Write([]byte("retest_selection"))
		writeStr(args.RetestSelectionID)
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}
