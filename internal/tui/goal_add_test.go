package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// goalAddEnter 在当前页面输入 G/add 命令并回车，返回 Enter 带出的命令。
func goalAddEnter(t *testing.T, m *model, text string) {
	t.Helper()
	m.tasks.input.SetValue("")
	typeIntoTask(t, m, text)
	_, cmd := m.handleTaskKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	drain(t, m, cmd)
}

// 没有当前任务：G/add 打开预填的新建表单，只是编辑；确认后走 ui.goals.start 原地建立持久目标并开工。

// 没有内容且没有当前任务：仍打开空表单，行为与之前一致。

// 已有加载完成的任务：G/add 走原来的追加确认页，确认发送一次，重复的 Enter 不再发。

// 任务标识已有但详情还没读到：不能当成没有任务而另建，也不发送任何请求。
