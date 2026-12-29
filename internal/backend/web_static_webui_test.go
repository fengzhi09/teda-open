//go:build webui

package backend

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestWebStaticEmbeddedRealDistEndToEnd(t *testing.T) {
	// 不传 WebStaticFS，验证默认自动使用 -tags webui 编译期嵌入的真实 web/dist 产物。
	_, handler, addr := newStaticTestService(t, HandlerOptions{
		Address: "127.0.0.1:18790",
	})

	req := httptest.NewRequest(http.MethodGet, "http://"+addr+"/web/", nil)
	req.Header.Set("Sec-Fetch-Site", "none")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /web/ (real embedded dist): status=%d body=%s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	if !strings.Contains(html, "TEDA 工作台") {
		t.Fatalf("真实构建 HTML 缺少标题：%s", html)
	}

	re := regexp.MustCompile(`/web/assets/[A-Za-z0-9._-]+\.(?:js|css)`)
	assets := re.FindAllString(html, -1)
	if len(assets) < 2 {
		t.Fatalf("真实构建 HTML 应至少引用 JS 与 CSS 资源，实际=%v", assets)
	}
	for _, assetPath := range assets {
		aReq := httptest.NewRequest(http.MethodGet, "http://"+addr+assetPath, nil)
		aReq.Header.Set("Origin", "http://"+addr)
		aReq.Header.Set("Sec-Fetch-Site", "same-origin")
		aReq.Header.Set("Referer", "http://"+addr+"/web/")
		aRec := httptest.NewRecorder()
		handler.ServeHTTP(aRec, aReq)
		if aRec.Code != http.StatusOK || aRec.Body.Len() == 0 {
			t.Fatalf("GET %s 失败：status=%d len=%d", assetPath, aRec.Code, aRec.Body.Len())
		}
		if aRec.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
			t.Errorf("GET %s 应返回 immutable 缓存策略，got %q", assetPath, aRec.Header().Get("Cache-Control"))
		}
	}
}
