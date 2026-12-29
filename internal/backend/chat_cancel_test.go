package backend

import (
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

// chatWaitStage 轮询 ui.chat.get，直到快照满足 done。
func chatWaitStage(t *testing.T, s chatServer, get uiprotocol.ChatGetArgs, done func(uiprotocol.ChatOut) bool) uiprotocol.ChatOut {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		out := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatGet, get)
		if done(out) {
			return out
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("对话未在限定时间内到达预期状态")
	return uiprotocol.ChatOut{}
}
