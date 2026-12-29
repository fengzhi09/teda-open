package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func newBoardTestServer(t *testing.T, wsDir, stateDir string, starter BoardWorkStarter, logBuf *bytes.Buffer) (*Service, *httptest.Server, *uiclient.Client) {
	t.Helper()
	const token = "board-test-token-123"
	var logger *slog.Logger
	if logBuf != nil {
		logger = slog.New(slog.NewTextHandler(logBuf, nil))
	}
	svc, err := New(Config{
		Workspace:        wsDir,
		Token:            token,
		StateDir:         stateDir,
		Logger:           logger,
		BoardWorkStarter: starter,
	})
	if err != nil {
		t.Fatalf("New service: %v", err)
	}
	srv := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{
		URL:        srv.URL,
		Token:      token,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		srv.Close()
		svc.Close()
		t.Fatalf("New client: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		svc.Close()
	})
	return svc, srv, cli
}

func TestBoardQuestionsSecretAndWorkspaceIsolation(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()
	stateDir := t.TempDir()
	ctx := context.Background()
	var logBuf bytes.Buffer

	svcA, _, cliA := newBoardTestServer(t, wsA, stateDir, nil, &logBuf)
	_, _, cliB := newBoardTestServer(t, wsB, stateDir, nil, nil)

	// 在工作区 A 建议题与目标。
	outA, err := cliA.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "a-t1",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "A 店售前接待",
	})
	if err != nil {
		t.Fatalf("create topic A: %v", err)
	}
	outA, err = cliA.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:     "a-g1",
		Action:        uiprotocol.BoardActionCreateGoal,
		TopicID:       outA.Topics[0].ID,
		Title:         "通勤裙推荐",
		SuiteID:       uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
	})
	if err != nil {
		t.Fatalf("create goal A: %v", err)
	}
	goalID := outA.Goals[0].ID

	// 工作区 B 看不到工作区 A 的数据。
	outB, err := cliB.BoardGet(ctx, uiprotocol.BoardGetArgs{})
	if err != nil {
		t.Fatalf("board get B: %v", err)
	}
	if len(outB.Topics) != 0 || len(outB.Goals) != 0 {
		t.Fatalf("workspace isolation broken: B saw %+v", outB)
	}

	// 普通单选提问与答复。
	outA, err = cliA.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:    "a-ask-single",
		Action:       uiprotocol.BoardActionAskQuestion,
		GoalID:       goalID,
		QuestionKind: string(goalbook.QuestionSingle),
		Prompt:       "请选择预算档位",
		Options: []uiprotocol.BoardOption{
			{ID: "le300", Label: "300 元以内"},
			{ID: "gt300", Label: "300 元以上"},
		},
	})
	if err != nil || outA.Goals[0].PendingQuestion == nil {
		t.Fatalf("ask single: out=%+v err=%v", outA, err)
	}
	qID := outA.Goals[0].PendingQuestion.ID
	outA, err = cliA.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:   "a-ans-single",
		Action:      uiprotocol.BoardActionAnswerQuestion,
		GoalID:      goalID,
		QuestionID:  qID,
		SelectedIDs: []string{"le300"},
	})
	if err != nil || outA.Goals[0].PendingQuestion != nil {
		t.Fatalf("answer single: out=%+v err=%v", outA, err)
	}

	// HTTP 严禁发起 secret 提问。
	if _, err := cliA.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:    "a-ask-secret-forged",
		Action:       uiprotocol.BoardActionAskQuestion,
		GoalID:       goalID,
		QuestionKind: string(goalbook.QuestionSecret),
		Prompt:       "请输入密码",
	}); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeAccessDenied) {
		t.Fatalf("expected AccessDenied on HTTP secret ask, got %v", err)
	}

	// 受信宿主注册回调并发起 secret 提问，HTTP 提交原值只进入回调，不落盘不记日志不回显。
	const syntheticSecret = "SYNTHETIC-SECRET-MARKER-998877"
	var delivered string
	if err := svcA.RegisterBoardSecretSink("shop-auth", func(_ context.Context, d goalbook.SecretDelivery) (goalbook.SecretSinkResult, error) {
		delivered = d.Value
		return goalbook.SecretSinkResult{RefID: "ref-ok"}, nil
	}); err != nil {
		t.Fatalf("register secret sink: %v", err)
	}
	secGoal, _, err := svcA.AskBoardSecret(goalbook.AskInput{
		CommandMeta: goalbook.CommandMeta{
			CommandID: "host-ask-secret",
		},
		GoalID: goalID,
		QuestionSpec: goalbook.QuestionSpec{
			Kind:   goalbook.QuestionSecret,
			Prompt: "请输入店铺只读令牌",
			Secret: &goalbook.SecretSpec{
				Kind:            goalbook.SecretAuthKey,
				SinkID:          "shop-auth",
				ReceiverService: "shop-adapter",
				Purpose:         "读取本店库存",
				TTLSeconds:      300,
			},
		},
	})
	if err != nil || secGoal.PendingQuestion == nil {
		t.Fatalf("AskBoardSecret: goal=%+v err=%v", secGoal, err)
	}
	ansOut, err := cliA.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:   "a-ans-secret",
		Action:      uiprotocol.BoardActionAnswerQuestion,
		GoalID:      goalID,
		QuestionID:  secGoal.PendingQuestion.ID,
		SecretValue: syntheticSecret,
	})
	if err != nil {
		t.Fatalf("answer secret: %v", err)
	}
	if delivered != syntheticSecret {
		t.Fatalf("expected secret sink to receive secret, got %q", delivered)
	}
	rawOut, _ := json.Marshal(ansOut)
	if strings.Contains(string(rawOut), syntheticSecret) {
		t.Fatalf("secret leaked in HTTP response")
	}
	if strings.Contains(logBuf.String(), syntheticSecret) {
		t.Fatalf("secret leaked in logs")
	}
	stateFile := filepath.Join(stateDir, svcA.boardWorkspaceID(), "goalbook.json")
	diskBytes, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if strings.Contains(string(diskBytes), syntheticSecret) {
		t.Fatalf("secret leaked on disk")
	}
}

type stubBoardStarter struct {
	calls int
	last  BoardWorkRequest
}

func (s *stubBoardStarter) Start(_ context.Context, req BoardWorkRequest) (string, error) {
	s.calls++
	s.last = req
	return "已转交合成执行器", nil
}

func assertDirContainsNoMarker(t *testing.T, root string, markers ...string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(raw)
		for _, m := range markers {
			if m != "" && strings.Contains(text, m) {
				t.Fatalf("磁盘文件 %s 泄漏合成标记", filepath.Base(path))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk state dir: %v", err)
	}
}
