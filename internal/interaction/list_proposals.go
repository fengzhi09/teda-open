package interaction

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ListProposalsFilter 按目标查询提案列表的筛选条件。
type ListProposalsFilter struct {
	GoalID          string           `json:"goal_id"`
	Statuses        []ProposalStatus `json:"statuses,omitempty"`
	DeliveryID      string           `json:"delivery_id,omitempty"`
	DeliveryVersion int              `json:"delivery_version,omitempty"`
	Limit           int              `json:"limit,omitempty"`
}

func isKnownProposalStatus(st ProposalStatus) bool {
	switch st {
	case ProposalPending, ProposalApproved, ProposalRejected,
		ProposalExpired, ProposalCanceled, ProposalClaimed, ProposalExecuted:
		return true
	default:
		return false
	}
}

// ListProposals 按目标隔离查询提案列表（不含用户输入明文）；
// 若待决提案已超过有效期，会在返回前将其收敛为 ProposalExpired 并清除受保护输入文本。
func (e *Engine) ListProposals(ctx context.Context, caller Caller, filter ListProposalsFilter) ([]Proposal, error) {
	if err := validateCaller(caller); err != nil {
		return nil, err
	}
	if err := validateRequiredID(filter.GoalID, "goal_id"); err != nil {
		return nil, err
	}
	var statuses []ProposalStatus
	for _, st := range filter.Statuses {
		if !isKnownProposalStatus(st) {
			return nil, fmt.Errorf("%w: 未知提案状态 %q", ErrInvalidInput, st)
		}
		if !slices.Contains(statuses, st) {
			statuses = append(statuses, st)
		}
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}

	now := e.now()
	wantDeliveryID := strings.TrimSpace(filter.DeliveryID)
	var out []Proposal
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		query := `SELECT proposal_json FROM proposals WHERE goal_id = ?`
		args := []any{filter.GoalID}
		if wantDeliveryID != "" {
			query += ` AND delivery_id = ?`
			args = append(args, wantDeliveryID)
		}
		if filter.DeliveryVersion > 0 {
			query += ` AND delivery_version = ?`
			args = append(args, filter.DeliveryVersion)
		}
		query += ` ORDER BY created_at_ns DESC, rowid DESC`
		if len(statuses) == 0 {
			query += ` LIMIT ?`
			args = append(args, limit)
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		var all []Proposal
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				_ = rows.Close()
				return err
			}
			var p Proposal
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				_ = rows.Close()
				return err
			}
			all = append(all, p)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for i := range all {
			if all[i].Status == ProposalPending && !now.Before(all[i].ExpiresAt) {
				all[i].Status = ProposalExpired
				if err := saveProposalStatusTx(tx, all[i], true, now); err != nil {
					return err
				}
			}
			if len(statuses) > 0 && !slices.Contains(statuses, all[i].Status) {
				continue
			}
			out = append(out, all[i])
			if len(out) >= limit {
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
