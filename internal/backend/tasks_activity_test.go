package backend

import (
	"testing"
	"time"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
)

// TestTaskActivityProjectionOnlyForActiveRun 锁定“回看历史”与“当前活跃”的口径：
// 只有任务仍在执行且存在 ActiveRun 时才下发 latest_activity，终态/等待/暂停/对账阶段一律不下发。
func TestTaskActivityProjectionOnlyForActiveRun(t *testing.T) {
	at := time.Date(2026, 12, 14, 12, 10, 0, 0, time.UTC)
	activeRun := &taskruntime.RunView{Run: "run-active", GrantEpoch: 3, StartedAt: at.Add(-time.Minute), Attempt: 2}
	lastRun := &taskruntime.RunView{Run: "run-last", GrantEpoch: 2, StartedAt: at.Add(-time.Hour), Attempt: 1}
	activity := &taskruntime.ActivityView{
		Kind:       string(runmodel.EventAssistantText),
		Run:        "run-active",
		GrantEpoch: 3,
		Phase:      taskruntime.UsagePhaseImplement,
		At:         at,
	}
	lastRunActivity := &taskruntime.ActivityView{
		Kind:       string(runmodel.EventAssistantText),
		Run:        "run-last",
		GrantEpoch: 2,
		Phase:      taskruntime.UsagePhaseImplement,
		At:         at,
	}

	activeStages := []taskruntime.Stage{
		taskruntime.StageStarting, taskruntime.StageRunning, taskruntime.StageFreezing, taskruntime.StageVerifying,
	}
	for _, stage := range activeStages {
		v := taskruntime.TaskView{ID: "t-0123456789abcdef", Stage: stage, GrantEpoch: 3, ActiveRun: activeRun, LastRun: lastRun, LatestActivity: activity}
		if got := newTaskService(nil).detail(v).LatestActivity; got == nil || got.Run != "run-active" {
			t.Fatalf("活跃阶段 %s 应下发当前运行活动，got %+v", stage, got)
		}
	}

	inactiveStages := []taskruntime.Stage{
		taskruntime.StageSucceeded, taskruntime.StageFailed, taskruntime.StageVerificationFail, taskruntime.StageCanceled,
		taskruntime.StagePaused, taskruntime.StagePendingReview, taskruntime.StageReconciling,
		taskruntime.StageCancelRequested, taskruntime.StagePauseRequested,
	}
	for _, stage := range inactiveStages {
		v := taskruntime.TaskView{ID: "t-0123456789abcdef", Stage: stage, GrantEpoch: 3, ActiveRun: activeRun, LastRun: lastRun, LatestActivity: activity}
		if got := newTaskService(nil).detail(v).LatestActivity; got != nil {
			t.Fatalf("非活跃阶段 %s 不得下发 latest_activity，got %+v", stage, got)
		}
	}

	// 已结束任务只剩 LastRun：即使活动绑定 LastRun 也不得当作当前进展（审计事件仍保留在事件列表中）
	finished := taskruntime.TaskView{ID: "t-0123456789abcdef", Stage: taskruntime.StageSucceeded, GrantEpoch: 2, LastRun: lastRun, LatestActivity: lastRunActivity}
	out := newTaskService(nil).detail(finished)
	if out.LatestActivity != nil {
		t.Fatalf("终态任务不得回退 LastRun 冒充活动，got %+v", out.LatestActivity)
	}
	if len(out.Runs) != 1 || out.Runs[0].Run != "run-last" {
		t.Fatalf("终态任务仍应保留历史 Run 审计信息，got %+v", out.Runs)
	}
}
