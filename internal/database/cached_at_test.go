package database

import (
	"database/sql"
	"testing"
	"time"
)

func TestCachedAtIsLatestFetch(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		if err := db.UpsertPackage(&Package{PURL: "pkg:npm/lodash", Ecosystem: "npm", Name: "lodash"}); err != nil {
			t.Fatal(err)
		}
		if err := db.UpsertVersion(&Version{PURL: "pkg:npm/lodash@1.0.0", PackagePURL: "pkg:npm/lodash"}); err != nil {
			t.Fatal(err)
		}
		latest := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
		// A zone east of UTC and a fractional second, as time.Now gives.
		older := time.Date(2026, 3, 1, 9, 0, 0, 123456000, time.FixedZone("", 3*60*60))
		for name, fetched := range map[string]time.Time{"a.tgz": older, "b.tgz": latest} {
			if err := db.UpsertArtifact(&Artifact{
				VersionPURL: "pkg:npm/lodash@1.0.0",
				Filename:    name,
				UpstreamURL: "https://example.test/" + name,
				StoragePath: sql.NullString{String: name, Valid: true},
				FetchedAt:   sql.NullTime{Time: fetched, Valid: true},
			}); err != nil {
				t.Fatal(err)
			}
		}

		listed, err := db.ListCachedPackages("", "cached_at", 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(listed) != 1 || !listed[0].CachedAt.Valid || !listed[0].CachedAt.Time.Equal(latest) {
			t.Errorf("ListCachedPackages cached_at = %+v, want %s", listed, latest)
		}

		found, err := db.SearchPackages("lodash", "", 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || !found[0].CachedAt.Valid || !found[0].CachedAt.Time.Equal(latest) {
			t.Errorf("SearchPackages cached_at = %+v, want %s", found, latest)
		}
	})
}
