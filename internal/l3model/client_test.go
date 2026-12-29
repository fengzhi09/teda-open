package l3model

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStreamChatWithThinkingRetainsAndRedactsReasoning(t *testing.T) {
	const secret = "sk-l3-thinking-secret-key-99"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"choices":[{"delta":{"reasoning_content":"先分析问题，"}}]}`,
			`{"choices":[{"delta":{"reasoning":"再核对密钥 ` + secret + `。"}}]}`,
			`{"choices":[{"delta":{"content":"最终"}}]}`,
			`{"choices":[{"delta":{"content":"答案"},"finish_reason":"stop"}]}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client, err := NewClient(ModelConfig{BaseURL: srv.URL + "/v1", Model: "reasoner", APIKey: secret}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	var deltas []string
	thinkTotal := 0
	res, err := client.StreamChatWithThinking(context.Background(), []Message{{Role: "user", Content: "hi"}}, func(d string) error {
		deltas = append(deltas, d)
		return nil
	}, func(n int) { thinkTotal += n })
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "最终答案" || strings.Join(deltas, "") != "最终答案" {
		t.Fatalf("Content mixed or wrong: content=%q deltas=%v", res.Content, deltas)
	}
	wantThinking := "先分析问题，再核对密钥 [REDACTED]。"
	if res.ReasoningContent != wantThinking || strings.Contains(res.ReasoningContent, secret) {
		t.Fatalf("ReasoningContent = %q, want %q", res.ReasoningContent, wantThinking)
	}
	if thinkTotal <= 0 {
		t.Fatal("onThinking heartbeat was not called")
	}

	// 非流式 JSON 响应同样保留 message.reasoning_content 并脱敏。
	jres, err := client.readJSONResponse(strings.NewReader(`{"choices":[{"message":{"content":"JSON答复","reasoning_content":"JSON推理含 `+secret+`"}}]}`), time.Now(), nil, func(n int) { thinkTotal += n })
	if err != nil || jres.Content != "JSON答复" || jres.ReasoningContent != "JSON推理含 [REDACTED]" {
		t.Fatalf("JSON reasoning = %+v, err=%v", jres, err)
	}
}
