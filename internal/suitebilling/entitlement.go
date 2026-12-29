package suitebilling

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"teda/internal/resource"
)

func (s *Store) ConfigureFeature(ctx context.Context, grant FeatureGrant) error {
	if !validText(grant.Workspace, grant.Feature, grant.Authorization, grant.PriceRevision) ||
		!validCurrency(grant.Currency) || grant.Minor < 0 || !validExpiry(grant.ExpiresAt) {
		return ErrInvalid
	}
	grant.ExpiresAt = grant.ExpiresAt.UTC()
	return s.transaction(ctx, func(tx *sql.Tx) error {
		current, err := getFeature(ctx, tx, grant.Workspace, grant.Feature)
		if err == nil && current == grant {
			return nil
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		used, err := lineExists(ctx, tx, grant.Workspace, "feature_granted", resource.SuiteKey{}, grant.Feature, grant.Authorization)
		if err != nil {
			return err
		}
		if used {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO suite_billing_features(workspace, feature, payload) VALUES (?, ?, ?)
			ON CONFLICT (workspace, feature) DO UPDATE SET payload = excluded.payload, revoked = 0`,
			grant.Workspace, grant.Feature, encode(grant))
		if err != nil {
			return err
		}
		return appendLine(ctx, tx, grant.Workspace, Line{
			Kind: "feature_granted", Subject: grant.Feature, Reference: grant.Authorization,
			PriceRevision: grant.PriceRevision, Currency: grant.Currency, Minor: grant.Minor,
			AuthorizationContinued: current.Authorization != "" && active(current.ExpiresAt, time.Now()),
		})
	})
}

func (s *Store) ConfigureHolding(ctx context.Context, holding Holding) error {
	price := holding.Price
	if !validText(holding.Workspace, holding.Feature, holding.Authorization, price.Revision) || !validSuite(holding.Suite) ||
		!validCurrency(price.Currency) || price.HoldingMinor < 0 || price.CallMinor < 0 || holding.CallLimit < 0 || !validExpiry(holding.ExpiresAt) {
		return ErrInvalid
	}
	holding.ExpiresAt = holding.ExpiresAt.UTC()
	return s.transaction(ctx, func(tx *sql.Tx) error {
		feature, err := getFeature(ctx, tx, holding.Workspace, holding.Feature)
		if err != nil || !active(feature.ExpiresAt, time.Now()) {
			return authorizationError(err)
		}
		current, err := getHolding(ctx, tx, holding.Workspace, holding.Suite)
		if err == nil && current == holding {
			return nil
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if current.Authorization == holding.Authorization {
			return ErrConflict
		}
		key := holding.Suite
		for _, kind := range []string{"holding_granted", "holding_updated"} {
			used, err := lineExists(ctx, tx, holding.Workspace, kind, key, key.SuiteID, holding.Authorization)
			if err != nil {
				return err
			}
			if used {
				return ErrConflict
			}
		}
		if err := savePrice(ctx, tx, holding); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO suite_billing_holdings(workspace, publisher, suite, payload) VALUES (?, ?, ?, ?)
			ON CONFLICT (workspace, publisher, suite) DO UPDATE SET payload = excluded.payload, revoked = 0`,
			holding.Workspace, key.PublisherID, key.SuiteID, encode(holding))
		if err != nil {
			return err
		}
		line := Line{
			Kind: "holding_granted", Suite: key, Subject: key.SuiteID, Reference: holding.Authorization,
			PriceRevision: price.Revision, Currency: price.Currency, Minor: price.HoldingMinor,
		}
		if current.Authorization != "" && active(current.ExpiresAt, time.Now()) {
			line.Kind, line.Minor = "holding_updated", 0
			line.AuthorizationRestarted = current.Feature != holding.Feature
		}
		return appendLine(ctx, tx, holding.Workspace, line)
	})
}

func savePrice(ctx context.Context, tx *sql.Tx, holding Holding) error {
	key := holding.Suite
	var price Price
	err := readPayload(tx.QueryRowContext(ctx, `SELECT payload FROM suite_billing_prices
		WHERE workspace = ? AND publisher = ? AND suite = ? AND revision = ?`,
		holding.Workspace, key.PublisherID, key.SuiteID, holding.Price.Revision), &price)
	if err == nil {
		if price != holding.Price {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO suite_billing_prices(workspace, publisher, suite, revision, payload) VALUES (?, ?, ?, ?, ?)`,
		holding.Workspace, key.PublisherID, key.SuiteID, holding.Price.Revision, encode(holding.Price))
	return err
}

func (s *Store) RevokeFeature(ctx context.Context, workspace, feature, authorization, evidence string) error {
	if !validText(workspace, feature, authorization, evidence) {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		current, err := getFeature(ctx, tx, workspace, feature)
		if errors.Is(err, ErrNotFound) {
			var recorded bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM suite_billing_history
				WHERE workspace = ? AND kind = 'feature_revoked' AND subject = ? AND reference = ?
				AND json_extract(payload, '$.feature') = ?)`, workspace, authorization, evidence, feature).Scan(&recorded)
			if err != nil {
				return err
			}
			if !recorded {
				return ErrNotFound
			}
			return nil
		}
		if err != nil {
			return err
		}
		if current.Authorization != authorization {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE suite_billing_features SET revoked = 1 WHERE workspace = ? AND feature = ?`, workspace, feature)
		if err != nil {
			return err
		}
		return appendLine(ctx, tx, workspace, Line{Kind: "feature_revoked", Feature: feature, Subject: authorization, Reference: evidence})
	})
}

func (s *Store) RevokeHolding(ctx context.Context, workspace string, key resource.SuiteKey, authorization, evidence string) error {
	if !validText(workspace, authorization, evidence) || !validSuite(key) {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		current, err := getHolding(ctx, tx, workspace, key)
		if errors.Is(err, ErrNotFound) {
			return existingRevocation(ctx, tx, workspace, "holding_revoked", key, authorization, evidence)
		}
		if err != nil {
			return err
		}
		if current.Authorization != authorization {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE suite_billing_holdings SET revoked = 1 WHERE workspace = ? AND publisher = ? AND suite = ?`,
			workspace, key.PublisherID, key.SuiteID)
		if err != nil {
			return err
		}
		return appendLine(ctx, tx, workspace, Line{Kind: "holding_revoked", Suite: key, Subject: authorization, Reference: evidence})
	})
}

func existingRevocation(ctx context.Context, tx *sql.Tx, workspace, kind string, key resource.SuiteKey, authorization, evidence string) error {
	ok, err := lineExists(ctx, tx, workspace, kind, key, authorization, evidence)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

func (s *Store) Terms(ctx context.Context, workspace string, key resource.SuiteKey) (Holding, error) {
	if !validText(workspace) || !validSuite(key) {
		return Holding{}, ErrInvalid
	}
	var holding Holding
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		holding, _, err = checkEntitlement(ctx, tx, workspace, key)
		return err
	})
	return holding, err
}

func checkEntitlement(ctx context.Context, tx *sql.Tx, workspace string, key resource.SuiteKey) (Holding, FeatureGrant, error) {
	holding, err := getHolding(ctx, tx, workspace, key)
	now := time.Now()
	if err != nil || !active(holding.ExpiresAt, now) {
		return Holding{}, FeatureGrant{}, authorizationError(err)
	}
	grant, err := getFeature(ctx, tx, workspace, holding.Feature)
	if err != nil || !active(grant.ExpiresAt, now) {
		return Holding{}, FeatureGrant{}, authorizationError(err)
	}
	return holding, grant, nil
}

func holdingPeriodStart(ctx context.Context, tx *sql.Tx, holding Holding) (int64, error) {
	key := holding.Suite
	var firstEvent int64
	err := tx.QueryRowContext(ctx, `SELECT g.id FROM suite_billing_history g
		WHERE g.workspace = ? AND g.publisher = ? AND g.suite = ? AND g.kind = 'holding_granted'
		ORDER BY g.id DESC LIMIT 1`, holding.Workspace, key.PublisherID, key.SuiteID).Scan(&firstEvent)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrDenied
	}
	if err != nil {
		return 0, err
	}
	var current, revoked bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM suite_billing_history WHERE workspace = ? AND publisher = ? AND suite = ?
		  AND kind IN ('holding_granted', 'holding_updated') AND subject = ? AND reference = ? AND id >= ?
	), EXISTS(
		SELECT 1 FROM suite_billing_history WHERE workspace = ? AND publisher = ? AND suite = ?
		  AND kind = 'holding_revoked' AND id > ?
	)`, holding.Workspace, key.PublisherID, key.SuiteID, key.SuiteID, holding.Authorization, firstEvent,
		holding.Workspace, key.PublisherID, key.SuiteID, firstEvent).Scan(&current, &revoked)
	if err != nil {
		return 0, err
	}
	if !current || revoked {
		return 0, ErrDenied
	}
	return firstEvent, nil
}

func getFeature(ctx context.Context, tx *sql.Tx, workspace, feature string) (FeatureGrant, error) {
	var out FeatureGrant
	err := readPayload(tx.QueryRowContext(ctx, `SELECT payload FROM suite_billing_features
		WHERE workspace = ? AND feature = ? AND revoked = 0`, workspace, feature), &out)
	return out, err
}

func getHolding(ctx context.Context, tx *sql.Tx, workspace string, key resource.SuiteKey) (Holding, error) {
	var out Holding
	err := readPayload(tx.QueryRowContext(ctx, `SELECT payload FROM suite_billing_holdings
		WHERE workspace = ? AND publisher = ? AND suite = ? AND revoked = 0`, workspace, key.PublisherID, key.SuiteID), &out)
	return out, err
}

func authorizationError(err error) error {
	if err == nil || errors.Is(err, ErrNotFound) {
		return ErrDenied
	}
	return err
}

func validExpiry(at time.Time) bool {
	return at.Year() >= 0 && at.Year() <= 9999
}

// CheckEntitlement adapts the ledger to the resource service's workspace authorization hook.
func (s *Store) CheckEntitlement(ctx context.Context, caller resource.Caller, key resource.SuiteKey) error {
	_, err := s.Terms(ctx, caller.WorkspaceID, key)
	return err
}

// CheckContinuation rechecks revocation and expiry without replacing the price or target already accepted.
func (s *Store) CheckContinuation(ctx context.Context, request Request) error {
	return s.checkAcceptedCall(ctx, request, Reserved)
}

// CheckVerifiedResult rechecks authorization before using a previously verified result.
func (s *Store) CheckVerifiedResult(ctx context.Context, request Request) error {
	return s.checkAcceptedCall(ctx, request, Succeeded)
}

// CheckResultAccess permits verification of an admitted result without authorizing another dispatch.
func (s *Store) CheckResultAccess(ctx context.Context, request Request) error {
	return s.checkAcceptedCall(ctx, request, Reserved, Unknown, Succeeded)
}

func (s *Store) checkAcceptedCall(ctx context.Context, request Request, statuses ...Status) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		call, err := getReceipt(ctx, tx, request.Workspace, request.InvocationID)
		if err != nil {
			return err
		}
		if call.Request != request || !slices.Contains(statuses, call.Status) {
			return ErrConflict
		}
		holding, _, err := checkEntitlement(ctx, tx, request.Workspace, request.Target.SuiteKey)
		if err != nil {
			return err
		}
		if call.Feature != "" && holding.Feature != call.Feature {
			return ErrDenied
		}
		firstEvent, err := holdingPeriodStart(ctx, tx, holding)
		if err != nil {
			return err
		}
		var reservedAt int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM suite_billing_history
			WHERE workspace = ? AND kind = 'reserved' AND subject = ? AND reference = ?`,
			request.Workspace, request.InvocationID, call.ID).Scan(&reservedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		if reservedAt <= firstEvent {
			return ErrDenied
		}
		events, err := readPayloads[Line](ctx, tx, `SELECT payload FROM suite_billing_history
			WHERE workspace = ? AND id > ? AND kind IN ('holding_granted', 'holding_updated', 'holding_revoked', 'feature_granted', 'feature_revoked')`,
			request.Workspace, reservedAt)
		if err != nil {
			return err
		}
		for _, event := range events {
			switch event.Kind {
			case "holding_granted", "holding_revoked", "holding_updated":
				if event.Suite == request.Target.SuiteKey && (event.Kind != "holding_updated" || event.AuthorizationRestarted) {
					return ErrDenied
				}
			case "feature_granted":
				if !event.AuthorizationContinued && (call.Feature == "" || event.Subject == call.Feature) {
					return ErrDenied
				}
			case "feature_revoked":
				// Older preview ledgers did not record the feature key on every revocation.
				if call.Feature == "" || event.Feature == "" || event.Feature == call.Feature {
					return ErrDenied
				}
			}
		}
		return nil
	})
}
