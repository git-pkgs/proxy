package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/denylist"
)

// TestDenylistReplaceRefiltersCachedMetadata checks that replacing the
// denylist applies to metadata already cached and rewritten: the next
// request is filtered by the new denylist, from the cached document, both
// through the proxy and through a cooldown view made of it before the
// replacement.
func TestDenylistReplaceRefiltersCachedMetadata(t *testing.T) {
	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"demo","dist-tags":{"latest":"2.0.0"},"versions":{` +
			`"1.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-1.0.0.tgz"}},` +
			`"2.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-2.0.0.tgz"}}}}`))
	}))
	defer upstream.Close()

	proxy, _, _, _ := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.SetMetadataRewriteCacheSize(1 << 20)
	proxy.Denylist = new(denylist.Policy)
	view := proxy.WithCooldown(&cooldown.Config{}, 0, func(string) time.Duration { return 0 })

	for name, p := range map[string]*Proxy{"proxy": proxy, "view": view} {
		t.Run(name, func(t *testing.T) {
			proxy.Denylist.Replace(nil)
			handler := NewNPMHandler(p, "http://proxy.example", upstream.URL).Routes()
			get := func() (body, etag string) {
				t.Helper()
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/demo", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
				return rec.Body.String(), rec.Header().Get("ETag")
			}

			before, beforeETag := get()
			if !strings.Contains(before, "demo-2.0.0.tgz") {
				t.Fatalf("2.0.0 missing before the denylist names it: %s", before)
			}

			policy, err := denylist.New([]denylist.Entry{{PURL: "pkg:npm/demo@2.0.0"}})
			if err != nil {
				t.Fatal(err)
			}
			proxy.Denylist.Replace(policy)
			denied, deniedETag := get()
			if strings.Contains(denied, "demo-2.0.0.tgz") || !strings.Contains(denied, `"latest":"1.0.0"`) {
				t.Fatalf("2.0.0 still served after the denylist named it: %s", denied)
			}
			if deniedETag == beforeETag {
				t.Errorf("ETag %s unchanged though the document changed", deniedETag)
			}

			proxy.Denylist.Replace(nil)
			if after, _ := get(); after != before {
				t.Fatalf("after clearing the denylist got %s, want %s", after, before)
			}
		})
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Errorf("upstream calls = %d, want 1: cached metadata should be filtered again, not fetched", got)
	}
}

// TestRewriteDuringDenylistReplaceIsNotCached checks that a rewrite during
// which the denylist is replaced is served but not cached: its output may
// come from another denylist than the one its cache key names. The reload
// here goes from a denylist back to the same one, so the key is the same
// before and after.
func TestRewriteDuringDenylistReplaceIsNotCached(t *testing.T) {
	proxy, db, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.SetMetadataRewriteCacheSize(1 << 20)
	proxy.Denylist = new(denylist.Policy)
	denied, err := denylist.New([]denylist.Entry{{PURL: "pkg:npm/demo@2.0.0"}})
	if err != nil {
		t.Fatal(err)
	}
	proxy.Denylist.Replace(denied)
	reload := func() {
		proxy.Denylist.Replace(nil)
		proxy.Denylist.Replace(denied)
	}

	body := []byte(`{"name":"demo"}`)
	proxy.cacheMetadataBlob(t.Context(), "npm", "demo", metadataStoragePath("npm", "demo"), &upstreamMetadata{body: body})
	entry, err := db.GetMetadataCache("npm", "demo")
	if err != nil || entry == nil {
		t.Fatalf("metadata row = %+v, %v", entry, err)
	}
	digest := entry.ContentDigest.String

	cases := map[string]func(during func()) (rewrittenMetadata, error){
		"in memory": func(during func()) (rewrittenMetadata, error) {
			return proxy.cachedRewrite(t.Context(), "npm", "http://proxy", "demo", body, digest, func(b []byte) ([]byte, []string, error) {
				during()
				return b, nil, nil
			})
		},
		"streamed": func(during func()) (rewrittenMetadata, error) {
			return proxy.streamedRewrite(t.Context(), "npm", "http://proxy", "demo", entry, nil, func(_ func() (io.ReadCloser, error), w io.Writer) error {
				during()
				_, err := w.Write(body)
				return err
			})
		},
	}
	for name, rewrite := range cases {
		t.Run(name, func(t *testing.T) {
			key, _ := proxy.rewriteKey("npm", "http://proxy", "demo", digest, nil)
			if _, err := rewrite(reload); err != nil {
				t.Fatal(err)
			}
			if _, ok := proxy.rewrites.get(key); ok {
				t.Fatal("a rewrite made across a reload was cached")
			}
			if _, err := rewrite(func() {}); err != nil {
				t.Fatal(err)
			}
			if _, ok := proxy.rewrites.get(key); !ok {
				t.Fatal("a rewrite under one denylist was not cached")
			}
			proxy.SetMetadataRewriteCacheSize(1 << 20)
		})
	}
}
