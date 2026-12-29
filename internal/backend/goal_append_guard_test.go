package backend

import (
	"context"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

// TestBoardAppendGoalAllowsStaleLinkAndNoRuntime 验证运行时已不存在的失效关联与无运行时的已有目标
// 都不会被当成仍在运行的任务挡住追加。
func TestBoardAppendGoalAllowsStaleLinkAndNoRuntime(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	st, g := createCodingBoardGoal(t, svc, "失效关联目标", "任务已从运行时移除")
	linked, _, err := st.LinkTask(goalbook.LinkTaskInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "cmd-guard-stale-link", ExpectedRevision: g.Revision},
		GoalID:      g.ID,
		TaskID:      "task-removed-from-runtime",
	})
	if err != nil {
		t.Fatal(err)
	}
	appended := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-guard-stale-append", ExpectedBackendInstanceID: svc.InstanceID(),
		Action: uiprotocol.BoardActionAppendGoal, GoalID: g.ID, ExpectedRevision: linked.Revision,
		Objective: "失效关联不阻塞追加",
	})
	if appended.Receipt == nil || appended.Receipt.Revision <= linked.Revision {
		t.Fatalf("stale link must not block append: %+v", appended.Receipt)
	}

	noRuntime := &Service{tasks: &taskService{cfg: TasksConfig{}}}
	if prob := noRuntime.guardGoalAppendWhileTaskBusy(context.Background(), st, g.ID); prob != nil {
		t.Fatalf("goal without task runtime must keep original append flow, got %+v", prob)
	}
}
