package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// chatCursor 返回界面声明的真实光标位置；对话输入聚焦时必须存在，终端才能把输入法候选窗放在这里。
func chatCursor(t *testing.T, m *model) (int, int) {
	t.Helper()
	v := m.View()
	c := v.Cursor
	if c == nil {
		t.Fatalf("对话输入聚焦时应声明真实光标：\n%s", v.Content)
	}
	return c.Position.X, c.Position.Y
}

// key 发送不带 Text 的方向与控制键，和终端实际送达的一致。
func (m *model) key(code rune) *model {
	next, _ := m.handleChatKey(tea.KeyPressMsg{Code: code})
	return next.(*model)
}
