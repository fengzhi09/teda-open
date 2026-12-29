package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func steerBudgetPreviewFixture(staged bool) *uiprotocol.TasksSteerPreviewOut {
	knownCNY := int64(1_200_000)
	remaining := int64(800_000)
	remainingTime := int64(2_846_000)
	pv := &uiprotocol.TasksSteerPreviewOut{
		Base:      uiprotocol.Base{InstanceID: "inst-a"},
		TaskID:    "task-steer-budget-1",
		Revision:  7,
		Stage:     "paused",
		CanApply:  true,
		CanEdit:   true,
		CanCancel: true,
		NextActions: []string{
			"replan_dispatch", "edit", "cancel",
		},
		Timing: uiprotocol.TaskSteerTimingOut{
			ApplyMode:               uiprotocol.TaskSteerApplySafePoint,
			EffectiveTiming:         uiprotocol.TaskSteerTimingNextSafePoint,
			DispatchKind:            uiprotocol.TaskSteerDispatchReplanNewRun,
			StagedForReplanDispatch: staged,
			FollowUpSummary:         "确认后仅暂存，不会自动恢复：请在待生效调整中以 replan_dispatch 重规划派发（重走审批与独立验收），或取消。",
			NextActions:             []string{"replan_dispatch", "edit", "cancel"},
		},
		CostImpact: uiprotocol.TaskSteerCostImpactOut{
			ReferenceOnly: true,
			AutoCharge:    false,
			CurrentModel:  "model-a",
			TargetModel:   "model-b",
			SpentByCurrency: []uiprotocol.TaskUsageCurrencyOut{
				{Currency: "CNY", Attempts: 3, KnownAttempts: 3, KnownMicros: &knownCNY, Complete: true},
			},
			Budget: &uiprotocol.TaskSteerBudgetImpactOut{
				ReferenceOnly:    true,
				PolicyEnabled:    true,
				Currency:         "CNY",
				CostLimitMicros:  2_000_000,
				MaxCumulativeMs:  3_600_000,
				Deadline:         "2026-12-16T00:00:00Z",
				CumulativeWallMs: 754_000,
				SpentByCurrency: []uiprotocol.TaskUsageCurrencyOut{
					{Currency: "CNY", Attempts: 3, KnownAttempts: 3, KnownMicros: &knownCNY, Complete: true},
				},
				GoalUsage: &uiprotocol.TaskGoalUsageOut{
					GoalID:      "goal-budget",
					Status:      uiprotocol.TaskUsageStatusPartial,
					TaskCount:   2,
					Runs:        3,
					Phases:      12,
					WallClockMs: 754_000,
					ByCurrency: []uiprotocol.TaskUsageCurrencyOut{
						{Currency: "CNY", Attempts: 5, KnownAttempts: 5, KnownMicros: &knownCNY, Complete: true},
						{Currency: "USD", Attempts: 2, KnownAttempts: 1, UnknownAttempts: 1},
					},
					UnknownReasons: []string{"子任务尚未结算用量"},
				},
				UnknownReasons:  []string{"子任务尚未结算用量"},
				RemainingMicros: &remaining,
				RemainingTimeMs: &remainingTime,
				PendingAlert: &uiprotocol.TaskBudgetAlertOut{
					ID:       "alert-1",
					Status:   uiprotocol.TaskBudgetAlertPending,
					Blocking: true,
					Triggers: []uiprotocol.TaskBudgetTriggerOut{
						{Kind: "cost_limit", Category: "cost", Summary: "参考费用已达提醒阈值（非扣款）"},
					},
					AllowedActions: []string{
						uiprotocol.TaskBudgetActionContinue,
						uiprotocol.TaskBudgetActionExtend,
						uiprotocol.TaskBudgetActionPause,
						uiprotocol.TaskBudgetActionStop,
					},
				},
				RequiresUserDecision: true,
				NextStepPriceKnown:   true,
				Notes: []string{
					"参考价不是账单，不自动扣费；实际用量与套餐账单可能不同。",
					"已花费用量与累计时长按目标保留，换模型、重跑或重规划都不会清零。",
					"存在待核对的预算提醒：请先在预算入口继续、调整、暂停或停止，本次调整不会代为决定。",
				},
			},
		},
	}
	if staged {
		pv.CanDispatchAfterConfirm = true
	}
	return pv
}

func TestSteerPreviewBudgetImpactShowsGoalUsageAndRemaining(t *testing.T) {
	pv := steerBudgetPreviewFixture(true)
	flat := strings.Join(formatTaskSteerPreviewDetails(pv, 200, true), "\n")

	for _, want := range []string{
		"目标累计时间：12分34秒",
		"目标累计覆盖 2 个任务 / 3 次运行",
		"本任务参考用量（按币种，不换汇）：¥1.20",
		"目标累计参考用量（按币种，不换汇）：¥1.20",
		"USD 金额未知",
		"预算策略：已启用",
		"参考金额上限 ¥2.00",
		"剩余阈值：参考金额 ¥0.80",
		"累计时间 47分26秒",
		"预算提醒：参考费用已达提醒阈值（非扣款）（待处理（阻断重派发/调整），正等待你的决定）",
		"继续本次 / 调额/调整策略 / 暂停任务 / 停止任务",
		"本次调整不会代为决定预算提醒",
		"按 Ctrl+B 打开预算提醒",
		"确认后仅暂存待生效调整",
		"重规划派发（新运行）",
		"子任务尚未结算用量",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("预算展示缺少 %q\n--- 渲染 ---\n%s", want, flat)
		}
	}
	if strings.Contains(flat, "CNY ¥0.00") {
		t.Fatalf("未知用量不得写成零金额：\n%s", flat)
	}
}

func TestSteerPreviewBudgetImpactKeepsUnknownsWithoutZero(t *testing.T) {
	pv := steerBudgetPreviewFixture(false)
	b := pv.CostImpact.Budget
	b.CumulativeWallMs = 0
	b.GoalUsage = nil
	b.SpentByCurrency = nil
	b.RemainingMicros = nil
	b.RemainingTimeMs = nil
	b.BudgetUnknown = true
	b.UnknownReasons = []string{"预算币种存在未知用量，无法判断剩余额度；未知用量不按零元处理。"}
	flat := strings.Join(formatTaskSteerPreviewDetails(pv, 200, false), "\n")

	for _, want := range []string{
		"目标累计时间：未知（后台未返回累计时长，不按零处理）",
		"本任务参考用量：未知（后台未返回分币种用量，不按零处理）",
		"剩余阈值：参考金额 未知",
		"累计时间 未知",
		"预算余额未知",
		"未知用量不按零元处理",
		"返回任务后按 Ctrl+B 打开预算提醒",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("未知预算展示缺少 %q\n--- 渲染 ---\n%s", want, flat)
		}
	}
	for _, banned := range []string{"¥0.00", "0 分", "0分0秒"} {
		if strings.Contains(flat, banned) {
			t.Fatalf("未知值不得写成 %q：\n%s", banned, flat)
		}
	}
}

func TestSteerCtrlBOpensExistingBudgetAlert(t *testing.T) {
	m := newModel(&fakeTaskBudgetCaller{}, "", uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "inst-a"}})
	m.taskBudget.instanceID = "inst-a"
	m.taskBudget.taskID = "task-steer-budget-1"
	m.taskBudget.alert = &uiprotocol.TaskBudgetAlertOut{
		ID: "alert-1", Status: uiprotocol.TaskBudgetAlertPending, Blocking: true,
		AllowedActions: []string{uiprotocol.TaskBudgetActionContinue, uiprotocol.TaskBudgetActionStop},
	}
	m.steer.open = true
	m.steer.step = taskSteerStepEdit
	m.steer.preview = steerBudgetPreviewFixture(true)

	if !m.steerBudgetEntryAvailable(m.steer.preview) {
		t.Fatal("当前任务已有预算提醒时应有可用的预算入口")
	}
	next, cmd := m.handleTaskSteerKey(tea.KeyPressMsg{Code: 'b', Mod: tea.ModCtrl})
	m = next.(*model)
	if cmd != nil || !m.taskBudget.alertOpen {
		t.Fatalf("Ctrl+B 应直接打开现有预算提醒弹窗：cmd=%v open=%v", cmd != nil, m.taskBudget.alertOpen)
	}
	if m.steer.preview == nil || !m.steer.open {
		t.Fatal("打开预算入口不得关闭调整界面或丢失预览")
	}
}

func TestSteerBudgetEntryDoesNotCrossTasks(t *testing.T) {
	m := newModel(&fakeTaskBudgetCaller{}, "", uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "inst-a"}})
	m.taskBudget.instanceID = "inst-a"
	m.taskBudget.taskID = "task-other"
	m.taskBudget.alert = &uiprotocol.TaskBudgetAlertOut{
		ID: "alert-other", Status: uiprotocol.TaskBudgetAlertPending, Blocking: true,
	}
	m.steer.open = true
	m.steer.step = taskSteerStepEdit
	m.steer.preview = steerBudgetPreviewFixture(true)
	m.steer.preview.TaskID = "task-steer-budget-1"

	if m.steerBudgetEntryAvailable(m.steer.preview) {
		t.Fatal("切换目标后不得复用其他任务的预算提醒入口")
	}
	flat := strings.Join(formatTaskSteerPreviewDetails(m.steer.preview, 200, m.steerBudgetEntryAvailable(m.steer.preview)), "\n")
	if strings.Contains(flat, "预算入口：按 Ctrl+B 打开预算提醒") {
		t.Fatalf("跨任务时不得承诺可直接打开的预算入口：\n%s", flat)
	}
	if !strings.Contains(flat, "返回任务后按 Ctrl+B 打开预算提醒") {
		t.Fatalf("仍应给出通用预算入口提示：\n%s", flat)
	}
}

func TestSteerBudgetLinesHandleMissingBudget(t *testing.T) {
	flat := strings.Join(formatTaskSteerBudgetLines(nil, 200, true), "\n")
	if !strings.Contains(flat, "后台未返回预算明细") || !strings.Contains(flat, "不按零处理") {
		t.Fatalf("缺少 budget 字段时应明确未知：\n%s", flat)
	}
}
