package goalbook

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestGoalTransitionsAllValidAndInvalidPaths(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "ws"))
	top := mustTopic(t, s, "top-tr", "状态流转")

	g, _, err := s.CreateGoal(CreateGoalInput{
		ID:      "goal-tr",
		TopicID: top.ID,
		Title:   "草稿目标",
		Initial: GoalDraft,
	})
	if err != nil {
		t.Fatalf("CreateGoal(draft): %v", err)
	}

	// Draft 不能直接 Resume，但允许 Reopen(->Active) 或 Pause(->Paused)。
	if _, _, err := s.ResumeGoal(TransitionInput{GoalID: g.ID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("draft resume want ErrConflict, got %v", err)
	}
	if g, _, err = s.ReopenGoal(TransitionInput{GoalID: g.ID, Reason: "激活"}); err != nil || g.Status != GoalActive {
		t.Fatalf("draft reopen failed: status=%q err=%v", g.Status, err)
	}
	if _, _, err := s.ReopenGoal(TransitionInput{GoalID: g.ID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("active reopen want ErrConflict, got %v", err)
	}

	// 存在待答问题时禁止完成；暂停时禁止完成。
	asked, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "确认?"}})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if _, _, err := s.CompleteGoal(TransitionInput{GoalID: g.ID}); !errors.Is(err, ErrQuestionPending) {
		t.Fatalf("complete with pending question want ErrQuestionPending, got %v", err)
	}
	if _, _, err := s.PauseGoal(TransitionInput{GoalID: g.ID}); err != nil {
		t.Fatalf("PauseGoal: %v", err)
	}
	if _, _, err := s.CompleteGoal(TransitionInput{GoalID: g.ID}); !errors.Is(err, ErrGoalPaused) {
		t.Fatalf("complete paused goal want ErrGoalPaused, got %v", err)
	}
	if _, _, err := s.ResumeGoal(TransitionInput{GoalID: g.ID}); err != nil {
		t.Fatalf("ResumeGoal: %v", err)
	}
	if _, _, err := s.Answer(context.Background(), AnswerInput{
		GoalID: g.ID, QuestionID: asked.PendingQuestion.ID, Text: "确认",
	}); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if g, _, err = s.CompleteGoal(TransitionInput{GoalID: g.ID, Reason: "完成"}); err != nil || g.Status != GoalCompleted {
		t.Fatalf("CompleteGoal failed: status=%q err=%v", g.Status, err)
	}
	if _, _, err := s.PauseGoal(TransitionInput{GoalID: g.ID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("pause completed goal want ErrConflict, got %v", err)
	}
	if g, _, err = s.ReopenGoal(TransitionInput{GoalID: g.ID}); err != nil || g.Status != GoalActive {
		t.Fatalf("reopen completed goal failed: status=%q err=%v", g.Status, err)
	}

	// CancelGoal 同时取消挂起问题与待决审批，且终态后一切写操作返回 ErrGoalCanceled。
	if _, _, err := s.RequestApproval(RequestApprovalInput{GoalID: g.ID, Action: "ship"}); err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	if _, _, err := s.Ask(AskInput{GoalID: g.ID, QuestionSpec: QuestionSpec{Kind: QuestionText, Prompt: "继续?"}}); err != nil {
		t.Fatalf("Ask 2: %v", err)
	}
	canceled, _, err := s.CancelGoal(TransitionInput{GoalID: g.ID, Reason: "终止"})
	if err != nil {
		t.Fatalf("CancelGoal: %v", err)
	}
	if canceled.Status != GoalCanceled || canceled.PendingQuestion != nil {
		t.Fatalf("canceled goal state mismatch: %+v", canceled)
	}
	if len(canceled.Approvals) != 1 || canceled.Approvals[0].Decision != ApprovalCanceled {
		t.Fatalf("pending approval must be canceled: %+v", canceled.Approvals)
	}
	if _, _, err := s.ResumeGoal(TransitionInput{GoalID: g.ID}); !errors.Is(err, ErrGoalCanceled) {
		t.Fatalf("resume canceled goal want ErrGoalCanceled, got %v", err)
	}
}

func TestUpdateGoalListAndNoteSemantics(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "ws"))
	top := mustTopic(t, s, "top-upd", "更新语义")
	g := mustGoal(t, s, "goal-upd", top.ID, "初始")

	if _, _, err := s.UpdateGoal(UpdateGoalInput{GoalID: g.ID}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty update want ErrInvalidInput, got %v", err)
	}
	if _, _, err := s.UpdateGoal(UpdateGoalInput{
		GoalID:     g.ID,
		ClearSuite: true,
		Suite:      &SuiteBinding{SuiteID: "s", SuiteRevision: "1"},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Suite + ClearSuite want ErrInvalidInput, got %v", err)
	}

	g1, _, err := s.UpdateGoal(UpdateGoalInput{
		GoalID:            g.ID,
		Constraints:       []string{" c1 ", "", "c2"},
		AppendConstraints: []string{"c2", " c3 "},
		Acceptance:        []string{"a1"},
		AppendAcceptance:  []string{"a1", "a2"},
		Refs:              []ResourceRef{{Kind: "doc", ID: "r1"}},
		AppendRefs:        []ResourceRef{{Kind: "doc", ID: "r2"}},
	})
	if err != nil {
		t.Fatalf("UpdateGoal lists: %v", err)
	}
	if !reflect.DeepEqual(g1.Constraints, []string{"c1", "c2", "c3"}) {
		t.Fatalf("constraints = %v, want [c1 c2 c3]", g1.Constraints)
	}
	if !reflect.DeepEqual(g1.Acceptance, []string{"a1", "a2"}) {
		t.Fatalf("acceptance = %v, want [a1 a2]", g1.Acceptance)
	}
	if len(g1.Refs) != 2 || g1.Refs[0].ID != "r1" || g1.Refs[1].ID != "r2" {
		t.Fatalf("refs = %+v", g1.Refs)
	}

	// 仅追加备注不递增 SpecRevision；清空列表通过 Replace 标志生效。
	g2, _, err := s.UpdateGoal(UpdateGoalInput{GoalID: g.ID, AppendNote: "仅备注", Author: "tester"})
	if err != nil {
		t.Fatalf("UpdateGoal note only: %v", err)
	}
	if g2.SpecRevision != g1.SpecRevision || len(g2.Notes) != 1 {
		t.Fatalf("note-only update changed spec rev or lost note: rev=%d->%d notes=%+v", g1.SpecRevision, g2.SpecRevision, g2.Notes)
	}
	g3, _, err := s.UpdateGoal(UpdateGoalInput{GoalID: g.ID, ReplaceConstraint: true, ReplaceRefs: true})
	if err != nil {
		t.Fatalf("UpdateGoal clear lists: %v", err)
	}
	if len(g3.Constraints) != 0 || len(g3.Refs) != 0 || g3.SpecRevision != g2.SpecRevision+1 {
		t.Fatalf("replace empty failed: %+v", g3)
	}
}

func TestSecretSinkPlaintextEchoDefenseAndDeepCopyIsolation(t *testing.T) {
	const secret = "SYNTH-SECRET-ECHO-7711"
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-sec", "安全与隔离")

	// UpdateTopic 修订冲突与幂等重放验证。
	newTitle := "更新后的议题"
	t1, rec1, err := s.UpdateTopic(UpdateTopicInput{
		CommandMeta: CommandMeta{CommandID: "ut-1", ExpectedRevision: top.Revision},
		TopicID:     top.ID,
		Title:       &newTitle,
	})
	if err != nil || t1.Revision != 2 || t1.Title != newTitle {
		t.Fatalf("UpdateTopic: t=%+v err=%v", t1, err)
	}
	if _, _, err := s.UpdateTopic(UpdateTopicInput{
		CommandMeta: CommandMeta{CommandID: "ut-stale", ExpectedRevision: 1},
		TopicID:     top.ID,
		Title:       &newTitle,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale UpdateTopic want ErrConflict, got %v", err)
	}
	tReplay, recReplay, err := s.UpdateTopic(UpdateTopicInput{
		CommandMeta: CommandMeta{CommandID: "ut-1", ExpectedRevision: top.Revision},
		TopicID:     top.ID,
		Title:       &newTitle,
	})
	if err != nil || !recReplay.Replayed || recReplay.Revision != rec1.Revision || tReplay.Title != newTitle {
		t.Fatalf("UpdateTopic replay mismatch: t=%+v rec=%+v err=%v", tReplay, recReplay, err)
	}

	// SecretSink 错误回显明文到 RefID 时，必须被清空防止落盘。
	g, _, err := s.CreateGoal(CreateGoalInput{
		ID:          "goal-sec",
		TopicID:     top.ID,
		Title:       "G",
		Constraints: []string{"orig"},
	})
	if err != nil {
		t.Fatalf("CreateGoal: %v", err)
	}
	// 修改返回 DTO 切片不得影响持久化或后续读取。
	g.Constraints[0] = "mutated"
	reloaded, err := s.GetGoal(g.ID)
	if err != nil || len(reloaded.Constraints) != 1 || reloaded.Constraints[0] != "orig" {
		t.Fatalf("returned Goal must be deep-copied, got %+v err=%v", reloaded.Constraints, err)
	}

	if err := s.RegisterSecretSink("echo-sink", func(ctx context.Context, d SecretDelivery) (SecretSinkResult, error) {
		return SecretSinkResult{RefID: "leak:" + d.Value}, nil
	}); err != nil {
		t.Fatalf("RegisterSecretSink: %v", err)
	}
	asked, _, err := s.AskSecret(AskInput{
		GoalID: g.ID,
		QuestionSpec: QuestionSpec{
			Kind:   QuestionSecret,
			Prompt: "输入凭据",
			Secret: &SecretSpec{Kind: SecretAuthKey, SinkID: "echo-sink", ReceiverService: "svc", Purpose: "auth", TTLSeconds: 60},
		},
	})
	if err != nil {
		t.Fatalf("AskSecret: %v", err)
	}
	answered, _, err := s.Answer(context.Background(), AnswerInput{
		GoalID: g.ID, QuestionID: asked.PendingQuestion.ID, SecretValue: secret,
	})
	if err != nil {
		t.Fatalf("Answer secret: %v", err)
	}
	hq := answered.QuestionHistory[0]
	ans := hq.Answer
	if ans == nil || ans.SecretOutcome != SecretProvided || hq.SecretDelivery == nil || ans.SecretRef != "receipt:"+hq.SecretDelivery.DeliveryID {
		t.Fatalf("plaintext-containing SecretRef must be replaced by local receipt ref, got %+v", ans)
	}
	raw, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatalf("secret leaked into persisted state file")
	}
}
