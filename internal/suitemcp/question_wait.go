package suitemcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/resource"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resourceapi"
)

func bindQuestionWait(file ActiveBinding, snap BoundSnapshot, g goalbook.Goal, now time.Time, grantStamp [32]byte) (*goalbook.QuestionContinuation, error) {
	if file.QuestionWait == nil {
		return nil, nil
	}
	if !file.QuestionWait.Valid() || file.GoalRevision == 0 || file.SpecRevision != g.SpecRevision ||
		file.WorkspaceID != snap.WorkspaceID || file.InvocationID == "" ||
		file.SuiteID == "" || file.SuiteRevision == "" {
		return nil, resourceapi.NewProblem("AccessDenied", "目标规划问答缺少正式等待点绑定。")
	}
	digest, err := planningGrantDigest(file, grantStamp)
	if err != nil {
		return nil, err
	}
	c := &goalbook.QuestionContinuation{
		QuestionWait: *file.QuestionWait, InvocationID: file.InvocationID, OriginalRevision: file.GoalRevision,
		SuiteID: file.SuiteID, SuiteRevision: file.SuiteRevision, GrantDigest: digest,
	}
	if g.Revision != c.OriginalRevision {
		if _, ok := g.QuestionAtWait(*c, now); !ok {
			return nil, resourceapi.NewProblem("RevisionConflict", "原目标规划等待点已失效。")
		}
	}
	return c, nil
}

func planningGrantDigest(binding ActiveBinding, stamp [32]byte) (string, error) {
	raw, err := json.Marshal(binding)
	if err != nil {
		return "", err
	}
	return scopedQuestionCommand(hex.EncodeToString(stamp[:]), string(raw)), nil
}

// VerifyPlanningGrant checks the original resource authorization generation without advancing the goal.
func VerifyPlanningGrant(ctx context.Context, catalog *resource.Service, binding ActiveBinding, digest string) error {
	pkg, ok := builtins.PackageID(binding.SuiteID)
	rev, err := strconv.Atoi(binding.SuiteRevision)
	if !ok || err != nil {
		return resourceapi.NewProblem("AccessDenied", "规划套件或修订已失效。")
	}
	caller := resource.Caller{Role: resource.RoleReader, WorkspaceID: binding.WorkspaceID}
	item, err := verifyPackageLive(ctx, catalog, caller, pkg, rev, "")
	if err != nil {
		return err
	}
	stamp, err := catalog.WorkspaceGrantStamp(ctx, caller, item.Ref)
	if err != nil {
		return err
	}
	current, err := planningGrantDigest(binding, stamp)
	if err != nil {
		return err
	}
	if current != digest {
		return resourceapi.NewProblem("AccessDenied", "规划问答授权代次已变化。")
	}
	return nil
}

func scopedQuestionCommand(scope, key string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

type planningQuestionKey struct{}

// AskPlanningQuestion sends the validated L3 question through the ordinary Gateway tool.
func (r *Runtime) AskPlanningQuestion(ctx context.Context, b resourceapi.Binding, q goalbook.QuestionSpec, commandID string) error {
	if r.authorizer.continuation == nil {
		return resourceapi.NewProblem("AccessDenied", "缺少规划等待点绑定。")
	}
	in := resourceapi.AskUserInput{
		Question: q.Prompt, Subject: q.Purpose, Kind: string(q.Kind), AllowCustom: q.AllowCustom, CommandID: commandID,
	}
	for _, option := range q.Options {
		in.Options = append(in.Options, option.Label)
	}
	q.Subject, q.RequestID = "", ""
	q.Score, q.Secret, q.ExpiresAt = nil, nil, nil
	_, err := r.dispatcher.AskUser(context.WithValue(ctx, planningQuestionKey{}, q), b, in)
	return err
}

func (r *Runtime) PlanningGrantStamp() [32]byte {
	return r.authorizer.taskGrantStamp
}

func (r *Runtime) consumeQuestionAnswer(ctx context.Context, binding resourceapi.Binding) (goalbook.Question, error) {
	g, err := r.verifyBoundGoal(ctx, binding, "读取答案")
	if err != nil {
		return goalbook.Question{}, err
	}
	c := r.authorizer.continuation
	if c == nil {
		return goalbook.Question{}, resourceapi.NewProblem("AccessDenied", "缺少规划等待点绑定。")
	}
	r.authorizer.mu.RLock()
	now := r.authorizer.nowFn()
	r.authorizer.mu.RUnlock()
	q, ok := g.QuestionAtWait(*c, now)
	if !ok || q.Status != goalbook.QuestionAnswered {
		return goalbook.Question{}, resourceapi.NewProblem("EvidenceUnavailable", "该规划等待点仍未收到有效答复。")
	}
	q, replayed, err := r.goalStore.AdvanceQuestionWait(g.ID, q.ID, *c, "")
	if err != nil {
		return q, mapGoalbookError(err)
	}
	if r.logger != nil {
		var consumedAt any
		if q.Continuation != nil && q.Continuation.ConsumedAt != nil {
			consumedAt = *q.Continuation.ConsumedAt
		}
		r.logger.Info("已核对规划答复消费回执",
			"replayed", replayed,
			"consumed_at", consumedAt,
			"scope", scopedQuestionCommand(c.InvocationID, q.ID),
		)
	}
	return q, nil
}

func sameQuestionContinuationBinding(a, b *goalbook.QuestionContinuation) bool {
	return a != nil && b != nil &&
		a.QuestionWait == b.QuestionWait &&
		a.InvocationID == b.InvocationID &&
		a.OriginalRevision == b.OriginalRevision &&
		a.SuiteID == b.SuiteID &&
		a.SuiteRevision == b.SuiteRevision &&
		a.GrantDigest == b.GrantDigest
}

type planningAnswerPayload struct {
	SelectedIDs []string  `json:"selected_ids"`
	UsedCustom  bool      `json:"used_custom"`
	CustomText  string    `json:"custom_text"`
	Text        string    `json:"text"`
	AnsweredAt  time.Time `json:"answered_at"`
}

type planningAnswerReceipt struct {
	GoalID       string                         `json:"goal_id"`
	QuestionID   string                         `json:"question_id"`
	Question     string                         `json:"question"`
	Kind         goalbook.QuestionKind          `json:"kind"`
	Status       goalbook.QuestionStatus        `json:"status"`
	Answer       *planningAnswerPayload         `json:"answer"`
	Continuation *goalbook.QuestionContinuation `json:"continuation"`
}

func (r *Runtime) ReadPlanningAnswer(ctx context.Context, expected goalbook.Question) (goalbook.Question, error) {
	c := r.authorizer.continuation
	if c == nil || expected.Continuation == nil || expected.Answer == nil {
		return goalbook.Question{}, resourceapi.NewProblem("AccessDenied", "缺少规划等待点绑定。")
	}
	if r.authorizer.snap.GoalID != expected.GoalID || !sameQuestionContinuationBinding(expected.Continuation, c) {
		return goalbook.Question{}, resourceapi.NewProblem("AccessDenied", "规划等待点绑定不匹配。")
	}
	invalid := resourceapi.NewProblem("RevisionConflict", "规划答案回执无效。")
	if expected.Status != goalbook.QuestionAnswered || expected.Answer.Canceled ||
		expected.SpecRevision != r.authorizer.snap.SpecRevision ||
		expected.GoalRevision+1 != r.authorizer.snap.GoalRevision {
		return goalbook.Question{}, invalid
	}
	unavailable := resourceapi.NewProblem("DependencyUnavailable", "规划答案服务当前不可用。")
	server, err := r.StdioServer()
	if err != nil {
		return goalbook.Question{}, unavailable
	}
	ct, st := mcp.NewInMemoryTransports()
	srv, err := server.Connect(ctx, st, nil)
	if err != nil {
		return goalbook.Question{}, unavailable
	}
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "teda-planning", Version: "1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		return goalbook.Question{}, unavailable
	}
	defer session.Close()
	args := map[string]any{}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: ToolQuestionAnswer, Arguments: args})
	if err != nil {
		return goalbook.Question{}, unavailable
	}
	if result == nil {
		return goalbook.Question{}, invalid
	}
	if result.IsError {
		code := "RevisionConflict"
		if len(result.Content) > 0 {
			if text, ok := result.Content[0].(*mcp.TextContent); ok {
				var p resourceapi.Problem
				if json.Unmarshal([]byte(text.Text), &p) == nil && p.Code != "" {
					code = p.Code
				}
			}
		}
		return goalbook.Question{}, resourceapi.NewProblem(code, "规划答案读取失败。")
	}
	if len(result.Content) != 1 {
		return goalbook.Question{}, invalid
	}
	content, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return goalbook.Question{}, invalid
	}
	var receipt planningAnswerReceipt
	if err := json.Unmarshal([]byte(content.Text), &receipt); err != nil {
		return goalbook.Question{}, invalid
	}
	if receipt.GoalID != expected.GoalID || receipt.QuestionID != expected.ID ||
		receipt.Question != expected.Prompt || receipt.Kind != expected.Kind ||
		receipt.Answer == nil || receipt.Continuation == nil {
		return goalbook.Question{}, invalid
	}
	if expected.Status != goalbook.QuestionAnswered || receipt.Status != goalbook.QuestionAnswered {
		return goalbook.Question{}, invalid
	}
	if !slices.Equal(receipt.Answer.SelectedIDs, expected.Answer.SelectedIDs) ||
		receipt.Answer.UsedCustom != expected.Answer.UsedCustom ||
		receipt.Answer.CustomText != expected.Answer.CustomText ||
		receipt.Answer.Text != expected.Answer.Text ||
		!receipt.Answer.AnsweredAt.Equal(expected.Answer.AnsweredAt) {
		return goalbook.Question{}, invalid
	}
	if !sameQuestionContinuationBinding(receipt.Continuation, expected.Continuation) ||
		receipt.Continuation.ConsumedAt == nil {
		return goalbook.Question{}, invalid
	}
	answer := *expected.Answer
	answer.SelectedIDs = slices.Clone(receipt.Answer.SelectedIDs)
	answer.UsedCustom = receipt.Answer.UsedCustom
	answer.CustomText = receipt.Answer.CustomText
	answer.Text = receipt.Answer.Text
	answer.AnsweredAt = receipt.Answer.AnsweredAt
	out := expected
	out.Answer = &answer
	out.Continuation = receipt.Continuation
	if r.logger != nil {
		r.logger.Info("原规划实例已取回答复",
			"tool", ToolQuestionAnswer,
			"args", len(args),
			"scope", scopedQuestionCommand(c.InvocationID, expected.ID),
			"consumed_at", *receipt.Continuation.ConsumedAt,
		)
	}
	return out, nil
}

// PlanningWorkflow reads the fixed workflow selected for the resumed goal.
func (r *Runtime) PlanningWorkflow(ctx context.Context, b resourceapi.Binding) (map[string]any, error) {
	if r.authorizer.continuation == nil {
		return nil, resourceapi.NewProblem("AccessDenied", "缺少规划等待点绑定。")
	}
	if r.authorizer.snap.SuiteID != builtins.SuiteCodingID {
		return nil, nil
	}
	out, err := r.handleCodingWorkflowInspect(ctx, b, codingWorkflowArgs{})
	if err != nil {
		return nil, err
	}
	data := out.(map[string]any)
	return map[string]any{
		"manifest_digest": data["manifest_digest"], "execute_graph": data["execute_graph"], "verify_graph": data["verify_graph"],
	}, nil
}

// AcknowledgeQuestionResume records that the host has persisted the planner's continuation.
// This is a host operation. MCP callers may only consume the answer.
func (r *Runtime) AcknowledgeQuestionResume(ctx context.Context, questionID, planDigest string) (goalbook.Question, bool, error) {
	c := r.authorizer.continuation
	if c == nil || planDigest == "" {
		return goalbook.Question{}, false, resourceapi.NewProblem("AccessDenied", "没有可恢复的规划等待点。")
	}
	_, g, err := r.authorizer.verifyLive(ctx)
	if err != nil {
		return goalbook.Question{}, false, err
	}
	return r.goalStore.AdvanceQuestionWait(g.ID, questionID, *c, planDigest)
}
