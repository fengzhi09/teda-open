package session

import (
	"strings"
	"testing"
)

func TestReviewMcodeRedactsMarkedCredentials(t *testing.T) {
	s := FromMcodeMessages(McodeMeta{SessionID: "s"}, []McodeMessage{{MsgID: "m", Role: "user", Content: "API_KEY=synthetic_review_canary", Tools: []McodeToolCall{{ID: "c", Name: "bash", Args: `{"password":"synthetic_review_canary"}`, Result: "Authorization: Bearer synthetic_review_canary"}}}}, nil)
	for _, e := range s.Events {
		if strings.Contains(e.Raw+e.Summary, "synthetic_review_canary") {
			t.Fatal("结构凭据仍在 mcode 快照的 Raw/Summary 中")
		}
	}
}
func TestReviewMcodeSanitizesName(t *testing.T) {
	s := FromMcodeMessages(McodeMeta{}, []McodeMessage{{MsgID: "m", Tools: []McodeToolCall{{Name: "bash\x1b[2J"}}}}, nil)
	for _, e := range s.Events {
		if strings.Contains(e.Name, "\x1b") {
			t.Fatal("工具名保留终端控制序列")
		}
	}
}
