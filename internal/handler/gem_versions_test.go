package handler

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/metadata/gem"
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
// instance fetched the new one, and goes back to upstream's lines once
// nothing is held back.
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
	// it. The first instance caches the new documents.
	registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("1.1.0", now.Add(-5*24*time.Hour)), gemVersionAt("3.0.0", now.Add(-time.Hour)))
	info = getGem(t, firstRouter, "/info/foo")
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
