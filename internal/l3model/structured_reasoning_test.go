package l3model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStructuredReasoningBudgetIsRequestScoped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request func(context.Context, *Client) (ChatResult, error)
		want    int
	}{
		{"explicit", streamWithReasoningBudget(32), 32},
		{"absent", streamWithReasoningBudget(0), 0},
		{"negative", streamWithReasoningBudget(-1), 0},
		{"would consume entire output", streamWithReasoningBudget(128), 0},
		{"normal structured chat", func(ctx context.Context, c *Client) (ChatResult, error) {
			return c.CompleteStructuredChat(ctx, nil, "ordinary", json.RawMessage(`{}`), 128, nil)
		}, 0},
		{"ordinary streamed chat", func(ctx context.Context, c *Client) (ChatResult, error) {
			return c.StreamChat(ctx, nil, nil)
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ReasoningBudgetTokens *int `json:"reasoning_budget_tokens"`
					MaxTokens             int  `json:"max_tokens"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if tc.want > 0 && (req.ReasoningBudgetTokens == nil || *req.ReasoningBudgetTokens != tc.want || req.MaxTokens != 128) ||
					tc.want == 0 && req.ReasoningBudgetTokens != nil {
					t.Errorf("reasoning_budget_tokens=%v max_tokens=%d", req.ReasoningBudgetTokens, req.MaxTokens)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}]}`)
			}))
			t.Cleanup(srv.Close)
			client, err := NewClient(ModelConfig{BaseURL: srv.URL, Model: "registered", PresalesOpeningReasoningBudgetTokens: 32}, nil)
			if err != nil {
				t.Fatal(err)
			}
			out, err := tc.request(context.Background(), client)
			if err != nil || out.Content != "{}" {
				t.Fatalf("模型回执丢失，out=%+v err=%v", out, err)
			}
		})
	}
}

func streamWithReasoningBudget(tokens int) func(context.Context, *Client) (ChatResult, error) {
	return func(ctx context.Context, c *Client) (ChatResult, error) {
		return c.StreamStructuredChat(ctx, nil, "presales_turn", json.RawMessage(`{}`), 128, tokens, nil)
	}
}

func TestStreamChatWithThinkingTracksReasoningWithoutLeakingContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"model\":\"MiniMax-M4\",\"choices\":[{\"delta\":{\"reasoning_content\":\"internal thought 12345\"}}]}\n\n" +
				"data: {\"model\":\"MiniMax-M4\",\"choices\":[{\"delta\":{\"reasoning\":\"more thought\"}}]}\n\n" +
				"data: {\"model\":\"MiniMax-M4\",\"choices\":[{\"delta\":{\"content\":\"最终回复\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	client, err := NewClient(ModelConfig{
		BaseURL: srv.URL,
		Model:   "MiniMax-M4",
	}, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	var thinkingBytes int
	var streamed string
	res, err := client.StreamChatWithThinking(context.Background(), []Message{{Role: "user", Content: "hi"}}, func(delta string) error {
		streamed += delta
		return nil
	}, func(n int) {
		thinkingBytes += n
	})
	if err != nil {
		t.Fatalf("StreamChatWithThinking: %v", err)
	}
	if thinkingBytes != len("internal thought 12345")+len("more thought") {
		t.Fatalf("thinkingBytes = %d, want %d", thinkingBytes, len("internal thought 12345")+len("more thought"))
	}
	if res.Content != "最终回复" || streamed != "最终回复" {
		t.Fatalf("reasoning leaked or content wrong: res=%q streamed=%q", res.Content, streamed)
	}
}
