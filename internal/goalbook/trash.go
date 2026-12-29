package goalbook

import (
	"slices"
	"time"
)

func (st *persisted) goalHistory(id string) *Goal {
	if g := st.Goals[id]; g != nil {
		return g
	}
	return st.Trash[id]
}

func (s *Store) ListTrashedGoals() ([]Goal, error) {
	out := []Goal{}
	err := s.withLockedState(false, func(st *persisted) error {
		for _, g := range st.Trash {
			out = append(out, *g)
		}
		sortByTimeAndID(out, func(g Goal) time.Time { return *g.DeletedAt }, func(g Goal) string { return g.ID })
		return nil
	})
	return out, err
}

func (s *Store) SetGoalDeleted(in TransitionInput, deleted bool) (CommandReceipt, error) {
	if in.GoalID == "" || in.CommandID == "" || in.ExpectedRevision == 0 {
		return CommandReceipt{}, ErrInvalidInput
	}
	op := "restore_goal"
	if deleted {
		op = "delete_goal"
	}
	_, receipt, err := mutateEntity(s, in.CommandID, op, "goal", false, in, func(st *persisted) map[string]*Goal {
		if st.Goals[in.GoalID] != nil {
			return st.Goals
		}
		return st.Trash
	}, func(st *persisted, now time.Time) (string, string, uint64, string, error) {
		g := st.goalHistory(in.GoalID)
		if g == nil {
			return "", "", 0, "", ErrNotFound
		}
		if g.Revision != in.ExpectedRevision || (g.DeletedAt != nil) == deleted {
			return "", "", 0, "", ErrConflict
		}
		if deleted {
			if g.HasUnresolvedWork(now) {
				return "", "", 0, "", ErrGoalBusy
			}
			if st.Trash == nil {
				st.Trash = make(map[string]*Goal)
			}
			g.DeletedAt = &now
			st.Trash[g.ID] = g
			delete(st.Goals, g.ID)
		} else {
			g.DeletedAt = nil
			st.Goals[g.ID] = g
			delete(st.Trash, g.ID)
		}
		g.Revision++
		g.UpdatedAt = now
		return g.ID, "", g.Revision, "", nil
	})
	return receipt, err
}

func (g Goal) HasUnresolvedWork(now time.Time) bool {
	if q := g.PendingQuestion; q != nil &&
		(q.SecretDelivery != nil || q.Continuation != nil || q.ExpiresAt == nil || now.Before(*q.ExpiresAt)) {
		return true
	}
	return slices.ContainsFunc(g.Runs, func(run RunRecord) bool { return run.FinishedAt == nil }) ||
		slices.ContainsFunc(g.Approvals, func(approval ApprovalRecord) bool { return approval.Decision == ApprovalPending })
}
