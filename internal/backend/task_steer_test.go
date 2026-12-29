package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const taskSteerTestToken = "steer-tok-0123456789"

type taskSteerTestEnv struct {
	t          *testing.T
	root       string
	rtDir      string
	stateDir   string
	budgetPath string
	wsDir      string
	checksDir  string
	stack      *taskBudgetCheckpointStack

	rt     *taskruntime.Runtime
	svc    *Service
	ts     *httptest.Server
	cli    *uiclient.Client
	origin string
}

func newTaskSteerTestEnv(t *testing.T, onExec func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error)) *taskSteerTestEnv {
	t.Helper()
	root := t.TempDir()
	wsDir := filepath.Join(root, "ws-steer")
	checksDir := filepath.Join(root, "checks")
	rtDir := filepath.Join(root, "task-rt")
	stateDir := filepath.Join(root, "state")
	for _, d := range []string{wsDir, checksDir, stateDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := &taskSteerTestEnv{
		t:          t,
		root:       root,
		rtDir:      rtDir,
		stateDir:   stateDir,
		budgetPath: filepath.Join(root, "budget.json"),
		wsDir:      wsDir,
		checksDir:  checksDir,
		stack:      &taskBudgetCheckpointStack{taskBudgetFakeStack: &taskBudgetFakeStack{onExec: onExec}},
	}
	env.start(defaultSteerProfiles(), true, "img-ver@sha256:ver1")
	t.Cleanup(env.stop)
	return env
}

func defaultSteerProfiles() []TaskProfile {
	return []TaskProfile{
		{
			Ref: "prof-fast", Label: "快速档位", Agent: "agent-fast", Model: "model-fast", ModelRef: "mref-fast",
			NetworkMode: "none", Available: true,
			Runtime: runmodel.RuntimeProfile{
				Ref: "prof-fast", Digest: "sha256:prof-fast", Image: "img-base@sha256:1111",
				Argv: []string{"fake-fast", "--secret-flag"}, Model: "model-fast", Network: false,
				CredentialEnvNames: []string{"SYNTHETIC_API_KEY"},
			},
		},
		{
			Ref: "prof-pro", Label: "强化档位", Agent: "agent-pro", Model: "model-pro", ModelRef: "mref-pro",
			NetworkMode: "none", Available: true,
			Runtime: runmodel.RuntimeProfile{
				Ref: "prof-pro", Digest: "sha256:prof-pro", Image: "img-base@sha256:1111",
				Argv: []string{"fake-pro"}, Model: "model-pro", Network: false,
			},
		},
		{
			Ref: "prof-alt-img", Label: "异构镜像档位", Agent: "agent-alt", Model: "model-alt",
			NetworkMode: "none", Available: true,
			Runtime: runmodel.RuntimeProfile{
				Ref: "prof-alt-img", Digest: "sha256:prof-alt-img", Image: "img-other@sha256:2222",
				Argv: []string{"fake-alt"}, Model: "model-alt", Network: false,
			},
		},
		{
			Ref: "prof-net", Label: "联网档位", Agent: "agent-net", Model: "model-net",
			NetworkMode: "egress", Destination: "api.example.invalid", Available: true,
			Runtime: runmodel.RuntimeProfile{
				Ref: "prof-net", Digest: "sha256:prof-net", Image: "img-base@sha256:1111",
				Argv: []string{"fake-net"}, Model: "model-net", Network: true,
			},
		},
		{
			Ref: "prof-down", Label: "离线档位", Agent: "agent-down", Model: "model-down",
			NetworkMode: "none", Available: false, UnavailableReason: "测试环境未启用该档位",
			Runtime: runmodel.RuntimeProfile{
				Ref: "prof-down", Digest: "sha256:prof-down", Image: "img-base@sha256:1111",
				Argv: []string{"fake-down"}, Model: "model-down", Network: false,
			},
		},
	}
}

func (e *taskSteerTestEnv) start(profiles []TaskProfile, checkpointPause bool, verifierImage string) {
	e.t.Helper()
	e.stop()

	resolver, err := NewTaskUsagePricingResolverFromPath(e.budgetPath, time.Now)
	if err != nil {
		e.t.Fatalf("NewTaskUsagePricingResolverFromPath: %v", err)
	}
	var ver runmodel.Verifier = e.stack.taskBudgetFakeStack
	if checkpointPause {
		ver = e.stack
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:               e.rtDir,
		Executor:          e.stack.taskBudgetFakeStack,
		Preparer:          e.stack.taskBudgetFakeStack,
		Verifier:          ver,
		ResolvePricing:    resolver,
		StopGrace:         2 * time.Second,
		PermissionTimeout: 5 * time.Second,
	})
	if err != nil {
		e.t.Fatalf("taskruntime.New: %v", err)
	}
	svc, err := New(Config{
		Workspace:           e.wsDir,
		StateDir:            e.stateDir,
		BudgetSettingsPath:  e.budgetPath,
		TaskBudgetPrefsPath: filepath.Join(e.root, "task-budget-prefs.json"),
		Token:               taskSteerTestToken,
		Tasks: &TasksConfig{
			Runtime:                rt,
			Artifacts:              e.stack.taskBudgetFakeStack,
			Profiles:               profiles,
			Workspaces:             []TaskWorkspace{{Ref: "ws-steer", Label: "测试工程", Root: e.wsDir, VerifierRefs: []string{"ver-main"}}},
			Verifiers:              []TaskVerifier{{Ref: "ver-main", Label: "固定验收器", WorkspaceRefs: []string{"ws-steer"}, Profile: runmodel.VerifierProfile{Ref: "ver-main", Digest: "sha256:ver-main", Image: verifierImage, Argv: []string{"go", "test"}, ReadRoot: e.checksDir, AllowedPaths: []string{"main.go"}}}},
			CheckpointPause:        checkpointPause,
			DefaultDeadlineSeconds: 120,
			MaxDeadlineSeconds:     300,
		},
	})
	if err != nil {
		_ = rt.Close(context.Background())
		e.t.Fatalf("backend.New: %v", err)
	}
	ts := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: taskSteerTestToken, InstanceID: svc.InstanceID()})
	if err != nil {
		ts.Close()
		svc.Close()
		_ = rt.Close(context.Background())
		e.t.Fatalf("uiclient.New: %v", err)
	}
	e.rt, e.svc, e.ts, e.cli, e.origin = rt, svc, ts, cli, ts.URL
}

func (e *taskSteerTestEnv) stop() {
	if e.ts != nil {
		e.ts.Close()
		e.ts = nil
	}
	if e.svc != nil {
		e.svc.Close()
		e.svc = nil
	}
	if e.rt != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = e.rt.Close(ctx)
		cancel()
		e.rt = nil
	}
}

func (e *taskSteerTestEnv) waitStage(taskID string, want string) uiprotocol.TaskDetailOut {
	e.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last uiprotocol.TaskDetailOut
	for time.Now().Before(deadline) {
		detail := callOK[uiprotocol.TaskDetailOut](e.t, e.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID})
		last = detail
		if detail.Stage == want {
			return detail
		}
		time.Sleep(15 * time.Millisecond)
	}
	e.t.Fatalf("timeout waiting for task %s stage=%s, last=%+v", taskID, want, last)
	return last
}

func requireSteerUIErr(t *testing.T, err error, wantCode string) *uiclient.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %s, got nil", wantCode)
	}
	var ue *uiclient.Error
	if !errors.As(err, &ue) {
		t.Fatalf("expected *uiclient.Error(%s), got %T: %v", wantCode, err, err)
	}
	if ue.Code != wantCode {
		t.Fatalf("expected error code %s, got %s (msg=%q)", wantCode, ue.Code, ue.Message)
	}
	return ue
}

func TestTaskSteerRunningSafePointEditHandoffAndCostImpact(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var execSpecs []runmodel.RunSpec
	run1Started := make(chan struct{})
	releaseRun1 := make(chan struct{})
	run2Started := make(chan struct{})
	releaseRun2 := make(chan struct{})
	var callNum atomic.Int32
	var originalObserver runmodel.Observer

	env := newTaskSteerTestEnv(t, func(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
		n := callNum.Add(1)
		mu.Lock()
		execSpecs = append(execSpecs, spec)
		mu.Unlock()
		ev := runmodel.UsageEvidence{
			Run: spec.Run, Phase: taskruntime.UsagePhaseExecute, ReceiptID: "rcpt-steer-" + string(spec.Run),
			Provider: "synth", RequestedModel: spec.Spec.Runtime.Model, ActualModel: spec.Spec.Runtime.Model,
			Input:  runmodel.ReceiptTokens(1_000_000*int64(n), "sdk.receipt"),
			Output: runmodel.ReceiptTokens(500_000*int64(n), "sdk.receipt"),
			At:     time.Now(),
		}
		_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		if n == 1 {
			originalObserver = obs
			close(run1Started)
			<-releaseRun1
		} else if n == 2 {
			close(run2Started)
			<-releaseRun2
		}
		return runmodel.ExecutionOutcome{
			Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
			Status:    runmodel.StatusClaimedComplete,
			EndReason: "end_turn",
		}, nil
	})
	// 启用无独立验收镜像以验证异构镜像档位兼容性拦截：先配置合成参考价格。
	env.start(defaultSteerProfiles(), true, "")

	// 配置参考单价（参照 model-fast），用于验证费用影响与参考模型差异提示。
	var budgetOut uiprotocol.BudgetOut
	if err := env.cli.Call(ctx, uiprotocol.FuncBudgetGet, uiprotocol.BudgetGetArgs{}, &budgetOut); err != nil {
		t.Fatalf("budget.get: %v", err)
	}
	if err := env.cli.Call(ctx, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Settings: uiprotocol.BudgetSettings{
			Enabled:      true,
			Model:        "model-fast",
			Currency:     "CNY",
			InputRate:    2_000_000,
			OutputRate:   4_000_000,
			OutputTokens: 200,
			Revision:     budgetOut.Settings.Revision,
		},
	}, &budgetOut); err != nil {
		t.Fatalf("budget.set: %v", err)
	}

	sub := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		CommandID:                 "steer-sub-1",
		Goal:                      "修复库存扣减边界",
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "prof-fast",
		WorkspaceRef:              "ws-steer",
		VerifierRef:               "ver-main",
	})
	<-run1Started
	running := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID})
	if running.Steer == nil || !running.Steer.CanSteer || running.Steer.EffectiveProfile.ProfileRef != "prof-fast" {
		t.Fatalf("expected running task steerable on prof-fast, got %+v", running.Steer)
	}

	// 设置任务级参考预算与累计时长提醒，验证调整预览按目标累计展示预算影响且不把参考价当账单。
	running = callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTaskBudgetPolicy, uiprotocol.TaskBudgetPolicyArgs{
		CommandID:                 "steer-budget-policy",
		TaskID:                    sub.TaskID,
		ExpectedRevision:          running.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		ExpectedWorkspaceID:       env.svc.workspaceIdentity().WorkspaceID,
		ExpectedWorkspaceRef:      "ws-steer",
		Policy: uiprotocol.TaskBudgetPolicy{
			Enabled: true, CostEnabled: true, Currency: "CNY",
			CostLimitMicros: 100_000_000, MaxCumulativeMs: 300_000,
		},
	})

	// 1. 只读预览：检查结构化差异、时机、安全点、费用影响、档位兼容性列表，并确保不泄露敏感/宿主信息。
	pv, err := env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID:               sub.TaskID,
		ExpectedWorkspaceID:  env.svc.workspaceIdentity().WorkspaceID,
		ExpectedWorkspaceRef: "ws-steer",
		ExpectedRun:          running.Runs[0].Run,
		ExpectedRevision:     running.Revision,
		Addition:             "补充并发扣减回归测试",
		ProfileRef:           "prof-pro",
	})
	if err != nil {
		t.Fatalf("TasksSteerPreview: %v", err)
	}
	if !pv.CanApply || pv.CanEdit || pv.CanCancel || pv.PreviewDigest == "" || pv.ConfigRevision == "" {
		t.Fatalf("unexpected preview flags/digests: %+v", pv)
	}
	if pv.ActiveRun != running.Runs[0].Run || pv.WorkspaceRef != "ws-steer" {
		t.Fatalf("unexpected preview bindings: %+v", pv)
	}
	if !pv.Diff.Goal.Changed || pv.Diff.Goal.BeforeGoal != "修复库存扣减边界" || pv.Diff.Goal.AfterGoal != "修复库存扣减边界\n补充并发扣减回归测试" {
		t.Fatalf("unexpected goal diff: %+v", pv.Diff.Goal)
	}
	if !pv.Diff.Profile.Changed || pv.Diff.Profile.Before.ProfileRef != "prof-fast" || pv.Diff.Profile.After.ProfileRef != "prof-pro" {
		t.Fatalf("unexpected profile diff: %+v", pv.Diff.Profile)
	}
	if !pv.Diff.ScopeUnchanged || !pv.Diff.VerifierUnchanged || pv.Diff.VerifierRef != "ver-main" {
		t.Fatalf("expected scope & verifier unchanged, got %+v", pv.Diff)
	}
	if pv.Timing.EffectiveTiming != uiprotocol.TaskSteerTimingNextSafePoint || pv.Timing.DispatchKind != uiprotocol.TaskSteerDispatchSafePointHandoff || !pv.Timing.RequiresFinalVerify || !pv.Timing.PreservesCheckpoint || !pv.Timing.PreservesSpentUsage {
		t.Fatalf("unexpected timing: %+v", pv.Timing)
	}
	if !pv.CostImpact.ReferenceOnly || pv.CostImpact.AutoCharge || pv.CostImpact.CurrentModel != "model-fast" || pv.CostImpact.TargetModel != "model-pro" || !pv.CostImpact.PricingModelMismatch || pv.CostImpact.Pricing == nil {
		t.Fatalf("unexpected cost impact: %+v", pv.CostImpact)
	}
	if len(pv.CostImpact.SpentByCurrency) != 1 || pv.CostImpact.SpentByCurrency[0].Currency != "CNY" ||
		pv.CostImpact.SpentByCurrency[0].KnownMicros == nil || *pv.CostImpact.SpentByCurrency[0].KnownMicros != 4_000_000 {
		t.Fatalf("expected Run 1 spent cost (4_000_000 micros CNY) in preview cost impact, got %+v", pv.CostImpact.SpentByCurrency)
	}
	// 预算影响按目标累计展示：已花费 4_000_000，额度 10_000_000，剩余 6_000_000；并给出独立预算调整入口。
	budgetImpact := pv.CostImpact.Budget
	if budgetImpact == nil || !budgetImpact.PolicyEnabled || budgetImpact.Currency != "CNY" ||
		budgetImpact.CostLimitMicros != 100_000_000 || budgetImpact.RemainingMicros == nil || *budgetImpact.RemainingMicros != 96_000_000 ||
		budgetImpact.RemainingTimeMs == nil || !budgetImpact.NextStepPriceKnown || len(budgetImpact.AdjustEntry) == 0 {
		t.Fatalf("expected cumulative budget impact with independent adjust entry, got %+v", budgetImpact)
	}
	if !slices.Contains(budgetImpact.AdjustEntry, uiprotocol.FuncTaskBudgetPolicy) || !slices.Contains(budgetImpact.AdjustEntry, uiprotocol.FuncTaskBudgetResolve) {
		t.Fatalf("budget impact must point to the independent budget policy/resolve entry: %v", budgetImpact.AdjustEntry)
	}
	joinedNotes := strings.Join(budgetImpact.Notes, "\n")
	if !strings.Contains(joinedNotes, "参考价不是账单") || !strings.Contains(joinedNotes, "不会清零") {
		t.Fatalf("budget impact notes must state reference-not-bill and no reset: %v", budgetImpact.Notes)
	}

	// 检查可用档位列表：prof-fast 当前、prof-pro 兼容、prof-down 不可用、prof-net 联网越权不兼容、prof-alt-img 共享验收镜像不兼容。
	optsByRef := map[string]uiprotocol.TaskSteerProfileOption{}
	for _, opt := range pv.AvailableProfiles {
		optsByRef[opt.ProfileRef] = opt
	}
	if !optsByRef["prof-fast"].Current || !optsByRef["prof-pro"].Compatible || optsByRef["prof-down"].Compatible || optsByRef["prof-net"].Compatible || optsByRef["prof-alt-img"].Compatible {
		t.Fatalf("unexpected available_profiles compatibility: %+v", optsByRef)
	}

	// 脱敏边界校验：预览输出不得泄露宿主路径、镜像、argv 或环境变量名。
	rawPV, _ := json.Marshal(pv)
	for _, secret := range []string{env.wsDir, env.checksDir, "img-base@sha256", "--secret-flag", "SYNTHETIC_API_KEY"} {
		if strings.Contains(string(rawPV), secret) {
			t.Fatalf("preview leaked sensitive/host token %q: %s", secret, string(rawPV))
		}
	}

	// 2. 确认持久化待生效调整。
	confirmed, err := env.cli.TasksSteerConfirm(ctx, uiprotocol.TasksSteerConfirmArgs{
		CommandID:              "cmd-steer-confirm-1",
		TaskID:                 sub.TaskID,
		ExpectedRevision:       pv.Revision,
		ExpectedWorkspaceID:    pv.WorkspaceID,
		ExpectedWorkspaceRef:   pv.WorkspaceRef,
		ExpectedGoalID:         pv.GoalID,
		ExpectedRun:            pv.ActiveRun,
		ExpectedConfigRevision: pv.ConfigRevision,
		PreviewDigest:          pv.PreviewDigest,
		Addition:               "补充并发扣减回归测试",
		ProfileRef:             "prof-pro",
	})
	if err != nil {
		t.Fatalf("TasksSteerConfirm: %v", err)
	}
	if confirmed.Steer == nil || confirmed.Steer.Pending == nil || confirmed.Steer.CanSteer || !confirmed.Steer.CanEdit || !confirmed.Steer.CanCancel {
		t.Fatalf("expected pending steer visible on TaskDetailOut: %+v", confirmed.Steer)
	}
	steerID := confirmed.Steer.Pending.SteerID
	if confirmed.Steer.LastApplied != nil || confirmed.Goal != running.Goal || confirmed.Runs[0].Run != running.Runs[0].Run {
		t.Fatalf("confirmed adjustment changed the original execution before the safe point: %+v", confirmed.Steer)
	}

	// 3. 单任务并发控制：已有 pending 调整时禁止再新增第二条调整。
	pvSecond, err := env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID:   sub.TaskID,
		Addition: "第二条冲突补充",
	})
	if err != nil {
		t.Fatalf("second preview: %v", err)
	}
	if pvSecond.CanApply || pvSecond.BlockedReason == "" {
		t.Fatalf("expected second confirm blocked by existing pending steer, got %+v", pvSecond)
	}
	_, err = env.cli.TasksSteerConfirm(ctx, uiprotocol.TasksSteerConfirmArgs{
		CommandID:              "cmd-steer-confirm-2",
		TaskID:                 sub.TaskID,
		ExpectedRevision:       pvSecond.Revision,
		ExpectedConfigRevision: pvSecond.ConfigRevision,
		PreviewDigest:          pvSecond.PreviewDigest,
		Addition:               "第二条冲突补充",
	})
	requireSteerUIErr(t, err, uiprotocol.CodeInvalidState)

	// 4. 编辑尚未生效的待生效调整（必须先按 steer_id 预览编辑差异）。
	pvEdit, err := env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID:     sub.TaskID,
		SteerID:    steerID,
		Addition:   "支持左手模式",
		ProfileRef: "prof-pro",
	})
	if err != nil {
		t.Fatalf("preview edit: %v", err)
	}
	if !pvEdit.CanEdit || pvEdit.CanApply {
		t.Fatalf("expected CanEdit=true CanApply=false, got %+v", pvEdit)
	}
	edited, err := env.cli.TasksSteerEdit(ctx, uiprotocol.TasksSteerEditArgs{
		CommandID:              "cmd-steer-edit-1",
		TaskID:                 sub.TaskID,
		SteerID:                steerID,
		ExpectedRevision:       pvEdit.Revision,
		ExpectedWorkspaceID:    pvEdit.WorkspaceID,
		ExpectedWorkspaceRef:   pvEdit.WorkspaceRef,
		ExpectedGoalID:         pvEdit.GoalID,
		ExpectedRun:            pvEdit.ActiveRun,
		ExpectedConfigRevision: pvEdit.ConfigRevision,
		PreviewDigest:          pvEdit.PreviewDigest,
		Addition:               "支持左手模式",
		ProfileRef:             "prof-pro",
	})
	if err != nil {
		t.Fatalf("TasksSteerEdit: %v", err)
	}
	if edited.Steer == nil || edited.Steer.Pending == nil || edited.Steer.Pending.EditCount != 1 || edited.Steer.Pending.Diff.Goal.Addition != "支持左手模式" {
		t.Fatalf("expected edited pending steer, got %+v", edited.Steer)
	}

	// 5. 释放 Run 1：安全点交接启动 Run 2，验证 Run 2 实际收到新 Goal 与 prof-pro，且在运行中 TaskDetailOut 立即展示新模型而非被旧 LastRun 覆盖。
	close(releaseRun1)
	<-run2Started

	duringRun2 := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID})
	if duringRun2.ProfileRef != "prof-pro" || duringRun2.Model != "model-pro" {
		t.Fatalf("expected active Run 2 detail to show prof-pro/model-pro (not overwritten by LastRun), got profile=%q model=%q", duringRun2.ProfileRef, duringRun2.Model)
	}

	mu.Lock()
	originalSpec := execSpecs[0]
	mu.Unlock()
	late := runmodel.ProgressEvent{Run: originalSpec.Run, Kind: runmodel.EventRunEnded, Dispatch: &runmodel.DispatchReceipt{
		ID: runmodel.DispatchFor(originalSpec.Task, originalSpec.Run, "execute"), Status: runmodel.DispatchReported,
	}}
	if err := originalObserver.Emit(late); err == nil {
		t.Fatal("superseded run accepted a late original result")
	}
	close(releaseRun2)
	// 无声明式断言的补充要求进入待人工复核（不误报 succeeded，也不伪装环境故障），
	// 在同一冻结候选上补充可信声明式断言复验后通过，不重复运行 L2。
	pr := env.waitStage(sub.TaskID, string(taskruntime.StagePendingReview))
	if pr.Failure != nil || pr.Steer == nil || pr.Steer.Acceptance == nil || pr.Steer.Acceptance.Review == nil {
		t.Fatalf("expected clean pending_review with acceptance review details, got failure=%+v steer=%+v", pr.Failure, pr.Steer)
	}
	rev := pr.Steer.Acceptance.Review
	if !rev.MachinePassed || !rev.CanReverify || !rev.CanApprove || len(rev.UnverifiedItems) != 1 || rev.UnverifiedItems[0].Addition != "支持左手模式" {
		t.Fatalf("unexpected pending review details: %+v", rev)
	}
	done, err := env.cli.TasksSteerReview(ctx, uiprotocol.TasksSteerReviewArgs{
		CommandID:            "cmd-steer-reverify-1",
		TaskID:               sub.TaskID,
		Action:               uiprotocol.TaskSteerReviewActionReverify,
		ExpectedRevision:     pr.Revision,
		ExpectedWorkspaceID:  env.svc.workspaceIdentity().WorkspaceID,
		ExpectedWorkspaceRef: rev.WorkspaceRef,
		ExpectedGoalID:       rev.GoalID,
		ExpectedGoalRevision: rev.GoalRevision,
		ExpectedRun:          rev.Run,
		ExpectedGrantEpoch:   rev.GrantEpoch,
		ExpectedPatchDigest:  rev.PatchDigest,
		ExpectedCandidateID:  rev.CandidateID,
		PermissionRef:        rev.PermissionRef,
		ReviewDigest:         rev.ReviewDigest,
		Assertions: []uiprotocol.TaskSteerAssertion{
			{Kind: runmodel.AssertFileContains, Name: "库存示例回归断言", Path: "main.go", Text: "stock"},
		},
	})
	if err != nil {
		t.Fatalf("TasksSteerReview reverify: %v", err)
	}
	if done.Stage != string(taskruntime.StageSucceeded) {
		t.Fatalf("expected succeeded after assertion reverify, got %+v", done)
	}

	mu.Lock()
	specs := append([]runmodel.RunSpec(nil), execSpecs...)
	mu.Unlock()
	if len(specs) != 2 {
		t.Fatalf("expected 2 real L2 executions, got %d", len(specs))
	}
	if specs[0].Spec.Runtime.Ref != "prof-fast" || specs[0].Spec.Goal != "修复库存扣减边界" {
		t.Fatalf("unexpected Run 1 spec: %+v", specs[0])
	}
	if specs[1].Spec.Runtime.Ref != "prof-pro" || specs[1].Spec.Runtime.Model != "model-pro" ||
		specs[1].Spec.Goal != "修复库存扣减边界\n支持左手模式" || specs[1].Checkpoint.ID == "" {
		t.Fatalf("Run 2 did not receive steered goal/model/checkpoint: %+v", specs[1])
	}

	// 6. 检查终态详情：待生效清空、last_applied/prior_evidence/spent usage/events 完整。
	if done.ProfileRef != "prof-pro" || done.Model != "model-pro" || done.Verification == nil || done.Verification.Verdict != string(runmodel.VerdictVerified) {
		t.Fatalf("expected verified done task on prof-pro, got %+v", done)
	}
	if done.Steer == nil || done.Steer.Pending != nil || done.Steer.LastApplied == nil || done.Steer.LastApplied.SteerID != steerID {
		t.Fatalf("expected last_applied=%s with nil pending, got %+v", steerID, done.Steer)
	}
	if done.Steer.LastApplied.PreservedCheckpointID == "" || done.Steer.LastApplied.AppliedRun != string(specs[1].Run) {
		t.Fatalf("unexpected last_applied metadata: %+v", done.Steer.LastApplied)
	}
	if len(done.Steer.PriorEvidence) == 0 || done.Steer.PriorEvidence[0].Run != string(specs[0].Run) {
		t.Fatalf("expected Run 1 evidence preserved, got %+v", done.Steer.PriorEvidence)
	}
	if done.Usage == nil || len(done.Usage.ByCurrency) != 1 || done.Usage.ByCurrency[0].Currency != "CNY" ||
		done.Usage.ByCurrency[0].KnownMicros == nil || *done.Usage.ByCurrency[0].KnownMicros != 12_000_000 {
		t.Fatalf("expected Run 1 + Run 2 spent usage preserved (12_000_000 micros CNY), got %+v", done.Usage)
	}
	// 换模型与重跑不得把累计用量/时长重新置零：预算策略与累计墙钟在安全点交接后仍保留。
	if done.Budget == nil || done.Budget.Policy == nil || !done.Budget.Policy.Enabled ||
		done.Budget.Policy.CostLimitMicros != 100_000_000 || done.Budget.CumulativeWallMs <= 0 {
		t.Fatalf("budget policy and cumulative wall must survive steer handoff without reset: %+v", done.Budget)
	}

	events := callOK[uiprotocol.TasksEventsOut](t, env.cli, uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: sub.TaskID})
	seenKinds := map[string]bool{}
	var stagedEvent, appliedEvent uiprotocol.TaskEventOut
	for _, ev := range events.Events {
		seenKinds[ev.Kind] = true
		switch ev.Kind {
		case taskruntime.EventSteerStaged:
			stagedEvent = ev
		case taskruntime.EventSteerApplied:
			appliedEvent = ev
		}
	}
	if stagedEvent.Seq >= appliedEvent.Seq || stagedEvent.Run != string(specs[0].Run) || appliedEvent.Run != string(specs[1].Run) {
		t.Fatalf("steer receipt mismatch: confirmed=%+v applied=%+v", stagedEvent, appliedEvent)
	}
	t.Logf("steer=%s confirmed=%d run=%s applied=%d run=%s late_original=rejected executions=%d", steerID,
		stagedEvent.Seq, stagedEvent.Run, appliedEvent.Seq, appliedEvent.Run, callNum.Load())
	for _, kind := range []string{taskruntime.EventSteerStaged, taskruntime.EventSteerEdited, taskruntime.EventSteerApplied} {
		if !seenKinds[kind] {
			t.Fatalf("expected task event %q in %+v", kind, events.Events)
		}
	}
}

func TestTaskSteerSecurityBindingsIdempotencyCancelAndRestartRecovery(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var execSpecs []runmodel.RunSpec
	run1Started := make(chan struct{})
	releaseRun1 := make(chan struct{})
	var callNum atomic.Int32

	env := newTaskSteerTestEnv(t, func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
		n := callNum.Add(1)
		mu.Lock()
		execSpecs = append(execSpecs, spec)
		mu.Unlock()
		if n == 1 {
			close(run1Started)
			<-releaseRun1
		}
		return runmodel.ExecutionOutcome{
			Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
			Status:    runmodel.StatusClaimedComplete,
			EndReason: "end_turn",
		}, nil
	})

	sub := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		CommandID:                 "sec-sub-1",
		Goal:                      "原始任务目标",
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "prof-fast",
		WorkspaceRef:              "ws-steer",
		VerifierRef:               "ver-main",
	})
	<-run1Started
	running := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID})
	callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksPause, uiprotocol.TasksPauseArgs{
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		CommandID:                 "sec-pause-1",
		TaskID:                    sub.TaskID,
		ExpectedRevision:          running.Revision,
	})
	close(releaseRun1)
	paused := env.waitStage(sub.TaskID, "paused")

	// 1. 只允许已登记、可用且兼容的档位；不猜模型名。
	_, err := env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{TaskID: sub.TaskID, ProfileRef: "gpt-5-guessed"})
	requireSteerUIErr(t, err, uiprotocol.CodeInvalidArgument)
	_, err = env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{TaskID: sub.TaskID, ProfileRef: "prof-down"})
	requireSteerUIErr(t, err, uiprotocol.CodeInvalidState)
	_, err = env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{TaskID: sub.TaskID, ProfileRef: "prof-net"})
	requireSteerUIErr(t, err, uiprotocol.CodeInvalidArgument)

	// 2. 工作区/目标/实例/运行/修订/配置修订/预览摘要绑定校验。
	_, err = env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{TaskID: sub.TaskID, ExpectedWorkspaceID: "ws-other", Addition: "a"})
	requireSteerUIErr(t, err, uiprotocol.CodeAccessDenied)
	_, err = env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{TaskID: sub.TaskID, ExpectedWorkspaceRef: "other-ws", Addition: "a"})
	requireSteerUIErr(t, err, uiprotocol.CodeAccessDenied)
	_, err = env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{TaskID: sub.TaskID, ExpectedGoalID: "g-other", Addition: "a"})
	requireSteerUIErr(t, err, uiprotocol.CodeAccessDenied)
	_, err = env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{TaskID: sub.TaskID, ExpectedRun: "r-0000000000000000", Addition: "a"})
	requireSteerUIErr(t, err, uiprotocol.CodeRevisionMismatch)
	_, err = env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{TaskID: sub.TaskID, ExpectedRevision: paused.Revision + 9, Addition: "a"})
	requireSteerUIErr(t, err, uiprotocol.CodeRevisionMismatch)

	pv, err := env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID:     sub.TaskID,
		Addition:   "补充暂停期间约束",
		ProfileRef: "prof-pro",
	})
	if err != nil {
		t.Fatalf("paused preview: %v", err)
	}
	if pv.ActiveRun != "" || pv.LastRun == "" {
		t.Fatalf("paused preview should report empty active_run and non-empty last_run: %+v", pv)
	}

	// 错误实例 ID / 错误配置修订 / 篡改预览摘要均须拒绝。
	_, err = env.cli.TasksSteerConfirm(ctx, uiprotocol.TasksSteerConfirmArgs{
		CommandID: "bad-inst", TaskID: sub.TaskID, ExpectedRevision: pv.Revision,
		ExpectedBackendInstanceID: "b-stale-instance", ExpectedConfigRevision: pv.ConfigRevision,
		PreviewDigest: pv.PreviewDigest, Addition: "补充暂停期间约束", ProfileRef: "prof-pro",
	})
	requireSteerUIErr(t, err, uiprotocol.CodeBackendChanged)

	_, err = env.cli.TasksSteerConfirm(ctx, uiprotocol.TasksSteerConfirmArgs{
		CommandID: "bad-cfg", TaskID: sub.TaskID, ExpectedRevision: pv.Revision,
		ExpectedConfigRevision: "cfg-stale", PreviewDigest: pv.PreviewDigest,
		Addition: "补充暂停期间约束", ProfileRef: "prof-pro",
	})
	requireSteerUIErr(t, err, uiprotocol.CodeRevisionMismatch)

	_, err = env.cli.TasksSteerConfirm(ctx, uiprotocol.TasksSteerConfirmArgs{
		CommandID: "bad-digest", TaskID: sub.TaskID, ExpectedRevision: pv.Revision,
		ExpectedConfigRevision: pv.ConfigRevision, PreviewDigest: "pv-tampered",
		Addition: "补充暂停期间约束", ProfileRef: "prof-pro",
	})
	requireSteerUIErr(t, err, uiprotocol.CodeRevisionMismatch)

	// 3. 跨端幂等重放与冲突检测（Confirm -> Edit -> Cancel）。
	cliB, err := uiclient.New(uiclient.Config{URL: env.origin, Token: taskSteerTestToken, InstanceID: env.svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	confirmArgs := uiprotocol.TasksSteerConfirmArgs{
		CommandID: "cmd-idem-confirm", TaskID: sub.TaskID, ExpectedRevision: pv.Revision,
		ExpectedWorkspaceID: pv.WorkspaceID, ExpectedWorkspaceRef: pv.WorkspaceRef, ExpectedGoalID: pv.GoalID,
		ExpectedRun: pv.LastRun, ExpectedConfigRevision: pv.ConfigRevision,
		PreviewDigest: pv.PreviewDigest, Addition: "补充暂停期间约束", ProfileRef: "prof-pro",
	}
	firstConfirm, err := env.cli.TasksSteerConfirm(ctx, confirmArgs)
	if err != nil {
		t.Fatalf("first confirm: %v", err)
	}
	replayConfirm, err := cliB.TasksSteerConfirm(ctx, confirmArgs)
	if err != nil {
		t.Fatalf("cross-client idempotent confirm replay must succeed, got %v", err)
	}
	if replayConfirm.Revision != firstConfirm.Revision || replayConfirm.Steer.Pending.SteerID != firstConfirm.Steer.Pending.SteerID {
		t.Fatalf("confirm replay mismatch: first=%+v replay=%+v", firstConfirm.Steer, replayConfirm.Steer)
	}
	conflictConfirm := confirmArgs
	conflictConfirm.Addition = "同 command_id 换内容"
	_, err = cliB.TasksSteerConfirm(ctx, conflictConfirm)
	requireSteerUIErr(t, err, uiprotocol.CodeConflict)

	sid := firstConfirm.Steer.Pending.SteerID
	pvEdit, err := cliB.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID: sub.TaskID, SteerID: sid, Addition: "编辑后的约束", ProfileRef: "prof-pro",
	})
	if err != nil {
		t.Fatalf("preview edit: %v", err)
	}
	editArgs := uiprotocol.TasksSteerEditArgs{
		CommandID: "cmd-idem-edit", TaskID: sub.TaskID, SteerID: sid, ExpectedRevision: pvEdit.Revision,
		ExpectedConfigRevision: pvEdit.ConfigRevision, PreviewDigest: pvEdit.PreviewDigest,
		Addition: "编辑后的约束", ProfileRef: "prof-pro",
	}
	firstEdit, err := env.cli.TasksSteerEdit(ctx, editArgs)
	if err != nil {
		t.Fatalf("first edit: %v", err)
	}
	replayEdit, err := cliB.TasksSteerEdit(ctx, editArgs)
	if err != nil || replayEdit.Revision != firstEdit.Revision {
		t.Fatalf("cross-client edit replay failed: err=%v rev=%d vs %d", err, replayEdit.Revision, firstEdit.Revision)
	}
	conflictEdit := editArgs
	conflictEdit.PreviewDigest = "pv-other"
	_, err = cliB.TasksSteerEdit(ctx, conflictEdit)
	requireSteerUIErr(t, err, uiprotocol.CodeConflict)

	// 取消修改及其跨端幂等重放。
	cancelArgs := uiprotocol.TasksSteerCancelArgs{
		CommandID: "cmd-idem-cancel", TaskID: sub.TaskID, SteerID: sid,
		ExpectedRevision: firstEdit.Revision, ExpectedRun: pv.LastRun,
	}
	canceled, err := env.cli.TasksSteerCancel(ctx, cancelArgs)
	if err != nil {
		t.Fatalf("cancel steer: %v", err)
	}
	if canceled.Steer == nil || canceled.Steer.Pending != nil || len(canceled.Steer.History) != 1 || canceled.Steer.History[0].Status != uiprotocol.TaskSteerStatusCanceled {
		t.Fatalf("expected pending steer canceled, got %+v", canceled.Steer)
	}
	replayCancel, err := cliB.TasksSteerCancel(ctx, cancelArgs)
	if err != nil || replayCancel.Revision != canceled.Revision {
		t.Fatalf("cross-client cancel replay failed: err=%v", err)
	}

	// 4. 重新暂存一条指向 prof-pro 的待生效调整，测试重启恢复 + 过期模型档位拦截 + 正常恢复执行。
	pv2, err := env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID: sub.TaskID, Addition: "重启后继续执行的补充要求", ProfileRef: "prof-pro",
	})
	if err != nil {
		t.Fatalf("preview before restart: %v", err)
	}
	beforeRestart, err := env.cli.TasksSteerConfirm(ctx, uiprotocol.TasksSteerConfirmArgs{
		CommandID: "cmd-before-restart", TaskID: sub.TaskID, ExpectedRevision: pv2.Revision,
		ExpectedConfigRevision: pv2.ConfigRevision, PreviewDigest: pv2.PreviewDigest,
		Addition: "重启后继续执行的补充要求", ProfileRef: "prof-pro",
	})
	if err != nil {
		t.Fatalf("confirm before restart: %v", err)
	}
	oldInstanceID := env.svc.InstanceID()
	oldPendingID := beforeRestart.Steer.Pending.SteerID

	// 重启后台 2：移除 prof-pro（模拟过期模型注销）-> Resume 必须被 applySteerHook 拦截，不得带入过期模型。
	onlyFast := []TaskProfile{defaultSteerProfiles()[0]}
	env.start(onlyFast, true, "img-ver@sha256:ver1")

	recovered := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID})
	if recovered.Steer == nil || recovered.Steer.Pending == nil || recovered.Steer.Pending.SteerID != oldPendingID {
		t.Fatalf("expected pending steer %s recovered after restart, got %+v", oldPendingID, recovered.Steer)
	}
	// 旧实例客户端的取消/操作必须被拒绝。
	_, err = env.cli.TasksSteerCancel(ctx, uiprotocol.TasksSteerCancelArgs{
		CommandID: "stale-inst-cancel", TaskID: sub.TaskID, SteerID: oldPendingID,
		ExpectedRevision: recovered.Revision, ExpectedBackendInstanceID: oldInstanceID,
	})
	requireSteerUIErr(t, err, uiprotocol.CodeBackendChanged)

	// 过期模型 prof-pro 未登记：Resume 必须报 RegistrationChanged 且任务保持 paused。
	err = env.cli.Call(ctx, uiprotocol.FuncTasksResume, uiprotocol.TasksResumeArgs{
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		CommandID:                 "resume-expired-profile",
		TaskID:                    sub.TaskID,
		ExpectedRevision:          recovered.Revision,
	}, &uiprotocol.TaskDetailOut{})
	requireSteerUIErr(t, err, uiprotocol.CodeRegistrationChanged)

	// 重启后台 3：恢复登记 prof-pro -> Resume 成功并实际以 prof-pro 与补充后目标执行 Run 2。
	env.start(defaultSteerProfiles(), true, "img-ver@sha256:ver1")
	recovered2 := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID})
	callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksResume, uiprotocol.TasksResumeArgs{
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		CommandID:                 "resume-after-restart-ok",
		TaskID:                    sub.TaskID,
		ExpectedRevision:          recovered2.Revision,
	})
	prRestart := env.waitStage(sub.TaskID, string(taskruntime.StagePendingReview))
	if prRestart.Steer == nil || prRestart.Steer.Acceptance == nil || prRestart.Steer.Acceptance.Review == nil {
		t.Fatalf("expected pending_review after resumed unasserted steer, got %+v", prRestart)
	}
	revR := prRestart.Steer.Acceptance.Review
	done, err := env.cli.TasksSteerReview(ctx, uiprotocol.TasksSteerReviewArgs{
		CommandID:            "review-after-restart-approve",
		TaskID:               sub.TaskID,
		Action:               uiprotocol.TaskSteerReviewActionApprove,
		ExpectedRevision:     prRestart.Revision,
		ExpectedWorkspaceID:  env.svc.workspaceIdentity().WorkspaceID,
		ExpectedWorkspaceRef: revR.WorkspaceRef,
		ExpectedGoalID:       revR.GoalID,
		ExpectedGoalRevision: revR.GoalRevision,
		ExpectedRun:          revR.Run,
		ExpectedGrantEpoch:   revR.GrantEpoch,
		ExpectedPatchDigest:  revR.PatchDigest,
		ExpectedCandidateID:  revR.CandidateID,
		PermissionRef:        revR.PermissionRef,
		ReviewDigest:         revR.ReviewDigest,
	})
	if err != nil {
		t.Fatalf("TasksSteerReview approve after restart: %v", err)
	}
	if done.Stage != string(taskruntime.StageSucceeded) || done.ProfileRef != "prof-pro" || done.Steer == nil || done.Steer.LastApplied == nil || done.Steer.LastApplied.SteerID != oldPendingID {
		t.Fatalf("expected resumed run after restart to apply pending steer on prof-pro: %+v", done)
	}
	mu.Lock()
	gotSpecs := append([]runmodel.RunSpec(nil), execSpecs...)
	mu.Unlock()
	if len(gotSpecs) != 2 || gotSpecs[1].Spec.Runtime.Ref != "prof-pro" || gotSpecs[1].Spec.Goal != "原始任务目标\n重启后继续执行的补充要求" || gotSpecs[1].Checkpoint.ID == "" {
		t.Fatalf("expected Run 2 on prof-pro from checkpoint after restart, got %+v", gotSpecs)
	}
}

// TestTaskSteerConfirmReplaySurvivesProfileDeregistration 验证首次确认后档位注销，
// 同 command_id 同参数重试仍取回原回执；变造参数与其他实例必须拒绝。
func TestTaskSteerConfirmReplaySurvivesProfileDeregistration(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	env := newTaskSteerTestEnv(t, func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
		startOnce.Do(func() { close(started) })
		<-release
		return runmodel.ExecutionOutcome{
			Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
			Status:    runmodel.StatusClaimedComplete,
			EndReason: "end_turn",
		}, nil
	})
	defer close(release)

	sub := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		CommandID:                 "replay-dereg-sub",
		Goal:                      "验证档位注销后的确认回执重放",
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "prof-fast",
		WorkspaceRef:              "ws-steer",
		VerifierRef:               "ver-main",
	})
	<-started
	pv, err := env.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID:     sub.TaskID,
		Addition:   "补充注销后重放校验",
		ProfileRef: "prof-pro",
	})
	if err != nil {
		t.Fatalf("preview before confirm: %v", err)
	}
	args := uiprotocol.TasksSteerConfirmArgs{
		CommandID:              "replay-dereg-confirm",
		TaskID:                 sub.TaskID,
		ExpectedRevision:       pv.Revision,
		ExpectedWorkspaceID:    pv.WorkspaceID,
		ExpectedWorkspaceRef:   pv.WorkspaceRef,
		ExpectedGoalID:         pv.GoalID,
		ExpectedRun:            pv.ActiveRun,
		ExpectedConfigRevision: pv.ConfigRevision,
		PreviewDigest:          pv.PreviewDigest,
		Addition:               "补充注销后重放校验",
		ProfileRef:             "prof-pro",
	}
	first, err := env.cli.TasksSteerConfirm(ctx, args)
	if err != nil {
		t.Fatalf("first confirm: %v", err)
	}
	if first.Steer == nil || first.Steer.Pending == nil {
		t.Fatalf("expected pending steer after confirm: %+v", first.Steer)
	}

	// 模拟档位注销：后续同参数重试必须先命中 command_id 回执，而不是被档位登记校验挡住。
	delete(env.svc.tasks.profiles, "prof-pro")
	replayed, err := env.cli.TasksSteerConfirm(ctx, args)
	if err != nil {
		t.Fatalf("same-args replay after profile deregistration must succeed, got %v", err)
	}
	if replayed.Revision != first.Revision || replayed.Steer == nil || replayed.Steer.Pending == nil ||
		replayed.Steer.Pending.SteerID != first.Steer.Pending.SteerID {
		t.Fatalf("replay must return the original receipt: first=%+v replayed=%+v", first.Steer, replayed.Steer)
	}

	// 变造参数必须按同 command_id 不同参数拒绝。
	tampered := args
	tampered.Addition = args.Addition + "（变造）"
	_, err = env.cli.TasksSteerConfirm(ctx, tampered)
	requireSteerUIErr(t, err, uiprotocol.CodeConflict)

	// 其他实例必须拒绝，不得跨实例取回回执。
	otherInst := args
	otherInst.ExpectedBackendInstanceID = "other-backend-instance"
	_, err = env.cli.TasksSteerConfirm(ctx, otherInst)
	requireSteerUIErr(t, err, uiprotocol.CodeBackendChanged)

	// 新命令仍必须拒绝未登记档位，注销不能让未知档位重新变成可确认。
	fresh := args
	fresh.CommandID = "replay-dereg-fresh"
	fresh.ExpectedRevision = replayed.Revision
	fresh.PreviewDigest = "pv-not-a-real-preview"
	_, err = env.cli.TasksSteerConfirm(ctx, fresh)
	requireSteerUIErr(t, err, uiprotocol.CodeInvalidArgument)
}
