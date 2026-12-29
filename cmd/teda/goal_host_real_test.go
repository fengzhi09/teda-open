package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/codingsop"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

type realTestExecutor struct {
	started chan struct{}
}

func (e *realTestExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	select {
	case e.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return runmodel.ExecutionOutcome{
		Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run},
		Status:    runmodel.StatusStopped,
		EndReason: "stop",
		Detail:    "test cleanup",
	}, nil
}

func (e *realTestExecutor) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true}, nil
}

func (e *realTestExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
}

type realTestVerifier struct {
	base string
}

func (v realTestVerifier) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	dir := filepath.Join(v.base, string(spec.Run))
	ws := filepath.Join(dir, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		return runmodel.Preparation{}, err
	}
	return runmodel.Preparation{
		TaskDir:   dir,
		Workspace: ws,
		Baseline:  runmodel.ArtifactID("base-" + spec.Run),
	}, nil
}

func (realTestVerifier) Freeze(_ context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return runmodel.Candidate{
		ID:             "cand-real-1",
		Task:           spec.Task,
		Run:            spec.Run,
		Baseline:       spec.Baseline,
		BaselineDigest: "sha256:0000",
		TreeDigest:     "sha256:1111",
		PatchDigest:    "sha256:2222",
	}, nil
}

func (realTestVerifier) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	return runmodel.VerificationResult{
		Candidate:      cand.ID,
		Run:            spec.Run,
		VerifierDigest: spec.Spec.Verification.Digest,
		Verdict:        runmodel.VerdictVerified,
	}, nil
}

// registeredTestVerifierDigest 按生产 verification.ProfileDigest 从临时固定资料计算真实登记摘要。
// 测试登记档位必须使用真实摘要，才能验证开工时按真实绑定核验，而不是手工构造通过值。
func registeredTestVerifierDigest(t *testing.T, profile runmodel.VerifierProfile) string {
	t.Helper()
	digest, err := verification.ProfileDigest(profile, profile.Image)
	if err != nil {
		t.Fatalf("计算临时验收档位登记摘要: %v", err)
	}
	if digest == "" {
		t.Fatal("计算临时验收档位登记摘要为空")
	}
	return digest
}

// realTestVerifierProfile 构造与生产固定验收脚本一致的临时登记档位，并用真实摘要登记。
func realTestVerifierProfile(t *testing.T, ref, checksDir string, allowedPaths ...string) runmodel.VerifierProfile {
	t.Helper()
	profile := runmodel.VerifierProfile{
		Ref:          ref,
		Argv:         []string{"node", "/checks/check.js"},
		ReadRoot:     checksDir,
		AllowedPaths: append([]string(nil), allowedPaths...),
		Checks:       []runmodel.VerifierCheck{{Name: "check.js"}},
	}
	profile.Digest = registeredTestVerifierDigest(t, profile)
	return profile
}

func startRealBackendClient(t *testing.T, cfg backend.Config) (*backend.Service, *uiclient.Client, uiprotocol.CapabilitiesOut) {
	t.Helper()
	svc, err := backend.New(cfg)
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(svc.Close)

	srv := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(srv.Close)

	probe, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: cfg.Token})
	if err != nil {
		t.Fatalf("uiclient.New probe: %v", err)
	}
	var caps uiprotocol.CapabilitiesOut
	if err := probe.Call(context.Background(), uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	pinned, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: cfg.Token, InstanceID: caps.InstanceID})
	if err != nil {
		t.Fatalf("uiclient.New pinned: %v", err)
	}
	return svc, pinned, caps
}

// TestGoalHostRealBackendServiceEndToEnd 端到端联调真实 backend.Service（真实 ui.goals.preview、
// 真实 ui.goals.start、真实 goalbook 与 taskruntime 编程套件 DAG）和真实 PlanPrepareManaged：
//  1. 从隔离合成 HOME（含最小合成 mcode 模型与 reasoning 声明）+ 新工程的普通临时后台发起 Plan，验证零持久化副作用且 Ready=true，
//     且 tui.GoalPlan 公开字段携带真实 Profile 与模型绑定；
//  2. 用户确认后 Start 经 PrepareConfirmation 切到真实持久执行服务，完成 fresh ui.goals.preview 复核并调用
//     真实 ui.goals.start，落盘真实持久 Topic、Goal 与编码 DAG Task；
//  3. 同一 commandID 重放验证返回 Replayed=true 且不新建第二个目标/任务。
func TestGoalHostRealBackendServiceEndToEnd(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	home, root, paths := setupIsolatedGoalEnv(t)
	writeGoalTestMcodeConfig(t, home, "zai-max", "real-model-1", "https://api.example.invalid/v1", true)

	// 1. 真实普通临时后台（无 Tasks 运行时）
	ephStateDir := filepath.Join(t.TempDir(), "eph-state")
	if err := os.MkdirAll(ephStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, ephClient, ephCaps := startRealBackendClient(t, backend.Config{
		Workspace:      paths.Root,
		WorkspaceID:    paths.WorkspaceID,
		WorkspaceLabel: "sample-app",
		WorkspaceMode:  backend.WorkspaceModeExplicit,
		Token:          "real-eph-token-01234567",
		StateDir:       ephStateDir,
	})
	if ephCaps.Tasks.ExecutionAvailable {
		t.Fatal("前提：临时咨询后台不应具备执行服务")
	}

	// 2. 构造真实持久执行服务（在 Start 确认后经 prepareManaged 返回）
	rtDir := filepath.Join(t.TempDir(), "rt")
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	checksDir := filepath.Join(t.TempDir(), "checks")
	if err := os.MkdirAll(checksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checksDir, "check.js"), []byte("process.exit(0);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	execStub := &realTestExecutor{started: make(chan struct{}, 1)}
	verStub := realTestVerifier{base: filepath.Join(t.TempDir(), "prepared")}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:      rtDir,
		Executor: execStub,
		Preparer: verStub,
		Verifier: verStub,
		CodingSOP: &taskruntime.CodingSOPConfig{
			PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
				b, _ := json.Marshal(codingsop.PlanResponse{
					PromptVersion: codingsop.PlanPromptID,
					Summary:       "补齐 README.md 健康检查说明",
					TargetFiles:   []string{"README.md"},
					Steps: []codingsop.PlanStep{{
						ID:           "s1",
						Summary:      "在 README.md 增加 /healthz 说明",
						TargetFiles:  []string{"README.md"},
						Verification: "node check.js",
					}},
				})
				return string(b), nil
			},
		},
	})
	if err != nil {
		t.Fatalf("taskruntime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	managedStateDir := filepath.Join(t.TempDir(), "managed-state")
	if err := os.MkdirAll(managedStateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, execClient, execCaps := startRealBackendClient(t, backend.Config{
		Workspace:      paths.Root,
		WorkspaceID:    paths.WorkspaceID,
		WorkspaceLabel: "sample-app",
		WorkspaceMode:  backend.WorkspaceModeExplicit,
		Token:          "real-exec-token-01234567",
		StateDir:       managedStateDir,
		Tasks: &backend.TasksConfig{
			Runtime:        rt,
			ConfigRevision: "real-cfg-rev-1",
			Profiles: []backend.TaskProfile{{
				Ref:         "mcode",
				Label:       "mcode · real-model-1",
				Agent:       "mcode",
				Model:       "real-model-1",
				ModelRef:    "m:custom_provider%3Azai-max:real-model-1:v:thinking",
				NetworkMode: "bridge",
				Destination: "zai-max · https://api.example.invalid",
				Available:   true,
				Runtime: runmodel.RuntimeProfile{
					Ref:    "mcode",
					Digest: "prof-real-dig-1",
					Image:  "img@sha256:1111",
					Argv:   []string{"fake"},
					Model:  "m:custom_provider%3Azai-max:real-model-1:v:thinking",
				},
			}},
			Workspaces: []backend.TaskWorkspace{{
				Ref:          "ws-sample-app",
				Label:        "sample-app",
				Root:         paths.Root,
				VerifierRefs: []string{"project-checks"},
			}},
			Verifiers: []backend.TaskVerifier{{
				Ref:           "project-checks",
				Label:         "项目声明式核验",
				WorkspaceRefs: []string{"ws-sample-app"},
				Profile:       realTestVerifierProfile(t, "project-checks", checksDir, "README.md"),
			}},
		},
	})

	// 3. 构造 goalHost，在 Plan 阶段连接临时后台，Start 确认后切入真实执行服务
	host := newGoalHost(ephClient, ephCaps, root, "mcode")
	defer func() { _ = host.Close() }()
	host.prepareManaged = func(_ context.Context, opts backendlaunch.PrepareManagedOptions) (*backendlaunch.ManagedHandle, error) {
		planned, err := backendlaunch.PlanPrepareManaged(opts)
		if err != nil {
			return nil, err
		}
		if opts.Confirm.WorkspaceID != planned.WorkspaceID || opts.Confirm.PlanDigest != planned.Digest {
			return nil, backendlaunch.ErrPrepareNotConfirmed
		}
		return &backendlaunch.ManagedHandle{
			Paths:      paths,
			Client:     execClient,
			Caps:       execCaps,
			InstanceID: execCaps.InstanceID,
			Started:    true,
		}, nil
	}

	// Step A: Plan（只读，零持久化副作用）
	plan, err := host.Plan(context.Background(), sampleCodingOffer())
	if err != nil {
		t.Fatalf("real backend Plan: %v", err)
	}
	if !plan.Ready || len(plan.Gaps) != 0 {
		t.Fatalf("真实临时后台 + 合成 HOME 新工程应 Ready=true，实际 ready=%v gaps=%v", plan.Ready, plan.Gaps)
	}
	tuiPlan := fromGoalPlan(plan)
	if tuiPlan.StartArgs.ProfileRef != "mcode" || tuiPlan.Preview.Execution == nil ||
		tuiPlan.Preview.Execution.Available || len(tuiPlan.Preview.Execution.Profiles) != 1 ||
		tuiPlan.Preview.Execution.Profiles[0].Model != "real-model-1" ||
		tuiPlan.Preview.Execution.Profiles[0].ModelRef != "m:custom_provider%3Azai-max:real-model-1:v:thinking" {
		t.Fatalf("端到端 Plan 未向 tui.GoalPlan 暴露真实本机模型绑定：startArgs=%+v exec=%+v", tuiPlan.StartArgs, tuiPlan.Preview.Execution)
	}
	if entries, _ := os.ReadDir(ephStateDir); len(entries) > 0 {
		for _, e := range entries {
			if e.Name() != "builtins-resources" {
				t.Fatalf("Plan 阶段不得在临时后台状态目录写入目标簿或回执，实际出现：%s", e.Name())
			}
		}
	}
	if _, err := os.Stat(paths.ManagedRoot); !os.IsNotExist(err) {
		t.Fatalf("Plan 阶段不得创建受管目录：%s", paths.ManagedRoot)
	}
	if entries, _ := os.ReadDir(managedStateDir); len(entries) != 0 {
		t.Fatalf("Plan 阶段不得在执行后台状态目录落盘，实际 %d 项", len(entries))
	}

	// Step B: Start（真实 fresh ui.goals.preview + 真实 ui.goals.start 进入编程 DAG）
	started, err := host.Start(context.Background(), plan, "cmd-real-dag-01")
	if err != nil {
		t.Fatalf("real backend Start: %v", err)
	}
	if started.Client != execClient || started.Caps.InstanceID != execCaps.InstanceID {
		t.Fatalf("Start 应返回真实执行服务 client/caps")
	}
	if started.Result.TopicID == "" || started.Result.GoalID == "" || started.Result.TaskID == "" {
		t.Fatalf("真实 ui.goals.start 应返回持久 Topic/Goal/Task ID：%+v", started.Result)
	}
	if !started.Result.TopicCreated || !started.Result.GoalCreated || started.Result.Replayed {
		t.Fatalf("首次启动标记异常：%+v", started.Result)
	}
	if started.Result.SuiteID != uiprotocol.SuiteCodingID || started.Result.SuiteRevision != uiprotocol.SuiteCodingRevision {
		t.Fatalf("套件绑定异常：%+v", started.Result)
	}

	// Step C: 核对真实目标看板已持久保存该 Topic、Goal 与 Task
	var board uiprotocol.BoardOut
	if err := started.Client.Call(context.Background(), uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{}, &board); err != nil {
		t.Fatalf("board.get: %v", err)
	}
	if len(board.Topics) != 1 || len(board.Goals) != 1 || board.Goals[0].ID != started.Result.GoalID {
		t.Fatalf("持久看板未记录真实目标：topics=%d goals=%d", len(board.Topics), len(board.Goals))
	}
	if board.Goals[0].CurrentTask == nil || board.Goals[0].CurrentTask.TaskID != started.Result.TaskID {
		t.Fatalf("持久目标未关联编程 DAG 任务：%+v", board.Goals[0].CurrentTask)
	}

	// Step D: 同一 commandID 重复调用 -> 真实后台幂等重放，不新建第二个目标/任务
	replayed, err := host.Start(context.Background(), plan, "cmd-real-dag-01")
	if err != nil {
		t.Fatalf("real backend replay Start: %v", err)
	}
	if !replayed.Result.Replayed || replayed.Result.TopicID != started.Result.TopicID ||
		replayed.Result.GoalID != started.Result.GoalID || replayed.Result.TaskID != started.Result.TaskID {
		t.Fatalf("真实后台重放结果不一致：first=%+v replay=%+v", started.Result, replayed.Result)
	}
}
