package tui

import (
	"testing"

	"teda/internal/uiprotocol"
)

// taskRoutes 是假后台：任务函数全部走真实 JSON 往返，只是不执行任何真实编码任务。
func taskRoutes(t *testing.T) map[string]route {
	t.Helper()
	return map[string]route{
		uiprotocol.FuncBoardGet: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.BoardOut{Base: base, Topics: []uiprotocol.BoardTopic{}, Goals: []uiprotocol.BoardGoal{}, Suites: []uiprotocol.BoardSuiteInfo{}}
		},
		uiprotocol.FuncGoalsStart: func(args map[string]any, base uiprotocol.Base) any {
			detail := uiprotocol.TaskDetailOut{
				Base: base, TaskID: "task-goal-1", Revision: 1, Stage: "running",
				Goal: "整理检索单元", GoalMode: uiprotocol.TaskGoalHost,
			}
			return uiprotocol.GoalsStartOut{
				Base: base, CommandID: asString(args["command_id"]), GoalID: "goal-new-1", GoalRevision: 1,
				TopicID: "topic-new-1", TaskID: detail.TaskID, Task: &detail,
				SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision,
			}
		},
		uiprotocol.FuncTasksOptions: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TasksOptionsOut{
				Base: base,
				Profiles: []uiprotocol.TaskProfileOut{{
					Ref: "profile-codex", Label: "Codex", Agent: "codex",
					Model: "gpt-5-codex", ModelRef: "codex/main", Available: true, NetworkMode: "bridge",
				}},
				Workspaces: []uiprotocol.TaskWorkspaceOut{{
					Ref: "ws-demo", Label: "演示工程",
					ReadOnly: []uiprotocol.TaskRefOut{{Ref: "ro-spec", Label: "规格"}},
				}},
				Verifiers: []uiprotocol.TaskVerifierOut{{
					Ref: "ver-demo", Label: "库存验收", AllowedPaths: []string{"internal/"},
					Checks: []string{"库存提示"},
				}},
				GoalModes: []string{uiprotocol.TaskGoalHost},
				Capabilities: uiprotocol.TasksCapabilities{
					ExecutionAvailable: true, Mode: uiprotocol.TaskModePersistent,
					NativeGoal: true, CheckpointPause: true, MaxDeadlineSeconds: 3600,
				},
			}
		},
		uiprotocol.FuncTasksSubmit: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TaskDetailOut{
				Base: base, TaskID: "task-1", Revision: 1, Stage: "running",
				Goal: asString(args["goal"]), GoalMode: uiprotocol.TaskGoalHost,
				ProfileRef: asString(args["profile_ref"]), WorkspaceRef: asString(args["workspace_ref"]),
				VerifierRef: asString(args["verifier_ref"]),
			}
		},
		uiprotocol.FuncTasksList: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TasksListOut{
				Base: base,
				Tasks: []uiprotocol.TaskSummaryOut{
					{TaskID: "task-1", Stage: "running", Goal: "整理检索单元"},
				},
			}
		},
		uiprotocol.FuncTasksGet: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TaskDetailOut{
				Base: base, TaskID: asString(args["task_id"]), Revision: 3, Stage: "running",
				Goal: "整理检索单元", GoalMode: uiprotocol.TaskGoalHost,
				Pending: []uiprotocol.TaskPermissionOut{{
					PermissionRef: "perm-1", Run: "run-1", GrantEpoch: 2,
					Argv: []string{"go", "test", "./..."}, Purpose: "运行测试",
					Options: []string{uiprotocol.TaskPermissionAllowOnce, uiprotocol.TaskPermissionReject},
				}},
				Artifacts: []uiprotocol.TaskArtifactOut{{Ref: "patch/c1", Kind: "patch"}},
			}
		},
		uiprotocol.FuncTasksEvents: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TasksEventsOut{
				Base: base, TaskID: asString(args["task_id"]), NextSeq: 1,
				Revision: 3, Stage: "running",
				Events: []uiprotocol.TaskEventOut{{Seq: 1, Kind: "tool", Text: "读取文件"}},
			}
		},
		uiprotocol.FuncTasksRespond: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TaskDetailOut{
				Base: base, TaskID: asString(args["task_id"]), Revision: 4, Stage: "running",
			}
		},
		uiprotocol.FuncTasksCancel: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.TaskDetailOut{
				Base: base, TaskID: asString(args["task_id"]), Revision: 4, Stage: "cancel_requested",
			}
		},
		uiprotocol.FuncArtifactsGet: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.ArtifactsGetOut{
				Base: base, TaskID: asString(args["task_id"]), Ref: asString(args["ref"]),
				Data: "diff --git a/x b/x", NextOffset: 16, EOF: true,
			}
		},
	}
}

func newTaskModel(t *testing.T, caps uiprotocol.CapabilitiesOut) (*model, *fakeBackend) {
	t.Helper()
	client, fb := newBackend(t, taskRoutes(t))
	m := newModel(client, "", caps)
	m.mode = modeTasks
	m.width, m.height = 100, 30
	m.tasks.input.Focus()
	return m, fb
}

func taskCaps() uiprotocol.CapabilitiesOut {
	return uiprotocol.CapabilitiesOut{
		Tasks: uiprotocol.TasksCapabilities{
			ExecutionAvailable: true, Mode: uiprotocol.TaskModePersistent, NativeGoal: true,
		},
	}
}

func TestTaskCancelShowsRequestedBeforeCanceled(t *testing.T) {
	m, fb := newTaskModel(t, taskCaps())
	drain(t, m, m.openTaskDetail("task-1"))
	m.confirmTaskAction(actionCancel)
	drain(t, m, m.performTaskAction())
	if fb.count(uiprotocol.FuncTasksCancel) != 1 {
		t.Fatalf("应发送取消一次，实际 %d", fb.count(uiprotocol.FuncTasksCancel))
	}
	args := fb.argsOf(uiprotocol.FuncTasksCancel)[0]
	if asString(args["command_id"]) == "" {
		t.Fatal("取消必须带 command_id")
	}
	if asInt(args["expected_revision"]) != 3 {
		t.Fatalf("取消必须带期望修订，实际 %v", args["expected_revision"])
	}
	if !contains(m.taskDetailHeader(), "cancel_requested") {
		t.Fatalf("确认后应先显示 cancel_requested，实际 %q", m.taskDetailHeader())
	}
}

func contains(haystack, needle string) bool {
	return len(needle) == 0 || len(haystack) >= len(needle) &&
		(func() bool {
			for i := 0; i+len(needle) <= len(haystack); i++ {
				if haystack[i:i+len(needle)] == needle {
					return true
				}
			}
			return false
		})()
}
