package interaction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const interactionSchemaSQL = `
PRAGMA foreign_keys = ON;
PRAGMA journal_mode = WAL;
PRAGMA synchronous = FULL;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS schema_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS grants (
	grant_id TEXT PRIMARY KEY,
	goal_id TEXT NOT NULL,
	goal_revision TEXT NOT NULL,
	project_id TEXT NOT NULL,
	subject TEXT NOT NULL,
	driver_id TEXT NOT NULL,
	driver_version TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	grant_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_grants_goal_status ON grants(goal_id, status);

CREATE TABLE IF NOT EXISTS proposals (
	proposal_id TEXT PRIMARY KEY,
	goal_id TEXT NOT NULL,
	goal_revision TEXT NOT NULL,
	subject TEXT NOT NULL,
	driver_id TEXT NOT NULL,
	status TEXT NOT NULL,
	presentation_digest TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	proposal_json TEXT NOT NULL,
	input_text TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_proposals_goal_status ON proposals(goal_id, status);

CREATE TABLE IF NOT EXISTS approvals (
	approval_id TEXT PRIMARY KEY,
	proposal_id TEXT NOT NULL UNIQUE,
	goal_id TEXT NOT NULL,
	decision TEXT NOT NULL,
	grant_id TEXT NOT NULL DEFAULT '',
	claim_id TEXT NOT NULL DEFAULT '',
	approval_json TEXT NOT NULL,
	decided_at TEXT NOT NULL,
	claimed_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_approvals_goal ON approvals(goal_id);

CREATE TABLE IF NOT EXISTS claims (
	claim_id TEXT PRIMARY KEY,
	proposal_id TEXT NOT NULL UNIQUE,
	approval_id TEXT NOT NULL UNIQUE,
	grant_id TEXT NOT NULL,
	goal_id TEXT NOT NULL,
	claim_json TEXT NOT NULL,
	claimed_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_claims_goal ON claims(goal_id);

CREATE TABLE IF NOT EXISTS receipts (
	receipt_id TEXT PRIMARY KEY,
	proposal_id TEXT NOT NULL UNIQUE,
	claim_id TEXT UNIQUE,
	driver_receipt_id TEXT NOT NULL DEFAULT '',
	goal_id TEXT NOT NULL,
	run_id TEXT NOT NULL,
	status TEXT NOT NULL,
	effect_status TEXT NOT NULL,
	stop_state TEXT NOT NULL,
	needs_reconcile INTEGER NOT NULL DEFAULT 0,
	receipt_json TEXT NOT NULL,
	started_at TEXT NOT NULL,
	finished_at TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_receipts_goal ON receipts(goal_id, started_at);
CREATE INDEX IF NOT EXISTS idx_receipts_driver_rec ON receipts(driver_receipt_id);

CREATE TABLE IF NOT EXISTS reconciliations (
	reconcile_id TEXT PRIMARY KEY,
	receipt_id TEXT NOT NULL,
	goal_id TEXT NOT NULL,
	record_json TEXT NOT NULL,
	checked_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_reconciliations_receipt ON reconciliations(receipt_id, checked_at);

CREATE TABLE IF NOT EXISTS evidence_meta (
	evidence_id TEXT PRIMARY KEY,
	goal_id TEXT NOT NULL,
	proposal_id TEXT NOT NULL DEFAULT '',
	receipt_id TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	media_type TEXT NOT NULL,
	byte_size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	summary TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	observation_ref_json TEXT NOT NULL DEFAULT '',
	captured_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_evidence_goal ON evidence_meta(goal_id);

CREATE TABLE IF NOT EXISTS stop_barriers (
	barrier_key TEXT PRIMARY KEY,
	goal_id TEXT NOT NULL,
	proposal_id TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	requested_by_json TEXT NOT NULL,
	requested_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_stop_barriers_goal ON stop_barriers(goal_id);

CREATE TABLE IF NOT EXISTS audit_events (
	event_id TEXT PRIMARY KEY,
	goal_id TEXT NOT NULL,
	proposal_id TEXT NOT NULL DEFAULT '',
	receipt_id TEXT NOT NULL DEFAULT '',
	event_json TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_goal_time ON audit_events(goal_id, created_at);
`

func initInteractionSchema(db *sql.DB) error {
	if _, err := db.Exec(interactionSchemaSQL); err != nil {
		return fmt.Errorf("初始化动作引擎数据库 schema 失败: %w", err)
	}
	var rawVer string
	err := db.QueryRow(`SELECT value FROM schema_meta WHERE key = 'schema_version'`).Scan(&rawVer)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := db.Exec(`INSERT INTO schema_meta(key, value) VALUES('schema_version', ?)`, strconv.Itoa(SchemaVersion)); err != nil {
			return fmt.Errorf("写入 schema_version 失败: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("读取 schema_version 失败: %w", err)
	} else {
		ver, convErr := strconv.Atoi(strings.TrimSpace(rawVer))
		if convErr != nil || ver != SchemaVersion {
			return fmt.Errorf("%w: 数据库版本 %q 与当前版本 %d 不兼容", ErrInvalidInput, rawVer, SchemaVersion)
		}
	}
	if err := migrateInteractionSchema(db); err != nil {
		return err
	}
	return nil
}

const deliveryIndexBackfillMetaKey = "delivery_index_backfill_v1"

func migrateInteractionSchema(db *sql.DB) error {
	propCols, err := tableColumnSet(db, "proposals")
	if err != nil {
		return fmt.Errorf("检查 proposals 表结构失败: %w", err)
	}
	propChanged := false
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{"delivery_id", `ALTER TABLE proposals ADD COLUMN delivery_id TEXT NOT NULL DEFAULT ''`},
		{"delivery_version", `ALTER TABLE proposals ADD COLUMN delivery_version INTEGER NOT NULL DEFAULT 0`},
		{"created_at_ns", `ALTER TABLE proposals ADD COLUMN created_at_ns INTEGER NOT NULL DEFAULT 0`},
	} {
		if !propCols[col.name] {
			if _, err := db.Exec(col.ddl); err != nil {
				return fmt.Errorf("迁移 proposals.%s 字段失败: %w", col.name, err)
			}
			propChanged = true
		}
	}

	recCols, err := tableColumnSet(db, "receipts")
	if err != nil {
		return fmt.Errorf("检查 receipts 表结构失败: %w", err)
	}
	recChanged := false
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{"delivery_id", `ALTER TABLE receipts ADD COLUMN delivery_id TEXT NOT NULL DEFAULT ''`},
		{"delivery_version", `ALTER TABLE receipts ADD COLUMN delivery_version INTEGER NOT NULL DEFAULT 0`},
		{"started_at_ns", `ALTER TABLE receipts ADD COLUMN started_at_ns INTEGER NOT NULL DEFAULT 0`},
		{"has_finished", `ALTER TABLE receipts ADD COLUMN has_finished INTEGER NOT NULL DEFAULT 0`},
		{"finished_at_ns", `ALTER TABLE receipts ADD COLUMN finished_at_ns INTEGER NOT NULL DEFAULT 0`},
		{"has_passed_assertions", `ALTER TABLE receipts ADD COLUMN has_passed_assertions INTEGER NOT NULL DEFAULT 0`},
	} {
		if !recCols[col.name] {
			if _, err := db.Exec(col.ddl); err != nil {
				return fmt.Errorf("迁移 receipts.%s 字段失败: %w", col.name, err)
			}
			recChanged = true
		}
	}

	var backfillDone string
	metaErr := db.QueryRow(`SELECT value FROM schema_meta WHERE key = ?`, deliveryIndexBackfillMetaKey).Scan(&backfillDone)
	if metaErr != nil && !errors.Is(metaErr, sql.ErrNoRows) {
		return fmt.Errorf("读取回填标记失败: %w", metaErr)
	}
	if propChanged || recChanged || backfillDone != "1" {
		if err := backfillProposalIndexColumns(db); err != nil {
			return fmt.Errorf("回填 proposals 交付索引字段失败: %w", err)
		}
		if err := backfillReceiptIndexColumns(db); err != nil {
			return fmt.Errorf("回填 receipts 交付索引字段失败: %w", err)
		}
	}

	// 索引必须在旧表完成 ALTER TABLE 加列之后创建，避免旧库建索引报错。
	for _, idxSQL := range []string{
		`CREATE INDEX IF NOT EXISTS idx_proposals_goal_delivery ON proposals(goal_id, delivery_id, delivery_version, created_at_ns DESC, proposal_id DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_receipts_goal_delivery_time ON receipts(goal_id, delivery_id, delivery_version, started_at_ns DESC, has_finished DESC, finished_at_ns DESC, receipt_id DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_receipts_goal_delivery_effect ON receipts(goal_id, delivery_id, delivery_version, effect_status, started_at_ns ASC, has_finished ASC, finished_at_ns ASC, receipt_id ASC)`,
		`CREATE INDEX IF NOT EXISTS idx_receipts_goal_delivery_asserted ON receipts(goal_id, delivery_id, delivery_version, has_passed_assertions, status, started_at_ns ASC, has_finished ASC, finished_at_ns ASC, receipt_id ASC)`,
	} {
		if _, err := db.Exec(idxSQL); err != nil {
			return fmt.Errorf("创建交付索引失败: %w", err)
		}
	}
	if backfillDone != "1" {
		if _, err := db.Exec(`
			INSERT INTO schema_meta(key, value) VALUES(?, '1')
			ON CONFLICT(key) DO UPDATE SET value = '1'
		`, deliveryIndexBackfillMetaKey); err != nil {
			return fmt.Errorf("写入交付索引回填标记失败: %w", err)
		}
	}
	return nil
}

func tableColumnSet(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var (
			cid        int
			name, ctyp string
			notNull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctyp, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[strings.ToLower(strings.TrimSpace(name))] = true
	}
	return cols, rows.Err()
}

func backfillProposalIndexColumns(db *sql.DB) error {
	const batchSize = 200
	var lastRowID int64
	for {
		rows, err := db.Query(`
			SELECT rowid, proposal_id, proposal_json FROM proposals
			WHERE rowid > ?
			ORDER BY rowid ASC
			LIMIT ?
		`, lastRowID, batchSize)
		if err != nil {
			return err
		}
		type item struct {
			rowID int64
			id    string
			raw   string
		}
		var batch []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.rowID, &it.id, &it.raw); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, it)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		for _, it := range batch {
			var p Proposal
			if err := json.Unmarshal([]byte(it.raw), &p); err != nil {
				_ = tx.Rollback()
				return err
			}
			dlvID, dlvVer := deliveryColumnValues(p.Delivery)
			if _, err := tx.Exec(`
				UPDATE proposals
				SET delivery_id = ?, delivery_version = ?, created_at_ns = ?
				WHERE proposal_id = ?
			`, dlvID, dlvVer, timeToUnixNano(p.CreatedAt), it.id); err != nil {
				_ = tx.Rollback()
				return err
			}
			lastRowID = it.rowID
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if len(batch) < batchSize {
			return nil
		}
	}
}

func backfillReceiptIndexColumns(db *sql.DB) error {
	const batchSize = 200
	var lastRowID int64
	for {
		rows, err := db.Query(`
			SELECT rowid, receipt_id, receipt_json FROM receipts
			WHERE rowid > ?
			ORDER BY rowid ASC
			LIMIT ?
		`, lastRowID, batchSize)
		if err != nil {
			return err
		}
		type item struct {
			rowID int64
			id    string
			raw   string
		}
		var batch []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.rowID, &it.id, &it.raw); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, it)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		for _, it := range batch {
			var r Receipt
			if err := json.Unmarshal([]byte(it.raw), &r); err != nil {
				_ = tx.Rollback()
				return err
			}
			dlvID, dlvVer := deliveryColumnValues(r.Delivery)
			hasFin, finNS := finishedColumnValues(r.FinishedAt)
			hasPassed := 0
			if receiptHasAllPassedAssertions(r.Assertions) {
				hasPassed = 1
			}
			if _, err := tx.Exec(`
				UPDATE receipts
				SET delivery_id = ?, delivery_version = ?,
				    started_at_ns = ?, has_finished = ?, finished_at_ns = ?,
				    has_passed_assertions = ?
				WHERE receipt_id = ?
			`, dlvID, dlvVer, timeToUnixNano(r.StartedAt), hasFin, finNS, hasPassed, it.id); err != nil {
				_ = tx.Rollback()
				return err
			}
			lastRowID = it.rowID
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if len(batch) < batchSize {
			return nil
		}
	}
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func timeToUnixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().UnixNano()
}

func deliveryColumnValues(b *DeliveryBinding) (string, int) {
	if b == nil {
		return "", 0
	}
	return strings.TrimSpace(b.DeliveryID), b.DeliveryVersion
}

func finishedColumnValues(t *time.Time) (int, int64) {
	if t == nil {
		return 0, 0
	}
	return 1, timeToUnixNano(*t)
}

func receiptHasAllPassedAssertions(assertions []AssertionResult) bool {
	if len(assertions) == 0 {
		return false
	}
	for _, a := range assertions {
		if !a.Passed || strings.TrimSpace(a.Kind) == "" {
			return false
		}
	}
	return true
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") || strings.Contains(msg, "constraint failed")
}

// stateStore 封装 SQLite 连接与串行化事务边界，不跨外部驱动 IO 持锁。
type stateStore struct {
	db     *sql.DB
	mu     sync.Mutex
	closed bool
}

func openStateStore(dbPath string) (*stateStore, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("打开动作引擎 SQLite 失败: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := initInteractionSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &stateStore{db: db}, nil
}

func (s *stateStore) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.db.Close()
}

// withTx 在 mu 保护下执行单个短事务（绝不跨驱动网络/IO 调用持有）。
func (s *stateStore) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *stateStore) withRead(fn func(db *sql.DB) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return fn(s.db)
}

func insertAuditTx(tx *sql.Tx, ev AuditEvent) error {
	if ev.EventID == "" {
		id, err := newID("aud")
		if err != nil {
			return err
		}
		ev.EventID = id
	}
	ev.Summary = SanitizeSummary(ev.Summary)
	ev.CreatedAt = ev.CreatedAt.UTC()
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`
		INSERT INTO audit_events(event_id, goal_id, proposal_id, receipt_id, event_json, created_at)
		VALUES(?, ?, ?, ?, ?, ?)
	`, ev.EventID, ev.GoalID, ev.ProposalID, ev.ReceiptID, string(b), formatTime(ev.CreatedAt))
	return err
}

func loadProposalTx(tx *sql.Tx, proposalID string) (Proposal, string, error) {
	var raw, inputText string
	err := tx.QueryRow(`SELECT proposal_json, input_text FROM proposals WHERE proposal_id = ?`, proposalID).Scan(&raw, &inputText)
	if errors.Is(err, sql.ErrNoRows) {
		return Proposal{}, "", ErrNotFound
	}
	if err != nil {
		return Proposal{}, "", err
	}
	var p Proposal
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return Proposal{}, "", err
	}
	return p, inputText, nil
}

func saveProposalStatusTx(tx *sql.Tx, p Proposal, clearInput bool, now time.Time) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if clearInput {
		_, err = tx.Exec(`
			UPDATE proposals
			SET status = ?, proposal_json = ?, input_text = '', updated_at = ?
			WHERE proposal_id = ?
		`, string(p.Status), string(b), formatTime(now), p.ProposalID)
		return err
	}
	_, err = tx.Exec(`
		UPDATE proposals
		SET status = ?, proposal_json = ?, updated_at = ?
		WHERE proposal_id = ?
	`, string(p.Status), string(b), formatTime(now), p.ProposalID)
	return err
}

func loadApprovalByProposalTx(tx *sql.Tx, proposalID string) (ApprovalReceipt, bool, error) {
	var raw string
	err := tx.QueryRow(`SELECT approval_json FROM approvals WHERE proposal_id = ?`, proposalID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalReceipt{}, false, nil
	}
	if err != nil {
		return ApprovalReceipt{}, false, err
	}
	var a ApprovalReceipt
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return ApprovalReceipt{}, false, err
	}
	return a, true, nil
}

func loadReceiptByIDTx(tx *sql.Tx, receiptID string) (Receipt, error) {
	var raw string
	err := tx.QueryRow(`SELECT receipt_json FROM receipts WHERE receipt_id = ?`, receiptID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, ErrNotFound
	}
	if err != nil {
		return Receipt{}, err
	}
	var r Receipt
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return Receipt{}, err
	}
	return r, nil
}

func loadReceiptByProposalTx(tx *sql.Tx, proposalID string) (Receipt, bool, error) {
	var raw string
	err := tx.QueryRow(`SELECT receipt_json FROM receipts WHERE proposal_id = ?`, proposalID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	var r Receipt
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return Receipt{}, false, err
	}
	return r, true, nil
}

func saveReceiptTx(tx *sql.Tx, r Receipt, now time.Time) error {
	r.Summary = SanitizeSummary(r.Summary)
	r.ErrorMessage = SanitizeSummary(r.ErrorMessage)
	r.StopReason = SanitizeSummary(r.StopReason)
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	var claimArg any
	if r.ClaimID != "" {
		claimArg = r.ClaimID
	}
	fin := ""
	if r.FinishedAt != nil {
		fin = formatTime(*r.FinishedAt)
	}
	needsRec := 0
	if r.NeedsReconcile {
		needsRec = 1
	}
	dlvID, dlvVer := deliveryColumnValues(r.Delivery)
	hasFin, finNS := finishedColumnValues(r.FinishedAt)
	hasPassed := 0
	if receiptHasAllPassedAssertions(r.Assertions) {
		hasPassed = 1
	}
	_, err = tx.Exec(`
		INSERT INTO receipts(
			receipt_id, proposal_id, claim_id, driver_receipt_id, goal_id, run_id,
			status, effect_status, stop_state, needs_reconcile, receipt_json,
			delivery_id, delivery_version, started_at_ns, has_finished, finished_at_ns, has_passed_assertions,
			started_at, finished_at, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(receipt_id) DO UPDATE SET
			driver_receipt_id = excluded.driver_receipt_id,
			status = excluded.status,
			effect_status = excluded.effect_status,
			stop_state = excluded.stop_state,
			needs_reconcile = excluded.needs_reconcile,
			receipt_json = excluded.receipt_json,
			delivery_id = excluded.delivery_id,
			delivery_version = excluded.delivery_version,
			started_at_ns = excluded.started_at_ns,
			has_finished = excluded.has_finished,
			finished_at_ns = excluded.finished_at_ns,
			has_passed_assertions = excluded.has_passed_assertions,
			finished_at = excluded.finished_at,
			updated_at = excluded.updated_at
	`, r.ReceiptID, r.ProposalID, claimArg, r.DriverReceiptID, r.GoalID, r.RunID,
		string(r.Status), string(r.EffectStatus), string(r.StopState), needsRec, string(b),
		dlvID, dlvVer, timeToUnixNano(r.StartedAt), hasFin, finNS, hasPassed,
		formatTime(r.StartedAt), fin, formatTime(now))
	return err
}

func loadGrantsByGoalTx(tx *sql.Tx, goalID string) ([]Grant, error) {
	rows, err := tx.Query(`SELECT grant_json FROM grants WHERE goal_id = ? ORDER BY created_at DESC`, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var g Grant
		if err := json.Unmarshal([]byte(raw), &g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func hasStopBarrierTx(tx *sql.Tx, goalID, proposalID string) (bool, string, error) {
	goalKey := "goal:" + goalID
	var reason string
	err := tx.QueryRow(`SELECT reason FROM stop_barriers WHERE barrier_key = ?`, goalKey).Scan(&reason)
	if err == nil {
		return true, reason, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, "", err
	}
	if proposalID != "" {
		propKey := "proposal:" + proposalID
		err = tx.QueryRow(`SELECT reason FROM stop_barriers WHERE barrier_key = ?`, propKey).Scan(&reason)
		if err == nil {
			return true, reason, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, "", err
		}
	}
	return false, "", nil
}

func setStopBarrierTx(tx *sql.Tx, goalID, proposalID, reason string, by Caller, now time.Time) error {
	key := "goal:" + goalID
	if proposalID != "" {
		key = "proposal:" + proposalID
	}
	byJSON, err := json.Marshal(by)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`
		INSERT INTO stop_barriers(barrier_key, goal_id, proposal_id, reason, requested_by_json, requested_at)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(barrier_key) DO UPDATE SET
			reason = excluded.reason,
			requested_by_json = excluded.requested_by_json,
			requested_at = excluded.requested_at
	`, key, goalID, proposalID, SanitizeSummary(reason), string(byJSON), formatTime(now))
	return err
}

// deliveryMismatchBarrier 复用 stop_barriers 表持久记录某一目标、交付 ID 与版本的外部核验失配停止屏障。
// BlockedGrantIDs 精确快照失配发生时该目标既有授权 ID，确保同授权后续自动或排队动作全部阻断，
// 而用户在核对后明确签发的新授权（不在 BlockedGrantIDs 中）可以开启新一轮验证，其他交付或版本不受影响。
type deliveryMismatchBarrier struct {
	GoalID          string       `json:"goal_id"`
	DeliveryID      string       `json:"delivery_id"`
	DeliveryVersion int          `json:"delivery_version"`
	Mode            DeliveryMode `json:"mode,omitempty"`
	DriverID        string       `json:"driver_id,omitempty"`
	ReceiptID       string       `json:"receipt_id"`
	ProposalID      string       `json:"proposal_id"`
	TriggerGrantID  string       `json:"trigger_grant_id,omitempty"`
	BlockedGrantIDs []string     `json:"blocked_grant_ids,omitempty"`
	Reason          string       `json:"reason"`
	OccurredAt      time.Time    `json:"occurred_at"`
}

func deliveryMismatchBarrierKey(goalID, deliveryID string, deliveryVersion int) string {
	return fmt.Sprintf("delivery_mismatch:%s:%s:%d", url.PathEscape(goalID), url.PathEscape(deliveryID), deliveryVersion)
}

func (b deliveryMismatchBarrier) blocksGrant(grantID string) bool {
	if grantID == "" {
		return false
	}
	if b.TriggerGrantID != "" && grantID == b.TriggerGrantID {
		return true
	}
	return slices.Contains(b.BlockedGrantIDs, grantID)
}

func loadDeliveryMismatchBarrierTx(tx *sql.Tx, goalID string, delivery *DeliveryBinding) (deliveryMismatchBarrier, bool, error) {
	if delivery == nil || delivery.DeliveryID == "" || delivery.DeliveryVersion <= 0 {
		return deliveryMismatchBarrier{}, false, nil
	}
	key := deliveryMismatchBarrierKey(goalID, delivery.DeliveryID, delivery.DeliveryVersion)
	var reason, payloadJSON, requestedAt string
	err := tx.QueryRow(`SELECT reason, requested_by_json, requested_at FROM stop_barriers WHERE barrier_key = ?`, key).Scan(&reason, &payloadJSON, &requestedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return deliveryMismatchBarrier{}, false, nil
	}
	if err != nil {
		return deliveryMismatchBarrier{}, false, err
	}
	var out deliveryMismatchBarrier
	if payloadJSON != "" {
		_ = json.Unmarshal([]byte(payloadJSON), &out)
	}
	if out.GoalID == "" {
		out.GoalID = goalID
	}
	if out.DeliveryID == "" {
		out.DeliveryID = delivery.DeliveryID
	}
	if out.DeliveryVersion <= 0 {
		out.DeliveryVersion = delivery.DeliveryVersion
	}
	if out.Reason == "" {
		out.Reason = reason
	}
	if out.OccurredAt.IsZero() && requestedAt != "" {
		if t, parseErr := time.Parse(time.RFC3339Nano, requestedAt); parseErr == nil {
			out.OccurredAt = t
		}
	}
	return out, true, nil
}

func saveDeliveryMismatchBarrierTx(tx *sql.Tx, b deliveryMismatchBarrier, now time.Time) error {
	key := deliveryMismatchBarrierKey(b.GoalID, b.DeliveryID, b.DeliveryVersion)
	b.Reason = SanitizeSummary(b.Reason)
	if b.Reason == "" {
		b.Reason = "外部核验结果与预期不一致，已停止同授权后续动作"
	}
	if b.OccurredAt.IsZero() {
		b.OccurredAt = now
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`
		INSERT INTO stop_barriers(barrier_key, goal_id, proposal_id, reason, requested_by_json, requested_at)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(barrier_key) DO UPDATE SET
			proposal_id = excluded.proposal_id,
			reason = excluded.reason,
			requested_by_json = excluded.requested_by_json,
			requested_at = excluded.requested_at
	`, key, b.GoalID, b.ProposalID, b.Reason, string(raw), formatTime(b.OccurredAt))
	return err
}

func saveEvidenceMetaTx(tx *sql.Tx, ref EvidenceRef, relPath string) error {
	obsJSON, err := json.Marshal(ref.ObservationRef)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`
		INSERT INTO evidence_meta(
			evidence_id, goal_id, proposal_id, receipt_id, kind, media_type,
			byte_size, sha256, summary, rel_path, observation_ref_json, captured_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ref.EvidenceID, ref.GoalID, ref.ProposalID, ref.ReceiptID, string(ref.Kind), ref.MediaType,
		ref.ByteSize, ref.SHA256, SanitizeSummary(ref.Summary), relPath, string(obsJSON), formatTime(ref.CapturedAt))
	return err
}

type storedEvidenceMeta struct {
	Ref     EvidenceRef
	RelPath string
}

func loadEvidenceMetaTx(tx *sql.Tx, evidenceID string) (storedEvidenceMeta, error) {
	var m storedEvidenceMeta
	var kindStr, obsJSON, capturedStr string
	err := tx.QueryRow(`
		SELECT evidence_id, goal_id, proposal_id, receipt_id, kind, media_type,
		       byte_size, sha256, summary, rel_path, observation_ref_json, captured_at
		FROM evidence_meta WHERE evidence_id = ?
	`, evidenceID).Scan(
		&m.Ref.EvidenceID, &m.Ref.GoalID, &m.Ref.ProposalID, &m.Ref.ReceiptID,
		&kindStr, &m.Ref.MediaType, &m.Ref.ByteSize, &m.Ref.SHA256, &m.Ref.Summary,
		&m.RelPath, &obsJSON, &capturedStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storedEvidenceMeta{}, ErrNotFound
	}
	if err != nil {
		return storedEvidenceMeta{}, err
	}
	m.Ref.Kind = EvidenceKind(kindStr)
	if obsJSON != "" {
		_ = json.Unmarshal([]byte(obsJSON), &m.Ref.ObservationRef)
	}
	if t, parseErr := time.Parse(time.RFC3339Nano, capturedStr); parseErr == nil {
		m.Ref.CapturedAt = t
	}
	return m, nil
}

// inFlightInterruptSpec 描述把仍在 running 的回执收敛为 interrupted 的原因与审计文案。
type inFlightInterruptSpec struct {
	errorCode    string
	errorMessage string
	auditKind    string
	auditSummary string
}

var (
	processRestartInterruptSpec = inFlightInterruptSpec{
		errorCode:    "process_interrupted",
		errorMessage: "宿主进程重启或中断，在途动作结果未知；禁止自动重放，请先执行只读核对。",
		auditKind:    "process_restart_recovered",
		auditSummary: "重启恢复：在途动作标记为未知结果，等待只读核对且禁止自动重放",
	}
	hostShutdownInterruptSpec = inFlightInterruptSpec{
		errorCode:    "host_shutdown",
		errorMessage: "宿主关闭时动作仍在途，结果未知；禁止自动重放，请先执行只读核对。",
		auditKind:    "host_shutdown_recovered",
		auditSummary: "宿主关闭：在途动作标记为未知结果，等待只读核对且禁止自动重放",
	}
)

// applyInFlightInterrupt 仅改写内存回执字段；调用方必须已在事务内确认其仍为 running。
func applyInFlightInterrupt(r *Receipt, now time.Time, spec inFlightInterruptSpec) {
	fin := now
	r.Status = ReceiptInterrupted
	r.EffectStatus = EffectUnknown
	r.NeedsReconcile = true
	r.RollbackPromised = false
	r.FinishedAt = &fin
	r.ErrorCode = spec.errorCode
	r.ErrorMessage = spec.errorMessage
	if r.Summary == "" {
		r.Summary = spec.errorMessage
	}
}

// persistInterruptedReceiptTx 在同一事务内写入 interrupted 回执、提案终态与审计事件。
func persistInterruptedReceiptTx(tx *sql.Tx, r Receipt, now time.Time, spec inFlightInterruptSpec) error {
	if err := saveReceiptTx(tx, r, now); err != nil {
		return err
	}
	if p, _, err := loadProposalTx(tx, r.ProposalID); err == nil {
		p.Status = ProposalExecuted
		if err := saveProposalStatusTx(tx, p, true, now); err != nil {
			return err
		}
	}
	return insertAuditTx(tx, AuditEvent{
		GoalID:     r.GoalID,
		ProposalID: r.ProposalID,
		ReceiptID:  r.ReceiptID,
		Kind:       spec.auditKind,
		ActorRole:  CallerHost,
		ActorID:    "interaction_engine",
		Action:     r.Action,
		Status:     string(r.Status),
		Summary:    spec.auditSummary,
		CreatedAt:  now,
	})
}

func loadRunningReceiptsTx(tx *sql.Tx) ([]Receipt, error) {
	rows, err := tx.Query(`SELECT receipt_json FROM receipts WHERE status = ?`, string(ReceiptRunning))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Receipt
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var r Receipt
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// interruptRunningReceiptsTx 原子地把全部 running 回执收敛为 interrupted + unknown + needs_reconcile。
// 绝不改写已确认终态（成功、失败、用户停止、撤权、超时等），也不伪造 StopStopped。
func interruptRunningReceiptsTx(tx *sql.Tx, now time.Time, spec inFlightInterruptSpec) (int, error) {
	inFlight, err := loadRunningReceiptsTx(tx)
	if err != nil {
		return 0, err
	}
	for _, r := range inFlight {
		applyInFlightInterrupt(&r, now, spec)
		if err := persistInterruptedReceiptTx(tx, r, now, spec); err != nil {
			return 0, err
		}
	}
	return len(inFlight), nil
}

// interruptReceiptIfRunningTx 仅当指定回执仍为 running 时收敛；已确认终态保持原样。
func interruptReceiptIfRunningTx(tx *sql.Tx, receiptID string, now time.Time, spec inFlightInterruptSpec) (bool, error) {
	r, err := loadReceiptByIDTx(tx, receiptID)
	if err != nil {
		return false, err
	}
	if r.Status != ReceiptRunning {
		return false, nil
	}
	applyInFlightInterrupt(&r, now, spec)
	if err := persistInterruptedReceiptTx(tx, r, now, spec); err != nil {
		return false, err
	}
	return true, nil
}

// interruptInFlight 收敛全部 running 回执，主要用于进程重启恢复。
func (s *stateStore) interruptInFlight(ctx context.Context, now time.Time, spec inFlightInterruptSpec) (int, error) {
	var count int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var e error
		count, e = interruptRunningReceiptsTx(tx, now, spec)
		return e
	})
	return count, err
}

// interruptInFlightUnblocked 仅收敛没有用户停止/撤权请求的 running 回执，用于宿主关闭；
// 已持久化 StopRequested/StopStopped 的回执留给在途停止路径收尾，避免把明确停止改写成宿主退出。
func (s *stateStore) interruptInFlightUnblocked(ctx context.Context, now time.Time, spec inFlightInterruptSpec) (int, error) {
	var count int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		inFlight, err := loadRunningReceiptsTx(tx)
		if err != nil {
			return err
		}
		for _, r := range inFlight {
			if r.StopState != StopNone {
				continue
			}
			applyInFlightInterrupt(&r, now, spec)
			if err := persistInterruptedReceiptTx(tx, r, now, spec); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}

// interruptReceiptIfRunning 用于在途执行体自行收尾时只改写仍未终结的回执。
func (s *stateStore) interruptReceiptIfRunning(ctx context.Context, receiptID string, now time.Time, spec inFlightInterruptSpec) (bool, error) {
	var changed bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var e error
		changed, e = interruptReceiptIfRunningTx(tx, receiptID, now, spec)
		return e
	})
	return changed, err
}

// recoverInFlightOnOpen 在进程重启后重新打开数据库时调用：
// 所有上次遗留的 running 回执均转入 ReceiptInterrupted + EffectUnknown + NeedsReconcile，
// 永不自动重放驱动调用，且不伪造未确认的 StopStopped。
func (s *stateStore) recoverInFlightOnOpen(ctx context.Context, now time.Time) error {
	_, err := s.interruptInFlight(ctx, now, processRestartInterruptSpec)
	return err
}
