package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

var testCandID = runmodel.ArtifactID("cand-" + strings.Repeat("ab", 16))

// fakeStack 是任务内核的故障fake：不启动容器、不调用模型，用来验证本层的 HTTP 合同。
type fakeStack struct {
	mu           sync.Mutex
	block        bool
	ask          bool
	verdict      runmodel.Verdict
	decisions    []runmodel.PermissionDecision
	observations []string
}

func (f *fakeStack) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	dir := filepath.Join(filepath.Dir(spec.Spec.Workspace.Root), "prepared", string(spec.Run))
	if err := os.MkdirAll(filepath.Join(dir, "ws"), 0o700); err != nil {
		return runmodel.Preparation{}, err
	}
	return runmodel.Preparation{TaskDir: dir, Workspace: filepath.Join(dir, "ws"), Baseline: runmodel.ArtifactID("base-" + spec.Run)}, nil
}

func (f *fakeStack) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	identity := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)}
	out := runmodel.ExecutionOutcome{Identity: identity, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}
	f.mu.Lock()
	block, ask := f.block, f.ask
	f.observations = append(f.observations, "execute "+string(spec.Run))
	f.mu.Unlock()
	if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventCommandFinished, Command: spec.Command, Text: "fake tool call"}); err != nil {
		return out, err
	}
	if ask {
		decision, err := obs.Permission(ctx, runmodel.PermissionRequest{Run: spec.Run, GrantEpoch: spec.GrantEpoch,
			Command: runmodel.CommandID("perm-" + spec.Run), Argv: []string{"rm", "-rf"}, Purpose: "fake request"})
		f.mu.Lock()
		f.decisions = append(f.decisions, decision)
		f.mu.Unlock()
		if err != nil {
			out.Status, out.EndReason = runmodel.StatusStopped, "permission"
			return out, nil
		}
	}
	if block {
		<-ctx.Done()
		out.Status, out.EndReason = runmodel.StatusStopped, "stop"
	}
	return out, nil
}

func (f *fakeStack) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}

func (f *fakeStack) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
}

func (f *fakeStack) Freeze(_ context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return runmodel.Candidate{ID: testCandID, Task: spec.Task, Run: spec.Run,
		Baseline: spec.Baseline, BaselineDigest: "base-digest", TreeDigest: "tree-digest", PatchDigest: "patch-digest"}, nil
}

func (f *fakeStack) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return runmodel.VerificationResult{Candidate: cand.ID, Run: spec.Run, VerifierDigest: spec.Spec.Verification.Digest,
		Verdict: f.verdict, Report: "report/" + string(cand.ID)}, nil
}

func (f *fakeStack) ReadArtifact(_ context.Context, taskID, ref string, offset uint64) (verification.ArtifactPage, error) {
	if !strings.HasPrefix(ref, "report/") {
		return verification.ArtifactPage{}, errNotFound
	}
	return verification.ArtifactPage{Data: []byte(`{"ok":true,"task":"` + taskID + `"}`), Next: offset + 64, EOF: true}, nil
}

func (f *fakeStack) observationsOf() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.observations...)
}

func (f *fakeStack) decisionsSnapshot() []runmodel.PermissionDecision {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]runmodel.PermissionDecision(nil), f.decisions...)
}

func (f *fakeStack) lastDecision() *runmodel.PermissionDecision {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.decisions) == 0 {
		return nil
	}
	d := f.decisions[len(f.decisions)-1]
	return &d
}

type fakeArtifacts struct{ stack *fakeStack }

func (a fakeArtifacts) ReadArtifact(ctx context.Context, taskID, ref string, offset uint64) (verification.ArtifactPage, error) {
	return a.stack.ReadArtifact(ctx, taskID, ref, offset)
}

// newTaskServer 用真实内核加故障fake装配后台，并经真实 HTTP 与 uiclient 访问。
// 状态目录、工程、测试树与只读参考互不包含，与真实布局的约束一致。
func newTaskServer(t *testing.T, stack *fakeStack) (*uiclient.Client, string) {
	t.Helper()
	root := t.TempDir()
	state := filepath.Join(root, "state")
	source := filepath.Join(root, "project")
	checks := filepath.Join(root, "checks")
	notes := filepath.Join(root, "notes")
	for _, dir := range []string{state, source, checks, notes} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := taskruntime.New(taskruntime.Config{Dir: state, Executor: stack, Preparer: stack, Verifier: stack})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	verifier := runmodel.VerifierProfile{Ref: "stock", Argv: []string{"node", "/checks/check.js"}, ReadRoot: checks,
		AllowedPaths: []string{"stock.js"}, Digest: "verifier-digest"}
	svc, err := New(Config{Workspace: source, Token: "token-0123456789", Tasks: &TasksConfig{
		Runtime: rt, Artifacts: fakeArtifacts{stack},
		Profiles: []TaskProfile{{Ref: "fake-agent", Label: "Fake", Agent: "fake", Model: "fake-model", NetworkMode: "none",
			Runtime:   runmodel.RuntimeProfile{Ref: "fake-agent", Digest: "profile-digest", Image: "a@sha256:x", Argv: []string{"true"}, Model: "fake-model"},
			Available: true}},
		Workspaces: []TaskWorkspace{{Ref: "demo", Label: "演示工程", Root: source,
			ReadOnly: []TaskReadRoot{{Ref: "notes", Label: "说明", Path: notes}}}},
		Verifiers:          []TaskVerifier{{Ref: "stock", Label: "库存验收", Profile: verifier}},
		MaxDeadlineSeconds: 3600,
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(server.Close)
	t.Cleanup(svc.Close)
	debugEndpoint = server.URL + "/api/func_routes"
	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: "token-0123456789", InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	testInstance = svc.InstanceID()
	return client, root
}

// testInstance 是测试后台的实例标识，写请求必须携带它。
var testInstance string

func callOK[T any](t *testing.T, client *uiclient.Client, name string, args any) T {
	t.Helper()
	var out T
	if err := client.Call(context.Background(), name, args, &out); err != nil {
		t.Fatalf("%s 失败：%v", name, err)
	}
	return out
}

func callErr(t *testing.T, client *uiclient.Client, name string, args any) *uiclient.Error {
	t.Helper()
	var out map[string]any
	err := client.Call(context.Background(), name, args, &out)
	var ue *uiclient.Error
	if err == nil || !errors.As(err, &ue) {
		t.Fatalf("%s 应失败，得到：%v", name, err)
	}
	return ue
}

func taskSubmitArgs(commandID, goal string) uiprotocol.TasksSubmitArgs {
	return uiprotocol.TasksSubmitArgs{ExpectedBackendInstanceID: testInstance, CommandID: commandID, Goal: goal, GoalMode: uiprotocol.TaskGoalHost,
		ProfileRef: "fake-agent", WorkspaceRef: "demo", ReadRefs: []string{"notes"}, VerifierRef: "stock", DeadlineSeconds: 120}
}

func getTask(t *testing.T, client *uiclient.Client, taskID string) uiprotocol.TaskDetailOut {
	t.Helper()
	return callOK[uiprotocol.TaskDetailOut](t, client, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID})
}

func waitStage(t *testing.T, client *uiclient.Client, taskID string, stages ...string) uiprotocol.TaskDetailOut {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		detail := getTask(t, client, taskID)
		for _, s := range stages {
			if detail.Stage == s {
				return detail
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("任务 %s 未在期限内进入 %v", taskID, stages)
	return uiprotocol.TaskDetailOut{}
}

func TestTaskHTTPFromSubmitToVerifiedArtifacts(t *testing.T) {
	stack := &fakeStack{verdict: runmodel.VerdictVerified}
	client, root := newTaskServer(t, stack)

	caps := callOK[uiprotocol.CapabilitiesOut](t, client, uiprotocol.FuncCapabilitiesGet, nil)
	if !caps.Tasks.ExecutionAvailable || caps.Tasks.Mode != uiprotocol.TaskModePersistent || caps.Tasks.NativeGoal {
		t.Fatalf("能力声明不真实：%+v", caps.Tasks)
	}
	for _, name := range uiprotocol.TaskFunctions {
		found := false
		for _, fn := range caps.Functions {
			found = found || fn == name
		}
		if !found {
			t.Fatalf("capabilities 未列出 %s", name)
		}
	}
	opts := callOK[uiprotocol.TasksOptionsOut](t, client, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})
	if len(opts.Profiles) != 1 || opts.Profiles[0].Ref != "fake-agent" || opts.Profiles[0].Model != "fake-model" ||
		len(opts.Workspaces) != 1 || opts.Workspaces[0].ReadOnly[0].Ref != "notes" || len(opts.Verifiers) != 1 ||
		opts.Verifiers[0].AllowedPaths[0] != "stock.js" || len(opts.GoalModes) != 1 || opts.GoalModes[0] != uiprotocol.TaskGoalHost {
		t.Fatalf("选项不符合登记：%+v", opts)
	}
	raw, _ := json.Marshal(opts)
	if strings.Contains(string(raw), root) {
		t.Fatal("选项不应输出宿主路径")
	}

	rejections := map[string]any{
		"argv":       map[string]any{"command_id": "c1", "goal": "g", "goal_mode": "host", "argv": []string{"sh"}},
		"image":      map[string]any{"command_id": "c1", "goal": "g", "goal_mode": "host", "image": "x@sha256:y"},
		"env":        map[string]any{"command_id": "c1", "goal": "g", "goal_mode": "host", "env": map[string]string{"A": "b"}},
		"path":       map[string]any{"command_id": "c1", "goal": "g", "goal_mode": "host", "path": "/etc"},
		"empty-goal": map[string]any{"command_id": "c1", "goal": "  ", "goal_mode": "host"},
		"free-mode":  map[string]any{"command_id": "c1", "goal": "g", "goal_mode": "autonomous"},
		"coding_prompts": map[string]any{
			"command_id": "c1", "goal": "g", "goal_mode": "host", "coding_prompts": map[string]string{"coding-plan": "client text"},
		},
	}
	for name, args := range rejections {
		args.(map[string]any)["expected_backend_instance_id"] = testInstance
		if ue := callErr(t, client, uiprotocol.FuncTasksSubmit, args); ue.Code != uiprotocol.CodeInvalidArgument {
			t.Fatalf("%s 应被拒绝为 InvalidArgument，得到 %s", name, ue.Code)
		}
	}
	native := taskSubmitArgs("c-native", "g")
	native.GoalMode = string(runmodel.GoalNativeRequired)
	if ue := callErr(t, client, uiprotocol.FuncTasksSubmit, native); ue.Code != uiprotocol.CodeCapabilityUnavailable {
		t.Fatalf("native_required 必须明确拒绝，得到 %s", ue.Code)
	}
	unknown := taskSubmitArgs("c-unknown", "g")
	unknown.ProfileRef = "not-registered"
	if ue := callErr(t, client, uiprotocol.FuncTasksSubmit, unknown); ue.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("未登记档位应被拒绝，得到 %s", ue.Code)
	}
	badRead := taskSubmitArgs("c-read", "g")
	badRead.ReadRefs = []string{"notes", "not-registered"}
	if ue := callErr(t, client, uiprotocol.FuncTasksSubmit, badRead); ue.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("不属于该工程的只读引用应被拒绝，得到 %s", ue.Code)
	}

	first := callOK[uiprotocol.TaskDetailOut](t, client, uiprotocol.FuncTasksSubmit, taskSubmitArgs("c-submit", "修复库存判断"))
	if !regexp.MustCompile(`^t-[0-9a-f]{16}$`).MatchString(first.TaskID) || first.WorkspaceRef != "demo" ||
		first.ProfileRef != "fake-agent" || first.Model != "fake-model" || first.WorkspaceLabel != "演示工程" {
		t.Fatalf("提交结果不合法：%+v", first)
	}
	again := callOK[uiprotocol.TaskDetailOut](t, client, uiprotocol.FuncTasksSubmit, taskSubmitArgs("c-submit", "修复库存判断"))
	if again.TaskID != first.TaskID {
		t.Fatal("同 command_id 重发不得重复建任务")
	}
	if len(first.Runs) != 1 || len(again.Runs) != 1 || first.Runs[0].CodingPrompts != again.Runs[0].CodingPrompts ||
		len(first.Runs[0].CodingPrompts.Plan.SHA256) != 64 || len(first.Runs[0].CodingPrompts.Execute.SHA256) != 64 {
		t.Fatal("任务回执和重放应提供同一组提示词修订摘要")
	}
	// uiclient 尚未登记 Conflict 的说明，会把它折叠成 Protocol；这里直接核对 HTTP 状态与稳定错误码。
	if status, code := rawProblem(t, uiprotocol.FuncTasksSubmit, taskSubmitArgs("c-submit", "另一个目标")); status != 409 || code != uiprotocol.CodeConflict {
		t.Fatalf("同 command_id 不同参数应冲突，得到 %d %s", status, code)
	}
	done := waitStage(t, client, first.TaskID, "succeeded")
	second := callOK[uiprotocol.TaskDetailOut](t, client, uiprotocol.FuncTasksSubmit, taskSubmitArgs("c-submit-2", "第二个任务"))

	if done.Verification == nil || done.Verification.Verdict != "verified" || done.Verification.ReportRef != "report/"+string(testCandID) {
		t.Fatalf("验收结论未映射：%+v", done.Verification)
	}
	if len(done.Artifacts) != 2 || done.Artifacts[0].Kind != "patch" || done.Artifacts[1].Kind != "report" || done.Artifacts[0].PatchDigest != "patch-digest" {
		t.Fatalf("产物引用不合法：%+v", done.Artifacts)
	}
	raw, _ = json.Marshal(done)
	if strings.Contains(string(raw), root) || strings.Contains(string(raw), "source_root") || strings.Contains(string(raw), "workspace_root") {
		t.Fatal("详情不应输出宿主路径")
	}
	page := callOK[uiprotocol.ArtifactsGetOut](t, client, uiprotocol.FuncArtifactsGet, uiprotocol.ArtifactsGetArgs{TaskID: first.TaskID, Ref: done.Verification.ReportRef})
	if !strings.Contains(page.Data, `"ok":true`) || !page.EOF || page.NextOffset != 64 {
		t.Fatalf("产物分页不正确：%+v", page)
	}
	if ue := callErr(t, client, uiprotocol.FuncArtifactsGet, uiprotocol.ArtifactsGetArgs{TaskID: first.TaskID, Ref: "../../etc/passwd"}); ue.Code != uiprotocol.CodeNotFound {
		t.Fatalf("任意路径必须拒绝，得到 %s", ue.Code)
	}

	events := callOK[uiprotocol.TasksEventsOut](t, client, uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: first.TaskID})
	if len(events.Events) == 0 || events.NextSeq == 0 || events.Stage != "succeeded" || events.Revision != done.Revision {
		t.Fatalf("事件页不正确：%+v", events)
	}
	fromSeq := callOK[uiprotocol.TasksEventsOut](t, client, uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: first.TaskID, AfterSeq: events.NextSeq})
	if len(fromSeq.Events) != 0 || fromSeq.HasMore {
		t.Fatal("增量事件应已追平")
	}
	waitStage(t, client, second.TaskID, "succeeded", "verification_failed", "failed")
	list := callOK[uiprotocol.TasksListOut](t, client, uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{})
	if len(list.Tasks) != 2 || list.Tasks[0].TaskID != second.TaskID || list.Tasks[1].TaskID != first.TaskID || list.Tasks[1].ProfileRef != "fake-agent" {
		t.Fatalf("列表应按更新时间倒序：%+v", list.Tasks)
	}
	found := callOK[uiprotocol.TasksListOut](t, client, uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{Query: "第二个"})
	if len(found.Tasks) != 1 || found.Tasks[0].TaskID != second.TaskID {
		t.Fatalf("关键词查询未命中：%+v", found.Tasks)
	}
	if ue := callErr(t, client, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{ExpectedBackendInstanceID: testInstance, CommandID: "c", TaskID: "t-0000000000000000", ExpectedRevision: 1}); ue.Code != uiprotocol.CodeNotFound {
		t.Fatalf("不存在的任务应报 NotFound，得到 %s", ue.Code)
	}
	if ue := callErr(t, client, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{ExpectedBackendInstanceID: testInstance, CommandID: "bad id", TaskID: first.TaskID, ExpectedRevision: done.Revision}); ue.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("不合法的 command_id 应报 InvalidArgument，得到 %s", ue.Code)
	}
}

func TestTaskHTTPRejectedVerdictIsNotSuccess(t *testing.T) {
	stack := &fakeStack{verdict: runmodel.VerdictRejected}
	client, _ := newTaskServer(t, stack)
	task := callOK[uiprotocol.TaskDetailOut](t, client, uiprotocol.FuncTasksSubmit, taskSubmitArgs("c-reject", "不会通过的任务"))
	done := waitStage(t, client, task.TaskID, "verification_failed")
	if done.Verification == nil || done.Verification.Verdict != "rejected" || done.Stage == "succeeded" {
		t.Fatalf("验收未通过不得显示成功：%+v", done.Verification)
	}
}

func TestTasksTaskModeNonePreservesMissingConfigReasonWithoutFakingReady(t *testing.T) {
	missingReason := "缺少真实工程配置与授权，不能启动 L2 执行服务。"
	svc, err := New(Config{
		Workspace: t.TempDir(),
		Token:     "token-0123456789",
		Tasks:     &TasksConfig{Reason: missingReason},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	defer server.Close()
	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: "token-0123456789"})
	if err != nil {
		t.Fatal(err)
	}
	caps := callOK[uiprotocol.CapabilitiesOut](t, client, uiprotocol.FuncCapabilitiesGet, nil)
	if caps.Tasks.ExecutionAvailable || caps.Tasks.Mode != uiprotocol.TaskModeNone || caps.Tasks.Reason != missingReason {
		t.Fatalf("缺少真实配置/授权时必须保持不可用并原样返回真实原因，不得冒充就绪：%+v", caps.Tasks)
	}
	opts := callOK[uiprotocol.TasksOptionsOut](t, client, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})
	if opts.Capabilities.ExecutionAvailable || opts.Capabilities.Mode != uiprotocol.TaskModeNone || opts.Capabilities.Reason != missingReason {
		t.Fatalf("缺配置查询选项必须保持不可用并原样返回真实原因：%+v", opts.Capabilities)
	}
	if prob := svc.tasks.require(); prob == nil || prob.Code != uiprotocol.CodeCapabilityUnavailable || prob.Message != missingReason {
		t.Fatalf("缺配置任务检查必须拒绝并原样返回真实原因：%+v", prob)
	}
	if ue := callErr(t, client, uiprotocol.FuncTasksSubmit, taskSubmitArgs("c-missing", "g")); ue.Code != uiprotocol.CodeCapabilityUnavailable {
		t.Fatalf("缺配置提交必须报 CapabilityUnavailable，得到 %s", ue.Code)
	}
}

func TestTaskWritesFromStaleBackendInstanceExecuteNothing(t *testing.T) {
	stack := &fakeStack{verdict: runmodel.VerdictVerified}
	client, _ := newTaskServer(t, stack)
	for _, args := range []uiprotocol.TasksSubmitArgs{
		{CommandID: "c-stale", Goal: "旧界面的目标", GoalMode: uiprotocol.TaskGoalHost,
			ProfileRef: "fake-agent", WorkspaceRef: "demo", VerifierRef: "stock", DeadlineSeconds: 60, ExpectedBackendInstanceID: "b-previous"},
		{CommandID: "c-empty", Goal: "没有实例", GoalMode: uiprotocol.TaskGoalHost,
			ProfileRef: "fake-agent", WorkspaceRef: "demo", VerifierRef: "stock", DeadlineSeconds: 60},
	} {
		if ue := callErr(t, client, uiprotocol.FuncTasksSubmit, args); ue.Code != uiprotocol.CodeBackendChanged {
			t.Fatalf("过期或缺失实例的提交应报 BackendChanged，得到 %s", ue.Code)
		}
	}
	if stack.lastDecision() != nil || len(stack.observationsOf()) != 0 {
		t.Fatal("过期实例的请求不得到达执行器")
	}
	list := callOK[uiprotocol.TasksListOut](t, client, uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{})
	if len(list.Tasks) != 0 {
		t.Fatalf("过期实例的请求不得留下任务：%+v", list.Tasks)
	}
}

func TestTaskCancelStaysAvailableFromStaleInstanceButRetryChecksRegistration(t *testing.T) {
	stack := &fakeStack{block: true}
	client, _ := newTaskServer(t, stack)
	task := callOK[uiprotocol.TaskDetailOut](t, client, uiprotocol.FuncTasksSubmit, taskSubmitArgs("c-live", "仍然可以停止"))
	waitStage(t, client, task.TaskID, "running", "starting")
	current := getTask(t, client, task.TaskID)
	if ue := callErr(t, client, uiprotocol.FuncTasksRetry, uiprotocol.TasksRetryArgs{CommandID: "c-bad", TaskID: task.TaskID, ExpectedRevision: current.Revision + 3}); ue.Status != 409 {
		t.Fatalf("修订不符的重试应 409，得到 %+v", ue)
	}
	// 取消是收缩操作：即使来自旧实例、修订已变，也必须能停，不得因为停止被拒而留下无人管理的运行。
	stale := uiprotocol.TasksCancelArgs{CommandID: "c-cancel", TaskID: task.TaskID, ExpectedRevision: current.Revision, ExpectedBackendInstanceID: "b-previous"}
	if _, code := rawProblem(t, uiprotocol.FuncTasksCancel, stale); code != "" {
		t.Fatalf("取消不应被实例校验拒绝，得到 %s", code)
	}
	waitStage(t, client, task.TaskID, "canceled")
	empty := uiprotocol.TasksRetryArgs{CommandID: "c-no-instance", TaskID: task.TaskID, ExpectedRevision: 99, ExpectedBackendInstanceID: ""}
	if ue := callErr(t, client, uiprotocol.FuncTasksRetry, empty); ue.Code != uiprotocol.CodeBackendChanged {
		t.Fatalf("没有实例绑定的重试应报 BackendChanged，得到 %s", ue.Code)
	}
}
