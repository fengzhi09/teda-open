package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func i64Ptr(v int64) *int64 { return &v }

// waitingActivityModel 构造一个处于“等待模型下一步”阶段、带两条转录的模型，用于真实渲染去重测试。
func waitingActivityModel(t *testing.T, width, height int) *model {
	t.Helper()
	m, _, _ := newChatTestModel(t)
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m.chat.ref = "conv-dedup"
	m.chat.agentRef = "mcode"
	m.chat.stage = "responding"
	m.chat.gen = 1
	m.chat.polling = true
	m.chat.entries = []uiprotocol.ChatEntry{
		{Seq: 1, Kind: "user", Text: "看看目录"},
		{Seq: 2, Kind: "assistant", Text: "已经列出目录。"},
	}
	m.applyChatSnapshot(uiprotocol.ChatOut{
		ConversationRef: "conv-dedup", AgentRef: "mcode", Stage: "responding",
		Entries: m.chat.entries,
		Activity: &uiprotocol.ChatActivity{
			Phase: uiprotocol.ChatActivityWaitingModel, AgentRef: "mcode", AgentName: "mcode",
			Step: 2, MaxSteps: 16, ElapsedMS: 12000, SinceLastEventMS: i64Ptr(10000),
			LastAction: &uiprotocol.ChatActivityAction{
				Step: 1, Op: uiprotocol.ChatActivityOpList, Target: ".", Outcome: uiprotocol.ChatActivityOutcomeOK,
			},
		},
	})
	return m
}

func statusLine(m *model) string {
	lines := strings.Split(m.view(), "\n")
	return strings.TrimRight(lines[len(lines)-1], " ")
}

func countOccurrences(s, sub string) int {
	return strings.Count(s, sub)
}

// TestChatActivityDedupStatusWhenBlockShown 验证活动块真实显示时，底栏不再重复耗时与 Esc 停止，
// 换成不重复的实用提示；队列摘要、停止确认等其他状态不被覆盖。
func TestChatActivityDedupStatusWhenBlockShown(t *testing.T) {
	m := waitingActivityModel(t, 102, 30)
	v := m.view()
	for _, want := range []string{"[等待中]", "已列出目录，等待模型下一步", "已耗时 12s", "Esc 停止", "已经列出目录。"} {
		if !strings.Contains(v, want) {
			t.Fatalf("活动块与正文应完整显示 %q：\n%s", want, v)
		}
	}
	if got := statusLine(m); got != "回复中可继续编辑草稿；PgUp/PgDn 翻看对话记录，F3/F5 选块折叠。" {
		t.Fatalf("活动块已显示时底栏应换成不重复的实用提示：%q\n%s", got, v)
	}
	if countOccurrences(v, "已耗时 12s") != 1 || countOccurrences(v, "Esc 停止") != 1 {
		t.Fatalf("耗时与 Esc 停止各只应出现一次：\n%s", v)
	}

	// 活动块未显示（F1 帮助打开）时不存在去重问题；关闭后恢复。
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyF1})
	if strings.Contains(statusLine(m), "回复中可继续编辑草稿") {
		t.Fatalf("帮助页期间不应显示去重提示：%q", statusLine(m))
	}
	m = sendChatKey(m, tea.KeyPressMsg{Code: tea.KeyEsc})

	// 底栏带队列摘要时不得被去重提示遮盖。
	m.chat.queue.items = append(m.chat.queue.items, chatQueuedItem{commandID: "cmd-1", text: "下一条", convGen: m.chat.convGen, convRef: m.chat.ref})
	m.chat.notice += " " + m.chatQueueStatusSummary()
	got := statusLine(m)
	if !strings.Contains(got, "待发 1 条") {
		t.Fatalf("带队列摘要的状态不得被去重提示覆盖：%q", got)
	}

	// 停止确认提示不得被去重提示遮盖。
	m.chat.queue.items = nil
	m.chat.cancelPendingNotice = true
	m.chat.notice = chatActivityStatusNotice(m.chat.activity, true)
	if got := statusLine(m); !strings.Contains(got, "停止尚未确认") {
		t.Fatalf("停止确认提示不得被去重提示覆盖：%q", got)
	}
}
