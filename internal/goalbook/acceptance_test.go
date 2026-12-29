package goalbook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func openStore(t *testing.T, dir string, opts ...Option) *Store {
	t.Helper()
	s, err := Open(dir, opts...)
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustTopic(t *testing.T, s *Store, id, title string) Topic {
	t.Helper()
	top, _, err := s.CreateTopic(CreateTopicInput{ID: id, Title: title})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	return top
}

func mustGoal(t *testing.T, s *Store, id, topicID, title string) Goal {
	t.Helper()
	g, _, err := s.CreateGoal(CreateGoalInput{ID: id, TopicID: topicID, Title: title})
	if err != nil {
		t.Fatalf("create goal: %v", err)
	}
	return g
}

func ptrTime(tm time.Time) *time.Time { return &tm }

func TestPersistenceIsolationAndReopen(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "ws-a")
	dirB := filepath.Join(base, "ws-b")
	sA := openStore(t, dirA)
	sB := openStore(t, dirB)

	top := mustTopic(t, sA, "top-a", "议题 A")
	mustGoal(t, sA, "goal-a", top.ID, "目标 A")

	if tops, err := sB.ListTopics(); err != nil || len(tops) != 0 {
		t.Fatalf("workspace B must not observe A topics: %v err=%v", tops, err)
	}
	if gs, err := sB.ListGoals(GoalFilter{}); err != nil || len(gs) != 0 {
		t.Fatalf("workspace B must not observe A goals: %v err=%v", gs, err)
	}

	if err := sA.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	sA2 := openStore(t, dirA)
	gs, err := sA2.ListGoals(GoalFilter{})
	if err != nil || len(gs) != 1 || gs[0].ID != "goal-a" {
		t.Fatalf("goal must survive restart: %v err=%v", gs, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dirA, "goalbook.json"))
		if err != nil {
			t.Fatalf("stat state file: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("state file perm = %v, want 0600", fi.Mode().Perm())
		}
		dfi, err := os.Stat(dirA)
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}
		if dfi.Mode().Perm() != 0o700 {
			t.Fatalf("workspace dir perm = %v, want 0700", dfi.Mode().Perm())
		}
	}
}

func TestWorkspacePathTraversalRejected(t *testing.T) {
	base := t.TempDir()
	for _, bad := range []string{"..", "../escape", "a/b", ".hidden", "", "with space"} {
		if _, err := OpenWorkspace(base, bad); err == nil {
			t.Fatalf("OpenWorkspace(base, %q) must be rejected", bad)
		}
	}
}

func TestConcurrentUpdateSameRevisionOnlyOneWins(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s1 := openStore(t, dir)
	s2 := openStore(t, dir)
	top := mustTopic(t, s1, "top-c", "T")
	g := mustGoal(t, s1, "goal-c", top.ID, "G")

	var wg sync.WaitGroup
	res := make([]error, 2)
	start := make(chan struct{})
	for i, s := range []*Store{s1, s2} {
		wg.Add(1)
		go func(i int, s *Store) {
			defer wg.Done()
			<-start
			_, _, err := s.UpdateGoal(UpdateGoalInput{
				CommandMeta:       CommandMeta{CommandID: fmt.Sprintf("upd-%d", i), ExpectedRevision: g.Revision},
				GoalID:            g.ID,
				AppendConstraints: []string{fmt.Sprintf("c%d", i)},
			})
			res[i] = err
		}(i, s)
	}
	close(start)
	wg.Wait()

	ok, conflict := 0, 0
	for _, err := range res {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrConflict):
			conflict++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("want exactly 1 success + 1 conflict, got ok=%d conflict=%d", ok, conflict)
	}
	gg, err := s1.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("get goal: %v", err)
	}
	if gg.Revision != g.Revision+1 {
		t.Fatalf("revision must advance exactly once: %d -> %d", g.Revision, gg.Revision)
	}
	if len(gg.Constraints) != 1 {
		t.Fatalf("want exactly one constraint (no lost update), got %v", gg.Constraints)
	}
}

func TestConcurrentCreatesNoLostUpdate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s1 := openStore(t, dir)
	s2 := openStore(t, dir)
	top := mustTopic(t, s1, "top-k", "T")

	var wg sync.WaitGroup
	errs := make([]error, 20)
	for i := 0; i < 20; i++ {
		s := s1
		if i%2 == 1 {
			s = s2
		}
		wg.Add(1)
		go func(i int, s *Store) {
			defer wg.Done()
			_, _, err := s.CreateGoal(CreateGoalInput{ID: fmt.Sprintf("g-%02d", i), TopicID: top.ID, Title: "G"})
			errs[i] = err
		}(i, s)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("create %d failed: %v", i, err)
		}
	}
	gs, err := s1.ListGoals(GoalFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(gs) != 20 {
		t.Fatalf("want 20 goals persisted, got %d", len(gs))
	}
}

func TestConcurrentReadsDuringWritesStayConsistent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	w := openStore(t, dir)
	r := openStore(t, dir)
	top := mustTopic(t, w, "top-rw", "T")

	stop := make(chan struct{})
	var readErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := r.ListGoals(GoalFilter{}); err != nil {
				readErr = err
				return
			}
		}
	}()
	for i := 0; i < 40; i++ {
		if _, _, err := w.CreateGoal(CreateGoalInput{ID: fmt.Sprintf("g-%02d", i), TopicID: top.ID, Title: "G"}); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	if readErr != nil {
		t.Fatalf("reader observed broken state: %v", readErr)
	}
}

func TestStaleRevisionRejectedAndIdempotentReplay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-s", "T")
	g := mustGoal(t, s, "goal-s", top.ID, "原标题")

	title := "新标题"
	_, rec1, err := s.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "u1", ExpectedRevision: g.Revision},
		GoalID:      g.ID,
		Title:       &title,
	})
	if err != nil {
		t.Fatalf("first update: %v", err)
	}
	if rec1.Revision != g.Revision+1 {
		t.Fatalf("receipt revision = %d, want %d", rec1.Revision, g.Revision+1)
	}

	// 旧修订号必须被拒绝且不修改状态
	_, _, err = s.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "u2", ExpectedRevision: g.Revision},
		GoalID:      g.ID,
		Title:       &title,
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale revision update must fail with ErrConflict, got %v", err)
	}
	gg, err := s.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("get goal: %v", err)
	}
	if gg.Revision != rec1.Revision {
		t.Fatalf("revision changed after rejected update: %d -> %d", rec1.Revision, gg.Revision)
	}

	// 同 CommandID 同载荷应幂等重放，不重复递增修订号
	_, rec2, err := s.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "u1", ExpectedRevision: g.Revision},
		GoalID:      g.ID,
		Title:       &title,
	})
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if !rec2.Replayed {
		t.Fatalf("replayed receipt must be flagged Replayed")
	}
	gg2, _ := s.GetGoal(g.ID)
	if gg2.Revision != rec1.Revision {
		t.Fatalf("replay must not bump revision: %d -> %d", rec1.Revision, gg2.Revision)
	}

	// 同 CommandID 不同载荷必须拒绝
	other := "另一标题"
	_, _, err = s.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "u1", ExpectedRevision: g.Revision},
		GoalID:      g.ID,
		Title:       &other,
	})
	if !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("same command id with different payload must fail with ErrIdempotencyMismatch, got %v", err)
	}
}

func TestSpecUpdateInvalidatesPendingQuestionAndApproval(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-i", "T")
	g := mustGoal(t, s, "goal-i", top.ID, "G")

	if _, _, err := s.RequestApproval(RequestApprovalInput{GoalID: g.ID, Action: "deploy"}); err != nil {
		t.Fatalf("request approval: %v", err)
	}
	asked, _, err := s.Ask(AskInput{
		GoalID: g.ID,
		QuestionSpec: QuestionSpec{
			Kind:   QuestionText,
			Prompt: "继续吗？",
		},
	})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	qID := asked.PendingQuestion.ID
	if qID == "" {
		t.Fatalf("pending question missing")
	}

	title := "改过的标题"
	if _, _, err := s.UpdateGoal(UpdateGoalInput{GoalID: g.ID, Title: &title}); err != nil {
		t.Fatalf("update goal: %v", err)
	}

	gg, err := s.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("get goal: %v", err)
	}
	if gg.PendingQuestion != nil {
		t.Fatalf("pending question must be invalidated by spec change")
	}
	if len(gg.QuestionHistory) != 1 || gg.QuestionHistory[0].Status != QuestionExpired {
		t.Fatalf("old question must be recorded as expired, got %+v", gg.QuestionHistory)
	}
	if len(gg.Approvals) != 1 || gg.Approvals[0].Decision != ApprovalExpired {
		t.Fatalf("pending approval must be expired, never approved, got %+v", gg.Approvals)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, Text: "是"}); !errors.Is(err, ErrQuestionExpired) {
		t.Fatalf("answering an invalidated question must fail with ErrQuestionExpired, got %v", err)
	}
}

func TestCancelGoalWithPendingQuestionKeepsStoreReadable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-x", "T")
	g := mustGoal(t, s, "goal-x", top.ID, "G")
	asked, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?"}})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	qID := asked.PendingQuestion.ID
	if _, _, err := s.CancelGoal(TransitionInput{GoalID: g.ID, Reason: "用户取消"}); err != nil {
		t.Fatalf("cancel goal: %v", err)
	}
	gg, err := s.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("get goal after cancel: %v", err)
	}
	if gg.Status != GoalCanceled {
		t.Fatalf("status = %s, want canceled", gg.Status)
	}
	if gg.PendingQuestion != nil {
		t.Fatalf("canceled goal must not keep a pending question")
	}
	if len(gg.QuestionHistory) != 1 || gg.QuestionHistory[0].Status != QuestionCanceled {
		t.Fatalf("canceled question must be kept in history, got %+v", gg.QuestionHistory)
	}
	if _, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?"}}); !errors.Is(err, ErrGoalCanceled) {
		t.Fatalf("ask on canceled goal must fail with ErrGoalCanceled, got %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, Text: "是"}); err == nil {
		t.Fatalf("answer to a canceled question must be refused")
	}
	s2 := openStore(t, dir)
	if _, err := s2.GetGoal(g.ID); err != nil {
		t.Fatalf("store must stay readable after restart: %v", err)
	}
}

func TestPauseResumeThenAskAllowed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-p", "T")
	g := mustGoal(t, s, "goal-p", top.ID, "G")

	if _, _, err := s.PauseGoal(TransitionInput{GoalID: g.ID}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?"}}); !errors.Is(err, ErrGoalPaused) {
		t.Fatalf("ask on paused goal must fail with ErrGoalPaused, got %v", err)
	}
	if _, _, err := s.ResumeGoal(TransitionInput{GoalID: g.ID}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if _, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?"}}); err != nil {
		t.Fatalf("ask after resume must succeed: %v", err)
	}
}

func TestAnswerNeverDecidesApproval(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-a2", "T")
	g := mustGoal(t, s, "goal-a2", top.ID, "G")

	if _, _, err := s.RequestApproval(RequestApprovalInput{GoalID: g.ID, Action: "publish"}); err != nil {
		t.Fatalf("request approval: %v", err)
	}
	asked, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?"}})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: asked.PendingQuestion.ID, Text: "同意"}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	gg, _ := s.GetGoal(g.ID)
	if len(gg.Approvals) != 1 || gg.Approvals[0].Decision != ApprovalPending {
		t.Fatalf("answer must not change approval state, got %+v", gg.Approvals)
	}
	apID := gg.Approvals[0].ID
	if _, _, err := s.DecideApproval(DecideApprovalInput{GoalID: g.ID, ApprovalID: apID, Decision: ApprovalApproved}); err != nil {
		t.Fatalf("decide approval: %v", err)
	}
	gg, _ = s.GetGoal(g.ID)
	if gg.Approvals[0].Decision != ApprovalApproved {
		t.Fatalf("approval must become approved, got %s", gg.Approvals[0].Decision)
	}
	if _, _, err := s.DecideApproval(DecideApprovalInput{GoalID: g.ID, ApprovalID: apID, Decision: ApprovalRejected}); !errors.Is(err, ErrApprovalClosed) {
		t.Fatalf("second decision must fail with ErrApprovalClosed, got %v", err)
	}
}

func TestQuestionKindValidation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-v", "T")
	g := mustGoal(t, s, "goal-v", top.ID, "G")

	opts := []QuestionOption{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}}
	asked, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionSingle, Prompt: "?", Options: opts}})
	if err != nil {
		t.Fatalf("ask single: %v", err)
	}
	qID := asked.PendingQuestion.ID
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, SelectedIDs: []string{"zzz"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown option must fail with ErrInvalidInput, got %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, SelectedIDs: []string{"a", "b"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("two options for single choice must fail, got %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty single answer must fail, got %v", err)
	}
	// 被拒绝的回答不得消耗挂起问题
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, SelectedIDs: []string{"a"}}); err != nil {
		t.Fatalf("valid single answer after rejections must succeed: %v", err)
	}

	multi, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{
		Kind:              QuestionMulti,
		Prompt:            "?",
		Options:           opts,
		MutuallyExclusive: [][]string{{"a", "b"}},
	}})
	if err != nil {
		t.Fatalf("ask multi: %v", err)
	}
	mID := multi.PendingQuestion.ID
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: mID, SelectedIDs: []string{"a", "a"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate option must fail, got %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: mID, SelectedIDs: []string{"a", "b"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("mutually exclusive pair must fail, got %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: mID, SelectedIDs: []string{"a"}}); err != nil {
		t.Fatalf("valid multi answer must succeed: %v", err)
	}

	txt, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?", MinLength: 2, MaxLength: 5}})
	if err != nil {
		t.Fatalf("ask text: %v", err)
	}
	tID := txt.PendingQuestion.ID
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: tID, Text: " "}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty text must fail, got %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: tID, Text: "太长了的答复"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("too long text must fail, got %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: tID, Text: "好的"}); err != nil {
		t.Fatalf("valid text answer must succeed: %v", err)
	}
}

func TestCrossGoalAnswerRejectedAndSingleConsumption(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-o", "T")
	g1 := mustGoal(t, s, "goal-o1", top.ID, "G1")
	g2 := mustGoal(t, s, "goal-o2", top.ID, "G2")

	asked, _, err := s.Ask(AskInput{GoalID: g1.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "?"}})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	qID := asked.PendingQuestion.ID
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g2.ID, QuestionID: qID, Text: "越权"}); !errors.Is(err, ErrCrossGoal) {
		t.Fatalf("cross-goal answer must fail with ErrCrossGoal, got %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g1.ID, QuestionID: qID, Text: "是"}); err != nil {
		t.Fatalf("first answer must succeed: %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g1.ID, QuestionID: qID, Text: "是"}); !errors.Is(err, ErrAlreadyAnswered) {
		t.Fatalf("second answer must fail with ErrAlreadyAnswered, got %v", err)
	}
	gg, _ := s.GetGoal(g1.ID)
	if len(gg.QuestionHistory) != 1 {
		t.Fatalf("question must be consumed exactly once, history=%d", len(gg.QuestionHistory))
	}
}

func TestQuestionExpiryAndRestartThenAnswer(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	base := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	cur := base
	s := openStore(t, dir, WithClock(func() time.Time { return cur }))
	top := mustTopic(t, s, "top-e", "T")
	g := mustGoal(t, s, "goal-e", top.ID, "G")

	asked, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{
		Kind:      QuestionText,
		Prompt:    "?",
		ExpiresAt: ptrTime(base.Add(time.Minute)),
	}})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	qID := asked.PendingQuestion.ID
	cur = base.Add(2 * time.Minute)
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, Text: "迟到的答复"}); !errors.Is(err, ErrQuestionExpired) {
		t.Fatalf("expired answer must fail with ErrQuestionExpired, got %v", err)
	}
	if _, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "再来一次"}}); err != nil {
		t.Fatalf("ask after expiry must succeed: %v", err)
	}

	cur = base.Add(3 * time.Minute)
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s2 := openStore(t, dir, WithClock(func() time.Time { return cur }))
	gg, err := s2.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("get goal after restart: %v", err)
	}
	if gg.PendingQuestion == nil {
		t.Fatalf("pending question must survive restart")
	}
	if _, _, err := s2.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: gg.PendingQuestion.ID, Text: "重启后答复"}); err != nil {
		t.Fatalf("answer after restart must succeed: %v", err)
	}
}

func TestScoreQuestionBindsDelivery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-sq", "T")
	g := mustGoal(t, s, "goal-sq", top.ID, "G")
	if _, _, err := s.RecordDelivery(RecordDeliveryInput{GoalID: g.ID, Delivery: Delivery{Kind: "patch"}}); err != nil {
		t.Fatalf("record delivery: %v", err)
	}
	gg, _ := s.GetGoal(g.ID)
	d := gg.Deliveries[0]

	asked, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{
		Kind:   QuestionScore,
		Prompt: "给这个版本打分",
		Score:  &ScoreSpec{Min: 0, Max: 5, Step: 1, AllowSkip: true, DeliveryID: d.ID, DeliveryVersion: d.Version},
	}})
	if err != nil {
		t.Fatalf("ask score: %v", err)
	}
	qID := asked.PendingQuestion.ID
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, Skipped: true}); err != nil {
		t.Fatalf("skipped score answer: %v", err)
	}
	gg, _ = s.GetGoal(g.ID)
	if len(gg.Scores) != 1 {
		t.Fatalf("want one score record, got %d", len(gg.Scores))
	}
	sc := gg.Scores[0]
	if !sc.Skipped || sc.Value != nil {
		t.Fatalf("skipped score must be nil value, got %+v", sc)
	}
	if sc.DeliveryID != d.ID || sc.DeliveryVersion != d.Version {
		t.Fatalf("score question must bind the delivery version, got %+v", sc)
	}
	if sc.QuestionID != qID {
		t.Fatalf("score must reference the question, got %q", sc.QuestionID)
	}
	if _, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{
		Kind:   QuestionScore,
		Prompt: "打分",
		Score:  &ScoreSpec{Min: 0, Max: 5, Step: 1, DeliveryID: "missing"},
	}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("score question with unknown delivery must fail with ErrNotFound, got %v", err)
	}
}

func TestSecretSinkFailureAndCancellation(t *testing.T) {
	const marker = "SYNTH-SECRET-MARKER-2b7d"
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-sf", "T")
	g := mustGoal(t, s, "goal-sf", top.ID, "G")

	s.RegisterSecretSink("sink-fail", func(ctx context.Context, d SecretDelivery) (SecretSinkResult, error) {
		return SecretSinkResult{}, errors.New("receiver refused")
	})
	s.RegisterSecretSink("sink-ok", func(ctx context.Context, d SecretDelivery) (SecretSinkResult, error) {
		return SecretSinkResult{RefID: "ref-1"}, nil
	})

	asked, _, err := s.AskSecret(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{
		Kind:   QuestionSecret,
		Prompt: "请输入密钥",
		Secret: &SecretSpec{Kind: SecretAuthKey, SinkID: "sink-fail", ReceiverService: "svc", Purpose: "deploy", TTLSeconds: 60},
	}})
	if err != nil {
		t.Fatalf("ask secret: %v", err)
	}
	qID := asked.PendingQuestion.ID
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, SecretValue: marker}); !errors.Is(err, ErrSecretUnavailable) {
		t.Fatalf("sink failure must surface as ErrSecretUnavailable, got %v", err)
	}
	gg, _ := s.GetGoal(g.ID)
	if gg.PendingQuestion == nil || gg.PendingQuestion.ID != qID {
		t.Fatalf("failed delivery must leave the question pending")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("credential plaintext leaked into %s after failed delivery", e.Name())
		}
	}

	asked2, _, err := s.AskSecret(AskInput{GoalID: g.ID, ReplacePending: true, QuestionSpec: QuestionSpec{
		Kind:   QuestionSecret,
		Prompt: "请输入密钥",
		Secret: &SecretSpec{Kind: SecretAuthKey, SinkID: "sink-ok", ReceiverService: "svc", Purpose: "deploy", TTLSeconds: 60},
	}})
	if err != nil {
		t.Fatalf("ask secret 2: %v", err)
	}
	if _, _, err := s.CancelQuestion(CancelQuestionInput{GoalID: g.ID, QuestionID: asked2.PendingQuestion.ID, Reason: "用户取消"}); err != nil {
		t.Fatalf("cancel question: %v", err)
	}
	gg, _ = s.GetGoal(g.ID)
	last := gg.QuestionHistory[len(gg.QuestionHistory)-1]
	if last.Status != QuestionCanceled || last.Answer == nil || last.Answer.SecretOutcome != SecretCanceled {
		t.Fatalf("canceled credential question must be recorded redacted, got %+v", last)
	}
	entries, _ = os.ReadDir(dir)
	for _, e := range entries {
		raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("credential plaintext leaked into %s after cancel", e.Name())
		}
	}
}

func TestSecretQuestionExpiry(t *testing.T) {
	const marker = "SYNTH-SECRET-MARKER-55aa"
	dir := filepath.Join(t.TempDir(), "ws")
	base := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	cur := base
	s := openStore(t, dir, WithClock(func() time.Time { return cur }))
	top := mustTopic(t, s, "top-se", "T")
	g := mustGoal(t, s, "goal-se", top.ID, "G")
	s.RegisterSecretSink("sink-x", func(ctx context.Context, d SecretDelivery) (SecretSinkResult, error) {
		return SecretSinkResult{RefID: "ref-x"}, nil
	})
	asked, _, err := s.AskSecret(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{
		Kind:   QuestionSecret,
		Prompt: "请输入密码",
		Secret: &SecretSpec{Kind: SecretPasswd, SinkID: "sink-x", ReceiverService: "svc", Purpose: "login", TTLSeconds: 30},
	}})
	if err != nil {
		t.Fatalf("ask secret: %v", err)
	}
	qID := asked.PendingQuestion.ID
	cur = base.Add(2 * time.Minute)
	if _, _, err := s.Answer(context.Background(), AnswerInput{GoalID: g.ID, QuestionID: qID, SecretValue: marker}); !errors.Is(err, ErrQuestionExpired) {
		t.Fatalf("expired credential question must fail with ErrQuestionExpired, got %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("credential plaintext leaked into %s", e.Name())
		}
	}
}
