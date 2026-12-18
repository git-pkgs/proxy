package database

import (
	"testing"
)

// cachedArtifact returns what FindArtifact finds to serve from the cache.
func cachedArtifact(db *DB, packagePURL, versionPURL, filename string) (*CachedArtifact, error) {
	found, err := db.FindArtifact(packagePURL, versionPURL, filename)
	if err != nil {
		return nil, err
	}
	return found.Cached, nil
}

func TestFindArtifactRecord(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		const (
			packagePURL = "pkg:npm/lodash"
			versionPURL = "pkg:npm/lodash@4.17.21"
			filename    = "lodash-4.17.21.tgz"
		)
		found, err := db.FindArtifact(packagePURL, versionPURL, filename)
		if err != nil {
			t.Fatalf("FindArtifact without a record: %v", err)
		}
		if found == nil || found.Record != nil || found.Cached != nil {
			t.Fatalf("FindArtifact without a record = %+v, want an empty result", found)
		}

		seedCachedArtifactTestData(t, db, packagePURL, versionPURL, filename)
		found, err = db.FindArtifact(packagePURL, versionPURL, filename)
		if err != nil {
			t.Fatalf("FindArtifact: %v", err)
		}
		if found.Record == nil || found.Cached != nil {
			t.Fatalf("FindArtifact before caching = %+v, want the record alone", found)
		}
		if found.Record.UpstreamURL == "" || found.Record.StoragePath.Valid {
			t.Errorf("record = %+v, want its upstream URL and no storage path", found.Record)
		}

		if err := db.MarkArtifactCached(versionPURL, filename, "/cache/npm/"+filename,
			testContentHash, 12345, "application/gzip"); err != nil {
			t.Fatalf("MarkArtifactCached: %v", err)
		}
		found, err = db.FindArtifact("pkg:npm/other", versionPURL, filename)
		if err != nil {
			t.Fatalf("FindArtifact with another package: %v", err)
		}
		if found.Record == nil || found.Cached != nil {
			t.Fatalf("FindArtifact with another package = %+v, want the record alone", found)
		}
		if found.Record.StoragePath.String != "/cache/npm/"+filename || found.Record.Source != SourceUpstream {
			t.Errorf("record = %+v, want the cached path and source %q", found.Record, SourceUpstream)
		}

		if err := db.DiscardArtifact(versionPURL, filename, "/cache/npm/"+filename); err != nil {
			t.Fatalf("DiscardArtifact: %v", err)
		}
		found, err = db.FindArtifact(packagePURL, versionPURL, filename)
		if err != nil {
			t.Fatalf("FindArtifact after discard: %v", err)
		}
		if found.Record == nil || found.Cached != nil || found.Record.StoragePath.Valid {
			t.Fatalf("FindArtifact after discard = %+v, want the record without its object", found)
		}
	})
}
