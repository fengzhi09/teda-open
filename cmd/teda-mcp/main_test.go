package main

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resourceapi"
	"teda/internal/suitemcp"
)

func testToken(t *testing.T) string {
	t.Helper()
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	return "cli-tok-" + hex.EncodeToString(buf[:])
}

func setupGoalFixture(t *testing.T) (wsDir, stateDir string, st *goalbook.Store, codingGoal, presaleGoal goalbook.Goal) {
	t.Helper()
	base := t.TempDir()
	wsDir = filepath.Join(base, "ws")
	stateDir = filepath.Join(base, "state")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsID, err := suitemcp.WorkspaceID(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err = goalbook.OpenWorkspace(stateDir, wsID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "CLI 真实双通道测试"})
	if err != nil {
		t.Fatal(err)
	}
	codingGoal, _, err = st.CreateGoal(goalbook.CreateGoalInput{
		ID:      "g-code",
		TopicID: topic.ID,
		Title:   "库存低水位提示",
		Suite:   &goalbook.SuiteBinding{SuiteID: builtins.SuiteCodingID, SuiteRevision: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	presaleGoal, _, err = st.CreateGoal(goalbook.CreateGoalInput{
		ID:      "g-cs",
		TopicID: topic.ID,
		Title:   "通勤裙预算澄清与草稿",
		Suite:   &goalbook.SuiteBinding{SuiteID: builtins.SuiteCustomerServiceID, SuiteRevision: "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return wsDir, stateDir, st, codingGoal, presaleGoal
}

func TestGoalModeCLI_RejectsPrivilegeEscalationAndInvalidFlags(t *testing.T) {
	wsDir, stateDir, _, codingGoal, _ := setupGoalFixture(t)
	tok := testToken(t)
	t.Setenv(resourceapi.DefaultTokenEnv, tok)

	baseArgs := []string{
		"--workspace-dir", wsDir,
		"--state-dir", stateDir,
		"--goal", codingGoal.ID,
	}

	cases := []struct {
		name  string
		extra []string
	}{
		{"禁止开启 admin 角色", []string{"--role", "admin"}},
		{"禁止 tokens-file", []string{"--tokens-file", "/tmp/unused.json"}},
		{"禁止 import-alias", []string{"--import-alias", "a=b:/tmp"}},
		{"禁止混用 root", []string{"--root", t.TempDir()}},
		{"禁止开放 readonly-dir", []string{"--readonly-dir", wsDir}},
		{"禁止放宽 allowed-packages", []string{"--allowed-packages", "builtin/teda.customer-service"}},
	}
	for _, tc := range cases {
		for _, sub := range []string{"serve", "stdio"} {
			t.Run(sub+"/"+tc.name, func(t *testing.T) {
				args := append([]string{sub}, baseArgs...)
				args = append(args, tc.extra...)
				if err := run(args); err == nil {
					t.Fatalf("期望拒绝非法目标模式参数 %v", args)
				}
			})
		}
	}

	// 缺少 token 环境变量时，serve 与 stdio 均拒绝启动。
	t.Setenv("TEDA_EMPTY_TEST_TOKEN", "")
	for _, sub := range []string{"serve", "stdio"} {
		args := append([]string{sub, "--token-env", "TEDA_EMPTY_TEST_TOKEN"}, baseArgs...)
		if err := run(args); err == nil {
			t.Fatalf("%s 缺少令牌环境变量时应拒绝启动", sub)
		}
	}
}

func TestGoalModeCLI_PersonVerifyBindingFailClosed(t *testing.T) {
	wsDir, stateDir, _, codingGoal, _ := setupGoalFixture(t)
	tok := testToken(t)
	t.Setenv(resourceapi.DefaultTokenEnv, tok)
	base := []string{"stdio", "--workspace-dir", wsDir, "--state-dir", stateDir, "--goal", codingGoal.ID}

	// 本人验证与项目文件网关冲突时直接拒绝。
	conflict := append(append([]string{}, base...), "--person-verify-config", filepath.Join(t.TempDir(), "missing.json"),
		"--person-verify-state", filepath.Join(t.TempDir(), "pv"), "--project-file-policy", "policy", "--project-file-state", "state")
	if err := run(conflict); err == nil {
		t.Fatal("本人验证与项目文件网关同时启用时应拒绝")
	}

	// 权威配置缺失或不可信时拒绝启动，不默认生成目标绑定。
	missing := append(append([]string{}, base...), "--person-verify-config", filepath.Join(t.TempDir(), "missing.json"),
		"--person-verify-state", filepath.Join(t.TempDir(), "pv"))
	if err := run(missing); err == nil {
		t.Fatal("缺失受信本人验证绑定时应拒绝启动")
	}
}
