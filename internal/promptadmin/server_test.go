package promptadmin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"teda/internal/roleprompt"
)

const (
	sameOrigin = "http://127.0.0.1:8080"
	validText  = "# 角色\n\n## 优化方向\n\n先定位根因。\n\n## 检测重点\n\n核对边界条件。\n"
	otherText  = "# 角色\n\n## 优化方向\n\n再补充证据。\n\n## 检测重点\n\n复核历史版本。\n"
	thirdText  = "# 角色\n\n## 优化方向\n\n给出最小改动。\n\n## 检测重点\n\n回归既有行为。\n"
)

var webDist = fstest.MapFS{
	"admin.html":           &fstest.MapFile{Data: []byte("<!doctype html><title>admin</title>")},
	"assets/app.js":        &fstest.MapFile{Data: []byte("console.log('app')")},
	"assets/sub/style.css": &fstest.MapFile{Data: []byte("body{display:none}")},
}

func firstRole(t *testing.T) string {
	t.Helper()
	if len(roleprompt.Catalog) == 0 {
		t.Fatal("roleprompt.Catalog 为空")
	}
	return roleprompt.Catalog[0].Role
}

// newServer 以空目录创建服务，并直接写入首个角色作为基线。
func newServer(t *testing.T) (*Server, roleprompt.Snapshot) {
	t.Helper()
	return newServerForRole(t, firstRole(t))
}

func newServerForRole(t *testing.T, role string) (*Server, roleprompt.Snapshot) {
	t.Helper()
	s := New(t.TempDir(), webDist)
	s.host = "127.0.0.1:8080"
	if err := os.WriteFile(filepath.Join(s.dir, role+".md"), []byte(validText), 0600); err != nil {
		t.Fatalf("写入基线提示词失败： %v", err)
	}
	snap, err := roleprompt.Load(s.dir, role)
	if err != nil {
		t.Fatalf("加载基线提示词失败： %v", err)
	}
	return s, snap
}

// call 描述一次请求；host、origin、auth、ctype 为空表示不发送对应请求头。
type call struct {
	method, path, body        string
	host, origin, auth, ctype string
}

func (s *Server) do(t *testing.T, c call) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
	req.Host = s.host
	if c.host != "" {
		req.Host = c.host
	}
	for k, v := range map[string]string{"Origin": c.origin, "Authorization": c.auth, "Content-Type": c.ctype} {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// wantError 断言得到指定状态码的中文 JSON 错误，且不含令牌、目录与正文。
func wantError(t *testing.T, s *Server, rec *httptest.ResponseRecorder, code int) string {
	t.Helper()
	if rec.Code != code {
		t.Fatalf("状态码 = %d，want %d；响应 %s", rec.Code, code, rec.Body)
	}
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Error == "" {
		t.Fatalf("错误响应应为 {\"error\":\"...\"}，实际 %q", rec.Body.String())
	}
	for _, secret := range []string{s.token, s.dir, validText} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("错误响应泄漏了 %q", secret)
		}
	}
	return got.Error
}

func saveBody(expected, text string) string {
	b, err := json.Marshal(map[string]string{"expected": expected, "text": text})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestSaveAndHistory(t *testing.T) {
	for _, role := range []string{firstRole(t), roleprompt.PresalesLanguage, roleprompt.DataDisplay} {
		t.Run(role, func(t *testing.T) {
			testSaveAndHistory(t, role)
		})
	}
}

func testSaveAndHistory(t *testing.T, r string) {
	t.Helper()
	s, snap := newServerForRole(t, r)
	put := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		return s.do(t, call{
			method: http.MethodPut, path: "/api/prompts/" + r, auth: "Bearer " + s.token,
			origin: sameOrigin, ctype: "application/json; charset=utf-8", body: body,
		})
	}

	rec := put(saveBody(snap.SHA256, otherText))
	var saved roleprompt.Snapshot
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &saved) != nil {
		t.Fatalf("保存失败： %d %s", rec.Code, rec.Body)
	}
	if saved.Role != r || saved.Text != otherText || saved.SHA256 == "" || saved.SHA256 == snap.SHA256 {
		t.Errorf("保存返回了意外的快照： %+v", saved)
	}
	if cur, err := roleprompt.Load(s.dir, r); err != nil || cur != saved {
		t.Errorf("磁盘内容与返回不一致： %+v, %v", cur, err)
	}

	// 过期的 expected 不得覆盖已有的修改。
	wantError(t, s, put(saveBody(snap.SHA256, thirdText)), http.StatusConflict)
	if cur, _ := roleprompt.Load(s.dir, r); cur != saved {
		t.Errorf("冲突时磁盘内容被改写： %+v", cur)
	}

	rec = put(saveBody(saved.SHA256, thirdText))
	var latest roleprompt.Snapshot
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &latest) != nil {
		t.Fatalf("再次保存失败： %d %s", rec.Code, rec.Body)
	}

	rec = s.do(t, call{method: http.MethodGet, path: "/api/prompts/" + r + "/history", auth: "Bearer " + s.token})
	var hist []roleprompt.Snapshot
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &hist) != nil {
		t.Fatalf("读取历史失败： %d %s", rec.Code, rec.Body)
	}
	// 历史从新到旧：较新的旧版本必须排在更旧的版本之前。
	i, j := -1, -1
	for k, h := range hist {
		switch h.SHA256 {
		case saved.SHA256:
			i = k
		case snap.SHA256:
			j = k
		}
		if h.Role != r || h.Text == "" {
			t.Errorf("历史条目不完整： %+v", h)
		}
	}
	if i < 0 || j < 0 || i > j {
		t.Errorf("历史未按从新到旧包含旧版本： %+v", hist)
	}
}

func TestSaveRejectsBadRequests(t *testing.T) {
	s, snap := newServer(t)
	r := firstRole(t)
	base := call{
		method: http.MethodPut, path: "/api/prompts/" + r, auth: "Bearer " + s.token,
		origin: sameOrigin, ctype: "application/json", body: saveBody(snap.SHA256, otherText),
	}

	// 缺少或跨源的 Origin 在读取正文前即被拒绝。
	for _, origin := range []string{"", "https://127.0.0.1:8080", "http://evil.example"} {
		c := base
		c.origin = origin
		wantError(t, s, s.do(t, c), http.StatusForbidden)
	}
	for _, ctype := range []string{"", "text/plain", "text/json", "application/json-patch+json"} {
		c := base
		c.ctype = ctype
		wantError(t, s, s.do(t, c), http.StatusUnsupportedMediaType)
	}
	for _, body := range []string{
		"", "not json", "null", "[]", `"str"`, "123",
		`{}`, `{"expected":"x"}`, `{"text":"y"}`,
		`{"expected":null,"text":"y"}`, `{"expected":"x","text":null}`,
		`{"expected":"x","text":1}`, `{"expected":1,"text":"y"}`,
		`{"expected":"x","text":"y","extra":1}`,
		`{"expected":"x","text":"y"}{}`, `{"expected":"x","text":"y"} 1`, `{"expected":"x","text":"y"}x`,
	} {
		c := base
		c.body = body
		wantError(t, s, s.do(t, c), http.StatusBadRequest)
	}
	c := base
	c.body = saveBody(snap.SHA256, strings.Repeat("a", maxBody))
	wantError(t, s, s.do(t, c), http.StatusRequestEntityTooLarge)

	if cur, _ := roleprompt.Load(s.dir, r); cur != snap {
		t.Errorf("被拒绝的请求改写了磁盘内容： %+v", cur)
	}
}

func TestRejectsForeignHostAndOrigin(t *testing.T) {
	s, _ := newServer(t)
	auth := "Bearer " + s.token
	for _, path := range []string{"/api/prompts", "/web/admin.html", "/web/assets/app.js"} {
		for _, host := range []string{"localhost:8080", "127.0.0.1", "127.0.0.1:8080.", "127.0.0.1:80800", "evil.example"} {
			wantError(t, s, s.do(t, call{method: http.MethodGet, path: path, host: host, auth: auth, origin: sameOrigin}), http.StatusForbidden)
		}
		for _, origin := range []string{"https://127.0.0.1:8080", "http://127.0.0.1:8080/", "http://localhost:8080", "http://127.0.0.1:8080.evil.example", "null"} {
			wantError(t, s, s.do(t, call{method: http.MethodGet, path: path, auth: auth, origin: origin}), http.StatusForbidden)
		}
	}
	// 同源或省略 Origin 的 GET 正常。
	for _, origin := range []string{"", sameOrigin} {
		if rec := s.do(t, call{method: http.MethodGet, path: "/api/prompts", auth: auth, origin: origin}); rec.Code != http.StatusOK {
			t.Errorf("Origin %q 被误拒： %d %s", origin, rec.Code, rec.Body)
		}
	}
	// 尚未监听、Host 未确定时拒绝一切请求。
	fresh := New(t.TempDir(), webDist)
	wantError(t, fresh, fresh.do(t, call{method: http.MethodGet, path: "/web/admin.html"}), http.StatusForbidden)
}

func TestErrorsHideDetails(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "missing"), webDist)
	s.host = "127.0.0.1:8080"
	r := firstRole(t)
	for _, path := range []string{"/api/prompts/" + r, "/api/prompts/" + r + "/history", "/api/prompts/" + roleprompt.DataDisplay} {
		rec := s.do(t, call{method: http.MethodGet, path: path, auth: "Bearer " + s.token})
		if msg := wantError(t, s, rec, http.StatusInternalServerError); msg != "读取失败" {
			t.Errorf("错误文案 = %q", msg)
		}
	}
}
