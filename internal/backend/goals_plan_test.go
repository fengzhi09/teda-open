package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/codingsop"
	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/l3model"
	"teda/internal/resource"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestGoalPlanningQuestionRestartsOnOriginalProject(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	seen := make(chan string, 3)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Messages []l3model.Message }
		_ = json.NewDecoder(r.Body).Decode(&input)
		var text strings.Builder
		for _, message := range input.Messages {
			text.WriteString(message.Content)
		}
		seen <- text.String()
		content, _ := json.Marshal("请先确定首轮支持范围。\n\n【TEDA_DRAFT_QUESTION】\n" +
			`{"kind":"text","prompt":"首轮需要覆盖哪些设备？","purpose":"确定原型范围"}`)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", content)
	}))
	defer model.Close()

	root := t.TempDir()
	const token = "test-goal-planning-token"
	newProjectConfig := func() Config {
		ws := t.TempDir()
		return Config{
			Workspace: ws, StateDir: root, Token: token, ChatGoalAdviser: true,
			BudgetSettingsPath: filepath.Join(ws, "budget.json"),
			L3: &l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{
				BaseURL: model.URL + "/v1", Model: "planning-test", APIKey: "synthetic",
			}},
		}
	}
	open := func(cfg Config) (*Service, *uiclient.Client, func()) {
		t.Helper()
		svc, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(svc.Handler(HandlerOptions{}))
		closeAll := func() { server.Close(); svc.Close() }
		t.Cleanup(closeAll)
		cli, err := uiclient.New(uiclient.Config{URL: server.URL, Token: token, InstanceID: svc.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}
		return svc, cli, closeAll
	}
	insert := func(s *Service, objective string) goalbook.Goal {
		t.Helper()
		st, prob := s.openBoardStore()
		if prob != nil {
			t.Fatal(prob)
		}
		topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: objective})
		if err != nil {
			t.Fatal(err)
		}
		g, _, err := st.CreateGoal(goalbook.CreateGoalInput{ID: "game", TopicID: topic.ID, Title: "原型", Objective: objective,
			Suite:          &goalbook.SuiteBinding{SuiteID: builtins.SuiteCodingID, SuiteRevision: "1"},
			RequiredChecks: []goalcheck.RequiredCheck{{ID: "check", Label: "已确认验收分项", Scope: objective, VerifierRef: "verify"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	ask := func(s *Service, cli *uiclient.Client, g goalbook.Goal, command string) *uiprotocol.BoardQuestion {
		t.Helper()
		var chat uiprotocol.ChatOut
		in := uiprotocol.ChatSendArgs{
			ExpectedBackendInstanceID: s.InstanceID(), AgentRef: uiprotocol.ChatAgentRefL3Model,
			Text: "请规划当前目标", CommandID: command, GoalID: g.ID, ExpectedGoalRevision: g.Revision,
			SupportsDraftQuestion: true, SupportsDataDisplay: true, PlanInGoal: true,
		}
		if err := cli.Call(ctx, uiprotocol.FuncChatSend, in, &chat); err != nil {
			t.Fatal(err)
		}
		if chat.Budget != nil && chat.Budget.ApprovalID != "" {
			in.BudgetApproval = chat.Budget.ApprovalID
			if err := cli.Call(ctx, uiprotocol.FuncChatSend, in, &chat); err != nil {
				t.Fatal(err)
			}
		}
		waitChatStage(t, cli, chat.ConversationRef)
		var board uiprotocol.BoardOut
		if err := cli.Call(ctx, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{GoalID: g.ID}, &board); err != nil {
			t.Fatal(err)
		}
		if len(board.Goals) != 1 || board.Goals[0].PlanQuestion == nil {
			_ = cli.Call(ctx, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{ConversationRef: chat.ConversationRef}, &chat)
			t.Fatalf("缺少原目标规划问题，board=%+v chat=%+v", board, chat)
		}
		return board.Goals[0].PlanQuestion
	}

	cfgA := newProjectConfig()
	svcA, clientA, closeA := open(cfgA)
	svcB, clientB, _ := open(newProjectConfig())
	a := insert(svcA, "A-private-scope Apple、鸿蒙、安卓")
	b := insert(svcB, "B-private-scope 漏过检查点不算一圈")
	qA := ask(svcA, clientA, a, "plan")
	qB := ask(svcB, clientB, b, "plan")
	if qA.ID == qB.ID || qA.ExpiresAt != nil || qA.PlanWait == nil || qB.PlanWait == nil || qA.PlanWait.DelegationID == qB.PlanWait.DelegationID {
		t.Fatal("原问题不得归入另一工程")
	}
	for i, want := range []string{a.Objective, b.Objective} {
		other := []string{b.Objective, a.Objective}[i]
		got := <-seen
		if !strings.Contains(got, want) || !strings.Contains(got, "已确认验收分项") || strings.Contains(got, other) || strings.Contains(got, "teda-display") {
			t.Fatalf("目标上下文串扰：%q", got)
		}
	}
	answer := uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: svcB.InstanceID(), CommandID: "answer", Action: uiprotocol.BoardActionAnswerQuestion,
		GoalID: a.ID, ExpectedRevision: qA.GoalRevision, QuestionID: qA.ID, QuestionRevision: qA.QuestionRevision, Text: "首轮只验证 iPhone。",
	}
	var board uiprotocol.BoardOut
	if err := clientB.Call(ctx, uiprotocol.FuncBoardApply, answer, &board); err == nil {
		t.Fatal("B 不得代答 A")
	}
	answerB := answer
	answerB.QuestionID, answerB.QuestionRevision, answerB.ExpectedRevision = qB.ID, qB.QuestionRevision, qB.GoalRevision
	answerB.Text = "完整通过检查点才计圈。"
	if err := clientB.Call(ctx, uiprotocol.FuncBoardApply, answerB, &board); err != nil {
		t.Fatal(err)
	}
	var planB uiprotocol.GoalsPlanResumeOut
	if err := clientB.Call(ctx, uiprotocol.FuncGoalsPlanResume, uiprotocol.GoalsPlanResumeArgs{
		ExpectedBackendInstanceID: svcB.InstanceID(), GoalID: b.ID, QuestionID: qB.ID, QuestionRevision: qB.QuestionRevision,
	}, &planB); err != nil || planB.Answer.Text != answerB.Text || planB.Goal.Objective != b.Objective {
		t.Fatalf("B 等待时应能独立完成自己的规划：%+v，%v", planB, err)
	}
	closeA()
	cfgA.BoardOptions = []goalbook.Option{goalbook.WithClock(func() time.Time { return time.Now().Add(time.Hour) })}
	svcA, clientA, _ = open(cfgA)
	answer.ExpectedBackendInstanceID = svcA.InstanceID()
	for i := 0; i < 2; i++ {
		if err := clientA.Call(ctx, uiprotocol.FuncBoardApply, answer, &board); err != nil {
			t.Fatal(err)
		}
		if board.Receipt == nil || board.Receipt.Replayed != (i == 1) {
			t.Fatalf("答复幂等回执错误：%+v", board.Receipt)
		}
	}
	resume := uiprotocol.GoalsPlanResumeArgs{
		ExpectedBackendInstanceID: svcA.InstanceID(), GoalID: a.ID, QuestionID: qA.ID, QuestionRevision: qA.QuestionRevision,
	}
	var plan uiprotocol.GoalsPlanResumeOut
	if err := clientA.Call(ctx, uiprotocol.FuncGoalsPlanResume, resume, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Answer.Text != answer.Text || len(plan.RequiredChecks) != 1 || plan.PlanDigest == "" || len(plan.Workflow) == 0 || (plan.GoalID != a.ID || plan.SpecRevision != a.SpecRevision || plan.Wait.OriginalRevision != a.Revision) || plan.Replayed || plan.ResumedAt == "" || plan.ConsumedAt == "" {
		t.Fatalf("结果没有回到原规划：%+v", plan)
	}
	var replay uiprotocol.GoalsPlanResumeOut
	if err := clientA.Call(ctx, uiprotocol.FuncGoalsPlanResume, resume, &replay); err != nil || !replay.Replayed ||
		(replay.ResumedAt != plan.ResumedAt || replay.ConsumedAt != plan.ConsumedAt || replay.Wait != plan.Wait || replay.PlanDigest != plan.PlanDigest) {
		t.Fatalf("重复恢复改变回执：%+v，%v", replay, err)
	}
	st, _ := svcA.openBoardStore()
	final, err := st.GetGoal(a.ID)
	if err != nil || len(final.Approvals) != 0 || len(final.TaskLinks) != 0 || len(final.Runs) != 0 || final.Objective != a.Objective {
		t.Fatalf("普通答复越过了规划范围：%+v，%v", final, err)
	}
	cat, err := builtins.Open(ctx, svcA.boardBuiltinsResourceDir(), svcA.boardWorkspaceID())
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	_, err = cat.Service().RevokeAccess(ctx, resource.Caller{Role: resource.RoleAdmin, WorkspaceID: svcA.boardWorkspaceID()},
		resource.GrantRequest{WorkspaceID: svcA.boardWorkspaceID(), Source: builtins.SourceBuiltin, PackageID: builtins.PackageCodingID})
	if err != nil {
		t.Fatal(err)
	}
	if err := clientA.Call(ctx, uiprotocol.FuncGoalsPlanResume, resume, &replay); err == nil {
		t.Fatal("撤权后不得恢复或重放旧规划")
	}
	_, err = cat.Service().GrantAccess(ctx, resource.Caller{Role: resource.RoleAdmin, WorkspaceID: svcA.boardWorkspaceID()},
		resource.GrantRequest{WorkspaceID: svcA.boardWorkspaceID(), Source: builtins.SourceBuiltin, PackageID: builtins.PackageCodingID})
	if err != nil {
		t.Fatal(err)
	}
	if err := clientA.Call(ctx, uiprotocol.FuncGoalsPlanResume, resume, &replay); err == nil {
		t.Fatal("重新授权不得复活旧代次的规划")
	}
	later := "B 更改后的目标范围"
	storeB, _ := svcB.openBoardStore()
	currentB, err := storeB.GetGoal(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	qB = ask(svcB, clientB, currentB, "stale-plan")
	currentB, err = storeB.GetGoal(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := storeB.UpdateGoal(goalbook.UpdateGoalInput{GoalID: b.ID, Objective: &later, CommandMeta: goalbook.CommandMeta{ExpectedRevision: currentB.Revision}}); err != nil {
		t.Fatal(err)
	}
	answer.ExpectedBackendInstanceID = svcB.InstanceID()
	answer.CommandID = "stale-answer"
	answer.QuestionID = qB.ID
	answer.QuestionRevision = qB.QuestionRevision
	answer.ExpectedRevision = currentB.Revision + 1
	if err := clientB.Call(ctx, uiprotocol.FuncBoardApply, answer, &board); err == nil {
		t.Fatal("修改原目标修订后不得接收迟到答复")
	}
}

func TestConfirmedGoalPlanningAnswerIsRecalledByL2(t *testing.T) {
	for _, mode := range []string{"current", "revoked", "omitted"} {
		t.Run(mode, func(t *testing.T) {
			env := newRichCodingGoalsEnv(t, watchTestExecute)
			configureWatchVerifier(t, env)
			prompts := make(chan codingsop.RenderedPrompt, 1)
			env.planModel = func(ctx context.Context, p codingsop.RenderedPrompt) (string, error) {
				prompts <- p
				return codingFixturePlan(ctx, p)
			}
			b := env.start(t, env.rtDir)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			st, prob := b.svc.openBoardStore()
			if prob != nil {
				t.Fatal(prob)
			}
			topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "工程游戏"})
			if err != nil {
				t.Fatal(err)
			}
			const accepted = "PRIVATE-首轮验证 iPhone A-accepted-scope。"
			confirm := func(label string) (goalbook.Goal, *goalbook.Question, uiprotocol.GoalsStartArgs, uiprotocol.GoalsPlanResumeOut) {
				g, _, err := st.CreateGoal(goalbook.CreateGoalInput{
					TopicID: topic.ID, Initial: goalbook.GoalActive, Title: "工程原型", Objective: "保持所有平台目标",
					Suite: &goalbook.SuiteBinding{SuiteID: builtins.SuiteCodingID, SuiteRevision: "1"},
				})
				if err != nil {
					t.Fatal(err)
				}
				turn, prob := b.svc.prepareGoalPlanning(ctx, uiprotocol.ChatSendArgs{
					GoalID: g.ID, ExpectedGoalRevision: g.Revision, CommandID: "prepare-authorized-scope-" + label,
				})
				if prob != nil {
					t.Fatal(prob)
				}
				if err := turn.AskUser(ctx, goalbook.QuestionSpec{Kind: goalbook.QuestionText, Prompt: "首轮验证哪些设备？", Purpose: "确定范围", MinLength: 8}); err != nil {
					t.Fatal(err)
				}
				current, err := st.GetGoal(g.ID)
				if err != nil || current.PendingQuestion == nil || current.PendingQuestion.MinLength != 8 {
					t.Fatalf("缺少原题或其答复校验条件：%+v，%v", current, err)
				}
				q := current.PendingQuestion
				callOK[uiprotocol.BoardOut](t, b.cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
					ExpectedBackendInstanceID: b.svc.InstanceID(), CommandID: "scope-reply-" + label, GoalID: g.ID, ExpectedRevision: current.Revision,
					Action: uiprotocol.BoardActionAnswerQuestion, QuestionID: q.ID, QuestionRevision: q.QuestionRevision, Text: accepted,
				})
				plan := callOK[uiprotocol.GoalsPlanResumeOut](t, b.cli, uiprotocol.FuncGoalsPlanResume, uiprotocol.GoalsPlanResumeArgs{
					ExpectedBackendInstanceID: b.svc.InstanceID(), GoalID: g.ID, QuestionID: q.ID, QuestionRevision: q.QuestionRevision,
				})
				start := baseCodingStartArgs(b.svc.InstanceID(), "confirm-resumed-scope-"+label)
				start.TopicTitle, start.TopicSummary = "", ""
				start.GoalID, start.ExpectedGoalRevision = g.ID, plan.GoalRevision
				start.Draft = plan.Goal
				return g, q, start, plan
			}
			g, q, start, plan := confirm("incident")
			var started uiprotocol.GoalsStartOut
			if err := b.cli.Call(ctx, uiprotocol.FuncGoalsStart, start, &started); err == nil {
				t.Fatal("没有明确确认本次规划摘要时不得把答复交给 L2")
			}
			start.ConfirmedPlanDigest = plan.PlanDigest
			if mode == "revoked" {
				cat, err := builtins.Open(ctx, b.svc.boardBuiltinsResourceDir(), b.svc.boardWorkspaceID())
				if err != nil {
					t.Fatal(err)
				}
				defer cat.Close()
				admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: b.svc.boardWorkspaceID()}
				req := resource.GrantRequest{WorkspaceID: b.svc.boardWorkspaceID(), Source: builtins.SourceBuiltin, PackageID: builtins.PackageCodingID}
				if _, err := cat.Service().RevokeAccess(ctx, admin, req); err != nil {
					t.Fatal(err)
				}
				if _, err := cat.Service().GrantAccess(ctx, admin, req); err != nil {
					t.Fatal(err)
				}
				if err := b.cli.Call(ctx, uiprotocol.FuncGoalsStart, start, &started); err == nil || listTasksCount(t, b.cli) != 0 {
					t.Fatal("撤权并重新授权后不得复用旧答复或创建任务")
				}
				select {
				case got := <-prompts:
					t.Fatalf("L2 收到了已撤权的规划来源：%s", got.User)
				default:
				}
				return
			}

			var watch *deviationWatch
			var control uiprotocol.TaskDetailOut
			if mode == "omitted" {
				watch = newDeviationWatch(t, b, "恢复同一已授权答复的正文，比较规划输入", false)
				_, _, controlStart, controlPlan := confirm("control")
				controlStart.ConfirmedPlanDigest = controlPlan.PlanDigest
				controlRun := callOK[uiprotocol.GoalsStartOut](t, b.cli, uiprotocol.FuncGoalsStart, controlStart)
				if controlRun.Task == nil {
					t.Fatal("missing control task")
				}
				select {
				case p := <-prompts:
					if !strings.Contains(p.User, accepted) {
						t.Fatal("control planner did not receive confirmed answer")
					}
				case <-ctx.Done():
					t.Fatal("control plan did not receive the accepted input")
				}
				controlID := controlRun.Task.TaskID
				approveCodingPermission(t, b.cli, b.svc, controlID, "approve-confirmed-control", waitOpenCodingPermission(t, b.svc, controlID))
				control = waitCodingTaskState(t, b.cli, controlID, func(d uiprotocol.TaskDetailOut) bool {
					return d.Stage == string(taskruntime.StageSucceeded)
				})
				b.rt.SetPlanningAnswerResolver(func(ctx context.Context, spec runmodel.RunSpec) (codingsop.RuleItem, error) {
					answer, err := b.svc.resolveTaskPlanningAnswer(ctx, spec)
					answer.Text = ""
					return answer, err
				})
			}

			if err := b.cli.Call(ctx, uiprotocol.FuncGoalsStart, start, &started); err != nil {
				t.Fatal(err)
			}
			if started.GoalCreated || started.GoalID != g.ID || started.Task == nil {
				t.Fatalf("正式启动没有使用原目标：%+v", started)
			}
			if mode == "omitted" {
				incident := waitCodingTaskState(t, b.cli, started.Task.TaskID, func(d uiprotocol.TaskDetailOut) bool {
					return d.Stage == string(taskruntime.StageFailed)
				})
				if incident.Failure == nil || incident.Failure.Kind != string(taskruntime.FailureRequirementMissing) || incident.CodingSOP.PlanDigest != "" {
					t.Fatalf("required input was not blocked before planning: %+v", incident)
				}
				select {
				case p := <-prompts:
					t.Fatalf("planner received incomplete requirement: %s", p.User)
				default:
				}
				watch.check(incident, control, "confirmed_requirement_missing", "brief", true)
				return
			}

			select {
			case p := <-prompts:
				if !strings.Contains(p.User, accepted) || !strings.Contains(p.User, fmt.Sprintf("goalbook:%s/%s@%d", g.ID, q.ID, q.QuestionRevision)) ||
					!strings.Contains(p.User, formatCodingGoalRevision(plan.GoalRevision, g.SpecRevision)) || !strings.Contains(p.User, g.Objective) {
					t.Fatalf("L2 未收到原目标绑定的答复和来源：%s", p.User)
				}
			case <-ctx.Done():
				t.Fatal("未收到 L2 的实际计划输入")
			}
		})
	}
}
