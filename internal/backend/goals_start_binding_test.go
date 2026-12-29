package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func makeCodingNamedProject(t *testing.T, group, name string) (projDir, readDir, checkDir string) {
	t.Helper()
	base := filepath.Join(t.TempDir(), group)
	projDir = filepath.Join(base, name)
	readDir = filepath.Join(base, name+"-notes")
	checkDir = filepath.Join(base, name+"-checks")
	for _, d := range []string{projDir, readDir, checkDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(projDir, "main.go"), []byte(codingMainBaseline), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(readDir, "guide.txt"), []byte("only edit main.go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkDir, "check.txt"), []byte("synthetic verifier checks\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return projDir, readDir, checkDir
}

// newPrivateTempDir 创建显式 0700 的真实私有目录，不依赖进程 umask。
func newPrivateTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(t.TempDir(), "private-")
	if err != nil {
		t.Fatalf("mkdtemp private dir: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod private dir 0700: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat private dir: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("private dir must be real 0700 directory: %s %v", dir, info.Mode().Perm())
	}
	return dir
}

func newCodingBindingRuntime(t *testing.T, rtDir string, ver *codingStoreVerifier, exec *syntheticCodingExecutor) *taskruntime.Runtime {
	t.Helper()
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		t.Fatalf("mkdir rtDir: %v", err)
	}
	if err := os.Chmod(rtDir, 0o700); err != nil {
		t.Fatalf("chmod rtDir: %v", err)
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:      rtDir,
		Executor: exec,
		Preparer: ver,
		Verifier: ver,
		CodingSOP: &taskruntime.CodingSOPConfig{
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
		t.Fatalf("taskruntime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	return rt
}

func defaultGoalsStartDraft() uiprotocol.GoalStartDraft {
	return uiprotocol.GoalStartDraft{
		Title:       "修复库存边界判定",
		Objective:   "当库存小于 5 时返回 low，其余返回 ok",
		Constraints: []string{"仅修改 main.go"},
		Acceptance:  []string{"独立验收通过"},
	}
}

func assertEmptyStateDir(t *testing.T, stateDir string) {
	t.Helper()
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatalf("read stateDir %s: %v", stateDir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("失败路径不得写入任何状态文件，实际出现：%v", names)
	}
}

func assertTaskCount(t *testing.T, rt *taskruntime.Runtime, want int) {
	t.Helper()
	items, err := rt.List(context.Background(), 50)
	if err != nil {
		t.Fatalf("rt.List: %v", err)
	}
	if len(items) != want {
		t.Fatalf("任务数量 = %d, want %d", len(items), want)
	}
}

func TestGoalsStartBindingRejectsUnknownAndInvalidWithoutSideEffects(t *testing.T) {
	dirA, readA, checkA := makeCodingNamedProject(t, "gs-bind-a", "demo")
	dirB, readB, checkB := makeCodingNamedProject(t, "gs-bind-b", "demo")
	checkUnbound := t.TempDir()
	wsRoot := t.TempDir()
	stateDir := t.TempDir()
	rtDir := t.TempDir()
	verStore := newCodingStoreVerifier(t, newPrivateTempDir(t))
	exec := &syntheticCodingExecutor{onExecute: writeFixedMain}
	rt := newCodingBindingRuntime(t, rtDir, verStore, exec)

	prof := TaskProfile{
		Ref: "p1", Label: "编码档位", Agent: "codex", Model: "synthetic-model", NetworkMode: "none", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "p1", Digest: "dig-p1", Image: "img@sha256:1111", Argv: []string{"fake"}, Model: "synthetic-model"},
	}
	svc, url, cli := newBindingTestServer(t, Config{
		Workspace:      wsRoot,
		WorkspaceID:    "ws-team-fixed",
		WorkspaceLabel: "/secret/host/path/team-space",
		WorkspaceMode:  WorkspaceModeExplicit,
		StateDir:       stateDir,
		Tasks: &TasksConfig{
			Runtime: rt, Artifacts: verStore.store,
			Profiles: []TaskProfile{prof},
			Workspaces: []TaskWorkspace{
				{Ref: "demo-a", Label: "demo", Root: dirA, ReadOnly: []TaskReadRoot{{Ref: "read-a", Label: "notes-a", Path: readA}}, VerifierRefs: []string{"ver-a"}},
				{Ref: "demo-b", Label: "demo", Root: dirB, ReadOnly: []TaskReadRoot{{Ref: "read-b", Label: "notes-b", Path: readB}}, VerifierRefs: []string{"ver-b"}},
			},
			Verifiers: []TaskVerifier{
				{Ref: "ver-a", Label: "V-A", WorkspaceRefs: []string{"demo-a"}, Profile: runmodel.VerifierProfile{Ref: "ver-a", Digest: "dig-a", Argv: []string{"go", "test"}, ReadRoot: checkA, AllowedPaths: []string{"main.go"}}},
				{Ref: "ver-b", Label: "V-B", WorkspaceRefs: []string{"demo-b"}, Profile: runmodel.VerifierProfile{Ref: "ver-b", Digest: "dig-b", Argv: []string{"go", "test"}, ReadRoot: checkB, AllowedPaths: []string{"main.go"}}},
				{Ref: "ver-unbound", Label: "V-Unbound", Profile: runmodel.VerifierProfile{Ref: "ver-unbound", Digest: "dig-u", Argv: []string{"go", "test"}, ReadRoot: checkUnbound, AllowedPaths: []string{"main.go"}}},
			},
		},
	})
	ctx := context.Background()
	inst := svc.InstanceID()
	opts := callOK[uiprotocol.TasksOptionsOut](t, cli, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})

	baseArgs := func(cmdID string) uiprotocol.GoalsStartArgs {
		return uiprotocol.GoalsStartArgs{
			CommandID:                 cmdID,
			ExpectedBackendInstanceID: inst,
			ExpectedWorkspaceID:       "ws-team-fixed",
			ExpectedConfigRevision:    opts.ConfigRevision,
			Confirmed:                 true,
			TopicTitle:                "不应创建的议题",
			Draft:                     defaultGoalsStartDraft(),
			SuiteID:                   uiprotocol.SuiteCodingID,
			SuiteRevision:             uiprotocol.SuiteCodingRevision,
			ProfileRef:                "p1",
			WorkspaceRef:              "demo-a",
			VerifierRef:               "ver-a",
			ReadRefs:                  []string{"read-a"},
			DeadlineSeconds:           120,
		}
	}

	cases := []struct {
		name   string
		mutate func(*uiprotocol.GoalsStartArgs)
		code   string
	}{
		{
			name:   "wrong_expected_workspace_id",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.ExpectedWorkspaceID = "ws-other-space" },
			code:   uiprotocol.CodeRegistrationChanged,
		},
		{
			name:   "invalid_expected_workspace_id_traversal",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.ExpectedWorkspaceID = "../escape" },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name:   "invalid_expected_workspace_id_blank",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.ExpectedWorkspaceID = "   " },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name:   "stale_expected_config_revision",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.ExpectedConfigRevision = "cfg-stale-0000" },
			code:   uiprotocol.CodeRegistrationChanged,
		},
		{
			name:   "blank_expected_config_revision",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.ExpectedConfigRevision = "   " },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name: "stale_config_rev_beats_missing_profile",
			mutate: func(a *uiprotocol.GoalsStartArgs) {
				a.ExpectedConfigRevision = "cfg-stale-0000"
				a.ProfileRef = "p-removed"
			},
			code: uiprotocol.CodeRegistrationChanged,
		},
		{
			name:   "mismatched_workspace_a_verifier_b",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.WorkspaceRef, a.VerifierRef = "demo-a", "ver-b" },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name: "mismatched_workspace_b_verifier_a",
			mutate: func(a *uiprotocol.GoalsStartArgs) {
				a.WorkspaceRef, a.VerifierRef, a.ReadRefs = "demo-b", "ver-a", []string{"read-b"}
			},
			code: uiprotocol.CodeInvalidArgument,
		},
		{
			name:   "unbound_verifier",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.WorkspaceRef, a.VerifierRef = "demo-a", "ver-unbound" },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name:   "unknown_workspace_ref",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.WorkspaceRef = "demo-unknown" },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name:   "unknown_verifier_ref",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.VerifierRef = "ver-unknown" },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name:   "cross_project_read_ref",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.ReadRefs = []string{"read-b"} },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name:   "duplicate_read_ref",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.ReadRefs = []string{"read-a", "read-a"} },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name:   "unknown_read_ref",
			mutate: func(a *uiprotocol.GoalsStartArgs) { a.ReadRefs = []string{"read-missing"} },
			code:   uiprotocol.CodeInvalidArgument,
		},
		{
			name: "customer_service_with_stale_config_revision",
			mutate: func(a *uiprotocol.GoalsStartArgs) {
				a.SuiteID = uiprotocol.SuiteCustomerServiceID
				a.SuiteRevision = uiprotocol.SuiteCustomerServiceRev
				a.ExpectedConfigRevision = "cfg-stale-cs"
				a.ProfileRef, a.WorkspaceRef, a.VerifierRef, a.ReadRefs, a.DeadlineSeconds = "", "", "", nil, 0
			},
			code: uiprotocol.CodeRegistrationChanged,
		},
	}

	for _, tc := range cases {
		t.Run("fresh_"+tc.name, func(t *testing.T) {
			args := baseArgs("cmd-" + tc.name)
			tc.mutate(&args)
			ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args)
			if ue.Code != tc.code {
				t.Fatalf("%s: got %+v, want %s", tc.name, ue, tc.code)
			}
			assertEmptyStateDir(t, stateDir)
			assertTaskCount(t, rt, 0)
			if execs, _ := exec.counts(); execs != 0 {
				t.Fatalf("%s 不得触发执行，实际 execCalls=%d", tc.name, execs)
			}
		})
	}

	// 旧修订客户端（未带 Teda-UI-Revision: 2）同样被拦截且无任何磁盘副作用。
	status, rawLeg := postRawRevision(t, url, uiprotocol.FuncGoalsStart,
		`{"api_version":"1","request_id":"leg-gs-1","command_id":"cmd-leg-1","expected_backend_instance_id":"`+inst+`","confirmed":true,"topic_title":"不应创建","draft":{"title":"t","objective":"o"},"suite_id":"teda/coding","suite_revision":"1","profile_ref":"p1","workspace_ref":"demo-a","verifier_ref":"ver-a"}`,
		chatTestToken)
	if status == http.StatusOK || rawProblemCode(t, rawLeg) == "" {
		t.Fatalf("旧修订客户端调用 ui.goals.start 应被拒绝：status=%d raw=%s", status, rawLeg)
	}
	assertEmptyStateDir(t, stateDir)
	assertTaskCount(t, rt, 0)

	// 启动已有目标模式下：非法组合/身份/配置修订不得修改已有目标簿，也不得创建启动回执。
	tOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "exist-t1", Action: uiprotocol.BoardActionCreateTopic, Title: "既有议题",
	})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	draft := defaultGoalsStartDraft()
	gOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "exist-g1", Action: uiprotocol.BoardActionCreateGoal, TopicID: tOut.Topics[0].ID,
		Title: draft.Title, Objective: draft.Objective, Constraints: draft.Constraints, Acceptance: draft.Acceptance,
		SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision,
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	goalID, goalRev := gOut.Goals[0].ID, gOut.Goals[0].Revision

	goalbookPath := filepath.Join(stateDir, "ws-team-fixed", "goalbook.json")
	receiptPath := filepath.Join(stateDir, "ws-team-fixed", goalStartReceiptFileName)
	rawBefore, err := os.ReadFile(goalbookPath)
	if err != nil {
		t.Fatalf("read goalbook before: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*uiprotocol.GoalsStartArgs)
		code   string
	}{
		{"wrong_ws_id", func(a *uiprotocol.GoalsStartArgs) { a.ExpectedWorkspaceID = "ws-other" }, uiprotocol.CodeRegistrationChanged},
		{"stale_cfg_rev", func(a *uiprotocol.GoalsStartArgs) { a.ExpectedConfigRevision = "cfg-stale" }, uiprotocol.CodeRegistrationChanged},
		{"mismatched_ver", func(a *uiprotocol.GoalsStartArgs) { a.VerifierRef = "ver-b" }, uiprotocol.CodeInvalidArgument},
		{"unbound_ver", func(a *uiprotocol.GoalsStartArgs) { a.VerifierRef = "ver-unbound" }, uiprotocol.CodeInvalidArgument},
		{"cross_read_ref", func(a *uiprotocol.GoalsStartArgs) { a.ReadRefs = []string{"read-b"} }, uiprotocol.CodeInvalidArgument},
	} {
		args := baseArgs("cmd-exist-" + tc.name)
		args.TopicTitle = ""
		args.GoalID = goalID
		args.ExpectedGoalRevision = goalRev
		tc.mutate(&args)
		ue := callErr(t, cli, uiprotocol.FuncGoalsStart, args)
		if ue.Code != tc.code {
			t.Fatalf("existing goal %s: got %+v, want %s", tc.name, ue, tc.code)
		}
		if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
			t.Fatalf("existing goal %s 失败后不得写入启动回执：%v", tc.name, err)
		}
		rawAfter, err := os.ReadFile(goalbookPath)
		if err != nil {
			t.Fatalf("read goalbook after: %v", err)
		}
		if !bytes.Equal(rawBefore, rawAfter) {
			t.Fatalf("existing goal %s 失败后不得改动 goalbook.json", tc.name)
		}
		assertTaskCount(t, rt, 0)
	}
}

func TestGoalsStartAllowedCombinationCommitReplayAndReorder(t *testing.T) {
	dirA, readA, checkA := makeCodingNamedProject(t, "gs-ok-a", "demo")
	dirB, readB, checkB := makeCodingNamedProject(t, "gs-ok-b", "demo")
	wsRoot := t.TempDir()
	stateDir := t.TempDir()
	rtDir := t.TempDir()
	verStore := newCodingStoreVerifier(t, newPrivateTempDir(t))
	exec := &syntheticCodingExecutor{onExecute: writeFixedMain}

	wsA := TaskWorkspace{
		Ref: "demo-a", Label: "demo", Root: dirA,
		ReadOnly:     []TaskReadRoot{{Ref: "read-a", Label: readA, Path: readA}},
		VerifierRefs: []string{"ver-a"},
	}
	wsB := TaskWorkspace{
		Ref: "demo-b", Label: "demo", Root: dirB,
		ReadOnly:     []TaskReadRoot{{Ref: "read-b", Label: readB, Path: readB}},
		VerifierRefs: []string{"ver-b"},
	}
	verA := TaskVerifier{
		Ref: "ver-a", Label: checkA, WorkspaceRefs: []string{"demo-a"},
		Profile: runmodel.VerifierProfile{Ref: "ver-a", Digest: "dig-a", Argv: []string{"go", "test"}, ReadRoot: checkA, AllowedPaths: []string{"main.go"}},
	}
	verB := TaskVerifier{
		Ref: "ver-b", Label: checkB, WorkspaceRefs: []string{"demo-b"},
		Profile: runmodel.VerifierProfile{Ref: "ver-b", Digest: "dig-b", Argv: []string{"go", "test"}, ReadRoot: checkB, AllowedPaths: []string{"main.go"}},
	}
	prof := TaskProfile{
		Ref: "p1", Label: "编码档位", Agent: "codex", Model: "synthetic-model", NetworkMode: "none", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "p1", Digest: "dig-p1", Image: "img@sha256:1111", Argv: []string{"fake"}, Model: "synthetic-model"},
	}

	makeCfg := func(rt *taskruntime.Runtime, workspaces []TaskWorkspace, verifiers []TaskVerifier) Config {
		return Config{
			Workspace:      wsRoot,
			WorkspaceID:    "ws-team-fixed",
			WorkspaceLabel: "/secret/host/path/team-space",
			WorkspaceMode:  WorkspaceModeExplicit,
			StateDir:       stateDir,
			Tasks: &TasksConfig{
				Runtime: rt, Artifacts: verStore.store,
				Profiles: []TaskProfile{prof}, Workspaces: workspaces, Verifiers: verifiers,
			},
		}
	}

	ctx := context.Background()
	rt1 := newCodingBindingRuntime(t, rtDir, verStore, exec)
	svc1, _, cli1 := newBindingTestServer(t, makeCfg(rt1, []TaskWorkspace{wsA, wsB}, []TaskVerifier{verA, verB}))

	opts1 := callOK[uiprotocol.TasksOptionsOut](t, cli1, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})
	if opts1.Workspace == nil || opts1.Workspace.WorkspaceID != "ws-team-fixed" || opts1.ConfigRevision == "" || len(opts1.Combinations) != 2 {
		t.Fatalf("options 异常：%+v", opts1)
	}

	startArgsA := uiprotocol.GoalsStartArgs{
		CommandID:                 "cmd-start-a1",
		ExpectedBackendInstanceID: svc1.InstanceID(),
		ExpectedWorkspaceID:       opts1.Workspace.WorkspaceID,
		ExpectedConfigRevision:    opts1.ConfigRevision,
		Confirmed:                 true,
		TopicTitle:                "库存工程A议题",
		Draft:                     defaultGoalsStartDraft(),
		SuiteID:                   uiprotocol.SuiteCodingID,
		SuiteRevision:             uiprotocol.SuiteCodingRevision,
		ProfileRef:                "p1",
		WorkspaceRef:              "demo-a",
		VerifierRef:               "ver-a",
		ReadRefs:                  []string{"read-a"},
		DeadlineSeconds:           120,
	}
	started := callOK[uiprotocol.GoalsStartOut](t, cli1, uiprotocol.FuncGoalsStart, startArgsA)
	if started.Replayed || !started.TopicCreated || !started.GoalCreated || started.TaskID == "" || started.Task == nil {
		t.Fatalf("合法组合启动输出异常：%+v", started)
	}
	if started.Workspace == nil || started.Workspace.WorkspaceID != "ws-team-fixed" || started.Workspace.Label != "team-space" || started.ConfigRevision != opts1.ConfigRevision {
		t.Fatalf("输出工作空间身份或配置修订异常：%+v", started)
	}
	if started.Task.WorkspaceRef != "demo-a" || started.Task.WorkspaceLabel != "demo (demo-a)" || started.Task.VerifierRef != "ver-a" {
		t.Fatalf("任务归属异常：%+v", started.Task)
	}
	rawStarted, _ := json.Marshal(started)
	for _, secret := range []string{dirA, dirB, readA, readB, checkA, checkB, "/secret/host/path", wsRoot, stateDir} {
		if strings.Contains(string(rawStarted), secret) {
			t.Fatalf("GoalsStartOut 泄露了宿主路径 %q：%s", secret, rawStarted)
		}
	}

	// 推进到待审批 -> 放行 -> 验证完成，确认走真实编码套件 DAG 且原工程未被改写。
	waiting := waitCodingTaskState(t, cli1, started.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0
	})
	if len(waiting.Pending) != 1 {
		t.Fatalf("期望 1 项待审批，实际 %+v", waiting.Pending)
	}
	p := waiting.Pending[0]
	callOK[uiprotocol.TaskDetailOut](t, cli1, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		ExpectedBackendInstanceID: svc1.InstanceID(),
		CommandID:                 "cmd-approve-a1",
		TaskID:                    started.TaskID,
		Run:                       p.Run,
		GrantEpoch:                p.GrantEpoch,
		PermissionRef:             p.PermissionRef,
		OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision:          waiting.Revision,
	})
	done := waitCodingTaskState(t, cli1, started.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageSucceeded)
	})
	if done.WorkspaceRef != "demo-a" || done.VerifierRef != "ver-a" {
		t.Fatalf("完成后任务归属异常：%+v", done)
	}
	origMain, err := os.ReadFile(filepath.Join(dirA, "main.go"))
	if err != nil || string(origMain) != codingMainBaseline {
		t.Fatalf("原工程文件不得被回写：err=%v content=%q", err, string(origMain))
	}

	// 同参数重放必须幂等且不新增 Topic/Goal/Task。
	replayed := callOK[uiprotocol.GoalsStartOut](t, cli1, uiprotocol.FuncGoalsStart, startArgsA)
	if !replayed.Replayed || replayed.TopicID != started.TopicID || replayed.GoalID != started.GoalID || replayed.TaskID != started.TaskID ||
		replayed.ConfigRevision != opts1.ConfigRevision || replayed.Workspace == nil || replayed.Workspace.WorkspaceID != "ws-team-fixed" {
		t.Fatalf("同参数重放不符：got=%+v want=%+v", replayed, started)
	}
	assertTaskCount(t, rt1, 1)

	// 同一 command_id 去掉或篡改确认参数（expected_config_revision / expected_workspace_id）必须冲突拒绝。
	omitRev := startArgsA
	omitRev.ExpectedConfigRevision = ""
	if ue := callErr(t, cli1, uiprotocol.FuncGoalsStart, omitRev); ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("省略 expected_config_revision 重放应报 Conflict，得到 %+v", ue)
	}
	omitWS := startArgsA
	omitWS.ExpectedWorkspaceID = ""
	if ue := callErr(t, cli1, uiprotocol.FuncGoalsStart, omitWS); ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("省略 expected_workspace_id 重放应报 Conflict，得到 %+v", ue)
	}
	assertTaskCount(t, rt1, 1)

	_ = rt1.Close(ctx)

	// 交换两个同名工程与验收器登记顺序重启后：配置修订稳定、原 command_id 重放成功、且可按 B 组合新开目标。
	rt2 := newCodingBindingRuntime(t, rtDir, verStore, exec)
	svc2, _, cli2 := newBindingTestServer(t, makeCfg(rt2, []TaskWorkspace{wsB, wsA}, []TaskVerifier{verB, verA}))
	opts2 := callOK[uiprotocol.TasksOptionsOut](t, cli2, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})
	if opts2.ConfigRevision != opts1.ConfigRevision {
		t.Fatalf("重排数组顺序不应改变配置修订：before=%q after=%q", opts1.ConfigRevision, opts2.ConfigRevision)
	}

	replayAfterReorder := startArgsA
	replayAfterReorder.ExpectedBackendInstanceID = svc2.InstanceID()
	replayed2 := callOK[uiprotocol.GoalsStartOut](t, cli2, uiprotocol.FuncGoalsStart, replayAfterReorder)
	if !replayed2.Replayed || replayed2.TopicID != started.TopicID || replayed2.GoalID != started.GoalID || replayed2.TaskID != started.TaskID ||
		replayed2.Task == nil || replayed2.Task.WorkspaceRef != "demo-a" || replayed2.Task.WorkspaceLabel != "demo (demo-a)" || replayed2.Task.VerifierRef != "ver-a" {
		t.Fatalf("重排重启后重放归属异常：%+v", replayed2)
	}

	// 以工程 B + 验收器 B + read-b 发起新目标，确认归属 B 且不与 A 串扰。
	startArgsB := uiprotocol.GoalsStartArgs{
		CommandID:                 "cmd-start-b1",
		ExpectedBackendInstanceID: svc2.InstanceID(),
		ExpectedWorkspaceID:       opts2.Workspace.WorkspaceID,
		ExpectedConfigRevision:    opts2.ConfigRevision,
		Confirmed:                 true,
		TopicTitle:                "库存工程B议题",
		Draft:                     defaultGoalsStartDraft(),
		SuiteID:                   uiprotocol.SuiteCodingID,
		SuiteRevision:             uiprotocol.SuiteCodingRevision,
		ProfileRef:                "p1",
		WorkspaceRef:              "demo-b",
		VerifierRef:               "ver-b",
		ReadRefs:                  []string{"read-b"},
		DeadlineSeconds:           120,
	}
	startedB := callOK[uiprotocol.GoalsStartOut](t, cli2, uiprotocol.FuncGoalsStart, startArgsB)
	if startedB.Replayed || startedB.Task == nil || startedB.Task.WorkspaceRef != "demo-b" || startedB.Task.WorkspaceLabel != "demo (demo-b)" || startedB.Task.VerifierRef != "ver-b" {
		t.Fatalf("重排后工程 B 启动归属异常：%+v", startedB)
	}
	waitingB := waitCodingTaskState(t, cli2, startedB.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0
	})
	callOK[uiprotocol.TaskDetailOut](t, cli2, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{
		ExpectedBackendInstanceID: svc2.InstanceID(),
		CommandID:                 "cmd-cancel-b1",
		TaskID:                    startedB.TaskID,
		ExpectedRevision:          waitingB.Revision,
	})
	waitStage(t, cli2, startedB.TaskID, string(taskruntime.StageCanceled))

	board2, err := cli2.BoardGet(ctx, uiprotocol.BoardGetArgs{})
	if err != nil {
		t.Fatalf("board get: %v", err)
	}
	if len(board2.Topics) != 2 || len(board2.Goals) != 2 {
		t.Fatalf("应有 2 个议题与 2 个目标：%+v", board2)
	}
}

func TestGoalsStartConfigAndRootChangeBlocksCommitReplayAndResume(t *testing.T) {
	dirA1, _, checkA := makeCodingNamedProject(t, "gs-root-a1", "demo")
	dirA2, _, _ := makeCodingNamedProject(t, "gs-root-a2", "demo")
	dirB, _, checkB := makeCodingNamedProject(t, "gs-root-b", "other")
	wsRoot := t.TempDir()
	stateDir := t.TempDir()
	rtDir := t.TempDir()
	verStore := newCodingStoreVerifier(t, newPrivateTempDir(t))
	exec := &syntheticCodingExecutor{onExecute: writeFixedMain}

	prof := TaskProfile{
		Ref: "p1", Label: "编码档位", Agent: "codex", Model: "synthetic-model", NetworkMode: "none", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "p1", Digest: "dig-p1", Image: "img@sha256:1111", Argv: []string{"fake"}, Model: "synthetic-model"},
	}
	verA := TaskVerifier{
		Ref: "ver-a", Label: "V-A", WorkspaceRefs: []string{"demo-a"},
		Profile: runmodel.VerifierProfile{Ref: "ver-a", Digest: "dig-a", Argv: []string{"go", "test"}, ReadRoot: checkA, AllowedPaths: []string{"main.go"}},
	}
	verB := TaskVerifier{
		Ref: "ver-b", Label: "V-B", WorkspaceRefs: []string{"demo-b"},
		Profile: runmodel.VerifierProfile{Ref: "ver-b", Digest: "dig-b", Argv: []string{"go", "test"}, ReadRoot: checkB, AllowedPaths: []string{"main.go"}},
	}

	ctx := context.Background()
	rt1 := newCodingBindingRuntime(t, rtDir, verStore, exec)
	svc1, _, cli1 := newBindingTestServer(t, Config{
		Workspace: wsRoot, WorkspaceID: "ws-root-gs", WorkspaceMode: WorkspaceModeExplicit, StateDir: stateDir,
		Tasks: &TasksConfig{
			Runtime: rt1, Artifacts: verStore.store,
			Profiles:   []TaskProfile{prof},
			Workspaces: []TaskWorkspace{{Ref: "demo-a", Label: "demo", Root: dirA1, VerifierRefs: []string{"ver-a"}}, {Ref: "demo-b", Label: "other", Root: dirB, VerifierRefs: []string{"ver-b"}}},
			Verifiers:  []TaskVerifier{verA, verB},
		},
	})
	opts1 := callOK[uiprotocol.TasksOptionsOut](t, cli1, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})

	// (a) 带 expected_config_revision 完成一次启动并取消到终态。
	pinnedArgs := uiprotocol.GoalsStartArgs{
		CommandID: "cmd-pinned", ExpectedBackendInstanceID: svc1.InstanceID(),
		ExpectedWorkspaceID: "ws-root-gs", ExpectedConfigRevision: opts1.ConfigRevision, Confirmed: true,
		TopicTitle: "固定版次议题", Draft: defaultGoalsStartDraft(),
		SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision,
		ProfileRef: "p1", WorkspaceRef: "demo-a", VerifierRef: "ver-a", DeadlineSeconds: 120,
	}
	outPinned := callOK[uiprotocol.GoalsStartOut](t, cli1, uiprotocol.FuncGoalsStart, pinnedArgs)
	waitPinned := waitCodingTaskState(t, cli1, outPinned.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0
	})
	callOK[uiprotocol.TaskDetailOut](t, cli1, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{
		ExpectedBackendInstanceID: svc1.InstanceID(), CommandID: "cancel-pinned",
		TaskID: outPinned.TaskID, ExpectedRevision: waitPinned.Revision,
	})
	waitStage(t, cli1, outPinned.TaskID, string(taskruntime.StageCanceled))

	// (b) 不带 expected_config_revision 完成一次启动并取消到终态。
	unpinnedArgs := uiprotocol.GoalsStartArgs{
		CommandID: "cmd-unpinned", ExpectedBackendInstanceID: svc1.InstanceID(),
		Confirmed: true, TopicTitle: "未钉版次议题", Draft: defaultGoalsStartDraft(),
		SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision,
		ProfileRef: "p1", WorkspaceRef: "demo-a", VerifierRef: "ver-a", DeadlineSeconds: 120,
	}
	outUnpinned := callOK[uiprotocol.GoalsStartOut](t, cli1, uiprotocol.FuncGoalsStart, unpinnedArgs)
	waitUnpinned := waitCodingTaskState(t, cli1, outUnpinned.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0
	})
	callOK[uiprotocol.TaskDetailOut](t, cli1, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{
		ExpectedBackendInstanceID: svc1.InstanceID(), CommandID: "cancel-unpinned",
		TaskID: outUnpinned.TaskID, ExpectedRevision: waitUnpinned.Revision,
	})
	waitStage(t, cli1, outUnpinned.TaskID, string(taskruntime.StageCanceled))

	// (c) 注入提交任务前中断，留下未完成回执。
	interruptedArgs := uiprotocol.GoalsStartArgs{
		CommandID: "cmd-interrupted", ExpectedBackendInstanceID: svc1.InstanceID(),
		Confirmed: true, TopicTitle: "中断恢复议题", Draft: defaultGoalsStartDraft(),
		SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision,
		ProfileRef: "p1", WorkspaceRef: "demo-a", VerifierRef: "ver-a", DeadlineSeconds: 120,
	}
	setTestGoalStartHook(&goalStartTestHook{
		beforeTaskSubmit: func(_, _, _ string) error { return errors.New("simulated disconnect") },
	})
	if ue := callErr(t, cli1, uiprotocol.FuncGoalsStart, interruptedArgs); ue.Code != uiprotocol.CodeDependencyUnavailable {
		setTestGoalStartHook(nil)
		t.Fatalf("注入中断应返回 DependencyUnavailable，得到 %+v", ue)
	}
	setTestGoalStartHook(nil)
	assertTaskCount(t, rt1, 2)
	_ = rt1.Close(ctx)

	// 重启服务 2：demo-a 根路径从 dirA1 变为 dirA2。
	rt2 := newCodingBindingRuntime(t, rtDir, verStore, exec)
	svc2, _, cli2 := newBindingTestServer(t, Config{
		Workspace: wsRoot, WorkspaceID: "ws-root-gs", WorkspaceMode: WorkspaceModeExplicit, StateDir: stateDir,
		Tasks: &TasksConfig{
			Runtime: rt2, Artifacts: verStore.store,
			Profiles:   []TaskProfile{prof},
			Workspaces: []TaskWorkspace{{Ref: "demo-a", Label: "demo", Root: dirA2, VerifierRefs: []string{"ver-a"}}, {Ref: "demo-b", Label: "other", Root: dirB, VerifierRefs: []string{"ver-b"}}},
			Verifiers:  []TaskVerifier{verA, verB},
		},
	})
	opts2 := callOK[uiprotocol.TasksOptionsOut](t, cli2, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})
	if opts2.ConfigRevision == opts1.ConfigRevision {
		t.Fatalf("工程根路径变化必须改变 config_revision：%q", opts2.ConfigRevision)
	}

	goalbookPath := filepath.Join(stateDir, "ws-root-gs", "goalbook.json")
	receiptPath := filepath.Join(stateDir, "ws-root-gs", goalStartReceiptFileName)
	gbBefore, err := os.ReadFile(goalbookPath)
	if err != nil {
		t.Fatal(err)
	}
	rcBefore, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 新请求携带旧 config_revision -> RegistrationChanged，且零副作用。
	staleFresh := pinnedArgs
	staleFresh.CommandID = "cmd-fresh-stale-root"
	staleFresh.ExpectedBackendInstanceID = svc2.InstanceID()
	if ue := callErr(t, cli2, uiprotocol.FuncGoalsStart, staleFresh); ue.Code != uiprotocol.CodeRegistrationChanged {
		t.Fatalf("旧 config_revision 新提交应报 RegistrationChanged，得到 %+v", ue)
	}

	// 2. 重放 cmd-pinned（旧 config_revision）-> RegistrationChanged。
	replayPinnedOld := pinnedArgs
	replayPinnedOld.ExpectedBackendInstanceID = svc2.InstanceID()
	if ue := callErr(t, cli2, uiprotocol.FuncGoalsStart, replayPinnedOld); ue.Code != uiprotocol.CodeRegistrationChanged {
		t.Fatalf("根变化后用旧 config_revision 重放应报 RegistrationChanged，得到 %+v", ue)
	}

	// 3. 重放 cmd-pinned（换成新 config_revision）-> Conflict（指纹不匹配）。
	replayPinnedNew := pinnedArgs
	replayPinnedNew.ExpectedBackendInstanceID = svc2.InstanceID()
	replayPinnedNew.ExpectedConfigRevision = opts2.ConfigRevision
	if ue := callErr(t, cli2, uiprotocol.FuncGoalsStart, replayPinnedNew); ue.Code != uiprotocol.CodeConflict {
		t.Fatalf("换新 config_revision 复用旧 command_id 应报 Conflict，得到 %+v", ue)
	}

	// 4. 重放未钉版次的 cmd-unpinned -> RegistrationChanged（guardRegistration/workspaceForRoot 拦截）。
	replayUnpinned := unpinnedArgs
	replayUnpinned.ExpectedBackendInstanceID = svc2.InstanceID()
	if ue := callErr(t, cli2, uiprotocol.FuncGoalsStart, replayUnpinned); ue.Code != uiprotocol.CodeRegistrationChanged {
		t.Fatalf("根变化后重放未钉版次命令应报 RegistrationChanged，得到 %+v", ue)
	}

	// 5. 续接未完成回执 cmd-interrupted -> RegistrationChanged，不得静默向新根 dirA2 提交任务。
	resumeInterrupted := interruptedArgs
	resumeInterrupted.ExpectedBackendInstanceID = svc2.InstanceID()
	if ue := callErr(t, cli2, uiprotocol.FuncGoalsStart, resumeInterrupted); ue.Code != uiprotocol.CodeRegistrationChanged {
		t.Fatalf("根变化后续接未完成启动应报 RegistrationChanged，得到 %+v", ue)
	}

	gbAfter, _ := os.ReadFile(goalbookPath)
	rcAfter, _ := os.ReadFile(receiptPath)
	if !bytes.Equal(gbBefore, gbAfter) || !bytes.Equal(rcBefore, rcAfter) {
		t.Fatal("配置/根变化被拒的所有请求均不得改动目标簿或启动回执")
	}
	assertTaskCount(t, rt2, 2)
	_ = rt2.Close(ctx)

	// 重启服务 3：根路径不变，但 ver-a 改绑到 demo-b（与 demo-a 解绑）。
	rt3 := newCodingBindingRuntime(t, rtDir, verStore, exec)
	svc3, _, cli3 := newBindingTestServer(t, Config{
		Workspace: wsRoot, WorkspaceID: "ws-root-gs", WorkspaceMode: WorkspaceModeExplicit, StateDir: stateDir,
		Tasks: &TasksConfig{
			Runtime: rt3, Artifacts: verStore.store,
			Profiles:   []TaskProfile{prof},
			Workspaces: []TaskWorkspace{{Ref: "demo-a", Label: "demo", Root: dirA1}, {Ref: "demo-b", Label: "other", Root: dirB, VerifierRefs: []string{"ver-a", "ver-b"}}},
			Verifiers:  []TaskVerifier{{Ref: "ver-a", Label: "V-A", WorkspaceRefs: []string{"demo-b"}, Profile: verA.Profile}, verB},
		},
	})
	freshRebound := unpinnedArgs
	freshRebound.CommandID = "cmd-after-rebind"
	freshRebound.ExpectedBackendInstanceID = svc3.InstanceID()
	if ue := callErr(t, cli3, uiprotocol.FuncGoalsStart, freshRebound); ue.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("验收器解绑后新提交应报 InvalidArgument，得到 %+v", ue)
	}
	replayRebound := unpinnedArgs
	replayRebound.ExpectedBackendInstanceID = svc3.InstanceID()
	if ue := callErr(t, cli3, uiprotocol.FuncGoalsStart, replayRebound); ue.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("验收器解绑后重放应报 InvalidArgument，得到 %+v", ue)
	}
	gbAfter3, _ := os.ReadFile(goalbookPath)
	rcAfter3, _ := os.ReadFile(receiptPath)
	if !bytes.Equal(gbBefore, gbAfter3) || !bytes.Equal(rcBefore, rcAfter3) {
		t.Fatal("验收器解绑被拒不得改动目标簿或启动回执")
	}
	assertTaskCount(t, rt3, 2)
}

func TestGoalsStartZeroCodingProjectsInterceptsWithoutSideEffects(t *testing.T) {
	wsRoot := t.TempDir()
	stateDir := t.TempDir()
	rtDir := t.TempDir()
	verStore := newCodingStoreVerifier(t, newPrivateTempDir(t))
	exec := &syntheticCodingExecutor{onExecute: writeFixedMain}
	rt := newCodingBindingRuntime(t, rtDir, verStore, exec)

	prof := TaskProfile{
		Ref: "p1", Label: "编码档位", Agent: "codex", Model: "synthetic-model", NetworkMode: "none", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "p1", Digest: "dig-p1", Image: "img@sha256:1111", Argv: []string{"fake"}, Model: "synthetic-model"},
	}
	wsID := workspaceIDForPath(wsRoot)
	svc, _, cli := newBindingTestServer(t, Config{
		Workspace:      wsRoot,
		WorkspaceID:    wsID,
		WorkspaceLabel: "cs-only",
		WorkspaceMode:  WorkspaceModeDefaultIsolated,
		StateDir:       stateDir,
		Tasks: &TasksConfig{
			Runtime: rt, Artifacts: verStore.store,
			Profiles: []TaskProfile{prof},
		},
	})
	opts := callOK[uiprotocol.TasksOptionsOut](t, cli, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})
	if opts.Workspace == nil || opts.Workspace.ProjectCount != 0 || len(opts.Combinations) != 0 {
		t.Fatalf("零工程配置选项异常：%+v", opts)
	}

	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, uiprotocol.GoalsStartArgs{
		CommandID:                 "cmd-zero-1",
		ExpectedBackendInstanceID: svc.InstanceID(),
		ExpectedWorkspaceID:       wsID,
		ExpectedConfigRevision:    opts.ConfigRevision,
		Confirmed:                 true,
		TopicTitle:                "零工程编码请求",
		Draft:                     defaultGoalsStartDraft(),
		SuiteID:                   uiprotocol.SuiteCodingID,
		SuiteRevision:             uiprotocol.SuiteCodingRevision,
		ProfileRef:                "p1",
		WorkspaceRef:              "demo-a",
		VerifierRef:               "ver-a",
		DeadlineSeconds:           120,
	}); ue.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("零编码工程提交编码目标应报 InvalidArgument，得到 %+v", ue)
	}
	if ue := callErr(t, cli, uiprotocol.FuncGoalsStart, uiprotocol.GoalsStartArgs{
		CommandID:                 "cmd-zero-stale",
		ExpectedBackendInstanceID: svc.InstanceID(),
		ExpectedWorkspaceID:       wsID,
		ExpectedConfigRevision:    "cfg-stale",
		Confirmed:                 true,
		TopicTitle:                "零工程旧版次",
		Draft:                     defaultGoalsStartDraft(),
		SuiteID:                   uiprotocol.SuiteCodingID,
		SuiteRevision:             uiprotocol.SuiteCodingRevision,
		ProfileRef:                "p1",
		WorkspaceRef:              "demo-a",
		VerifierRef:               "ver-a",
		DeadlineSeconds:           120,
	}); ue.Code != uiprotocol.CodeRegistrationChanged {
		t.Fatalf("零编码工程旧 config_revision 应报 RegistrationChanged，得到 %+v", ue)
	}
	assertEmptyStateDir(t, stateDir)
	assertTaskCount(t, rt, 0)
}

func TestGoalsStartBindingProtocolStrictDecodeAndDigestGuard(t *testing.T) {
	// 1. 协议严格解码：接受新增的 expected_workspace_id / expected_config_revision，拒绝未声明键。
	validRaw := `{"api_version":"1","request_id":"req-b1","command_id":"cmd-b1",` +
		`"expected_backend_instance_id":"b-1","expected_workspace_id":"ws-team-fixed",` +
		`"expected_config_revision":"cfg-0123456789abcdef01234567","confirmed":true,` +
		`"topic_title":"t","draft":{"title":"g","objective":"o"},` +
		`"suite_id":"teda/coding","suite_revision":"1","profile_ref":"p1","workspace_ref":"demo-a","verifier_ref":"ver-a"}`
	var args uiprotocol.GoalsStartArgs
	if err := uiprotocol.DecodeStrict([]byte(validRaw), &args); err != nil {
		t.Fatalf("DecodeStrict valid binding args: %v", err)
	}
	if args.ExpectedWorkspaceID != "ws-team-fixed" || args.ExpectedConfigRevision != "cfg-0123456789abcdef01234567" {
		t.Fatalf("确认参数解码不符：%+v", args)
	}
	for name, bad := range map[string]string{
		"raw_workspace_id":    `{"api_version":"1","request_id":"r1","command_id":"c1","expected_backend_instance_id":"b1","workspace_id":"ws-1","confirmed":true,"draft":{"title":"t","objective":"o"},"suite_id":"teda/coding","suite_revision":"1"}`,
		"raw_config_revision": `{"api_version":"1","request_id":"r1","command_id":"c1","expected_backend_instance_id":"b1","config_revision":"cfg-1","confirmed":true,"draft":{"title":"t","objective":"o"},"suite_id":"teda/coding","suite_revision":"1"}`,
	} {
		var dst uiprotocol.GoalsStartArgs
		if err := uiprotocol.DecodeStrict([]byte(bad), &dst); err == nil {
			t.Fatalf("未声明字段 %s 必须被严格解码拒绝", name)
		}
	}

	// 2. link_task 落盘后、回执写 Completed 前中断 -> 重排重启后可恢复不重复派发；验收器摘要变化后拒绝重放。
	dirA, readA, checkA := makeCodingNamedProject(t, "gs-dig-a", "demo")
	dirB, readB, checkB := makeCodingNamedProject(t, "gs-dig-b", "demo")
	wsRoot := t.TempDir()
	stateDir := t.TempDir()
	rtDir := t.TempDir()
	verStore := newCodingStoreVerifier(t, newPrivateTempDir(t))
	exec := &syntheticCodingExecutor{onExecute: writeFixedMain}
	ctx := context.Background()

	prof := TaskProfile{
		Ref: "p1", Label: "编码档位", Agent: "codex", Model: "synthetic-model", NetworkMode: "none", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "p1", Digest: "dig-p1", Image: "img@sha256:1111", Argv: []string{"fake"}, Model: "synthetic-model"},
	}
	wsA := TaskWorkspace{Ref: "demo-a", Label: "demo", Root: dirA, ReadOnly: []TaskReadRoot{{Ref: "read-a", Label: "notes-a", Path: readA}}, VerifierRefs: []string{"ver-a"}}
	wsB := TaskWorkspace{Ref: "demo-b", Label: "demo", Root: dirB, ReadOnly: []TaskReadRoot{{Ref: "read-b", Label: "notes-b", Path: readB}}, VerifierRefs: []string{"ver-b"}}
	verA := TaskVerifier{Ref: "ver-a", Label: "V-A", WorkspaceRefs: []string{"demo-a"}, Profile: runmodel.VerifierProfile{Ref: "ver-a", Digest: "dig-a-v1", Argv: []string{"go", "test"}, ReadRoot: checkA, AllowedPaths: []string{"main.go"}}}
	verB := TaskVerifier{Ref: "ver-b", Label: "V-B", WorkspaceRefs: []string{"demo-b"}, Profile: runmodel.VerifierProfile{Ref: "ver-b", Digest: "dig-b-v1", Argv: []string{"go", "test"}, ReadRoot: checkB, AllowedPaths: []string{"main.go"}}}

	rt1 := newCodingBindingRuntime(t, rtDir, verStore, exec)
	svc1, _, cli1 := newBindingTestServer(t, Config{
		Workspace: wsRoot, WorkspaceID: "ws-dig-test", WorkspaceMode: WorkspaceModeExplicit, StateDir: stateDir,
		Tasks: &TasksConfig{Runtime: rt1, Artifacts: verStore.store, Profiles: []TaskProfile{prof}, Workspaces: []TaskWorkspace{wsA, wsB}, Verifiers: []TaskVerifier{verA, verB}},
	})
	opts1 := callOK[uiprotocol.TasksOptionsOut](t, cli1, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})

	var createdTaskID string
	setTestGoalStartHook(&goalStartTestHook{
		beforeReceiptComplete: func(_, _, _, taskID string) error {
			createdTaskID = taskID
			return errors.New("simulated crash before receipt complete")
		},
	})
	startArgs := uiprotocol.GoalsStartArgs{
		CommandID: "cmd-link-recover", ExpectedBackendInstanceID: svc1.InstanceID(),
		ExpectedWorkspaceID: "ws-dig-test", ExpectedConfigRevision: opts1.ConfigRevision, Confirmed: true,
		TopicTitle: "回执恢复议题", Draft: defaultGoalsStartDraft(),
		SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision,
		ProfileRef: "p1", WorkspaceRef: "demo-a", VerifierRef: "ver-a", ReadRefs: []string{"read-a"}, DeadlineSeconds: 120,
	}
	if ue := callErr(t, cli1, uiprotocol.FuncGoalsStart, startArgs); ue.Code != uiprotocol.CodeDependencyUnavailable {
		setTestGoalStartHook(nil)
		t.Fatalf("期望中断返回 DependencyUnavailable，得到 %+v", ue)
	}
	setTestGoalStartHook(nil)
	if createdTaskID == "" {
		t.Fatal("期望在中断前已创建任务")
	}
	waitFirst := waitCodingTaskState(t, cli1, createdTaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) > 0
	})
	callOK[uiprotocol.TaskDetailOut](t, cli1, uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{
		ExpectedBackendInstanceID: svc1.InstanceID(), CommandID: "cancel-link-rec",
		TaskID: createdTaskID, ExpectedRevision: waitFirst.Revision,
	})
	waitStage(t, cli1, createdTaskID, string(taskruntime.StageCanceled))
	_ = rt1.Close(ctx)

	// 重排重启后沿同一 command_id 恢复：走 coding-link 回执直接恢复为 Replayed=true，不创建第二个任务。
	rt2 := newCodingBindingRuntime(t, rtDir, verStore, exec)
	svc2, _, cli2 := newBindingTestServer(t, Config{
		Workspace: wsRoot, WorkspaceID: "ws-dig-test", WorkspaceMode: WorkspaceModeExplicit, StateDir: stateDir,
		Tasks: &TasksConfig{Runtime: rt2, Artifacts: verStore.store, Profiles: []TaskProfile{prof}, Workspaces: []TaskWorkspace{wsB, wsA}, Verifiers: []TaskVerifier{verB, verA}},
	})
	recoverArgs := startArgs
	recoverArgs.ExpectedBackendInstanceID = svc2.InstanceID()
	recovered := callOK[uiprotocol.GoalsStartOut](t, cli2, uiprotocol.FuncGoalsStart, recoverArgs)
	if !recovered.Replayed || recovered.TaskID != createdTaskID || recovered.Task == nil ||
		recovered.Task.WorkspaceRef != "demo-a" || recovered.Task.VerifierRef != "ver-a" {
		t.Fatalf("重排后恢复结果异常：%+v", recovered)
	}
	assertTaskCount(t, rt2, 1)
	_ = rt2.Close(ctx)

	// 验收器摘要变化（dig-a-v1 -> dig-a-v2）：重放必须被 RegistrationChanged 拒绝。
	verAChanged := verA
	verAChanged.Profile.Digest = "dig-a-v2"
	rt3 := newCodingBindingRuntime(t, rtDir, verStore, exec)
	svc3, _, cli3 := newBindingTestServer(t, Config{
		Workspace: wsRoot, WorkspaceID: "ws-dig-test", WorkspaceMode: WorkspaceModeExplicit, StateDir: stateDir,
		Tasks: &TasksConfig{Runtime: rt3, Artifacts: verStore.store, Profiles: []TaskProfile{prof}, Workspaces: []TaskWorkspace{wsA, wsB}, Verifiers: []TaskVerifier{verAChanged, verB}},
	})
	replayAfterDigest := startArgs
	replayAfterDigest.ExpectedBackendInstanceID = svc3.InstanceID()
	if ue := callErr(t, cli3, uiprotocol.FuncGoalsStart, replayAfterDigest); ue.Code != uiprotocol.CodeRegistrationChanged {
		t.Fatalf("验收器摘要变化后重放应报 RegistrationChanged，得到 %+v", ue)
	}
	assertTaskCount(t, rt3, 1)
}
