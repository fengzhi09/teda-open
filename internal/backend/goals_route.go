package backend

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/l4route"
	"teda/internal/uiprotocol"
)

const (
	goalRouteLifetime = 10 * time.Minute
	goalRouteLimit    = 8192
	goalRouteNewID    = "new"
	goalIntakeTopicID = "project-goal-intake"
)

var routeWindowPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,96}$`)

type goalRouteProjectRefKey struct{}
type goalRouteSessionGenerationKey struct{}

func withGoalRouteProjectRef(ctx context.Context, r *http.Request) context.Context {
	if ref := r.Header.Get(uiprotocol.ProjectRouteRefHeader); ref != "" {
		return context.WithValue(ctx, goalRouteProjectRefKey{}, ref)
	}
	return ctx
}

// GoalRouteProjectRef carries the project host's existing route binding through a managed Web handoff.
func GoalRouteProjectRef(ctx context.Context) string {
	ref, _ := ctx.Value(goalRouteProjectRefKey{}).(string)
	return ref
}

type goalRouteOwner struct {
	channel, session, generation, window, projectRef string
}

func goalRoutingOwner(ctx context.Context, window string) goalRouteOwner {
	generation, _ := ctx.Value(goalRouteSessionGenerationKey{}).(string)
	return goalRouteOwner{
		channel: clientChannelOf(ctx), session: managerChatScope(ctx), generation: generation,
		window: window, projectRef: GoalRouteProjectRef(ctx),
	}
}

type goalRouteRuntime struct {
	mu        sync.Mutex
	commitMu  sync.Mutex
	commands  map[string]*goalRouteRecord
	lastSweep time.Time
	chats     map[string]goalRouteChatBinding
}

type goalRouteRecord struct {
	slot        chan struct{}
	owner       goalRouteOwner
	text        [32]byte
	agent       string
	initialGoal string
	initialRev  uint64
	initialNew  bool
	deadline    time.Time

	candidates          []goalRouteCandidate
	out                 uiprotocol.GoalsRouteOut
	answers             map[string]goalRouteAnswerReceipt
	scope               string
	chatInput           *[32]byte
	chatAttempted       bool
	chatEntered         bool
	chatRefSet          bool
	chatConversationRef string
	accepted            *uiprotocol.ChatOut
	approved            string
	reserved            bool
	journaled           bool

	pendingSupplement *goalRouteSupplement
}

type goalRouteCandidate struct {
	id, label, objective, scope string
	revision                    uint64
}

type goalRouteAnswer struct {
	option, text string
}

type goalRouteAnswerReceipt struct {
	answer goalRouteAnswer
	out    uiprotocol.GoalsRouteOut
}

type goalRouteChatBinding struct {
	owner       goalRouteOwner
	goal, agent string
}

func (r *goalRouteRuntime) command(id string, create *goalRouteRecord) (*goalRouteRecord, *uiprotocol.Problem) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec := r.commands[id]; rec != nil || create == nil {
		return rec, nil
	}
	now := time.Now()
	if now.Sub(r.lastSweep) >= time.Minute || len(r.commands) >= goalRouteLimit {
		for id, rec := range r.commands {
			if now.After(rec.deadline) && len(rec.slot) == 0 {
				delete(r.commands, id)
			}
		}
		r.lastSweep = now
	}
	if len(r.commands) >= goalRouteLimit {
		return nil, problem(uiprotocol.CodeBusy, "此后台实例已达到目标路由收据上限。", false)
	}
	if r.commands == nil {
		r.commands = make(map[string]*goalRouteRecord)
	}
	r.commands[id] = create
	return create, nil
}

func (r *goalRouteRecord) lock(ctx context.Context) *uiprotocol.Problem {
	select {
	case r.slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return mapError(ctx, ctx.Err(), "目标路由请求已取消。")
	}
}

func (r *goalRouteRecord) unlock() { <-r.slot }

func (s *Service) goalsRoute(ctx context.Context, a uiprotocol.GoalsRouteArgs) (uiprotocol.GoalsRouteOut, *uiprotocol.Problem) {
	var zero uiprotocol.GoalsRouteOut
	if p := guardInstance(s.instanceID, a.ExpectedBackendInstanceID); p != nil {
		return zero, p
	}
	if a.ExpectedWorkspaceID == "" {
		return zero, taskInvalid("请选择工程并提供工作空间标识。")
	}
	if p := verifyGoalConversationWorkspace(ctx, s.boardWorkspaceID(), a.ExpectedWorkspaceID); p != nil {
		return zero, p
	}
	if a.Send != nil {
		return zero, taskInvalid("目标路由不接受发送状态查询信息。")
	}
	if p := validateGoalsRouteArgs(a); p != nil {
		return zero, p
	}
	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	if responseViewOf(ctx) == viewLegacy {
		return zero, problem(uiprotocol.CodeVersionUnsupported, "目标路由需要当前界面修订。", false)
	}

	owner := goalRoutingOwner(ctx, a.RouteWindowID)
	textHash := goalRouteText(a.Text)
	var fresh *goalRouteRecord
	if a.QuestionID == "" {
		fresh = &goalRouteRecord{
			slot: make(chan struct{}, 1), owner: owner, text: textHash, agent: a.AgentRef,
			initialGoal: a.GoalID, initialRev: a.GoalRevision, initialNew: a.NewGoal, deadline: time.Now().Add(goalRouteLifetime),
		}
	}
	record, p := s.goalRoutes.command(a.CommandID, fresh)
	if p != nil {
		return zero, p
	}
	if record == nil || record.owner != owner {
		return zero, goalRoutingAccessDenied()
	}
	if record.text != textHash || record.agent != a.AgentRef ||
		(a.QuestionID == "" && (record.initialGoal != a.GoalID || record.initialRev != a.GoalRevision || record.initialNew != a.NewGoal)) {
		return zero, problem(uiprotocol.CodeConflict, "目标路由命令号已用于不同提交。", false)
	}
	if p := record.lock(ctx); p != nil {
		return zero, p
	}
	defer record.unlock()

	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	if a.QuestionID == "" && record.out.Action != "" {
		return s.projectGoalRouteReceipt(record, record.out)
	}
	answer := goalRouteAnswer{option: a.OptionID, text: a.AnswerText}
	if prior, ok := record.answers[a.QuestionID]; ok {
		if prior.answer != answer {
			return zero, problem(uiprotocol.CodeConflict, "该归属问题已收到不同的答复。", false)
		}
		return s.projectGoalRouteReceipt(record, prior.out)
	}
	if time.Now().After(record.deadline) {
		return zero, errBoardRevisionMismatch()
	}
	if !record.reserved {
		if p := s.reserveGoalRoute(a.CommandID, textHash); p != nil {
			return zero, p
		}
		record.reserved = true
	}
	if a.QuestionID != "" && (record.out.Action != uiprotocol.GoalRouteAskUser ||
		record.out.QuestionID != a.QuestionID || len(record.answers) >= 8) {
		return zero, errBoardRevisionMismatch()
	}

	candidates, p := s.goalRouteCandidates(ctx, a.AgentRef)
	if p != nil {
		return zero, p
	}
	if a.QuestionID != "" && !slices.Equal(record.candidates, candidates) {
		return zero, errBoardRevisionMismatch()
	}

	action, selected := uiprotocol.GoalRouteAskUser, goalRouteCandidate{}
	switch {
	case a.GoalID != "":
		selected, p = selectGoalRouteCandidate(candidates, a.GoalID, a.GoalRevision)
		action = uiprotocol.GoalRouteExisting
	case a.NewGoal || a.OptionID == goalRouteNewID:
		action = uiprotocol.GoalRouteNew
	case a.OptionID != "":
		id, found := strings.CutPrefix(a.OptionID, "existing:")
		if !found {
			return zero, taskInvalid("归属选项无效。")
		}
		selected, p = selectGoalRouteCandidate(candidates, id, 0)
		action = uiprotocol.GoalRouteExisting
	default:
		modelCandidates := make([]l4route.GoalCandidate, 0, len(candidates))
		for _, c := range candidates {
			modelCandidates = append(modelCandidates, l4route.GoalCandidate{ID: c.id, Objective: c.objective})
		}
		result := l4route.RouteGoal(ctx, authorizedLocalDecisionProposer{svc: s},
			sanitizeChatHistoryText(a.Text), sanitizeChatHistoryText(a.AnswerText), modelCandidates)
		action = result.Action
		if action == uiprotocol.GoalRouteExisting {
			selected, p = selectGoalRouteCandidate(candidates, result.GoalID, 0)
			if a.AnswerText == "" && strings.EqualFold(strings.TrimSpace(a.Text), selected.label) {
				action = uiprotocol.GoalRouteAskUser
			}
		}
	}
	if p != nil {
		return zero, p
	}

	s.goalRoutes.commitMu.Lock()
	defer s.goalRoutes.commitMu.Unlock()
	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	current, p := s.goalRouteCandidates(ctx, a.AgentRef)
	if p != nil {
		return zero, p
	}
	if !slices.Equal(candidates, current) {
		return zero, errBoardRevisionMismatch()
	}
	out := uiprotocol.GoalsRouteOut{Action: action, WorkspaceID: a.ExpectedWorkspaceID, CommandID: a.CommandID}
	switch action {
	case uiprotocol.GoalRouteAskUser:
		out.QuestionID = rand.Text()
		out.Prompt = "这条消息应继续哪个目标？可以选择新目标，或补充要处理的工作。"
		for _, c := range candidates {
			out.Options = append(out.Options, uiprotocol.GoalRouteOption{
				ID: "existing:" + c.id, Label: c.label, Description: c.description(),
			})
		}
		out.Options = append(out.Options, uiprotocol.GoalRouteOption{ID: goalRouteNewID, Label: "新建独立目标"})
	case uiprotocol.GoalRouteNew:
		selected, p = s.createRoutedDraft(ctx, a)
		if p != nil {
			return zero, p
		}
		fallthrough
	case uiprotocol.GoalRouteExisting:
		record.scope = selected.scope
		out.GoalID, out.GoalRevision, out.GoalRouteRef = selected.id, selected.revision, rand.Text()
	default:
		return zero, problem(uiprotocol.CodeInternal, "目标路由状态无效。", false)
	}
	record.candidates, record.out = candidates, out
	if a.QuestionID != "" {
		if record.answers == nil {
			record.answers = make(map[string]goalRouteAnswerReceipt)
		}
		record.answers[a.QuestionID] = goalRouteAnswerReceipt{answer, out}
	}
	return s.projectGoalRouteReceipt(record, out)
}

// goalsRouteState 只读核对已有路由命令，返回仍待补答的问题投影；不建命令、不调用模型、不改记录。
func (s *Service) goalsRouteState(ctx context.Context, a uiprotocol.GoalsRouteArgs) (uiprotocol.GoalsRouteStateOut, *uiprotocol.Problem) {
	var zero uiprotocol.GoalsRouteStateOut
	if p := guardInstance(s.instanceID, a.ExpectedBackendInstanceID); p != nil {
		return zero, p
	}
	if a.ExpectedWorkspaceID == "" {
		return zero, taskInvalid("请选择工程并提供工作空间标识。")
	}
	if p := verifyGoalConversationWorkspace(ctx, s.boardWorkspaceID(), a.ExpectedWorkspaceID); p != nil {
		return zero, p
	}
	if a.QuestionID != "" || a.OptionID != "" || a.AnswerText != "" {
		return zero, taskInvalid("目标路由状态查询不接受答复。")
	}
	if a.Send != nil {
		if a.Send.FinalGoalID == "" || a.Send.FinalGoalID != strings.TrimSpace(a.Send.FinalGoalID) ||
			a.Send.FinalGoalRevision == 0 || len(a.Send.ConversationRef) > 256 ||
			a.Send.GoalRouteRef == "" || a.Send.GoalRouteRef != strings.TrimSpace(a.Send.GoalRouteRef) {
			return zero, taskInvalid("发送状态查询须提供有效的最终目标、修订和原路由引用。")
		}
		if p := validateChatGoalIDArg(a.Send.FinalGoalID); p != nil {
			return zero, p
		}
	}
	if p := validateGoalsRouteArgs(a); p != nil {
		return zero, p
	}
	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	if responseViewOf(ctx) == viewLegacy {
		return zero, problem(uiprotocol.CodeVersionUnsupported, "目标路由需要当前界面修订。", false)
	}
	out := uiprotocol.GoalsRouteStateOut{WorkspaceID: a.ExpectedWorkspaceID, CommandID: a.CommandID}
	record, _ := s.goalRoutes.command(a.CommandID, nil)
	if record == nil {
		return out, nil
	}
	owner := goalRoutingOwner(ctx, a.RouteWindowID)
	if record.owner != owner || record.text != goalRouteText(a.Text) || record.agent != a.AgentRef ||
		record.initialGoal != a.GoalID || record.initialRev != a.GoalRevision || record.initialNew != a.NewGoal {
		return out, nil
	}
	if p := record.lock(ctx); p != nil {
		return zero, p
	}
	defer record.unlock()
	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	if a.Send != nil {
		if record.out.Action != uiprotocol.GoalRouteExisting && record.out.Action != uiprotocol.GoalRouteNew {
			return out, nil
		}
		if record.out.GoalRouteRef == "" || record.out.GoalRouteRef != a.Send.GoalRouteRef ||
			record.out.GoalID != a.Send.FinalGoalID ||
			record.out.GoalRevision != a.Send.FinalGoalRevision || !record.journaled {
			return out, nil
		}
		if a.Send.ConversationRef != "" {
			binding, ok := s.goalRoutes.chat(a.Send.ConversationRef)
			if !ok || !binding.owner.sameChatOwner(record.owner) ||
				binding.goal != record.out.GoalID || binding.agent != record.agent {
				return out, nil
			}
		}
		if record.chatRefSet && a.Send.ConversationRef != record.chatConversationRef {
			return out, nil
		}
		if _, p := s.checkRoutedChatTarget(ctx, uiprotocol.ChatSendArgs{
			GoalID: a.Send.FinalGoalID, AgentRef: record.agent,
		}, record); p != nil {
			return zero, p
		}
		if record.accepted != nil {
			out.Accepted = true
			out.Send = &uiprotocol.GoalRouteSendOut{
				Status: uiprotocol.GoalRouteSendAccepted, CommandID: a.CommandID,
				GoalID: record.out.GoalID, GoalRevision: record.out.GoalRevision,
			}
			return out, nil
		}
		if time.Now().After(record.deadline) {
			return out, nil
		}
		status := uiprotocol.GoalRouteSendUnknown
		if record.chatInput == nil && !record.chatEntered && !record.chatAttempted {
			status = uiprotocol.GoalRouteSendRetryable
		}
		out.Send = &uiprotocol.GoalRouteSendOut{
			Status: status, CommandID: a.CommandID,
			GoalID: record.out.GoalID, GoalRevision: record.out.GoalRevision,
			Retryable: status == uiprotocol.GoalRouteSendRetryable,
		}
		return out, nil
	}
	out.Accepted = record.accepted != nil
	if out.Accepted || time.Now().After(record.deadline) || record.out.Action != uiprotocol.GoalRouteAskUser || record.out.QuestionID == "" {
		return out, nil
	}
	candidates, p := s.goalRouteCandidates(ctx, a.AgentRef)
	if p != nil {
		return zero, p
	}
	if !slices.Equal(record.candidates, candidates) {
		return out, nil
	}
	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	out.Pending, out.Action = true, uiprotocol.GoalRouteAskUser
	out.QuestionID, out.Prompt, out.Options = record.out.QuestionID, record.out.Prompt, slices.Clone(record.out.Options)
	return out, nil
}

func (s *Service) projectGoalRouteReceipt(record *goalRouteRecord, out uiprotocol.GoalsRouteOut) (uiprotocol.GoalsRouteOut, *uiprotocol.Problem) {
	if out.GoalRouteRef != "" && !record.journaled {
		if p := s.finishGoalRoute(out, record.text); p != nil {
			return uiprotocol.GoalsRouteOut{}, p
		}
		record.journaled = true
	}
	return out, nil
}

func validateGoalsRouteArgs(a uiprotocol.GoalsRouteArgs) *uiprotocol.Problem {
	if !validGoalTurnCommandID(a.CommandID) || !routeWindowPattern.MatchString(a.RouteWindowID) ||
		strings.TrimSpace(a.Text) == "" || len(a.Text) > conversation.TextMaxBytes ||
		len(a.AnswerText) > conversation.TextMaxBytes || len(a.QuestionID) > 96 || len(a.OptionID) > 180 {
		return taskInvalid("目标路由需要有效的命令号、窗口标识和原始消息。")
	}
	if !slices.Contains([]string{uiprotocol.ChatAgentRefMcode, uiprotocol.ChatAgentRefCodexACP, conversation.AgentRefL3Model}, a.AgentRef) {
		return taskInvalid("目标路由的顾问标识无效。")
	}
	if a.NewGoal && (a.GoalID != "" || a.QuestionID != "") ||
		a.GoalID != strings.TrimSpace(a.GoalID) || (a.GoalID == "") != (a.GoalRevision == 0) ||
		(a.QuestionID == "" && (a.OptionID != "" || a.AnswerText != "")) ||
		(a.QuestionID != "" && (a.GoalID != "" || (a.OptionID == "") == (strings.TrimSpace(a.AnswerText) == ""))) {
		return taskInvalid("请提交明确的目标与修订，或答复当前归属问题。")
	}
	return validateChatGoalIDArg(a.GoalID)
}

func (s *Service) guardGoalRoutingAdmission(ctx context.Context) *uiprotocol.Problem {
	if ctx.Err() != nil {
		return mapError(ctx, ctx.Err(), "目标路由请求已取消。")
	}
	if s.isClosed() {
		return problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	if clientChannelOf(ctx) == "web" {
		active, _ := ctx.Value(chatWebAdmissionKey{}).(func() bool)
		if managerChatScope(ctx) == "" || active == nil || !active() {
			return goalRoutingAccessDenied()
		}
	}
	return s.guardInteractionWritable()
}

func goalRouteText(text string) [32]byte { return sha256.Sum256([]byte(text)) }

func goalRoutingAccessDenied() *uiprotocol.Problem {
	return problem(uiprotocol.CodeAccessDenied, "目标路由收据与当前会话、工程或提交不匹配。", false)
}

func (c goalRouteCandidate) description() string {
	ref := "目标编号 " + c.id
	if summary := uiprotocol.TaskGoalTitle(c.objective); summary != "" && summary != c.label {
		return summary + " · " + ref
	}
	return ref
}

func goalRouteTitle(g goalbook.Goal) string {
	if title := strings.TrimSpace(sanitizeChatHistoryText(g.Title)); title != "" {
		return title
	}
	if title := uiprotocol.TaskGoalTitle(sanitizeChatHistoryText(g.Objective)); title != "" {
		return title
	}
	return "目标 " + g.ID
}

func goalRouteEligible(g goalbook.Goal) bool {
	return (g.Status == goalbook.GoalDraft || g.Status == goalbook.GoalActive) && g.PendingQuestion == nil
}

func (s *Service) goalRouteCandidates(ctx context.Context, agent string) ([]goalRouteCandidate, *uiprotocol.Problem) {
	st, exists, ok := s.peekBoardStoreReadOnly()
	if !ok {
		return nil, goalTurnStorageProblem()
	}
	if !exists {
		return nil, nil
	}
	goals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil {
		return nil, boardProblem(err)
	}
	var candidates []goalRouteCandidate
	for _, goal := range goals {
		if !goalRouteEligible(goal) {
			continue
		}
		scope, err := s.chatGoalOfferScope(ctx, goal, agent)
		if err != nil {
			return nil, goalTurnStorageProblem()
		}
		candidates = append(candidates, goalRouteCandidate{
			id: goal.ID, label: goalRouteTitle(goal), revision: goal.Revision,
			objective: sanitizeChatHistoryText(goal.Objective), scope: scope,
		})
	}
	return candidates, nil
}

func selectGoalRouteCandidate(candidates []goalRouteCandidate, id string, revision uint64) (goalRouteCandidate, *uiprotocol.Problem) {
	for _, c := range candidates {
		if c.id == id {
			if revision != 0 && revision != c.revision {
				return goalRouteCandidate{}, errBoardRevisionMismatch()
			}
			return c, nil
		}
	}
	return goalRouteCandidate{}, problem(uiprotocol.CodeNotFound, "该目标在当前工程中不可续接。", false)
}

func (s *Service) createRoutedDraft(ctx context.Context, a uiprotocol.GoalsRouteArgs) (goalRouteCandidate, *uiprotocol.Problem) {
	var zero goalRouteCandidate
	st, p := s.openBoardStore()
	if p != nil {
		return zero, p
	}
	if p := s.guardGoalRoutingAdmission(ctx); p != nil {
		return zero, p
	}
	_, _, err := st.CreateTopic(goalbook.CreateTopicInput{
		CommandID: "goal-route-intake-topic", ID: goalIntakeTopicID, Title: "工程需求",
	})
	if err != nil {
		return zero, boardProblem(err)
	}
	objective := sanitizeChatHistoryText(a.Text)
	if strings.TrimSpace(objective) == "" {
		return zero, taskInvalid("目标原文不可为空。")
	}
	title := uiprotocol.TaskGoalTitle(objective)
	if title == "" {
		return zero, taskInvalid("目标标题无法从原始消息生成。")
	}
	goal, receipt, err := st.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "goal-route-new:" + a.CommandID, TopicID: goalIntakeTopicID,
		Title: title, Objective: objective, Initial: goalbook.GoalDraft,
	})
	if err != nil {
		return zero, boardProblem(err)
	}
	if receipt.Replayed && (goal.Revision != receipt.Revision || goal.Status != goalbook.GoalDraft) {
		return zero, errBoardRevisionMismatch()
	}
	scope, err := s.chatGoalOfferScope(ctx, goal, a.AgentRef)
	if err != nil {
		return zero, goalTurnStorageProblem()
	}
	return goalRouteCandidate{id: goal.ID, revision: goal.Revision, scope: scope}, nil
}
