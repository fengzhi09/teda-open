package backend

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"teda/internal/codingsop"
	"teda/internal/experience"
	"teda/internal/goalbook"
	"teda/internal/governance"
	"teda/internal/knowledge"
	"teda/internal/roleprompt"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func TestT148ObservedSkillReviewAndTaskRevocation(t *testing.T) {
	root := t.TempDir()
	binary, catalog := filepath.Join(root, "teda"), filepath.Join(root, "catalog.json")
	if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/teda").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}
	prompts, err := filepath.Abs("../../runtime/prompts")
	if err != nil {
		t.Fatal(err)
	}
	if err := roleprompt.Configure(prompts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roleprompt.Configure("") })
	t.Setenv(knowledge.RetryExperienceCatalogEnv, catalog)
	t.Setenv(knowledge.DefaultCredentialEnv, "fixture-chain-token")
	t.Setenv("TEDA_PURPOSE", "coding")

	a := &retryExperienceEnv{workspace: "experience-chain-a", plans: make(chan string, 16), execInputs: make(chan string, 16)}
	env := newCodingTaskEnv(t, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		a.execInputs <- spec.Spec.Goal
		return watchTestExecute(ctx, spec, obs)
	})
	configureWatchVerifier(t, env)
	env.cfg.WorkspaceID = a.workspace
	env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
	env.planModel = func(ctx context.Context, prompt codingsop.RenderedPrompt) (string, error) {
		a.plans <- prompt.User
		return codingFixturePlan(ctx, prompt)
	}
	a.b = env.start(t, env.rtDir)
	b := newRetryExperienceEnv(t, "experience-chain-b")
	conn := a.connection(t, filepath.Join(root, "a.json"))
	bConn := b.connection(t, filepath.Join(root, "b.json"))

	var calls atomic.Int32
	calls.Store(4) // Reuse the watch fixture's L2 and L3 reply slots.
	model := newWatchModelFixture(t, &calls, make(chan struct{}))
	modelPath := filepath.Join(root, "model.json")
	raw, _ := json.Marshal(map[string]any{"mode": "independent", "model": map[string]string{
		"base_url": model.URL, "model": "watch-fixture", "api_key": "watch-fixture-key",
	}})
	if err := os.WriteFile(modelPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := func(want string, args ...string) string {
		t.Helper()
		raw, err := exec.Command(binary, args...).CombinedOutput()
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(string(raw), want)) {
			t.Fatalf("%v: %v\n%s", args, err, raw)
		}
		return string(raw)
	}
	watch := func(budget string) governance.WatchStatus {
		var status governance.WatchStatus
		out := cmd("", "governance", "watch", "--dir", filepath.Join(root, "watch"), "--workspace", a.workspace,
			"--project", "ws-main", "--prompt-dir", prompts, "--allow-model", "--allow-cross-task", "--max-model-calls", budget,
			"--backend-config", conn, "--model-config", modelPath, "--once")
		if err := json.Unmarshal([]byte(out), &status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	if status := watch("2"); len(status.Tasks) != 0 {
		t.Fatalf("unexpected initial tasks: %+v", status.Tasks)
	}

	submit := func(name, intent string, stage taskruntime.Stage) (goalbook.Goal, uiprotocol.TaskDetailOut) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(env.wsDir, "README.md"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		store, prob := a.b.svc.openBoardStore()
		if prob != nil {
			t.Fatal(prob)
		}
		topic, _, err := store.CreateTopic(goalbook.CreateTopicInput{CommandID: "topic-" + name, Title: name})
		if err != nil {
			t.Fatal(err)
		}
		goal, _, err := store.CreateGoal(goalbook.CreateGoalInput{
			CommandID: "goal-" + name, TopicID: topic.ID, Title: name, Objective: "PRIVATE-OBJECTIVE " + name,
			Suite: &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision,
				Dimensions: &goalbook.Dimensions{Intent: intent}},
		})
		if err != nil {
			t.Fatal(err)
		}
		task := submitBoundCoding(t, a.b.cli, a.b.svc, goal, "submit-"+name)
		a.approve(t, task, "approve-"+name)
		detail := waitCodingTaskState(t, a.b.cli, task, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(stage) })
		requireRetryInput(t, a.capture(t, a.plans), "")
		requireRetryInput(t, a.capture(t, a.execInputs), "")
		return goal, detail
	}
	sourceGoal, source := submit("source", "modify_code", taskruntime.StageSucceeded)
	status := watch("2")
	row := status.Tasks[source.TaskID+"/"+source.Runs[0].Run]
	if calls.Load() != 6 || status.ModelCalls != 2 || row == nil || row.Candidate == nil || row.Candidate.Review != "pending" {
		t.Fatalf("missing automatically generated L2/L3 candidate: %+v calls=%d", row, calls.Load())
	}
	skill, err := os.ReadFile(row.Candidate.Skill)
	if err != nil || !strings.Contains(string(skill), "验收器版本变化") || strings.Contains(string(skill), "PRIVATE-") {
		t.Fatalf("unexpected skill: %v\n%s", err, skill)
	}
	var p experience.Proposal
	raw, err = os.ReadFile(row.Candidate.Proposal)
	if err != nil || json.Unmarshal(raw, &p) != nil || p.Digest() != row.Candidate.Digest ||
		p.SourceRun != source.Runs[0].Run || p.L2Revision == "" || p.L3Revision == "" || p.Model != "watch-fixture" {
		t.Fatalf("candidate source or versions missing: %v %+v", err, p)
	}

	_, positive := submit("positive-sample", "modify_code", taskruntime.StageSucceeded)
	excludedGoal, excluded := submit("excluded-sample", "pick_style", taskruntime.StageSucceeded)
	targetGoal, target := submit("negative-retry-target", "modify_code", taskruntime.StageVerificationFail)
	controlGoal, control := submit("negative-control", "modify_code", taskruntime.StageVerificationFail)
	foreignGoal, foreign := b.createTask(t, "negative-retry-target", "PRIVATE-OBJECTIVE negative-retry-target", taskruntime.StageVerificationFail)
	k := func(want, command string, flags ...string) string {
		t.Helper()
		return cmd(want, append([]string{"knowledge", "experience", command, "--catalog", catalog}, flags...)...)
	}
	bind := func(connection string, goal goalbook.Goal, d uiprotocol.TaskDetailOut) {
		t.Helper()
		k("", "bind", "--backend-config", connection, "--task", d.TaskID, "--goal", goal.ID,
			"--subject", "fixture", "--purpose", "coding", "--recipient", "local-coder")
	}
	bind(conn, sourceGoal, source)
	bind(conn, targetGoal, target)
	bind(conn, controlGoal, control)
	bind(conn, excludedGoal, excluded)
	bind(bConn, foreignGoal, foreign)
	failed := func(task string) uiprotocol.TaskDetailOut {
		t.Helper()
		return waitCodingTaskState(t, a.b.cli, task, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageVerificationFail) })
	}
	executeRetry := func(d uiprotocol.TaskDetailOut, id, want string) uiprotocol.TaskDetailOut {
		t.Helper()
		retry := a.retry(t, d, id)
		if retry.Runs[0].Run == d.Runs[0].Run || retry.Attempts != d.Attempts+1 {
			t.Fatalf("retry did not launch original task in a fresh run: %+v", retry.Runs)
		}
		requireRetryInput(t, a.capture(t, a.plans), want)
		a.approve(t, d.TaskID, id+"-approve")
		requireRetryInput(t, a.capture(t, a.execInputs), want)
		return failed(d.TaskID)
	}
	base := executeRetry(target, "no-review", "")
	publish := func(want, positiveTask, negativeTask string) string {
		t.Helper()
		return k(want, "publish", "--backend-config", conn, "--proposal", row.Candidate.Proposal,
			"--approve-digest", p.Digest(), "--subject", "fixture", "--purpose", "coding", "--reviewer", "fixture-reviewer",
			"--positive-task", positiveTask, "--negative-task", negativeTask)
	}
	publish("样本未支持", excluded.TaskID, positive.TaskID)
	var published struct {
		Status string `json:"status"`
		Ref    string `json:"evidence_ref"`
	}
	if out := publish("", positive.TaskID, excluded.TaskID); json.Unmarshal([]byte(out), &published) != nil || published.Status != "private_verified" || published.Ref == "" {
		t.Fatalf("publication receipt: %s", out)
	}
	grant := func(want, connection string, goal goalbook.Goal, d uiprotocol.TaskDetailOut) {
		t.Helper()
		out := k(want, "grant", "--backend-config", connection, "--task", d.TaskID, "--confirm-goal", goal.ID,
			"--subject", "fixture", "--purpose", "coding", "--ref", published.Ref)
		if want == "" {
			var receipt knowledge.ExperienceAccessReceipt
			if json.Unmarshal([]byte(out), &receipt) != nil || receipt.Status != "task_access_granted" ||
				receipt.EvidenceRef != published.Ref || receipt.TaskID != d.TaskID || receipt.BindingRevision < 2 {
				t.Fatalf("grant receipt: %s", out)
			}
		}
	}
	grant("范围", bConn, foreignGoal, foreign)
	k("仅可撤销", "revoke", "--task", foreign.TaskID, "--subject", "fixture", "--purpose", "coding", "--ref", published.Ref)
	grant("范围", conn, excludedGoal, excluded)
	grant("", conn, targetGoal, target)
	grant("", conn, controlGoal, control)
	method := p.Technique.Method
	with := executeRetry(base, "with-reviewed", method)
	r := with.Runs[0].RetryExperience
	if r == nil || r.Status != "selected_for_execution" || len(r.Refs) != 1 || r.Refs[0].EvidenceRef != published.Ref ||
		r.Refs[0].Revision != 1 || r.Refs[0].Digest != knowledge.Digest([]byte(method)) {
		t.Fatalf("retry provenance mismatch: %+v", r)
	}
	a.retry(t, with, "before-revocation")
	requireRetryInput(t, a.capture(t, a.plans), method)
	beforePermit := waitOpenCodingPermission(t, a.b.svc, target.TaskID)
	revoke := func() string {
		return k("", "revoke", "--task", target.TaskID, "--subject", "fixture", "--purpose", "coding", "--ref", published.Ref)
	}
	revoked := revoke()
	var receipt knowledge.ExperienceAccessReceipt
	if json.Unmarshal([]byte(revoked), &receipt) != nil || receipt.TaskID != target.TaskID ||
		receipt.EvidenceRef != published.Ref || receipt.Status != "task_access_revoked" || revoke() != revoked {
		t.Fatalf("task revocation receipt: %s", revoked)
	}
	grant("", conn, targetGoal, target)
	approveCodingPermission(t, a.b.cli, a.b.svc, target.TaskID, "approve-stale-plan", beforePermit)
	blocked := waitCodingTaskState(t, a.b.cli, target.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageFailed)
	})
	if report := blocked.Runs[0].RetryExperience; report == nil || report.Status != "changed_before_execution" {
		t.Fatalf("old plan crossed revocation: %+v", report)
	}
	select {
	case got := <-a.execInputs:
		t.Fatalf("executor received revoked plan: %s", got)
	default:
	}
	revoke()
	after := a.retry(t, blocked, "after-revocation")
	requireRetryInput(t, a.capture(t, a.plans), "")
	currentPermit := waitOpenCodingPermission(t, a.b.svc, target.TaskID)
	stale := uiprotocol.TasksRespondArgs{CommandID: "approve-revoked-run", TaskID: target.TaskID,
		Run: beforePermit.Run, GrantEpoch: beforePermit.GrantEpoch, PermissionRef: beforePermit.PermissionRef,
		OptionID: uiprotocol.TaskPermissionAllowOnce, ExpectedRevision: currentPermit.TaskRevision,
		ExpectedBackendInstanceID: a.b.svc.InstanceID(),
	}
	if err := a.b.cli.Call(context.Background(), uiprotocol.FuncTasksRespond, stale, &uiprotocol.TaskDetailOut{}); err == nil {
		t.Fatal("approval from the revoked run opened the fresh retry")
	}
	a.approve(t, target.TaskID, "after-revocation-approve")
	requireRetryInput(t, a.capture(t, a.execInputs), "")
	after = failed(after.TaskID)
	if after.Runs[0].RetryExperience == nil || after.Runs[0].RetryExperience.Status != "no_applicable_verified_method" {
		t.Fatalf("revoked retry report: %+v", after.Runs[0].RetryExperience)
	}
	executeRetry(control, "other-grant-survives", method)
	b.retry(t, foreign, "foreign-retry")
	requireRetryInput(t, b.capture(t, b.plans), "")
	b.approve(t, foreign.TaskID, "foreign-approve")
	requireRetryInput(t, b.capture(t, b.execInputs), "")

	state, err := knowledge.NewStore(catalog).Current()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := state.Entry(published.Ref)
	if !ok || entry.FactStatus != "current" || entry.ExperienceReview == nil ||
		entry.ExperienceReview.ProposalDigest != p.Digest() || entry.ExperienceReview.SourceDigest != p.SourceDigest ||
		entry.ExperienceReview.PositiveTask != positive.TaskID || entry.ExperienceReview.NegativeTask != excluded.TaskID {
		t.Fatalf("review receipt lost after task revocation: %+v", entry)
	}
	t.Logf("candidate=%s model=%s l2=%s l3=%s verifier=%s", p.Digest(), p.Model, p.L2Revision, p.L3Revision, entry.ExperienceReview.VerifierDigest)
	t.Logf("same task=%s baseline=%s authorized=%s revoked=%s method=%s", target.TaskID, base.Runs[0].Run, with.Runs[0].Run, after.Runs[0].Run, r.Refs[0].Digest)
}
