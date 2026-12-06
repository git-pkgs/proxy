package database

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Fetch leases let instances sharing a Postgres database fetch each cache
// miss from upstream once. The instance that fetches holds the lease for the
// miss's key and renews it until the result is stored; the others wait for
// the stored result. Expiry uses the database clock, so instances whose
// clocks disagree still agree on when a lease has run out. SQLite is
// single-instance, so these are only used on Postgres.

// FetchLeasesSupported reports whether this database coordinates fetches
// across instances, which only a shared Postgres database does.
func (db *DB) FetchLeasesSupported() bool {
	return db.dialect == DialectPostgres
}

// FetchLease is a lease this instance holds on a cache miss. Its owner is
// fresh for each lease, so only the holder that took it renews, fails or
// releases it.
type FetchLease struct {
	db    *DB
	key   string
	owner string
}

// TryFetchLease takes the lease on a cache miss of the given kind and key for
// ttl, and returns nil when another holder has one that has neither expired
// nor failed.
func (db *DB) TryFetchLease(kind, key string, ttl time.Duration) (*FetchLease, error) {
	lease := &FetchLease{db: db, key: fetchLeaseKey(kind, key), owner: newLeaseOwner()}
	acquired, err := db.acquireFetchLease(lease.key, lease.owner, ttl)
	if err != nil || !acquired {
		return nil, err
	}
	return lease, nil
}

// Renew extends the lease by ttl from now, and reports whether it was still
// held.
func (l *FetchLease) Renew(ttl time.Duration) (bool, error) {
	return l.db.renewFetchLease(l.key, l.owner, ttl)
}

// Fail marks the lease failed, so instances waiting on it stop waiting.
func (l *FetchLease) Fail() error {
	return l.db.failFetchLease(l.key, l.owner)
}

// Release drops the lease.
func (l *FetchLease) Release() error {
	return l.db.releaseFetchLease(l.key, l.owner)
}

// FetchLeaseHolder returns an opaque id for whoever holds the lease on a
// cache miss of the given kind and key, and whether its fetch failed. ok is
// false when no lease is held or it has expired. The id tells a waiter
// whether the lease changed hands between two reads.
func (db *DB) FetchLeaseHolder(kind, key string) (holder string, failed, ok bool, err error) {
	return db.fetchLeaseHolder(fetchLeaseKey(kind, key))
}

// fetchLeaseKey turns a coalescing key, which can hold long URLs and NUL
// separators, into a fixed-size table key.
func fetchLeaseKey(kind, key string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

func newLeaseOwner() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// acquireFetchLease takes the lease on key for owner unless another owner
// holds one that has neither expired nor failed, and reports whether it did.
func (db *DB) acquireFetchLease(key, owner string, ttl time.Duration) (bool, error) {
	res, err := db.Exec(`
		INSERT INTO fetch_leases (key, owner, expires_at)
		VALUES ($1, $2, now() + $3 * interval '1 millisecond')
		ON CONFLICT (key) DO UPDATE SET owner = excluded.owner, expires_at = excluded.expires_at, failed = FALSE
		WHERE fetch_leases.expires_at < now() OR fetch_leases.failed`, key, owner, ttl.Milliseconds())
	if err != nil {
		return false, fmt.Errorf("acquiring fetch lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("acquiring fetch lease: %w", err)
	}
	return n > 0, nil
}

// renewFetchLease extends owner's lease on key by ttl from now, and reports
// whether owner still held it.
func (db *DB) renewFetchLease(key, owner string, ttl time.Duration) (bool, error) {
	res, err := db.Exec(`
		UPDATE fetch_leases SET expires_at = now() + $3 * interval '1 millisecond'
		WHERE key = $1 AND owner = $2`, key, owner, ttl.Milliseconds())
	if err != nil {
		return false, fmt.Errorf("renewing fetch lease: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("renewing fetch lease: %w", err)
	}
	return n > 0, nil
}

// fetchLeaseHolder returns the owner of the lease on key, and whether its
// fetch failed. ok is false when no lease is held or it has expired.
func (db *DB) fetchLeaseHolder(key string) (owner string, failed, ok bool, err error) {
	err = db.QueryRow(`
		SELECT owner, failed FROM fetch_leases
		WHERE key = $1 AND expires_at >= now()`, key).Scan(&owner, &failed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, fmt.Errorf("reading fetch lease: %w", err)
	}
	return owner, failed, true, nil
}

// failFetchLease marks owner's lease on key as failed. Instances waiting on
// it stop waiting, and the next acquireFetchLease takes it at once.
func (db *DB) failFetchLease(key, owner string) error {
	if _, err := db.Exec(`UPDATE fetch_leases SET failed = TRUE WHERE key = $1 AND owner = $2`, key, owner); err != nil {
		return fmt.Errorf("failing fetch lease: %w", err)
	}
	return nil
}

// releaseFetchLease drops owner's lease on key.
func (db *DB) releaseFetchLease(key, owner string) error {
	if _, err := db.Exec(`DELETE FROM fetch_leases WHERE key = $1 AND owner = $2`, key, owner); err != nil {
		return fmt.Errorf("releasing fetch lease: %w", err)
	}
	return nil
}

// DeleteExpiredFetchLeases removes leases that expired more than grace ago,
// left by instances that stopped while fetching.
func (db *DB) DeleteExpiredFetchLeases(grace time.Duration) (int64, error) {
	if db.dialect != DialectPostgres {
		return 0, nil
	}
	res, err := db.Exec(`DELETE FROM fetch_leases WHERE expires_at < now() - $1 * interval '1 millisecond'`, grace.Milliseconds())
	if err != nil {
		return 0, fmt.Errorf("deleting expired fetch leases: %w", err)
	}
	return res.RowsAffected()
}
