package session

import (
	"testing"
)

// standardTurnLog 是标准的一回合序列：task_started、turn_context、两种用户镜像、
// 调用与回执、task_complete 全部带同一个 turn_id。
func standardTurnLog(t *testing.T) string {
	t.Helper()
	return jsonLines(t, []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": "synthetic", "cwd": "/work"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t1"}},
		{"type": "turn_context", "payload": map[string]any{"turn_id": "t1", "cwd": "/work"}},
		{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": "test"}}}},
		{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "test"}},
		{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "shell",
			"call_id": "a", "arguments": "{\"cmd\":\"false\"}"}},
		{"type": "response_item", "payload": map[string]any{"type": "function_call_output",
			"call_id": "a", "output": "{\"exit_code\":1,\"output\":\"failed\"}"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "t1"}},
	})
}

func openLog(t *testing.T, name, content string) *Snapshot {
	t.Helper()
	snap, err := Open(writeLog(t, name, content))
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestDifferentExplicitTurnIDsStartNewTurns(t *testing.T) {
	log := jsonLines(t, []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": "synthetic"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t1"}},
		{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "one"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "t1"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t2"}},
		{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "two"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "t2"}},
	})
	snap := openLog(t, "two.jsonl", log)
	want := map[int]int{1: 1, 2: 1, 3: 1, 4: 1, 5: 2, 6: 2, 7: 2}
	for _, ev := range snap.Events {
		if ev.Ref.Turn != want[ev.Ref.Line] {
			t.Fatalf("第 %d 行应属第 %d 回合，实际第 %d 回合", ev.Ref.Line, want[ev.Ref.Line], ev.Ref.Turn)
		}
	}
}

func TestOldFormatUserMirrorsStayOneTurnAndRealInputOpensNewTurn(t *testing.T) {
	log := jsonLines(t, []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": "synthetic"}},
		// 旧日志：没有 turn_id，同一条用户输入出现两种镜像。
		{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": "one"}}}},
		{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "one"}},
		{"type": "response_item", "payload": map[string]any{"type": "agent_message", "message": "ok"}},
		// 已有活动之后的用户输入是真实的新回合。
		{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "two"}},
		// 回合结束之后的用户输入同样是真实的新回合。
		{"type": "event_msg", "payload": map[string]any{"type": "task_complete"}},
		{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "three"}},
	})
	snap := openLog(t, "old.jsonl", log)
	want := map[int]int{1: 1, 2: 1, 3: 1, 4: 1, 5: 2, 6: 2, 7: 3}
	for _, ev := range snap.Events {
		if ev.Ref.Turn != want[ev.Ref.Line] {
			t.Fatalf("第 %d 行应属第 %d 回合，实际第 %d 回合", ev.Ref.Line, want[ev.Ref.Line], ev.Ref.Turn)
		}
	}
	if len(snap.Events) != 7 {
		t.Fatalf("所有记录都应保留为独立证据，实际 %d 条", len(snap.Events))
	}
	if !hasGap(snap, "镜像") {
		t.Fatalf("旧格式用户镜像应记录覆盖边界：%+v", snap.Gaps)
	}
}

func TestTurnCountCountsTurnsSeenBeforeTrailingLateRecord(t *testing.T) {
	log := jsonLines(t, []map[string]any{
		{"type": "session_meta", "payload": map[string]any{"id": "synthetic"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t1"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t2"}},
		{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "t1"}},
	})
	snap := openLog(t, "tail-late.jsonl", log)
	if last := snap.Events[len(snap.Events)-1].Ref.Turn; last != 1 {
		t.Fatalf("末尾晚到记录应仍属第 1 回合，实际第 %d 回合", last)
	}
	if got := snap.TurnCount(); got != 2 {
		t.Fatalf("末尾只有晚到旧回合记录时 TurnCount 仍应为 2，实际 %d", got)
	}
}
