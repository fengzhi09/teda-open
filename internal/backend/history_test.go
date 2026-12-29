package backend

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/conversation"
	"teda/internal/sessioncatalog"
)

const historyTestRef = "chat-0123456789abcdef01234567"

type historyEmptyProvider struct{}

func (historyEmptyProvider) Name() string { return "history-empty" }
func (historyEmptyProvider) Note() string { return "synthetic" }
func (historyEmptyProvider) List(context.Context, string) ([]sessioncatalog.Entry, error) {
	return []sessioncatalog.Entry{}, nil
}

func historyTestRecord(ref string) chatHistoryRecord {
	return chatHistoryRecord{Format: chatHistoryFormat, ConversationRef: ref, AgentRef: "mcode",
		Title: "password=title_secret API_KEY=title_key", Stage: conversation.StageFailed,
		Entries: []chatHistoryEntry{
			{Seq: 1, Kind: "user", Text: "password=user_secret token=user_token API_KEY=user_key\nAuthorization: Bearer user_bearer\nsk-synthetic_history_key_12345\n-----BEGIN PRIVATE KEY-----\nPRIVATE_BODY_CANARY\n-----END PRIVATE KEY-----"},
			{Seq: 2, Kind: "status", Text: "STATUS_MUST_NOT_PERSIST"},
			{Seq: 3, Kind: "error", Text: "RAW_ERROR_MUST_NOT_PERSIST"},
			{Seq: 4, Kind: "assistant", Text: "API_KEY=assistant_key\nBearer assistant_bearer\nsk-assistant_secret_98765\n回答正文"},
			{Seq: 5, Kind: "tool", Text: "TOOL_MUST_NOT_PERSIST"},
			{Seq: 6, Kind: "thinking", Text: "THINKING_MUST_NOT_PERSIST"},
		}}
}

func isolateHistoryData(t *testing.T) (home, data, workspace string) {
	t.Helper()
	home = t.TempDir()
	data = filepath.Join(home, "data")
	workspace = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", data)
	return home, data, workspace
}

func newHistoryService(t *testing.T, workspace string, logger *slog.Logger) *Service {
	t.Helper()
	svc, err := New(Config{Workspace: workspace, Token: chatTestToken,
		Providers:          []sessioncatalog.Provider{historyEmptyProvider{}},
		BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"), Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestChatHistoryStoreRedactionPermissionsAndWorkspaceIsolation(t *testing.T) {
	home, data, workspace := isolateHistoryData(t)
	otherWorkspace := t.TempDir()
	store, err := newChatHistoryStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newChatHistoryStore(otherWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	rec := historyTestRecord(historyTestRef)
	if err := store.save(rec); err != nil {
		t.Fatal(err)
	}
	// 重复轮次快照不得追加条目或产生第二个文件。
	if err := store.save(rec); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(store.partition, chatHistoryFileName(historyTestRef))
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, secret := range []string{"title_secret", "title_key", "user_secret", "user_token", "user_key", "user_bearer",
		"PRIVATE_BODY_CANARY", "assistant_key", "assistant_bearer", "synthetic_history_key_12345", "assistant_secret_98765",
		"STATUS_MUST_NOT_PERSIST", "RAW_ERROR_MUST_NOT_PERSIST", "TOOL_MUST_NOT_PERSIST", "THINKING_MUST_NOT_PERSIST",
		home, data, workspace} {
		if strings.Contains(text, secret) {
			t.Fatalf("脱敏后的历史不得包含 %q", secret)
		}
	}
	for _, kind := range []string{`"kind":"status"`, `"kind":"error"`, `"kind":"tool"`, `"kind":"thinking"`} {
		if strings.Contains(text, kind) {
			t.Fatalf("历史只能保存用户与助手转录，发现 %s", kind)
		}
	}
	if !strings.Contains(text, "[已遮蔽]") || !strings.Contains(text, `"kind":"assistant"`) {
		t.Fatalf("脱敏占位或助手正文缺失：%s", text)
	}
	for _, path := range []string{store.root, store.partition} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("历史目录必须为私有 0700：%s %v", path, info.Mode())
		}
	}
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("历史文件必须为普通 0600 文件：%v %v", info, err)
	}
	entries, err := os.ReadDir(store.partition)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("重复保存不得留下临时文件或重复记录：%d", len(entries))
	}
	loaded, err := store.read(historyTestRef)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Revision != 1 || loaded.bytes != len(raw) || len(loaded.Entries) != 2 || loaded.Entries[0].Seq != 1 || loaded.Entries[1].Seq != 4 {
		t.Fatalf("重复保存后的记录不符：%+v", loaded)
	}
	list, truncated, err := store.list()
	if err != nil || truncated || len(list) != 1 || list[0].ConversationRef != historyTestRef {
		t.Fatalf("当前项目列举不符：len=%d truncated=%v err=%v", len(list), truncated, err)
	}
	if _, err := other.read(historyTestRef); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("其它项目不得读到当前项目记录：%v", err)
	}
	if list, truncated, err := other.list(); err != nil || truncated || len(list) != 0 {
		t.Fatalf("其它项目必须为空：len=%d truncated=%v err=%v", len(list), truncated, err)
	}
}

func TestChatHistoryCloseSkipsStreamingAndLogsIOFailure(t *testing.T) {
	_, _, workspace := isolateHistoryData(t)
	svc := newHistoryService(t, workspace, nil)
	defer svc.Close()
	complete := conversation.Snapshot{ConversationRef: historyTestRef, AgentRef: "mcode", Stage: conversation.StageIdle,
		Entries: []conversation.Entry{{Seq: 1, Kind: "user", Text: "完整问题"}, {Seq: 2, Kind: "assistant", Text: "完整回答"}}}
	svc.persistChatHistorySnapshot(complete)
	streaming := complete
	streaming.Stage = conversation.StageResponding
	streaming.Entries = append(append([]conversation.Entry{}, complete.Entries...),
		conversation.Entry{Seq: 3, Kind: "user", Text: "STREAMING_USER_CANARY"},
		conversation.Entry{Seq: 4, Kind: "assistant", Text: "STREAMING_ASSISTANT_CANARY"})
	svc.persistChatHistorySnapshot(streaming)
	svc.closeChatHistorySnapshot(streaming, true)
	rec, err := svc.history.read(historyTestRef)
	if err != nil || rec.Stage != conversation.StageClosed || len(rec.Entries) != 2 {
		t.Fatalf("关闭时不得保存流式片段：%+v err=%v", rec, err)
	}
	for _, entry := range rec.Entries {
		if strings.Contains(entry.Text, "STREAMING_") {
			t.Fatalf("流式正文被写入历史：%+v", rec)
		}
	}

	var logs bytes.Buffer
	failing := newHistoryService(t, workspace, slog.New(slog.NewTextHandler(&logs, nil)))
	// 同一进程的独立 store 指向相同分区；把分区替换为文件，模拟不可写数据目录。
	if err := os.RemoveAll(failing.history.partition); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(failing.history.partition, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	failing.storeChatHistorySnapshot(complete)
	if !strings.Contains(logs.String(), "operation=保存") || !strings.Contains(logs.String(), "category=invalid_or_insecure") {
		t.Fatalf("IO 失败必须可诊断且不得 panic：%s", logs.String())
	}
	failing.Close()
}
