package goalbook

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"teda/internal/goalcheck"
)

const (
	codingReviewDeliveryKind = "coding_patch"
	codingReviewRunKind      = "coding_sop"
	PresalesDraftKind        = "presales_draft"
	presalesReviewRunKind    = "teda/customer-service"
	presalesReviewArtifact   = "presales_verified_draft"
)

// ReviewDelivery 原子提交用户决定、对应状态变更和命令回执。
func (s *Store) ReviewDelivery(in ReviewDeliveryInput) (Goal, CommandReceipt, error) {
	in, err := normalizeDeliveryReview(in)
	if err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	return s.mutateGoal(in.CommandID, DeliveryReviewOperation, in.GoalID, in.ExpectedRevision, guardNone, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		d, err := currentReviewDelivery(g, in)
		if err != nil {
			return "", "", err
		}
		if err := validateCheckedCriteria(in.Decision, in.CheckedCriteria, len(g.Acceptance)); err != nil {
			return "", "", err
		}

		if in.Decision == DeliveryAccepted && d.Kind == codingReviewDeliveryKind {
			if !goalcheck.EqualRequiredChecks(d.RequiredChecks, g.RequiredChecks) || len(in.Criteria) != len(d.RequiredChecks) {
				return "", "", fmt.Errorf("%w: missing independently verified criteria", ErrConflict)
			}
			for i, criterion := range in.Criteria {
				if criterion.Check != d.RequiredChecks[i] || criterion.Status != "passed" || criterion.Binding == nil ||
					criterion.Binding.GoalID != g.ID || criterion.Binding.SpecRevision != g.SpecRevision ||
					criterion.Binding.DeliveryID != d.ID || criterion.Binding.DeliveryVersion != d.Version ||
					criterion.Binding.TaskID != d.TaskID || criterion.Binding.RunID != d.RunID {
					return "", "", fmt.Errorf("%w: invalid criterion evidence", ErrConflict)
				}
			}
		}
		if d.Kind == PresalesDraftKind && isOptionalPresalesReviewScore(g.PendingQuestion, d) {
			archivePendingQuestion(g, QuestionCanceled, "客服已决定当前草稿，评分未提交。", nil, now)
		}
		d.Review = &DeliveryReview{
			Criteria: cloneValue(in.Criteria),
			Decision: in.Decision, Reason: in.Reason, ReviewDigest: in.ReviewDigest,
			Acceptance: slices.Clone(g.Acceptance), CheckedCriteria: in.CheckedCriteria, ReviewedAt: now,
		}
		d.UpdatedAt = now
		if in.Decision == DeliveryAccepted {
			g.Status, g.StatusReason = GoalCompleted, in.Reason
			return d.ID, "accepted delivery", nil
		}
		d.Status, d.WithdrawnReason = DeliveryWithdrawn, in.Reason
		return d.ID, "returned delivery", nil
	})
}

// ReplayDeliveryReview 查询已保存的同一请求回执和当前目标。
func (s *Store) ReplayDeliveryReview(in ReviewDeliveryInput) (Goal, CommandReceipt, error) {
	in, err := normalizeDeliveryReview(in)
	if err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	reqHash, err := hashRequest(DeliveryReviewOperation, in)
	if err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	var goal Goal
	var receipt CommandReceipt
	err = s.withLockedState(false, func(st *persisted) error {
		rec, ok, err := replayReceipt(st, in.CommandID, DeliveryReviewOperation, reqHash)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: command %q", ErrNotFound, in.CommandID)
		}
		receipt = rec
		goal, err = lookupEntity(st.Goals, "goal", rec.TargetID, true)
		return err
	})
	return goal, receipt, err
}

func normalizeDeliveryReview(in ReviewDeliveryInput) (ReviewDeliveryInput, error) {
	in.CommandID = strings.TrimSpace(in.CommandID)
	in.GoalID = strings.TrimSpace(in.GoalID)
	in.DeliveryID = strings.TrimSpace(in.DeliveryID)
	in.TaskID = strings.TrimSpace(in.TaskID)
	in.Reason = strings.TrimSpace(in.Reason)
	in.ReviewDigest = strings.TrimSpace(in.ReviewDigest)
	if in.CommandID == "" || in.GoalID == "" || in.ExpectedRevision == 0 ||
		in.DeliveryID == "" || in.DeliveryVersion < 1 || in.ReviewDigest == "" {
		return in, fmt.Errorf("%w: missing review identity, revision or digest", ErrInvalidInput)
	}
	if in.Decision != DeliveryAccepted && (in.Decision != DeliveryReturned || in.Reason == "") {
		return in, fmt.Errorf("%w: acceptance or return with a reason is required", ErrInvalidInput)
	}
	in.CheckedCriteria = slices.Clone(in.CheckedCriteria)
	slices.Sort(in.CheckedCriteria)
	return in, nil
}

func currentReviewDelivery(g *Goal, in ReviewDeliveryInput) (*Delivery, error) {
	if g.Status != GoalActive {
		return nil, fmt.Errorf("%w: goal %q is %s", ErrConflict, g.ID, g.Status)
	}
	idx := slices.IndexFunc(g.Deliveries, func(d Delivery) bool { return d.ID == in.DeliveryID })
	if idx < 0 {
		return nil, fmt.Errorf("%w: delivery %q", ErrNotFound, in.DeliveryID)
	}
	d := &g.Deliveries[idx]
	if d.Version != in.DeliveryVersion || idx != len(g.Deliveries)-1 || d.Status != DeliveryReady || d.Review != nil {
		return nil, fmt.Errorf("%w: delivery %q version %d is not awaiting review", ErrConflict, d.ID, in.DeliveryVersion)
	}
	if d.Kind == PresalesDraftKind {
		if err := CheckPresalesReviewTarget(*g, *d, in.Decision); err != nil {
			return nil, err
		}
		return d, nil
	}
	link, linked := g.ActiveTaskLink()
	if d.Kind != codingReviewDeliveryKind || in.TaskID == "" || d.TaskID != in.TaskID || !linked ||
		link.TaskID != in.TaskID || link.InvocationID != d.InvocationID {
		return nil, fmt.Errorf("%w: delivery %q is not bound to the active coding task", ErrConflict, d.ID)
	}
	runIdx := slices.IndexFunc(g.Runs, func(r RunRecord) bool { return r.RunID == d.RunID })
	if runIdx < 0 || !isReviewableDeliveryRun(g.Runs[runIdx], d, g.SpecRevision) ||
		slices.ContainsFunc(g.Runs[runIdx+1:], func(r RunRecord) bool { return r.TaskID == d.TaskID }) {
		return nil, fmt.Errorf("%w: delivery %q does not match the current successful run", ErrConflict, d.ID)
	}
	if in.Decision == DeliveryAccepted {
		if g.PendingQuestion != nil {
			return nil, fmt.Errorf("%w: resolve pending question %q first", ErrQuestionPending, g.PendingQuestion.ID)
		}
		if len(d.Conflicts) > 0 || len(d.PendingChecks) > 0 ||
			slices.ContainsFunc(g.Approvals, func(a ApprovalRecord) bool { return a.Decision == ApprovalPending }) {
			return nil, fmt.Errorf("%w: unresolved conflicts, checks or approvals", ErrConflict)
		}
	}
	return d, nil
}

func isReviewableDeliveryRun(run RunRecord, d *Delivery, specRevision uint64) bool {
	return run.Kind == codingReviewRunKind && run.TaskID == d.TaskID && run.InvocationID == d.InvocationID &&
		run.SpecRevision == specRevision && run.FinishedAt != nil && (run.Status == "succeeded" || run.Status == "passed")
}

func validateCheckedCriteria(decision string, checked []int, acceptanceCount int) error {
	if decision == DeliveryAccepted && len(checked) != acceptanceCount {
		return fmt.Errorf("%w: all acceptance criteria must be checked", ErrInvalidInput)
	}
	previous := -1
	for _, index := range checked {
		if index <= previous || index >= acceptanceCount {
			return fmt.Errorf("%w: checked criteria must be unique and within the acceptance list", ErrInvalidInput)
		}
		previous = index
	}
	return nil
}

func isOptionalPresalesReviewScore(q *Question, d *Delivery) bool {
	return q != nil && q.Kind == QuestionScore && q.Score != nil && q.Score.AllowSkip &&
		q.Score.RaterKind == RaterCustomerService && q.Score.DeliveryID == d.ID && q.Score.DeliveryVersion == d.Version
}

// SealPresalesDraft 在独立事实复核后冻结草稿和依据，供后续客服决定查验。
func SealPresalesDraft(d *Delivery) {
	digest := presalesDraftDigest(*d)
	d.Artifacts = append(d.Artifacts, ArtifactRef{Kind: presalesReviewArtifact, Digest: digest})
}

func presalesDraftDigest(d Delivery) string {
	artifacts := slices.DeleteFunc(slices.Clone(d.Artifacts), func(a ArtifactRef) bool {
		return a.Kind == presalesReviewArtifact
	})
	digest, _ := hashRequest(presalesReviewArtifact, struct {
		Run, Invocation, SourceRevision, SourceDigest, Draft string
		Evidence                                             []EvidenceItem
		Artifacts                                            []ArtifactRef
		PendingChecks, Conflicts                             []string
	}{d.RunID, d.InvocationID, d.SourceRevision, d.SourceDigest, d.Draft, d.Evidence, artifacts, d.PendingChecks, d.Conflicts})
	return digest
}

// CheckPresalesReviewTarget 校验原目标、当前运行和已冻结的查证结果。
func CheckPresalesReviewTarget(g Goal, d Delivery, decision string) error {
	if g.Status != GoalActive || d.Kind != PresalesDraftKind || d.Status != DeliveryReady || d.Review != nil ||
		len(g.Deliveries) == 0 || g.Deliveries[len(g.Deliveries)-1].ID != d.ID ||
		g.Suite == nil || g.Suite.SuiteID != presalesReviewRunKind ||
		len(g.Runs) == 0 || d.RunID == "" || d.InvocationID == "" {
		return fmt.Errorf("%w: 当前目标没有此版本的待审售前草稿", ErrConflict)
	}
	run := g.Runs[len(g.Runs)-1]
	if run.RunID != d.RunID || run.InvocationID != d.InvocationID || run.Kind != presalesReviewRunKind ||
		run.Status != "succeeded" || run.OutcomeStatus != "draft" || run.FinishedAt == nil ||
		run.SpecRevision != g.SpecRevision || run.SuiteID != d.SuiteID || d.SuiteID != g.Suite.SuiteID ||
		run.SuiteRevision != d.SuiteRevision || d.SuiteRevision != g.Suite.SuiteRevision || run.SuiteTarget != d.SuiteTarget {
		return fmt.Errorf("%w: 草稿与当前目标修订、成功运行或套件绑定不一致", ErrConflict)
	}
	if g.PendingQuestion != nil && !isOptionalPresalesReviewScore(g.PendingQuestion, &d) {
		return fmt.Errorf("%w: 请先解决待确认问题", ErrQuestionPending)
	}
	if slices.ContainsFunc(g.Approvals, func(a ApprovalRecord) bool { return a.Decision == ApprovalPending }) {
		return fmt.Errorf("%w: 原目标仍有待审批事项", ErrConflict)
	}
	if decision == DeliveryAccepted {
		digest := presalesDraftDigest(d)
		if len(g.RequiredChecks) != 0 || len(d.Conflicts) != 0 || len(d.Evidence) == 0 || d.Draft == "" || digest == "" ||
			!slices.ContainsFunc(d.Artifacts, func(a ArtifactRef) bool {
				return a.Kind == presalesReviewArtifact && a.Digest == digest
			}) {
			return fmt.Errorf("%w: 草稿缺少完整的独立查证和整体核对依据，请在原目标纠正", ErrConflict)
		}
	}
	return nil
}
