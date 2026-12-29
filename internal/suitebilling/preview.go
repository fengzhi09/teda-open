package suitebilling

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

func (s *Store) Preview(ctx context.Context, workspace string) (out Preview, err error) {
	if !validText(workspace) {
		return Preview{}, ErrInvalid
	}
	out.Workspace, out.LocalPreview = workspace, true
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		features, err := readPayloads[FeatureGrant](ctx, tx, `SELECT payload FROM suite_billing_features
			WHERE workspace = ? AND revoked = 0 ORDER BY feature`, workspace)
		if err != nil {
			return err
		}
		holdings, err := readPayloads[Holding](ctx, tx, `SELECT payload FROM suite_billing_holdings
			WHERE workspace = ? AND revoked = 0 ORDER BY publisher, suite`, workspace)
		if err != nil {
			return err
		}
		out.Calls, err = readPayloads[Receipt](ctx, tx, `SELECT payload FROM suite_billing_calls WHERE workspace = ? ORDER BY rowid`, workspace)
		if err != nil {
			return err
		}
		out.Lines, err = readPayloads[Line](ctx, tx, `SELECT payload FROM suite_billing_history WHERE workspace = ? ORDER BY id`, workspace)
		if err != nil {
			return err
		}
		callLines := make(map[string][]Line, len(out.Calls))
		for _, line := range out.Lines {
			switch line.Kind {
			case string(Reserved), string(Unknown), string(Succeeded), string(Failed), string(Canceled), callAdjustmentKind:
				callLines[line.Subject] = append(callLines[line.Subject], line)
			}
		}
		for _, call := range out.Calls {
			if _, err := verifyCallLines(call, callLines[call.Request.InvocationID]); err != nil {
				return err
			}
			delete(callLines, call.Request.InvocationID)
		}
		if len(callLines) != 0 {
			return ErrConflict
		}
		out.Features = make([]FeatureGrant, 0, len(features))
		out.Holdings = make([]Holding, 0, len(holdings))
		now := time.Now()
		for _, feature := range features {
			if active(feature.ExpiresAt, now) {
				out.Features = append(out.Features, feature)
			}
		}
		for _, holding := range holdings {
			if active(holding.ExpiresAt, now) {
				out.Holdings = append(out.Holdings, holding)
			}
		}
		out.ActiveFeatures, out.HeldSuites = len(out.Features), len(out.Holdings)
		for _, call := range out.Calls {
			switch call.Status {
			case Succeeded:
				out.Successful++
			case Reserved:
				out.Reserved++
			case Unknown:
				out.Unknown++
			}
		}
		return nil
	})
	if err != nil {
		return Preview{}, err
	}
	return out, nil
}

func readPayloads[T any](ctx context.Context, tx *sql.Tx, query string, args ...any) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]T, 0)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var value T
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}
