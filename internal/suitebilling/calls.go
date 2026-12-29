package suitebilling

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"
)

// Admit reserves a call once. Only the creator may dispatch a previously unseen invocation.
func (s *Store) Admit(ctx context.Context, request Request) (receipt Receipt, created bool, err error) {
	if !request.valid() {
		return Receipt{}, false, ErrInvalid
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		existing, err := getReceipt(ctx, tx, request.Workspace, request.InvocationID)
		if err == nil {
			if existing.Request != request {
				return ErrConflict
			}
			receipt = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		target := request.Target
		holding, grant, err := checkEntitlement(ctx, tx, request.Workspace, target.SuiteKey)
		if err != nil {
			return err
		}
		if holding.Price.Revision != request.PriceRevision {
			return ErrConflict
		}
		if err := checkCallQuota(ctx, tx, holding); err != nil {
			return err
		}
		receipt = Receipt{
			ID: rand.Text(), Request: request, Price: holding.Price, Feature: grant.Feature, FeatureGrant: grant.Authorization,
			HoldingGrant: holding.Authorization, Status: Reserved, AdmittedAt: time.Now().UTC(),
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO suite_billing_calls(workspace, invocation_id, publisher, suite, status, payload)
			VALUES (?, ?, ?, ?, ?, ?)`, request.Workspace, request.InvocationID, target.PublisherID, target.SuiteID, Reserved, encode(receipt))
		if err != nil {
			return err
		}
		err = appendLine(ctx, tx, request.Workspace, Line{
			Kind: string(Reserved), Suite: target.SuiteKey, Subject: request.InvocationID, Reference: receipt.ID,
			PriceRevision: holding.Price.Revision, Currency: holding.Price.Currency,
		})
		created = err == nil
		return err
	})
	if err != nil {
		return Receipt{}, false, err
	}
	return receipt, created, nil
}

func checkCallQuota(ctx context.Context, tx *sql.Tx, holding Holding) error {
	firstEvent, err := holdingPeriodStart(ctx, tx, holding)
	if err != nil {
		return err
	}
	key := holding.Suite
	used := QuotaError{Limit: holding.CallLimit}
	// A call occupies quota unless its original reservation proves it belongs to an earlier period.
	err = tx.QueryRowContext(ctx, `SELECT
		COUNT(CASE WHEN c.status = 'succeeded' THEN 1 END),
		COUNT(CASE WHEN c.status = 'reserved' THEN 1 END),
		COUNT(CASE WHEN c.status = 'unknown' THEN 1 END)
		FROM suite_billing_calls c
		WHERE c.workspace = ? AND c.publisher = ? AND c.suite = ?
		  AND c.status IN ('succeeded', 'reserved', 'unknown')
		  AND NOT EXISTS (
			SELECT 1 FROM suite_billing_history r
			WHERE r.workspace = c.workspace AND r.kind = 'reserved' AND r.subject = c.invocation_id
			  AND r.publisher = c.publisher AND r.suite = c.suite AND r.reference = json_extract(c.payload, '$.id')
			  AND r.id < ?
		  )`, holding.Workspace, key.PublisherID, key.SuiteID, firstEvent).Scan(&used.Successful, &used.Reserved, &used.Unknown)
	if err != nil {
		return err
	}
	if used.Successful+used.Reserved+used.Unknown >= used.Limit {
		return &used
	}
	return nil
}

func (s *Store) Lookup(ctx context.Context, workspace, invocationID string) (Receipt, error) {
	if !validText(workspace, invocationID) {
		return Receipt{}, ErrInvalid
	}
	return getReceipt(ctx, s.db, workspace, invocationID)
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getReceipt(ctx context.Context, db rowQuerier, workspace, invocationID string) (Receipt, error) {
	var out Receipt
	err := readPayload(db.QueryRowContext(ctx, `SELECT payload FROM suite_billing_calls WHERE workspace = ? AND invocation_id = ?`,
		workspace, invocationID), &out)
	return out, err
}

// RecordOutcome uses the original receipt and immutable business request to reconcile its result.
// Revoked rights cannot admit new requests, but previously performed effects still need reconciliation.
func (s *Store) RecordOutcome(ctx context.Context, result Outcome) (receipt Receipt, err error) {
	if !result.Request.valid() || !validText(result.ReceiptID, result.Evidence) {
		return Receipt{}, ErrInvalid
	}
	switch result.Status {
	case Unknown, Succeeded, Failed, Canceled:
	default:
		return Receipt{}, ErrInvalid
	}
	request := result.Request
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		current, err := getReceipt(ctx, tx, request.Workspace, request.InvocationID)
		if err != nil {
			return err
		}
		if current.ID != result.ReceiptID || current.Request != request {
			return ErrConflict
		}
		if current.Status == result.Status && current.Evidence == result.Evidence {
			receipt = current
			return nil
		}
		if !canRecordOutcome(current.Status, result.Status) {
			return ErrConflict
		}
		line := Line{
			Kind: string(result.Status), Suite: request.Target.SuiteKey, Subject: request.InvocationID, Reference: result.Evidence,
			PriceRevision: current.Price.Revision, Currency: current.Price.Currency,
		}
		if result.Status == Succeeded {
			var used bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM suite_billing_history
				WHERE workspace = ? AND kind = 'succeeded' AND reference = ?)`, request.Workspace, result.Evidence).Scan(&used)
			if err != nil {
				return err
			}
			if used {
				return ErrConflict
			}
			line.Minor = current.Price.CallMinor
		}
		current.Status, current.Evidence = result.Status, result.Evidence
		_, err = tx.ExecContext(ctx, `UPDATE suite_billing_calls SET status = ?, payload = ? WHERE workspace = ? AND invocation_id = ?`,
			current.Status, encode(current), request.Workspace, request.InvocationID)
		if err != nil {
			return err
		}
		if err := appendLine(ctx, tx, request.Workspace, line); err != nil {
			return err
		}
		receipt = current
		return nil
	})
	if err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

func canRecordOutcome(current, next Status) bool {
	switch next {
	case Unknown:
		return current == Reserved
	case Succeeded, Failed, Canceled:
		return current == Reserved || current == Unknown
	default:
		return false
	}
}
