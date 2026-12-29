package tui

import (
	tea "charm.land/bubbletea/v2"
)

// typeHome 逐字输入，只模拟按键，不触发任何命令。
func typeHome(m *model, text string) {
	for _, r := range text {
		m.handleTaskKey(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// 列表对应当前输入且处于选择时，Enter 选行只记录引用：不再列任务，不打开详情，不离开主页。

// 列表显示后输入改成别的命令，Enter 执行新命令，不会误选旧列表的行。

// 对象名没输入完整时 Enter 不执行任何命令，也不发任何请求。

// Esc 取消选择但保留草稿；之后的 Enter 重新列出，而不是静默选中旧行。

// 较早请求的列表回执迟到时，不得覆盖新输入对应的列表，也不能让新输入选中旧行。
