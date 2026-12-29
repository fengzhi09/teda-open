package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"teda/internal/uiprotocol"
)

type revision1ChatOut struct {
	uiprotocol.Base
	ConversationRef string                 `json:"conversation_ref"`
	AgentRef        string                 `json:"agent_ref"`
	Stage           string                 `json:"stage"`
	LastCommandID   string                 `json:"last_command_id"`
	Entries         []uiprotocol.ChatEntry `json:"entries"`
	Error           string                 `json:"error,omitempty"`
}

// TestUnknownUIRevisionRejectedWithoutSideEffects 固定协商的唯一性：除缺省与 2 以外的取值、重复的头，
// 一律得到 VersionUnsupported，且不创建议题、不启动基础 Agent。
func TestUnknownUIRevisionRejectedWithoutSideEffects(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "agent-started")
	logPath := filepath.Join(t.TempDir(), "agent.log")
	t.Setenv("FAKE_MCODE_MARKER", marker)
	t.Setenv("FAKE_MCODE_LOG", logPath)
	s := newChatServer(t)
	instance := `"expected_backend_instance_id":"` + s.instance + `"`
	calls := []struct{ name, args string }{
		{uiprotocol.FuncBoardApply, `{"api_version":"1","request_id":"r-unknown-board",` + instance + `,"command_id":"cmd-unknown","action":"create_topic","title":"不得创建"}`},
		{uiprotocol.FuncChatSend, `{"api_version":"1","request_id":"r-unknown-chat","agent_ref":"mcode","command_id":"unknown-1","text":"hi",` + instance + `}`},
		{uiprotocol.FuncBudgetGet, `{"api_version":"1","request_id":"r-unknown-budget"}`},
	}
	for _, revisions := range [][]string{{"1"}, {"3"}, {"0"}, {"abc"}, {uiprotocol.UIRevisionCurrent, uiprotocol.UIRevisionCurrent}} {
		for _, call := range calls {
			status, raw := postRawRevision(t, s.url, call.name, call.args, chatTestToken, revisions...)
			if status != http.StatusBadRequest || rawProblemCode(t, raw) != uiprotocol.CodeVersionUnsupported {
				t.Fatalf("%s 带修订 %v 应被拒绝：status=%d\n%s", call.name, revisions, status, raw)
			}
		}
	}

	board, err := s.client.BoardGet(context.Background(), uiprotocol.BoardGetArgs{})
	if err != nil || len(board.Topics) != 0 {
		t.Fatalf("被拒绝的 board.apply 不得创建议题：out=%+v err=%v", board, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) || countPromptEvents(logPath) != 0 {
		t.Fatalf("被拒绝的 chat.send 不得启动基础 Agent：stat err=%v prompts=%d", err, countPromptEvents(logPath))
	}
}

// TestInProcessDispatchUsesCurrentView 固定进程内调用的默认值：上下文不带视图时按当前视图处理。
func TestInProcessDispatchUsesCurrentView(t *testing.T) {
	s := newChatServer(t)
	raw, prob, _ := s.service.Dispatch(context.Background(), uiprotocol.Request{
		FuncName: uiprotocol.FuncBudgetGet, FuncArgs: []byte(`{"api_version":"1","request_id":"r-inproc"}`),
	})
	if prob != nil {
		t.Fatalf("进程内 Dispatch 应默认当前视图：%+v", prob)
	}
	var out uiprotocol.BudgetOut
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		t.Fatalf("进程内 Dispatch 的输出不合合同：%v", err)
	}
}

func rawProblemCode(t *testing.T, raw []byte) string {
	t.Helper()
	var out uiprotocol.ErrorResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("错误响应不是合同 JSON：%v\n%s", err, raw)
	}
	return out.Error.Code
}

// TestLegacyAndUnknownUIRevisionRejectGoalsStart 固定 ui.goals.start 仅在当前视图（Teda-UI-Revision: 2）可用；
// 旧视图与未知修订头一律在任何副作用前报 VersionUnsupported，不建议题、不建目标、不派发任务。
func TestLegacyAndUnknownUIRevisionRejectGoalsStart(t *testing.T) {
	env := newRichCodingGoalsEnv(t, writeFixedMain)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli

	rawArgs := `{"api_version":"1","request_id":"r-gs-view","command_id":"cmd-gs-view-1",` +
		`"expected_backend_instance_id":"` + svc.InstanceID() + `","confirmed":true,` +
		`"topic_title":"旧视图不得创建","draft":{"title":"旧视图目标","objective":"修复库存小于 5 返回 low"},` +
		`"suite_id":"teda/coding","suite_revision":"1","profile_ref":"p-coding","workspace_ref":"ws-main","verifier_ref":"v-coding"}`

	for _, revisions := range [][]string{nil, {""}, {"1"}, {"3"}, {"abc"}, {uiprotocol.UIRevisionCurrent, uiprotocol.UIRevisionCurrent}} {
		status, respRaw := postRawRevision(t, b.ts.URL, uiprotocol.FuncGoalsStart, rawArgs, "token-0123456789", revisions...)
		if status != http.StatusBadRequest || rawProblemCode(t, respRaw) != uiprotocol.CodeVersionUnsupported {
			t.Fatalf("ui.goals.start 带修订 %v 应返回 VersionUnsupported：status=%d\n%s", revisions, status, respRaw)
		}
	}

	board := getBoardOut(t, cli)
	if len(board.Topics) != 0 || len(board.Goals) != 0 || listTasksCount(t, cli) != 0 {
		t.Fatalf("被拒绝的旧视图 ui.goals.start 不得产生任何副作用：topics=%d goals=%d tasks=%d",
			len(board.Topics), len(board.Goals), listTasksCount(t, cli))
	}
	if execs, _ := env.exec.counts(); execs != 0 {
		t.Fatalf("被拒绝的旧视图 ui.goals.start 不得触发执行器：execs=%d", execs)
	}

	// 同一份请求带上当前修订 2 后正常成功，且响应可严格解码为 GoalsStartOut。
	status, okRaw := postRawRevision(t, b.ts.URL, uiprotocol.FuncGoalsStart, rawArgs, "token-0123456789", uiprotocol.UIRevisionCurrent)
	var out uiprotocol.GoalsStartOut
	if status != http.StatusOK || uiprotocol.DecodeStrict(okRaw, &out) != nil || out.GoalID == "" || out.TaskID == "" {
		t.Fatalf("带 Teda-UI-Revision: 2 调用 ui.goals.start 应成功：status=%d\n%s", status, okRaw)
	}
}
