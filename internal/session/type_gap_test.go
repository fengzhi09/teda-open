package session

import (
	"strings"
	"testing"
)

// unknownTopRow 是带显式回合标识的未知顶层类型记录，全部字段都是合成数据。
func unknownTopRow(turnID string) map[string]any {
	return map[string]any{"type": "future_transport_error", "payload": map[string]any{"turn_id": turnID, "detail": "synthetic"}}
}

// unknownPayloadRow 是带显式回合标识的未知 payload 类型记录。
func unknownPayloadRow(turnID string) map[string]any {
	return map[string]any{"type": "event_msg", "payload": map[string]any{"type": "future_event", "turn_id": turnID, "detail": "synthetic"}}
}

func gapsContaining(snap *Snapshot, want string) []Gap {
	var out []Gap
	for _, g := range snap.Gaps {
		if strings.Contains(g.Message, want) {
			out = append(out, g)
		}
	}
	return out
}

func headRow() map[string]any {
	return map[string]any{"type": "session_meta", "payload": map[string]any{"id": "synthetic", "cwd": "/work"}}
}

// 同一回合的同一种未知类型合并为一条缺口，但每条原始记录仍是独立事件。

// 不同未知类型、顶层与 payload 之间互不合并。

// 合并后的类型名仍必须经过控制序列过滤与凭据遮蔽。
func TestMergedUnknownTypeGapMessageStaysSafe(t *testing.T) {
	const canary = "CANARY-9f1c-do-not-leak"
	raw := "future_[31mapi_key=" + canary
	rows := []map[string]any{headRow()}
	for i := 0; i < 3; i++ {
		rows = append(rows, map[string]any{"type": raw, "payload": map[string]any{"turn_id": "t1", "detail": "synthetic"}})
	}
	snap := openLog(t, "merge-safe.jsonl", jsonLines(t, rows))

	got := gapsContaining(snap, "未知顶层类型")
	if len(got) != 1 || !strings.Contains(got[0].Message, "共出现 3 条") {
		t.Fatalf("三条同类型记录应合并为一条：%+v", snap.Gaps)
	}
	if strings.Contains(got[0].Message, "") || strings.Contains(got[0].Message, canary) {
		t.Fatalf("合并缺口文案未清洗控制序列或凭据：%q", got[0].Message)
	}
	for _, ev := range snap.Events {
		if strings.Contains(ev.Raw, canary) || strings.Contains(ev.Raw, "") {
			t.Fatalf("事件正文未清洗：%q", ev.Raw)
		}
	}
}
