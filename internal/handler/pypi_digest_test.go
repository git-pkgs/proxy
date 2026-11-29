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

	proxy, _, _, fetcher = setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	setJSON = func(s string) {
		mu.Lock()
		defer mu.Unlock()
		document = s
	}
	return (&PyPIHandler{proxy: proxy, upstreamURL: upstream.URL, downloadURL: upstream.URL, proxyURL: "http://localhost"}).Routes(),
		proxy, setJSON, jsonRequests, fetcher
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

// TestPyPIDownloadRefetchesACachedFileWithAnotherSHA256 checks the case of an
// upstream switch: a cached file whose SHA-256 is not the one the upstream
// lists now is fetched again, since pip would refuse it.
func TestPyPIDownloadRefetchesACachedFileWithAnotherSHA256(t *testing.T) {
	h, _, setJSON, _, fetcher := pypiDigestSetup(t)
	setJSON(pypiDigestJSON("old upstream"))
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "old upstream"), "old upstream")

	// Still the same listing: the cached copy is served.
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "unused"), "old upstream")
	if fetcher.fetchCalled {
		t.Error("fetched a cached file whose SHA-256 matches the declared one")
	}

	setJSON(pypiDigestJSON("new upstream"))
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "new upstream"), "new upstream")
	if !fetcher.fetchCalled {
		t.Error("served the cached file without fetching the one upstream lists now")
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
// file stays downloadable once the upstream's JSON API no longer lists it.
func TestPyPIDownloadKeepsACachedFileTheUpstreamDropped(t *testing.T) {
	h, _, setJSON, _, fetcher := pypiDigestSetup(t)
	setJSON(pypiDigestJSON("sdist"))
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "sdist"), "sdist")

	setJSON(`{"releases": {}}`)
	wantPyPIFile(t, pypiDigestGet(t, h, fetcher, "unused"), "sdist")
	setJSON("")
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
