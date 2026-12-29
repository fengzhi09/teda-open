package backend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const managedGoalImage = "img@sha256:1111"

// managedGoalProfile 构造一个系统自动登记的固定断言验收档位：ReadRoot 只含 goalcheck.Files
// 生成的固定 check.js 与 export-loader.cjs，摘要按原登记内容计算，ManagedAssertions 为真。
func managedGoalProfile(t *testing.T, old []goalcheck.Assertion, allow []string) (runmodel.VerifierProfile, string) {
	t.Helper()
	checksDir := filepath.Join(t.TempDir(), "managed-checks")
	if err := os.MkdirAll(checksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	files, err := goalcheck.Files(old)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(checksDir, filepath.FromSlash(name)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profile := runmodel.VerifierProfile{
		Ref: "v-coding", Image: managedGoalImage, Argv: []string{"node", "/checks/check.js"},
		ReadRoot: checksDir, AllowedPaths: allow, ManagedAssertions: true,
	}
	digest, err := verification.ProfileDigest(profile, managedGoalImage)
	if err != nil {
		t.Fatal(err)
	}
	profile.Digest = digest
	return profile, checksDir
}

// newManagedCodingEnv 用系统自动登记的固定断言验收器替换单工程默认验收器。
func newManagedCodingEnv(t *testing.T, onExecute func(context.Context, runmodel.RunSpec, runmodel.Observer) error) *codingTaskEnv {
	t.Helper()
	env := newCodingTaskEnv(t, onExecute)
	profile, _ := managedGoalProfile(t,
		[]goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "# Repo"}},
		[]string{"README.md"})
	env.cfg.Tasks.Verifiers[0] = TaskVerifier{Ref: "v-coding", Label: "目标断言验收器", Profile: profile}
	return env
}

func managedStartArgs(svc *Service, cmdID, title string, assertions []goalcheck.Assertion) uiprotocol.GoalsStartArgs {
	args := baseCodingStartArgs(svc.InstanceID(), cmdID)
	args.TopicTitle = title
	args.TopicSummary = "验证目标断言按目标隔离"
	args.Draft.Title = title
	args.Draft.Objective = "当库存数量 n < 5 时返回 low，其余返回 ok"
	args.ReadRefs = nil
	args.Assertions = chatGoalAssertions(assertions)
	return args
}

// chatGoalAssertions 把测试用声明式断言转换为协议 DTO，字段与 JSON 标签同形。
func chatGoalAssertions(in []goalcheck.Assertion) []uiprotocol.ChatGoalAssertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]uiprotocol.ChatGoalAssertion, len(in))
	for i, a := range in {
		out[i] = uiprotocol.ChatGoalAssertion{
			Kind: a.Kind, Name: a.Name, Path: a.Path, Text: a.Text,
			JSONPath: slices.Clone(a.JSONPath), Value: slices.Clone(a.Value),
		}
	}
	return out
}

func startManagedGoal(t *testing.T, cli *uiclient.Client, svc *Service, cmdID, title string, assertions []goalcheck.Assertion) uiprotocol.GoalsStartOut {
	t.Helper()
	return callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, managedStartArgs(svc, cmdID, title, assertions))
}

func loadTaskRun(t *testing.T, rt *taskruntime.Runtime, taskID string) (*taskruntime.TaskView, *taskruntime.RunView) {
	t.Helper()
	view, err := rt.Get(context.Background(), taskID)
	if err != nil {
		t.Fatalf("rt.Get(%s): %v", taskID, err)
	}
	run := currentTaskRun(view)
	if run == nil {
		t.Fatalf("任务 %s 尚无运行记录", taskID)
	}
	return &view, run
}

// approveCodingTask 批准编码计划并等待任务终态，释放同工程运行时以便启动下一目标。
func approveCodingTask(t *testing.T, cli *uiclient.Client, svc *Service, taskID string) {
	t.Helper()
	waiting := waitCodingTaskState(t, cli, taskID, func(out uiprotocol.TaskDetailOut) bool {
		return len(out.Pending) > 0
	})
	perm := waiting.Pending[0]
	callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		CommandID:                 "cmd-approve-" + taskID,
		TaskID:                    taskID,
		Run:                       perm.Run,
		GrantEpoch:                perm.GrantEpoch,
		PermissionRef:             perm.PermissionRef,
		OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision:          waiting.Revision,
		ExpectedBackendInstanceID: svc.InstanceID(),
	})
	waitCodingTaskListTerminal(t, cli, taskID)
}

// TestGoalsStartGoalAssertionsSamePathDifferentAssertions 覆盖同工程两目标对同一路径绑定不同断言：
// 绑定摘要、允许路径与任务归属必须按目标隔离，原验收器登记不得被覆盖。
func TestGoalsStartGoalAssertionsSamePathDifferentAssertions(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	registered := verifierRegisteredDigest(svc.tasks.verifiers["v-coding"].Profile)
	if registered == "" {
		t.Fatal("自动登记验收器必须带原登记摘要")
	}

	assertA := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: "n < 5"}}
	assertB := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: `return "low"`}}
	outA := startManagedGoal(t, cli, svc, "cmd-goal-a", "目标A", assertA)
	approveCodingTask(t, cli, svc, outA.TaskID)
	outB := startManagedGoal(t, cli, svc, "cmd-goal-b", "目标B", assertB)
	if outA.TaskID == "" || outB.TaskID == "" || outA.TaskID == outB.TaskID {
		t.Fatalf("两个目标必须各自产生独立任务：a=%+v b=%+v", outA, outB)
	}

	viewA, runA := loadTaskRun(t, b.rt, outA.TaskID)
	viewB, runB := loadTaskRun(t, b.rt, outB.TaskID)
	if runA.VerifierDigest == "" || runA.VerifierDigest == runB.VerifierDigest {
		t.Fatalf("同路径不同断言必须产生不同绑定摘要：a=%s b=%s", runA.VerifierDigest, runB.VerifierDigest)
	}
	if runA.RegisteredVerifierDigest != registered || runB.RegisteredVerifierDigest != registered {
		t.Fatalf("运行记录必须保留稳定的原登记摘要：a=%s b=%s want=%s", runA.RegisteredVerifierDigest, runB.RegisteredVerifierDigest, registered)
	}
	if runA.VerifierDigest == registered || runB.VerifierDigest == registered {
		t.Fatal("绑定摘要不得冒充原登记摘要")
	}
	if !slices.Equal(viewA.AllowedPaths, []string{"main.go"}) || !slices.Equal(viewB.AllowedPaths, []string{"main.go"}) {
		t.Fatalf("编码计划允许路径必须取本次断言路径：a=%v b=%v", viewA.AllowedPaths, viewB.AllowedPaths)
	}
	if codingTaskGoalID(*viewA) != outA.GoalID || codingTaskGoalID(*viewB) != outB.GoalID {
		t.Fatalf("任务归属串目标：a=%s b=%s", codingTaskGoalID(*viewA), codingTaskGoalID(*viewB))
	}

	// 原验收器登记保持不变，绑定只进入当次任务规格。
	ver := svc.tasks.verifiers["v-coding"]
	if verifierRegisteredDigest(ver.Profile) != registered {
		t.Fatalf("原登记摘要被改写：%s", verifierRegisteredDigest(ver.Profile))
	}
	if !slices.Equal(ver.Profile.AllowedPaths, []string{"README.md"}) {
		t.Fatalf("原登记允许路径被改写：%v", ver.Profile.AllowedPaths)
	}
	if len(ver.Profile.GoalAssertions) != 0 {
		t.Fatalf("全局验收器不得保存目标断言：%+v", ver.Profile.GoalAssertions)
	}

	// 详情投影按稳定登记摘要还原验收器引用，同时携带本次实际绑定摘要。
	detailA := callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: outA.TaskID})
	if detailA.VerifierRef != "v-coding" {
		t.Fatalf("详情应按原登记摘要还原验收器引用，got=%q", detailA.VerifierRef)
	}
	if detailA.VerifierDigest != runA.VerifierDigest {
		t.Fatalf("详情必须携带本次绑定摘要：got=%s want=%s", detailA.VerifierDigest, runA.VerifierDigest)
	}
}

// TestGoalsStartGoalAssertionsDifferentFiles 覆盖不同目标绑定不同文件：允许路径只取各自明确批准的断言，
// 不扩大到旧目标的自动断言路径。
func TestGoalsStartGoalAssertionsDifferentFiles(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	assertA := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: "n < 5"}}
	assertB := []goalcheck.Assertion{
		{Kind: goalcheck.KindFileContains, Path: "main.go", Text: "n < 5"},
		{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "# Repo"},
	}
	outA := startManagedGoal(t, cli, svc, "cmd-file-a", "目标A", assertA)
	approveCodingTask(t, cli, svc, outA.TaskID)
	outB := startManagedGoal(t, cli, svc, "cmd-file-b", "目标B", assertB)

	viewA, _ := loadTaskRun(t, b.rt, outA.TaskID)
	viewB, _ := loadTaskRun(t, b.rt, outB.TaskID)
	if !slices.Equal(viewA.AllowedPaths, []string{"main.go"}) {
		t.Fatalf("目标A允许路径不符：%v", viewA.AllowedPaths)
	}
	if !slices.Equal(viewB.AllowedPaths, []string{"README.md", "main.go"}) {
		t.Fatalf("目标B允许路径应只含其断言文件：%v", viewB.AllowedPaths)
	}
}

// TestGoalsStartGoalAssertionsReplayIdempotentAndConflict 覆盖断线重放幂等、断言改变冲突与跨目标回执拒绝。
func TestGoalsStartGoalAssertionsReplayIdempotentAndConflict(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	assertA := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: "n < 5"}}
	assertB := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: `return "low"`}}
	first := startManagedGoal(t, cli, svc, "cmd-replay", "目标A", assertA)

	replayed := startManagedGoal(t, cli, svc, "cmd-replay", "目标A", assertA)
	if !replayed.Replayed || replayed.TaskID != first.TaskID {
		t.Fatalf("同 command_id 同断言必须幂等重放：first=%+v replayed=%+v", first, replayed)
	}
	if got := listTasksCount(t, cli); got != 1 {
		t.Fatalf("幂等重放不得新增任务，got=%d", got)
	}

	changed := managedStartArgs(svc, "cmd-replay", "目标A", assertB)
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, changed); ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("同 command_id 改变断言必须冲突，got=%+v", ue)
	}
	if got := listTasksCount(t, cli); got != 1 {
		t.Fatalf("冲突请求不得新增任务，got=%d", got)
	}

	cross := managedStartArgs(svc, "cmd-replay", "目标C", assertA)
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, cross); ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("同 command_id 跨目标复用必须冲突，got=%+v", ue)
	}
}

// TestGoalsStartGoalAssertionsOnlyCurrentReviewedGoal 覆盖仅当前已审目标可启动：
// 目标修订后旧修订与旧草稿均被拒绝，按当前修订与内容重新确认后才允许启动。
func TestGoalsStartGoalAssertionsOnlyCurrentReviewedGoal(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	assertA := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: "n < 5"}}
	out := startManagedGoal(t, cli, svc, "cmd-reviewed", "目标A", assertA)
	approveCodingTask(t, cli, svc, out.TaskID)

	// The runtime terminal state can precede the asynchronous goalbook writeback.
	viewAfterRun, _ := loadTaskRun(t, b.rt, out.TaskID)
	svc.syncCodingTaskToBoard(*viewAfterRun)

	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	g, err := st.GetGoal(out.GoalID)
	if err != nil {
		t.Fatal(err)
	}
	if !codingRunSyncComplete(g, *viewAfterRun, codingGoalRunID(*viewAfterRun)) {
		t.Fatal("目标修订前，原任务的终态证据须已写入目标簿")
	}

	oldRevision := g.Revision
	newObjective := "修订后的目标正文：库存小于 5 返回 low"
	if _, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "cmd-rev-goal", ExpectedRevision: oldRevision},
		GoalID:      g.ID,
		Objective:   &newObjective,
		Author:      "test",
	}); err != nil {
		t.Fatal(err)
	}
	g, err = st.GetGoal(out.GoalID)
	if err != nil {
		t.Fatal(err)
	}

	existing := func(objective string, revision uint64) uiprotocol.GoalsStartArgs {
		args := managedStartArgs(svc, "cmd-reviewed-existing", "目标A", assertA)
		args.TopicTitle = ""
		args.TopicSummary = ""
		args.TopicID = out.TopicID
		args.GoalID = out.GoalID
		args.ExpectedGoalRevision = revision
		args.Draft.Objective = objective
		return args
	}

	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, existing(newObjective, oldRevision)); ue.Code != uiprotocol.CodeRevisionMismatch {
		t.Fatalf("旧修订必须拒绝，got=%+v", ue)
	}
	staleDraft := existing("当库存数量 n < 5 时返回 low，其余返回 ok", g.Revision)
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, staleDraft); ue.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("旧草稿必须拒绝，got=%+v", ue)
	}
	if got := listTasksCount(t, cli); got != 1 {
		t.Fatalf("拒绝的旧修订或旧草稿不得创建任务，got=%d", got)
	}
	unchanged, err := st.GetGoal(out.GoalID)
	if err != nil || unchanged.Revision != g.Revision || unchanged.Objective != newObjective {
		t.Fatalf("拒绝的请求不得改变已审目标，revision=%d err=%v", unchanged.Revision, err)
	}

	current := existing(newObjective, g.Revision)
	current.Assertions = chatGoalAssertions([]goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: "n < 5"}})
	started := callOK[uiprotocol.GoalsStartOut](t, cli, uiprotocol.FuncGoalsStart, current)
	if started.GoalID != out.GoalID || started.TaskID == "" {
		t.Fatalf("按当前修订重新确认后应可启动：%+v", started)
	}
	view, _ := loadTaskRun(t, b.rt, started.TaskID)
	if codingTaskGoalID(*view) != out.GoalID {
		t.Fatalf("启动任务归属错误：%s", codingTaskGoalID(*view))
	}
}

// TestGoalsStartGoalAssertionsRejectsInvalidBeforeSideEffects 覆盖非法断言与客服套件断言在任何副作用前拒绝。
func TestGoalsStartGoalAssertionsRejectsInvalidBeforeSideEffects(t *testing.T) {
	env := newManagedCodingEnv(t, writeFixedMain)
	if err := os.MkdirAll(env.cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	cases := []struct {
		name       string
		assertions []goalcheck.Assertion
	}{
		{"traversal path", []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "../main.go", Text: "x"}}},
		{"unknown kind", []goalcheck.Assertion{{Kind: "run_command", Path: "main.go", Text: "x"}}},
		{"empty text", []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: ""}}},
		{"missing json path", []goalcheck.Assertion{{Kind: goalcheck.KindJSONEquals, Path: "pkg/value.json", Value: json.RawMessage(`1`)}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := managedStartArgs(svc, "cmd-invalid-"+tc.name, "目标A", tc.assertions)
			if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeInvalidArgument {
				t.Fatalf("非法断言必须 InvalidArgument，got=%+v", ue)
			}
			assertEmptyStateDir(t, env.cfg.StateDir)
			if got := listTasksCount(t, cli); got != 0 {
				t.Fatalf("非法断言不得创建任务，got=%d", got)
			}
		})
	}

	t.Run("presales rejects coding assertions", func(t *testing.T) {
		env := newCodingTaskEnv(t, nil)
		if err := os.MkdirAll(env.cfg.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		b := env.start(t, env.rtDir)
		args := presalesStartArgs(b.svc.InstanceID(), "cmd-presales-assert")
		args.Assertions = chatGoalAssertions([]goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "x"}})
		if ue := callErr(t, b.cli, uiprotocol.FuncGoalsStart, args); ue.Code != uiprotocol.CodeInvalidArgument {
			t.Fatalf("客服套件不得接受编码断言，got=%+v", ue)
		}
		assertEmptyStateDir(t, env.cfg.StateDir)
	})
}

// TestTasksSubmitRejectsGoalAssertionsField 覆盖通用 ui.tasks.submit 无法提交目标断言。
func TestGoalsStartGoalAssertionsRejectsTasksSubmitBypass(t *testing.T) {
	raw := []byte(`{"command_id":"cmd-submit-assert","goal":"g","goal_mode":"host","profile_ref":"p-coding","workspace_ref":"ws-main","verifier_ref":"v-coding","assertions":[{"kind":"file_contains","path":"README.md","text":"x"}]}`)
	prob := decodeArgs(raw, &uiprotocol.TasksSubmitArgs{})
	if prob == nil || prob.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("ui.tasks.submit 必须拒绝 assertions 字段，got=%+v", prob)
	}
}

// TestVerifyVerifierTreeMatchesBoundProfileUsesRegisteredDigest 覆盖独立副本交付按稳定原登记摘要核对测试树，
// 固定资料漂移时拒绝，而不是把目标断言绑定摘要误判为登记变化。
func TestDeliveryGoalCheckVerifierTreeMatchesBoundProfile(t *testing.T) {
	profile, checksDir := managedGoalProfile(t,
		[]goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "# Repo"}},
		[]string{"README.md"})
	assertions := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "main.go", Text: "n < 5"}}
	bound, err := verification.BindGoalAssertions(profile, assertions)
	if err != nil {
		t.Fatalf("BindGoalAssertions: %v", err)
	}
	dc := taskruntime.DeliveryContext{Spec: runmodel.RunSpec{Spec: runmodel.TaskSpec{
		Verification: bound,
		Runtime:      runmodel.RuntimeProfile{Image: managedGoalImage},
	}}}
	if err := verifyVerifierTreeMatches(dc, bound.Digest); err != nil {
		t.Fatalf("绑定档位应按原登记摘要通过核对：%v", err)
	}

	checkPath := filepath.Join(checksDir, "check.js")
	raw, err := os.ReadFile(checkPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checkPath, append(raw, []byte("\n// mutated\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyVerifierTreeMatches(dc, bound.Digest); err == nil {
		t.Fatal("固定验收资料漂移后必须拒绝交付核对")
	}
}
