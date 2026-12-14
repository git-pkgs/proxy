package server

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/retention"
	"github.com/git-pkgs/proxy/internal/storage"
	"github.com/git-pkgs/proxy/internal/storage/backend"
)

// The jobs the server schedules are tested in internal/maintenance. These
// helpers are copies of the ones there, for the tests here that run a job
// against what the handlers stored.

const retentionDay = 24 * time.Hour

func setupEvictionTest(t *testing.T) (*database.DB, *backend.Blob) {
	t.Helper()

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	storagePath := filepath.Join(tempDir, "artifacts")

	db, err := database.Create(dbPath)
	if err != nil {
		t.Fatalf("failed to create database: %v", err)
	}

	store, err := backend.OpenBucket(context.Background(), "file://"+storagePath)
	if err != nil {
		_ = db.Close()
		t.Fatalf("failed to create storage: %v", err)
	}
	blob, ok := store.(*backend.Blob)
	if !ok {
		_ = db.Close()
		t.Fatalf("OpenBucket returned %T, want *backend.Blob", store)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	return db, blob
}

func queuedPaths(t *testing.T, db *database.DB) []string {
	t.Helper()
	paths, err := db.GetDuePendingDeletes(time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("listing queue: %v", err)
	}
	return paths
}

func TestNotCovered(t *testing.T) {
	got := notCovered([]string{"generic", "npm", "pypi"})
	if slices.Contains(got, "npm") || slices.Contains(got, "pypi") {
		t.Errorf("notCovered = %v, includes a covered key", got)
	}
	if len(got) != len(retention.KnownKeys)-2 {
		t.Errorf("notCovered returned %d keys, want %d", len(got), len(retention.KnownKeys)-2)
	}
	if !slices.Contains(got, "generic") {
		t.Error("notCovered must include generic even when its handler is registered")
	}
}

// The ecosystems whose handlers store plain release versions support
// keep_latest, and so does oci, which keeps by image.
func TestKeepLatestEcosystems(t *testing.T) {
	want := []string{"cargo", "golang", "npm", "oci", "pypi"}
	if got := retention.Default.KeepLatestKeys(); !slices.Equal(got, want) {
		t.Errorf("KeepLatestKeys() = %v, want %v", got, want)
	}
}

func TestStartEvictionLoop_UnlimitedSkips(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	storagePath := filepath.Join(tempDir, "artifacts")

	db, err := database.Create(dbPath)
	if err != nil {
		t.Fatalf("failed to create database: %v", err)
	}
	defer func() { _ = db.Close() }()

	store, err := backend.OpenBucket(context.Background(), "file://"+storagePath)
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}

	cfg := defaultTestConfig(storagePath, dbPath)

	s := &Server{
		cfg:     cfg,
		db:      db,
		storage: store,
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	// Should return immediately since max_size is empty (unlimited)
	done := make(chan struct{})
	go func() {
		s.startEvictionLoop(ctx)
		close(done)
	}()

	select {
	case <-done:
		// Good, returned immediately
	case <-time.After(1 * time.Second):
		t.Error("startEvictionLoop should return immediately when max_size is unlimited")
		cancel()
	}
}

func defaultTestConfig(storagePath, dbPath string) *config.Config {
	return &config.Config{
		Listen:  ":8080",
		BaseURL: "http://localhost:8080",
		Storage: config.StorageConfig{URL: "file://" + storagePath, MaxSize: ""},
		Database: config.DatabaseConfig{
			Driver: "sqlite",
			Path:   dbPath,
		},
		Log: config.LogConfig{Level: "info", Format: "text"},
	}
}

// seedCachedNPM stores a cached file of pkg:npm/{name}@1.0.0 of size bytes,
// fetched and last used at the given time.
func seedCachedNPM(t *testing.T, db *database.DB, store storage.Storage, name string, size int, at time.Time) {
	t.Helper()
	pkgPURL := "pkg:npm/" + name
	versionPURL := pkgPURL + "@1.0.0"
	filename := name + "-1.0.0.tgz"
	if err := db.UpsertPackage(&database.Package{PURL: pkgPURL, Ecosystem: "npm", Name: name}); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	if err := db.UpsertVersion(&database.Version{PURL: versionPURL, PackagePURL: pkgPURL}); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}
	path := "npm/" + name + "/1.0.0/" + filename
	stored, hash, err := store.Store(context.Background(), path, strings.NewReader(strings.Repeat("x", size)))
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	if err := db.UpsertArtifact(&database.Artifact{
		VersionPURL: versionPURL, Filename: filename, UpstreamURL: "https://example.com/" + filename,
		StoragePath:    sql.NullString{String: path, Valid: true},
		ContentHash:    sql.NullString{String: hash, Valid: true},
		Size:           sql.NullInt64{Int64: stored, Valid: true},
		FetchedAt:      sql.NullTime{Time: at, Valid: true},
		LastAccessedAt: sql.NullTime{Time: at, Valid: true},
	}); err != nil {
		t.Fatalf("UpsertArtifact: %v", err)
	}
}

func npmCached(t *testing.T, db *database.DB, name string) bool {
	t.Helper()
	art, err := db.GetArtifact("pkg:npm/"+name+"@1.0.0", name+"-1.0.0.tgz")
	if err != nil {
		t.Fatalf("GetArtifact: %v", err)
	}
	return art.StoragePath.Valid
}

// runLoopUntil runs a background loop of the server until done reports true,
// and fails the test when it doesn't within a few seconds.
func runLoopUntil(t *testing.T, loop func(context.Context), done func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		loop(ctx)
	}()
	defer func() {
		cancel()
		<-stopped
	}()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not do its work at startup")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The eviction loop evicts at startup, down to storage.max_size.
func TestEvictionLoopEvictsAtStartup(t *testing.T) {
	db, store := setupEvictionTest(t)
	now := time.Now()
	seedCachedNPM(t, db, store, "old", 800, now.Add(-2*time.Hour))
	seedCachedNPM(t, db, store, "new", 800, now)
	cfg := defaultTestConfig("unused", "unused")
	cfg.Storage.MaxSize = "1KB"
	s := &Server{cfg: cfg, db: db, storage: store, logger: discardLogger()}

	runLoopUntil(t, s.startEvictionLoop, func() bool { return !npmCached(t, db, "old") })

	if !npmCached(t, db, "new") {
		t.Error("the artifact used last was evicted, want only the older one gone")
	}
}

// The retention loop sweeps at startup with the rules of the configuration.
func TestRetentionLoopSweepsAtStartup(t *testing.T) {
	db, store := setupEvictionTest(t)
	now := time.Now()
	seedCachedNPM(t, db, store, "old", 100, now.Add(-30*retentionDay))
	seedCachedNPM(t, db, store, "new", 100, now)
	cfg := defaultTestConfig("unused", "unused")
	cfg.Storage.Retention.Ecosystems = map[string]string{"npm": "24h"}
	s := &Server{cfg: cfg, db: db, storage: store, logger: discardLogger()}

	runLoopUntil(t, func(ctx context.Context) { s.startRetentionLoop(ctx, nil) }, func() bool { return !npmCached(t, db, "old") })

	if !npmCached(t, db, "new") {
		t.Error("the artifact used today was cleared, want only the expired one gone")
	}
}

// With only a metadata period set, the retention loop still runs and deletes
// the records of versions whose files are gone.
func TestRetentionLoopPrunesMetadataWithoutRetentionRules(t *testing.T) {
	db, store := setupEvictionTest(t)
	now := time.Now()
	seedCachedNPM(t, db, store, "gone", 100, now.Add(-30*retentionDay))
	seedCachedNPM(t, db, store, "kept", 100, now.Add(-30*retentionDay))
	if _, err := db.Exec(db.Rebind(`UPDATE artifacts SET storage_path = NULL WHERE version_purl = ?`),
		"pkg:npm/gone@1.0.0"); err != nil {
		t.Fatalf("evicting: %v", err)
	}
	cfg := defaultTestConfig("unused", "unused")
	cfg.Storage.Retention.Metadata = "7d"
	s := &Server{cfg: cfg, db: db, storage: store, logger: discardLogger()}

	versionGone := func() bool {
		v, err := db.GetVersionByPURL("pkg:npm/gone@1.0.0")
		if err != nil {
			t.Fatalf("GetVersionByPURL: %v", err)
		}
		return v == nil
	}
	runLoopUntil(t, func(ctx context.Context) { s.startRetentionLoop(ctx, nil) }, versionGone)

	if !npmCached(t, db, "kept") {
		t.Error("a cached artifact was cleared with only metadata pruning set")
	}
}
