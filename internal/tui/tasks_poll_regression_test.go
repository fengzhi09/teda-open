package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// 提交后详情页的轮询自行续期：夹具只模拟有限轮数，并且周期刷新确实执行过。
// 这条用例曾经挂起，原因是夹具把自续轮询无限执行，每轮真等一秒。

// 写请求绑定表单选项携带的后台实例，幂等键另算，两者互不混用。

// 取消确认后先显示 cancel_requested；只有后台事件报告 canceled 才显示已取消。
func TestTaskCancelShowsCanceledOnlyAfterBackendConfirms(t *testing.T) {
	confirmed := false
	routes := taskRoutes(t)
	routes[uiprotocol.FuncTasksEvents] = func(args map[string]any, base uiprotocol.Base) any {
		stage := "running"
		if confirmed {
			stage = "canceled"
		}
		// 取消命令把修订推进到 4；清理完成只改阶段、不再递增修订，与真实后台一致。
		revision := uint64(3)
		if confirmed {
			revision = 4
		}
		return uiprotocol.TasksEventsOut{Base: base, TaskID: asString(args["task_id"]),
			NextSeq: 2, Revision: revision, Stage: stage}
	}
	client, fb := newBackend(t, routes)
	m := newModel(client, "", taskCaps())
	m.mode = modeTasks
	m.width, m.height = 100, 30
	m.tasks.input.Focus()

	drain(t, m, m.openTaskDetail("task-1"))
	m.confirmTaskAction(actionCancel)
	drain(t, m, m.performTaskAction())
	if !contains(m.taskDetailHeader(), "cancel_requested") {
		t.Fatalf("取消后应先显示 cancel_requested，实际 %q", m.taskDetailHeader())
	}
	if contains(m.taskDetailHeader(), "已取消") {
		t.Fatalf("后台确认清理前不得显示已取消，实际 %q", m.taskDetailHeader())
	}

	confirmed = true
	_, cmd := m.Update(taskPollMsg{gen: m.tasks.gen, taskID: m.tasks.taskID})
	drain(t, m, cmd)
	if !contains(m.taskDetailHeader(), "已取消") {
		t.Fatalf("后台报告 canceled 后应显示已取消，实际 %q", m.taskDetailHeader())
	}

	// 关闭详情只是收起界面：不发取消，后台任务继续。
	m.handleTaskKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.tasks.screen != taskScreenHome {
		t.Fatalf("Esc 应回到主页，实际 %d", m.tasks.screen)
	}
	if fb.count(uiprotocol.FuncTasksCancel) != 1 {
		t.Fatalf("关闭详情不得再发取消，实际 %d 次", fb.count(uiprotocol.FuncTasksCancel))
	}
	if _, cmd := m.pollTasks(taskPollMsg{gen: m.tasks.gen, taskID: m.tasks.taskID}); cmd != nil {
		t.Fatal("离开详情后不得继续轮询")
	}
}

// 主页 Enter 先识别 G/ 命令与 N@task 语法，不会误开会话。
