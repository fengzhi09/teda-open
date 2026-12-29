package backend

import (
	"context"
	"slices"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/uiprotocol"
)

type observationCheckpointStack struct{ *fakeStack }

func (s observationCheckpointStack) Checkpoint(_ context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	return runmodel.Checkpoint{ID: "ckpt-observation", Task: spec.Task, Run: spec.Run, Baseline: spec.Baseline, TreeDigest: "checkpoint-digest"}, nil
}

func TestObservationGoalbookUsesVerifiedTaskBindingInMultiProject(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	env := newCodingTaskEnv(t, nil)
	other := t.TempDir()
	env.cfg.WorkspaceID = "custom-workspace"
	env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
	env.cfg.Tasks.Workspaces = append(env.cfg.Tasks.Workspaces, TaskWorkspace{
		Ref: "ws-other", Root: other, VerifierRefs: []string{"v-coding"},
	})
	backend := env.start(t, env.rtDir)
	board, prob := backend.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := board.CreateTopic(goalbook.CreateTopicInput{Title: "PRIVATE topic"})
	if err != nil {
		t.Fatal(err)
	}
	goal, _, err := board.CreateGoal(goalbook.CreateGoalInput{
		TopicID: topic.ID, Title: "PRIVATE goal", Objective: "PRIVATE objective",
		Suite: &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision,
			Dimensions: &goalbook.Dimensions{Intent: "modify_code"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := submitBoundCoding(t, backend.cli, backend.svc, goal, "submit-observed")
	unrelated, _, err := board.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "unrelated", Objective: "different goal"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = board.LinkTask(goalbook.LinkTaskInput{GoalID: unrelated.ID, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	args := uiprotocol.ObservationListArgs{
		ExpectedBackendInstanceID: backend.svc.InstanceID(), WorkspaceID: backend.svc.WorkspaceID(),
		WorkspaceRef: "ws-main", ProjectBinding: projectBinding(env.wsDir), Source: uiprotocol.ObservationGoalbook,
	}
	out := callOK[uiprotocol.ObservationListOut](t, backend.cli, uiprotocol.FuncObservationList, args)
	if len(out.Events) < 2 || !out.HistoryGap || !slices.ContainsFunc(out.Events, func(e uiprotocol.ObservationEvent) bool {
		return e.GoalID == goal.ID && e.TaskID == taskID && e.Action == "task_linked"
	}) {
		t.Fatalf("verified binding missing: %+v", out)
	}
	for _, event := range out.Events {
		if event.GoalID != goal.ID {
			t.Fatalf("unrelated task link treated as ownership: %+v", event)
		}
	}
	args.WorkspaceRef, args.ProjectBinding = "ws-other", projectBinding(other)
	out = callOK[uiprotocol.ObservationListOut](t, backend.cli, uiprotocol.FuncObservationList, args)
	if len(out.Events) != 0 || !out.HistoryGap {
		t.Fatalf("goals crossed project boundary: %+v", out)
	}
}
