package database

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// metadataDateAttempts bounds how often ClaimMetadataDate retries when other
// replicas keep changing a package's date between its read and its write.
const metadataDateAttempts = 3

// MetadataDate is the Last-Modified a package's rewritten metadata is served
// with, and the ETag of the rewrite it dates.
//
// Rewritten metadata has no date of its own, so the proxy assigns one when a
// package starts serving a new rewrite. Keeping it in the database rather than
// in process memory is what lets replicas sharing the database agree on it: a
// date one replica gave out is never given by another to a different rewrite.
type MetadataDate struct {
	ETag         string
	LastModified time.Time
}

// ClaimMetadataDate returns the Last-Modified to serve a package's metadata
// with, as rewritten for proxyURL into the representation with the given ETag,
// or zero for none.
//
// The date is the second the package started serving that representation,
// recorded here so that every replica sharing the database serves the same
// date. A switch to another representation is dated only in a second later
// than the recorded date, and then with that second, so a date is never given
// to two representations of a package: a client holding one never gets 304
// for another, whichever replica it asks. Until such a second the
// representation goes undated.
//
// A package's first date is likewise later than notBefore, the second the
// calling process started, as the process it replaced may have dated the
// package then without recording it. A date ahead of now, recorded by a
// replica whose clock is ahead, is not returned until now catches up. When
// other replicas keep changing the date, ClaimMetadataDate gives up after a
// few attempts and returns zero.
func (db *DB) ClaimMetadataDate(ecosystem, proxyURL, name, etag string, now, notBefore time.Time) (time.Time, error) {
	now = now.Truncate(time.Second)
	notBefore = notBefore.Truncate(time.Second)
	for range metadataDateAttempts {
		date, settled, err := db.claimMetadataDateOnce(ecosystem, proxyURL, name, etag, now, notBefore)
		if err != nil {
			return time.Time{}, err
		}
		if settled {
			if date.After(now) {
				return time.Time{}, nil
			}
			return date, nil
		}
	}
	return time.Time{}, nil
}

// claimMetadataDateOnce makes one attempt at recording the date of etag for a
// package at now. It reports false when another replica changed the date
// first, and the attempt should be made again.
func (db *DB) claimMetadataDateOnce(ecosystem, proxyURL, name, etag string, now, notBefore time.Time) (time.Time, bool, error) {
	current, err := db.getMetadataDate(ecosystem, proxyURL, name)
	if err != nil {
		return time.Time{}, false, err
	}
	next := MetadataDate{ETag: etag, LastModified: now}
	switch {
	case current == nil:
		if !now.After(notBefore) {
			return time.Time{}, true, nil
		}
		inserted, err := db.insertMetadataDate(ecosystem, proxyURL, name, next)
		return now, inserted, err
	case current.ETag == etag:
		return current.LastModified, true, nil
	case !now.After(current.LastModified):
		return time.Time{}, true, nil
	default:
		swapped, err := db.swapMetadataDate(ecosystem, proxyURL, name, *current, next)
		return now, swapped, err
	}
}

type metadataDateRow struct {
	ETag         string `db:"etag"`
	LastModified int64  `db:"last_modified"`
}

// getMetadataDate returns the date recorded for a package's metadata as
// rewritten for proxyURL, or nil when there is none.
func (db *DB) getMetadataDate(ecosystem, proxyURL, name string) (*MetadataDate, error) {
	var row metadataDateRow
	err := db.Get(&row, db.Rebind(`
		SELECT etag, last_modified FROM metadata_dates
		WHERE ecosystem = ? AND proxy_url = ? AND name = ?
	`), ecosystem, proxyURL, name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting metadata date: %w", err)
	}
	return &MetadataDate{ETag: row.ETag, LastModified: time.Unix(row.LastModified, 0).UTC()}, nil
}

// insertMetadataDate records the first date of a package's metadata and
// reports whether it did; it leaves a date another replica recorded first.
func (db *DB) insertMetadataDate(ecosystem, proxyURL, name string, date MetadataDate) (bool, error) {
	result, err := db.Exec(db.Rebind(`
		INSERT INTO metadata_dates (ecosystem, proxy_url, name, etag, last_modified)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (ecosystem, proxy_url, name) DO NOTHING
	`), ecosystem, proxyURL, name, date.ETag, date.LastModified.Unix())
	if err != nil {
		return false, fmt.Errorf("inserting metadata date: %w", err)
	}
	return affectedOne(result)
}

// swapMetadataDate replaces a package's date with next if it is still old,
// and reports whether it did; it leaves a date another replica swapped in.
func (db *DB) swapMetadataDate(ecosystem, proxyURL, name string, old, next MetadataDate) (bool, error) {
	result, err := db.Exec(db.Rebind(`
		UPDATE metadata_dates SET etag = ?, last_modified = ?
		WHERE ecosystem = ? AND proxy_url = ? AND name = ? AND etag = ? AND last_modified = ?
	`), next.ETag, next.LastModified.Unix(), ecosystem, proxyURL, name, old.ETag, old.LastModified.Unix())
	if err != nil {
		return false, fmt.Errorf("swapping metadata date: %w", err)
	}
	return affectedOne(result)
}

func affectedOne(result sql.Result) (bool, error) {
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("counting affected rows: %w", err)
	}
	return n == 1, nil
}
