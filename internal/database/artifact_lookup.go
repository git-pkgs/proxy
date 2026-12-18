package database

import (
	"database/sql"
	"errors"

	"github.com/git-pkgs/artifacts"
	"github.com/opencontainers/go-digest"
)

// FoundArtifact is what FindArtifact knows about an artifact.
type FoundArtifact struct {
	// Record is the artifact's record, or nil when it has none.
	Record *Artifact
	// Cached holds what serving the artifact from the cache takes. It is
	// nil unless Record points at a fetched object and its version belongs
	// to the package FindArtifact was asked about.
	Cached *CachedArtifact
}

// foundArtifactRow is an artifact record with the columns of its version
// and package that serving it from the cache takes. Ecosystem is null when
// the version isn't the asked package's.
type foundArtifactRow struct {
	Artifact
	Ecosystem sql.NullString `db:"ecosystem"`
	Integrity sql.NullString `db:"integrity"`
}

// FindArtifact looks up the artifact cached for packagePURL under
// versionPURL and filename in one query. It returns the record whether or
// not its object is cached, so a caller that misses the cache can tell a
// pushed artifact or an earlier fetch from no record at all without asking
// again. The result is never nil when the error is.
//
// Cached is built without validation: a malformed hash or integrity value
// is left to the caller, which discards the record and fetches the artifact
// again rather than failing the request.
func (db *DB) FindArtifact(packagePURL, versionPURL, filename string) (*FoundArtifact, error) {
	var row foundArtifactRow
	query := db.Rebind(`
		SELECT artifacts.id, artifacts.version_purl, artifacts.filename, artifacts.upstream_url,
		       artifacts.storage_path, artifacts.content_hash, artifacts.size, artifacts.content_type,
		       artifacts.fetched_at, artifacts.hit_count, artifacts.last_accessed_at,
		       artifacts.created_at, artifacts.updated_at, artifacts.source,
		       packages.ecosystem, versions.integrity
		FROM artifacts
		LEFT JOIN versions ON versions.purl = artifacts.version_purl
		LEFT JOIN packages ON packages.purl = versions.package_purl AND packages.purl = ?
		WHERE artifacts.version_purl = ? AND artifacts.filename = ?
	`)
	err := db.Get(&row, query, packagePURL, versionPURL, filename)
	if errors.Is(err, sql.ErrNoRows) {
		return &FoundArtifact{}, nil
	}
	if err != nil {
		return nil, err
	}
	found := &FoundArtifact{Record: &row.Artifact}
	if row.Ecosystem.Valid && row.IsCached() {
		found.Cached = &CachedArtifact{
			Ecosystem:   row.Ecosystem.String,
			StoragePath: row.StoragePath.String,
			Integrity:   row.Integrity,
			Artifact: artifacts.Artifact{
				PURL:      versionPURL,
				Digest:    digest.Digest("sha256:" + row.ContentHash.String),
				Size:      row.Size.Int64,
				Filename:  filename,
				MediaType: row.ContentType.String,
			},
		}
	}
	return found, nil
}
