package tui

import (
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// newChatFlowModel 建立离线对话界面并替换读取路由；终端固定 80 列，验证默认配置下的真实布局。
func newChatFlowModel(t *testing.T, get func(*chatFake) route) (*model, *fakeBackend, *chatFake) {
	t.Helper()
	f := &chatFake{stage: "responding"}
	routes := chatRoutes(f)
	routes[uiprotocol.FuncChatGet] = get(f)
	client, fb := newBackend(t, routes)
	m := newChatModel(client, chatCaps())
	m.width, m.height = 80, 24
	return m, fb, f
}

// chatFlowStep 逐条执行命令并交回界面，等同真实消息循环；runCmd 会丢弃消息带出的后续命令。
func chatFlowStep(m *model, cmd tea.Cmd) *model {
	for cmd != nil {
		msg := cmd()
		if msg == nil {
			break
		}
		next, more := m.Update(msg)
		m, cmd = next.(*model), more
	}
	return m
}

// chatFlowLongEntries 生成超过一屏的历史，每条一行。
func chatFlowLongEntries(n int) []uiprotocol.ChatEntry {
	entries := []uiprotocol.ChatEntry{}
	for i := 1; i <= n; i++ {
		kind := "assistant"
		if i%2 == 1 {
			kind = "user"
		}
		entries = append(entries, uiprotocol.ChatEntry{Seq: i, Kind: kind, Text: "第" + strconv.Itoa(i) + "条" + strings.Repeat("段", 30)})
	}
	return entries
}

// chatFlowMod 按带修饰键的字符键；不带 Text，键名才是 ctrl+h 而不是字母 h。
func chatFlowMod(m *model, code rune, mod tea.KeyMod) *model {
	next, _ := m.handleChatKey(tea.KeyPressMsg{Code: code, Mod: mod})
	return next.(*model)
}
