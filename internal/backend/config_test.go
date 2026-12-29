package backend

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"teda/internal/conversation"
)

func TestChatOwnerAlwaysReadOnlyWithoutLegacyLocalWork(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("XDG_DATA_HOME", filepath.Join(fakeHome, "data"))
	ws := filepath.Join(fakeHome, "repo")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	budgetPath := filepath.Join(t.TempDir(), "budget.json")

	svcDefault, err := New(Config{Workspace: ws, Token: chatTestToken, StateDir: t.TempDir(), BudgetSettingsPath: budgetPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svcDefault.Close)
	if svcDefault.chat == nil || svcDefault.chat.TurnTimeout() != 0 {
		t.Fatalf("默认聊天 Owner 应就绪且无默认硬时限：chat=%v", svcDefault.chat)
	}
	if _, err := svcDefault.chat.SendWithOptions("mcode", "", "legacy-offer", "按方案开始", conversation.SendOptions{OfferID: "offer-1"}); !errors.Is(err, conversation.ErrOffer) {
		t.Fatalf("聊天入口必须无条件拒绝旧 OfferID：got=%v", err)
	}
}
