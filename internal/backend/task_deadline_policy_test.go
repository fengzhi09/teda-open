package backend

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type deadlineInspectExecutor struct {
	mu           sync.Mutex
	specs        []runmodel.RunSpec
	ctxHasDL     []bool
	ctxDeadlines []time.Time
	stopOK       bool
	reconcile    runmodel.ObservedState
	onExec       func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error)
}

func (e *deadlineInspectExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	id := runmodel.RunIdentity{
		Task:       spec.Task,
		Run:        spec.Run,
		GrantEpoch: spec.GrantEpoch,
		Container:  taskruntime.ContainerPrefix + string(spec.Run),
	}
	dl, hasDL := ctx.Deadline()
	e.mu.Lock()
	e.specs = append(e.specs, spec)
	e.ctxHasDL = append(e.ctxHasDL, hasDL)
	e.ctxDeadlines = append(e.ctxDeadlines, dl)
	fn := e.onExec
	e.mu.Unlock()

	if fn != nil {
		return fn(ctx, spec, obs)
	}
	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "updating main.go", At: time.Now()})
	if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(codingMainFixed), 0o600); err != nil {
		return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusFailed, EndReason: err.Error()}, nil
	}
	return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}, nil
}

func (e *deadlineInspectExecutor) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	e.mu.Lock()
	ok := e.stopOK
	e.mu.Unlock()
	return runmodel.StopReceipt{Identity: id, Stopped: ok, Reason: "inspect-stop", At: time.Now()}, nil
}

func (e *deadlineInspectExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	e.mu.Lock()
	st := e.reconcile
	e.mu.Unlock()
	if st == "" {
		st = runmodel.ObservedTerminated
	}
	return runmodel.Observation{Identity: id, State: st, At: time.Now()}, nil
}

func (e *deadlineInspectExecutor) snapshot() ([]runmodel.RunSpec, []bool, []time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]runmodel.RunSpec(nil), e.specs...),
		append([]bool(nil), e.ctxHasDL...),
		append([]time.Time(nil), e.ctxDeadlines...)
}

type deadlineBackendEnv struct {
	svc  *Service
	cli  *uiclient.Client
	rt   *taskruntime.Runtime
	ts   *httptest.Server
	exec *deadlineInspectExecutor
	now  func() time.Time
	adv  func(time.Duration)
}

func newDeadlineBackendEnv(
	t *testing.T,
	maxDeadline int,
	defaultDeadline int,
	stopGrace time.Duration,
	exec *deadlineInspectExecutor,
) *deadlineBackendEnv {
	t.Helper()
	base := t.TempDir()
	wsDir := filepath.Join(base, "repo")
	checksDir := filepath.Join(base, "checks")
	docsDir := filepath.Join(base, "docs")
	stateDir := filepath.Join(base, "board-state")
	rtDir := filepath.Join(base, "task-rt")
	verifyDir := filepath.Join(base, "verify-store")
	for _, d := range []string{wsDir, checksDir, docsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte(codingMainBaseline), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checksDir, "check.txt"), []byte("checks\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "spec.md"), []byte("# spec\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ver := newCodingStoreVerifier(t, verifyDir)
	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advFn := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	if stopGrace <= 0 {
		stopGrace = 300 * time.Millisecond
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:       rtDir,
		Executor:  exec,
		Preparer:  ver,
		Verifier:  ver,
		StopGrace: stopGrace,
		Now:       nowFn,
		CodingSOP: &taskruntime.CodingSOPConfig{
			ApprovalTTL: 72 * time.Hour,
			PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
				b, _ := json.Marshal(codingsop.PlanResponse{
					PromptVersion: codingsop.PlanPromptID,
					Summary:       "修复 main.go 库存边界校验",
					TargetFiles:   []string{"main.go"},
					Steps: []codingsop.PlanStep{{
						ID:           "s1",
						Summary:      "在 main.go 中补充 n < 5 返回 low",
						TargetFiles:  []string{"main.go"},
						Verification: "go test ./...",
					}},
				})
				return string(b), nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	svc, err := New(Config{
		Workspace:          wsDir,
		WorkspaceID:        workspaceIDForPath(wsDir),
		WorkspaceMode:      WorkspaceModeExplicit,
		StateDir:           stateDir,
		BudgetSettingsPath: filepath.Join(base, "budget.json"),
		Token:              "token-0123456789",
		Tasks: &TasksConfig{
			Runtime:   rt,
			Artifacts: ver.store,
			Profiles: []TaskProfile{{
				Ref: "p-coding", Label: "编码档位", Agent: "codex", Model: "synthetic-model",
				Available: true,
				Runtime:   runmodel.RuntimeProfile{Ref: "p-coding", Digest: "prof-dig", Image: "img@sha256:1111", Argv: []string{"fake"}, Model: "synthetic-model"},
			}},
			Workspaces: []TaskWorkspace{{
				Ref:          "ws-main",
				Label:        "测试仓库",
				Root:         wsDir,
				VerifierRefs: []string{"v-coding"},
				ReadOnly:     []TaskReadRoot{{Ref: "docs", Label: "规格说明", Path: docsDir}},
			}},
			Verifiers: []TaskVerifier{{
				Ref:           "v-coding",
				Label:         "固定验收器",
				WorkspaceRefs: []string{"ws-main"},
				Profile: runmodel.VerifierProfile{
					Ref: "v-coding", Digest: "ver-dig", Argv: []string{"go", "test"},
					ReadRoot:     checksDir,
					AllowedPaths: []string{"main.go"},
					Checks:       []runmodel.VerifierCheck{{Name: "unit"}},
				},
			}},
			CheckpointPause:        true,
			MaxDeadlineSeconds:     maxDeadline,
			DefaultDeadlineSeconds: defaultDeadline,
		},
	})
	if err != nil {
		_ = rt.Close(context.Background())
		t.Fatal(err)
	}
	ts := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: "token-0123456789", InstanceID: svc.InstanceID()})
	if err != nil {
		ts.Close()
		svc.Close()
		_ = rt.Close(context.Background())
		t.Fatal(err)
	}
	env := &deadlineBackendEnv{svc: svc, cli: cli, rt: rt, ts: ts, exec: exec, now: nowFn, adv: advFn}
	t.Cleanup(func() {
		ts.Close()
		svc.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Close(ctx)
	})
	return env
}

func waitTaskStage(t *testing.T, cli *uiclient.Client, taskID string, pred func(uiprotocol.TaskDetailOut) bool) uiprotocol.TaskDetailOut {
	t.Helper()
	limit := time.Now().Add(8 * time.Second)
	for time.Now().Before(limit) {
		var d uiprotocol.TaskDetailOut
		if err := cli.Call(context.Background(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &d); err == nil {
			if pred(d) {
				return d
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	var last uiprotocol.TaskDetailOut
	_ = cli.Call(context.Background(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &last)
	t.Fatalf("等待任务 %s 目标状态超时，最后状态=%s failure=%+v pending=%+v", taskID, last.Stage, last.Failure, last.Pending)
	return last
}

func approveCodingSOPTask(t *testing.T, cli *uiclient.Client, instanceID, taskID, cmdID string) {
	t.Helper()
	waiting := waitTaskStage(t, cli, taskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0 || d.Stage == string(taskruntime.StageFailed) || d.Stage == string(taskruntime.StageReconciling)
	})
	if len(waiting.Pending) == 0 {
		t.Fatalf("任务 %s 未产生审批请求即进入 %s (failure=%+v)", taskID, waiting.Stage, waiting.Failure)
	}
	perm := waiting.Pending[0]
	_ = callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		CommandID:                 cmdID,
		TaskID:                    taskID,
		Run:                       perm.Run,
		GrantEpoch:                perm.GrantEpoch,
		PermissionRef:             perm.PermissionRef,
		OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision:          waiting.Revision,
		ExpectedBackendInstanceID: instanceID,
	})
}

// TestTaskAndGoalsStartDeadlineZeroReachesExecutorWithoutDefaultDeadline 验证两条真实入口：
// 1. ui.tasks.submit 与 ui.goals.start 未指定 deadline_seconds（0）时，到达执行器的 Spec.Deadline 严格为 0 且 ctx 无 deadline；
// 2. 用合成时钟模拟经过 20 分钟与 25 小时，任务不会被 900s/1800s/86400s 隐式截断，最终正常验收通过。
func TestTaskAndGoalsStartDeadlineZeroReachesExecutorWithoutDefaultDeadline(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseMu sync.Mutex

	exec := &deadlineInspectExecutor{
		stopOK: true,
		onExec: func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
			id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: taskruntime.ContainerPrefix + string(spec.Run)}
			started <- struct{}{}
			releaseMu.Lock()
			ch := release
			releaseMu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusStopped, EndReason: "unexpected_ctx_done"}, nil
			}
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "done", At: time.Now()})
			if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(codingMainFixed), 0o600); err != nil {
				return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusFailed, EndReason: err.Error()}, nil
			}
			return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}, nil
		},
	}
	env := newDeadlineBackendEnv(t, 0, 0, 300*time.Millisecond, exec)

	caps := callOK[uiprotocol.CapabilitiesOut](t, env.cli, uiprotocol.FuncCapabilitiesGet, uiprotocol.CapabilitiesArgs{})
	if caps.Tasks.MaxDeadlineSeconds != 0 {
		t.Fatalf("无上限配置下 capabilities.tasks.max_deadline_seconds 必须为 0，got=%d", caps.Tasks.MaxDeadlineSeconds)
	}

	// 入口 1：直接任务提交 ui.tasks.submit（未指定 deadline_seconds）
	directOut := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID:                 "cmd-direct-zero-dl",
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Goal:                      "修复库存阈值边界",
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "p-coding",
		WorkspaceRef:              "ws-main",
		ReadRefs:                  []string{"docs"},
		VerifierRef:               "v-coding",
		DeadlineSeconds:           0,
	})
	<-started
	env.adv(20 * time.Minute)
	time.Sleep(20 * time.Millisecond)
	env.adv(25 * time.Hour)
	time.Sleep(20 * time.Millisecond)
	close(release)

	doneDirect := waitTaskStage(t, env.cli, directOut.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageSucceeded) || d.Stage == string(taskruntime.StageFailed)
	})
	if doneDirect.Stage != string(taskruntime.StageSucceeded) {
		t.Fatalf("direct submit 无 deadline 经过 25h+ 应成功，got stage=%s failure=%+v", doneDirect.Stage, doneDirect.Failure)
	}

	// 入口 2：真实 goals.start（编码套件 DAG 路径，未指定 deadline_seconds）
	releaseMu.Lock()
	release = make(chan struct{})
	releaseMu.Unlock()

	startArgs := baseCodingStartArgs(env.svc.InstanceID(), "cmd-gstart-zero-dl")
	startArgs.DeadlineSeconds = 0
	gstartOut := callOK[uiprotocol.GoalsStartOut](t, env.cli, uiprotocol.FuncGoalsStart, startArgs)
	approveCodingSOPTask(t, env.cli, env.svc.InstanceID(), gstartOut.TaskID, "cmd-approve-gstart-zero")
	<-started
	env.adv(20 * time.Minute)
	time.Sleep(20 * time.Millisecond)
	env.adv(25 * time.Hour)
	time.Sleep(20 * time.Millisecond)
	close(release)

	doneGoal := waitTaskStage(t, env.cli, gstartOut.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageSucceeded) || d.Stage == string(taskruntime.StageFailed)
	})
	if doneGoal.Stage != string(taskruntime.StageSucceeded) {
		t.Fatalf("goals.start 无 deadline 经过 25h+ 应成功，got stage=%s failure=%+v", doneGoal.Stage, doneGoal.Failure)
	}

	specs, hasDL, _ := exec.snapshot()
	if len(specs) != 2 {
		t.Fatalf("期望两条入口均到达执行器共 2 次，实际=%d", len(specs))
	}
	for i, name := range []string{"ui.tasks.submit", "ui.goals.start"} {
		if specs[i].Spec.Deadline != 0 {
			t.Fatalf("%s 未指定 deadline 时传给执行器的 Deadline 必须为 0，got=%s", name, specs[i].Spec.Deadline)
		}
		if hasDL[i] {
			t.Fatalf("%s 未指定 deadline 时传给执行器的 ctx 不得存在默认 deadline", name)
		}
	}
}

// TestTaskAndGoalsStartExplicitShortDeadlineAndReconcile 验证显式短时限（<30s，如 1 秒）在两入口均合法并真实生效，
// 且挂死执行器在超时后严格进入 StageReconciling（超时停止核对）。
func TestTaskAndGoalsStartExplicitShortDeadlineAndReconcile(t *testing.T) {
	t.Run("responsive executor stops on 1s explicit deadline for both submit and goals.start", func(t *testing.T) {
		exec := &deadlineInspectExecutor{
			stopOK: true,
			onExec: func(ctx context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
				id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: taskruntime.ContainerPrefix + string(spec.Run)}
				<-ctx.Done()
				return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusStopped, EndReason: "deadline_hit"}, nil
			},
		}
		env := newDeadlineBackendEnv(t, 0, 0, 200*time.Millisecond, exec)

		// 1. 直接提交 1 秒显式短时限（突破旧 30s 下限）
		d1 := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
			CommandID:                 "cmd-direct-short-1s",
			ExpectedBackendInstanceID: env.svc.InstanceID(),
			Goal:                      "显式 1 秒超时测试",
			GoalMode:                  uiprotocol.TaskGoalHost,
			ProfileRef:                "p-coding",
			WorkspaceRef:              "ws-main",
			VerifierRef:               "v-coding",
			DeadlineSeconds:           1,
		})
		done1 := waitTaskStage(t, env.cli, d1.TaskID, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StageFailed) || d.Stage == string(taskruntime.StageSucceeded)
		})
		if done1.Stage != string(taskruntime.StageFailed) || done1.Failure == nil || done1.Failure.Kind != string(taskruntime.FailureDeadline) {
			t.Fatalf("direct submit 1s 超时应进入 failed/deadline_exceeded，got stage=%s failure=%+v", done1.Stage, done1.Failure)
		}

		// 2. goals.start 1 秒显式短时限
		startArgs := baseCodingStartArgs(env.svc.InstanceID(), "cmd-gstart-short-1s")
		startArgs.DeadlineSeconds = 1
		g2 := callOK[uiprotocol.GoalsStartOut](t, env.cli, uiprotocol.FuncGoalsStart, startArgs)
		approveCodingSOPTask(t, env.cli, env.svc.InstanceID(), g2.TaskID, "cmd-approve-short-1s")
		done2 := waitTaskStage(t, env.cli, g2.TaskID, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StageFailed) || d.Stage == string(taskruntime.StageSucceeded)
		})
		if done2.Stage != string(taskruntime.StageFailed) || done2.Failure == nil || done2.Failure.Kind != string(taskruntime.FailureDeadline) {
			t.Fatalf("goals.start 1s 超时应进入 failed/deadline_exceeded，got stage=%s failure=%+v", done2.Stage, done2.Failure)
		}

		specs, hasDL, _ := exec.snapshot()
		if len(specs) != 2 || !hasDL[0] || !hasDL[1] || specs[0].Spec.Deadline != time.Second || specs[1].Spec.Deadline <= 0 || specs[1].Spec.Deadline > time.Second {
			t.Fatalf("两条入口必须向执行器传递 1s 显式 deadline：specs=%+v hasDL=%v", specs, hasDL)
		}
	})

	t.Run("hanging executor on goals.start 1s deadline enters reconciling instead of falsely claiming stopped", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		exec := &deadlineInspectExecutor{
			stopOK:    false,
			reconcile: runmodel.ObservedRunning,
			onExec: func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
				id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: taskruntime.ContainerPrefix + string(spec.Run)}
				<-release
				return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusStopped, EndReason: "late"}, nil
			},
		}
		env := newDeadlineBackendEnv(t, 0, 0, 120*time.Millisecond, exec)

		startArgs := baseCodingStartArgs(env.svc.InstanceID(), "cmd-gstart-hang-1s")
		startArgs.DeadlineSeconds = 1
		g := callOK[uiprotocol.GoalsStartOut](t, env.cli, uiprotocol.FuncGoalsStart, startArgs)
		approveCodingSOPTask(t, env.cli, env.svc.InstanceID(), g.TaskID, "cmd-approve-hang-1s")

		rec := waitTaskStage(t, env.cli, g.TaskID, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StageReconciling) || d.Stage == string(taskruntime.StageFailed)
		})
		if rec.Stage != string(taskruntime.StageReconciling) || rec.Failure == nil || rec.Failure.Kind != string(taskruntime.FailureStopUnconfirmed) {
			t.Fatalf("挂死执行器超时必须进 reconciling/stop_unconfirmed，got stage=%s failure=%+v", rec.Stage, rec.Failure)
		}
	})
}
