package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// chatFake 是离线假后台的状态：不启动任何 Agent，只走真实 JSON 往返。
type chatFake struct {
	stage   string
	fail    bool
	sends   int
	closes  int
	entries []uiprotocol.ChatEntry
}

func chatSnap(base uiprotocol.Base, ref, stage string, entries []uiprotocol.ChatEntry) uiprotocol.ChatOut {
	if ref == "" {
		ref = "conv-1"
	}
	return uiprotocol.ChatOut{Base: base, ConversationRef: ref, AgentRef: "mcode", Stage: stage,
		LastCommandID: "cmd", Entries: append([]uiprotocol.ChatEntry(nil), entries...)}
}

func chatRoutes(f *chatFake) map[string]route {
	return map[string]route{
		uiprotocol.FuncChatSend: func(args map[string]any, base uiprotocol.Base) any {
			f.sends++
			if f.fail {
				return &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: "对话服务暂时不可用。"}
			}
			f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "user", Text: asString(args["text"])})
			return chatSnap(base, asString(args["conversation_ref"]), f.stage, f.entries)
		},
		uiprotocol.FuncChatGet: func(args map[string]any, base uiprotocol.Base) any {
			if len(f.entries) > 0 && f.entries[len(f.entries)-1].Kind == "user" {
				last := f.entries[len(f.entries)-1]
				f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "assistant", Text: "回复：" + last.Text})
			}
			return chatSnap(base, asString(args["conversation_ref"]), "idle", f.entries)
		},
		uiprotocol.FuncChatClose: func(args map[string]any, base uiprotocol.Base) any {
			f.closes++
			return uiprotocol.ChatCloseOut{Base: base, ConversationRef: asString(args["conversation_ref"]), Status: "closed"}
		},
		uiprotocol.FuncSourcesList: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.SourcesListOut{Base: base}
		},
	}
}

func chatCaps() uiprotocol.CapabilitiesOut {
	return uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "test-instance"}, Chat: uiprotocol.ChatCapabilities{
		Agents: []uiprotocol.ChatAgent{
			{Ref: "mcode", Label: "mcode", Available: true},
			{Ref: "codex-acp", Label: "Codex ACP 适配器", Available: false, UnavailableReason: "未找到可执行程序：codex-acp。"},
		},
	}}
}

func newChatTestModel(t *testing.T) (*model, *fakeBackend, *chatFake) {
	t.Helper()
	f := &chatFake{stage: "responding"}
	client, fb := newBackend(t, chatRoutes(f))
	m := newChatModel(client, chatCaps())
	m.width, m.height = 100, 30
	return m, fb, f
}

// step 执行一条命令并把结果交回模型，返回模型要求运行时接着执行的命令；Batch 按运行时语义拆成多条逐条执行。
// 只有对话消息引出的后续命令（轮询）需要继续；光标闪烁会无限自续，运行时由协程承载，这里不投递。
func (m *model) step(cmd tea.Cmd) (*model, tea.Cmd) {
	var follow tea.Cmd
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		if cmd, queue = queue[0], queue[1:]; cmd == nil {
			continue
		}
		switch msg := cmd().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		default:
			next, more := m.Update(msg)
			m, follow = next.(*model), nil
			if _, chat := msg.(chatMsg); chat {
				follow = more
			}
		}
	}
	return m, follow
}

// runCmd 驱动消息循环，直到对话不再引出后续命令。
func runCmd(m *model, cmd tea.Cmd) *model {
	m, follow := m.step(cmd)
	for follow != nil {
		m, follow = m.step(follow)
	}
	return m
}

// press 按运行时投递的真实按键构造消息：带修饰键或具名键没有 Text，否则 String() 只返回 Text。
func (m *model) press(code rune, mod tea.KeyMod) *model {
	msg := tea.KeyPressMsg{Code: code, Mod: mod}
	if mod == 0 && code >= 0x20 && code != 0x7f {
		msg.Text = string(code)
	}
	next, _ := m.handleChatKey(msg)
	return next.(*model)
}

func (m *model) view() string { return m.View().Content }

// 首屏没有对话时，状态行要告诉用户 Tab 可以切换 Agent。
