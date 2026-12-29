package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func stepSteerCmd(m *model, cmd tea.Cmd) (*model, tea.Cmd) {
	var follow tea.Cmd
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		if cmd, queue = queue[0], queue[1:]; cmd == nil {
			continue
		}
		switch msg := cmd().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		default:
			next, more := m.Update(msg)
			m = next.(*model)
			switch msg.(type) {
			case chatMsg, goalPlanMsg, goalStartMsg, goalTaskPollMsg, goalPermRespondMsg,
				goalControlMsg, goalControlReconcileMsg,
				taskSteerPreviewMsg, taskSteerWriteMsg, taskSteerReconcileMsg,
				boardLoadMsg, taskDetailMsg:
				follow = more
			}
		}
	}
	return m, follow
}

func drainSteerCmds(m *model, cmd tea.Cmd, maxSteps int) *model {
	for i := 0; i < maxSteps && cmd != nil; i++ {
		m, cmd = stepSteerCmd(m, cmd)
	}
	return m
}

func sampleSteerProfiles() []uiprotocol.TaskSteerProfileOption {
	return []uiprotocol.TaskSteerProfileOption{
		{
			TaskSteerProfileSummary: uiprotocol.TaskSteerProfileSummary{
				ProfileRef:   "prof-base",
				ProfileLabel: "基础编程档位",
				Agent:        "codex",
				Model:        "gpt-5-mini",
				Network:      false,
				Available:    true,
			},
			Current:    true,
			Compatible: true,
		},
		{
			TaskSteerProfileSummary: uiprotocol.TaskSteerProfileSummary{
				ProfileRef:   "prof-strong",
				ProfileLabel: "增强推理档位",
				Agent:        "codex",
				Model:        "gpt-5.2",
				Network:      true,
				NetworkMode:  "bridge",
				Destination:  "api.example.test",
				Available:    true,
			},
			Current:    false,
			Compatible: true,
		},
		{
			TaskSteerProfileSummary: uiprotocol.TaskSteerProfileSummary{
				ProfileRef:   "prof-incompat",
				ProfileLabel: "受限档位",
				Agent:        "codex",
				Model:        "gpt-5-net",
				Network:      true,
				Available:    true,
			},
			Current:            false,
			Compatible:         false,
			IncompatibleReason: "与当前离线验收器网络边界不兼容",
		},
		{
			TaskSteerProfileSummary: uiprotocol.TaskSteerProfileSummary{
				ProfileRef:        "prof-offline",
				ProfileLabel:      "未就绪档位",
				Agent:             "pi",
				Model:             "pi-default",
				Available:         false,
				UnavailableReason: "本机未登录该 Agent",
			},
			Current:            false,
			Compatible:         false,
			IncompatibleReason: "本机未登录该 Agent",
		},
	}
}

func sampleSteerPreviewOut(base uiprotocol.Base, taskID string, rev uint64, stage, runID, goalID, wsID, wsRef, addition, profRef, mode string, pending *uiprotocol.TaskSteerRecordOut) uiprotocol.TasksSteerPreviewOut {
	profiles := sampleSteerProfiles()
	beforeProf := profiles[0].TaskSteerProfileSummary
	afterProf := beforeProf
	profChanged := false
	for _, opt := range profiles {
		if profRef != "" && opt.ProfileRef == profRef {
			afterProf = opt.TaskSteerProfileSummary
			profChanged = !opt.Current
		}
	}
	beforeGoal := "实现基础接口与主路径测试"
	afterGoal := beforeGoal
	goalChanged := false
	if strings.TrimSpace(addition) != "" {
		afterGoal = beforeGoal + "\n" + strings.TrimSpace(addition)
		goalChanged = true
	} else if mode == uiprotocol.TaskSteerApplyReplanDispatch && pending != nil {
		addition = pending.Diff.Goal.Addition
		afterGoal = pending.Diff.Goal.AfterGoal
		goalChanged = pending.Diff.Goal.Changed
		if pending.Diff.Profile.Changed {
			afterProf = pending.Diff.Profile.After
			profChanged = true
		}
	}

	effTiming := uiprotocol.TaskSteerTimingNextSafePoint
	dispatchKind := uiprotocol.TaskSteerDispatchReplanNewRun
	summary := "编码套件任务：在下一个 DAG 安全点停止旧计划，保留已交付证据后作为新运行重新规划、审批与独立验收。"
	if stage == "paused" {
		if mode == uiprotocol.TaskSteerApplyReplanDispatch {
			effTiming = uiprotocol.TaskSteerTimingImmediate
			dispatchKind = uiprotocol.TaskSteerDispatchReplanNewRun
			summary = "任务已暂停：确认后作为新运行重新规划并重走审批与独立验收，不是从检查点恢复。"
		} else {
			effTiming = uiprotocol.TaskSteerTimingOnResume
			dispatchKind = uiprotocol.TaskSteerDispatchContinueFromCheckpoint
			summary = "任务已暂停：继续时从保留的检查点启动新运行，使用补充后的目标与档位，并重新走独立验收。"
		}
	}
	canApply := pending == nil || mode == uiprotocol.TaskSteerApplyReplanDispatch
	canEdit := pending != nil && mode != uiprotocol.TaskSteerApplyReplanDispatch
	return uiprotocol.TasksSteerPreviewOut{
		Base:           base,
		TaskID:         taskID,
		Revision:       rev,
		Stage:          stage,
		GrantEpoch:     1,
		ActiveRun:      runID,
		LastRun:        runID,
		GoalID:         goalID,
		WorkspaceID:    wsID,
		WorkspaceRef:   wsRef,
		ConfigRevision: "cfg-rev-1",
		PreviewDigest:  "pv-digest-" + taskID + "-" + strings.TrimSpace(addition) + "-" + profRef + "-" + mode,
		CanApply:       canApply,
		CanEdit:        canEdit,
		CanCancel:      pending != nil,
		Diff: uiprotocol.TaskSteerDiffOut{
			Goal: uiprotocol.TaskSteerGoalDiffOut{
				Changed:      goalChanged,
				BeforeGoal:   beforeGoal,
				Addition:     strings.TrimSpace(addition),
				AfterGoal:    afterGoal,
				BeforeBytes:  len(beforeGoal),
				AfterBytes:   len(afterGoal),
				MaxGoalBytes: 4096,
			},
			Profile: uiprotocol.TaskSteerProfileDiffOut{
				Changed: profChanged,
				Before:  beforeProf,
				After:   afterProf,
			},
			ScopeUnchanged:    true,
			VerifierUnchanged: true,
			WorkspaceRef:      wsRef,
			VerifierRef:       "ver-unit",
			AllowedPaths:      []string{"internal/api/"},
		},
		Timing: uiprotocol.TaskSteerTimingOut{
			ApplyMode:               firstNonEmpty(mode, uiprotocol.TaskSteerApplySafePoint),
			EffectiveTiming:         effTiming,
			SafePoint:               "after_current_node",
			SafePointSummary:        summary,
			DispatchKind:            dispatchKind,
			TreatedAsResume:         dispatchKind == uiprotocol.TaskSteerDispatchContinueFromCheckpoint,
			RequiresReplan:          true,
			RequiresReapproval:      true,
			RequiresFinalVerify:     true,
			InvalidatesOldPlan:      true,
			InvalidatesOldApprovals: true,
			InvalidatesStaleContext: true,
			PreservesCheckpoint:     dispatchKind != uiprotocol.TaskSteerDispatchReplanNewRun,
			PreservesPriorEvidence:  true,
			PreservesSpentUsage:     true,
			ReplanNodes:             []string{"plan", "approve", "implement", "freeze", "verify"},
		},
		CostImpact: uiprotocol.TaskSteerCostImpactOut{
			ReferenceOnly: true,
			AutoCharge:    false,
			CurrentModel:  beforeProf.Model,
			TargetModel:   afterProf.Model,
			PricingModel:  "ref-gpt-5",
			Pricing: &uiprotocol.TaskUsagePriceOut{
				Known:      true,
				Currency:   "CNY",
				InputRate:  2_500_000,
				OutputRate: 10_000_000,
			},
			PricingModelMismatch: true,
			SpentByCurrency: []uiprotocol.TaskUsageCurrencyOut{
				{Currency: "CNY", KnownMicros: func() *int64 { v := int64(1_200_000); return &v }(), Complete: true},
			},
			UnknownReasons:      []string{"子任务尚未结算用量"},
			BudgetPolicyEnabled: true,
			Notes:               []string{"需要重新规划与审批，重走必要节点会产生新的模型用量。"},
		},
		AvailableProfiles: profiles,
		CurrentPending:    cloneTaskSteerRecord(pending),
	}
}

// TestTaskSteerOrdinaryInputDistinguishInterventionVsNextTurnAndQueueIsolation 验证：
// 1. 普通输入默认 Enter 仍作为下轮咨询发送给顾问/待发队列，不改动运行中任务；
// 2. 普通输入按 Ctrl+T 打开运行中调整（本目标干预），并可按 Ctrl+Q 切回下轮咨询，按 Esc 保留原草稿；
// 3. F6 普通草稿队列在调整或审批期间不自动出队、不混入审批。
func TestTaskSteerOrdinaryInputDistinguishInterventionVsNextTurnAndQueueIsolation(t *testing.T) {
	run1 := []uiprotocol.TaskRunOut{{Run: "run-1", Attempt: 1, GrantEpoch: 1}}
	execRoutes := map[string]route{
		uiprotocol.FuncTasksGet: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TaskDetailOut{
				Base: base, TaskID: "task-route", Revision: 2, Stage: "running",
				Goal: "实现基础接口与主路径测试", WorkspaceRef: "ws-main", Attempts: 1, Runs: run1,
				CodingSOP: &uiprotocol.TaskCodingSOPOut{GoalID: "goal-ctrl"},
			}
		},
		uiprotocol.FuncTasksSteerPreview: func(args map[string]any, base uiprotocol.Base) any {
			return sampleSteerPreviewOut(base, "task-route", 2, "running", "run-1", "goal-ctrl", "ws-1", "ws-main",
				asString(args["addition"]), asString(args["profile_ref"]), asString(args["apply_mode"]), nil)
		},
	}

	m, execFB, advisorFB := startGoalForControl(t, execRoutes, uiprotocol.CapabilitiesOut{
		Base:      uiprotocol.Base{InstanceID: "inst-route"},
		Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: "ws-1", Label: "主工程"},
	}, uiprotocol.TaskDetailOut{
		TaskID: "task-route", Revision: 2, Stage: "running",
		Goal: "实现基础接口与主路径测试", WorkspaceRef: "ws-main", Attempts: 1, Runs: run1,
		CodingSOP: &uiprotocol.TaskCodingSOPOut{GoalID: "goal-ctrl"},
	}, nil)

	// 1) 普通输入按 Enter -> 下轮咨询（发往顾问，不改动任务）
	advBefore := advisorFB.count(uiprotocol.FuncChatSend)
	m.chat.input.SetValue("顺便解释一下你刚才选的方案")
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drainSteerCmds(next.(*model), cmd, 4)
	if advisorFB.count(uiprotocol.FuncChatSend) != advBefore+1 || execFB.count(uiprotocol.FuncTasksSteerPreview) != 0 {
		t.Fatalf("普通输入 Enter 应发往顾问咨询且不触发 steer：adv=%d preview=%d",
			advisorFB.count(uiprotocol.FuncChatSend)-advBefore, execFB.count(uiprotocol.FuncTasksSteerPreview))
	}

	// 2) 普通输入按 Ctrl+T -> 进入本目标干预预览，同时提供 Ctrl+Q 改为下轮咨询
	m.chat.input.SetValue("把分页改成每页 20 条")
	next, cmd = m.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	m = drainSteerCmds(next.(*model), cmd, 4)
	if !m.steer.open || !m.steer.binding.chatQueueCandidate || m.steer.addition.Value() != "把分页改成每页 20 条" {
		t.Fatalf("普通输入 Ctrl+T 应预填到本目标调整并允许分流到下轮咨询：open=%v cand=%v val=%q",
			m.steer.open, m.steer.binding.chatQueueCandidate, m.steer.addition.Value())
	}
	viewText := m.renderTaskSteerView(100, 40)
	if !strings.Contains(viewText, "干预当前运行目标") || !strings.Contains(viewText, "Ctrl+Q") {
		t.Fatalf("分流提示应清晰区分本目标干预与下轮咨询：\n%s", viewText)
	}

	// Steer 打开期间 F6 普通待发队列禁止自动出队
	m.chat.queue.items = append(m.chat.queue.items, chatQueuedItem{
		commandID: "q-iso-1", text: "同意本次计划", convGen: m.chat.convGen, convRef: m.chat.ref,
		agentRef: "mcode", goalID: m.currentChatGoalID(), goalRunID: m.currentChatGoalRunGen(),
	})
	if !m.chatGoalBlocksQueue() || m.maybeDequeueChat() != nil {
		t.Fatalf("调整弹窗打开期间普通待发队列不得自动出队")
	}
	m.chat.queue.items = nil

	// 按 Ctrl+Q 切回下轮咨询 -> 发给顾问，绝不调用 steer.confirm
	advBefore = advisorFB.count(uiprotocol.FuncChatSend)
	next, qCmd := m.Update(tea.KeyPressMsg{Code: 'q', Mod: tea.ModCtrl})
	m = drainSteerCmds(next.(*model), qCmd, 4)
	if m.steer.open || advisorFB.count(uiprotocol.FuncChatSend) != advBefore+1 || execFB.count(uiprotocol.FuncTasksSteerConfirm) != 0 {
		t.Fatalf("Ctrl+Q 应改为下轮咨询发往顾问且不触发 steer.confirm：open=%v adv=%d confirm=%d",
			m.steer.open, advisorFB.count(uiprotocol.FuncChatSend)-advBefore, execFB.count(uiprotocol.FuncTasksSteerConfirm))
	}
}
