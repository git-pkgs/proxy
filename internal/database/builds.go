package database

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Builds are files an external builder was asked for through /api/builds.
// They are kept here so that a build's status outlasts a restart and is the
// same on every instance sharing the database. Times are Unix milliseconds,
// as for upstream holds.

// Statuses of a build. A build is open while it is requested or building,
// and ends once, as done or failed.
const (
	BuildRequested = "requested" // the builder has not accepted it yet
	BuildBuilding  = "building"  // accepted, waiting for the upload
	BuildDone      = "done"
	BuildFailed    = "failed"
)

// Build is one requested build. Params is the request's parameters as JSON.
type Build struct {
	ID            string `db:"id"`
	Builder       string `db:"builder"`
	Name          string `db:"name"`
	Version       string `db:"version"`
	Filename      string `db:"filename"`
	Params        string `db:"params"`
	Status        string `db:"status"`
	Error         string `db:"error"`
	SHA256        string `db:"sha256"`
	Size          int64  `db:"size"`
	RequestedAtMS int64  `db:"requested_at_ms"`
	ExpiresAtMS   int64  `db:"expires_at_ms"`
	FinishedAtMS  int64  `db:"finished_at_ms"`
}

// Open reports whether the build is still waiting for its file.
func (b Build) Open() bool {
	return b.Status == BuildRequested || b.Status == BuildBuilding
}

const (
	buildColumns = `id, builder, name, version, filename, params, status, error, sha256, size, requested_at_ms, expires_at_ms, finished_at_ms`
	// maxPackageBuilds bounds what one package page reads.
	maxPackageBuilds = 200
)

// InsertBuild records a new build.
func (db *DB) InsertBuild(b Build) error {
	_, err := db.Exec(db.Rebind(`
		INSERT INTO builds (`+buildColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`), b.ID, b.Builder, b.Name, b.Version, b.Filename, b.Params, b.Status, b.Error, b.SHA256, b.Size,
		b.RequestedAtMS, b.ExpiresAtMS, b.FinishedAtMS)
	if err != nil {
		return fmt.Errorf("recording build: %w", err)
	}
	return nil
}

// GetBuild returns the build with id, or nil when there is none.
func (db *DB) GetBuild(id string) (*Build, error) {
	var b Build
	err := db.Get(&b, db.Rebind(`SELECT `+buildColumns+` FROM builds WHERE id = ?`), id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading build: %w", err)
	}
	return &b, nil
}

// OpenBuild returns the open build of a file, or nil when there is none.
func (db *DB) OpenBuild(name, version, filename string) (*Build, error) {
	var b Build
	err := db.Get(&b, db.Rebind(`
		SELECT `+buildColumns+` FROM builds
		WHERE name = ? AND version = ? AND filename = ? AND status IN (?, ?)
		ORDER BY requested_at_ms DESC LIMIT 1
	`), name, version, filename, BuildRequested, BuildBuilding)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading open build: %w", err)
	}
	return &b, nil
}

// MarkBuildBuilding records that the builder accepted a requested build. A
// build that has moved on, such as one whose file is already uploaded, is
// left as it is.
func (db *DB) MarkBuildBuilding(id string) error {
	_, err := db.Exec(db.Rebind(`UPDATE builds SET status = ? WHERE id = ? AND status = ?`),
		BuildBuilding, id, BuildRequested)
	if err != nil {
		return fmt.Errorf("marking build as building: %w", err)
	}
	return nil
}

// FinishBuild ends an open build as done or failed and reports whether it
// did: a build ends once, so the first of an upload, a failure report and
// the timeout wins.
func (db *DB) FinishBuild(id, status, errText, sha256 string, size int64, at time.Time) (bool, error) {
	res, err := db.Exec(db.Rebind(`
		UPDATE builds SET status = ?, error = ?, sha256 = ?, size = ?, finished_at_ms = ?
		WHERE id = ? AND status IN (?, ?)
	`), status, errText, sha256, size, at.UnixMilli(), id, BuildRequested, BuildBuilding)
	if err != nil {
		return false, fmt.Errorf("finishing build: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("finishing build: %w", err)
	}
	return n > 0, nil
}

// FailExpiredBuilds fails the open builds whose time to upload ended by now.
func (db *DB) FailExpiredBuilds(now time.Time, errText string) error {
	_, err := db.Exec(db.Rebind(`
		UPDATE builds SET status = ?, error = ?, finished_at_ms = ?
		WHERE status IN (?, ?) AND expires_at_ms <= ?
	`), BuildFailed, errText, now.UnixMilli(), BuildRequested, BuildBuilding, now.UnixMilli())
	if err != nil {
		return fmt.Errorf("failing expired builds: %w", err)
	}
	return nil
}

// PackageBuilds returns for each file of a package its latest build, unless
// that one is done, newest first.
func (db *DB) PackageBuilds(name string) ([]Build, error) {
	var rows []Build
	err := db.Select(&rows, db.Rebind(`
		SELECT `+buildColumns+` FROM builds WHERE name = ?
		ORDER BY requested_at_ms DESC, id DESC LIMIT ?
	`), name, maxPackageBuilds)
	if err != nil {
		return nil, fmt.Errorf("reading builds of %s: %w", name, err)
	}
	var out []Build
	seen := make(map[[2]string]bool, len(rows))
	for _, b := range rows {
		file := [2]string{b.Version, b.Filename}
		if seen[file] {
			continue
		}
		seen[file] = true
		if b.Status != BuildDone {
			out = append(out, b)
		}
	}
	return out, nil
}

// DeleteBuildsFinishedBefore removes builds that ended before cutoff.
func (db *DB) DeleteBuildsFinishedBefore(cutoff time.Time) error {
	_, err := db.Exec(db.Rebind(`
		DELETE FROM builds WHERE status IN (?, ?) AND finished_at_ms < ?
	`), BuildDone, BuildFailed, cutoff.UnixMilli())
	if err != nil {
		return fmt.Errorf("deleting old builds: %w", err)
	}
	return nil
}
