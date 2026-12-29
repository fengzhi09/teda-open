package execution

import (
	"context"
	"encoding/json"
	"github.com/caelis-labs/acp-go-sdk"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

// 以下测试用无模型的 ACP v1 线格式夹具（io.Pipe 上的真实 JSON-RPC 帧，经 SDK 连接）核对
// root→child 观察映射。帧形状取自固定 SDK schema，不是真实厂商子 agent 实跑。

type subagentFixture struct {
	conn   *acpConn
	ext    *providerExtensions
	in     *io.PipeWriter
	out    *io.PipeReader
	obs    *recordingObserver
	proj   *projector
	broker *permissionBroker
	cancel context.CancelFunc
	// joinErrOK 由需要验证非正常关闭原因的用例置位；cleanup 不把该预期的 join 错误判为失败。
	joinErrOK *bool
}

// 夹具把 io.Pipe 上的真实 JSON-RPC 帧交给 SDK 连接，标准回调绑定与生产相同的 broker/projector。
func newSubagentFixture(t *testing.T, cfg Config) *subagentFixture {
	t.Helper()
	if cfg.MaxObservedSubagents <= 0 {
		cfg.MaxObservedSubagents = defaultMaxObservedSubagents
	}
	if cfg.NotificationTextLimit <= 0 {
		cfg.NotificationTextLimit = 1 << 20
	}
	if cfg.EventTextLimit <= 0 {
		cfg.EventTextLimit = 4096
	}
	if cfg.PermissionTimeout <= 0 {
		cfg.PermissionTimeout = 5 * time.Second
	}
	cfg.FrameLimit, cfg.TotalByteLimit, cfg.MaxConcurrentRequests = 1<<20, 1<<20, 4
	reqR, reqW := io.Pipe()
	inR, inW := io.Pipe()
	obs := &recordingObserver{}
	idx := newSubagentIndex(cfg.MaxObservedSubagents)
	proj := &projector{spec: runmodel.RunSpec{Task: "t1", Run: "run-sub", Attempt: 1, GrantEpoch: 3}, obs: obs,
		redact: func(s string) string { return s }, textLimit: cfg.EventTextLimit, totalLimit: cfg.NotificationTextLimit,
		subagents: idx}
	broker := &permissionBroker{spec: proj.spec, obs: obs, timeout: cfg.PermissionTimeout,
		redact: proj.redact, subagents: idx, policy: cfg.PermissionPolicy}
	// 扩展表只来自 Config；run 绑定与生产一样由调用方注入，取消它等价于 runCtx 结束。
	ext := mustExtensions(t, cfg.ProviderExtensions)
	runCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, err := newACPConn(&policyClient{broker: broker, proj: proj, ext: ext,
		run: extRun{spec: proj.spec, subagents: idx, ctx: runCtx}}, reqW, inR, cfg)
	if err != nil {
		t.Fatal(err)
	}
	idx.setRoot("parent-A")
	joinErrOK := new(bool)
	t.Cleanup(func() {
		_ = inW.Close()
		_ = reqR.Close()
		if err := conn.close(); err != nil && !*joinErrOK {
			t.Errorf("connection join: %v", err)
		}
	})
	return &subagentFixture{conn: conn, ext: ext, in: inW, out: reqR, obs: obs, proj: proj, broker: broker, cancel: cancel, joinErrOK: joinErrOK}
}

func (f *subagentFixture) send(t *testing.T, frames ...any) {
	t.Helper()
	for _, fr := range frames {
		data, err := json.Marshal(fr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f.in, string(data)+"\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func update(outer string, upd any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": outer, "update": upd}}
}

func subagentUpdate(child, state, stop string) map[string]any {
	upd := map[string]any{"sessionUpdate": "subagent_update", "sessionId": child, "title": "检查字段", "capabilities": map[string]any{"cancel": map[string]any{}}}
	if state != "" {
		upd["state"] = map[string]any{"state": state, "stopReason": stop}
	}
	return upd
}

func (f *subagentFixture) waitCount(t *testing.T, kind runmodel.EventKind, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for f.obs.count(kind) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s count=%d, want >= %d; text=%q", kind, f.obs.count(kind), n, f.obs.text(kind))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (f *subagentFixture) requireText(t *testing.T, kind runmodel.EventKind, wants ...string) {
	t.Helper()
	got := f.obs.text(kind)
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Fatalf("%s text missing %q in:\n%s", kind, w, got)
		}
	}
}

func TestSubagentRejectsForeignUnannouncedAndOwnershipChanges(t *testing.T) {
	f := newSubagentFixture(t, Config{})
	f.send(t,
		update("rogue", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "foreign"}}),
		update("rogue", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "foreign again"}}),
		update("ghost", subagentUpdate("child-X", "running", "")),
		update("parent-A", subagentUpdate("child-B", "running", "")),
		update("child-B", subagentUpdate("child-C", "running", "")),
		update("parent-A", subagentUpdate("child-C", "idle", "end_turn")),
		update("parent-A", subagentUpdate("parent-A", "running", "")),
		update("parent-A", subagentUpdate("child-B", "running", "")),
		update("child-B", map[string]any{"sessionUpdate": "session_message", "messageId": "m1", "recipientSessionId": "unannounced-D", "content": []any{}}),
	)
	f.waitCount(t, runmodel.EventNativeSubagent, 7)
	got := f.obs.text(runmodel.EventNativeSubagent)
	f.requireText(t, runmodel.EventNativeSubagent,
		"subagent=rogue event=rejected reason=unannounced",
		"subagent=ghost event=rejected reason=unannounced",
		"subagent=child-C event=rejected reason=ownership",
		"subagent=parent-A event=rejected reason=ownership",
		"subagent=unannounced-D event=rejected reason=unannounced",
		"subagent=child-C parent=child-B event=announced",
	)
	if n := strings.Count(got, "subagent=rogue event=rejected"); n != 1 {
		t.Fatalf("foreign rejection emitted %d times, want once:\n%s", n, got)
	}
	if strings.Contains(got, "foreign") || strings.Contains(got, "subagent=child-C parent=parent-A") {
		t.Fatalf("foreign body or changed ownership leaked:\n%s", got)
	}
	if f.broker.subagents.bound("rogue") || f.broker.subagents.bound("ghost") || !f.broker.subagents.bound("child-C") {
		t.Fatal("bound() must accept only root and announced descendants")
	}
}

func TestSubagentMessageUpsertDedupesAndClears(t *testing.T) {
	f := newSubagentFixture(t, Config{})
	msg := func(content any) map[string]any {
		return update("child-B", map[string]any{"sessionUpdate": "session_message", "messageId": "m1", "senderSessionId": "parent-A", "recipientSessionId": "child-B", "content": content})
	}
	f.send(t, update("parent-A", subagentUpdate("child-B", "running", "")), msg([]any{map[string]any{"type": "text", "text": "hello"}}))
	f.waitCount(t, runmodel.EventNativeSubagent, 2)
	f.send(t, msg([]any{map[string]any{"type": "text", "text": "hello"}}))
	f.send(t, update("child-B", map[string]any{"sessionUpdate": "session_message", "messageId": "m1"}))
	time.Sleep(50 * time.Millisecond)
	if f.obs.count(runmodel.EventNativeSubagent) != 2 {
		t.Fatalf("identical upsert must be deduped; got %d events:\n%s", f.obs.count(runmodel.EventNativeSubagent), f.obs.text(runmodel.EventNativeSubagent))
	}
	f.send(t, msg(nil))
	f.waitCount(t, runmodel.EventNativeSubagent, 3)
	f.requireText(t, runmodel.EventNativeSubagent, "id=m1 event=message from=root to=child-B text=")
	if strings.Count(f.obs.text(runmodel.EventNativeSubagent), "id=m1 event=message ") != 2 {
		t.Fatalf("null content must clear once:\n%s", f.obs.text(runmodel.EventNativeSubagent))
	}
}

func TestSubagentConcurrentAnnounceAndRootSettingAreRaceSafe(t *testing.T) {
	f := newSubagentFixture(t, Config{MaxObservedSubagents: 64})
	f.proj.subagents.setRoot("")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			child := "child-" + string(rune('A'+i%26)) + string(rune('a'+i/26))
			f.proj.publishRoot("parent-A")
			f.broker.subagents.bound(child)
			f.proj.sessionUpdate(acp.SessionNotification{SessionId: "parent-A", Update: acp.SessionUpdate{
				SubagentUpdate: &acp.SessionSubagentUpdate{SessionUpdate: "subagent_update", SessionId: acp.SessionId(child)}}})
		}(i)
	}
	wg.Wait()
	f.waitCount(t, runmodel.EventNativeSubagent, 32)
	if n := f.obs.count(runmodel.EventNativeSubagent); n != 32 {
		t.Fatalf("announcements lost under concurrency: %d", n)
	}
}
