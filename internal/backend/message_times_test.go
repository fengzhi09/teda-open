//go:build unix

package backend

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"teda/internal/conversation"
	"teda/internal/uiprotocol"
)

// 回退后旧版会重写正文。相同序号的不同消息不能继承时间，损坏或不受信的时间文件不能使正文消失。
func TestChatHistoryOptionalTimeIndex(t *testing.T) {
	_, _, workspace := isolateHistoryData(t)
	store, err := newChatHistoryStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	const when = "2026-12-29T09:00:00Z"
	r := chatHistoryRecord{Format: chatHistoryFormat, ConversationRef: historyTestRef, AgentRef: "mcode", Stage: conversation.StageIdle,
		Entries: []chatHistoryEntry{{Seq: 1, Kind: "user", Text: "同一序号", CreatedAt: when}}}
	if err := store.save(r); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(store.partition, chatHistoryFileName(historyTestRef))
	index := file + ".times"
	body, err := os.ReadFile(file)
	if err != nil || bytes.Contains(body, []byte("created_at")) {
		t.Fatal("旧版严格解码无法读取新增字段", err)
	}
	times, err := os.ReadFile(index)
	if err != nil || bytes.Contains(times, []byte("同一序号")) || bytes.Contains(times, []byte(historyTestRef)) {
		t.Fatal("索引缺失或含原文", err)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(text, stamp string) {
		t.Helper()
		rec, err := store.read(historyTestRef)
		if err != nil || len(rec.Entries) != 1 || rec.Entries[0].Text != text || rec.Entries[0].CreatedAt != stamp {
			t.Fatalf("正文或时间误关联：%+v %v", rec, err)
		}
	}
	check("同一序号", when)
	write(file, bytes.ReplaceAll(body, []byte("同一序号"), []byte("不同消息")))
	check("不同消息", "")
	write(file, body)
	write(index, []byte("{"))
	check("同一序号", "")
	write(index, times)
	if err := os.Chmod(index, 0644); err != nil {
		t.Fatal(err)
	}
	check("同一序号", "")
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	check("同一序号", "")
	target := filepath.Join(t.TempDir(), "other")
	write(target, times)
	if err := os.Symlink(target, index); err != nil {
		t.Fatal(err)
	}
	check("同一序号", "")
	r.Stage = conversation.StageClosed
	if err := store.save(r); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(index); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("写正文替换了不受信的索引链接")
	}
	check("同一序号", "")
}

// 旧版重写后追加的轮次缺少时间。变更某条回复也不能从同一轮的原回复借用时间。
func TestGoalConversationTimeIndexAcrossRewrite(t *testing.T) {
	_, _, workspace := isolateHistoryData(t)
	svc := newHistoryService(t, workspace, nil)
	defer svc.Close()
	const id = "restored"
	const inputAt = "2026-12-29T09:00:00Z"
	const replyAt = "2026-12-29T09:00:01Z"
	if err := svc.goalTurnLedger(id, true, func(records *[]goalTurnRecord) error {
		*records = []goalTurnRecord{{Instance: "instance", Scope: "scope", Digest: "request", GoalConversationTurn: uiprotocol.GoalConversationTurn{Sequence: 1, CommandID: "cmd", Status: goalTurnComplete, Input: "提问", Reply: "原回复", InputAt: inputAt, ReplyAt: replyAt}}}
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	dir, name := svc.goalTurnLocation(id)
	path := filepath.Join(dir, name+".json")
	raw, err := os.ReadFile(path)
	var older []goalTurnRecord
	if err != nil || bytes.Contains(raw, []byte("input_at")) || bytes.Contains(raw, []byte("reply_at")) || json.Unmarshal(raw, &older) != nil {
		t.Fatal("目标正文未保留旧格式")
	}
	older = append(older, goalTurnRecord{GoalConversationTurn: uiprotocol.GoalConversationTurn{Sequence: 2, Input: "旧版新增"}})
	check := func(wantReply string) {
		t.Helper()
		data, err := json.Marshal(older)
		if err != nil || os.WriteFile(path, data, 0600) != nil {
			t.Fatal("无法写入旧格式")
		}
		if err := svc.goalTurnLedger(id, false, func(records *[]goalTurnRecord) error {
			if len(*records) != 2 || (*records)[0].InputAt != inputAt || (*records)[0].ReplyAt != wantReply || (*records)[1].InputAt != "" {
				t.Fatal("旧版重写后身份不符")
			}
			return nil
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	check(replyAt)
	older[0].Reply = "替换的回复"
	check("")
}
