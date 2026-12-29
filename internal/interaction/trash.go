package interaction

import (
	"context"
	"database/sql"
)

func (e *Engine) HasUnresolvedWork(ctx context.Context, goalID string) (bool, error) {
	var pending bool
	err := e.store.withRead(func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM receipts
				WHERE (goal_id = ? OR ? = '')
				  AND (status = ? OR needs_reconcile = 1 OR stop_state = ?)
				UNION ALL
				SELECT 1 FROM proposals
				WHERE (goal_id = ? OR ? = '')
				  AND status IN (?, ?) AND julianday(expires_at) > julianday(?)
			)`, goalID, goalID, ReceiptRunning, StopRequested,
			goalID, goalID, ProposalPending, ProposalApproved, formatTime(e.now())).Scan(&pending)
	})
	return pending, err
}
