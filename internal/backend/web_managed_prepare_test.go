package backend

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

type timedWebManagedPreflight struct {
	fakeManagedHandoff
	started chan time.Duration
	done    chan error
}

func (h *timedWebManagedPreflight) Preflight(ctx context.Context, _ string, _ WebManagedPreflightRequest) WebManagedPreflightOut {
	deadline, _ := ctx.Deadline()
	h.started <- time.Until(deadline)
	<-ctx.Done()
	h.done <- ctx.Err()
	return WebManagedPreflightOut{}
}

func (s *webTestServer) webManagedRequest(cookie *http.Cookie, csrf, path, body string, origin string) (*http.Response, []byte) {
	s.t.Helper()
	h := http.Header{
		"Content-Type":   {"application/json"},
		"Origin":         {origin},
		"Sec-Fetch-Site": {"same-origin"},
	}
	if cookie != nil {
		h.Set("Cookie", cookie.Name+"="+cookie.Value)
	}
	if csrf != "" {
		h.Set(WebCSRFHeader, csrf)
	}
	return s.do(http.MethodPost, path, body, h, "")
}

func TestWebManagedPreflightRejectsWrongOriginCSRFAndUnknownFields(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff)
	s.open()
	cookie, paired, _, _ := s.session(nil)

	if resp, raw := s.webManagedRequest(cookie, paired.CSRF, "/web/managed/preflight", "{}", "http://evil.invalid"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("错来源预检应 403，实际 %d body=%s", resp.StatusCode, raw)
	}
	if resp, raw := s.webManagedRequest(cookie, "", "/web/managed/preflight", "{}", s.origin); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("缺 CSRF 预检应 403，实际 %d body=%s", resp.StatusCode, raw)
	}
	if resp, raw := s.webManagedRequest(cookie, paired.CSRF, "/web/managed/preflight", `{"path":"/etc"}`, s.origin); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("未知字段应 400，实际 %d body=%s", resp.StatusCode, raw)
	}
	if resp, raw := s.webManagedRequest(nil, paired.CSRF, "/web/managed/preflight", "{}", s.origin); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未配对预检应 401，实际 %d body=%s", resp.StatusCode, raw)
	}
}

func TestWebManagedPrepareRejectsAssertionPathEscape(t *testing.T) {
	handoff := &fakeManagedHandoff{
		prepareErr: &WebManagedPrepareError{
			Kind:        "invalid_assertions",
			Reason:      "验收断言路径不合法。",
			Remediation: "请只使用工程内相对路径。",
		},
	}
	s := newWebHandoffTestServer(t, handoff)
	s.open()
	cookie, paired, _, _ := s.session(nil)

	payload := `{"profile":"mcode","workspace_id":"ws-prepare","plan_digest":"d","assertions":[{"kind":"file_contains","path":"../outside.js","text":"x"}]}`
	resp, raw := s.webManagedRequest(cookie, paired.CSRF, "/web/managed/prepare", payload, s.origin)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("越界断言应 400，实际 %d body=%s", resp.StatusCode, raw)
	}
	prob := decodeProblemCode(t, raw)
	if prob.Error.Code != uiprotocol.CodeInvalidArgument || !strings.Contains(prob.Error.Message, "路径不合法") {
		t.Fatalf("越界断言错误映射异常：%+v", prob.Error)
	}
}
