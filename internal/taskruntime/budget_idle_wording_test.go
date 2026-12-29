package taskruntime

import (
	"strings"
	"testing"
	"time"

	"teda/internal/budget"
	"teda/internal/runmodel"
)

// TestBudgetIdleAlertSummaryDistinguishesWindowFromRealProgress 锁定提醒卡口径（F065）：
// 无进展时长按策略窗口重新计时（策略生效/延长、继续、运行切换），文案必须说明是哪一段，
// 并与“距最近一次可验证进展”的真实时长分列展示；真实进展时刻与用户选定的提醒时点都不得被改写。
func TestBudgetIdleAlertSummaryDistinguishesWindowFromRealProgress(t *testing.T) {
	base := time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC)
	policy := &runmodel.BudgetPolicy{Enabled: true, IdleTimeout: 7 * time.Second}

	newRecord := func() *taskRecord {
		return &taskRecord{
			ID:         "t-f065",
			GoalID:     "g-f065",
			Stage:      StageRunning,
			GrantEpoch: 1,
			Attempts:   1,
			Active: &runRecord{
				Spec:    runmodel.RunSpec{Run: "run-f065", GrantEpoch: 1, Attempt: 1},
				Started: base,
			},
			Budget: &budgetState{
				PolicyRevision: 1,
				Policy:         policy,
				PolicyScope:    runmodel.BudgetBindTask,
				// 12:00:00 有真实可验证进展
				ProgressAt: base,
				// 12:00:06 策略生效/继续后重新计时
				IdleBaselineAt: base.Add(6 * time.Second),
			},
			LastActivity: &ActivityView{
				Kind: string(runmodel.EventAssistantText), Run: "run-f065", GrantEpoch: 1, At: base,
			},
		}
	}

	// 1. 提醒时：窗口已 8s（阈值 7s），真实进展距现在 14s，两者必须分列
	rec := newRecord()
	obs := buildControlObservation(rec, base.Add(14*time.Second), workerTimingSnapshot{})
	if obs.Time.IdleElapsed != 8*time.Second {
		t.Fatalf("IdleElapsed 应按策略窗口计时 6s，got %v", obs.Time.IdleElapsed)
	}
	if !obs.Time.IdleWindowStartedAt.Equal(base.Add(6 * time.Second)) {
		t.Fatalf("IdleWindowStartedAt 应为本段窗口起点 12:00:06，got %v", obs.Time.IdleWindowStartedAt)
	}
	if !obs.Time.LastProgressAt.Equal(base) {
		t.Fatalf("LastProgressAt 应保持真实进展 12:00:00，got %v", obs.Time.LastProgressAt)
	}

	eval, err := evaluateTaskBudget(rec, base.Add(14*time.Second), workerTimingSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	summary := ""
	for _, tr := range eval.Triggers {
		if tr.Kind == budget.TriggerIdle {
			summary = tr.Summary
		}
	}
	if summary == "" {
		t.Fatalf("应触发无进展提醒：%+v", eval.Triggers)
	}
	if strings.Contains(summary, "距最近可验证进展已无进展") {
		t.Fatalf("提醒文案不得再把策略窗口说成“距最近可验证进展”：%q", summary)
	}
	for _, want := range []string{
		"本段策略计时自 " + base.Add(6*time.Second).Format(time.RFC3339) + " 起已无新进展 8s（阈值 7s）",
		"距最近一次可验证进展 14s",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("提醒文案应包含 %q，got %q", want, summary)
		}
	}

	// 2. 延长/继续只移动窗口起点，真实进展时刻保持不变
	rec.Budget.IdleBaselineAt = base.Add(8 * time.Second)
	obs = buildControlObservation(rec, base.Add(14*time.Second), workerTimingSnapshot{})
	if obs.Time.IdleElapsed != 6*time.Second || !obs.Time.IdleWindowStartedAt.Equal(base.Add(8*time.Second)) {
		t.Fatalf("继续/延长后窗口应从新起点计时：%+v", obs.Time)
	}
	if !obs.Time.LastProgressAt.Equal(base) {
		t.Fatalf("继续/延长不得改写真实进展时刻：%v", obs.Time.LastProgressAt)
	}

	// 3. 运行切换：新运行没有进展证据时，真实进展保持未知，文案不得借用上一轮
	switched := newRecord()
	switched.Active = &runRecord{
		Spec:    runmodel.RunSpec{Run: "run-next", GrantEpoch: 2, Attempt: 2},
		Started: base.Add(30 * time.Second),
	}
	switched.GrantEpoch = 2
	switched.Attempts = 2
	switched.Budget = &budgetState{PolicyRevision: 1, Policy: policy, PolicyScope: runmodel.BudgetBindTask, IdleBaselineAt: base.Add(30 * time.Second)}
	switched.LastActivity = &ActivityView{Kind: string(runmodel.EventAssistantText), Run: "run-f065", GrantEpoch: 1, At: base}

	obs = buildControlObservation(switched, base.Add(40*time.Second), workerTimingSnapshot{})
	if !obs.Time.LastProgressAt.IsZero() {
		t.Fatalf("新运行无进展证据时 LastProgressAt 必须未知，got %v", obs.Time.LastProgressAt)
	}
	eval, err = evaluateTaskBudget(switched, base.Add(40*time.Second), workerTimingSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	summary = ""
	for _, tr := range eval.Triggers {
		if tr.Kind == budget.TriggerIdle {
			summary = tr.Summary
		}
	}
	if !strings.Contains(summary, "最近一次可验证进展未知") {
		t.Fatalf("无真实进展证据时应明确说明未知：%q", summary)
	}
	if strings.Contains(summary, "距最近一次可验证进展") {
		t.Fatalf("未知时不得伪造真实进展时长：%q", summary)
	}
}

// TestBudgetWaitingUserWithExplicitCallTimeoutKeepsProjectionUnknown 补 rv65pay 遗留探针：
// 显式 CallTimeout 策略下，等待用户期间只读投影仍必须返回 call/idle 未知（不把提醒基线当作调用起点）；
// 策略评估侧则保留用户显式选定的提醒参考时点，两侧口径互不污染。
func TestBudgetWaitingUserWithExplicitCallTimeoutKeepsProjectionUnknown(t *testing.T) {
	base := time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC)
	rec := &taskRecord{
		ID:         "t-wait",
		GoalID:     "g-wait",
		Stage:      StageRunning,
		GrantEpoch: 1,
		Attempts:   1,
		Active: &runRecord{
			Spec:    runmodel.RunSpec{Run: "run-wait", GrantEpoch: 1, Attempt: 1},
			Started: base,
		},
		Pending: []pendingRecord{{
			Request: runmodel.PermissionRequest{Run: "run-wait", GrantEpoch: 1, Command: "perm-1", Argv: []string{"ls"}, Purpose: "列出目录"},
			At:      base.Add(3 * time.Second),
		}},
		Budget: &budgetState{
			PolicyRevision: 1,
			Policy: &runmodel.BudgetPolicy{
				Enabled:     true,
				IdleTimeout: 5 * time.Second,
				CallTimeout: 30 * time.Second,
			},
			PolicyScope:    runmodel.BudgetBindTask,
			ProgressAt:     base,
			IdleBaselineAt: base,
			CallBaselineAt: base.Add(2 * time.Second),
		},
		LastActivity: &ActivityView{
			Kind: string(runmodel.EventAssistantText), Run: "run-wait", GrantEpoch: 1, At: base,
		},
	}
	now := base.Add(20 * time.Second)

	// 只读投影：等待用户期间 call/idle 一律未知，绝不把 CallBaselineAt 当作在途调用起点
	view := budgetObservation(rec, now, workerTimingSnapshot{})
	if !view.WaitingUser {
		t.Fatalf("应处于等待用户状态：%+v", view)
	}
	if view.CallElapsed != 0 || view.CallScope != CallTimingScopeNone {
		t.Fatalf("等待用户期间只读投影不得伪造在途调用：%+v", view)
	}
	if view.IdleElapsed != 0 {
		t.Fatalf("等待用户期间只读投影不得累计无进展：%+v", view)
	}
	if !view.LastProgressAt.Equal(base) {
		t.Fatalf("真实进展时刻必须保留：%v", view.LastProgressAt)
	}

	// 策略评估：显式 CallTimeout 保留用户选定的提醒参考时点，但等待用户不触发无进展
	obs := buildControlObservation(rec, now, workerTimingSnapshot{})
	if obs.Time.CallElapsed != 18*time.Second {
		t.Fatalf("显式 CallTimeout 下策略评估应按提醒基线计时 18s，got %v", obs.Time.CallElapsed)
	}
	if obs.Time.IdleElapsed != 0 || !obs.Time.IdleWindowStartedAt.IsZero() {
		t.Fatalf("等待用户期间不得累计无进展：%+v", obs.Time)
	}
	if !obs.Time.LastProgressAt.Equal(base) {
		t.Fatalf("策略评估不得改写真实进展时刻：%v", obs.Time.LastProgressAt)
	}
}
