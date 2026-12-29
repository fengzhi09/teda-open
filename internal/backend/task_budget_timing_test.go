package backend

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

func decodeWebTaskBudgetGet(t *testing.T, resp *http.Response, raw []byte) (uiprotocol.TaskBudgetGetOut, map[string]any) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("web ui.task_budget.get status=%d body=%s", resp.StatusCode, raw)
	}
	var out uiprotocol.TaskBudgetGetOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode TaskBudgetGetOut: %v body=%s", err, raw)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("decode raw map: %v", err)
	}
	return out, rawMap
}

func budgetMapFromRaw(t *testing.T, rawMap map[string]any) map[string]any {
	t.Helper()
	bm, ok := rawMap["budget"].(map[string]any)
	if !ok || bm == nil {
		t.Fatalf("expected budget object in raw response, got %#v", rawMap["budget"])
	}
	return bm
}

func assertContainsGap(t *testing.T, gaps []string, substr string) {
	t.Helper()
	for _, g := range gaps {
		if strings.Contains(g, substr) {
			return
		}
	}
	t.Fatalf("expected gaps to contain %q, got %v", substr, gaps)
}

type backendSOPTimingStack struct {
	wsRoot       string
	planJSON     string
	nowFn        func() time.Time
	planEntered  chan struct{}
	planStream   chan struct{}
	planDone     chan struct{}
	planRelease  chan struct{}
	implEntered  chan struct{}
	implTool     chan struct{}
	implToolDone chan struct{}
	implRelease  chan struct{}
}

func (s *backendSOPTimingStack) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	td := filepath.Join(filepath.Dir(s.wsRoot), "sop-prep", string(spec.Run))
	src := filepath.Join(td, "source")
	ws := filepath.Join(td, "workspace")
	for _, d := range []string{src, ws} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return runmodel.Preparation{}, err
		}
		if err := os.WriteFile(filepath.Join(d, "product.js"), []byte("export function label(){return ''}\n"), 0o600); err != nil {
			return runmodel.Preparation{}, err
		}
	}
	return runmodel.Preparation{TaskDir: td, Workspace: ws, Baseline: "base-sop-" + runmodel.ArtifactID(spec.Run)}, nil
}

func (s *backendSOPTimingStack) ExecutePlan(ctx context.Context, spec runmodel.RunSpec, _, _ string, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	select {
	case s.planEntered <- struct{}{}:
	default:
	}
	for {
		select {
		case <-s.planStream:
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventCommandStarted, Text: "QA-INTERNAL-RAW-67 plan", At: s.nowFn()})
			s.planDone <- struct{}{}
		case <-s.planRelease:
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: s.planJSON, At: s.nowFn()})
			return runmodel.ExecutionOutcome{
				Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-plan-" + string(spec.Run)},
				Status:    runmodel.StatusClaimedComplete,
				EndReason: "end_turn",
			}, nil
		case <-ctx.Done():
			return runmodel.ExecutionOutcome{Status: runmodel.StatusStopped}, nil
		}
	}
}

func (s *backendSOPTimingStack) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	select {
	case s.implEntered <- struct{}{}:
	default:
	}
	for {
		select {
		case <-s.implTool:
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventCommandStarted, Text: "QA-INTERNAL-RAW-67 impl", At: s.nowFn()})
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventCommandFinished, ExitCode: 0, Text: "QA-INTERNAL-RAW-67 impl", At: s.nowFn()})
			s.implToolDone <- struct{}{}
		case <-s.implRelease:
			_ = os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "product.js"), []byte("export function label(n){return n<5?'库存紧张':''}\n"), 0o600)
			return runmodel.ExecutionOutcome{
				Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-impl-" + string(spec.Run)},
				Status:    runmodel.StatusClaimedComplete,
				EndReason: "end_turn",
			}, nil
		case <-ctx.Done():
			return runmodel.ExecutionOutcome{Status: runmodel.StatusStopped}, nil
		}
	}
}

func (s *backendSOPTimingStack) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: s.nowFn()}, nil
}

func (s *backendSOPTimingStack) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
}

func (s *backendSOPTimingStack) Freeze(_ context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	baseFiles := map[string]string{"product.js": "export function label(){return ''}\n"}
	candBytes, err := os.ReadFile(filepath.Join(spec.Spec.Workspace.Root, "product.js"))
	if err != nil {
		return runmodel.Candidate{}, err
	}
	baseSnap, err := codingsop.BuildBaselineSnapshot(spec.Spec.Workspace.Root, baseFiles)
	if err != nil {
		return runmodel.Candidate{}, err
	}
	patchArt, err := codingsop.DefaultFreeze(context.Background(), codingsop.FreezeRequest{
		RunID:      string(spec.Run),
		ReleaseRef: "teda/coding@1",
		Goal: codingsop.GoalBrief{
			GoalRevision: spec.Spec.CodingSOP.GoalRevision,
			Title:        spec.Spec.Goal,
			Behavior:     spec.Spec.Goal,
			AllowedPaths: []string{"product.js"},
		},
		Baseline:  baseSnap,
		Candidate: map[string]string{"product.js": string(candBytes)},
		SelfTest:  codingsop.SelfTestReport{Passed: true, Summary: "ok"},
		Grant: codingsop.ChangeGrant{
			GrantID: "g-sop", RunID: string(spec.Run), GoalRevision: spec.Spec.CodingSOP.GoalRevision,
			WorkspaceRef: spec.Spec.Workspace.Root, AllowedPaths: []string{"product.js"},
		},
		Verifier: codingsop.VerifierRef{ID: spec.Spec.Verification.Ref, Version: spec.Spec.Verification.Digest, Trusted: true},
	})
	if err != nil {
		return runmodel.Candidate{}, err
	}
	return runmodel.Candidate{
		ID: runmodel.ArtifactID("cand-" + string(spec.Run)), Task: spec.Task, Run: spec.Run,
		Baseline: spec.Baseline, BaselineDigest: baseSnap.Digest, TreeDigest: patchArt.ArtifactDigest, PatchDigest: patchArt.PatchDigest,
	}, nil
}

func (s *backendSOPTimingStack) Check(_ context.Context, spec runmodel.RunSpec, c runmodel.Candidate) (runmodel.VerificationResult, error) {
	return runmodel.VerificationResult{Candidate: c.ID, Run: c.Run, VerifierDigest: spec.Spec.Verification.Digest, Verdict: runmodel.VerdictVerified, Report: "report/ok"}, nil
}

func (s *backendSOPTimingStack) ReadArtifact(_ context.Context, _, _ string, offset uint64) (verification.ArtifactPage, error) {
	return verification.ArtifactPage{Data: []byte(`{"ok":true}`), Next: offset + 11, EOF: true}, nil
}

// TestTaskBudgetTimingCodingSOPDefaultNoPolicyNodeSwitchAndGranularity 端到端验证 Coding SOP 默认无策略任务：
// plan（L2）-> approve（等待用户）-> implement（L2，每 4 秒工具事件）-> behavior（步骤级粒度切换）-> 终态冻结。
func TestTaskBudgetTimingCodingSOPDefaultNoPolicyNodeSwitchAndGranularity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ws := filepath.Join(root, "show")
	checks := filepath.Join(root, "checks")
	rtDir := filepath.Join(root, "rt")
	stateDir := filepath.Join(root, "state")
	for _, d := range []string{ws, checks, rtDir, stateDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 14, 13, 27, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		cur = cur.Add(d)
		clockMu.Unlock()
	}

	var closePlan, closeImpl, closeBeh sync.Once
	planRelease := make(chan struct{})
	implRelease := make(chan struct{})
	behEntered := make(chan struct{}, 1)
	behRelease := make(chan struct{})
	releaseAll := func() {
		closePlan.Do(func() { close(planRelease) })
		closeImpl.Do(func() { close(implRelease) })
		closeBeh.Do(func() { close(behRelease) })
	}

	stack := &backendSOPTimingStack{
		wsRoot:       ws,
		planJSON:     `{"prompt_version":"coding.plan@1","summary":"low stock label","target_files":["product.js"],"steps":[{"id":"s1","summary":"edit product.js","target_files":["product.js"],"verification":"test"}]}`,
		nowFn:        nowFn,
		planEntered:  make(chan struct{}, 1),
		planStream:   make(chan struct{}, 1),
		planDone:     make(chan struct{}, 1),
		planRelease:  planRelease,
		implEntered:  make(chan struct{}, 1),
		implTool:     make(chan struct{}, 4),
		implToolDone: make(chan struct{}, 4),
		implRelease:  implRelease,
	}

	rt, err := taskruntime.New(taskruntime.Config{
		Dir: rtDir, Executor: stack, Preparer: stack, Verifier: stack,
		PermissionTimeout: 30 * time.Second, StopGrace: time.Second, VerifyTimeout: 5 * time.Second, Now: nowFn,
		CodingSOP: &taskruntime.CodingSOPConfig{
			CheckBaseline: func(_ context.Context, _ runmodel.RunSpec, _ codingsop.BaselineSnapshot, _ codingsop.ChangeGrant) (codingsop.BaselineEvidence, error) {
				return codingsop.BaselineEvidence{Status: codingsop.BaselineFailedAsExpected, FailureMatch: true, Summary: "reproduced"}, nil
			},
			RunBehavior: func(bctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate, snap codingsop.VerificationSnapshot) (codingsop.CheckReport, runmodel.VerificationResult, error) {
				select {
				case behEntered <- struct{}{}:
				default:
				}
				select {
				case <-behRelease:
				case <-bctx.Done():
					return codingsop.CheckReport{}, runmodel.VerificationResult{}, bctx.Err()
				}
				return snap.NewCheckReport("behavior", codingsop.CheckStatusPass, "ok"), runmodel.VerificationResult{
					Candidate: cand.ID, Run: cand.Run, VerifierDigest: spec.Spec.Verification.Digest, Verdict: runmodel.VerdictVerified, Report: "report/ok",
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	verA := runmodel.VerifierProfile{Ref: "ver-a", Argv: []string{"true"}, ReadRoot: checks, AllowedPaths: []string{"product.js"}, Digest: "ver-digest-a"}
	prof := TaskProfile{
		Ref: "prof-main", Label: "Codex", Agent: "mcode", Model: "glm-5.4", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "prof-main", Digest: "prof-d", Image: "fake@sha256:1", Argv: []string{"true"}, Model: "glm-5.4"},
	}
	svc, err := New(Config{
		Workspace: ws, WorkspaceID: "ws-f065-sop", Token: taskBudgetTestToken, StateDir: stateDir,
		BudgetSettingsPath: filepath.Join(root, "budget.json"), TaskBudgetPrefsPath: filepath.Join(root, "prefs.json"),
		Tasks: &TasksConfig{
			Runtime: rt, Artifacts: stack, EventBudget: 500,
			Profiles:   []TaskProfile{prof},
			Workspaces: []TaskWorkspace{{Ref: "ws-a", Label: "show", Root: ws, VerifierRefs: []string{"ver-a"}}},
			Verifiers:  []TaskVerifier{{Ref: "ver-a", Label: "checks", Profile: verA, WorkspaceRefs: []string{"ws-a"}}},
		},
	})
	if err != nil {
		_ = rt.Close(ctx)
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		svc.Close()
		_ = rt.Close(ctx)
		t.Fatal(err)
	}
	srv := &http.Server{Handler: svc.Handler(HandlerOptions{Address: ln.Addr().String()})}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		releaseAll()
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = srv.Shutdown(shCtx)
		cancel()
		svc.Close()
		_ = rt.Close(context.Background())
	}()

	cli, err := uiclient.New(uiclient.Config{URL: "http://" + ln.Addr().String(), Token: taskBudgetTestToken, InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}

	// 以默认无策略提交 Coding SOP 任务
	spec := runmodel.TaskSpec{
		Goal: "商品卡低库存提示", GoalMode: runmodel.GoalHost, Deadline: 120 * time.Second,
		Runtime: prof.Runtime, Workspace: runmodel.WorkspaceGrant{Root: ws}, Verification: verA,
		CodingSOP: &runmodel.CodingSOPSpec{Enabled: true, GoalRevision: "goal-f065-sop-r1", AllowedPaths: []string{"product.js"}},
	}
	v, err := rt.Submit(ctx, "cmd-sop-nopol", spec)
	if err != nil {
		t.Fatal(err)
	}

	// 1. plan 阶段
	<-stack.planEntered
	advance(3 * time.Second)
	stack.planStream <- struct{}{}
	<-stack.planDone
	advance(7 * time.Second)

	tbPlan, err := cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: v.ID})
	if err != nil {
		t.Fatalf("TaskBudgetGet(plan): %v", err)
	}
	if tbPlan.Budget.CallElapsedMs != 10_000 || tbPlan.Budget.IdleElapsedMs != 7_000 || tbPlan.Budget.CumulativeWallMs != 10_000 {
		t.Fatalf("plan 计时投影异常：%+v", tbPlan.Budget)
	}
	assertContainsGap(t, tbPlan.Gaps, "受管 L2 调用阶段（plan）")

	// 2. approve 阶段（等待用户）
	closePlan.Do(func() { close(planRelease) })
	var permDetail uiprotocol.TaskDetailOut
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		permDetail = callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: v.ID})
		if len(permDetail.Pending) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(permDetail.Pending) != 1 {
		t.Fatalf("未进入 approve 待审批态：%+v", permDetail)
	}
	advance(20 * time.Second)
	tbApprove, err := cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: v.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !tbApprove.Budget.WaitingUser || tbApprove.Budget.IdleElapsedMs != 0 || tbApprove.Budget.CallElapsedMs != 0 || tbApprove.Budget.CumulativeWallMs != 10_000 {
		t.Fatalf("approve 等待用户期间不应累加：%+v", tbApprove.Budget)
	}

	// 批准计划 -> implement 阶段每 4 秒工具事件
	p := permDetail.Pending[0]
	_ = callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		CommandID: "cmd-sop-approve", TaskID: v.ID, Run: p.Run, GrantEpoch: p.GrantEpoch,
		PermissionRef: p.PermissionRef, OptionID: uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision: permDetail.Revision, ExpectedBackendInstanceID: svc.InstanceID(),
	})
	<-stack.implEntered

	advance(4 * time.Second)
	stack.implTool <- struct{}{}
	<-stack.implToolDone
	toolAt := nowFn()
	advance(1500 * time.Millisecond)

	tbImpl, err := cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: v.ID})
	if err != nil {
		t.Fatal(err)
	}
	if tbImpl.Budget.LastProgressAt != toolAt.UTC().Format(time.RFC3339Nano) ||
		tbImpl.Budget.IdleElapsedMs != 1500 ||
		tbImpl.Budget.CallElapsedMs != 5500 ||
		tbImpl.Budget.CumulativeWallMs != 15_500 {
		t.Fatalf("implement 计时投影异常（应明确区分本阶段 L2 调用 5.5s 与累计 15.5s）：%+v", tbImpl.Budget)
	}
	assertContainsGap(t, tbImpl.Gaps, "受管 L2 调用阶段（implement）")

	// 3. 换节点到 behavior（非 L2 步骤粒度）
	closeImpl.Do(func() { close(implRelease) })
	<-behEntered
	advance(5 * time.Second)

	tbBeh, err := cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: v.ID})
	if err != nil {
		t.Fatal(err)
	}
	if tbBeh.Budget.CallElapsedMs != 5000 || tbBeh.Budget.IdleElapsedMs != 5000 || tbBeh.Budget.CumulativeWallMs != 15_500 {
		t.Fatalf("behavior 步骤节点计时投影异常：%+v", tbBeh.Budget)
	}
	assertContainsGap(t, tbBeh.Gaps, "步骤级别（behavior）")

	// 4. 完成并冻结
	closeBeh.Do(func() { close(behRelease) })
	deadlineDone := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadlineDone) {
		d := callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: v.ID})
		if d.Stage == string(taskruntime.StageSucceeded) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	advance(10 * time.Minute)
	tbDone, err := cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: v.ID})
	if err != nil {
		t.Fatal(err)
	}
	if tbDone.Budget.CallElapsedMs != 0 || tbDone.Budget.IdleElapsedMs != 0 || tbDone.Budget.CumulativeWallMs != 15_500 {
		t.Fatalf("终态任务计时未冻结：%+v", tbDone.Budget)
	}
}

// TestTaskBudgetTimingExplicitPolicyAndRestartDisconnectReconcile 验证：
//  1. 有显式策略时保留全部阈值与告警语义，同时实时投影进展与单次调用耗时；
//  2. 默认无策略任务遭遇后台崩溃/断线重启进入 reconciling 后，重连端（TUI + 新配对 WebUI）
//     观察到对账优先、call_elapsed_ms 与 idle_elapsed_ms 归零省略、last_progress_at 保持崩溃前真实时刻。
func TestTaskBudgetTimingExplicitPolicyAndRestartDisconnectReconcile(t *testing.T) {
	ctx := context.Background()

	t.Run("explicit policy preserves alert and continue semantics", func(t *testing.T) {
		var env *taskBudgetTestEnv
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var closeRel sync.Once
		rel := func() { closeRel.Do(func() { close(release) }) }

		env = newTaskBudgetTestEnv(t, false, 10*time.Second, func(ectx context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ectx.Done():
			}
			return runmodel.ExecutionOutcome{
				Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
				Status:   runmodel.StatusClaimedComplete, EndReason: "end_turn",
			}, nil
		})
		defer rel()

		sub := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
			CommandID: "cmd-f065-pol-1", Goal: "验证显式策略保留语义", GoalMode: uiprotocol.TaskGoalHost,
			ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a", DeadlineSeconds: 300,
			ExpectedBackendInstanceID: env.svc.InstanceID(),
			BudgetPolicy:              &uiprotocol.TaskBudgetPolicy{Enabled: true, IdleTimeoutMs: 5000, CallTimeoutMs: 12_000},
		})
		<-entered
		env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageRunning) })

		env.advance(6 * time.Second)
		checked, err := env.cli.TaskBudgetCheck(ctx, uiprotocol.TaskBudgetCheckArgs{TaskID: sub.TaskID})
		if err != nil {
			t.Fatal(err)
		}
		if checked.PolicySource != uiprotocol.TaskBudgetPolicySourceTask || checked.Budget == nil || checked.Budget.PendingAlert == nil {
			t.Fatalf("显式策略超过 5s 无进展应触发提醒：%+v", checked)
		}
		if checked.Budget.IdleElapsedMs != 6000 || checked.Budget.CallElapsedMs != 6000 {
			t.Fatalf("显式策略实时计时异常：%+v", checked.Budget)
		}
		pa := checked.Budget.PendingAlert
		if _, err := env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
			CommandID: "cmd-f065-pol-cont", TaskID: sub.TaskID, ExpectedRevision: checked.Revision,
			ExpectedBackendInstanceID: env.svc.InstanceID(),
			AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
			Action: uiprotocol.TaskBudgetActionContinue,
		}); err != nil {
			t.Fatalf("continue alert: %v", err)
		}
		env.advance(2 * time.Second)
		afterCont, err := env.cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: sub.TaskID})
		if err != nil {
			t.Fatal(err)
		}
		// 继续只重置提醒参考时点（防止同一证据立即再次提醒）；只读投影仍按真实证据计量，
		// 在途调用与无进展时长不得因点击继续而凭空缩短。
		if afterCont.Budget.PendingAlert != nil || afterCont.Budget.IdleElapsedMs != 8000 || afterCont.Budget.CallElapsedMs != 8000 {
			t.Fatalf("显式策略点击继续后应保留提醒去重并投影真实计时：%+v", afterCont.Budget)
		}
		rel()
		env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageSucceeded) })
	})

	t.Run("no-policy crash restart into reconciling and reconnect", func(t *testing.T) {
		var env *taskBudgetTestEnv
		var runNo atomic.Int32
		emitDone := make(chan struct{}, 1)
		rel1 := make(chan struct{})
		rel2 := make(chan struct{})
		run2Entered := make(chan struct{}, 1)
		var c1, c2 sync.Once

		env = newTaskBudgetTestEnv(t, false, 25*time.Millisecond, func(ectx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
			id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)}
			if runNo.Add(1) == 1 {
				env.advance(5 * time.Second)
				_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventCommandFinished, ExitCode: 0, Text: "ok", At: env.now()})
				emitDone <- struct{}{}
				select {
				case <-rel1:
				case <-ectx.Done():
				}
				return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusStopped}, nil
			}
			run2Entered <- struct{}{}
			select {
			case <-rel2:
			case <-ectx.Done():
			}
			return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}, nil
		})
		defer func() {
			c1.Do(func() { close(rel1) })
			c2.Do(func() { close(rel2) })
		}()

		sub := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
			CommandID: "cmd-f065-crash", Goal: "验证断线重启对账计时", GoalMode: uiprotocol.TaskGoalHost,
			ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a", DeadlineSeconds: 300,
			ExpectedBackendInstanceID: env.svc.InstanceID(),
		})
		<-emitDone
		lastProgAt := env.now()
		env.advance(4 * time.Second)

		// 捕获崩溃前 state.json 快照再优雅停服写回，模拟硬断线重启
		statePath := filepath.Join(env.rtDir, "state.json")
		snap, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		c1.Do(func() { close(rel1) })
		env.stop()
		if err := os.WriteFile(statePath, snap, 0o600); err != nil {
			t.Fatal(err)
		}

		// 重启且容器状态未知 -> 停留 reconciling
		env.advance(30 * time.Second)
		env.stack.mu.Lock()
		env.stack.reconcileRes = runmodel.ObservedUnknown
		env.stack.mu.Unlock()
		env.start()

		env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageReconciling) })
		env.advance(2 * time.Minute)

		// 新配对 WebUI 重连读取 ui.task_budget.get
		cookie2, sess2 := env.pairWeb()
		respRec, rawRec := env.webCall(cookie2, sess2.CSRF, uiprotocol.FuncTaskBudgetGet, map[string]any{"task_id": sub.TaskID}, nil)
		tbRec, rawRecMap := decodeWebTaskBudgetGet(t, respRec, rawRec)
		bmRec := budgetMapFromRaw(t, rawRecMap)
		if tbRec.PriorityAction != uiprotocol.TaskBudgetPriorityReconcile {
			t.Fatalf("对账期间应优先提示 reconcile：%+v", tbRec)
		}
		if _, hasCall := bmRec["call_elapsed_ms"]; hasCall {
			t.Fatalf("reconciling 状态不得输出 call_elapsed_ms：%s", rawRec)
		}
		if _, hasIdle := bmRec["idle_elapsed_ms"]; hasIdle {
			t.Fatalf("reconciling 状态不得输出 idle_elapsed_ms：%s", rawRec)
		}
		if tbRec.Budget.LastProgressAt != lastProgAt.UTC().Format(time.RFC3339Nano) {
			t.Fatalf("reconciling 状态 last_progress_at 应停在崩溃前进展 %s，实际 %s", lastProgAt.UTC().Format(time.RFC3339Nano), tbRec.Budget.LastProgressAt)
		}

		// 对账确认并 Retry -> 新 run 干净计时
		env.stack.mu.Lock()
		env.stack.reconcileRes = runmodel.ObservedTerminated
		env.stack.mu.Unlock()
		reconciled := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksReconcile, uiprotocol.TasksReconcileArgs{TaskID: sub.TaskID})
		_ = callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksRetry, uiprotocol.TasksRetryArgs{
			CommandID: "cmd-f065-crash-retry", TaskID: sub.TaskID, ExpectedRevision: reconciled.Revision, ExpectedBackendInstanceID: env.svc.InstanceID(),
		})
		<-run2Entered
		env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageRunning) })
		env.advance(3 * time.Second)
		tbRetry, err := env.cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: sub.TaskID})
		if err != nil {
			t.Fatal(err)
		}
		if tbRetry.Budget.CallElapsedMs != 3000 || tbRetry.Budget.IdleElapsedMs != 3000 {
			t.Fatalf("重启后重试新 run 计时应与旧 run 隔离：%+v", tbRetry.Budget)
		}
		c2.Do(func() { close(rel2) })
		env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageSucceeded) })
	})
}
