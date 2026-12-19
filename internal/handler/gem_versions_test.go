package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/denylist"
	"github.com/git-pkgs/proxy/internal/metadata/gem"
	"github.com/git-pkgs/proxy/internal/storage"
	"github.com/git-pkgs/registries/fetch"
)

// gemRegistry is an upstream serving one gem, foo, whose versions can be
// replaced while a test runs, and counts the /info/foo requests it gets.
type gemRegistry struct {
	mu       sync.Mutex
	info     []byte
	times    []byte
	versions []byte
	infos    atomic.Int32
}

func (g *gemRegistry) set(now time.Time, versions ...gemVersion) {
	info := []byte("---\n")
	for _, v := range versions {
		info = append(info, v.Number+" |checksum:"+v.Number+"\n"...)
	}
	times, _ := json.Marshal(versions)
	line := "foo "
	for i, v := range versions {
		if i > 0 {
			line += ","
		}
		line += v.Number
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.info = info
	g.times = times
	g.versions = []byte("created_at: " + now.UTC().Format(time.RFC3339) + "\n---\n" +
		line + " " + gem.IndexMD5(info) + "\nbar 1.0.0 0123456789abcdef0123456789abcdef\n")
}

func (g *gemRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	info, times, versions := g.info, g.times, g.versions
	g.mu.Unlock()
	switch r.URL.Path {
	case "/info/foo":
		g.infos.Add(1)
		_, _ = w.Write(info)
	case "/api/v1/versions/foo.json":
		_, _ = w.Write(times)
	case "/versions":
		_, _ = w.Write(versions)
	default:
		http.NotFound(w, r)
	}
}

func gemVersionAt(number string, at time.Time) gemVersion {
	return gemVersion{Number: number, Platform: "ruby", CreatedAt: at.Format(time.RFC3339)}
}

// sharedGemProxy returns a proxy that shares proxy's database and storage,
// as another instance of the same deployment, or the same one restarted,
// does.
func sharedGemProxy(t *testing.T, proxy *Proxy) *Proxy {
	t.Helper()
	other := NewProxy(proxy.DB, proxy.Storage, &mockFetcher{}, fetch.NewResolver(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	other.HTTPClient.Transport = localOnlyTransport{}
	other.CacheMetadata = proxy.CacheMetadata
	other.MetadataTTL = proxy.MetadataTTL
	other.Cooldown = proxy.Cooldown
	return other
}

func getGem(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %q, want 200", path, rec.Code, rec.Body)
	}
	return rec
}

// An instance that has never served /info/foo rewrites /versions for it
// once another instance sharing its database has, with the same bytes and
// ETag, so clients get one /versions whichever instance answers.
func TestGemVersionsRewriteSharedThroughMetadataCache(t *testing.T) {
	now := time.Now()
	registry := &gemRegistry{}
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("2.0.0", now.Add(-time.Hour)))
	upstream := httptest.NewServer(registry)
	defer upstream.Close()

	first, _, _, _ := setupTestProxy(t)
	first.CacheMetadata = true
	first.MetadataTTL = time.Hour
	first.Cooldown = &cooldown.Config{Default: "3d"}
	second := sharedGemProxy(t, first)
	firstRouter := NewGemHandlerWithUpstream(first, "http://proxy.test", upstream.URL).Routes()
	secondRouter := NewGemHandlerWithUpstream(second, "http://proxy.test", upstream.URL).Routes()

	info := getGem(t, firstRouter, "/info/foo")
	want := "created_at: " + now.UTC().Format(time.RFC3339) + "\n---\n" +
		"foo 1.0.0 " + gem.IndexMD5(info.Body.Bytes()) + "\nbar 1.0.0 0123456789abcdef0123456789abcdef\n"

	fromFirst := getGem(t, firstRouter, "/versions")
	infosBefore := registry.infos.Load()
	fromSecond := getGem(t, secondRouter, "/versions")
	if got := fromSecond.Body.String(); got != want {
		t.Fatalf("/versions from the other instance =\n%q\nwant\n%q", got, want)
	}
	if fromFirst.Body.String() != want {
		t.Fatalf("/versions from the first instance =\n%q\nwant\n%q", fromFirst.Body, want)
	}
	if a, b := fromFirst.Header().Get("ETag"), fromSecond.Header().Get("ETag"); a == "" || a != b {
		t.Fatalf("ETags = %q and %q, want one", a, b)
	}
	if got := registry.infos.Load() - infosBefore; got != 0 {
		t.Fatalf("/versions fetched /info/foo %d times, want 0", got)
	}

	// A restarted instance has nothing in memory either.
	restarted := NewGemHandlerWithUpstream(sharedGemProxy(t, first), "http://proxy.test", upstream.URL).Routes()
	if got := getGem(t, restarted, "/versions").Body.String(); got != want {
		t.Fatalf("/versions after a restart =\n%q\nwant\n%q", got, want)
	}
}

// /versions follows the cached compact index when it changes, whichever
// instance fetched the new one, within gemVersionsRelistAfter, and goes back
// to upstream's lines as soon as nothing is held back.
func TestGemVersionsFollowCachedIndexChanges(t *testing.T) {
	now := time.Now()
	clock := now
	registry := &gemRegistry{}
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("2.0.0", now.Add(-time.Hour)))
	upstream := httptest.NewServer(registry)
	defer upstream.Close()

	first, _, _, _ := setupTestProxy(t)
	first.CacheMetadata = true
	first.Cooldown = &cooldown.Config{Default: "3d"}
	second := sharedGemProxy(t, first)
	second.now = func() time.Time { return clock }
	firstRouter := NewGemHandlerWithUpstream(first, "http://proxy.test", upstream.URL).Routes()
	secondRouter := NewGemHandlerWithUpstream(second, "http://proxy.test", upstream.URL).Routes()
	header := "created_at: " + now.UTC().Format(time.RFC3339) + "\n---\n"
	bar := "bar 1.0.0 0123456789abcdef0123456789abcdef\n"

	info := getGem(t, firstRouter, "/info/foo")
	if got, want := getGem(t, secondRouter, "/versions").Body.String(), header+"foo 1.0.0 "+gem.IndexMD5(info.Body.Bytes())+"\n"+bar; got != want {
		t.Fatalf("/versions =\n%q\nwant\n%q", got, want)
	}

	// Upstream drops 2.0.0 and lists 1.1.0, out of cooldown, and 3.0.0, in
	// it. The first instance caches the new documents. The second keeps its
	// last rewrite for gemVersionsRelistAfter, then rebuilds it in the
	// background while serving the last one.
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("1.1.0", now.Add(-5*24*time.Hour)), gemVersionAt("3.0.0", now.Add(-time.Hour)))
	info = getGem(t, firstRouter, "/info/foo")
	clock = now.Add(gemVersionsRelistAfter)
	getGem(t, secondRouter, "/versions")
	second.WaitForDetached()
	if got, want := getGem(t, secondRouter, "/versions").Body.String(), header+"foo 1.0.0,1.1.0 "+gem.IndexMD5(info.Body.Bytes())+"\n"+bar; got != want {
		t.Fatalf("/versions after the index changed =\n%q\nwant\n%q", got, want)
	}

	// Once 3.0.0 leaves cooldown nothing is held back.
	clock = now.Add(4 * 24 * time.Hour)
	registry.mu.Lock()
	raw := string(registry.versions)
	registry.mu.Unlock()
	if got := getGem(t, secondRouter, "/versions").Body.String(); got != raw {
		t.Fatalf("/versions after cooldown =\n%q\nwant upstream's\n%q", got, raw)
	}
}

// blockingStorage blocks opening cached gem documents until release closes
// or the caller's context ends, and closes opened on the first such open.
type blockingStorage struct {
	storage.Storage
	opened  chan struct{}
	once    sync.Once
	release chan struct{}
}

func (s *blockingStorage) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	if strings.HasPrefix(path, "_metadata/gem/") {
		s.once.Do(func() { close(s.opened) })
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Storage.Open(ctx, path)
}

// While a rebuild is stuck reading the cached documents, another /versions
// request returns as soon as its client goes away instead of waiting for it,
// and the request that started the rebuild gets the rewrite once it ends.
func TestGemVersionsWaitDoesNotOutliveTheRequest(t *testing.T) {
	now := time.Now()
	registry := &gemRegistry{}
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("2.0.0", now.Add(-time.Hour)))
	upstream := httptest.NewServer(registry)
	defer upstream.Close()

	first, _, _, _ := setupTestProxy(t)
	first.CacheMetadata = true
	first.MetadataTTL = time.Hour
	first.Cooldown = &cooldown.Config{Default: "3d"}
	info := getGem(t, NewGemHandlerWithUpstream(first, "http://proxy.test", upstream.URL).Routes(), "/info/foo")

	blocking := &blockingStorage{Storage: first.Storage, opened: make(chan struct{}), release: make(chan struct{})}
	restarted := sharedGemProxy(t, first)
	restarted.Storage = blocking
	router := NewGemHandlerWithUpstream(restarted, "http://proxy.test", upstream.URL).Routes()

	started := make(chan *httptest.ResponseRecorder)
	go func() {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/versions", nil))
		started <- rec
	}()
	<-blocking.opened

	ctx, cancel := context.WithCancel(context.Background())
	waiting := make(chan *httptest.ResponseRecorder)
	go func() {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/versions", nil).WithContext(ctx))
		waiting <- rec
	}()
	select {
	case rec := <-waiting:
		t.Fatalf("waiting /versions returned %d before its client went away", rec.Code)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case rec := <-waiting:
		if rec.Body.Len() != 0 {
			t.Fatalf("cancelled /versions wrote %q", rec.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("/versions kept waiting for the rebuild after its client went away")
	}

	close(blocking.release)
	rec := <-started
	want := "created_at: " + now.UTC().Format(time.RFC3339) + "\n---\n" +
		"foo 1.0.0 " + gem.IndexMD5(info.Body.Bytes()) + "\nbar 1.0.0 0123456789abcdef0123456789abcdef\n"
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("/versions = %d\n%q\nwant\n%q", rec.Code, rec.Body, want)
	}
}

// /versions reuses its rewrite while the cached gem documents stay as they
// are, without opening them again, and records the versions it holds back
// for the package page, as /info/{name} does.
func TestGemVersionsReusesRewriteAndRecordsWithheld(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	registry := &gemRegistry{}
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("2.0.0", now.Add(-time.Hour)))
	upstream := httptest.NewServer(registry)
	defer upstream.Close()

	first, db, store, _ := setupTestProxy(t)
	first.CacheMetadata = true
	first.MetadataTTL = time.Hour
	first.Cooldown = &cooldown.Config{Default: "3d"}
	getGem(t, NewGemHandlerWithUpstream(first, "http://proxy.test", upstream.URL).Routes(), "/info/foo")
	if _, err := db.Exec("DELETE FROM versions"); err != nil {
		t.Fatal(err)
	}

	router := NewGemHandlerWithUpstream(sharedGemProxy(t, first), "http://proxy.test", upstream.URL).Routes()
	body := getGem(t, router, "/versions").Body.String()
	assertWithheldRecorded(t, db, "gem", "foo", "2.0.0", now.Add(-time.Hour))

	store.mu.Lock()
	opens := store.opens
	store.mu.Unlock()
	if got := getGem(t, router, "/versions").Body.String(); got != body {
		t.Fatalf("second /versions =\n%q\nwant\n%q", got, body)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.opens != opens+1 {
		t.Fatalf("second /versions opened %d stored documents, want only /versions itself", store.opens-opens)
	}
}

// A policy change takes effect on the next /versions request, which waits
// for the rebuild instead of serving the overrides built for the old policy.
func TestGemVersionsWaitsForRebuildAfterPolicyChange(t *testing.T) {
	now := time.Now()
	registry := &gemRegistry{}
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("2.0.0", now.Add(-time.Hour)))
	upstream := httptest.NewServer(registry)
	defer upstream.Close()

	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	exempt := func(purl string) *denylist.Policy {
		t.Helper()
		policy, err := denylist.NewExemptions([]denylist.Entry{{PURL: purl}})
		if err != nil {
			t.Fatal(err)
		}
		return policy
	}
	proxy.CooldownExempt = exempt("pkg:gem/other@1.0.0")
	router := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL).Routes()
	getGem(t, router, "/info/foo")
	if got := getGem(t, router, "/versions").Body.String(); !strings.Contains(got, "\nfoo 1.0.0 ") {
		t.Fatalf("/versions = %q, want foo 2.0.0 held back", got)
	}

	proxy.CooldownExempt.Replace(exempt("pkg:gem/foo@2.0.0"))
	registry.mu.Lock()
	raw := string(registry.versions)
	registry.mu.Unlock()
	if got := getGem(t, router, "/versions").Body.String(); got != raw {
		t.Fatalf("/versions after exempting foo 2.0.0 =\n%q\nwant upstream's\n%q", got, raw)
	}
}

// A rebuild whose listing fails keeps the last overrides, and the next one
// starts only once gemVersionsRelistAfter has passed again.
func TestGemVersionsKeepsLastBuildWhenListingFails(t *testing.T) {
	now := time.Now()
	clock := now
	registry := &gemRegistry{}
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("2.0.0", now.Add(-time.Hour)))
	upstream := httptest.NewServer(registry)
	defer upstream.Close()

	proxy, db, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.now = func() time.Time { return clock }
	h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	router := h.Routes()
	getGem(t, router, "/info/foo")
	want := getGem(t, router, "/versions").Body.String()
	if !strings.Contains(want, "\nfoo 1.0.0 ") {
		t.Fatalf("/versions = %q, want foo 2.0.0 held back", want)
	}

	if _, err := db.Exec("ALTER TABLE metadata_cache RENAME TO metadata_cache_gone"); err != nil {
		t.Fatal(err)
	}
	clock = now.Add(gemVersionsRelistAfter)
	if got := getGem(t, router, "/versions").Body.String(); got != want {
		t.Fatalf("/versions while relisting =\n%q\nwant\n%q", got, want)
	}
	proxy.WaitForDetached()
	h.versions.mu.Lock()
	attempted := h.versions.attempted
	h.versions.mu.Unlock()

	clock = clock.Add(gemVersionsRelistAfter / 2)
	if got := getGem(t, router, "/versions").Body.String(); got != want {
		t.Fatalf("/versions after a failed listing =\n%q\nwant\n%q", got, want)
	}
	h.versions.mu.Lock()
	defer h.versions.mu.Unlock()
	if !h.versions.attempted.Equal(attempted) || h.versions.building != nil {
		t.Fatalf("/versions started another rebuild within %v of the failed one", gemVersionsRelistAfter)
	}
}

func TestGemVersionsServesUpstreamAfterSlowListingFailure(t *testing.T) {
	now := time.Now()
	registry := &gemRegistry{}
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("2.0.0", now.Add(-time.Hour)))
	upstream := httptest.NewServer(registry)
	defer upstream.Close()

	proxy, db, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	var logs bytes.Buffer
	proxy.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	// The clock passes the relist window once the request has read it, as
	// it does while a listing takes that long to fail.
	var reads atomic.Int32
	proxy.now = func() time.Time {
		if reads.Add(1) == 1 {
			return now
		}
		return now.Add(gemVersionsRelistAfter)
	}
	router := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL).Routes()
	if _, err := db.Exec("ALTER TABLE metadata_cache RENAME TO metadata_cache_gone"); err != nil {
		t.Fatal(err)
	}

	registry.mu.Lock()
	raw := string(registry.versions)
	registry.mu.Unlock()
	if got := getGem(t, router, "/versions").Body.String(); got != raw {
		t.Fatalf("/versions =\n%q\nwant upstream's\n%q", got, raw)
	}
	proxy.WaitForDetached()
	if n := strings.Count(logs.String(), "failed to list cached gem compact indexes"); n != 1 {
		t.Fatalf("listed the cache %d times for one request, want 1", n)
	}
}
