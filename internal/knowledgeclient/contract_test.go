package knowledgeclient_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"teda/internal/knowledgeclient"
)

// mutate 把夹具序列化成 JSON 后按路径改写，返回改写后的原始 body。
func mutate(t *testing.T, payload any, edit func(map[string]any)) []byte {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	edit(doc)
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func firstItem(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	items, ok := doc["items"].([]any)
	if !ok || len(items) == 0 {
		t.Fatal("夹具没有命中项")
	}
	item, ok := items[0].(map[string]any)
	if !ok {
		t.Fatal("夹具命中项不是对象")
	}
	return item
}

// TestSearchRejectsContractViolations 固定"成功响应必须整体满足输出合同"：
// 缺必填字段、null 修订号等 Go 解码不会报错的坏响应，一律是协议错误。
func TestSearchRejectsContractViolations(t *testing.T) {
	out, _ := fixture()
	cases := []struct {
		name string
		edit func(map[string]any)
	}{
		{"缺少 context_item_id", func(doc map[string]any) { delete(firstItem(t, doc), "context_item_id") }},
		{"缺少 title", func(doc map[string]any) { delete(firstItem(t, doc), "title") }},
		{"view 修订号为 null", func(doc map[string]any) {
			view, ok := doc["view"].(map[string]any)
			if !ok {
				t.Fatal("夹具没有 view")
			}
			for key := range view {
				if strings.Contains(key, "revision") {
					view[key] = nil
				}
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := mutate(t, out, tc.edit)
			server, _ := start(t, func(*http.Request, envelope) reply {
				return reply{status: http.StatusOK, ctype: "application/json", body: body}
			})
			_, err := localClient(t, server.URL).Search(context.Background(), "库存")
			if code := errorCode(t, err); code != knowledgeclient.CodeProtocol {
				t.Fatalf("应按输出合同判为协议错误，实际 %s：%v", code, err)
			}
		})
	}
}

// TestSearchAcceptsContractCompliantBody 是正控：未改写的夹具必须仍被接受。
func TestSearchAcceptsContractCompliantBody(t *testing.T) {
	out, _ := fixture()
	body := mutate(t, out, func(map[string]any) {})
	server, _ := start(t, func(*http.Request, envelope) reply {
		return reply{status: http.StatusOK, ctype: "application/json", body: body}
	})
	got, err := localClient(t, server.URL).Search(context.Background(), "库存")
	if err != nil || len(got.Items) != 1 {
		t.Fatalf("符合合同的响应应被接受：%v %+v", err, got)
	}
}
