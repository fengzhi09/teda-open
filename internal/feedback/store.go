package feedback

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

type Store struct {
	db  *sql.DB
	cfg Config
}

func Open(ctx context.Context, cfg Config) (*Store, error) {
	if !tokens(cfg.Scope.WorkspaceID, cfg.Scope.ProjectID, cfg.Scope.PermissionScope, cfg.Scope.ScorerVersion) ||
		cfg.Authorize == nil || !filepath.IsAbs(cfg.PrivateDir) {
		return nil, ErrInvalid
	}
	s := &Store{cfg: cfg}
	canWrite := s.authorize(ctx, Write) == nil
	if !canWrite {
		if err := s.authorize(ctx, Read); err != nil {
			return nil, err
		}
	}
	dir := filepath.Clean(cfg.PrivateDir)
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if real != dir || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, fmt.Errorf("%w: expected private directory", ErrInvalid)
	}
	path := filepath.Join(dir, "feedback.sqlite")
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			if suffix == "" && !canWrite {
				return nil, ErrDenied
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return nil, fmt.Errorf("%w: expected private database files", ErrInvalid)
		}
	}
	if canWrite {
		if err := s.authorize(ctx, Write); err != nil {
			return nil, err
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0600)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(250)&_txlock=immediate"}
	if !canWrite {
		dsn.RawQuery += "&mode=ro"
	}
	s.db, err = sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	s.db.SetMaxOpenConns(1)
	if canWrite {
		err = s.initialize(ctx)
	} else {
		err = s.checkBinding(ctx, s.db)
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) initialize(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS scope (singleton INTEGER PRIMARY KEY CHECK(singleton=1), binding TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS receipts (seq INTEGER PRIMARY KEY, id TEXT UNIQUE NOT NULL, payload BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS claims (key TEXT PRIMARY KEY, event_id TEXT NOT NULL);
`); err != nil {
		return err
	}
	binding, err := json.Marshal(s.cfg.Scope)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO scope VALUES(1,?) ON CONFLICT DO NOTHING", string(binding)); err != nil {
		return err
	}
	if err := s.checkBinding(ctx, tx); err != nil {
		return err
	}
	if err := s.authorize(ctx, Write); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) checkBinding(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	binding, err := json.Marshal(s.cfg.Scope)
	if err != nil {
		return err
	}
	var stored string
	if err := db.QueryRowContext(ctx, "SELECT binding FROM scope WHERE singleton=1").Scan(&stored); err != nil {
		return err
	}
	if stored != string(binding) {
		return ErrDenied
	}
	return nil
}

func (s *Store) authorize(ctx context.Context, action Action) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.cfg.Authorize(ctx, s.cfg.Scope, action); err != nil {
		return ErrDenied
	}
	return ctx.Err()
}

func (s *Store) Close() error { return s.db.Close() }

// Record writes in dependency order in one transaction. The host owns retry IDs and
// timestamps. Measurement failure should be reported separately from the business result.
func (s *Store) Record(ctx context.Context, facts ...Fact) error {
	if err := s.authorize(ctx, Write); err != nil {
		return err
	}
	if len(facts) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for index, fact := range facts {
		if err := record(ctx, tx, fact); err != nil {
			return fmt.Errorf("feedback receipt %d: %w", index+1, err)
		}
	}
	if err := s.authorize(ctx, Write); err != nil {
		return err
	}
	return tx.Commit()
}

func record(ctx context.Context, tx *sql.Tx, fact Fact) error {
	if err := fact.validate(); err != nil {
		return err
	}
	fact.At = fact.At.UTC()
	payload, err := json.Marshal(fact)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "INSERT INTO receipts(id,payload) VALUES (?,?) ON CONFLICT(id) DO NOTHING", fact.EventID, payload)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var previous []byte
		if err := tx.QueryRowContext(ctx, "SELECT payload FROM receipts WHERE id=?", fact.EventID).Scan(&previous); err != nil {
			return err
		}
		if !bytes.Equal(previous, payload) {
			return ErrConflict
		}
		return nil
	}
	return fact.link(ctx, tx)
}

func claimKey(parts ...string) string {
	encoded, _ := json.Marshal(parts)
	return string(encoded)
}

func claim(ctx context.Context, tx *sql.Tx, fact Fact, parts ...string) error {
	result, err := tx.ExecContext(ctx, "INSERT INTO claims VALUES (?,?) ON CONFLICT DO NOTHING", claimKey(parts...), fact.EventID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

func claimed(ctx context.Context, tx *sql.Tx, parts ...string) (Fact, bool, error) {
	var payload []byte
	err := tx.QueryRowContext(ctx, `SELECT payload FROM claims JOIN receipts ON event_id=id WHERE key=?`, claimKey(parts...)).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return Fact{}, false, nil
	}
	if err != nil {
		return Fact{}, false, err
	}
	var found Fact
	err = json.Unmarshal(payload, &found)
	return found, true, err
}

type Receipt struct {
	Sequence int64
	Fact     Fact
}

// Page returns sanitized facts in insertion order. Use the final Sequence for the next page.
func (s *Store) Page(ctx context.Context, after int64, limit int) ([]Receipt, error) {
	if err := s.authorize(ctx, Read); err != nil {
		return nil, err
	}
	if after < 0 || limit < 1 || limit > 1000 {
		return nil, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, "SELECT seq,payload FROM receipts WHERE seq>? ORDER BY seq LIMIT ?", after, limit)
	if err != nil {
		return nil, err
	}
	data, err := readRows(rows)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, Read); err != nil {
		return nil, err
	}
	return data, nil
}

func readRows(rows *sql.Rows) ([]Receipt, error) {
	defer rows.Close()
	var data []Receipt
	for rows.Next() {
		var row Receipt
		var payload []byte
		if err := rows.Scan(&row.Sequence, &payload); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(payload, &row.Fact); err != nil {
			return nil, err
		}
		data = append(data, row)
	}
	return data, rows.Err()
}
