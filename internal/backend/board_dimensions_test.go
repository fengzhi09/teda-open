package backend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"teda/internal/uiprotocol"
)

func TestBoardLegacyGoalbookDataWithoutDimensionsCompatible(t *testing.T) {
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	q8Dir := t.TempDir()
	t.Setenv("TEDA_LOCALRECALL_DIR", q8Dir)
	ctx := context.Background()

	// 先启动再定位真实 workspaceID 目录并写入旧格式 goalbook.json。
	svc0, _, _ := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	wsID := svc0.boardWorkspaceID()
	svc0.Close()

	gbDir := filepath.Join(stateDir, wsID)
	if err := os.MkdirAll(gbDir, 0o700); err != nil {
		t.Fatalf("mkdir gbDir: %v", err)
	}
	legacy := map[string]any{
		"schema_version": 1,
		"store_seq":      2,
		"topics": map[string]any{
			"top_old": map[string]any{
				"id":         "top_old",
				"revision":   1,
				"title":      "旧议题",
				"created_at": "2026-12-01T00:00:00Z",
				"updated_at": "2026-12-01T00:00:00Z",
			},
		},
		"goals": map[string]any{
			"goal_old": map[string]any{
				"id":            "goal_old",
				"topic_id":      "top_old",
				"revision":      2,
				"spec_revision": 2,
				"title":         "修改 stock.js 代码补丁",
				"objective":     "只改源码文件并运行隔离测试",
				"status":        "active",
				"suite": map[string]any{
					"suite_id":       uiprotocol.SuiteCodingID,
					"suite_revision": uiprotocol.SuiteCodingRevision,
					"name":           "预置编码套件",
				},
				"created_at": "2026-12-01T00:00:00Z",
				"updated_at": "2026-12-01T00:00:00Z",
			},
		},
		"commands": map[string]any{},
	}
	raw, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gbDir, "goalbook.json"), raw, 0o600); err != nil {
		t.Fatalf("write legacy goalbook.json: %v", err)
	}

	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	setBoardSuggestHook(t, svc, &boardSuggestHook{localRecallDir: q8Dir})

	out, err := cli.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: "goal_old", SuggestSuites: true})
	if err != nil || len(out.Goals) != 1 {
		t.Fatalf("读取旧版 goalbook 失败：out=%+v err=%v", out, err)
	}
	if out.Goals[0].Suite == nil || out.Goals[0].Suite.Dimensions != nil || out.Goals[0].Suite.SelectionReason != "" {
		t.Fatalf("旧版绑定不应伪造维度或理由：%+v", out.Goals[0].Suite)
	}
	if out.Suggestion == nil || out.Suggestion.Recommended != uiprotocol.SuiteCodingID || out.Suggestion.Dimensions != nil {
		t.Fatalf("旧版无维度目标重算应退回文本补查：%+v", out.Suggestion)
	}
}
