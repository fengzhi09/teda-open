package tui

import (
	"strings"
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

// TestGoalSlowProgressIgnoresStaleActivity 验证慢进展行不会被上一轮或已结束的活动骗过：
// 只报告真实静默，且终态/等待阶段保持原有静默提醒语义不变。
func TestGoalSlowProgressIgnoresStaleActivity(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	origNow := goalNow
	goalNow = func() time.Time { return base.Add(40 * time.Second) }
	t.Cleanup(func() { goalNow = origNow })

	makeTask := func(stage string, runs []uiprotocol.TaskRunOut, act *uiprotocol.TaskActivityOut) *uiprotocol.TaskDetailOut {
		epoch := uint64(0)
		if len(runs) > 0 {
			epoch = runs[0].GrantEpoch
		}
		return &uiprotocol.TaskDetailOut{
			TaskID: "t-f061", Stage: stage, GrantEpoch: epoch, Runs: runs, LatestActivity: act,
			CodingSOP: &uiprotocol.TaskCodingSOPOut{
				TotalSteps: 13,
				Nodes: []uiprotocol.TaskCodingSOPNodeOut{{
					ID: "implement", Ref: "l2.implement_change@1", Status: "running",
					StartedAt: base.Format(time.RFC3339),
				}},
			},
		}
	}
	curRun := uiprotocol.TaskRunOut{Run: "run-2", GrantEpoch: 2, Attempt: 2, StartedAt: base.Format(time.RFC3339)}
	staleActivity := &uiprotocol.TaskActivityOut{
		Kind: "command_started", Run: "run-2", GrantEpoch: 2, At: base.Add(39 * time.Second).Format(time.RFC3339),
	}

	// 上一轮（旧 Run）的“刚刚活动”不得压制真实静默提醒：Runs[0] 为旧运行、当前运行在后面
	staleRun := makeTask("running", []uiprotocol.TaskRunOut{
		{Run: "run-1", GrantEpoch: 1, Attempt: 1, StartedAt: base.Add(-time.Hour).Format(time.RFC3339)},
		{Run: "run-2", GrantEpoch: 2, Attempt: 2, StartedAt: base.Format(time.RFC3339)},
	}, &uiprotocol.TaskActivityOut{Kind: "command_started", Run: "run-1", GrantEpoch: 1, At: base.Add(39 * time.Second).Format(time.RFC3339)})
	staleRun.Attempts = 2
	staleRun.GrantEpoch = 2
	if line := goalSlowProgressLine(staleRun, "running", GoalControlStatus{}, GoalApprovalPrompt{}); !strings.Contains(line, "未收到新进展") {
		t.Fatalf("旧 Run 的活动不得掩盖真实静默：%q", line)
	}

	// 活动绑定当前 Run 但时间早于本轮启动 -> 同样视为静默
	early := makeTask("running", []uiprotocol.TaskRunOut{curRun}, &uiprotocol.TaskActivityOut{
		Kind: "command_started", Run: "run-2", GrantEpoch: 2, At: base.Add(-time.Second).Format(time.RFC3339),
	})
	if line := goalSlowProgressLine(early, "running", GoalControlStatus{}, GoalApprovalPrompt{}); !strings.Contains(line, "未收到新进展") {
		t.Fatalf("早于本轮的活动不得掩盖真实静默：%q", line)
	}

	// 终态仍保持静默提醒关闭（不得因活动残留复活“仍在进行中”）
	done := makeTask("succeeded", []uiprotocol.TaskRunOut{curRun}, staleActivity)
	if line := goalSlowProgressLine(done, "succeeded", GoalControlStatus{}, GoalApprovalPrompt{}); line != "" {
		t.Fatalf("终态不得输出慢进展行：%q", line)
	}

	// 在途且活动可信 -> 正常展示最近动作，不误报卡住
	live := makeTask("running", []uiprotocol.TaskRunOut{curRun}, staleActivity)
	if line := goalSlowProgressLine(live, "running", GoalControlStatus{}, GoalApprovalPrompt{}); !strings.Contains(line, "仍在进行中") || strings.Contains(line, "未收到新进展") {
		t.Fatalf("在途可信活动应显示最近动作与阶段进行中：%q", line)
	}
}
