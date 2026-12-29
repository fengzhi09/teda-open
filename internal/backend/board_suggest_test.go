package backend

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/decision"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	testValenProvider = "valen"
	testValenModel    = "Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73"
)

func setBoardSuggestHook(t *testing.T, svc *Service, h *boardSuggestHook) {
	t.Helper()
	boardSuggestHooks.mu.Lock()
	boardSuggestHooks.m[svc.InstanceID()] = h
	boardSuggestHooks.mu.Unlock()
	t.Cleanup(func() {
		boardSuggestHooks.mu.Lock()
		delete(boardSuggestHooks.m, svc.InstanceID())
		boardSuggestHooks.mu.Unlock()
	})
}

func setupSuggestBoard(t *testing.T, decFn func(context.Context, decision.Input) (decision.Result, error)) (*Service, *uiclient.Client, *stubDecisionEngine, string, string) {
	t.Helper()
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	q8Dir := t.TempDir()
	t.Setenv("TEDA_LOCALRECALL_DIR", q8Dir)

	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	if decFn == nil {
		decFn = func(context.Context, decision.Input) (decision.Result, error) {
			return decision.Result{}, decision.ErrUnavailable
		}
	}
	stub := &stubDecisionEngine{proposeFn: decFn}
	svc.decisionTestCaller = stub
	setBoardSuggestHook(t, svc, &boardSuggestHook{localRecallDir: q8Dir})
	return svc, cli, stub, wsDir, stateDir
}

func createTestTopicAndGoal(t *testing.T, cli *uiclient.Client, cmdPrefix, title, objective string, constraints []string) (string, string, uint64) {
	t.Helper()
	ctx := context.Background()
	tOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: cmdPrefix + "-topic",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "推荐测试议题-" + cmdPrefix,
	})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	topicID := tOut.Receipt.TargetID
	gOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:   cmdPrefix + "-goal",
		Action:      uiprotocol.BoardActionCreateGoal,
		TopicID:     topicID,
		Title:       title,
		Objective:   objective,
		Constraints: constraints,
	})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	return topicID, gOut.Receipt.TargetID, gOut.Receipt.Revision
}

func assertNoInternalSuggestionLeaks(t *testing.T, out uiprotocol.BoardOut, wsDir, stateDir string) {
	t.Helper()
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal BoardOut: %v", err)
	}
	text := string(raw)
	for _, forbidden := range []string{"suite:teda/coding", "suite:teda/customer-service", wsDir, stateDir} {
		if forbidden != "" && strings.Contains(text, forbidden) {
			t.Fatalf("BoardOut 泄漏内部标识或路径 %q：%s", forbidden, text)
		}
	}
}

func TestBoardSuggestSuitesDisabledByDefaultAndInvalidDims(t *testing.T) {
	_, cli, decStub, wsDir, stateDir := setupSuggestBoard(t, nil)
	ctx := context.Background()

	_, goalID, _ := createTestTopicAndGoal(t, cli, "def", "修改 stock.js 补丁", "修复库存显示", nil)

	// 1. 默认 SuggestSuites=false 不启用推荐，也不打开 builtins-resources。
	plain, err := cli.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil {
		t.Fatalf("plain BoardGet: %v", err)
	}
	if plain.Suggestion != nil {
		t.Fatalf("SuggestSuites=false 不应返回 Suggestion：%+v", plain.Suggestion)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "builtins-resources")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("未启用推荐时不应初始化 builtins-resources")
	}

	// 2. SuggestSuites=true 但缺少或无效 GoalID 不启用推荐。
	emptyGoal, err := cli.BoardGet(ctx, uiprotocol.BoardGetArgs{SuggestSuites: true})
	if err != nil || emptyGoal.Suggestion != nil {
		t.Fatalf("无 GoalID 不应启用推荐：sug=%+v err=%v", emptyGoal.Suggestion, err)
	}
	missingGoal, err := cli.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: "goal_not_exist", SuggestSuites: true})
	if err != nil || missingGoal.Suggestion != nil {
		t.Fatalf("无效 GoalID 不应启用推荐：sug=%+v err=%v", missingGoal.Suggestion, err)
	}

	// 3. 显式维度必须使用词表精确 ID，拒绝未知值、别名、大小写变体与跨维度值。
	badCases := []struct {
		name        string
		deliverable string
		intent      string
	}{
		{"unknown_deliverable", "magic_box", ""},
		{"alias_deliverable", "补丁", ""},
		{"upper_deliverable", "CODE_PATCH", ""},
		{"cross_dim_deliverable", "modify_code", ""},
		{"unknown_intent", "", "book_flight"},
		{"alias_intent", "", "改代码"},
		{"cross_dim_intent", "", "code_patch"},
	}
	for _, tc := range badCases {
		_, err := cli.BoardGet(ctx, uiprotocol.BoardGetArgs{
			GoalID:        goalID,
			SuggestSuites: true,
			Deliverable:   tc.deliverable,
			Intent:        tc.intent,
		})
		if err == nil || !strings.Contains(err.Error(), uiprotocol.CodeInvalidArgument) {
			t.Fatalf("用例 %s 应返回 InvalidArgument，实际：%v", tc.name, err)
		}
	}

	calls, _, _, _, _ := decStub.stats()
	if calls != 0 {
		t.Fatalf("无效参数和未启用场景不得调用 通用决策模型，实际调用 %d 次", calls)
	}
	assertNoInternalSuggestionLeaks(t, plain, wsDir, stateDir)
}
