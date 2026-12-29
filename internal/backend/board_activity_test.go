package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/l3model"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestBoardActivityNativePagesAndReadOnlyState(t *testing.T) {
	svc, cli := boardActivityTestServer(t)
	args := uiprotocol.BoardActivityArgs{ExpectedBackendInstanceID: svc.instanceID, ExpectedWorkspaceID: svc.boardWorkspaceID(), Limit: 1}
	empty := callOK[uiprotocol.BoardActivityOut](t, cli, uiprotocol.FuncBoardActivity, args)
	if empty.Goals == nil || len(empty.Goals) != 0 || empty.NextCursor != "" {
		t.Fatalf("unexpected empty board: %+v", empty)
	}
	if _, err := os.Stat(svc.boardStateBaseDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read opened a writable goalbook: %v", err)
	}
	a, b := activityTestGoals(t, svc)
	goalbookFile := filepath.Join(svc.boardStateBaseDir(), svc.boardWorkspaceID(), "goalbook.json")
	before, err := os.ReadFile(goalbookFile)
	if err != nil {
		t.Fatal(err)
	}
	first := callOK[uiprotocol.BoardActivityOut](t, cli, uiprotocol.FuncBoardActivity, args)
	if len(first.Goals) != 1 || first.Goals[0].GoalID != a.ID || first.Goals[0].ObjectivePreview != a.Objective ||
		first.Goals[0].Lane != "need" || first.NextCursor == "" || len(first.Goals[0].Evidence) != 0 {
		t.Fatalf("unexpected first page: %+v", first)
	}
	listOnly := args
	listOnly.Cursor = first.NextCursor
	second := callOK[uiprotocol.BoardActivityOut](t, cli, uiprotocol.FuncBoardActivity, listOnly)
	if len(second.Goals) != 1 || second.Goals[0].GoalID != b.ID || second.NextCursor != "" {
		t.Fatalf("unexpected second page: %+v", second)
	}
	detail := args
	detail.GoalID, detail.GoalRevision = a.ID, a.Revision
	page := callOK[uiprotocol.BoardActivityOut](t, cli, uiprotocol.FuncBoardActivity, detail)
	if len(page.Goals) != 1 || len(page.Goals[0].Evidence) != 1 || page.Goals[0].Evidence[0].Layer != "L4" || page.NextCursor == "" {
		t.Fatalf("unexpected goal details: %+v", page)
	}
	if !slices.ContainsFunc(page.Goals[0].Facts, func(f uiprotocol.BoardActivityFact) bool { return f.Key == "what_goal" && f.Value == a.Objective }) ||
		!slices.ContainsFunc(page.Goals[0].Facts, func(f uiprotocol.BoardActivityFact) bool {
			return f.Key == "what_standard" && f.Value == "轨迹计圈标准"
		}) {
		t.Fatalf("goal definition and acceptance are missing: %+v", page.Goals[0].Facts)
	}
	other := detail
	other.GoalID, other.GoalRevision, other.Cursor = b.ID, b.Revision, page.NextCursor
	expectActivityError(t, cli, other, uiprotocol.CodeAccessDenied)
	other = detail
	other.GoalID, other.GoalRevision = "goal-other-project", 1
	expectActivityError(t, cli, other, uiprotocol.CodeNotFound)
	other = detail
	other.ExpectedWorkspaceID = "ws-outside"
	expectActivityError(t, cli, other, uiprotocol.CodeAccessDenied)
	other = detail
	other.ExpectedBackendInstanceID = "b-old"
	expectActivityError(t, cli, other, uiprotocol.CodeBackendChanged)
	other = detail
	other.Cursor = "modified" + page.NextCursor
	expectActivityError(t, cli, other, uiprotocol.CodeInvalidArgument)

	detail.Cursor = page.NextCursor
	next := callOK[uiprotocol.BoardActivityOut](t, cli, uiprotocol.FuncBoardActivity, detail)
	if len(next.Goals[0].Evidence) != 1 || next.Goals[0].Evidence[0].Layer != "L3" || next.Goals[0].Evidence[0].Status != "missing" {
		t.Fatalf("missing evidence must be visible: %+v", next.Goals)
	}
	after, err := os.ReadFile(goalbookFile)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("reading pages changed the goalbook: %v", err)
	}

	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	updated := "已确认实际验收条件"
	_, _, err = st.UpdateGoal(goalbook.UpdateGoalInput{GoalID: a.ID, CommandMeta: goalbook.CommandMeta{ExpectedRevision: a.Revision}, Objective: &updated})
	if err != nil {
		t.Fatal(err)
	}
	expectActivityError(t, cli, detail, uiprotocol.CodeRevisionMismatch)
	expectActivityError(t, cli, listOnly, uiprotocol.CodeRevisionMismatch)

	expired, p := svc.parseActivityCursor(page.NextCursor, activityDigest([]any{"native", svc.instanceID, svc.boardWorkspaceID(), a.ID, a.Revision, 1}))
	if p != nil {
		t.Fatal(p)
	}
	expired.Expires = time.Now().Add(-time.Minute).Unix()
	detail.Cursor = svc.signActivityCursor(expired)
	expectActivityError(t, cli, detail, uiprotocol.CodeRevisionMismatch)
}

func TestBoardActivityDetailPreservesLongGoalAndMarksTruncation(t *testing.T) {
	svc, cli := boardActivityTestServer(t)
	a, _ := activityTestGoals(t, svc)
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}

	const secret = "synthetic-only-review-secret"
	const tail = "末尾关键约束：逆向轨迹不计圈。"
	const notice = "内容已截断，请打开原目标详情查看完整内容。"
	prefix := "实现有效计圈\nAPI_TOKEN=" + secret + "\n" + strings.Repeat("保留多字节内容。", 325) + "\n"
	objective := prefix + tail
	acceptance := []string{strings.Repeat("可核对标准。", 180), "末尾验收条目"}
	constraints := []string{strings.Repeat("保留原有约束。", 170), "末尾额外约束"}
	updated, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{
		GoalID: a.ID, CommandMeta: goalbook.CommandMeta{ExpectedRevision: a.Revision},
		Objective: &objective, Acceptance: acceptance, Constraints: constraints,
	})
	if err != nil {
		t.Fatal(err)
	}
	args := uiprotocol.BoardActivityArgs{ExpectedBackendInstanceID: svc.instanceID, ExpectedWorkspaceID: svc.boardWorkspaceID()}
	before := readActivityFile(t, filepath.Join(svc.boardStateBaseDir(), svc.boardWorkspaceID(), "goalbook.json"))
	list := callOK[uiprotocol.BoardActivityOut](t, cli, uiprotocol.FuncBoardActivity, args)
	if len(list.Goals) == 0 || list.Goals[0].ObjectivePreview != "实现有效计圈" || len(list.Goals[0].Facts) != 0 {
		t.Fatalf("list should retain the brief first-line preview: %+v", list.Goals)
	}
	factValue := func(goal uiprotocol.BoardActivityGoal, key string) string {
		t.Helper()
		for _, fact := range goal.Facts {
			if fact.Key == key {
				return fact.Value
			}
		}
		t.Fatalf("missing fact %s", key)
		return ""
	}
	initial := readAllActivityEvidence(t, cli, activityDetailArgs(t, st, args, a.ID))
	safeObjective := strings.Replace(objective, secret, "[已遮蔽]", 1)
	if len(safeObjective) <= 2048 || len(safeObjective) > uiprotocol.TaskGoalMaxBytes ||
		factValue(initial, "what_goal") != safeObjective || !strings.HasSuffix(factValue(initial, "what_goal"), tail) {
		t.Fatal("goal detail did not retain the full safe text and its final constraint")
	}
	for _, key := range []string{"what_standard", "constraints"} {
		value := factValue(initial, key)
		if len(value) > 2048 || !utf8.ValidString(value) || !strings.Contains(value, notice) {
			t.Fatalf("%s did not indicate its bounded truncation", key)
		}
	}
	if after := readActivityFile(t, filepath.Join(svc.boardStateBaseDir(), svc.boardWorkspaceID(), "goalbook.json")); !bytes.Equal(before, after) {
		t.Fatal("display redaction modified the persisted goal")
	}

	// Older goalbook entries can exceed the current task goal input limit.
	overLimit := prefix + strings.Repeat("多字节。", 500) + "\n" + tail
	if _, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{
		GoalID: a.ID, CommandMeta: goalbook.CommandMeta{ExpectedRevision: updated.Revision}, Objective: &overLimit,
	}); err != nil {
		t.Fatal(err)
	}
	long := readAllActivityEvidence(t, cli, activityDetailArgs(t, st, args, a.ID))
	value := factValue(long, "what_goal")
	if len(value) > uiprotocol.TaskGoalMaxBytes || !utf8.ValidString(value) || !strings.Contains(value, notice) ||
		!strings.Contains(value, "API_TOKEN=[已遮蔽]") || strings.Contains(value, secret) || strings.Contains(value, tail) {
		t.Fatal("oversized goal did not retain redaction and explicit bounded clipping")
	}
}

func TestBoardActivityWebAuthorizationAndCrossSessionCursor(t *testing.T) {
	svc, _ := boardActivityTestServer(t)
	a, b := activityTestGoals(t, svc)
	s := openManagersWeb(t, svc)
	cookie, session, _, _ := s.session(nil)
	cookie2, session2, _, _ := s.session(nil)
	args := map[string]any{
		"expected_workspace_id": svc.boardWorkspaceID(), "expected_backend_instance_id": session.InstanceID,
		"goal_id": a.ID, "goal_revision": a.Revision, "limit": 1,
	}
	resp, raw := s.callWebAPI(cookie, session.CSRF, uiprotocol.FuncBoardActivity, args, nil)
	var out uiprotocol.BoardActivityOut
	if resp.StatusCode != http.StatusOK || uiprotocol.DecodeStrict(raw, &out) != nil ||
		len(out.Goals) != 1 || out.Goals[0].GoalID != a.ID || out.NextCursor == "" || bytes.Contains(raw, []byte(b.Objective)) {
		t.Fatalf("wrong project response: %d %s", resp.StatusCode, raw)
	}
	assertWebNoCacheHeaders(t, resp)
	args["cursor"] = out.NextCursor
	resp, raw = s.callWebAPI(cookie2, session2.CSRF, uiprotocol.FuncBoardActivity, args, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("another session reused the evidence page: %d %s", resp.StatusCode, raw)
	}
	resp, raw = s.callWebAPI(cookie, "wrong-csrf", uiprotocol.FuncBoardActivity, args, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong CSRF reached the evidence page: %d %s", resp.StatusCode, raw)
	}
	resp, raw = s.callWebAPI(cookie, session.CSRF, uiprotocol.FuncBoardActivity, args, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("legitimate evidence page failed: %d %s", resp.StatusCode, raw)
	}
	resp, raw = s.do(http.MethodPost, "/web/logout", "{}", http.Header{
		"Content-Type": {"application/json"}, "Cookie": {cookie.Name + "=" + cookie.Value},
		"Origin": {s.origin}, WebCSRFHeader: {session.CSRF},
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("session logout failed: %d %s", resp.StatusCode, raw)
	}
	resp, raw = s.callWebAPI(cookie, session.CSRF, uiprotocol.FuncBoardActivity, args, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked session returned evidence: %d %s", resp.StatusCode, raw)
	}
}

func TestBoardActivityBoundFailureHistoryAndRevokedSuite(t *testing.T) {
	env := newManagedCodingEnv(t, func(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		tool := runmodel.NewToolReceipt(spec, "execute", "fixture-tool-session", "synthetic-tool")
		tool.Status = runmodel.ToolFailed
		_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventCommandFinished, Text: "internal sentinel event payload", Tool: &tool})
		body := codingMainBuggy
		if spec.Attempt > 1 {
			body = codingMainFixed
		}
		return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(body), 0o600)
	})
	// A managed project stores its board under a private root and binds the
	// actual registered project by workspace ID.
	env.cfg.Workspace = t.TempDir()
	env.cfg.WorkspaceID = workspaceIDForPath(env.wsDir)
	env.cfg.WorkspaceMode = WorkspaceModeExplicit
	b := env.startWithTaskAdapters(t, env.rtDir, env.exec, activityReportFixture{env.verify})
	disableCodingBoardSync(b.svc)
	firstGoal := startManagedGoal(t, b.cli, b.svc, "activity-a", "有效计圈", []goalcheck.Assertion{{
		Kind: goalcheck.KindFileContains, Name: "逆向轨迹", Path: "main.go", Text: "n < 5",
	}})
	wait1 := waitActivityTask(t, b.rt, firstGoal.TaskID, func(view taskruntime.TaskView) bool { return len(view.Pending) > 0 })
	args := uiprotocol.BoardActivityArgs{ExpectedBackendInstanceID: b.svc.instanceID, ExpectedWorkspaceID: b.svc.boardWorkspaceID()}
	st, prob := b.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	a, err := st.GetGoal(firstGoal.GoalID)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := st.CreateGoal(goalbook.CreateGoalInput{TopicID: a.TopicID, Title: "赛后回放", Objective: "保存录像"})
	if err != nil {
		t.Fatal(err)
	}

	list := callOK[uiprotocol.BoardActivityOut](t, b.cli, uiprotocol.FuncBoardActivity, args)
	if len(list.Goals) != 2 || list.Goals[0].GoalID != a.ID || list.Goals[0].Lane != "need" || list.Goals[0].PendingCount == 0 {
		t.Fatalf("the actual pending approval was not visible: %+v", list.Goals)
	}
	if list.Goals[1].GoalID != other.ID || list.Goals[1].PendingCount != 0 ||
		list.Goals[1].Status != "not_started" || list.Goals[1].StatusLabel != "尚未启动" || list.Goals[1].Lane == "need" {
		t.Fatalf("an unstarted goal was treated as actionable or missing run evidence: %+v", list.Goals[1])
	}
	approveActivityRun(t, b, wait1, "activity-approve-a")
	failed := waitActivityTask(t, b.rt, firstGoal.TaskID, func(v taskruntime.TaskView) bool { return v.Stage == taskruntime.StageVerificationFail })
	execBefore, stopBefore := env.exec.counts()
	detailArgs := activityDetailArgs(t, st, args, a.ID)
	first := readAllActivityEvidence(t, b.cli, detailArgs)
	if !first.Failed || first.Status != "verification_failed" {
		t.Fatalf("verification failure hidden by execution state: %+v", first)
	}
	expectActivityAssertion(t, first.Evidence, failed, "failed")
	if !slices.ContainsFunc(first.Evidence, func(e uiprotocol.BoardActivityEvidence) bool {
		return e.Layer == "L2" && e.Kind == "self_test" && e.Status == "passed"
	}) {
		t.Fatalf("L2 self-test missing: %+v", first.Evidence)
	}
	if !slices.ContainsFunc(first.Evidence, func(e uiprotocol.BoardActivityEvidence) bool {
		return e.Layer == "L1" && e.Kind == "tool_action" && e.Status == "failed" && e.DelegationID != ""
	}) {
		t.Fatalf("L1 tool receipt missing: %+v", first.Evidence)
	}
	reportPath := filepath.Join(env.verify.root, "tasks", failed.ID, "artifacts", "report-"+string(failed.Candidate.ID)+".json")
	reportRaw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(reportRaw, []byte("逆向轨迹"), []byte("伪造结论"), 1)
	if err := os.WriteFile(reportPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	rejectedReport := readAllActivityEvidence(t, b.cli, detailArgs)
	if !rejectedReport.Failed || slices.ContainsFunc(rejectedReport.Evidence, func(e uiprotocol.BoardActivityEvidence) bool {
		return e.Source == "verification.report"
	}) {
		t.Fatalf("tampered report won over the bound failure evidence: %+v", rejectedReport)
	}
	if err := os.WriteFile(reportPath, reportRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(first)
	for _, forbidden := range []string{"internal sentinel", "hidden verifier payload", "check.js", "/candidate/", "report/cand", "patch/cand", "L5"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("response exposed %q: %s", forbidden, raw)
		}
	}
	unrelated := readAllActivityEvidence(t, b.cli, activityDetailArgs(t, st, args, other.ID))
	if slices.ContainsFunc(unrelated.Evidence, func(e uiprotocol.BoardActivityEvidence) bool {
		return e.TaskID == firstGoal.TaskID || e.RunID == string(failed.LastRun.Run)
	}) {
		t.Fatalf("cross-goal evidence: %+v", unrelated.Evidence)
	}
	// A syntactically valid link stored under the wrong goal cannot borrow a runtime receipt.
	wrong, _, err := st.LinkTask(goalbook.LinkTaskInput{GoalID: other.ID, TaskID: firstGoal.TaskID})
	if err != nil {
		t.Fatal(err)
	}
	crossed := readAllActivityEvidence(t, b.cli, activityDetailArgs(t, st, args, wrong.ID))
	if crossed.Status != "stale_binding" || slices.ContainsFunc(crossed.Evidence, func(e uiprotocol.BoardActivityEvidence) bool {
		return e.TaskID == firstGoal.TaskID || e.CandidateID != ""
	}) {
		t.Fatalf("wrong goal linked to the actual runtime: %+v", crossed)
	}
	if post, stops := env.exec.counts(); post != execBefore || stops != stopBefore {
		t.Fatalf("reading caused run action: %d/%d -> %d/%d", execBefore, stopBefore, post, stops)
	}
	unchanged, err := st.GetGoal(a.ID)
	if err != nil || unchanged.Revision != detailArgs.GoalRevision || len(unchanged.Deliveries) != 0 {
		t.Fatalf("read reconciled goalbook state: %+v %v", unchanged, err)
	}

	callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksRetry, uiprotocol.TasksRetryArgs{
		ExpectedBackendInstanceID: b.svc.instanceID, CommandID: "activity-retry", TaskID: failed.ID, ExpectedRevision: failed.Revision,
	})
	wait2 := waitActivityTask(t, b.rt, firstGoal.TaskID, func(v taskruntime.TaskView) bool {
		return slices.ContainsFunc(v.Pending, func(p taskruntime.PermissionView) bool { return p.Decision == nil && p.Reason == "" })
	})
	approveActivityRun(t, b, wait2, "activity-approve-retry")
	passed := waitActivityTask(t, b.rt, firstGoal.TaskID, func(v taskruntime.TaskView) bool { return v.Stage == taskruntime.StageSucceeded })
	detailArgs = activityDetailArgs(t, st, args, a.ID)
	second := readAllActivityEvidence(t, b.cli, detailArgs)
	if second.Failed || passed.LastRun.Run == failed.LastRun.Run {
		t.Fatalf("new passing candidate was not distinct: %+v", second)
	}
	expectActivityAssertion(t, second.Evidence, passed, "passed")
	expectActivityAssertion(t, second.Evidence, failed, "failed")
	if !slices.ContainsFunc(second.Evidence, func(e activityEvidence) bool {
		return e.Kind == "goal_assertion" && e.RunID == string(failed.LastRun.Run) && e.Historical
	}) || slices.ContainsFunc(second.Evidence, func(e activityEvidence) bool {
		return e.Kind == "goal_assertion" && e.RunID == string(passed.LastRun.Run) && e.Historical
	}) {
		t.Fatal("same-task retries did not distinguish their report versions")
	}
	detailArgs.Limit = 1
	page := callOK[uiprotocol.BoardActivityOut](t, b.cli, uiprotocol.FuncBoardActivity, detailArgs)
	if page.NextCursor == "" {
		t.Fatalf("no cursor before suite revocation: %+v", page)
	}
	setCodingAccess(t, b.svc, false)
	detailArgs.Cursor = page.NextCursor
	expectActivityError(t, b.cli, detailArgs, uiprotocol.CodeRevisionMismatch)
	detailArgs.Cursor = ""
	revoked := readAllActivityEvidence(t, b.cli, detailArgs)
	if revoked.Status != "access_denied" || revoked.Lane == "need" ||
		!slices.ContainsFunc(revoked.Evidence, func(e uiprotocol.BoardActivityEvidence) bool { return e.Layer == "L3" && e.Status == "access_denied" }) ||
		slices.ContainsFunc(revoked.Evidence, func(e uiprotocol.BoardActivityEvidence) bool { return e.TaskID != "" || e.CandidateID != "" }) {
		t.Fatalf("revoked suite still exposed evidence: %+v", revoked)
	}
}

func boardActivityTestServer(t *testing.T) (*Service, *uiclient.Client) {
	t.Helper()
	root := t.TempDir()
	svc, err := New(Config{Workspace: root, StateDir: filepath.Join(root, "state"), WorkspaceLabel: "太空飞车", Token: webTestNativeToken,
		BudgetSettingsPath: filepath.Join(root, "budget.json"), L3: &l3model.Config{Mode: l3model.ModeDefault}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(server.Close)
	cli, err := uiclient.New(uiclient.Config{URL: server.URL, Token: svc.cfg.Token, InstanceID: svc.instanceID})
	if err != nil {
		t.Fatal(err)
	}
	return svc, cli
}

func activityTestGoals(t *testing.T, svc *Service) (goalbook.Goal, goalbook.Goal) {
	t.Helper()
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "太空飞车"})
	if err != nil {
		t.Fatal(err)
	}
	a, _, err := st.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, ID: "a", Title: "太空飞车", Objective: "实现有效计圈", Acceptance: []string{"轨迹计圈标准"}, Initial: goalbook.GoalDraft})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := st.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, ID: "b", Title: "太空飞车", Objective: "保存赛后回放", Initial: goalbook.GoalDraft})
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

func expectActivityError(t *testing.T, cli *uiclient.Client, args uiprotocol.BoardActivityArgs, code string) {
	t.Helper()
	var out uiprotocol.BoardActivityOut
	err := cli.Call(t.Context(), uiprotocol.FuncBoardActivity, args, &out)
	var problem *uiclient.Error
	if !errors.As(err, &problem) || problem.Code != code {
		t.Fatalf("wanted %s, got %v", code, err)
	}
}

func activityDetailArgs(t *testing.T, st *goalbook.Store, args uiprotocol.BoardActivityArgs, goalID string) uiprotocol.BoardActivityArgs {
	t.Helper()
	goal, err := st.GetGoal(goalID)
	if err != nil {
		t.Fatal(err)
	}
	args.GoalID, args.GoalRevision, args.Limit = goalID, goal.Revision, 3
	return args
}

func readAllActivityEvidence(t *testing.T, cli *uiclient.Client, args uiprotocol.BoardActivityArgs) uiprotocol.BoardActivityGoal {
	t.Helper()
	var result uiprotocol.BoardActivityGoal
	var evidence []uiprotocol.BoardActivityEvidence
	for range 80 {
		page := callOK[uiprotocol.BoardActivityOut](t, cli, uiprotocol.FuncBoardActivity, args)
		if len(page.Goals) != 1 || page.Goals[0].GoalID != args.GoalID || page.Goals[0].Revision != args.GoalRevision {
			t.Fatalf("wrong target details: %+v", page)
		}
		result = page.Goals[0]
		evidence = append(evidence, result.Evidence...)
		args.Cursor = page.NextCursor
		if args.Cursor == "" {
			result.Evidence = evidence
			return result
		}
	}
	t.Fatal("detail pagination did not terminate")
	return result
}

func waitActivityTask(t *testing.T, rt *taskruntime.Runtime, id string, until func(taskruntime.TaskView) bool) taskruntime.TaskView {
	t.Helper()
	var last taskruntime.TaskView
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		last, _ = rt.Get(t.Context(), id)
		if until(last) {
			return last
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s at %s: %+v", id, last.Stage, last.Failure)
	return last
}

func approveActivityRun(t *testing.T, b *codingTaskBackend, view taskruntime.TaskView, command string) {
	t.Helper()
	p, ok := firstOpenPermission(view)
	if !ok {
		t.Fatal("missing pending permission")
	}
	callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		ExpectedBackendInstanceID: b.svc.instanceID, CommandID: command, TaskID: view.ID, Run: string(p.Run),
		GrantEpoch: p.GrantEpoch, PermissionRef: p.Ref, OptionID: uiprotocol.TaskPermissionAllowOnce, ExpectedRevision: view.Revision,
	})
}

func expectActivityAssertion(t *testing.T, evidence []uiprotocol.BoardActivityEvidence, view taskruntime.TaskView, status string) {
	t.Helper()
	if view.Candidate == nil || view.Verification == nil || !slices.ContainsFunc(evidence, func(e uiprotocol.BoardActivityEvidence) bool {
		return e.Layer == "L3" && e.Kind == "goal_assertion" && e.Label == "逆向轨迹" && e.Status == status &&
			e.TaskID == view.ID && e.RunID == string(view.LastRun.Run) && e.CandidateID == string(view.Candidate.ID) &&
			e.PatchDigest == view.Candidate.PatchDigest && e.Version == view.Verification.ReportDigest && e.Summary == "报告未记录实测值。"
	}) {
		t.Fatalf("missing assertion %s from %s on the same candidate: %+v", status, view.LastRun.Run, evidence)
	}
}

type activityReportFixture struct{ *codingStoreVerifier }

func (v activityReportFixture) Check(ctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	verdict, err := v.codingStoreVerifier.Check(ctx, spec, cand)
	if err != nil || verdict.Report == "" {
		return verdict, err
	}
	pass := verdict.Verdict == runmodel.VerdictVerified
	var rows []map[string]any
	for _, a := range spec.Spec.Verification.GoalAssertions {
		rows = append(rows, map[string]any{"name": a.Name, "kind": a.Kind, "path": "/candidate/" + a.Path, "ok": pass || a.Name != "逆向轨迹"})
	}
	if len(rows) == 0 {
		rows = append(rows, map[string]any{"name": "逆向轨迹", "kind": "file_contains", "path": "/candidate/main.go", "ok": pass})
	}
	stdout, err := json.Marshal(map[string]any{"ok": pass, "results": rows})
	if err != nil {
		return verdict, err
	}
	raw, err := json.Marshal(map[string]any{
		"candidate": cand.ID, "run": spec.Run, "baseline": cand.Baseline, "tree_digest": cand.TreeDigest,
		"patch_digest": cand.PatchDigest, "verifier_digest": verdict.VerifierDigest, "verdict": verdict.Verdict,
		"checks": []map[string]any{{"name": "goal-assertions", "argv": []string{"node", "/checks/check.js"}, "ok": pass,
			"stdout": string(stdout), "stderr": "hidden verifier payload"}},
	})
	if err != nil {
		return verdict, err
	}
	path := filepath.Join(v.root, "tasks", string(spec.Task), "artifacts", "report-"+string(cand.ID)+".json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return verdict, err
	}
	digest := sha256.Sum256(raw)
	verdict.ReportDigest = hex.EncodeToString(digest[:])
	return verdict, nil
}

func TestBoardActivityWebManagedResponseBinding(t *testing.T) {
	local, _ := boardActivityTestServer(t)
	goal, _ := activityTestGoals(t, local)
	target := newReadyTarget("managed-instance-activity", local.boardWorkspaceID())
	managed := &fakeManagedSession{target: target, expiresAt: time.Now().Add(WebSessionTTL)}
	handoff := &fakeManagedHandoff{openSession: managed, probe: WebManagedStatus{State: WebManagedStateReady, Target: &target}}
	server := httptest.NewUnstartedServer(nil)
	addr := server.Listener.Addr().String()
	server.Config.Handler = local.Handler(HandlerOptions{Address: addr, WebManagedHandoff: handoff})
	server.Start()
	t.Cleanup(server.Close)
	s := &webTestServer{t: t, svc: local, addr: addr, origin: server.URL, client: server.Client()}
	s.open()
	cookie, preview, _, _ := s.session(nil)
	previewArgs := map[string]any{
		"expected_workspace_id": target.WorkspaceID, "expected_backend_instance_id": preview.InstanceID,
		"goal_id": goal.ID, "goal_revision": goal.Revision, "limit": 1,
	}
	resp, raw := s.callWebAPI(cookie, preview.CSRF, uiprotocol.FuncBoardActivity, previewArgs, nil)
	var old uiprotocol.BoardActivityOut
	if resp.StatusCode != http.StatusOK || uiprotocol.DecodeStrict(raw, &old) != nil || old.NextCursor == "" {
		t.Fatalf("preview details failed before handoff: %d %s", resp.StatusCode, raw)
	}
	body, _ := json.Marshal(map[string]string{"action": "switch", "expected_instance_id": target.InstanceID,
		"expected_config_revision": target.ConfigRevision})
	resp, raw = s.webHandoffRequest(cookie, preview.CSRF, string(body))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("handoff failed: %d %s", resp.StatusCode, raw)
	}
	active := decodeHandoffOut(t, raw)
	resp, raw = s.callWebAPI(cookie, active.CSRF, uiprotocol.FuncBoardActivity, previewArgs, nil)
	if resp.StatusCode != http.StatusConflict || managed.callCount() != 0 {
		t.Fatalf("old preview instance was forwarded: %d %s", resp.StatusCode, raw)
	}
	resp, raw = s.webHandoffRequest(cookie, active.CSRF, `{"action":"revoke"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("handoff revocation failed: %d %s", resp.StatusCode, raw)
	}
	restored := decodeHandoffOut(t, raw)
	previewArgs["cursor"] = old.NextCursor
	resp, raw = s.callWebAPI(cookie, restored.CSRF, uiprotocol.FuncBoardActivity, previewArgs, nil)
	if resp.StatusCode != http.StatusForbidden || managed.callCount() != 0 {
		t.Fatalf("old preview cursor revived after a round-trip: %d %s", resp.StatusCode, raw)
	}

	managed = &fakeManagedSession{target: target, expiresAt: time.Now().Add(WebSessionTTL)}
	handoff.setOpenSession(managed, nil)
	resp, raw = s.webHandoffRequest(cookie, restored.CSRF, string(body))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second explicit handoff failed: %d %s", resp.StatusCode, raw)
	}
	active = decodeHandoffOut(t, raw)
	result := uiprotocol.BoardActivityOut{
		Base:        uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: "web-req-1", InstanceID: target.InstanceID},
		WorkspaceID: target.WorkspaceID,
		Goals:       []uiprotocol.BoardActivityGoal{{GoalID: goal.ID, Revision: goal.Revision, Title: goal.Title}},
	}
	data, _ := json.Marshal(result)
	managed.setCallResponse(http.StatusOK, data)
	managedArgs := map[string]any{
		"expected_workspace_id": target.WorkspaceID, "expected_backend_instance_id": target.InstanceID,
		"goal_id": goal.ID, "goal_revision": goal.Revision,
	}
	resp, raw = s.callWebAPI(cookie, active.CSRF, uiprotocol.FuncBoardActivity, managedArgs, nil)
	if resp.StatusCode != http.StatusOK || managed.callCount() != 1 {
		t.Fatalf("managed read was not forwarded to the selected project: %d %s", resp.StatusCode, raw)
	}
	result.Goals[0].GoalID = "different-target"
	result.Goals[0].Title = "private other scope"
	data, _ = json.Marshal(result)
	managed.setCallResponse(http.StatusOK, data)
	resp, raw = s.callWebAPI(cookie, active.CSRF, uiprotocol.FuncBoardActivity, managedArgs, nil)
	if resp.StatusCode != http.StatusConflict || managed.callCount() != 2 || bytes.Contains(raw, []byte("private other scope")) {
		t.Fatalf("proxy published mismatched target response: %d %s", resp.StatusCode, raw)
	}
}
