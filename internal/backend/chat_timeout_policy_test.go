package backend

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBackendChatTurnTimeoutConfigPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	ws := filepath.Join(home, "repo")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	budgetPath := filepath.Join(t.TempDir(), "budget.json")

	// 1. 默认 ChatTurnTimeout 为 0（无 5 分钟隐式硬截断）。
	svcDefault, err := New(Config{
		Workspace:          ws,
		Token:              chatTestToken,
		StateDir:           t.TempDir(),
		BudgetSettingsPath: budgetPath,
		ChatGoalAdviser:    true,
	})
	if err != nil {
		t.Fatalf("New default failed: %v", err)
	}
	t.Cleanup(svcDefault.Close)
	if got := svcDefault.chat.TurnTimeout(); got != 0 {
		t.Fatalf("默认聊天单轮时限必须为 0，got=%s", got)
	}

	// 2. 负数时限必须拒绝。
	if _, err := New(Config{
		Workspace:          ws,
		Token:              chatTestToken,
		StateDir:           t.TempDir(),
		BudgetSettingsPath: budgetPath,
		ChatTurnTimeout:    -time.Second,
	}); err == nil {
		t.Fatal("负数 ChatTurnTimeout 必须被拒绝")
	}

	// 3. 显式正数时限透传至 conversation.Owner。
	svcExplicit, err := New(Config{
		Workspace:          ws,
		Token:              chatTestToken,
		StateDir:           t.TempDir(),
		BudgetSettingsPath: budgetPath,
		ChatGoalAdviser:    true,
		ChatTurnTimeout:    45 * time.Second,
	})
	if err != nil {
		t.Fatalf("New explicit failed: %v", err)
	}
	t.Cleanup(svcExplicit.Close)
	if got := svcExplicit.chat.TurnTimeout(); got != 45*time.Second {
		t.Fatalf("显式 ChatTurnTimeout 未透传：got=%s want=45s", got)
	}
}
