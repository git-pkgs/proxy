package database

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/records"

	"github.com/git-pkgs/purl"
)

// Package queries

func (db *DB) GetPackageByPURL(purl string) (*Package, error) {
	var pkg Package
	query := db.Rebind(`
		SELECT id, purl, ecosystem, name, latest_version, license,
		       description, homepage, repository_url, registry_url,
		       supplier_name, supplier_type, source, enriched_at,
		       vulns_synced_at, created_at, updated_at
		FROM packages WHERE purl = ?
	`)
	err := db.Get(&pkg, query, purl)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &pkg, nil
}

func (db *DB) GetPackageByEcosystemName(ecosystem, name string) (*Package, error) {
	var pkg Package
	query := db.Rebind(`
		SELECT id, purl, ecosystem, name, latest_version, license,
		       description, homepage, repository_url, registry_url,
		       supplier_name, supplier_type, source, enriched_at,
		       vulns_synced_at, created_at, updated_at
		FROM packages WHERE ecosystem = ? AND name = ?
	`)
	err := db.Get(&pkg, query, ecosystem, name)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &pkg, nil
}

// execer runs statements on the database or inside a transaction.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Get(dest any, query string, args ...any) error
}

// writeGuard is a condition, with its arguments, that every write of a
// transaction carries, so a write the condition refuses changes nothing.
type writeGuard struct {
	cond string
	args []any
}

// rows returns the source of an INSERT of the values args: a plain VALUES
// list, or under a guard a SELECT that yields the row only while the guard
// holds.
func (g *writeGuard) rows(args []any) (string, []any) {
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(args)), ", ")
	if g == nil {
		return "VALUES (" + marks + ")", args
	}
	return "SELECT " + marks + " WHERE " + g.cond, append(args, g.args...)
}

func (db *DB) UpsertPackage(pkg *Package) error {
	now := time.Now()
	_, err := db.Exec(db.Rebind(`
		INSERT INTO packages (purl, ecosystem, name, latest_version, license,
		                      description, homepage, repository_url, registry_url,
		                      enriched_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(purl) DO UPDATE SET
			latest_version = excluded.latest_version,
			license = excluded.license,
			description = excluded.description,
			homepage = excluded.homepage,
			repository_url = excluded.repository_url,
			registry_url = excluded.registry_url,
			enriched_at = excluded.enriched_at,
			updated_at = excluded.updated_at
	`), pkg.PURL, pkg.Ecosystem, pkg.Name, pkg.LatestVersion,
		pkg.License, pkg.Description, pkg.Homepage, pkg.RepositoryURL,
		pkg.RegistryURL, pkg.EnrichedAt, now, now)
	if err != nil {
		return fmt.Errorf("upserting package: %w", err)
	}
	return nil
}

// PackageMetadata is what a registry lookup returned for a package.
type PackageMetadata struct {
	LatestVersion string
	License       string
	Description   string
	Homepage      string
	RepositoryURL string
}

// StorePackageLookup records a registry lookup of a package made at the time
// at: the metadata it returned, or with a nil m only that it was made, for a
// package the registry doesn't have.
func (db *DB) StorePackageLookup(purl string, m *PackageMetadata, at time.Time) error {
	var err error
	if m == nil {
		_, err = db.Exec(db.Rebind(`UPDATE packages SET enriched_at = ?, updated_at = ? WHERE purl = ?`), at.UTC(), at.UTC(), purl)
	} else {
		_, err = db.Exec(db.Rebind(`
			UPDATE packages SET latest_version = ?, license = ?, description = ?, homepage = ?,
			                    repository_url = ?, enriched_at = ?, updated_at = ?
			WHERE purl = ?
		`), nullString(m.LatestVersion), nullString(m.License), nullString(m.Description), nullString(m.Homepage),
			nullString(m.RepositoryURL), at.UTC(), at.UTC(), purl)
	}
	if err != nil {
		return fmt.Errorf("storing package lookup: %w", err)
	}
	return nil
}

// VersionMetadata is what a registry lookup returned for a version.
type VersionMetadata struct {
	License     string
	Yanked      bool
	PublishedAt time.Time
}

// StoreVersionLookup is StorePackageLookup for a version. A publish time
// already stored is kept.
func (db *DB) StoreVersionLookup(purl string, m *VersionMetadata, at time.Time) error {
	var err error
	if m == nil {
		_, err = db.Exec(db.Rebind(`UPDATE versions SET enriched_at = ?, updated_at = ? WHERE purl = ?`), at.UTC(), at.UTC(), purl)
	} else {
		published := sql.NullTime{Time: m.PublishedAt.UTC(), Valid: !m.PublishedAt.IsZero()}
		_, err = db.Exec(db.Rebind(`
			UPDATE versions SET license = ?, yanked = ?, published_at = COALESCE(published_at, ?),
			                    enriched_at = ?, updated_at = ?
			WHERE purl = ?
		`), nullString(m.License), m.Yanked, published, at.UTC(), at.UTC(), purl)
	}
	if err != nil {
		return fmt.Errorf("storing version lookup: %w", err)
	}
	return nil
}

// LookupFile is a cached upstream file of a package due a lookup.
type LookupFile struct {
	PackagePURL string `db:"package_purl"`
	VersionPURL string `db:"version_purl"`
	UpstreamURL string `db:"upstream_url"`
}

// FilesDueLookup returns every cached upstream file of the packages of an
// ecosystem that have no lookup stored since before, for themselves or for
// one of their cached versions. A package is described by all its files.
func (db *DB) FilesDueLookup(ecosystem string, before time.Time) ([]LookupFile, error) {
	var files []LookupFile
	err := db.Select(&files, db.Rebind(`
		SELECT v.package_purl, a.version_purl, a.upstream_url
		FROM artifacts a
		JOIN versions v ON v.purl = a.version_purl
		JOIN packages p ON p.purl = v.package_purl
		WHERE p.ecosystem = ? AND a.storage_path IS NOT NULL AND a.source = ?
		  AND (p.enriched_at IS NULL OR p.enriched_at < ? OR EXISTS (
		    SELECT 1 FROM versions dv
		    JOIN artifacts da ON da.version_purl = dv.purl
		    WHERE dv.package_purl = p.purl AND da.storage_path IS NOT NULL AND da.source = ?
		      AND (dv.enriched_at IS NULL OR dv.enriched_at < ?)))
		ORDER BY a.upstream_url
	`), ecosystem, SourceUpstream, before.UTC(), SourceUpstream, before.UTC())
	if err != nil {
		return nil, fmt.Errorf("listing files due a lookup: %w", err)
	}
	return files, nil
}

// Version queries

func (db *DB) GetVersionByPURL(purl string) (*Version, error) {
	var v Version
	query := db.Rebind(`
		SELECT id, purl, package_purl, license, integrity, published_at,
		       yanked, source, enriched_at, created_at, updated_at
		FROM versions WHERE purl = ?
	`)
	err := db.Get(&v, query, purl)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (db *DB) GetVersionsByPackagePURL(packagePURL string) ([]Version, error) {
	var versions []Version
	query := db.Rebind(`
		SELECT id, purl, package_purl, license, integrity, published_at,
		       yanked, source, enriched_at, created_at, updated_at
		FROM versions WHERE package_purl = ?
		ORDER BY created_at DESC
	`)
	err := db.Select(&versions, query, packagePURL)
	if err != nil {
		return nil, err
	}
	return versions, nil
}

func (db *DB) UpsertVersion(v *Version) error {
	now := time.Now()
	_, err := db.Exec(db.Rebind(`
		INSERT INTO versions (purl, package_purl, license, integrity, published_at,
		                      yanked, enriched_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(purl) DO UPDATE SET
			license = excluded.license,
			integrity = excluded.integrity,
			published_at = COALESCE(excluded.published_at, versions.published_at),
			yanked = excluded.yanked,
			enriched_at = excluded.enriched_at,
			updated_at = excluded.updated_at
	`), v.PURL, v.PackagePURL, v.License, v.Integrity,
		inUTC(v.PublishedAt), v.Yanked, v.EnrichedAt, now, now)
	if err != nil {
		return fmt.Errorf("upserting version: %w", err)
	}
	return nil
}

// SetVersionPublishedAt records a version's publish time, creating the
// versions row if the proxy has not seen the version yet. It only writes
// published_at, so it never disturbs enrichment data on an existing row.
func (db *DB) SetVersionPublishedAt(versionPURL, packagePURL string, publishedAt time.Time) error {
	now := time.Now()
	var query string

	if db.dialect == DialectPostgres {
		query = `
			INSERT INTO versions (purl, package_purl, published_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT(purl) DO UPDATE SET
				published_at = EXCLUDED.published_at,
				updated_at = EXCLUDED.updated_at
		`
	} else {
		query = `
			INSERT INTO versions (purl, package_purl, published_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(purl) DO UPDATE SET
				published_at = excluded.published_at,
				updated_at = excluded.updated_at
		`
	}

	_, err := db.Exec(query, versionPURL, packagePURL, publishedAt.UTC(), now, now)
	if err != nil {
		return fmt.Errorf("setting version publish time: %w", err)
	}
	return nil
}

// VersionPublishedAt returns the publish time stored for a version, and false
// when there is none: the proxy has no row for the version, or one without a
// time.
func (db *DB) VersionPublishedAt(versionPURL string) (time.Time, bool, error) {
	var published sql.NullTime
	err := db.Get(&published, db.Rebind(`SELECT published_at FROM versions WHERE purl = ?`), versionPURL)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("reading version publish time: %w", err)
	}
	if !published.Valid {
		return time.Time{}, false, nil
	}
	return published.Time, true, nil
}

// AdvanceVersionPublishedAt is SetVersionPublishedAt for a time that only
// moves forward, such as a PyPI release's newest upload: an earlier time,
// read from an older document, leaves the stored one. It returns the time
// stored afterwards, which is later than publishedAt when another request
// already recorded a newer document's.
func (db *DB) AdvanceVersionPublishedAt(versionPURL, packagePURL string, publishedAt time.Time) (time.Time, error) {
	now := time.Now()
	_, err := db.Exec(db.Rebind(`
		INSERT INTO versions (purl, package_purl, published_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(purl) DO UPDATE SET
			published_at = excluded.published_at,
			updated_at = excluded.updated_at
		WHERE versions.published_at IS NULL OR versions.published_at < excluded.published_at
	`), versionPURL, packagePURL, publishedAt.UTC(), now, now)
	if err != nil {
		return time.Time{}, fmt.Errorf("advancing version publish time: %w", err)
	}
	stored, ok, err := db.VersionPublishedAt(versionPURL)
	if err != nil {
		return time.Time{}, err
	}
	if ok && stored.After(publishedAt) {
		return stored, nil
	}
	return publishedAt, nil
}

// RecordWithheldVersion records a version a cooldown filter held back: its
// publish time, and a row for its package so the package page exists before
// anything is downloaded. It only adds what is missing. An existing package
// row is left as it is, and a stored publish time is not overwritten, so the
// filters can call it for every version they hold back without reading
// first.
func (db *DB) RecordWithheldVersion(pkg *Package, versionPURL string, publishedAt time.Time) error {
	return db.recordWithheldVersion(pkg, versionPURL, publishedAt, "versions.published_at IS NULL")
}

// RecordWithheldVersionNewest is RecordWithheldVersion for an ecosystem whose
// release time is its newest file's, such as PyPI: a later time replaces the
// stored one, since a file can be added to a release after it was held back.
func (db *DB) RecordWithheldVersionNewest(pkg *Package, versionPURL string, publishedAt time.Time) error {
	return db.recordWithheldVersion(pkg, versionPURL, publishedAt,
		"versions.published_at IS NULL OR versions.published_at < excluded.published_at")
}

// recordWithheldVersion records a held back version, updating the stored
// publish time where replace, a condition on the existing row, holds.
func (db *DB) recordWithheldVersion(pkg *Package, versionPURL string, publishedAt time.Time, replace string) error {
	now := time.Now()
	tx, err := db.Beginx()
	if err != nil {
		return fmt.Errorf("recording withheld version: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The no-op update locks the row, so this waits for a PruneVersion
	// deleting the package and then adds it again.
	if _, err := tx.Exec(db.Rebind(`
		INSERT INTO packages (purl, ecosystem, name, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(purl) DO UPDATE SET updated_at = packages.updated_at
	`), pkg.PURL, pkg.Ecosystem, pkg.Name, now, now); err != nil {
		return fmt.Errorf("recording withheld version's package: %w", err)
	}
	if _, err := tx.Exec(db.Rebind(`
		INSERT INTO versions (purl, package_purl, published_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(purl) DO UPDATE SET
			published_at = excluded.published_at,
			updated_at = excluded.updated_at
		WHERE `+replace+`
	`), versionPURL, pkg.PURL, publishedAt.UTC(), now, now); err != nil {
		return fmt.Errorf("recording withheld version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("recording withheld version: %w", err)
	}
	return nil
}

// GetFetchedVersionPURLs returns the versions of a package that have an
// artifact row, cached now or evicted since. Versions without one were only
// seen in metadata.
func (db *DB) GetFetchedVersionPURLs(packagePURL string) (map[string]bool, error) {
	var purls []string
	query := db.Rebind(`
		SELECT DISTINCT version_purl FROM artifacts
		WHERE version_purl IN (SELECT purl FROM versions WHERE package_purl = ?)
	`)
	if err := db.Select(&purls, query, packagePURL); err != nil {
		return nil, fmt.Errorf("listing fetched versions: %w", err)
	}
	fetched := make(map[string]bool, len(purls))
	for _, p := range purls {
		fetched[p] = true
	}
	return fetched, nil
}

// Artifact queries

func (db *DB) GetArtifact(versionPURL, filename string) (*Artifact, error) {
	var a Artifact
	query := db.Rebind(`
		SELECT id, version_purl, filename, upstream_url, storage_path, content_hash,
		       size, content_type, fetched_at, hit_count, last_accessed_at,
		       created_at, updated_at, source
		FROM artifacts WHERE version_purl = ? AND filename = ?
	`)
	err := db.Get(&a, query, versionPURL, filename)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// StoredContent is a stored object with a given content hash.
type StoredContent struct {
	StoragePath string         `db:"storage_path"`
	Size        int64          `db:"size"`
	ContentType sql.NullString `db:"content_type"`
}

// FindStoredContent returns a cached artifact whose content has the sha256
// hash, under any name, or nil if none is stored. Pushed artifacts are left
// out.
func (db *DB) FindStoredContent(hash string) (*StoredContent, error) {
	var found StoredContent
	query := db.Rebind(`
		SELECT storage_path, size, content_type FROM artifacts
		WHERE content_hash = ? AND storage_path IS NOT NULL AND fetched_at IS NOT NULL
		  AND size IS NOT NULL AND source <> 'local'
		LIMIT 1
	`)
	err := db.Get(&found, query, hash)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &found, nil
}

func (db *DB) GetArtifactByPath(storagePath string) (*Artifact, error) {
	var a Artifact
	query := db.Rebind(`
		SELECT id, version_purl, filename, upstream_url, storage_path, content_hash,
		       size, content_type, fetched_at, hit_count, last_accessed_at,
		       created_at, updated_at, source
		FROM artifacts WHERE storage_path = ?
	`)
	err := db.Get(&a, query, storagePath)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (db *DB) GetArtifactsByVersionPURL(versionPURL string) ([]Artifact, error) {
	var artifacts []Artifact
	query := db.Rebind(`
		SELECT id, version_purl, filename, upstream_url, storage_path, content_hash,
		       size, content_type, fetched_at, hit_count, last_accessed_at,
		       created_at, updated_at, source
		FROM artifacts WHERE version_purl = ?
		ORDER BY filename
	`)
	err := db.Select(&artifacts, query, versionPURL)
	if err != nil {
		return nil, err
	}
	return artifacts, nil
}

// inUTC returns t in UTC. Artifacts store fetched_at and last_accessed_at in
// UTC: lib/pq sends a time with its offset, a Postgres TIMESTAMP column keeps
// only the wall clock, and lib/pq reads that back as UTC, so anything else
// comes back shifted by the local offset.
func inUTC(t sql.NullTime) sql.NullTime {
	if t.Valid {
		t.Time = t.Time.UTC()
	}
	return t
}

// UpsertArtifact records a. A storage path the record stops pointing at is
// queued for deletion, since each fetch stores its own object and nothing else
// would remove it.
func (db *DB) UpsertArtifact(a *Artifact) error {
	return db.recordArtifact(a, notPushed(a), nil, ErrLocalArtifactExists)
}

// notPushed holds while no artifact was pushed under a's version and
// filename.
func notPushed(a *Artifact) *writeGuard {
	return &writeGuard{
		cond: `NOT EXISTS (SELECT 1 FROM artifacts WHERE version_purl = ? AND filename = ? AND source = 'local')`,
		args: []any{a.VersionPURL, a.Filename},
	}
}

// ErrLocalArtifactExists is returned when an artifact would replace one that
// was pushed to the proxy. Pushed artifacts are only removed by deleting them.
var ErrLocalArtifactExists = records.ErrLocalArtifactExists

// RecordCachedArtifact records an artifact fetched from an upstream together
// with its package and version, in one transaction. If the artifact was
// pushed in the meantime, nothing is written and ErrLocalArtifactExists is
// returned, so the push's version integrity is kept as well.
func (db *DB) RecordCachedArtifact(pkg *Package, v *Version, a *Artifact) error {
	return db.recordArtifact(a, notPushed(a), func(tx execer, guard *writeGuard) error {
		if err := db.recordCachedPackage(tx, pkg, guard); err != nil {
			return err
		}
		return db.recordCachedVersion(tx, v, guard)
	}, ErrLocalArtifactExists)
}

// recordCachedPackage adds the package of a cached artifact. An existing row
// keeps the metadata a lookup stored on it.
func (db *DB) recordCachedPackage(exec execer, pkg *Package, guard *writeGuard) error {
	now := time.Now()
	rows, args := guard.rows([]any{pkg.PURL, pkg.Ecosystem, pkg.Name, pkg.RegistryURL, now, now})
	_, err := exec.Exec(db.Rebind(`
		INSERT INTO packages (purl, ecosystem, name, registry_url, created_at, updated_at)
		`+rows+`
		ON CONFLICT(purl) DO UPDATE SET
			registry_url = excluded.registry_url,
			updated_at = excluded.updated_at
	`), args...)
	if err != nil {
		return fmt.Errorf("recording cached package: %w", err)
	}
	return nil
}

func (db *DB) recordCachedVersion(exec execer, v *Version, guard *writeGuard) error {
	now := time.Now()
	rows, args := guard.rows([]any{v.PURL, v.PackagePURL, v.Integrity, now, now})
	_, err := exec.Exec(db.Rebind(`
		INSERT INTO versions (purl, package_purl, integrity, created_at, updated_at)
		`+rows+`
		ON CONFLICT(purl) DO UPDATE SET
			integrity = excluded.integrity,
			updated_at = excluded.updated_at
	`), args...)
	if err != nil {
		return fmt.Errorf("recording cached version: %w", err)
	}
	return nil
}

// recordArtifact writes before's records and a in one transaction. Every
// statement is a write that carries guard, and results are read after the
// commit, so the transaction reads nothing between its writes. When guard
// refuses, as it does for an artifact that was pushed, the writes change
// nothing and localErr is returned. A storage path the record stops pointing
// at is queued for deletion in the same transaction, since each fetch or
// push stores its own object and nothing else would remove it.
func (db *DB) recordArtifact(a *Artifact, guard *writeGuard, before func(tx execer, guard *writeGuard) error, localErr error) error {
	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := db.lockVersionArtifacts(tx, a.VersionPURL); err != nil {
		return err
	}
	if before != nil {
		if err := before(tx, guard); err != nil {
			return err
		}
	}

	now := time.Now()
	queueArgs := append([]any{now.UTC(), a.VersionPURL, a.Filename, a.StoragePath}, guard.args...)
	if _, err := tx.Exec(db.Rebind(`
		INSERT INTO pending_deletes (path, queued_at)
		SELECT storage_path, ? FROM artifacts
		WHERE version_purl = ? AND filename = ? AND storage_path IS NOT NULL
			AND storage_path IS DISTINCT FROM ? AND `+guard.cond+`
		ON CONFLICT(path) DO UPDATE SET queued_at = excluded.queued_at`), queueArgs...); err != nil {
		return fmt.Errorf("queueing replaced artifact: %w", err)
	}

	rows, upsertArgs := guard.rows([]any{
		a.VersionPURL, a.Filename, a.UpstreamURL, a.StoragePath, a.ContentHash,
		a.Size, a.ContentType, inUTC(a.FetchedAt), a.HitCount, inUTC(a.LastAccessedAt), now, now,
		a.sourceOrUpstream(), a.Manifest,
	})
	res, err := tx.Exec(db.Rebind(`
		INSERT INTO artifacts (version_purl, filename, upstream_url, storage_path, content_hash,
		                       size, content_type, fetched_at, hit_count, last_accessed_at,
		                       created_at, updated_at, source, manifest)
		`+rows+`
		ON CONFLICT(version_purl, filename) DO UPDATE SET
			upstream_url = excluded.upstream_url,
			storage_path = excluded.storage_path,
			content_hash = excluded.content_hash,
			size = excluded.size,
			content_type = excluded.content_type,
			fetched_at = excluded.fetched_at,
			updated_at = excluded.updated_at,
			source = excluded.source,
			manifest = excluded.manifest
		WHERE artifacts.source <> 'local'`), upsertArgs...)
	if err != nil {
		return fmt.Errorf("upserting artifact: %w", err)
	}
	// A Postgres writer that skipped the version lock can commit a push
	// while these statements wait on its rows, after guard passed. The
	// refused write is then rolled back so its version is not kept.
	if db.dialect == DialectPostgres {
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("upserting artifact: %w", err)
		} else if n == 0 {
			return localErr
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("upserting artifact: %w", err)
	}
	if n == 0 {
		return localErr
	}
	return nil
}

func (db *DB) RecordArtifactHit(versionPURL, filename string) error {
	now := time.Now()
	if db.hits != nil {
		db.hits.add(hitKey{versionPURL, filename}, hitEntry{count: 1, last: now})
		return nil
	}
	query := db.Rebind(`
		UPDATE artifacts
		SET hit_count = hit_count + 1, last_accessed_at = ?, updated_at = ?
		WHERE version_purl = ? AND filename = ?
	`)
	_, err := db.Exec(query, now.UTC(), now, versionPURL, filename)
	return err
}

func (db *DB) MarkArtifactCached(versionPURL, filename, storagePath, contentHash string, size int64, contentType string) error {
	now := time.Now()
	query := db.Rebind(`
		UPDATE artifacts
		SET storage_path = ?, content_hash = ?, size = ?, content_type = ?,
		    fetched_at = ?, updated_at = ?
		WHERE version_purl = ? AND filename = ?
	`)
	_, err := db.Exec(query, storagePath, contentHash, size, contentType, now.UTC(), now, versionPURL, filename)
	return err
}

// Cache management queries

func (db *DB) GetLeastRecentlyUsedArtifacts(limit int) ([]Artifact, error) {
	var artifacts []Artifact
	query := db.Rebind(`
		SELECT id, version_purl, filename, upstream_url, storage_path, content_hash,
		       size, content_type, fetched_at, hit_count, last_accessed_at,
		       created_at, updated_at, source
		FROM artifacts
		WHERE storage_path IS NOT NULL AND source <> 'local'
		ORDER BY last_accessed_at ASC NULLS FIRST
		LIMIT ?
	`)
	err := db.Select(&artifacts, query, limit)
	if err != nil {
		return nil, err
	}
	return artifacts, nil
}

func (db *DB) GetTotalCacheSize() (int64, error) {
	var total sql.NullInt64
	err := db.Get(&total, `SELECT SUM(size) FROM artifacts WHERE storage_path IS NOT NULL AND source <> 'local'`)
	if err != nil {
		return 0, err
	}
	if !total.Valid {
		return 0, nil
	}
	return total.Int64, nil
}

func (db *DB) GetCachedArtifactCount() (int64, error) {
	var count int64
	err := db.Get(&count, `SELECT COUNT(*) FROM artifacts WHERE storage_path IS NOT NULL`)
	return count, err
}

// ClearArtifactCache marks an artifact uncached if its record still points at
// storagePath, queues storagePath for deletion in the same transaction, and
// reports whether it did. A record a newer fetch has moved elsewhere is left
// alone, so a clear never orphans the object that fetch committed. If
// queueing fails, the record keeps its path.
func (db *DB) ClearArtifactCache(versionPURL, filename, storagePath string) (bool, error) {
	tx, err := db.Beginx()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := db.lockVersionArtifacts(tx, versionPURL); err != nil {
		return false, err
	}
	// The path is queued by the condition the clear applies under, so it is
	// queued exactly when the record gives it up.
	const held = `version_purl = ? AND filename = ? AND storage_path = ?`
	now := time.Now()
	if _, err := tx.Exec(db.Rebind(`
		INSERT INTO pending_deletes (path, queued_at)
		SELECT storage_path, ? FROM artifacts WHERE `+held+`
		ON CONFLICT(path) DO UPDATE SET queued_at = excluded.queued_at`),
		now.UTC(), versionPURL, filename, storagePath); err != nil {
		return false, fmt.Errorf("queueing %s for deletion: %w", storagePath, err)
	}
	res, err := tx.Exec(db.Rebind(`
		UPDATE artifacts
		SET storage_path = NULL, content_hash = NULL, size = NULL,
		    content_type = NULL, fetched_at = NULL, updated_at = ?
		WHERE `+held), now, versionPURL, filename, storagePath)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// lockVersionArtifacts makes the transactions that change the artifact
// records of the given versions take turns on Postgres, where the statements
// of concurrent transactions interleave. Each statement after it sees what
// the transactions before it committed. Locks are taken in one order, so two
// transactions locking the same pair cannot wait on each other. SQLite has
// one writer at a time.
func (db *DB) lockVersionArtifacts(tx execer, versionPURLs ...string) error {
	if db.dialect != DialectPostgres {
		return nil
	}
	keys := make([]int64, len(versionPURLs))
	for i, purl := range versionPURLs {
		keys[i] = lockKey("artifacts:" + purl)
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock($1)", key); err != nil {
			return fmt.Errorf("locking artifacts: %w", err)
		}
	}
	return nil
}

// DiscardArtifact clears the record and queues storagePath as
// ClearArtifactCache does, for callers that must not delete an object another
// request may be reading.
func (db *DB) DiscardArtifact(versionPURL, filename, storagePath string) error {
	_, err := db.ClearArtifactCache(versionPURL, filename, storagePath)
	return err
}

// QueuePendingDelete queues a storage path no record points at any more.
// Queueing a path again, as reclaim does after a failed delete, restarts its
// grace period and moves it behind the rest.
func (db *DB) QueuePendingDelete(path string) error {
	_, err := db.Exec(db.Rebind(queuePendingDeleteQuery), path, time.Now().UTC())
	return err
}

// queuePendingDeleteQuery queues a path, or moves an already queued one to
// the back of the queue. It takes the path and the time it is queued at.
const queuePendingDeleteQuery = `
	INSERT INTO pending_deletes (path, queued_at) VALUES (?, ?)
	ON CONFLICT(path) DO UPDATE SET queued_at = excluded.queued_at`

// GetDuePendingDeletes returns up to limit paths queued before cutoff, oldest
// first. A path a record points at again is skipped: a metadata document is
// stored at a path fixed by its key, so one fetched again after eviction
// reuses the path queued for it.
func (db *DB) GetDuePendingDeletes(cutoff time.Time, limit int) ([]string, error) {
	var paths []string
	query := db.Rebind(`
		SELECT path FROM pending_deletes
		WHERE queued_at < ?
		  AND NOT EXISTS (SELECT 1 FROM artifacts WHERE artifacts.storage_path = pending_deletes.path)
		  AND NOT EXISTS (SELECT 1 FROM metadata_cache WHERE metadata_cache.storage_path = pending_deletes.path)
		  AND NOT EXISTS (SELECT 1 FROM metadata_snapshots WHERE metadata_snapshots.storage_path = pending_deletes.path)
		ORDER BY queued_at
		LIMIT ?
	`)
	if err := db.Select(&paths, query, cutoff.UTC(), limit); err != nil {
		return nil, err
	}
	return paths, nil
}

// RemovePendingDelete drops a deleted path from the queue.
func (db *DB) RemovePendingDelete(path string) error {
	_, err := db.Exec(db.Rebind(`DELETE FROM pending_deletes WHERE path = ?`), path)
	return err
}

// Stats queries

type CacheStats struct {
	TotalPackages   int64
	TotalVersions   int64
	TotalArtifacts  int64
	TotalSize       int64
	TotalHits       int64
	EcosystemCounts map[string]int64
}

func (db *DB) GetCacheStats() (*CacheStats, error) {
	stats := &CacheStats{
		EcosystemCounts: make(map[string]int64),
	}

	if err := db.Get(&stats.TotalPackages, `SELECT COUNT(*) FROM packages`); err != nil {
		return nil, err
	}

	if err := db.Get(&stats.TotalVersions, `SELECT COUNT(*) FROM versions`); err != nil {
		return nil, err
	}

	// Check if artifacts table exists (might not if using git-pkgs db without proxy tables)
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return nil, err
	}

	if hasArtifacts {
		row := db.QueryRow(`
			SELECT COUNT(*), COALESCE(SUM(size), 0)
			FROM artifacts WHERE storage_path IS NOT NULL
		`)
		if err := row.Scan(&stats.TotalArtifacts, &stats.TotalSize); err != nil {
			return nil, err
		}

		var totalHits sql.NullInt64
		if err := db.Get(&totalHits, `SELECT SUM(hit_count) FROM artifacts`); err != nil {
			return nil, err
		}
		if totalHits.Valid {
			stats.TotalHits = totalHits.Int64
		}
	}

	rows, err := db.Query(`SELECT ecosystem, COUNT(*) FROM packages GROUP BY ecosystem`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var ecosystem string
		var count int64
		if err := rows.Scan(&ecosystem, &count); err != nil {
			return nil, err
		}
		stats.EcosystemCounts[ecosystem] = count
	}

	return stats, rows.Err()
}

type PopularPackage struct {
	Ecosystem string `db:"ecosystem"`
	Name      string `db:"name"`
	Hits      int64  `db:"hits"`
	Size      int64  `db:"size"`
}

func (db *DB) GetMostPopularPackages(limit int) ([]PopularPackage, error) {
	// Check if artifacts table exists
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return nil, err
	}
	if !hasArtifacts {
		return nil, nil
	}

	var packages []PopularPackage
	query := db.Rebind(`
		SELECT p.ecosystem, p.name, COALESCE(SUM(a.hit_count), 0) as hits, COALESCE(SUM(a.size), 0) as size
		FROM packages p
		JOIN versions v ON v.package_purl = p.purl
		JOIN artifacts a ON a.version_purl = v.purl
		WHERE a.storage_path IS NOT NULL
		GROUP BY p.purl, p.ecosystem, p.name
		ORDER BY hits DESC
		LIMIT ?
	`)
	err = db.Select(&packages, query, limit)
	if err != nil {
		return nil, err
	}
	return packages, nil
}

type RecentPackage struct {
	Ecosystem   string    `db:"ecosystem"`
	Name        string    `db:"name"`
	VersionPURL string    `db:"version_purl"`
	CachedAt    time.Time `db:"fetched_at"`
	Size        int64     `db:"size"`
	// Version is derived from VersionPURL rather than selected, so that the
	// PURL percent-encoding is decoded (e.g. "%2B" back to "+").
	Version string `db:"-"`
}

// GetRecentlyCachedPackages returns the latest cached artifacts, newest
// first. A container image is one row whatever number of blobs it has: its
// version is the most recently seen tag, empty when it has none, and its size
// is that of all its cached blobs.
func (db *DB) GetRecentlyCachedPackages(limit int) ([]RecentPackage, error) {
	// Check if artifacts table exists
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return nil, err
	}
	if !hasArtifacts {
		return nil, nil
	}

	var packages []RecentPackage
	// There is no separate version column, so the full version PURL is selected
	// and the version is decoded from it in Go.
	query := db.Rebind(`
		SELECT p.ecosystem, p.name, v.purl as version_purl,
		       a.fetched_at, COALESCE(a.size, 0) as size
		FROM artifacts a
		JOIN versions v ON v.purl = a.version_purl
		JOIN packages p ON p.purl = v.package_purl
		WHERE a.storage_path IS NOT NULL AND a.fetched_at IS NOT NULL
		  AND p.ecosystem != 'oci'
		ORDER BY a.fetched_at DESC
		LIMIT ?
	`)

	err = db.Select(&packages, query, limit)
	if err != nil {
		return nil, err
	}
	for i := range packages {
		packages[i].Version = VersionFromPURL(packages[i].VersionPURL)
	}

	images, err := db.recentlyCachedImages(limit)
	if err != nil {
		return nil, err
	}
	packages = append(packages, images...)
	sort.SliceStable(packages, func(i, j int) bool {
		return packages[i].CachedAt.After(packages[j].CachedAt)
	})
	// SQLite reads a negative limit as no limit.
	if limit >= 0 && len(packages) > limit {
		packages = packages[:limit]
	}
	return packages, nil
}

func (db *DB) recentlyCachedImages(limit int) ([]RecentPackage, error) {
	hasTags, err := db.HasTable("image_tags")
	if err != nil {
		return nil, err
	}
	tag := "NULL"
	if hasTags {
		tag = `(SELECT t.tag FROM image_tags t WHERE t.package_purl = p.purl
		        ORDER BY t.seen_at DESC, t.tag LIMIT 1)`
	}

	var rows []struct {
		Ecosystem string         `db:"ecosystem"`
		Name      string         `db:"name"`
		Tag       sql.NullString `db:"tag"`
		CachedAt  AggregateTime  `db:"cached_at"`
		Size      int64          `db:"size"`
	}
	err = db.Select(&rows, db.Rebind(`
		SELECT p.ecosystem, p.name, `+tag+` as tag,
		       MAX(a.fetched_at) as cached_at, COALESCE(SUM(a.size), 0) as size
		FROM packages p
		JOIN versions v ON v.package_purl = p.purl
		JOIN artifacts a ON a.version_purl = v.purl
		WHERE p.ecosystem = 'oci' AND a.storage_path IS NOT NULL AND a.fetched_at IS NOT NULL
		GROUP BY p.purl, p.ecosystem, p.name
		ORDER BY cached_at DESC
		LIMIT ?
	`), limit)
	if err != nil {
		return nil, err
	}
	images := make([]RecentPackage, len(rows))
	for i, row := range rows {
		images[i] = RecentPackage{
			Ecosystem: row.Ecosystem, Name: row.Name, Version: row.Tag.String,
			CachedAt: row.CachedAt.Time, Size: row.Size,
		}
	}
	return images, nil
}

// AggregateTime scans a timestamp out of an aggregate such as MAX. SQLite
// loses the column type there and returns the stored text, where lib/pq
// returns a time.Time.
type AggregateTime struct {
	sql.NullTime
}

var aggregateTimeLayouts = []string{
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05.999999999-07:00",
	time.RFC3339Nano,
}

// Scan leaves t invalid for text in no known layout, so one odd row does
// not fail the whole query.
func (t *AggregateTime) Scan(src any) error {
	var text string
	switch v := src.(type) {
	case string:
		text = v
	case []byte:
		text = string(v)
	default:
		return t.NullTime.Scan(src)
	}
	t.NullTime = sql.NullTime{}
	for _, layout := range aggregateTimeLayouts {
		if parsed, err := time.Parse(layout, text); err == nil {
			t.NullTime = sql.NullTime{Time: parsed, Valid: true}
			break
		}
	}
	return nil
}

type SearchResult struct {
	Ecosystem     string         `db:"ecosystem"`
	Name          string         `db:"name"`
	LatestVersion sql.NullString `db:"latest_version"`
	License       sql.NullString `db:"license"`
	Hits          int64          `db:"hits"`
	Size          int64          `db:"size"`
	CachedAt      AggregateTime  `db:"cached_at"`
}

func (db *DB) SearchPackages(query string, ecosystem string, limit int, offset int) ([]SearchResult, error) {
	// Check if artifacts table exists
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return nil, err
	}
	if !hasArtifacts {
		return nil, nil
	}

	var results []SearchResult
	searchPattern := nameSearchPattern(query)

	var sqlQuery string
	var args []any

	if ecosystem != "" {
		condition, ecosystemArgs := ecosystemFilter(ecosystem)
		sqlQuery = db.Rebind(`
			SELECT p.ecosystem, p.name, p.latest_version, p.license,
			       COALESCE(SUM(a.hit_count), 0) as hits,
			       COALESCE(SUM(a.size), 0) as size,
			       MAX(a.fetched_at) as cached_at
			FROM packages p
			LEFT JOIN versions v ON v.package_purl = p.purl
			LEFT JOIN artifacts a ON a.version_purl = v.purl
			WHERE ` + nameSearchCondition + ` AND ` + condition + ` AND a.storage_path IS NOT NULL
			GROUP BY p.purl, p.ecosystem, p.name, p.latest_version, p.license
			ORDER BY hits DESC
			LIMIT ? OFFSET ?
		`)
		args = append(append([]any{searchPattern}, ecosystemArgs...), limit, offset)
	} else {
		sqlQuery = db.Rebind(`
			SELECT p.ecosystem, p.name, p.latest_version, p.license,
			       COALESCE(SUM(a.hit_count), 0) as hits,
			       COALESCE(SUM(a.size), 0) as size,
			       MAX(a.fetched_at) as cached_at
			FROM packages p
			LEFT JOIN versions v ON v.package_purl = p.purl
			LEFT JOIN artifacts a ON a.version_purl = v.purl
			WHERE ` + nameSearchCondition + ` AND a.storage_path IS NOT NULL
			GROUP BY p.purl, p.ecosystem, p.name, p.latest_version, p.license
			ORDER BY hits DESC
			LIMIT ? OFFSET ?
		`)
		args = []any{searchPattern, limit, offset}
	}

	err = db.Select(&results, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	return results, nil
}

// nameSearchCondition matches package names containing a search pattern
// from nameSearchPattern, ignoring case on SQLite and Postgres alike.
const nameSearchCondition = `LOWER(p.name) LIKE LOWER(?) ESCAPE '!'`

// nameSearchPattern is the LIKE pattern for names containing query. A %
// in query is matched literally, but _ stays a single-character wildcard
// so typing_extensions still finds typing-extensions.
func nameSearchPattern(query string) string {
	escaped := strings.NewReplacer("!", "!!", "%", "!%").Replace(query)
	return "%" + escaped + "%"
}

func (db *DB) CountSearchResults(query string, ecosystem string) (int64, error) {
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return 0, err
	}
	if !hasArtifacts {
		return 0, nil
	}

	searchPattern := nameSearchPattern(query)
	var sqlQuery string
	var args []any

	if ecosystem != "" {
		condition, ecosystemArgs := ecosystemFilter(ecosystem)
		sqlQuery = db.Rebind(`
			SELECT COUNT(DISTINCT p.purl)
			FROM packages p
			LEFT JOIN versions v ON v.package_purl = p.purl
			LEFT JOIN artifacts a ON a.version_purl = v.purl
			WHERE ` + nameSearchCondition + ` AND ` + condition + ` AND a.storage_path IS NOT NULL
		`)
		args = append([]any{searchPattern}, ecosystemArgs...)
	} else {
		sqlQuery = db.Rebind(`
			SELECT COUNT(DISTINCT p.purl)
			FROM packages p
			LEFT JOIN versions v ON v.package_purl = p.purl
			LEFT JOIN artifacts a ON a.version_purl = v.purl
			WHERE ` + nameSearchCondition + ` AND a.storage_path IS NOT NULL
		`)
		args = []any{searchPattern}
	}

	var count int64
	err = db.Get(&count, sqlQuery, args...)
	return count, err
}

// Vulnerability queries

func (db *DB) GetVulnerabilitiesForPackage(ecosystem, name string) ([]Vulnerability, error) {
	var vulns []Vulnerability
	query := db.Rebind(`
		SELECT id, vuln_id, ecosystem, package_name, severity, summary,
		       fixed_version, cvss_score, "references", fetched_at, created_at, updated_at
		FROM vulnerabilities
		WHERE ecosystem = ? AND package_name = ?
		ORDER BY cvss_score DESC NULLS LAST
	`)
	err := db.Select(&vulns, query, ecosystem, name)
	if err != nil {
		return nil, err
	}
	return vulns, nil
}

func (db *DB) UpsertVulnerability(v *Vulnerability) error {
	now := time.Now()
	var query string

	if db.dialect == DialectPostgres {
		query = `
			INSERT INTO vulnerabilities (vuln_id, ecosystem, package_name, severity, summary,
			                             fixed_version, cvss_score, "references", fetched_at,
			                             created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT(vuln_id, ecosystem, package_name) DO UPDATE SET
				severity = EXCLUDED.severity,
				summary = EXCLUDED.summary,
				fixed_version = EXCLUDED.fixed_version,
				cvss_score = EXCLUDED.cvss_score,
				"references" = EXCLUDED."references",
				fetched_at = EXCLUDED.fetched_at,
				updated_at = EXCLUDED.updated_at
		`
	} else {
		query = `
			INSERT INTO vulnerabilities (vuln_id, ecosystem, package_name, severity, summary,
			                             fixed_version, cvss_score, "references", fetched_at,
			                             created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(vuln_id, ecosystem, package_name) DO UPDATE SET
				severity = excluded.severity,
				summary = excluded.summary,
				fixed_version = excluded.fixed_version,
				cvss_score = excluded.cvss_score,
				"references" = excluded."references",
				fetched_at = excluded.fetched_at,
				updated_at = excluded.updated_at
		`
	}

	_, err := db.Exec(query,
		v.VulnID, v.Ecosystem, v.PackageName, v.Severity, v.Summary,
		v.FixedVersion, v.CVSSScore, v.References, v.FetchedAt, now, now,
	)
	if err != nil {
		return fmt.Errorf("upserting vulnerability: %w", err)
	}
	return nil
}

func (db *DB) DeleteVulnerabilitiesForPackage(ecosystem, name string) error {
	query := db.Rebind(`DELETE FROM vulnerabilities WHERE ecosystem = ? AND package_name = ?`)
	_, err := db.Exec(query, ecosystem, name)
	return err
}

func (db *DB) GetVulnsSyncedAt(ecosystem, name string) (time.Time, error) {
	var syncedAt sql.NullTime
	query := db.Rebind(`SELECT vulns_synced_at FROM packages WHERE ecosystem = ? AND name = ?`)
	err := db.Get(&syncedAt, query, ecosystem, name)
	if err == sql.ErrNoRows || !syncedAt.Valid {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return syncedAt.Time, nil
}

func (db *DB) SetVulnsSyncedAt(ecosystem, name string) error {
	now := time.Now()
	query := db.Rebind(`UPDATE packages SET vulns_synced_at = ?, updated_at = ? WHERE ecosystem = ? AND name = ?`)
	_, err := db.Exec(query, now, now, ecosystem, name)
	return err
}

func (db *DB) GetPackagesNeedingVulnSync(limit int, minAge time.Duration) ([]Package, error) {
	cutoff := time.Now().Add(-minAge)
	var packages []Package
	query := db.Rebind(`
		SELECT id, purl, ecosystem, name, latest_version, license,
		       description, homepage, repository_url, registry_url,
		       supplier_name, supplier_type, source, enriched_at,
		       vulns_synced_at, created_at, updated_at
		FROM packages
		WHERE vulns_synced_at IS NULL OR vulns_synced_at < ?
		ORDER BY vulns_synced_at ASC NULLS FIRST
		LIMIT ?
	`)
	err := db.Select(&packages, query, cutoff, limit)
	if err != nil {
		return nil, err
	}
	return packages, nil
}

func (db *DB) GetVulnCountForPackage(ecosystem, name string) (int64, error) {
	var count int64
	query := db.Rebind(`SELECT COUNT(*) FROM vulnerabilities WHERE ecosystem = ? AND package_name = ?`)
	err := db.Get(&count, query, ecosystem, name)
	return count, err
}

// Enrichment stats

type EnrichmentStats struct {
	TotalPackages        int64
	EnrichedPackages     int64
	VulnSyncedPackages   int64
	TotalVulnerabilities int64
	CriticalVulns        int64
	HighVulns            int64
	MediumVulns          int64
	LowVulns             int64
}

func (db *DB) GetEnrichmentStats() (*EnrichmentStats, error) {
	stats := &EnrichmentStats{}

	if err := db.Get(&stats.TotalPackages, `SELECT COUNT(*) FROM packages`); err != nil {
		return nil, err
	}

	if err := db.Get(&stats.EnrichedPackages, `SELECT COUNT(*) FROM packages WHERE enriched_at IS NOT NULL`); err != nil {
		return nil, err
	}

	if err := db.Get(&stats.VulnSyncedPackages, `SELECT COUNT(*) FROM packages WHERE vulns_synced_at IS NOT NULL`); err != nil {
		return nil, err
	}

	// Check if vulnerabilities table exists
	hasVulns, err := db.HasTable("vulnerabilities")
	if err != nil {
		return nil, err
	}

	if hasVulns {
		if err := db.Get(&stats.TotalVulnerabilities, `SELECT COUNT(*) FROM vulnerabilities`); err != nil {
			return nil, err
		}

		if err := db.Get(&stats.CriticalVulns, `SELECT COUNT(*) FROM vulnerabilities WHERE severity = 'critical'`); err != nil {
			return nil, err
		}
		if err := db.Get(&stats.HighVulns, `SELECT COUNT(*) FROM vulnerabilities WHERE severity = 'high'`); err != nil {
			return nil, err
		}
		if err := db.Get(&stats.MediumVulns, `SELECT COUNT(*) FROM vulnerabilities WHERE severity = 'medium'`); err != nil {
			return nil, err
		}
		if err := db.Get(&stats.LowVulns, `SELECT COUNT(*) FROM vulnerabilities WHERE severity = 'low'`); err != nil {
			return nil, err
		}
	}

	return stats, nil
}

type PackageListItem struct {
	Ecosystem     string         `db:"ecosystem"`
	Name          string         `db:"name"`
	LatestVersion sql.NullString `db:"latest_version"`
	License       sql.NullString `db:"license"`
	Hits          int64          `db:"hits"`
	Size          int64          `db:"size"`
	CachedAt      AggregateTime  `db:"cached_at"`
	VulnCount     int64          `db:"vuln_count"`
}

func (db *DB) ListCachedPackages(ecosystem string, sortBy string, limit int, offset int) ([]PackageListItem, error) {
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return nil, err
	}
	if !hasArtifacts {
		return nil, nil
	}

	hasVulns, err := db.HasTable("vulnerabilities")
	if err != nil {
		return nil, err
	}

	vulnJoin := ""
	vulnSelect := "0 as vuln_count"
	if hasVulns {
		vulnJoin = "LEFT JOIN (SELECT ecosystem, package_name, COUNT(*) as vuln_count FROM vulnerabilities GROUP BY ecosystem, package_name) v ON v.ecosystem = p.ecosystem AND v.package_name = p.name"
		vulnSelect = "COALESCE(v.vuln_count, 0) as vuln_count"
	}

	orderClause := "ORDER BY hits DESC"
	switch sortBy {
	case "name":
		orderClause = "ORDER BY p.name ASC"
	case "size":
		orderClause = "ORDER BY size DESC"
	case "cached_at":
		orderClause = "ORDER BY cached_at DESC"
	case "ecosystem":
		orderClause = "ORDER BY p.ecosystem ASC, p.name ASC"
	case "vulns":
		orderClause = "ORDER BY vuln_count DESC, p.name ASC"
	}

	whereClause := "WHERE a.storage_path IS NOT NULL"
	args := []any{}
	if ecosystem != "" {
		condition, ecosystemArgs := ecosystemFilter(ecosystem)
		whereClause += " AND " + condition
		args = append(args, ecosystemArgs...)
	}

	groupByClause := "GROUP BY p.purl, p.ecosystem, p.name, p.latest_version, p.license"
	if hasVulns {
		groupByClause += ", v.vuln_count"
	}

	query := fmt.Sprintf(`
		SELECT p.ecosystem, p.name, p.latest_version, p.license,
		       COALESCE(SUM(a.hit_count), 0) as hits,
		       COALESCE(SUM(a.size), 0) as size,
		       MAX(a.fetched_at) as cached_at,
		       %s
		FROM packages p
		JOIN versions v2 ON v2.package_purl = p.purl
		JOIN artifacts a ON a.version_purl = v2.purl
		%s
		%s
		%s
		%s
		LIMIT ? OFFSET ?
	`, vulnSelect, vulnJoin, whereClause, groupByClause, orderClause)

	args = append(args, limit, offset)
	query = db.Rebind(query)

	var packages []PackageListItem
	err = db.Select(&packages, query, args...)
	if err != nil {
		return nil, err
	}
	return packages, nil
}

// CountCachedPackagesByEcosystem counts packages with at least one stored artifact.
func (db *DB) CountCachedPackagesByEcosystem() (map[string]int64, error) {
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int64)
	if !hasArtifacts {
		return counts, nil
	}

	rows, err := db.Query(`
		SELECT p.ecosystem, COUNT(DISTINCT p.purl)
		FROM packages p
		JOIN versions v ON v.package_purl = p.purl
		JOIN artifacts a ON a.version_purl = v.purl
		WHERE a.storage_path IS NOT NULL
		GROUP BY p.ecosystem
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var ecosystem string
		var count int64
		if err := rows.Scan(&ecosystem, &count); err != nil {
			return nil, err
		}
		counts[ecosystem] = count
	}
	return counts, rows.Err()
}

func (db *DB) CountCachedPackages(ecosystem string) (int64, error) {
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return 0, err
	}
	if !hasArtifacts {
		return 0, nil
	}

	whereClause := "WHERE a.storage_path IS NOT NULL"
	args := []any{}
	if ecosystem != "" {
		condition, ecosystemArgs := ecosystemFilter(ecosystem)
		whereClause += " AND " + condition
		args = append(args, ecosystemArgs...)
	}

	query := fmt.Sprintf(`
		SELECT COUNT(DISTINCT p.purl)
		FROM packages p
		JOIN versions v ON v.package_purl = p.purl
		JOIN artifacts a ON a.version_purl = v.purl
		%s
	`, whereClause)

	query = db.Rebind(query)

	var count int64
	err = db.Get(&count, query, args...)
	return count, err
}

// Metadata cache queries

// MetadataCacheStats is one ecosystem's share of the metadata cache.
type MetadataCacheStats struct {
	Ecosystem string
	Entries   int64
	Size      int64
}

// GetMetadataCacheStats returns the number and total size of cached metadata
// documents per ecosystem, largest first. Ecosystem names are normalized so
// aliases such as "gem" and "rubygems" share one row. Rows written before
// sizes were recorded count as entries with no size.
func (db *DB) GetMetadataCacheStats() ([]MetadataCacheStats, error) {
	hasTable, err := db.HasTable("metadata_cache")
	if err != nil || !hasTable {
		return nil, err
	}

	rows, err := db.Query(`SELECT ecosystem, COUNT(*), COALESCE(SUM(size), 0) FROM metadata_cache GROUP BY ecosystem`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	byEcosystem := make(map[string]*MetadataCacheStats)
	for rows.Next() {
		var ecosystem string
		var entries, size int64
		if err := rows.Scan(&ecosystem, &entries, &size); err != nil {
			return nil, err
		}
		key := purl.NormalizeEcosystem(ecosystem)
		row, ok := byEcosystem[key]
		if !ok {
			row = &MetadataCacheStats{Ecosystem: key}
			byEcosystem[key] = row
		}
		row.Entries += entries
		row.Size += size
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	stats := make([]MetadataCacheStats, 0, len(byEcosystem))
	for _, row := range byEcosystem {
		stats = append(stats, *row)
	}
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].Size != stats[j].Size {
			return stats[i].Size > stats[j].Size
		}
		return stats[i].Ecosystem < stats[j].Ecosystem
	})
	return stats, nil
}

func (db *DB) GetMetadataCache(ecosystem, name string) (*MetadataCacheEntry, error) {
	var entry MetadataCacheEntry
	query := db.Rebind(`SELECT ` + metadataCacheColumns + ` FROM metadata_cache WHERE ecosystem = ? AND name = ?`)
	err := db.Get(&entry, query, ecosystem, name)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// MetadataCacheWithPrefix returns the metadata cache rows of ecosystem
// whose names start with prefix, ordered by name.
func (db *DB) MetadataCacheWithPrefix(ecosystem, prefix string) ([]MetadataCacheEntry, error) {
	pattern := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(prefix) + "%"
	var entries []MetadataCacheEntry
	err := db.Select(&entries, db.Rebind(`SELECT `+metadataCacheColumns+` FROM metadata_cache
		WHERE ecosystem = ? AND name LIKE ? ESCAPE '!' ORDER BY name`), ecosystem, pattern)
	if err != nil {
		return nil, err
	}
	// SQLite's LIKE ignores the case of ASCII letters.
	return slices.DeleteFunc(entries, func(e MetadataCacheEntry) bool {
		return !strings.HasPrefix(e.Name, prefix)
	}), nil
}

// MetadataDocument names a cached metadata document and where it was
// fetched from.
type MetadataDocument struct {
	Name        string `db:"name"`
	UpstreamURL string `db:"upstream_url"`
}

// RecentMetadataDocuments returns the documents of an ecosystem cached or
// served since cutoff whose upstream URL was recorded.
func (db *DB) RecentMetadataDocuments(ecosystem string, cutoff time.Time) ([]MetadataDocument, error) {
	var docs []MetadataDocument
	err := db.Select(&docs, db.Rebind(`
		SELECT name, upstream_url FROM metadata_cache
		WHERE ecosystem = ? AND upstream_url IS NOT NULL
		  AND COALESCE(last_accessed_at, updated_at) >= ?
		ORDER BY upstream_url, name
	`), ecosystem, cutoff.UTC())
	return docs, err
}

// metadataCacheColumns are the columns of a metadata cache row, in the
// order MetadataCacheEntry scans them.
const metadataCacheColumns = `id, ecosystem, name, storage_path, etag, link, content_type, content_encoding,
		       content_digest, upstream_url, size, last_modified, fetched_at, last_accessed_at, created_at, updated_at`

// ConfirmMetadataCache records that upstream confirmed the cached document
// for ecosystem and name as current, as an upstream 304 does, provided the
// row still records digest. It moves fetched_at on to fetchedAt, records
// upstreamURL when the row has no URL yet, and marks the document served
// now, all in one statement, and returns the row as it then is. It returns
// nil when the row no longer records digest: a concurrent fetch has replaced
// the document, and the caller's copy is stale. The stored bytes are left
// as they are.
func (db *DB) ConfirmMetadataCache(ecosystem, name, digest, upstreamURL string, fetchedAt time.Time) (*MetadataCacheEntry, error) {
	now := time.Now()
	var entry MetadataCacheEntry
	// fetched_at and last_accessed_at are stored in UTC, as in
	// UpsertMetadataCache and RecordMetadataHit; the access time only moves
	// forward, as a hit's does. The statement writes, so it runs on the
	// writer rather than the reader pool Get uses.
	err := db.DB.Get(&entry, db.Rebind(`
		UPDATE metadata_cache
		SET fetched_at = ?, updated_at = ?,
		    upstream_url = COALESCE(upstream_url, ?),
		    last_accessed_at = CASE WHEN last_accessed_at IS NULL OR last_accessed_at < ? THEN ? ELSE last_accessed_at END
		WHERE ecosystem = ? AND name = ? AND content_digest = ?
		RETURNING `+metadataCacheColumns),
		fetchedAt.UTC(), now, sql.NullString{String: upstreamURL, Valid: upstreamURL != ""},
		now.UTC(), now.UTC(), ecosystem, name, digest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// MoveMetadataCache points the metadata cache row for ecosystem and name at
// to, provided it is still at from and records digest, and reports whether
// it did. The caller has copied the document from from to to.
func (db *DB) MoveMetadataCache(ecosystem, name, from, to, digest string) (bool, error) {
	res, err := db.Exec(db.Rebind(`
		UPDATE metadata_cache SET storage_path = ?, updated_at = ?
		WHERE ecosystem = ? AND name = ? AND storage_path = ? AND content_digest = ?
	`), to, time.Now(), ecosystem, name, from, digest)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ForgetMetadataDocument points the metadata cache row for ecosystem and name
// at to, provided it is still at from, and clears what described the document
// at from: its digest, validators and fetch time. The row stays, so the next
// lookup fetches the document again rather than serving or revalidating it.
func (db *DB) ForgetMetadataDocument(ecosystem, name, from, to string) error {
	_, err := db.Exec(db.Rebind(`
		UPDATE metadata_cache
		SET storage_path = ?, content_digest = NULL, etag = NULL, last_modified = NULL,
		    fetched_at = NULL, updated_at = ?
		WHERE ecosystem = ? AND name = ? AND storage_path = ?
	`), to, time.Now(), ecosystem, name, from)
	return err
}

// expireMetadataBatch is how many names one ExpireMetadataCache statement
// covers, well below the bind parameter limits of SQLite and Postgres.
const expireMetadataBatch = 500

// ExpireMetadataCache clears fetched_at on the metadata cache rows for
// ecosystem and names that were fetched before cutoff, and returns the names
// of the rows it changed. The rows keep their documents and validators, so
// the next lookup of each revalidates it upstream instead of serving it as
// fresh. It is for an upstream that reports which documents changed.
func (db *DB) ExpireMetadataCache(ecosystem string, names []string, cutoff time.Time) ([]string, error) {
	var expired []string
	for batch := range slices.Chunk(names, expireMetadataBatch) {
		args := []any{time.Now(), ecosystem, cutoff.UTC()}
		for _, name := range batch {
			args = append(args, name)
		}
		var got []string
		err := db.DB.Select(&got, db.Rebind(`
			UPDATE metadata_cache SET fetched_at = NULL, updated_at = ?
			WHERE ecosystem = ? AND fetched_at < ?
			  AND name IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(batch)), ", ")+`)
			RETURNING name
		`), args...)
		if err != nil {
			return expired, err
		}
		expired = append(expired, got...)
	}
	return expired, nil
}

// ExpireMetadataEntry is ExpireMetadataCache for the one row of ecosystem
// and name, whenever it was fetched.
func (db *DB) ExpireMetadataEntry(ecosystem, name string) error {
	_, err := db.ExpireMetadataCache(ecosystem, []string{name}, time.Now())
	return err
}

// ExpireAllMetadataCache is ExpireMetadataCache for every row of ecosystem,
// except those of packages routed to another registry (named "routes/..."),
// for an upstream that can't say which of its documents changed.
func (db *DB) ExpireAllMetadataCache(ecosystem string, cutoff time.Time) ([]string, error) {
	var expired []string
	err := db.DB.Select(&expired, db.Rebind(`
		UPDATE metadata_cache SET fetched_at = NULL, updated_at = ?
		WHERE ecosystem = ? AND fetched_at < ? AND name NOT LIKE 'routes/%'
		RETURNING name
	`), time.Now(), ecosystem, cutoff.UTC())
	return expired, err
}

// UpsertMetadataCache writes entry and marks it accessed now, since a
// document is stored because a request asked for it.
func (db *DB) UpsertMetadataCache(entry *MetadataCacheEntry) error {
	now := time.Now()
	// fetched_at is a TIMESTAMP without zone on Postgres, and lib/pq reads it
	// back labelled UTC, so it has to be stored in UTC. last_modified already
	// is, since it comes from an HTTP date.
	fetchedAt := entry.FetchedAt
	if fetchedAt.Valid {
		fetchedAt.Time = fetchedAt.Time.UTC()
	}
	var query string

	if db.dialect == DialectPostgres {
		query = `
			INSERT INTO metadata_cache (ecosystem, name, storage_path, etag, link, content_type, content_encoding,
			                            content_digest, upstream_url, size, last_modified, fetched_at, last_accessed_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			ON CONFLICT(ecosystem, name) DO UPDATE SET
				storage_path = EXCLUDED.storage_path,
				etag = EXCLUDED.etag,
				link = EXCLUDED.link,
				content_type = EXCLUDED.content_type,
				content_encoding = EXCLUDED.content_encoding,
				content_digest = EXCLUDED.content_digest,
				upstream_url = COALESCE(EXCLUDED.upstream_url, metadata_cache.upstream_url),
				size = EXCLUDED.size,
				last_modified = EXCLUDED.last_modified,
				fetched_at = EXCLUDED.fetched_at,
				last_accessed_at = EXCLUDED.last_accessed_at,
				updated_at = EXCLUDED.updated_at
		`
	} else {
		query = `
			INSERT INTO metadata_cache (ecosystem, name, storage_path, etag, link, content_type, content_encoding,
			                            content_digest, upstream_url, size, last_modified, fetched_at, last_accessed_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(ecosystem, name) DO UPDATE SET
				storage_path = excluded.storage_path,
				etag = excluded.etag,
				link = excluded.link,
				content_type = excluded.content_type,
				content_encoding = excluded.content_encoding,
				content_digest = excluded.content_digest,
				upstream_url = COALESCE(excluded.upstream_url, metadata_cache.upstream_url),
				size = excluded.size,
				last_modified = excluded.last_modified,
				fetched_at = excluded.fetched_at,
				last_accessed_at = excluded.last_accessed_at,
				updated_at = excluded.updated_at
		`
	}

	_, err := db.Exec(query,
		entry.Ecosystem, entry.Name, entry.StoragePath, entry.ETag, entry.Link,
		entry.ContentType, entry.ContentEncoding, entry.ContentDigest, entry.UpstreamURL, entry.Size, entry.LastModified, fetchedAt, now.UTC(), now, now,
	)
	if err != nil {
		return fmt.Errorf("upserting metadata cache: %w", err)
	}
	return nil
}

// Analytics queries

// EcosystemStats aggregates cache and download activity for one ecosystem.
//
// DownloadedBytes is the accumulated download volume: every cache hit on an
// artifact served its full size, so the sum of hit_count * size is the number
// of bytes the proxy has handed to clients from cache for this ecosystem.
type EcosystemStats struct {
	Ecosystem       string `db:"ecosystem"`
	Packages        int64  `db:"packages"`
	Versions        int64  `db:"versions"`
	Artifacts       int64  `db:"artifacts"`
	CacheSize       int64  `db:"cache_size"`
	Downloads       int64  `db:"downloads"`
	DownloadedBytes int64  `db:"downloaded_bytes"`
}

// GetEcosystemStats returns per-ecosystem cache and download totals, ordered by
// accumulated download volume descending. Ecosystems with rows in packages but
// nothing cached are included with zeroed artifact counters.
//
// Artifacts evicted from the cache no longer contribute: eviction clears the
// size column, so their historical hits drop out of the accumulated total.
func (db *DB) GetEcosystemStats() ([]EcosystemStats, error) {
	byEcosystem := make(map[string]*EcosystemStats)

	get := func(ecosystem string) *EcosystemStats {
		if s, ok := byEcosystem[ecosystem]; ok {
			return s
		}
		s := &EcosystemStats{Ecosystem: ecosystem}
		byEcosystem[ecosystem] = s
		return s
	}

	if err := db.eachCount(`SELECT ecosystem, COUNT(*) FROM packages GROUP BY ecosystem`,
		func(ecosystem string, n int64) { get(ecosystem).Packages = n }); err != nil {
		return nil, err
	}

	// Left joined for the same reason as artifacts below: a version whose
	// package row is missing would otherwise vanish here while still counting
	// in GetCacheStats' COUNT(*), leaving the two unable to reconcile. Such
	// versions are mostly publish times cooldown stored for versions nobody
	// downloaded, so they count under the type of their package PURL, and
	// only a PURL that can't be parsed is unattributed.
	if err := db.eachCount(`
		SELECT COALESCE(p.ecosystem, '`+orphanVersionPrefix+`' || v.package_purl), COUNT(*)
		FROM versions v
		LEFT JOIN packages p ON p.purl = v.package_purl
		GROUP BY COALESCE(p.ecosystem, '`+orphanVersionPrefix+`' || v.package_purl)
	`, func(key string, n int64) { get(versionEcosystem(key)).Versions += n }); err != nil {
		return nil, err
	}

	// The artifacts table is proxy-specific: a database inherited from
	// git-pkgs carries packages and versions without it.
	hasArtifacts, err := db.HasTable("artifacts")
	if err != nil {
		return nil, err
	}
	if hasArtifacts {
		if err := db.eachArtifactStat(get); err != nil {
			return nil, err
		}
	}

	stats := make([]EcosystemStats, 0, len(byEcosystem))
	for _, s := range byEcosystem {
		stats = append(stats, *s)
	}
	stats = mergeAliasedEcosystems(stats)
	sortEcosystemStats(stats)
	return stats, nil
}

// mergeAliasedEcosystems combines rows whose ecosystem names normalize to the
// same canonical name. The proxy writes "gem" and git-pkgs writes "rubygems",
// so a database that has seen both carries two rows for one ecosystem; left
// split they would render as two table rows and two chart slices, each with
// half the real share.
//
// The surviving row keeps the raw spelling of whichever input held the most
// cached bytes, because that string is what the UI filters and links by: the
// packages table stores the raw value, so substituting the canonical name would
// produce links that match nothing. That comparison is against each input's own
// size, not the running total, which would otherwise let the first spelling win
// simply by being merged into first.
func mergeAliasedEcosystems(stats []EcosystemStats) []EcosystemStats {
	merged := make(map[string]*EcosystemStats, len(stats))
	largest := make(map[string]int64, len(stats))
	order := make([]string, 0, len(stats))

	for i := range stats {
		key := purl.NormalizeEcosystem(stats[i].Ecosystem)
		into, ok := merged[key]
		if !ok {
			row := stats[i]
			merged[key] = &row
			largest[key] = stats[i].CacheSize
			order = append(order, key)
			continue
		}

		// The name tiebreak matters: GetEcosystemStats builds its input by
		// ranging a map, so without it two spellings of equal size would swap
		// between refreshes and flip the row's badge and filter link.
		if stats[i].CacheSize > largest[key] ||
			(stats[i].CacheSize == largest[key] && stats[i].Ecosystem < into.Ecosystem) {
			largest[key] = stats[i].CacheSize
			into.Ecosystem = stats[i].Ecosystem
		}
		into.Packages += stats[i].Packages
		into.Versions += stats[i].Versions
		into.Artifacts += stats[i].Artifacts
		into.CacheSize += stats[i].CacheSize
		into.Downloads += stats[i].Downloads
		into.DownloadedBytes += stats[i].DownloadedBytes
	}

	out := make([]EcosystemStats, 0, len(order))
	for _, key := range order {
		out = append(out, *merged[key])
	}
	return out
}

// unattributedEcosystem collects cached artifacts whose version or package row
// is missing. Nothing enforces that link at the schema level, so an inner join
// would silently drop such rows and leave the per-ecosystem totals short of
// GetTotalCacheSize — two numbers that sit side by side in the UI and in
// Grafana. Bucketing them keeps the two reconcilable.
const unattributedEcosystem = "unattributed"

// orphanVersionPrefix marks the package PURL of a version without a package
// row in GetEcosystemStats. No ecosystem name starts with it.
const orphanVersionPrefix = "~"

// versionEcosystem returns the ecosystem a GetEcosystemStats version count
// is for: the package row's, or the type of the package PURL of a version
// without one. The ecosystems that store publish times are named like their
// PURL types.
func versionEcosystem(key string) string {
	packagePURL, orphan := strings.CutPrefix(key, orphanVersionPrefix)
	if !orphan {
		return key
	}
	p, err := purl.Parse(packagePURL)
	if err != nil {
		return unattributedEcosystem
	}
	return p.Type
}

func (db *DB) eachArtifactStat(get func(string) *EcosystemStats) error {
	rows, err := db.Query(`
		SELECT COALESCE(p.ecosystem, '` + unattributedEcosystem + `'),
		       COUNT(*),
		       COALESCE(SUM(a.size), 0),
		       COALESCE(SUM(a.hit_count), 0),
		       COALESCE(SUM(a.hit_count * a.size), 0)
		FROM artifacts a
		LEFT JOIN versions v ON v.purl = a.version_purl
		LEFT JOIN packages p ON p.purl = v.package_purl
		WHERE a.storage_path IS NOT NULL
		GROUP BY COALESCE(p.ecosystem, '` + unattributedEcosystem + `')
	`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var ecosystem string
		var artifacts, cacheSize, downloads, downloadedBytes int64
		if err := rows.Scan(&ecosystem, &artifacts, &cacheSize, &downloads, &downloadedBytes); err != nil {
			return err
		}
		s := get(ecosystem)
		s.Artifacts = artifacts
		s.CacheSize = cacheSize
		s.Downloads = downloads
		s.DownloadedBytes = downloadedBytes
	}
	return rows.Err()
}

// eachCount runs a two-column "group by" query and hands each (key, count) pair to fn.
func (db *DB) eachCount(query string, fn func(key string, n int64)) error {
	rows, err := db.Query(query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var key string
		var n int64
		if err := rows.Scan(&key, &n); err != nil {
			return err
		}
		fn(key, n)
	}
	return rows.Err()
}

// sortEcosystemStats orders by accumulated download volume, then by cache size,
// then by name, so that ecosystems with no traffic yet still sort predictably.
func sortEcosystemStats(stats []EcosystemStats) {
	sort.Slice(stats, func(i, j int) bool {
		a, b := stats[i], stats[j]
		switch {
		case a.DownloadedBytes != b.DownloadedBytes:
			return a.DownloadedBytes > b.DownloadedBytes
		case a.CacheSize != b.CacheSize:
			return a.CacheSize > b.CacheSize
		default:
			return a.Ecosystem < b.Ecosystem
		}
	})
}
