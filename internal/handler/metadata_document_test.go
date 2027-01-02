package handler

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/metadata/gem"
	"github.com/git-pkgs/proxy/internal/storage"
)

// readCountingStorage counts the documents opened to be read.
type readCountingStorage struct {
	storage.Storage
	opens atomic.Int32
}

func (s *readCountingStorage) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	s.opens.Add(1)
	return s.Storage.Open(ctx, path)
}

// rewrittenDocument is a document served rewritten, from an upstream that
// answers a request revalidating its ETag with 304.
type rewrittenDocument struct {
	name, target string
	// doc is the upstream document, want a part of it once rewritten.
	doc, want string
	handler   func(p *Proxy, upstreamURL string) http.Handler
}

func rewrittenDocuments() []rewrittenDocument {
	const files = "https://files.pythonhosted.org"
	pypiHandler := func(p *Proxy, upstreamURL string) http.Handler {
		return NewPyPIHandlerWithUpstreams(p, "http://proxy.test", upstreamURL, files).Routes()
	}
	return []rewrittenDocument{
		{
			name: "pypi simple", target: "/simple/demo/",
			doc:     `<a href="` + files + `/packages/ab/demo-1.0.0.tar.gz">demo-1.0.0.tar.gz</a>`,
			want:    "http://proxy.test/pypi/packages/packages/ab/demo-1.0.0.tar.gz",
			handler: pypiHandler,
		},
		{
			name: "pypi json", target: "/pypi/demo/json",
			doc:     `{"info":{"name":"demo"},"releases":{},"urls":[{"url":"` + files + `/packages/ab/demo-1.0.0.tar.gz"}]}`,
			want:    "http://proxy.test/pypi/packages/packages/ab/demo-1.0.0.tar.gz",
			handler: pypiHandler,
		},
		{
			name: "composer", target: "/p2/acme/demo.json",
			doc:  `{"packages":{"acme/demo":[{"name":"acme/demo","version":"1.0.0","dist":{"type":"zip","url":"https://example.com/demo.zip","reference":"abc"}}]}}`,
			want: "http://proxy.test/composer/files/acme/demo/1.0.0/",
			handler: func(p *Proxy, upstreamURL string) http.Handler {
				return NewComposerHandlerWithUpstreams(p, "http://proxy.test", upstreamURL, upstreamURL).Routes()
			},
		},
		{
			name: "helm", target: "/stable/index.yaml",
			doc:  "apiVersion: v1\nentries:\n  a:\n    - digest: " + strings.Repeat("a", 64) + "\n      urls: [a-1.0.0.tgz]\n",
			want: "http://proxy.test/helm/stable/charts/" + strings.Repeat("a", 64) + "/a-1.0.0.tgz",
			handler: func(p *Proxy, upstreamURL string) http.Handler {
				return NewHelmHandler(p, "http://proxy.test", map[string]string{"stable": upstreamURL}).Routes()
			},
		},
		{
			name: "chef", target: "/universe",
			doc:  `{"apt":{"1.0.0":{"location_type":"supermarket","location_path":"https://chef.test/api/v1","download_url":"https://chef.test/api/v1/cookbooks/apt/versions/1.0.0/download","dependencies":{}}}}`,
			want: "http://proxy.test/chef",
			handler: func(p *Proxy, upstreamURL string) http.Handler {
				return NewChefHandler(p, "http://proxy.test", upstreamURL).Routes()
			},
		},
	}
}

// documentUpstream serves doc to every request.
type documentUpstream struct {
	doc atomic.Value
	// full and conditional count the answers with the document and with 304.
	full, conditional atomic.Int32
}

func (u *documentUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	doc := u.doc.Load().(string)
	etag := `"` + sha256Hex(doc) + `"`
	if r.Header.Get("If-None-Match") == etag {
		u.conditional.Add(1)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	u.full.Add(1)
	w.Header().Set(headerETag, etag)
	w.Header().Set(headerContentType, "text/plain")
	_, _ = io.WriteString(w, doc)
}

// setupRewrittenDocument returns d's handler, its proxy caching metadata for
// an hour, and a function that ages every cached document past that.
func setupRewrittenDocument(t *testing.T, d rewrittenDocument) (http.Handler, *Proxy, *documentUpstream, *readCountingStorage, func()) {
	t.Helper()
	upstream := &documentUpstream{}
	upstream.doc.Store(d.doc)
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	proxy, db, _, _ := setupTestProxy(t)
	store := &readCountingStorage{Storage: proxy.Storage}
	proxy.Storage = store
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.SetMetadataRewriteCacheSize(1 << 20)
	expire := func() {
		t.Helper()
		if _, err := db.Exec(db.Rebind(`UPDATE metadata_cache SET fetched_at = ?`), time.Now().Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	return d.handler(proxy, srv.URL), proxy, upstream, store, expire
}

// TestRewrittenDocumentRevalidatedWithoutReadingIt checks that once upstream
// confirms a document with 304, its cached rewrite is served without the
// stored document being read.
func TestRewrittenDocumentRevalidatedWithoutReadingIt(t *testing.T) {
	for _, d := range rewrittenDocuments() {
		t.Run(d.name, func(t *testing.T) {
			h, _, upstream, store, expire := setupRewrittenDocument(t, d)
			first := getRewritten(t, h, d.target, nil, http.StatusOK)
			if !strings.Contains(first.Body.String(), d.want) {
				t.Fatalf("got %q, want it to contain %q", first.Body, d.want)
			}
			opens := store.opens.Load()
			expire()

			second := getRewritten(t, h, d.target, nil, http.StatusOK)
			if second.Body.String() != first.Body.String() || second.Header().Get("ETag") != first.Header().Get("ETag") {
				t.Errorf("after revalidation got %q, want %q", second.Body, first.Body)
			}
			if got := store.opens.Load() - opens; got != 0 {
				t.Errorf("stored document read %d times after a 304, want 0", got)
			}
			if upstream.full.Load() != 1 || upstream.conditional.Load() != 1 {
				t.Errorf("upstream sent the document %d times and 304 %d times, want once each", upstream.full.Load(), upstream.conditional.Load())
			}
		})
	}
}

// TestRewrittenDocumentOverMaxSizeKeepsStoredCopy checks that a document that
// grew over metadata_max_size, which rewriting it would hold in memory,
// doesn't replace the copy served until then.
func TestRewrittenDocumentOverMaxSizeKeepsStoredCopy(t *testing.T) {
	for _, d := range rewrittenDocuments() {
		t.Run(d.name, func(t *testing.T) {
			h, proxy, upstream, _, expire := setupRewrittenDocument(t, d)
			proxy.MetadataMaxSize = 1024
			first := getRewritten(t, h, d.target, nil, http.StatusOK).Body.String()
			upstream.doc.Store(d.doc + strings.Repeat("\n", 2048))
			expire()

			second := getRewritten(t, h, d.target, nil, http.StatusOK)
			if second.Body.String() != first {
				t.Errorf("got %q, want the copy from before %q", second.Body, first)
			}
			if second.Header().Get("Warning") == "" {
				t.Error("stale copy served without a Warning header")
			}
		})
	}
}

// TestRewrittenDocumentFetchedAgainWhenLost checks that a document whose
// stored bytes are gone, or aren't the ones its row records, is fetched
// again rather than failing or being rewritten.
func TestRewrittenDocumentFetchedAgainWhenLost(t *testing.T) {
	for _, d := range rewrittenDocuments() {
		for _, lose := range []string{"gone", "changed"} {
			t.Run(d.name+" "+lose, func(t *testing.T) {
				h, proxy, upstream, store, _ := setupRewrittenDocument(t, d)
				first := getRewritten(t, h, d.target, nil, http.StatusOK).Body.String()
				for path := range store.Storage.(*mockStorage).files {
					var err error
					if lose == "gone" {
						err = store.Delete(t.Context(), path)
					} else {
						_, _, err = store.Store(t.Context(), path, strings.NewReader("something else"))
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				proxy.SetMetadataRewriteCacheSize(1 << 20) // forgets the rewrite

				if got := getRewritten(t, h, d.target, nil, http.StatusOK).Body.String(); got != first {
					t.Errorf("got %q, want %q", got, first)
				}
				if got := upstream.full.Load(); got != 2 {
					t.Errorf("upstream sent the document %d times, want 2", got)
				}
			})
		}
	}
}

// TestHelmChartLookupDoesNotReadIndexAgain checks that a chart is looked up
// in the charts kept from the last parse without reading the index.
func TestHelmChartLookupDoesNotReadIndexAgain(t *testing.T) {
	var upstreamURL string
	d := rewrittenDocument{
		doc: "apiVersion: v1\nentries:\n  a:\n    - digest: " + strings.Repeat("a", 64) + "\n      urls: [a-1.0.0.tgz]\n",
	}
	var h *HelmHandler
	d.handler = func(p *Proxy, url string) http.Handler {
		upstreamURL = url
		h = NewHelmHandler(p, "http://proxy.test", map[string]string{"stable": url})
		return h.Routes()
	}
	_, _, _, store, _ := setupRewrittenDocument(t, d)
	for i := range 3 {
		got, err := h.findChartDownload(t.Context(), "stable", upstreamURL, h.fetchIndex(t.Context(), "stable", upstreamURL), strings.Repeat("a", 64), "a-1.0.0.tgz")
		if err != nil || got != upstreamURL+"/a-1.0.0.tgz" {
			t.Fatalf("lookup %d = %q, %v", i+1, got, err)
		}
	}
	if got := store.opens.Load(); got != 1 {
		t.Errorf("index read %d times, want 1", got)
	}
}

// TestGemVersionsOverMaxSizeIsFiltered checks that /versions is rewritten
// line by line from storage, so cooldown filters one over metadata_max_size
// too, on the first request and after a 304, gzip-compressed or not.
func TestGemVersionsOverMaxSizeIsFiltered(t *testing.T) {
	for _, encoding := range []string{"", "gzip"} {
		t.Run("encoding "+encoding, func(t *testing.T) {
			now := time.Now()
			registry := &gemRegistry{}
			registry.set(now, gemVersionAt("1.0.0", now.Add(-10*24*time.Hour)), gemVersionAt("2.0.0", now.Add(-time.Hour)))
			other := strings.Repeat("other 1.0.0 0123456789abcdef0123456789abcdef\n", 200)
			registry.versions = append(registry.versions, other...)
			var full atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/versions" {
					registry.ServeHTTP(w, r)
					return
				}
				w.Header().Set(headerETag, `"v1"`)
				if r.Header.Get("If-None-Match") == `"v1"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				full.Add(1)
				if encoding == "" {
					registry.ServeHTTP(w, r)
					return
				}
				w.Header().Set(headerContentEncoding, encoding)
				zw := gzip.NewWriter(w)
				_, _ = zw.Write(registry.versions)
				_ = zw.Close()
			}))
			defer upstream.Close()

			proxy, db, _, _ := setupTestProxy(t)
			proxy.CacheMetadata = true
			proxy.MetadataTTL = time.Hour
			proxy.MetadataMaxSize = 2048
			proxy.SetMetadataRewriteCacheSize(1 << 20)
			proxy.Cooldown = &cooldown.Config{Default: "3d"}
			h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL).Routes()

			info := getGem(t, h, "/info/foo")
			want := "created_at: " + now.UTC().Format(time.RFC3339) + "\n---\n" +
				"foo 1.0.0 " + gem.IndexMD5(info.Body.Bytes()) + "\nbar 1.0.0 0123456789abcdef0123456789abcdef\n" + other
			for i := range 2 {
				if got := getGem(t, h, "/versions").Body.String(); got != want {
					t.Fatalf("request %d: /versions = %.200q, want %.200q", i+1, got, want)
				}
				if _, err := db.Exec(db.Rebind(`UPDATE metadata_cache SET fetched_at = ? WHERE name = 'versions'`), now.Add(-2*time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			if got := full.Load(); got != 1 {
				t.Errorf("upstream sent /versions %d times, want 1", got)
			}
		})
	}
}
