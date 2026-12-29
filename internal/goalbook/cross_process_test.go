package goalbook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

const (
	crossDirEnv   = "TEDA_GOALBOOK_CROSS_DIR"
	crossTagEnv   = "TEDA_GOALBOOK_CROSS_TAG"
	crossCountEnv = "TEDA_GOALBOOK_CROSS_COUNT"
)

// TestCrossProcessWorkerHelper 供独立 OS 子进程调用，仅在设置环境变量时执行。
func TestCrossProcessWorkerHelper(t *testing.T) {
	dir := os.Getenv(crossDirEnv)
	if dir == "" {
		return
	}
	tag := os.Getenv(crossTagEnv)
	if tag == "" {
		tag = fmt.Sprintf("p%d", os.Getpid())
	}
	count := 30
	if raw := os.Getenv(crossCountEnv); raw != "" {
		if _, err := fmt.Sscanf(raw, "%d", &count); err != nil || count <= 0 {
			t.Fatalf("invalid %s=%q", crossCountEnv, raw)
		}
	}

	s := openStore(t, dir)
	if _, _, err := s.CreateTopic(CreateTopicInput{ID: "cross-top", Title: "T"}); err != nil && !errors.Is(err, ErrConflict) {
		t.Fatalf("create topic: %v", err)
	}
	for i := 0; i < count; i++ {
		if _, _, err := s.CreateGoal(CreateGoalInput{
			ID:      fmt.Sprintf("%s-g-%02d", tag, i),
			TopicID: "cross-top",
			Title:   "G",
		}); err != nil {
			t.Fatalf("create goal %d: %v", i, err)
		}
	}
}

// TestCrossProcessSerializesWrites 启动两个独立 OS 进程并发写入同一工作区，验证文件锁串行化且无丢写。
func TestCrossProcessSerializesWrites(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cross-ws")
	const perWorker = 30
	tags := []string{"procA", "procB"}

	var wg sync.WaitGroup
	errs := make([]error, len(tags))
	outs := make([][]byte, len(tags))

	for i, tag := range tags {
		wg.Add(1)
		go func(i int, tag string) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestCrossProcessWorkerHelper$")
			cmd.Env = append(os.Environ(),
				crossDirEnv+"="+dir,
				crossTagEnv+"="+tag,
				fmt.Sprintf("%s=%d", crossCountEnv, perWorker),
			)
			out, err := cmd.CombinedOutput()
			outs[i] = out
			errs[i] = err
		}(i, tag)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %s failed: %v\noutput:\n%s", tags[i], err, string(outs[i]))
		}
	}

	s := openStore(t, dir)
	gs, err := s.ListGoals(GoalFilter{})
	if err != nil {
		t.Fatalf("list goals: %v", err)
	}
	want := len(tags) * perWorker
	if len(gs) != want {
		t.Fatalf("want %d goals across processes, got %d", want, len(gs))
	}
}

func TestExpectedGoalRevisionSemantics(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-rs", "T")
	g := mustGoal(t, s, "goal-rs", top.ID, "G")

	asked, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?"}})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	qID := asked.PendingQuestion.ID
	qGoalRev := asked.PendingQuestion.GoalRevision

	// 仅追加备注不改变 SpecRevision，问题仍可回答
	if _, _, err := s.UpdateGoal(UpdateGoalInput{GoalID: g.ID, AppendNote: "备注"}); err != nil {
		t.Fatalf("note update: %v", err)
	}
	gg, err := s.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("get goal: %v", err)
	}
	if gg.SpecRevision != g.SpecRevision {
		t.Fatalf("note-only update must not change the spec revision")
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{
		GoalID: g.ID, QuestionID: qID, ExpectedGoalRevision: qGoalRev, Text: "是",
	}); err != nil {
		t.Fatalf("answer with the question's own bound goal revision must succeed: %v", err)
	}

	// 客户端传入更新后的 Goal Revision 而非问题绑定的 Revision 时必须被拒绝
	asked2, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?"}})
	if err != nil {
		t.Fatalf("ask 2: %v", err)
	}
	if _, _, err := s.UpdateGoal(UpdateGoalInput{GoalID: g.ID, AppendNote: "备注2"}); err != nil {
		t.Fatalf("note update 2: %v", err)
	}
	gg2, _ := s.GetGoal(g.ID)
	_, _, err = s.Answer(context.Background(), AnswerInput{
		GoalID: g.ID, QuestionID: asked2.PendingQuestion.ID, ExpectedGoalRevision: gg2.Revision, Text: "是",
	})
	if err == nil {
		t.Fatalf("answer bound to a newer goal revision must be refused as stale")
	}
}

func TestReplacePendingSupersedesOldQuestion(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-rp", "T")
	g := mustGoal(t, s, "goal-rp", top.ID, "G")

	first, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "第一问"}})
	if err != nil {
		t.Fatalf("ask 1: %v", err)
	}
	firstID := first.PendingQuestion.ID
	if _, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "第二问"}}); !errors.Is(err, ErrQuestionPending) {
		t.Fatalf("second question without replacement must fail with ErrQuestionPending, got %v", err)
	}
	second, _, err := s.Ask(AskInput{GoalID: g.ID, ReplacePending: true, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "第二问"}})
	if err != nil {
		t.Fatalf("ask 2 with replacement: %v", err)
	}
	gg, err := s.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("get goal: %v", err)
	}
	if len(gg.QuestionHistory) != 1 || gg.QuestionHistory[0].ID != firstID || gg.QuestionHistory[0].Status != QuestionSuperseded {
		t.Fatalf("old question must be kept as superseded, got %+v", gg.QuestionHistory)
	}
	if gg.PendingQuestion == nil || gg.PendingQuestion.ID != second.PendingQuestion.ID {
		t.Fatalf("new question must be pending")
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: firstID, Text: "迟到的答复"}); !errors.Is(err, ErrQuestionExpired) {
		t.Fatalf("answer to a superseded question must be refused, got %v", err)
	}
}
