package backend

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"teda/internal/conversation"
	"teda/internal/filelock"
	"teda/internal/goalbook"
	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

const (
	goalContextMaxBytes = 24 << 10
	goalContextRecent   = 3
	goalContextMaxTurns = 8
)

var goalTurnCommandPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

func validGoalTurnCommandID(id string) bool {
	return goalTurnCommandPattern.MatchString(id) && redactChatHistoryText(id) == id
}

type goalConversationBinding struct {
	goal  goalbook.Goal
	scope string
}

func (s *Service) bindGoalConversation(ctx context.Context, instance, workspaceID, goalID, agentRef string) (goalConversationBinding, *uiprotocol.Problem) {
	var binding goalConversationBinding
	if prob := guardInstance(s.instanceID, instance); prob != nil {
		return binding, prob
	}
	if prob := validateChatGoalIDArg(goalID); prob != nil {
		return binding, prob
	}
	if goalID == "" || goalID != strings.TrimSpace(goalID) {
		return binding, problem(uiprotocol.CodeInvalidArgument, "请选择当前工程中的目标。", false)
	}
	if prob := s.guardInteractionWritable(); prob != nil {
		return binding, prob
	}
	if prob := verifyGoalConversationWorkspace(ctx, s.boardWorkspaceID(), workspaceID); prob != nil {
		return binding, prob
	}
	adviser, ok := s.goalConversationAdviser(agentRef)
	if !ok {
		return binding, problem(uiprotocol.CodeCapabilityUnavailable, "该顾问没有可用的 BoxLite 登记。", false)
	}

	st, prob := s.openBoardStore()
	if prob != nil {
		return binding, prob
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		return binding, boardProblem(err)
	}
	grants, err := s.readLiveActiveGrants(ctx, g.ID, g.Revision)
	if err != nil {
		return binding, goalTurnStorageProblem()
	}
	grantHashes := make([]string, 0, len(grants))
	for _, grant := range grants {
		data, err := json.Marshal(grant)
		if err != nil {
			return binding, goalTurnStorageProblem()
		}
		grantHashes = append(grantHashes, shortHash("", string(data), 32))
	}
	slices.Sort(grantHashes)
	scope := []string{s.interactionSubject(), cleanRealPath(s.cfg.Workspace), s.workspaceIdentity().ConfigRevision,
		agentRef, adviser.Agent, adviser.Model, adviser.ScopeRevision}
	scope = append(scope, grantHashes...)
	data, _ := json.Marshal(scope)
	return goalConversationBinding{goal: g, scope: shortHash("", string(data), 32)}, nil
}

func (s *Service) goalConversationAdviser(ref string) (conversation.BoxLiteAdviser, bool) {
	if !s.cfg.ChatGoalAdviser || (ref != uiprotocol.ChatAgentRefMcode && ref != uiprotocol.ChatAgentRefCodexACP) {
		return conversation.BoxLiteAdviser{}, false
	}
	sandbox := s.ChatSandbox()
	adviser := sandbox.BoxLiteAgents[ref]
	if sandbox.EffectiveMode() == conversation.AdviserSandboxModeOff || adviser.Agent == "" ||
		adviser.Model == "" || adviser.Run == nil || adviser.Forward == nil {
		return conversation.BoxLiteAdviser{}, false
	}
	cfg := s.chat.L3Config()
	if cfg.Mode == l3model.ModeFixedAdviser && cfg.Adviser.AgentRef == ref && strings.TrimSpace(cfg.Adviser.Model) != adviser.Model {
		return conversation.BoxLiteAdviser{}, false
	}
	return adviser, true
}

func (s *Service) goalConversationCapability() *uiprotocol.GoalConversationCapabilities {
	if s.isClosed() || s.guardInteractionWritable() != nil {
		return nil
	}
	var refs []string
	for _, ref := range []string{uiprotocol.ChatAgentRefMcode, uiprotocol.ChatAgentRefCodexACP} {
		if _, ok := s.goalConversationAdviser(ref); ok {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	return &uiprotocol.GoalConversationCapabilities{AgentRefs: refs}
}

func (s *Service) goalConversationSend(ctx context.Context, args uiprotocol.GoalConversationSendArgs) (uiprotocol.GoalConversationOut, *uiprotocol.Problem) {
	out := uiprotocol.GoalConversationOut{GoalID: args.GoalID, WorkspaceID: s.boardWorkspaceID(), AgentRef: args.AgentRef, Turns: []uiprotocol.GoalConversationTurn{}}
	binding, prob := s.bindGoalConversation(ctx, args.ExpectedBackendInstanceID, args.ExpectedWorkspaceID, args.GoalID, args.AgentRef)
	if prob != nil {
		return out, prob
	}
	if !validGoalTurnCommandID(args.CommandID) || strings.TrimSpace(args.Text) == "" ||
		len(args.Text) > conversation.TextMaxBytes || args.GoalRevision == 0 {
		return out, problem(uiprotocol.CodeInvalidArgument, "请输入有效的轮次编号、目标修订和消息。", false)
	}
	if ids := args.ContextCommandIDs; ids != nil {
		if len(*ids) > goalContextMaxTurns {
			return out, problem(uiprotocol.CodeInvalidArgument, "本轮选择的历史回执过多。", false)
		}
		seen := make(map[string]bool, len(*ids))
		for _, id := range *ids {
			if !validGoalTurnCommandID(id) || seen[id] {
				return out, problem(uiprotocol.CodeInvalidArgument, "历史回执编号无效或重复。", false)
			}
			seen[id] = true
		}
	}

	base, _ := json.Marshal([]any{args.GoalID, args.GoalRevision, args.AgentRef, args.CommandID, args.Text, args.ContextCommandIDs})
	legacyDigest := shortHash("", string(base), 32)
	payload, _ := json.Marshal([]any{legacyDigest, args.TopicID, args.TopicTitle, args.TargetAgentRef, args.PinContextRefs, args.ExcludeContextRefs})
	digest := shortHash("", string(payload), 32)
	replay := func(turns []goalTurnRecord) *uiprotocol.Problem {
		i := findGoalTurn(turns, args.CommandID)
		if i < 0 {
			return nil
		}
		r := turns[i]
		if r.Scope != binding.scope {
			return goalTurnScopeProblem()
		}
		if r.Digest == legacyDigest && !r.matchesLegacyContext(args) {
			return problem(uiprotocol.CodeConflict, "无法核实旧轮次的议题、顾问或来源选择，请按原轮次编号查询回执。", false)
		}
		if r.Digest != digest && r.Digest != legacyDigest {
			return problem(uiprotocol.CodeConflict, "轮次编号已用于不同的输入。", false)
		}
		out.Turns = append(out.Turns, s.projectGoalTurn(ctx, binding.goal, r))
		return nil
	}
	err := s.goalTurnLedger(args.GoalID, false, func(turns *[]goalTurnRecord) error {
		prob = replay(*turns)
		return nil
	}, nil)
	if err != nil {
		return out, goalTurnStorageProblem()
	}
	if prob != nil || len(out.Turns) != 0 {
		return out, prob
	}

	if prob = validateGoalTurnRevision(binding.goal, args.GoalRevision); prob != nil {
		return out, prob
	}
	chatArgs := uiprotocol.ChatSendArgs{
		ExpectedBackendInstanceID: args.ExpectedBackendInstanceID, GoalID: args.GoalID, AgentRef: args.AgentRef,
		CommandID: shortHash("", binding.scope+"\x00"+digest, 32), Text: sanitizeChatHistoryText(args.Text),
		BudgetApproval: args.BudgetApproval,
	}
	items := s.goalConsultationItems(ctx, binding.goal)
	admit := func(ctx context.Context) bool {
		if ctx.Err() != nil {
			return false
		}
		live, prob := s.bindGoalConversation(ctx, args.ExpectedBackendInstanceID, args.ExpectedWorkspaceID, args.GoalID, args.AgentRef)
		return prob == nil && live.scope == binding.scope && validateGoalTurnRevision(live.goal, args.GoalRevision) == nil &&
			slices.Equal(s.goalConsultationItems(ctx, live.goal), items)
	}
	chatOut, prob := s.chatSendBudgeted(ctx, chatArgs, true, func(ctx context.Context, _ uiprotocol.ChatSendArgs, opts conversation.SendOptions, replayed bool) (uiprotocol.ChatOut, *uiprotocol.Problem) {
		if !admit(ctx) {
			return uiprotocol.ChatOut{}, goalTurnScopeProblem()
		}
		lease, leaseErr := s.reserveLiveGoalTurn(args.GoalID)
		if errors.Is(leaseErr, filelock.ErrWouldBlock) {
			return uiprotocol.ChatOut{}, problem(uiprotocol.CodeBusy, "当前目标仍有一轮在等待回执。", true)
		}
		if leaseErr != nil {
			return uiprotocol.ChatOut{}, goalTurnStorageProblem()
		}
		transferred := false
		defer func() {
			if !transferred {
				_ = lease.Close()
			}
		}()
		var record goalTurnRecord
		var prompt string
		var rejected *uiprotocol.Problem
		err := s.goalTurnLedger(args.GoalID, true, func(turns *[]goalTurnRecord) error {
			rejected = replay(*turns)
			if rejected != nil || len(out.Turns) != 0 {
				return errGoalTurnNoWrite
			}
			if replayed {
				rejected = problem(uiprotocol.CodeConflict, "顾问已接收该命令，但目标账本没有对应回执。", false)
				return errGoalTurnNoWrite
			}
			for _, r := range *turns {
				if r.Status == goalTurnPending && r.Instance == s.instanceID {
					rejected = problem(uiprotocol.CodeBusy, "当前目标仍有一轮在等待回执。", true)
					return errGoalTurnNoWrite
				}
			}
			var sources []uiprotocol.GoalConversationSource
			var excluded []uiprotocol.GoalConversationExcludedSource
			prompt, sources, excluded, rejected = goalTurnContextWithOptions(binding, items, *turns, args.ContextCommandIDs, goalTurnContextOptions{
				TopicID:     args.TopicID,
				PinRefs:     args.PinContextRefs,
				ExcludeRefs: args.ExcludeContextRefs,
			})
			if rejected != nil {
				return errGoalTurnNoWrite
			}
			targetAgent := strings.TrimSpace(args.TargetAgentRef)
			var crossRef *uiprotocol.GoalConversationCrossTopicRef
			if targetAgent != "" && targetAgent != args.AgentRef {
				crossRef = &uiprotocol.GoalConversationCrossTopicRef{
					TargetTopicID:            strings.TrimSpace(args.TopicID),
					TargetTopicTitle:         strings.TrimSpace(args.TopicTitle),
					IsolatedFromCurrentTopic: true,
				}
			}
			record = goalTurnRecord{
				GoalConversationTurn: uiprotocol.GoalConversationTurn{
					Sequence: uint64(len(*turns)) + 1, CommandID: args.CommandID,
					GoalRevision: args.GoalRevision, Status: goalTurnPending, Input: chatArgs.Text, InputAt: time.Now().UTC().Format(time.RFC3339Nano),
					ContextSources: sources, ExcludedSources: excluded,
					TopicID: strings.TrimSpace(args.TopicID), TopicTitle: strings.TrimSpace(args.TopicTitle),
					SenderKind: "user", FromAgentRef: "user", ToAgentRef: targetAgent,
					CrossTopicRef: crossRef,
				},
				Scope: binding.scope, Digest: digest, Instance: s.instanceID,
			}
			*turns = append(*turns, record)
			return nil
		}, nil)
		if errors.Is(err, errGoalTurnNoWrite) {
			return uiprotocol.ChatOut{}, rejected
		}
		if err != nil {
			return uiprotocol.ChatOut{}, goalTurnStorageProblem()
		}
		offerBinding, _ := s.prepareChatGoalConsultation(ctx, binding.goal, args.AgentRef, "", false)
		finish := func(snap conversation.Snapshot) {
			completed := record
			if snap.GoalOffer != nil && offerBinding != nil && offerBinding.Admit(context.Background()) {
				completed.GoalOffer = chatGoalOfferOut(snap.GoalOffer, "", args.AgentRef)
				completed.GoalOffer.CommandID = record.CommandID
				completed.GoalOffer.SourceGoalID, completed.GoalOffer.SourceGoalRevision = offerBinding.GoalID, offerBinding.Revision
				completed.GoalOffer.Draft.Title, completed.GoalOffer.Draft.Objective = "", ""
				completed.OfferScope = offerBinding.Scope
			}
			s.finishGoalTurn(args.GoalID, completed, snap, lease.Close)
		}
		opts.GoalTurn = &conversation.GoalTurn{Context: prompt, Admit: admit, Finish: finish}
		transferred = true
		if _, err := s.chat.SendWithOptions(args.AgentRef, "", chatArgs.CommandID, chatArgs.Text, opts); err != nil {
			finish(conversation.Snapshot{Stage: conversation.StageFailed})
			return uiprotocol.ChatOut{}, chatProblem(err)
		}
		out.Turns = append(out.Turns, s.projectGoalTurn(ctx, binding.goal, record))
		return uiprotocol.ChatOut{}, nil
	})
	out.Budget = chatOut.Budget
	return out, prob
}

var errGoalTurnNoWrite = errors.New("goal turn ledger unchanged")

// 旧账本仅记录实际选入或排除的来源，无法还原用户提交的完整列表。
func (r goalTurnRecord) matchesLegacyContext(args uiprotocol.GoalConversationSendArgs) bool {
	if r.TopicID != strings.TrimSpace(args.TopicID) || r.TopicTitle != strings.TrimSpace(args.TopicTitle) ||
		r.ToAgentRef != strings.TrimSpace(args.TargetAgentRef) || len(args.PinContextRefs) != 0 || len(args.ExcludeContextRefs) != 0 {
		return false
	}
	return !slices.ContainsFunc(r.ContextSources, func(s uiprotocol.GoalConversationSource) bool {
		return s.Reason == "pinned_by_user"
	}) && !slices.ContainsFunc(r.ExcludedSources, func(s uiprotocol.GoalConversationExcludedSource) bool {
		return s.Reason == "excluded_by_user"
	})
}

func validateGoalTurnRevision(goal goalbook.Goal, revision uint64) *uiprotocol.Problem {
	if goal.SpecRevision != revision {
		return problem(uiprotocol.CodeRevisionMismatch, "目标已修改，请刷新后重新确认本轮输入。", false)
	}
	if goal.Status != goalbook.GoalActive || goal.PendingQuestion != nil {
		return problem(uiprotocol.CodeInvalidState, "请先处理目标状态或待答问题。", false)
	}
	return nil
}

func (s *Service) goalConversationGet(ctx context.Context, args uiprotocol.GoalConversationGetArgs) (uiprotocol.GoalConversationOut, *uiprotocol.Problem) {
	out := uiprotocol.GoalConversationOut{GoalID: args.GoalID, WorkspaceID: s.boardWorkspaceID(), AgentRef: args.AgentRef, Turns: []uiprotocol.GoalConversationTurn{}}
	binding, prob := s.bindGoalConversation(ctx, args.ExpectedBackendInstanceID, args.ExpectedWorkspaceID, args.GoalID, args.AgentRef)
	if prob != nil {
		return out, prob
	}
	if args.CommandID != "" && (!validGoalTurnCommandID(args.CommandID) || args.AfterSequence != 0 || args.Limit != 0) || args.Limit < 0 || args.Limit > 50 {
		return out, problem(uiprotocol.CodeInvalidArgument, "回查轮次或分页范围无效。", false)
	}
	limit := args.Limit
	if limit == 0 {
		limit = 20
	}
	err := s.goalTurnLedger(args.GoalID, false, func(turns *[]goalTurnRecord) error {
		if args.CommandID != "" {
			i := findGoalTurn(*turns, args.CommandID)
			switch {
			case i < 0:
				prob = problem(uiprotocol.CodeNotFound, "没有找到指定轮次。", false)
			case (*turns)[i].Scope != binding.scope:
				prob = goalTurnScopeProblem()
			default:
				out.Turns = append(out.Turns, s.projectGoalTurn(ctx, binding.goal, (*turns)[i]))
			}
			return nil
		}
		topicFilter := strings.TrimSpace(args.TopicID)
		for _, r := range *turns {
			if r.Scope == binding.scope && r.Sequence > args.AfterSequence {
				if topicFilter != "" && strings.TrimSpace(r.TopicID) != "" && strings.TrimSpace(r.TopicID) != topicFilter {
					continue
				}
				out.Turns = append(out.Turns, s.projectGoalTurn(ctx, binding.goal, r))
				if len(out.Turns) == limit {
					break
				}
			}
		}
		return nil
	}, nil)
	if err != nil {
		return out, goalTurnStorageProblem()
	}
	return out, prob
}

func (s *Service) projectGoalTurn(ctx context.Context, g goalbook.Goal, r goalTurnRecord) uiprotocol.GoalConversationTurn {
	out := r.GoalConversationTurn
	if !messageTimeEnabled(ctx) {
		out.InputAt, out.ReplyAt = "", ""
	}
	if r.Status == goalTurnPending && r.Instance != s.instanceID {
		out.Status = goalTurnUnconfirmed
	}
	out.GoalOffer = nil
	offer := r.GoalOffer
	if offer == nil || r.Status != goalTurnComplete || g.ID != offer.SourceGoalID || g.Revision != offer.SourceGoalRevision ||
		validateGoalTurnRevision(g, r.GoalRevision) != nil || r.OfferScope == "" {
		return out
	}
	scope, err := s.chatGoalOfferScope(ctx, g, offer.AgentRef)
	if err != nil || scope != r.OfferScope {
		return out
	}
	items := s.goalConsultationItems(ctx, g)
	for _, source := range r.ContextSources {
		if source.Kind == "confirmed_answer" && !slices.ContainsFunc(items, func(item goalContextItem) bool {
			return item.GoalConversationSource == source
		}) {
			return out
		}
	}
	copy := *offer
	bindProposedDraft(&copy, g)
	out.GoalOffer = &copy
	return out
}

func (s *Service) finishGoalTurn(goalID string, record goalTurnRecord, snap conversation.Snapshot, release func() error) {
	record.Status = goalTurnFailed
	if p := snap.Process; p != nil {
		record.Run = &uiprotocol.GoalConversationRun{
			RunID: p.Handle, GuestBootID: p.GuestBootID, ModelCalls: p.ModelCalls,
			BoundaryVerified: p.Boundary.OSSandboxVerified, StopConfirmed: p.StopConfirmed,
		}
	}
	switch {
	case snap.Stage == conversation.StageIdle:
		record.Status = goalTurnComplete
		var reply strings.Builder
		for _, entry := range snap.Entries {
			if entry.Kind == "assistant" {
				if reply.Len() == 0 {
					record.ReplyAt = entry.CreatedAt
				}
				reply.WriteString(entry.Text)
			}
		}
		record.Reply = sanitizeChatHistoryText(reply.String())
	case snap.Stage == conversation.StageClosed || snap.Process != nil && !snap.Process.StopConfirmed:
		record.Status = goalTurnUnconfirmed
	}
	err := s.goalTurnLedger(goalID, true, func(turns *[]goalTurnRecord) error {
		i := findGoalTurn(*turns, record.CommandID)
		if i < 0 || (*turns)[i].Status != goalTurnPending || (*turns)[i].Instance != record.Instance {
			return errGoalTurnNoWrite
		}
		(*turns)[i] = record
		return nil
	}, release)
	if err != nil && !errors.Is(err, errGoalTurnNoWrite) {
		s.logger.Warn("目标对话无法持久化终结回执")
	}
}

func goalTurnStorageProblem() *uiprotocol.Problem {
	return problem(uiprotocol.CodeDependencyUnavailable, "目标对话账本暂不可用。请按原轮次编号核对。", true)
}

func goalTurnScopeProblem() *uiprotocol.Problem {
	return problem(uiprotocol.CodeAccessDenied, "轮次与当前目标权限或顾问身份不匹配。", false)
}
