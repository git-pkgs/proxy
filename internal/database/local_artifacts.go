package database

import (
	"database/sql"
	"fmt"
	"time"
)

// LocalArtifact is a pushed artifact with the integrity of its version.
type LocalArtifact struct {
	Artifact
	Integrity sql.NullString `db:"integrity"`
}

// GetLocalArtifacts returns the artifacts pushed to the proxy for a package,
// ordered by version and filename.
func (db *DB) GetLocalArtifacts(packagePURL string) ([]LocalArtifact, error) {
	var artifacts []LocalArtifact
	query := db.Rebind(`
		SELECT a.id, a.version_purl, a.filename, a.upstream_url, a.storage_path, a.content_hash,
		       a.size, a.content_type, a.fetched_at, a.hit_count, a.last_accessed_at,
		       a.created_at, a.updated_at, a.source, a.manifest, v.integrity
		FROM artifacts a
		JOIN versions v ON v.purl = a.version_purl
		WHERE v.package_purl = ? AND a.source = 'local'
		ORDER BY a.version_purl, a.filename
	`)
	if err := db.Select(&artifacts, query, packagePURL); err != nil {
		return nil, err
	}
	return artifacts, nil
}

// DeleteLocalArtifacts removes the pushed artifacts of a version, or only the
// one named filename when it is set, and queues their stored objects for
// deletion in the same transaction, so a failed queue keeps the records
// instead of orphaning the objects. Artifacts cached from an upstream are left
// alone. It returns how many records it removed.
func (db *DB) DeleteLocalArtifacts(versionPURL, filename string) (int, error) {
	tx, err := db.Beginx()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := db.lockVersionArtifacts(tx, versionPURL); err != nil {
		return 0, err
	}

	where := "version_purl = ? AND source = 'local'"
	args := []any{versionPURL}
	if filename != "" {
		where += " AND filename = ?"
		args = append(args, filename)
	}

	if _, err := tx.Exec(db.Rebind(`
		INSERT INTO pending_deletes (path, queued_at)
		SELECT storage_path, ? FROM artifacts
		WHERE `+where+` AND storage_path IS NOT NULL
		GROUP BY storage_path
		ON CONFLICT(path) DO UPDATE SET queued_at = excluded.queued_at`),
		append([]any{time.Now().UTC()}, args...)...); err != nil {
		return 0, fmt.Errorf("queueing local artifacts for deletion: %w", err)
	}
	res, err := tx.Exec(db.Rebind(`DELETE FROM artifacts WHERE `+where), args...)
	if err != nil {
		return 0, fmt.Errorf("deleting local artifacts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	deleted, err := res.RowsAffected()
	return int(deleted), err
}

// RecordLocalArtifact records a pushed artifact in one transaction: the
// package if it is missing, the version, and the artifact. An artifact cached
// from an upstream under the same name is replaced and its stored object
// queued for deletion; a pushed one is never replaced, and the whole record
// is refused with ErrLocalArtifactExists, so of two concurrent pushes of the
// same file exactly one wins.
//
// When oneFilePerVersion is false, an existing version record is left as it
// is. Otherwise its integrity is set to v.Integrity, and the push is refused
// if the version already holds a pushed artifact under any filename, since
// aliases of one name (Composer's are case-insensitive) share the version
// record and its integrity. Transactions recording one version's artifacts
// take turns, so concurrent pushes of aliases see each other.
func (db *DB) RecordLocalArtifact(pkg *Package, v *Version, oneFilePerVersion bool, a *Artifact) error {
	local := *a
	local.Source = SourceLocal
	guard, versionConflict := notPushed(&local), `DO NOTHING`
	if oneFilePerVersion {
		guard = &writeGuard{
			cond: `NOT EXISTS (SELECT 1 FROM artifacts WHERE version_purl = ? AND source = 'local')`,
			args: []any{v.PURL},
		}
		versionConflict = `DO UPDATE SET integrity = excluded.integrity, updated_at = excluded.updated_at`
	}
	return db.recordArtifact(&local, guard, func(tx execer, guard *writeGuard) error {
		now := time.Now()
		// The no-op update locks the row, so this waits for a PruneVersion
		// deleting the package and then adds it again.
		rows, args := guard.rows([]any{pkg.PURL, pkg.Ecosystem, pkg.Name, now, now})
		if _, err := tx.Exec(db.Rebind(`
			INSERT INTO packages (purl, ecosystem, name, created_at, updated_at)
			`+rows+`
			ON CONFLICT(purl) DO UPDATE SET updated_at = packages.updated_at
		`), args...); err != nil {
			return fmt.Errorf("inserting package: %w", err)
		}
		rows, args = guard.rows([]any{v.PURL, v.PackagePURL, v.Integrity, now, now})
		if _, err := tx.Exec(db.Rebind(`
			INSERT INTO versions (purl, package_purl, integrity, created_at, updated_at)
			`+rows+`
			ON CONFLICT(purl) `+versionConflict,
		), args...); err != nil {
			return fmt.Errorf("recording version: %w", err)
		}
		return nil
	}, ErrLocalArtifactExists)
}
