package uiclient_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestClientTaskBudgetEndToEndAndAutoInstanceBinding(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "rt-state")
	wsAuth := filepath.Join(root, "proj-auth")
	checksDir := filepath.Join(root, "checks")
	budgetPath := filepath.Join(root, "cfg", "budget.json")
	prefsPath := filepath.Join(root, "cfg", "task_budget_prefs.json")
	for _, d := range []string{stateDir, wsAuth, checksDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)
	stack := &clientUsageStack{
		onExec: func(spec runmodel.RunSpec, obs runmodel.Observer) error {
			ev := runmodel.UsageEvidence{
				Run: spec.Run, Phase: taskruntime.UsagePhaseExecute, ReceiptID: "rcpt-uiclient-tb-1",
				Provider: "synthetic-prov", RequestedModel: "req-m", ActualModel: "actual-m",
				Input:  runmodel.ReceiptTokens(300_000, "sdk.receipt"),
				Output: runmodel.ReceiptTokens(200_000, "sdk.receipt"),
				At:     now.Add(time.Second),
			}
			return obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, At: ev.At, Usage: &ev})
		},
	}

	resolver, err := backend.NewTaskUsagePricingResolverFromPath(budgetPath, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir: stateDir, Executor: stack, Preparer: stack, Verifier: stack, ResolvePricing: resolver, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	ver := runmodel.VerifierProfile{Ref: "v1", Argv: []string{"true"}, ReadRoot: checksDir, AllowedPaths: []string{"a.go"}, Digest: "ver-d"}
	prof := backend.TaskProfile{
		Ref: "p1", Label: "P1", Agent: "fake", Model: "req-m", NetworkMode: "none", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "p1", Digest: "prof-d", Image: "a@sha256:x", Argv: []string{"true"}, Model: "req-m"},
	}
	const tok = "client-tb-tok-012345"
	svc, err := backend.New(backend.Config{
		Workspace:           wsAuth,
		Token:               tok,
		BudgetSettingsPath:  budgetPath,
		TaskBudgetPrefsPath: prefsPath,
		Tasks: &backend.TasksConfig{
			Runtime:    rt,
			Artifacts:  stack,
			Profiles:   []backend.TaskProfile{prof},
			Workspaces: []backend.TaskWorkspace{{Ref: "ws-1", Label: "WS1", Root: wsAuth, VerifierRefs: []string{"v1"}}},
			Verifiers:  []backend.TaskVerifier{{Ref: "v1", Label: "V1", Profile: ver, WorkspaceRefs: []string{"ws-1"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)

	ts := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(ts.Close)

	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: tok, InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 配置参考单价（CNY：1/2 元每百万）
	var bOut uiprotocol.BudgetOut
	if err := cli.Call(ctx, uiprotocol.FuncBudgetSet, uiprotocol.BudgetSetArgs{
		ExpectedBackendInstanceID: svc.InstanceID(),
		Settings: uiprotocol.BudgetSettings{
			Model: "actual-m", Currency: "CNY", InputRate: 1_000_000, OutputRate: 2_000_000, OutputTokens: 1024,
		},
	}, &bOut); err != nil {
		t.Fatalf("ui.budget.set: %v", err)
	}

	// 1. TaskBudgetPrefsGet + TaskBudgetPrefsSet（验证客户端自动回填 ExpectedBackendInstanceID）
	prefs0, err := cli.TaskBudgetPrefsGet(ctx, uiprotocol.TaskBudgetPrefsGetArgs{})
	if err != nil || prefs0.Prefs.Enabled || !prefs0.SeparateFromSingleTurn {
		t.Fatalf("TaskBudgetPrefsGet: out=%+v err=%v", prefs0, err)
	}
	prefs1, err := cli.TaskBudgetPrefsSet(ctx, uiprotocol.TaskBudgetPrefsSetArgs{
		Prefs: uiprotocol.TaskBudgetPrefs{
			Enabled: true, CostEnabled: true, SmallAmountExempt: true, Currency: "CNY", SmallAmountLimitMicros: 500_000, Revision: prefs0.Prefs.Revision,
		},
	})
	if err != nil || !prefs1.Prefs.Enabled || prefs1.Prefs.Revision != 1 {
		t.Fatalf("TaskBudgetPrefsSet: out=%+v err=%v", prefs1, err)
	}

	// 2. 发起前预览 TaskBudgetGet
	pre, err := cli.TaskBudgetGet(ctx, uiprotocol.TaskBudgetGetArgs{ProfileRef: "p1", WorkspaceRef: "ws-1", VerifierRef: "v1"})
	if err != nil || pre.PolicySource != uiprotocol.TaskBudgetPolicySourceInheritedPrefs || pre.EffectivePolicy == nil || pre.EffectivePolicy.CostLimitMicros != 500_000 {
		t.Fatalf("pre-start TaskBudgetGet: out=%+v err=%v", pre, err)
	}

	// 3. 提交任务（消费 700_000 > 500_000 触发告警），验证 TaskBudgetGet / TaskBudgetCheck / TaskBudgetPolicy / TaskBudgetResolve 全链路严格解码。
	var sub uiprotocol.TaskDetailOut
	if err := cli.Call(ctx, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID: "cmd-cli-tb-1", Goal: "客户端预算端到端测试", GoalMode: uiprotocol.TaskGoalHost,
		ProfileRef: "p1", WorkspaceRef: "ws-1", VerifierRef: "v1", DeadlineSeconds: 60,
		ExpectedBackendInstanceID: svc.InstanceID(),
	}, &sub); err != nil {
		t.Fatalf("ui.tasks.submit: %v", err)
	}

	var alerted uiprotocol.TaskDetailOut
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := cli.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID}, &alerted); err != nil {
			t.Fatalf("ui.tasks.get: %v", err)
		}
		if alerted.Budget != nil && alerted.Budget.PendingAlert != nil && alerted.Budget.PendingAlert.Blocking {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if alerted.Budget == nil || alerted.Budget.PendingAlert == nil {
		t.Fatalf("未收到待处理预算告警：%+v", alerted)
	}

	checked, err := cli.TaskBudgetCheck(ctx, uiprotocol.TaskBudgetCheckArgs{TaskID: sub.TaskID})
	if err != nil || checked.Budget == nil || checked.Budget.PendingAlert == nil || checked.Usage == nil {
		t.Fatalf("TaskBudgetCheck: out=%+v err=%v", checked, err)
	}

	staged, err := cli.TaskBudgetPolicy(ctx, uiprotocol.TaskBudgetPolicyArgs{
		CommandID: "cmd-cli-next", TaskID: sub.TaskID, ExpectedRevision: checked.Revision,
		Bind:   uiprotocol.TaskBudgetScopeNextStep,
		Policy: uiprotocol.TaskBudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 2_000_000},
	})
	if err != nil || staged.Budget == nil || staged.Budget.NextPolicy == nil {
		t.Fatalf("TaskBudgetPolicy(next_step): out=%+v err=%v", staged, err)
	}

	pa := staged.Budget.PendingAlert
	resolved, err := cli.TaskBudgetResolve(ctx, uiprotocol.TaskBudgetResolveArgs{
		CommandID: "cmd-cli-resolve", TaskID: sub.TaskID, ExpectedRevision: staged.Revision,
		AlertID: pa.ID, Run: pa.Run, GrantEpoch: pa.GrantEpoch, PolicyRevision: pa.PolicyRevision,
		Action: uiprotocol.TaskBudgetActionContinue,
	})
	if err != nil || resolved.Budget == nil || resolved.Budget.PendingAlert != nil {
		t.Fatalf("TaskBudgetResolve(continue): out=%+v err=%v", resolved, err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var cur uiprotocol.TaskDetailOut
		if err := cli.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID}, &cur); err != nil {
			t.Fatalf("ui.tasks.get: %v", err)
		}
		if cur.Stage == string(taskruntime.StageSucceeded) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待任务完成超时")
}
