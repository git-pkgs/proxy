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

// TestPruneVersionRacingWrites checks, on PostgreSQL, that a push or a held
// back version recorded while PruneVersion holds its locks is kept with its
// package: the write either waits for the prune and adds the package again,
// or the prune sees what it wrote. The test holds a lock on the version's
// artifact row, so the prune stops between its recheck and its deletes.
func TestPruneVersionRacingWrites(t *testing.T) {
	pkg := &Package{PURL: "pkg:npm/raced", Ecosystem: "npm", Name: "raced"}
	const pushed = "raced-1.0.0-pushed.tgz"
	pushes := func(oneFilePerVersion bool) func(db *DB, versionPURL string) error {
		return func(db *DB, versionPURL string) error {
			v := &Version{PURL: versionPURL, PackagePURL: pkg.PURL}
			return db.RecordLocalArtifact(pkg, v, oneFilePerVersion, localPush(versionPURL, pushed, "npm/raced/pushed"))
		}
	}
	for name, tc := range map[string]struct {
		write func(db *DB, versionPURL string) error
		check func(t *testing.T, db *DB, versionPURL string)
	}{
		"push": {
			write: pushes(false),
			check: checkPushKept(pkg.PURL, pushed),
		},
		"push of one file per version": {
			write: pushes(true),
			check: checkPushKept(pkg.PURL, pushed),
		},
		"withheld version": {
			write: func(db *DB, versionPURL string) error {
				return db.RecordWithheldVersion(pkg, versionPURL, time.Now())
			},
			check: func(t *testing.T, db *DB, versionPURL string) {
				if countRows(t, db, "versions", "purl", versionPURL) == 1 && countRows(t, db, "packages", "purl", pkg.PURL) != 1 {
					t.Error("held back version kept without its package")
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := createTestPostgresDB(t)
			if db == nil {
				t.Skip("PROXY_DATABASE_URL not set, skipping postgres test")
			}
			defer func() { _ = db.Close() }()

			now := time.Now()
			cutoff := now.Add(-90 * pruneDay)
			versionPURL := seedPruneVersion(t, db, "raced", "1.0.0", now.Add(-100*pruneDay), "evicted")
			maxID, err := db.MaxVersionID()
			if err != nil {
				t.Fatalf("MaxVersionID: %v", err)
			}
			candidates, err := db.GetMetadataPruneCandidates(0, maxID, cutoff)
			if err != nil || len(candidates) != 1 {
				t.Fatalf("candidates = %v, %v; want one", candidates, err)
			}

			blocker, err := db.Beginx()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback() }()
			if _, err := blocker.Exec(`SELECT 1 FROM artifacts WHERE version_purl = $1 FOR UPDATE`, versionPURL); err != nil {
				t.Fatalf("locking artifact: %v", err)
			}

			pruned := make(chan error, 1)
			go func() {
				_, err := db.PruneVersion(candidates[0], cutoff)
				pruned <- err
			}()
			waitForLockWaiters(t, db, 1, nil)

			written := make(chan error, 1)
			go func() { written <- tc.write(db, versionPURL) }()
			// The write either finishes now or waits for a lock the prune
			// holds; either way, let the prune go on.
			waitForLockWaiters(t, db, 2, written)
			if err := blocker.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-pruned; err != nil {
				t.Fatalf("PruneVersion: %v", err)
			}
			if err := <-written; err != nil {
				t.Fatalf("write: %v", err)
			}
			tc.check(t, db, versionPURL)
		})
	}
}

// checkPushKept checks that the pushed file is still found the way
// downloads look it up.
func checkPushKept(packagePURL, filename string) func(t *testing.T, db *DB, versionPURL string) {
	return func(t *testing.T, db *DB, versionPURL string) {
		t.Helper()
		cached, err := db.GetCachedArtifact(packagePURL, versionPURL, filename)
		if err != nil {
			t.Fatalf("GetCachedArtifact: %v", err)
		}
		if cached == nil {
			t.Errorf("pushed file lost: artifact %d, version %d, package %d rows",
				countRows(t, db, "artifacts", "filename", filename),
				countRows(t, db, "versions", "purl", versionPURL),
				countRows(t, db, "packages", "purl", packagePURL))
		}
	}
}

// waitForLockWaiters waits until n sessions wait for a lock, or done has a
// value, which is put back.
func waitForLockWaiters(t *testing.T, db *DB, n int, done chan error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			done <- err
			return
		default:
		}
		var waiting int
		if err := db.Get(&waiting, `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`); err != nil {
			t.Fatalf("reading lock waits: %v", err)
		}
		if waiting >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fewer than %d sessions waiting for a lock after 10s", n)
}

// TestPruneVersionRechecksImages checks that an image recorded for the
// package after the scan keeps the version, not only the package.
func TestPruneVersionRechecksImages(t *testing.T) {
	for table, record := range map[string]string{
		"image_manifests": `INSERT INTO image_manifests (package_purl, digest, refs, recorded_at) VALUES (?, 'sha256:a', '', 1)`,
		"image_tags":      `INSERT INTO image_tags (package_purl, tag, digest, seen_at) VALUES (?, 'latest', 'sha256:a', 1)`,
	} {
		t.Run(table, func(t *testing.T) {
			runWithBothDatabases(t, func(t *testing.T, db *DB) {
				now := time.Now()
				cutoff := now.Add(-90 * pruneDay)
				versionPURL := seedPruneVersion(t, db, "imaged", "1.0.0", now.Add(-100*pruneDay), "evicted")
				maxID, err := db.MaxVersionID()
				if err != nil {
					t.Fatalf("MaxVersionID: %v", err)
				}
				candidates, err := db.GetMetadataPruneCandidates(0, maxID, cutoff)
				if err != nil || len(candidates) != 1 {
					t.Fatalf("candidates = %v, %v; want one", candidates, err)
				}

				if _, err := db.Exec(db.Rebind(record), candidates[0].PackagePURL); err != nil {
					t.Fatalf("recording image: %v", err)
				}
				res, err := db.PruneVersion(candidates[0], cutoff)
				if err != nil {
					t.Fatalf("PruneVersion: %v", err)
				}
				if res != (PruneResult{}) || countRows(t, db, "versions", "purl", versionPURL) != 1 {
					t.Errorf("PruneVersion = %+v, want nothing deleted", res)
				}
			})
		})
	}
}

// TestPruneMetadataReadsWriteTimesInLocalTime checks that an artifact never
// requested counts from when it was evicted in a zone other than UTC:
// updated_at is written in local time, and PostgreSQL keeps only its wall
// clock.
func TestPruneMetadataReadsWriteTimesInLocalTime(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("UTC-8", -8*60*60)
	t.Cleanup(func() { time.Local = local })

	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		versionPURL := seedPruneVersion(t, db, "evicted-now", "1.0.0", time.Now(), "cached")
		if _, err := db.Exec(db.Rebind(`UPDATE artifacts SET last_accessed_at = NULL WHERE version_purl = ?`), versionPURL); err != nil {
			t.Fatal(err)
		}
		var art Artifact
		if err := db.Get(&art, db.Rebind(`SELECT * FROM artifacts WHERE version_purl = ?`), versionPURL); err != nil {
			t.Fatal(err)
		}
		if ok, err := db.ClearArtifactCache(versionPURL, art.Filename, art.StoragePath.String); err != nil || !ok {
			t.Fatalf("ClearArtifactCache = %t, %v", ok, err)
		}

		if pruned := pruneAll(t, db, time.Now().Add(-time.Hour)); len(pruned) != 0 {
			t.Errorf("pruned %v an hour after eviction, want nothing", pruned)
		}
		if pruned := pruneAll(t, db, time.Now().Add(time.Minute)); len(pruned) != 1 {
			t.Errorf("pruned %v once the period passed, want %s", pruned, versionPURL)
		}
	})
}
