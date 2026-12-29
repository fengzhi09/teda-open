package session

import (
	"encoding/json"
	"testing"
)

func rkCall(name, callID string, args map[string]any) map[string]any {
	data, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call", "name": name, "call_id": callID, "arguments": string(data)}}
}

func rkCallWithCwd(name, callID, cwd string, args map[string]any) map[string]any {
	row := rkCall(name, callID, args)
	row["payload"].(map[string]any)["cwd"] = cwd
	return row
}

func rkResult(callID string, code int) map[string]any {
	out, err := json.Marshal(map[string]any{"exit_code": code, "output": "synthetic"})
	if err != nil {
		panic(err)
	}
	return map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call_output", "call_id": callID, "output": string(out)}}
}

func rkMeta(cwd string) map[string]any {
	return map[string]any{"type": "session_meta", "payload": map[string]any{"id": "synthetic", "cwd": cwd}}
}

func rkOpen(t *testing.T, rows []map[string]any) *Snapshot {
	t.Helper()
	snap, err := Open(writeLog(t, "recovery.jsonl", jsonLines(t, rows)))
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func rkKeys(t *testing.T, s *Snapshot) map[string]string {
	t.Helper()
	keys := map[string]string{}
	for _, ev := range s.Events {
		if ev.Kind == Call {
			keys[ev.Ref.CallID] = ev.RecoveryKey
		}
	}
	return keys
}

// rkHasRecovery 复刻诊断层的配对条件：失败调用之后出现同键且成功的调用。
func rkHasRecovery(s *Snapshot) bool {
	for _, failed := range s.Events {
		if failed.Kind != Call || failed.Status != Failed || failed.RecoveryKey == "" {
			continue
		}
		for _, retry := range s.Events {
			if retry.Kind != Call || retry.RecoveryKey != failed.RecoveryKey {
				continue
			}
			if retry.Ref.Line > failed.Ref.Line && retry.Status == Success {
				return true
			}
		}
	}
	return false
}

// 嵌套 arguments 里的 workdir 必须进入恢复身份，跨目录不算同一次重试。
func TestNestedWorkdirKeepsDirectoriesApart(t *testing.T) {
	snap := rkOpen(t, []map[string]any{
		rkMeta("/work"),
		rkCall("exec_command", "failed", map[string]any{"cmd": "go test ./...", "workdir": "/work/A"}),
		rkResult("failed", 1),
		rkCall("exec_command", "later", map[string]any{"cmd": "go test ./...", "workdir": "/work/B"}),
		rkResult("later", 0),
	})
	keys := rkKeys(t, snap)
	if keys["failed"] == "" || keys["later"] == "" {
		t.Fatalf("确切命令必须生成恢复键：%v", keys)
	}
	if keys["failed"] == keys["later"] {
		t.Fatalf("不同 workdir 必须得到不同恢复键：%v", keys)
	}
	if rkHasRecovery(snap) {
		t.Fatal("跨目录重试不得判定为恢复")
	}
}

// 引号内的空格属于命令语义，原始 shell 字符串不得被压平。
func TestQuotedWhitespaceStaysPartOfCommandIdentity(t *testing.T) {
	snap := rkOpen(t, []map[string]any{
		rkMeta("/work"),
		rkCall("exec_command", "failed", map[string]any{"cmd": "printf 'a  b'"}),
		rkResult("failed", 1),
		rkCall("exec_command", "later", map[string]any{"cmd": "printf 'a b'"}),
		rkResult("later", 0),
	})
	keys := rkKeys(t, snap)
	if keys["failed"] == "" || keys["later"] == "" {
		t.Fatalf("确切命令必须生成恢复键：%v", keys)
	}
	if keys["failed"] == keys["later"] {
		t.Fatalf("引号内空格不同必须得到不同恢复键：%v", keys)
	}
	if rkHasRecovery(snap) {
		t.Fatal("引号内空格不同的两条命令不得判定为恢复")
	}
}

// argv 数组的边界必须保留，参数个数与形态都参与身份。

// 相同工具、确切命令与目录的后续成功仍然可以恢复。
func TestSameToolCommandAndDirectoryStillRecovers(t *testing.T) {
	snap := rkOpen(t, []map[string]any{
		rkMeta("/work"),
		rkCall("shell", "failed", map[string]any{"command": []any{"go", "test", "./..."}, "workdir": "/work/A"}),
		rkResult("failed", 1),
		rkCall("shell", "later", map[string]any{"command": []any{"go", "test", "./..."}, "workdir": "/work/A"}),
		rkResult("later", 0),
	})
	keys := rkKeys(t, snap)
	if keys["failed"] == "" || keys["failed"] != keys["later"] {
		t.Fatalf("同工具、同命令、同目录必须同键：%v", keys)
	}
	if !rkHasRecovery(snap) {
		t.Fatal("真正的后续成功仍应可恢复")
	}
}

// 不同工具名不得共享恢复键。
func TestDifferentToolNamesNeverShareKey(t *testing.T) {
	snap := rkOpen(t, []map[string]any{
		rkMeta("/work"),
		rkCall("shell", "a", map[string]any{"cmd": "go test ./..."}),
		rkCall("exec_command", "b", map[string]any{"cmd": "go test ./..."}),
	})
	keys := rkKeys(t, snap)
	if keys["a"] == "" || keys["a"] == keys["b"] {
		t.Fatalf("不同工具名必须得到不同恢复键：%v", keys)
	}
}

// 无法提取确切命令时留空键。
func TestMissingExactCommandLeavesEmptyKey(t *testing.T) {
	snap := rkOpen(t, []map[string]any{
		rkMeta("/work"),
		{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "shell", "call_id": "noargs", "arguments": "{\"note\":\"nothing\"}"}},
		{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "shell", "call_id": "emptyargv", "arguments": "{\"command\":[]}"}},
		{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "shell", "call_id": "blank", "arguments": "{\"command\":\"   \"}"}},
		{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "shell", "call_id": "nofield"}},
	})
	for id, key := range rkKeys(t, snap) {
		if key != "" {
			t.Fatalf("%s 无法提取确切命令，必须留空键，实际 %q", id, key)
		}
	}
}

// 有效目录优先级：嵌套参数 > 记录外层 > 快照工作区。
func TestEffectiveDirectoryPrecedence(t *testing.T) {
	snap := rkOpen(t, []map[string]any{
		rkMeta("/work"),
		rkCallWithCwd("shell", "outer", "/work/A", map[string]any{"cmd": "go test ./..."}),
		rkCallWithCwd("shell", "nested", "/work/A", map[string]any{"cmd": "go test ./...", "workdir": "/work/B"}),
		rkCall("shell", "fallback", map[string]any{"cmd": "go test ./..."}),
		rkCallWithCwd("shell", "workspace", "/work", map[string]any{"cmd": "go test ./..."}),
	})
	keys := rkKeys(t, snap)
	if keys["nested"] == keys["outer"] {
		t.Fatalf("嵌套 workdir 必须优先于外层 cwd：%v", keys)
	}
	if keys["outer"] == keys["fallback"] {
		t.Fatalf("外层 cwd 必须区别于工作区回退：%v", keys)
	}
	if keys["fallback"] != keys["workspace"] {
		t.Fatalf("没有目录声明时应回退快照工作区：%v", keys)
	}
}

// 命令串只做不改变字符串值的规范化。
func TestNormalizeCommandKeepsExactValues(t *testing.T) {
	shell := commandOf(map[string]any{"cmd": "printf 'a  b'"})
	if got := normalizeCommand(shell); got != "printf 'a  b'" {
		t.Fatalf("shell 命令必须原样保留：%q", got)
	}
	argv := commandOf(map[string]any{"command": []any{"printf", "a  b"}})
	want, err := json.Marshal([]string{"printf", "a  b"})
	if err != nil {
		t.Fatal(err)
	}
	if got := normalizeCommand(argv); got != string(want) {
		t.Fatalf("argv 必须按 JSON 数组保留边界：%q", got)
	}
}
