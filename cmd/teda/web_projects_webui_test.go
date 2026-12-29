//go:build webui && !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestWebProjectsRealWebUI(t *testing.T) {
	bin := buildWebUIBackendBinary(t)
	isolateWebCmdEnv(t)
	configureProjectVoiceFixture(t)
	rootA, rootB := t.TempDir(), t.TempDir()
	workspaceA, _ := backendlaunch.WorkspaceID(rootA)
	workspaceB, _ := backendlaunch.WorkspaceID(rootB)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ready := make(chan string, 1)
	done := make(chan error, 1)
	var startOut bytes.Buffer
	go func() {
		done <- runWebWithOptions(ctx, []string{"-c", writeWebTestConfig(t, map[string]any{"addr": "127.0.0.1:0", "projects": []string{"商城=" + rootA, "仓库=" + rootB}})}, webRunOptions{
			Binary: bin, Out: &startOut,
			OnReady: func(info uiclient.WebAccessInfo, _ string, _ bool) { ready <- info.URL },
		})
	}()
	var page string
	select {
	case page = <-ready:
	case err := <-done:
		t.Fatalf("多工程服务未就绪：%v", err)
	case <-ctx.Done():
		t.Fatal("等待多工程服务超时")
	}
	if strings.TrimSpace(startOut.String()) != page || strings.Count(startOut.String(), "\n") != 1 ||
		strings.Contains(startOut.String(), "TEDA WebUI 已就绪") {
		t.Fatalf("多工程启动输出应为单行地址，实际：%q", startOut.String())
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("多工程服务关闭失败：%v", err)
		}
	})
	origin := strings.TrimSuffix(page, webProjectsPath)
	if !strings.HasPrefix(origin, "http://127.0.0.1:") {
		t.Fatalf("入口未绑定 IPv4 回环：%s", page)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	send := func(method, path, body string, edit func(*http.Request), wanted int) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if method == http.MethodPost {
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
		}
		if edit != nil {
			edit(req)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != wanted {
			t.Fatalf("%s %s: status=%d want=%d err=%v body=%s", method, path, resp.StatusCode, wanted, err, raw)
		}
		return resp, raw
	}

	index, html := send(http.MethodGet, webProjectsPath, "", nil, http.StatusOK)
	if policy := index.Header.Get("Permissions-Policy"); !strings.Contains(policy, "microphone=(self)") {
		t.Fatalf("多工程首页麦克风策略错误：%s", policy)
	}
	assets := regexp.MustCompile(`/web/assets/[A-Za-z0-9._-]+\.(?:js|css)`).FindAllString(string(html), -1)
	if len(assets) < 2 {
		t.Fatalf("缺少生产构建资源：%s", html)
	}
	worklets := regexp.MustCompile(`/web/assets/capture[.]worklet-[A-Za-z0-9_-]+[.]js`)
	for _, asset := range assets {
		_, content := send(http.MethodGet, asset, "", nil, http.StatusOK)
		if worklet := worklets.FindString(string(content)); worklet != "" {
			resp, _ := send(http.MethodGet, worklet, "", nil, http.StatusOK)
			if resp.Header.Get("Content-Type") != "application/javascript; charset=utf-8" ||
				resp.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" {
				t.Fatalf("录音模块 MIME 或跨域资源策略错误：%v", resp.Header)
			}
			t.Logf("同源录音模块已正确分发：%s", worklet)
		}
	}
	_, raw := send(http.MethodGet, webProjectsPath+"list", "", nil, http.StatusOK)
	var list struct {
		Projects []webProjectInfo `json:"projects"`
	}
	if json.Unmarshal(raw, &list) != nil || len(list.Projects) != 2 {
		t.Fatalf("工程列表异常：%s", raw)
	}
	a, b := list.Projects[0], list.Projects[1]
	if a.WorkspaceID != workspaceA || b.WorkspaceID != workspaceB || a.ID == b.ID || a.InstanceID == b.InstanceID ||
		a.Label != "商城" || b.Label != "仓库" || strings.Contains(string(raw), rootA) || strings.Contains(string(raw), rootB) {
		t.Fatalf("工程标识异常或透露宿主路径：%s", raw)
	}
	pathA, pathB := webProjectsPath+a.ID+"/", webProjectsPath+b.ID+"/"
	for _, path := range []string{pathA, pathB} {
		index, _ := send(http.MethodGet, path, "", nil, http.StatusOK)
		if !strings.Contains(index.Header.Get("Permissions-Policy"), "microphone=(self)") ||
			!strings.Contains(index.Header.Get("Content-Security-Policy"), "script-src 'self'") {
			t.Fatalf("%s 文档麦克风或脚本策略错误：%v", path, index.Header)
		}
	}
	send(http.MethodGet, webProjectsPath+"list", "", func(r *http.Request) { r.Host = "other.example" }, http.StatusForbidden)
	send(http.MethodGet, webProjectsPath+"list", "", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }, http.StatusForbidden)
	send(http.MethodPost, pathA+"web/session", "{}", func(r *http.Request) { r.Header.Set("Origin", "https://other.example") }, http.StatusForbidden)
	send(http.MethodPost, pathA+"web/session", "{}", func(r *http.Request) { r.Header.Del("Origin") }, http.StatusForbidden)
	send(http.MethodPost, pathA+"web/session", "{}", func(r *http.Request) { r.Header.Set("Authorization", "Bearer synthetic") }, http.StatusForbidden)
	send(http.MethodPost, pathA+"web%2fsession", "{}", nil, http.StatusBadRequest)
	send(http.MethodPost, pathA+"../"+b.ID+"/web/session", "{}", nil, http.StatusNotFound)
	send(http.MethodPost, pathA+"web/session?token=synthetic", "{}", nil, http.StatusBadRequest)
	send(http.MethodPost, pathA+"web/open", "{}", nil, http.StatusNotFound)
	send(http.MethodPost, pathA+"web/handoff", "{}", nil, http.StatusForbidden)
	send(http.MethodPost, pathA+"api/func_routes", "{}", nil, http.StatusNotFound)
	send(http.MethodPost, "/web/session", "{}", nil, http.StatusNotFound)
	send(http.MethodPost, pathA+"web/session", `{"code":"synthetic"}`, nil, http.StatusBadRequest)

	start := func(path string, p webProjectInfo) (string, *http.Cookie) {
		t.Helper()
		resp, raw := send(http.MethodPost, path+"web/session", "{}", nil, http.StatusOK)
		var session backend.WebSessionOut
		cookies := resp.Cookies()
		if json.Unmarshal(raw, &session) != nil || session.InstanceID != p.InstanceID || session.CSRF == "" || session.Handoff != nil ||
			len(cookies) != 1 || cookies[0].Name != webProjectCookiePrefix(strings.TrimPrefix(origin, "http://"))+p.ID || cookies[0].Path != path ||
			!cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Domain != "" || cookies[0].MaxAge <= 0 {
			t.Fatalf("工程会话不符合合同：%s", raw)
		}
		reload, replay := send(http.MethodPost, path+"web/session", "{}", nil, http.StatusOK)
		var restored backend.WebSessionOut
		if json.Unmarshal(replay, &restored) != nil || restored.InstanceID != session.InstanceID || restored.CSRF != session.CSRF ||
			!restored.ExpiresAt.Equal(session.ExpiresAt) || len(reload.Cookies()) != 0 {
			t.Fatal("同一工程刷新时会话被延长或更换")
		}
		return session.CSRF, cookies[0]
	}
	csrfA, cookieA := start(pathA, a)
	urlB, _ := url.Parse(origin + pathB)
	if used := jar.Cookies(urlB); len(used) != 0 {
		t.Fatalf("A 的 Cookie 越界到 B：%v", used)
	}
	csrfB, cookieB := start(pathB, b)
	voiceA, voiceB := pathA+"web/voice", pathB+"web/voice"
	voiceBody := func(instance, workspace, pcm string) string {
		t.Helper()
		body, err := json.Marshal(uiprotocol.WebVoiceRequest{InstanceID: instance, WorkspaceID: workspace, PCMBase64: pcm})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	withCSRF := func(csrf string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(backend.WebCSRFHeader, csrf) }
	}
	_, preflightRaw := send(http.MethodPost, pathA+"web/managed/preflight", "{}", withCSRF(csrfA), http.StatusOK)
	var preflight backend.WebManagedPreflightOut
	if uiprotocol.DecodeStrict(preflightRaw, &preflight) != nil || preflight.WorkspaceID != workspaceA || preflight.Running {
		t.Fatalf("未登记工程的预检未绑定当前工程：%s", preflightRaw)
	}
	audioA := voiceBody(a.InstanceID, a.WorkspaceID, "YWE=")
	audioB := voiceBody(b.InstanceID, b.WorkspaceID, "YmI=")
	send(http.MethodPost, voiceB, audioB, nil, http.StatusForbidden)
	send(http.MethodPost, voiceB, audioB, withCSRF(csrfA), http.StatusForbidden)
	send(http.MethodPost, voiceB, audioA, withCSRF(csrfB), http.StatusForbidden)
	send(http.MethodPost, voiceB, voiceBody(a.InstanceID, b.WorkspaceID, "YWE="), withCSRF(csrfB), http.StatusConflict)
	send(http.MethodPost, voiceB, audioB, func(r *http.Request) {
		withCSRF(csrfB)(r)
		r.AddCookie(cookieA)
	}, http.StatusForbidden)
	send(http.MethodPost, voiceB+"?model=synthetic", audioB, withCSRF(csrfB), http.StatusBadRequest)
	send(http.MethodPost, voiceB, audioB, func(r *http.Request) {
		withCSRF(csrfB)(r)
		r.Header.Set("Origin", "https://other.example")
	}, http.StatusForbidden)
	send(http.MethodPost, voiceB, strings.Repeat(" ", uiprotocol.WebVoiceMaxBodyBytes+1), withCSRF(csrfB), http.StatusRequestEntityTooLarge)
	for _, check := range []struct {
		path, csrf, audio, text string
		project                 webProjectInfo
	}{{voiceA, csrfA, audioA, "语音样本甲", a}, {voiceB, csrfB, audioB, "语音样本乙", b}} {
		resp, raw := send(http.MethodPost, check.path, check.audio, withCSRF(check.csrf), http.StatusOK)
		var voice uiprotocol.WebVoiceResponse
		if uiprotocol.DecodeStrict(raw, &voice) != nil || voice.InstanceID != check.project.InstanceID ||
			voice.WorkspaceID != check.project.WorkspaceID || voice.Text != check.text || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("语音结果归属或缓存异常：%s, %v", raw, resp.Header)
		}
	}
	send(http.MethodPost, voiceB, voiceBody(b.InstanceID, b.WorkspaceID, "AAA="), withCSRF(csrfB), http.StatusUnprocessableEntity)
	send(http.MethodPost, voiceB, voiceBody(b.InstanceID, b.WorkspaceID, "Y2M="), withCSRF(csrfB), http.StatusServiceUnavailable)

	for _, check := range []struct {
		root, path, csrf string
		p                webProjectInfo
	}{{rootA, pathA, csrfA, a}, {rootB, pathB, csrfB, b}} {
		name := "中文交付.txt"
		data := "仅属于" + check.p.WorkspaceID
		if err := os.WriteFile(filepath.Join(check.root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(uiprotocol.WebResourceRequest{InstanceID: check.p.InstanceID, WorkspaceID: check.p.WorkspaceID, Action: "read", Target: name})
		resp, raw := send(http.MethodPost, check.path+"web/resource", string(body), withCSRF(check.csrf), http.StatusOK)
		if string(raw) != data || resp.Header.Get(uiprotocol.WebResourceInstanceHeader) != check.p.InstanceID || resp.Header.Get(uiprotocol.WebResourceWorkspaceHeader) != check.p.WorkspaceID || !strings.Contains(resp.Header.Get("Content-Disposition"), "filename*=") {
			t.Fatalf("resource %s %v", raw, resp.Header)
		}
	}
	wrongResource, _ := json.Marshal(uiprotocol.WebResourceRequest{InstanceID: a.InstanceID, WorkspaceID: a.WorkspaceID, Action: "read", Target: "中文交付.txt"})
	send(http.MethodPost, pathB+"web/resource", string(wrongResource), withCSRF(csrfB), http.StatusForbidden)
	capsBody := `{"func_name":"ui.capabilities.get","func_args":{"api_version":"1","request_id":"caps"}}`
	for _, binding := range []struct {
		path, csrf string
		info       webProjectInfo
	}{{pathA, csrfA, a}, {pathB, csrfB, b}} {
		_, raw := send(http.MethodPost, binding.path+"web/api", capsBody, func(r *http.Request) {
			r.Header.Set(backend.WebCSRFHeader, binding.csrf)
		}, http.StatusOK)
		var caps uiprotocol.CapabilitiesOut
		if json.Unmarshal(raw, &caps) != nil || caps.InstanceID != binding.info.InstanceID || caps.Workspace == nil ||
			caps.Workspace.WorkspaceID != binding.info.WorkspaceID || !caps.Board.Available || caps.Tasks.ExecutionAvailable ||
			!slices.Contains(caps.Functions, uiprotocol.FuncDataDisplayRead) || !slices.Contains(caps.Functions, uiprotocol.FuncManagersRead) {
			t.Fatalf("工程能力归属异常或自动开启执行：%s", raw)
		}
	}
	send(http.MethodPost, pathB+"web/api", capsBody, func(r *http.Request) {
		r.Header.Set(backend.WebCSRFHeader, csrfA)
	}, http.StatusForbidden)
	send(http.MethodPost, pathB+"web/api", capsBody, func(r *http.Request) {
		r.Header.Set(backend.WebCSRFHeader, csrfB)
		r.AddCookie(cookieA)
	}, http.StatusForbidden)
	send(http.MethodPost, pathB+"web/api", capsBody, func(r *http.Request) {
		r.Header.Set(backend.WebCSRFHeader, csrfB)
		r.AddCookie(&http.Cookie{Name: cookieB.Name, Value: cookieA.Value})
	}, http.StatusForbidden)

	apply := `{"func_name":"ui.board.apply","func_args":{"api_version":"1","request_id":"apply","command_id":"board-project-test","expected_backend_instance_id":"` +
		a.InstanceID + `","action":"create_topic","title":"只写入商城的测试议题"}}`
	send(http.MethodPost, pathB+"web/api", apply, func(r *http.Request) {
		r.Header.Set(backend.WebCSRFHeader, csrfB)
	}, http.StatusConflict)
	_, raw = send(http.MethodPost, pathA+"web/api", apply, withCSRF(csrfA), http.StatusOK)
	var board uiprotocol.BoardOut
	if json.Unmarshal(raw, &board) != nil || len(board.Topics) != 1 {
		t.Fatalf("测试议题创建失败：%s", raw)
	}
	const privateGoalTitle = "只写入商城的私有测试目标"
	goal := `{"func_name":"ui.board.apply","func_args":{"api_version":"1","request_id":"apply","command_id":"board-create-test-goal","expected_backend_instance_id":"` +
		a.InstanceID + `","action":"create_goal","topic_id":"` + board.Topics[0].ID + `","title":"` + privateGoalTitle + `"}}`
	send(http.MethodPost, pathA+"web/api", goal, withCSRF(csrfA), http.StatusOK)
	for _, check := range []struct {
		path, csrf string
		want       bool
	}{{pathA, csrfA, true}, {pathB, csrfB, false}} {
		_, raw := send(http.MethodPost, check.path+"web/api",
			`{"func_name":"ui.board.get","func_args":{"api_version":"1","request_id":"board"}}`,
			func(r *http.Request) { r.Header.Set(backend.WebCSRFHeader, check.csrf) }, http.StatusOK)
		if strings.Contains(string(raw), "只写入商城的测试议题") != check.want {
			t.Fatalf("工程议题写入跨界或丢失：%s", raw)
		}
	}

	progress := func(workspace, instance string) string {
		return `{"func_name":"ui.data_display.read","func_args":{"api_version":"1","request_id":"progress","workspace_id":"` +
			workspace + `","instance_id":"` + instance + `","query":{"version":1,"template":"bar","source":"project_progress"}}}`
	}
	for _, item := range []struct {
		project                webProjectInfo
		path, csrf, activeRows string
	}{
		{a, pathA, csrfA, `["进行中",1]`},
		{b, pathB, csrfB, `["进行中",0]`},
	} {
		_, raw := send(http.MethodPost, item.path+"web/api", progress(item.project.WorkspaceID, item.project.InstanceID), withCSRF(item.csrf), http.StatusOK)
		var display uiprotocol.DataDisplayReadOut
		if uiprotocol.DecodeStrict(raw, &display) != nil || display.WorkspaceID != item.project.WorkspaceID ||
			display.InstanceID != item.project.InstanceID || display.TemplateURI != "a2ui://teda/data-display/v1/bar" ||
			len(display.Messages) != 3 || !strings.Contains(string(display.Messages[2]), item.activeRows) ||
			strings.Contains(string(raw), privateGoalTitle) {
			t.Fatalf("项目展示跨界或内容错误：%s", raw)
		}
	}
	send(http.MethodPost, pathB+"web/api", progress(a.WorkspaceID, b.InstanceID), withCSRF(csrfB), http.StatusForbidden)
	send(http.MethodPost, pathB+"web/api", progress(b.WorkspaceID, a.InstanceID), withCSRF(csrfB), http.StatusConflict)
	send(http.MethodPost, pathB+"web/api", progress(b.WorkspaceID, b.InstanceID), withCSRF(csrfA), http.StatusForbidden)

	for _, item := range []struct {
		project    webProjectInfo
		path, csrf string
	}{{a, pathA, csrfA}, {b, pathB, csrfB}} {
		for _, view := range []uiprotocol.ManagerView{uiprotocol.ManagerViewMCP, uiprotocol.ManagerViewBSP} {
			args := webManagersArgs(item.project, "project-"+string(view), view)
			res, raw := send(http.MethodPost, item.path+"web/api", string(webManagersRequest(t, args)), withCSRF(item.csrf), http.StatusOK)
			var out uiprotocol.ManagersReadOut
			if uiprotocol.DecodeStrict(raw, &out) != nil || out.RequestID != args.RequestID || out.InstanceID != item.project.InstanceID ||
				out.WorkspaceID != item.project.WorkspaceID || res.Header.Get("Cache-Control") != "no-store" || strings.Contains(string(raw), privateGoalTitle) ||
				strings.Contains(string(raw), rootA) || strings.Contains(string(raw), rootB) {
				t.Fatalf("工程管理器归属或内容有误：%s", raw)
			}
			if view == uiprotocol.ManagerViewMCP && (out.MCP == nil || out.BSP != nil || len(out.MCP.Services) == 0) {
				t.Fatalf("应有 MCP 目录：%s", raw)
			}
			if view == uiprotocol.ManagerViewBSP && (out.MCP != nil || out.BSP == nil || out.BSP.WorkspaceID != item.project.WorkspaceID) {
				t.Fatalf("应有此工程的 BSP 视图：%s", raw)
			}
		}
	}
	managersB := webManagersArgs(b, "guard", uiprotocol.ManagerViewMCP)
	wrongWorkspace := managersB
	wrongWorkspace.WorkspaceID = a.WorkspaceID
	send(http.MethodPost, pathB+"web/api", string(webManagersRequest(t, wrongWorkspace)), withCSRF(csrfB), http.StatusForbidden)
	wrongInstance := managersB
	wrongInstance.ExpectedBackendInstanceID = a.InstanceID
	send(http.MethodPost, pathB+"web/api", string(webManagersRequest(t, wrongInstance)), withCSRF(csrfB), http.StatusConflict)
	send(http.MethodPost, pathB+"web/api", string(webManagersRequest(t, managersB)), withCSRF(csrfA), http.StatusForbidden)
	send(http.MethodPost, pathB+"web/api", string(webManagersRequest(t, managersB)), func(r *http.Request) {
		withCSRF(csrfB)(r)
		r.AddCookie(&http.Cookie{Name: cookieB.Name, Value: cookieA.Value})
	}, http.StatusForbidden)

	resp, _ := send(http.MethodPost, pathA+"web/logout", "{}", func(r *http.Request) {
		r.Header.Set(backend.WebCSRFHeader, csrfA)
	}, http.StatusOK)
	if cookies := resp.Cookies(); len(cookies) != 1 || cookies[0].Name != cookieA.Name || cookies[0].Path != pathA || cookies[0].MaxAge >= 0 {
		t.Fatalf("注销未按工程移除 Cookie：%v", cookies)
	}
	send(http.MethodPost, pathA+"web/api", capsBody, func(r *http.Request) {
		r.Header.Set(backend.WebCSRFHeader, csrfA)
	}, http.StatusUnauthorized)
	send(http.MethodPost, pathB+"web/api", capsBody, func(r *http.Request) {
		r.Header.Set(backend.WebCSRFHeader, csrfB)
	}, http.StatusOK)
	send(http.MethodPost, voiceA, audioA, withCSRF(csrfA), http.StatusUnauthorized)
	send(http.MethodPost, pathA+"web/api", progress(a.WorkspaceID, a.InstanceID), withCSRF(csrfA), http.StatusUnauthorized)
	managersA := webManagersArgs(a, "revoked", uiprotocol.ManagerViewBSP)
	send(http.MethodPost, pathA+"web/api", string(webManagersRequest(t, managersA)), func(r *http.Request) {
		withCSRF(csrfA)(r)
		r.AddCookie(cookieA)
	}, http.StatusUnauthorized)
}

func configureProjectVoiceFixture(t *testing.T) {
	t.Helper()
	model := t.TempDir()
	if err := os.Mkdir(filepath.Join(model, "Qwen3-0.6B"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.yaml", "model.pt", "multilingual.tiktoken", "Qwen3-0.6B/config.json", "Qwen3-0.6B/tokenizer_config.json", "Qwen3-0.6B/tokenizer.json"} {
		if err := os.WriteFile(filepath.Join(model, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	python := filepath.Join(t.TempDir(), "fixture-python")
	if err := os.WriteFile(python, []byte(`#!/usr/bin/python3
import sys, struct, json

def exact(size):
    data = bytearray()
    while len(data) < size:
        chunk = sys.stdin.buffer.read(size - len(data))
        if not chunk:
            sys.exit(0)
        data.extend(chunk)
    return data

while True:
    magic, sequence, size = struct.unpack(">4sQI", exact(16))
    assert magic == b"TV01" and size <= 960000
    pcm = exact(size)
    texts = {b"aa": "语音样本甲", b"bb": "语音样本乙"}
    if bytes(pcm) not in texts:
        sys.exit(1)
    payload = json.dumps(texts[bytes(pcm)], ensure_ascii=False).encode()
    sys.stdout.buffer.write(struct.pack(">4sQI", magic, sequence, len(payload)) + payload)
    sys.stdout.buffer.flush()
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEDA_FUNASR_MODEL_DIR", model)
	t.Setenv("TEDA_FUNASR_PYTHON", python)
}
