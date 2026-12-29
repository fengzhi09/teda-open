package backend

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/conversation"
	"teda/internal/uiprotocol"
)

func TestChatHistoryGuardSaveRedactsUntrustedRecord(t *testing.T) {
	_, _, workspace := isolateHistoryData(t)
	store, err := newChatHistoryStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	rec := historyTestRecord(historyTestRef)
	rec.Stage = conversation.StageCancelled
	rec.Title = "密码：guard_title_chinese Bearer guard_title_bearer 普通中文标题"
	rec.Entries[0].Text = "普通中文正文保持不变\n密码：guard_chinese_secret\n口令：guard_passphrase\nAPI_KEY=guard_key\nBearer guard_no_key_bearer\nsk-guard_standalone_12345\n-----BEGIN PRIVATE KEY-----\nGUARD_PRIVATE_CANARY\n-----END PRIVATE KEY-----"
	if err := store.save(rec); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(store.partition, chatHistoryFileName(historyTestRef))
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, secret := range []string{"guard_title_chinese", "guard_title_bearer", "guard_chinese_secret",
		"guard_passphrase", "guard_key", "guard_no_key_bearer", "guard_standalone_12345", "GUARD_PRIVATE_CANARY"} {
		if strings.Contains(text, secret) {
			t.Fatalf("save 边界泄漏未由调用者预处理的凭据 %q：%s", secret, text)
		}
	}
	for _, visible := range []string{"普通中文标题", "普通中文正文保持不变", "[已遮蔽]", "回答正文"} {
		if !strings.Contains(text, visible) {
			t.Fatalf("save 脱敏不得破坏可见正文 %q：%s", visible, text)
		}
	}
	loaded, err := store.read(historyTestRef)
	if err != nil || loaded.Stage != conversation.StageCancelled || len(loaded.Entries) != 2 {
		t.Fatalf("cancelled 记录读取不符：%+v err=%v", loaded, err)
	}
	entries, err := os.ReadDir(store.partition)
	if err != nil || len(entries) != 1 {
		t.Fatalf("脱敏写入不得遗留临时文件：entries=%v err=%v", entries, err)
	}
}

func TestChatHistoryGuardCancelledPersistsAndClosesVisibleTranscript(t *testing.T) {
	_, _, workspace := isolateHistoryData(t)
	svc := newHistoryService(t, workspace, nil)
	defer svc.Close()
	snap := conversation.Snapshot{ConversationRef: historyTestRef, AgentRef: "mcode", Stage: conversation.StageCancelled,
		Entries: []conversation.Entry{
			{Seq: 1, Kind: "user", Text: "密码：cancelled_chinese Bearer cancelled_user_bearer\n如何处理中断？"},
			{Seq: 2, Kind: "error", Text: "CANCELLED_RAW_ERROR_MUST_NOT_PERSIST"},
			{Seq: 3, Kind: "assistant", Text: "API_KEY=cancelled_assistant_key\n已中断前的可见正文"},
		}}
	svc.persistChatHistorySnapshot(snap)
	svc.persistChatHistorySnapshot(snap)
	rec, err := svc.history.read(historyTestRef)
	if err != nil || rec.Revision != 1 || rec.Stage != conversation.StageCancelled || len(rec.Entries) != 2 {
		t.Fatalf("cancelled 终态必须保存且重复 Get 不追加：%+v err=%v", rec, err)
	}
	raw, err := os.ReadFile(filepath.Join(svc.history.partition, chatHistoryFileName(historyTestRef)))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"cancelled_chinese", "cancelled_user_bearer", "cancelled_assistant_key", "CANCELLED_RAW_ERROR_MUST_NOT_PERSIST"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("cancelled 落盘记录泄漏 %q：%s", secret, raw)
		}
	}
	if !strings.Contains(string(raw), "已中断前的可见正文") || !strings.Contains(string(raw), "如何处理中断？") {
		t.Fatalf("cancelled 记录丢失用户提问或可见正文：%s", raw)
	}
	svc.closeChatHistorySnapshot(snap, true)
	closed, err := svc.history.read(historyTestRef)
	if err != nil || closed.Revision != 2 || closed.Stage != conversation.StageClosed || len(closed.Entries) != 2 {
		t.Fatalf("关闭 cancelled 对话不得丢失确定转录：%+v err=%v", closed, err)
	}
}

func TestChatHistoryGuardPublicIDsCannotResumeOrExposeNativeRef(t *testing.T) {
	_, _, workspace := isolateHistoryData(t)
	svc := newHistoryService(t, workspace, nil)
	defer svc.Close()
	rec := historyTestRecord(historyTestRef)
	rec.Stage = conversation.StageIdle
	if err := svc.history.save(rec); err != nil {
		t.Fatal(err)
	}
	items, _, partial := svc.listChatHistorySources("")
	publicID := chatHistoryPublicID(historyTestRef)
	if partial || len(items) != 1 || items[0].NativeID != publicID || validChatHistoryRef(publicID) {
		t.Fatalf("历史列表必须使用不可续接的摘要代号：%+v publicID=%q", items, publicID)
	}
	if strings.Contains(fmt.Sprint(items), historyTestRef) {
		t.Fatalf("历史列表泄漏真实 conversation ref：%+v", items)
	}
	opened, prob := svc.openSnapshot(context.Background(), uiprotocol.SessionOpenArgs{SourceRef: items[0].SourceRef})
	if prob != nil {
		t.Fatalf("打开只读历史失败：%+v", prob)
	}
	entry, ok := svc.lookupSnapshot(opened.SnapshotRef)
	if !ok || entry.src.nativeID != historyTestRef || entry.src.path != "" {
		t.Fatalf("内部来源必须保留真实 nativeID 且不得暴露宿主路径：%+v ok=%v", entry, ok)
	}
	if entry.snap.Path != "teda://history/"+publicID || strings.Contains(fmt.Sprint(entry.snap), historyTestRef) {
		t.Fatalf("只读快照泄漏真实会话引用或使用了错误路径：%+v", entry.snap)
	}
	if _, err := svc.chat.Send("teda", publicID, "resume", "不得续接"); err == nil {
		t.Fatal("摘要代号不得用于续接真实对话")
	}
}
