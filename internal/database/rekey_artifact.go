package database

import (
	"fmt"
	"time"
)

// RekeyCachedArtifact moves one unchanged upstream record without replacing
// an existing destination. Access history and stored bytes are preserved.
func (db *DB) RekeyCachedArtifact(old *Artifact, pkg *Package, version *Version) (bool, error) {
	tx, err := db.Beginx()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.lockVersionArtifacts(tx, old.VersionPURL, version.PURL); err != nil {
		return false, err
	}
	now := time.Now()
	result, err := tx.Exec(db.Rebind(`UPDATE artifacts SET version_purl = ?, updated_at = ?
		WHERE id = ? AND version_purl = ? AND storage_path = ? AND upstream_url = ? AND source = ?
		AND NOT EXISTS (SELECT 1 FROM artifacts WHERE version_purl = ? AND filename = ?)`),
		version.PURL, now, old.ID, old.VersionPURL, old.StoragePath, old.UpstreamURL, SourceUpstream,
		version.PURL, old.Filename)
	if err != nil {
		return false, fmt.Errorf("moving cached artifact: %w", err)
	}
	// The package and version are created only if the move applied.
	const moved = `EXISTS (SELECT 1 FROM artifacts WHERE id = ? AND version_purl = ?)`
	_, err = tx.Exec(db.Rebind(`INSERT INTO packages (purl, ecosystem, name, created_at, updated_at)
		SELECT CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT), ?, ? WHERE `+moved+`
		ON CONFLICT(purl) DO NOTHING`), pkg.PURL, pkg.Ecosystem, pkg.Name, now, now, old.ID, version.PURL)
	if err != nil {
		return false, fmt.Errorf("creating artifact package: %w", err)
	}
	_, err = tx.Exec(db.Rebind(`INSERT INTO versions (purl, package_purl, created_at, updated_at)
		SELECT CAST(? AS TEXT), CAST(? AS TEXT), ?, ? WHERE `+moved+`
		ON CONFLICT(purl) DO NOTHING`), version.PURL, version.PackagePURL, now, now, old.ID, version.PURL)
	if err != nil {
		return false, fmt.Errorf("creating artifact version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}
