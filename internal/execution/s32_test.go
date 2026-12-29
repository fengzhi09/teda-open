package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

func mustExtensions(t *testing.T, list []ProviderExtension) *providerExtensions {
	t.Helper()
	x, err := newProviderExtensions(list)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func extRequest(id int, method, session string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": map[string]any{"sessionId": session}}
}

func errorCode(m map[string]any) float64 {
	e, _ := m["error"].(map[string]any)
	code, _ := e["code"].(float64)
	return code
}

// sendAsync 在独立 goroutine 写入全部帧，错误只经 channel 返回（子协程不调用 t.Fatal）。
// 调用方必须同时读取对端回执：SDK 的错误回执是在接收循环里同步写出的，先发完再读
// 会在入站队列满时与接收循环互等。
func (f *subagentFixture) sendAsync(frames ...any) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		defer close(errCh)
		for _, fr := range frames {
			data, err := json.Marshal(fr)
			if err != nil {
				errCh <- err
				return
			}
			if _, err := io.WriteString(f.in, string(data)+"\n"); err != nil {
				errCh <- err
				return
			}
		}
	}()
	return errCh
}

// call 发送一条请求并返回它的响应；callAll 发送多条并发请求并按 id 索引全部响应。
func (f *subagentFixture) call(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	return f.callAll(t, frame)[int(frame["id"].(int))]
}

func (f *subagentFixture) callAll(t *testing.T, frames ...map[string]any) map[int]map[string]any {
	t.Helper()
	anys := make([]any, 0, len(frames))
	for _, fr := range frames {
		anys = append(anys, fr)
	}
	sendErr := f.sendAsync(anys...)
	type result struct {
		out map[int]map[string]any
		err error
	}
	ch := make(chan result, 1)
	go func() {
		r := bufio.NewReader(f.out)
		out := make(map[int]map[string]any, len(frames))
		for len(out) < len(frames) {
			line, err := r.ReadString('\n')
			if err != nil {
				ch <- result{err: err}
				return
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				ch <- result{err: err}
				return
			}
			idVal, ok := m["id"].(float64)
			if !ok {
				ch <- result{err: fmt.Errorf("response without id: %s", line)}
				return
			}
			id := int(idVal)
			if _, dup := out[id]; dup {
				ch <- result{err: fmt.Errorf("duplicate response for id %d", id)}
				return
			}
			out[id] = m
		}
		ch <- result{out: out}
	}()
	var res result
	select {
	case res = <-ch:
	case <-time.After(10 * time.Second):
		*f.joinErrOK = true
		_ = f.in.Close()
		_ = f.out.Close()
		t.Fatal("timeout waiting for responses")
	}
	if res.err != nil {
		t.Fatalf("read responses: %v", res.err)
	}
	select {
	case err := <-sendErr:
		if err != nil {
			t.Fatalf("send frames: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send goroutine did not finish")
	}
	return res.out
}

// 直接构造 SDK 类型（不经 wire）核对三态：省略保留旧值，null 清空，值替换。

func acceptAll(json.RawMessage) error { return nil }

// validator 拒绝、外来会话、_meta 伪造、root 未发布、封口与取消都在 handler 之前拒绝，响应固定。
// id6/id7 是并行到达的独立请求，生产不承诺 handler 回调顺序；这里只断言调用次数。
func TestProviderExtensionRejectsBeforeHandler(t *testing.T) {
	var mu sync.Mutex
	var called []string
	f := newSubagentFixture(t, Config{ProviderExtensions: []ProviderExtension{
		{Method: "_teda/echo", Validate: func(params json.RawMessage) error {
			var p struct {
				Allow bool `json:"allow"`
			}
			if json.Unmarshal(params, &p) != nil || !p.Allow {
				return errors.New("VALIDATOR-TEXT " + string(params))
			}
			return nil
		}, Handle: func(_ context.Context, scope ExtensionScope, _ json.RawMessage) (any, error) {
			mu.Lock()
			called = append(called, scope.Session)
			mu.Unlock()
			return map[string]any{"task": string(scope.Task), "run": string(scope.Run), "epoch": scope.GrantEpoch}, nil
		}},
	}})
	f.send(t, update("parent-A", subagentUpdate("child-B", "running", "")))
	f.waitCount(t, runmodel.EventNativeSubagent, 1)
	res := f.callAll(t,
		extRequest(1, "_teda/echo", "parent-A"), // validator: allow 缺省 → 拒绝
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "_teda/echo", "params": map[string]any{"sessionId": "rogue", "allow": true, "_meta": map[string]any{"sessionId": "parent-A"}}},   // 外来会话
		map[string]any{"jsonrpc": "2.0", "id": 3, "method": "_teda/echo", "params": map[string]any{"sessionId": "parent-A", "allow": true, "x": strings.Repeat("q", maxExtensionParamsLen)}}, // 超大参数
		map[string]any{"jsonrpc": "2.0", "id": 4, "method": "_teda/echo", "params": map[string]any{"allow": true}},                                                                           // 缺 sessionId
		map[string]any{"jsonrpc": "2.0", "id": 5, "method": "_teda/echo", "params": []any{"parent-A"}},                                                                                       // 非对象
		map[string]any{"jsonrpc": "2.0", "id": 6, "method": "_teda/echo", "params": map[string]any{"sessionId": "parent-A", "allow": true, "_meta": map[string]any{"sessionId": "rogue", "granted": true}}},
		map[string]any{"jsonrpc": "2.0", "id": 7, "method": "_teda/echo", "params": map[string]any{"sessionId": "child-B", "allow": true}},
	)
	for _, id := range []int{1, 2, 3, 4, 5} {
		if m := res[id]; errorCode(m) != -32602 || m["error"].(map[string]any)["message"] != "Invalid params" || m["error"].(map[string]any)["data"].(map[string]any)["error"] != "extension call rejected" {
			t.Fatalf("request %d = %v, want fixed -32602", id, m)
		}
	}
	if raw, _ := json.Marshal([]map[string]any{res[1], res[2], res[3], res[4], res[5]}); strings.Contains(string(raw), "VALIDATOR-TEXT") || strings.Contains(string(raw), "qqqq") {
		t.Fatalf("rejection leaked validator text or params: %s", raw)
	}
	// _meta 不参与授权：顶层 sessionId 才是归属依据。
	for id, want := range map[int]map[string]any{6: {"task": "t1", "run": "run-sub", "epoch": float64(3)}, 7: {"task": "t1", "run": "run-sub", "epoch": float64(3)}} {
		if got := res[id]["result"]; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("request %d result = %v, want %v", id, got, want)
		}
	}
	wantCalls := map[string]int{"parent-A": 1, "child-B": 1}
	assertCalls := func(stage string) {
		t.Helper()
		mu.Lock()
		counts := map[string]int{}
		for _, s := range called {
			counts[s]++
		}
		mu.Unlock()
		if fmt.Sprint(counts) != fmt.Sprint(wantCalls) {
			t.Fatalf("%s: handler calls = %v, want exactly %v", stage, counts, wantCalls)
		}
	}
	assertCalls("parallel batch")

	f.proj.finish()
	if m := f.call(t, extRequest(8, "_teda/echo", "parent-A")); errorCode(m) != -32602 {
		t.Fatalf("sealed run must reject: %v", m)
	}
	g := newSubagentFixture(t, Config{ProviderExtensions: f.extList(t)})
	g.cancel()
	if m := g.call(t, extRequest(9, "_teda/echo", "parent-A")); errorCode(m) != -32602 {
		t.Fatalf("cancelled run must reject: %v", m)
	}
	h := newSubagentFixture(t, Config{ProviderExtensions: f.extList(t)})
	h.proj.subagents.setRoot("")
	if m := h.call(t, extRequest(10, "_teda/echo", "parent-A")); errorCode(m) != -32602 {
		t.Fatalf("unpublished root must reject: %v", m)
	}
	assertCalls("after sealed/cancelled/unpublished rejections")
}

func (f *subagentFixture) extList(t *testing.T) []ProviderExtension {
	t.Helper()
	var out []ProviderExtension
	for _, e := range f.ext.handlers {
		out = append(out, e)
	}
	return out
}

// 结果有界且必须是合法 JSON：超大结果回固定 -32002，不带正文。
func TestProviderExtensionBoundsResult(t *testing.T) {
	huge := strings.Repeat("x", maxExtensionResultLen)
	f := newSubagentFixture(t, Config{ProviderExtensions: []ProviderExtension{
		{Method: "_teda/huge", Validate: acceptAll, Handle: func(context.Context, ExtensionScope, json.RawMessage) (any, error) { return huge, nil }},
	}})
	m := f.call(t, extRequest(1, "_teda/huge", "parent-A"))
	if e, _ := m["error"].(map[string]any); errorCode(m) != -32002 || e["message"] != extensionFailureMessage || len(e) != 2 {
		t.Fatalf("huge result = %v, want fixed -32002", m)
	}
	if raw, _ := json.Marshal(m); strings.Contains(string(raw), "xxxx") {
		t.Fatalf("huge result leaked body: %s", raw)
	}
}

// 不可编码值与坏 JSON 回固定 -32002 且不泄漏正文；返回 nil 保持空结果。
func TestProviderExtensionHidesFailureBody(t *testing.T) {
	f := newSubagentFixture(t, Config{ProviderExtensions: []ProviderExtension{
		{Method: "_teda/chan", Validate: acceptAll, Handle: func(context.Context, ExtensionScope, json.RawMessage) (any, error) { return make(chan int), nil }},
		{Method: "_teda/nil", Validate: acceptAll, Handle: func(context.Context, ExtensionScope, json.RawMessage) (any, error) { return nil, nil }},
		{Method: "_teda/raw", Validate: acceptAll, Handle: func(context.Context, ExtensionScope, json.RawMessage) (any, error) {
			return json.RawMessage(`{"broken":`), nil
		}},
	}})
	res := f.callAll(t, extRequest(1, "_teda/chan", "parent-A"), extRequest(2, "_teda/nil", "parent-A"), extRequest(3, "_teda/raw", "parent-A"))
	for _, id := range []int{1, 3} {
		m := res[id]
		if e, _ := m["error"].(map[string]any); errorCode(m) != -32002 || e["message"] != extensionFailureMessage || len(e) != 2 {
			t.Fatalf("request %d = %v, want fixed -32002", id, m)
		}
	}
	if res[2]["result"] != nil {
		t.Fatalf("nil result = %v", res[2])
	}
}

// handler 超时按扩展声明的 Timeout 生效：固定 -32002，不带 handler 返回的正文。
func TestProviderExtensionHandlerTimeout(t *testing.T) {
	f := newSubagentFixture(t, Config{ProviderExtensions: []ProviderExtension{
		{Method: "_teda/hang", Timeout: 50 * time.Millisecond, Validate: acceptAll, Handle: func(ctx context.Context, _ ExtensionScope, params json.RawMessage) (any, error) {
			<-ctx.Done()
			return nil, fmt.Errorf("HIDDEN %s", params)
		}},
	}})
	start := time.Now()
	m := f.call(t, extRequest(1, "_teda/hang", "parent-A"))
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("handler timeout not enforced: %v", elapsed)
	}
	if e, _ := m["error"].(map[string]any); errorCode(m) != -32002 || e["message"] != extensionFailureMessage || len(e) != 2 {
		t.Fatalf("timeout = %v, want fixed -32002", m)
	}
	if raw, _ := json.Marshal(m); strings.Contains(string(raw), "HIDDEN") {
		t.Fatalf("timeout leaked body: %s", raw)
	}
}

// 上游突发超过 SDK 入站队列是独立行为：SDK 先回 -32001 queue full，帧不进入扩展 handler。
// 4 个 handler 与 4 个队列槽共容纳 8 条，第 9 条必然溢出；与结果/超时用例分开断言。
//
// SDK 写拒绝回执时会同步等待对端读走（写队列槽只是排队，真正写出发生在接收循环里），
// 因此发送与读取必须并行：单协程先 send 再 read 会在第 5 条拒绝回执上与接收循环互等。

// 默认不实现任何宿主回调：fs 与 terminal 返回 method-not-found，权限仍只经 permissionBroker。
func TestDefaultClientExposesNoHostCallbacks(t *testing.T) {
	f := newSubagentFixture(t, Config{})
	res := f.callAll(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "fs/write_text_file", "params": map[string]any{"sessionId": "parent-A", "path": "/etc/passwd", "content": "x"}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "fs/read_text_file", "params": map[string]any{"sessionId": "parent-A", "path": "/etc/passwd"}},
		map[string]any{"jsonrpc": "2.0", "id": 3, "method": "terminal/create", "params": map[string]any{"sessionId": "parent-A", "command": "id"}},
		map[string]any{"jsonrpc": "2.0", "id": 4, "method": "_teda/anything", "params": map[string]any{"sessionId": "parent-A"}},
	)
	for id, m := range res {
		if errorCode(m) != -32601 {
			t.Fatalf("request %d = %v, want method-not-found", id, m)
		}
	}
}
