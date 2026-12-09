package database

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

const pruneDay = 24 * time.Hour

// seedPruneVersion records name@version of npm with one artifact per entry
// of files, each "cached", "local" (a pushed file) or "evicted", and dates
// every artifact's access and update times to used.
func seedPruneVersion(t *testing.T, db *DB, name, version string, used time.Time, files ...string) string {
	t.Helper()
	pkgPURL := "pkg:npm/" + name
	versionPURL := pkgPURL + "@" + version
	if err := db.UpsertPackage(&Package{PURL: pkgPURL, Ecosystem: "npm", Name: name}); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	if err := db.UpsertVersion(&Version{PURL: versionPURL, PackagePURL: pkgPURL}); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}
	for i, kind := range files {
		filename := name + "-" + version + "-" + string(rune('a'+i)) + ".tgz"
		art := &Artifact{
			VersionPURL: versionPURL,
			Filename:    filename,
			UpstreamURL: "https://example.com/" + filename,
			StoragePath: sql.NullString{String: "npm/" + filename, Valid: true},
		}
		if err := db.UpsertArtifact(art); err != nil {
			t.Fatalf("UpsertArtifact: %v", err)
		}
		storagePath := "NULL"
		if kind == "cached" || kind == "local" {
			storagePath = "storage_path"
		}
		source := "source"
		if kind == "local" {
			source = "'local'"
		}
		_, err := db.Exec(db.Rebind(`UPDATE artifacts
			SET storage_path = `+storagePath+`, source = `+source+`,
			    last_accessed_at = ?, updated_at = ?, created_at = ?
			WHERE version_purl = ? AND filename = ?`),
			used.UTC(), used.UTC(), used.UTC(), versionPURL, filename)
		if err != nil {
			t.Fatalf("dating artifact: %v", err)
		}
	}
	return versionPURL
}

func countRows(t *testing.T, db *DB, table, column, value string) int {
	t.Helper()
	var n int
	if err := db.Get(&n, db.Rebind(`SELECT COUNT(*) FROM `+table+` WHERE `+column+` = ?`), value); err != nil {
		t.Fatalf("counting %s: %v", table, err)
	}
	return n
}

// pruneAll prunes every candidate as of cutoff, the way the maintenance
// sweep does.
func pruneAll(t *testing.T, db *DB, cutoff time.Time) []string {
	t.Helper()
	maxID, err := db.MaxVersionID()
	if err != nil {
		t.Fatalf("MaxVersionID: %v", err)
	}
	candidates, err := db.GetMetadataPruneCandidates(0, maxID, cutoff)
	if err != nil {
		t.Fatalf("GetMetadataPruneCandidates: %v", err)
	}
	var pruned []string
	for _, c := range candidates {
		res, err := db.PruneVersion(c, cutoff)
		if err != nil {
			t.Fatalf("PruneVersion(%s): %v", c.PURL, err)
		}
		if res.Version {
			pruned = append(pruned, c.PURL)
		}
	}
	return pruned
}

func TestPruneMetadataSelectsVersions(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		old := now.Add(-100 * pruneDay)
		recent := now.Add(-10 * pruneDay)
		cutoff := now.Add(-90 * pruneDay)

		evicted := seedPruneVersion(t, db, "evicted", "1.0.0", old, "evicted", "evicted")
		recentlyUsed := seedPruneVersion(t, db, "recent", "1.0.0", recent, "evicted")
		partlyCached := seedPruneVersion(t, db, "partly", "1.0.0", old, "evicted", "cached")
		pushed := seedPruneVersion(t, db, "pushed", "1.0.0", old, "local")
		noArtifacts := seedPruneVersion(t, db, "enriched", "1.0.0", old)
		listed := seedPruneVersion(t, db, "listed", "1.0.0", old, "evicted")
		image := seedPruneVersion(t, db, "image", "sha256:abc", old, "evicted")

		if err := db.SaveProject("app", "", "", now, []ProjectComponent{
			{PackagePURL: "pkg:npm/listed", Ecosystem: "npm", Name: "listed", Version: "1.0.0"},
		}); err != nil {
			t.Fatalf("SaveProject: %v", err)
		}
		if err := db.RecordImageTag("pkg:npm/image", "latest", "sha256:abc", now); err != nil {
			t.Fatalf("RecordImageTag: %v", err)
		}

		pruned := pruneAll(t, db, cutoff)
		if len(pruned) != 1 || pruned[0] != evicted {
			t.Fatalf("pruned %v, want only %s", pruned, evicted)
		}
		if n := countRows(t, db, "artifacts", "version_purl", evicted); n != 0 {
			t.Errorf("%d artifact rows left for %s", n, evicted)
		}
		if n := countRows(t, db, "packages", "purl", "pkg:npm/evicted"); n != 0 {
			t.Errorf("package of %s not deleted", evicted)
		}
		for _, kept := range []string{recentlyUsed, partlyCached, pushed, noArtifacts, listed, image} {
			if n := countRows(t, db, "versions", "purl", kept); n != 1 {
				t.Errorf("%s deleted", kept)
			}
			pkg := kept[:strings.LastIndex(kept, "@")]
			if n := countRows(t, db, "packages", "purl", pkg); n != 1 {
				t.Errorf("package %s deleted", pkg)
			}
		}
	})
}

func TestPruneMetadataKeepsPackageWithOtherVersions(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		cutoff := now.Add(-90 * pruneDay)
		gone := seedPruneVersion(t, db, "left-pad", "1.0.0", now.Add(-100*pruneDay), "evicted")
		seedPruneVersion(t, db, "left-pad", "2.0.0", now, "cached")

		pruned := pruneAll(t, db, cutoff)
		if len(pruned) != 1 || pruned[0] != gone {
			t.Fatalf("pruned %v, want only %s", pruned, gone)
		}
		if n := countRows(t, db, "packages", "purl", "pkg:npm/left-pad"); n != 1 {
			t.Error("package with a remaining version was deleted")
		}
	})
}

func TestPruneVersionRechecksBeforeDeleting(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		cutoff := now.Add(-90 * pruneDay)
		versionPURL := seedPruneVersion(t, db, "refetched", "1.0.0", now.Add(-100*pruneDay), "evicted")

		maxID, err := db.MaxVersionID()
		if err != nil {
			t.Fatalf("MaxVersionID: %v", err)
		}
		candidates, err := db.GetMetadataPruneCandidates(0, maxID, cutoff)
		if err != nil || len(candidates) != 1 {
			t.Fatalf("candidates = %v, %v; want one", candidates, err)
		}

		// The version is fetched again between the scan and the delete.
		if _, err := db.Exec(db.Rebind(`UPDATE artifacts SET storage_path = 'npm/x', last_accessed_at = ? WHERE version_purl = ?`),
			now.UTC(), versionPURL); err != nil {
			t.Fatalf("refetching: %v", err)
		}

		res, err := db.PruneVersion(candidates[0], cutoff)
		if err != nil {
			t.Fatalf("PruneVersion: %v", err)
		}
		if res.Version || res.Package || res.Artifacts != 0 {
			t.Errorf("PruneVersion = %+v, want nothing deleted", res)
		}
		if n := countRows(t, db, "versions", "purl", versionPURL); n != 1 {
			t.Error("refetched version deleted")
		}
	})
}
