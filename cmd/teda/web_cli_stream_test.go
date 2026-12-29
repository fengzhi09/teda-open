//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestWebCLIFourFlagsOnly(t *testing.T) {
	t.Run("help and version exit zero without starting server", func(t *testing.T) {
		for _, args := range [][]string{{"-h"}, {"--help"}} {
			var out bytes.Buffer
			if err := runWebWithOptions(t.Context(), args, webRunOptions{Out: &out}); err != nil {
				t.Fatalf("%v 应返回 nil，实际 %v", args, err)
			}
			text := out.String()
			if text != webUsage {
				t.Fatalf("%v 输出与 webUsage 不一致", args)
			}
			for _, want := range []string{"-c", "-a", "-v", "-h"} {
				if !strings.Contains(text, want) {
					t.Fatalf("%v 帮助缺少 %q：%s", args, want, text)
				}
			}
			if strings.Contains(text, "TEDA WebUI 已就绪") || strings.Contains(text, "--port") {
				t.Fatalf("%v 帮助不应含旧横幅或旧参数：%s", args, text)
			}
		}
		for _, args := range [][]string{{"-v"}, {"-v", "-c", filepath.Join(t.TempDir(), "missing.yaml")}} {
			var out bytes.Buffer
			if err := runWebWithOptions(t.Context(), args, webRunOptions{Out: &out}); err != nil {
				t.Fatalf("%v 应返回 nil，实际 %v", args, err)
			}
			if got := strings.TrimSpace(out.String()); got != "teda "+version {
				t.Fatalf("%v 版本输出 = %q，期望 teda %s", args, got, version)
			}
		}
	})

	t.Run("parse c and a", func(t *testing.T) {
		opts, helped, err := parseWebFlags([]string{"-c", "conf.yaml", "-a", "0.0.0.0:4200"}, io.Discard)
		if err != nil || helped || opts.configFile != "conf.yaml" || opts.addr != "0.0.0.0:4200" {
			t.Fatalf("解析 -c/-a 失败：opts=%+v helped=%v err=%v", opts, helped, err)
		}
		opts, helped, err = parseWebFlags([]string{"-a", "127.0.0.1:0"}, io.Discard)
		if err != nil || helped || opts.addr != "127.0.0.1:0" {
			t.Fatalf("解析 -a 127.0.0.1:0 失败：opts=%+v err=%v", opts, err)
		}
	})

	t.Run("reject legacy flags and bad input", func(t *testing.T) {
		legacy := [][]string{
			{"--port", "4300"},
			{"--current"},
			{"--backend-config", "connection.json"},
			{"--backend", "http://127.0.0.1:8787"},
			{"--project", "甲=/tmp/a", "--project", "乙=/tmp/b"},
			{"--projects-root", t.TempDir()},
			{"-port", "4300"},
			{"-current"},
			{"-a", "bad-address"},
			{"-a", "127.0.0.1:99999"},
			{"-a", "127.0.0.1:-1"},
			{"extra-positional"},
		}
		for _, args := range legacy {
			var out bytes.Buffer
			err := runWebWithOptions(t.Context(), args, webRunOptions{Out: &out})
			if err == nil {
				t.Fatalf("旧参数或非法输入 %v 必须被拒绝", args)
			}
			if strings.Contains(out.String(), "TEDA WebUI 已就绪") {
				t.Fatalf("%v 出错时不得输出就绪横幅", args)
			}
		}
	})
}

func TestWebConfigJSONAndYAMLAndAddrOverride(t *testing.T) {
	dir := t.TempDir()
	writeRaw := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("yaml projects list", func(t *testing.T) {
		p := writeRaw("list.yaml", "addr: 0.0.0.0:4300\nprojects:\n  - 商城=/tmp/shop\n  - 仓库=/tmp/wh\n")
		cfg, err := loadWebLaunchConfig(p)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Addr != "0.0.0.0:4300" || len(cfg.Projects) != 2 || cfg.Projects[0].label != "商城" || cfg.Projects[1].root != "/tmp/wh" {
			t.Fatalf("YAML 配置解析不符预期：%+v", cfg)
		}
	})

	t.Run("yaml map and json object forms", func(t *testing.T) {
		py := writeRaw("map.yaml", "addr: 0.0.0.0:4200\nprojects:\n  仓库: /tmp/wh\n  商城: /tmp/shop\n")
		cfg, err := loadWebLaunchConfig(py)
		if err != nil || len(cfg.Projects) != 2 {
			t.Fatalf("YAML map projects 解析不符预期：%+v err=%v", cfg, err)
		}
		labels := map[string]string{}
		for _, item := range cfg.Projects {
			labels[item.label] = item.root
		}
		if labels["商城"] != "/tmp/shop" || labels["仓库"] != "/tmp/wh" {
			t.Fatalf("YAML map projects 内容不符：%+v", labels)
		}
		pj := writeRaw("objs.json", `{"addr":"127.0.0.1:0","projects":[{"label":"甲","root":"/tmp/a"},{"label":"乙","root":"/tmp/b"}]}`)
		cfg, err = loadWebLaunchConfig(pj)
		if err != nil || len(cfg.Projects) != 2 || cfg.Projects[1].label != "乙" {
			t.Fatalf("JSON 对象 projects 解析不符预期：%+v err=%v", cfg, err)
		}
	})

	t.Run("optional fields in json and yaml", func(t *testing.T) {
		parent := t.TempDir()
		py := writeRaw("root.yml", "addr: 0.0.0.0:4400\nprojects_root: "+parent+"\n")
		cfg, err := loadWebLaunchConfig(py)
		if err != nil || cfg.ProjectsRoot != parent {
			t.Fatalf("YAML projects_root 解析失败：%+v err=%v", cfg, err)
		}
		addr, err := resolveWebAddr("127.0.0.1:0", cfg.Addr)
		if err != nil || addr != "127.0.0.1:0" {
			t.Fatalf("-a 必须覆盖配置文件 addr：got %q err=%v", addr, err)
		}
		addr, err = resolveWebAddr("", cfg.Addr)
		if err != nil || addr != "0.0.0.0:4400" {
			t.Fatalf("未传 -a 时应使用配置文件 addr：got %q err=%v", addr, err)
		}
		addr, err = resolveWebAddr("", "")
		if err != nil || addr != "127.0.0.1:4200" {
			t.Fatalf("默认监听地址应为 127.0.0.1:4200：got %q err=%v", addr, err)
		}

		pj := writeRaw("current.json", `{"current":true}`)
		cfg, err = loadWebLaunchConfig(pj)
		if err != nil || !cfg.Current {
			t.Fatalf("JSON current 解析失败：%+v err=%v", cfg, err)
		}
		pj2 := writeRaw("backend.json", `{"backend_config":"/tmp/conn.json"}`)
		cfg, err = loadWebLaunchConfig(pj2)
		if err != nil || cfg.BackendConfig != "/tmp/conn.json" {
			t.Fatalf("JSON backend_config 解析失败：%+v err=%v", cfg, err)
		}
		pj3 := writeRaw("backendurl.yaml", "backend_url: http://127.0.0.1:8787\n")
		cfg, err = loadWebLaunchConfig(pj3)
		if err != nil || cfg.BackendURL != "http://127.0.0.1:8787" {
			t.Fatalf("YAML backend_url 解析失败：%+v err=%v", cfg, err)
		}
	})

	t.Run("invalid config rejected via runWebWithOptions", func(t *testing.T) {
		for _, body := range []string{
			`{"current":true,"backend_url":"http://127.0.0.1:1"}`,
			`{"backend_url":"http://127.0.0.1:1","backend_config":"/tmp/x"}`,
			`{"addr":"not-an-addr"}`,
		} {
			p := writeRaw("bad.json", body)
			if err := runWebWithOptions(t.Context(), []string{"-c", p}, webRunOptions{Out: io.Discard}); err == nil {
				t.Fatalf("非法配置必须被拒绝：%s", body)
			}
		}
		if err := runWebWithOptions(t.Context(), []string{"-c", filepath.Join(dir, "missing.json")}, webRunOptions{Out: io.Discard}); err == nil {
			t.Fatal("不存在的 -c 文件必须报错")
		}
	})
}

func TestWebConciseSingleProjectOutput(t *testing.T) {
	isolateWebCmdEnv(t)
	svc, origin := startTestBackendHTTPWithConfig(t, backend.Config{
		Workspace: t.TempDir(),
		Token:     webCmdTestToken,
	}, backend.HandlerOptions{WebStaticFS: newWebCmdTestFS()})

	connDir := t.TempDir()
	if err := os.Chmod(connDir, 0o700); err != nil {
		t.Fatal(err)
	}
	connPath := filepath.Join(connDir, "connection.json")
	if err := l2config.WriteConnection(connPath, l2config.Connection{
		URL: origin, Token: webCmdTestToken, BackendInstanceID: svc.InstanceID(),
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var readyURL string
	err := runWebWithOptions(t.Context(), []string{"-c", writeWebTestConfig(t, map[string]any{"backend_config": connPath})}, webRunOptions{
		Out: &out,
		OnReady: func(info uiclient.WebAccessInfo, _ string, _ bool) {
			readyURL = info.URL
		},
	})
	if err != nil {
		t.Fatalf("单工程启动失败：%v", err)
	}
	got := out.String()
	if strings.Contains(got, "TEDA WebUI 已就绪") || strings.Count(got, "\n") != 1 || strings.TrimSpace(got) != readyURL ||
		!strings.HasPrefix(strings.TrimSpace(got), "http://") {
		t.Fatalf("单工程输出应为单行真实地址，实际 %q（readyURL=%q）", got, readyURL)
	}
}

type streamTestHubResult struct {
	hub          *webProjectsHandler
	binding      webProjectBinding
	cookieVal    string
	queries      <-chan string
	upstreamDone <-chan struct{}
}

func newStreamTestHub(t *testing.T) streamTestHubResult {
	t.Helper()
	const (
		upstreamToken = "stream-upstream-token-123"
		cookieValue   = "stream-session-cookie-abc"
	)
	project := webProjectInfo{
		ID: "p-stream01", Label: "流式工程", InstanceID: "inst-stream-1", WorkspaceID: "ws-stream-1", Revision: 1,
	}
	queries := make(chan string, 4)
	upstreamDone := make(chan struct{})
	var doneOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case uiprotocol.ProjectWebBindingPath:
			nonce := r.Header.Get(uiprotocol.ProjectWebNonceHeader)
			if r.Header.Get(uiprotocol.ProjectWebProofHeader) != uiprotocol.ProjectWebProof(upstreamToken, "connect", nonce, project.InstanceID, project.WorkspaceID) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set(uiprotocol.ProjectWebProofHeader, uiprotocol.ProjectWebProof(upstreamToken, "accept", nonce, project.InstanceID, project.WorkspaceID))
			w.WriteHeader(http.StatusNoContent)
		case "/web/api/stream":
			if r.Method != http.MethodGet || r.Header.Get("Origin") != "http://"+r.Host {
				writeProjectProblem(w, project.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "bad origin")
				return
			}
			c, err := r.Cookie("teda_web_" + project.InstanceID)
			if err != nil || c.Value != cookieValue {
				writeProjectProblem(w, project.InstanceID, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "bad cookie")
				return
			}
			if len(r.Header.Values("Authorization")) != 0 {
				writeProjectProblem(w, project.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "auth header leaked")
				return
			}
			queries <- r.URL.RawQuery
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, "event: chat\ndata: {\"n\":1}\n\n")
			flusher.Flush()
			select {
			case <-time.After(1500 * time.Millisecond):
			case <-r.Context().Done():
				doneOnce.Do(func() { close(upstreamDone) })
				return
			}
			_, _ = io.WriteString(w, "event: chat\ndata: {\"n\":2}\n\n")
			flusher.Flush()
			<-r.Context().Done()
			doneOnce.Do(func() { close(upstreamDone) })
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	client, err := uiclient.New(uiclient.Config{URL: upstream.URL, InstanceID: project.InstanceID, Token: upstreamToken})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := client.BindProjectWeb(project.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bound.CloseIdleProjectWebConnections)
	p := webProjectBinding{info: project, client: bound, origin: upstream.URL, gate: &sync.RWMutex{}}

	var key [32]byte
	_, _ = rand.Read(key[:])
	block, _ := aes.NewCipher(key[:])
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	h := &webProjectsHandler{
		seal: seal, projects: map[string]webProjectBinding{project.ID: p}, info: []webProjectInfo{project},
	}
	return streamTestHubResult{hub: h, binding: p, cookieVal: cookieValue, queries: queries, upstreamDone: upstreamDone}
}

func TestWebProjectsStreamProxyFlushesAndClearsDeadline(t *testing.T) {
	res := newStreamTestHub(t)
	h, p, upstreamCookieVal, queries := res.hub, res.binding, res.cookieVal, res.queries

	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	h.host = ln.Addr().String()
	h.origin = "http://" + h.host
	h.allowAnyHost = webAllowAnyHost("0.0.0.0:0")
	if !h.allowAnyHost {
		t.Fatal("0.0.0.0 绑定应启用非回环 Host 匹配")
	}
	srv := &http.Server{
		Handler: h, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 500 * time.Millisecond,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// Loopback client via 127.0.0.1 (different Host header from 0.0.0.0 listener addr)
	baseURL := "http://127.0.0.1:" + mustPort(t, ln.Addr().String())

	t.Run("non-loopback host and origin policy", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			url        string
			origin     string
			extra      map[string]string
			wantStatus int
		}{
			{"loopback host with matching origin", baseURL + webProjectsPath + "list", baseURL, nil, http.StatusOK},
			{"matching localhost origin", "http://localhost:" + mustPort(t, ln.Addr().String()) + webProjectsPath + "list", "http://localhost:" + mustPort(t, ln.Addr().String()), nil, http.StatusOK},
			{"evil origin rejected", baseURL + webProjectsPath + "list", "http://evil.example", nil, http.StatusForbidden},
			{"authorization rejected", baseURL + webProjectsPath + "list", baseURL, map[string]string{"Authorization": "Bearer secret"}, http.StatusForbidden},
			{"evil referer rejected", baseURL + webProjectsPath + "list", "", map[string]string{"Referer": "http://evil.example/page"}, http.StatusForbidden},
			{"query rejected on list", baseURL + webProjectsPath + "list?foo=1", baseURL, nil, http.StatusBadRequest},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req, _ := http.NewRequest(http.MethodGet, tc.url, nil)
				if tc.origin != "" {
					req.Header.Set("Origin", tc.origin)
				}
				for k, v := range tc.extra {
					req.Header.Set(k, v)
				}
				resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("status = %d，期望 %d", resp.StatusCode, tc.wantStatus)
				}
			})
		}
	})

	sealed := h.seal.Seal(nil, nil, []byte(upstreamCookieVal), p.cookieScope())
	gwCookie := &http.Cookie{
		Name: webProjectCookiePrefix(h.host) + p.info.ID, Value: base64.RawURLEncoding.EncodeToString(sealed), Path: p.path(),
	}
	streamPath := baseURL + p.path() + "web/api/stream"

	t.Run("stream auth method and query boundaries", func(t *testing.T) {
		noCookie, _ := http.NewRequest(http.MethodGet, streamPath+"?kind=chat&conversation_ref=conv-1", nil)
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(noCookie)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("缺少 Cookie 应返回 401，实际 %d", resp.StatusCode)
		}

		postReq, _ := http.NewRequest(http.MethodPost, streamPath+"?kind=chat&conversation_ref=conv-1", nil)
		postReq.Header.Set("Origin", baseURL)
		postReq.AddCookie(gwCookie)
		resp, err = (&http.Client{Timeout: 3 * time.Second}).Do(postReq)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST stream 应返回 405，实际 %d", resp.StatusCode)
		}

		otherQuery, _ := http.NewRequest(http.MethodGet, baseURL+p.path()+"web/session?kind=chat", nil)
		resp, err = (&http.Client{Timeout: 3 * time.Second}).Do(otherQuery)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("非 stream 路径携带 query 应返回 400，实际 %d", resp.StatusCode)
		}
	})

	t.Run("sse flushes live clears write deadline and closes upstream on client disconnect", func(t *testing.T) {
		rawQuery := "kind=chat&conversation_ref=conv-xyz&goal_id=goal-7"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, streamPath+"?"+rawQuery, nil)
		req.AddCookie(gwCookie)
		// Intentionally omit Origin to mimic native EventSource GET
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatalf("stream 响应头异常：%d %v", resp.StatusCode, resp.Header)
		}

		select {
		case q := <-queries:
			if q != rawQuery {
				t.Fatalf("转发 query 不符：got %q want %q", q, rawQuery)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("上游未收到 stream 请求")
		}

		reader := bufio.NewReader(resp.Body)
		firstEvent := readSSEBlock(t, reader, 900*time.Millisecond)
		if !strings.Contains(firstEvent, `"n":1`) {
			t.Fatalf("首帧内容不符：%q", firstEvent)
		}

		// Sleep past the outer http.Server.WriteTimeout (500ms) before second chunk arrives.
		time.Sleep(700 * time.Millisecond)
		secondEvent := readSSEBlock(t, reader, 3*time.Second)
		if !strings.Contains(secondEvent, `"n":2`) {
			t.Fatalf("第二帧内容不符（可能 WriteTimeout 未清除）：%q", secondEvent)
		}

		cancel() // client disconnect
		select {
		case <-res.upstreamDone:
		case <-time.After(3 * time.Second):
			t.Fatal("客户端断开后上游流未及时关闭")
		}
	})
}

func mustPort(t *testing.T, hostport string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(hostport)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func readSSEBlock(t *testing.T, r *bufio.Reader, timeout time.Duration) string {
	t.Helper()
	type result struct {
		text string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		var sb strings.Builder
		for {
			line, err := r.ReadString('\n')
			sb.WriteString(line)
			if err != nil {
				ch <- result{sb.String(), err}
				return
			}
			if line == "\n" || line == "\r\n" {
				ch <- result{sb.String(), nil}
				return
			}
		}
	}()
	select {
	case res := <-ch:
		if res.err != nil && res.text == "" {
			t.Fatalf("读取 SSE 帧失败：%v", res.err)
		}
		return res.text
	case <-time.After(timeout):
		t.Fatalf("超过 %s 仍未实时收到 SSE 帧（疑似未 Flush）", timeout)
		return ""
	}
}
