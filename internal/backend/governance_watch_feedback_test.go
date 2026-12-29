package backend

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/feedback"
	"teda/internal/goalbook"
	"teda/internal/governance"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func testGovernanceLifecycleFeedback(t *testing.T, binary, prompts string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("feedback uses owner-verified host directories")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	const workspace = "t137-lifecycle-fixture"
	const project = "ws-main"
	env := newCodingTaskEnv(t, watchTestExecute)
	env.cfg.WorkspaceID = workspace
	env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
	private := filepath.Join(root, "feedback-host")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(private, "config.json")
	t.Setenv(feedback.HostConfigEnv, config)
	identity := feedback.HostIdentity{WorkspaceID: workspace, ProjectID: project, ProjectRoot: env.wsDir}
	writeGrant := func(scope string, read bool) {
		t.Helper()
		reg := map[string]any{"id": "fixture", "workspace_id": workspace, "project_id": project, "project_root": env.wsDir,
			"permission_scope": scope, "scorer_version": "fixture-v1", "collect": true, "read": read,
			"labels": []feedback.HostLabels{{BSPID: "fixture", BSPRevision: "v1", Industry: "coding", Profession: "developer"}}}
		body, _ := json.Marshal(map[string]any{"registrations": []any{reg}})
		temp := config + ".new"
		if err := os.WriteFile(temp, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(temp, config); err != nil {
			t.Fatal(err)
		}
	}
	writeGrant("grant-first", true)
	b := env.start(t, env.rtDir)
	conn := filepath.Join(root, "connection.json")
	connect := func() {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"url": b.ts.URL, "token": env.cfg.Token, "backend_instance_id": b.svc.InstanceID()})
		if err := os.WriteFile(conn, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	connect()
	var calls atomic.Int32
	model := newWatchModelFixture(t, &calls, make(chan struct{}))
	modelPath := filepath.Join(root, "model.json")
	raw, _ := json.Marshal(map[string]any{"mode": "independent", "model": map[string]string{
		"base_url": model.URL, "model": "watch-fixture", "api_key": "watch-fixture-key",
	}})
	if err := os.WriteFile(modelPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "watch")
	poll := func(extra ...string) governance.WatchStatus {
		t.Helper()
		args := []string{"governance", "watch", "--dir", dir, "--workspace", workspace, "--project", project,
			"--prompt-dir", prompts, "--allow-model", "--allow-cross-task", "--max-model-calls", "1",
			"--backend-config", conn, "--model-config", modelPath, "--observe-feedback", "--once"}
		raw, err := exec.Command(binary, append(args, extra...)...).CombinedOutput()
		var status governance.WatchStatus
		if err != nil || json.Unmarshal(raw, &status) != nil {
			t.Fatalf("governance watch: %v\n%s", err, raw)
		}
		if calls.Load() != 0 || status.ModelCalls != 0 || strings.Contains(string(raw), "PRIVATE-") {
			t.Fatalf("observation dispatched a model or exposed private content: %s", raw)
		}
		return status
	}
	board, prob := b.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := board.CreateTopic(goalbook.CreateTopicInput{Title: "PRIVATE-topic"})
	if err != nil {
		t.Fatal(err)
	}
	goal, _, err := board.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "positive-lifecycle",
		Objective: "PRIVATE-objective", Suite: &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision,
			Dimensions: &goalbook.Dimensions{Intent: "modify_code"}}})
	if err != nil {
		t.Fatal(err)
	}
	taskID := submitBoundCoding(t, b.cli, b.svc, goal, "submit-lifecycle-fixture")
	_ = waitOpenCodingPermission(t, b.svc, taskID)
	initial, err := feedback.PageHostWindow(context.Background(), identity, "", 0, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	var domainHandling string
	var delegation bool
	for _, receipt := range initial.Receipts {
		if h := receipt.Fact.Handling; h != nil && h.TaskID == taskID && h.Layer == "L3" {
			domainHandling = h.ID
		}
		if d := receipt.Fact.Delegation; d != nil && d.TaskID == taskID && d.FromLayer == "L3" && d.ToLayer == "L2" {
			delegation = true
		}
	}
	if domainHandling == "" || !delegation {
		t.Fatalf("coding workflow did not produce actual handling and delegation: %+v", initial)
	}

	status := poll()
	runtimeState := status.Lifecycle[uiprotocol.ObservationTaskRuntime]
	feedbackState := status.Lifecycle[uiprotocol.ObservationFeedback]
	if len(status.Tasks) != 0 || !slices.ContainsFunc(runtimeState.Baseline, func(e uiprotocol.ObservationEvent) bool {
		return e.TaskID == taskID && e.WaitingApproval && e.Action == "observed"
	}) || feedbackState.State != "current" || feedbackState.AfterSeq != initial.ThroughSeq || len(feedbackState.Recent) != 0 {
		t.Fatalf("initial waiting task or feedback readiness missing: %+v %+v", runtimeState, feedbackState)
	}
	question, _, err := board.Ask(goalbook.AskInput{GoalID: goal.ID,
		QuestionSpec: goalbook.QuestionSpec{Kind: goalbook.QuestionText, Prompt: "PRIVATE-question"}})
	if err != nil {
		t.Fatal(err)
	}
	record := func(id string, fact feedback.Fact) {
		t.Helper()
		fact.EventID, fact.EvidenceID, fact.At = id, "PRIVATE-host-evidence", time.Now().UTC()
		if err := feedback.RecordHost(context.Background(), identity, fact); err != nil {
			t.Fatal(err)
		}
	}
	ask := feedback.Ask{HandlingID: domainHandling, Tool: "teda_ask_user", TargetRef: "PRIVATE-gateway-target",
		CommandID: "PRIVATE-gateway-command", Phase: "entry"}
	record("gateway-entry", feedback.Fact{Ask: &ask})
	ask.Phase = "sent"
	record("gateway-sent", feedback.Fact{Ask: &ask})

	status = poll()
	feedbackState = status.Lifecycle[uiprotocol.ObservationFeedback]
	goalState := status.Lifecycle[uiprotocol.ObservationGoalbook]
	firstBinding := feedbackState.SourceBinding
	if firstBinding == "" || feedbackState.AfterSeq < initial.ThroughSeq+2 || feedbackState.Summary["waiting"].State != "sent" ||
		!slices.ContainsFunc(goalState.Recent, func(e uiprotocol.ObservationEvent) bool {
			return e.QuestionID == question.PendingQuestion.ID && e.QuestionState == "pending"
		}) {
		t.Fatalf("missing gateway entry or goal question: %+v %+v", feedbackState, goalState)
	}

	if _, _, err := board.Answer(context.Background(), goalbook.AnswerInput{GoalID: goal.ID, QuestionID: question.PendingQuestion.ID, Text: "PRIVATE-answer"}); err != nil {
		t.Fatal(err)
	}
	approveCodingPermission(t, b.cli, b.svc, taskID, "approve-lifecycle-fixture", waitOpenCodingPermission(t, b.svc, taskID))
	waitCodingTaskListStage(t, b.cli, taskID, string(taskruntime.StageSucceeded))
	ask.Phase = "answered"
	record("gateway-answered", feedback.Fact{Ask: &ask})
	b.stop()
	b = env.start(t, env.rtDir)
	connect()
	status = poll()
	runtimeState, feedbackState = status.Lifecycle[uiprotocol.ObservationTaskRuntime], status.Lifecycle[uiprotocol.ObservationFeedback]
	if feedbackState.SourceBinding != firstBinding || feedbackState.AfterSeq < initial.ThroughSeq+3 ||
		!slices.ContainsFunc(feedbackState.Recent, func(e uiprotocol.ObservationEvent) bool { return e.Action == "ask" && e.State == "answered" }) ||
		!slices.ContainsFunc(feedbackState.Recent, func(e uiprotocol.ObservationEvent) bool { return e.Action == "disposition" }) || !slices.ContainsFunc(runtimeState.Recent, func(e uiprotocol.ObservationEvent) bool {
		return e.TaskID == taskID && e.Action == "completed"
	}) {
		t.Fatalf("restart lost terminal task or reprocessed feedback: %+v %+v", runtimeState, feedbackState)
	}

	for _, event := range feedbackState.Recent {
		if event.Seq <= initial.ThroughSeq {
			t.Fatalf("initial coding history was replayed after restart: %+v", event)
		}
	}
	writeGrant("grant-first", false)
	for _, extra := range [][]string{nil, {"--rebind-feedback"}} {
		revoked := poll(extra...).Lifecycle[uiprotocol.ObservationFeedback]
		if !revoked.RebindRequired || len(revoked.RetiredGrants) != 1 || len(revoked.Recent) != 0 {
			t.Fatalf("feedback revocation did not persist: %+v", revoked)
		}
	}
	writeGrant("grant-first", true)
	for _, extra := range [][]string{nil, {"--rebind-feedback"}} {
		revoked := poll(extra...).Lifecycle[uiprotocol.ObservationFeedback]
		if !revoked.RebindRequired || len(revoked.Recent) != 0 || revoked.SourceBinding != firstBinding {
			t.Fatalf("restored grant accepted: %+v", revoked)
		}
	}
	writeGrant("grant-second", true)
	board, prob = b.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	newGoal, _, err := board.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "positive-rebound",
		Objective: "PRIVATE-new-goal", Suite: &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision,
			Dimensions: &goalbook.Dimensions{Intent: "modify_code"}}})
	if err != nil {
		t.Fatal(err)
	}
	newTask := submitBoundCoding(t, b.cli, b.svc, newGoal, "submit-rebound-fixture")
	_ = waitOpenCodingPermission(t, b.svc, newTask)
	newSource, err := feedback.PageHostWindow(context.Background(), identity, "", 0, nil, 100)
	if err != nil || newSource.ThroughSeq < 1 {
		t.Fatalf("replacement grant has no coding facts: %+v %v", newSource, err)
	}
	if old := poll().Lifecycle[uiprotocol.ObservationFeedback]; !old.RebindRequired || old.SourceBinding != firstBinding {
		t.Fatalf("new grant automatically reused prior watermark: %+v", old)
	}
	rebound := poll("--rebind-feedback").Lifecycle[uiprotocol.ObservationFeedback]
	if rebound.RebindRequired || rebound.SourceBinding == "" || rebound.SourceBinding == firstBinding ||
		rebound.AfterSeq != newSource.ThroughSeq || len(rebound.Recent) != 0 || !rebound.HistoryGap {
		t.Fatalf("rebound source inherited earlier evidence: %+v", rebound)
	}
	priorRuntime := poll().Lifecycle[uiprotocol.ObservationTaskRuntime]
	b.stop()
	b = env.start(t, filepath.Join(root, "reset-runtime"))
	connect()
	board, prob = b.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	resetGoal, _, err := board.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "positive-reset",
		Objective: "PRIVATE-reset-goal", Suite: &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision,
			Dimensions: &goalbook.Dimensions{Intent: "modify_code"}}})
	if err != nil {
		t.Fatal(err)
	}
	resetTask := submitBoundCoding(t, b.cli, b.svc, resetGoal, "submit-reset-fixture")
	_ = waitOpenCodingPermission(t, b.svc, resetTask)
	recovered := poll().Lifecycle[uiprotocol.ObservationTaskRuntime]
	if !recovered.HistoryGap || recovered.AfterSeq >= priorRuntime.AfterSeq || len(recovered.Recent) != len(priorRuntime.Recent) ||
		!slices.ContainsFunc(recovered.RecoveryBaseline, func(e uiprotocol.ObservationEvent) bool {
			return e.TaskID == resetTask && e.WaitingApproval
		}) {
		t.Fatalf("reset discarded old facts or missed the current task: before=%+v after=%+v", priorRuntime, recovered)
	}
	t.Log("真实后台与 CLI 核验在途等待、宿主反馈、终态、重启、撤权和新授权重新绑定。")
}
