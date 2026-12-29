package bspimport

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/conversation"
	"teda/internal/l3model"
)

const mcp = `{"mcpServers":{"catalog":{"url":"https://only.invalid/private-value","env":{"STORE_KEY":"private-value"},"headers":{"Authorization":"private-value"},"description":"推荐尺码"},"tests":{"command":"private-binary","args":["private-value"],"profession":"qa"},"unavailable":{"command":"private-binary","enabled":false}}}`

func TestRecommendationDoesNotExportSourceOrTrustUnknownJobs(t *testing.T) {
	files := []File{
		{"SKILL.md", "---\nname: 处理咨询\ndescription: 提供尺码参考\n---\nprivate-source"},
		{"a.json", mcp},
		{"b.toml", "[mcp_servers.tools]\ncommand='private-binary'\n"},
		{"c.yaml", "servers:\n  greeting:\n    command: private-binary\n    disabled: true"},
	}
	r, err := Scan(t.Context(), "", files, false)
	if err != nil || len(r.Items) != 6 || len(r.Warnings) != 0 {
		t.Fatalf("未能逐服务识别，%d 项", len(r.Items))
	}
	if r.Items[3].Status != "disabled" || r.Items[5].Status != "disabled" || len(r.Items[1].EnvKeys) != 1 || r.Items[1].EnvKeys[0] != "STORE_KEY" {
		t.Fatal("停用状态或依赖声明错误")
	}
	b, err := json.Marshal(r)
	if err != nil || strings.Contains(string(b), "private-") {
		t.Fatal("预览暴露原文")
	}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer test-only-local" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		posted, _ := io.ReadAll(req.Body)
		if strings.Contains(string(posted), "private-") || strings.Contains(string(posted), "STORE_KEY") {
			t.Error("向模型投递了配置或正文")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"local","choices":[{"message":{"content":"{\"e03\":\"unassigned\",\"e02\":\"unknown\",\"e01\":\"teda/customer-service:presales\"}"},"finish_reason":"stop"}]}`)
	}))
	defer service.Close()
	owner := conversation.NewOwner(t.Context())
	defer owner.Close()
	if err := owner.ConfigureL3(l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{BaseURL: service.URL, Model: "local", APIKey: "test-only-local"}}); err != nil {
		t.Fatal(err)
	}
	cfg := owner.L3Config().Model
	if cfg.APIKey != "" {
		t.Fatal("不应将认证口令传给归组器")
	}
	local := &LocalModel{BaseURL: cfg.BaseURL, Name: cfg.Model, CompletePinnedStructured: owner.CompletePinnedStructured}
	dest := []Destination{{"teda/customer-service", "客服", "presales", "售前接待"}, {"teda/coding", "编程", "qa", "软件测试"}}
	if warnings := Suggest(t.Context(), r.Items, dest, local); len(warnings) != 0 {
		t.Fatal(warnings)
	}
	for n, want := range []string{"presales", "", "qa", "", "", ""} {
		if r.Items[n].Profession != want {
			t.Errorf("第 %d 项错误归属：%q", n, r.Items[n].Profession)
		}
	}
	if len(Suggest(t.Context(), r.Items, dest, &LocalModel{BaseURL: "https://remote.invalid", Name: "remote", CompletePinnedStructured: owner.CompletePinnedStructured})) == 0 || r.Items[0].Profession != "" || r.Items[2].Profession != "qa" {
		t.Fatal("外部服务不得参与推荐或覆盖标签")
	}
}

func TestConfirmSourceAndResolveConflicts(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, ".mcp.json")
	if err := os.WriteFile(base, []byte(mcp), 0600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(base)
	if err != nil {
		t.Fatal(err)
	}
	if !singleLink(fi) {
		t.Skip("本平台不提供主机扫描")
	}
	t.Setenv("TEDA_SKILL_ROOTS", dir)
	t.Setenv("TEDA_MCP_CONFIGS", base)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "SKILL.md"), []byte("# 挂载外的技能"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	files := []File{{"mcp.json", mcp}, {"SKILL.md", "# 名称冲突\n版本一"}, {"SKILL.md", "# 名称冲突\n版本二"}}
	r, err := Scan(t.Context(), dir, files, true)
	if err != nil || len(r.Items) != 8 {
		t.Fatalf("未按来源隔离，%d 项", len(r.Items))
	}
	if !r.Items[0].Local || r.Items[3].Status != "duplicate" || r.Items[6].ID == r.Items[7].ID || r.Items[6].Status != "conflict" || r.Items[7].Status != "conflict" {
		t.Fatal("同名冲突或重复未正确分项")
	}
	if err := os.WriteFile(base, []byte(strings.Replace(mcp, "only.invalid", "new.invalid", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	live, err := LocalMCP(t.Context(), dir)
	if err != nil || len(live.Items) != 3 || live.Items[0].ID != r.Items[0].ID || live.Items[0].SHA256 == r.Items[0].SHA256 || live.Items[1].SHA256 != r.Items[1].SHA256 {
		t.Fatal("变更只应使对应来源的引用失效")
	}
	if _, err := Scan(t.Context(), dir, []File{{"../SKILL.md", "content"}}, false); err == nil {
		t.Fatal("不接受客户端路径")
	}
}
