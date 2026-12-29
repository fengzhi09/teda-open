package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/experience"
	"teda/internal/goalbook"
	"teda/internal/governance"
	"teda/internal/roleprompt"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

func TestT86GovernanceWatchCLI(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "teda")
	build := exec.Command("go", "build", "-o", binary, "../../cmd/teda")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	prompts, err := filepath.Abs("../../runtime/prompts")
	if err != nil {
		t.Fatal(err)
	}
	if err := roleprompt.Configure(prompts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roleprompt.Configure("") })

	env := newCodingTaskEnv(t, watchTestExecute)
	configureWatchVerifier(t, env)
	const workspace = "t86-workspace"
	env.cfg.WorkspaceID = workspace
	env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
	foreign := filepath.Join(root, "foreign")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	env.cfg.Tasks.Workspaces = append(env.cfg.Tasks.Workspaces, TaskWorkspace{Ref: "ws-other", Root: foreign, VerifierRefs: []string{"v-coding"}})
	b := env.start(t, env.rtDir)
	var calls atomic.Int32
	dispatchStarted := make(chan struct{})
	model := newWatchModelFixture(t, &calls, dispatchStarted)
	modelPath := filepath.Join(root, "model.json")
	raw, _ := json.Marshal(map[string]any{"mode": "independent", "model": map[string]string{
		"base_url": model.URL, "model": "watch-fixture", "api_key": "watch-fixture-key",
	}})
	if err := os.WriteFile(modelPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	connPath := filepath.Join(root, "connection.json")
	connect := func() {
		t.Helper()
		connection, _ := json.Marshal(map[string]string{
			"url": b.ts.URL, "token": env.cfg.Token, "backend_instance_id": b.svc.InstanceID(),
		})
		if err := os.WriteFile(connPath, connection, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	connect()
	dir := filepath.Join(root, "watch")
	command := func(max int, flags ...string) *exec.Cmd {
		args := []string{"governance", "watch", "--dir", dir, "--workspace", workspace, "--project", "ws-main", "--prompt-dir", prompts,
			"--allow-model", "--allow-cross-task", "--max-model-calls", strconv.Itoa(max), "--backend-config", connPath,
			"--model-config", modelPath, "--interval", "25ms"}
		return exec.Command(binary, append(args, flags...)...)
	}
	readStatus := func(cmd *exec.Cmd) governance.WatchStatus {
		t.Helper()
		raw, err := cmd.CombinedOutput()
		var status governance.WatchStatus
		if err != nil || json.Unmarshal(raw, &status) != nil {
			t.Fatalf("watch status: %v\n%s", err, raw)
		}
		return status
	}
	submit := func(title string, want taskruntime.Stage) string {
		t.Helper()
		store, prob := b.svc.openBoardStore()
		if prob != nil {
			t.Fatal(prob)
		}
		topic, _, err := store.CreateTopic(goalbook.CreateTopicInput{CommandID: "topic-" + title, Title: title})
		if err != nil {
			t.Fatal(err)
		}
		g, _, err := store.CreateGoal(goalbook.CreateGoalInput{
			CommandID: "goal-" + title, TopicID: topic.ID, Title: title, Objective: "PRIVATE-OBJECTIVE " + title,
			Suite: &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision,
				Dimensions: &goalbook.Dimensions{Intent: "modify_code"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		task := submitBoundCoding(t, b.cli, b.svc, g, "submit-"+title)
		permit := waitOpenCodingPermission(t, b.svc, task)
		approveCodingPermission(t, b.cli, b.svc, task, "approve-"+title, permit)
		waitCodingTaskListStage(t, b.cli, task, string(want))
		return task
	}

	historical := submit("historical", taskruntime.StageSucceeded)
	if out, err := command(5, "--allow-model=false", "--once").CombinedOutput(); err == nil {
		t.Fatalf("model authorization bypass: %s", out)
	}
	if state := readStatus(command(5, "--once")); len(state.Tasks) != 0 || calls.Load() != 0 {
		t.Fatalf("initial scan picked up history: %+v", state)
	}
	ok := submit("positive", taskruntime.StageSucceeded)
	failed := submit("negative", taskruntime.StageVerificationFail)
	state := readStatus(command(4, "--once"))
	if calls.Load() != 4 || state.ModelCalls != 4 || len(state.Tasks) != 2 || len(state.Batches) != 1 {
		t.Fatalf("initial batch: calls=%d state=%+v", calls.Load(), state)
	}
	for _, task := range state.Tasks {
		if task.Completion.TaskID == historical || task.Candidate != nil {
			t.Fatalf("history or over-budget candidate: %+v", task)
		}
	}
	var jobID string
	for id, batch := range state.Batches {
		if batch.State != governance.AwaitingReview {
			job, _ := os.ReadFile(filepath.Join(dir, id+".json"))
			t.Fatalf("expected manual review: %s %s", batch.State, job)
		}
		jobID = id
	}
	show, err := exec.Command(binary, "governance", "show", "--dir", dir, "--id", jobID).CombinedOutput()
	var job governance.Job
	if err != nil || json.Unmarshal(show, &job) != nil {
		t.Fatalf("show: %v %s", err, show)
	}
	var roles []string
	for _, report := range job.Reports {
		roles = append(roles, report.Role)
	}
	if !slices.Equal(roles, []string{"l5", "l4-route", "l3-debug", "l3-adviser"}) || len(job.Sources) != 2 || job.Candidate != "" ||
		job.Reports[2].Deviation == nil || job.Reports[2].Deviation.Step == "" {
		t.Fatalf("unexpected reports or candidate: %+v", job)
	}

	if out, err := exec.Command(binary, "governance", "approve", "--dir", dir, "--id", jobID,
		"--proposal", job.Proposal).CombinedOutput(); err != nil {
		t.Fatalf("approve the watched proposal: %v %s", err, out)
	}
	if out, err := exec.Command(binary, "governance", "work", "--dir", dir, "--id", jobID,
		"--backend-config", connPath, "--model-config", modelPath).CombinedOutput(); err == nil ||
		!strings.Contains(string(out), "预算") || calls.Load() != 4 {
		t.Fatalf("manual work bypassed the watch budget: %v %s", err, out)
	}
	store, err := governance.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.Read(jobID)
	if err != nil || pending.State != governance.Approved || pending.Candidate != "" {
		t.Fatalf("budget denial lost the approval or staged a candidate: %+v %v", pending, err)
	}

	// An offset-free page resumes from the exact last item and stays in the selected project.
	args := uiprotocol.TasksListArgs{WorkspaceRef: "ws-main", CompletedAfter: state.ActivatedAt.Format(time.RFC3339Nano),
		CompletedThrough: time.Now().UTC().Format(time.RFC3339Nano), Limit: 1}
	var page uiprotocol.TasksListOut
	if err := b.cli.Call(context.Background(), uiprotocol.FuncTasksList, args, &page); err != nil || !page.HasMore ||
		len(page.Completions) != 1 || page.Completions[0].TaskID != ok || len(page.Tasks) != 0 {
		t.Fatalf("first completion page: %+v %v", page, err)
	}
	args.Cursor, page = page.NextCursor, uiprotocol.TasksListOut{}
	if err := b.cli.Call(context.Background(), uiprotocol.FuncTasksList, args, &page); err != nil || page.HasMore ||
		len(page.Completions) != 1 || page.Completions[0].TaskID != failed {
		t.Fatalf("second completion page: %+v %v", page, err)
	}
	args.WorkspaceRef, args.Cursor, page = "ws-other", "", uiprotocol.TasksListOut{}
	if err := b.cli.Call(context.Background(), uiprotocol.FuncTasksList, args, &page); err != nil || len(page.Completions) != 0 {
		t.Fatalf("another project received task completions: %+v %v", page, err)
	}

	// The terminal source stays readable after a real backend restart.
	b.stop()
	b = env.start(t, env.rtDir)
	connect()
	watcher := command(6)
	if err := watcher.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if watcher.ProcessState == nil {
			_ = watcher.Process.Signal(os.Interrupt)
			_ = watcher.Wait()
		}
	}()
	var files []string
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) && len(files) == 0 {
		state = readStatus(exec.Command(binary, "governance", "watch-status", "--dir", dir))
		for _, task := range state.Tasks {
			if task.Completion.TaskID == ok && task.Experience == governance.PrivateCandidate {
				files = []string{task.Candidate.Proposal, task.Candidate.Skill}
				if task.Candidate.Review != "pending" || task.Evidence == "" || task.Candidate.Digest == "" {
					t.Fatalf("unbound experience candidate: %+v", task)
				}
			}
		}
		if len(files) == 0 {
			time.Sleep(30 * time.Millisecond)
		}
	}
	if len(files) != 2 || calls.Load() != 6 || state.ModelCalls != 6 {
		t.Fatalf("watch did not finish the candidate: calls=%d state=%+v", calls.Load(), state)
	}
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("candidate not private: %s %v", file, err)
		}
	}
	skill, err := os.ReadFile(files[1])
	if err != nil || !strings.Contains(string(skill), "反例") || !strings.Contains(string(skill), "待独立正反例") ||
		!strings.Contains(string(skill), "验收器复测边界") || strings.Contains(string(skill), "PRIVATE-OBJECTIVE") {
		t.Fatalf("skill content: %v\n%s", err, skill)
	}
	withdrawn := assertWatchSkillWithdrawal(t, binary, dir, state, ok, files[0])
	again := readStatus(command(6, "--once"))
	keptWithdrawal := false
	for _, task := range again.Tasks {
		if task.Completion.TaskID == ok && task.Experience == governance.Withdrawn &&
			task.Withdrawal != nil && task.Withdrawal.At.Equal(withdrawn.Withdrawal.At) {
			keptWithdrawal = true
		}
	}
	if calls.Load() != 6 || again.ModelCalls != 6 || len(again.Batches) != 1 || len(again.Tasks) != 2 || !keptWithdrawal {
		t.Fatalf("restart or concurrent one-shot dispatched duplicate work: %+v", again)
	}
	if err := watcher.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := watcher.Wait(); err != nil {
		t.Fatal(err)
	}
	submit("negative-unknown-first", taskruntime.StageVerificationFail)
	submit("negative-unknown-second", taskruntime.StageVerificationFail)
	state = readStatus(command(10, "--once"))
	unknown := watchUnknownCount(state)
	if unknown != 1 || calls.Load() != 7 {
		t.Fatalf("unknown should consume one request: %+v", state)
	}
	state = readStatus(command(10, "--once"))
	if watchUnknownCount(state) != 1 || calls.Load() != 7 {
		t.Fatalf("unknown was retried: %+v", state)
	}

	interruptedFirst := submit("negative-interrupted-first", taskruntime.StageVerificationFail)
	interruptedSecond := submit("negative-interrupted-second", taskruntime.StageVerificationFail)
	interrupted := command(11, "--once")
	if err := interrupted.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dispatchStarted:
	case <-time.After(6 * time.Second):
		_ = interrupted.Process.Kill()
		_ = interrupted.Wait()
		t.Fatal("interruption fixture did not receive the registered request")
	}
	if err := interrupted.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = interrupted.Wait()
	state = readStatus(command(11, "--once"))
	if watchUnknownCount(state) != 2 || calls.Load() != 8 || state.ModelCalls != 8 {
		t.Fatalf("interrupted dispatch was retried or lost: %+v", state)
	}
	var interruptedID string
	for id, batch := range state.Batches {
		if batch.Reason == "previous_dispatch_or_backend_unconfirmed" {
			interruptedID = id
		}
	}
	uncertain, err := store.Read(interruptedID)
	if err != nil || uncertain.State != governance.Unknown || uncertain.ObservationDispatch != "dispatch_possible" ||
		!slices.Equal(uncertain.Tasks, []string{interruptedFirst, interruptedSecond}) || len(uncertain.Sources) != 2 {
		t.Fatalf("ambiguous dispatch lost its original evidence or source assignments: %v %+v", err, uncertain)
	}
	for _, task := range state.Tasks {
		if (task.Completion.TaskID == interruptedFirst || task.Completion.TaskID == interruptedSecond) && task.Batch != interruptedID {
			t.Fatalf("ambiguous dispatch was released to another batch: %+v", task)
		}
	}
	candidateDigest := withdrawn.Candidate.Digest
	publish := func(path string) ([]byte, error) {
		return exec.Command(binary, "knowledge", "experience", "publish", "--proposal", path,
			"--approve-digest", candidateDigest, "--backend-config", connPath, "--catalog", filepath.Join(root, "catalog.json"),
			"--subject", "fixture", "--purpose", "coding", "--reviewer", "fixture-reviewer",
			"--positive-task", ok, "--negative-task", failed).CombinedOutput()
	}
	if out, err := publish(files[0]); err == nil || !strings.Contains(string(out), "候选已撤回") {
		t.Fatalf("withdrawn candidate reached publication: %v\n%s", err, out)
	}
	rawProposal, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(root, "copied-proposal.json")
	if err := os.WriteFile(copyPath, rawProposal, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := publish(copyPath); err == nil || !strings.Contains(string(out), "只能从原登记目录发布") {
		t.Fatalf("copied candidate reached publication: %v\n%s", err, out)
	}
	rapid := submit("negative-rapid-retry", taskruntime.StageVerificationFail)
	prior := waitCodingTaskState(t, b.cli, rapid, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageVerificationFail)
	})
	var retried uiprotocol.TaskDetailOut
	retry := uiprotocol.TasksRetryArgs{TaskID: rapid, ExpectedRevision: prior.Revision,
		ExpectedBackendInstanceID: b.svc.InstanceID(), CommandID: "watch-rapid-retry"}
	if err := b.cli.Call(context.Background(), uiprotocol.FuncTasksRetry, retry, &retried); err != nil {
		t.Fatal(err)
	}
	approveCodingPermission(t, b.cli, b.svc, rapid, "watch-rapid-approve", waitOpenCodingPermission(t, b.svc, rapid))
	current := waitCodingTaskState(t, b.cli, rapid, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageSucceeded)
	})
	other := submit("negative-rapid-companion", taskruntime.StageVerificationFail)
	b.stop()
	b = env.start(t, env.rtDir)
	connect()
	ev, err := experience.ReadEvidence(context.Background(), b.cli, rapid)
	if err != nil || !ev.MachineVerified || ev.HistoricalAttempts != 1 || ev.UnresolvedPrevious ||
		len(ev.Gaps) != 0 || len(ev.Receipts) == 0 {
		t.Fatalf("current run lacks complete evidence after retry: verified=%t prior=%d unresolved=%t gaps=%v receipts=%d err=%v",
			ev.MachineVerified, ev.HistoricalAttempts, ev.UnresolvedPrevious, ev.Gaps, len(ev.Receipts), err)
	}
	if len(current.Runs) != 1 || current.Steer != nil && len(current.Steer.PriorEvidence) != 0 {
		t.Fatal("ordinary retry exposed prior run details")
	}
	state = readStatus(command(14, "--once"))
	old := state.Tasks[rapid+"/"+prior.Runs[0].Run]
	newest := state.Tasks[rapid+"/"+current.Runs[0].Run]
	if old == nil || old.Experience != governance.Unknown || old.Observation != governance.Unknown ||
		old.ObservationReason != "source_run_superseded" || old.Completion.SupersededAt == "" ||
		old.Completion.Revision != prior.Revision || old.Completion.Stage != string(taskruntime.StageVerificationFail) ||
		old.Candidate != nil || old.Batch != "" {
		t.Fatalf("superseded coding run was lost or treated as current: %+v", old)
	}
	if newest == nil || newest.Completion.Revision != current.Revision || newest.Completion.SupersededAt != "" ||
		newest.Experience != governance.PrivateCandidate || newest.Candidate == nil ||
		calls.Load() != 14 || state.ModelCalls != 14 {
		t.Fatalf("new run was blocked or inherited old evidence: %+v, model calls=%d", newest, calls.Load())
	}
	var proposal experience.Proposal
	rawProposal, err = os.ReadFile(newest.Candidate.Proposal)
	if err != nil || json.Unmarshal(rawProposal, &proposal) != nil || proposal.SourceTask != rapid || proposal.SourceRun != current.Runs[0].Run {
		t.Fatalf("candidate is not bound to the new terminal run: %v %+v", err, proposal)
	}
	rawJob, err := os.ReadFile(filepath.Join(dir, newest.Batch+".json"))
	var rapidJob governance.Job
	if err != nil || json.Unmarshal(rawJob, &rapidJob) != nil || len(rapidJob.Sources) != 2 {
		t.Fatalf("missing rapid-retry governance job: %v %+v", err, rapidJob)
	}
	for i, source := range rapidJob.Sources {
		if source.TaskID == rapid && source.Run != current.Runs[0].Run || source.TaskID != rapid && source.TaskID != other {
			t.Fatalf("incorrect run in rapid-retry batch: %+v", source)
		}
		for _, event := range rapidJob.Evidence[i].Events {
			if event.Seq < source.FirstEventSeq {
				t.Fatalf("old-run event entered the new run's model input: %+v", event)
			}
		}
	}
	args = uiprotocol.TasksListArgs{WorkspaceRef: "ws-main", CompletedAfter: old.Completion.SupersededAt,
		CompletedThrough: time.Now().UTC().Format(time.RFC3339Nano), Limit: 1}
	page = uiprotocol.TasksListOut{}
	if err := b.cli.Call(context.Background(), uiprotocol.FuncTasksList, args, &page); err != nil || !page.HasMore ||
		len(page.Completions) != 1 || page.Completions[0].Run != prior.Runs[0].Run {
		t.Fatalf("superseded receipt missing at pagination boundary: %+v %v", page, err)
	}
	args.Cursor, page = page.NextCursor, uiprotocol.TasksListOut{}
	if err := b.cli.Call(context.Background(), uiprotocol.FuncTasksList, args, &page); err != nil ||
		len(page.Completions) != 1 || page.Completions[0].Run != current.Runs[0].Run {
		t.Fatalf("next page skipped or replaced the new run: %+v %v", page, err)
	}
	args.WorkspaceRef, args.Cursor, page = "ws-other", "", uiprotocol.TasksListOut{}
	if err := b.cli.Call(context.Background(), uiprotocol.FuncTasksList, args, &page); err != nil || len(page.Completions) != 0 {
		t.Fatalf("foreign project received an active or superseded completion: %+v %v", page, err)
	}
	if out, err := exec.Command(binary, "governance", "reject", "--dir", dir, "--id", rapidJob.ID,
		"--proposal", rapidJob.Proposal).CombinedOutput(); err != nil {
		t.Fatalf("reject newer batch: %v %s", err, out)
	}
	rejected, err := store.Read(rapidJob.ID)
	state = readStatus(exec.Command(binary, "governance", "watch-status", "--dir", dir))
	if err != nil || rejected.State != governance.Rejected || rejected.Candidate != "" || calls.Load() != 14 ||
		state.Batches[rapidJob.ID].State != governance.Rejected {
		t.Fatalf("rejected proposal dispatched work or staged a candidate: %+v %v", rejected, err)
	}

	state = readStatus(command(15, "--once"))
	if state.ModelCalls != 14 || calls.Load() != 14 {
		t.Fatalf("enlarging the approved budget unexpectedly dispatched: %+v", state)
	}
	repaired, err := exec.Command(binary, "governance", "work", "--dir", dir, "--id", jobID,
		"--backend-config", connPath, "--model-config", modelPath).CombinedOutput()
	if err != nil {
		t.Fatalf("repair after backend restart: %v %s", err, repaired)
	}
	repairedJob, err := store.Read(jobID)
	state = readStatus(exec.Command(binary, "governance", "watch-status", "--dir", dir))
	if err != nil || repairedJob.State != governance.AwaitingVerify || repairedJob.Candidate == "" || repairedJob.WorkInstance != b.svc.InstanceID() || repairedJob.Instance == repairedJob.WorkInstance ||
		state.ModelCalls != 15 || calls.Load() != 15 {
		t.Fatalf("repair did not keep the original job and shared budget after restart: %+v %v", repairedJob, err)
	}

	if state := readStatus(command(16, "--once")); state.ModelCalls != 15 {
		t.Fatalf("expected one remaining review call: %+v", state)
	}
	testWatchIndependentRetest(t, binary, connPath, modelPath, store, dir, prompts, repairedJob)
	state = readStatus(exec.Command(binary, "governance", "watch-status", "--dir", dir))
	if state.ModelCalls != 16 || calls.Load() != 16 || state.Batches[jobID].State != governance.Completed {
		t.Fatalf("independent retest did not close the watched batch: %+v", state)
	}

	t.Log("真实入口核验批次监测、撤回、快速重试后的旧运行回执，以及新运行的独立经验来源。")
	t.Run("LifecycleFeedback", func(t *testing.T) { testGovernanceLifecycleFeedback(t, binary, prompts) })
	t.Run("ResumeBeforeDispatch", func(t *testing.T) { testWatchBeforeDispatchRecovery(t, binary, prompts) })
}

func configureWatchVerifier(t *testing.T, env *codingTaskEnv) {
	t.Helper()
	profile := &env.cfg.Tasks.Verifiers[0].Profile
	profile.Image = "go@sha256:" + strings.Repeat("1", 64)
	profile.Argv = []string{"sh", "/checks/check.txt"}
	digest, err := verification.ProfileDigest(*profile, profile.Image)
	if err != nil {
		t.Fatal(err)
	}
	profile.Digest = digest
}

func testWatchIndependentRetest(t *testing.T, binary, sourceConn, modelPath string, store governance.Store, dir, prompts string, job *governance.Job) {
	t.Helper()
	reviewEnv := newCodingTaskEnv(t, watchTestExecute)
	configureWatchVerifier(t, reviewEnv)
	reviewEnv.cfg.WorkspaceID = "t147-independent"
	reviewEnv.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
	count := filepath.Join(t.TempDir(), "delivery-count")
	docker := makeBackendDeliveryFakeDocker(t, "main.go", "n < 5", count, "", "")
	reviewStore, err := verification.New(verification.Config{Root: reviewEnv.verify.root, Docker: docker})
	if err != nil {
		t.Fatal(err)
	}
	reviewEnv.cfg.Tasks.DeliveryApplier = reviewStore
	review := reviewEnv.start(t, reviewEnv.rtDir)

	approvedCopy := t.TempDir()
	if err := os.CopyFS(approvedCopy, os.DirFS(prompts)); err != nil {
		t.Fatal(err)
	}
	candidate, err := os.ReadFile(store.CandidatePath(job))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roleprompt.Save(context.Background(), approvedCopy, job.Target, job.Baseline, string(candidate)); err != nil {
		t.Fatal(err)
	}
	if err := roleprompt.Configure(approvedCopy); err != nil {
		t.Fatal(err)
	}
	_, g := createCodingBoardGoal(t, review.svc, "review", "复测原库存边界")
	task := submitBoundCoding(t, review.cli, review.svc, g, "submit-review")
	approveCodingPermission(t, review.cli, review.svc, task, "approve-review", waitOpenCodingPermission(t, review.svc, task))
	done := waitCodingTaskState(t, review.cli, task, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageSucceeded)
	})
	if err := roleprompt.Configure(prompts); err != nil {
		t.Fatal(err)
	}
	reviewRun := done.Runs[0]
	if reviewRun.CodingPrompts.Execute.SHA256 != job.Candidate {
		t.Fatalf("review run did not use candidate digest: %+v", reviewRun.CodingPrompts)
	}
	receipt := waitDeliveryRetestVerified(t, &deliveryBackendFixture{cli: review.cli}, task, reviewRun.Run, 5*time.Second, false)
	reviewConn := filepath.Join(t.TempDir(), "review-connection.json")
	raw, _ := json.Marshal(map[string]string{"url": review.ts.URL, "token": reviewEnv.cfg.Token, "backend_instance_id": review.svc.InstanceID()})
	if err := os.WriteFile(reviewConn, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	call := func(command string, args ...string) {
		t.Helper()
		flags := []string{"governance", command, "--dir", dir, "--id", job.ID, "--backend-config", sourceConn,
			"--model-config", modelPath, "--review-task", task, "--review-backend-config", reviewConn}
		if out, err := exec.Command(binary, append(flags, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", command, err, out)
		}
	}
	call("authorize-review", "--candidate", job.Candidate)
	call("work", "--review-run", reviewRun.Run, "--apply-id", receipt.Binding.ApplyID)
	verified, err := store.Read(job.ID)
	if err != nil || verified.State != governance.Completed || verified.Verification == nil ||
		verified.Verification.Report != receipt.ReportDigest || verified.Verification.Candidate != job.Candidate {
		t.Fatalf("governance verification did not reuse the independent receipt: %+v %v", verified, err)
	}
	if raw, err := os.ReadFile(count); err != nil || strings.Count(string(raw), "1") != 1 {
		t.Fatalf("governance read unexpectedly dispatched a second retest: %q %v", raw, err)
	}
}

func assertWatchSkillWithdrawal(t *testing.T, binary, dir string, state governance.WatchStatus, taskID, path string) governance.WatchTask {
	t.Helper()
	var previous *governance.WatchTask
	for _, task := range state.Tasks {
		if task.Completion.TaskID == taskID {
			previous = task
		}
	}
	if previous == nil || previous.Candidate == nil {
		t.Fatal("watch candidate is missing")
	}
	digest := previous.Candidate.Digest
	withdraw := func(ctx context.Context, target, hash string) *exec.Cmd {
		return exec.CommandContext(ctx, binary, "governance", "withdraw-skill", "--dir", target, "--proposal", hash)
	}
	assertRefused := func(target, hash string) {
		t.Helper()
		if out, err := withdraw(context.Background(), target, hash).CombinedOutput(); err == nil {
			t.Fatalf("unexpected withdrawal: %s", out)
		}
	}
	assertRefused(dir, strings.TrimPrefix(digest, "sha256:"))
	assertRefused(dir, "sha256:"+strings.Repeat("1", 64))
	assertRefused(t.TempDir(), digest)

	sourceFiles := map[string][]byte{}
	for _, name := range []string{"proposal.json", "source.json", "SKILL.md"} {
		file := filepath.Join(filepath.Dir(path), name)
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		sourceFiles[file] = raw
	}

	var proposal experience.Proposal
	if err := json.Unmarshal(sourceFiles[path], &proposal); err != nil || proposal.WatchSource == "" ||
		proposal.WatchSource != previous.Candidate.WatchSource || proposal.Digest() != digest {
		t.Fatalf("watch source is not part of the candidate digest: %v", err)
	}
	copyPath := filepath.Join(t.TempDir(), "copied-proposal.json")
	if err := os.WriteFile(copyPath, sourceFiles[path], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := governance.GuardSkillPublication(context.Background(), copyPath, proposal); err == nil {
		t.Fatal("copied watched proposal can enter the ordinary publication path")
	}

	release, err := governance.GuardSkillPublication(context.Background(), path, proposal)
	if err != nil {
		t.Fatalf("valid original proposal cannot be held for publishing: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	out, err := withdraw(ctx, dir, digest).CombinedOutput()
	deadline := errors.Is(ctx.Err(), context.DeadlineExceeded)
	cancel()
	release()
	if err == nil || !deadline {
		t.Fatalf("withdraw did not wait for publication lock: %v %s", err, out)
	}

	type attempt struct {
		out []byte
		err error
	}
	results := make(chan attempt, 2)
	for range 2 {
		go func() {
			out, err := withdraw(context.Background(), dir, digest).CombinedOutput()
			results <- attempt{out: out, err: err}
		}()
	}
	var received [2]governance.WatchTask
	for n := range received {
		r := <-results
		if r.err != nil || json.Unmarshal(r.out, &received[n]) != nil {
			t.Fatalf("withdrawal failed: %v %s", r.err, r.out)
		}
	}
	first, second := received[0], received[1]
	if first.Experience != governance.Withdrawn || first.Withdrawal == nil || second.Withdrawal == nil ||
		*first.Withdrawal != *second.Withdrawal || first.Withdrawal.Digest != digest ||
		first.Withdrawal.By == "" || first.Withdrawal.At.IsZero() || first.Candidate == nil ||
		*first.Candidate != *previous.Candidate || first.Evidence != previous.Evidence {
		t.Fatalf("withdrawal receipt inconsistent or changed candidate/evidence: %+v / %+v", first, second)
	}
	if _, err := governance.GuardSkillPublication(context.Background(), path, proposal); err == nil || !strings.Contains(err.Error(), "已撤回") {
		t.Fatalf("withdrawn original can enter publication: %v", err)
	}
	alias := filepath.Join(filepath.Dir(path), "alias.json")
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := governance.GuardSkillPublication(context.Background(), alias, proposal); err == nil {
		t.Fatal("same-directory alias can enter publication")
	}
	for file, original := range sourceFiles {
		raw, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(original, raw) {
			t.Fatalf("withdrawal altered audit file %s: %v", filepath.Base(file), err)
		}
	}
	return first
}

func watchUnknownCount(state governance.WatchStatus) int {
	count := 0
	for _, batch := range state.Batches {
		if batch.State == governance.Unknown {
			count++
		}
	}
	return count
}

func watchTestExecute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
	dispatch := runmodel.DispatchFor(spec.Task, spec.Run, taskruntime.UsagePhaseImplement)
	for _, row := range []struct {
		kind   runmodel.EventKind
		status runmodel.DispatchStatus
	}{{runmodel.EventRunStarted, runmodel.DispatchAccepted}, {runmodel.EventRunEnded, runmodel.DispatchReported}} {
		if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: row.kind, Text: "PRIVATE-NATIVE-TRANSCRIPT",
			Dispatch: &runmodel.DispatchReceipt{ID: dispatch, Status: row.status}, At: time.Now()}); err != nil {
			return err
		}
	}
	if strings.Contains(spec.Spec.Goal, "negative") && !(strings.Contains(spec.Spec.Goal, "rapid-retry") && spec.Attempt > 1) {
		return writeBuggyMain(ctx, spec, obs)
	}
	return writeFixedMain(ctx, spec, obs)
}

func newWatchModelFixture(t *testing.T, calls *atomic.Int32, started chan<- struct{}) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Messages) != 2 {
			t.Error("invalid model input")
			http.Error(w, "invalid model input", 400)
			return
		}
		if strings.Contains(input.Messages[1].Content, "PRIVATE-") ||
			strings.Contains(input.Messages[1].Content, "watch-fixture-key") {
			t.Errorf("model received private task text: %s", input.Messages[1].Content)
		}
		var reply any
		call := calls.Add(1)
		switch {
		case call == 16:
			if !strings.Contains(input.Messages[1].Content, "independent_receipt_V1") ||
				strings.Contains(input.Messages[1].Content, `"reports"`) {
				t.Error("independent review used repair self-assessments")
			}
			reply = map[string]any{"status": "ok", "summary": "独立复测通过", "evidence": []string{"V1"}}
		case call == 15:
			var evidence struct {
				Baseline string `json:"baseline_markdown"`
			}
			_ = json.Unmarshal([]byte(input.Messages[1].Content), &evidence)
			before, _, _ := strings.Cut(evidence.Baseline, "\n")
			reply = map[string]any{"status": "ok", "summary": "按批准修改", "evidence": []string{"T1"},
				"markdown": strings.Replace(evidence.Baseline, before, before+"候选", 1)}
		case call == 7:
			reply = map[string]any{"status": "unknown", "summary": "缺少可裁定证据"}
		case call == 8:
			close(started)
			select {
			case <-r.Context().Done():
			case <-time.After(6 * time.Second):
			}
			return
		case call <= 4 || call >= 9 && call <= 12:
			role := (call - 1) % 8
			want := []string{"L5 异步治理", "L4", "L3 诊断", "L3 改进顾问"}[role]
			if !strings.Contains(input.Messages[0].Content, want) {
				t.Errorf("call %d did not use %q", call, want)
			}
			a := map[string]any{"status": "ok", "summary": "基于对应回执", "evidence": []string{"T1"}}
			if role == 2 {
				var evidence struct {
					Evidence []governance.Evidence `json:"evidence"`
				}
				_ = json.Unmarshal([]byte(input.Messages[1].Content), &evidence)
				if len(evidence.Evidence) == 0 || evidence.Evidence[0].ObservedDeviation == nil {
					t.Error("missing same-run deviation")
				} else {
					a["first_deviation"] = governance.Deviation{Task: "T1",
						Step:           evidence.Evidence[0].ObservedDeviation.Step,
						Counterexample: "同版本运行负样本并核对验收回执"}
				}
			}
			if role == 3 {
				baseline := roleprompt.WithGuide("coding-execute", "")
				before, _, _ := strings.Cut(baseline, "\n")
				if before == "" {
					t.Error("role baseline is unavailable")
				}
				a["scope"], a["risk"] = "限定编码执行提示词", "复测既有边界行为"
				a["validation"], a["rollback"] = "使用两个冻结样本对照", "恢复原稿"
				a["edit"] = governance.Edit{Before: before, After: before + "候选"}
			}
			reply = a
		default:
			var evidence struct {
				Refs   []string `json:"allowed_evidence_refs"`
				Source struct {
					Refs []string `json:"allowed_evidence_refs"`
				} `json:"source"`
			}
			_ = json.Unmarshal([]byte(input.Messages[1].Content), &evidence)
			switch {
			case (call == 5 || call == 13) && len(evidence.Refs) > 0 && strings.Contains(input.Messages[0].Content, "L2 执行总结"):
				reply = map[string]any{"actions": []string{"定位库存边界"}, "result": "三项检查通过", "evidence": evidence.Refs[:1], "gaps": []string{}}
			case (call == 6 || call == 14) && len(evidence.Source.Refs) > 0 && strings.Contains(input.Messages[0].Content, "L3 经验提炼"):
				reply = map[string]any{"title": "边界复测", "method": "使用同一验收器复测边界。", "counterexample": "验收器版本变化时需重新建立基线。",
					"evidence": evidence.Source.Refs[:1], "conditions": map[string]any{"applicable": map[string][]string{"intent": {"modify_code"}},
						"excluded": map[string][]string{"intent": {"pick_style"}}}}
			default:
				t.Errorf("unexpected model dispatch %d", call)
			}
		}
		raw, _ := json.Marshal(reply)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]string{"content": string(raw)}, "finish_reason": "stop",
		}}})
	}))
	t.Cleanup(server.Close)
	return server
}
