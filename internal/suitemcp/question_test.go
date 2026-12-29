package suitemcp_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/resourceapi"
	"teda/internal/suitemcp"
)

func openQuestionRuntime(t *testing.T, ctx context.Context, fx *fixture) (*suitemcp.Runtime, string, string) {
	t.Helper()
	token := genToken(t)
	current, err := fx.goalStore.GetGoal(fx.presaleGoal.ID)
	if err != nil {
		t.Fatal(err)
	}
	binding := filepath.Join(t.TempDir(), "question-binding.json")
	writeBindingFile(t, binding, suitemcp.ActiveBinding{
		Workspace:       fx.wsDir,
		GoalID:          fx.presaleGoal.ID,
		GoalRevision:    current.Revision,
		SpecRevision:    current.SpecRevision,
		SuiteID:         builtins.SuiteCustomerServiceID,
		SuiteRevision:   "2",
		PackageRevision: 2,
		InvocationID:    "question-instance",
		StoreID:         "store-question",
	})
	rt, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceDir: fx.wsDir,
		StateDir:     fx.stateDir,
		BindingFile:  binding,
		Token:        token,
		Logger:       discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt, token, binding
}

func askQuestion(t *testing.T, ctx context.Context, session *mcp.ClientSession, commandID string) resourceapi.AskUserOutput {
	t.Helper()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: resourceapi.ToolAskUser,
		Arguments: resourceapi.AskUserInput{
			Question:  "顾客可接受的最高预算是多少？",
			CommandID: commandID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return decodeToolJSON[resourceapi.AskUserOutput](t, res)
}

func TestQuestionAnswer_ExactLifecycleAndInstanceIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fx := newFixture(t)
	rt, token, binding := openQuestionRuntime(t, ctx, fx)
	clients := connectBothTransports(t, ctx, rt, token)

	before, err := clients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
	if err != nil {
		t.Fatal(err)
	}
	if p := decodeToolProblem(t, before); p.Code != "EvidenceUnavailable" {
		t.Fatalf("提问前不应取得答案，实际 %+v", p)
	}

	ask := askQuestion(t, ctx, clients.stdioSess, "exact-question")
	if ask.QuestionID == "" || ask.GoalRevision != fx.presaleGoal.Revision+1 {
		t.Fatalf("提问回执异常: %+v", ask)
	}
	if _, err := fx.goalStore.GetGoal(fx.presaleGoal.ID); err != nil {
		t.Fatal(err)
	}
	answered, _, err := fx.goalStore.Answer(ctx, goalbook.AnswerInput{
		GoalID:     fx.presaleGoal.ID,
		QuestionID: ask.QuestionID,
		Text:       "300 元以内",
		Actor:      "private-board-actor",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, session := range []*mcp.ClientSession{clients.stdioSess, clients.httpSess} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
		if err != nil {
			t.Fatal(err)
		}
		out := decodeToolJSON[map[string]any](t, res)
		answer := out["answer"].(map[string]any)
		if out["question_id"] != ask.QuestionID || answer["text"] != "300 元以内" || out["read_only"] != true {
			t.Fatalf("答案取回异常: %+v", out)
		}
		if _, exists := out["actor"]; exists {
			t.Fatalf("答案工具不应泄露看板私有操作者字段: %+v", out)
		}
		rules, err := session.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolPresalesRules})
		if err != nil {
			t.Fatal(err)
		}
		if rules.IsError {
			t.Fatalf("答复后原只读工具不可用: %+v", decodeToolProblem(t, rules))
		}
	}

	writeBindingFile(t, binding, suitemcp.ActiveBinding{
		Workspace: fx.wsDir, GoalID: fx.presaleGoal.ID, GoalRevision: answered.Revision,
		SpecRevision: answered.SpecRevision, SuiteID: builtins.SuiteCustomerServiceID,
		SuiteRevision: "2", PackageRevision: 2, InvocationID: "question-instance", StoreID: "store-question",
	})
	refreshed, err := clients.httpSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
	if err != nil {
		t.Fatal(err)
	}
	decodeToolJSON[map[string]any](t, refreshed)

	other, otherToken, _ := openQuestionRuntime(t, ctx, fx)
	otherClients := connectBothTransports(t, ctx, other, otherToken)
	otherRes, err := otherClients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
	if err != nil {
		t.Fatal(err)
	}
	if p := decodeToolProblem(t, otherRes); p.Code != "EvidenceUnavailable" {
		t.Fatalf("其它实例不应读到本实例答案: %+v", p)
	}

	for _, args := range []map[string]any{{"question_id": ask.QuestionID}, {"path": "/private"}, {"kind": "secret"}} {
		res, err := clients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer, Arguments: args})
		if err == nil && !res.IsError {
			t.Fatalf("答案工具越界参数 %v 应被拒绝，实际 %+v", args, res)
		}
	}

	replay := askQuestion(t, ctx, clients.httpSess, "exact-question")
	if !replay.Replayed || replay.QuestionID != ask.QuestionID {
		t.Fatalf("原提问重放不应改变问题: %+v", replay)
	}
	afterReplay, err := clients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
	if err != nil {
		t.Fatal(err)
	}
	decodeToolJSON[map[string]any](t, afterReplay)
}

func TestQuestionAnswer_DoesNotAdvanceUnrelatedChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, context.Context, *fixture, goalbook.Goal)
	}{
		{"cancel", func(t *testing.T, ctx context.Context, fx *fixture, g goalbook.Goal) {
			_, _, err := fx.goalStore.Answer(ctx, goalbook.AnswerInput{GoalID: g.ID, QuestionID: g.PendingQuestion.ID, Canceled: true})
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"replace", func(t *testing.T, _ context.Context, fx *fixture, g goalbook.Goal) {
			_, _, err := fx.goalStore.Ask(goalbook.AskInput{
				GoalID: g.ID, ReplacePending: true, QuestionSpec: goalbook.QuestionSpec{Kind: goalbook.QuestionText, Prompt: "替换问题"},
			})
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"other_revision_before_answer", func(t *testing.T, ctx context.Context, fx *fixture, g goalbook.Goal) {
			_, _, err := fx.goalStore.UpdateGoal(goalbook.UpdateGoalInput{GoalID: g.ID, AppendNote: "夹带修改"})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = fx.goalStore.Answer(ctx, goalbook.AnswerInput{GoalID: g.ID, QuestionID: g.PendingQuestion.ID, Text: "预算答复"})
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"other_revision_after_answer", func(t *testing.T, ctx context.Context, fx *fixture, g goalbook.Goal) {
			_, _, err := fx.goalStore.Answer(ctx, goalbook.AnswerInput{GoalID: g.ID, QuestionID: g.PendingQuestion.ID, Text: "预算答复"})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = fx.goalStore.UpdateGoal(goalbook.UpdateGoalInput{GoalID: g.ID, AppendNote: "答复后的额外修改"})
			if err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			rt, token, _ := openQuestionRuntime(t, ctx, fx)
			clients := connectBothTransports(t, ctx, rt, token)
			ask := askQuestion(t, ctx, clients.stdioSess, "case-"+tc.name)
			g, err := fx.goalStore.GetGoal(fx.presaleGoal.ID)
			if err != nil || g.PendingQuestion == nil || g.PendingQuestion.ID != ask.QuestionID {
				t.Fatalf("提问状态异常: goal=%+v err=%v", g, err)
			}
			tc.mutate(t, ctx, fx, g)
			for _, session := range []*mcp.ClientSession{clients.stdioSess, clients.httpSess} {
				res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
				if err != nil {
					continue
				}
				if p := decodeToolProblem(t, res); p.Code != "RevisionConflict" && p.Code != "AccessDenied" && p.Code != "EvidenceUnavailable" {
					t.Fatalf("非本次普通答复不应推进授权，实际 %+v", p)
				}
			}
		})
	}
}

func TestQuestionAnswer_DoesNotAdoptExternalQuestionOrSurviveRevoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fx := newFixture(t)
	rt, token, _ := openQuestionRuntime(t, ctx, fx)
	clients := connectBothTransports(t, ctx, rt, token)

	external, _, err := fx.goalStore.Ask(goalbook.AskInput{
		GoalID: fx.presaleGoal.ID, QuestionSpec: goalbook.QuestionSpec{Kind: goalbook.QuestionText, Prompt: "其它宿主的问题"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = fx.goalStore.Answer(ctx, goalbook.AnswerInput{
		GoalID: fx.presaleGoal.ID, QuestionID: external.PendingQuestion.ID, Text: "其它宿主的答案",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := clients.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
	if err != nil {
		t.Fatal(err)
	}
	if p := decodeToolProblem(t, res); p.Code != "RevisionConflict" {
		t.Fatalf("不应接纳非本实例问题的答案，实际 %+v", p)
	}

	fx2 := newFixture(t)
	rt2, token2, _ := openQuestionRuntime(t, ctx, fx2)
	clients2 := connectBothTransports(t, ctx, rt2, token2)
	ask := askQuestion(t, ctx, clients2.stdioSess, "revoke-after-answer")
	if _, _, err := fx2.goalStore.Answer(ctx, goalbook.AnswerInput{
		GoalID: fx2.presaleGoal.ID, QuestionID: ask.QuestionID, Text: "答复后撤权",
	}); err != nil {
		t.Fatal(err)
	}
	rt2.Authorizer().Revoke()
	revoked, err := clients2.httpSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
	if err == nil {
		t.Fatalf("撤权后 HTTP 不应继续取回答案: %+v", revoked)
	}

	fx3 := newFixture(t)
	rt3, token3, _ := openQuestionRuntime(t, ctx, fx3)
	clients3 := connectBothTransports(t, ctx, rt3, token3)
	ask3 := askQuestion(t, ctx, clients3.stdioSess, "package-after-answer")
	if _, _, err := fx3.goalStore.Answer(ctx, goalbook.AnswerInput{
		GoalID: fx3.presaleGoal.ID, QuestionID: ask3.QuestionID, Text: "答复后撤包",
	}); err != nil {
		t.Fatal(err)
	}
	resSvc, err := resource.Open(resource.Config{RootDir: suitemcp.BuiltinsDir(fx3.stateDir)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resSvc.Close() }()
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: fx3.wsID}
	if _, err := resSvc.RevokeAccess(ctx, admin, resource.GrantRequest{
		WorkspaceID: fx3.wsID, Source: builtins.SourceBuiltin, PackageID: builtins.PackageCustomerService,
	}); err != nil {
		t.Fatal(err)
	}
	denied, err := clients3.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer})
	if err != nil {
		t.Fatal(err)
	}
	if p := decodeToolProblem(t, denied); p.Code != "AccessDenied" {
		t.Fatalf("资源包撤权后不应取回答案: %+v", p)
	}
}

func TestManagedPlanningQuestionAnswerToolRestarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fx := newFixture(t)
	g, err := fx.goalStore.GetGoal(fx.presaleGoal.ID)
	if err != nil {
		t.Fatal(err)
	}
	workspaceID, err := suitemcp.WorkspaceID(fx.wsDir)
	if err != nil {
		t.Fatal(err)
	}
	binding := filepath.Join(t.TempDir(), "planning-binding.json")
	writeBindingFile(t, binding, suitemcp.ActiveBinding{
		Workspace: fx.wsDir, WorkspaceID: workspaceID, GoalID: g.ID, GoalRevision: g.Revision, SpecRevision: g.SpecRevision,
		SuiteID: g.Suite.SuiteID, SuiteRevision: g.Suite.SuiteRevision, InvocationID: "planning-original",
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
		QuestionWait: &goalbook.QuestionWait{DomainID: "retail", DelegationID: "plan", WaitPoint: "scope", GrantID: "initial"},
	})
	open := func() (*suitemcp.Runtime, string) {
		t.Helper()
		token := genToken(t)
		rt, err := suitemcp.Open(ctx, suitemcp.Config{
			WorkspaceDir: fx.wsDir, StateDir: fx.stateDir, BindingFile: binding, Token: token, Logger: discardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		return rt, token
	}
	rt, token := open()
	old := connectBothTransports(t, ctx, rt, token)
	q := askQuestion(t, ctx, old.stdioSess, "plan-question")
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	_, _, err = fx.goalStore.Answer(ctx, goalbook.AnswerInput{
		CommandMeta: goalbook.CommandMeta{ExpectedRevision: q.GoalRevision}, GoalID: g.ID,
		QuestionID: q.QuestionID, QuestionRevision: 1, Text: "500 元",
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, token = open()
	current := connectBothTransports(t, ctx, rt, token)
	type answerOut struct {
		QuestionID   string                        `json:"question_id"`
		Continuation goalbook.QuestionContinuation `json:"continuation"`
	}
	res, err := current.httpSess.CallTool(ctx, &mcp.CallToolParams{Name: suitemcp.ToolQuestionAnswer, Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	answer := decodeToolJSON[answerOut](t, res)
	if answer.QuestionID != q.QuestionID || answer.Continuation.OriginalRevision != g.Revision ||
		answer.Continuation.ConsumedAt == nil || answer.Continuation.ResumedAt != nil {
		t.Fatalf("重启后的取答回执不正确：%+v", answer)
	}
	if _, replay, err := rt.AcknowledgeQuestionResume(ctx, q.QuestionID, "plan-digest"); err != nil || replay {
		t.Fatalf("无法首次确认规划继续：replayed=%v err=%v", replay, err)
	}
	if _, replay, err := rt.AcknowledgeQuestionResume(ctx, q.QuestionID, "plan-digest"); err != nil || !replay {
		t.Fatalf("重复确认应只重放：replayed=%v err=%v", replay, err)
	}
}
