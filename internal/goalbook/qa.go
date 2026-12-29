package goalbook

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxSecretTTLSeconds         = 3600
	secretCancelReasonDefault   = "secret question canceled"
	secretCancelReasonUncertain = "unconfirmed secret delivery safely ended"
	secretAnswerCancelReason    = "canceled by user"
	secretAnswerUncertainReason = "unconfirmed secret delivery safely ended by user"
	secretResolveConfirmed      = "confirmed by trusted receiver"
	secretResolveNotReceived    = "receiver confirmed delivery not received"
)

// AskSecret 供受信宿主服务发起凭据输入，强制 TrustedHost=true 且题型为 secret。
func (s *Store) AskSecret(in AskInput) (Goal, CommandReceipt, error) {
	in.Kind = QuestionSecret
	in.TrustedHost = true
	return s.Ask(in)
}

// Ask 在目标下建立唯一的当前待答问题；已有未答问题时默认拒绝，除非 ReplacePending 为 true。
func (s *Store) Ask(in AskInput) (Goal, CommandReceipt, error) {
	if strings.TrimSpace(in.Prompt) == "" || !in.Kind.Known() || !validOptionalID(in.QuestionID) {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: valid prompt, kind and optional question_id are required", ErrInvalidInput)
	}
	if err := s.validateAskInput(in); err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	fingerprint := any(in)
	if in.Continuation != nil {
		fingerprint = struct {
			AskInput
			Continuation *QuestionContinuation
		}{in, in.Continuation}
	}
	return s.mutateGoal(in.CommandID, "ask_question", in.GoalID, in.ExpectedRevision, guardRunnable, fingerprint, func(st *persisted, g *Goal, now time.Time) (string, string, error) {
		if c := in.Continuation; c != nil {
			if in.CommandID == "" || in.ReplacePending || c.ConsumedAt != nil || c.ResumedAt != nil || c.PlanDigest != "" ||
				!c.QuestionWait.Valid() || !validOptionalID(c.InvocationID) || c.InvocationID == "" || c.GrantDigest == "" ||
				!c.matches(*g) || c.OriginalRevision != g.Revision ||
				(in.Kind != QuestionText && in.Kind != QuestionSingle && in.Kind != QuestionMulti) {
				return "", "", fmt.Errorf("%w: invalid question continuation", ErrInvalidInput)
			}
		}
		if g.PendingQuestion != nil && isQuestionExpired(g.PendingQuestion, now) {
			archivePendingQuestion(g, QuestionExpired, "expired", nil, now)
		}
		if g.PendingQuestion != nil {
			if !in.ReplacePending {
				return "", "", fmt.Errorf("%w: %q", ErrQuestionPending, g.PendingQuestion.ID)
			}
			archivePendingQuestion(g, QuestionSuperseded, "replaced by newer question", nil, now)
		}
		qID := resolveID(in.QuestionID, "q")
		if owner, _ := locateQuestion(st, qID); owner != "" {
			return "", "", fmt.Errorf("%w: question_id %q already exists", ErrConflict, qID)
		}

		spec := cloneValue(in.QuestionSpec)
		spec.Subject, spec.RequestID = strings.TrimSpace(spec.Subject), strings.TrimSpace(spec.RequestID)
		spec.Prompt, spec.Purpose = strings.TrimSpace(spec.Prompt), strings.TrimSpace(spec.Purpose)
		switch spec.Kind {
		case QuestionScore:
			dlvID, dlvVer, err := resolveDeliveryRef(g, spec.Score.DeliveryID, spec.Score.DeliveryVersion)
			if err != nil {
				return "", "", err
			}
			spec.Score.DeliveryID, spec.Score.DeliveryVersion = dlvID, dlvVer
			if spec.Score.RaterKind == "" {
				spec.Score.RaterKind = RaterUser
			}
		case QuestionSecret:
			spec.Secret.SinkID = strings.TrimSpace(spec.Secret.SinkID)
			spec.Secret.ReceiverService = strings.TrimSpace(spec.Secret.ReceiverService)
			spec.Secret.Purpose = strings.TrimSpace(spec.Secret.Purpose)
			ttlExp := now.Add(time.Duration(spec.Secret.TTLSeconds) * time.Second)
			if spec.ExpiresAt == nil || ttlExp.Before(*spec.ExpiresAt) {
				spec.ExpiresAt = &ttlExp
			}
		}
		if spec.ExpiresAt != nil {
			u := spec.ExpiresAt.UTC()
			if !u.After(now) {
				return "", "", fmt.Errorf("%w: expires_at must be in the future", ErrInvalidInput)
			}
			spec.ExpiresAt = &u
		}

		g.PendingQuestion = &Question{
			ID: qID, GoalID: g.ID, TopicID: g.TopicID,
			GoalRevision: g.Revision + 1, SpecRevision: g.SpecRevision,
			QuestionRevision: uint64(len(g.QuestionHistory)) + 1,
			QuestionSpec:     spec,
			Continuation:     cloneValue(in.Continuation),
			Status:           QuestionPending, CreatedAt: now,
		}
		return qID, "asked question", nil
	})
}

func (s *Store) CancelQuestion(in CancelQuestionInput) (Goal, CommandReceipt, error) {
	if strings.TrimSpace(in.GoalID) == "" || strings.TrimSpace(in.QuestionID) == "" {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: goal_id and question_id are required", ErrInvalidInput)
	}
	var (
		out Goal
		rec CommandReceipt
	)
	err := s.withLockedState(true, func(st *persisted) error {
		fp := in
		if isGoalQuestionSecret(st, in.GoalID, in.QuestionID) {
			// 凭据题取消无条件丢弃调用方自由备注，绝不写入状态、历史或请求指纹。
			fp.Reason = ""
		}
		reqHash, err := hashRequest("cancel_question", fp)
		if err != nil {
			return err
		}
		if in.CommandID != "" {
			if existing, ok := st.Commands[in.CommandID]; ok {
				if existing.Operation != "cancel_question" || existing.RequestHash != reqHash {
					return fmt.Errorf("%w: %q", ErrIdempotencyMismatch, in.CommandID)
				}
				existing.Replayed = true
				rec = existing
				var loadErr error
				out, loadErr = lookupEntity(goalMap(st), "goal", existing.TargetID, true)
				return loadErr
			}
		}

		g, ok := st.Goals[in.GoalID]
		if !ok {
			return fmt.Errorf("%w: goal %q", ErrNotFound, in.GoalID)
		}
		if err := checkExpectedRevision(in.ExpectedRevision, g.Revision, "goal", g.ID); err != nil {
			return err
		}
		if g.PendingQuestion == nil || g.PendingQuestion.ID != in.QuestionID {
			return classifyMissingPending(st, g.ID, in.QuestionID)
		}

		st.trackLifecycle(g.ID)
		now := s.cfg.now().UTC()
		q := g.PendingQuestion
		qID := q.ID
		reason := strings.TrimSpace(in.Reason)
		var ans *AnswerRecord
		if q.Kind == QuestionSecret {
			outcome := SecretCanceled
			reason = secretCancelReasonDefault
			if q.SecretDelivery != nil && q.SecretDelivery.State == SecretDeliveryUncertain {
				outcome = SecretUncertain
				reason = secretCancelReasonUncertain
			}
			ans = &AnswerRecord{SecretOutcome: outcome, Canceled: true, AnsweredAt: now}
		}
		archivePendingQuestion(g, QuestionCanceled, reason, ans, now)
		g.Revision++
		g.UpdatedAt = now
		st.StoreSeq++
		rec = CommandReceipt{
			CommandID: in.CommandID, Operation: "cancel_question", TargetID: g.ID,
			ResultID: qID, Revision: g.Revision, RequestHash: reqHash, Summary: "canceled question", CreatedAt: now,
		}
		if in.CommandID != "" {
			st.Commands[in.CommandID] = rec
		}
		if err := validateState(st); err != nil {
			return err
		}
		if err := s.persistState(st); err != nil {
			return err
		}
		out = cloneValue(*g)
		return nil
	})
	if err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	return out, rec, nil
}

// ResolveUncertainSecret 供进程内受信宿主按已确认的真实接收状态安全结束未确认的凭据待答，
// 结束后目标解除阻塞并允许另行发起新提问；UI 或普通 JSON 调用禁止设置 TrustedHost，严禁越权核准。
func (s *Store) ResolveUncertainSecret(in ResolveUncertainSecretInput) (Goal, CommandReceipt, error) {
	if !in.TrustedHost {
		return Goal{}, CommandReceipt{}, ErrUntrustedSecret
	}
	if strings.TrimSpace(in.QuestionID) == "" || strings.TrimSpace(in.DeliveryID) == "" || strings.TrimSpace(in.SinkID) == "" {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: question_id, delivery_id and sink_id are required", ErrInvalidInput)
	}
	if in.Received && strings.TrimSpace(in.RefID) == "" {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: ref_id is required when confirming secret receipt", ErrInvalidInput)
	}
	// 凭据未确认交付结案一律丢弃外部自由备注与任意 ref_id，绝不进入请求哈希、落盘记录或回显，
	// 确认已收讫时统一按本地已绑定的 delivery_id 派生非敏感收讫引用。
	in.Reason = ""
	in.RefID = ""
	return s.mutateGoal(in.CommandID, "resolve_uncertain_secret", in.GoalID, in.ExpectedRevision, guardNone, in, func(st *persisted, g *Goal, now time.Time) (string, string, error) {
		if g.PendingQuestion == nil || g.PendingQuestion.ID != in.QuestionID {
			return "", "", classifyMissingPending(st, g.ID, in.QuestionID)
		}
		q := g.PendingQuestion
		if q.Kind != QuestionSecret || q.Secret == nil || q.Secret.SinkID != strings.TrimSpace(in.SinkID) {
			return "", "", fmt.Errorf("%w: question %q does not belong to sink %q", ErrUntrustedSecret, q.ID, in.SinkID)
		}
		if q.SecretDelivery == nil || q.SecretDelivery.State != SecretDeliveryUncertain || q.SecretDelivery.DeliveryID != strings.TrimSpace(in.DeliveryID) {
			return "", "", fmt.Errorf("%w: question %q has no matching uncertain delivery %q", ErrConflict, q.ID, in.DeliveryID)
		}
		qID := q.ID
		if in.Received {
			q.SecretDelivery.State = SecretDeliveryDelivered
			q.SecretDelivery.Reason = "confirmed_by_trusted_receiver"
			ans := &AnswerRecord{
				Actor:         "trusted_host",
				SecretOutcome: SecretProvided,
				SecretRef:     localSecretReceiptRef(q.SecretDelivery.DeliveryID),
				AnsweredAt:    now,
			}
			archivePendingQuestion(g, QuestionAnswered, secretResolveConfirmed, ans, now)
			return qID, "confirmed secret delivery", nil
		}
		q.SecretDelivery.Reason = "receiver_confirmed_not_received"
		ans := &AnswerRecord{
			Actor:         "trusted_host",
			SecretOutcome: SecretUnavailable,
			Canceled:      true,
			AnsweredAt:    now,
		}
		archivePendingQuestion(g, QuestionCanceled, secretResolveNotReceived, ans, now)
		return qID, "closed unreceived secret delivery", nil
	})
}

// Answer 提交对当前待答问题的答复；回答任何问题绝不改变人工审批状态。
// 凭据明文仅在进程内交由已登记 SecretSink 消费，绝不进入持久文件、指纹或普通 DTO。
// 对非取消的凭据题，严格采用“先落盘待核对状态 → 锁外单次交付 → 按明确结果收敛”的两阶段持久化，
// 防止进程在交付与记账之间退出或重启后重复派发同一凭据题。
func (s *Store) Answer(ctx context.Context, in AnswerInput) (Goal, CommandReceipt, error) {
	if strings.TrimSpace(in.GoalID) == "" || strings.TrimSpace(in.QuestionID) == "" {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: goal_id and question_id are required", ErrInvalidInput)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var (
		out                 Goal
		rec                 CommandReceipt
		reqHash             string
		needsSecretDelivery bool
		sink                SecretSink
		delivery            SecretDelivery
		sinkID              string
		deliveryID          string
	)

	err := s.withLockedState(true, func(st *persisted) error {
		fpIn := in
		hasSecret := in.SecretValue != ""
		if isGoalQuestionSecret(st, in.GoalID, in.QuestionID) {
			// 凭据题无条件剥离非凭据自由文本字段，防止误贴凭据进入请求指纹或持久化记录。
			fpIn.Actor = ""
			fpIn.SelectedIDs = nil
			fpIn.UseCustom = false
			fpIn.CustomText = ""
			fpIn.Text = ""
			fpIn.Skipped = false
			fpIn.ScoreValue = nil
			fpIn.ScoreComment = ""
			if in.Canceled {
				hasSecret = false
			}
		}
		var hashErr error
		reqHash, hashErr = hashRequest("answer_question", struct {
			AnswerInput
			HasSecret bool `json:"has_secret,omitempty"`
		}{AnswerInput: fpIn, HasSecret: hasSecret})
		if hashErr != nil {
			return hashErr
		}

		if in.CommandID != "" {
			if existing, ok := st.Commands[in.CommandID]; ok {
				if existing.Operation != "answer_question" || existing.RequestHash != reqHash {
					return fmt.Errorf("%w: %q", ErrIdempotencyMismatch, in.CommandID)
				}
				existing.Replayed = true
				rec = existing
				var loadErr error
				out, loadErr = lookupEntity(goalMap(st), "goal", existing.TargetID, true)
				return loadErr
			}
		}

		g, ok := st.Goals[in.GoalID]
		if !ok {
			return fmt.Errorf("%w: goal %q", ErrNotFound, in.GoalID)
		}
		if err := checkExpectedRevision(in.ExpectedRevision, g.Revision, "goal", g.ID); err != nil {
			return err
		}
		if g.Status == GoalCanceled {
			return fmt.Errorf("%w: goal %q", ErrGoalCanceled, g.ID)
		}
		if g.Status == GoalPaused {
			return fmt.Errorf("%w: goal %q", ErrGoalPaused, g.ID)
		}
		if g.PendingQuestion == nil || g.PendingQuestion.ID != in.QuestionID {
			return classifyMissingPending(st, g.ID, in.QuestionID)
		}

		st.trackLifecycle(g.ID)
		now := s.cfg.now().UTC()
		q := g.PendingQuestion
		uncertainSecret := q.Kind == QuestionSecret && q.SecretDelivery != nil && q.SecretDelivery.State == SecretDeliveryUncertain

		// 若同一凭据题已落盘进入待核对/已交付态，任何非取消提交都必须立即拒绝，严禁重复派发。
		if q.Kind == QuestionSecret && !in.Canceled && q.SecretDelivery != nil && q.SecretDelivery.State != "" {
			return fmt.Errorf("%w: question %q delivery already dispatched and unconfirmed", ErrSecretDeliveryUncertain, q.ID)
		}
		if !(uncertainSecret && in.Canceled) && isQuestionExpired(q, now) {
			return fmt.Errorf("%w: question %q expired", ErrQuestionExpired, q.ID)
		}
		if (!in.Canceled && q.Continuation != nil && (g.Revision != q.GoalRevision || in.QuestionRevision != q.QuestionRevision || !q.Continuation.matches(*g))) ||
			q.SpecRevision != g.SpecRevision ||
			(in.ExpectedGoalRevision > 0 && in.ExpectedGoalRevision != q.GoalRevision) ||
			(in.QuestionRevision > 0 && in.QuestionRevision != q.QuestionRevision) {
			return fmt.Errorf("%w: question %q revision mismatch", ErrStaleQuestion, q.ID)
		}
		if q.Kind != QuestionSecret && in.SecretValue != "" {
			return fmt.Errorf("%w: secret_value only accepted for secret questions", ErrInvalidInput)
		}

		// 非凭据题或显式取消：在当前锁内原子完成。
		if q.Kind != QuestionSecret || in.Canceled {
			ans, status, reason, err := s.buildNonSecretOrCancelAnswer(q, in, now)
			if err != nil {
				return err
			}
			if q.Kind == QuestionScore && status == QuestionAnswered && q.Score != nil {
				g.Scores = append(g.Scores, newScoreRecord(g, q.Score, q.ID, in.Actor, ans.Skipped, ans.ScoreValue, in.ScoreComment, now))
			}
			qID := q.ID
			archivePendingQuestion(g, status, reason, &ans, now)
			g.Revision++
			g.UpdatedAt = now
			st.StoreSeq++
			summary := "answered question"
			if in.Canceled {
				summary = "canceled question"
			}
			rec = CommandReceipt{
				CommandID: in.CommandID, Operation: "answer_question", TargetID: g.ID,
				ResultID: qID, Revision: g.Revision, RequestHash: reqHash, Summary: summary, CreatedAt: now,
			}
			if in.CommandID != "" {
				st.Commands[in.CommandID] = rec
			}
			if err := validateState(st); err != nil {
				return err
			}
			if err := s.persistState(st); err != nil {
				return err
			}
			out = cloneValue(*g)
			return nil
		}

		// 凭据题正式交付第一阶段：在第一次向接收管道发送前先持久落盘非敏感待核对状态。
		if q.Secret == nil {
			return fmt.Errorf("%w: missing secret metadata", ErrCorrupt)
		}
		if in.SecretValue == "" {
			return fmt.Errorf("%w: secret value is required unless canceled", ErrInvalidInput)
		}
		fn, ok := s.getSecretSink(q.Secret.SinkID)
		if !ok {
			return fmt.Errorf("%w: sink %q not registered", ErrSecretUnavailable, q.Secret.SinkID)
		}
		var exp time.Time
		if q.ExpiresAt != nil {
			exp = *q.ExpiresAt
		}
		deliveryID = newID("dlv")
		q.SecretDelivery = &SecretDeliveryRecord{
			State:       SecretDeliveryUncertain,
			DeliveryID:  deliveryID,
			AttemptedAt: now,
			Reason:      "dispatched_awaiting_receipt",
		}
		if err := validateState(st); err != nil {
			return err
		}
		if err := s.persistState(st); err != nil {
			return err
		}
		sink = fn
		sinkID = q.Secret.SinkID
		delivery = SecretDelivery{
			DeliveryID:      deliveryID,
			GoalID:          g.ID,
			TopicID:         g.TopicID,
			QuestionID:      q.ID,
			RequestID:       q.RequestID,
			Subject:         q.Subject,
			GoalRevision:    q.GoalRevision,
			SinkID:          q.Secret.SinkID,
			Kind:            q.Secret.Kind,
			ReceiverService: q.Secret.ReceiverService,
			Purpose:         q.Secret.Purpose,
			ExpiresAt:       exp,
			Value:           in.SecretValue,
		}
		needsSecretDelivery = true
		return nil
	})
	if err != nil {
		return Goal{}, CommandReceipt{}, err
	}
	if !needsSecretDelivery {
		return out, rec, nil
	}

	// 第二阶段：在文件锁外执行单次受信凭据交付，完成后立即清空本地明文副本。
	_, sinkErr := sink(ctx, delivery)
	delivery.Value = ""

	// 第三阶段：按明确交付结果收敛持久化状态；进程若在第二阶段中途退出，第一阶段落盘的 uncertain 仍阻止重发。
	var finalErr error
	lockErr := s.withLockedState(true, func(st *persisted) error {
		now := s.cfg.now().UTC()
		g, ok := st.Goals[in.GoalID]
		if !ok {
			if sinkErr != nil {
				finalErr = classifySecretSinkErr(sinkErr, sinkID)
				return nil
			}
			return fmt.Errorf("%w: goal %q", ErrNotFound, in.GoalID)
		}
		st.trackLifecycle(g.ID)
		matchesPending := g.PendingQuestion != nil &&
			g.PendingQuestion.ID == in.QuestionID &&
			g.PendingQuestion.SecretDelivery != nil &&
			g.PendingQuestion.SecretDelivery.DeliveryID == deliveryID

		if sinkErr == nil {
			safeRef := localSecretReceiptRef(deliveryID)
			if matchesPending {
				q := g.PendingQuestion
				q.SecretDelivery.State = SecretDeliveryDelivered
				q.SecretDelivery.Reason = ""
				ans := AnswerRecord{
					SecretOutcome: SecretProvided,
					SecretRef:     safeRef,
					AnsweredAt:    now,
				}
				archivePendingQuestion(g, QuestionAnswered, "", &ans, now)
				g.Revision++
				g.UpdatedAt = now
				st.StoreSeq++
				rec = CommandReceipt{
					CommandID: in.CommandID, Operation: "answer_question", TargetID: g.ID,
					ResultID: in.QuestionID, Revision: g.Revision, RequestHash: reqHash, Summary: "answered question", CreatedAt: now,
				}
				if in.CommandID != "" {
					st.Commands[in.CommandID] = rec
				}
				if err := validateState(st); err != nil {
					return err
				}
				if err := s.persistState(st); err != nil {
					return err
				}
				out = cloneValue(*g)
				return nil
			}
			// 若在途期间问题已被并发归档，若历史记录命中同一 deliveryID 则如实补记真实接收事实，绝不复活已关闭目标。
			for i := len(g.QuestionHistory) - 1; i >= 0; i-- {
				hq := &g.QuestionHistory[i]
				if hq.ID == in.QuestionID && hq.SecretDelivery != nil && hq.SecretDelivery.DeliveryID == deliveryID {
					hq.SecretDelivery.State = SecretDeliveryDelivered
					hq.SecretDelivery.Reason = "confirmed_after_concurrent_close"
					hq.Answer = &AnswerRecord{
						SecretOutcome: SecretProvided,
						SecretRef:     safeRef,
						AnsweredAt:    now,
					}
					g.Revision++
					g.UpdatedAt = now
					st.StoreSeq++
					if err := validateState(st); err == nil {
						_ = s.persistState(st)
					}
					break
				}
			}
			finalErr = classifyMissingPending(st, g.ID, in.QuestionID)
			return nil
		}

		finalErr = classifySecretSinkErr(sinkErr, sinkID)
		if !matchesPending {
			return nil
		}
		switch {
		case errors.Is(sinkErr, ErrSecretDeliveryUncertain):
			g.PendingQuestion.SecretDelivery.State = SecretDeliveryUncertain
			g.PendingQuestion.SecretDelivery.Reason = "receipt_unconfirmed"
			g.Revision++
			g.UpdatedAt = now
			st.StoreSeq++
		case errors.Is(sinkErr, ErrSecretRejected), errors.Is(sinkErr, ErrSecretUnavailable):
			// 明确拒绝或发送前确认未发出：清除预记账态，回到普通待答（绝不自动重发）。
			g.PendingQuestion.SecretDelivery = nil
		default:
			// 未知类型错误按未交付失败处理（与既有测试语义一致），清除预记账态。
			g.PendingQuestion.SecretDelivery = nil
		}
		if err := validateState(st); err != nil {
			return err
		}
		return s.persistState(st)
	})
	if lockErr != nil {
		if finalErr != nil {
			return Goal{}, CommandReceipt{}, finalErr
		}
		return Goal{}, CommandReceipt{}, lockErr
	}
	if finalErr != nil {
		return Goal{}, CommandReceipt{}, finalErr
	}
	return out, rec, nil
}

func classifySecretSinkErr(err error, sinkID string) error {
	switch {
	case errors.Is(err, ErrSecretDeliveryUncertain):
		return fmt.Errorf("%w: sink %q delivery outcome uncertain", ErrSecretDeliveryUncertain, sinkID)
	case errors.Is(err, ErrSecretRejected):
		return fmt.Errorf("%w: sink %q rejected delivery", ErrSecretRejected, sinkID)
	default:
		return fmt.Errorf("%w: sink %q unavailable", ErrSecretUnavailable, sinkID)
	}
}

// localSecretReceiptRef 仅按本地已绑定的安全交付标识派生非敏感收讫引用，
// 绝不使用外部接收方返回的自由文本或任意 ref_id，防止明文、片段或可枚举指纹落盘与回显。
func localSecretReceiptRef(deliveryID string) string {
	id := strings.TrimSpace(deliveryID)
	if id == "" {
		return ""
	}
	return "receipt:" + id
}

func (s *Store) validateAskInput(in AskInput) error {
	if in.MinLength < 0 || in.MaxLength < 0 || (in.MaxLength > 0 && in.MinLength > in.MaxLength) ||
		in.MinSelect < 0 || in.MaxSelect < 0 || (in.MaxSelect > 0 && in.MinSelect > in.MaxSelect) {
		return fmt.Errorf("%w: invalid length or selection bounds", ErrInvalidInput)
	}
	switch in.Kind {
	case QuestionSingle, QuestionMulti:
		if len(in.Options) == 0 {
			return fmt.Errorf("%w: options are required for %s", ErrInvalidInput, in.Kind)
		}
		seen := make(map[string]struct{}, len(in.Options))
		for _, opt := range in.Options {
			if strings.TrimSpace(opt.ID) == "" || strings.TrimSpace(opt.Label) == "" {
				return fmt.Errorf("%w: option id and label are required", ErrInvalidInput)
			}
			if _, dup := seen[opt.ID]; dup {
				return fmt.Errorf("%w: duplicate option id %q", ErrInvalidInput, opt.ID)
			}
			seen[opt.ID] = struct{}{}
		}
		for _, grp := range in.MutuallyExclusive {
			if len(grp) < 2 {
				return fmt.Errorf("%w: mutually_exclusive group requires >= 2 options", ErrInvalidInput)
			}
			for _, id := range grp {
				if _, ok := seen[id]; !ok {
					return fmt.Errorf("%w: mutually_exclusive unknown option %q", ErrInvalidInput, id)
				}
			}
		}
	case QuestionScore:
		return validateScoreSpec(in.Score)
	case QuestionSecret:
		if !in.TrustedHost {
			return ErrUntrustedSecret
		}
		if in.Secret == nil || (in.Secret.Kind != SecretPasswd && in.Secret.Kind != SecretAuthKey) ||
			strings.TrimSpace(in.Secret.ReceiverService) == "" || strings.TrimSpace(in.Secret.Purpose) == "" ||
			in.Secret.TTLSeconds <= 0 || in.Secret.TTLSeconds > maxSecretTTLSeconds {
			return fmt.Errorf("%w: invalid secret spec", ErrInvalidInput)
		}
		if _, ok := s.getSecretSink(strings.TrimSpace(in.Secret.SinkID)); !ok {
			return fmt.Errorf("%w: %q", ErrUnknownSecretSink, in.Secret.SinkID)
		}
	}
	return nil
}

func (s *Store) buildNonSecretOrCancelAnswer(q *Question, in AnswerInput, now time.Time) (AnswerRecord, QuestionStatus, string, error) {
	actor := strings.TrimSpace(in.Actor)
	if in.Canceled {
		ans := AnswerRecord{Actor: actor, Canceled: true, AnsweredAt: now}
		reason := secretAnswerCancelReason
		if q.Kind == QuestionSecret {
			ans.Actor = ""
			if q.SecretDelivery != nil && q.SecretDelivery.State == SecretDeliveryUncertain {
				ans.SecretOutcome = SecretUncertain
				reason = secretAnswerUncertainReason
			} else {
				ans.SecretOutcome = SecretCanceled
			}
		}
		return ans, QuestionCanceled, reason, nil
	}
	switch q.Kind {
	case QuestionSingle, QuestionMulti:
		// 单选等价于 [1, 1] 约束的选择题，与多选共用同一校验路径。
		optSet := optionMap(q.Options)
		seen := make(map[string]struct{}, len(in.SelectedIDs))
		var selected []string
		hasExclusive := false
		for _, id := range in.SelectedIDs {
			opt, ok := optSet[id]
			if !ok {
				return AnswerRecord{}, "", "", fmt.Errorf("%w: unknown option %q", ErrInvalidInput, id)
			}
			if _, dup := seen[id]; dup {
				return AnswerRecord{}, "", "", fmt.Errorf("%w: duplicate option %q", ErrInvalidInput, id)
			}
			seen[id] = struct{}{}
			selected = append(selected, id)
			hasExclusive = hasExclusive || opt.Exclusive
		}
		if in.UseCustom {
			if !q.AllowCustom {
				return AnswerRecord{}, "", "", fmt.Errorf("%w: custom text not allowed", ErrInvalidInput)
			}
			if err := validateTextValue(in.CustomText, false, q.MinLength, q.MaxLength); err != nil {
				return AnswerRecord{}, "", "", err
			}
		} else if in.CustomText != "" {
			return AnswerRecord{}, "", "", fmt.Errorf("%w: custom_text requires use_custom=true", ErrInvalidInput)
		}
		total := len(selected)
		if in.UseCustom {
			total++
		}
		minSel, maxSel := q.MinSelect, q.MaxSelect
		if q.Kind == QuestionSingle {
			minSel, maxSel = 1, 1
		} else if minSel == 0 && !q.AllowEmpty {
			minSel = 1
		}
		if total < minSel || (maxSel > 0 && total > maxSel) || (hasExclusive && total > 1) {
			return AnswerRecord{}, "", "", fmt.Errorf("%w: selection count or exclusivity violated", ErrInvalidInput)
		}
		for _, grp := range q.MutuallyExclusive {
			hits := 0
			for _, id := range grp {
				if _, ok := seen[id]; ok {
					hits++
				}
			}
			if hits > 1 {
				return AnswerRecord{}, "", "", fmt.Errorf("%w: mutually exclusive options selected together", ErrInvalidInput)
			}
		}
		return AnswerRecord{Actor: actor, SelectedIDs: selected, UsedCustom: in.UseCustom, CustomText: in.CustomText, AnsweredAt: now}, QuestionAnswered, "", nil

	case QuestionText:
		if err := validateTextValue(in.Text, q.AllowEmpty, q.MinLength, q.MaxLength); err != nil {
			return AnswerRecord{}, "", "", err
		}
		return AnswerRecord{Actor: actor, Text: in.Text, AnsweredAt: now}, QuestionAnswered, "", nil

	case QuestionScore:
		if err := validateScoreAnswer(q.Score, in.Skipped, in.ScoreValue); err != nil {
			return AnswerRecord{}, "", "", err
		}
		return AnswerRecord{Actor: actor, Skipped: in.Skipped, ScoreValue: copyPtr(in.ScoreValue), AnsweredAt: now}, QuestionAnswered, "", nil
	}
	return AnswerRecord{}, "", "", fmt.Errorf("%w: unsupported question kind %q", ErrInvalidInput, q.Kind)
}

func classifyMissingPending(st *persisted, goalID, qID string) error {
	ownerID, status := locateQuestion(st, qID)
	if ownerID == "" {
		return fmt.Errorf("%w: question %q", ErrNotFound, qID)
	}
	if ownerID != goalID {
		return fmt.Errorf("%w: question %q belongs to goal %q", ErrCrossGoal, qID, ownerID)
	}
	if status == QuestionExpired || status == QuestionSuperseded {
		return fmt.Errorf("%w: question %q is %s", ErrQuestionExpired, qID, status)
	}
	return fmt.Errorf("%w: question %q is %s", ErrAlreadyAnswered, qID, status)
}

func validateTextValue(text string, allowEmpty bool, minLen, maxLen int) error {
	if strings.TrimSpace(text) == "" && !allowEmpty {
		return fmt.Errorf("%w: text cannot be empty", ErrInvalidInput)
	}
	n := utf8.RuneCountInString(text)
	if (minLen > 0 && n < minLen) || (maxLen > 0 && n > maxLen) {
		return fmt.Errorf("%w: text length %d out of bounds [%d, %d]", ErrInvalidInput, n, minLen, maxLen)
	}
	return nil
}

func locateQuestion(st *persisted, qID string) (string, QuestionStatus) {
	for id, g := range st.Goals {
		if g.PendingQuestion != nil && g.PendingQuestion.ID == qID {
			return id, g.PendingQuestion.Status
		}
		if idx := slices.IndexFunc(g.QuestionHistory, func(q Question) bool { return q.ID == qID }); idx >= 0 {
			return id, g.QuestionHistory[idx].Status
		}
	}
	return "", ""
}

func isGoalQuestionSecret(st *persisted, goalID, qID string) bool {
	g, ok := st.Goals[goalID]
	if !ok || g == nil {
		return false
	}
	if g.PendingQuestion != nil && g.PendingQuestion.ID == qID {
		return g.PendingQuestion.Kind == QuestionSecret
	}
	for i := len(g.QuestionHistory) - 1; i >= 0; i-- {
		if g.QuestionHistory[i].ID == qID {
			return g.QuestionHistory[i].Kind == QuestionSecret
		}
	}
	return false
}

func isQuestionExpired(q *Question, now time.Time) bool {
	return q.ExpiresAt != nil && !now.Before(*q.ExpiresAt)
}

func optionMap(opts []QuestionOption) map[string]QuestionOption {
	m := make(map[string]QuestionOption, len(opts))
	for _, o := range opts {
		m[o.ID] = o
	}
	return m
}
