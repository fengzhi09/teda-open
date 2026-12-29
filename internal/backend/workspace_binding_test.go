package backend

import (
	"context"
	"net/http/httptest"
	"os"
	"testing"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type revision1CapabilitiesOut struct {
	uiprotocol.Base
	Semantic          uiprotocol.SemanticCapabilities    `json:"semantic"`
	Knowledge         uiprotocol.KnowledgeCapabilities   `json:"knowledge"`
	WorkspaceLabel    string                             `json:"workspace_label"`
	Resources         []string                           `json:"resources"`
	Functions         []string                           `json:"functions"`
	InitialSourceRefs []string                           `json:"initial_source_refs"`
	Unavailable       []uiprotocol.UnavailableCapability `json:"unavailable"`
	Notes             []string                           `json:"notes"`
	Tasks             uiprotocol.TasksCapabilities       `json:"tasks"`
	Chat              uiprotocol.ChatCapabilities        `json:"chat"`
	Board             uiprotocol.BoardCapabilities       `json:"board"`
}

func newBindingTestServer(t *testing.T, cfg Config) (*Service, string, *uiclient.Client) {
	t.Helper()
	if cfg.Token == "" {
		cfg.Token = chatTestToken
	}
	svc, err := New(cfg)
	if err != nil {
		t.Fatalf("New service: %v", err)
	}
	srv := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: cfg.Token, InstanceID: svc.InstanceID()})
	if err != nil {
		srv.Close()
		svc.Close()
		t.Fatalf("New client: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		svc.Close()
	})
	return svc, srv.URL, cli
}

func newFakeTaskRuntime(t *testing.T, rtDir string, stack *fakeStack) *taskruntime.Runtime {
	t.Helper()
	if err := os.Chmod(rtDir, 0o700); err != nil {
		t.Fatalf("chmod rtDir: %v", err)
	}
	rt, err := taskruntime.New(taskruntime.Config{Dir: rtDir, Executor: stack, Preparer: stack, Verifier: stack, EventBudget: 2000})
	if err != nil {
		t.Fatalf("taskruntime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	return rt
}

func TestZeroCodingProjectsBoardCreatesCustomerServiceGoal(t *testing.T) {
	wsRoot := t.TempDir()
	stateDir := t.TempDir()
	stack := &fakeStack{verdict: runmodel.VerdictVerified}
	rt := newFakeTaskRuntime(t, t.TempDir(), stack)

	svc, _, cli := newBindingTestServer(t, Config{
		Workspace:      wsRoot,
		WorkspaceID:    workspaceIDForPath(wsRoot),
		WorkspaceLabel: "cs-only",
		WorkspaceMode:  WorkspaceModeDefaultIsolated,
		StateDir:       stateDir,
		Tasks: &TasksConfig{
			Runtime: rt, Artifacts: fakeArtifacts{stack},
		},
	})
	ctx := context.Background()

	opts := callOK[uiprotocol.TasksOptionsOut](t, cli, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{})
	if len(opts.Workspaces) != 0 || len(opts.Combinations) != 0 || opts.Workspace == nil || opts.Workspace.ProjectCount != 0 || opts.Workspace.ReadOnly {
		t.Fatalf("无编码工程时选项状态异常：%+v", opts)
	}

	// 无编码工程仍能进看板建客服目标。
	tOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cs-t1", Action: uiprotocol.BoardActionCreateTopic, Title: "售前咨询",
	})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	gOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cs-g1", Action: uiprotocol.BoardActionCreateGoal, TopicID: tOut.Topics[0].ID,
		Title: "连衣裙推荐", Objective: "预算 300 元通勤连衣裙",
		SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
	})
	if err != nil || len(gOut.Goals) != 1 || gOut.Goals[0].Suite == nil || gOut.Goals[0].Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		t.Fatalf("无编码工程应能创建客服目标：out=%+v err=%v", gOut, err)
	}

	// 提交编码任务清晰拒绝且不崩溃。
	if ue := callErr(t, cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: svc.InstanceID(), CommandID: "cs-sub-1", Goal: "fix", GoalMode: uiprotocol.TaskGoalHost,
		ProfileRef: "p1", WorkspaceRef: "demo", VerifierRef: "stock", DeadlineSeconds: 120,
	}); ue.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("无编码工程提交任务应报 InvalidArgument，得到 %+v", ue)
	}
}
