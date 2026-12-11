package database

import (
	"database/sql"
	"fmt"
	"time"
)

// MetadataPruneCandidate is a version whose files have all been evicted and
// that was not requested since a cutoff.
type MetadataPruneCandidate struct {
	PURL        string `db:"purl"`
	PackagePURL string `db:"package_purl"`
}

// prunableArtifact selects the artifact rows a metadata prune may delete:
// evicted, not pushed, and neither requested nor changed since the cutoff.
// An evicted row keeps its last access time but loses its fetch time, so a
// row never requested counts from when it was evicted. It takes the
// cutoffs pruneCutoffs returns.
const prunableArtifact = `
	storage_path IS NULL
	AND source <> 'local'
	AND COALESCE(last_accessed_at < ?, COALESCE(updated_at, created_at) < ?)`

// pruneCutoffs returns cutoff for prunableArtifact: in UTC, as hits store
// last_accessed_at, and in local time, as updated_at and created_at are
// written.
func pruneCutoffs(cutoff time.Time) (time.Time, time.Time) {
	return cutoff.UTC(), cutoff.Local()
}

// MaxVersionID returns the highest version id, or zero for an empty table.
func (db *DB) MaxVersionID() (int64, error) {
	var maxID sql.NullInt64
	if err := db.Get(&maxID, `SELECT MAX(id) FROM versions`); err != nil {
		return 0, err
	}
	return maxID.Int64, nil
}

// GetMetadataPruneCandidates returns the versions with fromID < id <= toID
// that have artifact rows, all of them prunable as of cutoff, and whose
// package has no container image records. Versions that never had an
// artifact, such as those only enrichment or cooldown looked up, are left
// alone. Versions a project SBOM lists are left to PruneVersion.
func (db *DB) GetMetadataPruneCandidates(fromID, toID int64, cutoff time.Time) ([]MetadataPruneCandidate, error) {
	var candidates []MetadataPruneCandidate
	query := db.Rebind(`
		SELECT v.purl, v.package_purl
		FROM versions v
		WHERE v.id > ? AND v.id <= ?
		  AND EXISTS (SELECT 1 FROM artifacts a WHERE a.version_purl = v.purl)
		  AND NOT EXISTS (
			SELECT 1 FROM artifacts a
			WHERE a.version_purl = v.purl AND NOT (` + prunableArtifact + `))
		  AND NOT EXISTS (SELECT 1 FROM image_manifests m WHERE m.package_purl = v.package_purl)
		  AND NOT EXISTS (SELECT 1 FROM image_tags t WHERE t.package_purl = v.package_purl)
		ORDER BY v.id
	`)
	accessed, written := pruneCutoffs(cutoff)
	if err := db.Select(&candidates, query, fromID, toID, accessed, written); err != nil {
		return nil, err
	}
	return candidates, nil
}

// PruneResult reports what PruneVersion deleted.
type PruneResult struct {
	Version   bool
	Artifacts int64
	Package   bool
}

// PruneVersion deletes a version and its artifact rows if they are still
// prunable as of cutoff, no project lists the version and no image record
// names its package, and then its package if no version, project or image
// record is left for it. It checks again inside one transaction, with the
// package and version rows locked on PostgreSQL in the order a fetch writes
// them, so a version fetched since the scan is kept.
func (db *DB) PruneVersion(c MetadataPruneCandidate, cutoff time.Time) (PruneResult, error) {
	var result PruneResult
	tx, err := db.Beginx()
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()

	if db.dialect == DialectPostgres {
		if _, err := tx.Exec(`SELECT 1 FROM packages WHERE purl = $1 FOR UPDATE`, c.PackagePURL); err != nil {
			return result, fmt.Errorf("locking package: %w", err)
		}
		if _, err := tx.Exec(`SELECT 1 FROM versions WHERE purl = $1 FOR UPDATE`, c.PURL); err != nil {
			return result, fmt.Errorf("locking version: %w", err)
		}
	}

	var blockers int
	accessed, written := pruneCutoffs(cutoff)
	err = tx.Get(&blockers, db.Rebind(`
		SELECT
			(SELECT COUNT(*) FROM artifacts WHERE version_purl = ? AND NOT (`+prunableArtifact+`))
			+ (SELECT COUNT(*) FROM project_components WHERE package_purl = ? AND version = ?)
			+ (SELECT COUNT(*) FROM image_manifests WHERE package_purl = ?)
			+ (SELECT COUNT(*) FROM image_tags WHERE package_purl = ?)`),
		c.PURL, accessed, written, c.PackagePURL, VersionFromPURL(c.PURL), c.PackagePURL, c.PackagePURL)
	if err != nil {
		return result, fmt.Errorf("checking version: %w", err)
	}
	if blockers > 0 {
		return result, nil
	}

	res, err := tx.Exec(db.Rebind(`DELETE FROM artifacts WHERE version_purl = ?`), c.PURL)
	if err != nil {
		return result, fmt.Errorf("deleting artifact records: %w", err)
	}
	if result.Artifacts, err = res.RowsAffected(); err != nil {
		return result, err
	}
	res, err = tx.Exec(db.Rebind(`DELETE FROM versions WHERE purl = ?`), c.PURL)
	if err != nil {
		return result, fmt.Errorf("deleting version: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return result, err
	}
	result.Version = n > 0

	res, err = tx.Exec(db.Rebind(`
		DELETE FROM packages
		WHERE purl = ?
		  AND NOT EXISTS (SELECT 1 FROM versions WHERE package_purl = packages.purl)
		  AND NOT EXISTS (SELECT 1 FROM project_components WHERE package_purl = packages.purl)
		  AND NOT EXISTS (SELECT 1 FROM image_manifests WHERE package_purl = packages.purl)
		  AND NOT EXISTS (SELECT 1 FROM image_tags WHERE package_purl = packages.purl)`), c.PackagePURL)
	if err != nil {
		return result, fmt.Errorf("deleting package: %w", err)
	}
	if n, err = res.RowsAffected(); err != nil {
		return result, err
	}
	result.Package = n > 0

	if err := tx.Commit(); err != nil {
		return PruneResult{}, err
	}
	return result, nil
}
