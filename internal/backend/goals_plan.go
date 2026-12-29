package backend

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/resourceapi"
	"teda/internal/suitemcp"
	"teda/internal/uiprotocol"
)

func (s *Service) prepareGoalPlanning(ctx context.Context, args uiprotocol.ChatSendArgs) (*conversation.GoalPlanningTurn, *uiprotocol.Problem) {
	st, prob := s.openBoardStore()
	if prob != nil {
		return nil, prob
	}
	g, err := st.GetGoal(args.GoalID)
	if err != nil {
		return nil, boardProblem(err)
	}
	if g.Revision != args.ExpectedGoalRevision {
		return nil, errBoardRevisionMismatch()
	}
	if g.PendingQuestion != nil {
		return nil, errBoardPendingQuestion()
	}
	if g.Suite == nil || s.workspaceIdentity().ReadOnly {
		return nil, problem(uiprotocol.CodeAccessDenied, "原目标规划要求工作区可用且已选用获准套件。", false)
	}
	command := shortHash("plan-", s.boardWorkspaceID()+"\x00"+g.ID+"\x00"+strings.TrimSpace(args.CommandID), 16)
	wait := goalbook.QuestionWait{DomainID: shortHash("domain-", g.Suite.SuiteID, 16), DelegationID: command, WaitPoint: "plan-input", GrantID: command}
	bind := s.goalPlanningBinding(g, wait, command, g.Revision)
	rt, _, prob := s.openGoalPlanningGateway(ctx, bind, [32]byte{})
	if prob != nil {
		return nil, prob
	}
	grantStamp := rt.PlanningGrantStamp()
	_ = rt.Close()

	original := uiprotocol.GoalStartDraft{Title: g.Title, Objective: g.Objective, Constraints: g.Constraints, Acceptance: g.Acceptance, RequiredChecks: protocolRequiredChecks(g.RequiredChecks)}
	contextData, err := json.Marshal(struct {
		Goal     uiprotocol.GoalStartDraft `json:"goal"`
		Suite    string                    `json:"suite"`
		Revision string                    `json:"suite_revision"`
	}{original, g.Suite.SuiteID, g.Suite.SuiteRevision})
	if err != nil {
		return nil, mapError(ctx, err, "无法读取原目标的规划资料。")
	}
	return &conversation.GoalPlanningTurn{
		Context: string(contextData),
		AskUser: func(ctx context.Context, q goalbook.QuestionSpec) *uiprotocol.Problem {
			rt, binding, prob := s.openGoalPlanningGateway(ctx, bind, grantStamp)
			if prob != nil {
				return prob
			}
			defer rt.Close()
			if err := rt.AskPlanningQuestion(ctx, binding, q, command); err != nil {
				return goalPlanningProblem(err)
			}
			return nil
		},
	}, nil
}

func (s *Service) goalPlanningBinding(g goalbook.Goal, wait goalbook.QuestionWait, invocation string, original uint64) suitemcp.ActiveBinding {
	return suitemcp.ActiveBinding{
		WorkspaceID: s.boardWorkspaceID(), GoalID: g.ID, GoalRevision: original, SpecRevision: g.SpecRevision,
		SuiteID: g.Suite.SuiteID, SuiteRevision: g.Suite.SuiteRevision, InvocationID: invocation,
		QuestionWait: &wait,
	}
}

func (s *Service) openGoalPlanningGateway(ctx context.Context, b suitemcp.ActiveBinding, grantStamp [32]byte) (*suitemcp.Runtime, resourceapi.Binding, *uiprotocol.Problem) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, resourceapi.Binding{}, mapError(ctx, err, "无法装配原目标规划问答。")
	}
	token := hex.EncodeToString(secret[:])
	rt, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceID: s.boardWorkspaceID(), StateDir: s.boardStateBaseDir(), PlanningBinding: &b,
		Token: token, Logger: s.cfg.Logger, PlanningGrantStamp: grantStamp, ExpiresAt: time.Now().Add(5 * time.Minute),
	})
	if err != nil {
		return nil, resourceapi.Binding{}, goalPlanningProblem(err)
	}
	binding, _, err := rt.Authorizer().ResolveToken(ctx, token)
	if err != nil {
		_ = rt.Close()
		return nil, resourceapi.Binding{}, goalPlanningProblem(err)
	}
	return rt, binding, nil
}

func goalPlanningProblem(err error) *uiprotocol.Problem {
	p := resourceapi.MapError(err)
	switch p.Code {
	case "InvalidQuery":
		return problem(uiprotocol.CodeInvalidArgument, p.Detail, false)
	case "RevisionConflict":
		return errBoardRevisionMismatch()
	case "EvidenceUnavailable":
		return problem(uiprotocol.CodeNotFound, p.Detail, false)
	case "AccessDenied":
		return problem(uiprotocol.CodeAccessDenied, p.Detail, false)
	default:
		return problem(uiprotocol.CodeDependencyUnavailable, "无法复核原目标的规划等待点。", true)
	}
}

func (s *Service) resumeGoalPlanning(ctx context.Context, args uiprotocol.GoalsPlanResumeArgs) (uiprotocol.GoalsPlanResumeOut, *uiprotocol.Problem) {
	var out uiprotocol.GoalsPlanResumeOut
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return out, prob
	}
	if args.GoalID == "" || args.QuestionID == "" || args.QuestionRevision == 0 {
		return out, problem(uiprotocol.CodeInvalidArgument, "继续规划需要原目标、问题号和问题修订。", false)
	}
	if s.workspaceIdentity().ReadOnly {
		return out, problem(uiprotocol.CodeAccessDenied, "当前工作区不可继续规划。", false)
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return out, prob
	}
	g, err := st.GetGoal(args.GoalID)
	if err != nil {
		return out, boardProblem(err)
	}
	q, pending := lookupGoalQuestion(g, args.QuestionID)
	if q == nil || q.Continuation == nil {
		return out, problem(uiprotocol.CodeNotFound, "未找到原目标的规划问题。", false)
	}
	if pending || q.QuestionRevision != args.QuestionRevision || q.Status != goalbook.QuestionAnswered || g.Suite == nil {
		return out, problem(uiprotocol.CodeInvalidState, "该规划问题仍待答或已失效。", false)
	}
	c := q.Continuation
	b := s.goalPlanningBinding(g, c.QuestionWait, c.InvocationID, c.OriginalRevision)
	rt, binding, prob := s.openGoalPlanningGateway(ctx, b, [32]byte{})
	if prob != nil {
		return out, prob
	}
	defer rt.Close()
	answer, err := rt.ReadPlanningAnswer(ctx, *q)
	if err != nil {
		return out, goalPlanningProblem(err)
	}
	sug, prob := s.suggestSuites(ctx, st, g, uiprotocol.BoardDimensions{})
	if prob != nil {
		return out, prob
	}
	live, err := s.loadLiveSuites(ctx)
	if err != nil {
		return out, mapError(ctx, err, "无法重建规划能力目录。")
	}
	for entry, suite := range live.entriesByID {
		if suite.info.SuiteID != g.Suite.SuiteID || suite.info.SuiteRevision != g.Suite.SuiteRevision {
			delete(live.entriesByID, entry)
		}
	}
	execution := s.previewExecution(live)
	workflow, err := rt.PlanningWorkflow(ctx, binding)
	if err != nil {
		return out, goalPlanningProblem(err)
	}
	snapshot, err := json.Marshal(struct {
		Workspace string
		Grant     string
		Question  string
		Answer    *goalbook.AnswerRecord
		Workflow  map[string]any
	}{s.boardWorkspaceID(), c.GrantDigest, q.ID, answer.Answer, workflow})
	if err != nil {
		return out, mapError(ctx, err, "无法固定规划输入摘要。")
	}
	reply := projectGoalPlanReply(answer)
	receipt, replayed, err := rt.AcknowledgeQuestionResume(ctx, q.ID, shortHash("plan-", string(snapshot), 32))
	if err != nil {
		return out, goalPlanningProblem(err)
	}
	return uiprotocol.GoalsPlanResumeOut{
		GoalID: g.ID, GoalRevision: g.Revision, SpecRevision: g.SpecRevision, QuestionID: q.ID, QuestionRevision: q.QuestionRevision,
		Wait: projectGoalPlanWait(c), Workspace: s.previewWorkspace(),
		Goal:           uiprotocol.GoalStartDraft{Title: g.Title, Objective: g.Objective, Constraints: g.Constraints, Acceptance: g.Acceptance, RequiredChecks: protocolRequiredChecks(g.RequiredChecks)},
		RequiredChecks: protocolRequiredChecks(g.RequiredChecks), Workflow: workflow, PlanDigest: receipt.Continuation.PlanDigest,
		Question: q.Prompt, Answer: reply,
		SuiteID: c.SuiteID, SuiteRevision: c.SuiteRevision, Suggestion: sug, Execution: execution,
		ConsumedAt: receipt.Continuation.ConsumedAt.Format(time.RFC3339Nano), ResumedAt: receipt.Continuation.ResumedAt.Format(time.RFC3339Nano), Replayed: replayed,
	}, nil
}

func projectGoalPlanWait(c *goalbook.QuestionContinuation) uiprotocol.GoalPlanWait {
	return uiprotocol.GoalPlanWait{OriginalRevision: c.OriginalRevision, DomainID: c.DomainID, DelegationID: c.DelegationID, WaitPoint: c.WaitPoint}
}

func projectBoardPlanQuestion(q goalbook.Question) *uiprotocol.BoardQuestion {
	out := projectBoardQuestion(q)
	wait := projectGoalPlanWait(q.Continuation)
	out.PlanWait = &wait
	out.ConsumedAt = q.Continuation.ConsumedAt
	out.ResumedAt = q.Continuation.ResumedAt
	return out
}

func projectGoalPlanReply(q goalbook.Question) uiprotocol.GoalPlanReply {
	reply := uiprotocol.GoalPlanReply{Text: q.Answer.Text, CustomText: q.Answer.CustomText}
	for _, option := range q.Options {
		if slices.Contains(q.Answer.SelectedIDs, option.ID) {
			reply.Options = append(reply.Options, uiprotocol.BoardOption(option))
		}
	}
	return reply
}
