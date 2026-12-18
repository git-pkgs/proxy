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
	// The record is found by its key and the columns that show it is
	// unchanged, so any implementation of the move can do without row ids.
	result, err := tx.Exec(db.Rebind(`UPDATE artifacts SET version_purl = ?, updated_at = ?
		WHERE version_purl = ? AND filename = ? AND storage_path = ? AND upstream_url = ? AND source = ?
		AND NOT EXISTS (SELECT 1 FROM artifacts WHERE version_purl = ? AND filename = ?)`),
		version.PURL, now, old.VersionPURL, old.Filename, old.StoragePath, old.UpstreamURL, SourceUpstream,
		version.PURL, old.Filename)
	if err != nil {
		return false, fmt.Errorf("moving cached artifact: %w", err)
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		return false, err
	}
	// The package and version are created only if the move applied.
	_, err = tx.Exec(db.Rebind(`INSERT INTO packages (purl, ecosystem, name, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(purl) DO NOTHING`), pkg.PURL, pkg.Ecosystem, pkg.Name, now, now)
	if err != nil {
		return false, fmt.Errorf("creating artifact package: %w", err)
	}
	_, err = tx.Exec(db.Rebind(`INSERT INTO versions (purl, package_purl, created_at, updated_at)
		VALUES (?, ?, ?, ?) ON CONFLICT(purl) DO NOTHING`), version.PURL, version.PackagePURL, now, now)
	if err != nil {
		return false, fmt.Errorf("creating artifact version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
