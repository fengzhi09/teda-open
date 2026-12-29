package resource

const suiteSchemaSQL = `
CREATE TABLE IF NOT EXISTS revision_entries (
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	entry TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	PRIMARY KEY (source, package_id, revision, entry),
	FOREIGN KEY (source, package_id, revision) REFERENCES revisions(source, package_id, revision) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS suite_release_keys (
	publisher_id TEXT NOT NULL,
	suite_id TEXT NOT NULL,
	suite_revision INTEGER NOT NULL,
	package_id TEXT NOT NULL,
	package_digest TEXT NOT NULL,
	suite_access TEXT NOT NULL DEFAULT 'entitled',
	PRIMARY KEY (publisher_id, suite_id, suite_revision)
);

CREATE TABLE IF NOT EXISTS suite_releases (
	publisher_id TEXT NOT NULL,
	suite_id TEXT NOT NULL,
	suite_revision INTEGER NOT NULL,
	entry TEXT NOT NULL,
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	package_revision INTEGER NOT NULL,
	rel_path TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	PRIMARY KEY (publisher_id, suite_id, suite_revision, entry, source),
	FOREIGN KEY (source, package_id, package_revision) REFERENCES revisions(source, package_id, revision) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS suite_dependencies (
	publisher_id TEXT NOT NULL,
	suite_id TEXT NOT NULL,
	suite_revision INTEGER NOT NULL,
	entry TEXT NOT NULL,
	release_source TEXT NOT NULL,
	ordinal INTEGER NOT NULL,
	kind TEXT NOT NULL,
	source TEXT NOT NULL,
	package_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	dependency_entry TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	PRIMARY KEY (publisher_id, suite_id, suite_revision, entry, release_source, ordinal),
	FOREIGN KEY (publisher_id, suite_id, suite_revision, entry, release_source)
		REFERENCES suite_releases(publisher_id, suite_id, suite_revision, entry, source) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS suite_installations (
	id TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL,
	store_id TEXT NOT NULL,
	brand_id TEXT NOT NULL,
	team_id TEXT NOT NULL,
	publisher_id TEXT NOT NULL,
	suite_id TEXT NOT NULL,
	suite_revision INTEGER NOT NULL,
	entry TEXT NOT NULL,
	source TEXT NOT NULL,
	package_digest TEXT NOT NULL,
	config_revision TEXT NOT NULL,
	UNIQUE (workspace_id, store_id, brand_id, team_id, publisher_id, suite_id, suite_revision, entry, source, config_revision)
);

CREATE TABLE IF NOT EXISTS suite_installation_revocations (
	installation_id TEXT PRIMARY KEY,
	revoked_at TEXT NOT NULL,
	FOREIGN KEY (installation_id) REFERENCES suite_installations(id)
);

CREATE TABLE IF NOT EXISTS suite_bindings (
	workspace_id TEXT NOT NULL,
	store_id TEXT NOT NULL,
	brand_id TEXT NOT NULL,
	team_id TEXT NOT NULL,
	capability TEXT NOT NULL,
	revision INTEGER NOT NULL,
	formal_installation TEXT NOT NULL,
	trial_installation TEXT NOT NULL,
	trial_until TEXT NOT NULL,
	PRIMARY KEY (workspace_id, store_id, brand_id, team_id, capability)
);

CREATE TABLE IF NOT EXISTS suite_binding_receipts (
	receipt_id TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL,
	store_id TEXT NOT NULL,
	brand_id TEXT NOT NULL,
	team_id TEXT NOT NULL,
	capability TEXT NOT NULL,
	revision INTEGER NOT NULL,
	action TEXT NOT NULL,
	formal_installation TEXT NOT NULL,
	trial_installation TEXT NOT NULL,
	trial_until TEXT NOT NULL,
	created_at TEXT NOT NULL,
	UNIQUE (workspace_id, store_id, brand_id, team_id, capability, revision)
);

CREATE TABLE IF NOT EXISTS suite_binding_commands (
	workspace_id TEXT NOT NULL,
	store_id TEXT NOT NULL,
	brand_id TEXT NOT NULL,
	team_id TEXT NOT NULL,
	subject_id TEXT NOT NULL,
	command_id TEXT NOT NULL,
	request_digest BLOB NOT NULL,
	receipt_id TEXT NOT NULL REFERENCES suite_binding_receipts(receipt_id),
	PRIMARY KEY (workspace_id, store_id, brand_id, team_id, subject_id, command_id)
);
`
