package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/builtins"
	"teda/internal/codingsop"
	"teda/internal/interaction"
	"teda/internal/interactionmcp"
	"teda/internal/runmodel"
	"teda/internal/suitemcp"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type l3TestCodingFixture struct {
	mcpBin          string
	home            string
	root            string
	paths           backendlaunch.ManagedPaths
	managedStateDir string
	tempRoot        string
	execBE          *cmdRealInteractionBackend
	driver          *cmdInteractionSynthDriver
	advSrv          *goalEntryMockServer
	advCaps         uiprotocol.CapabilitiesOut
	offer           uiprotocol.ChatGoalOffer
	entry           *goalEntryHost
}

func newL3TestCodingFixture(t *testing.T, mcpBin string, withDriver bool, offer uiprotocol.ChatGoalOffer, registeredDirect bool) *l3TestCodingFixture {
	t.Helper()
	home, root, paths := setupIsolatedGoalEnv(t)
	writeGoalTestMcodeConfig(t, home, "zai-max", "real-model-1", "https://api.example.invalid/v1", true)

	rtDir := filepath.Join(t.TempDir(), "rt")
	checksDir := filepath.Join(t.TempDir(), "checks")
	managedStateDir := filepath.Join(t.TempDir(), "managed-state")
	tempRoot := filepath.Join(t.TempDir(), "imcp-tmp")
	for _, dir := range []string{rtDir, checksDir, managedStateDir, tempRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checksDir, "check.js"), []byte("process.exit(0);\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	execStub := &realTestExecutor{started: make(chan struct{}, 2)}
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
					Summary:       "补齐健康检查与校验说明",
					TargetFiles:   []string{"README.md"},
					Steps: []codingsop.PlanStep{{
						ID:           "s1",
						Summary:      "更新 README.md 并核验",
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

	var drivers []interaction.Driver
	var synthDrv *cmdInteractionSynthDriver
	if withDriver {
		synthDrv = newCmdInteractionSynthDriver("synth-browser")
		drivers = []interaction.Driver{synthDrv}
	}

	execBE := startRealBackendWithNativeConn(t, backend.Config{
		Workspace:          paths.Root,
		WorkspaceID:        paths.WorkspaceID,
		WorkspaceLabel:     "l3-sample-app",
		WorkspaceMode:      backend.WorkspaceModeExplicit,
		Token:              cmdTestInteractionNativeToken,
		StateDir:           managedStateDir,
		InteractionDrivers: drivers,
		Interaction:        &backend.InteractionConfig{},
		Tasks: &backend.TasksConfig{
			Runtime:        rt,
			ConfigRevision: "real-cfg-rev-l3",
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
					Digest: "prof-real-dig-l3",
					Image:  "img@sha256:1111",
					Argv:   []string{"fake"},
					Model:  "m:custom_provider%3Azai-max:real-model-1:v:thinking",
				},
			}},
			Workspaces: []backend.TaskWorkspace{{
				Ref:          "ws-l3-app",
				Label:        "l3-sample-app",
				Root:         paths.Root,
				VerifierRefs: []string{"project-checks"},
			}},
			Verifiers: []backend.TaskVerifier{{
				Ref:           "project-checks",
				Label:         "项目声明式核验",
				WorkspaceRefs: []string{"ws-l3-app"},
				Profile:       realTestVerifierProfile(t, "project-checks", checksDir, "README.md"),
			}},
		},
	}, t.TempDir())

	offer.ConversationRef = "conv-l3-1"
	offer.AgentRef = "mcode"

	f := &l3TestCodingFixture{
		mcpBin:          mcpBin,
		home:            home,
		root:            root,
		paths:           paths,
		managedStateDir: managedStateDir,
		tempRoot:        tempRoot,
		execBE:          execBE,
		driver:          synthDrv,
		offer:           offer,
	}

	if registeredDirect {
		// 显式后台/已登记模式：顾问直接连接已登记后台的 mock 包装或同一正式客户端。
		// 为核实 ui.chat.get，这里通过 mock 顾问拦截 ui.chat.get，同时把其他调用全部指向 execBE。
		// 更直接地，复用 execBE.client 与 execBE.caps，并通过 advSrv 提供 ui.chat.get 后由 hostFactory 使用 execBE.client。
		advInstID := execBE.caps.InstanceID
		advSrv := newGoalEntryMockServer(t, advInstID)
		advCaps := execBE.caps
		advCaps.Chat.Agents = []uiprotocol.ChatAgent{{Ref: "mcode", Label: "mcode", Available: true}}
		advSrv.capsFunc = func() uiprotocol.CapabilitiesOut { return advCaps }
		advSrv.chatGetFunc = func(args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
			o := f.offer
			return uiprotocol.ChatOut{
				ConversationRef: args.ConversationRef,
				AgentRef:        "mcode",
				GoalOffer:       &o,
			}, nil
		}
		// 将 preview/start 透传给真实 execBE，使显式后台模式下的 baseClient 与执行后台共享同一实例标识。
		advSrv.previewFunc = func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
			var out uiprotocol.GoalsPreviewOut
			if err := execBE.client.Call(context.Background(), uiprotocol.FuncGoalsPreview, args, &out); err != nil {
				return uiprotocol.GoalsPreviewOut{}, &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: err.Error()}
			}
			return out, nil
		}
		advSrv.startFunc = func(args uiprotocol.GoalsStartArgs) (uiprotocol.GoalsStartOut, *uiprotocol.Problem) {
			var out uiprotocol.GoalsStartOut
			if err := execBE.client.Call(context.Background(), uiprotocol.FuncGoalsStart, args, &out); err != nil {
				return uiprotocol.GoalsStartOut{}, &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: err.Error()}
			}
			return out, nil
		}
		entry := newGoalEntryHost(advSrv.client(t, advInstID), advCaps, root)
		// 将 L3 交互管理器的 baseClient 绑定到真实 execBE.client（模拟真实显式连接中同一后台既提供 chat 又提供 board/interaction）。
		entry.interactionMCP.baseClient = execBE.client
		entry.interactionMCP.baseCaps = execBE.caps
		entry.hostFactory = func(_ *uiclient.Client, _ uiprotocol.CapabilitiesOut, r, profile string) *goalHost {
			return newGoalHost(execBE.client, execBE.caps, r, profile)
		}
		t.Cleanup(func() { _ = entry.Close() })
		f.advSrv = advSrv
		f.advCaps = advCaps
		f.entry = entry
		return f
	}

	advInstID := "adv-inst-l3"
	advSrv := newGoalEntryMockServer(t, advInstID)
	advCaps := uiprotocol.CapabilitiesOut{
		Base: uiprotocol.Base{APIVersion: uiprotocol.APIVersion, InstanceID: advInstID},
		Workspace: &uiprotocol.WorkspaceIdentityOut{
			WorkspaceID: paths.WorkspaceID,
			Label:       "l3-sample-app",
			Status:      uiprotocol.WorkspaceStatusExplicit,
		},
		Chat: uiprotocol.ChatCapabilities{
			Agents: []uiprotocol.ChatAgent{{Ref: "mcode", Label: "mcode", Available: true}},
		},
	}
	advSrv.capsFunc = func() uiprotocol.CapabilitiesOut { return advCaps }
	advSrv.chatGetFunc = func(args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
		o := f.offer
		return uiprotocol.ChatOut{
			ConversationRef: args.ConversationRef,
			AgentRef:        "mcode",
			GoalOffer:       &o,
		}, nil
	}
	advSrv.previewFunc = func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		return uiprotocol.GoalsPreviewOut{
			Workspace: advCaps.Workspace,
			ManualOptions: []uiprotocol.GoalsPreviewManualOption{{
				SuiteID:       uiprotocol.SuiteCodingID,
				SuiteRevision: uiprotocol.SuiteCodingRevision,
				Name:          "编程套件",
				Status:        uiprotocol.GoalsPreviewReady,
			}},
			Suggestion: &uiprotocol.SuiteSuggestion{
				Recommended:    uiprotocol.SuiteCodingID,
				RecommendedRev: uiprotocol.SuiteCodingRevision,
				Status:         "recommended",
				Reason:         "命中编程需求",
			},
			Execution: &uiprotocol.GoalsPreviewExecutionOut{Available: false},
		}, nil
	}

	entry := newGoalEntryHost(advSrv.client(t, advInstID), advCaps, root)
	t.Cleanup(func() { _ = entry.Close() })
	entry.hostFactory = func(client *uiclient.Client, caps uiprotocol.CapabilitiesOut, r, profile string) *goalHost {
		gh := newGoalHost(client, caps, r, profile)
		gh.prepareManaged = func(_ context.Context, opts backendlaunch.PrepareManagedOptions) (*backendlaunch.ManagedHandle, error) {
			planned, err := backendlaunch.PlanPrepareManaged(opts)
			if err != nil {
				return nil, err
			}
			if opts.Confirm.WorkspaceID != planned.WorkspaceID || opts.Confirm.PlanDigest != planned.Digest {
				return nil, backendlaunch.ErrPrepareNotConfirmed
			}
			managedPaths := paths
			managedPaths.ConnectionPath = execBE.nativeConnPath
			return &backendlaunch.ManagedHandle{
				Paths:      managedPaths,
				Client:     execBE.client,
				Caps:       execBE.caps,
				InstanceID: execBE.caps.InstanceID,
				Started:    true,
			}, nil
		}
		return gh
	}
	entry.ConfigureInteractionMCP(GoalInteractionMCPOptions{
		// 刻意不传 NativeConnectionPath，验证从 ManagedHandle.Paths.ConnectionPath 自动传递真实连接！
		StateDir:     managedStateDir,
		Binary:       mcpBin,
		TempRoot:     tempRoot,
		PollInterval: 30 * time.Millisecond,
	})

	f.advSrv = advSrv
	f.advCaps = advCaps
	f.entry = entry
	return f
}

// TestGoalEntryHostL3ProductionMCPFullLifecycle 验证 T58 生产主线完整闭环：
//   - 普通聊天与只读 Plan 阶段独立，绝不加载 MCP；
//   - goalEntryHost.Start 非阻塞触发宿主 L3 生产调用 OpenInteractionMCP（经 ManagedHandle 自动传真实连接），
//     实际完成 ListTools、teda_interaction_discover、teda_coding_workflow_inspect 与 L3 工具选择；
//   - 同一目标幂等重放不新建重复目标或重复 MCP 子进程；
//   - 确认/批准前驱动零调用；人工授予 Grant 后自动升级提案通道、通过实时 MCP 客户端提交提案预览、
//     人工批准执行恰好一次后 L3 自动消费脱敏回执写入上下文摘要（零凭据、零截图正文、不给不可信 L2）；
//   - 宿主退出完整回收子进程、服务端租约与临时凭据。
func TestGoalEntryHostL3ProductionMCPFullLifecycle(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	mcpBin := buildRealTedaMCPForCmdTest(t)
	f := newL3TestCodingFixture(t, mcpBin, true, sampleCodingOffer(), false)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. 普通聊天 / Plan 阶段独立：零 MCP 启动，工具选择明确返回未启动目标。
	if f.entry.ActiveInteractionMCP() != nil || f.entry.CurrentL3MCPContext().Status != GoalL3MCPIdle {
		t.Fatalf("普通对话阶段不得加载 MCP: active=%v ctx=%+v", f.entry.ActiveInteractionMCP(), f.entry.CurrentL3MCPContext())
	}
	preSel := f.entry.SelectGoalInteractionTool(GoalL3ToolSelectionRequest{Action: interaction.ActionClick})
	if preSel.Selected || !preSel.RequiresUserConfirm {
		t.Fatalf("普通对话阶段工具选择应为未选定且维持人工确认: %+v", preSel)
	}

	plan, err := f.entry.Plan(ctx, f.offer)
	if err != nil || !plan.Ready {
		t.Fatalf("Plan 失败: ready=%v err=%v gaps=%v", plan.Ready, err, plan.Gaps)
	}
	if f.entry.ActiveInteractionMCP() != nil || f.entry.CurrentL3MCPContext().Status != GoalL3MCPIdle {
		t.Fatalf("只读 Plan 后不得启动 MCP: active=%v ctx=%+v", f.entry.ActiveInteractionMCP(), f.entry.CurrentL3MCPContext())
	}
	// 核验不可信 L2 的 StartArgs 不包含原生凭据或 MCP 桥接路径。
	startArgsJSON, _ := json.Marshal(plan.StartArgs)
	if strings.Contains(string(startArgsJSON), cmdTestInteractionNativeToken) ||
		strings.Contains(string(startArgsJSON), f.execBE.nativeConnPath) ||
		strings.Contains(string(startArgsJSON), "interaction-bridge") {
		t.Fatalf("L2 StartArgs 泄漏原生凭据或 MCP 桥接信息: %s", string(startArgsJSON))
	}

	// 2. 用户确认开工 -> 生产路径自动通过 ManagedHandle 连接拉起真实 teda-mcp 并消费发现与套件上下文。
	const startCmdID = "cmd-l3-prod-start-01"
	started, err := f.entry.Start(ctx, plan, startCmdID)
	if err != nil {
		t.Fatalf("Start 失败: %v", err)
	}

	l3Ctx, err := f.entry.WaitL3MCPSync(ctx)
	if err != nil {
		t.Fatalf("等待 L3 生产 MCP 同步失败: %v", err)
	}
	if l3Ctx.Status != GoalL3MCPActive {
		t.Fatalf("期望 L3 状态 active，实际 %+v", l3Ctx)
	}
	if l3Ctx.GoalID != started.Result.GoalID || l3Ctx.GoalRevision != started.Result.GoalRevision {
		t.Fatalf("L3 绑定目标不符: got=%s@%d want=%s@%d", l3Ctx.GoalID, l3Ctx.GoalRevision, started.Result.GoalID, started.Result.GoalRevision)
	}
	if l3Ctx.Purpose != backendlaunch.InteractionMCPPurposeDiscover || l3Ctx.ProposalEligible || !l3Ctx.RequiresUserConfirm {
		t.Fatalf("首次自动发现必须为只读 discover 且维持人工确认: %+v", l3Ctx)
	}
	if l3Ctx.Discovery == nil || l3Ctx.Discovery.ReadyDrivers != 1 || l3Ctx.DiscoveryCalls < 1 {
		t.Fatalf("未实际消费 teda_interaction_discover 结果: %+v", l3Ctx)
	}
	if l3Ctx.SuiteContext == nil || l3Ctx.SuiteContext.ToolName != suitemcp.ToolCodingWorkflow || l3Ctx.SuiteContext.ExecuteSteps == 0 {
		t.Fatalf("未实际消费编码只读套件上下文: %+v", l3Ctx.SuiteContext)
	}
	toolNames := make([]string, 0, len(l3Ctx.DiscoveredTools))
	for _, ti := range l3Ctx.DiscoveredTools {
		toolNames = append(toolNames, ti.Name)
	}
	for _, want := range []string{interactionmcp.ToolDiscover, interactionmcp.ToolPropose, interactionmcp.ToolReceipt, suitemcp.ToolCodingWorkflow} {
		if !slices.Contains(toolNames, want) {
			t.Fatalf("L3 ListTools 缺少预期工具 %q: got=%v", want, toolNames)
		}
	}
	brief := l3Ctx.RenderContextBrief()
	if !strings.Contains(brief, "synth-browser") || !strings.Contains(brief, suitemcp.ToolCodingWorkflow) {
		t.Fatalf("L3 上下文摘要未包含真实消费结果: %s", brief)
	}
	if strings.Contains(brief, cmdTestInteractionNativeToken) || strings.Contains(fmt.Sprintf("%+v", l3Ctx), cmdTestInteractionNativeToken) {
		t.Fatalf("L3 上下文或摘要泄漏后台原生凭据")
	}

	// L3 工具选择：在只读发现阶段可选出就绪驱动但 CanProposeNow=false，且直接提案必须拒绝、驱动零调用。
	selBefore := f.entry.SelectGoalInteractionTool(GoalL3ToolSelectionRequest{
		DriverKind: interaction.DriverBrowser,
		Action:     interaction.ActionClick,
	})
	if !selBefore.Selected || selBefore.DriverID != "synth-browser" || selBefore.CanProposeNow || !selBefore.RequiresUserConfirm {
		t.Fatalf("授权前 L3 工具选择结果异常: %+v", selBefore)
	}
	if _, err := f.entry.ProposeGoalActionViaMCP(ctx, GoalL3ProposeRequest{
		Input: interactionmcp.ProposeInput{
			DriverID:      selBefore.DriverID,
			DriverVersion: selBefore.DriverVersion,
			Action:        interaction.ActionClick,
			Target:        interactionmcp.TargetInput{Kind: interaction.TargetSite, SiteOrigin: "https://shop.local", URL: "https://shop.local/item/1"},
			Control:       &interactionmcp.ControlInput{ControlID: "btn-buy", Role: "button", Label: "核对库存"},
			Expected:      interactionmcp.ExpectedInput{Summary: "确认前不得执行"},
		},
	}); err == nil {
		t.Fatal("未获授权时 ProposeGoalActionViaMCP 必须失败关闭")
	}
	if f.driver.totalCalls() != 0 {
		t.Fatalf("未人工确认前驱动调用必须为零，实际 %d", f.driver.totalCalls())
	}

	// 3. 同一 command_id 幂等重放 Start：不新建重复目标、不重建/重复拉起 teda-mcp 子进程。
	firstSess := f.entry.ActiveInteractionMCP()
	if firstSess == nil {
		t.Fatal("活跃发现阶段 ActiveInteractionMCP 不应为空")
	}
	firstSnap := firstSess.Snapshot()
	replayed, err := f.entry.Start(ctx, plan, startCmdID)
	if err != nil {
		t.Fatalf("幂等重放 Start 失败: %v", err)
	}
	if !replayed.Result.Replayed || replayed.Result.GoalID != started.Result.GoalID {
		t.Fatalf("幂等重放未复用原目标: %+v", replayed.Result)
	}
	afterReplaySess := f.entry.ActiveInteractionMCP()
	if afterReplaySess == nil || afterReplaySess.Snapshot().LeaseID != firstSnap.LeaseID || afterReplaySess.Snapshot().StdioPID != firstSnap.StdioPID {
		t.Fatalf("幂等重放不应新建重复 MCP 会话: before=%+v after=%+v", firstSnap, afterReplaySess)
	}

	// 4. 人工授予范围权限 -> L3 自动升级至 Propose 通道，旧只读发现子进程回收，仍零驱动调用。
	grantOut, err := f.execBE.client.InteractionGrant(ctx, uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-l3-grant-1",
			ExpectedBackendInstanceID: f.execBE.svc.InstanceID(),
			ExpectedWorkspaceID:       f.paths.WorkspaceID,
			GoalID:                    started.Result.GoalID,
		},
		ExpectedGoalRevision: started.Result.GoalRevision,
		DriverID:             "synth-browser",
		Scopes:               []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract},
		AllowedTargets:       []uiprotocol.InteractionTargetScopeRule{{Kind: uiprotocol.InteractionTargetSite, SiteOrigin: "https://shop.local"}},
		TTLSeconds:           600,
	})
	if err != nil {
		t.Fatalf("人工授予 Grant 失败: %v", err)
	}

	upgradedCtx, err := f.entry.WaitL3MCPCondition(ctx, func(s GoalL3MCPContext) bool {
		return s.Status == GoalL3MCPActive && s.ProposalEligible && s.BoundGrantID == grantOut.Grant.GrantID
	})
	if err != nil {
		t.Fatalf("等待 L3 自动升级至已授权 Propose 通道超时: err=%v cur=%+v", err, f.entry.CurrentL3MCPContext())
	}
	assertCmdProcessDead(t, firstSnap.StdioPID)
	if _, err := os.Stat(firstSnap.TempDir); !os.IsNotExist(err) {
		t.Fatalf("升级后旧发现会话临时目录未清理: %s", firstSnap.TempDir)
	}
	if f.driver.totalCalls() != 0 {
		t.Fatalf("仅授予 Grant 尚未人工批准提案时驱动调用必须为零，实际 %d", f.driver.totalCalls())
	}

	selAfter := f.entry.SelectGoalInteractionTool(GoalL3ToolSelectionRequest{
		DriverKind: interaction.DriverBrowser,
		Action:     interaction.ActionClick,
	})
	if !selAfter.Selected || !selAfter.CanProposeNow || !selAfter.RequiresUserConfirm || selAfter.BoundGrantID != grantOut.Grant.GrantID {
		t.Fatalf("授权后 L3 工具选择结果异常: %+v", selAfter)
	}

	// 5. 经实时 MCP 客户端提交结构化提案 -> 仅生成待确认预览，确认前零执行。
	propOut, err := f.entry.ProposeGoalActionViaMCP(ctx, GoalL3ProposeRequest{
		Input: interactionmcp.ProposeInput{
			DriverID:      selAfter.DriverID,
			DriverVersion: selAfter.DriverVersion,
			Action:        interaction.ActionClick,
			Target:        interactionmcp.TargetInput{Kind: interaction.TargetSite, SiteOrigin: "https://shop.local", URL: "https://shop.local/item/1"},
			Control:       &interactionmcp.ControlInput{ControlID: "btn-stock", Role: "button", Label: "查询库存"},
			Expected:      interactionmcp.ExpectedInput{Summary: "人工批准后点击查询库存"},
		},
	})
	if err != nil {
		t.Fatalf("ProposeGoalActionViaMCP 失败: %v", err)
	}
	if propOut.DriverInvoked || !propOut.RequiresUserConfirm || propOut.GoalID != started.Result.GoalID {
		t.Fatalf("提案回执安全边界异常: %+v", propOut)
	}
	if f.driver.totalCalls() != 0 {
		t.Fatalf("提案提交后、人工批准前驱动调用必须严格为零，实际 %d", f.driver.totalCalls())
	}

	// 6. 人工在受信后端单次批准提案 -> 驱动执行恰好一次，L3 自动通过 MCP 消费脱敏回执写入上下文！
	if _, err := f.execBE.client.InteractionApprove(ctx, uiprotocol.InteractionApproveArgs{
		InteractionCommandMeta: uiprotocol.InteractionCommandMeta{
			CommandID:                 "cmd-l3-approve-1",
			ExpectedBackendInstanceID: f.execBE.svc.InstanceID(),
			ExpectedWorkspaceID:       f.paths.WorkspaceID,
			GoalID:                    started.Result.GoalID,
		},
		ExpectedGoalRevision: started.Result.GoalRevision,
		ProposalID:           propOut.ProposalID,
		PresentationDigest:   propOut.PresentationDigest,
	}); err != nil {
		t.Fatalf("人工批准提案失败: %v", err)
	}

	withReceiptCtx, err := f.entry.WaitL3MCPCondition(ctx, func(s GoalL3MCPContext) bool {
		for _, r := range s.ConsumedReceipts {
			if r.ProposalID == propOut.ProposalID && r.Status == interaction.ReceiptSucceeded {
				return true
			}
		}
		return false
	})
	if err != nil {
		t.Fatalf("等待 L3 自动经 MCP 消费脱敏回执超时: err=%v cur=%+v", err, f.entry.CurrentL3MCPContext())
	}
	if f.driver.executeCalls.Load() != 1 {
		t.Fatalf("人工单次批准应仅执行 1 次，实际 %d", f.driver.executeCalls.Load())
	}
	if withReceiptCtx.ReceiptCalls < 1 || withReceiptCtx.ProposalCalls < 1 {
		t.Fatalf("L3 消费计数异常: receipts=%d proposals=%d", withReceiptCtx.ReceiptCalls, withReceiptCtx.ProposalCalls)
	}
	receiptBrief := withReceiptCtx.RenderContextBrief()
	if !strings.Contains(receiptBrief, "已消费脱敏目标回执") || !strings.Contains(receiptBrief, string(interaction.ReceiptSucceeded)) {
		t.Fatalf("L3 上下文摘要未包含已消费脱敏回执: %s", receiptBrief)
	}
	for _, forbidden := range []string{"CMD_PRIVATE_SCREENSHOT_PAYLOAD", "CMD_PRIVATE_OBS_BODY", f.managedStateDir, cmdTestInteractionNativeToken} {
		if strings.Contains(receiptBrief, forbidden) {
			t.Fatalf("L3 脱敏摘要泄漏私有证据或宿主凭据 %q: %s", forbidden, receiptBrief)
		}
	}
	_ = upgradedCtx

	// 7. 宿主退出 -> 停止子进程、撤销租约、清理临时目录并收口 L3 上下文。
	activeSnap := f.entry.ActiveInteractionMCP().Snapshot()
	if err := f.entry.Close(); err != nil {
		t.Fatalf("entry.Close 失败: %v", err)
	}
	assertCmdProcessDead(t, activeSnap.StdioPID)
	if _, err := os.Stat(activeSnap.TempDir); !os.IsNotExist(err) {
		t.Fatalf("退出后临时目录未清理: %s", activeSnap.TempDir)
	}
	if left := f.execBE.svc.RevokeInteractionMCPBridgeGoal(started.Result.GoalID); left != 0 {
		t.Fatalf("退出后后台仍残留 %d 条桥接租约", left)
	}
	finalCtx := f.entry.CurrentL3MCPContext()
	if finalCtx.Status != GoalL3MCPClosed || finalCtx.CloseReason != "host_exit" || finalCtx.ProposalEligible {
		t.Fatalf("退出后 L3 上下文收口异常: %+v", finalCtx)
	}
}

// TestGoalEntryHostL3ProductionMissingMCPAndDemandDrivenNoDrivers 覆盖：
//   - 本机缺失 teda-mcp 时绝不阻塞普通对话、Plan 与 Start，且记录脱敏 mcp_unavailable 缺口；
//   - 无驱动安装且目标纯非交互时按需延迟（deferred），不强制拉起 MCP；
//   - 无驱动安装但目标显式涉及交互/浏览器核验时，自动只读发现并带出 no_drivers_installed 缺口与协议说明。
func TestGoalEntryHostL3ProductionMissingMCPAndDemandDrivenNoDrivers(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	mcpBin := buildRealTedaMCPForCmdTest(t)

	t.Run("A_MCP缺失不阻塞普通对话与目标开工", func(t *testing.T) {
		missingBin := filepath.Join(t.TempDir(), "does-not-exist-teda-mcp")
		f := newL3TestCodingFixture(t, missingBin, true, sampleCodingOffer(), false)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		// 普通对话/Plan 正常。
		plan, err := f.entry.Plan(ctx, f.offer)
		if err != nil || !plan.Ready {
			t.Fatalf("MCP 缺失时 Plan 不应失败: ready=%v err=%v", plan.Ready, err)
		}
		// 目标 Start 不得被缺失的 teda-mcp 阻塞或报错。
		startBegin := time.Now()
		started, err := f.entry.Start(ctx, plan, "cmd-missing-mcp-1")
		if err != nil {
			t.Fatalf("MCP 缺失时 Start 不应失败: %v", err)
		}
		if started.Result.GoalID == "" || started.Result.TaskID == "" {
			t.Fatalf("MCP 缺失时 Start 仍应返回真实持久目标与任务: %+v", started.Result)
		}
		if elapsed := time.Since(startBegin); elapsed > 5*time.Second {
			t.Fatalf("MCP 缺失时 Start 耗时过长（疑似被 MCP 启动阻塞）: %v", elapsed)
		}

		unavailCtx, err := f.entry.WaitL3MCPSync(ctx)
		if err != nil {
			t.Fatalf("WaitL3MCPSync 失败: %v", err)
		}
		if unavailCtx.Status != GoalL3MCPUnavailable || f.entry.ActiveInteractionMCP() != nil {
			t.Fatalf("MCP 缺失应进入 mcp_unavailable 且无活跃会话: %+v", unavailCtx)
		}
		hasUnavailGap := slices.ContainsFunc(unavailCtx.Gaps, func(g interactionmcp.DiscoveryGap) bool {
			return g.Code == "mcp_unavailable"
		})
		if !hasUnavailGap {
			t.Fatalf("MCP 缺失应报告 mcp_unavailable 缺口: %+v", unavailCtx.Gaps)
		}
		sel := f.entry.SelectGoalInteractionTool(GoalL3ToolSelectionRequest{Action: interaction.ActionClick})
		if sel.Selected || !sel.RequiresUserConfirm {
			t.Fatalf("MCP 缺失时工具选择应明确不可用: %+v", sel)
		}
		if left := f.execBE.svc.RevokeInteractionMCPBridgeGoal(started.Result.GoalID); left != 0 {
			t.Fatalf("MCP 缺失失败时不应残留后台租约: %d", left)
		}
	})

	t.Run("B_无驱动且非交互目标按需延迟不强启MCP", func(t *testing.T) {
		pureOffer := sampleCodingOffer()
		pureOffer.Draft.Title = "补充 README.md 健康检查文档"
		pureOffer.Draft.Objective = "在 README.md 增加 /healthz 接口字段说明并通过纯脚本核验"
		pureOffer.Draft.Acceptance = []string{"README.md 包含 /healthz"}
		f := newL3TestCodingFixture(t, mcpBin, false, pureOffer, false)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		plan, err := f.entry.Plan(ctx, f.offer)
		if err != nil || !plan.Ready {
			t.Fatal(err)
		}
		started, err := f.entry.Start(ctx, plan, "cmd-nodrv-deferred-1")
		if err != nil {
			t.Fatal(err)
		}
		defCtx, err := f.entry.WaitL3MCPSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if defCtx.Status != GoalL3MCPDeferred || f.entry.ActiveInteractionMCP() != nil {
			t.Fatalf("无驱动且非交互目标应按需延迟而不启动 MCP: %+v", defCtx)
		}
		if left := f.execBE.svc.RevokeInteractionMCPBridgeGoal(started.Result.GoalID); left != 0 {
			t.Fatalf("延迟态不应签发后台桥接租约: %d", left)
		}

		// 当 L3 显式按需调用 DiscoverGoalToolsViaMCP 时，仍可查看说明与 no_drivers_installed 缺口。
		expCtx, err := f.entry.DiscoverGoalToolsViaMCP(ctx, GoalL3DiscoverRequest{})
		if err != nil {
			t.Fatalf("无驱动显式按需发现失败: %v", err)
		}
		if expCtx.Status != GoalL3MCPActive || expCtx.Discovery == nil || expCtx.Discovery.TotalDrivers != 0 || strings.TrimSpace(expCtx.Discovery.Instructions) == "" {
			t.Fatalf("无驱动显式发现结果异常: %+v", expCtx)
		}
		if !slices.ContainsFunc(expCtx.Gaps, func(g interactionmcp.DiscoveryGap) bool { return g.Code == "no_drivers_installed" }) {
			t.Fatalf("无驱动显式发现应包含 no_drivers_installed 缺口: %+v", expCtx.Gaps)
		}
	})

	t.Run("C_无驱动但交互目标需求自动只读发现说明与缺口", func(t *testing.T) {
		uiOffer := sampleCodingOffer()
		uiOffer.Draft.Title = "在浏览器检查商品卡库存提示页面"
		uiOffer.Draft.Objective = "打开浏览器核对商品卡页面交互与库存提示"
		uiOffer.Draft.Acceptance = []string{"浏览器页面正确展示库存低提示"}
		f := newL3TestCodingFixture(t, mcpBin, false, uiOffer, false)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		plan, err := f.entry.Plan(ctx, f.offer)
		if err != nil || !plan.Ready {
			t.Fatal(err)
		}
		if _, err := f.entry.Start(ctx, plan, "cmd-nodrv-interactive-1"); err != nil {
			t.Fatal(err)
		}
		uiCtx, err := f.entry.WaitL3MCPSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if uiCtx.Status != GoalL3MCPActive || uiCtx.Discovery == nil || uiCtx.Discovery.TotalDrivers != 0 || uiCtx.ProposalEligible || !uiCtx.RequiresUserConfirm {
			t.Fatalf("无驱动交互目标应自动完成只读发现说明与缺口: %+v", uiCtx)
		}
		if !slices.ContainsFunc(uiCtx.Gaps, func(g interactionmcp.DiscoveryGap) bool { return g.Code == "no_drivers_installed" }) {
			t.Fatalf("无驱动交互目标应报告 no_drivers_installed 缺口: %+v", uiCtx.Gaps)
		}
		sel := f.entry.SelectGoalInteractionTool(GoalL3ToolSelectionRequest{DriverKind: interaction.DriverBrowser, Action: interaction.ActionClick})
		if sel.Selected || !sel.RequiresUserConfirm {
			t.Fatalf("无驱动时工具选择应返回不可选且带缺口: %+v", sel)
		}
		_ = builtins.SuiteCodingID
	})
}
