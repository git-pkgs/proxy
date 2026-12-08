package handler

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
)

func TestHexRegistryRelay(t *testing.T) {
	paths := []string{"/names", "/versions", "/packages/testpkg", "/keys/intermediate", "/keys/signing", "/public_key"}
	body := buildHexSigned(buildHexPackage("testpkg", []string{testVersion100}))
	for _, cache := range []bool{false, true} {
		for _, path := range paths {
			t.Run(strconv.FormatBool(cache)+path, func(t *testing.T) {
				checkHexRegistryRelay(t, cache, path, body)
			})
		}
	}
}

func checkHexRegistryRelay(t *testing.T, cache bool, path string, body []byte) {
	t.Helper()
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = cache
	proxy.MetadataTTL = time.Hour
	const etag = `"registry"`
	modified := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	expires := time.Now().Add(time.Hour).Unix()
	freshness := func(n int64) string {
		return "expires=" + strconv.FormatInt(expires+n, 10) + "; key=" + strings.Repeat("a", 64) + "; sig=YWJj"
	}
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if r.URL.Path != path || r.Header.Get(headerAcceptEncoding) != "identity" {
			t.Errorf("upstream request: %s, encoding %q", r.URL.Path, r.Header.Get(headerAcceptEncoding))
		}
		w.Header().Set("X-Hex-Freshness", freshness(n))
		w.Header().Set(headerETag, etag)
		w.Header().Set(headerLastModified, modified)
		w.Header().Set(headerContentType, "application/octet-stream")
		w.Header().Set(headerContentEncoding, "gzip")
		if r.Header.Get("If-None-Match") == etag || r.Header.Get("If-Modified-Since") == modified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set(headerContentLength, strconv.Itoa(len(body)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(upstream.Close)
	h := NewHexHandlerWithUpstreams(proxy, "http://proxy.test", upstream.URL, upstream.URL).Routes()
	cases := []struct {
		method, conditional, value string
		status                     int
	}{
		{http.MethodGet, "", "", http.StatusOK},
		{http.MethodGet, "", "", http.StatusOK},
		{http.MethodGet, "If-None-Match", etag, http.StatusNotModified},
		{http.MethodGet, "If-Modified-Since", modified, http.StatusNotModified},
		{http.MethodHead, "", "", http.StatusOK},
	}
	for i, tc := range cases {
		req := httptest.NewRequest(tc.method, path, nil)
		req.Header.Set(headerAcceptEncoding, "gzip")
		if tc.conditional != "" {
			req.Header.Set(tc.conditional, tc.value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.status || w.Header().Get("X-Hex-Freshness") != freshness(int64(i+1)) || w.Header().Get(headerETag) != etag {
			t.Fatalf("request %d: status %d, headers %v", i, w.Code, w.Header())
		}
		checkHexRelayBody(t, w, body, tc.method == http.MethodGet && tc.status == http.StatusOK)
	}
	if requests.Load() != int64(len(cases)) {
		t.Fatalf("upstream requests = %d, want %d", requests.Load(), len(cases))
	}
}

func TestHexRelayResponseHeaders(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotModified, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			unwanted := []string{"Cache-Control", "Age", "Set-Cookie", "Alt-Svc", "Strict-Transport-Security", "Accept-Ranges"}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, header := range unwanted {
					w.Header().Set(header, "upstream")
				}
				w.Header().Set("Content-Security-Policy", "upstream")
				w.Header().Set("X-Request-ID", "upstream")
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
			}))
			t.Cleanup(upstream.Close)
			h := NewHexHandlerWithUpstreams(testProxy(), "http://proxy.test", upstream.URL, upstream.URL).Routes()
			w := httptest.NewRecorder()
			w.Header().Set("Content-Security-Policy", "sandbox")
			w.Header().Set("X-Request-ID", "proxy")
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/packages/testpkg", nil))
			if w.Code != status || w.Header().Get("Retry-After") != "60" {
				t.Fatalf("status %d, headers %v", w.Code, w.Header())
			}
			for _, header := range unwanted {
				if w.Header().Get(header) != "" {
					t.Errorf("forwarded %s", header)
				}
			}
			if got := w.Header().Values("Content-Security-Policy"); len(got) != 1 || got[0] != "sandbox" {
				t.Errorf("proxy CSP changed: %v", got)
			}
			if got := w.Header().Values("X-Request-ID"); len(got) != 1 || got[0] != "proxy" {
				t.Errorf("proxy request ID changed: %v", got)
			}
		})
	}
}

func TestHexRelayCooldownExemption(t *testing.T) {
	exempt := buildHexSigned(buildHexPackage("exempt", []string{testVersion100, "2.0.0"}))
	covered := buildHexSigned(buildHexPackage("covered", []string{testVersion100, "2.0.0"}))
	times := hexAPIJSON(t, map[string]time.Duration{testVersion100: 7 * 24 * time.Hour, "2.0.0": time.Hour})
	const freshness = "upstream freshness"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/packages/exempt":
			w.Header().Set("X-Hex-Freshness", freshness)
			_, _ = w.Write(exempt)
		case "/packages/covered":
			w.Header().Set("X-Hex-Freshness", freshness)
			_, _ = w.Write(covered)
		case "/api/packages/covered":
			_, _ = w.Write(times)
		default:
			t.Errorf("unexpected upstream request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.Cooldown = &cooldown.Config{Default: "3d", Packages: map[string]string{"pkg:hex/exempt": "0"}}
	h := NewHexHandlerWithUpstreams(proxy, "http://proxy.test", upstream.URL, upstream.URL).Routes()
	w := getWith(t, h, "/packages/exempt", nil)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), exempt) || w.Header().Get("X-Hex-Freshness") != freshness {
		t.Fatalf("exempt package: status %d, headers %v", w.Code, w.Header())
	}
	w = getWith(t, h, "/packages/covered", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("covered package: status %d", w.Code)
	}
	if versions := hexVersions(t, w.Body.Bytes()); len(versions) != 1 || versions[0] != testVersion100 {
		t.Errorf("filtered versions = %v", versions)
	}
	if w.Header().Get("X-Hex-Freshness") != "" {
		t.Error("filtered package retained upstream freshness")
	}
}

func checkHexRelayBody(t *testing.T, w *httptest.ResponseRecorder, body []byte, hasBody bool) {
	t.Helper()
	if !hasBody {
		if w.Body.Len() != 0 {
			t.Fatal("HEAD or 304 response has a body")
		}
		return
	}
	if !bytes.Equal(w.Body.Bytes(), body) || w.Header().Get(headerContentEncoding) != "gzip" {
		t.Fatal("registry bytes or encoding changed")
	}
}

func TestHexRegistryIgnoresOldCache(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.cacheMetadataBlob(t.Context(), "hex", "packages/testpkg", metadataStoragePath("hex", "packages/testpkg"), &upstreamMetadata{
		body: buildHexSigned(buildHexPackage("testpkg", []string{testVersion100})), etag: `"old"`,
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			t.Error("sent validator from an old cache entry")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(upstream.Close)
	h := NewHexHandlerWithUpstreams(proxy, "http://proxy.test", upstream.URL, upstream.URL).Routes()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/packages/testpkg", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want upstream failure without cached metadata", w.Code)
	}
}
