package diagnostic

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/session"
)

func openFile(t *testing.T, path string) *session.Snapshot {
	t.Helper()
	snap, err := session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func openDemo(t *testing.T) *session.Snapshot {
	t.Helper()
	return openFile(t, filepath.Join("..", "..", "testdata", "demo.jsonl"))
}

func writeLog(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "log.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOverlappingSameNameIsNotRecovery(t *testing.T) {
	for _, f := range Analyze(openDemo(t), 2).Findings {
		if f.Level == Inference && strings.Contains(f.Title, "重试成功") {
			t.Fatalf("第 2 回合的并行同名调用不应判定为恢复：%+v", f)
		}
	}
}

func TestRecoveryNeedsFourRefsAfterFailureReceipt(t *testing.T) {
	found := false
	for _, f := range Analyze(openDemo(t), 0).Findings {
		if !strings.Contains(f.Title, "重试成功") {
			continue
		}
		found = true
		if len(f.Refs) != 4 {
			t.Fatalf("恢复结论必须引用四处证据，实际 %d 处", len(f.Refs))
		}
		failedCall, failedResult, retryCall, okResult := f.Refs[0], f.Refs[1], f.Refs[2], f.Refs[3]
		if retryCall.Line <= failedResult.Line {
			t.Fatalf("重试调用必须严格晚于失败回执：重试 %d 行，失败回执 %d 行", retryCall.Line, failedResult.Line)
		}
		if failedResult.Line <= failedCall.Line || okResult.Line <= retryCall.Line {
			t.Fatalf("引用顺序应为调用、回执、重试、回执：%+v", f.Refs)
		}
		if !strings.Contains(f.Detail, "不代表整个任务成功") {
			t.Fatalf("恢复结论不得把后续成功当成全任务成功：%s", f.Detail)
		}
	}
	if !found {
		t.Fatal("第 3 回合在失败回执之后的重试应被记录为可观察恢复")
	}
}

func TestReportKeepsFirstFailureFinalStateAndNextStep(t *testing.T) {
	titles := map[string]bool{}
	for _, f := range Analyze(openDemo(t), 0).Findings {
		titles[f.Title] = true
	}
	for _, want := range []string{"首个明确失败", "最终可观察状态", "下一步验证"} {
		if !titles[want] {
			t.Fatalf("报告应包含 %q，实际：%v", want, titles)
		}
	}
}

func TestTimelineAggregatesCallStatusAndMarksAmbiguity(t *testing.T) {
	byLine := map[int]Entry{}
	for _, e := range BuildTimeline(openDemo(t)) {
		byLine[e.Event.Ref.Line] = e
	}
	if byLine[8].Status != session.Failed || byLine[9].Status != session.Success || byLine[10].Status != session.Pending {
		t.Fatalf("三次并发调用应有独立回执状态：%v %v %v", byLine[8].Status, byLine[9].Status, byLine[10].Status)
	}
	if !byLine[11].Event.NoOutput {
		t.Fatal("空输出成功应可与缺回执区分")
	}

	call, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call", "name": "shell", "call_id": "dup", "arguments": "{\"command\":[\"ls\"]}"}})
	out, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call_output", "call_id": "dup", "output": "{\"exit_code\":0,\"output\":\"ok\"}"}})
	ambiguous := string(call) + "\n" + string(call) + "\n" + string(out) + "\n"
	for _, e := range BuildTimeline(openFile(t, writeLog(t, ambiguous))) {
		if e.Event.Ref.CallID == "dup" && e.Status != session.Unknown {
			t.Fatalf("歧义调用 ID 应标明 Unknown，实际 %s（第 %d 行）", e.Status, e.Event.Ref.Line)
		}
	}
}
