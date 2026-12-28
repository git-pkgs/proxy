package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	testContentHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	testIntegrity   = "sha512-z4PhNX7vuL3xVChQ1m2AB9Yg5AULVxXcg/SpIdNs6c5H0NE8XYXysP+DGNKHfuwvY7kxvUdBeoGlODJ6+SfaPg=="
)

func TestCreateAndOpen(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	db, err := Create(dbPath)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	version, err := db.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion failed: %v", err)
	}
	if version != SchemaVersion {
		t.Errorf("expected schema version %d, got %d", SchemaVersion, version)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	db, err = Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	version, err = db.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion after reopen failed: %v", err)
	}
	if version != SchemaVersion {
		t.Errorf("expected schema version %d after reopen, got %d", SchemaVersion, version)
	}
}

func TestOpenOrCreate(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	db, err := OpenOrCreate(dbPath)
	if err != nil {
		t.Fatalf("OpenOrCreate (create) failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	db, err = OpenOrCreate(dbPath)
	if err != nil {
		t.Fatalf("OpenOrCreate (open) failed: %v", err)
	}
	defer func() { _ = db.Close() }()
}

func TestPackageCRUD(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		pkg := &Package{
			PURL:        "pkg:npm/lodash",
			Ecosystem:   "npm",
			Name:        "lodash",
			RegistryURL: sql.NullString{String: "https://registry.npmjs.org/lodash", Valid: true},
			Description: sql.NullString{String: "Lodash library", Valid: true},
		}

		err := db.UpsertPackage(pkg)
		if err != nil {
			t.Fatalf("UpsertPackage failed: %v", err)
		}

		got, err := db.GetPackageByPURL("pkg:npm/lodash")
		if err != nil {
			t.Fatalf("GetPackageByPURL failed: %v", err)
		}
		if got == nil {
			t.Fatal("expected package, got nil")
		}
		if got.Name != "lodash" {
			t.Errorf("expected name lodash, got %s", got.Name)
		}
		if got.Description.String != "Lodash library" {
			t.Errorf("expected description 'Lodash library', got %s", got.Description.String)
		}

		got, err = db.GetPackageByEcosystemName("npm", "lodash")
		if err != nil {
			t.Fatalf("GetPackageByEcosystemName failed: %v", err)
		}
		if got == nil {
			t.Fatal("expected package, got nil")
		}

		pkg.Description = sql.NullString{String: "Updated description", Valid: true}
		err = db.UpsertPackage(pkg)
		if err != nil {
			t.Fatalf("UpsertPackage (update) failed: %v", err)
		}

		got, err = db.GetPackageByPURL("pkg:npm/lodash")
		if err != nil {
			t.Fatalf("GetPackageByPURL after update failed: %v", err)
		}
		if got.Description.String != "Updated description" {
			t.Errorf("expected updated description, got %s", got.Description.String)
		}
	})
}

func TestVersionCRUD(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		pkg := &Package{
			PURL:        "pkg:npm/lodash",
			Ecosystem:   "npm",
			Name:        "lodash",
			RegistryURL: sql.NullString{String: "https://registry.npmjs.org/lodash", Valid: true},
		}
		err := db.UpsertPackage(pkg)
		if err != nil {
			t.Fatalf("UpsertPackage failed: %v", err)
		}

		v := &Version{
			PURL:        "pkg:npm/lodash@4.17.21",
			PackagePURL: "pkg:npm/lodash",
			Integrity:   sql.NullString{String: testIntegrity, Valid: true},
		}

		err = db.UpsertVersion(v)
		if err != nil {
			t.Fatalf("UpsertVersion failed: %v", err)
		}

		got, err := db.GetVersionByPURL("pkg:npm/lodash@4.17.21")
		if err != nil {
			t.Fatalf("GetVersionByPURL failed: %v", err)
		}
		if got == nil {
			t.Fatal("expected version, got nil")
		}
		if got.Version() != "4.17.21" {
			t.Errorf("expected version 4.17.21, got %s", got.Version())
		}

		versions, err := db.GetVersionsByPackagePURL("pkg:npm/lodash")
		if err != nil {
			t.Fatalf("GetVersionsByPackagePURL failed: %v", err)
		}
		if len(versions) != 1 {
			t.Errorf("expected 1 version, got %d", len(versions))
		}
	})
}

func TestArtifactCRUD(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		pkg := &Package{
			PURL:        "pkg:npm/lodash",
			Ecosystem:   "npm",
			Name:        "lodash",
			RegistryURL: sql.NullString{String: "https://registry.npmjs.org/lodash", Valid: true},
		}
		_ = db.UpsertPackage(pkg)

		versionPURL := "pkg:npm/lodash@4.17.21"
		v := &Version{
			PURL:        versionPURL,
			PackagePURL: "pkg:npm/lodash",
		}
		_ = db.UpsertVersion(v)

		a := &Artifact{
			VersionPURL: versionPURL,
			Filename:    "lodash-4.17.21.tgz",
			UpstreamURL: "https://registry.npmjs.org/lodash/-/lodash-4.17.21.tgz",
		}

		err := db.UpsertArtifact(a)
		if err != nil {
			t.Fatalf("UpsertArtifact failed: %v", err)
		}

		got, err := db.GetArtifact(versionPURL, "lodash-4.17.21.tgz")
		if err != nil {
			t.Fatalf("GetArtifact failed: %v", err)
		}
		if got == nil {
			t.Fatal("expected artifact, got nil")
		}
		if got.IsCached() {
			t.Error("expected artifact to not be cached yet")
		}

		err = db.MarkArtifactCached(versionPURL, "lodash-4.17.21.tgz", "/cache/npm/lodash-4.17.21.tgz", testContentHash, 12345, "application/gzip")
		if err != nil {
			t.Fatalf("MarkArtifactCached failed: %v", err)
		}

		got, err = db.GetArtifact(versionPURL, "lodash-4.17.21.tgz")
		if err != nil {
			t.Fatalf("GetArtifact after cache failed: %v", err)
		}
		if !got.IsCached() {
			t.Error("expected artifact to be cached")
		}
		if got.Size.Int64 != 12345 {
			t.Errorf("expected size 12345, got %d", got.Size.Int64)
		}

		got, err = db.GetArtifactByPath("/cache/npm/lodash-4.17.21.tgz")
		if err != nil {
			t.Fatalf("GetArtifactByPath failed: %v", err)
		}
		if got == nil {
			t.Fatal("expected artifact by path, got nil")
		}

		err = db.RecordArtifactHit(versionPURL, "lodash-4.17.21.tgz")
		if err != nil {
			t.Fatalf("RecordArtifactHit failed: %v", err)
		}

		got, err = db.GetArtifact(versionPURL, "lodash-4.17.21.tgz")
		if err != nil {
			t.Fatalf("GetArtifact after hit failed: %v", err)
		}
		if got.HitCount != 1 {
			t.Errorf("expected hit count 1, got %d", got.HitCount)
		}
	})
}

func TestFindArtifactCached(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		const (
			packagePURL = "pkg:npm/lodash"
			versionPURL = "pkg:npm/lodash@4.17.21"
			filename    = "lodash-4.17.21.tgz"
		)
		seedCachedArtifactTestData(t, db, packagePURL, versionPURL, filename)

		cached, err := cachedArtifact(db, packagePURL, versionPURL, filename)
		if err != nil {
			t.Fatalf("FindArtifact before cache failed: %v", err)
		}
		if cached != nil {
			t.Fatalf("expected no cached artifact, got %+v", cached)
		}

		if err := db.MarkArtifactCached(versionPURL, filename, "/cache/npm/"+filename,
			testContentHash, 12345, "application/gzip"); err != nil {
			t.Fatalf("MarkArtifactCached failed: %v", err)
		}

		cached, err = cachedArtifact(db, packagePURL, versionPURL, filename)
		if err != nil {
			t.Fatalf("FindArtifact failed: %v", err)
		}
		if cached == nil {
			t.Fatal("expected cached artifact, got nil")
		}
		if cached.Ecosystem != "npm" {
			t.Errorf("expected npm ecosystem, got %q", cached.Ecosystem)
		}
		if cached.StoragePath != "/cache/npm/"+filename {
			t.Errorf("expected cached storage path, got %q", cached.StoragePath)
		}
		if cached.Artifact.PURL != versionPURL {
			t.Errorf("expected cached PURL %q, got %q", versionPURL, cached.Artifact.PURL)
		}
		if cached.Artifact.Digest.String() != "sha256:"+testContentHash {
			t.Errorf("expected cached digest, got %q", cached.Artifact.Digest)
		}
		if cached.Artifact.Size != 12345 {
			t.Errorf("expected cached size 12345, got %d", cached.Artifact.Size)
		}
		if cached.Artifact.Filename != filename {
			t.Errorf("expected cached filename %q, got %q", filename, cached.Artifact.Filename)
		}
		if cached.Artifact.MediaType != "application/gzip" {
			t.Errorf("expected cached content type, got %q", cached.Artifact.MediaType)
		}
		if cached.Integrity.String != testIntegrity {
			t.Errorf("expected cached integrity, got %q", cached.Integrity.String)
		}

		cached, err = cachedArtifact(db, "pkg:npm/other", versionPURL, filename)
		if err != nil {
			t.Fatalf("FindArtifact with wrong package failed: %v", err)
		}
		if cached != nil {
			t.Fatalf("expected package mismatch to miss cache, got %+v", cached)
		}
	})
}

func seedCachedArtifactTestData(t *testing.T, db *DB, packagePURL, versionPURL, filename string) {
	t.Helper()

	if err := db.UpsertPackage(&Package{PURL: packagePURL, Ecosystem: "npm", Name: "lodash"}); err != nil {
		t.Fatalf("UpsertPackage failed: %v", err)
	}
	if err := db.UpsertVersion(&Version{
		PURL:        versionPURL,
		PackagePURL: packagePURL,
		Integrity:   sql.NullString{String: testIntegrity, Valid: true},
	}); err != nil {
		t.Fatalf("UpsertVersion failed: %v", err)
	}
	if err := db.UpsertArtifact(&Artifact{
		VersionPURL: versionPURL,
		Filename:    filename,
		UpstreamURL: "https://registry.npmjs.org/lodash/-/" + filename,
	}); err != nil {
		t.Fatalf("UpsertArtifact failed: %v", err)
	}
}

func TestCacheManagement(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		pkg := &Package{
			PURL:        "pkg:npm/test",
			Ecosystem:   "npm",
			Name:        "test",
			RegistryURL: sql.NullString{String: "https://registry.npmjs.org/test", Valid: true},
		}
		_ = db.UpsertPackage(pkg)

		for i := 1; i <= 3; i++ {
			versionPURL := "pkg:npm/test@1.0." + string(rune('0'+i))
			v := &Version{
				PURL:        versionPURL,
				PackagePURL: "pkg:npm/test",
			}
			_ = db.UpsertVersion(v)

			a := &Artifact{
				VersionPURL: versionPURL,
				Filename:    "test.tgz",
				UpstreamURL: "https://example.com/test.tgz",
				StoragePath: sql.NullString{String: "/cache/test" + string(rune('0'+i)) + ".tgz", Valid: true},
				Size:        sql.NullInt64{Int64: int64(i * 1000), Valid: true},
				FetchedAt:   sql.NullTime{Time: time.Now(), Valid: true},
			}
			_ = db.UpsertArtifact(a)
		}

		total, err := db.GetTotalCacheSize()
		if err != nil {
			t.Fatalf("GetTotalCacheSize failed: %v", err)
		}
		if total != 6000 {
			t.Errorf("expected total size 6000, got %d", total)
		}

		count, err := db.GetCachedArtifactCount()
		if err != nil {
			t.Fatalf("GetCachedArtifactCount failed: %v", err)
		}
		if count != 3 {
			t.Errorf("expected 3 cached artifacts, got %d", count)
		}

		lru, err := db.GetLeastRecentlyUsedArtifacts(2)
		if err != nil {
			t.Fatalf("GetLeastRecentlyUsedArtifacts failed: %v", err)
		}
		if len(lru) != 2 {
			t.Errorf("expected 2 LRU artifacts, got %d", len(lru))
		}
	})
}

func TestExists(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	if Exists(dbPath) {
		t.Error("expected file to not exist")
	}

	f, _ := os.Create(dbPath)
	_ = f.Close()

	if !Exists(dbPath) {
		t.Error("expected file to exist")
	}
}

func TestGetCacheStats(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		stats, err := db.GetCacheStats()
		if err != nil {
			t.Fatalf("GetCacheStats failed: %v", err)
		}
		if stats.TotalPackages != 0 {
			t.Errorf("expected 0 packages, got %d", stats.TotalPackages)
		}

		for _, eco := range []string{"npm", "cargo"} {
			for i := 1; i <= 2; i++ {
				name := eco + "-pkg" + string(rune('0'+i))
				pkgPURL := "pkg:" + eco + "/" + name
				pkg := &Package{
					PURL:        pkgPURL,
					Ecosystem:   eco,
					Name:        name,
					RegistryURL: sql.NullString{String: "https://example.com/" + name, Valid: true},
				}
				_ = db.UpsertPackage(pkg)

				versionPURL := pkgPURL + "@1.0.0"
				v := &Version{
					PURL:        versionPURL,
					PackagePURL: pkgPURL,
				}
				_ = db.UpsertVersion(v)

				a := &Artifact{
					VersionPURL: versionPURL,
					Filename:    name + ".tgz",
					UpstreamURL: "https://example.com/" + name + ".tgz",
					StoragePath: sql.NullString{String: "/cache/" + name + ".tgz", Valid: true},
					Size:        sql.NullInt64{Int64: 1000, Valid: true},
					HitCount:    int64(i),
					FetchedAt:   sql.NullTime{Time: time.Now(), Valid: true},
				}
				_ = db.UpsertArtifact(a)
			}
		}

		stats, err = db.GetCacheStats()
		if err != nil {
			t.Fatalf("GetCacheStats failed: %v", err)
		}
		if stats.TotalPackages != 4 {
			t.Errorf("expected 4 packages, got %d", stats.TotalPackages)
		}
		if stats.TotalVersions != 4 {
			t.Errorf("expected 4 versions, got %d", stats.TotalVersions)
		}
		if stats.TotalArtifacts != 4 {
			t.Errorf("expected 4 artifacts, got %d", stats.TotalArtifacts)
		}
		if stats.TotalSize != 4000 {
			t.Errorf("expected size 4000, got %d", stats.TotalSize)
		}
		if stats.TotalHits != 6 {
			t.Errorf("expected 6 hits, got %d", stats.TotalHits)
		}
		if stats.EcosystemCounts["npm"] != 2 {
			t.Errorf("expected 2 npm packages, got %d", stats.EcosystemCounts["npm"])
		}
		if stats.EcosystemCounts["cargo"] != 2 {
			t.Errorf("expected 2 cargo packages, got %d", stats.EcosystemCounts["cargo"])
		}
	})
}

func TestGetMostPopularPackages(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		for i := 1; i <= 3; i++ {
			pkgPURL := "pkg:npm/pkg" + string(rune('0'+i))
			pkg := &Package{
				PURL:        pkgPURL,
				Ecosystem:   "npm",
				Name:        "pkg" + string(rune('0'+i)),
				RegistryURL: sql.NullString{String: "https://example.com", Valid: true},
			}
			_ = db.UpsertPackage(pkg)

			versionPURL := pkgPURL + "@1.0.0"
			v := &Version{
				PURL:        versionPURL,
				PackagePURL: pkgPURL,
			}
			_ = db.UpsertVersion(v)

			a := &Artifact{
				VersionPURL: versionPURL,
				Filename:    "test.tgz",
				UpstreamURL: "https://example.com/test.tgz",
				StoragePath: sql.NullString{String: "/cache/test" + string(rune('0'+i)), Valid: true},
				Size:        sql.NullInt64{Int64: int64(i * 100), Valid: true},
				HitCount:    int64(i * 10),
			}
			_ = db.UpsertArtifact(a)
		}

		popular, err := db.GetMostPopularPackages(2)
		if err != nil {
			t.Fatalf("GetMostPopularPackages failed: %v", err)
		}
		if len(popular) != 2 {
			t.Fatalf("expected 2 packages, got %d", len(popular))
		}
		if popular[0].Hits != 30 {
			t.Errorf("expected first package to have 30 hits, got %d", popular[0].Hits)
		}
		if popular[1].Hits != 20 {
			t.Errorf("expected second package to have 20 hits, got %d", popular[1].Hits)
		}
	})
}

func TestGetRecentlyCachedPackages(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		for i := 1; i <= 3; i++ {
			pkgPURL := "pkg:npm/recent" + string(rune('0'+i))
			pkg := &Package{
				PURL:        pkgPURL,
				Ecosystem:   "npm",
				Name:        "recent" + string(rune('0'+i)),
				RegistryURL: sql.NullString{String: "https://example.com", Valid: true},
			}
			_ = db.UpsertPackage(pkg)

			versionPURL := pkgPURL + "@1.0.0"
			v := &Version{
				PURL:        versionPURL,
				PackagePURL: pkgPURL,
			}
			_ = db.UpsertVersion(v)

			a := &Artifact{
				VersionPURL: versionPURL,
				Filename:    "test.tgz",
				UpstreamURL: "https://example.com/test.tgz",
				StoragePath: sql.NullString{String: "/cache/recent" + string(rune('0'+i)), Valid: true},
				Size:        sql.NullInt64{Int64: 1000, Valid: true},
				FetchedAt:   sql.NullTime{Time: now.Add(time.Duration(-i) * time.Hour), Valid: true},
			}
			_ = db.UpsertArtifact(a)
		}

		recent, err := db.GetRecentlyCachedPackages(2)
		if err != nil {
			t.Fatalf("GetRecentlyCachedPackages failed: %v", err)
		}
		if len(recent) != 2 {
			t.Fatalf("expected 2 packages, got %d", len(recent))
		}
		if recent[0].Name != "recent1" {
			t.Errorf("expected first recent package to be recent1, got %s", recent[0].Name)
		}

		// SQLite reads a negative limit as no limit; Postgres rejects it.
		if db.Dialect() != DialectPostgres {
			recent, err = db.GetRecentlyCachedPackages(-1)
			if err != nil || len(recent) != 3 {
				t.Errorf("limit -1 gave %d packages, %v; want all 3", len(recent), err)
			}
		}
	})
}

func TestPostgresConnection(t *testing.T) {
	url := os.Getenv("PROXY_DATABASE_URL")
	if url == "" {
		t.Skip("PROXY_DATABASE_URL not set, skipping postgres connection test")
	}

	db, err := OpenPostgresOrCreate(url)
	if err != nil {
		t.Fatalf("OpenPostgresOrCreate failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	if db.Dialect() != DialectPostgres {
		t.Errorf("expected postgres dialect, got %s", db.Dialect())
	}

	version, err := db.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion failed: %v", err)
	}
	if version != SchemaVersion {
		t.Errorf("expected schema version %d, got %d", SchemaVersion, version)
	}
}

func createTestDB(t *testing.T) *DB {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	db, err := Create(dbPath)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	return db
}

func createTestPostgresDB(t *testing.T) *DB {
	t.Helper()
	url := os.Getenv("PROXY_DATABASE_URL")
	if url == "" {
		return nil
	}

	db, err := OpenPostgres(url)
	if err != nil {
		t.Fatalf("OpenPostgres failed: %v", err)
	}

	// Drop and recreate every table CreateSchema creates for clean test state;
	// leftover migration records make the next CreateSchema fail on the
	// migrations primary key.
	tables := []string{"artifacts", "pending_deletes", "versions", "packages", "vulnerabilities", "metadata_cache", "metadata_dates", "image_manifests", "image_tags", "job_runs", "fetch_leases", "upstream_holds", "metadata_snapshots", "projects", "project_components", "migrations", "schema_info"}
	for _, table := range tables {
		_, _ = db.Exec("DROP TABLE IF EXISTS " + table + " CASCADE")
	}

	if err := db.CreateSchema(); err != nil {
		_ = db.Close()
		t.Fatalf("CreateSchema failed: %v", err)
	}

	return db
}

func runWithBothDatabases(t *testing.T, testFunc func(t *testing.T, db *DB)) {
	t.Run("sqlite", func(t *testing.T) {
		db := createTestDB(t)
		defer func() { _ = db.Close() }()
		testFunc(t, db)
	})

	t.Run("postgres", func(t *testing.T) {
		db := createTestPostgresDB(t)
		if db == nil {
			t.Skip("PROXY_DATABASE_URL not set, skipping postgres test")
		}
		defer func() { _ = db.Close() }()
		testFunc(t, db)
	})
}

// TestMigrationFromOldSchema tests that we can migrate from an old schema
// that's missing columns like enriched_at, registry_url, etc.
func TestMigrationFromOldSchema(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "old.db")

	// Create a database with old schema (missing new columns)
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}

	oldSchema := `
	CREATE TABLE packages (
		id INTEGER PRIMARY KEY,
		purl TEXT NOT NULL,
		ecosystem TEXT NOT NULL,
		name TEXT NOT NULL,
		latest_version TEXT,
		license TEXT,
		description TEXT,
		homepage TEXT,
		repository_url TEXT,
		created_at DATETIME,
		updated_at DATETIME
	);
	CREATE UNIQUE INDEX idx_packages_purl ON packages(purl);

	CREATE TABLE versions (
		id INTEGER PRIMARY KEY,
		purl TEXT NOT NULL,
		package_purl TEXT NOT NULL,
		license TEXT,
		published_at DATETIME,
		created_at DATETIME,
		updated_at DATETIME
	);
	CREATE UNIQUE INDEX idx_versions_purl ON versions(purl);

	CREATE TABLE artifacts (
		id INTEGER PRIMARY KEY,
		version_purl TEXT NOT NULL,
		filename TEXT NOT NULL,
		upstream_url TEXT NOT NULL,
		storage_path TEXT,
		content_hash TEXT,
		size INTEGER,
		content_type TEXT,
		fetched_at DATETIME,
		hit_count INTEGER DEFAULT 0,
		last_accessed_at DATETIME,
		created_at DATETIME,
		updated_at DATETIME
	);
	CREATE UNIQUE INDEX idx_artifacts_version_filename ON artifacts(version_purl, filename);

	CREATE TABLE schema_info (version INTEGER NOT NULL);
	INSERT INTO schema_info (version) VALUES (1);
	`

	if _, err := sqlDB.Exec(oldSchema); err != nil {
		t.Fatalf("failed to create old schema: %v", err)
	}

	// Insert test data
	now := time.Now()
	_, err = sqlDB.Exec(`
		INSERT INTO packages (purl, ecosystem, name, latest_version, license, created_at, updated_at)
		VALUES ('pkg:npm/test-package', 'npm', 'test-package', '1.0.0', 'MIT', ?, ?)
	`, now, now)
	if err != nil {
		t.Fatalf("failed to insert test package: %v", err)
	}

	_, err = sqlDB.Exec(`
		INSERT INTO versions (purl, package_purl, license, created_at, updated_at)
		VALUES ('pkg:npm/test-package@1.0.0', 'pkg:npm/test-package', 'MIT', ?, ?)
	`, now, now)
	if err != nil {
		t.Fatalf("failed to insert test version: %v", err)
	}

	_, err = sqlDB.Exec(`
		INSERT INTO artifacts (version_purl, filename, upstream_url, storage_path, size, fetched_at, hit_count, created_at, updated_at)
		VALUES ('pkg:npm/test-package@1.0.0', 'test-package-1.0.0.tgz', 'https://registry.npmjs.org/test-package/-/test-package-1.0.0.tgz', '/path/to/artifact', 1024, ?, 5, ?, ?)
	`, now, now, now)
	if err != nil {
		t.Fatalf("failed to insert test artifact: %v", err)
	}

	if err := sqlDB.Close(); err != nil {
		t.Fatalf("failed to close database: %v", err)
	}

	// Open with our DB wrapper
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Queries that require new columns should fail without migration
	if _, err := db.GetEnrichmentStats(); err == nil {
		t.Error("GetEnrichmentStats: expected error querying enriched_at column, got nil")
	}
	if _, err := db.GetPackageByEcosystemName("npm", "test-package"); err == nil {
		t.Error("GetPackageByEcosystemName: expected error querying registry_url column, got nil")
	}
	// SearchPackages should work even with old schema because it uses sql.NullString
	if _, err := db.SearchPackages("test", "", 10, 0); err != nil {
		t.Errorf("SearchPackages: unexpected error with old schema: %v", err)
	}

	// Run migration
	if err := db.MigrateSchema(); err != nil {
		t.Fatalf("MigrateSchema failed: %v", err)
	}

	// Verify queries work after migration
	stats, err := db.GetEnrichmentStats()
	if err != nil {
		t.Errorf("GetEnrichmentStats failed after migration: %v", err)
	}
	if stats == nil {
		t.Error("GetEnrichmentStats returned nil after migration")
	}

	pkg, err := db.GetPackageByEcosystemName("npm", "test-package")
	if err != nil {
		t.Errorf("GetPackageByEcosystemName failed after migration: %v", err)
	}
	if pkg == nil {
		t.Fatal("GetPackageByEcosystemName returned nil after migration")
	}
	if pkg.Name != "test-package" {
		t.Errorf("expected package name test-package, got %s", pkg.Name)
	}

	if has, err := db.HasTable("pending_deletes"); err != nil || !has {
		t.Errorf("pending_deletes table missing after migration (err %v)", err)
	}

	// Verify migrations were recorded
	applied, err := db.appliedMigrations()
	if err != nil {
		t.Fatalf("appliedMigrations failed: %v", err)
	}
	for _, m := range migrations {
		if !applied[m.name] {
			t.Errorf("migration %s not recorded as applied", m.name)
		}
	}

	// Running again should be a no-op
	if err := db.MigrateSchema(); err != nil {
		t.Fatalf("second MigrateSchema failed: %v", err)
	}
}

func TestFreshDatabaseRecordsMigrations(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fresh.db")

	db, err := Create(dbPath)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	applied, err := db.appliedMigrations()
	if err != nil {
		t.Fatalf("appliedMigrations failed: %v", err)
	}

	for _, m := range migrations {
		if !applied[m.name] {
			t.Errorf("migration %s not recorded in fresh database", m.name)
		}
	}
}

func TestMigrateSchemaSkipsApplied(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	db, err := Create(dbPath)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	// All migrations are already recorded from Create. Running MigrateSchema
	// should return without running any migration functions.
	if err := db.MigrateSchema(); err != nil {
		t.Fatalf("MigrateSchema failed: %v", err)
	}

	// Verify count hasn't changed (no duplicate inserts)
	var count int
	if err := db.Get(&count, "SELECT COUNT(*) FROM migrations"); err != nil {
		t.Fatalf("counting migrations failed: %v", err)
	}
	if count != len(migrations) {
		t.Errorf("expected %d migrations, got %d", len(migrations), count)
	}
}

func TestMigrateSchemaUpgradeFromFullyMigrated(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "existing.db")

	// Simulate an existing proxy database that has the full current schema
	// but no migrations table (i.e. it was running the previous version).
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}

	if _, err := sqlDB.Exec(schemaSQLite); err != nil {
		t.Fatalf("failed to create schema: %v", err)
	}
	// Drop the migrations table that schemaSQLite now includes
	if _, err := sqlDB.Exec("DROP TABLE migrations"); err != nil {
		t.Fatalf("failed to drop migrations table: %v", err)
	}
	if _, err := sqlDB.Exec("INSERT INTO schema_info (version) VALUES (1)"); err != nil {
		t.Fatalf("failed to set schema version: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("failed to close database: %v", err)
	}

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	// This should create the migrations table and record all migrations
	// without altering any tables (everything already exists).
	if err := db.MigrateSchema(); err != nil {
		t.Fatalf("MigrateSchema failed: %v", err)
	}

	applied, err := db.appliedMigrations()
	if err != nil {
		t.Fatalf("appliedMigrations failed: %v", err)
	}
	for _, m := range migrations {
		if !applied[m.name] {
			t.Errorf("migration %s not recorded after upgrade", m.name)
		}
	}

	// Second run should be the fast path (single SELECT)
	if err := db.MigrateSchema(); err != nil {
		t.Fatalf("second MigrateSchema failed: %v", err)
	}
}

func TestConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	db, err := Create(dbPath)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	pkg := &Package{
		PURL:      "pkg:npm/test",
		Ecosystem: "npm",
		Name:      "test",
	}
	if err := db.UpsertPackage(pkg); err != nil {
		t.Fatalf("UpsertPackage failed: %v", err)
	}

	ver := &Version{
		PURL:        "pkg:npm/test@1.0.0",
		PackagePURL: pkg.PURL,
	}
	if err := db.UpsertVersion(ver); err != nil {
		t.Fatalf("UpsertVersion failed: %v", err)
	}

	done := make(chan error, 10)
	for i := 0; i < 10; i++ {
		go func() {
			artifact := &Artifact{
				VersionPURL: ver.PURL,
				Filename:    "test.tgz",
				UpstreamURL: "https://example.com/test.tgz",
			}
			if err := db.UpsertArtifact(artifact); err != nil {
				done <- err
				return
			}
			done <- nil
		}()
	}

	for i := 0; i < 10; i++ {
		if err := <-done; err != nil {
			t.Errorf("concurrent write %d failed: %v", i, err)
		}
	}
}

func TestSearchPackagesWithNulls(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	db, err := Create(dbPath)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	pkg := &Package{
		PURL:      "pkg:npm/test-package",
		Ecosystem: "npm",
		Name:      "test-package",
	}
	if err := db.UpsertPackage(pkg); err != nil {
		t.Fatalf("UpsertPackage failed: %v", err)
	}

	ver := &Version{
		PURL:        "pkg:npm/test-package@1.0.0",
		PackagePURL: pkg.PURL,
	}
	if err := db.UpsertVersion(ver); err != nil {
		t.Fatalf("UpsertVersion failed: %v", err)
	}

	artifact := &Artifact{
		VersionPURL: ver.PURL,
		Filename:    "test-package-1.0.0.tgz",
		UpstreamURL: "https://registry.npmjs.org/test-package/-/test-package-1.0.0.tgz",
		StoragePath: sql.NullString{String: "./cache/test.tgz", Valid: true},
		Size:        sql.NullInt64{Int64: 1024, Valid: true},
		FetchedAt:   sql.NullTime{Time: time.Now(), Valid: true},
		HitCount:    5,
	}
	if err := db.UpsertArtifact(artifact); err != nil {
		t.Fatalf("UpsertArtifact failed: %v", err)
	}

	results, err := db.SearchPackages("test", "", 10, 0)
	if err != nil {
		t.Fatalf("SearchPackages failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}

	result := results[0]
	if result.Ecosystem != "npm" {
		t.Errorf("expected ecosystem npm, got %s", result.Ecosystem)
	}
	if result.Name != "test-package" {
		t.Errorf("expected name test-package, got %s", result.Name)
	}
	if result.LatestVersion.Valid {
		t.Errorf("expected LatestVersion to be null, got %s", result.LatestVersion.String)
	}
	if result.License.Valid {
		t.Errorf("expected License to be null, got %s", result.License.String)
	}
	if result.Hits != 5 {
		t.Errorf("expected 5 hits, got %d", result.Hits)
	}
}

func TestSearchPackagesWithValues(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	db, err := Create(dbPath)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	pkg := &Package{
		PURL:          "pkg:npm/licensed-package",
		Ecosystem:     "npm",
		Name:          "licensed-package",
		LatestVersion: sql.NullString{String: "2.0.0", Valid: true},
		License:       sql.NullString{String: "MIT", Valid: true},
	}
	if err := db.UpsertPackage(pkg); err != nil {
		t.Fatalf("UpsertPackage failed: %v", err)
	}

	ver := &Version{
		PURL:        "pkg:npm/licensed-package@1.0.0",
		PackagePURL: pkg.PURL,
	}
	if err := db.UpsertVersion(ver); err != nil {
		t.Fatalf("UpsertVersion failed: %v", err)
	}

	artifact := &Artifact{
		VersionPURL: ver.PURL,
		Filename:    "licensed-package-1.0.0.tgz",
		UpstreamURL: "https://registry.npmjs.org/licensed-package/-/licensed-package-1.0.0.tgz",
		StoragePath: sql.NullString{String: "./cache/licensed.tgz", Valid: true},
		Size:        sql.NullInt64{Int64: 2048, Valid: true},
		FetchedAt:   sql.NullTime{Time: time.Now(), Valid: true},
		HitCount:    10,
	}
	if err := db.UpsertArtifact(artifact); err != nil {
		t.Fatalf("UpsertArtifact failed: %v", err)
	}

	results, err := db.SearchPackages("licensed", "", 10, 0)
	if err != nil {
		t.Fatalf("SearchPackages failed: %v", err)
	}

	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}

	result := results[0]
	if result.Ecosystem != "npm" {
		t.Errorf("expected ecosystem npm, got %s", result.Ecosystem)
	}
	if result.Name != "licensed-package" {
		t.Errorf("expected name licensed-package, got %s", result.Name)
	}
	if !result.LatestVersion.Valid || result.LatestVersion.String != "2.0.0" {
		t.Errorf("expected LatestVersion 2.0.0, got valid=%v value=%s", result.LatestVersion.Valid, result.LatestVersion.String)
	}
	if !result.License.Valid || result.License.String != "MIT" {
		t.Errorf("expected License MIT, got valid=%v value=%s", result.License.Valid, result.License.String)
	}
	if result.Hits != 10 {
		t.Errorf("expected 10 hits, got %d", result.Hits)
	}
}

func BenchmarkMigrateSchemaFullyMigrated(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench.db")

	db, err := Create(dbPath)
	if err != nil {
		b.Fatalf("Create failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	// First call to ensure everything is migrated
	if err := db.MigrateSchema(); err != nil {
		b.Fatalf("initial MigrateSchema failed: %v", err)
	}

	b.ResetTimer()
	for b.Loop() {
		if err := db.MigrateSchema(); err != nil {
			b.Fatalf("MigrateSchema failed: %v", err)
		}
	}
}

func TestVersionPublishedAtPreserved(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		publishedAt := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

		if err := db.SetVersionPublishedAt("pkg:npm/leftpad@1.0.0", "pkg:npm/leftpad", publishedAt); err != nil {
			t.Fatalf("SetVersionPublishedAt failed: %v", err)
		}

		got, err := db.GetVersionByPURL("pkg:npm/leftpad@1.0.0")
		if err != nil || got == nil {
			t.Fatalf("GetVersionByPURL failed: %v", err)
		}
		if !got.PublishedAt.Valid || !got.PublishedAt.Time.Equal(publishedAt) {
			t.Fatalf("PublishedAt = %v, want %v", got.PublishedAt, publishedAt)
		}

		// An upsert that carries no publish time (the artifact cache path)
		// must not erase the stored value.
		if err := db.UpsertVersion(&Version{
			PURL:        "pkg:npm/leftpad@1.0.0",
			PackagePURL: "pkg:npm/leftpad",
		}); err != nil {
			t.Fatalf("UpsertVersion failed: %v", err)
		}

		got, err = db.GetVersionByPURL("pkg:npm/leftpad@1.0.0")
		if err != nil || got == nil {
			t.Fatalf("GetVersionByPURL after upsert failed: %v", err)
		}
		if !got.PublishedAt.Valid || !got.PublishedAt.Time.Equal(publishedAt) {
			t.Fatalf("PublishedAt after null upsert = %v, want %v preserved", got.PublishedAt, publishedAt)
		}

		// An upsert that does carry a publish time still updates it.
		later := publishedAt.Add(24 * time.Hour)
		if err := db.UpsertVersion(&Version{
			PURL:        "pkg:npm/leftpad@1.0.0",
			PackagePURL: "pkg:npm/leftpad",
			PublishedAt: sql.NullTime{Time: later, Valid: true},
		}); err != nil {
			t.Fatalf("UpsertVersion with publish time failed: %v", err)
		}

		got, err = db.GetVersionByPURL("pkg:npm/leftpad@1.0.0")
		if err != nil || got == nil {
			t.Fatalf("GetVersionByPURL after second upsert failed: %v", err)
		}
		if !got.PublishedAt.Valid || !got.PublishedAt.Time.Equal(later) {
			t.Fatalf("PublishedAt after valued upsert = %v, want %v", got.PublishedAt, later)
		}
	})
}

func TestGetFetchedVersionPURLs(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		const pkg = "pkg:npm/leftpad"
		for _, v := range []string{"1.0.0", "2.0.0", "3.0.0"} {
			if err := db.UpsertVersion(&Version{PURL: pkg + "@" + v, PackagePURL: pkg}); err != nil {
				t.Fatalf("UpsertVersion: %v", err)
			}
		}
		if err := db.UpsertVersion(&Version{PURL: "pkg:npm/other@1.0.0", PackagePURL: "pkg:npm/other"}); err != nil {
			t.Fatalf("UpsertVersion: %v", err)
		}
		artifacts := []Artifact{
			{VersionPURL: pkg + "@1.0.0", Filename: "leftpad-1.0.0.tgz", UpstreamURL: "https://example.com/1",
				StoragePath: sql.NullString{String: "npm/leftpad-1.0.0.tgz", Valid: true}},
			// Evicted: the row stays without a storage path.
			{VersionPURL: pkg + "@2.0.0", Filename: "leftpad-2.0.0.tgz", UpstreamURL: "https://example.com/2"},
			{VersionPURL: "pkg:npm/other@1.0.0", Filename: "other-1.0.0.tgz", UpstreamURL: "https://example.com/3"},
		}
		for i := range artifacts {
			if err := db.UpsertArtifact(&artifacts[i]); err != nil {
				t.Fatalf("UpsertArtifact: %v", err)
			}
		}

		got, err := db.GetFetchedVersionPURLs(pkg)
		if err != nil {
			t.Fatalf("GetFetchedVersionPURLs: %v", err)
		}
		want := map[string]bool{pkg + "@1.0.0": true, pkg + "@2.0.0": true}
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for purl := range want {
			if !got[purl] {
				t.Errorf("missing %s in %v", purl, got)
			}
		}
	})
}

// Publish times are written in UTC whatever zone the caller's time is in, so
// a TIMESTAMP column without a zone reads back the same instant.
func TestVersionPublishedAtIsUTC(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skipf("time zone data unavailable: %v", err)
	}
	prev := time.Local
	time.Local = tokyo
	t.Cleanup(func() { time.Local = prev })

	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		written := time.Date(2026, 10, 10, 21, 0, 1, 0, tokyo)
		want := written.UTC()
		check := func(purl string) {
			t.Helper()
			got, err := db.GetVersionByPURL(purl)
			if err != nil || got == nil || !got.PublishedAt.Valid {
				t.Fatalf("GetVersionByPURL(%s) = %+v, %v", purl, got, err)
			}
			// Postgres reads TIMESTAMP back as a fixed +0000 zone rather
			// than time.UTC, so compare the offset.
			if _, offset := got.PublishedAt.Time.Zone(); !got.PublishedAt.Time.Equal(want) || offset != 0 {
				t.Errorf("%s PublishedAt read back as %v, want %v", purl, got.PublishedAt.Time, want)
			}
		}

		if err := db.SetVersionPublishedAt("pkg:cargo/demo@1.0.0", "pkg:cargo/demo", written); err != nil {
			t.Fatal(err)
		}
		check("pkg:cargo/demo@1.0.0")

		if err := db.UpsertVersion(&Version{
			PURL:        "pkg:cargo/demo@2.0.0",
			PackagePURL: "pkg:cargo/demo",
			PublishedAt: sql.NullTime{Time: written, Valid: true},
		}); err != nil {
			t.Fatal(err)
		}
		check("pkg:cargo/demo@2.0.0")

		if err := db.RecordWithheldVersion(&Package{PURL: "pkg:cargo/demo", Ecosystem: "cargo", Name: "demo"},
			"pkg:cargo/demo@3.0.0", written); err != nil {
			t.Fatal(err)
		}
		check("pkg:cargo/demo@3.0.0")
	})
}

// A version a cooldown filter holds back is recorded with its publish time,
// and its package gets a row so the package page exists before anything is
// downloaded. Rows already there keep what they have.
func TestRecordWithheldVersion(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		const pkgPURL = "pkg:npm/leftpad"
		published := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
		pkg := &Package{PURL: pkgPURL, Ecosystem: "npm", Name: "leftpad"}

		if err := db.RecordWithheldVersion(pkg, pkgPURL+"@2.0.0", published); err != nil {
			t.Fatalf("RecordWithheldVersion: %v", err)
		}
		got, err := db.GetPackageByEcosystemName("npm", "leftpad")
		if err != nil || got == nil {
			t.Fatalf("package row = %v, %v", got, err)
		}
		if got.PURL != pkgPURL {
			t.Errorf("package purl = %q, want %q", got.PURL, pkgPURL)
		}
		ver, err := db.GetVersionByPURL(pkgPURL + "@2.0.0")
		if err != nil || ver == nil {
			t.Fatalf("version row = %v, %v", ver, err)
		}
		if ver.PackagePURL != pkgPURL || !ver.PublishedAt.Valid || !ver.PublishedAt.Time.Equal(published) {
			t.Errorf("version = %+v, want package %s published %v", ver, pkgPURL, published)
		}
	})
}

// For an ecosystem whose release time is its newest file's, a later time
// replaces the stored one and an earlier one doesn't.
func TestRecordWithheldVersionNewest(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		const pkgPURL = "pkg:pypi/ruff"
		first := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
		later := first.Add(time.Hour)
		pkg := &Package{PURL: pkgPURL, Ecosystem: "pypi", Name: "ruff"}
		for _, at := range []time.Time{first, later, first} {
			if err := db.RecordWithheldVersionNewest(pkg, pkgPURL+"@2.0.0", at); err != nil {
				t.Fatalf("RecordWithheldVersionNewest: %v", err)
			}
		}
		ver, err := db.GetVersionByPURL(pkgPURL + "@2.0.0")
		if err != nil || ver == nil || !ver.PublishedAt.Valid || !ver.PublishedAt.Time.Equal(later) {
			t.Errorf("version = %+v, %v; want published %v", ver, err, later)
		}
		if got, err := db.GetPackageByEcosystemName("pypi", "ruff"); err != nil || got == nil {
			t.Errorf("package row = %v, %v", got, err)
		}
	})
}

// AdvanceVersionPublishedAt only moves a stored time forward, creates the
// row when there is none, and returns the time stored afterwards.
func TestAdvanceVersionPublishedAt(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		const pkgPURL = "pkg:pypi/ruff"
		first := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
		later := first.Add(time.Hour)
		for i, step := range []struct{ at, want time.Time }{{first, first}, {later, later}, {first, later}} {
			got, err := db.AdvanceVersionPublishedAt(pkgPURL+"@2.0.0", pkgPURL, step.at)
			if err != nil {
				t.Fatalf("AdvanceVersionPublishedAt #%d: %v", i, err)
			}
			if !got.Equal(step.want) {
				t.Errorf("AdvanceVersionPublishedAt #%d(%v) = %v, want %v", i, step.at, got, step.want)
			}
		}
		ver, err := db.GetVersionByPURL(pkgPURL + "@2.0.0")
		if err != nil || ver == nil || !ver.PublishedAt.Valid || !ver.PublishedAt.Time.Equal(later) {
			t.Errorf("version = %+v, %v; want published %v", ver, err, later)
		}
	})
}

// VersionPublishedAt reports a stored publish time, and none for a version
// without a row or with a row but no time.
func TestVersionPublishedAt(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		const pkgPURL = "pkg:npm/leftpad"
		stored := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
		if err := db.SetVersionPublishedAt(pkgPURL+"@1.0.0", pkgPURL, stored); err != nil {
			t.Fatalf("SetVersionPublishedAt: %v", err)
		}
		if err := db.UpsertPackage(&Package{PURL: pkgPURL, Ecosystem: "npm", Name: "leftpad"}); err != nil {
			t.Fatalf("UpsertPackage: %v", err)
		}
		if err := db.UpsertVersion(&Version{PURL: pkgPURL + "@2.0.0", PackagePURL: pkgPURL}); err != nil {
			t.Fatalf("UpsertVersion: %v", err)
		}

		if got, ok, err := db.VersionPublishedAt(pkgPURL + "@1.0.0"); err != nil || !ok || !got.Equal(stored) {
			t.Errorf("VersionPublishedAt(1.0.0) = %v, %v, %v; want %v, true", got, ok, err, stored)
		}
		for _, version := range []string{"2.0.0", "3.0.0"} {
			if got, ok, err := db.VersionPublishedAt(pkgPURL + "@" + version); err != nil || ok {
				t.Errorf("VersionPublishedAt(%s) = %v, %v, %v; want none", version, got, ok, err)
			}
		}
	})
}

func TestRecordWithheldVersionKeepsExistingRows(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		const pkgPURL = "pkg:npm/leftpad"
		stored := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
		other := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
		if err := db.UpsertPackage(&Package{PURL: pkgPURL, Ecosystem: "npm", Name: "leftpad",
			Description: sql.NullString{String: "pads left", Valid: true}}); err != nil {
			t.Fatalf("UpsertPackage: %v", err)
		}
		if err := db.SetVersionPublishedAt(pkgPURL+"@1.0.0", pkgPURL, stored); err != nil {
			t.Fatalf("SetVersionPublishedAt: %v", err)
		}
		if err := db.UpsertVersion(&Version{PURL: pkgPURL + "@3.0.0", PackagePURL: pkgPURL}); err != nil {
			t.Fatalf("UpsertVersion: %v", err)
		}

		pkg := &Package{PURL: pkgPURL, Ecosystem: "npm", Name: "leftpad"}
		for _, v := range []string{"1.0.0", "3.0.0"} {
			if err := db.RecordWithheldVersion(pkg, pkgPURL+"@"+v, other); err != nil {
				t.Fatalf("RecordWithheldVersion %s: %v", v, err)
			}
		}

		got, err := db.GetPackageByPURL(pkgPURL)
		if err != nil || got == nil || got.Description.String != "pads left" {
			t.Errorf("package = %+v, %v; want the description kept", got, err)
		}
		ver, err := db.GetVersionByPURL(pkgPURL + "@1.0.0")
		if err != nil || ver == nil || !ver.PublishedAt.Time.Equal(stored) {
			t.Errorf("1.0.0 = %+v, %v; want the stored time %v kept", ver, err, stored)
		}
		ver, err = db.GetVersionByPURL(pkgPURL + "@3.0.0")
		if err != nil || ver == nil || !ver.PublishedAt.Valid || !ver.PublishedAt.Time.Equal(other) {
			t.Errorf("3.0.0 = %+v, %v; want the empty time filled with %v", ver, err, other)
		}
	})
}
