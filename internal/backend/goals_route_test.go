package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"teda/internal/decision"
	"teda/internal/goalbook"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

type goalRouteUnavailable struct{}

func (goalRouteUnavailable) Propose(context.Context, decision.Input) (decision.Result, error) {
	return decision.Result{}, decision.ErrUnavailable
}
func (goalRouteUnavailable) Close() {}

func TestGoalRouteAndChatKeepOneGoalAndOneTurn(t *testing.T) {
	stack := &fakeStack{}
	rt, err := taskruntime.New(taskruntime.Config{Dir: filepath.Join(t.TempDir(), "tasks"), Executor: stack, Preparer: stack, Verifier: stack})
	if err != nil {
		t.Fatal(err)
	}
	server, _, _, promptLog := newActionOfferChatServer(t, func(c *Config) {
		c.Tasks = &TasksConfig{Runtime: rt}
		c.BudgetSettingsPath = filepath.Join(t.TempDir(), "budget.json")
	})
	svc := server.service
	svc.decisionTestCaller = goalRouteUnavailable{}
	store, p := svc.openBoardStore()
	if p != nil {
		t.Fatal(p)
	}
	topic, _, err := store.CreateTopic(goalbook.CreateTopicInput{Title: "太空飞车"})
	if err != nil {
		t.Fatal(err)
	}
	lap, _, err := store.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "太空飞车", Objective: "计圈的唯一标记：先通过两个检查点，再正向过线。"})
	if err != nil {
		t.Fatal(err)
	}

	a := uiprotocol.GoalsRouteArgs{
		CommandID: "new-replay", Text: "单独做赛后回放并显示回放进度。", AgentRef: "mcode",
		ExpectedBackendInstanceID: server.instance, ExpectedWorkspaceID: svc.boardWorkspaceID(),
		RouteWindowID: "fixture-window-012345",
	}
	var route = func(in uiprotocol.GoalsRouteArgs) uiprotocol.GoalsRouteOut {
		return callOK[uiprotocol.GoalsRouteOut](t, server.client, uiprotocol.FuncGoalsRoute, in)
	}
	var routeError = func(in uiprotocol.GoalsRouteArgs, code string) {
		t.Helper()
		if err := server.client.Call(t.Context(), uiprotocol.FuncGoalsRoute, in, new(uiprotocol.GoalsRouteOut)); !budgetErrorCode(err, code) {
			t.Fatalf("route error = %v, want %v", err, code)
		}
	}

	question := route(a)
	if question.Action != uiprotocol.GoalRouteAskUser || len(question.Options) != 2 || question.GoalRouteRef != "" {
		t.Fatalf("unavailable model must ask: %+v", question)
	}
	if option := question.Options[0]; option.Label != lap.Title ||
		!strings.Contains(option.Description, uiprotocol.TaskGoalTitle(lap.Objective)) ||
		!strings.Contains(option.Description, lap.ID) {
		t.Fatalf("question hid the existing goal behind the shared project title: %+v", option)
	}
	other := a
	other.Text = "同号不同原话"
	routeError(other, uiprotocol.CodeConflict)
	other = a
	other.ExpectedWorkspaceID = "unrelated-workspace"
	routeError(other, uiprotocol.CodeAccessDenied)
	other = a
	other.ExpectedBackendInstanceID = "unrelated-instance"
	routeError(other, uiprotocol.CodeBackendChanged)

	send := uiprotocol.ChatSendArgs{
		CommandID: a.CommandID, Text: a.Text, AgentRef: a.AgentRef, GoalID: lap.ID,
		ExpectedBackendInstanceID: server.instance,
	}
	var sendError = func(in uiprotocol.ChatSendArgs, code string) {
		t.Helper()
		if err := server.client.Call(t.Context(), uiprotocol.FuncChatSend, in, new(uiprotocol.ChatOut)); !budgetErrorCode(err, code) {
			t.Fatalf("send error = %v, want %v", err, code)
		}
	}
	sendError(send, uiprotocol.CodeAccessDenied)

	chooseNew := a
	chooseNew.QuestionID, chooseNew.OptionID = question.QuestionID, "new"
	other = chooseNew
	other.RouteWindowID = "fixture-window-987654"
	routeError(other, uiprotocol.CodeAccessDenied)

	const retries = 6
	type routeResult struct {
		out uiprotocol.GoalsRouteOut
		err error
	}
	results := make(chan routeResult, retries)
	var wg sync.WaitGroup
	for range retries {
		wg.Go(func() {
			var out uiprotocol.GoalsRouteOut
			err := server.client.Call(t.Context(), uiprotocol.FuncGoalsRoute, chooseNew, &out)
			results <- routeResult{out, err}
		})
	}
	wg.Wait()
	close(results)
	var receipt uiprotocol.GoalsRouteOut
	for got := range results {
		if got.err != nil || got.out.Action != uiprotocol.GoalRouteNew || got.out.GoalID == lap.ID || got.out.GoalRouteRef == "" {
			t.Fatalf("new route failed: %+v", got)
		}
		if receipt.GoalRouteRef != "" && receipt.GoalRouteRef != got.out.GoalRouteRef {
			t.Fatalf("concurrent duplicate produced a different receipt")
		}
		receipt = got.out
	}

	goals, err := store.ListGoals(goalbook.GoalFilter{})
	if err != nil || len(goals) != 2 {
		t.Fatalf("expected exactly two goals: %d %v", len(goals), err)
	}
	newGoal, err := store.GetGoal(receipt.GoalID)
	if err != nil || newGoal.Status != goalbook.GoalDraft || newGoal.Objective != a.Text || newGoal.Suite != nil {
		t.Fatalf("new goal not a standalone draft: %+v", newGoal)
	}
	if n := listTasksCount(t, server.client); n != 0 {
		t.Fatalf("route created %d tasks", n)
	}
	other = chooseNew
	other.OptionID = "existing:" + lap.ID
	routeError(other, uiprotocol.CodeConflict)
	if replay := route(a); replay.GoalRouteRef != receipt.GoalRouteRef {
		t.Fatal("lost route response could not be recovered")
	}

	send.GoalRouteRef, send.RouteWindowID = receipt.GoalRouteRef, a.RouteWindowID
	sendError(send, uiprotocol.CodeAccessDenied)
	send.GoalID = newGoal.ID
	edited := send
	edited.Text = "不同原话"
	sendError(edited, uiprotocol.CodeAccessDenied)

	callOK[uiprotocol.BudgetOut](t, server.client, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: server.instance,
		Settings:                  uiprotocol.BudgetSettings{Enabled: true, Currency: "USD", OutputTokens: 100},
	})
	quote := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, send)
	if quote.Budget == nil || quote.ConversationRef != "" || quote.GoalRouteRef != "" {
		t.Fatalf("expected budget without admission: %+v", quote)
	}
	retryQuote := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, send)
	if retryQuote.Budget == nil || retryQuote.Budget.ApprovalID != quote.Budget.ApprovalID {
		t.Fatal("lost budget response did not replay the original approval")
	}
	send.BudgetApproval = quote.Budget.ApprovalID
	wrongWindow := send
	wrongWindow.RouteWindowID = "fixture-window-987654"
	sendError(wrongWindow, uiprotocol.CodeAccessDenied)
	firstTurn := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, send)
	if firstTurn.GoalRouteRef != receipt.GoalRouteRef || firstTurn.LastCommandID != send.CommandID {
		t.Fatalf("admission did not confirm the original route: %+v", firstTurn)
	}
	idle := waitActionChatIdle(t, server, firstTurn.ConversationRef, false, newGoal.ID)
	foreignRead := uiprotocol.ChatGetArgs{ConversationRef: firstTurn.ConversationRef, GoalID: lap.ID}
	if err := server.client.Call(t.Context(), uiprotocol.FuncChatGet, foreignRead, new(uiprotocol.ChatOut)); !budgetErrorCode(err, uiprotocol.CodeAccessDenied) {
		t.Fatalf("another goal could read the routed conversation: %v", err)
	}
	var userMessages int
	for _, entry := range idle.Entries {
		if entry.Kind == "user" && entry.Text == a.Text {
			userMessages++
		}
	}
	if userMessages != 1 {
		t.Fatalf("recorded %d copies of the original request", userMessages)
	}
	sameTurn := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, send)
	if sameTurn.ConversationRef != firstTurn.ConversationRef || sameTurn.LastCommandID != firstTurn.LastCommandID {
		t.Fatal("lost chat send response did not replay original admission")
	}
	prompts := readDQPromptLog(t, promptLog)
	if len(prompts) != 1 || strings.Contains(prompts[0].Text, lap.Objective) || !strings.Contains(prompts[0].Text, a.Text) {
		t.Fatalf("only the replay goal may receive one turn: received %d turns", len(prompts))
	}

	follow := a
	follow.CommandID, follow.Text = "existing-lap", "核对计圈。"
	follow.GoalID, follow.GoalRevision = lap.ID, lap.Revision
	existing := route(follow)
	if existing.Action != uiprotocol.GoalRouteExisting || existing.GoalID != lap.ID {
		t.Fatalf("exact goal selection failed: %+v", existing)
	}
	lapSend := uiprotocol.ChatSendArgs{
		ExpectedBackendInstanceID: server.instance, AgentRef: follow.AgentRef,
		CommandID: follow.CommandID, Text: follow.Text, GoalID: lap.ID,
		GoalRouteRef: existing.GoalRouteRef, RouteWindowID: follow.RouteWindowID, ConversationRef: firstTurn.ConversationRef,
	}
	sendError(lapSend, uiprotocol.CodeAccessDenied)
	if _, _, err := store.UpdateGoal(goalbook.UpdateGoalInput{
		GoalID: lap.ID, CommandMeta: goalbook.CommandMeta{ExpectedRevision: lap.Revision}, AppendNote: "更新现有目标",
	}); err != nil {
		t.Fatal(err)
	}
	lapSend.ConversationRef = ""
	sendError(lapSend, uiprotocol.CodeRevisionMismatch)

	supplement := a
	supplement.CommandID, supplement.Text = "change-replay-time", "回放进度的时间改成毫秒。"
	historical := route(supplement)
	supplement.QuestionID, supplement.OptionID = historical.QuestionID, "existing:"+newGoal.ID
	supplementReceipt := route(supplement)
	supplementTurn := uiprotocol.ChatSendArgs{
		ExpectedBackendInstanceID: server.instance, AgentRef: supplement.AgentRef,
		CommandID: supplement.CommandID, Text: supplement.Text, GoalID: newGoal.ID,
		GoalRouteRef: supplementReceipt.GoalRouteRef, RouteWindowID: supplement.RouteWindowID, ConversationRef: firstTurn.ConversationRef,
	}
	quotedSupplement := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, supplementTurn)
	if quotedSupplement.Budget == nil {
		t.Fatal("wanted a supplementary budget quote")
	}
	supplementTurn.BudgetApproval = quotedSupplement.Budget.ApprovalID
	supplementOut := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, supplementTurn)
	waitActionChatIdle(t, server, supplementOut.ConversationRef, false, newGoal.ID)
	callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, supplementTurn)

	unconfirmed := a
	unconfirmed.CommandID, unconfirmed.Text = "unconfirmed-supplement", "未确认的额外要求只用于测试。"
	unconfirmed.GoalID, unconfirmed.GoalRevision = newGoal.ID, newGoal.Revision
	unconfirmedReceipt := route(unconfirmed)
	pending := supplementTurn
	pending.CommandID, pending.Text, pending.GoalRouteRef = unconfirmed.CommandID, unconfirmed.Text, unconfirmedReceipt.GoalRouteRef
	pending.BudgetApproval = ""
	if result := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, pending); result.Budget == nil {
		t.Fatal("wanted a quote for unmatched input")
	}
	pending.BudgetApproval = supplementTurn.BudgetApproval
	sendError(pending, uiprotocol.CodeConflict)

	activate := uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: server.instance, CommandID: "activate-replay",
		Action: uiprotocol.BoardActionReopenGoal, GoalID: newGoal.ID, ExpectedRevision: newGoal.Revision,
		Reason: "显式继续拟案",
	}
	active := callOK[uiprotocol.BoardOut](t, server.client, uiprotocol.FuncBoardApply, activate)
	if active.Receipt == nil || active.Receipt.TargetID != newGoal.ID || active.Receipt.Revision != newGoal.Revision+1 {
		t.Fatalf("activation receipt does not identify the same goal: %+v", active.Receipt)
	}
	retried := callOK[uiprotocol.BoardOut](t, server.client, uiprotocol.FuncBoardApply, activate)
	if retried.Receipt == nil || !retried.Receipt.Replayed || retried.Receipt.Revision != active.Receipt.Revision {
		t.Fatalf("activation retry must replay the same revision: %+v", retried.Receipt)
	}
	modified := activate
	modified.Reason = "相同命令号带另一项理由"
	if err := server.client.Call(t.Context(), uiprotocol.FuncBoardApply, modified, new(uiprotocol.BoardOut)); !budgetErrorCode(err, uiprotocol.CodeConflict) {
		t.Fatalf("activation accepted an altered replay: %v", err)
	}
	modified = activate
	modified.GoalID = lap.ID
	if err := server.client.Call(t.Context(), uiprotocol.FuncBoardApply, modified, new(uiprotocol.BoardOut)); !budgetErrorCode(err, uiprotocol.CodeConflict) {
		t.Fatalf("activation command moved to another goal: %v", err)
	}
	modified = activate
	modified.CommandID = "activate-again-with-stale-revision"
	if err := server.client.Call(t.Context(), uiprotocol.FuncBoardApply, modified, new(uiprotocol.BoardOut)); !budgetErrorCode(err, uiprotocol.CodeRevisionMismatch) {
		t.Fatalf("activation accepted a stale revision: %v", err)
	}
	modified = activate
	modified.ExpectedBackendInstanceID = "different-instance"
	if err := server.client.Call(t.Context(), uiprotocol.FuncBoardApply, modified, new(uiprotocol.BoardOut)); !budgetErrorCode(err, uiprotocol.CodeBackendChanged) {
		t.Fatalf("activation replay ignored the backend instance: %v", err)
	}
	current, err := store.GetGoal(newGoal.ID)
	if err != nil || current.Status != goalbook.GoalActive || current.Objective != newGoal.Objective ||
		current.Revision != newGoal.Revision+1 || len(current.Runs) != 0 || len(current.Approvals) != 0 {
		t.Fatalf("activation changed the original goal or authorized execution: %+v", current)
	}
	proposal := uiprotocol.ChatSendArgs{
		ExpectedBackendInstanceID: server.instance, AgentRef: a.AgentRef, CommandID: "plan-after-activation",
		Text: "请按已确认的目标拟定方案。", GoalID: newGoal.ID, ProposeGoal: true, ExpectedGoalRevision: current.Revision,
	}
	quotedPlan := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, proposal)
	if quotedPlan.Budget == nil {
		t.Fatal("wanted a proposal budget quote")
	}
	proposal.BudgetApproval = quotedPlan.Budget.ApprovalID
	planned := callOK[uiprotocol.ChatOut](t, server.client, uiprotocol.FuncChatSend, proposal)
	waitActionChatIdle(t, server, planned.ConversationRef, false, newGoal.ID)
	if planned.ConversationRef == supplementOut.ConversationRef {
		t.Fatal("formal proposal reused the original chat")
	}
	prompts = readDQPromptLog(t, promptLog)
	const proposalPrompt = 2
	if len(prompts) != 3 || !strings.Contains(prompts[proposalPrompt].Text, a.Text) ||
		strings.Count(prompts[proposalPrompt].Text, supplement.Text) != 1 || strings.Contains(prompts[proposalPrompt].Text, lap.Objective) ||
		strings.Contains(prompts[proposalPrompt].Text, unconfirmed.Text) {
		t.Fatal("formal proposal did not receive just the original replay objective and the accepted supplement once")
	}
	checkScopedFacts := func(ctx context.Context, goal goalbook.Goal, agent string, wantCount int) {
		t.Helper()
		reused, p := svc.carryGoalRouteSupplements(ctx, goal, agent, goalRoutingOwner(ctx, ""), nil)
		if p != nil || len(reused) != wantCount {
			t.Fatalf("wanted %d scoped supplements, got %d and %+v", wantCount, len(reused), p)
		}
	}
	checkScopedFacts(t.Context(), current, a.AgentRef, 1)
	checkScopedFacts(t.Context(), current, "codex-acp", 0)
	wrongSession := context.WithValue(withClientChannel(t.Context(), "web"), managerChatScopeKey{}, "other-session")
	checkScopedFacts(wrongSession, current, a.AgentRef, 0)
	fakeOtherGoal := current
	fakeOtherGoal.ID = lap.ID
	checkScopedFacts(t.Context(), fakeOtherGoal, a.AgentRef, 0)
	changedObjective := "现在只设计回放进度的整数秒显示。"
	changed, _, err := store.UpdateGoal(goalbook.UpdateGoalInput{
		CommandMeta: goalbook.CommandMeta{ExpectedRevision: current.Revision}, GoalID: current.ID, Objective: &changedObjective,
	})
	if err != nil || changed.SpecRevision == current.SpecRevision {
		t.Fatalf("failed to change goal specification: %v", err)
	}
	checkScopedFacts(t.Context(), changed, a.AgentRef, 0)

	explicit := a
	explicit.CommandID, explicit.NewGoal = "manual-new-goal", true
	created := route(explicit)
	if created.Action != uiprotocol.GoalRouteNew || created.GoalID == "" || route(explicit).GoalID != created.GoalID {
		t.Fatal("explicit new goal retry must return the original goal")
	}
	explicit.NewGoal = false
	routeError(explicit, uiprotocol.CodeConflict)
	explicit.NewGoal, explicit.GoalID, explicit.GoalRevision = true, lap.ID, lap.Revision
	routeError(explicit, uiprotocol.CodeInvalidArgument)
	explicit = chooseNew
	explicit.NewGoal = true
	routeError(explicit, uiprotocol.CodeInvalidArgument)
	if n := listTasksCount(t, server.client); n != 0 {
		t.Fatalf("activation created %d tasks", n)
	}
}

func TestGoalRouteJournalRejectsReuseAcrossInstances(t *testing.T) {
	state, workspace := t.TempDir(), t.TempDir()
	cfg := Config{StateDir: state, Workspace: workspace, WorkspaceID: "synthetic-restart", Token: goalConversationFixtureToken}
	first, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	first.decisionTestCaller = goalRouteUnavailable{}
	ctx := withResponseView(withClientChannel(t.Context(), "native"), viewCurrent)
	a := uiprotocol.GoalsRouteArgs{ExpectedBackendInstanceID: first.InstanceID(), ExpectedWorkspaceID: cfg.WorkspaceID,
		CommandID: "journal", RouteWindowID: "fixture-window-012345", AgentRef: "mcode", Text: "建立进度审计。"}
	q, p := first.goalsRoute(ctx, a)
	if p != nil || q.QuestionID == "" {
		t.Fatalf("expected question: %+v %+v", q, p)
	}
	answer := a
	answer.QuestionID, answer.OptionID = q.QuestionID, "new"
	out, p := first.goalsRoute(ctx, answer)
	if p != nil || out.GoalRouteRef == "" {
		t.Fatalf("expected final routing receipt: %+v %+v", out, p)
	}
	first.Close()

	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	a.ExpectedBackendInstanceID = restarted.InstanceID()
	if _, p := restarted.goalsRoute(ctx, a); p == nil || p.Code != uiprotocol.CodeConflict {
		t.Fatalf("accepted old command in new instance: %+v", p)
	}
	legacy := uiprotocol.ChatSendArgs{ExpectedBackendInstanceID: restarted.InstanceID(),
		AgentRef: a.AgentRef, CommandID: a.CommandID, Text: a.Text, GoalID: out.GoalID}
	if _, p := restarted.chatSendRouted(ctx, legacy); p == nil || p.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("legacy send reused recorded route: %+v", p)
	}
	st, p := restarted.openBoardStore()
	if p != nil {
		t.Fatal(p)
	}
	goals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil || len(goals) != 1 || goals[0].ID != out.GoalID {
		t.Fatalf("original goal missing or duplicated: %+v %v", goals, err)
	}
	journalDir, name := restarted.goalRouteJournalLocation(a.CommandID)
	var journal goalRouteJournalEntry
	if err := readSyntheticRouteJournal(filepath.Join(journalDir, name), &journal); err != nil ||
		journal.GoalID != out.GoalID || journal.GoalRevision != out.GoalRevision || journal.Instance == restarted.InstanceID() {
		t.Fatalf("missing original durable receipt: %+v %v", journal, err)
	}
}

func readSyntheticRouteJournal(path string, out *goalRouteJournalEntry) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

type delayedGoalRoute struct {
	entered chan struct{}
	release chan struct{}
}

func (d delayedGoalRoute) Propose(ctx context.Context, _ decision.Input) (decision.Result, error) {
	close(d.entered)
	select {
	case <-ctx.Done():
		return decision.Result{}, ctx.Err()
	case <-d.release:
		return decision.Result{}, errors.New("offline")
	}
}

func (delayedGoalRoute) Close() {}

func TestGoalRouteDiscardsRevokedDecision(t *testing.T) {
	svc, err := New(Config{StateDir: t.TempDir(), Workspace: t.TempDir(), WorkspaceID: "revoked-route", Token: goalConversationFixtureToken})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	model := delayedGoalRoute{entered: make(chan struct{}), release: make(chan struct{})}
	svc.decisionTestCaller = model
	active := true
	ctx := withResponseView(withClientChannel(t.Context(), "web"), viewCurrent)
	ctx = context.WithValue(ctx, managerChatScopeKey{}, "authenticated-session")
	ctx = context.WithValue(ctx, chatWebAdmissionKey{}, func() bool { return active })
	a := uiprotocol.GoalsRouteArgs{ExpectedBackendInstanceID: svc.InstanceID(), ExpectedWorkspaceID: svc.boardWorkspaceID(),
		CommandID: "revoke", RouteWindowID: "fixture-window-012345", AgentRef: "mcode", Text: "提出一项新成果。"}
	problem := make(chan *uiprotocol.Problem, 1)
	go func() {
		_, p := svc.goalsRoute(ctx, a)
		problem <- p
	}()
	<-model.entered
	active = false
	close(model.release)
	if p := <-problem; p == nil || p.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("late model answer survived session revocation: %+v", p)
	}
	st, p := svc.openBoardStore()
	if p != nil {
		t.Fatal(p)
	}
	goals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil || len(goals) != 0 {
		t.Fatalf("revoked route changed goals: %d %v", len(goals), err)
	}
}

func TestGoalRouteWebSessionOwnership(t *testing.T) {
	f := newGoalWebFixture(t, "web-route-fixture", nil)
	const original = `{"api_version":"1","request_id":"web-route","expected_backend_instance_id":%q,"expected_workspace_id":%q,
		"command_id":"browser-goal","route_window_id":"fixture-window-012345","agent_ref":"mcode","text":"核对这个项目的正式目标。",
		"goal_id":%q,"goal_revision":%d}`
	body := json.RawMessage(fmt.Sprintf(original, f.instance, f.workspace, f.goal.ID, f.goal.Revision))
	code, raw := f.call(t, uiprotocol.FuncGoalsRoute, body, f.cookie, f.csrf, uiprotocol.UIRevisionCurrent)
	var receipt uiprotocol.GoalsRouteOut
	if code != http.StatusOK || uiprotocol.DecodeStrict(raw, &receipt) != nil ||
		receipt.GoalID != f.goal.ID || receipt.GoalRouteRef == "" {
		t.Fatalf("authenticated project failed to select target: %d %s", code, raw)
	}
	newSession, newCookie, err := f.client.CreateProjectWebSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	code, raw = f.call(t, uiprotocol.FuncGoalsRoute, body, newCookie, newSession.CSRF, uiprotocol.UIRevisionCurrent)
	if code != http.StatusForbidden {
		t.Fatalf("another valid session could retrieve a route: %d %s", code, raw)
	}
	const chat = `{"api_version":"1","request_id":"chat","expected_backend_instance_id":%q,
		"command_id":"browser-goal","route_window_id":"fixture-window-012345","agent_ref":"mcode","text":"核对这个项目的正式目标。",
		"goal_id":%q,"goal_route_ref":%q}`
	msg := json.RawMessage(fmt.Sprintf(chat, f.instance, f.goal.ID, receipt.GoalRouteRef))
	code, raw = f.call(t, uiprotocol.FuncChatSend, msg, newCookie, newSession.CSRF, uiprotocol.UIRevisionCurrent)
	if code != http.StatusForbidden {
		t.Fatalf("another valid session could send the routed message: %d %s", code, raw)
	}
	code, raw = f.call(t, uiprotocol.FuncChatSend, msg, nil, f.csrf, uiprotocol.UIRevisionCurrent)
	if code != http.StatusUnauthorized {
		t.Fatalf("window and route references granted authority without a session: %d %s", code, raw)
	}
}

func TestGoalRouteQuestionCannotSelectChangedCandidate(t *testing.T) {
	svc, err := New(Config{StateDir: t.TempDir(), Workspace: t.TempDir(), WorkspaceID: "route-revisions", Token: goalConversationFixtureToken})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.decisionTestCaller = goalRouteUnavailable{}
	st, p := svc.openBoardStore()
	if p != nil {
		t.Fatal(p)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "审批"})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := st.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "审批记录", Objective: "记录当前审批的原始金额。"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := withResponseView(withClientChannel(t.Context(), "native"), viewCurrent)
	a := uiprotocol.GoalsRouteArgs{ExpectedBackendInstanceID: svc.InstanceID(), ExpectedWorkspaceID: svc.boardWorkspaceID(),
		CommandID: "revision-check", RouteWindowID: "fixture-window-012345", AgentRef: "mcode", Text: "调整币种。"}
	q, p := svc.goalsRoute(ctx, a)
	if p != nil || len(q.Options) != 2 {
		t.Fatalf("missing question with current candidate: %+v %+v", q, p)
	}
	_, _, err = st.UpdateGoal(goalbook.UpdateGoalInput{
		GoalID: g.ID, CommandMeta: goalbook.CommandMeta{ExpectedRevision: g.Revision}, AppendNote: "修订记录",
	})
	if err != nil {
		t.Fatal(err)
	}
	answer := a
	answer.QuestionID, answer.OptionID = q.QuestionID, "existing:"+g.ID
	if _, p := svc.goalsRoute(ctx, answer); p == nil || p.Code != uiprotocol.CodeRevisionMismatch {
		t.Fatalf("old question selected a changed candidate: %+v", p)
	}
}
