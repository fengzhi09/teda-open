package goalbook

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"teda/internal/goalcheck"
	"time"
)

var transitionAllowed = map[string][]GoalStatus{
	"pause_goal":  {GoalDraft, GoalActive},
	"resume_goal": {GoalPaused},
	"reopen_goal": {GoalCompleted, GoalDraft},
}

func (s *Store) CreateTopic(in CreateTopicInput) (Topic, CommandReceipt, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" || !validOptionalID(in.ID) {
		return Topic{}, CommandReceipt{}, fmt.Errorf("%w: valid topic title and optional id are required", ErrInvalidInput)
	}
	return mutateEntity(s, in.CommandID, "create_topic", "topic", false, in, topicMap, func(st *persisted, now time.Time) (string, string, uint64, string, error) {
		id := resolveID(in.ID, "top")
		if _, exists := st.Topics[id]; exists {
			return "", "", 0, "", fmt.Errorf("%w: topic %q already exists", ErrConflict, id)
		}
		st.Topics[id] = &Topic{
			ID: id, Revision: 1, Title: title,
			Summary: strings.TrimSpace(in.Summary), CreatedAt: now, UpdatedAt: now,
		}
		return id, id, 1, "created topic", nil
	})
}

func (s *Store) GetTopic(topicID string) (Topic, error) {
	return viewEntity(s, "topic", topicID, false, topicMap)
}

func (s *Store) ListTopics() ([]Topic, error) {
	var out []Topic
	err := s.withLockedState(false, func(st *persisted) error {
		out = make([]Topic, 0, len(st.Topics))
		for _, t := range st.Topics {
			out = append(out, *t)
		}
		sortByTimeAndID(out, func(t Topic) time.Time { return t.CreatedAt }, func(t Topic) string { return t.ID })
		return nil
	})
	return out, err
}

func (s *Store) UpdateTopic(in UpdateTopicInput) (Topic, CommandReceipt, error) {
	if strings.TrimSpace(in.TopicID) == "" || (in.Title == nil && in.Summary == nil) || (in.Title != nil && strings.TrimSpace(*in.Title) == "") {
		return Topic{}, CommandReceipt{}, fmt.Errorf("%w: invalid topic update", ErrInvalidInput)
	}
	return mutateEntity(s, in.CommandID, "update_topic", "topic", false, in, topicMap, func(st *persisted, now time.Time) (string, string, uint64, string, error) {
		t, ok := st.Topics[in.TopicID]
		if !ok {
			return "", "", 0, "", fmt.Errorf("%w: topic %q", ErrNotFound, in.TopicID)
		}
		if err := checkExpectedRevision(in.ExpectedRevision, t.Revision, "topic", t.ID); err != nil {
			return "", "", 0, "", err
		}
		if in.Title != nil {
			t.Title = strings.TrimSpace(*in.Title)
		}
		if in.Summary != nil {
			t.Summary = strings.TrimSpace(*in.Summary)
		}
		t.Revision++
		t.UpdatedAt = now
		return t.ID, t.ID, t.Revision, "updated topic", nil
	})
}

func (s *Store) CreateGoal(in CreateGoalInput) (Goal, CommandReceipt, error) {
	if strings.TrimSpace(in.TopicID) == "" || strings.TrimSpace(in.Title) == "" || !validOptionalID(in.ID) {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: topic_id, title and optional valid id are required", ErrInvalidInput)
	}
	if err := goalcheck.ValidateRequiredChecks(in.RequiredChecks); err != nil {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	status := in.Initial
	if status == "" {
		status = GoalActive
	}
	if status != GoalDraft && status != GoalActive {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: initial status must be draft or active", ErrInvalidInput)
	}
	if err := validateSuiteBinding(in.Suite); err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	return mutateEntity(s, in.CommandID, "create_goal", "goal", true, in, goalMap, func(st *persisted, now time.Time) (string, string, uint64, string, error) {
		if _, ok := st.Topics[in.TopicID]; !ok {
			return "", "", 0, "", fmt.Errorf("%w: topic %q", ErrNotFound, in.TopicID)
		}
		id := resolveID(in.ID, "goal")
		if st.Goals[id] != nil || st.Trash[id] != nil {
			return "", "", 0, "", fmt.Errorf("%w: goal %q already exists", ErrConflict, id)
		}
		g := &Goal{
			ID: id, TopicID: in.TopicID, Revision: 1, SpecRevision: 1,
			Title: strings.TrimSpace(in.Title), Objective: strings.TrimSpace(in.Objective),
			Status: status, Suite: stampSuiteBinding(in.Suite, 1),
			Constraints: cleanStrings(in.Constraints), Acceptance: cleanStrings(in.Acceptance),
			RequiredChecks: slices.Clone(in.RequiredChecks), Refs: slices.Clone(in.Refs), CreatedAt: now, UpdatedAt: now,
		}
		appendNote(g, in.Note, in.Author, now)
		st.trackLifecycle(id)
		st.Goals[id] = g
		return id, id, 1, "created goal", nil
	})
}

func (s *Store) GetGoal(goalID string) (Goal, error) {
	return viewEntity(s, "goal", goalID, true, goalMap)
}

func (s *Store) ListGoals(filter GoalFilter) ([]Goal, error) {
	var out []Goal
	err := s.withLockedState(false, func(st *persisted) error {
		for _, g := range st.Goals {
			if (filter.TopicID != "" && g.TopicID != filter.TopicID) ||
				(filter.Status != "" && g.Status != filter.Status) ||
				(filter.SuiteID != "" && (g.Suite == nil || g.Suite.SuiteID != filter.SuiteID)) ||
				(filter.TaskID != "" && !goalHasTask(g, filter.TaskID)) {
				continue
			}
			out = append(out, cloneValue(*g))
		}
		sortByTimeAndID(out, func(g Goal) time.Time { return g.CreatedAt }, func(g Goal) string { return g.ID })
		return nil
	})
	return out, err
}

func (s *Store) FindGoalsByTaskID(taskID string) ([]Goal, error) {
	if strings.TrimSpace(taskID) == "" {
		return nil, fmt.Errorf("%w: task_id is required", ErrInvalidInput)
	}
	return s.ListGoals(GoalFilter{TaskID: taskID})
}

// UpdateGoal 编辑或追加目标内容；规格字段变更会递增 SpecRevision 并使旧待答问题和旧审批失效。
func (s *Store) UpdateGoal(in UpdateGoalInput) (Goal, CommandReceipt, error) {
	if in.RequiredChecks != nil {
		if err := goalcheck.ValidateRequiredChecks(*in.RequiredChecks); err != nil {
			return Goal{}, CommandReceipt{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
	}
	if (in.Suite != nil && in.ClearSuite) || (in.Title != nil && strings.TrimSpace(*in.Title) == "") {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: invalid goal update", ErrInvalidInput)
	}
	if err := validateSuiteBinding(in.Suite); err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	return s.mutateGoal(in.CommandID, "update_goal", in.GoalID, in.ExpectedRevision, guardNotCanceled, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		specChanged := false
		if in.RequiredChecks != nil && !goalcheck.EqualRequiredChecks(g.RequiredChecks, *in.RequiredChecks) {
			if g.Status == GoalCompleted {
				return "", "", fmt.Errorf("%w: reopen the completed goal before revising its required checks", ErrConflict)
			}
			removesScope := slices.ContainsFunc(g.RequiredChecks, func(previous goalcheck.RequiredCheck) bool {
				return !slices.ContainsFunc(*in.RequiredChecks, func(next goalcheck.RequiredCheck) bool {
					return next.ID == previous.ID && next.Scope == previous.Scope && next.VerifierRef == previous.VerifierRef
				})
			})
			if removesScope && (in.Objective == nil || strings.TrimSpace(*in.Objective) == "" || strings.TrimSpace(*in.Objective) == g.Objective) {
				return "", "", fmt.Errorf("%w: changing or removing a required check needs a revised objective", ErrInvalidInput)
			}
			g.RequiredCheckHistory = append(g.RequiredCheckHistory, RequiredCheckRevision{
				SpecRevision: g.SpecRevision, Checks: slices.Clone(g.RequiredChecks), Title: g.Title, Objective: g.Objective,
				Constraints: slices.Clone(g.Constraints), Acceptance: slices.Clone(g.Acceptance),
			})
			g.RequiredChecks = slices.Clone(*in.RequiredChecks)
			specChanged = true
		}
		if in.Title != nil {
			g.Title, specChanged = strings.TrimSpace(*in.Title), true
		}
		if in.Objective != nil {
			g.Objective, specChanged = strings.TrimSpace(*in.Objective), true
		}
		if in.ClearSuite {
			g.Suite, specChanged = nil, true
		} else if in.Suite != nil {
			g.Suite, specChanged = stampSuiteBinding(in.Suite, g.Revision+1), true
		}
		if updateStringList(&g.Constraints, in.ReplaceConstraint, in.Constraints, in.AppendConstraints) {
			specChanged = true
		}
		if updateStringList(&g.Acceptance, in.ReplaceAcceptance, in.Acceptance, in.AppendAcceptance) {
			specChanged = true
		}
		if in.ReplaceRefs || len(in.Refs) > 0 {
			g.Refs, specChanged = slices.Clone(in.Refs), true
		}
		if len(in.AppendRefs) > 0 {
			g.Refs, specChanged = append(g.Refs, in.AppendRefs...), true
		}
		if add := strings.TrimSpace(in.AppendObjective); add != "" {
			if strings.TrimSpace(g.Objective) == "" {
				g.Objective = add
			} else {
				g.Objective = strings.TrimSpace(g.Objective) + "\n" + add
			}
			specChanged = true
		}
		if !appendNote(g, in.AppendNote, in.Author, now) && !specChanged && in.RequiredChecks == nil {
			return "", "", fmt.Errorf("%w: no fields provided to update", ErrInvalidInput)
		}
		if specChanged {
			g.SpecRevision++
			archivePendingQuestion(g, QuestionExpired, "goal spec updated", nil, now)
			closePendingApprovals(g, ApprovalExpired, "goal spec updated", now)
		}
		return g.ID, "updated goal", nil
	})
}

func (s *Store) PauseGoal(in TransitionInput) (Goal, CommandReceipt, error) {
	return s.transitionGoal(in, "pause_goal", GoalPaused)
}

func (s *Store) ResumeGoal(in TransitionInput) (Goal, CommandReceipt, error) {
	return s.transitionGoal(in, "resume_goal", GoalActive)
}

func (s *Store) CancelGoal(in TransitionInput) (Goal, CommandReceipt, error) {
	return s.transitionGoal(in, "cancel_goal", GoalCanceled)
}

func (s *Store) CompleteGoal(in TransitionInput) (Goal, CommandReceipt, error) {
	return s.transitionGoal(in, "complete_goal", GoalCompleted)
}

func (s *Store) ReopenGoal(in TransitionInput) (Goal, CommandReceipt, error) {
	return s.transitionGoal(in, "reopen_goal", GoalActive)
}

func (s *Store) transitionGoal(in TransitionInput, op string, target GoalStatus) (Goal, CommandReceipt, error) {
	return s.mutateGoal(in.CommandID, op, in.GoalID, in.ExpectedRevision, guardNotCanceled, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		if allowed, ok := transitionAllowed[op]; ok && !slices.Contains(allowed, g.Status) {
			return "", "", fmt.Errorf("%w: cannot %s in status %q", ErrConflict, op, g.Status)
		}
		switch op {
		case "reopen_goal":
			if g.Status == GoalDraft {
				g.DraftActivationRevision = g.Revision + 1
			}
		case "complete_goal":
			if len(g.RequiredChecks) > 0 {
				return "", "", fmt.Errorf("%w: required independent checks need explicit delivery acceptance", ErrConflict)
			}
			if g.Status == GoalPaused {
				return "", "", fmt.Errorf("%w: goal %q", ErrGoalPaused, g.ID)
			}
			if g.PendingQuestion != nil {
				return "", "", fmt.Errorf("%w: resolve pending question %q first", ErrQuestionPending, g.PendingQuestion.ID)
			}
			if link, ok := g.ActiveTaskLink(); ok && slices.ContainsFunc(g.Runs, func(r RunRecord) bool {
				return r.TaskID == link.TaskID && r.Kind == codingReviewRunKind
			}) {
				return "", "", fmt.Errorf("%w: managed coding goal requires explicit delivery acceptance", ErrConflict)
			}
		case "cancel_goal":
			archivePendingQuestion(g, QuestionCanceled, "goal canceled", nil, now)
			closePendingApprovals(g, ApprovalCanceled, "goal canceled", now)
		}
		g.Status, g.StatusReason = target, strings.TrimSpace(in.Reason)
		return g.ID, op, nil
	})
}

func (s *Store) LinkTask(in LinkTaskInput) (Goal, CommandReceipt, error) {
	taskID := strings.TrimSpace(in.TaskID)
	if taskID == "" {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: task_id is required", ErrInvalidInput)
	}
	return s.mutateGoal(in.CommandID, "link_task", in.GoalID, in.ExpectedRevision, guardNotCanceled, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		linkGoalTask(g, taskID, strings.TrimSpace(in.InvocationID), strings.TrimSpace(in.Agent), now)
		return taskID, "linked task", nil
	})
}

// StartRun 为目标登记一次执行或复核运行；允许对已完成目标多次运行复核。
func (s *Store) StartRun(in StartRunInput) (Goal, CommandReceipt, error) {
	if !validOptionalID(in.RunID) {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: invalid run_id %q", ErrInvalidInput, in.RunID)
	}
	return s.mutateGoal(in.CommandID, "start_run", in.GoalID, in.ExpectedRevision, guardRunnable, in, func(st *persisted, g *Goal, now time.Time) (string, string, error) {
		runID := resolveID(in.RunID, "run")
		if findRunIndex(g, runID) >= 0 {
			return "", "", fmt.Errorf("%w: run %q already exists", ErrConflict, runID)
		}
		invID := strings.TrimSpace(in.InvocationID)
		if invID != "" {
			for _, goals := range []map[string]*Goal{st.Goals, st.Trash} {
				for otherID, other := range goals {
					if otherID != g.ID && other != nil && slices.ContainsFunc(other.Runs, func(r RunRecord) bool { return r.InvocationID == invID }) {
						return "", "", fmt.Errorf("%w: invocation_id %q already bound to goal %q", ErrIdempotencyMismatch, invID, otherID)
					}
				}
			}
		}
		suiteID, suiteRev := goalSuiteMeta(g)
		run := RunRecord{
			RunID: runID, TaskID: strings.TrimSpace(in.TaskID), InvocationID: invID,
			Agent: strings.TrimSpace(in.Agent), Kind: strings.TrimSpace(in.Kind), Status: "running",
			GoalRevision: g.Revision, SpecRevision: g.SpecRevision, SuiteID: suiteID, SuiteRevision: suiteRev,
			Summary: strings.TrimSpace(in.Summary), StartedAt: now, ContextDigest: strings.TrimSpace(in.ContextDigest), SuiteTarget: in.SuiteTarget,
		}
		g.Runs = append(g.Runs, run)
		linkGoalTask(g, run.TaskID, run.InvocationID, run.Agent, now)
		return runID, "started run", nil
	})
}

func (s *Store) FinishRun(in FinishRunInput) (Goal, CommandReceipt, error) {
	runID, nextStatus := strings.TrimSpace(in.RunID), strings.TrimSpace(in.Status)
	if runID == "" || nextStatus == "" || nextStatus == "running" {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: run_id and terminal status are required", ErrInvalidInput)
	}
	if in.Delivery != nil {
		if nextStatus != "succeeded" {
			return Goal{}, CommandReceipt{}, fmt.Errorf("%w: delivery can only be committed with succeeded run", ErrInvalidInput)
		}
		if err := validateDeliveryInput(*in.Delivery); err != nil {
			return Goal{}, CommandReceipt{}, err
		}
		if dRun := strings.TrimSpace(in.Delivery.RunID); dRun != "" && dRun != runID {
			return Goal{}, CommandReceipt{}, fmt.Errorf("%w: delivery run_id %q mismatches %q", ErrInvalidInput, dRun, runID)
		}
	}
	return s.mutateGoal(in.CommandID, "finish_run", in.GoalID, in.ExpectedRevision, guardNone, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		idx := findRunIndex(g, runID)
		if idx < 0 {
			return "", "", fmt.Errorf("%w: run %q", ErrNotFound, runID)
		}
		run := &g.Runs[idx]
		// 终态不可被其他命令覆盖；仅保留历史 "passed" 归一为 "succeeded" 的兼容迁移。
		if (run.FinishedAt != nil || run.Status != "running") && !(in.Delivery == nil && run.Status == "passed" && nextStatus == "succeeded") {
			return "", "", fmt.Errorf("%w: run %q already finished with status %q", ErrConflict, runID, run.Status)
		}
		if nextStatus != "succeeded" && runHasActiveDelivery(g, runID) {
			return "", "", fmt.Errorf("%w: cannot mark delivered run %q as %q", ErrConflict, runID, nextStatus)
		}

		resultID, summaryText := runID, "finished run"
		if in.Delivery != nil {
			dIn := cloneValue(*in.Delivery)
			dIn.RunID = runID
			if strings.TrimSpace(dIn.InvocationID) == "" {
				dIn.InvocationID = run.InvocationID
			}
			dlvID, err := appendDelivery(g, dIn, in.SupersedePrior, now)
			if err != nil {
				return "", "", err
			}
			resultID, summaryText = dlvID, "finished run with delivery"
		}

		run.Status, run.FinishedAt = nextStatus, &now
		setNonEmptyTrimmed(&run.Summary, in.Summary)
		setNonEmptyTrimmed(&run.OutcomeStatus, in.OutcomeStatus)
		setNonEmptyTrimmed(&run.OutcomeError, in.OutcomeError)
		return resultID, summaryText, nil
	})
}

// RecordDelivery 追加新版本交付物，保留全部旧版本产物与来源。
func (s *Store) RecordDelivery(in RecordDeliveryInput) (Goal, CommandReceipt, error) {
	dIn := in.Delivery
	if err := validateDeliveryInput(dIn); err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	return s.mutateGoal(in.CommandID, "record_delivery", in.GoalID, in.ExpectedRevision, guardNotCanceled, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		// 有效交付绑定运行标识时，禁止挂接到不存在或非成功终态的运行，避免失败运行产生未计量成功草稿。
		targetStatus := dIn.Status
		if targetStatus == "" {
			targetStatus = DeliveryReady
		}
		if runID := strings.TrimSpace(dIn.RunID); runID != "" && isActiveDeliveryStatus(targetStatus) {
			idx := findRunIndex(g, runID)
			if idx < 0 {
				return "", "", fmt.Errorf("%w: run %q", ErrNotFound, runID)
			}
			if st := g.Runs[idx].Status; st != "running" && st != "succeeded" && st != "passed" {
				return "", "", fmt.Errorf("%w: cannot record delivery for non-succeeded run %q (%s)", ErrConflict, runID, st)
			}
		}
		dlvID, err := appendDelivery(g, dIn, in.SupersedePrior, now)
		if err != nil {
			return "", "", err
		}
		return dlvID, "recorded delivery", nil
	})
}

func (s *Store) WithdrawDelivery(in WithdrawDeliveryInput) (Goal, CommandReceipt, error) {
	if strings.TrimSpace(in.DeliveryID) == "" {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: delivery_id is required", ErrInvalidInput)
	}
	return s.mutateGoal(in.CommandID, "withdraw_delivery", in.GoalID, in.ExpectedRevision, guardNone, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		idx := slices.IndexFunc(g.Deliveries, func(d Delivery) bool { return d.ID == in.DeliveryID })
		if idx < 0 {
			return "", "", fmt.Errorf("%w: delivery %q", ErrNotFound, in.DeliveryID)
		}
		if g.Deliveries[idx].Review != nil {
			return "", "", fmt.Errorf("%w: delivery %q already reviewed", ErrConflict, in.DeliveryID)
		}
		g.Deliveries[idx].Status, g.Deliveries[idx].UpdatedAt = DeliveryWithdrawn, now
		setNonEmptyTrimmed(&g.Deliveries[idx].WithdrawnReason, in.Reason)
		return in.DeliveryID, "withdrew delivery", nil
	})
}

// DeliveryWithdrawnReason 返回交付的显式撤回原因；
// 仅当交付处于 withdrawn 且存在独立 WithdrawnReason 时返回，绝不回退读取可信来源 SourceNote。
func DeliveryWithdrawnReason(d Delivery) string {
	if d.Status != DeliveryWithdrawn {
		return ""
	}
	return strings.TrimSpace(d.WithdrawnReason)
}

func (s *Store) RecordScore(in RecordScoreInput) (Goal, CommandReceipt, error) {
	raterKind := in.RaterKind
	if raterKind == "" {
		raterKind = RaterUser
	}
	spec := ScoreSpec{Min: in.Min, Max: in.Max, Step: in.Step, AllowSkip: true}
	if spec.Min == 0 && spec.Max == 0 && spec.Step == 0 {
		spec = ScoreSpec{Min: 1, Max: 5, Step: 1, AllowSkip: true}
	}
	if err := validateScoreSpec(&spec); err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	if err := validateScoreAnswer(&spec, in.Skipped, in.Value); err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	return s.mutateGoal(in.CommandID, "record_score", in.GoalID, in.ExpectedRevision, guardNotCanceled, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		dlvID, dlvVer, err := resolveDeliveryRef(g, in.DeliveryID, in.DeliveryVersion)
		if err != nil {
			return "", "", err
		}
		spec.DeliveryID, spec.DeliveryVersion, spec.RaterKind = dlvID, dlvVer, raterKind
		sc := newScoreRecord(g, &spec, "", in.RaterID, in.Skipped, in.Value, in.Comment, now)
		g.Scores = append(g.Scores, sc)
		return sc.ID, "recorded score", nil
	})
}

func (s *Store) RequestApproval(in RequestApprovalInput) (Goal, CommandReceipt, error) {
	if strings.TrimSpace(in.Action) == "" || !validOptionalID(in.ApprovalID) {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: action and optional valid approval_id are required", ErrInvalidInput)
	}
	return s.mutateGoal(in.CommandID, "request_approval", in.GoalID, in.ExpectedRevision, guardRunnable, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		apID := resolveID(in.ApprovalID, "apr")
		if slices.ContainsFunc(g.Approvals, func(a ApprovalRecord) bool { return a.ID == apID }) {
			return "", "", fmt.Errorf("%w: approval %q already exists", ErrConflict, apID)
		}
		g.Approvals = append(g.Approvals, ApprovalRecord{
			ID: apID, GoalID: g.ID, GoalRevision: g.Revision, RequestID: strings.TrimSpace(in.RequestID),
			Action: strings.TrimSpace(in.Action), Scope: strings.TrimSpace(in.Scope),
			Summary: strings.TrimSpace(in.Summary), Decision: ApprovalPending, CreatedAt: now,
		})
		return apID, "requested approval", nil
	})
}

func (s *Store) DecideApproval(in DecideApprovalInput) (Goal, CommandReceipt, error) {
	if strings.TrimSpace(in.ApprovalID) == "" || (in.Decision != ApprovalApproved && in.Decision != ApprovalRejected && in.Decision != ApprovalCanceled) {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: valid approval_id and decision are required", ErrInvalidInput)
	}
	return s.mutateGoal(in.CommandID, "decide_approval", in.GoalID, in.ExpectedRevision, guardRunnable, in, func(_ *persisted, g *Goal, now time.Time) (string, string, error) {
		idx := slices.IndexFunc(g.Approvals, func(a ApprovalRecord) bool { return a.ID == in.ApprovalID })
		if idx < 0 {
			return "", "", fmt.Errorf("%w: approval %q", ErrNotFound, in.ApprovalID)
		}
		ap := &g.Approvals[idx]
		if ap.Decision != ApprovalPending {
			return "", "", fmt.Errorf("%w: approval %q is %s", ErrApprovalClosed, ap.ID, ap.Decision)
		}
		if in.ExpectedGoalRevision > 0 && in.ExpectedGoalRevision != ap.GoalRevision {
			return "", "", fmt.Errorf("%w: approval %q bound to goal revision %d", ErrConflict, ap.ID, ap.GoalRevision)
		}
		ap.Decision, ap.DecidedBy, ap.Reason, ap.DecidedAt = in.Decision, strings.TrimSpace(in.DecidedBy), strings.TrimSpace(in.Reason), &now
		return ap.ID, "decided approval", nil
	})
}

func validateDeliveryInput(d Delivery) error {
	if d.Review != nil {
		return fmt.Errorf("%w: delivery review requires an explicit review command", ErrInvalidInput)
	}
	if strings.TrimSpace(d.Kind) == "" || !validOptionalID(d.ID) {
		return fmt.Errorf("%w: delivery kind and optional valid id are required", ErrInvalidInput)
	}
	return nil
}

func isActiveDeliveryStatus(st DeliveryStatus) bool {
	return st == DeliveryReady || st == DeliveryDraft
}

func findRunIndex(g *Goal, runID string) int {
	return slices.IndexFunc(g.Runs, func(r RunRecord) bool { return r.RunID == runID })
}

func runHasActiveDelivery(g *Goal, runID string) bool {
	return slices.ContainsFunc(g.Deliveries, func(d Delivery) bool {
		return d.RunID == runID && isActiveDeliveryStatus(d.Status)
	})
}

func appendDelivery(g *Goal, dIn Delivery, supersedePrior bool, now time.Time) (string, error) {
	dlvID := resolveID(dIn.ID, "dlv")
	nextVer := 1
	for _, d := range g.Deliveries {
		if d.ID == dlvID {
			return "", fmt.Errorf("%w: delivery %q already exists", ErrConflict, dlvID)
		}
		if d.Version >= nextVer {
			nextVer = d.Version + 1
		}
	}
	if supersedePrior {
		for i := range g.Deliveries {
			if isActiveDeliveryStatus(g.Deliveries[i].Status) {
				g.Deliveries[i].Status, g.Deliveries[i].UpdatedAt = DeliverySuperseded, now
			}
		}
	}
	suiteID, suiteRev := goalSuiteMeta(g)
	d := cloneValue(dIn)
	if d.Kind == codingReviewDeliveryKind {
		d.RequiredChecks = slices.Clone(g.RequiredChecks)
	}
	if idx := findRunIndex(g, dIn.RunID); idx >= 0 {
		d.SuiteTarget = g.Runs[idx].SuiteTarget
	}
	d.ID, d.Version, d.Kind = dlvID, nextVer, strings.TrimSpace(d.Kind)
	if d.Status == "" {
		d.Status = DeliveryReady
	}
	d.GoalRevision, d.SuiteID, d.SuiteRevision = g.Revision, suiteID, suiteRev
	d.RunID, d.TaskID, d.InvocationID = strings.TrimSpace(d.RunID), strings.TrimSpace(d.TaskID), strings.TrimSpace(d.InvocationID)
	d.Summary, d.SourceNote = strings.TrimSpace(d.Summary), strings.TrimSpace(d.SourceNote)
	d.WithdrawnReason = strings.TrimSpace(d.WithdrawnReason)
	d.PendingChecks = cleanStrings(d.PendingChecks)
	d.CreatedAt, d.UpdatedAt = now, now
	g.Deliveries = append(g.Deliveries, d)
	linkGoalTask(g, d.TaskID, d.InvocationID, "", now)
	return dlvID, nil
}

func newScoreRecord(g *Goal, spec *ScoreSpec, questionID, raterID string, skipped bool, val *float64, comment string, now time.Time) ScoreRecord {
	return ScoreRecord{
		ID: newID("scr"), GoalID: g.ID, GoalRevision: g.Revision,
		DeliveryID: spec.DeliveryID, DeliveryVersion: spec.DeliveryVersion,
		QuestionID: questionID, RaterKind: spec.RaterKind, RaterID: strings.TrimSpace(raterID),
		Skipped: skipped, Value: copyPtr(val),
		Min: spec.Min, Max: spec.Max, Step: spec.Step,
		Comment: strings.TrimSpace(comment), RecordedAt: now,
	}
}

func validateSuiteBinding(b *SuiteBinding) error {
	if b != nil && (strings.TrimSpace(b.SuiteID) == "" || strings.TrimSpace(b.SuiteRevision) == "") {
		return fmt.Errorf("%w: suite_id and suite_revision are required", ErrInvalidInput)
	}
	return nil
}

// stampSuiteBinding 在提交锁内深拷贝套件绑定并固定生效目标修订，同时将修订号补入选用依据。
func stampSuiteBinding(b *SuiteBinding, goalRev uint64) *SuiteBinding {
	if b == nil {
		return nil
	}
	var dims *Dimensions
	if b.Dimensions != nil {
		cp := Dimensions{
			Deliverable:  strings.TrimSpace(b.Dimensions.Deliverable),
			Intent:       strings.TrimSpace(b.Dimensions.Intent),
			Stage:        strings.TrimSpace(b.Dimensions.Stage),
			DomainObject: strings.TrimSpace(b.Dimensions.DomainObject),
		}
		if !cp.IsEmpty() {
			dims = &cp
		}
	}
	cp := &SuiteBinding{
		SuiteID:         strings.TrimSpace(b.SuiteID),
		SuiteRevision:   strings.TrimSpace(b.SuiteRevision),
		Digest:          strings.TrimSpace(b.Digest),
		Name:            strings.TrimSpace(b.Name),
		Dimensions:      dims,
		SelectionReason: strings.TrimSpace(b.SelectionReason),
		GoalRevision:    b.GoalRevision,
	}
	if goalRev > 0 {
		cp.GoalRevision = goalRev
		if cp.SelectionReason != "" && !strings.Contains(cp.SelectionReason, "目标修订") {
			cp.SelectionReason = fmt.Sprintf("%s（目标修订 %d）", cp.SelectionReason, goalRev)
		}
	}
	return cp
}

func goalSuiteMeta(g *Goal) (string, string) {
	if g.Suite == nil {
		return "", ""
	}
	return g.Suite.SuiteID, g.Suite.SuiteRevision
}

func appendNote(g *Goal, text, author string, now time.Time) bool {
	note := strings.TrimSpace(text)
	if note == "" {
		return false
	}
	g.Notes = append(g.Notes, NoteEntry{Text: note, Author: strings.TrimSpace(author), CreatedAt: now})
	return true
}

func setNonEmptyTrimmed(dst *string, val string) {
	if s := strings.TrimSpace(val); s != "" {
		*dst = s
	}
}

func linkGoalTask(g *Goal, taskID, invID, agent string, now time.Time) {
	if taskID == "" {
		return
	}
	suiteID, suiteRev := goalSuiteMeta(g)
	link := TaskLink{
		TaskID: taskID, InvocationID: invID, Agent: agent,
		GoalRevision: g.Revision, SpecRevision: g.SpecRevision,
		SuiteID: suiteID, SuiteRevision: suiteRev, LinkedAt: now,
	}
	if idx := slices.IndexFunc(g.TaskLinks, func(l TaskLink) bool {
		return l.TaskID == link.TaskID && l.InvocationID == link.InvocationID
	}); idx >= 0 {
		if link.Agent == "" {
			link.Agent = g.TaskLinks[idx].Agent
		}
		g.TaskLinks[idx] = link
		return
	}
	g.TaskLinks = append(g.TaskLinks, link)
}

// LatestTaskLink 按修订、关联时间与写入顺序返回目标在指定套件下最新的一条任务关联；suiteID 为空时不限套件。
func (g Goal) LatestTaskLink(suiteID string) (TaskLink, bool) {
	suiteID = strings.TrimSpace(suiteID)
	var (
		best  TaskLink
		found bool
	)
	for _, l := range g.TaskLinks {
		if strings.TrimSpace(l.TaskID) == "" {
			continue
		}
		if suiteID != "" && l.SuiteID != suiteID {
			continue
		}
		if !found || taskLinkNewer(l, best) {
			best = l
			found = true
		}
	}
	return best, found
}

// ActiveTaskLink 返回目标当前有效的任务关联：已取消、套件不匹配或规格修订冲突时返回 false。
func (g Goal) ActiveTaskLink() (TaskLink, bool) {
	if g.Status == GoalCanceled {
		return TaskLink{}, false
	}
	suiteID, suiteRev := goalSuiteMeta(&g)
	link, ok := g.LatestTaskLink(suiteID)
	if !ok {
		return TaskLink{}, false
	}
	if suiteRev != "" && link.SuiteRevision != "" && link.SuiteRevision != suiteRev {
		return TaskLink{}, false
	}
	if link.SpecRevision > 0 && g.SpecRevision > 0 && link.SpecRevision != g.SpecRevision {
		return TaskLink{}, false
	}
	return link, true
}

func taskLinkNewer(a, b TaskLink) bool {
	if a.GoalRevision != b.GoalRevision {
		return a.GoalRevision > b.GoalRevision
	}
	if !a.LinkedAt.Equal(b.LinkedAt) {
		return a.LinkedAt.After(b.LinkedAt)
	}
	return true
}

func goalHasTask(g *Goal, taskID string) bool {
	return slices.ContainsFunc(g.TaskLinks, func(l TaskLink) bool { return l.TaskID == taskID }) ||
		slices.ContainsFunc(g.Runs, func(r RunRecord) bool { return r.TaskID == taskID }) ||
		slices.ContainsFunc(g.Deliveries, func(d Delivery) bool { return d.TaskID == taskID })
}

func resolveDeliveryRef(g *Goal, dlvID string, dlvVer int) (string, int, error) {
	dlvID = strings.TrimSpace(dlvID)
	for _, d := range g.Deliveries {
		if dlvID != "" && d.ID == dlvID {
			if dlvVer > 0 && dlvVer != d.Version {
				return "", 0, fmt.Errorf("%w: delivery %q version mismatch", ErrConflict, dlvID)
			}
			return d.ID, d.Version, nil
		}
		if dlvID == "" && dlvVer > 0 && d.Version == dlvVer {
			return d.ID, d.Version, nil
		}
	}
	if dlvID != "" || dlvVer > 0 {
		return "", 0, fmt.Errorf("%w: delivery %q (v%d)", ErrNotFound, dlvID, dlvVer)
	}
	return "", 0, nil
}

func updateStringList(dst *[]string, replace bool, items, appendItems []string) bool {
	changed := false
	if replace || len(items) > 0 {
		*dst, changed = cleanStrings(items), true
	}
	if len(appendItems) > 0 {
		*dst, changed = appendUniqueStrings(*dst, appendItems), true
	}
	return changed
}

func cleanStrings(in []string) []string {
	var out []string
	for _, v := range in {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func appendUniqueStrings(base, extra []string) []string {
	out := slices.Clone(base)
	seen := make(map[string]struct{}, len(out))
	for _, v := range out {
		seen[v] = struct{}{}
	}
	for _, v := range extra {
		if s := strings.TrimSpace(v); s != "" {
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	return out
}

func trustedSecretArchiveReason(status QuestionStatus, reason string, delivery *SecretDeliveryRecord) string {
	switch reason {
	case "",
		"expired",
		"replaced by newer question",
		"goal spec updated",
		"goal canceled",
		secretCancelReasonDefault,
		secretCancelReasonUncertain,
		secretAnswerCancelReason,
		secretAnswerUncertainReason,
		secretResolveConfirmed,
		secretResolveNotReceived:
		if reason == "" && status != QuestionAnswered {
			break
		}
		return reason
	}
	switch status {
	case QuestionCanceled:
		if delivery != nil && delivery.State == SecretDeliveryUncertain {
			return secretCancelReasonUncertain
		}
		return secretCancelReasonDefault
	case QuestionExpired:
		return "expired"
	case QuestionSuperseded:
		return "replaced by newer question"
	default:
		return ""
	}
}

func archivePendingQuestion(g *Goal, status QuestionStatus, reason string, ans *AnswerRecord, now time.Time) {
	if g.PendingQuestion == nil {
		return
	}
	q := *g.PendingQuestion
	if q.Kind == QuestionSecret {
		reason = trustedSecretArchiveReason(status, reason, q.SecretDelivery)
		if ans == nil {
			if q.SecretDelivery != nil && q.SecretDelivery.State == SecretDeliveryUncertain {
				ans = &AnswerRecord{SecretOutcome: SecretUncertain, Canceled: status == QuestionCanceled, AnsweredAt: now}
			} else if status == QuestionCanceled {
				ans = &AnswerRecord{SecretOutcome: SecretCanceled, Canceled: true, AnsweredAt: now}
			}
		}
		if ans != nil {
			// 凭据题归档答复绝不携带非凭据自由文本字段，且取消/未确认态绝不能变成已交付。
			ans.SelectedIDs = nil
			ans.UsedCustom = false
			ans.CustomText = ""
			ans.Text = ""
			ans.Skipped = false
			ans.ScoreValue = nil
			if ans.Actor != "trusted_host" {
				ans.Actor = ""
			}
			if status == QuestionCanceled && ans.SecretOutcome == SecretProvided {
				if q.SecretDelivery != nil && q.SecretDelivery.State == SecretDeliveryUncertain {
					ans.SecretOutcome = SecretUncertain
				} else {
					ans.SecretOutcome = SecretCanceled
				}
				ans.SecretRef = ""
				ans.Canceled = true
			}
		}
	}
	q.Status, q.StatusReason, q.Answer, q.ResolvedAt = status, reason, ans, &now
	g.QuestionHistory = append(g.QuestionHistory, q)
	g.PendingQuestion = nil
}

func closePendingApprovals(g *Goal, decision ApprovalDecision, reason string, now time.Time) {
	for i := range g.Approvals {
		if g.Approvals[i].Decision == ApprovalPending {
			g.Approvals[i].Decision, g.Approvals[i].Reason, g.Approvals[i].DecidedAt = decision, reason, &now
		}
	}
}

func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func validateScoreSpec(spec *ScoreSpec) error {
	if spec == nil || !isFinite(spec.Min) || !isFinite(spec.Max) || !isFinite(spec.Step) ||
		spec.Max <= spec.Min || spec.Step <= 0 || spec.Step > spec.Max-spec.Min+1e-9 {
		return fmt.Errorf("%w: invalid score spec bounds or step", ErrInvalidInput)
	}
	return nil
}

func validateScoreAnswer(spec *ScoreSpec, skipped bool, value *float64) error {
	if skipped {
		if !spec.AllowSkip || value != nil {
			return fmt.Errorf("%w: invalid skipped score", ErrInvalidInput)
		}
		return nil
	}
	if value == nil || !isFinite(*value) {
		return fmt.Errorf("%w: score value is required", ErrInvalidInput)
	}
	v := *value
	if v < spec.Min-1e-9 || v > spec.Max+1e-9 {
		return fmt.Errorf("%w: score value %v out of range [%v, %v]", ErrInvalidInput, v, spec.Min, spec.Max)
	}
	steps := (v - spec.Min) / spec.Step
	if math.Abs(steps-math.Round(steps)) > 1e-9 {
		return fmt.Errorf("%w: score value %v does not match step %v", ErrInvalidInput, v, spec.Step)
	}
	return nil
}
