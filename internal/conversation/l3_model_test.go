package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/l3model"
)

func waitConvTerminal(t *testing.T, o *Owner, ref string) Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := o.Get(ref)
		if err != nil {
			t.Fatalf("Get(%s) failed: %v", ref, err)
		}
		if snap.Stage == StageIdle || snap.Stage == StageFailed || snap.Stage == StageCancelled || snap.Stage == StageClosed {
			return snap
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("conversation %s did not reach terminal stage in time", ref)
	return Snapshot{}
}

func TestL3IndependentModelUsageDoesNotCrossCancelledTurn(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"首轮回复\"}}],\"usage\":{\"completion_tokens\":8}}\n\ndata: [DONE]\n\n")
			return
		}
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	o := NewOwner(context.Background())
	defer o.Close()
	if err := o.ConfigureL3(l3model.Config{
		Mode: l3model.ModeIndependent,
		Model: l3model.ModelConfig{
			BaseURL: srv.URL + "/v1",
			Model:   "slow-reasoner",
		},
	}); err != nil {
		t.Fatal(err)
	}

	first, err := o.Send(AgentRefL3Model, "", "cmd-first", "返回首轮回复")
	if err != nil {
		t.Fatal(err)
	}
	finished := waitConvTerminal(t, o, first.ConversationRef)
	if finished.Stage != StageIdle || finished.Usage == nil || finished.Usage.CompletionTokens != 8 {
		t.Fatalf("首轮用量未正确结算: stage=%s usage=%+v", finished.Stage, finished.Usage)
	}
	snap, err := o.Send(AgentRefL3Model, first.ConversationRef, "cmd-cancel", "请等待")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Usage != nil {
		t.Errorf("次轮受理时仍含首轮用量: %+v", snap.Usage)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("次轮未发到合成模型")
	}
	waiting, err := o.Get(snap.ConversationRef)
	if err != nil || waiting.Activity == nil || waiting.Activity.Phase != ActivityPhaseWaitingModel || waiting.Usage != nil {
		t.Errorf("次轮等待快照错误: stage=%s activity=%+v usage=%+v err=%v", waiting.Stage, waiting.Activity, waiting.Usage, err)
	}
	if _, err := o.Cancel(snap.ConversationRef, "cmd-cancel"); err != nil {
		t.Fatalf("Cancel failed: %v", err)
	}
	done := waitConvTerminal(t, o, snap.ConversationRef)
	if done.Stage != StageCancelled || done.Usage != nil || done.Activity != nil {
		t.Fatalf("次轮取消快照错误: stage=%s activity=%+v usage=%+v", done.Stage, done.Activity, done.Usage)
	}
}

func TestVerifyAndPinModelExactMatchAndRejectSpoof(t *testing.T) {
	sess := acp.NewSessionResponse{
		SessionId: "s-1",
		ConfigOptions: []acp.SessionConfigOption{
			{
				Select: &acp.SessionConfigOptionSelect{
					Id:           "model",
					CurrentValue: "gpt-5.4-exact",
					Options: acp.SessionConfigSelectOptions{
						Ungrouped: &acp.SessionConfigSelectOptionsUngrouped{
							{Value: "gpt-5.4-exact", Name: "GPT 5.4"},
						},
					},
				},
			},
		},
	}
	// 1. 精确匹配直接通过
	if err := verifyAndPinModel(nil, context.Background(), sess, "gpt-5.4-exact"); err != nil {
		t.Fatalf("expected exact model match to succeed, got %v", err)
	}
	// 2. 请求不存在的模型（不得冒用或静默替换）
	if err := verifyAndPinModel(nil, context.Background(), sess, "other-model"); err != errPinnedModel {
		t.Fatalf("expected errPinnedModel for missing model, got %v", err)
	}
	// 3. 未公开 model 选项时拒绝
	emptySess := acp.NewSessionResponse{SessionId: "s-2"}
	if err := verifyAndPinModel(nil, context.Background(), emptySess, "gpt-5.4-exact"); err != errPinnedModel {
		t.Fatalf("expected errPinnedModel when model option missing, got %v", err)
	}
}

func TestL3IndependentModelPreservesReasoningAcrossTurns(t *testing.T) {
	const apiKey = "sk-conv-thinking-key-123"
	interrupted := []string{"", "length", "aborted"}
	var mu sync.Mutex
	var seen [][]l3model.Message
	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []l3model.Message `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		seen = append(seen, req.Messages)
		turn++
		cur := turn
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if cur == 1 {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"首轮思考含密钥 %s\"}}]}\n\n", apiKey)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"首轮答复\"},\"finish_reason\":\"stop\"}]}\n\n")
			return
		}
		if cur <= 1+len(interrupted) {
			reason := interrupted[cur-2]
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"红色 M 码的库存是\"},\"finish_reason\":%q}]}\n\n", reason)
			if reason != "" {
				fmt.Fprint(w, "data: [DONE]\n\n")
			}
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"次轮思考\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"次轮答复\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	o := NewOwner(context.Background())
	defer o.Close()
	if err := o.ConfigureL3(l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{
		BaseURL: srv.URL + "/v1", Model: "reasoner", APIKey: apiKey,
	}}); err != nil {
		t.Fatal(err)
	}
	first, err := o.Send(AgentRefL3Model, "", "cmd-r1", "第一问")
	if err != nil {
		t.Fatal(err)
	}
	s1 := waitConvTerminal(t, o, first.ConversationRef)
	if s1.Stage != StageIdle {
		t.Fatalf("turn 1 stage = %s err=%s", s1.Stage, s1.Error)
	}
	wantReason1 := "首轮思考含密钥 [REDACTED]"
	foundDetail := false
	for _, e := range s1.Entries {
		if e.Kind == "assistant" && strings.Contains(e.Text, "首轮思考") {
			t.Fatalf("reasoning leaked into assistant Content: %+v", e)
		}
		if e.Detail != nil && e.Detail.Kind == EntryDetailReasoning && e.Detail.Body == wantReason1 {
			foundDetail = true
		}
	}
	if !foundDetail {
		t.Fatalf("retained reasoning detail not found in snapshot: %+v", s1.Entries)
	}

	for _, reason := range interrupted {
		command := "cmd-cut-" + reason
		if _, err := o.Send(AgentRefL3Model, s1.ConversationRef, command, "查库存"); err != nil {
			t.Fatal(err)
		}
		cut := waitConvTerminal(t, o, s1.ConversationRef)
		if cut.Stage != StageFailed || !strings.Contains(cut.Error, "中断") {
			t.Errorf("finish_reason=%q 应中断，实际 stage=%s error=%q", reason, cut.Stage, cut.Error)
		}
		for _, e := range cut.Entries {
			if e.Kind == "assistant" && strings.Contains(e.Text, "红色 M 码的库存是") {
				t.Errorf("finish_reason=%q 残句仍可作为完整答复落盘", reason)
				break
			}
		}
		if replay, err := o.Send(AgentRefL3Model, s1.ConversationRef, command, "查库存"); err != nil || replay.Stage != StageFailed {
			t.Errorf("中断后重试未取回失败回执，stage=%s err=%v", replay.Stage, err)
		}
	}
	second, err := o.Send(AgentRefL3Model, s1.ConversationRef, "cmd-r2", "第二问")
	if err != nil {
		t.Fatal(err)
	}
	if s2 := waitConvTerminal(t, o, second.ConversationRef); s2.Stage != StageIdle {
		t.Fatalf("turn 2 stage = %s err=%s", s2.Stage, s2.Error)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2+len(interrupted) {
		t.Fatalf("同号重试发生重复派发，共 %d 次", len(seen))
	}
	foundPrevAssistant := false
	for _, m := range seen[len(seen)-1] {
		if m.Content == "查库存" || strings.Contains(m.Content, "红色 M 码的库存是") {
			t.Errorf("中断轮次进入下轮历史，role=%q content=%q", m.Role, m.Content)
			continue
		}
		if m.Role == "assistant" {
			if m.Content != "首轮答复" || m.ReasoningContent != wantReason1 {
				t.Fatalf("prior assistant turn did not preserve separated reasoning: %+v", m)
			}
			foundPrevAssistant = true
		}
	}
	if !foundPrevAssistant {
		t.Fatal("中断后的请求丢失此前的完整答复")
	}
	if got := capL3Reasoning(strings.Repeat("思", 22000), maxL3ReasoningPerTurn); len(got) > maxL3ReasoningPerTurn || !utf8.ValidString(got) {
		t.Fatalf("reasoning per-turn cap broken: len=%d valid=%v", len(got), utf8.ValidString(got))
	}
}

// 同一会话只展示一次边界。首次未调用也不能把下一轮可能获准的宿主查询说成绝不发生。
func TestL3IndependentBoundaryWithHostMCP(t *testing.T) {
	c := new(Conversation)
	c.queueBoundaryDetailLocked(independentModelBoundary(), "")
	if len(c.pendingDetails) != 1 {
		t.Fatal("独立模型边界缺失")
	}
	d := c.pendingDetails[0]
	for _, text := range []string{d.Summary, d.Body, systemContext} {
		if !strings.Contains(text, "MCP 只读查询") || !strings.Contains(text, "授权") || strings.Contains(text, "不调用本机工具") {
			t.Fatalf("未区分独立模型和宿主查询权限：%q", text)
		}
	}
	if !strings.Contains(d.Body, "不直接读取工程文件") || !strings.Contains(d.Body, "不启动原生 CLI") {
		t.Fatal("未说明模型的直接访问限制")
	}
}
