package tui

import (
	tea "charm.land/bubbletea/v2"
)

// paste 按运行时投递的真实粘贴事件走顶层 Update，不直接改输入框。
func (m *model) paste(text string) *model {
	next, _ := m.Update(tea.PasteMsg{Content: text})
	return next.(*model)
}
