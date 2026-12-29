package goalbook

import (
	"fmt"
	"time"
)

func (w QuestionWait) Valid() bool {
	for _, id := range []string{w.DomainID, w.DelegationID, w.WaitPoint, w.GrantID} {
		if id == "" || !validOptionalID(id) {
			return false
		}
	}
	return true
}

func (c QuestionContinuation) matches(g Goal) bool {
	return g.Suite != nil && g.Suite.SuiteID == c.SuiteID && g.Suite.SuiteRevision == c.SuiteRevision
}

func (c QuestionContinuation) sameBinding(other QuestionContinuation) bool {
	c.ConsumedAt, c.ResumedAt = nil, nil
	other.ConsumedAt, other.ResumedAt = nil, nil
	c.PlanDigest, other.PlanDigest = "", ""
	return c == other
}

// QuestionAtWait resolves only the exact question and revision owned by the supplied host binding.
func (g Goal) QuestionAtWait(c QuestionContinuation, now time.Time) (Question, bool) {
	if !c.matches(g) {
		return Question{}, false
	}
	var q Question
	if g.PendingQuestion != nil {
		q = *g.PendingQuestion
		if q.Status != QuestionPending || g.Revision != q.GoalRevision {
			return Question{}, false
		}
	} else if n := len(g.QuestionHistory); n > 0 {
		q = g.QuestionHistory[n-1]
		if q.Status != QuestionAnswered || q.Answer == nil || q.Answer.Canceled || g.Revision != q.GoalRevision+1 {
			return Question{}, false
		}
	}
	if q.Continuation == nil || !q.Continuation.sameBinding(c) ||
		q.GoalRevision != c.OriginalRevision+1 || q.SpecRevision != g.SpecRevision || isQuestionExpired(&q, now) {
		return Question{}, false
	}
	return q, true
}

// AdvanceQuestionWait records consumption or acknowledges the planner's durable resumption.
// It keeps the goal revision stable because neither transition changes the goal or its approval.
func (s *Store) AdvanceQuestionWait(goalID, questionID string, binding QuestionContinuation, planDigest string) (Question, bool, error) {
	var result Question
	var replayed bool
	err := s.withLockedState(true, func(st *persisted) error {
		g, ok := st.Goals[goalID]
		if !ok {
			return ErrNotFound
		}
		now := s.cfg.now().UTC()
		q, ok := g.QuestionAtWait(binding, now)
		if !ok || q.ID != questionID || q.Status != QuestionAnswered || (g.Status != GoalActive && g.Status != GoalDraft) {
			return fmt.Errorf("%w: question wait changed", ErrStaleQuestion)
		}
		c := q.Continuation
		at := &c.ConsumedAt
		if planDigest != "" {
			if c.ConsumedAt == nil {
				return fmt.Errorf("%w: answer has not been consumed", ErrConflict)
			}
			at = &c.ResumedAt
			if *at != nil && c.PlanDigest != planDigest {
				return fmt.Errorf("%w: question wait already has a plan snapshot", ErrConflict)
			}
			c.PlanDigest = planDigest
		}
		if *at == nil {
			*at = &now
			st.StoreSeq++
			if err := s.persistState(st); err != nil {
				return err
			}
		} else {
			replayed = true
		}
		result = cloneValue(q)
		return nil
	})
	return result, replayed, err
}
