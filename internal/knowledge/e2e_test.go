package knowledge

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header = r.Header.Clone()
	c.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(c)
}

func newServer(t *testing.T, f *fixture) *httptest.Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, err := f.service.Routes(DefaultRoutesOptions(logger))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func httpCall(t *testing.T, url, funcName string, args any, token string) (int, []byte, http.Header) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"func_name": funcName, "func_args": json.RawMessage(raw), "func_auth": token})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, data, res.Header
}

func decodeProblem(t *testing.T, body []byte) Problem {
	t.Helper()
	var p Problem
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("响应不是 Problem：%s", body)
	}
	return p
}

func TestHTTPRejectsBadEnvelopeAndAuth(t *testing.T) {
	f := newFixture(t, nil)
	server := newServer(t, f)
	url := server.URL + "/api/func_routes"
	status, body, _ := httpCall(t, url, FuncSearch, stockSearch("库存"), "wrong-token-value")
	if status != http.StatusUnauthorized {
		t.Fatalf("凭据错误应返回 401，实际 %d %s", status, body)
	}
	if p := decodeProblem(t, body); p.Status != 401 {
		t.Fatalf("Problem 状态不一致：%#v", p)
	}
	raw := `{"func_name":"context.knowledge.search","func_args":{"api_version":"1","task_id":"task_stock_card","purpose":"coding","query":"库存"},"func_auth":"` + f.token + `","extra":1}`
	if code := rawPost(t, url, raw, "application/json"); code != http.StatusBadRequest {
		t.Fatalf("未知字段应返回 400，实际 %d", code)
	}
	if code := rawPost(t, url, raw+"{}", "application/json"); code != http.StatusBadRequest {
		t.Fatalf("尾部多余 JSON 应返回 400，实际 %d", code)
	}
	if code := rawPost(t, url, raw, "text/plain"); code != http.StatusBadRequest {
		t.Fatalf("错误 Content-Type 应返回 400，实际 %d", code)
	}
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed || res.Header.Get("Allow") != "POST" {
		t.Fatalf("GET 应返回 405，实际 %d", res.StatusCode)
	}
	status, body, _ = httpCall(t, url, "context.knowledge.unknown", stockSearch("库存"), f.token)
	if status != http.StatusBadRequest {
		t.Fatalf("未知 func_name 应返回 400，实际 %d %s", status, body)
	}
	over := map[string]any{"api_version": "1", "task_id": "task_stock_card", "purpose": "coding", "query": "库存", "actor_id": "forged"}
	status, body, _ = httpCall(t, url, FuncSearch, over, f.token)
	if status != http.StatusBadRequest {
		t.Fatalf("func_args 未知字段应返回 400，实际 %d %s", status, body)
	}
}

func rawPost(t *testing.T, url, body, contentType string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	_, _ = io.ReadAll(res.Body)
	return res.StatusCode
}

func TestCatalogInvalidFailsClosedOverHTTP(t *testing.T) {
	f := newFixture(t, nil)
	server := newServer(t, f)
	if err := writeRaw(f.path, `{"schema_version":"teda.catalog/1"}`); err != nil {
		t.Fatal(err)
	}
	status, body, _ := httpCall(t, server.URL+"/api/func_routes", FuncSearch, stockSearch("库存"), f.token)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("非法目录必须 fail closed，实际 %d %s", status, body)
	}
	if p := decodeProblem(t, body); p.Code != "DependencyUnavailable" {
		t.Fatalf("期望 DependencyUnavailable，实际 %#v", p)
	}
}
