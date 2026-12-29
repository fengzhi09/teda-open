package backend

import (
	"context"
	"strings"
	"testing"

	"teda/internal/conversation"
	"teda/internal/uiprotocol"
)

func TestChatHistoryReadbackPlanningProvenance(t *testing.T) {
	_, _, workspace := isolateHistoryData(t)
	const ref = "chat-fedcba9876543210fedcba98"
	const firstWrite = "2026-12-23T05:06:07.123456789Z"
	const text = "待对照的改进点 password=history_retest_secret 其余内容"
	svc := newHistoryService(t, workspace, nil)
	svc.persistChatHistorySnapshot(conversation.Snapshot{
		ConversationRef: ref, AgentRef: "mcode", Stage: conversation.StageIdle,
		Entries: []conversation.Entry{
			{Seq: 1, Kind: "user", Text: text, PlanningAction: "retest", CreatedAt: firstWrite},
			{Seq: 2, Kind: "user", Text: text},
		},
	})
	svc.Close()

	restarted := newHistoryService(t, workspace, nil)
	defer restarted.Close()
	ctx := context.Background()
	items, _, _, notice := restarted.listSessions(ctx, chatHistoryPublicID(ref))
	if len(items) != 1 {
		t.Fatalf("无法找到已保存转录：%+v %+v", items, notice)
	}
	opened, prob := restarted.openSnapshot(ctx, uiprotocol.SessionOpenArgs{SourceRef: items[0].SourceRef})
	if prob != nil || len(opened.Page.Entries) != 2 {
		t.Fatalf("无法只读打开转录：%+v %+v", opened, prob)
	}
	entries := opened.Page.Entries
	if entries[0].CreatedAt != firstWrite || entries[1].CreatedAt != "" {
		t.Fatalf("重开后未保留真实消息时间，或错误补齐旧消息时间：%+v", entries)
	}
	page, prob := restarted.timeline(ctx, uiprotocol.SessionTimelineArgs{SnapshotRef: opened.SnapshotRef})
	if prob != nil || len(page.Page.Entries) != 2 || page.Page.Entries[0].CreatedAt != firstWrite || page.Page.Entries[1].CreatedAt != "" {
		t.Fatalf("回看时消息时间不一致：%+v %+v", page, prob)
	}
	if entries[0].Name != "系统规划" || entries[1].Name != "user" || entries[0].Summary != entries[1].Summary ||
		strings.Contains(entries[0].Summary, "history_retest_secret") {
		t.Fatalf("来源没有按真实写入保留，或正文未脱敏：%+v", entries)
	}
}
