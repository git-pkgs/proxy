package mirror

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/storage"
)

// countingStorage counts the objects opened.
type countingStorage struct {
	storage.Storage
	opens atomic.Int64
}

func (s *countingStorage) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	s.opens.Add(1)
	return s.Storage.Open(ctx, path)
}

func mirrorFile(m *Mirror) Progress {
	tracker := newProgressTracker()
	m.mirrorOne(context.Background(), PackageVersion{
		Ecosystem: "npm", Name: "example", Version: "1.0.0",
		fileURL: "https://files.example/example-1.0.0.tgz", cacheFilename: "example-1.0.0.tgz",
	}, tracker)
	return tracker.snapshot()
}

func storedPath(t *testing.T, m *Mirror) string {
	t.Helper()
	record, err := m.db.GetArtifact("pkg:npm/example@1.0.0", "example-1.0.0.tgz")
	if err != nil || record == nil || !record.StoragePath.Valid {
		t.Fatalf("artifact record = %+v, %v", record, err)
	}
	return record.StoragePath.String
}

// A mirror run only stores what it fetches, so a cached artifact is checked
// to be there without being opened.
func TestMirrorDoesNotOpenACachedArtifact(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "tarball bytes")
	counting := &countingStorage{Storage: m.storage}
	m.proxy.Storage = counting

	if p := mirrorFile(m); p.Completed != 1 || p.Failed != 0 || p.Bytes != int64(len("tarball bytes")) {
		t.Fatalf("first run: %+v, want one completed with its size", p)
	}
	if n := counting.opens.Load(); n != 0 {
		t.Errorf("first run opened %d objects, want none", n)
	}

	fetcher.reset()
	if p := mirrorFile(m); p.Skipped != 1 || p.Completed != 0 || p.Failed != 0 {
		t.Fatalf("second run: %+v, want one skipped", p)
	}
	if n := counting.opens.Load(); n != 0 {
		t.Errorf("second run opened %d objects, want none", n)
	}
	if got := fetcher.fetched(); len(got) != 0 {
		t.Errorf("second run fetched %v", got)
	}
}

// With direct_serve a cache hit is answered with a signed URL, which says
// nothing about the object. A mirror run has to notice that it is gone.
func TestMirrorRefetchesAnArtifactMissingFromStorage(t *testing.T) {
	for _, directServe := range []bool{false, true} {
		m, fetcher := setupRefreshMirror(t, "tarball bytes")
		if directServe {
			m.proxy.DirectServe = true
			m.proxy.Storage = signedURLStorage{Storage: m.storage}
		}
		if p := mirrorFile(m); p.Completed != 1 {
			t.Fatalf("direct_serve=%v: first run: %+v", directServe, p)
		}
		if err := m.storage.Delete(context.Background(), storedPath(t, m)); err != nil {
			t.Fatal(err)
		}

		fetcher.reset()
		p := mirrorFile(m)
		if p.Completed != 1 || p.Skipped != 0 || p.Failed != 0 {
			t.Errorf("direct_serve=%v: second run: %+v, want the artifact fetched again", directServe, p)
		}
		if got := fetcher.fetched(); len(got) != 1 {
			t.Errorf("direct_serve=%v: second run fetched %v, want the file", directServe, got)
		}
		if exists, err := m.storage.Exists(context.Background(), storedPath(t, m)); err != nil || !exists {
			t.Errorf("direct_serve=%v: object exists = %v, %v", directServe, exists, err)
		}
	}
}

// trackingStorage records the paths stored.
type trackingStorage struct {
	storage.Storage
	mu     sync.Mutex
	stored []string
}

func (s *trackingStorage) Store(ctx context.Context, path string, r io.Reader) (int64, string, error) {
	s.mu.Lock()
	s.stored = append(s.stored, path)
	s.mu.Unlock()
	return s.Storage.Store(ctx, path, r)
}

// left returns the stored paths whose objects are still there.
func (s *trackingStorage) left(t *testing.T) []string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var left []string
	for _, path := range s.stored {
		exists, err := s.Exists(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			left = append(left, path)
		}
	}
	return left
}

// loseObjectsAndRefuseRecords deletes every cached object and makes the
// database refuse the queue a replaced object is put on, so the next fetch
// of a cached artifact stores an object no record points at.
func loseObjectsAndRefuseRecords(t *testing.T, m *Mirror) {
	t.Helper()
	var paths []string
	if err := m.db.Select(&paths, "SELECT storage_path FROM artifacts WHERE storage_path IS NOT NULL"); err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("nothing cached")
	}
	for _, path := range paths {
		if err := m.storage.Delete(context.Background(), path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.db.Exec(`CREATE TRIGGER refuse_queue BEFORE INSERT ON pending_deletes
		BEGIN SELECT RAISE(ABORT, 'queue refused'); END`); err != nil {
		t.Fatal(err)
	}
}

// An object fetched but not recorded is deleted once nobody holds it. A
// mirror run delivers nothing, so it has to let go of what it acquired.
func TestMirrorReleasesAnUnrecordedFetch(t *testing.T) {
	m, _ := setupRefreshMirror(t, "tarball bytes")
	if p := mirrorFile(m); p.Completed != 1 {
		t.Fatalf("first run: %+v", p)
	}
	loseObjectsAndRefuseRecords(t, m)
	tracking := &trackingStorage{Storage: m.storage}
	m.proxy.Storage = tracking

	if p := mirrorFile(m); p.Failed != 0 {
		t.Fatalf("second run: %+v", p)
	}
	if len(tracking.stored) != 1 {
		t.Fatalf("second run stored %v, want the file", tracking.stored)
	}
	if left := tracking.left(t); len(left) != 0 {
		t.Errorf("objects left without a record: %v", left)
	}
}

func TestMirrorFilesReleasesUnrecordedFetches(t *testing.T) {
	m, _ := setupRefreshMirror(t, "gem")
	m.Versions = stubReleases{"gem/nokogiri": {gemBuilds("1.13.7", 30*24*time.Hour, "ruby", "java")}}
	run := func() Progress {
		tracker := newProgressTracker()
		m.mirrorOne(context.Background(), PackageVersion{Ecosystem: "gem", Name: "nokogiri", Version: "1.13.7"}, tracker)
		return tracker.snapshot()
	}
	if p := run(); p.Completed != 1 {
		t.Fatalf("first run: %+v", p)
	}
	loseObjectsAndRefuseRecords(t, m)
	tracking := &trackingStorage{Storage: m.storage}
	m.proxy.Storage = tracking

	if p := run(); p.Failed != 0 {
		t.Fatalf("second run: %+v", p)
	}
	if len(tracking.stored) != 2 {
		t.Fatalf("second run stored %v, want both builds", tracking.stored)
	}
	if left := tracking.left(t); len(left) != 0 {
		t.Errorf("objects left without a record: %v", left)
	}
}
