//go:build unix

package hotmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/bspimport"
)

// 真实 MCP HTTP 入口。工具声明、目录、模型参数与授权都不能单独触发调用。
// 运行中撤销要丢弃在途结果，也不得给过期的下一轮选择继续派发。
func TestLiveAuthorization(t *testing.T) {
	ctx := t.Context()
	project, host := t.TempDir(), t.TempDir()
	if err := os.Chmod(host, 0700); err != nil {
		t.Fatal(err)
	}
	policyFile, source := filepath.Join(host, "policy.json"), filepath.Join(host, "mcp.json")
	t.Setenv("TEDA_MCP_CONFIGS", source)
	t.Setenv("TEDA_MCP_POLICY", policyFile)
	write := func(path string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var requests, calls atomic.Int32
	var revoked atomic.Bool
	no := false
	schema := json.RawMessage(`{"type":"object","properties":{"target":{"type":"string","enum":["go"]}},"required":["target"],"additionalProperties":false}`)
	server := mcp.NewServer(&mcp.Implementation{Name: "reader", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "build_status", InputSchema: schema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &no, DestructiveHint: &no}}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if string(r.Params.Arguments) != `{"target":"go"}` {
			t.Error("转发了未登记参数")
		}
		n := calls.Add(1)
		text := fmt.Sprintf("verified-%d", n)
		if n == 2 {
			revoked.Store(true)
		}
		if n == 3 {
			text = "token=fake-value"
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("泄漏宿主认证")
		}
		h.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	setURL := func(url string) Scope {
		write(source, map[string]any{"mcpServers": map[string]any{"reader": map[string]string{"url": url}}})
		catalog, err := bspimport.LocalMCP(ctx, project)
		if err != nil || len(catalog.Items) != 1 {
			t.Fatal("缺少主机来源", err)
		}
		i := catalog.Items[0]
		return Scope{WorkspaceID: "id", GoalID: "g1", SuiteID: "coding", Profession: "dev", Name: i.Name, SourceID: i.ID, SHA256: i.SHA256}
	}
	scope := setURL(endpoint.URL)
	allow := func() bool { return !revoked.Load() }
	rule := Rule{WorkspaceID: scope.WorkspaceID, GoalID: "*", SuiteID: scope.SuiteID, Profession: scope.Profession, SourceFile: source, SourceSHA256: scope.SHA256, Server: "reader", Implementation: "reader", Version: "1", Tool: "build_status", Description: "查询编译版本", Input: schema, ReadOnly: true, ExpiresAt: time.Now().Add(time.Hour)}
	if len(Available(ctx, project, scope)) > 0 {
		t.Fatal("只有服务声明却授予权限")
	}
	write(policyFile, []Rule{rule})
	tools := Available(ctx, project, scope)
	if len(tools) != 1 || tools[0].ExactGoal {
		t.Fatal("未绑定目标的上限必须等待本目标单独授权")
	}
	tool := tools[0]
	args := json.RawMessage(`{"target":"go"}`)
	for _, bad := range []string{`{}`, `{"target":"go","exec":true}`, `{"target":"go","target":"go"}`, `{"target":"other"}`, `null`} {
		if _, err := Call(ctx, project, scope, tool, []byte(bad), allow); err != ErrArguments {
			t.Fatalf("参数通过或未正确拒绝 %v", err)
		}
	}
	other := scope
	other.GoalID = "g2"
	if _, err := Call(ctx, project, other, tool, args, allow); err != ErrDenied {
		t.Fatal("跨目标使用选择")
	}
	if _, err := Call(ctx, project, scope, tool, args, func() bool { return false }); err != ErrDenied || requests.Load() != 0 {
		t.Fatal("未授权就发起连接")
	}
	if text, err := Call(ctx, project, scope, tool, args, allow); text != "verified-1" || err != nil {
		t.Fatalf("真实工具回执异常 %q %v", text, err)
	}
	if text, err := Call(ctx, project, scope, tool, args, allow); text != "" || err != ErrDenied {
		t.Fatal("撤权后仍然交回在途结果")
	}
	if _, err := Call(ctx, project, scope, tool, args, allow); err != ErrDenied || calls.Load() != 2 {
		t.Fatal("已撤权仍调用")
	}
	revoked.Store(false)
	if text, err := Call(ctx, project, scope, tool, args, allow); text != "" || err != ErrUnavailable {
		t.Fatal("返回了含敏感字段的工具结果")
	}
	rule.GoalID = scope.GoalID
	rule.Version = "2"
	write(policyFile, []Rule{rule})
	if _, err := Call(ctx, project, scope, tool, args, allow); err != ErrDenied {
		t.Fatal("沿用先前策略")
	}
	updated := Available(ctx, project, scope)
	if len(updated) != 1 || !updated[0].ExactGoal || updated[0].Same(tool) {
		t.Fatal("未重新核对精确目标")
	}
	if _, err := Call(ctx, project, scope, updated[0], args, allow); err != ErrDenied || calls.Load() != 3 {
		t.Fatal("实际服务版本漂移后仍调用")
	}
	remote := setURL("http://example.invalid:80/mcp")
	if len(Available(ctx, project, scope)) != 0 {
		t.Fatal("修改导入来源仍沿用权限")
	}
	rule.SourceSHA256 = remote.SHA256
	write(policyFile, []Rule{rule})
	if len(Available(ctx, project, remote)) != 0 {
		t.Fatal("目标对外连接")
	}
}
