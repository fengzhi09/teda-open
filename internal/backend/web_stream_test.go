package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type webStreamTestFrame struct {
	event string
	data  string
}

func setupWebStreamFakeMcode(t *testing.T) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("离线聊天夹具需要 python3")
	}
	root := t.TempDir()
	releasePath := filepath.Join(root, "release")
	scriptPath := filepath.Join(root, "fake_stream_mcode.py")
	script := `import json, os, sys, time
release = os.environ["WEB_STREAM_TEST_RELEASE"]
def send(m):
    sys.stdout.write(json.dumps(m, ensure_ascii=False) + "\n")
    sys.stdout.flush()
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    try:
        req = json.loads(line)
    except ValueError:
        continue
    method = req.get("method")
    rid = req.get("id")
    if method is None:
        continue
    params = req.get("params") or {}
    if method == "initialize":
        res = {"protocolVersion": params.get("protocolVersion"), "agentCapabilities": {}, "authMethods": []}
    elif method == "session/new":
        res = {"sessionId": "fake-stream-%d" % os.getpid()}
    elif method == "session/prompt":
        sid = params.get("sessionId")
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": sid, "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "片段一"}}}})
        deadline = time.time() + 15
        while not os.path.exists(release) and time.time() < deadline:
            time.sleep(0.03)
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": sid, "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "片段二"}}}})
        res = {"stopReason": "end_turn"}
    elif method == "session/cancel":
        res = {"stopReason": "cancelled"}
    else:
        send({"jsonrpc": "2.0", "id": rid, "error": {"code": -32601, "message": "Method not found"}})
        continue
    send({"jsonrpc": "2.0", "id": rid, "result": res})
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexec \"" + python + "\" \"" + scriptPath + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "mcode"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("WEB_STREAM_TEST_RELEASE", releasePath)
	return releasePath
}

func webStreamTestGet(t *testing.T, method, url string, body io.Reader, headers http.Header) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, raw
}

func openWebStreamTestHTTP(t *testing.T, rawURL string, cookie *http.Cookie, headers http.Header) (*http.Response, context.CancelFunc, <-chan webStreamTestFrame) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = resp.Body.Close()
	})
	ch := make(chan webStreamTestFrame, 64)
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 64*1024), 8<<20)
		var event, data strings.Builder
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if event.Len() > 0 || data.Len() > 0 {
					ch <- webStreamTestFrame{event: event.String(), data: strings.TrimSuffix(data.String(), "\n")}
				}
				event.Reset()
				data.Reset()
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			if v, ok := strings.CutPrefix(line, "event:"); ok {
				event.WriteString(strings.TrimPrefix(v, " "))
			} else if v, ok := strings.CutPrefix(line, "data:"); ok {
				data.WriteString(strings.TrimPrefix(v, " "))
				data.WriteByte('\n')
			}
		}
	}()
	return resp, cancel, ch
}

func nextWebStreamTestFrame(t *testing.T, ch <-chan webStreamTestFrame) (webStreamTestFrame, bool) {
	t.Helper()
	select {
	case f, ok := <-ch:
		return f, ok
	case <-time.After(6 * time.Second):
		t.Fatal("等待 SSE 帧超时")
		return webStreamTestFrame{}, false
	}
}

func webStreamTestSession(t *testing.T, origin, nativeToken string) (*http.Cookie, WebSessionOut) {
	t.Helper()
	status, _, raw := webStreamTestGet(t, http.MethodPost, origin+"/web/open", strings.NewReader("{}"), http.Header{
		"Content-Type":  {"application/json"},
		"Authorization": {"Bearer " + nativeToken},
	})
	if status != http.StatusOK {
		t.Fatalf("/web/open 失败：status=%d body=%s", status, raw)
	}
	req, err := http.NewRequest(http.MethodPost, origin+"/web/session", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("/web/session 失败：status=%d body=%s", resp.StatusCode, raw)
	}
	raw, _ = io.ReadAll(resp.Body)
	var out WebSessionOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("会话 Cookie 数量异常：%v", cookies)
	}
	return cookies[0], out
}

func TestWebStreamAuthOriginAndParams(t *testing.T) {
	s := newWebTestServer(t)
	s.open()
	cookie, _, _, _ := s.session(nil)
	origin := s.origin

	cases := []struct {
		name    string
		method  string
		path    string
		headers http.Header
		want    int
	}{
		{
			name:   "无 Cookie 拒绝",
			method: http.MethodGet,
			path:   "/web/api/stream?kind=chat&conversation_ref=chat-x",
			headers: http.Header{
				"Origin": {origin},
			},
			want: http.StatusUnauthorized,
		},
		{
			name:   "跨源 Origin 拒绝",
			method: http.MethodGet,
			path:   "/web/api/stream?kind=chat&conversation_ref=chat-x",
			headers: http.Header{
				"Cookie": {cookie.Name + "=" + cookie.Value},
				"Origin": {"http://evil.example"},
			},
			want: http.StatusForbidden,
		},
		{
			name:   "跨站 Fetch Metadata 拒绝",
			method: http.MethodGet,
			path:   "/web/api/stream?kind=chat&conversation_ref=chat-x",
			headers: http.Header{
				"Cookie":         {cookie.Name + "=" + cookie.Value},
				"Sec-Fetch-Site": {"cross-site"},
			},
			want: http.StatusForbidden,
		},
		{
			name:    "非 GET 拒绝",
			method:  http.MethodPost,
			path:    "/web/api/stream?kind=chat&conversation_ref=chat-x",
			headers: http.Header{"Origin": {origin}},
			want:    http.StatusMethodNotAllowed,
		},
		{
			name:    "未知 kind",
			method:  http.MethodGet,
			path:    "/web/api/stream?kind=other",
			headers: http.Header{"Origin": {origin}},
			want:    http.StatusBadRequest,
		},
		{
			name:    "chat 缺 conversation_ref",
			method:  http.MethodGet,
			path:    "/web/api/stream?kind=chat",
			headers: http.Header{"Origin": {origin}},
			want:    http.StatusBadRequest,
		},
		{
			name:    "task 缺 task_id",
			method:  http.MethodGet,
			path:    "/web/api/stream?kind=task",
			headers: http.Header{"Origin": {origin}},
			want:    http.StatusBadRequest,
		},
	}
	// 参数类用例必须携带有效会话。
	for i := range cases[4:] {
		cases[4+i].headers.Set("Cookie", cookie.Name+"="+cookie.Value)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, hdr, _ := webStreamTestGet(t, tc.method, origin+tc.path, nil, tc.headers)
			if status != tc.want {
				t.Fatalf("status = %d, want %d", status, tc.want)
			}
			if ct := hdr.Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
				t.Fatalf("拒绝响应不得返回 SSE Content-Type，实际 %q", ct)
			}
		})
	}

	cookie2, _, _, _ := s.session(nil)
	s.clock.Advance(WebSessionTTL + time.Minute)
	status, _, _ := webStreamTestGet(t, http.MethodGet, origin+"/web/api/stream?kind=chat&conversation_ref=chat-x", nil, http.Header{
		"Cookie": {cookie2.Name + "=" + cookie2.Value},
		"Origin": {origin},
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("过期会话应返回 401，实际 %d", status)
	}
}

func TestWebStreamHeadersAndInitialTerminalClose(t *testing.T) {
	releasePath := setupWebStreamFakeMcode(t)
	s := newWebTestServer(t)
	s.open()
	cookie, sess, _, _ := s.session(nil)

	sendResp, sendRaw := s.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncChatSend, map[string]any{
		"agent_ref":                    "mcode",
		"command_id":                   "cmd-stream-headers",
		"text":                         "先跑完一轮",
		"expected_backend_instance_id": s.svc.InstanceID(),
	}, nil)
	if sendResp.StatusCode != http.StatusOK {
		t.Fatalf("chat.send 失败：status=%d body=%s", sendResp.StatusCode, sendRaw)
	}
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent uiprotocol.ChatOut
	if err := json.Unmarshal(sendRaw, &sent); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(8 * time.Second)
	for {
		_, raw := s.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncChatGet, map[string]any{
			"conversation_ref": sent.ConversationRef,
		}, nil)
		var got uiprotocol.ChatOut
		if err := json.Unmarshal(raw, &got); err == nil && got.Stage == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("对话未进入 idle：%s", raw)
		}
		time.Sleep(30 * time.Millisecond)
	}

	req := httptest.NewRequest(http.MethodGet, "/web/api/stream?kind=chat&conversation_ref="+sent.ConversationRef, nil)
	req.Host = s.addr
	req.AddCookie(cookie)
	req.Header.Set("Origin", s.origin)
	rec := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	wantHeaders := map[string]string{
		"Content-Type":      "text/event-stream; charset=utf-8",
		"Cache-Control":     "no-cache, no-transform",
		"Connection":        "keep-alive",
		"X-Accel-Buffering": "no",
	}
	for k, want := range wantHeaders {
		if got := rec.Header().Get(k); got != want {
			t.Fatalf("%s = %q, want %q", k, got, want)
		}
	}
	if !rec.Flushed {
		t.Fatal("SSE 写入后必须调用 Flush()")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: chat\n") || !strings.Contains(body, "event: done\ndata: {\"stage\":\"idle\"}\n\n") {
		t.Fatalf("终态首帧应推送 chat 后接 done 并结束，实际：%s", body)
	}
}

func TestWebStreamChatIncrementalAndDone(t *testing.T) {
	releasePath := setupWebStreamFakeMcode(t)
	s := newWebTestServer(t)
	s.open()
	cookie, sess, _, _ := s.session(nil)

	sendResp, sendRaw := s.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncChatSend, map[string]any{
		"agent_ref":                    "mcode",
		"command_id":                   "cmd-stream-live",
		"text":                         "触发增量流",
		"expected_backend_instance_id": s.svc.InstanceID(),
	}, nil)
	if sendResp.StatusCode != http.StatusOK {
		t.Fatalf("chat.send 失败：status=%d body=%s", sendResp.StatusCode, sendRaw)
	}
	var sent uiprotocol.ChatOut
	if err := json.Unmarshal(sendRaw, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.ConversationRef == "" {
		t.Fatalf("chat.send 未返回 conversation_ref：%s", sendRaw)
	}

	resp, cancel, ch := openWebStreamTestHTTP(t, s.origin+"/web/api/stream?kind=chat&conversation_ref="+sent.ConversationRef, cookie, http.Header{
		"Accept":         {"text/event-stream"},
		"Sec-Fetch-Site": {"same-origin"},
	})
	defer cancel()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache, no-transform" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("X-Accel-Buffering = %q", got)
	}

	firstFrame, ok := nextWebStreamTestFrame(t, ch)
	if !ok || firstFrame.event != "chat" {
		t.Fatalf("首帧必须为 chat，得到 %+v ok=%v", firstFrame, ok)
	}
	var first uiprotocol.ChatOut
	if err := json.Unmarshal([]byte(firstFrame.data), &first); err != nil {
		t.Fatal(err)
	}
	if chatStreamStageTerminal(first.Stage) {
		t.Fatalf("首帧 stage 应仍在运行，实际 %q", first.Stage)
	}

	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	chatCount := 1
	lastChat := first
	gotDone := false
	for !gotDone {
		f, ok := nextWebStreamTestFrame(t, ch)
		if !ok {
			t.Fatal("收到 done 前流意外关闭")
		}
		switch f.event {
		case "chat":
			chatCount++
			if err := json.Unmarshal([]byte(f.data), &lastChat); err != nil {
				t.Fatal(err)
			}
		case "done":
			var done struct {
				Stage string `json:"stage"`
			}
			if err := json.Unmarshal([]byte(f.data), &done); err != nil {
				t.Fatal(err)
			}
			if done.Stage != "idle" {
				t.Fatalf("done.stage = %q, want idle", done.Stage)
			}
			gotDone = true
		}
	}

	if chatCount < 2 {
		t.Fatalf("应至少收到一次增量 chat 帧，实际 chat 帧数 %d", chatCount)
	}
	if lastChat.Stage != "idle" {
		t.Fatalf("终态前最后一帧 chat.stage = %q, want idle", lastChat.Stage)
	}
	// 刷新页面会重新拉取快照。Web API 与 SSE 在没有原生客户端协商头的情况下也必须保留同一时间。
	_, wrong := s.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncChatGet, map[string]any{
		"conversation_ref": sent.ConversationRef, "restore": true, "goal_id": "g-another",
	}, nil)
	var denied map[string]any
	if json.Unmarshal(wrong, &denied) != nil || denied["entries"] != nil || denied["conversation_ref"] != nil || codeOf(denied) != uiprotocol.CodeNotFound {
		t.Fatalf("刷新时跨目标读取未被拒绝：%s", wrong)
	}
	_, raw := s.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncChatGet, map[string]any{"conversation_ref": sent.ConversationRef, "restore": true}, nil)
	var reopened uiprotocol.ChatOut
	if err := json.Unmarshal(raw, &reopened); err != nil || len(reopened.Entries) != len(lastChat.Entries) {
		t.Fatalf("刷新读取失败：%s", raw)
	}
	for i, e := range lastChat.Entries {
		if _, err := time.Parse(time.RFC3339Nano, e.CreatedAt); err != nil || e.CreatedAt != reopened.Entries[i].CreatedAt || i < len(first.Entries) && first.Entries[i].CreatedAt != e.CreatedAt || i < len(sent.Entries) && sent.Entries[i].CreatedAt != e.CreatedAt {
			t.Fatalf("Web 发送、流式快照、刷新后第 %d 条消息时间不一致", i)
		}
	}

	fullText := ""
	for _, e := range lastChat.Entries {
		fullText += e.Text
	}
	if !strings.Contains(fullText, "片段一") || !strings.Contains(fullText, "片段二") {
		t.Fatalf("最终帧应包含两段流式正文，实际 %q", fullText)
	}
	select {
	case extra, open := <-ch:
		if open {
			t.Fatalf("done 之后不应再收到 SSE 帧：%+v", extra)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("done 之后服务器未正常关闭 SSE 连接")
	}
}

func TestWebStreamTaskIncrementalAndDone(t *testing.T) {
	stack := &fakeStack{block: true, verdict: runmodel.VerdictVerified}
	root := t.TempDir()
	state := filepath.Join(root, "state")
	source := filepath.Join(root, "project")
	checks := filepath.Join(root, "checks")
	notes := filepath.Join(root, "notes")
	for _, dir := range []string{state, source, checks, notes} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := taskruntime.New(taskruntime.Config{Dir: state, Executor: stack, Preparer: stack, Verifier: stack})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	verifier := runmodel.VerifierProfile{Ref: "stock", Argv: []string{"node", "/checks/check.js"}, ReadRoot: checks,
		AllowedPaths: []string{"stock.js"}, Digest: "verifier-digest"}
	const nativeToken = "web-stream-task-token"
	svc, err := New(Config{Workspace: source, Token: nativeToken, BudgetSettingsPath: filepath.Join(root, "budget.json"), Tasks: &TasksConfig{
		Runtime: rt, Artifacts: fakeArtifacts{stack},
		Profiles: []TaskProfile{{Ref: "fake-agent", Label: "Fake", Agent: "fake", Model: "fake-model", NetworkMode: "none",
			Runtime:   runmodel.RuntimeProfile{Ref: "fake-agent", Digest: "profile-digest", Image: "a@sha256:x", Argv: []string{"true"}, Model: "fake-model"},
			Available: true}},
		Workspaces:         []TaskWorkspace{{Ref: "demo", Label: "演示工程", Root: source, ReadOnly: []TaskReadRoot{{Ref: "notes", Label: "说明", Path: notes}}}},
		Verifiers:          []TaskVerifier{{Ref: "stock", Label: "库存验收", Profile: verifier}},
		MaxDeadlineSeconds: 3600,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)

	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = svc.Handler(HandlerOptions{Address: server.Listener.Addr().String()})
	server.Start()
	t.Cleanup(server.Close)

	client, err := uiclient.New(uiclient.Config{URL: server.URL, InstanceID: svc.InstanceID(), Token: nativeToken})
	if err != nil {
		t.Fatal(err)
	}
	cookie, _ := webStreamTestSession(t, server.URL, nativeToken)

	subArgs := uiprotocol.TasksSubmitArgs{ExpectedBackendInstanceID: svc.InstanceID(), CommandID: "cmd-task-stream-1",
		Goal: "SSE 任务流测试", GoalMode: uiprotocol.TaskGoalHost, ProfileRef: "fake-agent", WorkspaceRef: "demo",
		ReadRefs: []string{"notes"}, VerifierRef: "stock", DeadlineSeconds: 120}
	var submitted uiprotocol.TaskDetailOut
	if err := client.Call(t.Context(), uiprotocol.FuncTasksSubmit, subArgs, &submitted); err != nil {
		t.Fatal(err)
	}
	var current uiprotocol.TaskDetailOut
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if err := client.Call(t.Context(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: submitted.TaskID}, &current); err != nil {
			t.Fatal(err)
		}
		if current.Stage == "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if current.Stage != "running" {
		t.Fatalf("任务未进入 running：%s", current.Stage)
	}

	resp, cancel, ch := openWebStreamTestHTTP(t, server.URL+"/web/api/stream?kind=task&task_id="+submitted.TaskID, cookie, http.Header{
		"Origin":         {server.URL},
		"Sec-Fetch-Site": {"same-origin"},
	})
	defer cancel()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("task SSE status = %d, want 200", resp.StatusCode)
	}

	firstFrame, ok := nextWebStreamTestFrame(t, ch)
	if !ok || firstFrame.event != "task" {
		t.Fatalf("task 首帧必须为 task，得到 %+v ok=%v", firstFrame, ok)
	}
	var first webTaskStreamPayload
	if err := json.Unmarshal([]byte(firstFrame.data), &first); err != nil {
		t.Fatal(err)
	}
	if first.Detail.TaskID != submitted.TaskID || taskStreamStageTerminal(first.Detail.Stage) {
		t.Fatalf("task 首帧 detail 不符：%+v", first.Detail)
	}
	if first.Events == nil {
		t.Fatal("events 必须编码为数组而非 null")
	}

	if err := client.Call(t.Context(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: submitted.TaskID}, &current); err != nil {
		t.Fatal(err)
	}
	var cancelled uiprotocol.TaskDetailOut
	if err := client.Call(t.Context(), uiprotocol.FuncTasksCancel, uiprotocol.TasksCancelArgs{
		CommandID: "cmd-task-cancel-1", TaskID: submitted.TaskID, ExpectedRevision: current.Revision,
		ExpectedBackendInstanceID: svc.InstanceID(),
	}, &cancelled); err != nil {
		t.Fatal(err)
	}

	taskCount := 1
	lastTask := first
	gotDone := false
	for !gotDone {
		f, ok := nextWebStreamTestFrame(t, ch)
		if !ok {
			t.Fatal("收到 task done 前流意外关闭")
		}
		switch f.event {
		case "task":
			taskCount++
			if err := json.Unmarshal([]byte(f.data), &lastTask); err != nil {
				t.Fatal(err)
			}
		case "done":
			var done struct {
				Stage string `json:"stage"`
			}
			if err := json.Unmarshal([]byte(f.data), &done); err != nil {
				t.Fatal(err)
			}
			if done.Stage != "canceled" {
				t.Fatalf("done.stage = %q, want canceled", done.Stage)
			}
			gotDone = true
		}
	}
	if taskCount < 2 {
		t.Fatalf("task 应至少收到一次增量帧，实际 %d", taskCount)
	}
	if lastTask.Detail.Stage != "canceled" {
		t.Fatalf("最后 task 帧 stage = %q, want canceled", lastTask.Detail.Stage)
	}
	select {
	case extra, open := <-ch:
		if open {
			t.Fatalf("task done 之后不应再收到 SSE 帧：%+v", extra)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("task done 之后服务器未正常关闭 SSE 连接")
	}
}

type webStreamTestRig struct {
	h      *webAPIHandler
	server *httptest.Server
	cookie *http.Cookie
	csrf   string
}

func startWebStreamTestRig(t *testing.T, svc *Service, writeTimeout time.Duration) *webStreamTestRig {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	addr := srv.Listener.Addr().String()
	endpoint, ok := parseWebEndpoint(addr, svc.instanceID)
	if !ok {
		_ = srv.Listener.Close()
		t.Fatalf("parseWebEndpoint 失败：%s", addr)
	}
	store := newWebSessionStore(svc.instanceID, defaultWebRuntimeOptions())
	store.open()
	h := &webAPIHandler{
		s:        svc,
		sem:      make(chan struct{}, MaxConcurrent),
		endpoint: endpoint,
		store:    store,
		cop:      http.NewCrossOriginProtection(),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/web/api/stream", h.handleStream)
	mux.HandleFunc("/web/api", h.handleAPI)
	srv.Config.Handler = mux
	srv.Config.WriteTimeout = writeTimeout
	srv.Config.ReadHeaderTimeout = ReadTimeout
	srv.Start()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	sessionID, rec, _, err := store.createSession(endpoint.origin, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return &webStreamTestRig{
		h:      h,
		server: srv,
		cookie: &http.Cookie{Name: endpoint.cookieName, Value: sessionID},
		csrf:   rec.csrf,
	}
}

func postWebStreamRigAPI(rig *webStreamTestRig, funcName string, args map[string]any) (int, []byte, error) {
	merged := map[string]any{"api_version": uiprotocol.APIVersion, "request_id": "web-stream-test"}
	for k, v := range args {
		merged[k] = v
	}
	raw, err := json.Marshal(map[string]any{"func_name": funcName, "func_args": merged})
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(http.MethodPost, rig.server.URL+"/web/api", strings.NewReader(string(raw)))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", rig.server.URL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(WebCSRFHeader, rig.csrf)
	req.AddCookie(rig.cookie)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func callWebStreamRigAPI(t *testing.T, rig *webStreamTestRig, funcName string, args map[string]any) (int, []byte) {
	t.Helper()
	status, raw, err := postWebStreamRigAPI(rig, funcName, args)
	if err != nil {
		t.Fatalf("POST /web/api %s 失败：%v", funcName, err)
	}
	return status, raw
}

func webStreamArgsMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	delete(out, "request_id")
	delete(out, "api_version")
	return out
}

func openWebStreamRigHTTP(t *testing.T, rig *webStreamTestRig, query string) (*http.Response, context.CancelFunc, <-chan webStreamTestFrame) {
	t.Helper()
	resp, cancel, ch := openWebStreamTestHTTP(t, rig.server.URL+"/web/api/stream?"+query, rig.cookie, http.Header{
		"Origin":         {rig.server.URL},
		"Sec-Fetch-Site": {"same-origin"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("打开 SSE 返回 status=%d, want 200", resp.StatusCode)
	}
	return resp, cancel, ch
}

func pollWebStreamFrame(ch <-chan webStreamTestFrame, timeout time.Duration) (webStreamTestFrame, bool) {
	select {
	case f, ok := <-ch:
		return f, ok
	case <-time.After(timeout):
		return webStreamTestFrame{}, false
	}
}

func waitWebStreamActiveCount(t *testing.T, h *webAPIHandler, want int32) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if h.activeStreams.Load() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("activeStreams = %d, want %d", h.activeStreams.Load(), want)
}

func startWebStreamAPIHammer(t *testing.T, rig *webStreamTestRig, funcName string, args map[string]any) (func(), *atomic.Int32) {
	t.Helper()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var calls atomic.Int32
	errCh := make(chan error, 16)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				status, raw, err := postWebStreamRigAPI(rig, funcName, args)
				if err != nil {
					select {
					case errCh <- fmt.Errorf("%s 请求失败：%w", funcName, err):
					default:
					}
					return
				}
				if status != http.StatusOK {
					select {
					case errCh <- fmt.Errorf("%s 返回 %d：%s", funcName, status, raw):
					default:
					}
					return
				}
				calls.Add(1)
			}
		}()
	}
	return func() {
		close(stop)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Errorf("SSE 并发期间普通 API 受阻：%v", err)
		}
	}, &calls
}

func TestWebStreamMultiReadChatConcurrentAPI(t *testing.T) {
	releasePath := setupWebStreamFakeMcode(t)
	ws := newWebTestServer(t)
	rig := startWebStreamTestRig(t, ws.svc, 500*time.Millisecond)

	status, raw := callWebStreamRigAPI(t, rig, uiprotocol.FuncChatSend, map[string]any{
		"agent_ref":                    "mcode",
		"command_id":                   "cmd-stream-multi-reader",
		"text":                         "多标签并发订阅同一对话",
		"expected_backend_instance_id": ws.svc.InstanceID(),
	})
	if status != http.StatusOK {
		t.Fatalf("chat.send 失败：status=%d body=%s", status, raw)
	}
	var sent uiprotocol.ChatOut
	if err := json.Unmarshal(raw, &sent); err != nil || sent.ConversationRef == "" {
		t.Fatalf("chat.send 返回异常：err=%v body=%s", err, raw)
	}
	query := "kind=chat&conversation_ref=" + url.QueryEscape(sent.ConversationRef)
	const readers = 4
	chs := make([]<-chan webStreamTestFrame, readers)
	cancels := make([]context.CancelFunc, readers)
	for i := 0; i < readers; i++ {
		_, cancel, ch := openWebStreamRigHTTP(t, rig, query)
		cancels[i] = cancel
		chs[i] = ch
	}
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
	}()

	for i, ch := range chs {
		f, ok := pollWebStreamFrame(ch, 5*time.Second)
		if !ok || f.event != "chat" {
			t.Fatalf("读端 %d 首帧异常：%+v ok=%v", i, f, ok)
		}
	}
	if got := rig.h.activeStreams.Load(); got != readers {
		t.Fatalf("活跃流数 = %d, want %d", got, readers)
	}
	if got := len(rig.h.sem); got != 0 {
		t.Fatalf("SSE 流不应占用 h.sem，当前占用 %d", got)
	}

	stopHammer, calls := startWebStreamAPIHammer(t, rig, uiprotocol.FuncCapabilitiesGet, nil)
	// 保持超过外层 WriteTimeout 的空闲期，验证写截止时间已清除且连接不被掐断。
	time.Sleep(750 * time.Millisecond)
	if got := rig.h.activeStreams.Load(); got != readers {
		t.Fatalf("WriteTimeout 后活跃流数 = %d, want %d", got, readers)
	}
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		stopHammer()
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make([]error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ch := chs[idx]
			chatCount := 1 // 首帧 chat 已在主协程读取并校验
			last := uiprotocol.ChatOut{}
			gotDone := false
			for !gotDone {
				f, ok := pollWebStreamFrame(ch, 8*time.Second)
				if !ok {
					errs[idx] = fmt.Errorf("读端 %d 在 done 前断流", idx)
					return
				}
				switch f.event {
				case "chat":
					chatCount++
					if err := json.Unmarshal([]byte(f.data), &last); err != nil {
						errs[idx] = err
						return
					}
				case "done":
					var done webStreamDonePayload
					if err := json.Unmarshal([]byte(f.data), &done); err != nil {
						errs[idx] = err
						return
					}
					if done.Stage != "idle" {
						errs[idx] = fmt.Errorf("done.stage = %q, want idle", done.Stage)
						return
					}
					gotDone = true
				}
			}
			if chatCount < 2 || last.Stage != "idle" {
				errs[idx] = fmt.Errorf("chat 帧数或终态不足：count=%d stage=%q", chatCount, last.Stage)
				return
			}
			full := ""
			for _, e := range last.Entries {
				full += e.Text
			}
			if !strings.Contains(full, "片段一") || !strings.Contains(full, "片段二") {
				errs[idx] = fmt.Errorf("终态正文不完整：%q", full)
				return
			}
			if extra, open := pollWebStreamFrame(ch, 2*time.Second); open {
				errs[idx] = fmt.Errorf("done 之后仍有帧：%+v", extra)
			}
		}(i)
	}
	wg.Wait()
	stopHammer()
	if calls.Load() == 0 {
		t.Fatal("并发 SSE 期间未成功执行任何 ui.capabilities.get")
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("读端 %d 校验失败：%v", i, err)
		}
	}
	waitWebStreamActiveCount(t, rig.h, 0)
}

func TestWebStreamMultiReadTaskConcurrentAPI(t *testing.T) {
	stack := &fakeStack{block: true, verdict: runmodel.VerdictVerified}
	root := t.TempDir()
	state := filepath.Join(root, "state")
	source := filepath.Join(root, "project")
	checks := filepath.Join(root, "checks")
	notes := filepath.Join(root, "notes")
	for _, dir := range []string{state, source, checks, notes} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := taskruntime.New(taskruntime.Config{Dir: state, Executor: stack, Preparer: stack, Verifier: stack})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	verifier := runmodel.VerifierProfile{Ref: "stock", Argv: []string{"node", "/checks/check.js"}, ReadRoot: checks,
		AllowedPaths: []string{"stock.js"}, Digest: "verifier-digest"}
	svc, err := New(Config{Workspace: source, Token: "web-stream-mr-token", BudgetSettingsPath: filepath.Join(root, "budget.json"), Tasks: &TasksConfig{
		Runtime: rt, Artifacts: fakeArtifacts{stack},
		Profiles: []TaskProfile{{Ref: "fake-agent", Label: "Fake", Agent: "fake", Model: "fake-model", NetworkMode: "none",
			Runtime:   runmodel.RuntimeProfile{Ref: "fake-agent", Digest: "profile-digest", Image: "a@sha256:x", Argv: []string{"true"}, Model: "fake-model"},
			Available: true}},
		Workspaces:         []TaskWorkspace{{Ref: "demo", Label: "演示工程", Root: source, ReadOnly: []TaskReadRoot{{Ref: "notes", Label: "说明", Path: notes}}}},
		Verifiers:          []TaskVerifier{{Ref: "stock", Label: "库存验收", Profile: verifier}},
		MaxDeadlineSeconds: 3600,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)

	rig := startWebStreamTestRig(t, svc, 500*time.Millisecond)
	subArgs := uiprotocol.TasksSubmitArgs{ExpectedBackendInstanceID: svc.InstanceID(), CommandID: "cmd-task-multi-reader",
		Goal: "SSE 多读任务测试", GoalMode: uiprotocol.TaskGoalHost, ProfileRef: "fake-agent", WorkspaceRef: "demo",
		ReadRefs: []string{"notes"}, VerifierRef: "stock", DeadlineSeconds: 120}
	status, raw := callWebStreamRigAPI(t, rig, uiprotocol.FuncTasksSubmit, webStreamArgsMap(t, subArgs))
	if status != http.StatusOK {
		t.Fatalf("tasks.submit 失败：status=%d body=%s", status, raw)
	}
	var submitted uiprotocol.TaskDetailOut
	if err := json.Unmarshal(raw, &submitted); err != nil {
		t.Fatal(err)
	}

	var current uiprotocol.TaskDetailOut
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		st, body := callWebStreamRigAPI(t, rig, uiprotocol.FuncTasksGet, map[string]any{"task_id": submitted.TaskID})
		if st != http.StatusOK {
			t.Fatalf("tasks.get 失败：%d %s", st, body)
		}
		if err := json.Unmarshal(body, &current); err != nil {
			t.Fatal(err)
		}
		if current.Stage == "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if current.Stage != "running" {
		t.Fatalf("任务未进入 running：%s", current.Stage)
	}

	query := "kind=task&task_id=" + url.QueryEscape(submitted.TaskID)
	const readers = 4
	chs := make([]<-chan webStreamTestFrame, readers)
	cancels := make([]context.CancelFunc, readers)
	for i := 0; i < readers; i++ {
		_, cancel, ch := openWebStreamRigHTTP(t, rig, query)
		cancels[i] = cancel
		chs[i] = ch
	}
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
	}()

	for i, ch := range chs {
		f, ok := pollWebStreamFrame(ch, 5*time.Second)
		if !ok || f.event != "task" {
			t.Fatalf("task 读端 %d 首帧异常：%+v ok=%v", i, f, ok)
		}
	}
	if got := rig.h.activeStreams.Load(); got != readers {
		t.Fatalf("活跃 task 流数 = %d, want %d", got, readers)
	}
	if got := len(rig.h.sem); got != 0 {
		t.Fatalf("task SSE 不应占用 h.sem，当前占用 %d", got)
	}

	stopHammer, calls := startWebStreamAPIHammer(t, rig, uiprotocol.FuncCapabilitiesGet, nil)
	time.Sleep(600 * time.Millisecond)

	st, body := callWebStreamRigAPI(t, rig, uiprotocol.FuncTasksGet, map[string]any{"task_id": submitted.TaskID})
	if st != http.StatusOK {
		t.Fatalf("取消前 tasks.get 失败：%d %s", st, body)
	}
	if err := json.Unmarshal(body, &current); err != nil {
		t.Fatal(err)
	}
	st, body = callWebStreamRigAPI(t, rig, uiprotocol.FuncTasksCancel, map[string]any{
		"command_id": "cmd-task-multi-cancel", "task_id": submitted.TaskID,
		"expected_revision": current.Revision, "expected_backend_instance_id": svc.InstanceID(),
	})
	if st != http.StatusOK {
		t.Fatalf("tasks.cancel 失败：%d %s", st, body)
	}

	var wg sync.WaitGroup
	errs := make([]error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ch := chs[idx]
			taskCount := 1 // 首帧 task 已在主协程读取并校验
			gotDone := false
			for !gotDone {
				f, ok := pollWebStreamFrame(ch, 8*time.Second)
				if !ok {
					errs[idx] = fmt.Errorf("task 读端 %d 在 done 前断流", idx)
					return
				}
				switch f.event {
				case "task":
					taskCount++
					var payload webTaskStreamPayload
					if err := json.Unmarshal([]byte(f.data), &payload); err != nil {
						errs[idx] = err
						return
					}
				case "done":
					var done webStreamDonePayload
					if err := json.Unmarshal([]byte(f.data), &done); err != nil {
						errs[idx] = err
						return
					}
					if done.Stage != "canceled" {
						errs[idx] = fmt.Errorf("done.stage = %q, want canceled", done.Stage)
						return
					}
					gotDone = true
				}
			}
			if taskCount < 2 {
				errs[idx] = fmt.Errorf("task 增量帧不足：%d", taskCount)
			}
		}(i)
	}
	wg.Wait()
	stopHammer()
	if calls.Load() == 0 {
		t.Fatal("并发 task SSE 期间未成功执行任何 ui.capabilities.get")
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("task 读端 %d 校验失败：%v", i, err)
		}
	}
	waitWebStreamActiveCount(t, rig.h, 0)
}

type webStreamDeadlineSpyWriter struct {
	*httptest.ResponseRecorder
	mu        sync.Mutex
	deadlines []time.Time
}

func (w *webStreamDeadlineSpyWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	w.deadlines = append(w.deadlines, deadline)
	w.mu.Unlock()
	return nil
}

type webStreamUnwrapOnlyWriter struct{ inner http.ResponseWriter }

func (w *webStreamUnwrapOnlyWriter) Header() http.Header         { return w.inner.Header() }
func (w *webStreamUnwrapOnlyWriter) Write(p []byte) (int, error) { return w.inner.Write(p) }
func (w *webStreamUnwrapOnlyWriter) WriteHeader(code int)        { w.inner.WriteHeader(code) }
func (w *webStreamUnwrapOnlyWriter) Unwrap() http.ResponseWriter { return w.inner }

type webStreamBareWriter struct{ inner http.ResponseWriter }

func (w *webStreamBareWriter) Header() http.Header         { return w.inner.Header() }
func (w *webStreamBareWriter) Write(p []byte) (int, error) { return w.inner.Write(p) }
func (w *webStreamBareWriter) WriteHeader(code int)        { w.inner.WriteHeader(code) }

func TestWebStreamWrappedResponseWriterAndDeadline(t *testing.T) {
	releasePath := setupWebStreamFakeMcode(t)
	ws := newWebTestServer(t)
	rig := startWebStreamTestRig(t, ws.svc, time.Second)

	status, raw := callWebStreamRigAPI(t, rig, uiprotocol.FuncChatSend, map[string]any{
		"agent_ref":                    "mcode",
		"command_id":                   "cmd-stream-wrap",
		"text":                         "测试包装 ResponseWriter",
		"expected_backend_instance_id": ws.svc.InstanceID(),
	})
	if status != http.StatusOK {
		t.Fatalf("chat.send 失败：status=%d body=%s", status, raw)
	}
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent uiprotocol.ChatOut
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		_, body := callWebStreamRigAPI(t, rig, uiprotocol.FuncChatGet, map[string]any{"conversation_ref": sent.ConversationRef})
		var got uiprotocol.ChatOut
		if err := json.Unmarshal(body, &got); err == nil && got.Stage == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("对话未进入 idle：%s", body)
		}
		time.Sleep(30 * time.Millisecond)
	}

	t.Run("仅实现 Unwrap 的包装器可 Flush 并清除写截止时间", func(t *testing.T) {
		spy := &webStreamDeadlineSpyWriter{ResponseRecorder: httptest.NewRecorder()}
		wrapped := &webStreamUnwrapOnlyWriter{inner: spy}
		if _, ok := interface{}(wrapped).(http.Flusher); ok {
			t.Fatal("测试包装器不应直接实现 http.Flusher")
		}
		req := httptest.NewRequest(http.MethodGet, "/web/api/stream?kind=chat&conversation_ref="+url.QueryEscape(sent.ConversationRef), nil)
		req.Host = rig.h.endpoint.host
		req.AddCookie(rig.cookie)
		req.Header.Set("Origin", rig.h.endpoint.origin)
		req.Header.Set("Sec-Fetch-Site", "same-origin")

		rig.h.handleStream(wrapped, req)

		if spy.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", spy.Code, spy.Body.String())
		}
		if !spy.Flushed {
			t.Fatal("ResponseController.Flush 未穿透 Unwrap 触发底层 Flush")
		}
		body := spy.Body.String()
		if !strings.Contains(body, "event: chat\n") || !strings.Contains(body, "event: done\n") {
			t.Fatalf("SSE 正文不完整：%s", body)
		}
		spy.mu.Lock()
		defer spy.mu.Unlock()
		foundZero := false
		for _, d := range spy.deadlines {
			if d.IsZero() {
				foundZero = true
			}
		}
		if !foundZero {
			t.Fatalf("未通过 SetWriteDeadline 清除写截止时间，记录为 %v", spy.deadlines)
		}
		if got := rig.h.activeStreams.Load(); got != 0 {
			t.Fatalf("流结束后 activeStreams = %d, want 0", got)
		}
	})

	t.Run("不支持 Flush 且无 Unwrap 时返回 500", func(t *testing.T) {
		rec := httptest.NewRecorder()
		wrapped := &webStreamBareWriter{inner: rec}
		req := httptest.NewRequest(http.MethodGet, "/web/api/stream?kind=chat&conversation_ref="+url.QueryEscape(sent.ConversationRef), nil)
		req.Host = rig.h.endpoint.host
		req.AddCookie(rig.cookie)
		req.Header.Set("Origin", rig.h.endpoint.origin)
		rig.h.handleStream(wrapped, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500, body=%s", rec.Code, rec.Body.String())
		}
		if got := rig.h.activeStreams.Load(); got != 0 {
			t.Fatalf("500 返回后 activeStreams = %d, want 0", got)
		}
	})
}

func TestWebStreamSlotLimitAndRelease(t *testing.T) {
	releasePath := setupWebStreamFakeMcode(t)
	ws := newWebTestServer(t)
	rig := startWebStreamTestRig(t, ws.svc, time.Second)

	sendChat := func(cmdID string) string {
		st, raw := callWebStreamRigAPI(t, rig, uiprotocol.FuncChatSend, map[string]any{
			"agent_ref":                    "mcode",
			"command_id":                   cmdID,
			"text":                         "测试流槽上限与释放",
			"expected_backend_instance_id": ws.svc.InstanceID(),
		})
		if st != http.StatusOK {
			t.Fatalf("chat.send 失败：%d %s", st, raw)
		}
		var out uiprotocol.ChatOut
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out.ConversationRef
	}

	conv1 := sendChat("cmd-stream-slot-sem")
	query1 := "kind=chat&conversation_ref=" + url.QueryEscape(conv1)

	t.Run("占满 h.sem 不影响 SSE 且退出归还流槽", func(t *testing.T) {
		for i := 0; i < cap(rig.h.sem); i++ {
			rig.h.sem <- struct{}{}
		}
		defer func() {
			for len(rig.h.sem) > 0 {
				<-rig.h.sem
			}
		}()
		_, cancel, ch := openWebStreamRigHTTP(t, rig, query1)
		f, ok := pollWebStreamFrame(ch, 5*time.Second)
		if !ok || f.event != "chat" {
			cancel()
			t.Fatalf("h.sem 占满时 SSE 首帧失败：%+v ok=%v", f, ok)
		}
		if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
			cancel()
			t.Fatal(err)
		}
		deadline := time.Now().Add(8 * time.Second)
		gotDone := false
		for !gotDone && time.Now().Before(deadline) {
			f, ok := pollWebStreamFrame(ch, 2*time.Second)
			if !ok {
				break
			}
			if f.event == "done" {
				gotDone = true
			}
		}
		cancel()
		if !gotDone {
			t.Fatal("未收到 done 帧")
		}
		waitWebStreamActiveCount(t, rig.h, 0)
	})

	t.Run("达到上限返回 503 CodeRateLimited 断开后全部归还", func(t *testing.T) {
		// 移除共享放行文件，使新对话保持非终态直到客户端主动断开。
		if err := os.Remove(releasePath); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		conv2 := sendChat("cmd-stream-slot-limit")
		query2 := "kind=chat&conversation_ref=" + url.QueryEscape(conv2)
		const limit = maxConcurrentWebStreams
		cancels := make([]context.CancelFunc, 0, limit)
		for i := 0; i < limit; i++ {
			_, cancel, ch := openWebStreamRigHTTP(t, rig, query2)
			cancels = append(cancels, cancel)
			if ch == nil {
				t.Fatal("SSE 事件通道为空")
			}
		}
		closeAll := func() {
			for _, cancel := range cancels {
				cancel()
			}
		}
		defer closeAll()

		waitWebStreamActiveCount(t, rig.h, limit)
		if got := len(rig.h.sem); got != 0 {
			closeAll()
			t.Fatalf("32 个 SSE 占用了 h.sem：len=%d", got)
		}

		st, hdr, raw := webStreamTestGet(t, http.MethodGet, rig.server.URL+"/web/api/stream?"+query2, nil, http.Header{
			"Cookie":         {rig.cookie.Name + "=" + rig.cookie.Value},
			"Origin":         {rig.server.URL},
			"Sec-Fetch-Site": {"same-origin"},
		})
		if st != http.StatusServiceUnavailable {
			closeAll()
			t.Fatalf("超限应返回 503，实际 %d body=%s", st, raw)
		}
		if strings.Contains(hdr.Get("Content-Type"), "text/event-stream") {
			t.Fatalf("503 不应为 SSE Content-Type：%q", hdr.Get("Content-Type"))
		}
		var errOut uiprotocol.ErrorResponse
		if err := json.Unmarshal(raw, &errOut); err != nil {
			t.Fatalf("503 响应非 JSON：%v body=%s", err, raw)
		}
		if errOut.Error.Code != uiprotocol.CodeRateLimited || !errOut.Error.Retryable {
			closeAll()
			t.Fatalf("503 错误契约不符：%+v", errOut.Error)
		}

		closeAll()
		waitWebStreamActiveCount(t, rig.h, 0)

		// 槽位全部归还后可立即重新订阅。
		_, cancel, ch := openWebStreamRigHTTP(t, rig, query2)
		f, ok := pollWebStreamFrame(ch, 5*time.Second)
		cancel()
		if !ok || f.event != "chat" {
			t.Fatalf("释放后重新订阅失败：%+v ok=%v", f, ok)
		}
		waitWebStreamActiveCount(t, rig.h, 0)
	})
}
