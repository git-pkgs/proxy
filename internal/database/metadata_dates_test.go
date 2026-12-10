package database

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

const testProxyURL = "http://proxy.example"

func TestMetadataDateMissing(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		got, err := db.getMetadataDate(testEcosystemNPM, testProxyURL, "missing")
		if err != nil || got != nil {
			t.Errorf("getMetadataDate() = %+v, %v; want nil, nil", got, err)
		}
	})
}

func TestMetadataDateInsertOnce(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		first := MetadataDate{ETag: `"a"`, LastModified: time.Date(2026, 10, 10, 12, 0, 1, 0, time.UTC)}
		second := MetadataDate{ETag: `"b"`, LastModified: first.LastModified.Add(time.Second)}

		inserted, err := db.insertMetadataDate(testEcosystemNPM, testProxyURL, "left-pad", first)
		if err != nil || !inserted {
			t.Fatalf("first insertMetadataDate() = %v, %v; want true", inserted, err)
		}
		inserted, err = db.insertMetadataDate(testEcosystemNPM, testProxyURL, "left-pad", second)
		if err != nil || inserted {
			t.Fatalf("second insertMetadataDate() = %v, %v; want false, the row exists", inserted, err)
		}

		got, err := db.getMetadataDate(testEcosystemNPM, testProxyURL, "left-pad")
		if err != nil || got == nil || *got != first {
			t.Errorf("getMetadataDate() = %+v, %v; want %+v", got, err, first)
		}
	})
}

// A package's date is kept per proxy URL: each one rewrites the document to
// different download URLs, so each serves a different representation.
func TestMetadataDateKeyedByProxyURL(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		date := MetadataDate{ETag: `"a"`, LastModified: time.Date(2026, 10, 10, 12, 0, 1, 0, time.UTC)}
		if _, err := db.insertMetadataDate(testEcosystemNPM, testProxyURL, "left-pad", date); err != nil {
			t.Fatal(err)
		}
		inserted, err := db.insertMetadataDate(testEcosystemNPM, "http://other.example", "left-pad", date)
		if err != nil || !inserted {
			t.Errorf("insertMetadataDate() for another proxy URL = %v, %v; want true", inserted, err)
		}
	})
}

// swapMetadataDate is a compare-and-swap: it only replaces the date it was
// given, so of two replicas swapping from the same date only one succeeds.
func TestMetadataDateSwap(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		a := MetadataDate{ETag: `"a"`, LastModified: time.Date(2026, 10, 10, 12, 0, 1, 0, time.UTC)}
		b := MetadataDate{ETag: `"b"`, LastModified: a.LastModified.Add(time.Second)}
		c := MetadataDate{ETag: `"c"`, LastModified: b.LastModified.Add(time.Second)}
		if _, err := db.insertMetadataDate(testEcosystemNPM, testProxyURL, "left-pad", a); err != nil {
			t.Fatal(err)
		}

		swapped, err := db.swapMetadataDate(testEcosystemNPM, testProxyURL, "left-pad", a, b)
		if err != nil || !swapped {
			t.Fatalf("swapMetadataDate(a, b) = %v, %v; want true", swapped, err)
		}
		swapped, err = db.swapMetadataDate(testEcosystemNPM, testProxyURL, "left-pad", a, c)
		if err != nil || swapped {
			t.Fatalf("swapMetadataDate(a, c) after a was replaced = %v, %v; want false", swapped, err)
		}

		got, err := db.getMetadataDate(testEcosystemNPM, testProxyURL, "left-pad")
		if err != nil || got == nil || *got != b {
			t.Errorf("getMetadataDate() = %+v, %v; want %+v", got, err, b)
		}
	})
}

// Dates are whole seconds in UTC whatever the local zone, so every replica
// reads back the date another one wrote.
func TestMetadataDateIsUTCSeconds(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skipf("time zone data unavailable: %v", err)
	}
	prev := time.Local
	time.Local = tokyo
	t.Cleanup(func() { time.Local = prev })

	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		written := time.Date(2026, 10, 10, 21, 0, 1, 700_000_000, tokyo)
		if _, err := db.insertMetadataDate(testEcosystemNPM, testProxyURL, "tz", MetadataDate{ETag: `"a"`, LastModified: written}); err != nil {
			t.Fatal(err)
		}
		got, err := db.getMetadataDate(testEcosystemNPM, testProxyURL, "tz")
		if err != nil || got == nil {
			t.Fatalf("getMetadataDate() = %+v, %v", got, err)
		}
		if want := time.Date(2026, 10, 10, 12, 0, 1, 0, time.UTC); !got.LastModified.Equal(want) || got.LastModified.Location() != time.UTC {
			t.Errorf("LastModified read back as %v, want %v", got.LastModified, want)
		}
	})
}

// TestMetadataDatesMigrationKeepsCachedMetadata upgrades a database from
// before migration 011 that holds cached npm and Composer metadata, and checks
// that the cached rows come through unchanged and dates can be recorded.
func TestMetadataDatesMigrationKeepsCachedMetadata(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		rollBackMetadataDates(t, db)
		seeded := map[string]string{testEcosystemNPM: "left-pad", "composer": "vendor/pkg"}
		before := make(map[string]*MetadataCacheEntry, len(seeded))
		for ecosystem, name := range seeded {
			before[ecosystem] = seedMetadataCache(t, db, ecosystem, name)
		}

		if err := db.MigrateSchema(); err != nil {
			t.Fatalf("MigrateSchema() error = %v", err)
		}

		for ecosystem, name := range seeded {
			after, err := db.GetMetadataCache(ecosystem, name)
			if err != nil || after == nil || *after != *before[ecosystem] {
				t.Errorf("metadata row %s/%s after migration = %+v, %v; want %+v", ecosystem, name, after, err, before[ecosystem])
			}
			date := MetadataDate{ETag: `"a"`, LastModified: time.Date(2026, 10, 10, 12, 0, 1, 0, time.UTC)}
			if inserted, err := db.insertMetadataDate(ecosystem, testProxyURL, name, date); err != nil || !inserted {
				t.Errorf("insertMetadataDate(%s/%s) after migration = %v, %v; want true", ecosystem, name, inserted, err)
			}
		}
	})
}

// seedMetadataCache stores a metadata row as the metadata cache writes one
// and returns it as read back.
func seedMetadataCache(t *testing.T, db *DB, ecosystem, name string) *MetadataCacheEntry {
	t.Helper()
	err := db.UpsertMetadataCache(&MetadataCacheEntry{
		Ecosystem:     ecosystem,
		Name:          name,
		StoragePath:   "_metadata/" + ecosystem + "/" + name + "/metadata",
		ETag:          sql.NullString{String: `"upstream"`, Valid: true},
		ContentType:   sql.NullString{String: "application/json", Valid: true},
		ContentDigest: sql.NullString{String: "sha256:" + strings.Repeat("ab", 32), Valid: true},
		Size:          sql.NullInt64{Int64: 123, Valid: true},
		LastModified:  sql.NullTime{Time: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true},
		FetchedAt:     sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := db.GetMetadataCache(ecosystem, name)
	if err != nil || entry == nil {
		t.Fatalf("GetMetadataCache(%s/%s) = %v, %v", ecosystem, name, entry, err)
	}
	return entry
}

// rollBackMetadataDates returns db to the schema from before migration 011,
// which only added the metadata_dates table.
func rollBackMetadataDates(t *testing.T, db *DB) {
	t.Helper()
	if _, err := db.Exec("DROP TABLE metadata_dates"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM migrations WHERE name = '011_add_metadata_dates'"); err != nil {
		t.Fatal(err)
	}
	if has, err := db.HasTable("metadata_dates"); err != nil || has {
		t.Fatalf("HasTable(metadata_dates) after rollback = %v, %v; want false", has, err)
	}
}

// ClaimMetadataDate dates a representation with the second it was first
// claimed, keeps that date while the representation stays, and dates a switch
// to another one only in a later second.
func TestClaimMetadataDate(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		started := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
		first := started.Add(time.Second + 300*time.Millisecond)
		claim := func(etag string, now time.Time) time.Time {
			t.Helper()
			date, err := db.ClaimMetadataDate(testEcosystemNPM, testProxyURL, "left-pad", etag, now, started)
			if err != nil {
				t.Fatalf("ClaimMetadataDate(%s, %v) error = %v", etag, now, err)
			}
			return date
		}

		want := first.Truncate(time.Second)
		if got := claim(`"a"`, first); !got.Equal(want) {
			t.Fatalf("first claim of a = %v, want %v", got, want)
		}
		if got := claim(`"a"`, first.Add(5*time.Second)); !got.Equal(want) {
			t.Errorf("later claim of a = %v, want its first date %v", got, want)
		}
		if got := claim(`"b"`, first.Add(200*time.Millisecond)); !got.IsZero() {
			t.Errorf("claim of b in the second a was dated = %v, want none", got)
		}
		later := first.Add(2 * time.Second)
		if got := claim(`"b"`, later); !got.Equal(later.Truncate(time.Second)) {
			t.Errorf("claim of b in a later second = %v, want %v", got, later.Truncate(time.Second))
		}
		if got := claim(`"b"`, first); !got.IsZero() {
			t.Errorf("claim of b by a replica whose clock is behind = %v, want none", got)
		}
	})
}

// A package's first date is later than the second the claiming process
// started, which the process it replaced may have given out unrecorded.
func TestClaimMetadataDateNotInStartingSecond(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		started := time.Date(2026, 10, 10, 12, 0, 0, 400_000_000, time.UTC)
		date, err := db.ClaimMetadataDate(testEcosystemNPM, testProxyURL, "left-pad", `"a"`, started.Add(500*time.Millisecond), started)
		if err != nil || !date.IsZero() {
			t.Errorf("claim in the starting second = %v, %v; want none", date, err)
		}
		if got, err := db.getMetadataDate(testEcosystemNPM, testProxyURL, "left-pad"); err != nil || got != nil {
			t.Errorf("getMetadataDate() after undated claim = %+v, %v; want nil", got, err)
		}
	})
}
