package backend

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"unicode"

	"teda/internal/conversation"
	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

var (
	l3ConfigErrMu  sync.RWMutex
	l3ConfigErrMap = map[string]string{}
)

// SetL3ConfigError 记录当前后台实例经脱敏的 L3 配置错误，供 ui.capabilities.get 就地暴露给界面提示并阻止静默外发。
// 传空字符串清除错误。绝不记录 API 密钥或宿主敏感路径。
func (s *Service) SetL3ConfigError(msg string) {
	if s == nil || s.instanceID == "" {
		return
	}
	clean := sanitizeL3ErrorText(msg)
	l3ConfigErrMu.Lock()
	defer l3ConfigErrMu.Unlock()
	if clean == "" {
		delete(l3ConfigErrMap, s.instanceID)
		return
	}
	if len(l3ConfigErrMap) >= 256 {
		clear(l3ConfigErrMap)
	}
	l3ConfigErrMap[s.instanceID] = clean
}

func (s *Service) l3ConfigError() string {
	if s == nil || s.instanceID == "" {
		return ""
	}
	l3ConfigErrMu.RLock()
	defer l3ConfigErrMu.RUnlock()
	return l3ConfigErrMap[s.instanceID]
}

func sanitizeL3ErrorText(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.TrimSpace(raw))
	clean = strings.Join(strings.Fields(clean), " ")
	runes := []rune(clean)
	if len(runes) > 300 {
		return string(runes[:300]) + "…"
	}
	return clean
}

// chatGet、chatClose 实现只读与关闭函数；chatCancelTurn 只中断在途轮次；chatSend 在 budget.go 中先完成预算确认。
// Owner 由后台根上下文驱动模型调用，不绑定本次请求的 ctx。

func (s *Service) chatGet(ctx context.Context, args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	if responseViewOf(ctx) == viewLegacy && (args.SupportsDraftQuestion || args.GoalID != "" || args.Restore) || args.Restore && clientChannelOf(ctx) != "web" {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeInvalidArgument, "func_args 与该函数的入参合同不符。", false)
	}
	if prob := validateChatGoalIDArg(args.GoalID); prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	if p := s.guardRoutedChatRead(ctx, args.ConversationRef, args.GoalID); p != nil {
		return uiprotocol.ChatOut{}, p
	}
	snap, err := s.chat.Get(args.ConversationRef)
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	if !snap.VisibleInScope(managerChatScope(ctx)) || args.Restore && args.GoalID != snap.GoalID {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrNotFound)
	}
	if snap.Process != nil && !snap.Process.StopConfirmed {
		snap, err = s.chat.GetAndCheckReclamation(ctx, args.ConversationRef)
		if err != nil {
			return uiprotocol.ChatOut{}, chatProblem(err)
		}
		if !snap.VisibleInScope(managerChatScope(ctx)) || args.Restore && args.GoalID != snap.GoalID {
			return uiprotocol.ChatOut{}, chatProblem(conversation.ErrNotFound)
		}
	}
	s.persistChatHistorySnapshot(snap)
	return s.chatOutForViewWithOptions(ctx, snap, args.SupportsDraftQuestion, args.GoalID), nil
}

func (s *Service) chatClose(ctx context.Context, args uiprotocol.ChatCloseArgs) (uiprotocol.ChatCloseOut, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.ChatCloseOut{}, prob
	}
	snap, snapErr := s.chat.Get(args.ConversationRef)
	if snapErr == nil && !snap.VisibleInScope(managerChatScope(ctx)) {
		return uiprotocol.ChatCloseOut{}, chatProblem(conversation.ErrNotFound)
	}
	closeErr := s.chat.CloseConversation(args.ConversationRef)
	// CloseConversation 先建立 closed 终态；即使进程回收超时，也尽力保存完整转录。
	s.closeChatHistorySnapshot(snap, snapErr == nil)
	if closeErr != nil {
		return uiprotocol.ChatCloseOut{}, chatProblem(closeErr)
	}
	return uiprotocol.ChatCloseOut{ConversationRef: args.ConversationRef, Status: "closed"}, nil
}

// chatCancelTurn 只中断当前在途轮次：先核对后台实例，再把 ref 与 command_id 交给对话核心；不关闭对话。
// 取消被接受时立即返回快照，stage 保持 starting/responding，直到该轮结算为 cancelled 或 failed。
func (s *Service) chatCancelTurn(ctx context.Context, args uiprotocol.ChatCancelArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	if responseViewOf(ctx) == viewLegacy && (args.SupportsDraftQuestion || args.GoalID != "") {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeInvalidArgument, "func_args 与该函数的入参合同不符。", false)
	}
	if prob := validateChatGoalIDArg(args.GoalID); prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	if p := s.guardRoutedChatRead(ctx, args.ConversationRef, args.GoalID); p != nil {
		return uiprotocol.ChatOut{}, p
	}
	if strings.TrimSpace(args.ConversationRef) == "" || strings.TrimSpace(args.CommandID) == "" {
		return uiprotocol.ChatOut{}, problem(uiprotocol.CodeInvalidArgument, "conversation_ref 与 command_id 不能为空。", false)
	}
	view, err := s.chat.Get(args.ConversationRef)
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	if !view.VisibleInScope(managerChatScope(ctx)) {
		return uiprotocol.ChatOut{}, chatProblem(conversation.ErrNotFound)
	}
	snap, err := s.chat.Cancel(args.ConversationRef, args.CommandID)
	if err != nil {
		return uiprotocol.ChatOut{}, chatProblem(err)
	}
	return s.chatOutForViewWithOptions(ctx, snap, args.SupportsDraftQuestion, args.GoalID), nil
}

var chatProblemTable = []errorProblemRow{
	{conversation.ErrStopUnconfirmed, uiprotocol.CodeConflict, "上一轮顾问来宾或基础 Agent 进程停止未确认。请重新核对回收状态后再继续。", true},
	{conversation.ErrNotFound, uiprotocol.CodeNotFound, "未找到该对话。", false},
	{conversation.ErrBusy, uiprotocol.CodeBusy, "对话正在回复，请等待本轮结束。", true},
	{conversation.ErrConflict, uiprotocol.CodeConflict, "同一 command_id 已用于不同内容，请换新的 command_id。", false},
	{conversation.ErrOffer, uiprotocol.CodeConflict, "请在任务确认界面核对详情后确认执行。", false},
	{conversation.ErrClosed, uiprotocol.CodeInvalidState, "对话或后台已关闭。", false},
	{conversation.ErrStale, uiprotocol.CodeConflict, "该轮已结束或已被新的轮次替代，未发送取消。", false},
	{conversation.ErrAgent, uiprotocol.CodeCapabilityUnavailable, "基础 Agent 不可用，请先用其原生 CLI 完成安装与配置。", false},
	{conversation.ErrLimit, uiprotocol.CodeBudgetExceeded, "对话数量或文本长度超过上限。", false},
	{conversation.ErrQuestionInvalid, uiprotocol.CodeInvalidArgument, "草稿问题答复无效。请核对字段，并将答复与聊天消息或执行确认分开提交。", false},
	{conversation.ErrQuestionNotFound, uiprotocol.CodeNotFound, "未找到对应的草稿待答问题。", false},
	{conversation.ErrQuestionStale, uiprotocol.CodeRevisionMismatch, "草稿问题修订已变化或已失效，请刷新后重试。", false},
	{conversation.ErrQuestionPending, uiprotocol.CodeConflict, "当前存在待答草稿问题，请先答复或取消，普通消息不会代答问题。", false},
	{conversation.ErrQuestionAnswered, uiprotocol.CodeInvalidState, "该草稿问题已回答，不能重复提交。", false},
	{conversation.ErrQuestionCanceled, uiprotocol.CodeInvalidState, "该草稿问题已取消，不能再提交。", false},
}

// chatProblem 把对话核心的固定错误映射为稳定错误码；不输出任何底层错误文本。
func chatProblem(err error) *uiprotocol.Problem {
	return matchErrorProblem(err, chatProblemTable, uiprotocol.CodeDependencyUnavailable, "对话服务暂时不可用。", true)
}

// chatOut 把核心快照复制为协议 DTO；协议包不导出对话核心类型。
// Detail 只在当前视图由 chatOutForViewWithCaps 投影；旧视图按状态摘要兼容。
func chatOut(snap conversation.Snapshot) uiprotocol.ChatOut {
	out := uiprotocol.ChatOut{ConversationRef: snap.ConversationRef, AgentRef: snap.AgentRef, Stage: snap.Stage,
		LastCommandID: snap.LastCommandID, Error: snap.Error,
		Entries: make([]uiprotocol.ChatEntry, 0, len(snap.Entries))}
	for _, item := range snap.Entries {
		out.Entries = append(out.Entries, uiprotocol.ChatEntry{Seq: item.Seq, Kind: item.Kind, Text: item.Text})
	}
	return out
}

// chatEntryDetailOut 把对话核心的独立详情投影为协议 DTO；只复制公开事实，不含凭据或宿主路径。
func chatEntryDetailOut(src *conversation.EntryDetail) *uiprotocol.ChatEntryDetail {
	if src == nil {
		return nil
	}
	out := &uiprotocol.ChatEntryDetail{
		Kind:           src.Kind,
		Level:          src.Level,
		Title:          src.Title,
		Summary:        src.Summary,
		Body:           src.Body,
		RequestedModel: src.RequestedModel,
		ServedModel:    src.ServedModel,
	}
	if src.Boundary != nil {
		out.Boundary = &uiprotocol.ChatBoundaryStatus{
			Level:                src.Boundary.Level,
			OSSandboxVerified:    src.Boundary.OSSandboxVerified,
			OSSandboxBackend:     src.Boundary.OSSandboxBackend,
			CLIToolBoundary:      src.Boundary.CLIToolBoundary,
			ProtocolPermRejected: src.Boundary.ProtocolPermRejected,
			EmptyWorkDir:         src.Boundary.EmptyWorkDir,
			RiskSummary:          src.Boundary.RiskSummary,
			RecommendIndependent: src.Boundary.RecommendIndependent,
		}
	}
	return out
}

// chatOutForView 按响应视图投影当前视图新增字段（Activity、GoalOffer 与 Entry.Detail）：
// 当前视图暴露结构化活动、顾问目标提议与独立中文详情；旧视图省略这些字段并把 detail 按状态摘要兼容，
// 以保持修订 1 严格解码兼容；DraftQuestion 仅在调用方显式声明 supports_draft_question=true 时由 chatOutForViewWithCaps 投影。
func chatOutForView(ctx context.Context, snap conversation.Snapshot) uiprotocol.ChatOut {
	return chatOutForViewWithCaps(ctx, snap, false)
}

func chatOutForViewWithCaps(ctx context.Context, snap conversation.Snapshot, supportsDraftQuestion bool) uiprotocol.ChatOut {
	out := chatOut(snap)
	if responseViewOf(ctx) == viewLegacy {
		for i := range out.Entries {
			if out.Entries[i].Kind == "detail" {
				out.Entries[i].Kind = "status"
			}
			out.Entries[i].Detail = nil
		}
		return out
	}
	for i := range out.Entries {
		if messageTimeEnabled(ctx) {
			out.Entries[i].CreatedAt = snap.Entries[i].CreatedAt
		}
		out.Entries[i].Detail = chatEntryDetailOut(snap.Entries[i].Detail)
		out.Entries[i].PlanningAction = snap.Entries[i].PlanningAction
	}
	out.Profession = snap.Profession
	out.Activity = chatActivityOut(snap.Activity)
	out.Usage = chatUsageOut(snap.Usage)
	out.GoalOffer = chatGoalOfferOut(snap.GoalOffer, snap.ConversationRef, snap.AgentRef)
	if supportsDraftQuestion && snap.DraftQuestion != nil {
		out.DraftQuestion = projectBoardQuestion(snap.DraftQuestion.Question)
	}
	return out
}

func chatUsageOut(src *l3model.Usage) *uiprotocol.ChatUsage {
	if src == nil {
		return nil
	}
	return &uiprotocol.ChatUsage{
		PromptTokens:     src.PromptTokens,
		CompletionTokens: src.CompletionTokens,
		TotalTokens:      src.TotalTokens,
		ElapsedMS:        src.ElapsedMS,
		Model:            src.Model,
	}
}

// chatOutForViewWithOptions 在当前视图额外投影经后台实时校验后的 ActionOffer；
// 旧视图（修订 1）绝不投影 ActionOffer、GoalOffer、DraftQuestion 或 Activity。
func (s *Service) chatOutForViewWithOptions(ctx context.Context, snap conversation.Snapshot, supportsDraftQuestion bool, goalID string) uiprotocol.ChatOut {
	out := chatOutForViewWithCaps(ctx, snap, supportsDraftQuestion)
	if responseViewOf(ctx) != viewLegacy {
		out.GoalOffer = s.projectChatGoalOffer(ctx, snap, goalID)
		if snap.ActionOffer != nil {
			out.ActionOffer = s.projectChatActionOffer(ctx, snap, goalID)
		}
	}
	return out
}

func validateChatGoalIDArg(raw string) *uiprotocol.Problem {
	if raw == "" {
		return nil
	}
	gid := strings.TrimSpace(raw)
	if gid == "" || len(gid) > 160 || strings.Contains(gid, "..") || strings.ContainsAny(gid, "/\\\x00\r\n\t") {
		return problem(uiprotocol.CodeInvalidArgument, "goal_id 格式不合法。", false)
	}
	for _, r := range gid {
		if r < 0x20 || r == 0x7f {
			return problem(uiprotocol.CodeInvalidArgument, "goal_id 格式不合法。", false)
		}
	}
	return nil
}

// CurrentChatDraftQuestion 只读核验指定会话当前仍有效的草稿待答问题并投影为 BoardQuestion。
func (s *Service) CurrentChatDraftQuestion(convRef string) (*uiprotocol.BoardQuestion, bool) {
	if s.chat == nil {
		return nil, false
	}
	dq, ok := s.chat.CurrentDraftQuestion(convRef)
	if !ok {
		return nil, false
	}
	return projectBoardQuestion(dq.Question), true
}

func chatGoalOfferOut(src *conversation.GoalOffer, convRef, agentRef string) *uiprotocol.ChatGoalOffer {
	if src == nil {
		return nil
	}
	out := &uiprotocol.ChatGoalOffer{
		OfferID:         src.OfferID,
		CommandID:       src.CommandID,
		ConversationRef: convRef,
		AgentRef:        agentRef,
		TargetFiles:     slices.Clone(src.TargetFiles),
		Draft: uiprotocol.GoalStartDraft{
			Title:     src.Draft.Title,
			Objective: src.Draft.Objective,
			Note:      src.Draft.Note,
		},
		Dimensions: projectChatGoalDimensions(src.Dimensions),
	}
	if len(src.Draft.Constraints) > 0 {
		out.Draft.Constraints = append([]string(nil), src.Draft.Constraints...)
	}
	if len(src.Draft.Acceptance) > 0 {
		out.Draft.Acceptance = append([]string(nil), src.Draft.Acceptance...)
	}
	if len(src.Steps) > 0 {
		out.Steps = append([]string(nil), src.Steps...)
	}
	if len(src.Assertions) > 0 {
		out.Assertions = make([]uiprotocol.ChatGoalAssertion, 0, len(src.Assertions))
		for _, a := range src.Assertions {
			item := uiprotocol.ChatGoalAssertion{
				Kind: a.Kind,
				Name: a.Name,
				Path: a.Path,
				Text: a.Text,
			}
			if len(a.JSONPath) > 0 {
				item.JSONPath = append([]string(nil), a.JSONPath...)
			}
			if len(a.Value) > 0 {
				item.Value = append(json.RawMessage(nil), a.Value...)
			}
			out.Assertions = append(out.Assertions, item)
		}
	}
	if src.Presales != nil {
		cp := *src.Presales
		if src.Presales.BudgetFen != nil {
			v := *src.Presales.BudgetFen
			cp.BudgetFen = &v
		}
		if len(src.Presales.Preferences) > 0 {
			cp.Preferences = append([]string(nil), src.Presales.Preferences...)
		}
		if len(src.Presales.Constraints) > 0 {
			cp.Constraints = append([]string(nil), src.Presales.Constraints...)
		}
		out.Presales = &cp
	}
	return out
}

// CurrentChatGoalOffer 只读核验指定会话当前仍有效的正式目标提议并投影为协议 DTO；
// 供后续单元在 ui.goals.preview / ui.goals.start 中校验原会话、轮次与提议绑定。
func (s *Service) CurrentChatGoalOffer(convRef, offerID string) (*uiprotocol.ChatGoalOffer, bool) {
	if s.chat == nil {
		return nil, false
	}
	snap, err := s.chat.Get(convRef)
	if err != nil || snap.Stage != conversation.StageIdle || snap.GoalOffer == nil ||
		snap.GoalOffer.OfferID != offerID || snap.GoalOffer.CommandID != snap.LastCommandID {
		return nil, false
	}
	out := s.projectChatGoalOffer(context.Background(), snap, "")
	return out, out != nil
}

// ConsumeChatGoalOffer 原子核验并一次性消费指定会话与轮次的正式目标提议；消费后不可重放复用。
func (s *Service) ConsumeChatGoalOffer(convRef, commandID, offerID string) (*uiprotocol.ChatGoalOffer, bool) {
	out, ok := s.CurrentChatGoalOffer(convRef, offerID)
	if !ok || out.CommandID != commandID {
		return nil, false
	}
	if _, ok := s.chat.ConsumeGoalOffer(convRef, commandID, offerID); !ok {
		return nil, false
	}
	return out, true
}

func chatActivityOut(src *conversation.Activity) *uiprotocol.ChatActivity {
	if src == nil {
		return nil
	}
	out := &uiprotocol.ChatActivity{
		Phase:         src.Phase,
		AgentRef:      src.AgentRef,
		AgentName:     src.AgentName,
		Step:          src.Step,
		MaxSteps:      src.MaxSteps,
		ElapsedMS:     src.ElapsedMS,
		ResponseBytes: src.ResponseBytes,
		ThinkingBytes: src.ThinkingBytes,
		ToolOp:        src.ToolOp,
		ToolTarget:    src.ToolTarget,
	}
	if src.SinceLastEventMS != nil {
		v := *src.SinceLastEventMS
		out.SinceLastEventMS = &v
	}
	if src.LastAction != nil {
		out.LastAction = &uiprotocol.ChatActivityAction{
			Step:    src.LastAction.Step,
			Op:      src.LastAction.Op,
			Target:  src.LastAction.Target,
			Outcome: src.LastAction.Outcome,
		}
	}
	return out
}

// chatCapabilities 如实公开登记的基础 Agent 与 L3 配置状态；创建时不执行任何 Agent，绝不暴露凭据。
func (s *Service) chatCapabilities() uiprotocol.ChatCapabilities {
	statuses := conversation.Statuses()
	var l3Cap *uiprotocol.ChatL3Capability
	if s.chat != nil {
		statuses = s.chat.Statuses()
	}
	if errMsg := s.l3ConfigError(); errMsg != "" {
		l3Cap = &uiprotocol.ChatL3Capability{
			Mode:  uiprotocol.ChatL3ModeError,
			Error: errMsg,
		}
	} else if s.chat != nil {
		cfg := s.chat.L3Config()
		switch cfg.Mode {
		case l3model.ModeIndependent:
			l3Cap = &uiprotocol.ChatL3Capability{
				Mode:   cfg.Mode,
				Source: cfg.Source,
				Model:  cfg.Model.Model,
				Label:  cfg.Model.Label,
			}
			var l3Ready bool
			for _, st := range statuses {
				if st.Ref == uiprotocol.ChatAgentRefL3Model && st.Available {
					l3Ready = true
					break
				}
			}
			if !l3Ready {
				l3Cap.Error = "独立推理模型客户端未就绪，请检查 L3 模型配置。"
			}
		case l3model.ModeFixedAdviser:
			l3Cap = &uiprotocol.ChatL3Capability{
				Mode:         cfg.Mode,
				Source:       cfg.Source,
				Model:        cfg.Adviser.Model,
				AdviserAgent: cfg.Adviser.AgentRef,
			}
			var found bool
			for _, st := range statuses {
				if st.Ref == cfg.Adviser.AgentRef {
					found = true
					if !st.Available {
						reason := strings.TrimSpace(st.UnavailableReason)
						if reason == "" {
							reason = "未安装或未完成原生 CLI 配置"
						}
						l3Cap.Error = "固定顾问指定的 Agent（" + sanitizeL3ErrorText(cfg.Adviser.AgentRef) + "）当前不可用：" + sanitizeL3ErrorText(reason)
					}
					break
				}
			}
			if !found {
				l3Cap.Error = "固定顾问指定的 Agent（" + sanitizeL3ErrorText(cfg.Adviser.AgentRef) + "）未在后台登记，请检查 L3 配置（可用：mcode、codex-acp）。"
			}
		}
	}
	agents := make([]uiprotocol.ChatAgent, 0, len(statuses)+1)
	hasL3Agent := false
	for _, status := range statuses {
		if status.Ref == uiprotocol.ChatAgentRefL3Model {
			hasL3Agent = true
		}
		agents = append(agents, uiprotocol.ChatAgent{Ref: status.Ref, Label: status.Label, Available: status.Available,
			UnavailableReason: status.UnavailableReason, DefaultModel: status.DefaultModel})
	}
	if l3Cap != nil && l3Cap.Mode == uiprotocol.ChatL3ModeError && !hasL3Agent {
		agents = append(agents, uiprotocol.ChatAgent{
			Ref:               uiprotocol.ChatAgentRefL3Model,
			Label:             "L3 顾问（配置错误）",
			Available:         false,
			UnavailableReason: l3Cap.Error,
		})
	}
	return uiprotocol.ChatCapabilities{Agents: agents, L3: l3Cap, GoalConversation: s.goalConversationCapability()}
}

// ConfigureChatSandbox 为当前后台的顾问/基础 Agent 进程配置可选的可信 BoxLite 操作系统沙箱策略。
// 受信套件账本启用后，原生进程须通过操作系统沙箱，避免获得账本访问权限。
func (s *Service) ConfigureChatSandbox(cfg conversation.AdviserSandboxConfig) {
	if s == nil || s.chat == nil {
		return
	}
	if ledger := s.cfg.SuiteBilling; ledger != nil {
		cfg.Mode = conversation.AdviserSandboxModeRequired
		cfg.Required = true
		cfg.ExtraDeniedPaths = append(slices.Clone(cfg.ExtraDeniedPaths), ledger.Directory())
		if cfg.UnavailableReason == "" && len(cfg.BoxLiteAgents) == 0 {
			cfg.UnavailableReason = "套件账本已启用，顾问缺少独立 BoxLite 登记"
		}
	}
	s.chat.ConfigureAdviserSandbox(cfg)
}

// ChatSandbox 只读返回当前后台生效的顾问沙箱配置副本。
func (s *Service) ChatSandbox() conversation.AdviserSandboxConfig {
	if s == nil || s.chat == nil {
		return conversation.AdviserSandboxConfig{}
	}
	return s.chat.AdviserSandbox()
}

// ChatProcesses 只读返回当前后台受管顾问/基础 Agent 进程清单（脱敏，含真实边界与停止确认状态）。
func (s *Service) ChatProcesses() []conversation.ProcessRecord {
	if s == nil || s.chat == nil {
		return nil
	}
	return s.chat.Processes()
}

// ChatUnconfirmedStops 只读返回当前停止未确认的顾问/基础 Agent 进程清单。
func (s *Service) ChatUnconfirmedStops() []conversation.ProcessRecord {
	if s == nil || s.chat == nil {
		return nil
	}
	return s.chat.UnconfirmedStops()
}

// ReconcileChatProcesses 按原归属身份重新核对所有未确认的顾问进程，必要时再次尝试回收原进程组/Job。
func (s *Service) ReconcileChatProcesses(ctx context.Context) []conversation.ProcessRecord {
	if s == nil || s.chat == nil {
		return nil
	}
	return s.chat.ReconcileProcesses(ctx)
}

// LastChatCloseReport 返回最近一次关闭对话宿主后的进程停止确认总账，便于退出时向 UI/终端上报未确认项。
func (s *Service) LastChatCloseReport() conversation.CloseReport {
	if s == nil || s.chat == nil {
		return conversation.CloseReport{Confirmed: true}
	}
	return s.chat.LastCloseReport()
}
