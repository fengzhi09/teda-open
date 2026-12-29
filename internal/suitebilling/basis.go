package suitebilling

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"teda/internal/resource"
)

const (
	featureGranted = "feature_granted"
	holdingGranted = "holding_granted"
	holdingUpdated = "holding_updated"
)

// CallBasis is a historical grant event linked to the original reservation.
// It contains only displayable terms and does not contribute to the call total.
type CallBasis struct {
	At            time.Time
	Kind          string
	Feature       string
	PriceRevision string
	Currency      string
	Minor         int64
}

type billingHistoryEvent struct {
	id int64
	Line
}

// readBasisEvent checks that the historical payload agrees with its indexed
// identity. Absent or malformed optional evidence leaves the call intact.
func readBasisEvent(row *sql.Row) (billingHistoryEvent, error) {
	var id int64
	var kind, subject, reference, raw string
	var suite resource.SuiteKey
	err := row.Scan(&id, &kind, &suite.PublisherID, &suite.SuiteID, &subject, &reference, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return billingHistoryEvent{}, nil
	}
	if err != nil {
		return billingHistoryEvent{}, err
	}
	var line Line
	if json.Unmarshal([]byte(raw), &line) != nil || line.Kind != kind || line.Suite != suite ||
		line.Subject != subject || line.Reference != reference || line.At.IsZero() || line.Adjustment != nil {
		return billingHistoryEvent{}, nil
	}
	return billingHistoryEvent{id: id, Line: line}, nil
}

func readCallBasis(ctx context.Context, tx *sql.Tx, workspace, invocation string, detail CallDetail) ([]CallBasis, error) {
	call := detail.Original
	if call.Request.Workspace != workspace || call.Request.InvocationID != invocation ||
		call.AdmittedAt.IsZero() || !validText(call.Feature, call.ID) {
		return nil, nil
	}
	key := call.Request.Target.SuiteKey
	reservation, err := readBasisEvent(tx.QueryRowContext(ctx, `SELECT id, kind, publisher, suite, subject, reference, payload
		FROM suite_billing_history
		WHERE workspace = ? AND publisher = ? AND suite = ? AND kind = 'reserved' AND subject = ? AND reference = ?`,
		workspace, key.PublisherID, key.SuiteID, invocation, call.ID))
	if err != nil || reservation.id == 0 {
		return nil, err
	}
	// Admission is recorded just before appending the reservation line.
	if call.AdmittedAt.Before(reservation.At) {
		reservation.At = call.AdmittedAt
	}

	var out []CallBasis
	feature, err := readCallFeatureBasis(ctx, tx, workspace, call, reservation)
	if err != nil {
		return nil, err
	}
	if feature.id != 0 {
		out = append(out, feature.basis(call.Feature))
	}
	holding, err := readCallHoldingBasis(ctx, tx, workspace, call, reservation)
	if err != nil {
		return nil, err
	}
	if holding.id != 0 {
		out = append(out, holding.basis(call.Feature))
	}
	return out, nil
}

func readCallFeatureBasis(ctx context.Context, tx *sql.Tx, workspace string, call Receipt, reservation billingHistoryEvent) (billingHistoryEvent, error) {
	if !validText(call.FeatureGrant) {
		return billingHistoryEvent{}, nil
	}
	event, err := readBasisEvent(tx.QueryRowContext(ctx, `SELECT id, kind, publisher, suite, subject, reference, payload
		FROM suite_billing_history
		WHERE workspace = ? AND publisher = '' AND suite = '' AND kind = 'feature_granted' AND subject = ? AND id < ?
		ORDER BY id DESC LIMIT 1`, workspace, call.Feature, reservation.id))
	if err != nil {
		return billingHistoryEvent{}, err
	}
	if !event.before(reservation) || event.Reference != call.FeatureGrant || (event.Feature != "" && event.Feature != call.Feature) {
		return billingHistoryEvent{}, nil
	}
	revoked, err := featureBasisRevoked(ctx, tx, workspace, call, event.id, reservation.id)
	if revoked || err != nil {
		return billingHistoryEvent{}, err
	}
	return event, nil
}

func featureBasisRevoked(ctx context.Context, tx *sql.Tx, workspace string, call Receipt, grantID, reservationID int64) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT reference, payload FROM suite_billing_history
		WHERE workspace = ? AND publisher = '' AND suite = '' AND kind = 'feature_revoked' AND subject = ?
		AND id > ? AND id < ?`, workspace, call.FeatureGrant, grantID, reservationID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var reference, raw string
		if err := rows.Scan(&reference, &raw); err != nil {
			return false, err
		}
		var line Line
		// Older revocations may omit the feature. If they reference this grant,
		// continuity cannot be established for the original reservation.
		if json.Unmarshal([]byte(raw), &line) != nil || line.Kind != "feature_revoked" ||
			line.Subject != call.FeatureGrant || line.Reference != reference || line.Suite != (resource.SuiteKey{}) ||
			line.At.IsZero() || !validText(line.Feature) || line.Feature == call.Feature {
			return true, nil
		}
	}
	return false, rows.Err()
}

func readCallHoldingBasis(ctx context.Context, tx *sql.Tx, workspace string, call Receipt, reservation billingHistoryEvent) (billingHistoryEvent, error) {
	if !validText(call.HoldingGrant) {
		return billingHistoryEvent{}, nil
	}
	key := call.Request.Target.SuiteKey
	event, err := readBasisEvent(tx.QueryRowContext(ctx, `SELECT id, kind, publisher, suite, subject, reference, payload
		FROM suite_billing_history WHERE workspace = ? AND publisher = ? AND suite = ? AND id < ?
		AND kind IN ('holding_granted', 'holding_updated', 'holding_revoked') ORDER BY id DESC LIMIT 1`,
		workspace, key.PublisherID, key.SuiteID, reservation.id))
	if err != nil {
		return billingHistoryEvent{}, err
	}
	if !event.before(reservation) || event.Subject != key.SuiteID || event.Reference != call.HoldingGrant ||
		event.PriceRevision != call.Price.Revision || event.Currency != call.Price.Currency ||
		(event.Feature != "" && event.Feature != call.Feature) {
		return billingHistoryEvent{}, nil
	}
	switch event.Kind {
	case holdingGranted:
		if event.Minor != call.Price.HoldingMinor {
			return billingHistoryEvent{}, nil
		}
	case holdingUpdated:
		if event.Minor != 0 {
			return billingHistoryEvent{}, nil
		}
		// An update can only belong to an already open holding period.
		start, err := readBasisEvent(tx.QueryRowContext(ctx, `SELECT id, kind, publisher, suite, subject, reference, payload
			FROM suite_billing_history WHERE workspace = ? AND publisher = ? AND suite = ? AND id < ?
			AND kind IN ('holding_granted', 'holding_revoked') ORDER BY id DESC LIMIT 1`,
			workspace, key.PublisherID, key.SuiteID, event.id))
		if err != nil {
			return billingHistoryEvent{}, err
		}
		if start.Kind != holdingGranted || start.Subject != key.SuiteID || !start.before(event) {
			return billingHistoryEvent{}, nil
		}
	default:
		return billingHistoryEvent{}, nil
	}
	var matches int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM suite_billing_history
		WHERE workspace = ? AND publisher = ? AND suite = ? AND id < ?
		AND kind IN ('holding_granted', 'holding_updated') AND reference = ?`,
		workspace, key.PublisherID, key.SuiteID, reservation.id, call.HoldingGrant).Scan(&matches); err != nil {
		return billingHistoryEvent{}, err
	}
	if matches != 1 {
		return billingHistoryEvent{}, nil
	}
	return event, nil
}

func (event billingHistoryEvent) before(reservation billingHistoryEvent) bool {
	return event.id > 0 && event.id < reservation.id && !event.At.After(reservation.At) &&
		validText(event.PriceRevision) && validCurrency(event.Currency) && event.Minor >= 0
}

func (event billingHistoryEvent) basis(feature string) CallBasis {
	return CallBasis{
		At: event.At, Kind: event.Kind, Feature: feature,
		PriceRevision: event.PriceRevision, Currency: event.Currency, Minor: event.Minor,
	}
}
