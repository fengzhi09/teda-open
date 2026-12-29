package suitebilling

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"teda/internal/resource"
)

const schema = `
CREATE TABLE IF NOT EXISTS suite_billing_features (
	workspace TEXT NOT NULL,
	feature TEXT NOT NULL,
	payload TEXT NOT NULL,
	revoked INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (workspace, feature)
);
CREATE TABLE IF NOT EXISTS suite_billing_holdings (
	workspace TEXT NOT NULL,
	publisher TEXT NOT NULL,
	suite TEXT NOT NULL,
	payload TEXT NOT NULL,
	revoked INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (workspace, publisher, suite)
);
CREATE TABLE IF NOT EXISTS suite_billing_prices (
	workspace TEXT NOT NULL,
	publisher TEXT NOT NULL,
	suite TEXT NOT NULL,
	revision TEXT NOT NULL,
	payload TEXT NOT NULL,
	PRIMARY KEY (workspace, publisher, suite, revision)
);
CREATE TABLE IF NOT EXISTS suite_billing_calls (
	workspace TEXT NOT NULL,
	invocation_id TEXT NOT NULL,
	publisher TEXT NOT NULL,
	suite TEXT NOT NULL,
	status TEXT NOT NULL,
	payload TEXT NOT NULL,
	PRIMARY KEY (workspace, invocation_id)
);
CREATE INDEX IF NOT EXISTS suite_billing_quota ON suite_billing_calls(workspace, publisher, suite, status);
CREATE TABLE IF NOT EXISTS suite_billing_history (
	id INTEGER PRIMARY KEY,
	workspace TEXT NOT NULL,
	kind TEXT NOT NULL,
	publisher TEXT NOT NULL,
	suite TEXT NOT NULL,
	subject TEXT NOT NULL,
	reference TEXT NOT NULL,
	payload TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS suite_billing_workspace_history ON suite_billing_history(workspace, id);
CREATE INDEX IF NOT EXISTS suite_billing_holding_history ON suite_billing_history(workspace, publisher, suite, kind, id);
CREATE INDEX IF NOT EXISTS suite_billing_holding_authorization
	ON suite_billing_history(workspace, publisher, suite, reference, id) WHERE kind IN ('holding_granted', 'holding_updated');
CREATE INDEX IF NOT EXISTS suite_billing_reservations
	ON suite_billing_history(workspace, subject, reference, id) WHERE kind = 'reserved';
CREATE INDEX IF NOT EXISTS suite_billing_outcome_evidence
	ON suite_billing_history(workspace, reference) WHERE kind IN ('succeeded', 'unknown', 'failed', 'canceled');
CREATE UNIQUE INDEX IF NOT EXISTS suite_billing_success_evidence
	ON suite_billing_history(workspace, reference) WHERE kind = 'succeeded';
CREATE UNIQUE INDEX IF NOT EXISTS suite_billing_adjustment_command
	ON suite_billing_history(workspace, reference) WHERE kind = 'call_adjusted';
CREATE UNIQUE INDEX IF NOT EXISTS suite_billing_adjustment_evidence
	ON suite_billing_history(workspace, json_extract(payload, '$.adjustment.evidence')) WHERE kind = 'call_adjusted';
CREATE UNIQUE INDEX IF NOT EXISTS suite_billing_grant_history
	ON suite_billing_history(workspace, kind, publisher, suite, subject, reference)
	WHERE kind IN ('feature_granted', 'holding_granted');
`

type Store struct {
	db   *sql.DB
	path string
}

// Open uses a file in trusted host state so independent processes share one quota.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, ErrInvalid
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db, path: abs}
	err = store.transaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, schema)
		return err
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// Directory includes the database and its SQLite sidecar files.
func (s *Store) Directory() string { return filepath.Dir(s.path) }

func (s *Store) Close() error { return s.db.Close() }

// A write lock taken before reading prevents two processes reserving the same last call.
func (s *Store) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type jsonPayload struct{ value any }

func (payload jsonPayload) Value() (driver.Value, error) {
	raw, err := json.Marshal(payload.value)
	return string(raw), err
}

func encode(value any) jsonPayload { return jsonPayload{value: value} }

func readPayload(row *sql.Row, value any) error {
	var raw string
	if err := row.Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return json.Unmarshal([]byte(raw), value)
}

func appendLine(ctx context.Context, tx *sql.Tx, workspace string, line Line) error {
	line.At = time.Now().UTC()
	_, err := tx.ExecContext(ctx, `INSERT INTO suite_billing_history
		(workspace, kind, publisher, suite, subject, reference, payload) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		workspace, line.Kind, line.Suite.PublisherID, line.Suite.SuiteID, line.Subject, line.Reference, encode(line))
	return err
}

func lineExists(ctx context.Context, tx *sql.Tx, workspace, kind string, key resource.SuiteKey, subject, reference string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM suite_billing_history
		WHERE workspace = ? AND kind = ? AND publisher = ? AND suite = ? AND subject = ? AND reference = ?)`,
		workspace, kind, key.PublisherID, key.SuiteID, subject, reference).Scan(&exists)
	return exists, err
}
