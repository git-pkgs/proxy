package database

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/git-pkgs/purl"
	"github.com/jmoiron/sqlx"
)

// foldedPyPIPURL returns the PURL a PyPI record is keyed by now: runs of
// separators in the name are folded to a single dash. It returns the PURL
// unchanged when it cannot be parsed or is not a PyPI PURL.
func foldedPyPIPURL(old string) string {
	parsed, err := purl.Parse(old)
	if err != nil || parsed.Type != "pypi" {
		return old
	}
	if folded := purl.MakePURLString("pypi", parsed.Name, parsed.Version); folded != "" {
		return folded
	}
	return old
}

// migrateFoldPyPIPURLs re-keys PyPI records stored under the old spellings of a
// name (zope.interface, zope_interface) to the folded purl, merging rows that
// end up under the same key. Rerunning it changes nothing.
func migrateFoldPyPIPURLs(db *DB) error {
	hasComponents, err := db.HasTable("project_components")
	if err != nil {
		return fmt.Errorf("checking project_components table: %w", err)
	}
	hasVulns, err := db.HasTable("vulnerabilities")
	if err != nil {
		return fmt.Errorf("checking vulnerabilities table: %w", err)
	}
	tx, err := db.Beginx()
	if err != nil {
		return fmt.Errorf("starting PyPI PURL migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := foldPyPIPackages(db, tx, hasVulns); err != nil {
		return err
	}
	if err := foldPyPIVersions(db, tx); err != nil {
		return err
	}
	if err := foldPyPIArtifacts(db, tx); err != nil {
		return err
	}
	if hasComponents {
		if err := foldPyPIComponents(db, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type pypiKey struct {
	ID   int64  `db:"id"`
	PURL string `db:"purl"`
}

func foldPyPIPackages(db *DB, tx *sqlx.Tx, hasVulns bool) error {
	var rows []pypiKey
	if err := tx.Select(&rows, `SELECT id, purl FROM packages WHERE purl LIKE 'pkg:pypi/%' ORDER BY id`); err != nil {
		return fmt.Errorf("listing PyPI packages: %w", err)
	}
	for _, row := range rows {
		folded := foldedPyPIPURL(row.PURL)
		if folded == row.PURL {
			continue
		}
		var survivor int64
		err := tx.Get(&survivor, db.Rebind(`SELECT id FROM packages WHERE purl = ?`), folded)
		if err != nil {
			if !isNoRows(err) {
				return fmt.Errorf("looking up package %s: %w", folded, err)
			}
			if _, err := tx.Exec(db.Rebind(`UPDATE packages SET purl = ? WHERE id = ?`), folded, row.ID); err != nil {
				return fmt.Errorf("re-keying package %s: %w", row.PURL, err)
			}
			continue
		}
		if _, err := tx.Exec(db.Rebind(`UPDATE packages SET
			latest_version = COALESCE(latest_version, (SELECT latest_version FROM packages WHERE id = ?)),
			license = COALESCE(license, (SELECT license FROM packages WHERE id = ?)),
			description = COALESCE(description, (SELECT description FROM packages WHERE id = ?)),
			homepage = COALESCE(homepage, (SELECT homepage FROM packages WHERE id = ?)),
			repository_url = COALESCE(repository_url, (SELECT repository_url FROM packages WHERE id = ?)),
			registry_url = COALESCE(registry_url, (SELECT registry_url FROM packages WHERE id = ?)),
			supplier_name = COALESCE(supplier_name, (SELECT supplier_name FROM packages WHERE id = ?)),
			supplier_type = COALESCE(supplier_type, (SELECT supplier_type FROM packages WHERE id = ?)),
			source = COALESCE(source, (SELECT source FROM packages WHERE id = ?)),
			enriched_at = COALESCE(enriched_at, (SELECT enriched_at FROM packages WHERE id = ?)),
			vulns_synced_at = COALESCE(vulns_synced_at, (SELECT vulns_synced_at FROM packages WHERE id = ?))
			WHERE id = ?`),
			row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, survivor); err != nil {
			return fmt.Errorf("merging package %s into %s: %w", row.PURL, folded, err)
		}
		if err := moveVulnerabilities(db, tx, hasVulns, row.ID, survivor); err != nil {
			return fmt.Errorf("moving vulnerabilities of %s: %w", row.PURL, err)
		}
		if _, err := tx.Exec(db.Rebind(`DELETE FROM packages WHERE id = ?`), row.ID); err != nil {
			return fmt.Errorf("removing merged package %s: %w", row.PURL, err)
		}
	}
	return nil
}

// moveVulnerabilities gives the vulnerability records of the package that is
// being merged away to the package that survives, which are looked up by name.
// A vulnerability the survivor already has is not copied again.
func moveVulnerabilities(db *DB, tx *sqlx.Tx, hasVulns bool, fromID, toID int64) error {
	if !hasVulns {
		return nil
	}
	var from, to struct {
		Ecosystem string `db:"ecosystem"`
		Name      string `db:"name"`
	}
	if err := tx.Get(&from, db.Rebind(`SELECT ecosystem, name FROM packages WHERE id = ?`), fromID); err != nil {
		return err
	}
	if err := tx.Get(&to, db.Rebind(`SELECT ecosystem, name FROM packages WHERE id = ?`), toID); err != nil {
		return err
	}
	if from.Name == to.Name {
		return nil
	}
	if _, err := tx.Exec(db.Rebind(`INSERT INTO vulnerabilities
		(vuln_id, ecosystem, package_name, severity, summary, fixed_version, cvss_score, "references", fetched_at, created_at, updated_at)
		SELECT v.vuln_id, v.ecosystem, ?, v.severity, v.summary, v.fixed_version, v.cvss_score, v."references", v.fetched_at, v.created_at, v.updated_at
		FROM vulnerabilities v
		WHERE v.ecosystem = ? AND v.package_name = ?
		AND NOT EXISTS (SELECT 1 FROM vulnerabilities x WHERE x.vuln_id = v.vuln_id AND x.ecosystem = v.ecosystem AND x.package_name = ?)`),
		to.Name, from.Ecosystem, from.Name, to.Name); err != nil {
		return err
	}
	_, err := tx.Exec(db.Rebind(`DELETE FROM vulnerabilities WHERE ecosystem = ? AND package_name = ?`), from.Ecosystem, from.Name)
	return err
}

type pypiVersion struct {
	ID          int64  `db:"id"`
	PURL        string `db:"purl"`
	PackagePURL string `db:"package_purl"`
}

func foldPyPIVersions(db *DB, tx *sqlx.Tx) error {
	var rows []pypiVersion
	if err := tx.Select(&rows, `SELECT id, purl, package_purl FROM versions WHERE purl LIKE 'pkg:pypi/%' ORDER BY id`); err != nil {
		return fmt.Errorf("listing PyPI versions: %w", err)
	}
	for _, row := range rows {
		folded, foldedPackage := foldedPyPIPURL(row.PURL), foldedPyPIPURL(row.PackagePURL)
		if folded == row.PURL && foldedPackage == row.PackagePURL {
			continue
		}
		var survivor int64
		err := tx.Get(&survivor, db.Rebind(`SELECT id FROM versions WHERE purl = ? AND id <> ?`), folded, row.ID)
		if err != nil {
			if !isNoRows(err) {
				return fmt.Errorf("looking up version %s: %w", folded, err)
			}
			if _, err := tx.Exec(db.Rebind(`UPDATE versions SET purl = ?, package_purl = ? WHERE id = ?`),
				folded, foldedPackage, row.ID); err != nil {
				return fmt.Errorf("re-keying version %s: %w", row.PURL, err)
			}
			continue
		}
		if _, err := tx.Exec(db.Rebind(`UPDATE versions SET
			package_purl = ?,
			license = COALESCE(license, (SELECT license FROM versions WHERE id = ?)),
			published_at = CASE
				WHEN published_at IS NULL OR (SELECT published_at FROM versions WHERE id = ?) > published_at
				THEN (SELECT published_at FROM versions WHERE id = ?) ELSE published_at END,
			integrity = COALESCE(integrity, (SELECT integrity FROM versions WHERE id = ?)),
			source = COALESCE(source, (SELECT source FROM versions WHERE id = ?)),
			enriched_at = COALESCE(enriched_at, (SELECT enriched_at FROM versions WHERE id = ?)),
			yanked = CASE WHEN yanked THEN yanked ELSE (SELECT yanked FROM versions WHERE id = ?) END
			WHERE id = ?`),
			foldedPackage, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, survivor); err != nil {
			return fmt.Errorf("merging version %s into %s: %w", row.PURL, folded, err)
		}
		if _, err := tx.Exec(db.Rebind(`DELETE FROM versions WHERE id = ?`), row.ID); err != nil {
			return fmt.Errorf("removing merged version %s: %w", row.PURL, err)
		}
	}
	return nil
}

type pypiArtifact struct {
	ID          int64   `db:"id"`
	VersionPURL string  `db:"version_purl"`
	Filename    string  `db:"filename"`
	StoragePath *string `db:"storage_path"`
}

func foldPyPIArtifacts(db *DB, tx *sqlx.Tx) error {
	var rows []pypiArtifact
	if err := tx.Select(&rows, `SELECT id, version_purl, filename, storage_path FROM artifacts
		WHERE version_purl LIKE 'pkg:pypi/%' ORDER BY id`); err != nil {
		return fmt.Errorf("listing PyPI artifacts: %w", err)
	}
	now := time.Now().UTC()
	for _, row := range rows {
		folded := foldedPyPIPURL(row.VersionPURL)
		if folded == row.VersionPURL {
			continue
		}
		var existing struct {
			ID          int64   `db:"id"`
			StoragePath *string `db:"storage_path"`
		}
		err := tx.Get(&existing, db.Rebind(`SELECT id, storage_path FROM artifacts WHERE version_purl = ? AND filename = ?`), folded, row.Filename)
		if err != nil {
			if !isNoRows(err) {
				return fmt.Errorf("looking up artifact %s %s: %w", folded, row.Filename, err)
			}
			if _, err := tx.Exec(db.Rebind(`UPDATE artifacts SET version_purl = ? WHERE id = ?`), folded, row.ID); err != nil {
				return fmt.Errorf("re-keying artifact %s %s: %w", row.VersionPURL, row.Filename, err)
			}
			continue
		}
		// The same file already has a record under the folded key. If that
		// record holds no cached file and this one does, this one's cache
		// fields move onto it; otherwise this copy is dropped and its object
		// queued, which reclaim skips while another record points at it.
		hasPath := func(p *string) bool { return p != nil && *p != "" }
		if !hasPath(existing.StoragePath) && hasPath(row.StoragePath) {
			if _, err := tx.Exec(db.Rebind(`UPDATE artifacts SET
				upstream_url = (SELECT upstream_url FROM artifacts WHERE id = ?),
				storage_path = (SELECT storage_path FROM artifacts WHERE id = ?),
				content_hash = (SELECT content_hash FROM artifacts WHERE id = ?),
				size = (SELECT size FROM artifacts WHERE id = ?),
				content_type = (SELECT content_type FROM artifacts WHERE id = ?),
				fetched_at = (SELECT fetched_at FROM artifacts WHERE id = ?),
				hit_count = COALESCE(hit_count, 0) + COALESCE((SELECT hit_count FROM artifacts WHERE id = ?), 0),
				last_accessed_at = (SELECT last_accessed_at FROM artifacts WHERE id = ?),
				source = (SELECT source FROM artifacts WHERE id = ?),
				manifest = (SELECT manifest FROM artifacts WHERE id = ?),
				mirrored_at = (SELECT mirrored_at FROM artifacts WHERE id = ?)
				WHERE id = ?`),
				row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, row.ID, existing.ID); err != nil {
				return fmt.Errorf("keeping cached copy of %s %s: %w", row.VersionPURL, row.Filename, err)
			}
			if _, err := tx.Exec(db.Rebind(`DELETE FROM artifacts WHERE id = ?`), row.ID); err != nil {
				return fmt.Errorf("removing moved artifact %s %s: %w", row.VersionPURL, row.Filename, err)
			}
			continue
		}
		if err := mergeArtifactInto(db, tx, row.ID, existing.ID); err != nil {
			return fmt.Errorf("removing duplicate artifact %s %s: %w", row.VersionPURL, row.Filename, err)
		}
		if row.StoragePath != nil && *row.StoragePath != "" {
			if _, err := tx.Exec(db.Rebind(queuePendingDeleteQuery), *row.StoragePath, now); err != nil {
				return fmt.Errorf("queueing %s for deletion: %w", *row.StoragePath, err)
			}
		}
	}
	return nil
}

// mergeArtifactInto adds the hits of a duplicate artifact record to the one
// that is kept and deletes the duplicate.
func mergeArtifactInto(db *DB, tx *sqlx.Tx, fromID, toID int64) error {
	if _, err := tx.Exec(db.Rebind(`UPDATE artifacts SET hit_count = COALESCE(hit_count, 0) + COALESCE((SELECT hit_count FROM artifacts WHERE id = ?), 0) WHERE id = ?`), fromID, toID); err != nil {
		return err
	}
	_, err := tx.Exec(db.Rebind(`DELETE FROM artifacts WHERE id = ?`), fromID)
	return err
}

type pypiComponent struct {
	PackagePURL string `db:"package_purl"`
}

func foldPyPIComponents(db *DB, tx *sqlx.Tx) error {
	var rows []pypiComponent
	if err := tx.Select(&rows, `SELECT DISTINCT package_purl FROM project_components WHERE package_purl LIKE 'pkg:pypi/%'`); err != nil {
		return fmt.Errorf("listing PyPI components: %w", err)
	}
	for _, row := range rows {
		folded := foldedPyPIPURL(row.PackagePURL)
		if folded == row.PackagePURL {
			continue
		}
		// A project that lists both spellings of one version keeps the
		// folded one.
		if _, err := tx.Exec(db.Rebind(`DELETE FROM project_components WHERE package_purl = ?
			AND EXISTS (SELECT 1 FROM project_components kept
				WHERE kept.package_purl = ? AND kept.project_id = project_components.project_id
				AND kept.version = project_components.version)`), row.PackagePURL, folded); err != nil {
			return fmt.Errorf("merging components of %s: %w", row.PackagePURL, err)
		}
		if _, err := tx.Exec(db.Rebind(`UPDATE project_components SET package_purl = ? WHERE package_purl = ?`),
			folded, row.PackagePURL); err != nil {
			return fmt.Errorf("re-keying components of %s: %w", row.PackagePURL, err)
		}
	}
	return nil
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
