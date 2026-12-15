package database

import (
	"database/sql"
	"fmt"
	"math"
	"time"
)

// MetadataSnapshot is one kept version of a metadata document, so a request
// for a past date can be answered with the document that was current then.
// It is valid from ValidFromMS (Unix milliseconds, the time the proxy first
// stored it) until the next snapshot of the same ecosystem and name.
type MetadataSnapshot struct {
	ID              int64          `db:"id"`
	Ecosystem       string         `db:"ecosystem"`
	Name            string         `db:"name"`
	StoragePath     string         `db:"storage_path"`
	ContentType     sql.NullString `db:"content_type"`
	ContentEncoding sql.NullString `db:"content_encoding"`
	ContentDigest   string         `db:"content_digest"`
	Size            int64          `db:"size"`
	ValidFromMS     int64          `db:"valid_from_ms"`
}

// ValidFrom returns the time the snapshot became current.
func (s *MetadataSnapshot) ValidFrom() time.Time {
	return time.UnixMilli(s.ValidFromMS)
}

const metadataSnapshotColumns = `id, ecosystem, name, storage_path, content_type, content_encoding,
	content_digest, size, valid_from_ms`

// MetadataSnapshotAt returns the snapshot of ecosystem and name that was
// current at at: the newest one that became current before it. It returns nil
// when there is none.
func (db *DB) MetadataSnapshotAt(ecosystem, name string, at time.Time) (*MetadataSnapshot, error) {
	return db.metadataSnapshotBefore(ecosystem, name, at.UnixMilli())
}

// LatestMetadataSnapshot returns the newest snapshot of ecosystem and name,
// or nil when there is none.
func (db *DB) LatestMetadataSnapshot(ecosystem, name string) (*MetadataSnapshot, error) {
	return db.metadataSnapshotBefore(ecosystem, name, math.MaxInt64)
}

func (db *DB) metadataSnapshotBefore(ecosystem, name string, beforeMS int64) (*MetadataSnapshot, error) {
	var snap MetadataSnapshot
	err := db.Get(&snap, db.Rebind(`SELECT `+metadataSnapshotColumns+`
		FROM metadata_snapshots
		WHERE ecosystem = ? AND name = ? AND valid_from_ms < ?
		ORDER BY valid_from_ms DESC, id DESC
		LIMIT 1`), ecosystem, name, beforeMS)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading metadata snapshot: %w", err)
	}
	return &snap, nil
}

// AddMetadataSnapshot records snap as the version of its document current
// from snap.ValidFromMS, unless the snapshot current at that time already has
// its digest, and reports whether it did. On Postgres it first takes an
// advisory lock on the document, so two replicas can't both read the previous
// digest and both insert. The casts let Postgres type the parameters of the
// INSERT ... SELECT.
func (db *DB) AddMetadataSnapshot(snap *MetadataSnapshot) (bool, error) {
	tx, err := db.Beginx()
	if err != nil {
		return false, fmt.Errorf("recording metadata snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if db.dialect == DialectPostgres {
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock($1)", metadataSnapshotLockKey(snap.Ecosystem, snap.Name)); err != nil {
			return false, fmt.Errorf("locking metadata snapshots: %w", err)
		}
	}
	res, err := tx.Exec(db.Rebind(`
		INSERT INTO metadata_snapshots (ecosystem, name, storage_path, content_type, content_encoding,
		                                content_digest, size, valid_from_ms)
		SELECT CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT),
		       CAST(? AS TEXT), CAST(? AS BIGINT), CAST(? AS BIGINT)
		WHERE COALESCE((
			SELECT content_digest FROM metadata_snapshots
			WHERE ecosystem = ? AND name = ? AND valid_from_ms <= CAST(? AS BIGINT)
			ORDER BY valid_from_ms DESC, id DESC
			LIMIT 1
		), '') <> CAST(? AS TEXT)
	`), snap.Ecosystem, snap.Name, snap.StoragePath, snap.ContentType, snap.ContentEncoding,
		snap.ContentDigest, snap.Size, snap.ValidFromMS,
		snap.Ecosystem, snap.Name, snap.ValidFromMS, snap.ContentDigest)
	if err != nil {
		return false, fmt.Errorf("recording metadata snapshot: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("recording metadata snapshot: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// metadataSnapshotLockKey is the advisory lock AddMetadataSnapshot takes for
// a document.
func metadataSnapshotLockKey(ecosystem, name string) int64 {
	return lockKey("metadata-snapshot:" + ecosystem + "\x00" + name)
}

// PruneMetadataSnapshots deletes the snapshots of ecosystem that stopped
// being current before cutoff, that is those replaced by a newer snapshot
// that became current before cutoff, and queues their blobs for deletion. The
// newest snapshot of each document is always kept. It returns the number of
// snapshots deleted.
func (db *DB) PruneMetadataSnapshots(ecosystem string, cutoff time.Time) (int, error) {
	var expired []int64
	err := db.Select(&expired, db.Rebind(`SELECT s.id FROM metadata_snapshots s WHERE `+replacedSnapshot),
		ecosystem, cutoff.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("listing expired metadata snapshots: %w", err)
	}
	return db.deleteReplacedSnapshots(expired, ecosystem, cutoff)
}

// replacedSnapshot holds for a snapshot s of an ecosystem that a newer one
// of its document replaced before a cutoff. It takes the ecosystem and the
// cutoff in milliseconds.
const replacedSnapshot = `s.ecosystem = ?
	AND EXISTS (
		SELECT 1 FROM metadata_snapshots n
		WHERE n.ecosystem = s.ecosystem AND n.name = s.name
		  AND (n.valid_from_ms > s.valid_from_ms OR (n.valid_from_ms = s.valid_from_ms AND n.id > s.id))
		  AND n.valid_from_ms < ?
	)`

// deleteReplacedSnapshots deletes those of the snapshots ids that are still
// replaced as of cutoff and queues their blobs, in one transaction, and
// returns how many it deleted. Each write checks the snapshot again: the ids
// were read before the transaction, and SQLite can give the id of a snapshot
// deleted since to a new one.
func (db *DB) deleteReplacedSnapshots(ids []int64, ecosystem string, cutoff time.Time) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := db.Beginx()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	const replaced = `SELECT s.id FROM metadata_snapshots s WHERE s.id = ? AND ` + replacedSnapshot
	queuedAt := time.Now().UTC()
	deletes := make([]sql.Result, 0, len(ids))
	for _, id := range ids {
		if _, err := tx.Exec(db.Rebind(`
			INSERT INTO pending_deletes (path, queued_at)
			SELECT storage_path, ? FROM metadata_snapshots WHERE id IN (`+replaced+`)
			ON CONFLICT(path) DO UPDATE SET queued_at = excluded.queued_at`),
			queuedAt, id, ecosystem, cutoff.UnixMilli()); err != nil {
			return 0, fmt.Errorf("queueing metadata snapshot blob: %w", err)
		}
		res, err := tx.Exec(db.Rebind(`DELETE FROM metadata_snapshots WHERE id IN (`+replaced+`)`),
			id, ecosystem, cutoff.UnixMilli())
		if err != nil {
			return 0, fmt.Errorf("deleting metadata snapshot: %w", err)
		}
		deletes = append(deletes, res)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	deleted := 0
	for _, res := range deletes {
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		deleted += int(n)
	}
	return deleted, nil
}
