package backend

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
	"sync"
	"time"

	"teda/internal/budget"
	"teda/internal/conversation"
	"teda/internal/uiprotocol"
)

const (
	budgetApprovalTTL  = 5 * time.Minute
	maxBudgetApprovals = 256
)

type budgetRuntime struct {
	store   *budget.Store
	mu      sync.Mutex
	pending map[string]*budgetApproval
	now     func() time.Time
}

type budgetCommandKey struct {
	goalTurn  bool
	convRef   string
	agentRef  string
	commandID string
}

type budgetApproval struct {
	key      budgetCommandKey
	digest   [32]byte
	convRef  string
	settings budget.Settings
	expires  time.Time
}

func newBudgetRuntime(store *budget.Store) *budgetRuntime {
	return &budgetRuntime{store: store, pending: map[string]*budgetApproval{}, now: time.Now}
}

func (s *Service) budgetGet(ctx context.Context, _ uiprotocol.BudgetGetArgs) (uiprotocol.BudgetOut, *uiprotocol.Problem) {
	s.budget.mu.Lock()
	defer s.budget.mu.Unlock()
	settings, err := s.budget.store.Get(ctx)
	if err != nil {
		return uiprotocol.BudgetOut{}, budgetProblem(ctx, err)
	}
	return uiprotocol.BudgetOut{Settings: budgetSettingsToProtocol(settings)}, nil
}

func (s *Service) budgetSet(ctx context.Context, args uiprotocol.BudgetSetArgs) (uiprotocol.BudgetOut, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.BudgetOut{}, prob
	}
	s.budget.mu.Lock()
	defer s.budget.mu.Unlock()
	settings, err := s.budget.store.Update(ctx, budgetSettingsFromProtocol(args.Settings))
	if err != nil {
		return uiprotocol.BudgetOut{}, budgetProblem(ctx, err)
	}
	return uiprotocol.BudgetOut{Settings: budgetSettingsToProtocol(settings)}, nil
}

func budgetSettingsToProtocol(settings budget.Settings) uiprotocol.BudgetSettings {
	return uiprotocol.BudgetSettings{
		Enabled: settings.Enabled, AutoSmall: settings.AutoSmall, Model: settings.Model, Currency: settings.Currency,
		InputRate: settings.InputRate, OutputRate: settings.OutputRate, Limit: settings.Limit,
		OutputTokens: settings.OutputTokens, Revision: settings.Revision,
	}
}

func budgetSettingsFromProtocol(settings uiprotocol.BudgetSettings) budget.Settings {
	return budget.Settings{
		Enabled: settings.Enabled, AutoSmall: settings.AutoSmall, Model: settings.Model, Currency: settings.Currency,
		InputRate: settings.InputRate, OutputRate: settings.OutputRate, Limit: settings.Limit,
		OutputTokens: settings.OutputTokens, Revision: settings.Revision,
	}
}

func budgetProblem(ctx context.Context, err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, budget.ErrInvalidSettings):
		return problem(uiprotocol.CodeInvalidArgument, "预算设置包含非法币种、数值或字符。", false)
	case errors.Is(err, budget.ErrRevisionMismatch):
		return problem(uiprotocol.CodeRevisionMismatch, "预算设置已变化，请刷新后重试。", false)
	case errors.Is(err, budget.ErrOverflow):
		return problem(uiprotocol.CodeBudgetExceeded, "预算设置或估算金额超出支持范围。", false)
	default:
		return mapError(ctx, err, "预算设置暂时不可用。")
	}
}

func (s *Service) chatSend(ctx context.Context, args uiprotocol.ChatSendArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	legacy := responseViewOf(ctx) == viewLegacy
	// 旧视图的入参合同没有 budget_approval 与 work_offer_id：手写这些字段按入参不符拒绝，不能借此绕过预算或携带工作授权。
	if legacy && (args.BudgetApproval != "" || args.WorkOfferID != "") {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeInvalidArgument, "func_args 与该函数的入参合同不符。", false)
	}
	commandID := strings.TrimSpace(args.CommandID)
	if commandID == "" || len(commandID) > conversation.CommandIDMaxLen || strings.TrimSpace(args.Text) == "" || len(args.Text) > conversation.TextMaxBytes {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrLimit)
	}

	key := budgetCommandKey{convRef: args.ConversationRef, agentRef: args.AgentRef, commandID: commandID}
	digest := budgetRequestDigest(args)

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
			return s.readApprovedChat(ctx, approval.convRef, args.AgentRef)
		}
		if out, prob, handled := s.replayConsumedLocked(ctx, key, digest, args.AgentRef); handled {
			return out, prob
		}
		settings, err := s.budget.store.Get(ctx)
		if err != nil {
			return uiprotocol.ChatOut{}, budgetProblem(ctx, err)
		}
		if settings != approval.settings {
			return uiprotocol.ChatOut{}, problem(uiprotocol.CodeRevisionMismatch, "预算设置已变化，请重新获取报价。", false)
		}
		if _, prob := s.chatRequestProblem(args, commandID); prob != nil {
			return uiprotocol.ChatOut{}, prob
		}
		out, prob := s.sendChat(ctx, args)
		if prob != nil {
			return uiprotocol.ChatOut{}, prob
		}
		approval.convRef = out.ConversationRef
		s.budget.dropUnconsumedForCommandLocked(key, args.BudgetApproval)
		return out, nil
	}

	if out, prob, handled := s.replayConsumedLocked(ctx, key, digest, args.AgentRef); handled {
		return out, prob
	}

	replay, prob := s.chatRequestProblem(args, commandID)
	if prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	if replay {
		return s.sendChat(ctx, args)
	}

	settings, err := s.budget.store.Get(ctx)
	if err != nil {
		return uiprotocol.ChatOut{}, budgetProblem(ctx, err)
	}
	if !settings.Enabled {
		return s.sendChatDirect(ctx, args, key)
	}
	quote, err := budget.Estimate(settings, args.Text)
	if err != nil {
		return uiprotocol.ChatOut{}, budgetProblem(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return uiprotocol.ChatOut{}, mapError(ctx, err, "请求已取消。")
	}
	if quote.AutoSmall {
		return s.sendChatDirect(ctx, args, key)
	}
	// 旧视图无法展示预算报价：需要确认时在创建批准前拒绝，不发出模型请求。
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

func (s *Service) sendChat(ctx context.Context, args uiprotocol.ChatSendArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	snap, err := s.chat.SendWithOptions(args.AgentRef, args.ConversationRef, args.CommandID, args.Text, conversation.SendOptions{
		OfferID: args.WorkOfferID,
	})
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	return chatOutForView(ctx, snap), nil
}

func (s *Service) sendChatDirect(ctx context.Context, args uiprotocol.ChatSendArgs, key budgetCommandKey) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	out, prob := s.sendChat(ctx, args)
	if prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	s.budget.dropUnconsumedForCommandLocked(key, "")
	return out, nil
}

func (s *Service) replayConsumedLocked(ctx context.Context, key budgetCommandKey, digest [32]byte, agentRef string) (uiprotocol.ChatOut, *uiprotocol.Problem, bool) {
	for _, approval := range s.budget.pending {
		if approval.convRef != "" && approval.key == key {
			if approval.digest != digest {
				return uiprotocol.ChatOut{}, chatProblem(conversation.ErrConflict), true
			}
			out, prob := s.readApprovedChat(ctx, approval.convRef, agentRef)
			return out, prob, true
		}
	}
	return uiprotocol.ChatOut{}, nil, false
}

func (s *Service) readApprovedChat(ctx context.Context, convRef, agentRef string) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	snap, err := s.chat.Get(convRef)
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	if snap.Stage == conversation.StageClosed {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrClosed)
	}
	if snap.AgentRef != agentRef {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrConflict)
	}
	return chatOutForView(ctx, snap), nil
}

func (s *Service) chatRequestProblem(args uiprotocol.ChatSendArgs, commandID string) (bool, *uiprotocol.Problem) {
	if args.WorkOfferID != "" {
		return false, chatProblem(conversation.ErrOffer)
	}
	if args.ConversationRef == "" {
		for _, agent := range conversation.Agents() {
			if agent.Ref == args.AgentRef {
				return false, nil
			}
		}
		if s.chat != nil {
			for _, st := range s.chat.Statuses() {
				if st.Ref == args.AgentRef && st.Available {
					return false, nil
				}
			}
		}
		return false, chatProblem(conversation.ErrAgent)
	}
	snap, err := s.chat.Get(args.ConversationRef)
	if err != nil {
		return false, chatProblem(err)
	}
	if snap.AgentRef != args.AgentRef {
		return false, chatProblem(conversation.ErrConflict)
	}
	if snap.LastCommandID == commandID {
		return true, nil
	}
	if snap.Stage == conversation.StageClosed {
		return false, chatProblem(conversation.ErrClosed)
	}
	if snap.Stage == conversation.StageStarting || snap.Stage == conversation.StageResponding {
		return false, chatProblem(conversation.ErrBusy)
	}
	return false, nil
}

func budgetRequestDigest(args uiprotocol.ChatSendArgs) [32]byte {
	h := sha256.New()
	var n [8]byte
	for _, part := range []string{
		args.APIVersion,
		args.ConversationRef,
		args.AgentRef,
		args.CommandID,
		args.Text,
		args.ExpectedBackendInstanceID,
		args.WorkOfferID,
	} {
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(part))
	}
	if args.SupportsDataDisplay {
		_, _ = h.Write([]byte("supports_data_display_v1"))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func budgetApprovalProblem() *uiprotocol.Problem {
	return problem(uiprotocol.CodeConflict, "预算确认已失效或与本次请求不一致，请重新获取报价。", false)
}

func (r *budgetRuntime) pruneLocked(now time.Time) {
	for id, approval := range r.pending {
		if now.After(approval.expires) {
			delete(r.pending, id)
		}
	}
}

func (r *budgetRuntime) dropUnconsumedForCommandLocked(key budgetCommandKey, keepID string) {
	for id, approval := range r.pending {
		if id != keepID && approval.convRef == "" && approval.key == key {
			delete(r.pending, id)
		}
	}
}

func (r *budgetRuntime) getOrAddApprovalLocked(now time.Time, key budgetCommandKey, digest [32]byte, settings budget.Settings) (string, bool) {
	for id, approval := range r.pending {
		if approval.convRef == "" && approval.key == key && approval.digest == digest && approval.settings == settings {
			return id, true
		}
	}
	if len(r.pending) >= maxBudgetApprovals {
		var oldestID string
		var oldest time.Time
		for id, approval := range r.pending {
			if approval.convRef != "" && (oldestID == "" || approval.expires.Before(oldest)) {
				oldestID, oldest = id, approval.expires
			}
		}
		if oldestID == "" {
			return "", false
		}
		delete(r.pending, oldestID)
	}
	id := randomHex(16)
	r.pending[id] = &budgetApproval{
		key:      key,
		digest:   digest,
		settings: settings,
		expires:  now.Add(budgetApprovalTTL),
	}
	return id, true
}
