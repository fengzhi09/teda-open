package knowledge

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type reviewSwapReader struct {
	r    io.Reader
	swap func()
	once bool
}

func (r *reviewSwapReader) Read(p []byte) (int, error) {
	if !r.once {
		r.once = true
		r.swap()
	}
	return r.r.Read(p)
}

func TestReviewMCPRevokedCredentialBetweenAuthenticationAndRead(t *testing.T) {
	f := newFixture(t, nil)
	c := SyntheticCatalog()
	c.Authorizations[0].TokenEnv = "TEDA_RETRIEVAL_TOKEN_REPLACEMENT"
	c.AuthorizationRevision++
	t.Setenv("TEDA_RETRIEVAL_TOKEN_REPLACEMENT", randomToken(t))
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"teda_knowledge_search","arguments":{"api_version":"1","task_id":"task_stock_card","purpose":"coding","query":"库存"}}}`
	h, err := f.service.Routes(DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	reader := &reviewSwapReader{r: strings.NewReader(body), swap: func() { writeCatalogFile(t, f.path, c) }}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", reader)
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	req.Header.Set("MCP-Client-Capabilities", "{}")
	req.Header.Set("MCP-Method", "tools/call")
	req.Header.Set("MCP-Name", "teda_knowledge_search")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	t.Logf("首个请求状态 %d，包含命中 %v", rec.Code, strings.Contains(rec.Body.String(), `"evidence_ref"`))
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader(body))
	req2.Header = req.Header.Clone()
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	t.Logf("同旧token随后请求状态 %d", rec2.Code)
	if rec.Code == 200 && strings.Contains(rec.Body.String(), `"evidence_ref"`) {
		t.Error("认证快照A中的已撤回凭据被用于快照B授权，返回了证据")
	}
}

func TestReviewHTTPMustRejectNullLimitAndEmptyExclude(t *testing.T) {
	f := newFixture(t, nil)
	server := newServer(t, f)
	for _, extra := range []string{`"limit":null`, `"exclude_ids":[""]`, `"required_dimensions":{"what":null}`} {
		raw := `{"func_name":"context.knowledge.search","func_auth":"` + f.token + `","func_args":{"api_version":"1","task_id":"task_stock_card","purpose":"coding","query":"库存",` + extra + `}}`
		code := rawPost(t, server.URL+"/api/func_routes", raw, "application/json")
		if code == 200 {
			t.Errorf("合同无效参数被接受：%s", extra)
		}
	}
}

func TestReviewHTTPOutputMustStayInsideSchema(t *testing.T) {
	f := newFixture(t, func(c *Catalog) { c.Entries[0].Title = strings.Repeat("x", 257) })
	server := newServer(t, f)
	code, body, _ := httpCall(t, server.URL+"/api/func_routes", FuncSearch, stockSearch("库存"), f.token)
	if code == 200 && strings.Contains(string(body), strings.Repeat("x", 257)) {
		t.Error("HTTP200返回title257字符，违反Hit.title maxLength256")
	}
}

func TestReviewLegalLongQueryMustNotExceedViewSchema(t *testing.T) {
	f := newFixture(t, nil)
	out, err := f.service.Search(context.Background(), f.state, f.identity, stockSearch(strings.Repeat("x", 4096)))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.View.QueryView) > 4096 {
		t.Errorf("合法query4096字符导致query_view=%d字符，超出View.query_view4096上限", len(out.View.QueryView))
	}
}
