package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func sendChatKey(m *model, msg tea.KeyPressMsg) *model {
	next, _ := m.Update(msg)
	return next.(*model)
}

func makeLongBlockEntries() []uiprotocol.ChatEntry {
	longLines := make([]string, 0, 36)
	for i := 1; i <= 36; i++ {
		longLines = append(longLines, fmt.Sprintf("长输出第%02d行：用于验证块内独立滚动与完整查看", i))
	}
	return []uiprotocol.ChatEntry{
		{Seq: 1, Kind: "user", Text: "第一轮提问：请生成详细清单"},
		{Seq: 2, Kind: "assistant", Text: strings.Join(longLines, "\n")},
		{Seq: 3, Kind: "user", Text: "第二轮追问：再补充摘要"},
		{Seq: 4, Kind: "assistant", Text: "第二轮回复第01行：摘要开头\n" + strings.Repeat("补充详情行\n", 24) + "第二轮回复末行END"},
		{Seq: 5, Kind: "user", Text: "第三轮确认"},
	}
}

// TestBudgetSettingsAndReaderMouseWheelAndPgKeys 验证预算设置弹窗 PgUp/PgDn/滚轮及阅读器滚轮均正常工作且不影响其它页面。
func TestBudgetSettingsAndReaderMouseWheelAndPgKeys(t *testing.T) {
	m, _, _ := newChatTestModel(t)
	m.Update(tea.WindowSizeMsg{Width: 50, Height: 20})
	m.mode = modeBudget
	m.budget.loaded = true
	m.budget.field = 0

	next, _ := m.Update(tea.MouseWheelMsg{X: 5, Y: 5, Button: tea.MouseWheelDown})
	m = next.(*model)
	if m.budget.field != 1 {
		t.Fatalf("预算设置弹窗滚轮向下应移动到下一项，实际 field=%d", m.budget.field)
	}
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyPgDown})
	if m.budget.field <= 1 {
		t.Fatalf("预算设置弹窗 PgDn 应向下翻动字段，实际 field=%d", m.budget.field)
	}
	afterPgDn := m.budget.field
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	if m.budget.field >= afterPgDn {
		t.Fatalf("预算设置弹窗 PgUp 应向上翻回字段：before=%d after=%d", afterPgDn, m.budget.field)
	}

	// 阅读器弹窗滚轮支持
	m.mode = modeReader
	m.reader.vp.SetWidth(46)
	m.reader.vp.SetHeight(10)
	lines := make([]string, 30)
	for i := range lines {
		lines[i] = fmt.Sprintf("阅读器内容第%02d行", i+1)
	}
	m.reader.vp.SetContent(strings.Join(lines, "\n"))
	next, _ = m.Update(tea.MouseWheelMsg{X: 5, Y: 5, Button: tea.MouseWheelDown})
	m = next.(*model)
	if m.reader.vp.YOffset() == 0 {
		t.Fatal("阅读器滚轮向下应滚动正文")
	}
}

// TestChatHelpBlocksAccidentalSendAndBudgetNoWrap 验证帮助弹窗不误发消息、预算设置弹窗顶底不绕回、焦点点击选块与候选不抢占。
func TestChatHelpBlocksAccidentalSendAndBudgetNoWrap(t *testing.T) {
	m, _, f := newChatTestModel(t)
	m.Update(tea.WindowSizeMsg{Width: 50, Height: 20})
	m.chat.ref = "conv-1"
	m.chat.entries = makeLongBlockEntries()
	m.chat.input.SetValue("草稿原文")

	// 帮助打开时按 Enter 和字母不发送、不改草稿
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyF1})
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = sendChatKey(m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if f.sends != 0 || m.chat.input.Value() != "草稿原文" {
		t.Fatalf("帮助打开时不得误发送或改草稿：sends=%d draft=%q", f.sends, m.chat.input.Value())
	}
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyEsc})

	// 候选菜单打开时，Tab/Up/Down 仍归候选菜单；按 F3 收起候选并进焦点且保留草稿
	m.chat.menu.active = true
	m.chat.menu.candidates = []Candidate{{ID: "suite-a", Label: "套件A"}, {ID: "suite-b", Label: "套件B"}}
	m.chat.menu.cursor = 0
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.chat.menu.cursor != 1 || m.chatUI.focus {
		t.Fatalf("候选打开时 Down 应移动候选而不抢焦点：cursor=%d focus=%v", m.chat.menu.cursor, m.chatUI.focus)
	}
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyF3})
	if !m.chatUI.focus || m.chat.menu.active || m.chat.input.Value() != "草稿原文" {
		t.Fatalf("F3 应收起候选并进入输出块焦点且留稿：focus=%v menu=%v draft=%q",
			m.chatUI.focus, m.chat.menu.active, m.chat.input.Value())
	}

	// 焦点态中鼠标点击第一块行区域（折叠后滚到顶，点击块1所在行）可选中对应块
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyEnter}) // 折叠块4
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyHome})  // 折叠块上 Home 滚到转录顶
	next, _ := m.Update(tea.MouseClickMsg{X: 5, Y: 1, Button: tea.MouseLeft})
	m = next.(*model)
	if m.chatUI.selectedKey != 1 {
		t.Fatalf("焦点态点击顶部第一块应选中块 1，实际 selectedKey=%d", m.chatUI.selectedKey)
	}

	// 预算设置弹窗在首项按 PgUp/滚轮向上不绕回底部，在末项按 PgDn/滚轮向下不绕回顶部
	m.mode = modeBudget
	m.budget.loaded = true
	m.budget.field = 0
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	next, _ = m.Update(tea.MouseWheelMsg{X: 5, Y: 5, Button: tea.MouseWheelUp})
	m = next.(*model)
	if m.budget.field != 0 {
		t.Fatalf("预算设置首项 PgUp/滚轮向上不得绕回底部，实际 field=%d", m.budget.field)
	}
	lastField := len(budgetFields) - 1
	m.budget.field = lastField
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyPgDown})
	next, _ = m.Update(tea.MouseWheelMsg{X: 5, Y: 5, Button: tea.MouseWheelDown})
	m = next.(*model)
	if m.budget.field != lastField {
		t.Fatalf("预算设置末项 PgDn/滚轮向下不得绕回顶部，实际 field=%d", m.budget.field)
	}
}
