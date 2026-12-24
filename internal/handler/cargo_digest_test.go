package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/registries/fetch"
)

// cargoDigestTest is a CargoHandler whose upstream serves index for every
// crate, or 404 when it is empty, and counts its requests. While held is set,
// requests wait until it is closed.
type cargoDigestTest struct {
	*CargoHandler
	fetcher  *mockFetcher
	index    string
	requests int
	held     chan struct{}
}

func newCargoDigestTest(t *testing.T, index, cooldownDefault string) *cargoDigestTest {
	t.Helper()
	proxy, _, _, fetcher := setupTestProxy(t)
	c := &cargoDigestTest{CargoHandler: NewCargoHandler(proxy, "http://proxy.test", "", ""), fetcher: fetcher, index: index}
	proxy.Cooldown = &cooldown.Config{Default: cooldownDefault}
	proxy.HTTPClient = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		c.requests++
		if c.held != nil {
			<-c.held
		}
		w := httptest.NewRecorder()
		if c.index == "" {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, c.index)
		return w.Result(), nil
	})}
	return c
}

func (c *cargoDigestTest) download(t *testing.T, upstreamContent string) *httptest.ResponseRecorder {
	t.Helper()
	c.fetcher.artifact = &fetch.Artifact{Body: io.NopCloser(strings.NewReader(upstreamContent))}
	return serveGet(t, c.Routes(), "/crates/Demo/1.0.0/download")
}

func (c *cargoDigestTest) wantDownload(t *testing.T, upstreamContent, want string) {
	t.Helper()
	if w := c.download(t, upstreamContent); w.Code != http.StatusOK || w.Body.String() != want {
		t.Errorf("download = %d %q, want 200 %q", w.Code, w.Body.String(), want)
	}
}

func cargoIndexLine(version, cksum string) string {
	return `{"name":"Demo","vers":"` + version + `","cksum":"` + cksum + `","pubtime":"` + uploaded(30*24*time.Hour) + `"}`
}

// TestCargoDownloadChecksTheDeclaredSHA256 checks that a crate is served and
// cached only when it has the index's cksum, that a miss reads the index
// once, also with cooldown on, and that a cached crate needs no upstream.
func TestCargoDownloadChecksTheDeclaredSHA256(t *testing.T) {
	for _, window := range []string{"", "7d"} {
		t.Run("cooldown "+window, func(t *testing.T) {
			c := newCargoDigestTest(t, cargoIndexLine("1.0.0", sha256Hex("crate")), window)
			if w := c.download(t, "tampered"); w.Code == http.StatusOK {
				t.Errorf("served a crate with another SHA-256: %q", w.Body.String())
			}
			if cached, err := c.proxy.HasCachedArtifact(t.Context(), "cargo", "Demo", "1.0.0", "Demo-1.0.0.crate"); err != nil || cached {
				t.Errorf("cached = %v, %v, want the mismatching crate left out", cached, err)
			}
			if c.requests != 1 {
				t.Errorf("index requests = %d, want 1", c.requests)
			}

			c.wantDownload(t, "crate", "crate")
			c.requests = 0
			c.wantDownload(t, "unused", "crate")
			if c.requests != 0 {
				t.Errorf("index requests for a cached crate = %d, want 0", c.requests)
			}
		})
	}
}

// TestCargoDownloadWithoutADeclaredSHA256 checks that a crate is served as
// before when there is no index, or none with a usable cksum.
func TestCargoDownloadWithoutADeclaredSHA256(t *testing.T) {
	for _, index := range []string{"", cargoIndexLine("0.9.0", sha256Hex("other")), cargoIndexLine("1.0.0", "ab")} {
		newCargoDigestTest(t, index, "").wantDownload(t, "crate", "crate")
	}
}

// TestCargoDownloadWithACachedIndex checks that an index cached within its
// TTL decides whether a cached crate is fetched again, and that a stale one
// or one served while it is refreshed, which a previous upstream may have
// sent, refuses nothing.
func TestCargoDownloadWithACachedIndex(t *testing.T) {
	for _, window := range []string{"", "7d"} {
		c := newCargoDigestTest(t, cargoIndexLine("1.0.0", sha256Hex("new")), window)
		c.proxy.CacheMetadata, c.proxy.MetadataTTL = true, time.Hour
		seedPackage(t, dbOf(c.proxy), c.proxy.Storage.(*mockStorage), "cargo", "Demo", "1.0.0", "Demo-1.0.0.crate", "old")
		wantStatus(t, serveGet(t, c.Routes(), "/De/mo/Demo"), http.StatusOK, "")
		c.wantDownload(t, "new", "new")
		if c.requests != 1 {
			t.Errorf("cooldown %q: index requests = %d, want the one that filled the cache", window, c.requests)
		}

		c = newCargoDigestTest(t, cargoIndexLine("1.0.0", sha256Hex("old")), window)
		c.proxy.CacheMetadata, c.proxy.MetadataTTL = true, 0
		wantStatus(t, serveGet(t, c.Routes(), "/de/mo/demo"), http.StatusOK, "")
		c.index = ""
		c.wantDownload(t, "new", "new")
		if c.requests != 2 {
			t.Errorf("cooldown %q: index requests with a stale index = %d, want 2", window, c.requests)
		}

		c = newCargoDigestTest(t, cargoIndexLine("1.0.0", sha256Hex("old")), window)
		c.proxy.CacheMetadata, c.proxy.MetadataTTL, c.proxy.MetadataStaleMaxAge = true, time.Hour, 24*time.Hour
		wantStatus(t, serveGet(t, c.Routes(), "/de/mo/demo"), http.StatusOK, "")
		expireCachedMetadata(t, c.proxy, "cargo", "demo")
		c.held = make(chan struct{})
		release := sync.OnceFunc(func() { close(c.held) })
		time.AfterFunc(10*time.Second, release) // a download that waits for it fails
		c.wantDownload(t, "new", "new")
		release()
		c.proxy.WaitForDetached()
	}
}

// TestCargoDownloadFromANamedRepository checks that a named repository's
// crate isn't checked against the index of another with the same name.
func TestCargoDownloadFromANamedRepository(t *testing.T) {
	c := newCargoDigestTest(t, cargoIndexLine("1.0.0", sha256Hex("public")), "")
	c.proxy.CacheMetadata, c.proxy.MetadataTTL = true, time.Hour
	wantStatus(t, serveGet(t, c.Routes(), "/de/mo/demo"), http.StatusOK, "")
	c.ForRepository("corp")
	c.index = cargoIndexLine("1.0.0", sha256Hex("corp"))
	c.wantDownload(t, "corp", "corp")
}
