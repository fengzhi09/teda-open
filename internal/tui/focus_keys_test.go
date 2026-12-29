package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// typeIntoTask 逐字符发送 KeyPressMsg，模拟真实终端的输入顺序。
func typeIntoTask(t *testing.T, m *model, text string) {
	t.Helper()
	for _, r := range text {
		_, cmd := m.handleTaskKey(tea.KeyPressMsg{Code: r, Text: string(r)})
		drain(t, m, cmd)
	}
}

// taskActionCalls 统计输入期间不得出现的后台写操作与产物读取。
func taskActionCalls(fb *fakeBackend) int {
	total := 0
	for _, name := range []string{
		uiprotocol.FuncTasksRespond, uiprotocol.FuncTasksRetry, uiprotocol.FuncTasksCancel,
		uiprotocol.FuncTasksSubmit, uiprotocol.FuncArtifactsGet,
	} {
		total += fb.count(name)
	}
	return total
}
