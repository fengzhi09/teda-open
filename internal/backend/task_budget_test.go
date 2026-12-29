package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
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
	"teda/internal/verification"
)

const taskBudgetTestToken = "tbud-token-0123456789"

type taskBudgetFakeStack struct {
	mu              sync.Mutex
	onExec          func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error)
	reconcileRes    runmodel.ObservedState
	stopUnconfirmed atomic.Bool
	execCount       atomic.Int32
	stopCount       atomic.Int32
}

func (s *taskBudgetFakeStack) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	dir := filepath.Join(filepath.Dir(spec.Spec.Workspace.Root), "prep-tb", string(spec.Run))
	if err := os.MkdirAll(filepath.Join(dir, "ws"), 0o700); err != nil {
		return runmodel.Preparation{}, err
	}
	baseline := runmodel.ArtifactID("base-" + spec.Run)
	if spec.Checkpoint.ID != "" && spec.Checkpoint.Baseline != "" {
		baseline = spec.Checkpoint.Baseline
	}
	return runmodel.Preparation{
		TaskDir:   dir,
		Workspace: filepath.Join(dir, "ws"),
		Baseline:  baseline,
	}, nil
}

func (s *taskBudgetFakeStack) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	s.execCount.Add(1)
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)}
	if s.onExec != nil {
		return s.onExec(ctx, spec, obs)
	}
	return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}, nil
}

func (s *taskBudgetFakeStack) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	s.stopCount.Add(1)
	if s.stopUnconfirmed.Load() {
		return runmodel.StopReceipt{Identity: id, Stopped: false, At: time.Now()}, nil
	}
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}

func (s *taskBudgetFakeStack) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	s.mu.Lock()
	st := s.reconcileRes
	s.mu.Unlock()
	if st == "" {
		st = runmodel.ObservedTerminated
	}
	return runmodel.Observation{Identity: id, State: st}, nil
}

func (s *taskBudgetFakeStack) Freeze(_ context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return runmodel.Candidate{
		ID:             runmodel.ArtifactID("cand-" + strings.Repeat("ab", 16)),
		Task:           spec.Task,
		Run:            spec.Run,
		Baseline:       spec.Baseline,
		BaselineDigest: "base-d",
		TreeDigest:     "tree-d",
		PatchDigest:    "patch-d",
	}, nil
}

func (s *taskBudgetFakeStack) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	return runmodel.VerificationResult{
		Candidate:      cand.ID,
		Run:            spec.Run,
		VerifierDigest: spec.Spec.Verification.Digest,
		Verdict:        runmodel.VerdictVerified,
		Report:         "report/" + string(cand.ID),
	}, nil
}

func (s *taskBudgetFakeStack) ReadArtifact(_ context.Context, _, _ string, offset uint64) (verification.ArtifactPage, error) {
	return verification.ArtifactPage{Data: []byte(`{"ok":true}`), Next: offset + 11, EOF: true}, nil
}

type taskBudgetCheckpointStack struct {
	*taskBudgetFakeStack
}

func (s *taskBudgetCheckpointStack) Checkpoint(_ context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	return runmodel.Checkpoint{
		ID:         runmodel.ArtifactID("ckpt-" + strings.Repeat("cd", 16)),
		Task:       spec.Task,
		Run:        spec.Run,
		Baseline:   spec.Baseline,
		TreeDigest: "ckpt-tree",
	}, nil
}

type taskBudgetTestEnv struct {
	t               *testing.T
	root            string
	rtDir           string
	stateDir        string
	budgetPath      string
	prefsPath       string
	wsA             string
	wsB             string
	wsExternal      string
	checksDir       string
	checkpointPause bool
	checkInterval   time.Duration

	clockMu sync.Mutex
	clock   time.Time

	stack  *taskBudgetFakeStack
	rt     *taskruntime.Runtime
	svc    *Service
	server *http.Server
	addr   string
	origin string
	cli    *uiclient.Client
	httpCl *http.Client
}

func newTaskBudgetTestEnv(
	t *testing.T,
	checkpointPause bool,
	checkInterval time.Duration,
	onExec func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error),
) *taskBudgetTestEnv {
	t.Helper()
	root := t.TempDir()
	env := &taskBudgetTestEnv{
		t:               t,
		root:            root,
		rtDir:           filepath.Join(root, "rt-state"),
		stateDir:        filepath.Join(root, "board-state"),
		budgetPath:      filepath.Join(root, "cfg", "budget.json"),
		prefsPath:       filepath.Join(root, "cfg", "task_budget_prefs.json"),
		wsA:             filepath.Join(root, "proj-a"),
		wsB:             filepath.Join(root, "proj-b"),
		wsExternal:      filepath.Join(root, "proj-external"),
		checksDir:       filepath.Join(root, "checks"),
		checkpointPause: checkpointPause,
		checkInterval:   checkInterval,
		clock:           time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
		stack:           &taskBudgetFakeStack{onExec: onExec},
	}
	for _, d := range []string{env.rtDir, env.stateDir, env.wsA, env.wsB, env.wsExternal, env.checksDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env.start()
	t.Cleanup(env.stop)
	return env
}

func (e *taskBudgetTestEnv) now() time.Time {
	e.clockMu.Lock()
	defer e.clockMu.Unlock()
	return e.clock
}

func (e *taskBudgetTestEnv) advance(d time.Duration) time.Time {
	e.clockMu.Lock()
	defer e.clockMu.Unlock()
	e.clock = e.clock.Add(d)
	return e.clock
}

func (e *taskBudgetTestEnv) start() {
	e.t.Helper()
	resolver, err := NewTaskUsagePricingResolverFromPath(e.budgetPath, e.now)
	if err != nil {
		e.t.Fatalf("NewTaskUsagePricingResolverFromPath: %v", err)
	}
	var ver runmodel.Verifier = e.stack
	if e.checkpointPause {
		ver = &taskBudgetCheckpointStack{taskBudgetFakeStack: e.stack}
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:            e.rtDir,
		Executor:       e.stack,
		Preparer:       e.stack,
		Verifier:       ver,
		Now:            e.now,
		ResolvePricing: resolver,
	})
	if err != nil {
		e.t.Fatalf("taskruntime.New: %v", err)
	}
	e.rt = rt

	verA := runmodel.VerifierProfile{Ref: "ver-a", Argv: []string{"true"}, ReadRoot: e.checksDir, AllowedPaths: []string{"main.go"}, Digest: "ver-digest-a"}
	verB := runmodel.VerifierProfile{Ref: "ver-b", Argv: []string{"true"}, ReadRoot: e.checksDir, AllowedPaths: []string{"main.go"}, Digest: "ver-digest-b"}
	profMain := TaskProfile{
		Ref: "prof-main", Label: "主力档位", Agent: "synthetic-agent", Model: "gpt-synth-main", ModelRef: "provider/gpt-synth-main",
		NetworkMode: "none", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "prof-main", Digest: "prof-digest-main", Image: "fake@sha256:1", Argv: []string{"true"}, Model: "gpt-synth-main"},
	}
	profDown := TaskProfile{
		Ref: "prof-down", Label: "离线档位", Agent: "synthetic-agent", Model: "gpt-down", Available: false, UnavailableReason: "测试不可用",
		Runtime: runmodel.RuntimeProfile{Ref: "prof-down", Digest: "prof-digest-down", Image: "fake@sha256:2", Argv: []string{"true"}, Model: "gpt-down"},
	}

	svc, err := New(Config{
		Workspace:               e.wsA,
		WorkspaceID:             "ws-tb-fixed",
		WorkspaceLabel:          "预算测试空间",
		Token:                   taskBudgetTestToken,
		StateDir:                e.stateDir,
		BudgetSettingsPath:      e.budgetPath,
		TaskBudgetPrefsPath:     e.prefsPath,
		TaskBudgetCheckInterval: e.checkInterval,
		Tasks: &TasksConfig{
			Runtime:         rt,
			Artifacts:       e.stack,
			CheckpointPause: e.checkpointPause,
			EventBudget:     500,
			Profiles:        []TaskProfile{profMain, profDown},
			Workspaces: []TaskWorkspace{
				{Ref: "ws-a", Label: "工程A", Root: e.wsA, VerifierRefs: []string{"ver-a"}},
				{Ref: "ws-b", Label: "工程B", Root: e.wsB, VerifierRefs: []string{"ver-b"}},
			},
			Verifiers: []TaskVerifier{
				{Ref: "ver-a", Label: "验收A", Profile: verA, WorkspaceRefs: []string{"ws-a"}},
				{Ref: "ver-b", Label: "验收B", Profile: verB, WorkspaceRefs: []string{"ws-b"}},
			},
		},
	})
	if err != nil {
		_ = rt.Close(context.Background())
		e.t.Fatalf("backend.New: %v", err)
	}
	e.svc = svc

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		svc.Close()
		_ = rt.Close(context.Background())
		e.t.Fatalf("listen: %v", err)
	}
	e.addr = ln.Addr().String()
	e.origin = "http://" + e.addr
	e.server = &http.Server{
		Handler:           svc.Handler(HandlerOptions{Address: e.addr}),
		ReadHeaderTimeout: ReadTimeout,
		ReadTimeout:       ReadTimeout,
	}
	go func() { _ = e.server.Serve(ln) }()

	cli, err := uiclient.New(uiclient.Config{
		URL:        e.origin,
		Token:      taskBudgetTestToken,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		e.t.Fatalf("uiclient.New: %v", err)
	}
	e.cli = cli
	e.httpCl = &http.Client{Timeout: 10 * time.Second}
}

func (e *taskBudgetTestEnv) stop() {
	if e.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = e.server.Shutdown(ctx)
		cancel()
		e.server = nil
	}
	if e.svc != nil {
		e.svc.Close()
		e.svc = nil
	}
	if e.rt != nil {
		_ = e.rt.Close(context.Background())
		e.rt = nil
	}
}

func (e *taskBudgetTestEnv) restart() {
	e.t.Helper()
	e.stop()
	e.start()
}

func (e *taskBudgetTestEnv) setPricing(model, currency string, inRate, outRate int64, enabled bool, limit int64) {
	e.t.Helper()
	cur := callOK[uiprotocol.BudgetOut](e.t, e.cli, uiprotocol.FuncBudgetGet, uiprotocol.BudgetGetArgs{})
	callOK[uiprotocol.BudgetOut](e.t, e.cli, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: e.svc.InstanceID(),
		Settings: uiprotocol.BudgetSettings{
			Enabled:      enabled,
			AutoSmall:    enabled,
			Model:        model,
			Currency:     currency,
			InputRate:    inRate,
			OutputRate:   outRate,
			Limit:        limit,
			OutputTokens: 1024,
			Revision:     cur.Settings.Revision,
		},
	})
}

func (e *taskBudgetTestEnv) pairWeb() (*http.Cookie, WebSessionOut) {
	e.t.Helper()
	reqIssue, _ := http.NewRequest(http.MethodPost, e.origin+"/web/open", strings.NewReader("{}"))
	reqIssue.Header.Set("Content-Type", "application/json")
	reqIssue.Header.Set("Authorization", "Bearer "+taskBudgetTestToken)
	respIssue, err := e.httpCl.Do(reqIssue)
	if err != nil {
		e.t.Fatalf("/web/open: %v", err)
	}
	rawIssue, _ := io.ReadAll(respIssue.Body)
	respIssue.Body.Close()
	if respIssue.StatusCode != http.StatusOK {
		e.t.Fatalf("/web/open status=%d body=%s", respIssue.StatusCode, rawIssue)
	}
	reqPair, _ := http.NewRequest(http.MethodPost, e.origin+"/web/session", strings.NewReader("{}"))
	reqPair.Header.Set("Content-Type", "application/json")
	reqPair.Header.Set("Origin", e.origin)
	reqPair.Header.Set("Sec-Fetch-Site", "same-origin")
	respPair, err := e.httpCl.Do(reqPair)
	if err != nil {
		e.t.Fatalf("/web/session: %v", err)
	}
	rawPair, _ := io.ReadAll(respPair.Body)
	respPair.Body.Close()
	if respPair.StatusCode != http.StatusOK {
		e.t.Fatalf("/web/session status=%d body=%s", respPair.StatusCode, rawPair)
	}
	var sess WebSessionOut
	if err := json.Unmarshal(rawPair, &sess); err != nil {
		e.t.Fatalf("decode /web/session: %v", err)
	}
	var cookie *http.Cookie
	for _, c := range respPair.Cookies() {
		if strings.HasPrefix(c.Name, webCookiePrefix) {
			cookie = c
			break
		}
	}
	if cookie == nil {
		e.t.Fatalf("/web/session 未返回会话 Cookie")
	}
	return cookie, sess
}

func (e *taskBudgetTestEnv) webCall(cookie *http.Cookie, csrf, funcName string, funcArgs map[string]any, headers map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	args := map[string]any{
		"api_version": uiprotocol.APIVersion,
		"request_id":  "web-req-" + randomHex(4),
	}
	for k, v := range funcArgs {
		args[k] = v
	}
	body, _ := json.Marshal(map[string]any{
		"func_name": funcName,
		"func_args": args,
	})
	req, _ := http.NewRequest(http.MethodPost, e.origin+"/web/api", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", e.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if csrf != "" {
		req.Header.Set(WebCSRFHeader, csrf)
	}
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := e.httpCl.Do(req)
	if err != nil {
		e.t.Fatalf("POST /web/api %s: %v", funcName, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, raw
}

func (e *taskBudgetTestEnv) waitTask(taskID string, cond func(uiprotocol.TaskDetailOut) bool) uiprotocol.TaskDetailOut {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		detail := callOK[uiprotocol.TaskDetailOut](e.t, e.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID})
		if cond(detail) {
			return detail
		}
		time.Sleep(15 * time.Millisecond)
	}
	detail := callOK[uiprotocol.TaskDetailOut](e.t, e.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID})
	e.t.Fatalf("等待任务 %s 条件超时，当前状态：stage=%s rev=%d failure=%+v budget=%+v pending=%+v", taskID, detail.Stage, detail.Revision, detail.Failure, detail.Budget, detail.Pending)
	return detail
}

func assertUIErrorCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %s，但调用成功", wantCode)
	}
	var ue *uiclient.Error
	if !errors.As(err, &ue) {
		t.Fatalf("期望 *uiclient.Error(%s)，实际 %T: %v", wantCode, err, err)
	}
	if ue.Code != wantCode {
		t.Fatalf("错误码不符：got=%s want=%s msg=%q", ue.Code, wantCode, ue.Message)
	}
}

func TestTaskBudgetDefaultOptInNoInterceptAndSingleTurnSeparation(t *testing.T) {
	var env *taskBudgetTestEnv
	env = newTaskBudgetTestEnv(t, false, 20*time.Millisecond, func(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
		ev := runmodel.UsageEvidence{
			Run: spec.Run, Phase: taskruntime.UsagePhaseExecute, ReceiptID: "rcpt-default-1",
			Provider: "synth", RequestedModel: "gpt-synth-main", ActualModel: "gpt-synth-actual",
			Input: runmodel.ReceiptTokens(1_000_000, "sdk.receipt"), Output: runmodel.ReceiptTokens(500_000, "sdk.receipt"),
			At: env.now().Add(time.Second),
		}
		if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev}); err != nil {
			return runmodel.ExecutionOutcome{}, err
		}
		return runmodel.ExecutionOutcome{
			Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
			Status:   runmodel.StatusClaimedComplete, EndReason: "end_turn",
		}, nil
	})
	ctx := context.Background()

	// 1. 默认受管任务预算偏好关闭，且读取时不落盘创建文件。
	prefsOut, err := env.cli.TaskBudgetPrefsGet(ctx, uiprotocol.TaskBudgetPrefsGetArgs{})
	if err != nil {
		t.Fatalf("TaskBudgetPrefsGet: %v", err)
	}
	if prefsOut.Prefs.Enabled || prefsOut.Prefs.Revision != 0 || !prefsOut.ReferenceOnly || prefsOut.AutoCharge || !prefsOut.SeparateFromSingleTurn {
		t.Fatalf("默认任务预算偏好异常：%+v", prefsOut)
	}
	if _, statErr := os.Stat(env.prefsPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("只读查询默认任务预算偏好不应创建文件：%v", statErr)
	}

	// 2. 开启单轮对话预算（Limit=1 micro），绝不得静默启用受管任务预算拦截！
	env.setPricing("ref-pricing-cn", "CNY", 1_000_000, 2_000_000, true, 1)

	pre, err := env.cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{
		ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a",
	})
	if err != nil {
		t.Fatalf("pre-start TaskBudgetGet: %v", err)
	}
	if pre.Mode != uiprotocol.TaskBudgetQueryModePreStart || pre.PolicySource != uiprotocol.TaskBudgetPolicySourceNone || pre.EffectivePolicy != nil {
		t.Fatalf("开启单轮预算不应隐式给受管任务附加策略：%+v", pre)
	}
	if pre.Pricing == nil || !pre.Pricing.Known || pre.Pricing.Currency != "CNY" || pre.Model.RequestedModel != "gpt-synth-main" || pre.Model.PricingModel != "ref-pricing-cn" {
		t.Fatalf("发起前预览缺少模型或计价参照：model=%+v pricing=%+v", pre.Model, pre.Pricing)
	}
	if len(pre.Gaps) == 0 {
		t.Fatalf("模型名称与计价参照不同且不支持暂停时应显式展示缺项：%v", pre.Gaps)
	}

	// 3. 提交任务：消费 2.0 CNY 仍零拦截、零步骤增加、零后台检查轮询。
	submitted := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID: "cmd-optin-off-1", Goal: "验证默认无策略不拦截", GoalMode: uiprotocol.TaskGoalHost,
		ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a", DeadlineSeconds: 60,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
	})
	done := env.waitTask(submitted.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageSucceeded) })
	if done.Budget != nil {
		t.Fatalf("默认未配置任务预算策略时 ui.tasks.get 应省略 Budget：%+v", done.Budget)
	}
	if env.svc.budgetMonitorCheckCount() != 0 {
		t.Fatalf("无预算策略任务不应启动后台预算检查，实际 checks=%d", env.svc.budgetMonitorCheckCount())
	}

	// 4. 对该已完成任务调用 ui.task_budget.get 仍可查询按币种参考金额、可信用量、模型与事件。
	tb, err := env.cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: submitted.TaskID})
	if err != nil {
		t.Fatalf("TaskBudgetGet(done): %v", err)
	}
	if tb.Mode != uiprotocol.TaskBudgetQueryModeTask || tb.PolicySource != uiprotocol.TaskBudgetPolicySourceNone ||
		tb.Usage == nil || len(tb.Usage.ByCurrency) != 1 || tb.Usage.ByCurrency[0].Currency != "CNY" ||
		tb.Usage.ByCurrency[0].KnownMicros == nil || *tb.Usage.ByCurrency[0].KnownMicros != 2_000_000 {
		t.Fatalf("已完成任务参考费用投影异常：%+v", tb)
	}
	if tb.Model.ActualModel != "gpt-synth-actual" || tb.Model.RequestedModel != "gpt-synth-main" || tb.Model.PricingModel != "ref-pricing-cn" {
		t.Fatalf("运行模型三元组投影异常：%+v", tb.Model)
	}
}

func TestTaskBudgetBackgroundMonitorNoUIPollAndStopTrackingOnFinish(t *testing.T) {
	execStarted := make(chan struct{}, 1)
	releaseExec := make(chan struct{})
	env := newTaskBudgetTestEnv(t, false, 15*time.Millisecond, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
		select {
		case execStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseExec:
			return runmodel.ExecutionOutcome{
				Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
				Status:   runmodel.StatusClaimedComplete, EndReason: "end_turn",
			}, nil
		case <-ctx.Done():
			return runmodel.ExecutionOutcome{
				Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
				Status:   runmodel.StatusStopped, EndReason: "canceled",
			}, nil
		}
	})
	ctx := context.Background()

	submitted := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID: "cmd-bg-monitor-1", Goal: "验证后台不靠 UI 轮询自动检测并在结束停追", GoalMode: uiprotocol.TaskGoalHost,
		ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a", DeadlineSeconds: 300,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		BudgetPolicy: &uiprotocol.TaskBudgetPolicy{
			Enabled:       true,
			Scope:         uiprotocol.TaskBudgetScopeTask,
			IdleTimeoutMs: 60_000,
			CallTimeoutMs: 300_000,
		},
	})
	select {
	case <-execStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("等待合成执行器启动超时")
	}

	// 不调用任何 UI HTTP 轮询接口，推进合成时钟 90 秒（超过 IdleTimeoutMs=60s），
	// 直接观察 taskruntime 持久化状态：后台 taskBudgetMonitor 必须主动调用 CheckBudget 并落盘 PendingAlert！
	env.advance(90 * time.Second)
	var alertSeen bool
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		bv, err := env.rt.Budget(ctx, submitted.TaskID)
		if err == nil && bv.PendingAlert != nil {
			for _, tr := range bv.PendingAlert.Triggers {
				if tr.Kind == "idle_timeout" {
					alertSeen = true
					break
				}
			}
			if alertSeen {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !alertSeen {
		t.Fatalf("未调用任何 UI 轮询时，后台应主动检出 idle_timeout 告警；monitorChecks=%d tracked=%v",
			env.svc.budgetMonitorCheckCount(), env.svc.trackedBudgetTasks())
	}

	// 在待处理告警存在期间，next_step 覆盖允许暂存且不打断当前运行；task/run 覆盖必须拒绝。
	cur := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: submitted.TaskID})
	_, err := env.cli.TaskBudgetPolicy(ctx, uiprotocol.TaskBudgetPolicyArgs{
		CommandID: "cmd-pol-task-blocked", TaskID: submitted.TaskID, ExpectedRevision: cur.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Bind:                      uiprotocol.TaskBudgetScopeTask,
		Policy:                    uiprotocol.TaskBudgetPolicy{Enabled: true, IdleTimeoutMs: 120_000},
	})
	assertUIErrorCode(t, err, uiprotocol.CodeInvalidState)

	staged, err := env.cli.TaskBudgetPolicy(ctx, uiprotocol.TaskBudgetPolicyArgs{
		CommandID: "cmd-pol-next-step", TaskID: submitted.TaskID, ExpectedRevision: cur.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Bind:                      uiprotocol.TaskBudgetScopeNextStep,
		Policy:                    uiprotocol.TaskBudgetPolicy{Enabled: true, IdleTimeoutMs: 120_000},
	})
	if err != nil {
		t.Fatalf("next_step stage failed: %v", err)
	}
	if staged.Budget == nil || staged.Budget.NextPolicy == nil || staged.Budget.NextPolicy.IdleTimeoutMs != 120_000 {
		t.Fatalf("next_step 策略未暂存：%+v", staged.Budget)
	}

	// 通过 stop 解决待处理告警；任务结束进入终态后，后台追踪器必须立即停止对该任务的追踪与 CheckBudget！
	pa := staged.Budget.PendingAlert
	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-stop-from-alert", TaskID: submitted.TaskID, ExpectedRevision: staged.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionStop,
	})
	if err != nil {
		t.Fatalf("stop via budget resolve: %v", err)
	}
	env.waitTask(submitted.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageCanceled) })

	// 等待追踪集合清空后确认不再产生任何新增 CheckBudget 调用。
	waitUntracked := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitUntracked) && len(env.svc.trackedBudgetTasks()) > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if tracked := env.svc.trackedBudgetTasks(); len(tracked) != 0 {
		t.Fatalf("任务结束后必须停止追踪，仍有 tracked=%v", tracked)
	}
	checksAtFinish := env.svc.budgetMonitorTaskCheckCount(submitted.TaskID)
	time.Sleep(100 * time.Millisecond)
	if after := env.svc.budgetMonitorTaskCheckCount(submitted.TaskID); after != checksAtFinish {
		t.Fatalf("任务结束后不应继续执行 CheckBudget：atFinish=%d after=%d", checksAtFinish, after)
	}
	close(releaseExec)
}

func TestTaskBudgetStopReconcilePriorityPermissionIsolationAndPauseCap(t *testing.T) {
	ctx := context.Background()

	// 1. 不支持检查点暂停的后台：显式调用 pause 必须返回 CapabilityUnavailable。
	{
		block := make(chan struct{})
		started := make(chan struct{}, 1)
		envNoPause := newTaskBudgetTestEnv(t, false, 200*time.Millisecond, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-block:
			case <-ctx.Done():
			}
			return runmodel.ExecutionOutcome{
				Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
				Status:   runmodel.StatusStopped, EndReason: "stopped",
			}, nil
		})
		sub := callOK[uiprotocol.TaskDetailOut](t, envNoPause.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
			CommandID: "cmd-nopause", Goal: "验证无检查点拒绝暂停", GoalMode: uiprotocol.TaskGoalHost,
			ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a", DeadlineSeconds: 120,
			ExpectedBackendInstanceID: envNoPause.svc.InstanceID(),
			BudgetPolicy:              &uiprotocol.TaskBudgetPolicy{Enabled: true, IdleTimeoutMs: 10_000},
		})
		<-started
		envNoPause.advance(30 * time.Second)
		checked, err := envNoPause.cli.TaskBudgetCheck(ctx, uiprotocol.TaskBudgetCheckArgs{TaskID: sub.TaskID})
		if err != nil || checked.Budget == nil || checked.Budget.PendingAlert == nil {
			t.Fatalf("TaskBudgetCheck 应触发待处理告警：out=%+v err=%v", checked, err)
		}
		pa := checked.Budget.PendingAlert
		_, err = envNoPause.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
			CommandID: "cmd-try-pause", TaskID: sub.TaskID, ExpectedRevision: checked.Revision,
			ExpectedBackendInstanceID: envNoPause.svc.InstanceID(),
			AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
			Action: uiprotocol.TaskBudgetActionPause,
		})
		assertUIErrorCode(t, err, uiprotocol.CodeCapabilityUnavailable)
		close(block)
	}

	// 2. 支持检查点暂停的后台：验证业务 Permission 与预算告警严格隔离、run 绑定校验、Pause/Resume、以及重启后 Reconciling 停止对账优先！
	var permDone atomic.Bool
	var env *taskBudgetTestEnv
	env = newTaskBudgetTestEnv(t, true, 50*time.Millisecond, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
		if !permDone.Load() {
			dec, err := obs.Permission(ctx, runmodel.PermissionRequest{
				Run: spec.Run, GrantEpoch: spec.GrantEpoch, Command: "perm-cmd-1",
				Argv: []string{"echo", "ok"}, Purpose: "业务权限验证",
			})
			if err != nil {
				return runmodel.ExecutionOutcome{
					Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
					Status:   runmodel.StatusStopped, EndReason: "stopped",
				}, nil
			}
			if !dec.Allow {
				return runmodel.ExecutionOutcome{
					Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
					Status:   runmodel.StatusFailed, EndReason: "denied",
				}, nil
			}
			permDone.Store(true)
		}
		// 保持运行等待时间阈值或停止信号。
		<-ctx.Done()
		return runmodel.ExecutionOutcome{
			Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
			Status:   runmodel.StatusStopped, EndReason: "paused_or_stopped",
		}, nil
	})

	sub := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID: "cmd-perm-iso", Goal: "验证权限隔离与暂停对账优先", GoalMode: uiprotocol.TaskGoalHost,
		ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a", DeadlineSeconds: 300,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		BudgetPolicy:              &uiprotocol.TaskBudgetPolicy{Enabled: true, CallTimeoutMs: 60_000},
	})
	waitingPerm := env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return len(d.Pending) == 1 })
	perm := waitingPerm.Pending[0]

	// 推进超过 CallTimeoutMs，使业务 Permission 与预算告警同时存在！
	env.advance(90 * time.Second)
	checked, err := env.cli.TaskBudgetCheck(ctx, uiprotocol.TaskBudgetCheckArgs{TaskID: sub.TaskID})
	if err != nil || checked.Budget == nil || checked.Budget.PendingAlert == nil {
		t.Fatalf("应存在待处理 call_timeout 告警：out=%+v err=%v", checked, err)
	}
	pa := checked.Budget.PendingAlert
	if !slices.Contains(pa.AllowedActions, uiprotocol.TaskBudgetActionPause) {
		t.Fatalf("支持检查点暂停时 AllowedActions 应包含 pause：%v", pa.AllowedActions)
	}

	// (a) 严禁借用 ui.tasks.respond 解决预算告警！
	err = env.cli.Call(ctx, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		CommandID: "cmd-hijack-respond", TaskID: sub.TaskID, Run: pa.Run, GrantEpoch: pa.GrantEpoch,
		PermissionRef: pa.ID, OptionID: uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision: checked.Revision, ExpectedBackendInstanceID: env.svc.InstanceID(),
	}, new(uiprotocol.TaskDetailOut))
	assertUIErrorCode(t, err, uiprotocol.CodeInvalidState)

	// (b) 严禁借用 ui.task_budget.resolve 代答业务 Permission！
	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-hijack-budget", TaskID: sub.TaskID, ExpectedRevision: checked.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   perm.PermissionRef, Run: perm.Run, GrantEpoch: perm.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	assertUIErrorCode(t, err, uiprotocol.CodeInvalidArgument)

	// 确认 ui.tasks.get 的 Pending 仅含业务权限，不含预算告警；Budget.PendingAlert 仍未决。
	stillBoth := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID})
	if len(stillBoth.Pending) != 1 || stillBoth.Pending[0].PermissionRef != perm.PermissionRef || stillBoth.Budget.PendingAlert == nil {
		t.Fatalf("非法互借调用不得改变业务权限或预算告警状态：%+v", stillBoth)
	}

	// 先通过 ui.task_budget.resolve(pause) 暂停并冻结检查点；验证追踪器停止追踪。
	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-pause-ok", TaskID: sub.TaskID, ExpectedRevision: stillBoth.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionPause,
	})
	if err != nil {
		t.Fatalf("resolve pause failed: %v", err)
	}
	paused := env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StagePaused) })
	if paused.Checkpoint == nil || len(env.svc.trackedBudgetTasks()) != 0 {
		t.Fatalf("暂停后应产出检查点并停止后台追踪：ckpt=%+v tracked=%v", paused.Checkpoint, env.svc.trackedBudgetTasks())
	}

	// Resume 恢复后，模拟 run 绑定策略（错 target_run 被拒，正确 target_run 成功），随后模拟崩溃重启进入 StageReconciling。
	permDone.Store(true)
	resumed := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksResume, uiprotocol.TasksResumeArgs{
		CommandID: "cmd-resume-1", TaskID: sub.TaskID, ExpectedRevision: paused.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
	})
	running2 := env.waitTask(resumed.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageRunning) && len(d.Runs) > 0
	})
	activeRunID := running2.Runs[0].Run

	_, err = env.cli.TaskBudgetPolicy(ctx, uiprotocol.TaskBudgetPolicyArgs{
		CommandID: "cmd-run-wrong", TaskID: sub.TaskID, ExpectedRevision: running2.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Bind:                      uiprotocol.TaskBudgetScopeRun, TargetRun: "r-0000000000000000",
		Policy: uiprotocol.TaskBudgetPolicy{Enabled: true, CallTimeoutMs: 120_000},
	})
	assertUIErrorCode(t, err, uiprotocol.CodeRevisionMismatch)

	runBound, err := env.cli.TaskBudgetPolicy(ctx, uiprotocol.TaskBudgetPolicyArgs{
		CommandID: "cmd-run-ok", TaskID: sub.TaskID, ExpectedRevision: running2.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Bind:                      uiprotocol.TaskBudgetScopeRun, TargetRun: activeRunID,
		Policy: uiprotocol.TaskBudgetPolicy{Enabled: true, CallTimeoutMs: 120_000},
	})
	if err != nil || runBound.Budget == nil || runBound.Budget.PolicyScope != uiprotocol.TaskBudgetScopeRun || runBound.Budget.BoundRun != activeRunID {
		t.Fatalf("run 绑定策略失败：out=%+v err=%v", runBound.Budget, err)
	}

	// 模拟停止未确认（Stop 返回 Stopped=false，Reconcile 返回 ObservedRunning）并重启：
	// 任务必须进入 reconciling，且“停止与对账优先”——拒绝预算 policy 与 resolve，仅允许优先对账！
	env.stack.stopUnconfirmed.Store(true)
	env.stack.mu.Lock()
	env.stack.reconcileRes = runmodel.ObservedRunning
	env.stack.mu.Unlock()

	env.advance(180 * time.Second)
	checked2, err := env.cli.TaskBudgetCheck(ctx, uiprotocol.TaskBudgetCheckArgs{TaskID: sub.TaskID})
	if err != nil || checked2.Budget == nil || checked2.Budget.PendingAlert == nil {
		t.Fatalf("第二轮运行超时应产生待处理告警：out=%+v err=%v", checked2, err)
	}
	pa2 := checked2.Budget.PendingAlert
	env.restart()

	tbRecon, err := env.cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: sub.TaskID})
	if err != nil {
		t.Fatalf("重启后 TaskBudgetGet 失败：%v", err)
	}
	if tbRecon.Stage != string(taskruntime.StageReconciling) ||
		tbRecon.PriorityAction != uiprotocol.TaskBudgetPriorityReconcile ||
		len(tbRecon.AllowedActions) != 0 || len(tbRecon.AllowedScopes) != 0 {
		t.Fatalf("未确认停止重启后必须进入 reconciling 且停止对账优先：%+v", tbRecon)
	}
	if tbRecon.Budget == nil || len(tbRecon.Budget.AlertHistory) < 2 {
		t.Fatalf("重启后必须重显中断与历史告警记录：%+v", tbRecon.Budget)
	}
	if tbRecon.Budget.AlertHistory[len(tbRecon.Budget.AlertHistory)-1].Status != uiprotocol.TaskBudgetAlertInterrupted {
		t.Fatalf("重启中断的未决告警应记为 interrupted：%+v", tbRecon.Budget.AlertHistory)
	}

	// reconciling 阶段下 policy 与 resolve 均必须被拒（停止与对账优先）。
	_, err = env.cli.TaskBudgetPolicy(ctx, uiprotocol.TaskBudgetPolicyArgs{
		CommandID: "cmd-pol-in-recon", TaskID: sub.TaskID, ExpectedRevision: tbRecon.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Bind:                      uiprotocol.TaskBudgetScopeTask,
		Policy:                    uiprotocol.TaskBudgetPolicy{Enabled: false},
	})
	assertUIErrorCode(t, err, uiprotocol.CodeInvalidState)

	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-res-in-recon", TaskID: sub.TaskID, ExpectedRevision: tbRecon.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa2.ID, Run: pa2.Run, GrantEpoch: pa2.GrantEpoch, PolicyRevision: pa2.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	assertUIErrorCode(t, err, uiprotocol.CodeInvalidState)

	// 确认对端退出后调用 ui.tasks.reconcile 结束对账。
	env.stack.stopUnconfirmed.Store(false)
	env.stack.mu.Lock()
	env.stack.reconcileRes = runmodel.ObservedTerminated
	env.stack.mu.Unlock()
	reconciled := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksReconcile, uiprotocol.TasksReconcileArgs{TaskID: sub.TaskID})
	if reconciled.Stage != string(taskruntime.StageFailed) && reconciled.Stage != string(taskruntime.StageCanceled) {
		t.Fatalf("对账确认终止后应落入终态，实际 %s", reconciled.Stage)
	}
}

func TestTaskBudgetCrossClientWebAuthBoundariesReplayAndRestart(t *testing.T) {
	ctx := context.Background()
	var env *taskBudgetTestEnv
	env = newTaskBudgetTestEnv(t, false, 100*time.Millisecond, func(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
		// 故意在事件与未知原因中注入宿主路径，验证响应脱敏规则！
		_ = obs.Emit(runmodel.ProgressEvent{
			Run: spec.Run, Kind: runmodel.EventAssistantText,
			Text: "reading " + env.wsA + "/secret.env and /home/alice/private.key",
			At:   env.now().Add(time.Second),
		})
		ev := runmodel.UsageEvidence{
			Run: spec.Run, Phase: taskruntime.UsagePhaseExecute, ReceiptID: "rcpt-race-" + string(spec.Run),
			Provider: "synth", RequestedModel: "gpt-synth-main", ActualModel: "gpt-synth-actual",
			Input:  runmodel.ReceiptTokens(400_000, "sdk.receipt"),
			Output: runmodel.ReceiptTokens(200_000, "sdk.receipt"),
			At:     env.now().Add(2 * time.Second),
		}
		if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev}); err != nil {
			return runmodel.ExecutionOutcome{}, err
		}
		return runmodel.ExecutionOutcome{
			Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
			Status:   runmodel.StatusClaimedComplete, EndReason: "end_turn",
		}, nil
	})
	env.setPricing("gpt-synth-actual", "CNY", 1_000_000, 2_000_000, false, 0)

	// 1. 配对 Web 会话并验证 Web 权限边界（未配对、缺 CSRF、跨 Origin、非法程序字段、登出后拒绝）。
	cookie, sess := env.pairWeb()

	// 未携带 Cookie -> 401 Unauthenticated
	respNoCookie, rawNoCookie := env.webCall(nil, sess.CSRF, uiprotocol.FuncTaskBudgetPrefsGet, nil, nil)
	if respNoCookie.StatusCode != http.StatusUnauthorized || rawProblemCode(t, rawNoCookie) != uiprotocol.CodeUnauthenticated {
		t.Fatalf("未配对 Web 请求应返回 401 Unauthenticated：status=%d body=%s", respNoCookie.StatusCode, rawNoCookie)
	}
	// 缺少 CSRF -> 403 AccessDenied
	respNoCSRF, rawNoCSRF := env.webCall(cookie, "", uiprotocol.FuncTaskBudgetPrefsGet, nil, nil)
	if respNoCSRF.StatusCode != http.StatusForbidden || rawProblemCode(t, rawNoCSRF) != uiprotocol.CodeAccessDenied {
		t.Fatalf("缺 CSRF 应返回 403 AccessDenied：status=%d body=%s", respNoCSRF.StatusCode, rawNoCSRF)
	}
	// 错误 Origin -> 403 AccessDenied
	respBadOrigin, rawBadOrigin := env.webCall(cookie, sess.CSRF, uiprotocol.FuncTaskBudgetPrefsGet, nil, map[string]string{"Origin": "http://evil.example"})
	if respBadOrigin.StatusCode != http.StatusForbidden || rawProblemCode(t, rawBadOrigin) != uiprotocol.CodeAccessDenied {
		t.Fatalf("跨源请求应返回 403 AccessDenied：status=%d body=%s", respBadOrigin.StatusCode, rawBadOrigin)
	}
	// 网页通道注入任意程序 argv -> 400 InvalidArgument
	respArbitraryProg, rawArbitraryProg := env.webCall(cookie, sess.CSRF, uiprotocol.FuncTaskBudgetGet, map[string]any{
		"profile_ref": "prof-main",
		"argv":        []string{"/bin/sh", "-c", "whoami"},
	}, nil)
	if respArbitraryProg.StatusCode != http.StatusBadRequest || rawProblemCode(t, rawArbitraryProg) != uiprotocol.CodeInvalidArgument {
		t.Fatalf("网页通道传入任意 argv 应返回 400 InvalidArgument：status=%d body=%s", respArbitraryProg.StatusCode, rawArbitraryProg)
	}

	// 通过配对 Web 正常设置全局受管任务预算偏好（CNY 阈值 500_000 micros）。
	respPrefs, rawPrefs := env.webCall(cookie, sess.CSRF, uiprotocol.FuncTaskBudgetPrefsSet, map[string]any{
		"expected_backend_instance_id": env.svc.InstanceID(),
		"prefs": map[string]any{
			"enabled":                   true,
			"cost_enabled":              true,
			"small_amount_exempt":       true,
			"currency":                  "CNY",
			"small_amount_limit_micros": 500_000,
			"revision":                  0,
		},
	}, nil)
	if respPrefs.StatusCode != http.StatusOK {
		t.Fatalf("配对 Web 设置全局任务预算偏好失败：status=%d body=%s", respPrefs.StatusCode, rawPrefs)
	}

	// 2. 在未登记外部目录直接往 runtime 塞一个任务 -> 跨 workspace 查询与修改必须全被拒！
	extTask, err := env.rt.Submit(ctx, "cmd-ext-unreg", runmodel.TaskSpec{
		Goal: "外部未登记工程任务", GoalMode: runmodel.GoalHost, Deadline: 60 * time.Second,
		Runtime:      runmodel.RuntimeProfile{Ref: "prof-main", Digest: "prof-digest-main", Image: "fake@sha256:1", Argv: []string{"true"}, Model: "gpt-synth-main"},
		Workspace:    runmodel.WorkspaceGrant{Root: env.wsExternal},
		Verification: runmodel.VerifierProfile{Ref: "ver-ext", Argv: []string{"true"}, ReadRoot: env.checksDir, AllowedPaths: []string{"a.go"}, Digest: "ver-ext-d"},
		Budget:       &runmodel.BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 500_000},
	})
	if err != nil {
		t.Fatalf("direct submit external task: %v", err)
	}
	// 等待外部任务落到告警边界并检查隔离。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		v, _ := env.rt.Get(ctx, extTask.ID)
		if v.Budget != nil && v.Budget.PendingAlert != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	extDetail := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: extTask.ID})
	if extDetail.Budget != nil || extDetail.Usage != nil {
		t.Fatalf("未登记工程任务不得在 ui.tasks.get 暴露 Budget 或 Usage：budget=%+v usage=%+v", extDetail.Budget, extDetail.Usage)
	}
	_, err = env.cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: extTask.ID})
	assertUIErrorCode(t, err, uiprotocol.CodeAccessDenied)
	_, err = env.cli.TaskBudgetCheck(ctx, uiprotocol.TaskBudgetCheckArgs{TaskID: extTask.ID})
	assertUIErrorCode(t, err, uiprotocol.CodeAccessDenied)
	respWebExt, rawWebExt := env.webCall(cookie, sess.CSRF, uiprotocol.FuncTaskBudgetGet, map[string]any{"task_id": extTask.ID}, nil)
	if respWebExt.StatusCode != http.StatusForbidden || rawProblemCode(t, rawWebExt) != uiprotocol.CodeAccessDenied {
		t.Fatalf("Web 访问未登记工作区任务预算应返回 403 AccessDenied：status=%d body=%s", respWebExt.StatusCode, rawWebExt)
	}
	// 取消外部任务以腾出活跃槽位。
	extView, _ := env.rt.Get(ctx, extTask.ID)
	_, _ = env.rt.Cancel(ctx, "cmd-ext-cancel", extTask.ID, extView.Revision)
	for time.Now().Before(time.Now().Add(3 * time.Second)) {
		v, _ := env.rt.Get(ctx, extTask.ID)
		if v.Stage.Terminal() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 3. 在授权工程 ws-a 提交任务（消费 800_000 > 500_000，触发阻塞告警）。
	sub := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID: "cmd-race-task", Goal: "双端竞态与五元组绑定测试", GoalMode: uiprotocol.TaskGoalHost,
		ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a", DeadlineSeconds: 120,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
	})
	alerted := env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Budget != nil && d.Budget.PendingAlert != nil && d.Budget.PendingAlert.Blocking
	})
	pa := alerted.Budget.PendingAlert

	// 4. 校验跨 workspace/goal 拒绝、五元组缺失与错配拒绝、旧修订 1 兼容与路径脱敏！
	_, err = env.cli.TaskBudgetPolicy(ctx, uiprotocol.TaskBudgetPolicyArgs{
		CommandID: "cmd-xws", TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		ExpectedWorkspaceRef:      "ws-b",
		Bind:                      uiprotocol.TaskBudgetScopeNextStep,
		Policy:                    uiprotocol.TaskBudgetPolicy{Enabled: true},
	})
	assertUIErrorCode(t, err, uiprotocol.CodeAccessDenied)

	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-xgoal", TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		ExpectedGoalID:            "g-wrong-goal",
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	assertUIErrorCode(t, err, uiprotocol.CodeAccessDenied)

	// 五元组缺失任一项 -> InvalidArgument
	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-miss-run", TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: "", GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	assertUIErrorCode(t, err, uiprotocol.CodeInvalidArgument)

	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-miss-polrev", TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: 0,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	assertUIErrorCode(t, err, uiprotocol.CodeInvalidArgument)

	// 五元组错配（错 policy_revision / 错 grant_epoch / 错 task revision）-> RevisionMismatch
	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-bad-polrev", TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision + 1,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	assertUIErrorCode(t, err, uiprotocol.CodeRevisionMismatch)

	// 旧修订 1 客户端调用 ui.task_budget.* 返回 VersionUnsupported；调用 ui.tasks.get 隐藏 budget 与 usage 且严格解码！
	legacyStatus, legacyRaw := postRawRevision(t, env.origin, uiprotocol.FuncTaskBudgetGet,
		`{"api_version":"1","request_id":"r-leg-tb","task_id":"`+sub.TaskID+`"}`, taskBudgetTestToken)
	if legacyStatus != http.StatusBadRequest || rawProblemCode(t, legacyRaw) != uiprotocol.CodeVersionUnsupported {
		t.Fatalf("旧修订客户端调用 ui.task_budget.get 应返回 VersionUnsupported：status=%d body=%s", legacyStatus, legacyRaw)
	}
	legGetStatus, legGetRaw := postRawRevision(t, env.origin, uiprotocol.FuncTasksGet,
		`{"api_version":"1","request_id":"r-leg-get","task_id":"`+sub.TaskID+`"}`, taskBudgetTestToken)
	if legGetStatus != http.StatusOK {
		t.Fatalf("旧修订客户端 ui.tasks.get 应成功：status=%d body=%s", legGetStatus, legGetRaw)
	}
	var legDetail revision1TaskDetailOut
	if err := uiprotocol.DecodeStrict(legGetRaw, &legDetail); err != nil {
		t.Fatalf("旧修订客户端 ui.tasks.get 应隐藏 budget 并通过严格解码：%v\n%s", err, legGetRaw)
	}
	// 旧修订客户端 ui.tasks.submit 携带 budget_policy 必须被拒。
	legSubStatus, legSubRaw := postRawRevision(t, env.origin, uiprotocol.FuncTasksSubmit,
		`{"api_version":"1","request_id":"r-leg-sub","command_id":"c-leg-bp","goal":"x","goal_mode":"host","profile_ref":"prof-main","workspace_ref":"ws-a","read_refs":[],"verifier_ref":"ver-a","deadline_seconds":60,"expected_backend_instance_id":"`+env.svc.InstanceID()+`","budget_policy":{"enabled":true}}`,
		taskBudgetTestToken)
	if legSubStatus != http.StatusBadRequest || rawProblemCode(t, legSubRaw) != uiprotocol.CodeInvalidArgument {
		t.Fatalf("旧修订客户端携带 budget_policy 提交应被拒：status=%d body=%s", legSubStatus, legSubRaw)
	}

	// 检查脱敏：ui.task_budget.get 不得泄露宿主机目录路径。
	tbSan, err := env.cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{TaskID: sub.TaskID})
	if err != nil {
		t.Fatalf("TaskBudgetGet sanitize: %v", err)
	}
	sanBytes, _ := json.Marshal(tbSan)
	if strings.Contains(string(sanBytes), env.wsA) || strings.Contains(string(sanBytes), "/home/alice") {
		t.Fatalf("任务预算投影泄露了宿主路径：%s", sanBytes)
	}

	// 5. 跨端竞态（Native TUI + 配对 Web 同时决定同一待处理告警）：严格只有首个有效决定胜出！
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	var nativeErr error
	var webStatus int
	var webRaw []byte

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startGate
		_, nativeErr = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
			CommandID: "cmd-race-native", TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
			ExpectedBackendInstanceID: env.svc.InstanceID(),
			AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
			Action: uiprotocol.TaskBudgetActionContinue,
		})
	}()
	go func() {
		defer wg.Done()
		<-startGate
		resp, raw := env.webCall(cookie, sess.CSRF, uiprotocol.FuncTaskBudgetResolve, map[string]any{
			"command_id":                   "cmd-race-web",
			"task_id":                      sub.TaskID,
			"expected_revision":            alerted.Revision,
			"expected_backend_instance_id": env.svc.InstanceID(),
			"alert_id":                     pa.ID,
			"run":                          pa.Run,
			"grant_epoch":                  pa.GrantEpoch,
			"policy_revision":              pa.PolicyRevision,
			"action":                       uiprotocol.TaskBudgetActionContinue,
		}, nil)
		webStatus, webRaw = resp.StatusCode, raw
	}()
	close(startGate)
	wg.Wait()

	nativeWon := nativeErr == nil
	webWon := webStatus == http.StatusOK
	if nativeWon == webWon {
		t.Fatalf("跨端竞态必须严格只有一个胜出：nativeErr=%v webStatus=%d webBody=%s", nativeErr, webStatus, webRaw)
	}
	var winningCmd string
	if nativeWon {
		winningCmd = "cmd-race-native"
		code := rawProblemCode(t, webRaw)
		if webStatus != http.StatusConflict || (code != uiprotocol.CodeRevisionMismatch && code != uiprotocol.CodeInvalidState) {
			t.Fatalf("竞态落败的 Web 端应收到 409 RevisionMismatch/InvalidState：status=%d code=%s", webStatus, code)
		}
	} else {
		winningCmd = "cmd-race-web"
		var ue *uiclient.Error
		if !errors.As(nativeErr, &ue) || (ue.Code != uiprotocol.CodeRevisionMismatch && ue.Code != uiprotocol.CodeInvalidState) {
			t.Fatalf("竞态落败的 Native 端应收到 RevisionMismatch/InvalidState：err=%v", nativeErr)
		}
	}

	done := env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageSucceeded) })
	execBeforeReplay := env.stack.execCount.Load()

	// 6. 失联重放（同一 command_id + 同参）不重复执行；同 command_id 换参数报 Conflict！
	replayed, err := env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: winningCmd, TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	if err != nil {
		t.Fatalf("同一 command_id 失联重放应幂等成功：%v", err)
	}
	if replayed.Revision != done.Revision || env.stack.execCount.Load() != execBeforeReplay {
		t.Fatalf("失联重放不得产生新修订或重复执行：rev=%d/%d exec=%d/%d", replayed.Revision, done.Revision, env.stack.execCount.Load(), execBeforeReplay)
	}

	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: winningCmd, TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionStop,
	})
	assertUIErrorCode(t, err, uiprotocol.CodeConflict)

	// 7. 关闭并重启后台：验证偏好与任务预算历史重显、旧实例 Cookie 与旧实例标识均返回 BackendChanged、重放不复执行！
	oldInst := env.svc.InstanceID()
	env.restart()

	prefsAfter, err := env.cli.TaskBudgetPrefsGet(ctx, uiprotocol.TaskBudgetPrefsGetArgs{})
	if err != nil || !prefsAfter.Prefs.Enabled || prefsAfter.Prefs.SmallAmountLimitMicros != 500_000 || prefsAfter.Prefs.Revision != 1 {
		t.Fatalf("重启后受管任务预算偏好必须重显：out=%+v err=%v", prefsAfter, err)
	}
	detailAfter := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID})
	if detailAfter.Budget == nil || len(detailAfter.Budget.AlertHistory) != 1 || detailAfter.Budget.AlertHistory[0].Status != uiprotocol.TaskBudgetAlertContinued {
		t.Fatalf("重启后 ui.tasks.get 必须重显历史预算告警回执：%+v", detailAfter.Budget)
	}
	// 旧实例 Web Cookie 必须被拒（409 BackendChanged）。
	respStaleWeb, rawStaleWeb := env.webCall(cookie, sess.CSRF, uiprotocol.FuncTaskBudgetGet, map[string]any{"task_id": sub.TaskID}, nil)
	if respStaleWeb.StatusCode != http.StatusConflict || rawProblemCode(t, rawStaleWeb) != uiprotocol.CodeBackendChanged {
		t.Fatalf("旧实例 Web Cookie 应返回 409 BackendChanged：status=%d body=%s", respStaleWeb.StatusCode, rawStaleWeb)
	}
	// 旧实例 Native ExpectedBackendInstanceID 必须被拒（409 BackendChanged）。
	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: winningCmd, TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: oldInst,
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	assertUIErrorCode(t, err, uiprotocol.CodeBackendChanged)
	// 用新实例标识重放重启前已执行的同一 command_id -> 幂等返回、零重执行！
	replayedPostRestart, err := env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: winningCmd, TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	if err != nil || replayedPostRestart.TaskID != sub.TaskID || env.stack.execCount.Load() != execBeforeReplay {
		t.Fatalf("重启后同 command_id 重放应幂等不复执行：out=%+v err=%v exec=%d/%d", replayedPostRestart, err, env.stack.execCount.Load(), execBeforeReplay)
	}

	// 8. 新配对会话登出后无法再调用 ui.task_budget.*。
	cookie2, sess2 := env.pairWeb()
	reqLogout, _ := http.NewRequest(http.MethodPost, env.origin+"/web/logout", strings.NewReader("{}"))
	reqLogout.Header.Set("Content-Type", "application/json")
	reqLogout.Header.Set("Origin", env.origin)
	reqLogout.Header.Set("Sec-Fetch-Site", "same-origin")
	reqLogout.Header.Set(WebCSRFHeader, sess2.CSRF)
	reqLogout.AddCookie(cookie2)
	respLogout, err := env.httpCl.Do(reqLogout)
	if err != nil || respLogout.StatusCode != http.StatusOK {
		t.Fatalf("/web/logout failed: err=%v resp=%v", err, respLogout)
	}
	respLogout.Body.Close()

	respPostLogout, rawPostLogout := env.webCall(cookie2, sess2.CSRF, uiprotocol.FuncTaskBudgetPrefsGet, nil, nil)
	if respPostLogout.StatusCode != http.StatusUnauthorized || rawProblemCode(t, rawPostLogout) != uiprotocol.CodeUnauthenticated {
		t.Fatalf("登出后 Web 会话应返回 401 Unauthenticated：status=%d body=%s", respPostLogout.StatusCode, rawPostLogout)
	}
}

func TestTaskBudgetCrossCurrencyAndGoalsStartInheritance(t *testing.T) {
	ctx := context.Background()
	var env *taskBudgetTestEnv
	env = newTaskBudgetTestEnv(t, false, 50*time.Millisecond, func(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
		ev := runmodel.UsageEvidence{
			Run: spec.Run, Phase: taskruntime.UsagePhaseExecute, ReceiptID: "rcpt-usd-" + string(spec.Run),
			Provider: "synth", RequestedModel: "gpt-synth-main", ActualModel: "gpt-synth-actual",
			Input:  runmodel.ReceiptTokens(100_000, "sdk.receipt"),
			Output: runmodel.ReceiptTokens(50_000, "sdk.receipt"),
			At:     env.now().Add(time.Second),
		}
		if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev}); err != nil {
			return runmodel.ExecutionOutcome{}, err
		}
		return runmodel.ExecutionOutcome{
			Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)},
			Status:   runmodel.StatusClaimedComplete, EndReason: "end_turn",
		}, nil
	})
	// 参考单价设为 USD，但任务预算策略设为 CNY -> 必须报 cross_currency，严禁擅自换汇！
	env.setPricing("gpt-synth-actual", "USD", 1_000_000, 2_000_000, false, 0)

	_, err := env.cli.TaskBudgetPrefsSet(ctx, uiprotocol.TaskBudgetPrefsSetArgs{
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Prefs: uiprotocol.TaskBudgetPrefs{
			Enabled: true, CostEnabled: true, SmallAmountExempt: true, Currency: "CNY", SmallAmountLimitMicros: 5_000_000, Revision: 0,
		},
	})
	if err != nil {
		t.Fatalf("TaskBudgetPrefsSet: %v", err)
	}

	// 发起前预览应提示币种不匹配缺项。
	pre, err := env.cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{
		ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a",
	})
	if err != nil {
		t.Fatalf("pre-start TaskBudgetGet: %v", err)
	}
	foundCurrencyGap := false
	for _, g := range pre.Gaps {
		if strings.Contains(g, "USD") && strings.Contains(g, "CNY") {
			foundCurrencyGap = true
		}
	}
	if !foundCurrencyGap {
		t.Fatalf("单价 USD 与策略 CNY 不同应在 gaps 明确提示：%v", pre.Gaps)
	}

	sub := callOK[uiprotocol.TaskDetailOut](t, env.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID: "cmd-cross-cur", Goal: "跨币种不自动换汇验证", GoalMode: uiprotocol.TaskGoalHost,
		ProfileRef: "prof-main", WorkspaceRef: "ws-a", VerifierRef: "ver-a", DeadlineSeconds: 120,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
	})
	alerted := env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Budget != nil && d.Budget.PendingAlert != nil && d.Budget.PendingAlert.Blocking
	})
	pa := alerted.Budget.PendingAlert
	hasCross := false
	for _, tr := range pa.Triggers {
		if tr.Kind == "cross_currency" {
			hasCross = true
		}
	}
	if !hasCross || len(pa.ForeignCurrencies) != 1 || pa.ForeignCurrencies[0].Currency != "USD" ||
		pa.ForeignCurrencies[0].KnownMicros == nil || *pa.ForeignCurrencies[0].KnownMicros != 200_000 {
		t.Fatalf("跨币种告警应保留原始 USD 参考金额且不换汇：%+v", pa)
	}
	_, err = env.cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-cross-cont", TaskID: sub.TaskID, ExpectedRevision: alerted.Revision,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		AlertID:                   pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	if err != nil {
		t.Fatalf("continue cross currency: %v", err)
	}
	env.waitTask(sub.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageSucceeded) })

	// 售前客服套件通过 ui.goals.start 传入 budget_policy 必须被拒（InvalidArgument）。
	err = env.cli.Call(ctx, uiprotocol.FuncGoalsStart, uiprotocol.GoalsStartArgs{
		CommandID:                 "cmd-presales-bp-rej",
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		Confirmed:                 true,
		TopicTitle:                "客服测试",
		Draft:                     uiprotocol.GoalStartDraft{Title: "客服草稿", Objective: "推荐外套"},
		SuiteID:                   uiprotocol.SuiteCustomerServiceID,
		SuiteRevision:             uiprotocol.SuiteCustomerServiceRev,
		BudgetPolicy:              &uiprotocol.TaskBudgetPolicy{Enabled: true, IdleTimeoutMs: 10_000},
	}, new(uiprotocol.GoalsStartOut))
	assertUIErrorCode(t, err, uiprotocol.CodeInvalidArgument)
}

func TestTaskBudgetGoalsStartCodingInheritanceOverrideAndReplay(t *testing.T) {
	ctx := context.Background()
	cenv := newRichCodingGoalsEnv(t, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		ev := runmodel.UsageEvidence{
			Run: spec.Run, Phase: taskruntime.UsagePhaseImplement, ReceiptID: "rcpt-gs-" + string(spec.Run),
			Provider: "synth", RequestedModel: "synthetic-model", ActualModel: "synthetic-model-actual",
			Input:  runmodel.ReceiptTokens(10_000, "sdk.receipt"),
			Output: runmodel.ReceiptTokens(5_000, "sdk.receipt"),
			At:     time.Now().UTC(),
		}
		_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		return writeFixedMain(ctx, spec, obs)
	})
	b := cenv.start(t, cenv.rtDir)
	svc, cli := b.svc, b.cli

	// 1. 设置全局任务预算偏好（小额免提醒 500_000 CNY micros + idle 120s），随后通过 ui.goals.start 发起编程目标（不带 override）。
	prefs1, err := cli.TaskBudgetPrefsSet(ctx, uiprotocol.TaskBudgetPrefsSetArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		Prefs: uiprotocol.TaskBudgetPrefs{
			Enabled: true, CostEnabled: true, SmallAmountExempt: true, Currency: "CNY", SmallAmountLimitMicros: 500_000, IdleTimeoutMs: 120_000, Revision: 0,
		},
	})
	if err != nil || prefs1.Prefs.Revision != 1 {
		t.Fatalf("TaskBudgetPrefsSet: out=%+v err=%v", prefs1, err)
	}

	args1 := baseCodingStartArgs(svc.InstanceID(), "cmd-gs-inherit-1")
	started1 := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args1)
	if started1.Task == nil || started1.Task.Budget == nil || started1.Task.Budget.Policy == nil ||
		!started1.Task.Budget.Policy.Enabled || started1.Task.Budget.Policy.CostLimitMicros != 500_000 ||
		started1.Task.Budget.Policy.IdleTimeoutMs != 120_000 {
		t.Fatalf("ui.goals.start(teda/coding) 未继承全局任务预算偏好：%+v", started1.Task)
	}
	// 取消或放行并等待结束。
	waiting1 := waitCodingTaskState(t, cli, started1.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0 || d.Stage == string(taskruntime.StageSucceeded)
	})
	if len(waiting1.Pending) > 0 {
		callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{
			CommandID: "cmd-gs-cancel-1", TaskID: started1.TaskID, ExpectedRevision: waiting1.Revision, ExpectedBackendInstanceID: svc.InstanceID(),
		})
		waitCodingTaskState(t, cli, started1.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageCanceled) })
	}

	// 2. 修改全局偏好后再重放同一 ui.goals.start command_id -> 幂等重放成功；换不同 budget_policy 必须报 Conflict！
	_, err = cli.TaskBudgetPrefsSet(ctx, uiprotocol.TaskBudgetPrefsSetArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		Prefs:                     uiprotocol.TaskBudgetPrefs{Enabled: false, Revision: prefs1.Prefs.Revision},
	})
	if err != nil {
		t.Fatalf("disable prefs: %v", err)
	}
	replayed1 := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args1)
	if !replayed1.Replayed || replayed1.TaskID != started1.TaskID || replayed1.Task == nil || replayed1.Task.Budget == nil {
		t.Fatalf("ui.goals.start 幂等重放应返回原任务与 Budget 投影：%+v", replayed1)
	}
	conflictArgs := args1
	conflictArgs.BudgetPolicy = &uiprotocol.TaskBudgetPolicy{Enabled: true, IdleTimeoutMs: 30_000}
	err = cli.Call(ctx, uiprotocol.FuncGoalsStart, conflictArgs, new(uiprotocol.GoalsStartOut))
	assertUIErrorCode(t, err, uiprotocol.CodeConflict)

	// 3. 显式传入 budget_policy 覆盖（即使全局已关闭，本次仍启用自定义策略）；且发起前按 goal_id 查询返回同目标累计用量。
	preGoal, err := cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{
		ProfileRef: "p-coding", WorkspaceRef: "ws-main", VerifierRef: "v-coding", GoalID: started1.GoalID,
		PolicyOverride: &uiprotocol.TaskBudgetPolicy{Enabled: true, IdleTimeoutMs: 45_000},
	})
	if err != nil || preGoal.PolicySource != uiprotocol.TaskBudgetPolicySourceOverride ||
		preGoal.EffectivePolicy == nil || preGoal.EffectivePolicy.IdleTimeoutMs != 45_000 {
		t.Fatalf("带 goal_id 发起前预览异常：out=%+v err=%v", preGoal, err)
	}
	args2 := baseCodingStartArgs(svc.InstanceID(), "cmd-gs-override-2")
	args2.BudgetPolicy = &uiprotocol.TaskBudgetPolicy{Enabled: true, IdleTimeoutMs: 45_000}
	started2 := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, args2)
	if started2.Task == nil || started2.Task.Budget == nil || started2.Task.Budget.Policy == nil ||
		started2.Task.Budget.Policy.IdleTimeoutMs != 45_000 {
		t.Fatalf("ui.goals.start 显式 budget_policy 覆盖未生效：%+v", started2.Task)
	}
	w2 := waitCodingTaskState(t, cli, started2.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0 || d.Stage == string(taskruntime.StageSucceeded)
	})
	if len(w2.Pending) > 0 {
		callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{
			CommandID: "cmd-gs-cancel-2", TaskID: started2.TaskID, ExpectedRevision: w2.Revision, ExpectedBackendInstanceID: svc.InstanceID(),
		})
		waitCodingTaskState(t, cli, started2.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageCanceled) })
	}
}
