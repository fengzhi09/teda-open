package suitemcp_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"testing/fstest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/resourceapi"
	"teda/internal/suitemcp"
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
	return "suite-tok-" + hex.EncodeToString(buf[:])
}

func assertListedCatalogDefinitions(t *testing.T, listed, catalog []*mcp.Tool, names ...string) {
	t.Helper()
	find := func(tools []*mcp.Tool, name string) *mcp.Tool {
		for _, tool := range tools {
			if tool.Name == name {
				return tool
			}
		}
		return nil
	}
	for _, name := range names {
		got, want := find(catalog, name), find(listed, name)
		if got == nil || want == nil {
			t.Fatalf("tool %s missing from the catalog or tools/list", name)
		}
		if got.Description != want.Description || got.Title != want.Title || got.OutputSchema != nil || want.OutputSchema != nil {
			t.Errorf("%s metadata differs from tools/list", name)
		}
		schema, err := json.Marshal(got.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var input any
		if err := json.Unmarshal(schema, &input); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(input, want.InputSchema) {
			t.Errorf("%s input schema differs from tools/list", name)
		}
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func writeBindingFile(t *testing.T, p string, ab suitemcp.ActiveBinding) {
	t.Helper()
	raw, err := json.MarshalIndent(ab, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	wsDir       string
	wsID        string
	stateDir    string
	goalStore   *goalbook.Store
	topicID     string
	codingGoal  goalbook.Goal
	presaleGoal goalbook.Goal
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base := t.TempDir()
	wsDir := filepath.Join(base, "workspace")
	stateDir := filepath.Join(base, "state")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsID, err := suitemcp.WorkspaceID(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := goalbook.OpenWorkspace(stateDir, wsID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{
		Title: "0.5 合成联调议题",
	})
	if err != nil {
		t.Fatal(err)
	}
	gCoding, _, err := st.CreateGoal(goalbook.CreateGoalInput{
		ID:        "goal-coding",
		TopicID:   topic.ID,
		Title:     "给商品卡增加低库存提醒",
		Objective: "可售库存低于 5 件时返回 low，仅修改 stock.js",
		Suite: &goalbook.SuiteBinding{
			SuiteID:       builtins.SuiteCodingID,
			SuiteRevision: "1",
			Name:          "编码改动",
		},
		Constraints: []string{"仅修改 stock.js", "不自动提交"},
		Acceptance:  []string{"库存 1、4 返回 low，5、9 返回 ok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	gPresale, _, err := st.CreateGoal(goalbook.CreateGoalInput{
		ID:        "goal-presale",
		TopicID:   topic.ID,
		Title:     "女装通勤连衣裙推荐草稿",
		Objective: "先澄清预算再按本店规则起草回复，不直接发送",
		Suite: &goalbook.SuiteBinding{
			SuiteID:       builtins.SuiteCustomerServiceID,
			SuiteRevision: "2",
			Name:          "女装售前推荐",
		},
		Constraints: []string{"不直接发送给顾客", "只用本店商品事实"},
		Acceptance:  []string{"草稿与内部依据分离"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{
		wsDir:       wsDir,
		wsID:        wsID,
		stateDir:    stateDir,
		goalStore:   st,
		topicID:     topic.ID,
		codingGoal:  gCoding,
		presaleGoal: gPresale,
	}
}

type dualClients struct {
	httpSess  *mcp.ClientSession
	stdioSess *mcp.ClientSession
	httpURL   string
}

func connectBothTransports(t *testing.T, ctx context.Context, rt *suitemcp.Runtime, token string) dualClients {
	t.Helper()
	h, err := rt.Routes(resourceapi.DefaultRoutesOptions(discardLogger()))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	// 1. Streamable HTTP 客户端
	httpCaps := &mcp.ClientCapabilities{}
	httpCaps.AddExtension(resourceapi.SkillsExtensionID, map[string]any{"version": "beta"})
	httpClient := mcp.NewClient(&mcp.Implementation{Name: "test-http-client", Version: "0.1.0"}, &mcp.ClientOptions{
		Capabilities: httpCaps,
	})
	if err := mcp.AddSendingCustomMethod[*resourceapi.SkillsListParams, *resourceapi.SkillsListResult](httpClient, "skills/list"); err != nil {
		t.Fatal(err)
	}
	if err := mcp.AddSendingCustomMethod[*resourceapi.SkillsGetParams, *resourceapi.SkillsGetResult](httpClient, "skills/get"); err != nil {
		t.Fatal(err)
	}
	httpSess, err := httpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearerRT{token: token}, Timeout: 10 * time.Second},
	}, nil)
	if err != nil {
		t.Fatalf("连接 Streamable HTTP 失败: %v", err)
	}
	t.Cleanup(func() { _ = httpSess.Close() })

	// 2. stdio 语义服务端（同一 StdioServerForToken，经内存管道真实走 MCP JSON-RPC）
	stdioSrv, err := rt.StdioServer()
	if err != nil {
		t.Fatalf("创建 StdioServer 失败: %v", err)
	}
	ct, st := mcp.NewInMemoryTransports()
	srvSess, err := stdioSrv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("连接 stdio 服务端失败: %v", err)
	}
	t.Cleanup(func() { _ = srvSess.Close() })

	stdioCaps := &mcp.ClientCapabilities{}
	stdioCaps.AddExtension(resourceapi.SkillsExtensionID, map[string]any{"version": "beta"})
	stdioClient := mcp.NewClient(&mcp.Implementation{Name: "test-stdio-client", Version: "0.1.0"}, &mcp.ClientOptions{
		Capabilities: stdioCaps,
	})
	if err := mcp.AddSendingCustomMethod[*resourceapi.SkillsListParams, *resourceapi.SkillsListResult](stdioClient, "skills/list"); err != nil {
		t.Fatal(err)
	}
	if err := mcp.AddSendingCustomMethod[*resourceapi.SkillsGetParams, *resourceapi.SkillsGetResult](stdioClient, "skills/get"); err != nil {
		t.Fatal(err)
	}
	stdioSess, err := stdioClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("连接 stdio 客户端失败: %v", err)
	}
	t.Cleanup(func() { _ = stdioSess.Close() })

	return dualClients{httpSess: httpSess, stdioSess: stdioSess, httpURL: ts.URL + "/mcp"}
}

func decodeToolJSON[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("期望工具成功返回 JSON，实际: %+v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("期望 TextContent，实际: %T", res.Content[0])
	}
	if res.IsError {
		t.Fatalf("期望工具成功返回 JSON，实际错误: %s", tc.Text)
	}
	var out T
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("解析工具返回 JSON 失败: %v\nraw=%s", err, tc.Text)
	}
	return out
}

func decodeToolProblem(t *testing.T, res *mcp.CallToolResult) resourceapi.Problem {
	t.Helper()
	if res == nil || !res.IsError || len(res.Content) == 0 {
		t.Fatalf("期望工具返回 isError Problem，实际: %+v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("期望 TextContent 错误，实际: %T", res.Content[0])
	}
	var p resourceapi.Problem
	if err := json.Unmarshal([]byte(tc.Text), &p); err != nil {
		t.Fatalf("解析错误 Problem 失败: %v\nraw=%s", err, tc.Text)
	}
	return p
}

func TestWorkspaceIDMatchesBackendContract(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real-ws")
	linkDir := filepath.Join(base, "link-ws")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("当前环境不支持符号链接: %v", err)
	}

	gotReal, err := suitemcp.WorkspaceID(realDir)
	if err != nil {
		t.Fatal(err)
	}
	gotLink, err := suitemcp.WorkspaceID(linkDir)
	if err != nil {
		t.Fatal(err)
	}
	if gotReal != gotLink {
		t.Fatalf("符号链接与真实目录 WorkspaceID 不一致: %s vs %s", gotReal, gotLink)
	}

	// 与 backend.boardWorkspaceID 公式逐字节核对。
	resolved, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		resolved = realDir
	}
	sum := sha256.Sum256([]byte(filepath.Clean(resolved)))
	want := "ws-" + hex.EncodeToString(sum[:16])
	if gotReal != want {
		t.Fatalf("WorkspaceID 与 backend 公式不符: got=%s want=%s", gotReal, want)
	}
}

func TestFailClosed_SwitchGoal_SwitchSuite_RevokeAndDisable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	assertAllOpsDenied := func(t *testing.T, label string, c dualClients) {
		t.Helper()
		// Streamable HTTP 应直接返回认证/鉴权失败错误。
		if _, err := c.httpSess.ListTools(ctx, nil); err == nil {
			t.Fatalf("[%s] HTTP ListTools 应失败关闭", label)
		}
		if _, err := c.httpSess.ListResources(ctx, nil); err == nil {
			t.Fatalf("[%s] HTTP ListResources 应失败关闭", label)
		}
		if _, err := mcp.CallCustomMethod[*resourceapi.SkillsListParams, *resourceapi.SkillsListResult](ctx, c.httpSess, "skills/list", &resourceapi.SkillsListParams{}); err == nil {
			t.Fatalf("[%s] HTTP skills/list 应失败关闭", label)
		}
		if _, err := c.httpSess.CallTool(ctx, &mcp.CallToolParams{Name: resourceapi.ToolSearch, Arguments: resourceapi.SearchInput{}}); err == nil {
			t.Fatalf("[%s] HTTP CallTool search 应失败关闭", label)
		}
		// stdio 复用同一存活会话：ListTools/ListResources/skills/list 返回错误，CallTool 返回 isError Problem。
		if _, err := c.stdioSess.ListTools(ctx, nil); err == nil {
			t.Fatalf("[%s] stdio ListTools 应失败关闭", label)
		}
		if _, err := c.stdioSess.ListResources(ctx, nil); err == nil {
			t.Fatalf("[%s] stdio ListResources 应失败关闭", label)
		}
		if _, err := mcp.CallCustomMethod[*resourceapi.SkillsListParams, *resourceapi.SkillsListResult](ctx, c.stdioSess, "skills/list", &resourceapi.SkillsListParams{}); err == nil {
			t.Fatalf("[%s] stdio skills/list 应失败关闭", label)
		}
		for _, call := range []struct {
			name string
			args any
		}{
			{resourceapi.ToolSearch, resourceapi.SearchInput{}},
			{resourceapi.ToolFetch, resourceapi.FetchInput{Source: builtins.SourceBuiltin, PackageID: builtins.PackageCodingID, Revision: 1}},
			{resourceapi.ToolSkillList, resourceapi.SkillListInput{}},
			{suitemcp.ToolCodingWorkflow, map[string]any{}},
			{resourceapi.ToolAskUser, resourceapi.AskUserInput{Question: "是否可以继续？"}},
		} {
			res, err := c.stdioSess.CallTool(ctx, &mcp.CallToolParams{Name: call.name, Arguments: call.args})
			if err != nil {
				continue
			}
			p := decodeToolProblem(t, res)
			if p.Code != "AccessDenied" && p.Code != "RevisionConflict" {
				t.Fatalf("[%s] stdio %s 期望 AccessDenied/RevisionConflict，实际 %+v", label, call.name, p)
			}
		}
	}

	// 子场景 1：只读当前目标绑定文件切换目标（跨目标切换，原目标仍 active）。
	t.Run("binding_file_goal_switch", func(t *testing.T) {
		fx := newFixture(t)
		tok := genToken(t)
		bindPath := filepath.Join(t.TempDir(), "active.json")
		writeBindingFile(t, bindPath, suitemcp.ActiveBinding{
			Workspace:       fx.wsDir,
			GoalID:          fx.codingGoal.ID,
			GoalRevision:    fx.codingGoal.Revision,
			SpecRevision:    fx.codingGoal.SpecRevision,
			SuiteID:         builtins.SuiteCodingID,
			SuiteRevision:   "1",
			PackageRevision: 1,
		})
		rt, err := suitemcp.Open(ctx, suitemcp.Config{
			WorkspaceDir: fx.wsDir,
			StateDir:     fx.stateDir,
			BindingFile:  bindPath,
			Token:        tok,
			Logger:       discardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()
		clients := connectBothTransports(t, ctx, rt, tok)

		// 宿主把只读绑定文件切到另一个目标。
		writeBindingFile(t, bindPath, suitemcp.ActiveBinding{
			Workspace:       fx.wsDir,
			GoalID:          fx.presaleGoal.ID,
			GoalRevision:    fx.presaleGoal.Revision,
			SpecRevision:    fx.presaleGoal.SpecRevision,
			SuiteID:         builtins.SuiteCustomerServiceID,
			SuiteRevision:   "2",
			PackageRevision: 2,
		})
		assertAllOpsDenied(t, "goal_switch", clients)
	})

	// 子场景 2：同一目标切换套件（coding -> customer-service）。
	t.Run("goal_suite_switch", func(t *testing.T) {
		fx := newFixture(t)
		tok := genToken(t)
		rt, err := suitemcp.Open(ctx, suitemcp.Config{
			WorkspaceDir: fx.wsDir,
			StateDir:     fx.stateDir,
			GoalID:       fx.codingGoal.ID,
			Token:        tok,
			Logger:       discardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()
		clients := connectBothTransports(t, ctx, rt, tok)

		_, _, err = fx.goalStore.UpdateGoal(goalbook.UpdateGoalInput{
			GoalID: fx.codingGoal.ID,
			Suite: &goalbook.SuiteBinding{
				SuiteID:       builtins.SuiteCustomerServiceID,
				SuiteRevision: "2",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertAllOpsDenied(t, "suite_switch", clients)
	})

	// 子场景 3：底层资源包撤权（RevokeAccess）与停用（SetEnabled false）。
	t.Run("package_revoke_and_disable", func(t *testing.T) {
		fx := newFixture(t)
		tok := genToken(t)
		rt, err := suitemcp.Open(ctx, suitemcp.Config{
			WorkspaceDir: fx.wsDir,
			StateDir:     fx.stateDir,
			GoalID:       fx.codingGoal.ID,
			Token:        tok,
			Logger:       discardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()
		clients := connectBothTransports(t, ctx, rt, tok)

		// 模拟管理端在 builtins-resources 中撤权。
		resSvc, err := resource.Open(resource.Config{RootDir: suitemcp.BuiltinsDir(fx.stateDir)})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resSvc.Close() }()
		admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: fx.wsID}
		if _, err := resSvc.RevokeAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: fx.wsID,
			Source:      builtins.SourceBuiltin,
			PackageID:   builtins.PackageCodingID,
		}); err != nil {
			t.Fatal(err)
		}
		assertAllOpsDenied(t, "package_revoked", clients)

		// 即使重新授权，停用资源包后仍必须失败关闭。
		if _, err := resSvc.GrantAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: fx.wsID,
			Source:      builtins.SourceBuiltin,
			PackageID:   builtins.PackageCodingID,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := resSvc.SetEnabled(ctx, admin, builtins.SourceBuiltin, builtins.PackageCodingID, false); err != nil {
			t.Fatal(err)
		}
		assertAllOpsDenied(t, "package_disabled", clients)
	})

	// 子场景 4：旧授权器撤销与目标暂停。
	t.Run("auth_revoke_and_goal_pause", func(t *testing.T) {
		fx := newFixture(t)
		tok := genToken(t)
		rt, err := suitemcp.Open(ctx, suitemcp.Config{
			WorkspaceDir: fx.wsDir,
			StateDir:     fx.stateDir,
			GoalID:       fx.codingGoal.ID,
			Token:        tok,
			Logger:       discardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()
		clients := connectBothTransports(t, ctx, rt, tok)

		if _, _, err := fx.goalStore.PauseGoal(goalbook.TransitionInput{GoalID: fx.codingGoal.ID, Reason: "暂停验证"}); err != nil {
			t.Fatal(err)
		}
		assertAllOpsDenied(t, "goal_paused", clients)

		rt.Authorizer().Revoke()
		assertAllOpsDenied(t, "auth_revoked", clients)
	})

	// 子场景 5：资源包生效修订变更（package revision 1 -> 2）导致旧绑定立即失效。
	t.Run("package_revision_drift", func(t *testing.T) {
		fx := newFixture(t)
		tok := genToken(t)
		rt, err := suitemcp.Open(ctx, suitemcp.Config{
			WorkspaceDir: fx.wsDir,
			StateDir:     fx.stateDir,
			GoalID:       fx.codingGoal.ID,
			Token:        tok,
			Logger:       discardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rt.Close() }()
		clients := connectBothTransports(t, ctx, rt, tok)

		// 管理端向同一资源库导入 teda.coding 修订 2 并切换生效修订。
		resSvc, err := resource.Open(resource.Config{RootDir: suitemcp.BuiltinsDir(fx.stateDir)})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resSvc.Close() }()
		v2FS := fstest.MapFS{
			"resource.yaml": &fstest.MapFile{Data: []byte("id: teda.coding\nrevision: 2\ntitle: 编码修订2\nsummary: 升级包修订测试\ndocument: coding.md\n")},
			"coding.md":     &fstest.MapFile{Data: []byte("# 编码修订 2\n")},
		}
		admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: fx.wsID}
		if _, err := resSvc.ImportFromFS(ctx, admin, resource.ImportRequest{
			Source:         builtins.SourceBuiltin,
			IdempotencyKey: "test-coding-rev2",
			Activate:       true,
		}, v2FS, "."); err != nil {
			t.Fatalf("导入编码修订 2 失败: %v", err)
		}

		assertAllOpsDenied(t, "package_revision_drift", clients)
	})

	// 子场景 6：极简只读绑定文件（仅提供 workspace 与 goal_id）配合显式 InvocationID/StoreID，切目标或篡改作用域即失效。
	t.Run("minimal_binding_file_and_scope_drift", func(t *testing.T) {
		fx := newFixture(t)
		tok := genToken(t)
		bindPath := filepath.Join(t.TempDir(), "minimal.json")
		writeBindingFile(t, bindPath, suitemcp.ActiveBinding{
			Workspace: fx.wsDir,
			GoalID:    fx.codingGoal.ID,
		})
		rt, err := suitemcp.Open(ctx, suitemcp.Config{
			WorkspaceDir: fx.wsDir,
			StateDir:     fx.stateDir,
			BindingFile:  bindPath,
			InvocationID: "inv-min-1",
			StoreID:      "store-main",
			Token:        tok,
			Logger:       discardLogger(),
		})
		if err != nil {
			t.Fatalf("极简绑定文件打开失败: %v", err)
		}
		defer func() { _ = rt.Close() }()
		clients := connectBothTransports(t, ctx, rt, tok)

		// 正常查询应通过。
		res, err := clients.stdioSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      suitemcp.ToolCodingWorkflow,
			Arguments: map[string]any{"phase": "verify"},
		})
		if err != nil || res.IsError {
			t.Fatalf("极简绑定文件正常调用失败: err=%v res=%+v", err, res)
		}
		// 文件内突然写入不同 store_id -> 立刻失效关闭。
		writeBindingFile(t, bindPath, suitemcp.ActiveBinding{
			Workspace: fx.wsDir,
			GoalID:    fx.codingGoal.ID,
			StoreID:   "store-other",
		})
		assertAllOpsDenied(t, "minimal_scope_drift", clients)
	})
}

func TestUnboundAskUserPreservesOriginalBehavior(t *testing.T) {
	ctx := context.Background()
	resSvc, err := resource.Open(resource.Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resSvc.Close() }()

	disp, err := resourceapi.NewDispatcher(resourceapi.Config{
		Resources: resSvc,
		Logger:    discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := disp.AskUser(ctx, resourceapi.Binding{
		SubjectID: "plain-reader",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws-plain"},
		GoalID:    "g-plain",
	}, resourceapi.AskUserInput{
		Question:      "请问需要兼容哪个浏览器版本？",
		MissingFields: []string{"browser"},
	})
	if err != nil {
		t.Fatalf("无绑定 AskUser 失败: %v", err)
	}
	if out.Status != "needs_clarification" || out.QuestionID != "" || out.GoalRevision != 0 || out.GoalID != "g-plain" {
		t.Fatalf("无绑定 AskUser 原行为被破坏: %+v", out)
	}
}
