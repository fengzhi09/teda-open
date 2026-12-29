package sessioncatalog

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestReviewMcodeRejectsMissingSequenceChunk(t *testing.T) {
	c := &mcodeAppClient{notes: make(chan appEnvelope, 8), maxBytes: 1024}
	for _, line := range []string{frameLine("r", "response-start", 0, 200, nil), frameLine("r", "stream-chunk", 1, 0, []byte(`{"messages":[`)), frameLine("r", "stream-chunk", 3, 0, []byte(`{"msg_id":"visible"}]}`)), frameLine("r", "stream-done", 4, 0, nil)} {
		var env appEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatal(err)
		}
		c.notes <- env
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	body, err := c.collect(ctx, "r", "/minimax-desktop/api/v1/session/id/message")
	if err == nil {
		t.Fatalf("seq=2缺失仍成功返回可能缺消息的合法JSON: %s", body)
	}
}
func TestReviewMcodeGETRejectsEncodedTraversal(t *testing.T) {
	for _, id := range []string{"../runtime/config", "x/../runtime/config", "x\\..\\runtime\\config"} {
		u := mcodeSessionURL(id)
		if err := validateMcodeGET(u); err == nil {
			t.Errorf("路径白名单接受编码分隔符/穿越 %q => %q", id, u)
		}
	}
}
