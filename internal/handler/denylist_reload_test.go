package handler

import (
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
