package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

const presalesReviewScope = "仅记录客服对当前草稿的决定。报价和可售库存有时效，采纳不会发送消息、锁库存或产生交易。"

func (s *Service) commitPresalesDeliveryReview(ctx context.Context, st *goalbook.Store, in goalbook.ReviewDeliveryInput) (goalbook.CommandReceipt, *uiprotocol.Problem) {
	// 与发布、切换、撤权使用同一把资料写锁，避免授权在复核与决定提交之间被更新。
	unlock := presalesWriteLocks.lock(s.boardWorkspaceID())
	defer unlock()

	g, rec, err := st.ReplayDeliveryReview(in)
	if err == nil {
		return rec, nil
	}
	if !errors.Is(err, goalbook.ErrNotFound) {
		return rec, boardProblem(err)
	}
	g, err = st.GetGoal(in.GoalID)
	if err != nil {
		return rec, boardProblem(err)
	}
	d, hasDelivery := findDeliveryByID(g, in.DeliveryID)
	if !hasDelivery || g.Revision != in.ExpectedRevision || d.Version != in.DeliveryVersion {
		return rec, errBoardRevisionMismatch()
	}
	if err := goalbook.CheckPresalesReviewTarget(g, d, in.Decision); err != nil {
		return rec, problem(uiprotocol.CodeInvalidState, err.Error(), false)
	}
	if s.presalesReviewDigest(g, d) != in.ReviewDigest {
		return rec, problem(uiprotocol.CodeRevisionMismatch, "草稿核对依据已变化，请刷新原目标。", false)
	}
	check, prob := s.verifyPresalesGoalDeliveryReadOnly(ctx, st, g.ID, d.ID, g.Revision, true)
	if prob != nil {
		return rec, prob
	}
	if !presalesReviewCheckMatches(g, d, check) {
		if check != nil && check.Summary != "" {
			return rec, problem(uiprotocol.CodeEvidenceUnavailable, check.Summary, false)
		}
		return rec, problem(uiprotocol.CodeEvidenceUnavailable, "未获得当前草稿版本的实时核对结果。", false)
	}
	if err := ctx.Err(); err != nil {
		return rec, mapError(ctx, err, "草稿决定未提交。")
	}
	_, rec, err = st.ReviewDelivery(in)
	if err != nil {
		return rec, boardProblem(err)
	}
	return rec, nil
}

func (s *Service) projectPresalesDeliveryReviews(g goalbook.Goal, out *uiprotocol.BoardGoal, check *uiprotocol.PresalesDeliveryCheckOut) {
	for i, d := range g.Deliveries {
		if d.Kind != goalbook.PresalesDraftKind {
			continue
		}
		review := uiprotocol.BoardDeliveryReview{
			Status:      uiprotocol.BoardDeliveryReviewBlocked,
			Limitations: []string{presalesReviewScope},
			Acceptance:  g.Acceptance,
		}
		switch {
		case d.Review != nil:
			review.Status, review.Reason = d.Review.Decision, d.Review.Reason
			review.ReviewDigest, review.ReviewedAt = d.Review.ReviewDigest, &d.Review.ReviewedAt
			review.Acceptance, review.CheckedCriteria = d.Review.Acceptance, d.Review.CheckedCriteria
		case check == nil:
			review.Reason = "请刷新目标以实时核对原草稿、报价、库存和授权。"
		case !presalesReviewCheckMatches(g, d, check):
			review.Reason = "当前目标和版本尚未通过实时核对。"
		default:
			if err := goalbook.CheckPresalesReviewTarget(g, d, goalbook.DeliveryReturned); err != nil {
				review.Reason = err.Error()
				break
			}
			review.CanReturn = true
			review.ReviewDigest = s.presalesReviewDigest(g, d)
			if err := goalbook.CheckPresalesReviewTarget(g, d, goalbook.DeliveryAccepted); err != nil {
				review.Reason = err.Error()
				break
			}
			review.Status, review.CanAccept = uiprotocol.BoardDeliveryReviewPending, true
		}
		out.Deliveries[i].Review = &review
	}
}

func presalesReviewCheckMatches(g goalbook.Goal, d goalbook.Delivery, check *uiprotocol.PresalesDeliveryCheckOut) bool {
	return check != nil && check.Valid && !check.Withdrawn && check.GoalID == g.ID &&
		check.DeliveryID == d.ID && check.DeliveryVersion == d.Version && check.Revision == g.Revision
}

func (s *Service) presalesReviewDigest(g goalbook.Goal, d goalbook.Delivery) string {
	raw, _ := json.Marshal(struct {
		Workspace, GoalID      string
		Revision, SpecRevision uint64
		Suite                  *goalbook.SuiteBinding
		Delivery               goalbook.Delivery
	}{s.boardWorkspaceID(), g.ID, g.Revision, g.SpecRevision, g.Suite, d})
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}
