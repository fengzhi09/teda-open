package l2config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isolateExecutionAgentConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	xdg := filepath.Join(home, "config")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	return xdg
}

func TestExecutionAgentChoiceRejectsInvalidAndKeepsFilePrivate(t *testing.T) {
	xdg := isolateExecutionAgentConfig(t)
	proj := t.TempDir()

	for _, agent := range []string{"l3-model", "codex-acp", "claude", "claude-opus", "", "Mcode", "mcode/codex"} {
		if _, err := SaveExecutionAgentChoice(proj, agent, ExecutionAgentSourceUser); err == nil {
			t.Fatalf("非法执行器 %q 必须被拒绝", agent)
		}
	}
	if _, err := SaveExecutionAgentChoice(proj, AgentCodex, "auto"); err == nil {
		t.Fatal("非法来源必须被拒绝")
	}
	if _, err := SaveExecutionAgentChoice("", AgentCodex, ExecutionAgentSourceUser); err == nil {
		t.Fatal("空工程必须被拒绝")
	}

	if _, err := SaveExecutionAgentChoice(proj, AgentPi, ExecutionAgentSourceUser); err != nil {
		t.Fatalf("保存合法选择：%v", err)
	}
	path := filepath.Join(xdg, executionAgentDirName, executionAgentFileName)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat 偏好文件：%v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("偏好文件必须为 0600，实际 %v", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取偏好文件：%v", err)
	}
	lower := strings.ToLower(string(data))
	for _, secret := range []string{"token", "api_key", "apikey", "secret", "password", "bearer"} {
		if strings.Contains(lower, secret) {
			t.Fatalf("偏好文件不得包含凭据字段 %q：%s", secret, data)
		}
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("偏好文件必须是合法 JSON：%v", err)
	}
	if _, ok := raw["projects"]; !ok {
		t.Fatalf("偏好文件应按工程分桶：%s", data)
	}

	// 篡改为非法执行器后必须报错，不得回退成“未选择”。
	if err := os.WriteFile(path, []byte(`{"version":1,"projects":{"x":{"agent":"l3-model","source":"user","updated_at":"2026-01-01T00:00:00Z"}}}`), 0o600); err != nil {
		t.Fatalf("写入篡改文件：%v", err)
	}
	if _, ok, err := LoadExecutionAgentChoice(proj); err == nil || ok {
		t.Fatalf("篡改文件必须报错且不得回退：ok=%v err=%v", ok, err)
	}
}

func TestExecutionAgentChoiceRejectsUnsafeFiles(t *testing.T) {
	xdg := isolateExecutionAgentConfig(t)
	proj := t.TempDir()
	if _, err := SaveExecutionAgentChoice(proj, AgentCodex, ExecutionAgentSourceUser); err != nil {
		t.Fatalf("保存：%v", err)
	}
	path := filepath.Join(xdg, executionAgentDirName, executionAgentFileName)

	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatalf("chmod：%v", err)
	}
	if _, ok, err := LoadExecutionAgentChoice(proj); err == nil || ok {
		t.Fatalf("权限过宽的文件必须拒绝：ok=%v err=%v", ok, err)
	}
	_ = os.Chmod(path, 0o600)

	if err := os.WriteFile(path, []byte("not-json"), 0o600); err != nil {
		t.Fatalf("写入损坏文件：%v", err)
	}
	if _, ok, err := LoadExecutionAgentChoice(proj); err == nil || ok {
		t.Fatalf("损坏文件必须拒绝：ok=%v err=%v", ok, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("删除偏好：%v", err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing.json"), path); err != nil {
		t.Fatalf("创建符号链接：%v", err)
	}
	if _, ok, err := LoadExecutionAgentChoice(proj); err == nil || ok {
		t.Fatalf("符号链接必须拒绝：ok=%v err=%v", ok, err)
	}
}
