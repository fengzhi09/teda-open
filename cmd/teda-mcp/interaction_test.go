package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/interactionbridge"
	"teda/internal/resourceapi"
)

const cliNativeBackendToken = "cli-native-tok-123456"

func TestInteractionMCP_CLI_GuardsAndCredentialSeparation(t *testing.T) {
	wsDir, stateDir, _, codingGoal, _ := setupGoalFixture(t)
	tok := testToken(t)
	t.Setenv(resourceapi.DefaultTokenEnv, tok)
	t.Setenv(interactionbridge.DefaultTokenEnv, "cli-bridge-tok-"+testToken(t))

	dummyConn := filepath.Join(t.TempDir(), "bridge.json")
	if err := interactionbridge.WriteConnectionFile(dummyConn, interactionbridge.ConnectionFile{
		URL:               "http://127.0.0.1:18787",
		BackendInstanceID: "b-dummy",
		WorkspaceID:       "ws-dummy",
		LeaseID:           "imcp-dummy",
		TokenEnv:          interactionbridge.DefaultTokenEnv,
		GoalID:            codingGoal.ID,
		GoalRevision:      codingGoal.Revision,
		Subject:           "local-user:ws-dummy",
		RunID:             "run-1",
		StepID:            "step-1",
		AllowPropose:      true,
		AllowReceipt:      true,
	}); err != nil {
		t.Fatal(err)
	}

	rootDir := t.TempDir()
	cases := []struct {
		name string
		args []string
	}{
		{"普通 reader 独立资源模式禁止启用受控动作桥接", []string{"--root", rootDir, "--role", "reader", "--interaction-connection", dummyConn}},
		{"admin 独立资源模式禁止启用受控动作桥接", []string{"--root", rootDir, "--role", "admin", "--interaction-connection", dummyConn}},
		{"独立资源模式禁止仅传 interaction-token-env", []string{"--root", rootDir, "--interaction-token-env", interactionbridge.DefaultTokenEnv}},
		{"目标模式禁止单传 interaction-token-env", []string{"--workspace-dir", wsDir, "--state-dir", stateDir, "--goal", codingGoal.ID, "--interaction-token-env", interactionbridge.DefaultTokenEnv}},
		{"禁止复用模型 MCP 令牌环境变量作为桥接令牌", []string{"--workspace-dir", wsDir, "--state-dir", stateDir, "--goal", codingGoal.ID, "--interaction-connection", dummyConn, "--interaction-token-env", resourceapi.DefaultTokenEnv}},
		{"禁止将 TEDA_BACKEND_TOKEN 用作桥接令牌", []string{"--workspace-dir", wsDir, "--state-dir", stateDir, "--goal", codingGoal.ID, "--interaction-connection", dummyConn, "--interaction-token-env", interactionbridge.BackendNativeTokenEnv}},
		{"禁止将 TEDA_BACKEND_TOKEN 用作模型 MCP 令牌", []string{"--workspace-dir", wsDir, "--state-dir", stateDir, "--goal", codingGoal.ID, "--token-env", interactionbridge.BackendNativeTokenEnv, "--interaction-connection", dummyConn}},
	}
	for _, tc := range cases {
		for _, sub := range []string{"serve", "stdio"} {
			t.Run(sub+"/"+tc.name, func(t *testing.T) {
				full := append([]string{sub}, tc.args...)
				if err := run(full); err == nil {
					t.Fatalf("期望拒绝非法参数组合 %v", full)
				}
			})
		}
	}

	// 放宽桥接连接文件权限至 0644 -> 必须拒绝启动。
	wideConn := filepath.Join(t.TempDir(), "wide-bridge.json")
	raw, err := os.ReadFile(dummyConn)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wideConn, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wideConn, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"stdio", "--workspace-dir", wsDir, "--state-dir", stateDir, "--goal", codingGoal.ID, "--interaction-connection", wideConn}); err == nil {
		t.Fatal("0644 权限桥接连接文件必须拒绝启动")
	}

	// 原生 connection.json 直接传给 --interaction-connection -> 必须因严格解码拒绝。
	nativeConn := filepath.Join(t.TempDir(), "connection.json")
	if err := interactionbridge.WritePrivateJSONFile(nativeConn, interactionbridge.NativeConnection{
		URL:               "http://127.0.0.1:18787",
		Token:             cliNativeBackendToken,
		BackendInstanceID: "b-dummy",
	}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"stdio", "--workspace-dir", wsDir, "--state-dir", stateDir, "--goal", codingGoal.ID, "--interaction-connection", nativeConn}); err == nil {
		t.Fatal("直接将后台原生 connection.json 传入 --interaction-connection 必须被拒绝")
	}

	// 普通 reader 与 admin 独立资源模式正常运行时，绝不暴露任何 teda_interaction_* 工具。
	for _, role := range []string{"reader", "admin"} {
		rt, err := buildRuntime(commonFlags{
			root:      rootDir,
			tokenEnv:  resourceapi.DefaultTokenEnv,
			subject:   "subj-" + role,
			role:      role,
			workspace: "default",
		}, true)
		if err != nil {
			t.Fatalf("独立资源模式(%s)构建失败: %v", role, err)
		}
		srv, err := rt.stdioServer()
		if err != nil {
			rt.cleanup()
			t.Fatalf("独立资源模式(%s)构造 stdio 失败: %v", role, err)
		}
		t1, t2 := mcp.NewInMemoryTransports()
		runCtx, runCancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- srv.Run(runCtx, t1) }()
		cli := mcp.NewClient(&mcp.Implementation{Name: "role-check-" + role, Version: "0.1.0"}, nil)
		sess, err := cli.Connect(runCtx, t2, nil)
		if err != nil {
			runCancel()
			<-done
			rt.cleanup()
			t.Fatalf("独立资源模式(%s)连接失败: %v", role, err)
		}
		tl, err := sess.ListTools(runCtx, nil)
		_ = sess.Close()
		runCancel()
		<-done
		rt.cleanup()
		if err != nil {
			t.Fatalf("独立资源模式(%s) ListTools 失败: %v", role, err)
		}
		for _, tool := range tl.Tools {
			if strings.HasPrefix(tool.Name, "teda_interaction_") {
				t.Fatalf("独立资源模式(%s)不得因资源访问获得受控动作工具 %s", role, tool.Name)
			}
		}
	}
}
