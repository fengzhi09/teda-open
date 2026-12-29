package interaction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	defaultDeliveryQueryPageSize = 64
	maxDeliveryQueryPageSize     = 200
)

// DeliveryReceiptCursor 表示按确定性时间全序 (StartedAt, FinishedAt, ReceiptID) 定位回执的有界分页游标。
type DeliveryReceiptCursor struct {
	StartedAtNS int64  `json:"started_at_ns"`
	HasFinished int    `json:"has_finished"`
	FinishedNS  int64  `json:"finished_at_ns"`
	ReceiptID   string `json:"receipt_id"`
}

// ReceiptCursor 返回指定回执在确定性时间全序中的游标位置。
func ReceiptCursor(r Receipt) DeliveryReceiptCursor {
	hasFin, finNS := finishedColumnValues(r.FinishedAt)
	return DeliveryReceiptCursor{
		StartedAtNS: timeToUnixNano(r.StartedAt),
		HasFinished: hasFin,
		FinishedNS:  finNS,
		ReceiptID:   r.ReceiptID,
	}
}

// DeliveryLatestSnapshot 是某一 (goal_id, delivery_id, delivery_version) 的最新提案与最新回执精确快照。
type DeliveryLatestSnapshot struct {
	LatestProposal *Proposal `json:"latest_proposal,omitempty"`
	LatestReceipt  *Receipt  `json:"latest_receipt,omitempty"`
}

// DeliveryReceiptPageFilter 指定按目标、交付 ID 与版本精确 keyset 分页查询回执的条件。
type DeliveryReceiptPageFilter struct {
	GoalID          string                 `json:"goal_id"`
	DeliveryID      string                 `json:"delivery_id"`
	DeliveryVersion int                    `json:"delivery_version"`
	After           *DeliveryReceiptCursor `json:"after,omitempty"`
	PageSize        int                    `json:"page_size,omitempty"`
}

// DeliveryReceiptPage 返回一页有序回执及下一页游标，严格有界不一次性读取整段日志。
type DeliveryReceiptPage struct {
	Receipts   []Receipt              `json:"receipts"`
	NextCursor *DeliveryReceiptCursor `json:"next_cursor,omitempty"`
	HasMore    bool                   `json:"has_more"`
}

func normalizeDeliveryPageSize(size int) int {
	if size <= 0 {
		return defaultDeliveryQueryPageSize
	}
	if size > maxDeliveryQueryPageSize {
		return maxDeliveryQueryPageSize
	}
	return size
}

// GetDeliveryLatestSnapshot 精确查询单个交付版本的最新提案与最新回执（各至多 1 条），
// 不受前端列表 limit 或窗口截断影响，也不扫描无关回执。
func (e *Engine) GetDeliveryLatestSnapshot(
	ctx context.Context,
	caller Caller,
	goalID string,
	deliveryID string,
	deliveryVersion int,
) (DeliveryLatestSnapshot, error) {
	if err := validateCaller(caller); err != nil {
		return DeliveryLatestSnapshot{}, err
	}
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return DeliveryLatestSnapshot{}, err
	}
	deliveryID = strings.TrimSpace(deliveryID)
	if err := validateRequiredID(deliveryID, "delivery_id"); err != nil {
		return DeliveryLatestSnapshot{}, err
	}
	if deliveryVersion <= 0 {
		return DeliveryLatestSnapshot{}, fmt.Errorf("%w: delivery_version 必须大于 0", ErrInvalidInput)
	}

	now := e.now()
	var out DeliveryLatestSnapshot
	err := e.store.withRead(func(db *sql.DB) error {
		var rawProp string
		err := db.QueryRowContext(ctx, `
			SELECT proposal_json FROM proposals
			WHERE goal_id = ? AND delivery_id = ? AND delivery_version = ?
			ORDER BY created_at_ns DESC, proposal_id DESC
			LIMIT 1
		`, goalID, deliveryID, deliveryVersion).Scan(&rawProp)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			var p Proposal
			if uErr := json.Unmarshal([]byte(rawProp), &p); uErr != nil {
				return uErr
			}
			if p.Status == ProposalPending && !now.Before(p.ExpiresAt) {
				p.Status = ProposalExpired
			}
			out.LatestProposal = &p
		}

		var rawRec string
		err = db.QueryRowContext(ctx, `
			SELECT receipt_json FROM receipts
			WHERE goal_id = ? AND delivery_id = ? AND delivery_version = ?
			ORDER BY started_at_ns DESC, has_finished DESC, finished_at_ns DESC, receipt_id DESC
			LIMIT 1
		`, goalID, deliveryID, deliveryVersion).Scan(&rawRec)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			var r Receipt
			if uErr := json.Unmarshal([]byte(rawRec), &r); uErr != nil {
				return uErr
			}
			out.LatestReceipt = &r
		}
		return nil
	})
	return out, err
}

// ListDeliveryMismatchReceiptsPage 按确定性时间升序 keyset 分页查询指定交付版本的全部外部核验失配回执。
// 仅命中 effect_status='verification_mismatch' 索引区间，跳过任意数量的普通读取或无关回执。
func (e *Engine) ListDeliveryMismatchReceiptsPage(
	ctx context.Context,
	caller Caller,
	filter DeliveryReceiptPageFilter,
) (DeliveryReceiptPage, error) {
	if err := validateCaller(caller); err != nil {
		return DeliveryReceiptPage{}, err
	}
	if err := validateRequiredID(filter.GoalID, "goal_id"); err != nil {
		return DeliveryReceiptPage{}, err
	}
	deliveryID := strings.TrimSpace(filter.DeliveryID)
	if err := validateRequiredID(deliveryID, "delivery_id"); err != nil {
		return DeliveryReceiptPage{}, err
	}
	if filter.DeliveryVersion <= 0 {
		return DeliveryReceiptPage{}, fmt.Errorf("%w: delivery_version 必须大于 0", ErrInvalidInput)
	}
	pageSize := normalizeDeliveryPageSize(filter.PageSize)

	var out DeliveryReceiptPage
	err := e.store.withRead(func(db *sql.DB) error {
		query := `
			SELECT receipt_json, started_at_ns, has_finished, finished_at_ns, receipt_id
			FROM receipts
			WHERE goal_id = ? AND delivery_id = ? AND delivery_version = ?
			  AND effect_status = ?
		`
		args := []any{filter.GoalID, deliveryID, filter.DeliveryVersion, string(EffectVerificationMismatch)}
		if filter.After != nil {
			query += ` AND (started_at_ns, has_finished, finished_at_ns, receipt_id) > (?, ?, ?, ?)`
			args = append(args, filter.After.StartedAtNS, filter.After.HasFinished, filter.After.FinishedNS, filter.After.ReceiptID)
		}
		query += ` ORDER BY started_at_ns ASC, has_finished ASC, finished_at_ns ASC, receipt_id ASC LIMIT ?`
		args = append(args, pageSize+1)

		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		var lastCursor DeliveryReceiptCursor
		for rows.Next() {
			var (
				raw string
				cur DeliveryReceiptCursor
			)
			if err := rows.Scan(&raw, &cur.StartedAtNS, &cur.HasFinished, &cur.FinishedNS, &cur.ReceiptID); err != nil {
				return err
			}
			if len(out.Receipts) >= pageSize {
				out.HasMore = true
				cp := lastCursor
				out.NextCursor = &cp
				break
			}
			var r Receipt
			if err := json.Unmarshal([]byte(raw), &r); err != nil {
				return err
			}
			out.Receipts = append(out.Receipts, r)
			lastCursor = cur
		}
		return rows.Err()
	})
	return out, err
}

// ListDeliveryAssertedPassReceiptsPage 按确定性时间升序 keyset 分页查询指定交付版本中
// 具备全部通过结构化断言且确认成功的候选核验回执（跳过普通 read 与无断言 verify）。
func (e *Engine) ListDeliveryAssertedPassReceiptsPage(
	ctx context.Context,
	caller Caller,
	filter DeliveryReceiptPageFilter,
) (DeliveryReceiptPage, error) {
	if err := validateCaller(caller); err != nil {
		return DeliveryReceiptPage{}, err
	}
	if err := validateRequiredID(filter.GoalID, "goal_id"); err != nil {
		return DeliveryReceiptPage{}, err
	}
	deliveryID := strings.TrimSpace(filter.DeliveryID)
	if err := validateRequiredID(deliveryID, "delivery_id"); err != nil {
		return DeliveryReceiptPage{}, err
	}
	if filter.DeliveryVersion <= 0 {
		return DeliveryReceiptPage{}, fmt.Errorf("%w: delivery_version 必须大于 0", ErrInvalidInput)
	}
	pageSize := normalizeDeliveryPageSize(filter.PageSize)

	var out DeliveryReceiptPage
	err := e.store.withRead(func(db *sql.DB) error {
		query := `
			SELECT receipt_json, started_at_ns, has_finished, finished_at_ns, receipt_id
			FROM receipts
			WHERE goal_id = ? AND delivery_id = ? AND delivery_version = ?
			  AND has_passed_assertions = 1
			  AND status = ?
			  AND effect_status IN (?, ?)
		`
		args := []any{
			filter.GoalID,
			deliveryID,
			filter.DeliveryVersion,
			string(ReceiptSucceeded),
			string(EffectConfirmed),
			string(EffectReconciledApplied),
		}
		if filter.After != nil {
			query += ` AND (started_at_ns, has_finished, finished_at_ns, receipt_id) > (?, ?, ?, ?)`
			args = append(args, filter.After.StartedAtNS, filter.After.HasFinished, filter.After.FinishedNS, filter.After.ReceiptID)
		}
		query += ` ORDER BY started_at_ns ASC, has_finished ASC, finished_at_ns ASC, receipt_id ASC LIMIT ?`
		args = append(args, pageSize+1)

		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		var lastCursor DeliveryReceiptCursor
		for rows.Next() {
			var (
				raw string
				cur DeliveryReceiptCursor
			)
			if err := rows.Scan(&raw, &cur.StartedAtNS, &cur.HasFinished, &cur.FinishedNS, &cur.ReceiptID); err != nil {
				return err
			}
			if len(out.Receipts) >= pageSize {
				out.HasMore = true
				cp := lastCursor
				out.NextCursor = &cp
				break
			}
			var r Receipt
			if err := json.Unmarshal([]byte(raw), &r); err != nil {
				return err
			}
			out.Receipts = append(out.Receipts, r)
			lastCursor = cur
		}
		return rows.Err()
	})
	return out, err
}

// GetProposalsByIDs 按目标隔离批量按主键精确回查指定提案集合，不受列表窗口截断影响。
func (e *Engine) GetProposalsByIDs(
	ctx context.Context,
	caller Caller,
	goalID string,
	proposalIDs []string,
) (map[string]Proposal, error) {
	if err := validateCaller(caller); err != nil {
		return nil, err
	}
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return nil, err
	}
	unique := make([]string, 0, len(proposalIDs))
	seen := make(map[string]struct{}, len(proposalIDs))
	for _, rawID := range proposalIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	out := make(map[string]Proposal, len(unique))
	if len(unique) == 0 {
		return out, nil
	}

	err := e.store.withRead(func(db *sql.DB) error {
		for start := 0; start < len(unique); start += maxDeliveryQueryPageSize {
			end := start + maxDeliveryQueryPageSize
			if end > len(unique) {
				end = len(unique)
			}
			chunk := unique[start:end]
			placeholders := strings.TrimRight(strings.Repeat("?,", len(chunk)), ",")
			query := `SELECT proposal_json FROM proposals WHERE goal_id = ? AND proposal_id IN (` + placeholders + `)`
			args := make([]any, 0, 1+len(chunk))
			args = append(args, goalID)
			for _, id := range chunk {
				args = append(args, id)
			}
			rows, err := db.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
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
				if p.ProposalID != "" {
					out[p.ProposalID] = p
				}
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
