package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/codingsop"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/runmodel"
	"teda/internal/suitebilling"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const (
	codingMainBaseline = "package main\n\nfunc checkStock(n int) string {\n\treturn \"ok\"\n}\n"
	codingMainFixed    = "package main\n\nfunc checkStock(n int) string {\n\tif n < 5 {\n\t\treturn \"low\"\n\t}\n\treturn \"ok\"\n}\n"
	codingMainBuggy    = "package main\n\nfunc checkStock(n int) string {\n\tif n == 4 {\n\t\treturn \"low\"\n\t}\n\treturn \"ok\"\n}\n"
)

// codingStoreVerifier 复用真实 verification.Store 完成 Prepare/Freeze/Checkpoint/ReadArtifact，
// Check 仅读取已冻结的不可变 candidate/main.go 并落盘真实报告文件，不在主机执行不可信脚本。
type codingStoreVerifier struct {
	store *verification.Store
	root  string
}

func newCodingStoreVerifier(t *testing.T, root string) *codingStoreVerifier {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir verify store: %v", err)
	}
	st, err := verification.New(verification.Config{Root: root})
	if err != nil {
		t.Fatalf("verification.New: %v", err)
	}
	return &codingStoreVerifier{store: st, root: root}
}

func (v *codingStoreVerifier) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	return v.store.Prepare(ctx, spec)
}

func (v *codingStoreVerifier) Freeze(ctx context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return v.store.Freeze(ctx, spec)
}

func (v *codingStoreVerifier) Checkpoint(ctx context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	return v.store.Checkpoint(ctx, spec)
}

func (v *codingStoreVerifier) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	candFile := filepath.Join(v.root, "tasks", string(spec.Task), string(spec.Run), "candidate", "main.go")
	raw, err := os.ReadFile(candFile)
	if err != nil {
		return runmodel.VerificationResult{
			Candidate:      cand.ID,
			Run:            spec.Run,
			VerifierDigest: spec.Spec.Verification.Digest,
			Verdict:        runmodel.VerdictInconclusive,
			Reason:         "read frozen candidate main.go: " + err.Error(),
		}, nil
	}
	content := string(raw)
	verdict := runmodel.VerdictRejected
	reason := "behavior check failed on frozen candidate"
	if strings.Contains(content, "n < 5") && strings.Contains(content, `"low"`) {
		verdict = runmodel.VerdictVerified
		reason = ""
	}
	reportRef := "report/" + string(cand.ID)
	reportPath := filepath.Join(v.root, "tasks", string(spec.Task), "artifacts", "report-"+string(cand.ID)+".json")
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o700); err != nil {
		return runmodel.VerificationResult{}, err
	}
	reportBody, _ := json.Marshal(map[string]any{
		"candidate":       cand.ID,
		"run":             spec.Run,
		"verifier_digest": spec.Spec.Verification.Digest,
		"patch_digest":    cand.PatchDigest,
		"verdict":         verdict,
		"reason":          reason,
	})
	if err := os.WriteFile(reportPath, reportBody, 0o600); err != nil {
		return runmodel.VerificationResult{}, err
	}
	digest := sha256.Sum256(reportBody)
	return runmodel.VerificationResult{
		Candidate:      cand.ID,
		Run:            spec.Run,
		VerifierDigest: spec.Spec.Verification.Digest,
		Verdict:        verdict,
		Report:         reportRef,
		ReportDigest:   hex.EncodeToString(digest[:]),
		Reason:         reason,
	}, nil
}

// syntheticCodingExecutor 是固定合成执行器，仅写入任务私有执行副本，记录调用次数供并发与守卫断言。
type syntheticCodingExecutor struct {
	mu        sync.Mutex
	execCalls int
	stopCalls int
	onExecute func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error
}

func (e *syntheticCodingExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	identity := runmodel.RunIdentity{
		Task:       spec.Task,
		Run:        spec.Run,
		GrantEpoch: spec.GrantEpoch,
		Container:  "synth-" + string(spec.Run),
	}
	e.mu.Lock()
	e.execCalls++
	fn := e.onExecute
	e.mu.Unlock()

	if fn != nil {
		if err := fn(ctx, spec, obs); err != nil {
			if ctx.Err() != nil {
				return runmodel.ExecutionOutcome{Identity: identity, Status: runmodel.StatusStopped, EndReason: "canceled"}, nil
			}
			return runmodel.ExecutionOutcome{Identity: identity, Status: runmodel.StatusFailed, EndReason: err.Error()}, nil
		}
	}
	return runmodel.ExecutionOutcome{
		Identity:  identity,
		Status:    runmodel.StatusClaimedComplete,
		EndReason: "end_turn",
	}, nil
}

func (e *syntheticCodingExecutor) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	e.mu.Lock()
	e.stopCalls++
	e.mu.Unlock()
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}

func (e *syntheticCodingExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
}

func (e *syntheticCodingExecutor) counts() (execs, stops int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.execCalls, e.stopCalls
}

// codingTaskEnv 保存编码任务测试环境的目录与配置，模拟后台重启时复用同一状态目录。
type codingTaskEnv struct {
	cfg       Config
	wsDir     string
	rtDir     string
	verify    *codingStoreVerifier
	exec      *syntheticCodingExecutor
	planModel codingsop.ModelCaller
}

// codingTaskBackend 对应一次后台进程的生命周期，stop 模拟该进程退出。
type codingTaskBackend struct {
	svc *Service
	cli *uiclient.Client
	rt  *taskruntime.Runtime
	ts  *httptest.Server
}

func newCodingTaskTestEnv(t *testing.T, onExecute func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error) (*Service, *uiclient.Client, *syntheticCodingExecutor, string) {
	t.Helper()
	env := newCodingTaskEnv(t, onExecute)
	b := env.start(t, env.rtDir)
	return b.svc, b.cli, env.exec, env.wsDir
}

func newCodingTaskEnv(t *testing.T, onExecute func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error) *codingTaskEnv {
	t.Helper()
	base := t.TempDir()
	wsDir := filepath.Join(base, "repo")
	checksDir := filepath.Join(base, "checks")
	stateDir := filepath.Join(base, "board-state")
	rtDir := filepath.Join(base, "task-rt")
	verifyDir := filepath.Join(base, "verify-store")
	for _, d := range []string{wsDir, checksDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte(codingMainBaseline), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("# Repo\nOnly edit main.go.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checksDir, "check.txt"), []byte("synthetic verifier checks\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ver := newCodingStoreVerifier(t, verifyDir)
	exec := &syntheticCodingExecutor{onExecute: onExecute}

	cfg := Config{
		Workspace: wsDir,
		StateDir:  stateDir,
		Token:     "token-0123456789",
		Tasks: &TasksConfig{
			Artifacts: ver.store,
			Profiles: []TaskProfile{{
				Ref: "p-coding", Label: "编码档位", Agent: "codex", Model: "synthetic-model",
				Available: true,
				Runtime:   runmodel.RuntimeProfile{Ref: "p-coding", Digest: "prof-dig", Image: "img@sha256:1111", Argv: []string{"fake"}, Model: "synthetic-model"},
			}},
			Workspaces: []TaskWorkspace{{Ref: "ws-main", Label: "测试仓库", Root: wsDir}},
			Verifiers: []TaskVerifier{{
				Ref: "v-coding", Label: "固定验收器",
				Profile: runmodel.VerifierProfile{
					Ref: "v-coding", Digest: "ver-dig", Argv: []string{"go", "test"},
					ReadRoot:     checksDir,
					AllowedPaths: []string{"main.go"},
					Checks:       []runmodel.VerifierCheck{{Name: "unit"}},
				},
			}},
			DefaultDeadlineSeconds: 60,
			MaxDeadlineSeconds:     300,
		},
	}
	return &codingTaskEnv{cfg: cfg, wsDir: wsDir, rtDir: rtDir, verify: ver, exec: exec}
}

// start 以 rtDir 作为任务运行时状态目录启动一个后台，并登记退出时的清理。
func codingFixturePlan(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
	b, _ := json.Marshal(codingsop.PlanResponse{
		PromptVersion: codingsop.PlanPromptID,
		Summary:       "修复 main.go 库存边界校验",
		TargetFiles:   []string{"main.go"},
		Steps: []codingsop.PlanStep{{
			ID: "s1", Summary: "在 main.go 中补充 n < 5 返回 low",
			TargetFiles: []string{"main.go"}, Verification: "go test ./...",
		}},
	})
	return string(b), nil
}

func (env *codingTaskEnv) start(t *testing.T, rtDir string) *codingTaskBackend {
	t.Helper()
	return env.startWithTaskAdapters(t, rtDir, env.exec, env.verify)
}

func (env *codingTaskEnv) startWithTaskAdapters(t *testing.T, rtDir string, executor runmodel.Executor, verifier runmodel.Verifier) *codingTaskBackend {
	t.Helper()
	plan := env.planModel
	if plan == nil {
		plan = codingFixturePlan
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:       rtDir,
		Executor:  executor,
		Preparer:  env.verify,
		Verifier:  verifier,
		CodingSOP: &taskruntime.CodingSOPConfig{PlanModel: plan},
	})
	if err != nil {
		t.Fatal(err)
	}
	tasks := *env.cfg.Tasks
	tasks.Runtime = rt
	cfg := env.cfg
	cfg.Tasks = &tasks
	svc, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: "token-0123456789", InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	b := &codingTaskBackend{svc: svc, cli: cli, rt: rt, ts: ts}
	t.Cleanup(b.stop)
	return b
}

// stop 依次关闭 HTTP 入口、后台服务与任务运行时；可重复调用。
func (b *codingTaskBackend) stop() {
	if b == nil {
		return
	}
	b.ts.Close()
	b.svc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = b.rt.Close(ctx)
}

func writeFixedMain(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "updating main.go", At: time.Now()})
	return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(codingMainFixed), 0o600)
}

func writeBuggyMain(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "writing buggy main.go", At: time.Now()})
	return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(codingMainBuggy), 0o600)
}

func createCodingBoardGoal(t *testing.T, svc *Service, title, objective string) (*goalbook.Store, goalbook.Goal) {
	t.Helper()
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	top, _, err := st.CreateTopic(goalbook.CreateTopicInput{
		CommandID: "top-" + title,
		Title:     "编码主题",
	})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := st.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "goal-" + title,
		TopicID:   top.ID,
		Title:     title,
		Objective: objective,
		Suite:     &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision},
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, g
}

func waitCodingTaskState(t *testing.T, cli *uiclient.Client, taskID string, pred func(uiprotocol.TaskDetailOut) bool) uiprotocol.TaskDetailOut {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var out uiprotocol.TaskDetailOut
		if err := cli.Call(context.Background(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &out); err != nil {
			t.Fatalf("ui.tasks.get: %v", err)
		}
		if pred(out) {
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
	var last uiprotocol.TaskDetailOut
	_ = cli.Call(context.Background(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &last)
	t.Fatalf("timeout waiting for task %s, last=%+v failure=%+v sop=%+v", taskID, last, last.Failure, last.CodingSOP)
	return last
}

func getBoardOut(t *testing.T, cli *uiclient.Client) uiprotocol.BoardOut {
	t.Helper()
	var out uiprotocol.BoardOut
	if err := cli.Call(context.Background(), uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{IncludeClosed: true}, &out); err != nil {
		t.Fatalf("ui.board.get: %v", err)
	}
	return out
}

func TestCodingTaskBoundSubmitApproveAndSyncIdempotent(t *testing.T) {
	t.Run("local-estimate", func(t *testing.T) { testBoundCodingSuccess(t, false) })
	t.Run("ledger-preview", func(t *testing.T) { testBoundCodingSuccess(t, true) })
}

func testBoundCodingSuccess(t *testing.T, billable bool) {
	env := newCodingTaskEnv(t, writeFixedMain)
	if billable {
		env.cfg.SuiteBilling = newBillingForTest(t, env.cfg.StateDir)
	}
	backend := env.start(t, env.rtDir)
	svc, cli, exec, wsDir := backend.svc, backend.cli, env.exec, env.wsDir
	var selectedID string
	if billable {
		grantSuiteForTest(t, svc, codingBillableEntry.SuiteKey)
		cat := openBSPTestCatalog(t, svc)
		admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: svc.boardWorkspaceID()}
		dispatch := newSuiteDispatcherForTest(t, cat.Service(), env.cfg.StateDir)
		selectedID = installTestSuiteTrial(t, dispatch, admin, codingBillableEntry, builtins.SourceBuiltin)
	}
	st, g := createCodingBoardGoal(t, svc, "默认标题", "  修复边界校验  ")

	submitArgs := uiprotocol.TasksSubmitArgs{
		CommandID:                 "cmd-coding-ok-1",
		Goal:                      "修复边界校验",
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "p-coding",
		WorkspaceRef:              "ws-main",
		VerifierRef:               "v-coding",
		ExpectedBackendInstanceID: svc.instanceID,
		BoardGoalID:               g.ID,
		BoardGoalRevision:         g.Revision,
	}
	var submitted uiprotocol.TaskDetailOut
	if err := cli.Call(context.Background(), uiprotocol.FuncTasksSubmit, submitArgs, &submitted); err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	if submitted.TaskID == "" {
		t.Fatal("expected non-empty task_id")
	}

	// 复查关联回执已落盘且绑定正确目标与任务。
	linkRec, err := st.GetReceipt("coding-link:" + submitArgs.CommandID)
	if err != nil || linkRec.Operation != "link_task" || linkRec.TargetID != g.ID || linkRec.ResultID != submitted.TaskID {
		t.Fatalf("unexpected link receipt: rec=%+v err=%v", linkRec, err)
	}

	// 同 CommandID 重试提交应幂等返回同一任务，不报错。
	var replay uiprotocol.TaskDetailOut
	if err := cli.Call(context.Background(), uiprotocol.FuncTasksSubmit, submitArgs, &replay); err != nil {
		t.Fatalf("idempotent retry submit failed: %v", err)
	}
	if replay.TaskID != submitted.TaskID {
		t.Fatalf("replay task_id=%s want %s", replay.TaskID, submitted.TaskID)
	}

	// 不传 Approval 时必须走 Permission 通道等待人工确认，此时执行器尚未运行且未计成功调用。
	waiting := waitCodingTaskState(t, cli, submitted.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0
	})
	if execs, _ := exec.counts(); execs != 0 {
		t.Fatalf("executor must not run before approval, got %d", execs)
	}
	if preBoard := getBoardOut(t, cli); preBoard.Summary.SuccessfulCalls != 0 {
		t.Fatalf("pending coding task must not count SuccessfulCalls, got %d", preBoard.Summary.SuccessfulCalls)
	}
	// 绑定目标板的编码任务禁止绕过目标板直接篡改任务目标。
	var badUpd uiprotocol.TaskDetailOut
	if err := cli.Call(context.Background(), uiprotocol.FuncTasksUpdate, uiprotocol.TasksUpdateArgs{
		CommandID:                 "cmd-direct-upd-blocked",
		TaskID:                    submitted.TaskID,
		ExpectedRevision:          waiting.Revision,
		Goal:                      "绕过目标板改目标",
		ExpectedBackendInstanceID: svc.instanceID,
	}, &badUpd); err == nil {
		t.Fatal("expected direct ui.tasks.update on bound coding task to be rejected")
	}
	perm := waiting.Pending[0]
	var responded uiprotocol.TaskDetailOut
	if err := cli.Call(context.Background(), uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		CommandID:                 "cmd-perm-allow-1",
		TaskID:                    submitted.TaskID,
		Run:                       perm.Run,
		GrantEpoch:                perm.GrantEpoch,
		PermissionRef:             perm.PermissionRef,
		OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision:          waiting.Revision,
		ExpectedBackendInstanceID: svc.instanceID,
	}, &responded); err != nil {
		t.Fatalf("respond permission failed: %v", err)
	}

	done := waitCodingTaskState(t, cli, submitted.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageSucceeded)
	})
	if done.CodingSOP == nil {
		t.Fatal("expected CodingSOP summary in TaskDetailOut")
	}
	if done.CodingSOP.GoalID != g.ID || !done.CodingSOP.Deliverable || done.CodingSOP.AutoMerged {
		t.Fatalf("unexpected CodingSOP output: %+v", done.CodingSOP)
	}
	if len(done.CodingSOP.Nodes) != 13 {
		t.Fatalf("want 13 DAG nodes, got %d", len(done.CodingSOP.Nodes))
	}
	if len(done.CodingSOP.Checks) != 3 {
		t.Fatalf("want 3 independent checks, got %+v", done.CodingSOP.Checks)
	}
	seenChecks := map[string]bool{}
	for _, chk := range done.CodingSOP.Checks {
		seenChecks[chk.Kind] = true
		if chk.Status != string(codingsop.CheckStatusPass) {
			t.Fatalf("check %s not pass: %+v", chk.Kind, chk)
		}
		if chk.SnapshotDigest == "" || chk.SnapshotDigest != done.CodingSOP.SnapshotDigest {
			t.Fatalf("check %s snapshot digest mismatch: %+v vs %s", chk.Kind, chk, done.CodingSOP.SnapshotDigest)
		}
		if chk.PatchDigest == "" || chk.PatchDigest != done.CodingSOP.PatchDigest {
			t.Fatalf("check %s patch digest mismatch: %+v vs %s", chk.Kind, chk, done.CodingSOP.PatchDigest)
		}
	}
	for _, want := range []string{"behavior", "spec", "standards"} {
		if !seenChecks[want] {
			t.Fatalf("missing required check %q in %+v", want, done.CodingSOP.Checks)
		}
	}

	// 原始源目录绝不能被修改，且详情不得泄漏宿主路径。
	origMain, err := os.ReadFile(filepath.Join(wsDir, "main.go"))
	if err != nil || string(origMain) != codingMainBaseline {
		t.Fatalf("source repo mutated: err=%v body=%q", err, string(origMain))
	}
	rawJSON, _ := json.Marshal(done)
	if strings.Contains(string(rawJSON), wsDir) {
		t.Fatalf("TaskDetailOut leaked host workspace path %q", wsDir)
	}

	// 用户端经 ui.artifacts.get 复查真实冻结补丁与独立验收报告。
	if len(done.Artifacts) != 2 || done.Verification == nil || done.Verification.Verdict != string(runmodel.VerdictVerified) {
		t.Fatalf("unexpected artifacts/verification: artifacts=%+v ver=%+v", done.Artifacts, done.Verification)
	}
	var patchPage uiprotocol.ArtifactsGetOut
	if err := cli.Call(context.Background(), uiprotocol.FuncArtifactsGet, uiprotocol.ArtifactsGetArgs{
		TaskID: submitted.TaskID, Ref: done.Artifacts[0].Ref,
	}, &patchPage); err != nil {
		t.Fatalf("read patch artifact failed: %v", err)
	}
	if !strings.Contains(patchPage.Data, "main.go") || !strings.Contains(patchPage.Data, "n < 5") {
		t.Fatalf("unexpected frozen patch content: %q", patchPage.Data)
	}
	var reportPage uiprotocol.ArtifactsGetOut
	if err := cli.Call(context.Background(), uiprotocol.FuncArtifactsGet, uiprotocol.ArtifactsGetArgs{
		TaskID: submitted.TaskID, Ref: done.Verification.ReportRef,
	}, &reportPage); err != nil {
		t.Fatalf("read report artifact failed: %v", err)
	}
	if !strings.Contains(reportPage.Data, `"verified"`) {
		t.Fatalf("unexpected verification report content: %q", reportPage.Data)
	}

	// 重复轮询 ui.tasks.get 与 ui.board.get：看板成功调用计 1，重复轮询仍为 1。
	for i := 0; i < 3; i++ {
		var polled uiprotocol.TaskDetailOut
		if err := cli.Call(context.Background(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: submitted.TaskID}, &polled); err != nil {
			t.Fatalf("poll #%d get failed: %v", i, err)
		}
	}
	boardOut := getBoardOut(t, cli)
	if boardOut.Summary.SuccessfulCalls != 1 {
		t.Fatalf("board SuccessfulCalls=%d want 1", boardOut.Summary.SuccessfulCalls)
	}
	boardAgain := getBoardOut(t, cli)
	if boardAgain.Summary.SuccessfulCalls != 1 {
		t.Fatalf("board SuccessfulCalls after repeat poll=%d want 1", boardAgain.Summary.SuccessfulCalls)
	}

	updatedGoal, err := st.GetGoal(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(updatedGoal.TaskLinks) != 1 || updatedGoal.TaskLinks[0].TaskID != submitted.TaskID {
		t.Fatalf("unexpected task links: %+v", updatedGoal.TaskLinks)
	}
	if len(updatedGoal.Runs) != 1 || updatedGoal.Runs[0].Status != "succeeded" || updatedGoal.Runs[0].FinishedAt == nil {
		t.Fatalf("unexpected runs: %+v", updatedGoal.Runs)
	}
	if len(updatedGoal.Deliveries) != 1 || updatedGoal.Deliveries[0].Kind != "coding_patch" || len(updatedGoal.Deliveries[0].Evidence) != 3 {
		t.Fatalf("unexpected deliveries: %+v", updatedGoal.Deliveries)
	}
	invocation := "coding:" + submitArgs.CommandID
	if updatedGoal.Runs[0].InvocationID != invocation || updatedGoal.Deliveries[0].InvocationID != invocation {
		t.Fatalf("业务号未贯穿编码运行与交付: %+v", updatedGoal)
	}
	if billable {
		receipt, err := svc.cfg.SuiteBilling.Lookup(t.Context(), svc.boardWorkspaceID(), invocation)
		if err != nil || receipt.Status != suitebilling.Succeeded || receipt.Evidence == "" || boardOut.Summary.SuiteUsageSource != "ledger_preview" ||
			receipt.Request.Selection.Pin.InstallationID != selectedID || receipt.Request.Selection != updatedGoal.Runs[0].SuiteTarget ||
			receipt.Request.Selection != updatedGoal.Deliveries[0].SuiteTarget || receipt.Request.Selection.Verify.SHA256 == "" {
			t.Fatalf("编码验收未核销账本预留: %+v %v", receipt, err)
		}
	}
	runID := updatedGoal.Runs[0].RunID
	for _, cmdID := range []string{
		"coding-run-start:" + runID,
		"coding-run-finish:" + runID,
		"coding-dlv:" + runID,
	} {
		rec, err := st.GetReceipt(cmdID)
		if err != nil || rec.TargetID != g.ID {
			t.Fatalf("missing or mismatched receipt %s: rec=%+v err=%v", cmdID, rec, err)
		}
	}
}
