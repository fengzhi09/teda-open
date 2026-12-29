package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/backend"
	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func startOpenedBackend(t *testing.T, cfgPath, stateDir string) (*l2config.Opened, *backend.Service, *uiclient.Client) {
	t.Helper()
	cfg, err := l2config.Load(cfgPath)
	if err != nil {
		t.Fatalf("l2config.Load: %v", err)
	}
	opened, err := l2config.Open(cfg)
	if err != nil {
		t.Fatalf("l2config.Open: %v", err)
	}
	bCfg := backendConfigFromOpened(opened, "cmd-test-token-1234", nil, nil)
	bCfg.StateDir = stateDir
	bCfg.BudgetSettingsPath = filepath.Join(stateDir, "budget.json")
	svc, err := backend.New(bCfg)
	if err != nil {
		_ = opened.Close(context.Background())
		t.Fatalf("backend.New: %v", err)
	}
	srv := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: bCfg.Token, InstanceID: svc.InstanceID()})
	if err != nil {
		srv.Close()
		svc.Close()
		_ = opened.Close(context.Background())
		t.Fatalf("uiclient.New: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		svc.Close()
		_ = opened.Close(context.Background())
	})
	return opened, svc, cli
}

func TestBackendConfigFromOpenedZeroCodingProjectsCustomerServiceBoard(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := filepath.Join(t.TempDir(), "cs-only")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := l2config.Init(l2config.InitOptions{Isolation: l2config.IsolationDocker, Base: base, WorkspaceLabel: "纯客服空间", Profiles: []string{"mcode"}})
	if err != nil {
		t.Fatalf("Init zero projects: %v", err)
	}
	_, _, cli := startOpenedBackend(t, res.ConfigPath, t.TempDir())
	ctx := context.Background()
	tp, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{CommandID: "cs-t", Action: uiprotocol.BoardActionCreateTopic, Title: "客服咨询"})
	if err != nil {
		t.Fatal(err)
	}
	gl, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cs-g", Action: uiprotocol.BoardActionCreateGoal, TopicID: tp.Topics[0].ID,
		Title: "推荐外套", SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
	})
	if err != nil || len(gl.Goals) != 1 || gl.Goals[0].Suite == nil || gl.Goals[0].Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		t.Fatalf("无工程配置应能正常创建客服目标：%+v err=%v", gl, err)
	}
}

func TestRunInitEmptyHomeWithDemo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	root := t.TempDir()
	base := filepath.Join(root, "control")
	demo := filepath.Join(root, "demo")
	if err := runInit([]string{"--isolation", "docker", "--base", base, "--demo", demo}); err != nil {
		t.Fatalf("empty HOME runInit --base --demo failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "config.yaml")); err != nil {
		t.Fatalf("config.yaml missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(demo, "stock.js")); err != nil {
		t.Fatalf("demo stock.js missing: %v", err)
	}
}

func TestServeChatTurnTimeoutFlagPolicy(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("TEDA_BACKEND_TOKEN", "cmd-timeout-token-01")
	if err := run([]string{"serve", "--workspace", ws, "--chat-turn-timeout", "-1s"}); err == nil || !strings.Contains(err.Error(), "--chat-turn-timeout") {
		t.Fatalf("负数 --chat-turn-timeout 必须被拒绝：err=%v", err)
	}
	cfg := backendConfigForWorkspace(ws, nil, nil, nil, "cmd-timeout-token-01", nil)
	if cfg.ChatTurnTimeout != 0 {
		t.Fatalf("默认工作区后台 ChatTurnTimeout 必须为 0，got=%s", cfg.ChatTurnTimeout)
	}
}

func TestRunInitRequiresBoxLiteRegistrationByDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("TEDA_BOXLITE_REGISTRATION", "")
	base := filepath.Join(t.TempDir(), "new-backend")
	err := runInit([]string{"--base", base, "--profile", "codex"})
	if err == nil || !strings.Contains(err.Error(), "缺少 BoxLite 运行登记") {
		t.Fatalf("default init did not report BoxLite registration gap: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("failed preflight wrote a configuration: %v", err)
	}
}
