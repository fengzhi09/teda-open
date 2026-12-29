package tui

import (
	tea "charm.land/bubbletea/v2"
)

// chatRefreshSend 像用户一样填入文本并按 Enter，只返回命令：命令未执行前发送一直在途。
func chatRefreshSend(m *model, text string) tea.Cmd {
	m.chat.input.SetValue(text)
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	return cmd
}
