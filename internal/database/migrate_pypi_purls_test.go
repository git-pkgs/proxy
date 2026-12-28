package database

import (
	"slices"
	"testing"
	"time"
)

func mustExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(db.Rebind(query), args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func column[T any](t *testing.T, db *DB, query string, args ...any) []T {
	t.Helper()
	var out []T
	if err := db.Select(&out, db.Rebind(query), args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// Records written before purl folded separators in a PyPI name are keyed
// pkg:pypi/zope.interface and pkg:pypi/zope_interface. The migration moves
// them to pkg:pypi/zope-interface, merging the two spellings.
func TestMigrateFoldsPyPIPURLs(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		seedUnfoldedPyPIRecords(t, db)
		mustExec(t, db, `DELETE FROM migrations WHERE name = '027_fold_pypi_purls'`)
		if err := db.MigrateSchema(); err != nil {
			t.Fatalf("MigrateSchema: %v", err)
		}
		// Running the body again finds nothing left to move.
		if err := migrateFoldPyPIPURLs(db); err != nil {
			t.Fatalf("second run: %v", err)
		}
		checkFoldedPyPIRecords(t, db)
	})
}

func seedUnfoldedPyPIRecords(t *testing.T, db *DB) {
	t.Helper()
	now := time.Now().UTC()
	published := now.Add(-48 * time.Hour)
	newer := now.Add(-time.Hour)

	for _, p := range []struct{ purl, name, license, description string }{
		{"pkg:pypi/zope.interface", "zope.interface", "MIT", ""},
		{"pkg:pypi/zope_interface", "zope_interface", "", "interfaces"},
		{"pkg:pypi/requests", "requests", "Apache-2.0", ""},
	} {
		var license, description any
		if p.license != "" {
			license = p.license
		}
		if p.description != "" {
			description = p.description
		}
		mustExec(t, db, `INSERT INTO packages (purl, ecosystem, name, license, description, created_at, updated_at)
			VALUES (?, 'pypi', ?, ?, ?, ?, ?)`, p.purl, p.name, license, description, now, now)
	}
	for _, v := range []struct {
		purl, pkg string
		published any
		integrity any
	}{
		{"pkg:pypi/zope.interface@1.0", "pkg:pypi/zope.interface", published, nil},
		{"pkg:pypi/zope_interface@1.0", "pkg:pypi/zope_interface", newer, "sha256-abc"},
		{"pkg:pypi/zope.interface@2.0", "pkg:pypi/zope.interface", nil, nil},
		{"pkg:pypi/requests@2.0", "pkg:pypi/requests", nil, nil},
	} {
		mustExec(t, db, `INSERT INTO versions (purl, package_purl, published_at, integrity, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)`, v.purl, v.pkg, v.published, v.integrity, now, now)
	}
	for _, a := range []struct{ version, file, path string }{
		{"pkg:pypi/zope.interface@1.0", "a.whl", "pypi/zope.interface/1.0/a.whl"},
		{"pkg:pypi/zope.interface@1.0", "b.tar.gz", ""}, // evicted: a record without a file
		{"pkg:pypi/zope_interface@1.0", "a.whl", "pypi/zope_interface/1.0/a.whl"},
		{"pkg:pypi/zope_interface@1.0", "b.tar.gz", "pypi/zope_interface/1.0/b.tar.gz"},
		{"pkg:pypi/zope.interface@2.0", "c.whl", "pypi/zope.interface/2.0/c.whl"},
		{"pkg:pypi/requests@2.0", "r.whl", "pypi/requests/2.0/r.whl"},
	} {
		var path, fetched, hash, size any
		if a.path != "" {
			path, fetched, hash, size = a.path, now, "sha256-"+a.file, int64(len(a.file))
		}
		mustExec(t, db, `INSERT INTO artifacts (version_purl, filename, upstream_url, storage_path, fetched_at, content_hash, size, created_at, updated_at)
			VALUES (?, ?, 'https://files.example/x', ?, ?, ?, ?, ?, ?)`, a.version, a.file, path, fetched, hash, size, now, now)
	}
	for _, c := range []struct {
		project       int
		purl, version string
	}{
		{1, "pkg:pypi/zope.interface", "1.0"},
		{1, "pkg:pypi/zope_interface", "1.0"},
		{2, "pkg:pypi/zope_interface", "1.0"},
	} {
		mustExec(t, db, `INSERT INTO project_components (project_id, package_purl, ecosystem, name, version)
			VALUES (?, ?, 'pypi', 'zope.interface', ?)`, c.project, c.purl, c.version)
	}

	mustExec(t, db, `UPDATE versions SET yanked = ? WHERE purl = 'pkg:pypi/zope_interface@1.0'`, true)

	// a.whl is cached under both spellings and b.tar.gz only under one.
	mustExec(t, db, `UPDATE artifacts SET hit_count = 3 WHERE storage_path = 'pypi/zope.interface/1.0/a.whl'`)
	mustExec(t, db, `UPDATE artifacts SET hit_count = 7 WHERE storage_path = 'pypi/zope_interface/1.0/a.whl'`)
	mustExec(t, db, `UPDATE artifacts SET hit_count = 5 WHERE storage_path = 'pypi/zope_interface/1.0/b.tar.gz'`)

	// Vulnerabilities are looked up by package name. CVE-1 is known under
	// both spellings, CVE-2 only under the one that is merged away.
	for _, v := range []struct{ id, name string }{
		{"CVE-1", "zope.interface"},
		{"CVE-1", "zope_interface"},
		{"CVE-2", "zope_interface"},
		{"CVE-3", "requests"},
	} {
		mustExec(t, db, `INSERT INTO vulnerabilities (vuln_id, ecosystem, package_name, severity, created_at, updated_at)
			VALUES (?, 'pypi', ?, 'HIGH', ?, ?)`, v.id, v.name, now, now)
	}
}

func checkFoldedPyPIRecords(t *testing.T, db *DB) {
	t.Helper()
	if got := column[string](t, db, `SELECT purl FROM packages ORDER BY purl`); !slices.Equal(got,
		[]string{"pkg:pypi/requests", "pkg:pypi/zope-interface"}) {
		t.Errorf("packages = %v, want requests and one zope-interface", got)
	}
	kept := column[struct {
		License     *string `db:"license"`
		Description *string `db:"description"`
	}](t, db, `SELECT license, description FROM packages WHERE purl = 'pkg:pypi/zope-interface'`)
	if len(kept) != 1 || kept[0].License == nil || *kept[0].License != "MIT" ||
		kept[0].Description == nil || *kept[0].Description != "interfaces" {
		t.Errorf("merged package = %+v, want license MIT and description interfaces", kept)
	}

	if got := column[string](t, db, `SELECT purl FROM versions ORDER BY purl`); !slices.Equal(got, []string{
		"pkg:pypi/requests@2.0", "pkg:pypi/zope-interface@1.0", "pkg:pypi/zope-interface@2.0"}) {
		t.Errorf("versions = %v", got)
	}
	merged := column[struct {
		Published *time.Time `db:"published_at"`
		Integrity *string    `db:"integrity"`
		Yanked    bool       `db:"yanked"`
	}](t, db, `SELECT published_at, integrity, yanked FROM versions WHERE purl = 'pkg:pypi/zope-interface@1.0'`)
	if len(merged) != 1 || merged[0].Published == nil || merged[0].Published.Sub(time.Now().Add(-time.Hour)).Abs() > time.Minute ||
		merged[0].Integrity == nil || *merged[0].Integrity != "sha256-abc" || !merged[0].Yanked {
		t.Errorf("merged version = %+v, want the later publish time, the integrity and the yank of both", merged)
	}
	if got := column[string](t, db, `SELECT DISTINCT package_purl FROM versions ORDER BY package_purl`); !slices.Equal(got,
		[]string{"pkg:pypi/requests", "pkg:pypi/zope-interface"}) {
		t.Errorf("version packages = %v", got)
	}

	if got := column[string](t, db, `SELECT version_purl || ' ' || filename FROM artifacts ORDER BY version_purl, filename`); !slices.Equal(got, []string{
		"pkg:pypi/requests@2.0 r.whl",
		"pkg:pypi/zope-interface@1.0 a.whl",
		"pkg:pypi/zope-interface@1.0 b.tar.gz",
		"pkg:pypi/zope-interface@2.0 c.whl",
	}) {
		t.Errorf("artifacts = %v", got)
	}
	// The copy of a.whl that lost the merge is queued, the one kept is not.
	if got := column[string](t, db, `SELECT path FROM pending_deletes`); !slices.Equal(got, []string{"pypi/zope_interface/1.0/a.whl"}) {
		t.Errorf("pending deletes = %v", got)
	}
	// b.tar.gz was evicted under one spelling and cached under the other:
	// the cached file stays recorded and is not queued.
	cached := column[struct {
		StoragePath *string    `db:"storage_path"`
		FetchedAt   *time.Time `db:"fetched_at"`
		ContentHash *string    `db:"content_hash"`
		Size        *int64     `db:"size"`
	}](t, db, `SELECT storage_path, fetched_at, content_hash, size FROM artifacts WHERE filename = 'b.tar.gz'`)
	if len(cached) != 1 || cached[0].StoragePath == nil || *cached[0].StoragePath != "pypi/zope_interface/1.0/b.tar.gz" ||
		cached[0].FetchedAt == nil || cached[0].ContentHash == nil || *cached[0].ContentHash != "sha256-b.tar.gz" ||
		cached[0].Size == nil || *cached[0].Size != int64(len("b.tar.gz")) {
		t.Errorf("b.tar.gz = %+v, want the cached copy kept with its path, fetch time, hash and size", cached)
	}
	// Hits from both copies are kept, whichever copy lost the merge.
	if got := column[int64](t, db, `SELECT hit_count FROM artifacts WHERE filename = 'a.whl' AND version_purl = 'pkg:pypi/zope-interface@1.0'`); !slices.Equal(got, []int64{10}) {
		t.Errorf("a.whl hit_count = %v, want 10", got)
	}
	if got := column[int64](t, db, `SELECT hit_count FROM artifacts WHERE filename = 'b.tar.gz'`); !slices.Equal(got, []int64{5}) {
		t.Errorf("b.tar.gz hit_count = %v, want 5", got)
	}
	// The merged-away name's vulnerabilities follow the surviving package.
	if got := column[string](t, db, `SELECT vuln_id || ' ' || package_name FROM vulnerabilities ORDER BY vuln_id, package_name`); !slices.Equal(got, []string{
		"CVE-1 zope.interface", "CVE-2 zope.interface", "CVE-3 requests"}) {
		t.Errorf("vulnerabilities = %v", got)
	}
	if got := column[string](t, db, `SELECT storage_path FROM artifacts WHERE filename = 'a.whl'`); !slices.Equal(got, []string{"pypi/zope.interface/1.0/a.whl"}) {
		t.Errorf("kept a.whl at %v, want the first copy's path unchanged", got)
	}

	if got := column[string](t, db, `SELECT project_id || ' ' || package_purl || ' ' || version FROM project_components ORDER BY project_id`); !slices.Equal(got, []string{
		"1 pkg:pypi/zope-interface 1.0", "2 pkg:pypi/zope-interface 1.0"}) {
		t.Errorf("project components = %v", got)
	}
}
