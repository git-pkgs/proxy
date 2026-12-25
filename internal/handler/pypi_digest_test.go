package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/registries/fetch"
)

const pypiDigestPath = "/packages/packages/ab/cd/ef0123456789/demo-1.0.0.tar.gz"

// pypiDigestSetup serves the JSON API for demo, which the test sets with
// setJSON (an empty document answers 404), and counts its requests.
// cache_metadata is off, so every lookup reaches upstream.
func pypiDigestSetup(t *testing.T) (h http.Handler, proxy *Proxy, setJSON func(string), jsonRequests *atomic.Int64, fetcher *mockFetcher) {
	t.Helper()
	handler, setJSON, jsonRequests, fetcher := pypiDigestHandler(t)
	return handler.Routes(), handler.proxy, setJSON, jsonRequests, fetcher
}

func pypiDigestHandler(t *testing.T) (handler *PyPIHandler, setJSON func(string), jsonRequests *atomic.Int64, fetcher *mockFetcher) {
	t.Helper()
	var mu sync.Mutex
	document := ""
	jsonRequests = &atomic.Int64{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/pypi/demo/json" {
			http.NotFound(w, r)
			return
		}
		jsonRequests.Add(1)
		if document == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentTypeJSON)
		_, _ = io.WriteString(w, document)
	}))
	t.Cleanup(upstream.Close)

	proxy, _, _, fetcher := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	setJSON = func(s string) {
		mu.Lock()
		defer mu.Unlock()
		document = s
	}
	return &PyPIHandler{proxy: proxy, upstreamURL: upstream.URL, downloadURL: upstream.URL, proxyURL: "http://localhost"},
		setJSON, jsonRequests, fetcher
}

// pypiDigestJSON is a JSON API document listing demo-1.0.0.tar.gz with the
// SHA-256 of content, uploaded a month ago.
func pypiDigestJSON(content string) string {
	return `{"releases": {"1.0.0": [{"filename": "demo-1.0.0.tar.gz", "digests": {"sha256": "` + sha256Hex(content) +
		`"}, "upload_time_iso_8601": "` + uploaded(30*24*time.Hour) + `"}]}}`
}

func pypiDigestGet(t *testing.T, h http.Handler, fetcher *mockFetcher, upstreamContent string) *httptest.ResponseRecorder {
	t.Helper()
	fetcher.mu.Lock()
	fetcher.fetchCalled = false
	fetcher.artifact = &fetch.Artifact{Body: io.NopCloser(strings.NewReader(upstreamContent)), ContentType: "application/octet-stream"}
	fetcher.mu.Unlock()
	return serveGet(t, h, pypiDigestPath)
}

func wantPyPIFile(t *testing.T, w *httptest.ResponseRecorder, content string) {
	t.Helper()
	wantStatus(t, w, http.StatusOK, "")
	if w.Body.String() != content {
		t.Errorf("body = %q, want %q", w.Body.String(), content)
	}
}

// TestPyPIDownloadChecksTheDeclaredSHA256 checks that a fetched file is
// served and cached only when it has the SHA-256 the JSON API lists for it.
func TestPyPIDownloadChecksTheDeclaredSHA256(t *testing.T) {
	h, proxy, setJSON, _, fetcher := pypiDigestSetup(t)
	setJSON(pypiDigestJSON("sdist"))

	w := pypiDigestGet(t, h, fetcher, "tampered")
	if w.Code == http.StatusOK {
		t.Fatalf("served a file whose SHA-256 differs from the declared one: %q", w.Body.String())
	}
	if cached, err := proxy.HasCachedArtifact(t.Context(), "pypi", "demo", "1.0.0", "demo-1.0.0.tar.gz"); err != nil || cached {
		t.Errorf("cached = %v, %v; the mismatching file must not be cached", cached, err)
	}

	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "sdist"), "sdist")
}

// pypiDigestCached seeds demo-1.0.0.tar.gz in the artifact cache and, with
// cache_metadata on, the JSON API document in the metadata cache.
func pypiDigestCached(t *testing.T, content, document string) (h http.Handler, jsonRequests *atomic.Int64, fetcher *mockFetcher) {
	t.Helper()
	handler, setJSON, jsonRequests, fetcher := pypiDigestHandler(t)
	proxy := handler.proxy
	proxy.CacheMetadata, proxy.MetadataTTL = true, time.Hour
	seedPackage(t, dbOf(proxy), proxy.Storage.(*mockStorage), "pypi", "demo", "1.0.0", "demo-1.0.0.tar.gz", content)
	setJSON(document)
	if _, _, err := proxy.FetchOrCacheMetadata(t.Context(), "pypi", "demo/json", handler.jsonURL("demo")); err != nil {
		t.Fatal(err)
	}
	return handler.Routes(), jsonRequests, fetcher
}

// TestPyPICachedDownloadIsCheckedAgainstTheCachedDocument checks the case of
// an upstream switch with cache_metadata on: a cached file whose SHA-256 is
// not the one the cached JSON API document lists is fetched again, since pip
// would refuse it, and the check asks the upstream nothing.
func TestPyPICachedDownloadIsCheckedAgainstTheCachedDocument(t *testing.T) {
	h, jsonRequests, fetcher := pypiDigestCached(t, "sdist", pypiDigestJSON("sdist"))
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "unused"), "sdist")
	if fetcher.fetchCalled {
		t.Error("fetched a cached file whose SHA-256 matches the declared one")
	}
	if got := jsonRequests.Load(); got != 1 {
		t.Errorf("JSON API requests = %d, want only the one that filled the cache", got)
	}

	h, jsonRequests, fetcher = pypiDigestCached(t, "old upstream", pypiDigestJSON("new upstream"))
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "new upstream"), "new upstream")
	if !fetcher.fetchCalled {
		t.Error("served the cached file without fetching the one upstream lists now")
	}
	if got := jsonRequests.Load(); got != 1 {
		t.Errorf("JSON API requests = %d, want only the one that filled the cache", got)
	}
}

// TestPyPICachedDownloadNeedsNoUpstream checks that without cache_metadata a
// cached file is served without reading the JSON API, whatever it lists now.
func TestPyPICachedDownloadNeedsNoUpstream(t *testing.T) {
	h, _, setJSON, jsonRequests, fetcher := pypiDigestSetup(t)
	setJSON(pypiDigestJSON("old upstream"))
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "old upstream"), "old upstream")

	setJSON(pypiDigestJSON("new upstream"))
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "new upstream"), "old upstream")
	if fetcher.fetchCalled {
		t.Error("fetched a cached file again")
	}
	if got := jsonRequests.Load(); got != 1 {
		t.Errorf("JSON API requests = %d, want 1, for the download that missed", got)
	}
}

// TestPyPIDownloadWithoutADeclaredSHA256 checks that a file is served as
// before when there is no SHA-256 to check it against: the upstream has no
// JSON API for the package, or its document doesn't list the file.
func TestPyPIDownloadWithoutADeclaredSHA256(t *testing.T) {
	for name, document := range map[string]string{
		"no JSON API":     "",
		"file not listed": `{"releases": {"0.9.0": [{"filename": "demo-0.9.0.tar.gz", "digests": {"sha256": "` + sha256Hex("other") + `"}}]}}`,
		"no digest":       `{"releases": {"1.0.0": [{"filename": "demo-1.0.0.tar.gz"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, _, setJSON, _, fetcher := pypiDigestSetup(t)
			setJSON(document)
			wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "sdist"), "sdist")

			wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "unused"), "sdist")
			if fetcher.fetchCalled {
				t.Error("fetched a cached file again")
			}
		})
	}
}

// TestPyPIDownloadKeepsACachedFileTheUpstreamDropped checks that a cached
// file stays downloadable when the cached JSON API document doesn't list it.
func TestPyPIDownloadKeepsACachedFileTheUpstreamDropped(t *testing.T) {
	h, _, fetcher := pypiDigestCached(t, "sdist", `{"releases": {}}`)
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "unused"), "sdist")
	if fetcher.fetchCalled {
		t.Error("fetched a cached file the upstream no longer lists")
	}
}

// TestPyPIDownloadReadsTheJSONAPIOnce checks that with cooldown on, the
// document the cooldown check read also gives the SHA-256, rather than a
// second request.
func TestPyPIDownloadReadsTheJSONAPIOnce(t *testing.T) {
	h, proxy, setJSON, jsonRequests, fetcher := pypiDigestSetup(t)
	proxy.Cooldown = &cooldown.Config{Default: "7d"}
	setJSON(pypiDigestJSON("sdist"))

	if w := pypiDigestGet(t, h, fetcher, "tampered"); w.Code == http.StatusOK {
		t.Fatalf("served a file whose SHA-256 differs from the declared one: %q", w.Body.String())
	}
	if got := jsonRequests.Load(); got != 1 {
		t.Errorf("JSON API requests = %d, want 1", got)
	}
}

// TestPyPIDownloadReadsAMissingJSONAPIOnce checks that with cooldown on, a
// package the JSON API doesn't know is asked for once: the cooldown check's
// 404 also answers the SHA-256 lookup.
func TestPyPIDownloadReadsAMissingJSONAPIOnce(t *testing.T) {
	h, proxy, _, jsonRequests, fetcher := pypiDigestSetup(t)
	proxy.Cooldown = &cooldown.Config{Default: "7d"}

	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "sdist"), "sdist")
	if got := jsonRequests.Load(); got != 1 {
		t.Errorf("JSON API requests = %d, want 1", got)
	}
}

// TestPyPIDownloadIsNotCheckedAgainstAStaleDocument checks that a document
// the metadata cache serves because the JSON API failed, which a previous
// upstream may have sent, doesn't decide whether a file is served.
func TestPyPIDownloadIsNotCheckedAgainstAStaleDocument(t *testing.T) {
	for _, withCooldown := range []bool{false, true} {
		name := "without cooldown"
		if withCooldown {
			name = "with cooldown"
		}
		t.Run(name, func(t *testing.T) {
			handler, setJSON, _, fetcher := pypiDigestHandler(t)
			proxy := handler.proxy
			proxy.CacheMetadata, proxy.MetadataTTL = true, time.Nanosecond
			if withCooldown {
				proxy.Cooldown = &cooldown.Config{Default: "7d"}
			}
			setJSON(pypiDigestJSON("old upstream"))
			if _, _, err := proxy.FetchOrCacheMetadata(t.Context(), "pypi", "demo/json", handler.jsonURL("demo")); err != nil {
				t.Fatal(err)
			}
			setJSON("") // the JSON API now answers 404
			awaitClock()

			wantPyPIFile(t, pypiDigestGet(t, handler.Routes(), fetcher, "new upstream"), "new upstream")
		})
	}
}

// TestPyPIDownloadIsNotCheckedAgainstADocumentBeingRefreshed checks the same
// for a document past its TTL that metadata_refresh_wait serves while the
// JSON API is asked again. Cooldown still reads the upload time from it.
func TestPyPIDownloadIsNotCheckedAgainstADocumentBeingRefreshed(t *testing.T) {
	for _, window := range []string{"", "7d"} {
		upstream := newHeldUpstream(t, pypiDigestJSON("old upstream"))
		proxy, _, _, fetcher := setupTestProxy(t)
		t.Cleanup(func() {
			upstream.release()
			proxy.WaitForDetached()
		})
		proxy.HTTPClient = upstream.Client()
		proxy.Cooldown = &cooldown.Config{Default: window}
		proxy.CacheMetadata, proxy.MetadataTTL, proxy.MetadataStaleMaxAge = true, time.Hour, 24*time.Hour
		handler := &PyPIHandler{proxy: proxy, upstreamURL: upstream.URL, downloadURL: upstream.URL, proxyURL: "http://localhost"}
		if _, _, err := proxy.FetchOrCacheMetadata(t.Context(), "pypi", "demo/json", handler.jsonURL("demo")); err != nil {
			t.Fatal(err)
		}
		expireCachedMetadata(t, proxy, "pypi", "demo/json")
		upstream.hold()
		time.AfterFunc(10*time.Second, upstream.release) // a download that waits for it fails

		wantPyPIFile(t, pypiDigestGet(t, handler.Routes(), fetcher, "new upstream"), "new upstream")
	}
}

func pypiStaleMetadataSetup(t *testing.T, uploadedAt time.Duration) (handler *PyPIHandler, setStatus func(int), jsonRequests *atomic.Int64, fetcher *mockFetcher) {
	t.Helper()
	var mu sync.Mutex
	status := http.StatusOK
	document := `{"releases": {"1.0.0": [{"filename": "demo-1.0.0.tar.gz", "digests": {"sha256": "` +
		sha256Hex("old upstream") + `"}, "upload_time_iso_8601": "` + uploaded(uploadedAt) + `"}]}}`
	jsonRequests = &atomic.Int64{}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/demo/json" {
			http.NotFound(w, r)
			return
		}
		jsonRequests.Add(1)
		mu.Lock()
		st, doc := status, document
		mu.Unlock()
		if st != http.StatusOK {
			w.WriteHeader(st)
			return
		}
		w.Header().Set("Content-Type", contentTypeJSON)
		_, _ = io.WriteString(w, doc)
	}))
	t.Cleanup(upstream.Close)

	proxy, _, _, fetcher := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	proxy.CacheMetadata, proxy.MetadataTTL = true, 0
	proxy.Cooldown = &cooldown.Config{Default: "7d"}
	handler = &PyPIHandler{proxy: proxy, upstreamURL: upstream.URL, downloadURL: upstream.URL, proxyURL: "http://localhost"}

	if _, _, err := proxy.FetchOrCacheMetadata(t.Context(), "pypi", "demo/json", handler.jsonURL("demo")); err != nil {
		t.Fatal(err)
	}

	setStatus = func(code int) {
		mu.Lock()
		defer mu.Unlock()
		status = code
	}
	return handler, setStatus, jsonRequests, fetcher
}

// TestPyPICooldownDoesNotUseAStaleDocument checks that when the JSON API fails
// and the metadata cache falls back to a stale copy, cooldown handles the
// upstream failure rather than reading the stale copy's upload time: a 500
// fails the uncached download with 502, and a 404 serves it unchecked.
func TestPyPICooldownDoesNotUseAStaleDocument(t *testing.T) {
	t.Run("500 with stale document outside cooldown fails", func(t *testing.T) {
		handler, setStatus, jsonRequests, fetcher := pypiStaleMetadataSetup(t, 30*24*time.Hour)
		setStatus(http.StatusInternalServerError)

		w := pypiDigestGet(t, handler.Routes(), fetcher, "new upstream")
		wantStatus(t, w, http.StatusBadGateway, "")
		if !strings.Contains(w.Body.String(), "failed to check cooldown") {
			t.Errorf("body = %q, want it to contain %q", w.Body.String(), "failed to check cooldown")
		}
		if fetcher.fetchCalled {
			t.Error("fetched file despite JSON API error under cooldown")
		}
		if got := jsonRequests.Load(); got != 2 {
			t.Errorf("JSON API requests = %d, want 2 (1 to seed cache, 1 for download)", got)
		}
	})

	t.Run("404 with stale document inside cooldown serves file", func(t *testing.T) {
		handler, setStatus, jsonRequests, fetcher := pypiStaleMetadataSetup(t, time.Hour)
		setStatus(http.StatusNotFound)

		wantPyPIFile(t, pypiDigestGet(t, handler.Routes(), fetcher, "new upstream"), "new upstream")
		if got := jsonRequests.Load(); got != 2 {
			t.Errorf("JSON API requests = %d, want 2 (1 to seed cache, 1 for download)", got)
		}
	})
}
