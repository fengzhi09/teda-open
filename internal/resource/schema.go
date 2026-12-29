package resource

import (
	"database/sql"
	"fmt"
)

// schemaSQL 将可重建表与独立状态表分离：
// - 可重建表：revisions, revision_files, revision_tags, revision_sections, revision_assets, revision_requires
// - 独立状态表：registered_revisions, active_revisions, published_revisions, workspace_grants, tag_overrides, admin_receipts
const schemaSQL = `
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 5000;
PRAGMA journal_mode = WAL;

CREATE TABLE IF NOT EXISTS registered_revisions (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	manifest_digest TEXT NOT NULL,
	storage_rel_dir TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision)
);

CREATE TABLE IF NOT EXISTS revisions (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	title TEXT NOT NULL,
	summary TEXT NOT NULL,
	document_path TEXT NOT NULL,
	page_path TEXT NOT NULL,
	manifest_digest TEXT NOT NULL,
	storage_rel_dir TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision)
);

CREATE TABLE IF NOT EXISTS revision_files (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	rel_path TEXT NOT NULL,
	byte_size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision, rel_path),
	FOREIGN KEY (source, package_id, revision) REFERENCES revisions(source, package_id, revision) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS revision_tags (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	dimension TEXT NOT NULL,
	value TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision, dimension, value),
	FOREIGN KEY (source, package_id, revision) REFERENCES revisions(source, package_id, revision) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS revision_sections (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	section_id TEXT NOT NULL,
	title TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	start_line INTEGER NOT NULL,
	end_line INTEGER NOT NULL,
	byte_size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision, section_id),
	FOREIGN KEY (source, package_id, revision) REFERENCES revisions(source, package_id, revision) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS revision_assets (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	rel_path TEXT NOT NULL,
	kind TEXT NOT NULL,
	byte_size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision, rel_path),
	FOREIGN KEY (source, package_id, revision) REFERENCES revisions(source, package_id, revision) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS revision_requires (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	capability_key TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision, capability_key),
	FOREIGN KEY (source, package_id, revision) REFERENCES revisions(source, package_id, revision) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS active_revisions (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	active_revision INTEGER NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (source, package_id)
);

CREATE TABLE IF NOT EXISTS published_revisions (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	first_activated_at TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision)
);

CREATE TABLE IF NOT EXISTS workspace_grants (
	workspace_id TEXT NOT NULL,
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	store_id TEXT NOT NULL DEFAULT '',
	brand_id TEXT NOT NULL DEFAULT '',
	team_id TEXT NOT NULL DEFAULT '',
	granted INTEGER NOT NULL DEFAULT 1,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (workspace_id, source, package_id, store_id, brand_id, team_id)
);

CREATE TABLE IF NOT EXISTS tag_overrides (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	dimension TEXT NOT NULL,
	value TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (source, package_id, dimension, value)
);

CREATE TABLE IF NOT EXISTS admin_receipts (
	receipt_id TEXT PRIMARY KEY,
	idempotency_key TEXT NOT NULL DEFAULT '',
	action TEXT NOT NULL,
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	manifest_digest TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	reused INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_revision_tags_lookup ON revision_tags(dimension, value);
CREATE INDEX IF NOT EXISTS idx_workspace_grants_scope
	ON workspace_grants(workspace_id, granted, source, package_id, store_id, brand_id, team_id);
DROP INDEX IF EXISTS idx_workspace_grants_lookup;
CREATE INDEX IF NOT EXISTS idx_admin_receipts_idem ON admin_receipts(idempotency_key);
`

func initSchema(db *sql.DB) error {
	if _, err := db.Exec(schemaSQL + suiteSchemaSQL); err != nil {
		return fmt.Errorf("初始化资源关系库 schema 失败: %w", err)
	}
	if err := ensureSuiteAccessColumn(db); err != nil {
		return err
	}
	if err := ensureReceiptReusedColumn(db); err != nil {
		return err
	}
	// 兼容既有数据库升级：仅补录尚未出现在权威登记表中的修订，不覆盖已有权威摘要。
	if _, err := db.Exec(`
		INSERT OR IGNORE INTO registered_revisions(source, package_id, revision, manifest_digest, storage_rel_dir, created_at)
		SELECT source, package_id, revision, manifest_digest, storage_rel_dir, created_at FROM revisions
	`); err != nil {
		return fmt.Errorf("同步权威修订登记表失败: %w", err)
	}
	return nil
}

func ensureReceiptReusedColumn(db *sql.DB) error {
	var count int
	if err := db.QueryRow(`SELECT COUNT(1) FROM pragma_table_info('admin_receipts') WHERE name = 'reused'`).Scan(&count); err != nil {
		return fmt.Errorf("检查 admin_receipts 表结构失败: %w", err)
	}
	if count == 0 {
		if _, err := db.Exec(`ALTER TABLE admin_receipts ADD COLUMN reused INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("扩展 admin_receipts.reused 列失败: %w", err)
		}
	}
	return nil
}

func ensureSuiteAccessColumn(db *sql.DB) error {
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('suite_release_keys') WHERE name = 'suite_access'`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	_, err := db.Exec(`ALTER TABLE suite_release_keys ADD COLUMN suite_access TEXT NOT NULL DEFAULT 'entitled'`)
	return err
}
