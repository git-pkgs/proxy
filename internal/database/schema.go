package database

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	postgresTimestamp = "TIMESTAMP"
	sqliteDatetime    = "DATETIME"
	colTypeText       = "TEXT"
)

// Schema for proxy-specific tables. The packages and versions tables
// are compatible with git-pkgs, allowing the proxy to use an existing
// git-pkgs database as a starting point.

var schemaSQLite = `
CREATE TABLE IF NOT EXISTS schema_info (
	version INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS packages (
	id INTEGER PRIMARY KEY,
	purl TEXT NOT NULL,
	ecosystem TEXT NOT NULL,
	name TEXT NOT NULL,
	latest_version TEXT,
	license TEXT,
	description TEXT,
	homepage TEXT,
	repository_url TEXT,
	registry_url TEXT,
	supplier_name TEXT,
	supplier_type TEXT,
	source TEXT,
	enriched_at DATETIME,
	vulns_synced_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_packages_purl ON packages(purl);
CREATE INDEX IF NOT EXISTS idx_packages_ecosystem_name ON packages(ecosystem, name);

CREATE TABLE IF NOT EXISTS versions (
	id INTEGER PRIMARY KEY,
	purl TEXT NOT NULL,
	package_purl TEXT NOT NULL,
	license TEXT,
	published_at DATETIME,
	integrity TEXT,
	yanked INTEGER DEFAULT 0,
	source TEXT,
	enriched_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_versions_purl ON versions(purl);
CREATE INDEX IF NOT EXISTS idx_versions_package_purl ON versions(package_purl);

CREATE TABLE IF NOT EXISTS artifacts (
	id INTEGER PRIMARY KEY,
	version_purl TEXT NOT NULL,
	filename TEXT NOT NULL,
	upstream_url TEXT NOT NULL,
	storage_path TEXT,
	content_hash TEXT,
	size INTEGER,
	content_type TEXT,
	fetched_at DATETIME,
	hit_count INTEGER DEFAULT 0,
	last_accessed_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME,
	source TEXT NOT NULL DEFAULT 'upstream',
	manifest TEXT,
	mirrored_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_artifacts_version_filename ON artifacts(version_purl, filename);
CREATE INDEX IF NOT EXISTS idx_artifacts_storage_path ON artifacts(storage_path);
CREATE INDEX IF NOT EXISTS idx_artifacts_content_hash ON artifacts(content_hash);
CREATE INDEX IF NOT EXISTS idx_artifacts_filename ON artifacts(filename);
CREATE INDEX IF NOT EXISTS idx_artifacts_last_accessed ON artifacts(last_accessed_at);

CREATE TABLE IF NOT EXISTS pending_deletes (
	path TEXT NOT NULL PRIMARY KEY,
	queued_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pending_deletes_queued_at ON pending_deletes(queued_at);

CREATE TABLE IF NOT EXISTS job_runs (
	name TEXT NOT NULL PRIMARY KEY,
	started_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS fetch_leases (
	key TEXT NOT NULL PRIMARY KEY,
	owner TEXT NOT NULL,
	expires_at DATETIME NOT NULL,
	failed BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE TABLE IF NOT EXISTS vulnerabilities (
	id INTEGER PRIMARY KEY,
	vuln_id TEXT NOT NULL,
	ecosystem TEXT NOT NULL,
	package_name TEXT NOT NULL,
	severity TEXT,
	summary TEXT,
	fixed_version TEXT,
	cvss_score REAL,
	"references" TEXT,
	fetched_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vulns_id_pkg ON vulnerabilities(vuln_id, ecosystem, package_name);
CREATE INDEX IF NOT EXISTS idx_vulns_ecosystem_pkg ON vulnerabilities(ecosystem, package_name);

CREATE TABLE IF NOT EXISTS metadata_cache (
	id INTEGER PRIMARY KEY,
	ecosystem TEXT NOT NULL,
	name TEXT NOT NULL,
	storage_path TEXT NOT NULL,
	etag TEXT,
	link TEXT,
	content_type TEXT,
	content_encoding TEXT,
	content_digest TEXT,
	upstream_url TEXT,
	size INTEGER,
	last_modified DATETIME,
	fetched_at DATETIME,
	last_accessed_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_metadata_eco_name ON metadata_cache(ecosystem, name);
CREATE INDEX IF NOT EXISTS idx_metadata_storage_path ON metadata_cache(storage_path);
CREATE INDEX IF NOT EXISTS idx_metadata_last_used ON metadata_cache(COALESCE(last_accessed_at, updated_at));
CREATE INDEX IF NOT EXISTS idx_artifacts_last_used ON artifacts(COALESCE(last_accessed_at, fetched_at)) WHERE storage_path IS NOT NULL;

CREATE TABLE IF NOT EXISTS metadata_dates (
	ecosystem TEXT NOT NULL,
	proxy_url TEXT NOT NULL,
	name TEXT NOT NULL,
	etag TEXT NOT NULL,
	last_modified INTEGER NOT NULL,
	PRIMARY KEY (ecosystem, proxy_url, name)
);

CREATE TABLE IF NOT EXISTS image_manifests (
	package_purl TEXT NOT NULL,
	digest TEXT NOT NULL,
	refs TEXT NOT NULL,
	tagged_at INTEGER NOT NULL DEFAULT 0,
	recorded_at INTEGER NOT NULL,
	PRIMARY KEY (package_purl, digest)
);

CREATE TABLE IF NOT EXISTS image_tags (
	package_purl TEXT NOT NULL,
	tag TEXT NOT NULL,
	digest TEXT NOT NULL,
	seen_at INTEGER NOT NULL,
	PRIMARY KEY (package_purl, tag)
);

CREATE TABLE IF NOT EXISTS upstream_holds (
	host TEXT NOT NULL PRIMARY KEY,
	until_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS builds (
	id TEXT NOT NULL PRIMARY KEY,
	builder TEXT NOT NULL,
	name TEXT NOT NULL,
	version TEXT NOT NULL,
	filename TEXT NOT NULL,
	params TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	sha256 TEXT NOT NULL DEFAULT '',
	size INTEGER NOT NULL DEFAULT 0,
	requested_at_ms INTEGER NOT NULL,
	expires_at_ms INTEGER NOT NULL,
	finished_at_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_builds_name ON builds(name, requested_at_ms);

CREATE TABLE IF NOT EXISTS metadata_snapshots (
	id INTEGER PRIMARY KEY,
	ecosystem TEXT NOT NULL,
	name TEXT NOT NULL,
	storage_path TEXT NOT NULL,
	content_type TEXT,
	content_encoding TEXT,
	content_digest TEXT NOT NULL,
	size INTEGER NOT NULL,
	valid_from_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_metadata_snapshots_key ON metadata_snapshots(ecosystem, name, valid_from_ms);
CREATE INDEX IF NOT EXISTS idx_metadata_snapshots_path ON metadata_snapshots(storage_path);

CREATE TABLE IF NOT EXISTS projects (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	ref TEXT,
	branch TEXT,
	uploaded_at DATETIME NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_name ON projects(name);
CREATE INDEX IF NOT EXISTS idx_projects_uploaded_at ON projects(uploaded_at);

CREATE TABLE IF NOT EXISTS project_components (
	project_id INTEGER NOT NULL,
	package_purl TEXT NOT NULL,
	ecosystem TEXT NOT NULL,
	name TEXT NOT NULL,
	version TEXT NOT NULL,
	PRIMARY KEY (project_id, package_purl, version)
);
CREATE INDEX IF NOT EXISTS idx_project_components_package ON project_components(package_purl, version);

CREATE TABLE IF NOT EXISTS migrations (
	name TEXT NOT NULL PRIMARY KEY,
	applied_at DATETIME NOT NULL
);
`

var schemaPostgres = `
CREATE TABLE IF NOT EXISTS schema_info (
	version INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS packages (
	id SERIAL PRIMARY KEY,
	purl TEXT NOT NULL,
	ecosystem TEXT NOT NULL,
	name TEXT NOT NULL,
	latest_version TEXT,
	license TEXT,
	description TEXT,
	homepage TEXT,
	repository_url TEXT,
	registry_url TEXT,
	supplier_name TEXT,
	supplier_type TEXT,
	source TEXT,
	enriched_at TIMESTAMP,
	vulns_synced_at TIMESTAMP,
	created_at TIMESTAMP,
	updated_at TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_packages_purl ON packages(purl);
CREATE INDEX IF NOT EXISTS idx_packages_ecosystem_name ON packages(ecosystem, name);

CREATE TABLE IF NOT EXISTS versions (
	id SERIAL PRIMARY KEY,
	purl TEXT NOT NULL,
	package_purl TEXT NOT NULL,
	license TEXT,
	published_at TIMESTAMP,
	integrity TEXT,
	yanked BOOLEAN DEFAULT FALSE,
	source TEXT,
	enriched_at TIMESTAMP,
	created_at TIMESTAMP,
	updated_at TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_versions_purl ON versions(purl);
CREATE INDEX IF NOT EXISTS idx_versions_package_purl ON versions(package_purl);

CREATE TABLE IF NOT EXISTS artifacts (
	id SERIAL PRIMARY KEY,
	version_purl TEXT NOT NULL,
	filename TEXT NOT NULL,
	upstream_url TEXT NOT NULL,
	storage_path TEXT,
	content_hash TEXT,
	size BIGINT,
	content_type TEXT,
	fetched_at TIMESTAMP,
	hit_count BIGINT DEFAULT 0,
	last_accessed_at TIMESTAMP,
	created_at TIMESTAMP,
	updated_at TIMESTAMP,
	source TEXT NOT NULL DEFAULT 'upstream',
	manifest TEXT,
	mirrored_at TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_artifacts_version_filename ON artifacts(version_purl, filename);
CREATE INDEX IF NOT EXISTS idx_artifacts_storage_path ON artifacts(storage_path);
CREATE INDEX IF NOT EXISTS idx_artifacts_content_hash ON artifacts(content_hash);
CREATE INDEX IF NOT EXISTS idx_artifacts_filename ON artifacts(filename);
CREATE INDEX IF NOT EXISTS idx_artifacts_last_accessed ON artifacts(last_accessed_at);

CREATE TABLE IF NOT EXISTS pending_deletes (
	path TEXT NOT NULL PRIMARY KEY,
	queued_at TIMESTAMP NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pending_deletes_queued_at ON pending_deletes(queued_at);

CREATE TABLE IF NOT EXISTS job_runs (
	name TEXT NOT NULL PRIMARY KEY,
	started_at TIMESTAMP NOT NULL
);

CREATE TABLE IF NOT EXISTS fetch_leases (
	key TEXT NOT NULL PRIMARY KEY,
	owner TEXT NOT NULL,
	expires_at TIMESTAMP NOT NULL,
	failed BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE TABLE IF NOT EXISTS vulnerabilities (
	id SERIAL PRIMARY KEY,
	vuln_id TEXT NOT NULL,
	ecosystem TEXT NOT NULL,
	package_name TEXT NOT NULL,
	severity TEXT,
	summary TEXT,
	fixed_version TEXT,
	cvss_score REAL,
	"references" TEXT,
	fetched_at TIMESTAMP,
	created_at TIMESTAMP,
	updated_at TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vulns_id_pkg ON vulnerabilities(vuln_id, ecosystem, package_name);
CREATE INDEX IF NOT EXISTS idx_vulns_ecosystem_pkg ON vulnerabilities(ecosystem, package_name);

CREATE TABLE IF NOT EXISTS metadata_cache (
	id SERIAL PRIMARY KEY,
	ecosystem TEXT NOT NULL,
	name TEXT NOT NULL,
	storage_path TEXT NOT NULL,
	etag TEXT,
	link TEXT,
	content_type TEXT,
	content_encoding TEXT,
	content_digest TEXT,
	upstream_url TEXT,
	size BIGINT,
	last_modified TIMESTAMP,
	fetched_at TIMESTAMP,
	last_accessed_at TIMESTAMP,
	created_at TIMESTAMP,
	updated_at TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_metadata_eco_name ON metadata_cache(ecosystem, name);
CREATE INDEX IF NOT EXISTS idx_metadata_storage_path ON metadata_cache(storage_path);
CREATE INDEX IF NOT EXISTS idx_metadata_last_used ON metadata_cache((COALESCE(last_accessed_at, updated_at)) NULLS FIRST);
CREATE INDEX IF NOT EXISTS idx_artifacts_last_used ON artifacts((COALESCE(last_accessed_at, fetched_at)) NULLS FIRST) WHERE storage_path IS NOT NULL;

CREATE TABLE IF NOT EXISTS metadata_dates (
	ecosystem TEXT NOT NULL,
	proxy_url TEXT NOT NULL,
	name TEXT NOT NULL,
	etag TEXT NOT NULL,
	last_modified BIGINT NOT NULL,
	PRIMARY KEY (ecosystem, proxy_url, name)
);

CREATE TABLE IF NOT EXISTS image_manifests (
	package_purl TEXT NOT NULL,
	digest TEXT NOT NULL,
	refs TEXT NOT NULL,
	tagged_at BIGINT NOT NULL DEFAULT 0,
	recorded_at BIGINT NOT NULL,
	PRIMARY KEY (package_purl, digest)
);

CREATE TABLE IF NOT EXISTS image_tags (
	package_purl TEXT NOT NULL,
	tag TEXT NOT NULL,
	digest TEXT NOT NULL,
	seen_at BIGINT NOT NULL,
	PRIMARY KEY (package_purl, tag)
);

CREATE TABLE IF NOT EXISTS upstream_holds (
	host TEXT NOT NULL PRIMARY KEY,
	until_ms BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS builds (
	id TEXT NOT NULL PRIMARY KEY,
	builder TEXT NOT NULL,
	name TEXT NOT NULL,
	version TEXT NOT NULL,
	filename TEXT NOT NULL,
	params TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	sha256 TEXT NOT NULL DEFAULT '',
	size BIGINT NOT NULL DEFAULT 0,
	requested_at_ms BIGINT NOT NULL,
	expires_at_ms BIGINT NOT NULL,
	finished_at_ms BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_builds_name ON builds(name, requested_at_ms);

CREATE TABLE IF NOT EXISTS metadata_snapshots (
	id SERIAL PRIMARY KEY,
	ecosystem TEXT NOT NULL,
	name TEXT NOT NULL,
	storage_path TEXT NOT NULL,
	content_type TEXT,
	content_encoding TEXT,
	content_digest TEXT NOT NULL,
	size BIGINT NOT NULL,
	valid_from_ms BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_metadata_snapshots_key ON metadata_snapshots(ecosystem, name, valid_from_ms);
CREATE INDEX IF NOT EXISTS idx_metadata_snapshots_path ON metadata_snapshots(storage_path);

CREATE TABLE IF NOT EXISTS projects (
	id SERIAL PRIMARY KEY,
	name TEXT NOT NULL,
	ref TEXT,
	branch TEXT,
	uploaded_at TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_name ON projects(name);
CREATE INDEX IF NOT EXISTS idx_projects_uploaded_at ON projects(uploaded_at);

CREATE TABLE IF NOT EXISTS project_components (
	project_id INTEGER NOT NULL,
	package_purl TEXT NOT NULL,
	ecosystem TEXT NOT NULL,
	name TEXT NOT NULL,
	version TEXT NOT NULL,
	PRIMARY KEY (project_id, package_purl, version)
);
CREATE INDEX IF NOT EXISTS idx_project_components_package ON project_components(package_purl, version);

CREATE TABLE IF NOT EXISTS migrations (
	name TEXT NOT NULL PRIMARY KEY,
	applied_at TIMESTAMP NOT NULL
);
`

// schemaArtifactsOnly contains just the artifacts table for adding to existing git-pkgs databases.
var schemaArtifactsSQLite = `
CREATE TABLE IF NOT EXISTS artifacts (
	id INTEGER PRIMARY KEY,
	version_purl TEXT NOT NULL,
	filename TEXT NOT NULL,
	upstream_url TEXT NOT NULL,
	storage_path TEXT,
	content_hash TEXT,
	size INTEGER,
	content_type TEXT,
	fetched_at DATETIME,
	hit_count INTEGER DEFAULT 0,
	last_accessed_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME,
	source TEXT NOT NULL DEFAULT 'upstream',
	manifest TEXT,
	mirrored_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_artifacts_version_filename ON artifacts(version_purl, filename);
CREATE INDEX IF NOT EXISTS idx_artifacts_storage_path ON artifacts(storage_path);
CREATE INDEX IF NOT EXISTS idx_artifacts_content_hash ON artifacts(content_hash);
CREATE INDEX IF NOT EXISTS idx_artifacts_filename ON artifacts(filename);
CREATE INDEX IF NOT EXISTS idx_artifacts_last_accessed ON artifacts(last_accessed_at);
`

var schemaArtifactsPostgres = `
CREATE TABLE IF NOT EXISTS artifacts (
	id SERIAL PRIMARY KEY,
	version_purl TEXT NOT NULL,
	filename TEXT NOT NULL,
	upstream_url TEXT NOT NULL,
	storage_path TEXT,
	content_hash TEXT,
	size BIGINT,
	content_type TEXT,
	fetched_at TIMESTAMP,
	hit_count BIGINT DEFAULT 0,
	last_accessed_at TIMESTAMP,
	created_at TIMESTAMP,
	updated_at TIMESTAMP,
	source TEXT NOT NULL DEFAULT 'upstream',
	manifest TEXT,
	mirrored_at TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_artifacts_version_filename ON artifacts(version_purl, filename);
CREATE INDEX IF NOT EXISTS idx_artifacts_storage_path ON artifacts(storage_path);
CREATE INDEX IF NOT EXISTS idx_artifacts_content_hash ON artifacts(content_hash);
CREATE INDEX IF NOT EXISTS idx_artifacts_filename ON artifacts(filename);
CREATE INDEX IF NOT EXISTS idx_artifacts_last_accessed ON artifacts(last_accessed_at);
`

func (db *DB) CreateSchema() error {
	if err := db.OptimizeForBulkWrites(); err != nil {
		return err
	}

	var schema string
	if db.dialect == DialectPostgres {
		schema = schemaPostgres
	} else {
		schema = schemaSQLite
	}

	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("executing schema: %w", err)
	}

	query := db.Rebind("INSERT INTO schema_info (version) VALUES (?)")
	if _, err := db.Exec(query, SchemaVersion); err != nil {
		return fmt.Errorf("setting schema version: %w", err)
	}

	// Record all migrations as applied since the full schema is already current.
	if err := db.recordAllMigrations(); err != nil {
		return fmt.Errorf("recording migrations: %w", err)
	}

	return db.OptimizeForReads()
}

// EnsureArtifactsTable adds the artifacts table to an existing database
// (e.g., a git-pkgs database) if it doesn't already exist.
func (db *DB) EnsureArtifactsTable() error {
	var schema string
	if db.dialect == DialectPostgres {
		schema = schemaArtifactsPostgres
	} else {
		schema = schemaArtifactsSQLite
	}

	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("creating artifacts table: %w", err)
	}

	return nil
}

func (db *DB) SchemaVersion() (int, error) {
	var version int
	err := db.Get(&version, "SELECT version FROM schema_info LIMIT 1")
	if err != nil {
		return 0, err
	}
	return version, nil
}

// HasTable checks if a table exists in the database.
func (db *DB) HasTable(name string) (bool, error) {
	var exists bool
	var query string

	if db.dialect == DialectPostgres {
		query = "SELECT EXISTS (SELECT FROM information_schema.tables WHERE table_name = $1)"
	} else {
		query = "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)"
	}

	err := db.Get(&exists, query, name)
	return exists, err
}

// HasColumn checks if a column exists in a table.
func (db *DB) HasColumn(table, column string) (bool, error) {
	var exists bool
	var query string

	if db.dialect == DialectPostgres {
		query = "SELECT EXISTS (SELECT FROM information_schema.columns WHERE table_name = $1 AND column_name = $2)"
	} else {
		// For SQLite, check table_info
		query = "SELECT COUNT(*) > 0 FROM pragma_table_info(?) WHERE name = ?"
	}

	err := db.Get(&exists, query, table, column)
	return exists, err
}

// migration represents a named schema migration.
type migration struct {
	name string
	fn   func(db *DB) error
}

// migrations is the ordered list of all schema migrations. See
// docs/migrations.md for how to add new ones.
var migrations = []migration{
	{"001_add_packages_enrichment_columns", migrateAddPackagesEnrichmentColumns},
	{"002_add_versions_enrichment_columns", migrateAddVersionsEnrichmentColumns},
	{"003_ensure_artifacts_table", migrateEnsureArtifactsTable},
	{"004_ensure_vulnerabilities_table", migrateEnsureVulnerabilitiesTable},
	{"005_ensure_metadata_cache_table", migrateEnsureMetadataCacheTable},
	{"006_add_metadata_content_digest", migrateAddMetadataContentDigest},
	{"007_add_metadata_link", migrateAddMetadataLink},
	{"008_add_metadata_content_encoding", migrateAddMetadataContentEncoding},
	{"009_add_pending_deletes", migrateAddPendingDeletes},
	{"010_add_pending_deletes_queued_at_index", migrateAddPendingDeletesQueuedAtIndex},
	{"011_add_metadata_dates", migrateAddMetadataDates},
	{"012_add_artifact_source", migrateAddArtifactSource},
	{"013_add_artifact_manifest", migrateAddArtifactManifest},
	{"014_add_metadata_last_accessed", migrateAddMetadataLastAccessed},
	{"015_add_job_runs", migrateAddJobRuns},
	{"016_add_fetch_leases", migrateAddFetchLeases},
	{"017_add_artifact_content_hash_index", migrateAddArtifactContentHashIndex},
	{"018_add_upstream_holds", migrateAddUpstreamHolds},
	{"019_add_artifact_filename_index", migrateAddArtifactFilenameIndex},
	{"020_add_metadata_snapshots", migrateAddMetadataSnapshots},
	{"021_add_projects", migrateAddProjects},
	{"022_add_artifact_mirrored_at", migrateAddArtifactMirroredAt},
	{"023_add_metadata_upstream_url", migrateAddMetadataUpstreamURL},
	{"024_add_image_manifests", migrateAddImageManifests},
	{"025_partial_artifacts_last_used_index", migratePartialArtifactsLastUsedIndex},
	{"026_add_image_tags", migrateAddImageTags},
	{"027_add_builds", migrateAddBuilds},
}

// isTableNotFound returns true if the error indicates a missing table.
// SQLite returns "no such table: X", Postgres returns "relation \"X\" does not exist".
func isTableNotFound(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no such table") ||
		strings.Contains(msg, "does not exist")
}

// createMigrationsTable creates the migrations table.
func (db *DB) createMigrationsTable() error {
	var ts string
	if db.dialect == DialectPostgres {
		ts = postgresTimestamp
	} else {
		ts = sqliteDatetime
	}

	query := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS migrations (
		name TEXT NOT NULL PRIMARY KEY,
		applied_at %s NOT NULL
	)`, ts)

	if _, err := db.Exec(query); err != nil {
		return fmt.Errorf("creating migrations table: %w", err)
	}
	return nil
}

// appliedMigrations returns the set of migration names that have been recorded.
// Returns nil if the migrations table does not exist yet.
func (db *DB) appliedMigrations() (map[string]bool, error) {
	var names []string
	err := db.Select(&names, "SELECT name FROM migrations")
	if err != nil {
		// Table doesn't exist yet — this is a pre-migration database.
		if isTableNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("loading applied migrations: %w", err)
	}

	applied := make(map[string]bool, len(names))
	for _, name := range names {
		applied[name] = true
	}
	return applied, nil
}

// recordMigration inserts a migration name into the migrations table.
func (db *DB) recordMigration(name string) error {
	query := db.Rebind("INSERT INTO migrations (name, applied_at) VALUES (?, ?)")
	if _, err := db.Exec(query, name, time.Now().UTC()); err != nil {
		return fmt.Errorf("recording migration %s: %w", name, err)
	}
	return nil
}

// recordAllMigrations marks every known migration as applied.
func (db *DB) recordAllMigrations() error {
	for _, m := range migrations {
		if err := db.recordMigration(m.name); err != nil {
			return err
		}
	}
	return nil
}

// schemaLock serialises schema creation and migrations across instances
// sharing a Postgres database.
const schemaLock = "schema"

// MigrateSchema applies any unapplied migrations in order.
// For a fully migrated database this executes a single SELECT query.
// Instances sharing a Postgres database run it one after the other, so each
// sees the migrations the one before it recorded.
func (db *DB) MigrateSchema() error {
	return db.WithLock(context.Background(), schemaLock, db.migrateSchema)
}

func (db *DB) migrateSchema() error {
	applied, err := db.appliedMigrations()
	if err != nil {
		return err
	}

	// If the migrations table didn't exist, create it now.
	if applied == nil {
		if err := db.createMigrationsTable(); err != nil {
			return err
		}
		applied = make(map[string]bool)
	}

	for _, m := range migrations {
		if applied[m.name] {
			continue
		}
		if err := m.fn(db); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
		if err := db.recordMigration(m.name); err != nil {
			return err
		}
	}

	return nil
}

func migrateAddPackagesEnrichmentColumns(db *DB) error {
	columns := map[string]string{
		"registry_url":    colTypeText,
		"supplier_name":   colTypeText,
		"supplier_type":   colTypeText,
		"source":          colTypeText,
		"enriched_at":     sqliteDatetime,
		"vulns_synced_at": sqliteDatetime,
	}

	if db.dialect == DialectPostgres {
		columns["enriched_at"] = postgresTimestamp
		columns["vulns_synced_at"] = postgresTimestamp
	}

	for column, colType := range columns {
		hasCol, err := db.HasColumn("packages", column)
		if err != nil {
			return fmt.Errorf("checking column %s: %w", column, err)
		}
		if !hasCol {
			alterQuery := fmt.Sprintf("ALTER TABLE packages ADD COLUMN %s %s", column, colType)
			if _, err := db.Exec(alterQuery); err != nil {
				return fmt.Errorf("adding column %s to packages: %w", column, err)
			}
		}
	}
	return nil
}

func migrateAddVersionsEnrichmentColumns(db *DB) error {
	columns := map[string]string{
		"integrity":   colTypeText,
		"yanked":      "INTEGER DEFAULT 0",
		"source":      colTypeText,
		"enriched_at": sqliteDatetime,
	}

	if db.dialect == DialectPostgres {
		columns["yanked"] = "BOOLEAN DEFAULT FALSE"
		columns["enriched_at"] = postgresTimestamp
	}

	for column, colType := range columns {
		hasCol, err := db.HasColumn("versions", column)
		if err != nil {
			return fmt.Errorf("checking column %s: %w", column, err)
		}
		if !hasCol {
			alterQuery := fmt.Sprintf("ALTER TABLE versions ADD COLUMN %s %s", column, colType)
			if _, err := db.Exec(alterQuery); err != nil {
				return fmt.Errorf("adding column %s to versions: %w", column, err)
			}
		}
	}
	return nil
}

func migrateEnsureArtifactsTable(db *DB) error {
	return db.EnsureArtifactsTable()
}

func migrateEnsureVulnerabilitiesTable(db *DB) error {
	hasVulns, err := db.HasTable("vulnerabilities")
	if err != nil {
		return fmt.Errorf("checking vulnerabilities table: %w", err)
	}
	if hasVulns {
		return nil
	}

	var vulnSchema string
	if db.dialect == DialectPostgres {
		vulnSchema = `
			CREATE TABLE vulnerabilities (
				id SERIAL PRIMARY KEY,
				vuln_id TEXT NOT NULL,
				ecosystem TEXT NOT NULL,
				package_name TEXT NOT NULL,
				severity TEXT,
				summary TEXT,
				fixed_version TEXT,
				cvss_score REAL,
				"references" TEXT,
				fetched_at TIMESTAMP,
				created_at TIMESTAMP,
				updated_at TIMESTAMP
			);
			CREATE UNIQUE INDEX IF NOT EXISTS idx_vulns_id_pkg ON vulnerabilities(vuln_id, ecosystem, package_name);
			CREATE INDEX IF NOT EXISTS idx_vulns_ecosystem_pkg ON vulnerabilities(ecosystem, package_name);
		`
	} else {
		vulnSchema = `
			CREATE TABLE vulnerabilities (
				id INTEGER PRIMARY KEY,
				vuln_id TEXT NOT NULL,
				ecosystem TEXT NOT NULL,
				package_name TEXT NOT NULL,
				severity TEXT,
				summary TEXT,
				fixed_version TEXT,
				cvss_score REAL,
				"references" TEXT,
				fetched_at DATETIME,
				created_at DATETIME,
				updated_at DATETIME
			);
			CREATE UNIQUE INDEX IF NOT EXISTS idx_vulns_id_pkg ON vulnerabilities(vuln_id, ecosystem, package_name);
			CREATE INDEX IF NOT EXISTS idx_vulns_ecosystem_pkg ON vulnerabilities(ecosystem, package_name);
		`
	}
	if _, err := db.Exec(vulnSchema); err != nil {
		return fmt.Errorf("creating vulnerabilities table: %w", err)
	}

	return nil
}

func migrateEnsureMetadataCacheTable(db *DB) error {
	return db.EnsureMetadataCacheTable()
}

func migrateAddMetadataContentDigest(db *DB) error {
	hasColumn, err := db.HasColumn("metadata_cache", "content_digest")
	if err != nil {
		return fmt.Errorf("checking metadata_cache content_digest column: %w", err)
	}
	if hasColumn {
		return nil
	}
	if _, err := db.Exec("ALTER TABLE metadata_cache ADD COLUMN content_digest TEXT"); err != nil {
		return fmt.Errorf("adding metadata_cache content_digest column: %w", err)
	}
	return nil
}

func migrateAddMetadataLink(db *DB) error {
	hasColumn, err := db.HasColumn("metadata_cache", "link")
	if err != nil {
		return fmt.Errorf("checking metadata_cache link column: %w", err)
	}
	if hasColumn {
		return nil
	}
	if _, err := db.Exec("ALTER TABLE metadata_cache ADD COLUMN link TEXT"); err != nil {
		return fmt.Errorf("adding metadata_cache link column: %w", err)
	}
	return nil
}

// migrateAddMetadataUpstreamURL adds the URL a metadata document was
// fetched from, which the mirror refresh fetches it from again.
func migrateAddMetadataUpstreamURL(db *DB) error {
	hasColumn, err := db.HasColumn("metadata_cache", "upstream_url")
	if err != nil {
		return fmt.Errorf("checking metadata_cache upstream_url column: %w", err)
	}
	if hasColumn {
		return nil
	}
	if _, err := db.Exec("ALTER TABLE metadata_cache ADD COLUMN upstream_url TEXT"); err != nil {
		return fmt.Errorf("adding metadata_cache upstream_url column: %w", err)
	}
	return nil
}

func migrateAddMetadataContentEncoding(db *DB) error {
	hasColumn, err := db.HasColumn("metadata_cache", "content_encoding")
	if err != nil {
		return fmt.Errorf("checking metadata_cache content_encoding column: %w", err)
	}
	if hasColumn {
		return nil
	}
	if _, err := db.Exec("ALTER TABLE metadata_cache ADD COLUMN content_encoding TEXT"); err != nil {
		return fmt.Errorf("adding metadata_cache content_encoding column: %w", err)
	}
	// Rows cached before this column existed hold transport-decompressed bytes
	// with no recorded encoding and the upstream ETag captured under Go's
	// auto-added Accept-Encoding: gzip. Clearing the validators forces one fresh
	// fetch per key so the encoding is recorded and verbatim bytes are restored,
	// instead of an If-None-Match 304 re-serving the stale decompressed copy.
	if _, err := db.Exec("UPDATE metadata_cache SET etag = NULL, fetched_at = NULL"); err != nil {
		return fmt.Errorf("invalidating metadata_cache validators: %w", err)
	}
	return nil
}

// migrateAddPendingDeletes creates the queue of storage paths that no record
// points at any more, which the server deletes after a grace period.
func migrateAddPendingDeletes(db *DB) error {
	ts := sqliteDatetime
	if db.dialect == DialectPostgres {
		ts = postgresTimestamp
	}
	query := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS pending_deletes (
		path TEXT NOT NULL PRIMARY KEY,
		queued_at %s NOT NULL
	)`, ts)
	if _, err := db.Exec(query); err != nil {
		return fmt.Errorf("creating pending_deletes table: %w", err)
	}
	return nil
}

// migrateAddJobRuns creates the table that records when a scheduled job
// last started, so instances sharing the database run it once per interval.
func migrateAddJobRuns(db *DB) error {
	ts := sqliteDatetime
	if db.dialect == DialectPostgres {
		ts = postgresTimestamp
	}
	query := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS job_runs (
		name TEXT NOT NULL PRIMARY KEY,
		started_at %s NOT NULL
	)`, ts)
	if _, err := db.Exec(query); err != nil {
		return fmt.Errorf("creating job_runs table: %w", err)
	}
	return nil
}

// migrateAddFetchLeases creates the table instances sharing a Postgres
// database use to fetch each cache miss from upstream only once.
func migrateAddFetchLeases(db *DB) error {
	ts := sqliteDatetime
	if db.dialect == DialectPostgres {
		ts = postgresTimestamp
	}
	query := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS fetch_leases (
		key TEXT NOT NULL PRIMARY KEY,
		owner TEXT NOT NULL,
		expires_at %s NOT NULL,
		failed BOOLEAN NOT NULL DEFAULT FALSE
	)`, ts)
	if _, err := db.Exec(query); err != nil {
		return fmt.Errorf("creating fetch_leases table: %w", err)
	}
	return nil
}

// migrateAddUpstreamHolds creates the table through which instances sharing
// the database honour each other's upstream rate-limit holds.
func migrateAddUpstreamHolds(db *DB) error {
	millis := db.millisColumn()
	query := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS upstream_holds (
		host TEXT NOT NULL PRIMARY KEY,
		until_ms %s NOT NULL
	)`, millis)
	if _, err := db.Exec(query); err != nil {
		return fmt.Errorf("creating upstream_holds table: %w", err)
	}
	return nil
}

// migrateAddProjects creates the tables of the project inventory: the
// projects that uploaded an SBOM and the package versions each one uses.
func migrateAddProjects(db *DB) error {
	id, ts := "INTEGER PRIMARY KEY", sqliteDatetime
	if db.dialect == DialectPostgres {
		id, ts = "SERIAL PRIMARY KEY", postgresTimestamp
	}
	statements := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS projects (
			id %s,
			name TEXT NOT NULL,
			ref TEXT,
			branch TEXT,
			uploaded_at %s NOT NULL
		)`, id, ts),
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_name ON projects(name)`,
		`CREATE INDEX IF NOT EXISTS idx_projects_uploaded_at ON projects(uploaded_at)`,
		`CREATE TABLE IF NOT EXISTS project_components (
			project_id INTEGER NOT NULL,
			package_purl TEXT NOT NULL,
			ecosystem TEXT NOT NULL,
			name TEXT NOT NULL,
			version TEXT NOT NULL,
			PRIMARY KEY (project_id, package_purl, version)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_components_package ON project_components(package_purl, version)`,
	}
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("creating project tables: %w", err)
		}
	}
	return nil
}

// migrateAddPendingDeletesQueuedAtIndex indexes the column reclaim orders
// the queue by, which grows large after a retention sweep.
func migrateAddPendingDeletesQueuedAtIndex(db *DB) error {
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_pending_deletes_queued_at ON pending_deletes(queued_at)`)
	if err != nil {
		return fmt.Errorf("creating pending_deletes queued_at index: %w", err)
	}
	return nil
}

// migrateAddArtifactContentHashIndex indexes artifacts by content, so an
// artifact already stored under another name can be found by its hash.
func migrateAddArtifactContentHashIndex(db *DB) error {
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_artifacts_content_hash ON artifacts(content_hash)`)
	if err != nil {
		return fmt.Errorf("creating artifacts content_hash index: %w", err)
	}
	return nil
}

// migrateAddArtifactFilenameIndex indexes artifacts by filename, for
// lookups that don't know the version, such as CachedArtifactNames.
func migrateAddArtifactFilenameIndex(db *DB) error {
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_artifacts_filename ON artifacts(filename)`)
	if err != nil {
		return fmt.Errorf("creating artifacts filename index: %w", err)
	}
	return nil
}

// migrateAddMetadataSnapshots creates the table of kept earlier versions of
// metadata documents, which dated snapshot requests are served from.
func migrateAddMetadataSnapshots(db *DB) error {
	pk, integer := "id INTEGER PRIMARY KEY", "INTEGER"
	if db.dialect == DialectPostgres {
		pk, integer = "id SERIAL PRIMARY KEY", "BIGINT"
	}
	statements := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS metadata_snapshots (
			%s,
			ecosystem TEXT NOT NULL,
			name TEXT NOT NULL,
			storage_path TEXT NOT NULL,
			content_type TEXT,
			content_encoding TEXT,
			content_digest TEXT NOT NULL,
			size %s NOT NULL,
			valid_from_ms %s NOT NULL
		)`, pk, integer, integer),
		`CREATE INDEX IF NOT EXISTS idx_metadata_snapshots_key ON metadata_snapshots(ecosystem, name, valid_from_ms)`,
		`CREATE INDEX IF NOT EXISTS idx_metadata_snapshots_path ON metadata_snapshots(storage_path)`,
	}
	for _, query := range statements {
		if _, err := db.Exec(query); err != nil {
			return fmt.Errorf("creating metadata_snapshots: %w", err)
		}
	}
	return nil
}

// migrateAddMetadataDates creates the table of Last-Modified dates for
// rewritten metadata, which replicas sharing the database agree on.
func migrateAddMetadataDates(db *DB) error {
	seconds := "INTEGER"
	if db.dialect == DialectPostgres {
		seconds = "BIGINT"
	}
	query := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS metadata_dates (
		ecosystem TEXT NOT NULL,
		proxy_url TEXT NOT NULL,
		name TEXT NOT NULL,
		etag TEXT NOT NULL,
		last_modified %s NOT NULL,
		PRIMARY KEY (ecosystem, proxy_url, name)
	)`, seconds)
	if _, err := db.Exec(query); err != nil {
		return fmt.Errorf("creating metadata_dates table: %w", err)
	}
	return nil
}

// migrateAddImageManifests creates the table of what container image
// manifests reference, which retention's keep_latest reads.
func migrateAddImageManifests(db *DB) error {
	millis := db.millisColumn()
	query := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS image_manifests (
		package_purl TEXT NOT NULL,
		digest TEXT NOT NULL,
		refs TEXT NOT NULL,
		tagged_at %s NOT NULL DEFAULT 0,
		recorded_at %s NOT NULL,
		PRIMARY KEY (package_purl, digest)
	)`, millis, millis)
	if _, err := db.Exec(query); err != nil {
		return fmt.Errorf("creating image_manifests table: %w", err)
	}
	return nil
}

// migrateAddImageTags creates the table of the tags of container image
// repositories that the web UI lists.
func migrateAddImageTags(db *DB) error {
	// BIGINT is an integer column on SQLite too.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS image_tags (
		package_purl TEXT NOT NULL,
		tag TEXT NOT NULL,
		digest TEXT NOT NULL,
		seen_at BIGINT NOT NULL,
		PRIMARY KEY (package_purl, tag)
	)`); err != nil {
		return fmt.Errorf("creating image_tags table: %w", err)
	}
	return nil
}

// EnsureMetadataCacheTable creates the metadata_cache table if it doesn't exist.
func (db *DB) EnsureMetadataCacheTable() error {
	has, err := db.HasTable("metadata_cache")
	if err != nil {
		return fmt.Errorf("checking metadata_cache table: %w", err)
	}
	if has {
		return nil
	}

	var schema string
	if db.dialect == DialectPostgres {
		schema = `
			CREATE TABLE metadata_cache (
				id SERIAL PRIMARY KEY,
				ecosystem TEXT NOT NULL,
				name TEXT NOT NULL,
				storage_path TEXT NOT NULL,
			etag TEXT,
			link TEXT,
			content_type TEXT,
			content_encoding TEXT,
				content_digest TEXT,
				size BIGINT,
				last_modified TIMESTAMP,
				fetched_at TIMESTAMP,
				created_at TIMESTAMP,
				updated_at TIMESTAMP
			);
			CREATE UNIQUE INDEX IF NOT EXISTS idx_metadata_eco_name ON metadata_cache(ecosystem, name);
		`
	} else {
		schema = `
			CREATE TABLE metadata_cache (
				id INTEGER PRIMARY KEY,
				ecosystem TEXT NOT NULL,
				name TEXT NOT NULL,
				storage_path TEXT NOT NULL,
			etag TEXT,
			link TEXT,
			content_type TEXT,
			content_encoding TEXT,
				content_digest TEXT,
				size INTEGER,
				last_modified DATETIME,
				fetched_at DATETIME,
				created_at DATETIME,
				updated_at DATETIME
			);
			CREATE UNIQUE INDEX IF NOT EXISTS idx_metadata_eco_name ON metadata_cache(ecosystem, name);
		`
	}
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("creating metadata_cache table: %w", err)
	}
	return nil
}

// migrateAddArtifactSource records whether an artifact is a cached copy of an
// upstream registry or was pushed to the proxy. Existing rows are all upstream.
func migrateAddArtifactSource(db *DB) error {
	hasCol, err := db.HasColumn("artifacts", "source")
	if err != nil {
		return fmt.Errorf("checking column source: %w", err)
	}
	if hasCol {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE artifacts ADD COLUMN source TEXT NOT NULL DEFAULT 'upstream'`); err != nil {
		return fmt.Errorf("adding column source to artifacts: %w", err)
	}
	return nil
}

// migrateAddArtifactMirroredAt records when a mirror run last found an
// artifact cached, which retention counts as use and LRU eviction doesn't.
func migrateAddArtifactMirroredAt(db *DB) error {
	hasCol, err := db.HasColumn("artifacts", "mirrored_at")
	if err != nil {
		return fmt.Errorf("checking column mirrored_at: %w", err)
	}
	if hasCol {
		return nil
	}
	ts := sqliteDatetime
	if db.dialect == DialectPostgres {
		ts = postgresTimestamp
	}
	if _, err := db.Exec(fmt.Sprintf("ALTER TABLE artifacts ADD COLUMN mirrored_at %s", ts)); err != nil {
		return fmt.Errorf("adding column mirrored_at to artifacts: %w", err)
	}
	return nil
}

// migrateAddArtifactManifest stores the manifest read from a pushed archive,
// which the metadata of its ecosystem lists the version with.
func migrateAddArtifactManifest(db *DB) error {
	hasCol, err := db.HasColumn("artifacts", "manifest")
	if err != nil {
		return fmt.Errorf("checking column manifest: %w", err)
	}
	if hasCol {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE artifacts ADD COLUMN manifest TEXT`); err != nil {
		return fmt.Errorf("adding column manifest to artifacts: %w", err)
	}
	return nil
}

// migrateAddMetadataLastAccessed records when cached metadata was last served,
// for size eviction. Existing rows are backfilled in the background
// (BackfillMetadataLastAccessed), so startup does not wait for them.
func migrateAddMetadataLastAccessed(db *DB) error {
	hasCol, err := db.HasColumn("metadata_cache", "last_accessed_at")
	if err != nil {
		return fmt.Errorf("checking column last_accessed_at: %w", err)
	}
	if !hasCol {
		ts := sqliteDatetime
		if db.dialect == DialectPostgres {
			ts = postgresTimestamp
		}
		if _, err := db.Exec(fmt.Sprintf("ALTER TABLE metadata_cache ADD COLUMN last_accessed_at %s", ts)); err != nil {
			return fmt.Errorf("adding column last_accessed_at to metadata_cache: %w", err)
		}
	}
	indexes := []string{
		`CREATE INDEX IF NOT EXISTS idx_metadata_storage_path ON metadata_cache(storage_path)`,
		`CREATE INDEX IF NOT EXISTS idx_metadata_last_used ON metadata_cache(COALESCE(last_accessed_at, updated_at))`,
		`CREATE INDEX IF NOT EXISTS idx_artifacts_last_used ON artifacts(COALESCE(last_accessed_at, fetched_at))`,
	}
	if db.dialect == DialectPostgres {
		indexes[1] = `CREATE INDEX IF NOT EXISTS idx_metadata_last_used ON metadata_cache((COALESCE(last_accessed_at, updated_at)) NULLS FIRST)`
		indexes[2] = `CREATE INDEX IF NOT EXISTS idx_artifacts_last_used ON artifacts((COALESCE(last_accessed_at, fetched_at)) NULLS FIRST)`
	}
	for _, q := range indexes {
		if _, err := db.Exec(q); err != nil {
			return fmt.Errorf("indexing metadata_cache: %w", err)
		}
	}
	return nil
}

// migratePartialArtifactsLastUsedIndex rebuilds the index eviction reads so
// it holds only artifacts in storage. Eviction and retention clear a row's
// storage_path and keep the row, and cleared rows sort first, so over a
// full index every eviction batch walked past every artifact ever cleared.
// The index is replaced in one transaction, so there is always one to read.
func migratePartialArtifactsLastUsedIndex(db *DB) error {
	create := `CREATE INDEX idx_artifacts_last_used ON artifacts(COALESCE(last_accessed_at, fetched_at)) WHERE storage_path IS NOT NULL`
	if db.dialect == DialectPostgres {
		create = `CREATE INDEX idx_artifacts_last_used ON artifacts((COALESCE(last_accessed_at, fetched_at)) NULLS FIRST) WHERE storage_path IS NOT NULL`
	}
	tx, err := db.Beginx()
	if err != nil {
		return fmt.Errorf("replacing artifacts last-used index: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{`DROP INDEX IF EXISTS idx_artifacts_last_used`, create} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("replacing artifacts last-used index: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("replacing artifacts last-used index: %w", err)
	}
	return nil
}

// millisColumn is the column type that holds a time as Unix milliseconds.
func (db *DB) millisColumn() string {
	if db.dialect == DialectPostgres {
		return "BIGINT"
	}
	return "INTEGER"
}

// migrateAddBuilds creates the table of builds requested through
// /api/builds, so a build's status outlasts a restart.
func migrateAddBuilds(db *DB) error {
	millis := db.millisColumn()
	for _, q := range []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS builds (
			id TEXT NOT NULL PRIMARY KEY,
			builder TEXT NOT NULL,
			name TEXT NOT NULL,
			version TEXT NOT NULL,
			filename TEXT NOT NULL,
			params TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			error TEXT NOT NULL DEFAULT '',
			sha256 TEXT NOT NULL DEFAULT '',
			size %[1]s NOT NULL DEFAULT 0,
			requested_at_ms %[1]s NOT NULL,
			expires_at_ms %[1]s NOT NULL,
			finished_at_ms %[1]s NOT NULL DEFAULT 0
		)`, millis),
		`CREATE INDEX IF NOT EXISTS idx_builds_name ON builds(name, requested_at_ms)`,
	} {
		if _, err := db.Exec(q); err != nil {
			return fmt.Errorf("creating builds table: %w", err)
		}
	}
	return nil
}
