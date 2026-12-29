package resourceapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/resource"
	"teda/internal/suitebilling"
)

type bearerRT struct{ token string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header = r.Header.Clone()
	c.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(c)
}

func genToken(t *testing.T) string {
	t.Helper()
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	return "tok-" + hex.EncodeToString(buf[:])
}

func writeSyntheticFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func createSyntheticDressPackage(t *testing.T, dir string, rev int, marker string) {
	t.Helper()
	writeSyntheticFile(t, dir, "resource.yaml", []byte(fmt.Sprintf(`id: apparel.dress.recommend
revision: %d
title: 女装售前推荐手册
summary: 通勤连衣裙筛选与回复规范（修订 %d）
industries: [apparel]
professions: [customer_service]
tags: [womenswear, dress, presales]
document: index.md
page: page.html
assets:
  - path: assets/size-chart.txt
    type: text/plain
  - path: assets/badge.bin
    type: application/octet-stream
requires: [store.catalog, store.inventory]
`, rev, rev)))

	writeSyntheticFile(t, dir, "index.md", []byte(fmt.Sprintf(`# 女装售前推荐总纲

%s

## 需求澄清

顾客未提供预算时，先询问预算与穿着场合，不直接查商品。

## 选款规则

仅推荐当前店铺有货且不超预算的通勤裙，最多两款。
`, marker)))

	writeSyntheticFile(t, dir, "page.html", []byte(fmt.Sprintf(`<!doctype html>
<html>
<head><title>静态页</title><script>alert("xss-should-strip");</script></head>
<body>
<h1>女装静态页</h1>
<p>静态说明 %s</p>
<script>fetch("https://evil.invalid")</script>
</body>
</html>
`, marker)))

	writeSyntheticFile(t, dir, "assets/size-chart.txt", []byte("S:155-162\nM:163-168\n"+marker+"\n"))
	writeSyntheticFile(t, dir, "assets/badge.bin", []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, byte(rev), 0x7f})
}

func createSyntheticCodingPackage(t *testing.T, dir string, rev int, marker string) {
	t.Helper()
	writeSyntheticFile(t, dir, "resource.yaml", []byte(fmt.Sprintf(`id: coding.patch.guide
revision: %d
title: 编码改动与验收指南
summary: 补丁边界与回放验收（修订 %d）
industries: [software]
professions: [engineer]
tags: [coding, patch]
document: index.md
requires: [repo.readonly]
`, rev, rev)))

	writeSyntheticFile(t, dir, "index.md", []byte(fmt.Sprintf(`# 编码改动总纲

%s

## 变更范围

只修改目标文件，保持测试通过。
`, marker)))
}

func buildMCPBinary(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "teda-mcp")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, goBin, "build", "-o", bin, "../../cmd/teda-mcp").CombinedOutput()
	if err != nil {
		t.Fatalf("构建 cmd/teda-mcp 失败: %v\n%s", err, out)
	}
	return bin
}

func httpFuncRoute(t *testing.T, url, funcName string, args any, token string) (int, []byte, http.Header) {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"func_name": funcName,
		"func_args": json.RawMessage(rawArgs),
		"func_auth": token,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data, resp.Header
}

func decodeProblemJSON(t *testing.T, data []byte) Problem {
	t.Helper()
	var p Problem
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatalf("非预期 Problem JSON: %s", data)
	}
	return p
}

func connectStreamableClient(t *testing.T, ctx context.Context, mcpURL, token string, registerSkills bool) *mcp.ClientSession {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	caps := &mcp.ClientCapabilities{}
	if registerSkills {
		caps.AddExtension(SkillsExtensionID, map[string]any{})
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-streamable-client", Version: "0.1.0"}, &mcp.ClientOptions{
		Logger:       logger,
		Capabilities: caps,
	})
	if registerSkills {
		if err := mcp.AddSendingCustomMethod[*SkillsListParams, *SkillsListResult](client, "skills/list"); err != nil {
			t.Fatal(err)
		}
		if err := mcp.AddSendingCustomMethod[*SkillsGetParams, *SkillsGetResult](client, "skills/get"); err != nil {
			t.Fatal(err)
		}
	}
	tr := &mcp.StreamableClientTransport{
		Endpoint:   mcpURL,
		HTTPClient: &http.Client{Transport: bearerRT{token: token}},
	}
	sess, err := client.Connect(ctx, tr, &mcp.ClientSessionOptions{ProtocolVersion: ProtocolVersion})
	if err != nil {
		t.Fatalf("Streamable HTTP 连接失败: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func extractToolProblem(t *testing.T, res *mcp.CallToolResult) Problem {
	t.Helper()
	if res == nil || !res.IsError || len(res.Content) == 0 {
		t.Fatalf("期望工具返回 isError Problem，实际: %#v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("期望 TextContent，实际: %T", res.Content[0])
	}
	return decodeProblemJSON(t, []byte(tc.Text))
}

func decodeToolText[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res == nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("工具调用失败: %#v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("期望首条内容为 TextContent，实际: %T", res.Content[0])
	}
	var out T
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("解析工具文本 JSON 失败: %v\n原文: %s", err, tc.Text)
	}
	return out
}

func TestT24_AdminLifecycleAndBoundaries(t *testing.T) {
	rootDir := t.TempDir()
	trustedDir := t.TempDir()
	pkgV1 := filepath.Join(trustedDir, "dress-v1")
	pkgV2 := filepath.Join(trustedDir, "dress-v2")
	createSyntheticDressPackage(t, pkgV1, 1, "BODY-REV-1")
	createSyntheticDressPackage(t, pkgV2, 2, "BODY-REV-2")

	resSvc, err := resource.Open(resource.Config{
		RootDir:            rootDir,
		TrustedImportRoots: []string{trustedDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resSvc.Close()

	adminToken := genToken(t)
	readerToken := genToken(t)
	authz := NewStaticAuthorizer()
	_ = authz.RegisterToken(adminToken, Binding{
		SubjectID:  "admin-1",
		Caller:     resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws-main", StoreID: "store-a"},
		AllowAdmin: true,
	})
	_ = authz.RegisterToken(readerToken, Binding{
		SubjectID: "reader-a",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-main", StoreID: "store-a"},
	})

	dispatcher, err := NewDispatcher(Config{
		Resources:  resSvc,
		Authorizer: authz,
		ImportAliases: map[string]ImportSource{
			"dress_v1": {Source: "apparel", Dir: pkgV1},
			"dress_v2": {Source: "apparel", Dir: pkgV2},
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := dispatcher.Routes(DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	apiURL := ts.URL + "/api/func_routes"

	// 1. 普通 reader 无法调用管理接口，且在 MCP tools/list 中看不到任何管理工具。
	status, body, _ := httpFuncRoute(t, apiURL, FuncAdminPreflight, AdminPreflightInput{Alias: "dress_v1"}, readerToken)
	if status != http.StatusForbidden || decodeProblemJSON(t, body).Code != "AccessDenied" {
		t.Fatalf("普通身份预检应被拒: %d %s", status, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	readerSess := connectStreamableClient(t, ctx, ts.URL+"/mcp", readerToken, true)
	readerTools, err := readerSess.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range readerTools.Tools {
		if strings.HasPrefix(tool.Name, "teda_admin_") {
			t.Fatalf("普通身份 tools/list 泄露了管理工具: %s", tool.Name)
		}
	}
	// 即使普通身份强行 tools/call 管理工具也必须拒绝。
	deniedCall, err := readerSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolAdminPreflight,
		Arguments: map[string]any{"alias": "dress_v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p := extractToolProblem(t, deniedCall); p.Code != "AccessDenied" {
		t.Fatalf("普通身份强调管理工具应返回 AccessDenied，实际: %+v", p)
	}

	// 2. 管理员传入任意宿主路径或未登记别名，必须被拒。
	for _, badAlias := range []string{pkgV1, "../dress-v1", "unregistered_alias"} {
		st, b, _ := httpFuncRoute(t, apiURL, FuncAdminPreflight, AdminPreflightInput{Alias: badAlias}, adminToken)
		if st != http.StatusForbidden || decodeProblemJSON(t, b).Code != "AccessDenied" {
			t.Fatalf("非法导入别名 %q 应被拒绝，实际: %d %s", badAlias, st, b)
		}
	}

	// 3. 管理员预检、幂等登记、查回执。
	st, b, _ := httpFuncRoute(t, apiURL, FuncAdminPreflight, AdminPreflightInput{Alias: "dress_v1"}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("预检失败: %d %s", st, b)
	}
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminImport, AdminImportInput{
		Alias: "dress_v1", IdempotencyKey: "idem-v1", Activate: true,
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("导入 v1 失败: %d %s", st, b)
	}
	var rcpt1 resource.Receipt
	_ = json.Unmarshal(b, &rcpt1)
	if rcpt1.Revision != 1 || rcpt1.Reused {
		t.Fatalf("首次导入回执异常: %+v", rcpt1)
	}
	// 重复提交同一幂等键，返回原回执且不重复新建修订。
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminImport, AdminImportInput{
		Alias: "dress_v1", IdempotencyKey: "idem-v1", Activate: true,
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("幂等重复导入失败: %d %s", st, b)
	}
	var rcpt1Dup resource.Receipt
	_ = json.Unmarshal(b, &rcpt1Dup)
	if !rcpt1Dup.Reused || rcpt1Dup.ReceiptID != rcpt1.ReceiptID {
		t.Fatalf("重复提交未复用原回执: %+v vs %+v", rcpt1Dup, rcpt1)
	}

	// 查询回执。
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminGetReceipt, AdminReceiptInput{IDOrKey: "idem-v1"}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("查询回执失败: %d %s", st, b)
	}

	// 授权 store-a。
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminGrant, AdminGrantInput{
		WorkspaceID: "ws-main", Source: "apparel", PackageID: "apparel.dress.recommend", StoreID: "store-a",
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("授权失败: %d %s", st, b)
	}

	// 4. 导入 v2 激活，然后用过期 expected_revision=1 尝试改标签或回退 -> 必须 RevisionConflict。
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminImport, AdminImportInput{
		Alias: "dress_v2", IdempotencyKey: "idem-v2", Activate: true, ExpectedRevision: 1,
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("导入激活 v2 失败: %d %s", st, b)
	}
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminUpdateTags, AdminUpdateTagsInput{
		Source: "apparel", PackageID: "apparel.dress.recommend", ExpectedRevision: 1, AddTags: []string{"stale"},
	}, adminToken)
	if st != http.StatusConflict || decodeProblemJSON(t, b).Code != "RevisionConflict" {
		t.Fatalf("旧预期修订改标签应冲突，实际: %d %s", st, b)
	}
	// 用正确 expected_revision=2 改标签成功。
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminUpdateTags, AdminUpdateTagsInput{
		Source: "apparel", PackageID: "apparel.dress.recommend", ExpectedRevision: 2, AddTags: []string{"commute"},
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("正确预期修订改标签失败: %d %s", st, b)
	}

	// 5. 停用后 reader 立即拒绝，重新启用恢复。
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminSetEnabled, AdminSetEnabledInput{
		Source: "apparel", PackageID: "apparel.dress.recommend", Enabled: false, ExpectedRevision: 2,
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("停用失败: %d %s", st, b)
	}
	st, b, _ = httpFuncRoute(t, apiURL, FuncFetch, FetchInput{
		Source: "apparel", PackageID: "apparel.dress.recommend", Revision: 2,
	}, readerToken)
	if st != http.StatusForbidden || decodeProblemJSON(t, b).Code != "AccessDenied" {
		t.Fatalf("停用后应拒绝读取，实际: %d %s", st, b)
	}
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminSetEnabled, AdminSetEnabledInput{
		Source: "apparel", PackageID: "apparel.dress.recommend", Enabled: true, ExpectedRevision: 2,
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("重新启用失败: %d %s", st, b)
	}

	// 6. 撤权后回退到 v1，绝不能恢复已撤销权限。
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminRevoke, AdminGrantInput{
		WorkspaceID: "ws-main", Source: "apparel", PackageID: "apparel.dress.recommend", StoreID: "store-a",
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("撤权失败: %d %s", st, b)
	}
	st, b, _ = httpFuncRoute(t, apiURL, FuncAdminRollback, AdminRollbackInput{
		Source: "apparel", PackageID: "apparel.dress.recommend", TargetRevision: 1, ExpectedRevision: 2,
	}, adminToken)
	if st != http.StatusOK {
		t.Fatalf("回退失败: %d %s", st, b)
	}
	st, b, _ = httpFuncRoute(t, apiURL, FuncFetch, FetchInput{
		Source: "apparel", PackageID: "apparel.dress.recommend", Revision: 1,
	}, readerToken)
	if st != http.StatusForbidden || decodeProblemJSON(t, b).Code != "AccessDenied" {
		t.Fatalf("回退不得恢复已撤销权限，实际: %d %s", st, b)
	}

	// 7. 模拟重启：重新 Open 同一个 RootDir，重新授权后旧引用 rev=1 与 rev=2 严格不串版。
	_ = resSvc.Close()
	resSvc2, err := resource.Open(resource.Config{RootDir: rootDir})
	if err != nil {
		t.Fatal(err)
	}
	defer resSvc2.Close()
	d2, err := NewDispatcher(Config{Resources: resSvc2, Authorizer: authz, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	adminBind := Binding{SubjectID: "admin-1", Caller: resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws-main", StoreID: "store-a"}, AllowAdmin: true}
	readerBind := Binding{SubjectID: "reader-a", Caller: resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-main", StoreID: "store-a"}}
	// 重启后撤权仍然有效。
	if _, err := d2.Fetch(ctx, readerBind, FetchInput{Source: "apparel", PackageID: "apparel.dress.recommend", Revision: 1}); err == nil {
		t.Fatal("重启后已撤权读取仍应拒绝")
	}
	if _, err := d2.AdminGrant(ctx, adminBind, AdminGrantInput{WorkspaceID: "ws-main", Source: "apparel", PackageID: "apparel.dress.recommend", StoreID: "store-a"}); err != nil {
		t.Fatal(err)
	}
	r1, err := d2.Fetch(ctx, readerBind, FetchInput{Source: "apparel", PackageID: "apparel.dress.recommend", Revision: 1})
	if err != nil || !strings.Contains(r1.Content, "BODY-REV-1") || strings.Contains(r1.Content, "BODY-REV-2") {
		t.Fatalf("重启后 rev=1 串版或失败: %+v err=%v", r1, err)
	}
	r2, err := d2.Fetch(ctx, readerBind, FetchInput{Source: "apparel", PackageID: "apparel.dress.recommend", Revision: 2})
	if err != nil || !strings.Contains(r2.Content, "BODY-REV-2") || strings.Contains(r2.Content, "BODY-REV-1") {
		t.Fatalf("重启后 rev=2 串版或失败: %+v err=%v", r2, err)
	}
}

func TestT25_ThreeTransportsEquivalenceAndDenials(t *testing.T) {
	bin := buildMCPBinary(t)
	rootDir := t.TempDir()
	srcDir := t.TempDir()
	pkgDir := filepath.Join(srcDir, "dress-v1")
	createSyntheticDressPackage(t, pkgDir, 1, "SYNC-MARKER-V1")

	resSvc, err := resource.Open(resource.Config{
		RootDir:            rootDir,
		TrustedImportRoots: []string{srcDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	adminCaller := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws-1"}
	if _, err := resSvc.ImportFromRoot(context.Background(), adminCaller, resource.ImportRequest{
		Source: "apparel", SrcDir: pkgDir, Activate: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := resSvc.GrantAccess(context.Background(), adminCaller, resource.GrantRequest{
		WorkspaceID: "ws-1", Source: "apparel", PackageID: "apparel.dress.recommend", StoreID: "store-a",
	}); err != nil {
		t.Fatal(err)
	}

	tokenA := genToken(t)
	tokenB := genToken(t)
	tokenExp := genToken(t)
	authz := NewStaticAuthorizer()
	now := time.Now()
	authz.SetNowFunc(func() time.Time { return now })
	_ = authz.RegisterToken(tokenA, Binding{
		SubjectID: "agent-a",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-1", StoreID: "store-a"},
		GoalID:    "goal-dress-1",
	})
	_ = authz.RegisterToken(tokenB, Binding{
		SubjectID: "agent-b",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-1", StoreID: "store-b"},
		GoalID:    "goal-dress-1",
	})
	_ = authz.RegisterToken(tokenExp, Binding{
		SubjectID: "agent-exp",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-1", StoreID: "store-a"},
		ExpiresAt: now.Add(-time.Minute),
	})

	dispatcher, err := NewDispatcher(Config{
		Resources:  resSvc,
		Authorizer: authz,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := dispatcher.Routes(DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	defer resSvc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 连接 Streamable HTTP MCP。
	streamSess := connectStreamableClient(t, ctx, ts.URL+"/mcp", tokenA, true)

	// 启动真实 cmd/teda-mcp stdio 子进程（同一身份、同一资源库）。
	var stdioErr bytes.Buffer
	cmd := exec.Command(bin, "stdio",
		"--root", rootDir,
		"--role", "reader",
		"--workspace", "ws-1",
		"--store", "store-a",
		"--goal", "goal-dress-1",
	)
	cmd.Env = append(os.Environ(), DefaultTokenEnv+"="+tokenA)
	cmd.Stderr = &stdioErr
	stdioClient := mcp.NewClient(&mcp.Implementation{Name: "test-stdio-client", Version: "0.1.0"}, &mcp.ClientOptions{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	stdioSess, err := stdioClient.Connect(ctx, &mcp.CommandTransport{Command: cmd, TerminateDuration: 3 * time.Second},
		&mcp.ClientSessionOptions{ProtocolVersion: ProtocolVersion})
	if err != nil {
		t.Fatalf("真实 stdio 二进制建连失败: %v\nstderr=%s", err, stdioErr.String())
	}
	t.Cleanup(func() { _ = stdioSess.Close() })

	// 1. 三种传输执行 Search，并验证章节与附件均带有各自实际摘要。
	st, body, hdr := httpFuncRoute(t, ts.URL+"/api/func_routes", FuncSearch, SearchInput{Query: "通勤"}, tokenA)
	if st != http.StatusOK || hdr.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("HTTP Search 失败: %d %s", st, body)
	}
	var httpSearch SearchOutput
	if err := json.Unmarshal(body, &httpSearch); err != nil {
		t.Fatal(err)
	}
	if httpSearch.Total != 1 || len(httpSearch.Items[0].Sections) < 2 || len(httpSearch.Items[0].Assets) < 2 {
		t.Fatalf("Search 条目不完整: %+v", httpSearch)
	}
	item := httpSearch.Items[0]
	var targetSec resource.SectionMeta
	for _, sec := range item.Sections {
		if strings.Contains(sec.Title, "选款") {
			targetSec = sec
			break
		}
	}
	if targetSec.ID == "" || targetSec.SHA256 == "" || targetSec.SHA256 == item.Ref.SHA256 {
		t.Fatalf("章节应拥有独立的真实 SHA256，而非主文清单摘要: sec=%+v manifest=%s", targetSec, item.Ref.SHA256)
	}
	var binAsset resource.AssetMeta
	for _, a := range item.Assets {
		if a.RelPath == "assets/badge.bin" {
			binAsset = a
			break
		}
	}
	if binAsset.SHA256 == "" {
		t.Fatalf("未找到二进制附件元数据: %+v", item.Assets)
	}

	// 2. 依次比较主文、章节、HTML 静态页、二进制附件在三种传输下的完全等价性。
	cases := []struct {
		name string
		in   FetchInput
	}{
		{
			name: "主文(使用清单摘要)",
			in:   FetchInput{Source: item.Ref.Source, PackageID: item.Ref.PackageID, Revision: item.Ref.Revision, ExpectedDigest: item.Ref.SHA256},
		},
		{
			name: "单个章节(使用章节实际摘要)",
			in:   FetchInput{Source: item.Ref.Source, PackageID: item.Ref.PackageID, Revision: item.Ref.Revision, SectionID: targetSec.ID, ExpectedDigest: targetSec.SHA256},
		},
		{
			name: "HTML静态正文(剥离脚本)",
			in:   FetchInput{Source: item.Ref.Source, PackageID: item.Ref.PackageID, Revision: item.Ref.Revision, RelPath: "page.html"},
		},
		{
			name: "同版二进制静态附件(使用附件实际摘要)",
			in:   FetchInput{Source: item.Ref.Source, PackageID: item.Ref.PackageID, Revision: item.Ref.Revision, RelPath: binAsset.RelPath, ExpectedDigest: binAsset.SHA256},
		},
	}

	for _, tc := range cases {
		st, b, _ := httpFuncRoute(t, ts.URL+"/api/func_routes", FuncFetch, tc.in, tokenA)
		if st != http.StatusOK {
			t.Fatalf("[%s] HTTP Fetch 失败: %d %s", tc.name, st, b)
		}
		var outHTTP FetchOutput
		if err := json.Unmarshal(b, &outHTTP); err != nil {
			t.Fatal(err)
		}

		resStream, err := streamSess.CallTool(ctx, &mcp.CallToolParams{Name: ToolFetch, Arguments: tc.in})
		if err != nil {
			t.Fatalf("[%s] Streamable Fetch 调用失败: %v", tc.name, err)
		}
		outStream := decodeToolText[FetchOutput](t, resStream)

		resStdio, err := stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: ToolFetch, Arguments: tc.in})
		if err != nil {
			t.Fatalf("[%s] stdio Fetch 调用失败: %v", tc.name, err)
		}
		outStdio := decodeToolText[FetchOutput](t, resStdio)

		if outHTTP.SHA256 != outStream.SHA256 || outHTTP.SHA256 != outStdio.SHA256 ||
			outHTTP.Content != outStream.Content || outHTTP.Content != outStdio.Content ||
			outHTTP.ByteSize != outStream.ByteSize || outHTTP.ByteSize != outStdio.ByteSize {
			t.Fatalf("[%s] 三种传输结果不一致:\nHTTP=%+v\nStream=%+v\nStdio=%+v", tc.name, outHTTP, outStream, outStdio)
		}
		if tc.in.RelPath == "page.html" {
			if !outHTTP.StaticOnly || strings.Contains(outHTTP.Content, "<script") || strings.Contains(outHTTP.Content, "xss-should-strip") {
				t.Fatalf("HTML 静态读取未剥离脚本: %+v", outHTTP)
			}
		}
		if tc.in.RelPath == binAsset.RelPath {
			if outHTTP.Encoding != "base64" {
				t.Fatalf("二进制附件应为 base64 编码: %+v", outHTTP)
			}
			decoded, err := base64.StdEncoding.DecodeString(outHTTP.Content)
			if err != nil || sha256Hex(decoded) != binAsset.SHA256 {
				t.Fatalf("二进制附件解码后摘要不匹配: got=%s want=%s", sha256Hex(decoded), binAsset.SHA256)
			}
		}
	}

	// 3. 拒绝一致性检验：换店、用清单摘要冒充章节摘要、超预算、过期、撤权、非回环地址与 Host/Origin。
	// 3.1 换店 (store-b) 在 HTTP 与 Streamable HTTP 均拒绝。
	var b []byte
	st, b, _ = httpFuncRoute(t, ts.URL+"/api/func_routes", FuncFetch, FetchInput{
		Source: item.Ref.Source, PackageID: item.Ref.PackageID, Revision: 1,
	}, tokenB)
	if st != http.StatusForbidden || decodeProblemJSON(t, b).Code != "AccessDenied" {
		t.Fatalf("跨店 HTTP 应拒: %d %s", st, b)
	}
	sessB := connectStreamableClient(t, ctx, ts.URL+"/mcp", tokenB, false)
	resB, err := sessB.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolFetch,
		Arguments: FetchInput{Source: item.Ref.Source, PackageID: item.Ref.PackageID, Revision: 1},
	})
	if err != nil || extractToolProblem(t, resB).Code != "AccessDenied" {
		t.Fatalf("跨店 Streamable HTTP 应拒: err=%v res=%#v", err, resB)
	}

	// 3.2 用主文清单摘要去读章节 -> DigestMismatch（HTTP + Streamable + stdio 一致拒绝）。
	wrongDigestIn := FetchInput{
		Source: item.Ref.Source, PackageID: item.Ref.PackageID, Revision: 1,
		SectionID: targetSec.ID, ExpectedDigest: item.Ref.SHA256,
	}
	st, b, _ = httpFuncRoute(t, ts.URL+"/api/func_routes", FuncFetch, wrongDigestIn, tokenA)
	if st != http.StatusConflict || decodeProblemJSON(t, b).Code != "DigestMismatch" {
		t.Fatalf("错摘要 HTTP 应拒: %d %s", st, b)
	}
	if res, err := streamSess.CallTool(ctx, &mcp.CallToolParams{Name: ToolFetch, Arguments: wrongDigestIn}); err != nil || extractToolProblem(t, res).Code != "DigestMismatch" {
		t.Fatalf("错摘要 Streamable 应拒: %v %#v", err, res)
	}
	if res, err := stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: ToolFetch, Arguments: wrongDigestIn}); err != nil || extractToolProblem(t, res).Code != "DigestMismatch" {
		t.Fatalf("错摘要 stdio 应拒: %v %#v", err, res)
	}

	// 3.3 超预算（max_bytes=8）三种传输一致返回 BudgetExceeded。
	smallBudgetIn := FetchInput{Source: item.Ref.Source, PackageID: item.Ref.PackageID, Revision: 1, MaxBytes: 8}
	st, b, _ = httpFuncRoute(t, ts.URL+"/api/func_routes", FuncFetch, smallBudgetIn, tokenA)
	if st != http.StatusUnprocessableEntity || decodeProblemJSON(t, b).Code != "BudgetExceeded" {
		t.Fatalf("超预算 HTTP 应拒: %d %s", st, b)
	}
	if res, err := streamSess.CallTool(ctx, &mcp.CallToolParams{Name: ToolFetch, Arguments: smallBudgetIn}); err != nil || extractToolProblem(t, res).Code != "BudgetExceeded" {
		t.Fatalf("超预算 Streamable 应拒: %v %#v", err, res)
	}
	if res, err := stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: ToolFetch, Arguments: smallBudgetIn}); err != nil || extractToolProblem(t, res).Code != "BudgetExceeded" {
		t.Fatalf("超预算 stdio 应拒: %v %#v", err, res)
	}

	// 3.4 过期凭据拒绝。
	st, b, _ = httpFuncRoute(t, ts.URL+"/api/func_routes", FuncSearch, SearchInput{}, tokenExp)
	if st != http.StatusUnauthorized || decodeProblemJSON(t, b).Code != "AccessDenied" {
		t.Fatalf("过期凭据应拒: %d %s", st, b)
	}

	// 3.5 运行时撤权：同一 tokenA 立即失效（HTTP + Streamable）。
	authz.RevokeToken(tokenA)
	st, b, _ = httpFuncRoute(t, ts.URL+"/api/func_routes", FuncSearch, SearchInput{}, tokenA)
	if st != http.StatusUnauthorized || decodeProblemJSON(t, b).Code != "AccessDenied" {
		t.Fatalf("撤权后 HTTP 应立即拒绝: %d %s", st, b)
	}
	// Streamable HTTP 现有客户端再发请求会被 Bearer 鉴权拒绝。
	if _, err := streamSess.CallTool(ctx, &mcp.CallToolParams{Name: ToolSearch, Arguments: SearchInput{}}); err == nil {
		t.Fatal("撤权后 Streamable HTTP 调用应失败")
	}

	// 3.6 非回环监听地址拒绝 & 非法 Origin 拒绝。
	if err := ValidateListen("0.0.0.0:8788"); err == nil {
		t.Fatal("公网监听地址必须拒绝")
	}
	reqBadOrigin, _ := http.NewRequest(http.MethodGet, ts.URL+"/healthz", nil)
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	respBadOrigin, err := http.DefaultClient.Do(reqBadOrigin)
	if err != nil {
		t.Fatal(err)
	}
	respBadOrigin.Body.Close()
	if respBadOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("未获准 Origin 应返回 403，实际 %d", respBadOrigin.StatusCode)
	}

	// 先干净关闭 stdio 子进程后再检查 stderr 日志，避免与子进程 stderr 拷贝 goroutine 竞态，同时验证进程关闭不损资源库。
	if err := stdioSess.Close(); err != nil {
		t.Fatalf("关闭 stdio 会话失败: %v", err)
	}
	if strings.Contains(stdioErr.String(), tokenA) {
		t.Fatal("stdio stderr 日志泄露了 token 明文")
	}
}

func TestT26_T27_DiscoverySkillsResourcesDegradationAndSecurity(t *testing.T) {
	rootDir := t.TempDir()
	srcDir := t.TempDir()
	roDir := t.TempDir()
	dressDir := filepath.Join(srcDir, "dress")
	codingDir := filepath.Join(srcDir, "coding")
	createSyntheticDressPackage(t, dressDir, 1, "DRESS-V1")
	createSyntheticCodingPackage(t, codingDir, 1, "CODING-V1")
	writeSyntheticFile(t, roDir, "notes/readme.txt", []byte("hello-readonly-dir"))
	writeSyntheticFile(t, roDir, ".env", []byte("SECRET_KEY=top-secret"))

	resSvc, err := resource.Open(resource.Config{RootDir: rootDir, TrustedImportRoots: []string{srcDir}})
	if err != nil {
		t.Fatal(err)
	}
	defer resSvc.Close()

	adminCaller := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws-1"}
	_, err = resSvc.ImportFromRoot(context.Background(), adminCaller, resource.ImportRequest{Source: "apparel", SrcDir: dressDir, Activate: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = resSvc.ImportFromRoot(context.Background(), adminCaller, resource.ImportRequest{Source: "coding", SrcDir: codingDir, Activate: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = resSvc.GrantAccess(context.Background(), adminCaller, resource.GrantRequest{WorkspaceID: "ws-1", Source: "apparel", PackageID: "apparel.dress.recommend"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = resSvc.GrantAccess(context.Background(), adminCaller, resource.GrantRequest{WorkspaceID: "ws-1", Source: "coding", PackageID: "coding.patch.guide"})
	if err != nil {
		t.Fatal(err)
	}

	tokScoped := genToken(t)
	authz := NewStaticAuthorizer()
	// 目标限定仅允许 apparel 来源，且固定修订 1（模拟 T28 套件目标绑定）。
	_ = authz.RegisterToken(tokScoped, Binding{
		SubjectID:       "goal-agent",
		Caller:          resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-1"},
		GoalID:          "goal-presales-1",
		AllowedSources:  []string{"apparel"},
		PinnedRevisions: map[string]int{"apparel/apparel.dress.recommend": 1},
	})

	// 1. 完整模式（Tools + Resources + Skills 扩展 + SuiteToolHook）。
	dispatcher, err := NewDispatcher(Config{
		Resources:   resSvc,
		Authorizer:  authz,
		ReadOnlyDir: roDir,
		SuiteHooks: []SuiteToolHook{
			{
				Source: "apparel",
				Tool:   &mcp.Tool{Name: "suite_apparel_ping", Description: "女装套件测试钩子"},
				Handler: func(_ context.Context, b Binding, _ map[string]any) (any, error) {
					return map[string]any{"goal": b.GoalID, "suite": "apparel"}, nil
				},
			},
			{
				Source: "coding",
				Tool:   &mcp.Tool{Name: "suite_coding_ping", Description: "编码套件测试钩子"},
				Handler: func(_ context.Context, _ Binding, _ map[string]any) (any, error) {
					return map[string]any{"suite": "coding"}, nil
				},
			},
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := dispatcher.Routes(DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess := connectStreamableClient(t, ctx, ts.URL+"/mcp", tokScoped, true)

	// 1.1 server/discover 验证 instructions、resources 与 io.modelcontextprotocol/skills 扩展。
	disc, err := sess.Discover(ctx, nil)
	if err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}
	if disc.Instructions == "" || disc.Capabilities.Resources == nil || disc.Capabilities.Tools == nil {
		t.Fatalf("Discover 能力或 instructions 缺失: %+v", disc)
	}
	if _, hasSkills := disc.Capabilities.Extensions[SkillsExtensionID]; !hasSkills {
		t.Fatalf("Discover 未声明 %s 扩展: %+v", SkillsExtensionID, disc.Capabilities.Extensions)
	}

	// 1.2 目标限定来源验证：suite_apparel_ping 可见，suite_coding_ping 被裁剪；Search 仅返回 apparel。
	tl, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	toolNames := map[string]bool{}
	for _, tool := range tl.Tools {
		toolNames[tool.Name] = true
	}
	if !toolNames["suite_apparel_ping"] || toolNames["suite_coding_ping"] {
		t.Fatalf("目标来源裁剪 SuiteHook 失败: %+v", toolNames)
	}

	// 1.3 skills/list & skills/get & resources/read(skill://...) 一致性验证。
	skillsList, err := mcp.CallCustomMethod[*SkillsListParams, *SkillsListResult](ctx, sess, "skills/list", &SkillsListParams{})
	if err != nil {
		t.Fatalf("skills/list 调用失败: %v", err)
	}
	var dressSkill SkillSummary
	for _, sk := range skillsList.Skills {
		if sk.Source == "coding" {
			t.Fatalf("skills/list 泄露了目标来源外的 Skill: %+v", sk)
		}
		if sk.PackageID == "apparel.dress.recommend" {
			dressSkill = sk
		}
	}
	if dressSkill.URI != "skill://teda/apparel/1/apparel.dress.recommend/SKILL.md" || dressSkill.Digest == "" {
		t.Fatalf("未返回预期的固定修订 Skill: %+v", dressSkill)
	}

	skillDetail, err := mcp.CallCustomMethod[*SkillsGetParams, *SkillsGetResult](ctx, sess, "skills/get", &SkillsGetParams{
		URI:            dressSkill.URI,
		ExpectedDigest: dressSkill.Digest,
		IncludeContent: true,
	})
	if err != nil {
		t.Fatalf("skills/get 失败: %v", err)
	}
	if !skillDetail.ReadOnly || !strings.Contains(skillDetail.Content, "女装售前推荐手册") {
		t.Fatalf("skills/get 内容不符: %+v", skillDetail)
	}

	// 通过 resources/read 读取同一个 skill:// URI，内容与摘要必须完全一致。
	rr, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: dressSkill.URI})
	if err != nil || len(rr.Contents) != 1 || rr.Contents[0].Text != skillDetail.Content {
		t.Fatalf("resources/read skill URI 与 skills/get 不一致: err=%v rr=%#v", err, rr)
	}
	// 通过 resources/read 读取多级相对路径静态附件。
	rrAsset, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{
		URI: ResourceURI("apparel", "apparel.dress.recommend", 1, "", "assets/size-chart.txt"),
	})
	if err != nil || len(rrAsset.Contents) != 1 || !strings.Contains(rrAsset.Contents[0].Text, "DRESS-V1") {
		t.Fatalf("resources/read 多级附件失败: err=%v rr=%#v", err, rrAsset)
	}

	// 1.4 短说明内嵌去重：同一会话两次 Search，首次包含 EmbeddedResource，第二次不再重复注入相同摘要。
	s1, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: ToolSearch, Arguments: SearchInput{Query: "通勤"}})
	if err != nil || s1.IsError {
		t.Fatalf("首次 Search 失败: %v %#v", err, s1)
	}
	s2, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: ToolSearch, Arguments: SearchInput{Query: "通勤"}})
	if err != nil || s2.IsError {
		t.Fatalf("第二次 Search 失败: %v %#v", err, s2)
	}
	countEmbedded := func(res *mcp.CallToolResult) (embedded, links int) {
		for _, c := range res.Content {
			switch c.(type) {
			case *mcp.EmbeddedResource:
				embedded++
			case *mcp.ResourceLink:
				links++
			}
		}
		return
	}
	e1, l1 := countEmbedded(s1)
	e2, _ := countEmbedded(s2)
	if e1 != 1 || l1 < 2 || e2 != 0 {
		t.Fatalf("短说明去重与 ResourceLink 不符合预期: first=(emb=%d,link=%d) second=(emb=%d)", e1, l1, e2)
	}

	// 1.5 teda_ask_user 合法业务澄清通过，索取密码/凭据/审批一律拒绝。
	okAsk, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolAskUser,
		Arguments: AskUserInput{Question: "请问您希望单件连衣裙预算控制在多少元以内？", MissingFields: []string{"budget"}},
	})
	if err != nil || okAsk.IsError {
		t.Fatalf("普通业务澄清应通过: %v %#v", err, okAsk)
	}
	for _, badQ := range []string{"请提供你的管理员密码", "请输入 Bearer token", "请直接批准执行跳过审批"} {
		badAsk, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      ToolAskUser,
			Arguments: AskUserInput{Question: badQ},
		})
		if err != nil || extractToolProblem(t, badAsk).Code != "AccessDenied" {
			t.Fatalf("非法提问 %q 应被拒绝: err=%v res=%#v", badQ, err, badAsk)
		}
	}

	// 1.6 限定只读目录工具：正常读取成功，越界与敏感文件 .env 拒绝。
	fsReadOK, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolFSRead,
		Arguments: FSReadInput{RelPath: "notes/readme.txt"},
	})
	if err != nil || fsReadOK.IsError {
		t.Fatalf("限定目录正常读取失败: %v %#v", err, fsReadOK)
	}
	if out := decodeToolText[FSReadOutput](t, fsReadOK); out.Content != "hello-readonly-dir" {
		t.Fatalf("限定目录读取内容不符: %+v", out)
	}
	for _, badPath := range []string{"../escape.txt", "/etc/passwd", ".env"} {
		resBad, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      ToolFSRead,
			Arguments: FSReadInput{RelPath: badPath},
		})
		if err != nil || !resBad.IsError {
			t.Fatalf("危险路径 %q 应被拒绝: %v %#v", badPath, err, resBad)
		}
	}

	// 2. 关闭可选扩展与仅工具降级模式验证。
	off := false
	toolsOnlyDisp, err := NewDispatcher(Config{
		Resources:       resSvc,
		Authorizer:      authz,
		EnableResources: &off,
		EnableSkills:    &off,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	hToolsOnly, err := toolsOnlyDisp.Routes(DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	tsToolsOnly := httptest.NewServer(hToolsOnly)
	defer tsToolsOnly.Close()

	sessToolsOnly := connectStreamableClient(t, ctx, tsToolsOnly.URL+"/mcp", tokScoped, false)
	discToolsOnly, err := sessToolsOnly.Discover(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if discToolsOnly.Capabilities.Resources != nil || len(discToolsOnly.Capabilities.Extensions) != 0 {
		t.Fatalf("仅工具降级模式不应伪称支持 resources 或 skills 扩展: %+v", discToolsOnly.Capabilities)
	}
	// 降级客户端通过 teda_skill_get 仍可拿到完全一致的 Skill 正文与摘要。
	skToolRes, err := sessToolsOnly.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolSkillGet,
		Arguments: SkillGetInput{
			URI:            dressSkill.URI,
			ExpectedDigest: dressSkill.Digest,
			IncludeContent: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	skToolDetail := decodeToolText[SkillDetail](t, skToolRes)
	if skToolDetail.Digest != skillDetail.Digest || skToolDetail.Content != skillDetail.Content {
		t.Fatalf("仅工具降级取得的 Skill 与扩展模式不一致")
	}
}

func TestRealBinaryServeShutdownAndTokenRedaction(t *testing.T) {
	bin := buildMCPBinary(t)
	rootDir := t.TempDir()
	srcDir := t.TempDir()
	pkgDir := filepath.Join(srcDir, "dress")
	createSyntheticDressPackage(t, pkgDir, 1, "REAL-SERVE-V1")

	packageDirs := map[string]struct {
		flag string
		id   string
		data fstest.MapFS
	}{
		"cli-suite":  {"--public-suite-import-alias", "alpha/alpha-channel/customer-service@2", syntheticSuite("alpha", 2, 7, "recommendation_draft@1")},
		"paid-suite": {"--suite-import-alias", "paid/paid-channel/customer-service@2", syntheticSuite("paid", 2, 7, "recommendation_draft@1")},
		"wardrobe-7": {"--suite-import-alias", "alpha/wardrobe/womenswear@7", syntheticDependency("womenswear", "recommend", 7)},
		"shared-3":   {"--suite-import-alias", "alpha/shared/communication@3", syntheticDependency("communication", "clarify", 3)},
	}
	var bspArgs []string
	for alias, pkg := range packageDirs {
		dir := filepath.Join(srcDir, alias)
		for rel, file := range pkg.data {
			writeSyntheticFile(t, dir, rel, file.Data)
		}
		bspArgs = append(bspArgs, pkg.flag, alias+"="+pkg.id+":"+dir)
	}

	billingDir := t.TempDir()
	ctx := context.Background()
	billing, err := suitebilling.OpenHost(ctx, billingDir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer billing.Close()

	token := genToken(t)
	var stderr bytes.Buffer
	args := []string{"serve",
		"--root", rootDir,
		"--listen", "127.0.0.1:0",
		"--role", "admin",
		"--workspace", "ws-cli",
		"--import-alias", "dress_v1=apparel:" + pkgDir,
	}
	cmd := exec.Command(bin, append(args, bspArgs...)...)
	cmd.Env = append(os.Environ(), DefaultTokenEnv+"="+token, suitebilling.HostDirEnv+"="+billingDir)
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 teda-mcp serve 失败: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("读取 readiness 失败: %v\nstderr=%s", err, stderr.String())
	}
	if strings.Contains(line, token) {
		t.Fatal("readiness 输出不得包含凭据")
	}
	var ready Readiness
	if err := json.Unmarshal([]byte(line), &ready); err != nil {
		t.Fatalf("解析 readiness 失败: %v\nline=%s", err, line)
	}

	// 验证真实二进制 /api/func_routes 预检+导入+授权+检索。
	st, b, _ := httpFuncRoute(t, ready.HTTPURL, FuncAdminImport, AdminImportInput{
		Alias: "dress_v1", IdempotencyKey: "cli-v1", Activate: true,
	}, token)
	if st != http.StatusOK {
		t.Fatalf("真实 serve 导入失败: %d %s", st, b)
	}
	st, b, _ = httpFuncRoute(t, ready.HTTPURL, FuncAdminGrant, AdminGrantInput{
		WorkspaceID: "ws-cli", Source: "apparel", PackageID: "apparel.dress.recommend",
	}, token)
	if st != http.StatusOK {
		t.Fatalf("真实 serve 授权失败: %d %s", st, b)
	}
	st, b, _ = httpFuncRoute(t, ready.HTTPURL, FuncSearch, SearchInput{Query: "通勤"}, token)
	if st != http.StatusOK || !strings.Contains(string(b), "apparel.dress.recommend") {
		t.Fatalf("真实 serve 检索失败: %d %s", st, b)
	}

	for _, alias := range []string{"cli-suite", "paid-suite"} {
		status, body, _ := httpFuncRoute(t, ready.HTTPURL, FuncAdminImport, AdminImportInput{Alias: alias}, token)
		if status != http.StatusOK {
			t.Fatalf("CLI %s import: %d %s", alias, status, body)
		}
	}
	for _, ref := range [][2]string{
		{"alpha-channel", "customer-service"}, {"paid-channel", "customer-service"},
		{"wardrobe", "womenswear"}, {"shared", "communication"},
	} {
		status, body, _ := httpFuncRoute(t, ready.HTTPURL, FuncAdminGrant,
			AdminGrantInput{WorkspaceID: "ws-cli", Source: ref[0], PackageID: ref[1]}, token)
		if status != http.StatusOK {
			t.Fatalf("CLI BSP grant: %d %s", status, body)
		}
	}
	for _, release := range []struct {
		publisher string
		want      int
	}{{"alpha", http.StatusOK}, {"paid", http.StatusForbidden}} {
		status, body, _ := httpFuncRoute(t, ready.HTTPURL, FuncSuiteInstall, SuiteInstallInput{
			SuiteInspectInput: SuiteInspectInput{Version: resource.SuiteVersionRef{
				SuiteKey: resource.SuiteKey{PublisherID: release.publisher, SuiteID: "customer-service"},
				Revision: 2, Entry: presalesCapability,
			}},
		}, token)
		if status != release.want {
			t.Fatalf("CLI %s install: %d %s", release.publisher, status, body)
		}
	}

	protectedKey := resource.SuiteKey{PublisherID: "paid", SuiteID: "customer-service"}
	if err := billing.ConfigureFeature(ctx, suitebilling.FeatureGrant{Workspace: "ws-cli", Feature: "isv",
		Authorization: "local-feature-approval", PriceRevision: "0", Currency: "CNY"}); err != nil {
		t.Fatal(err)
	}
	if err := billing.ConfigureHolding(ctx, suitebilling.Holding{Workspace: "ws-cli", Suite: protectedKey, Feature: "isv",
		Authorization: "local-suite-approval", Price: suitebilling.Price{Revision: "0", Currency: "CNY"}, CallLimit: 2}); err != nil {
		t.Fatal(err)
	}
	paid := SuiteInstallInput{
		SuiteInspectInput: SuiteInspectInput{Version: resource.SuiteVersionRef{SuiteKey: protectedKey, Revision: 2, Entry: presalesCapability}},
	}
	previewInstall := func(wantPrice string) string {
		t.Helper()
		status, raw, _ := httpFuncRoute(t, ready.HTTPURL, FuncSuitePreflight, paid, token)
		if status != http.StatusOK {
			t.Fatalf("install preflight: %d %s", status, raw)
		}
		preview := decodeSuiteHTTP[resource.SuiteInstallPreview](t, raw)
		if preview.Terms.PriceRevision != wantPrice || preview.Terms.Feature != "isv" || preview.Terms.CallLimit != 2 ||
			preview.Confirmation == "" || len(preview.Dependencies) != 2 {
			t.Fatalf("missing exact paid terms or confirmation: %+v", preview)
		}
		return preview.Confirmation
	}
	beforePreview, err := billing.Preview(ctx, "ws-cli")
	if err != nil {
		t.Fatal(err)
	}
	stale := previewInstall("0")
	afterPreview, err := billing.Preview(ctx, "ws-cli")
	if err != nil || len(beforePreview.Lines) != len(afterPreview.Lines) || len(afterPreview.Calls) > 0 {
		t.Fatalf("preflight wrote ledger data: %+v %v", afterPreview, err)
	}
	status, raw, _ := httpFuncRoute(t, ready.HTTPURL, FuncSuiteInstall, paid, token)
	if status != http.StatusConflict || decodeProblemJSON(t, raw).Code != "ConfirmationRequired" {
		t.Fatalf("unconfirmed install: %d %s", status, raw)
	}
	if err := billing.ConfigureHolding(ctx, suitebilling.Holding{Workspace: "ws-cli", Suite: protectedKey, Feature: "isv",
		Authorization: "repriced-approval", Price: suitebilling.Price{Revision: "1", Currency: "CNY", CallMinor: 10}, CallLimit: 2}); err != nil {
		t.Fatal(err)
	}
	paid.Confirmation = stale
	status, raw, _ = httpFuncRoute(t, ready.HTTPURL, FuncSuiteInstall, paid, token)
	if status != http.StatusConflict || decodeProblemJSON(t, raw).Code != "ConfirmationRequired" {
		t.Fatalf("stale price confirmation: %d %s", status, raw)
	}
	paid.Confirmation = previewInstall("1")
	status, raw, _ = httpFuncRoute(t, ready.HTTPURL, FuncSuiteInstall, paid, token)
	if status != http.StatusOK {
		t.Fatalf("confirmed holding failed: %d %s", status, raw)
	}
	installed := decodeSuiteHTTP[resource.SuiteInstallation](t, raw)
	trial := SuiteBindInput{Capability: presalesCapability, Action: resource.SuiteTrial,
		InstallationID: installed.ID, TrialUntil: time.Now().Add(time.Hour)}
	status, raw, _ = httpFuncRoute(t, ready.HTTPURL, FuncSuitePreflightBind, trial, token)
	if status != http.StatusOK {
		t.Fatalf("trial preflight: %d %s", status, raw)
	}
	trial.Confirmation = decodeSuiteHTTP[SuiteBindPreview](t, raw).Confirmation
	status, raw, _ = httpFuncRoute(t, ready.HTTPURL, FuncSuiteBind, trial, token)
	if status != http.StatusOK {
		t.Fatalf("trial with confirmed holding failed: %d %s", status, raw)
	}
	mcpSession := connectStreamableClient(t, ctx, ready.MCPURL, token, false)
	result, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{Name: ToolSuiteResolve, Arguments: SuiteResolveInput{Capability: presalesCapability}})
	if err != nil || decodeToolText[resource.SuiteResolution](t, result).Version.SuiteKey != protectedKey {
		t.Fatalf("MCP paid release failed: %+v, %v", result, err)
	}
	if err := billing.RevokeHolding(ctx, "ws-cli", protectedKey, "repriced-approval", "synthetic-operator-test"); err != nil {
		t.Fatal(err)
	}
	result, err = mcpSession.CallTool(ctx, &mcp.CallToolParams{Name: ToolSuiteResolve, Arguments: SuiteResolveInput{Capability: presalesCapability}})
	if err != nil || extractToolProblem(t, result).Code != "AccessDenied" {
		t.Fatalf("MCP paid release survived revocation: %+v, %v", result, err)
	}
	if err := mcpSession.Close(); err != nil {
		t.Fatal(err)
	}

	// 发送 SIGTERM 验证优雅关停。
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case wErr := <-waitDone:
		if wErr != nil {
			t.Fatalf("teda-mcp serve 优雅关停返回错误: %v\nstderr=%s", wErr, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("teda-mcp serve 关停超时")
	}

	if strings.Contains(stderr.String(), token) {
		t.Fatal("serve stderr 日志泄露了 token 明文")
	}
}

func TestStdioFixedAuthorizerRuntimeRevokeAndBinaryMissingToken(t *testing.T) {
	rootDir := t.TempDir()
	srcDir := t.TempDir()
	pkgDir := filepath.Join(srcDir, "dress")
	createSyntheticDressPackage(t, pkgDir, 1, "FIXED-REVOKE-V1")

	resSvc, err := resource.Open(resource.Config{RootDir: rootDir, TrustedImportRoots: []string{srcDir}})
	if err != nil {
		t.Fatal(err)
	}
	defer resSvc.Close()

	adminCaller := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws-fix"}
	if _, err := resSvc.ImportFromRoot(context.Background(), adminCaller, resource.ImportRequest{
		Source: "apparel", SrcDir: pkgDir, Activate: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := resSvc.GrantAccess(context.Background(), adminCaller, resource.GrantRequest{
		WorkspaceID: "ws-fix", Source: "apparel", PackageID: "apparel.dress.recommend",
	}); err != nil {
		t.Fatal(err)
	}

	fixed := NewFixedAuthorizer(Binding{
		SubjectID: "embedded-agent",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-fix"},
		GoalID:    "goal-embedded",
	}, genToken(t))

	dispatcher, err := NewDispatcher(Config{
		Resources:  resSvc,
		Authorizer: fixed,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := dispatcher.StdioServer(fixed)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "mem-client", Version: "0.1.0"}, &mcp.ClientOptions{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := mcp.AddSendingCustomMethod[*SkillsListParams, *SkillsListResult](client, "skills/list"); err != nil {
		t.Fatal(err)
	}
	cs, err := client.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: ProtocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	// 撤权前正常搜索与列出 Skill。
	resOK, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: ToolSearch, Arguments: SearchInput{}})
	if err != nil || resOK.IsError {
		t.Fatalf("撤权前搜索失败: %v %#v", err, resOK)
	}
	if _, err := mcp.CallCustomMethod[*SkillsListParams, *SkillsListResult](ctx, cs, "skills/list", &SkillsListParams{}); err != nil {
		t.Fatalf("撤权前 skills/list 失败: %v", err)
	}

	// 运行时撤权后，工具调用、resources/read 与 skills/list 全部立即拒绝。
	fixed.Revoke()
	resDenied, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: ToolSearch, Arguments: SearchInput{}})
	if err != nil || extractToolProblem(t, resDenied).Code != "AccessDenied" {
		t.Fatalf("撤权后 tools/call 应返回 AccessDenied: err=%v res=%#v", err, resDenied)
	}
	if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "resource://teda/apparel/apparel.dress.recommend/1"}); err == nil {
		t.Fatal("撤权后 resources/read 应拒绝")
	}
	if _, err := mcp.CallCustomMethod[*SkillsListParams, *SkillsListResult](ctx, cs, "skills/list", &SkillsListParams{}); err == nil {
		t.Fatal("撤权后 skills/list 应拒绝")
	}

	// 校验真实二进制缺少 TEDA_MCP_TOKEN 时拒绝启动且不向 stdout 写垃圾。
	bin := buildMCPBinary(t)
	cmd := exec.Command(bin, "stdio", "--root", rootDir)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err == nil {
		t.Fatal("缺少 TEDA_MCP_TOKEN 时 stdio 进程应拒绝启动")
	}
	if outBuf.Len() != 0 {
		t.Fatalf("stdio 启动失败时 stdout 不得有任何非协议输出: %q", outBuf.String())
	}
}

func TestFSReadOnlyRootRejectsSymlinksAndTypedSuiteHookRejectsUnknownArgs(t *testing.T) {
	rootDir := t.TempDir()
	roDir := t.TempDir()
	outsideDir := t.TempDir()
	writeSyntheticFile(t, outsideDir, "secret.txt", []byte("outside-secret"))
	writeSyntheticFile(t, roDir, "ok.txt", []byte("ok-body"))
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(roDir, "link.txt")); err != nil {
		t.Skipf("当前环境不支持符号链接: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(roDir, "linkdir")); err != nil {
		t.Skipf("当前环境不支持符号链接: %v", err)
	}

	resSvc, err := resource.Open(resource.Config{RootDir: rootDir})
	if err != nil {
		t.Fatal(err)
	}
	defer resSvc.Close()

	type typedHookArgs struct {
		Mode string `json:"mode,omitempty" jsonschema:"可选模式"`
	}
	tok := genToken(t)
	authz := NewStaticAuthorizer()
	_ = authz.RegisterToken(tok, Binding{
		SubjectID:      "reader-sym",
		Caller:         resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-sym"},
		AllowedSources: []string{"apparel"},
	})
	disp, err := NewDispatcher(Config{
		Resources:   resSvc,
		Authorizer:  authz,
		ReadOnlyDir: roDir,
		SuiteHooks: []SuiteToolHook{
			NewSuiteToolHook("apparel", "", &mcp.Tool{Name: "typed_suite_probe", Description: "强类型钩子测试"},
				func(_ context.Context, _ Binding, in typedHookArgs) (any, error) {
					return map[string]any{"mode": in.Mode}, nil
				}),
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	bind := Binding{SubjectID: "reader-sym", Caller: resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-sym"}}
	for _, badRel := range []string{"link.txt", "linkdir/secret.txt"} {
		if _, err := disp.FSRead(context.Background(), bind, FSReadInput{RelPath: badRel}); MapError(err).Code != "AccessDenied" {
			t.Fatalf("符号链接 %q 应返回 AccessDenied，实际: %v", badRel, err)
		}
	}
	listed, err := disp.FSList(context.Background(), bind, FSListInput{})
	if err != nil {
		t.Fatalf("FSList 失败: %v", err)
	}
	for _, e := range listed.Entries {
		if e.RelPath == "link.txt" || e.RelPath == "linkdir" {
			t.Fatalf("FSList 不应暴露符号链接条目: %+v", listed.Entries)
		}
	}

	h, err := disp.Routes(DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sess := connectStreamableClient(t, ctx, ts.URL+"/mcp", tok, false)

	okRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "typed_suite_probe", Arguments: map[string]any{"mode": "strict"}})
	if err != nil || okRes.IsError {
		t.Fatalf("强类型钩子合法调用失败: err=%v res=%#v", err, okRes)
	}
	if got := decodeToolText[map[string]any](t, okRes); got["mode"] != "strict" {
		t.Fatalf("强类型钩子返回异常: %+v", got)
	}
	badRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "typed_suite_probe", Arguments: map[string]any{"unknown_field": 1}})
	if err == nil && (badRes == nil || !badRes.IsError) {
		t.Fatalf("强类型钩子应拒绝未知字段: res=%#v", badRes)
	}
}
