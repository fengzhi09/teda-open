package knowledge

import (
	"net/http"
	"strings"
	"testing"
)

// TestOutputBudgetStatusMapping 固定输出预算与输入体积的状态码分工：输出预算不足为 422，请求体过大为 413。
func TestOutputBudgetStatusMapping(t *testing.T) {
	if got := NewOutputBudgetProblem("输出预算不足").Status; got != http.StatusUnprocessableEntity {
		t.Errorf("输出预算不足应为 422，实际 %d", got)
	}
	if got := NewProblem("BudgetExceeded", "请求体超出输入上限。").Status; got != http.StatusRequestEntityTooLarge {
		t.Errorf("请求体过大应为 413，实际 %d", got)
	}
}

// TestHTTPInputTooLargeKeeps413 固定请求体超出输入上限仍为 413。
func TestHTTPInputTooLargeKeeps413(t *testing.T) {
	f := newFixture(t, nil)
	server := newServer(t, f)
	raw := `{"func_name":"context.knowledge.search","func_auth":"` + f.token + `","func_args":{"api_version":"1","task_id":"task_stock_card","purpose":"coding","query":"` + strings.Repeat("x", 70000) + `"}}`
	if code := rawPost(t, server.URL+"/api/func_routes", raw, "application/json"); code != http.StatusRequestEntityTooLarge {
		t.Errorf("超大请求体应为 413，实际 %d", code)
	}
}
