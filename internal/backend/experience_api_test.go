package backend

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const expTestToken = "exp-test-tok-012345"

type experienceTestEnv struct {
	svc      *Service
	client   *uiclient.Client
	instance string
	wsID     string
	stateDir string
	source   string
	stack    *fakeStack
	filePath string
	close    sync.Once
}

func (e *experienceTestEnv) closeService() {
	e.close.Do(func() { e.svc.Close() })
}

var expTaskSeq atomic.Int64

func newExperienceTestEnv(t *testing.T, wsID string) *experienceTestEnv {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	source := filepath.Join(root, "project")
	checks := filepath.Join(root, "checks")
	for _, dir := range []string{stateDir, source, checks} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stack := &fakeStack{verdict: runmodel.VerdictVerified}
	rt, err := taskruntime.New(taskruntime.Config{Dir: filepath.Join(stateDir, "tasks"), Executor: stack, Preparer: stack, Verifier: stack})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(Config{
		Workspace:   source,
		WorkspaceID: wsID,
		Token:       expTestToken,
		StateDir:    stateDir,
		Tasks: &TasksConfig{
			Runtime:   rt,
			Artifacts: fakeArtifacts{stack},
			Profiles: []TaskProfile{{Ref: "fake-agent", Label: "Fake", Agent: "fake", Model: "fake-model", NetworkMode: "none",
				Runtime:   runmodel.RuntimeProfile{Ref: "fake-agent", Digest: "profile-digest", Image: "a@sha256:x", Argv: []string{"true"}, Model: "fake-model"},
				Available: true}},
			Workspaces:         []TaskWorkspace{{Ref: "demo", Label: "演示工程", Root: source}},
			Verifiers:          []TaskVerifier{{Ref: "stock", Label: "库存验收", Profile: runmodel.VerifierProfile{Ref: "stock", Argv: []string{"node", "/checks/check.js"}, ReadRoot: checks, AllowedPaths: []string{"stock.js"}, Digest: "verifier-digest"}}},
			MaxDeadlineSeconds: 3600,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(server.Close)
	env := &experienceTestEnv{
		svc:      svc,
		instance: svc.InstanceID(),
		wsID:     svc.boardWorkspaceID(),
		stateDir: stateDir,
		source:   source,
		stack:    stack,
		filePath: filepath.Join(stDirOf(t, svc), "experiences.json"),
	}
	t.Cleanup(env.closeService)

	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: expTestToken, InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	env.client = client
	return env
}

func stDirOf(t *testing.T, svc *Service) string {
	t.Helper()
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	return st.Dir()
}

func (e *experienceTestEnv) submitTask(t *testing.T, goalText string) uiprotocol.TaskDetailOut {
	t.Helper()
	sub := callOK[uiprotocol.TaskDetailOut](t, e.client, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID:                 fmt.Sprintf("cmd-submit-exp-%d", expTaskSeq.Add(1)),
		ExpectedBackendInstanceID: e.instance,
		Goal:                      goalText,
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "fake-agent",
		WorkspaceRef:              "demo",
		VerifierRef:               "stock",
		DeadlineSeconds:           120,
	})
	return sub
}

func (e *experienceTestEnv) submitAndWait(t *testing.T, goalText string, stage string) uiprotocol.TaskDetailOut {
	t.Helper()
	sub := e.submitTask(t, goalText)
	return waitStage(t, e.client, sub.TaskID, stage)
}

func (e *experienceTestEnv) extract(t *testing.T, taskID, cmdID string) uiprotocol.ExperienceExtractOut {
	t.Helper()
	return callOK[uiprotocol.ExperienceExtractOut](t, e.client, uiprotocol.FuncExperienceExtract, uiprotocol.ExperienceExtractArgs{
		CommandID: cmdID, ExpectedBackendInstanceID: e.instance, TaskID: taskID,
	})
}

func (e *experienceTestEnv) authorize(t *testing.T, expID, goalID, cmdID string) uiprotocol.ExperienceAuthorizeOut {
	t.Helper()
	return callOK[uiprotocol.ExperienceAuthorizeOut](t, e.client, uiprotocol.FuncExperienceAuthorize, uiprotocol.ExperienceAuthorizeArgs{
		CommandID: cmdID, ExpectedBackendInstanceID: e.instance, ExperienceID: expID, GoalID: goalID,
	})
}

func (e *experienceTestEnv) revoke(t *testing.T, expID, goalID, cmdID string) uiprotocol.ExperienceRevokeOut {
	t.Helper()
	return callOK[uiprotocol.ExperienceRevokeOut](t, e.client, uiprotocol.FuncExperienceRevoke, uiprotocol.ExperienceRevokeArgs{
		CommandID: cmdID, ExpectedBackendInstanceID: e.instance, ExperienceID: expID, GoalID: goalID,
	})
}

func (e *experienceTestEnv) list(t *testing.T, goalID string) uiprotocol.ExperienceListOut {
	t.Helper()
	return callOK[uiprotocol.ExperienceListOut](t, e.client, uiprotocol.FuncExperienceList, uiprotocol.ExperienceListArgs{GoalID: goalID})
}

func TestExperienceAPIRegistrationAndDefaults(t *testing.T) {
	for _, fn := range []string{
		uiprotocol.FuncExperienceList, uiprotocol.FuncExperienceExtract,
		uiprotocol.FuncExperienceAuthorize, uiprotocol.FuncExperienceRevoke,
	} {
		if !slices.Contains(uiprotocol.SupportedFunctions, fn) {
			t.Fatalf("SupportedFunctions 缺少 %s", fn)
		}
		if !isWebAllowedFunction(fn) || !slices.Contains(webAllowedFunctions, fn) {
			t.Fatalf("webAllowedFunctions 缺少 %s", fn)
		}
	}

	e := newExperienceTestEnv(t, "ws-exp-flow")
	task := e.submitAndWait(t, "修复库存检查逻辑", string(taskruntime.StageSucceeded))

	cand := e.extract(t, task.TaskID, "cmd-extract-1")
	it := cand.Experience
	if it.ID == "" || it.WorkspaceID != e.wsID || it.SourceTaskID != task.TaskID {
		t.Fatalf("候选基本身份字段不符：%+v", it)
	}
	if it.Status != uiprotocol.ExperienceStatusCandidate || it.Scope != "private" || it.Shared || it.ActiveForGoal || len(it.AuthorizedGoalIDs) != 0 {
		t.Fatalf("候选默认应为私有未授权：%+v", it)
	}
	if it.VerifiedDigest == "" || len(it.Exclusions) == 0 || !slices.Contains(it.Exclusions, "不携带原任务具体金额/密钥/原始日志") {
		t.Fatalf("候选摘要元数据不完整：%+v", it)
	}
	if it.CreatedAt == "" || it.UpdatedAt == "" {
		t.Fatalf("候选缺少时间字段：%+v", it)
	}

	list := e.list(t, "goal-1")
	if len(list.Items) != 1 || list.Items[0].ActiveForGoal || list.Items[0].Shared {
		t.Fatalf("未授权时 list 不应生效：%+v", list)
	}
	if ctxLines := e.svc.authorizedExperienceContextForGoal("goal-1"); len(ctxLines) != 0 {
		t.Fatalf("未授权时 helper 必须为空：%v", ctxLines)
	}

	// 显式授权给 goal-1 后立即生效；其他目标不受影响。
	auth := e.authorize(t, it.ID, "goal-1", "cmd-auth-1")
	if auth.Experience.Status != uiprotocol.ExperienceStatusAuthorized || !auth.Experience.ActiveForGoal ||
		!slices.Contains(auth.Experience.AuthorizedGoalIDs, "goal-1") || auth.Experience.Shared {
		t.Fatalf("授权结果不符：%+v", auth.Experience)
	}
	if l := e.list(t, "goal-1"); len(l.Items) != 1 || !l.Items[0].ActiveForGoal {
		t.Fatalf("授权后 list 应 active_for_goal=true：%+v", l)
	}
	if l := e.list(t, "other-goal"); l.Items[0].ActiveForGoal {
		t.Fatalf("未授权的其他目标不应 active_for_goal=true：%+v", l)
	}
	if ctxLines := e.svc.authorizedExperienceContextForGoal("goal-1"); len(ctxLines) != 1 || !strings.Contains(ctxLines[0], "修复库存检查逻辑") {
		t.Fatalf("授权后 helper 应返回该经验摘要：%v", ctxLines)
	}
	if ctxLines := e.svc.authorizedExperienceContextForGoal("other-goal"); len(ctxLines) != 0 {
		t.Fatalf("helper 不应返回未授权目标的经验：%v", ctxLines)
	}

	// 撤权后立即停止注入。
	rev := e.revoke(t, it.ID, "goal-1", "cmd-revoke-1")
	if rev.Experience.Status != uiprotocol.ExperienceStatusRevoked || len(rev.Experience.AuthorizedGoalIDs) != 0 || rev.Experience.ActiveForGoal {
		t.Fatalf("撤权结果不符：%+v", rev.Experience)
	}
	if l := e.list(t, "goal-1"); l.Items[0].ActiveForGoal {
		t.Fatalf("撤权后 list 应立即 active_for_goal=false：%+v", l)
	}
	if ctxLines := e.svc.authorizedExperienceContextForGoal("goal-1"); len(ctxLines) != 0 {
		t.Fatalf("撤权后 helper 应立即清空：%v", ctxLines)
	}

	// 不传 goal_id 时默认授权到 __workspace__ 单工程边界。
	e.authorize(t, it.ID, "", "cmd-auth-default")
	if ctxLines := e.svc.authorizedExperienceContextForGoal("any-goal"); len(ctxLines) != 1 {
		t.Fatalf("默认 __workspace__ 授权应对工作区内目标生效：%v", ctxLines)
	}
	e.revoke(t, it.ID, "", "cmd-revoke-default")
	if ctxLines := e.svc.authorizedExperienceContextForGoal("any-goal"); len(ctxLines) != 0 {
		t.Fatalf("默认边界撤权后应停止注入：%v", ctxLines)
	}
}

func TestExperienceAPIRejectUnverifiedAndFailedTasks(t *testing.T) {
	e := newExperienceTestEnv(t, "ws-exp-fail")
	e.stack.mu.Lock()
	e.stack.verdict = runmodel.VerdictRejected
	e.stack.mu.Unlock()
	failedTask := e.submitAndWait(t, "验证失败的任务", string(taskruntime.StageVerificationFail))

	ue := callErr(t, e.client, uiprotocol.FuncExperienceExtract, uiprotocol.ExperienceExtractArgs{
		CommandID: "cmd-extract-fail", ExpectedBackendInstanceID: e.instance, TaskID: failedTask.TaskID,
	})
	if ue.Code != uiprotocol.CodeInvalidState {
		t.Fatalf("失败任务拒绝抽取应返回 InvalidState，得到 %v", ue)
	}

	l := e.list(t, "goal-x")
	if len(l.Items) != 0 {
		t.Fatalf("失败任务不得生成经验列表项：%+v", l)
	}
	if _, err := os.Stat(e.filePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("拒绝抽取不应写入经验文件：%v", err)
	}
}

func TestExperienceAPIRejectsRunningTask(t *testing.T) {
	e := newExperienceTestEnv(t, "ws-exp-running")
	e.stack.mu.Lock()
	e.stack.block = true
	e.stack.mu.Unlock()
	sub := e.submitTask(t, "长时间运行中的任务")
	waitStage(t, e.client, sub.TaskID, string(taskruntime.StageRunning))

	ue := callErr(t, e.client, uiprotocol.FuncExperienceExtract, uiprotocol.ExperienceExtractArgs{
		CommandID: "cmd-extract-running", ExpectedBackendInstanceID: e.instance, TaskID: sub.TaskID,
	})
	if ue.Code != uiprotocol.CodeInvalidState {
		t.Fatalf("运行中任务应返回 InvalidState，得到 %v", ue)
	}
}

func TestExperienceAPIRedactsSecretsBeforePersist(t *testing.T) {
	secretToken := "sk-liveSecretToken9876543210abcdef"
	secretBearer := "tok_BearerSecret123456789"
	secretPass := "hunter2SuperPrivate"
	e := newExperienceTestEnv(t, "ws-exp-redact")
	goalText := "优化导出脚本 sk-liveSecretToken9876543210abcdef Bearer " + secretBearer + " apiKey=\"my-api-key-12345\" password: " + secretPass
	task := e.submitAndWait(t, goalText, string(taskruntime.StageSucceeded))

	st, prob := e.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{CommandID: "exp-topic-1", Title: "导出主题"})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := st.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "exp-goal-1", TopicID: topic.ID,
		Title:     "带密钥的标题 sk-liveSecretToken9876543210abcdef apiKey=plainsecretkey777",
		Objective: "PRIVATE-OBJECTIVE " + goalText,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.LinkTask(goalbook.LinkTaskInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "exp-link-1"}, GoalID: g.ID, TaskID: task.TaskID,
	}); err != nil {
		t.Fatal(err)
	}

	out := e.extract(t, task.TaskID, "cmd-extract-redact")
	raw, err := os.ReadFile(e.filePath)
	if err != nil {
		t.Fatal(err)
	}
	persisted := string(raw)
	for _, forbidden := range []string{
		secretToken, secretBearer, secretPass, "my-api-key-12345", "plainsecretkey777", "PRIVATE-OBJECTIVE",
	} {
		if strings.Contains(persisted, forbidden) {
			t.Fatalf("敏感内容 %q 落盘泄露：\n%s", forbidden, persisted)
		}
		if strings.Contains(out.Experience.Summary+out.Experience.Title, forbidden) {
			t.Fatalf("摘要或标题泄露敏感内容 %q：%+v", forbidden, out.Experience)
		}
	}
	if out.Experience.SourceGoalID != g.ID || out.Experience.Scope != "private" || out.Experience.Shared {
		t.Fatalf("落盘边界字段不符：%+v", out.Experience)
	}

	if got := sanitizeExperienceText("token=abc123def456 password=hunter2", 200); strings.Contains(got, "abc123def456") || strings.Contains(got, "hunter2") {
		t.Fatalf("键值脱敏失败：%s", got)
	}
	for _, p := range []string{"src/stock.js", "web/src/a.ts"} {
		if cleanExperienceRelPath(p) != p {
			t.Fatalf("合法相对路径应保留：%s -> %s", p, cleanExperienceRelPath(p))
		}
	}
	for _, p := range []string{"../secret.key", "/etc/passwd", "a/../../b", "C:\\secrets\\k.txt"} {
		if got := cleanExperienceRelPath(p); got != "" {
			t.Fatalf("非相对安全路径必须剔除：%s -> %s", p, got)
		}
	}
}

func TestExperienceAPIGuardsIdempotencyAndIsolation(t *testing.T) {
	e := newExperienceTestEnv(t, "ws-exp-main")
	task := e.submitAndWait(t, "主工作区已验收任务", string(taskruntime.StageSucceeded))

	// 错误 instance_id 一律拒绝且不产生副作用。
	ue := callErr(t, e.client, uiprotocol.FuncExperienceExtract, uiprotocol.ExperienceExtractArgs{
		CommandID: "cmd-wrong-inst", ExpectedBackendInstanceID: "stale-instance", TaskID: task.TaskID,
	})
	if ue.Code != uiprotocol.CodeBackendChanged {
		t.Fatalf("错误 instance_id 应返回 BackendChanged：%v", ue)
	}

	// 跨工作区 workspace_id / expected_workspace_id 拒绝。
	ue = callErr(t, e.client, uiprotocol.FuncExperienceExtract, uiprotocol.ExperienceExtractArgs{
		CommandID: "cmd-wrong-ws", ExpectedBackendInstanceID: e.instance, TaskID: task.TaskID, WorkspaceID: "ws-exp-foreign",
	})
	if ue.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("跨工作区 workspace_id 应返回 AccessDenied：%v", ue)
	}

	// 同 command_id 幂等重放抽取不重复建条目。
	first := e.extract(t, task.TaskID, "cmd-idem-extract")
	replay := e.extract(t, task.TaskID, "cmd-idem-extract")
	if !replay.Replayed || replay.Experience.ID != first.Experience.ID || len(e.list(t, "").Items) != 1 {
		t.Fatalf("同号幂等抽取失败：first=%+v replay=%+v", first, replay)
	}
	// 同 command_id 不同参数返回 Conflict。
	otherTask := e.submitAndWait(t, "另一个已验收任务", string(taskruntime.StageSucceeded))
	ue = callErr(t, e.client, uiprotocol.FuncExperienceExtract, uiprotocol.ExperienceExtractArgs{
		CommandID: "cmd-idem-extract", ExpectedBackendInstanceID: e.instance, TaskID: otherTask.TaskID,
	})
	if ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("同号不同参应返回 Conflict：%v", ue)
	}

	id := first.Experience.ID
	// 授权幂等与参数冲突。
	a1 := e.authorize(t, id, "goal-main", "cmd-idem-auth")
	a2 := e.authorize(t, id, "goal-main", "cmd-idem-auth")
	if !a2.Replayed || a1.Experience.ID != a2.Experience.ID || len(a2.Experience.AuthorizedGoalIDs) != 1 {
		t.Fatalf("授权幂等重放失败：%+v %+v", a1, a2)
	}
	ue = callErr(t, e.client, uiprotocol.FuncExperienceAuthorize, uiprotocol.ExperienceAuthorizeArgs{
		CommandID: "cmd-idem-auth", ExpectedBackendInstanceID: e.instance, ExperienceID: id, GoalID: "goal-different",
	})
	if ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("授权同号不同参应 Conflict：%v", ue)
	}

	// 撤权幂等，且撤权回执重放不覆盖后续新授权。
	r1 := e.revoke(t, id, "goal-main", "cmd-idem-revoke")
	r2 := e.revoke(t, id, "goal-main", "cmd-idem-revoke")
	if !r2.Replayed || r1.Experience.Status != uiprotocol.ExperienceStatusRevoked || r2.Experience.Status != uiprotocol.ExperienceStatusRevoked {
		t.Fatalf("撤权幂等重放失败：%+v %+v", r1, r2)
	}
	e.authorize(t, id, "goal-after-revoke", "cmd-auth-after-revoke")
	if ctxLines := e.svc.authorizedExperienceContextForGoal("goal-after-revoke"); len(ctxLines) != 1 {
		t.Fatalf("新授权应生效：%v", ctxLines)
	}
	_ = e.revoke(t, id, "goal-main", "cmd-idem-revoke") // 重放旧撤权回执不应撤销新目标
	if ctxLines := e.svc.authorizedExperienceContextForGoal("goal-after-revoke"); len(ctxLines) != 1 {
		t.Fatalf("重放旧撤权命令不得改变后续新状态：%v", ctxLines)
	}

	// 目标簿中属于其他工作区的 goal_id 不可被授权。
	otherStore, err := goalbook.OpenWorkspace(e.stateDir, "ws-exp-neighbor")
	if err != nil {
		t.Fatal(err)
	}
	ntopic, _, err := otherStore.CreateTopic(goalbook.CreateTopicInput{CommandID: "neighbor-topic", Title: "邻空间主题"})
	if err != nil {
		t.Fatal(err)
	}
	ngoal, _, err := otherStore.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "neighbor-goal", TopicID: ntopic.ID, Title: "邻空间目标",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = otherStore.Close()
	ue = callErr(t, e.client, uiprotocol.FuncExperienceAuthorize, uiprotocol.ExperienceAuthorizeArgs{
		CommandID: "cmd-cross-goal-auth", ExpectedBackendInstanceID: e.instance, ExperienceID: id, GoalID: ngoal.ID,
	})
	if ue.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("跨工作区目标授权应 AccessDenied：%v", ue)
	}

	// 另一个 Service（不同工作区）不能列出/授权/抽取当前工作区的数据。
	eOther := newExperienceTestEnv(t, "ws-exp-second")
	if l := eOther.list(t, "goal-main"); len(l.Items) != 0 {
		t.Fatalf("其他工作区不得看到主工作区经验：%+v", l)
	}
	ue = callErr(t, eOther.client, uiprotocol.FuncExperienceAuthorize, uiprotocol.ExperienceAuthorizeArgs{
		CommandID: "cmd-cross-exp-auth", ExpectedBackendInstanceID: eOther.instance, ExperienceID: id, GoalID: "goal-main",
	})
	if ue.Code != uiprotocol.CodeNotFound {
		t.Fatalf("跨工作区授权未知经验应 NotFound：%v", ue)
	}
	ue = callErr(t, eOther.client, uiprotocol.FuncExperienceExtract, uiprotocol.ExperienceExtractArgs{
		CommandID: "cmd-cross-task-extract", ExpectedBackendInstanceID: eOther.instance, TaskID: task.TaskID,
	})
	if ue.Code != uiprotocol.CodeNotFound && ue.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("跨工作区任务抽取应被拒绝：%v", ue)
	}

	// 重启不丢失：关闭当前 Service，以相同 StateDir 与 Workspace 重新打开后授权记录仍在，撤权后持久化。
	e.closeService()
	reopened, err := New(Config{Workspace: e.source, WorkspaceID: e.wsID, Token: expTestToken, StateDir: e.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reClient, err := uiclient.New(uiclient.Config{
		URL: reopenServer(t, reopened), Token: expTestToken, InstanceID: reopened.InstanceID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	reList := callOK[uiprotocol.ExperienceListOut](t, reClient, uiprotocol.FuncExperienceList, uiprotocol.ExperienceListArgs{GoalID: "goal-after-revoke"})
	found := false
	for _, item := range reList.Items {
		if item.ID == id && item.ActiveForGoal {
			found = true
		}
	}
	if !found {
		t.Fatalf("重启后授权经验丢失：%+v", reList)
	}
	callOK[uiprotocol.ExperienceRevokeOut](t, reClient, uiprotocol.FuncExperienceRevoke, uiprotocol.ExperienceRevokeArgs{
		CommandID: "cmd-revoke-after-restart", ExpectedBackendInstanceID: reopened.InstanceID(), ExperienceID: id, GoalID: "goal-after-revoke",
	})
	if lines := reopened.authorizedExperienceContextForGoal("goal-after-revoke"); len(lines) != 0 {
		t.Fatalf("重启后撤权未持久化生效：%v", lines)
	}
}

func reopenServer(t *testing.T, svc *Service) string {
	t.Helper()
	srv := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(srv.Close)
	return srv.URL
}
