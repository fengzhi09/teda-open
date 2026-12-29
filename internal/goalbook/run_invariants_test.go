package goalbook

import (
	"errors"
	"testing"
)

func TestRecordDeliveryRejectsFailedOrMissingRunAndCrossGoalInvocation(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-dlv", "交付不变量")
	g1 := mustGoal(t, s, "goal-dlv-1", top.ID, "目标1")
	g2 := mustGoal(t, s, "goal-dlv-2", top.ID, "目标2")

	started, startRec, err := s.StartRun(StartRunInput{
		CommandMeta:  CommandMeta{CommandID: "g1-start-fail", ExpectedRevision: g1.Revision},
		GoalID:       g1.ID,
		InvocationID: "inv-shared",
	})
	if err != nil {
		t.Fatalf("StartRun g1: %v", err)
	}
	failedGoal, _, err := s.FinishRun(FinishRunInput{
		CommandMeta: CommandMeta{CommandID: "g1-finish-fail", ExpectedRevision: started.Revision},
		GoalID:      g1.ID,
		RunID:       startRec.ResultID,
		Status:      "failed",
		Summary:     "跨店被拒",
	})
	if err != nil {
		t.Fatalf("FinishRun failed: %v", err)
	}

	// 不得向 failed 运行落盘有效交付。
	if _, _, err := s.RecordDelivery(RecordDeliveryInput{
		CommandMeta: CommandMeta{CommandID: "dlv-on-failed", ExpectedRevision: failedGoal.Revision},
		GoalID:      g1.ID,
		Delivery:    Delivery{Kind: "presales_draft", RunID: startRec.ResultID, Draft: "非法成功稿"},
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("向 failed 运行落盘交付必须返回 ErrConflict，实际 %v", err)
	}

	// 不得向不存在的 RunID 落盘有效交付。
	if _, _, err := s.RecordDelivery(RecordDeliveryInput{
		CommandMeta: CommandMeta{CommandID: "dlv-on-missing", ExpectedRevision: failedGoal.Revision},
		GoalID:      g1.ID,
		Delivery:    Delivery{Kind: "presales_draft", RunID: "run_missing", Draft: "孤儿草稿"},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("向不存在运行落盘交付必须返回 ErrNotFound，实际 %v", err)
	}

	// 不得将已 failed 的运行覆写成 succeeded。
	if _, _, err := s.FinishRun(FinishRunInput{
		CommandMeta: CommandMeta{CommandID: "g1-flip-succeeded", ExpectedRevision: failedGoal.Revision},
		GoalID:      g1.ID,
		RunID:       startRec.ResultID,
		Status:      "succeeded",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("failed 运行不得覆写为 succeeded，实际 %v", err)
	}

	// 跨目标复用同一 InvocationID 必须被拒绝。
	if _, _, err := s.StartRun(StartRunInput{
		CommandMeta:  CommandMeta{CommandID: "g2-start-dup-inv", ExpectedRevision: g2.Revision},
		GoalID:       g2.ID,
		InvocationID: "inv-shared",
	}); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("跨目标复用 InvocationID 必须返回 ErrIdempotencyMismatch，实际 %v", err)
	}

	stored1, _ := s.GetGoal(g1.ID)
	stored2, _ := s.GetGoal(g2.ID)
	if len(stored1.Deliveries) != 0 || stored1.Runs[0].Status != "failed" {
		t.Fatalf("失败目标不得留下交付且终态应保持 failed: runs=%+v deliveries=%+v", stored1.Runs, stored1.Deliveries)
	}
	if len(stored2.Runs) != 0 {
		t.Fatalf("被拒目标不得留下运行: %+v", stored2.Runs)
	}
}

func TestTaskLinkLatestActiveAndAgentPreserved(t *testing.T) {
	s := openStore(t, t.TempDir())
	top := mustTopic(t, s, "top-link", "关联测试")
	g, _, err := s.CreateGoal(CreateGoalInput{
		CommandID: "goal-link",
		TopicID:   top.ID,
		Title:     "编码目标",
		Suite:     &SuiteBinding{SuiteID: "teda/coding", SuiteRevision: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	g, _, err = s.LinkTask(LinkTaskInput{
		CommandMeta: CommandMeta{CommandID: "link-1", ExpectedRevision: g.Revision},
		GoalID:      g.ID, TaskID: "task-1", Agent: "codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	if link, ok := g.ActiveTaskLink(); !ok || link.TaskID != "task-1" || link.Agent != "codex" || link.SpecRevision != g.SpecRevision {
		t.Fatalf("unexpected active link after LinkTask: ok=%v link=%+v", ok, link)
	}

	// 落盘交付调用 linkGoalTask(agent="") 不得清空原 TaskLink.Agent。
	g, startRec, err := s.StartRun(StartRunInput{
		CommandMeta: CommandMeta{CommandID: "run-start-1", ExpectedRevision: g.Revision},
		GoalID:      g.ID, RunID: "run-1", TaskID: "task-1", Agent: "codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err = s.FinishRun(FinishRunInput{
		CommandMeta: CommandMeta{CommandID: "run-fin-1", ExpectedRevision: g.Revision},
		GoalID:      g.ID, RunID: startRec.ResultID, Status: "succeeded",
		Delivery: &Delivery{Kind: "coding_patch", TaskID: "task-1", Summary: "done"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if link, ok := g.ActiveTaskLink(); !ok || link.Agent != "codex" {
		t.Fatalf("delivery must preserve TaskLink.Agent, got ok=%v link=%+v", ok, link)
	}

	// 新任务关联按修订号覆盖旧关联成为 LatestTaskLink。
	g, _, err = s.LinkTask(LinkTaskInput{
		CommandMeta: CommandMeta{CommandID: "link-2", ExpectedRevision: g.Revision},
		GoalID:      g.ID, TaskID: "task-2", Agent: "mcode",
	})
	if err != nil {
		t.Fatal(err)
	}
	if link, ok := g.LatestTaskLink("teda/coding"); !ok || link.TaskID != "task-2" {
		t.Fatalf("expected task-2 as latest coding link, got ok=%v link=%+v", ok, link)
	}

	// 规格修订后 ActiveTaskLink 失效；取消目标后 ActiveTaskLink 亦返回 false。
	newObj := "修订后的目标"
	gSpec, _, err := s.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "upd-spec", ExpectedRevision: g.Revision},
		GoalID:      g.ID, Objective: &newObj,
	})
	if err != nil {
		t.Fatal(err)
	}
	if link, ok := gSpec.ActiveTaskLink(); ok {
		t.Fatalf("spec revision change must invalidate ActiveTaskLink, got %+v", link)
	}
	gCanceled, _, err := s.CancelGoal(TransitionInput{
		CommandMeta: CommandMeta{CommandID: "cancel-g", ExpectedRevision: gSpec.Revision},
		GoalID:      g.ID, Reason: "cancel",
	})
	if err != nil {
		t.Fatal(err)
	}
	if link, ok := gCanceled.ActiveTaskLink(); ok {
		t.Fatalf("canceled goal must not have ActiveTaskLink, got %+v", link)
	}
}
