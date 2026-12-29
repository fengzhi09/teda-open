package goalbook

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestReviewDeliveryAcceptsAndReplaysAfterReopen(t *testing.T) {
	dir := t.TempDir()
	store := openStore(t, dir)
	before, in := seedDeliveryReview(t, store, Delivery{})
	if _, _, err := store.ReplayDeliveryReview(in); !errors.Is(err, ErrNotFound) {
		t.Fatalf("receipt before review: %v", err)
	}

	in.CheckedCriteria = []int{1, 0}
	accepted, original, err := store.ReviewDelivery(in)
	if err != nil {
		t.Fatal(err)
	}
	delivery := accepted.Deliveries[0]
	review := delivery.Review
	if accepted.Status != GoalCompleted || accepted.Revision != before.Revision+1 ||
		delivery.Status != DeliveryReady || review == nil || review.Decision != DeliveryAccepted ||
		review.ReviewDigest != in.ReviewDigest || !slices.Equal(review.CheckedCriteria, []int{0, 1}) ||
		!slices.Equal(review.Acceptance, before.Acceptance) || !review.ReviewedAt.Equal(original.CreatedAt) {
		t.Fatalf("accepted goal = %+v, delivery review = %+v", accepted, review)
	}
	if original.CommandID != in.CommandID || original.Operation != DeliveryReviewOperation ||
		original.TargetID != in.GoalID || original.ResultID != in.DeliveryID ||
		original.Revision != accepted.Revision || original.Replayed {
		t.Fatalf("original receipt = %+v", original)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openStore(t, dir)
	updated, _, err := reopened.UpdateGoal(UpdateGoalInput{
		GoalID: in.GoalID, ReplaceAcceptance: true, Acceptance: []string{"新的目标条件"},
	})
	if err != nil {
		t.Fatal(err)
	}
	in.CheckedCriteria = []int{0, 1}
	original.Replayed = true
	for _, replay := range []func(ReviewDeliveryInput) (Goal, CommandReceipt, error){
		reopened.ReplayDeliveryReview, reopened.ReviewDelivery,
	} {
		got, receipt, err := replay(in)
		if err != nil || receipt != original || !reflect.DeepEqual(got, updated) ||
			!reflect.DeepEqual(got.Deliveries[0].Review, review) {
			t.Fatalf("replay returned goal=%+v receipt=%+v err=%v", got, receipt, err)
		}
	}

	in.ReviewDigest = "different-evidence"
	if _, _, err := reopened.ReplayDeliveryReview(in); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("lookup with changed digest: %v", err)
	}
	if _, _, err := reopened.ReviewDelivery(in); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("retry with changed digest: %v", err)
	}
}

func TestReviewDeliveryReturnsWithoutChangingVerification(t *testing.T) {
	store := openStore(t, t.TempDir())
	before, in := seedDeliveryReview(t, store, Delivery{PendingChecks: []string{"尚无证据"}})
	if _, _, err := store.ReviewDelivery(in); !errors.Is(err, ErrConflict) {
		t.Fatalf("acceptance with unresolved checks: %v", err)
	}
	in.Decision, in.Reason = DeliveryReturned, "  需要补充独立证据  "
	in.CheckedCriteria = []int{1}
	returned, _, err := store.ReviewDelivery(in)
	if err != nil {
		t.Fatal(err)
	}
	delivery := returned.Deliveries[0]
	review := delivery.Review
	if returned.Status != GoalActive || returned.Revision != before.Revision+1 || !reflect.DeepEqual(returned.Runs, before.Runs) ||
		delivery.Status != DeliveryWithdrawn || DeliveryWithdrawnReason(delivery) != "需要补充独立证据" ||
		review == nil || review.Decision != DeliveryReturned || review.Reason != "需要补充独立证据" ||
		!slices.Equal(review.CheckedCriteria, []int{1}) {
		t.Fatalf("returned goal = %+v, review = %+v", returned, review)
	}

	delivery.Status, delivery.WithdrawnReason, delivery.UpdatedAt, delivery.Review = DeliveryReady, "", before.Deliveries[0].UpdatedAt, nil
	if !reflect.DeepEqual(delivery, before.Deliveries[0]) {
		t.Fatalf("return changed machine evidence: before=%+v after=%+v", before.Deliveries[0], delivery)
	}

	in.ExpectedRevision = returned.Revision
	in.CommandID = "second-command"
	if _, _, err := store.ReviewDelivery(in); !errors.Is(err, ErrConflict) {
		t.Fatalf("second decision: %v", err)
	}
	if _, _, err := store.WithdrawDelivery(WithdrawDeliveryInput{GoalID: in.GoalID, DeliveryID: in.DeliveryID, Reason: "覆盖原决定"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("direct withdrawal: %v", err)
	}
	if _, _, err := store.CompleteGoal(TransitionInput{GoalID: in.GoalID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("direct completion: %v", err)
	}
}

func TestReviewDeliveryRejectsInvalidAndStaleRequests(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, store *Store, in *ReviewDeliveryInput)
		err    error
	}{
		{"missing revision", func(_ *testing.T, _ *Store, in *ReviewDeliveryInput) { in.ExpectedRevision = 0 }, ErrInvalidInput},
		{"wrong revision", func(_ *testing.T, _ *Store, in *ReviewDeliveryInput) { in.ExpectedRevision-- }, ErrConflict},
		{"wrong version", func(_ *testing.T, _ *Store, in *ReviewDeliveryInput) { in.DeliveryVersion++ }, ErrConflict},
		{"wrong task", func(_ *testing.T, _ *Store, in *ReviewDeliveryInput) { in.TaskID = "a-different-task" }, ErrConflict},
		{"missing criterion", func(_ *testing.T, _ *Store, in *ReviewDeliveryInput) { in.CheckedCriteria = []int{0} }, ErrInvalidInput},
		{"repeated criterion", func(_ *testing.T, _ *Store, in *ReviewDeliveryInput) { in.CheckedCriteria = []int{0, 0} }, ErrInvalidInput},
		{"out of range criterion", func(_ *testing.T, _ *Store, in *ReviewDeliveryInput) { in.CheckedCriteria = []int{0, 2} }, ErrInvalidInput},
		{"missing return reason", func(_ *testing.T, _ *Store, in *ReviewDeliveryInput) { in.Decision, in.Reason = DeliveryReturned, "  " }, ErrInvalidInput},
		{"new criteria", func(t *testing.T, store *Store, in *ReviewDeliveryInput) {
			g, _, err := store.UpdateGoal(UpdateGoalInput{GoalID: in.GoalID, ReplaceAcceptance: true, Acceptance: []string{"新一", "新二"}})
			if err != nil {
				t.Fatal(err)
			}
			in.ExpectedRevision = g.Revision
		}, ErrConflict},
		{"running replacement", func(t *testing.T, store *Store, in *ReviewDeliveryInput) {
			g, _, err := store.StartRun(StartRunInput{
				GoalID: in.GoalID, RunID: "run-2", Kind: "coding_sop", TaskID: in.TaskID, InvocationID: "invoke-review",
			})
			if err != nil {
				t.Fatal(err)
			}
			in.ExpectedRevision = g.Revision
		}, ErrConflict},
		{"pending approval", func(t *testing.T, store *Store, in *ReviewDeliveryInput) {
			g, _, err := store.RequestApproval(RequestApprovalInput{GoalID: in.GoalID, Action: "open"})
			if err != nil {
				t.Fatal(err)
			}
			in.ExpectedRevision = g.Revision
		}, ErrConflict},
		{"superseded delivery", func(t *testing.T, store *Store, in *ReviewDeliveryInput) {
			g, _, err := store.RecordDelivery(RecordDeliveryInput{
				GoalID: in.GoalID, SupersedePrior: true,
				Delivery: Delivery{Kind: "coding_patch", TaskID: in.TaskID, RunID: "run-review", InvocationID: "invoke-review"},
			})
			if err != nil {
				t.Fatal(err)
			}
			in.ExpectedRevision = g.Revision
		}, ErrConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openStore(t, t.TempDir())
			_, in := seedDeliveryReview(t, store, Delivery{})
			tc.mutate(t, store, &in)
			before, err := store.GetGoal(in.GoalID)
			if err != nil {
				t.Fatal(err)
			}

			if _, _, err := store.ReviewDelivery(in); !errors.Is(err, tc.err) {
				t.Fatalf("review error = %v, want %v", err, tc.err)
			}
			if _, err := store.GetReceipt(in.CommandID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("receipt from failed review: %v", err)
			}
			after, err := store.GetGoal(in.GoalID)
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("failed review changed goal: before=%+v after=%+v err=%v", before, after, err)
			}
		})
	}
}

func TestReviewDeliveryIsAtomicWhenPersistenceFails(t *testing.T) {
	dir := t.TempDir()
	store := openStore(t, dir)
	before, in := seedDeliveryReview(t, store, Delivery{})
	stat, err := os.Stat(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	limited := openStore(t, dir, WithMaxStateBytes(stat.Size()))
	if _, _, err := limited.ReviewDelivery(in); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("review with no space for larger state: %v", err)
	}
	if _, err := store.GetReceipt(in.CommandID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("receipt from failed write: %v", err)
	}
	unchanged, err := store.GetGoal(in.GoalID)
	if err != nil || !reflect.DeepEqual(unchanged, before) {
		t.Fatalf("state after failed write: %+v err=%v", unchanged, err)
	}
	got, receipt, err := store.ReviewDelivery(in)
	if err != nil || receipt.Replayed || got.Status != GoalCompleted || got.Revision != before.Revision+1 {
		t.Fatalf("retry after failed write: %+v receipt=%+v err=%v", got, receipt, err)
	}
}

func TestReviewDeliveryConcurrentDecisionsAreScopedToOneStore(t *testing.T) {
	dir := t.TempDir()
	store := openStore(t, dir)
	concurrent := openStore(t, dir)
	other := openStore(t, t.TempDir())
	before, accept := seedDeliveryReview(t, store, Delivery{})
	otherBefore, _ := seedDeliveryReview(t, other, Delivery{})
	ret := accept
	ret.CommandID = "return-command"
	ret.Decision, ret.Reason = DeliveryReturned, "需修正"

	start := make(chan struct{})
	results := make(chan error, 2)
	for target, input := range map[*Store]ReviewDeliveryInput{store: accept, concurrent: ret} {
		go func() {
			<-start
			_, _, err := target.ReviewDelivery(input)
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if !((first == nil && errors.Is(second, ErrConflict)) || (second == nil && errors.Is(first, ErrConflict))) {
		t.Fatalf("concurrent decisions: first=%v second=%v", first, second)
	}
	final, err := store.GetGoal(accept.GoalID)
	if err != nil || final.Revision != before.Revision+1 || final.Deliveries[0].Review == nil {
		t.Fatalf("final goal: %+v err=%v", final, err)
	}
	winner := accept
	if final.Deliveries[0].Review.Decision == DeliveryReturned {
		winner = ret
	}
	if _, _, err := other.ReplayDeliveryReview(winner); !errors.Is(err, ErrNotFound) {
		t.Fatalf("workspace observed another workspace's receipt: %v", err)
	}
	otherAfter, err := other.GetGoal(accept.GoalID)
	if err != nil || !reflect.DeepEqual(otherAfter, otherBefore) {
		t.Fatalf("other workspace changed: %+v err=%v", otherAfter, err)
	}
}

func seedDeliveryReview(t *testing.T, store *Store, delivery Delivery) (Goal, ReviewDeliveryInput) {
	t.Helper()
	topic := mustTopic(t, store, "topic-review", "交付议题")
	goal, _, err := store.CreateGoal(CreateGoalInput{
		ID: "goal-review", TopicID: topic.ID, Title: "交付目标", Acceptance: []string{"改动范围", "实际效果"},
		Suite: &SuiteBinding{SuiteID: "teda/coding", SuiteRevision: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.StartRun(StartRunInput{
		GoalID: goal.ID, RunID: "run-review", TaskID: "task-review", Kind: "coding_sop", InvocationID: "invoke-review",
	}); err != nil {
		t.Fatal(err)
	}
	delivery.ID, delivery.Kind, delivery.TaskID = "delivery-review", "coding_patch", "task-review"
	delivery.SourceNote = "独立验收来源"
	delivery.Evidence = []EvidenceItem{{Source: "independent_verification", RefID: "release-1", Verified: true}}
	delivery.Artifacts = []ArtifactRef{{Kind: "patch", Path: "patch/candidate-review", Digest: "patch-digest"}}
	goal, _, err = store.FinishRun(FinishRunInput{GoalID: goal.ID, RunID: "run-review", Status: "succeeded", Delivery: &delivery})
	if err != nil {
		t.Fatal(err)
	}
	return goal, ReviewDeliveryInput{
		CommandMeta: CommandMeta{CommandID: "review-command", ExpectedRevision: goal.Revision},
		GoalID:      goal.ID, DeliveryID: delivery.ID, DeliveryVersion: goal.Deliveries[0].Version,
		TaskID: delivery.TaskID, Decision: DeliveryAccepted, ReviewDigest: "review-digest",
		CheckedCriteria: []int{0, 1},
	}
}
