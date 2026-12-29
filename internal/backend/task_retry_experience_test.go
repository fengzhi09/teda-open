package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/goalbook"
	"teda/internal/knowledge"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const retryMethodMarker = "CURRENT-METHOD 使用当前验收器检查阈值两侧"

func TestT88CodingRetryUsesOnlyCurrentAuthorizedExperience(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	catalog := filepath.Join(dir, "catalog.json")
	binary := filepath.Join(dir, "teda")
	if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/teda").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}
	t.Setenv(knowledge.RetryExperienceCatalogEnv, catalog)
	t.Setenv(knowledge.DefaultCredentialEnv, "retry-fixture-token")
	t.Setenv("TEDA_PURPOSE", "coding")

	a := newRetryExperienceEnv(t, "retry-project-a")
	b := newRetryExperienceEnv(t, "retry-project-b")
	ga, ta := a.failedTask(t, "目标 A")
	gb, tb := b.failedTask(t, "目标 B")
	gc, tc := a.failedTask(t, "等待撤权的目标")
	gd, td := a.failedTask(t, "之后修订的目标")
	gs, source := a.createTask(t, "获准方法来源", "修复库存边界 授权来源", taskruntime.StageSucceeded)

	tags := map[string][]string{"intent": {"modify_code"}}
	aConnection := a.connection(t, filepath.Join(dir, "a.json"))
	bConnection := b.connection(t, filepath.Join(dir, "b.json"))
	bind := func(conn string, task uiprotocol.TaskDetailOut, goal string, flags ...string) ([]byte, error) {
		args := []string{"knowledge", "experience", "bind", "--catalog", catalog, "--backend-config", conn,
			"--task", task.TaskID, "--goal", goal, "--subject", "reviewed-user", "--recipient", "local-coder", "--purpose", "coding"}
		return exec.Command(binary, append(args, flags...)...).CombinedOutput()
	}
	for _, row := range []struct {
		conn, goal, workspace string
		task                  uiprotocol.TaskDetailOut
	}{{aConnection, gs.ID, a.workspace, source}, {aConnection, ga.ID, a.workspace, ta},
		{bConnection, gb.ID, b.workspace, tb}, {aConnection, gc.ID, a.workspace, tc}, {aConnection, gd.ID, a.workspace, td}} {
		out, err := bind(row.conn, row.task, row.goal)
		var bound knowledge.CodingRetryTarget
		if err != nil || json.Unmarshal(out, &bound) != nil || bound.WorkspaceID != row.workspace ||
			bound.WorkspaceRef != "ws-main" || bound.GoalID != row.goal || bound.GoalSpecRevision == 0 {
			t.Fatalf("bind actual task: %v\n%s", err, out)
		}
	}
	beforeBind, _ := os.ReadFile(catalog)
	if out, err := bind(aConnection, ta, ga.ID); err != nil {
		t.Fatalf("idempotent bind: %v %s", err, out)
	}
	t.Setenv("TEDA_RETRY_OTHER_TOKEN", "retry-other-token")
	for _, bad := range []struct {
		conn, goal string
		flags      []string
	}{
		{bConnection, ga.ID, nil}, {aConnection, gc.ID, nil},
		{aConnection, ga.ID, []string{"--subject", "other-subject"}},
		{aConnection, ga.ID, []string{"--purpose", "audit"}},
		{aConnection, ga.ID, []string{"--token-env", "TEDA_RETRY_OTHER_TOKEN"}},
	} {
		if out, err := bind(bad.conn, ta, bad.goal, bad.flags...); err == nil {
			t.Fatalf("accepted an unapproved binding: %s", out)
		}
	}
	afterBind, _ := os.ReadFile(catalog)
	if !bytes.Equal(beforeBind, afterBind) {
		t.Fatal("binding replays or denials changed the catalog")
	}
	add := func(ref, text string, until time.Time, source string) {
		t.Helper()
		e := retryExperienceEntry(ref, text, source, gs.ID, ta.VerifierDigest)
		if !until.IsZero() {
			e.ValidUntil = until.UTC().Format(time.RFC3339)
		}
		if err := knowledge.ReleaseExperience(ctx, catalog, "reviewed-user", "coding", e); err != nil {
			t.Fatal(err)
		}
	}
	grant := func(ref string, task uiprotocol.TaskDetailOut, goal goalbook.Goal) {
		t.Helper()
		target := &knowledge.ExperienceReuseTarget{GoalID: goal.ID, Dimensions: tags}
		if err := knowledge.GrantExperience(ctx, catalog, ref, task.TaskID, "reviewed-user", "coding", target); err != nil {
			t.Fatal(err)
		}
	}
	const current = "method_current@1:span_1"
	const expired = "method_expired@1:span_1"
	const revoked = "method_revoked@1:span_1"
	const wrongGoal = "method_other_goal@1:span_1"
	add(current, retryMethodMarker, time.Time{}, source.TaskID)
	add(expired, "EXPIRED-METHOD", time.Now().Add(-time.Hour), source.TaskID)
	add(revoked, "REVOKED-METHOD", time.Time{}, source.TaskID)
	add(wrongGoal, "OTHER-GOAL-METHOD", time.Time{}, source.TaskID)
	grant(current, ta, ga)
	grant(current, tc, gc)
	grant(current, td, gd)
	if err := knowledge.GrantExperience(ctx, catalog, wrongGoal, tb.TaskID, "reviewed-user", "coding",
		&knowledge.ExperienceReuseTarget{GoalID: gb.ID, Dimensions: tags}); err == nil {
		t.Fatal("authorization crossed the workspace boundary")
	}
	// Even a mistakenly scoped local catalog must not give B a method from A.
	state, err := knowledge.NewStore(catalog).Current()
	if err != nil {
		t.Fatal(err)
	}
	for i := range state.Catalog.TaskBindings {
		if binding := &state.Catalog.TaskBindings[i]; binding.TaskID == tb.TaskID {
			binding.ObjectScope["workspace_id"] = a.workspace
		}
	}
	badCatalog, err := knowledge.MarshalCatalog(state.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catalog, badCatalog, 0o600); err != nil {
		t.Fatal(err)
	}
	grant(wrongGoal, tb, gb)
	grant(expired, ta, ga)
	grant(revoked, ta, ga)
	if err := knowledge.RevokeExperience(ctx, catalog, revoked); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(catalog), "SKILL.md"), []byte("PRIVATE-CANDIDATE-METHOD"), 0o600); err != nil {
		t.Fatal(err)
	}

	watch := newDeviationWatch(t, a.b, "只恢复规划阶段仍获准的经验修订，核对执行前召回结果", false)
	retryA := a.retry(t, ta, "retry-a")
	if retryA.Runs[0].Run == ta.Runs[0].Run || retryA.Attempts != ta.Attempts+1 || retryA.Runs[0].FromCheckpoint != "" {
		t.Fatalf("retry did not create a fresh attempt: %+v", retryA.Runs)
	}
	planA := a.capture(t, a.plans)
	requireRetryInput(t, planA, retryMethodMarker)
	again := a.retry(t, ta, "retry-a")
	if again.Attempts != retryA.Attempts || again.Runs[0].Run != retryA.Runs[0].Run {
		t.Fatalf("same-command retry launched twice: %+v", again.Runs)
	}
	nextPermission := waitOpenCodingPermission(t, a.b.svc, ta.TaskID)
	oldPermission := a.initialPermissions[ta.TaskID]
	stale := uiprotocol.TasksRespondArgs{
		CommandID: "retry-a-old-permission", TaskID: ta.TaskID, Run: oldPermission.Run, GrantEpoch: oldPermission.GrantEpoch,
		PermissionRef: oldPermission.PermissionRef, OptionID: uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision: nextPermission.TaskRevision, ExpectedBackendInstanceID: a.b.svc.InstanceID(),
	}
	if err := a.b.cli.Call(ctx, uiprotocol.FuncTasksRespond, stale, &uiprotocol.TaskDetailOut{}); err == nil {
		t.Fatal("an approval for the original run opened the retry executor")
	}
	conflict := a.retryArgs(ta, "retry-a")
	conflict.ExpectedRevision = nextPermission.TaskRevision
	if err := a.b.cli.Call(ctx, uiprotocol.FuncTasksRetry, conflict, &uiprotocol.TaskDetailOut{}); err == nil {
		t.Fatal("retry command accepted different parameters")
	}
	a.approve(t, ta.TaskID, "retry-a-approve")
	requireRetryInput(t, a.capture(t, a.execInputs), retryMethodMarker)
	doneA := waitCodingTaskState(t, a.b.cli, ta.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageSucceeded)
	})
	provenance := doneA.Runs[0].RetryExperience
	if provenance == nil || provenance.Status != "selected_for_execution" || len(provenance.Refs) != 1 ||
		provenance.Refs[0].EvidenceRef != current || provenance.Refs[0].Digest != knowledge.Digest([]byte(retryMethodMarker)) {
		t.Fatalf("retry provenance did not bind the exact method: %+v", provenance)
	}

	b.retry(t, tb, "retry-b")
	requireRetryInput(t, b.capture(t, b.plans), "")
	b.approve(t, tb.TaskID, "retry-b-approve")
	requireRetryInput(t, b.capture(t, b.execInputs), "")
	doneB := waitCodingTaskState(t, b.b.cli, tb.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageVerificationFail)
	})
	if r := doneB.Runs[0].RetryExperience; r == nil || r.Status != "not_authorized_or_context_mismatch" || len(r.Refs) != 0 {
		t.Fatalf("cross-workspace result exposed an unauthorized reference: %+v", r)
	}

	a.retry(t, tc, "retry-c-revoke")
	requireRetryInput(t, a.capture(t, a.plans), retryMethodMarker)
	if err := knowledge.RevokeExperience(ctx, catalog, current); err != nil {
		t.Fatal(err)
	}
	a.approve(t, tc.TaskID, "retry-c-approve")
	doneC := waitCodingTaskState(t, a.b.cli, tc.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageFailed)
	})
	if r := doneC.Runs[0].RetryExperience; r == nil || r.Status != "changed_before_execution" {
		t.Fatalf("revocation after planning was not recorded: %+v", r)
	}
	select {
	case input := <-a.execInputs:
		t.Fatalf("planner replayed an execution after revocation: %s", input)
	default:
	}

	board, prob := a.b.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	newGoal := "修订后的编码目标"
	if _, _, err := board.UpdateGoal(goalbook.UpdateGoalInput{GoalID: gd.ID, Objective: &newGoal}); err != nil {
		t.Fatal(err)
	}
	err = a.b.cli.Call(ctx, uiprotocol.FuncTasksRetry, a.retryArgs(td, "retry-d-revised"), &uiprotocol.TaskDetailOut{})
	var problem *uiclient.Error
	if !errors.As(err, &problem) || problem.Code != uiprotocol.CodeRevisionMismatch {
		t.Fatalf("superseded goal was not rejected: %v", err)
	}
	select {
	case input := <-a.plans:
		t.Fatalf("superseded goal produced a planner request: %s", input)
	default:
	}
	watch.check(doneC, doneA, "recall_changed", "implement", true)
	t.Log("真实后台重试核对了当前经验、过期和撤回、另一工程、已修订目标、审批前撤权，以及同一命令防重。")
}

type retryExperienceEnv struct {
	b                  *codingTaskBackend
	workspace          string
	plans              chan string
	execInputs         chan string
	initialPermissions map[string]uiprotocol.BoardTaskApprovalRef
}

func newRetryExperienceEnv(t *testing.T, workspace string) *retryExperienceEnv {
	t.Helper()
	e := &retryExperienceEnv{workspace: workspace, plans: make(chan string, 16), execInputs: make(chan string, 16),
		initialPermissions: map[string]uiprotocol.BoardTaskApprovalRef{}}

	env := newCodingTaskEnv(t, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		e.execInputs <- spec.Spec.Goal
		if strings.Contains(spec.Spec.Goal, retryMethodMarker) || strings.Contains(spec.Spec.Goal, "授权来源") {
			return writeFixedMain(ctx, spec, obs)
		}
		if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "OLD-NATIVE-TRANSCRIPT"}); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(codingMainBuggy+"\n// OLD-PATCH-CONTENT\n"), 0o600)
	})
	env.cfg.WorkspaceID = workspace
	env.planModel = func(ctx context.Context, prompt codingsop.RenderedPrompt) (string, error) {
		e.plans <- prompt.User
		return codingFixturePlan(ctx, prompt)
	}
	e.b = env.start(t, env.rtDir)
	return e
}

func (e *retryExperienceEnv) connection(t *testing.T, path string) string {
	t.Helper()
	connection, _ := json.Marshal(map[string]string{
		"url": e.b.ts.URL, "token": "token-0123456789", "backend_instance_id": e.b.svc.InstanceID(),
	})
	if err := os.WriteFile(path, connection, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (e *retryExperienceEnv) failedTask(t *testing.T, title string) (goalbook.Goal, uiprotocol.TaskDetailOut) {
	t.Helper()
	return e.createTask(t, title, "修复库存边界", taskruntime.StageVerificationFail)
}

func (e *retryExperienceEnv) createTask(t *testing.T, title, objective string, stage taskruntime.Stage) (goalbook.Goal, uiprotocol.TaskDetailOut) {
	t.Helper()
	board, prob := e.b.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := board.CreateTopic(goalbook.CreateTopicInput{CommandID: "topic-" + title, Title: title})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := board.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "goal-" + title, TopicID: topic.ID, Title: title, Objective: objective,
		Suite: &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision, Dimensions: &goalbook.Dimensions{Intent: "modify_code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	task := submitBoundCoding(t, e.b.cli, e.b.svc, g, codingInternalCmdID("submit", g.ID, g.ID, 0))
	permit := waitOpenCodingPermission(t, e.b.svc, task)
	e.initialPermissions[task] = permit
	approveCodingPermission(t, e.b.cli, e.b.svc, task, codingInternalCmdID("approve", task, task, 0), permit)
	d := waitCodingTaskState(t, e.b.cli, task, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(stage)
	})
	requireRetryInput(t, e.capture(t, e.plans), "")
	requireRetryInput(t, e.capture(t, e.execInputs), "")
	return g, d
}

func (e *retryExperienceEnv) approve(t *testing.T, task, cmd string) {
	t.Helper()
	permit := waitOpenCodingPermission(t, e.b.svc, task)
	approveCodingPermission(t, e.b.cli, e.b.svc, task, cmd, permit)
}

func (e *retryExperienceEnv) retryArgs(task uiprotocol.TaskDetailOut, cmd string) uiprotocol.TasksRetryArgs {
	return uiprotocol.TasksRetryArgs{TaskID: task.TaskID, ExpectedBackendInstanceID: e.b.svc.InstanceID(), ExpectedRevision: task.Revision, CommandID: cmd}
}

func (e *retryExperienceEnv) retry(t *testing.T, task uiprotocol.TaskDetailOut, cmd string) uiprotocol.TaskDetailOut {
	t.Helper()
	var out uiprotocol.TaskDetailOut
	if err := e.b.cli.Call(context.Background(), uiprotocol.FuncTasksRetry, e.retryArgs(task, cmd), &out); err != nil {
		t.Fatalf("retry %q: %v", cmd, err)
	}
	return out
}

func (e *retryExperienceEnv) capture(t *testing.T, in <-chan string) string {
	t.Helper()
	select {
	case text := <-in:
		return text
	case <-time.After(5 * time.Second):
		t.Fatal("planner or executor input was not captured")
		return ""
	}
}

func requireRetryInput(t *testing.T, input, want string) {
	t.Helper()
	if want != "" && !strings.Contains(input, want) || want == "" && strings.Contains(input, "[TEDA RETRY_METHODS_JSON]") {
		t.Fatalf("wrong retry input, want method %q:\n%s", want, input)
	}
	for _, blocked := range []string{"OLD-NATIVE-TRANSCRIPT", "OLD-PATCH-CONTENT", "OTHER-GOAL-METHOD", "EXPIRED-METHOD", "REVOKED-METHOD", "PRIVATE-CANDIDATE-METHOD"} {
		if strings.Contains(input, blocked) {
			t.Fatalf("retry input contained %q", blocked)
		}
	}
}

func retryExperienceEntry(ref, text, origin, sourceGoal, verifier string) knowledge.Entry {
	id, _, _ := strings.Cut(ref, "@")
	digest := knowledge.Digest([]byte(text))
	return knowledge.Entry{
		EvidenceRef: ref, ContextItemID: id, Revision: 1, ResourceKind: knowledge.ResourceKindExperience,
		OriginTaskID: origin, Title: "审核方法", Text: text, SourceText: text,
		Tags: map[string][]string{"intent": {"modify_code"}}, ObjectScope: map[string]string{"goal_id": sourceGoal},
		Source:     knowledge.Source{SnapshotRef: digest, UpstreamVersion: "reviewed", Locator: "candidate.method", ContentDigest: digest, SpanDigest: digest},
		Validation: knowledge.Validation{SourceFaithfulness: "pass", ProfessionalCorrectness: "pass", TaskApplicability: "pass", RecordRef: "review-" + id},
		FactStatus: "current", Lifecycle: "present", ValidFrom: time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339),
		ExperienceConditions: &knowledge.ExperienceConditions{Applicable: map[string][]string{"intent": {"modify_code"}},
			Excluded: map[string][]string{"intent": {"pick_style"}}},
		ExperienceReview: &knowledge.ExperienceReview{ProposalDigest: digest, Reviewer: "fixture-reviewer", SourceDigest: digest,
			PositiveDigest: knowledge.Digest([]byte("positive")), NegativeDigest: knowledge.Digest([]byte("negative")),
			PositiveTask: origin + "-positive", NegativeTask: origin + "-negative", VerifierDigest: verifier, ReviewedAt: time.Now().UTC().Format(time.RFC3339)},
	}
}
