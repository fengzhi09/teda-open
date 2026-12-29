package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"teda/internal/builtins"
	"teda/internal/codingsop"
	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/suitemcp"
	"teda/internal/uiprotocol"
)

func (s *Service) confirmGoalPlanningInput(ctx context.Context, g goalbook.Goal, digest string) (runmodel.PlanningAnswerRef, *uiprotocol.Problem) {
	var ref runmodel.PlanningAnswerRef
	if n := len(g.QuestionHistory); n > 0 {
		q := g.QuestionHistory[n-1]
		c := q.Continuation
		if c != nil && q.Status == goalbook.QuestionAnswered && q.SpecRevision == g.SpecRevision &&
			q.GoalRevision+1 == g.Revision {
			if c.ResumedAt == nil || digest == "" || c.PlanDigest != digest {
				return ref, problem(uiprotocol.CodeConsentRequired, "请先恢复并明确确认原目标的当前规划。", false)
			}
			ref = runmodel.PlanningAnswerRef{QuestionID: q.ID, QuestionRevision: q.QuestionRevision, PlanDigest: digest}
			if _, err := s.resolveCodingPlanningAnswer(ctx, g, ref, "", ""); err != nil {
				return runmodel.PlanningAnswerRef{}, problem(uiprotocol.CodeAccessDenied, "原规划答复的授权已失效，请重新核对目标。", false)
			}
			return ref, nil
		}
	}
	if digest != "" {
		return ref, errBoardRevisionMismatch()
	}
	return ref, nil
}

func (s *Service) resolveTaskPlanningAnswer(ctx context.Context, spec runmodel.RunSpec) (codingsop.RuleItem, error) {
	sop := spec.Spec.CodingSOP
	st, prob := s.openBoardStore()
	if prob != nil {
		return codingsop.RuleItem{}, fmt.Errorf("%s", prob.Message)
	}
	g, err := st.GetGoal(sop.GoalID)
	if err != nil {
		return codingsop.RuleItem{}, err
	}
	q, _ := lookupGoalQuestion(g, sop.PlanningAnswer.QuestionID)
	if q == nil || formatCodingGoalRevision(q.GoalRevision+1, q.SpecRevision) != sop.GoalRevision {
		return codingsop.RuleItem{}, goalbook.ErrStaleQuestion
	}
	return s.resolveCodingPlanningAnswer(ctx, g, sop.PlanningAnswer, string(spec.Task), sop.InvocationID)
}

func (s *Service) resolveCodingPlanningAnswer(ctx context.Context, g goalbook.Goal, ref runmodel.PlanningAnswerRef, taskID, invocationID string) (codingsop.RuleItem, error) {
	var out codingsop.RuleItem
	n := len(g.QuestionHistory)
	if g.PendingQuestion != nil || n == 0 || g.Suite == nil || g.Status != goalbook.GoalActive {
		return out, goalbook.ErrStaleQuestion
	}
	q := g.QuestionHistory[n-1]
	c := q.Continuation
	if c == nil || c.ResumedAt == nil || q.Answer == nil || q.Answer.Canceled || q.Status != goalbook.QuestionAnswered ||
		q.ID != ref.QuestionID || q.QuestionRevision != ref.QuestionRevision || c.PlanDigest != ref.PlanDigest ||
		q.SpecRevision != g.SpecRevision || c.SuiteID != g.Suite.SuiteID || c.SuiteRevision != g.Suite.SuiteRevision ||
		(q.ExpiresAt != nil && !time.Now().Before(*q.ExpiresAt)) {
		return out, goalbook.ErrStaleQuestion
	}
	if g.Revision != q.GoalRevision+1 {
		link, ok := g.ActiveTaskLink()
		if !ok || taskID == "" || link.TaskID != taskID || link.InvocationID != invocationID ||
			link.SpecRevision != q.SpecRevision {
			return out, goalbook.ErrStaleQuestion
		}
	}

	bind := s.goalPlanningBinding(g, c.QuestionWait, c.InvocationID, c.OriginalRevision)
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return out, err
	}
	defer cat.Close()
	if err := suitemcp.VerifyPlanningGrant(ctx, cat.Service(), bind, c.GrantDigest); err != nil {
		return out, err
	}

	reply := projectGoalPlanReply(q)
	data, err := json.Marshal(struct {
		GoalID        string                   `json:"goal_id"`
		SpecRevision  uint64                   `json:"spec_revision"`
		SuiteID       string                   `json:"suite_id"`
		SuiteRevision string                   `json:"suite_revision"`
		PlanDigest    string                   `json:"plan_digest"`
		Question      string                   `json:"question"`
		Answer        uiprotocol.GoalPlanReply `json:"answer"`
		Source        uiprotocol.GoalPlanWait  `json:"source"`
	}{g.ID, q.SpecRevision, c.SuiteID, c.SuiteRevision, c.PlanDigest, q.Prompt, reply, projectGoalPlanWait(c)})
	if err != nil {
		return out, err
	}
	return codingsop.RuleItem{
		ID: q.ID, Source: fmt.Sprintf("goalbook:%s/%s@%d", g.ID, q.ID, q.QuestionRevision), Text: string(data),
	}, nil
}
