package execution

import (
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

// root 发布前的帧只缓冲不投射；发布后合法公告与 child 消息按真实归属回放，外来会话仍拒绝。
func TestSubagentPreRootFramesBufferThenReplayAsOwned(t *testing.T) {
	f := newSubagentFixture(t, Config{})
	f.proj.subagents.setRoot("")
	f.send(t,
		update("parent-A", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "PRE-ROOT-BODY"}}),
		update("parent-A", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-pre", "kind": "execute", "title": "pre root"}),
		update("parent-A", map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "HIDDEN-THOUGHT"}}),
		update("parent-A", subagentUpdate("child-B", "running", "")),
		update("child-B", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "CHILD-EARLY"}}),
		update("child-F", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "FOREIGN-EARLY"}}),
		update("", subagentUpdate("child-EMPTY", "running", "")),
	)
	f.waitPending(t, 5)
	if f.obs.count(runmodel.EventAssistantText)+f.obs.count(runmodel.EventCommandStarted)+f.obs.count(runmodel.EventNativeSubagent) != 0 {
		t.Fatalf("events projected before root published:\n%s", f.obs.text(runmodel.EventAssistantText))
	}
	if f.broker.subagents.bound("parent-A") || f.broker.subagents.bound("child-B") {
		t.Fatal("unpublished root or unannounced child was bound")
	}

	f.proj.publishRoot("parent-A")
	f.waitCount(t, runmodel.EventNativeSubagent, 3)
	f.waitCount(t, runmodel.EventAssistantText, 1)
	f.waitCount(t, runmodel.EventCommandStarted, 1)
	if root := f.obs.text(runmodel.EventAssistantText); !strings.Contains(root, "PRE-ROOT-BODY") {
		t.Fatalf("owned root body not replayed as root text:\n%s", root)
	}
	got := f.obs.text(runmodel.EventNativeSubagent)
	for _, w := range []string{"subagent=child-B parent=parent-A event=announced", "subagent=child-B parent=parent-A event=agent_message text=CHILD-EARLY", "subagent=child-F event=rejected reason=unannounced"} {
		if !strings.Contains(got, w) {
			t.Fatalf("replay missing %q in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "child-EMPTY") || strings.Contains(got, "HIDDEN-THOUGHT") || strings.Contains(got, "FOREIGN-EARLY") {
		t.Fatalf("empty parent, thought or foreign body leaked:\n%s", got)
	}
	if f.broker.subagents.bound("child-EMPTY") || f.broker.subagents.bound("child-F") {
		t.Fatal("empty parent or foreign child was bound")
	}
}

// 真实顺序：session/new 响应与紧随其后的公告/child 消息写入同一 io.Pipe；SDK 在响应解码后、
// 后续通知分发前执行 hook 发布 root。响应之前已入队的帧必须按真实归属回放，根文本事件始终为一。

// 封口与发布并发：封口后发布的 root 不得回放缓冲，发布后封口不得再投射。
func TestSubagentFinishAndPublishAreConcurrencySafe(t *testing.T) {
	for iter := 0; iter < 32; iter++ {
		f := newSubagentFixture(t, Config{})
		f.proj.subagents.setRoot("")
		f.send(t, update("parent-A", subagentUpdate("child-B", "running", "")))
		f.waitPending(t, 1)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); f.proj.publishRoot("parent-A") }()
		go func() { defer wg.Done(); f.proj.finish() }()
		wg.Wait()
		f.proj.finish()
		if f.broker.subagents.bound("parent-A") || f.broker.subagents.bound("child-B") {
			t.Fatal("finished run still bound a session")
		}
		f.send(t, update("parent-A", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "AFTER-FINISH"}}))
		f.waitRead(t)
		if n := f.obs.count(runmodel.EventAssistantText) + f.obs.count(runmodel.EventCommandStarted); n != 0 {
			t.Fatalf("root events after finish: %d", n)
		}
	}
}

// SDK 的 Client 回调只暴露标准方法：非标准的 mcode 私有通知不再到达 projector，不投射、不缓冲、
// 不建立归属；连接保持可用，之后的标准帧照常处理。

// 入站 guard 在 SDK 之前终止批量与非法 envelope：连接以 ErrProtocol 关闭，之后的帧不再投射。

// 扩展注册表默认为空：未注册的 _ 方法返回 method-not-found；Config 注册的扩展按白名单调用，
// handler 失败只回稳定代码且不带参数正文。

// preRootChildID 返回预根缓冲用例第 i 帧的 child ID，与生产公告文本中的 subagent= 字段对应。
func preRootChildID(i int) string {
	return "child-" + string(rune('A'+i%26)) + string(rune('a'+i/26))
}

// 发布前缓冲有界：超限帧丢弃且只记录一次 limit，缓冲在发布与封口时都清空。
// 合法的 69 帧突发必须全部进入 SDK；本地缓冲只保留前 64 帧，后 5 帧按设计丢弃，
// 不得把未回放的帧算作已接收，也不得因此关闭真实连接。

func (f *subagentFixture) waitPending(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.proj.subagents.mu.Lock()
		got := len(f.proj.subagents.pending)
		f.proj.subagents.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("buffered=%d, want >= %d", got, n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (f *subagentFixture) waitOverflow(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.proj.subagents.mu.Lock()
		overflow := f.proj.subagents.pendingOverflow
		f.proj.subagents.mu.Unlock()
		if overflow {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("pre-root overflow was never recorded")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitWarningMethod 等待 SDK 记录指定方法的 warning。通知队列有序，尾部的未知通知被处理时，
// 前面的 session/update 都已离开队列，可作为发布 root 前的确定性屏障。
func (f *subagentFixture) waitWarningMethod(t *testing.T, method string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		found := false
		for _, entry := range f.conn.log.snapshot() {
			if strings.Contains(entry, "method="+method) {
				found = true
				break
			}
		}
		if found {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sdk warning for %s was never recorded: %v", method, f.conn.log.snapshot())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitRead 等待连接消化已写入的帧：关闭 agent 输出端后 EOF 触发 SDK 关闭，join 返回即处理结束。
func (f *subagentFixture) waitRead(t *testing.T) {
	t.Helper()
	_ = f.in.Close()
	if err := f.conn.close(); err != nil {
		t.Fatalf("connection did not join: %v", err)
	}
}

// 上游突发超过 SDK 队列容量是另一种独立行为：SDK 关闭连接并暴露 queue full，
// 未进入 handler 的帧不得被本地预根缓冲记为已接收或溢出，也不得在关闭后回放。
