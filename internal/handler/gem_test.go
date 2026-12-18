package handler

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/metadata/gem"
)

func TestGemParseFilename(t *testing.T) {
	tests := []struct {
		filename    string
		wantName    string
		wantVersion string
	}{
		{"rails-7.1.0.gem", "rails", "7.1.0"},
		{"aws-sdk-s3-1.142.0.gem", "aws-sdk-s3", "1.142.0"},
		{"nokogiri-1.15.4-x86_64-linux.gem", "nokogiri", "1.15.4-x86_64-linux"},
		{"activerecord-7.0.8.gem", "activerecord", "7.0.8"},
		{"sorbet-static-0.5.11002-universal-darwin-22.gem", "sorbet-static", "0.5.11002-universal-darwin-22"},
		{"jruby-openssl-0.14.2-universal-java-17.gem", "jruby-openssl", "0.14.2-universal-java-17"},
		{"google-protobuf-3.25.3-arm64-darwin-23.gem", "google-protobuf", "3.25.3-arm64-darwin-23"},
		{"nokogiri-1.16.0-x64-mingw-ucrt.gem", "nokogiri", "1.16.0-x64-mingw-ucrt"},
		{"rake-13.1.0.pre.1.gem", "rake", "13.1.0.pre.1"},
		{"devise-2fa-1.0.0.gem", "devise-2fa", "1.0.0"},
		{"devise-2fa-1.0.0-java.gem", "devise-2fa", "1.0.0-java"},
		{"foo-2-1.0.0.gem", "foo-2", "1.0.0"},
		{"foo-2-1.gem", "foo-2", "1"},
		{"foo-2-x86_64-linux.gem", "foo", "2-x86_64-linux"},
		{"odd-1_0.gem", "odd", "1_0"},
		{"no-version.gem", "", ""},
		{"invalid", "", ""},
	}

	for _, tt := range tests {
		name, version := GemFilenameIdentity(tt.filename)
		if name != tt.wantName || version != tt.wantVersion {
			t.Errorf("GemFilenameIdentity(%q) = (%q, %q), want (%q, %q)",
				tt.filename, name, version, tt.wantName, tt.wantVersion)
		}
	}
}

func TestGemDownloadRefusesLongFilename(t *testing.T) {
	// Every "-1-" could start a version, and each try reads to the "!" at
	// the end before failing, so parsing this used to take minutes.
	filename := strings.Repeat("-1-aaaaaa", 100_000) + "!.gem"

	h := &GemHandler{proxy: testProxy(), upstreamURL: "http://upstream.invalid"}
	req := httptest.NewRequest(http.MethodGet, "/gems/x", nil)
	req.SetPathValue("filename", "x"+filename)
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		h.handleDownload(w, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("parsing a long gem filename did not finish within 5s")
	}
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestGemCompactIndexCooldown(t *testing.T) {
	now := time.Now()
	oldTime := now.Add(-7 * 24 * time.Hour).Format(time.RFC3339)
	recentTime := now.Add(-1 * time.Hour).Format(time.RFC3339)

	compactIndex := "---\n1.0.0 dep1:>= 1.0|checksum:abc123\n2.0.0 dep1:>= 1.0|checksum:def456\n"

	versionsJSON, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: oldTime},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: recentTime},
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/info/"):
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(compactIndex))
		case strings.HasPrefix(r.URL.Path, "/api/v1/versions/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(versionsJSON)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{
		Default: "3d",
	}

	h := &GemHandler{
		proxy:       proxy,
		upstreamURL: upstream.URL,
		proxyURL:    "http://proxy.local",
	}

	req := httptest.NewRequest(http.MethodGet, "/info/testgem", nil)
	req.SetPathValue("name", "testgem")
	w := httptest.NewRecorder()
	h.handleCompactIndex(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}

	body := w.Body.String()
	if !strings.Contains(body, "1.0.0") {
		t.Error("expected version 1.0.0 to survive filtering")
	}
	if strings.Contains(body, "2.0.0") {
		t.Error("expected version 2.0.0 to be filtered out")
	}
	if !strings.HasPrefix(body, "---\n") {
		t.Error("expected compact index header to be preserved")
	}
}

// gemCooldownUpstream serves index as /info/testgem, gzipped when the
// request accepts gzip as rubygems.org does, with 1.0.0 published a week ago
// and 2.0.0 an hour ago.
func gemCooldownUpstream(t *testing.T, index string, headers http.Header) *httptest.Server {
	t.Helper()
	now := time.Now()
	versionsJSON, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: now.Add(-7 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/testgem":
			for k, vv := range headers {
				w.Header()[k] = vv
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				_, _ = w.Write([]byte(index))
				return
			}
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(index))
			_ = gz.Close()
		case "/api/v1/versions/testgem.json":
			_, _ = w.Write(versionsJSON)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

func TestGemCompactIndexCooldownClientAcceptsGzip(t *testing.T) {
	index := "---\n1.0.0 dep1:>= 1.0|checksum:abc123\n2.0.0 dep1:>= 1.0|checksum:def456\n"
	upstream := gemCooldownUpstream(t, index, http.Header{
		"Etag":        {`"upstream"`},
		"Repr-Digest": {"sha-256=:upstream:"},
	})

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	h := &GemHandler{proxy: proxy, upstreamURL: upstream.URL}

	// Bundler sends Accept-Encoding: gzip by default.
	req := httptest.NewRequest(http.MethodGet, "/info/testgem", nil)
	req.Header.Set("Accept-Encoding", "gzip;q=1.0,deflate;q=0.6,identity;q=0.3")
	req.SetPathValue("name", "testgem")
	w := httptest.NewRecorder()
	h.handleCompactIndex(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if ce := w.Header().Get("Content-Encoding"); ce != "" {
		t.Errorf("Content-Encoding = %q, want none", ce)
	}
	want := "---\n1.0.0 dep1:>= 1.0|checksum:abc123\n"
	if got := w.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if v := w.Header().Get("Repr-Digest"); v != "" {
		t.Errorf("Repr-Digest = %q, upstream's value must not describe the filtered index", v)
	}
	if v := w.Header().Get("ETag"); v == "" || v == `"upstream"` {
		t.Errorf("ETag = %q, want one of the filtered index", v)
	}
}

func TestGemCompactIndexCooldownLongLine(t *testing.T) {
	// A version line longer than bufio.Scanner's 64 KB default used to end
	// the response early with a 200.
	long := "1.0.0 " + strings.Repeat("dep:>= 1.0,", 10_000) + "|checksum:abc"
	index := "---\n" + long + "\n2.0.0 |checksum:def\n3.0.0 |checksum:ghi\n"
	upstream := gemCooldownUpstream(t, index, nil)

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	h := &GemHandler{proxy: proxy, upstreamURL: upstream.URL}

	req := httptest.NewRequest(http.MethodGet, "/info/testgem", nil)
	req.SetPathValue("name", "testgem")
	w := httptest.NewRecorder()
	h.handleCompactIndex(w, req)

	want := "---\n" + long + "\n3.0.0 |checksum:ghi\n"
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("status = %d, body of %d bytes; want 200 with %d bytes", w.Code, w.Body.Len(), len(want))
	}
}

func TestGemCompactIndexCooldownOversizedIndex(t *testing.T) {
	index := "---\n1.0.0 |checksum:abc\n" + strings.Repeat("9.9.9 |checksum:zzz\n", 100)
	upstream := gemCooldownUpstream(t, index, nil)

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.MetadataMaxSize = 256
	h := &GemHandler{proxy: proxy, upstreamURL: upstream.URL}

	req := httptest.NewRequest(http.MethodGet, "/info/testgem", nil)
	req.SetPathValue("name", "testgem")
	w := httptest.NewRecorder()
	h.handleCompactIndex(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadGateway)
	}
}

func TestGemCompactIndexCooldownWithPlatformVersion(t *testing.T) {
	now := time.Now()
	recentTime := now.Add(-1 * time.Hour).Format(time.RFC3339)

	compactIndex := "---\n1.0.0 dep:>= 1.0|checksum:abc\n1.0.0-java dep:>= 1.0|checksum:def\n"

	versionsJSON, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: recentTime},
		{Number: "1.0.0", Platform: "java", CreatedAt: recentTime},
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/info/"):
			_, _ = w.Write([]byte(compactIndex))
		case strings.HasPrefix(r.URL.Path, "/api/v1/versions/"):
			_, _ = w.Write(versionsJSON)
		}
	}))
	defer upstream.Close()

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{
		Default: "3d",
	}

	h := &GemHandler{
		proxy:       proxy,
		upstreamURL: upstream.URL,
		proxyURL:    "http://proxy.local",
	}

	req := httptest.NewRequest(http.MethodGet, "/info/testgem", nil)
	req.SetPathValue("name", "testgem")
	w := httptest.NewRecorder()
	h.handleCompactIndex(w, req)

	body := w.Body.String()
	// Both ruby and java platform versions should be filtered
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 1 { // only "---"
		t.Errorf("expected only header line, got %d lines: %v", len(lines), lines)
	}
}

func TestGemCompactIndexNoCooldown(t *testing.T) {
	compactIndex := "---\n1.0.0 dep:>= 1.0|checksum:abc\n"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(compactIndex))
	}))
	defer upstream.Close()

	h := &GemHandler{
		proxy:       testProxy(), // no cooldown
		upstreamURL: upstream.URL,
		proxyURL:    "http://proxy.local",
	}

	req := httptest.NewRequest(http.MethodGet, "/info/testgem", nil)
	req.SetPathValue("name", "testgem")
	w := httptest.NewRecorder()
	h.handleCompactIndex(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestGemCompactIndexVersionsAPIFails(t *testing.T) {
	compactIndex := "---\n1.0.0 dep:>= 1.0|checksum:abc\n"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/info/"):
			_, _ = w.Write([]byte(compactIndex))
		case strings.HasPrefix(r.URL.Path, "/api/v1/versions/"):
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer upstream.Close()

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{
		Default: "3d",
	}

	h := &GemHandler{
		proxy:       proxy,
		upstreamURL: upstream.URL,
		proxyURL:    "http://proxy.local",
	}

	req := httptest.NewRequest(http.MethodGet, "/info/testgem", nil)
	req.SetPathValue("name", "testgem")
	w := httptest.NewRecorder()
	h.handleCompactIndex(w, req)

	// Without publish times the index can't be filtered, so it isn't served.
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadGateway)
	}
	if strings.Contains(w.Body.String(), "1.0.0") {
		t.Error("served the unfiltered index when the versions API failed")
	}
}

func TestGemParseVersions(t *testing.T) {
	now := time.Now()
	oldTime := now.Add(-7 * 24 * time.Hour).Format(time.RFC3339)
	recentTime := now.Add(-1 * time.Hour).Format(time.RFC3339)

	versionsJSON, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: oldTime},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: recentTime},
		{Number: "2.0.0", Platform: "java", CreatedAt: recentTime},
		{Number: "3.0.0", Platform: "ruby", CreatedAt: "not a time"},
	})

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{Default: "3d"}

	times, err := parseGemVersions(versionsJSON)
	if err != nil {
		t.Fatal(err)
	}
	docs := timedDocuments{published: times}
	h := &GemHandler{proxy: proxy}
	index := []byte("1.0.0 deps\n2.0.0 deps\n2.0.0-java deps\n3.0.0 deps\n4.0.0 deps\n")
	_, kept := h.computeFilteredIndex(context.Background(), index, "testgem", docs)
	if !slices.Equal(kept, []string{"1.0.0", "3.0.0", "4.0.0"}) {
		t.Errorf("kept versions = %v", kept)
	}
}

func TestGemCooldownVersionsSizeLimit(t *testing.T) {
	versionsJSON, _ := json.Marshal([]gemVersion{
		{Number: "2.0.0", Platform: "ruby", CreatedAt: time.Now().Add(-time.Hour).Format(time.RFC3339)},
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/versions/") {
			_, _ = w.Write(versionsJSON)
			_, _ = w.Write([]byte(strings.Repeat(" ", 4096)))
			return
		}
		_, _ = w.Write([]byte("---\n2.0.0 |checksum:abc\n"))
	}))
	defer upstream.Close()

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.MetadataMaxSize = 1024
	h := &GemHandler{proxy: proxy, upstreamURL: upstream.URL}

	req := httptest.NewRequest(http.MethodGet, "/info/testgem", nil)
	req.SetPathValue("name", "testgem")
	w := httptest.NewRecorder()
	h.handleCompactIndex(w, req)

	if w.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", w.Code, http.StatusBadGateway)
	}
}

const gemVersionsMismatchMsg = "gem /versions checksum mismatch, serving gem unmodified"

type countLogHandler struct {
	mu   sync.Mutex
	msgs []string
}

func (c *countLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (c *countLogHandler) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.msgs = append(c.msgs, r.Message)
	c.mu.Unlock()
	return nil
}
func (c *countLogHandler) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *countLogHandler) WithGroup(string) slog.Handler      { return c }
func (c *countLogHandler) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, m := range c.msgs {
		if m == gemVersionsMismatchMsg {
			n++
		}
	}
	return n
}

func TestGemVersionsCooldownRewritesMD5(t *testing.T) {
	now := time.Now()
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	infoGone := []byte("---\n0.1.0 |checksum:z\n")
	rawFooMD5 := gem.IndexMD5(infoFoo)
	rawGoneMD5 := gem.IndexMD5(infoGone)
	barMD5 := gem.IndexMD5([]byte("---\n1.0.0 |checksum:c\n"))
	versionsFoo, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)},
	})
	versionsGone, _ := json.Marshal([]gemVersion{
		{Number: "0.1.0", Platform: "ruby", CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\r\n---\r\n" +
		"foo 1.0.0,2.0.0,-2.0.0 " + rawFooMD5 + "\r\n" +
		"gone 0.1.0 " + rawGoneMD5 + "\r\n" +
		"bar 1.0.0 " + barMD5 + "\r\n")

	var infoRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			infoRequests.Add(1)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(infoFoo)
		case "/info/gone":
			infoRequests.Add(1)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(infoGone)
		case "/api/v1/versions/foo.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(versionsFoo)
		case "/api/v1/versions/gone.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(versionsGone)
		case "/versions":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("ETag", `"upstream-versions"`)
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	proxy := testProxy()
	proxy.CacheMetadata = true
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	router := h.Routes()

	infoRec := httptest.NewRecorder()
	router.ServeHTTP(infoRec, httptest.NewRequest(http.MethodGet, "/info/foo", nil))
	if infoRec.Code != http.StatusOK {
		t.Fatalf("/info/foo status = %d, want 200", infoRec.Code)
	}
	filteredFooMD5 := gem.IndexMD5(infoRec.Body.Bytes())
	if filteredFooMD5 == rawFooMD5 {
		t.Fatalf("expected filtered /info/foo MD5 to differ from raw")
	}

	goneRec := httptest.NewRecorder()
	router.ServeHTTP(goneRec, httptest.NewRequest(http.MethodGet, "/info/gone", nil))
	if goneRec.Code != http.StatusOK {
		t.Fatalf("/info/gone status = %d, want 200", goneRec.Code)
	}

	callsBeforeVersions := infoRequests.Load()
	verRec := httptest.NewRecorder()
	router.ServeHTTP(verRec, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if verRec.Code != http.StatusOK {
		t.Fatalf("/versions status = %d, want 200", verRec.Code)
	}
	if infoRequests.Load() != callsBeforeVersions {
		t.Fatalf("/versions triggered upstream /info fetches: before=%d after=%d", callsBeforeVersions, infoRequests.Load())
	}
	wantVersions := "created_at: 2026-01-01T00:00:00Z\r\n---\r\n" +
		"foo 1.0.0 " + filteredFooMD5 + "\r\n" +
		"bar 1.0.0 " + barMD5 + "\r\n"
	if got := verRec.Body.String(); got != wantVersions {
		t.Fatalf("/versions body =\n%q\nwant:\n%q", got, wantVersions)
	}

	etag := verRec.Header().Get("ETag")
	if etag == "" || etag == `"upstream-versions"` {
		t.Fatalf("rewritten /versions ETag = %q, want rewritten validator", etag)
	}
	condReq := httptest.NewRequest(http.MethodGet, "/versions", nil)
	condReq.Header.Set("If-None-Match", etag)
	condRec := httptest.NewRecorder()
	router.ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("conditional /versions status = %d, want 304", condRec.Code)
	}
}

func TestGemVersionsServedFromRewriteCache(t *testing.T) {
	now := time.Now()
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	infoBar := []byte("---\n1.0.0 |checksum:c\n2.0.0 |checksum:d\n")
	rawBarMD5 := gem.IndexMD5(infoBar)
	versionsJSON, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0,2.0.0 driftedmd5\n" +
		"bar 1.0.0,2.0.0 " + rawBarMD5 + "\n")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			_, _ = w.Write(infoFoo)
		case "/info/bar":
			_, _ = w.Write(infoBar)
		case "/api/v1/versions/foo.json", "/api/v1/versions/bar.json":
			_, _ = w.Write(versionsJSON)
		case "/versions":
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	logs := &countLogHandler{}
	proxy := testProxy()
	proxy.Logger = slog.New(logs)
	proxy.CacheMetadata = true
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.rewrites = newRewriteCache(1 << 20)
	h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	router := h.Routes()

	fooRec := httptest.NewRecorder()
	router.ServeHTTP(fooRec, httptest.NewRequest(http.MethodGet, "/info/foo", nil))
	barRec := httptest.NewRecorder()
	router.ServeHTTP(barRec, httptest.NewRequest(http.MethodGet, "/info/bar", nil))
	filteredBarMD5 := gem.IndexMD5(barRec.Body.Bytes())
	wantVersions := "created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0,2.0.0 driftedmd5\n" +
		"bar 1.0.0 " + filteredBarMD5 + "\n"

	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if first.Code != http.StatusOK || first.Body.String() != wantVersions {
		t.Fatalf("first /versions = (%d, %s), want 200", first.Code, first.Body.String())
	}

	if got := logs.count(); got != 1 {
		t.Fatalf("mismatch logs after 1st request = %d, want 1", got)
	}

	second := httptest.NewRecorder()
	router.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if second.Code != http.StatusOK || second.Body.String() != wantVersions {
		t.Fatalf("second /versions = (%d, %s), want 200", second.Code, second.Body.String())
	}
	if second.Header().Get("ETag") != first.Header().Get("ETag") {
		t.Fatalf("ETag mismatch: %q vs %q", second.Header().Get("ETag"), first.Header().Get("ETag"))
	}
	if got := logs.count(); got != 1 {
		t.Fatalf("mismatch logs after 2nd cached request = %d, want 1 (should serve from rewrite cache)", got)
	}
}

func TestGemVersionsPassthroughWhenUncachedOrTooLarge(t *testing.T) {
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	rawFooMD5 := gem.IndexMD5(infoFoo)
	versionsFoo, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: time.Now().Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: time.Now().Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0,2.0.0 " + rawFooMD5 + "\n" +
		"padding 1.0.0 " + strings.Repeat("a", 512) + "\n")

	var gzipCompressed bytes.Buffer
	zw := gzip.NewWriter(&gzipCompressed)
	_, _ = zw.Write(rawVersions)
	_ = zw.Close()

	var serveGzip atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			_, _ = w.Write(infoFoo)
		case "/api/v1/versions/foo.json":
			_, _ = w.Write(versionsFoo)
		case "/versions":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if serveGzip.Load() {
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write(gzipCompressed.Bytes())
				return
			}
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	t.Run("CacheMetadata disabled", func(t *testing.T) {
		proxy := testProxy()
		proxy.CacheMetadata = false
		proxy.Cooldown = &cooldown.Config{Default: "3d"}
		h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
		h.setFilteredIndex(context.Background(), "foo", filteredGemEntry{
			index: gem.FilteredIndex{
				SourceMD5: rawFooMD5,
				MD5:       "filtered",
				Withheld:  map[string]struct{}{"2.0.0": {}},
			},
			expires: time.Now().Add(time.Hour),
		})
		rec := httptest.NewRecorder()
		h.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/versions", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), rawVersions) {
			t.Fatalf("expected raw passthrough when CacheMetadata is false")
		}
	})

	t.Run("identity exceeds MetadataMaxSize", func(t *testing.T) {
		serveGzip.Store(false)
		proxy := testProxy()
		proxy.CacheMetadata = true
		proxy.MetadataMaxSize = 128
		proxy.Cooldown = &cooldown.Config{Default: "3d"}
		h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
		h.setFilteredIndex(context.Background(), "foo", filteredGemEntry{
			index: gem.FilteredIndex{
				SourceMD5: rawFooMD5,
				MD5:       "filtered",
				Withheld:  map[string]struct{}{"2.0.0": {}},
			},
			expires: time.Now().Add(time.Hour),
		})
		rec := httptest.NewRecorder()
		h.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/versions", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), rawVersions) {
			t.Fatalf("expected raw streamed passthrough on ErrMetadataTooLarge")
		}
	})

	t.Run("gzip decoded exceeds MetadataMaxSize", func(t *testing.T) {
		serveGzip.Store(true)
		proxy := testProxy()
		proxy.CacheMetadata = true
		proxy.MetadataMaxSize = int64(gzipCompressed.Len() + 10)
		proxy.Cooldown = &cooldown.Config{Default: "3d"}
		h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
		h.setFilteredIndex(context.Background(), "foo", filteredGemEntry{
			index: gem.FilteredIndex{
				SourceMD5: rawFooMD5,
				MD5:       "filtered",
				Withheld:  map[string]struct{}{"2.0.0": {}},
			},
			expires: time.Now().Add(time.Hour),
		})
		rec := httptest.NewRecorder()
		h.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/versions", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), gzipCompressed.Bytes()) {
			t.Fatalf("expected original gzip passthrough when decompressed body exceeds limit")
		}
	})
}

func TestGemVersionsAllMismatchesServedFromRewriteCache(t *testing.T) {
	now := time.Now()
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	versionsFoo, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\n---\nfoo 1.0.0,2.0.0 driftedmd5\n")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			_, _ = w.Write(infoFoo)
		case "/api/v1/versions/foo.json":
			_, _ = w.Write(versionsFoo)
		case "/versions":
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	logs := &countLogHandler{}
	proxy := testProxy()
	proxy.Logger = slog.New(logs)
	proxy.CacheMetadata = true
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.rewrites = newRewriteCache(1 << 20)
	h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	router := h.Routes()

	infoRec := httptest.NewRecorder()
	router.ServeHTTP(infoRec, httptest.NewRequest(http.MethodGet, "/info/foo", nil))
	if infoRec.Code != http.StatusOK {
		t.Fatalf("/info/foo status = %d, want 200", infoRec.Code)
	}

	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if first.Code != http.StatusOK || !bytes.Equal(first.Body.Bytes(), rawVersions) {
		t.Fatalf("first /versions = (%d, %q), want unmodified raw", first.Code, first.Body.String())
	}

	if got := logs.count(); got != 1 {
		t.Fatalf("mismatch logs after 1st request = %d, want 1", got)
	}

	second := httptest.NewRecorder()
	router.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if second.Code != http.StatusOK || !bytes.Equal(second.Body.Bytes(), rawVersions) {
		t.Fatalf("second /versions = (%d, %q), want unmodified raw", second.Code, second.Body.String())
	}
	if got := logs.count(); got != 1 {
		t.Fatalf("mismatch logs after 2nd cached request = %d, want 1", got)
	}
}

func TestGemVersionsDropsExpiredOverrideLazily(t *testing.T) {
	baseNow := time.Now()
	now := baseNow
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	rawFooMD5 := gem.IndexMD5(infoFoo)
	versionsFoo, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: baseNow.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: baseNow.Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\n---\nfoo 1.0.0,2.0.0 " + rawFooMD5 + "\n")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			_, _ = w.Write(infoFoo)
		case "/api/v1/versions/foo.json":
			_, _ = w.Write(versionsFoo)
		case "/versions":
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	proxy := testProxy()
	proxy.CacheMetadata = true
	proxy.now = func() time.Time { return now }
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	router := h.Routes()

	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/info/foo", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("/info/foo = %d, want 200", first.Code)
	}
	filteredFooMD5 := gem.IndexMD5(first.Body.Bytes())

	verRec := httptest.NewRecorder()
	router.ServeHTTP(verRec, httptest.NewRequest(http.MethodGet, "/versions", nil))
	wantRewritten := "created_at: 2026-01-01T00:00:00Z\n---\nfoo 1.0.0 " + filteredFooMD5 + "\n"
	if got := verRec.Body.String(); got != wantRewritten {
		t.Fatalf("active override /versions =\n%s\nwant:\n%s", got, wantRewritten)
	}

	now = baseNow.Add(4 * 24 * time.Hour)
	expiredRec := httptest.NewRecorder()
	router.ServeHTTP(expiredRec, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if !bytes.Equal(expiredRec.Body.Bytes(), rawVersions) {
		t.Fatalf("after expiry /versions =\n%s\nwant raw:\n%s", expiredRec.Body.String(), rawVersions)
	}
}

func TestGemVersionsSkipsOnlyMismatchedGemOnChecksumDrift(t *testing.T) {
	now := time.Now()
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	infoBar := []byte("---\n1.0.0 |checksum:c\n2.0.0 |checksum:d\n")
	rawBarMD5 := gem.IndexMD5(infoBar)
	versionsJSON, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0,2.0.0 driftedmd5\n" +
		"bar 1.0.0,2.0.0 " + rawBarMD5 + "\n")

	var infoHitsDuringVersions atomic.Int32
	var inVersions atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			if inVersions.Load() {
				infoHitsDuringVersions.Add(1)
			}
			_, _ = w.Write(infoFoo)
		case "/info/bar":
			if inVersions.Load() {
				infoHitsDuringVersions.Add(1)
			}
			_, _ = w.Write(infoBar)
		case "/api/v1/versions/foo.json", "/api/v1/versions/bar.json":
			_, _ = w.Write(versionsJSON)
		case "/versions":
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	proxy := testProxy()
	proxy.CacheMetadata = true
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	router := h.Routes()

	fooRec := httptest.NewRecorder()
	router.ServeHTTP(fooRec, httptest.NewRequest(http.MethodGet, "/info/foo", nil))
	barRec := httptest.NewRecorder()
	router.ServeHTTP(barRec, httptest.NewRequest(http.MethodGet, "/info/bar", nil))
	if fooRec.Code != http.StatusOK || barRec.Code != http.StatusOK {
		t.Fatalf("unexpected /info status: foo=%d bar=%d", fooRec.Code, barRec.Code)
	}
	filteredBarMD5 := gem.IndexMD5(barRec.Body.Bytes())

	inVersions.Store(true)
	verRec := httptest.NewRecorder()
	router.ServeHTTP(verRec, httptest.NewRequest(http.MethodGet, "/versions", nil))
	inVersions.Store(false)

	if verRec.Code != http.StatusOK {
		t.Fatalf("/versions status = %d, want 200", verRec.Code)
	}
	if infoHitsDuringVersions.Load() != 0 {
		t.Fatalf("/versions fetched /info %d times, want 0", infoHitsDuringVersions.Load())
	}
	want := "created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0,2.0.0 driftedmd5\n" +
		"bar 1.0.0 " + filteredBarMD5 + "\n"
	if got := verRec.Body.String(); got != want {
		t.Fatalf("/versions =\n%s\nwant:\n%s", got, want)
	}
}

func TestGemVersionsConditionalNotModifiedSkipsStorageOpen(t *testing.T) {
	now := time.Now()
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	rawFooMD5 := gem.IndexMD5(infoFoo)
	versionsFoo, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0,2.0.0 " + rawFooMD5 + "\n")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(infoFoo)
		case "/api/v1/versions/foo.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(versionsFoo)
		case "/versions":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	proxy, _, store, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.rewrites = newRewriteCache(1 << 20)
	h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	router := h.Routes()

	infoRec := httptest.NewRecorder()
	router.ServeHTTP(infoRec, httptest.NewRequest(http.MethodGet, "/info/foo", nil))
	if infoRec.Code != http.StatusOK {
		t.Fatalf("/info/foo status = %d, want 200", infoRec.Code)
	}
	filteredFooMD5 := gem.IndexMD5(infoRec.Body.Bytes())
	wantVersions := "created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0 " + filteredFooMD5 + "\n"

	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if first.Code != http.StatusOK || first.Body.String() != wantVersions {
		t.Fatalf("first /versions = (%d, %q), want (200, %q)", first.Code, first.Body.String(), wantVersions)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag on rewritten /versions")
	}

	opensBefore := store.opens
	condReq := httptest.NewRequest(http.MethodGet, "/versions", nil)
	condReq.Header.Set("If-None-Match", etag)
	condRec := httptest.NewRecorder()
	router.ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("conditional /versions status = %d, want 304", condRec.Code)
	}
	if got := store.opens - opensBefore; got != 0 {
		t.Fatalf("conditional 304 opened stored /versions %d times, want 0", got)
	}

	second := httptest.NewRecorder()
	router.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if second.Code != http.StatusOK || second.Body.String() != wantVersions {
		t.Fatalf("second /versions = (%d, %q), want (200, %q)", second.Code, second.Body.String(), wantVersions)
	}
	if ce := second.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("identity request Content-Encoding = %q, want empty", ce)
	}
	if got := store.opens - opensBefore; got != 0 {
		t.Fatalf("cached 200 opened stored /versions %d times, want 0", got)
	}
}

func TestGemVersionsAlwaysIdentityWithGzipAcceptEncoding(t *testing.T) {
	now := time.Now()
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	rawFooMD5 := gem.IndexMD5(infoFoo)
	versionsFoo, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0,2.0.0 " + rawFooMD5 + "\n")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(infoFoo)
		case "/api/v1/versions/foo.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(versionsFoo)
		case "/versions":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.rewrites = newRewriteCache(1 << 20)
	h := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	router := h.Routes()

	infoRec := httptest.NewRecorder()
	router.ServeHTTP(infoRec, httptest.NewRequest(http.MethodGet, "/info/foo", nil))
	if infoRec.Code != http.StatusOK {
		t.Fatalf("/info/foo status = %d, want 200", infoRec.Code)
	}
	wantVersions := "created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0 " + gem.IndexMD5(infoRec.Body.Bytes()) + "\n"

	const bundlerAcceptEncoding = "gzip;q=1.0,deflate;q=0.6,identity;q=0.3"

	// First fetch (cold metadata cache, lookupMetadata + cachedRewrite path).
	firstReq := httptest.NewRequest(http.MethodGet, "/versions", nil)
	firstReq.Header.Set("Accept-Encoding", bundlerAcceptEncoding)
	first := httptest.NewRecorder()
	router.ServeHTTP(first, firstReq)
	if first.Code != http.StatusOK || first.Body.String() != wantVersions {
		t.Fatalf("first gzip-accepting /versions = (%d, %q), want (200, %q)", first.Code, first.Body.String(), wantVersions)
	}
	if ce := first.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("first fetch Content-Encoding = %q, want empty", ce)
	}
	firstETag := first.Header().Get("ETag")
	if firstETag == "" {
		t.Fatal("expected ETag on first /versions response")
	}

	// Identity request against the stored entry must get the exact same ETag.
	identityRec := httptest.NewRecorder()
	router.ServeHTTP(identityRec, httptest.NewRequest(http.MethodGet, "/versions", nil))
	if identityRec.Code != http.StatusOK || identityRec.Body.String() != wantVersions {
		t.Fatalf("identity /versions = (%d, %q), want (200, %q)", identityRec.Code, identityRec.Body.String(), wantVersions)
	}
	identityETag := identityRec.Header().Get("ETag")
	if firstETag != identityETag {
		t.Fatalf("first fetch ETag = %q, identity ETag = %q", firstETag, identityETag)
	}

	// Repeat gzip-accepting request with stored entry present (freshMetadataEntry + streamedRewrite path).
	storedReq := httptest.NewRequest(http.MethodGet, "/versions", nil)
	storedReq.Header.Set("Accept-Encoding", bundlerAcceptEncoding)
	stored := httptest.NewRecorder()
	router.ServeHTTP(stored, storedReq)
	if stored.Code != http.StatusOK || stored.Body.String() != wantVersions {
		t.Fatalf("stored gzip-accepting /versions = (%d, %q), want (200, %q)", stored.Code, stored.Body.String(), wantVersions)
	}
	if ce := stored.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("stored fetch Content-Encoding = %q, want empty", ce)
	}
	if got := stored.Header().Get("ETag"); got != identityETag {
		t.Fatalf("stored fetch ETag = %q, want identity ETag %q", got, identityETag)
	}
}

func TestGemVersionsETagIsSharedBetweenHandlers(t *testing.T) {
	now := time.Now()
	infoFoo := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n")
	rawFooMD5 := gem.IndexMD5(infoFoo)
	versionsFoo, _ := json.Marshal([]gemVersion{
		{Number: "1.0.0", Platform: "ruby", CreatedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		{Number: "2.0.0", Platform: "ruby", CreatedAt: now.Add(-time.Hour).Format(time.RFC3339)},
	})
	rawVersions := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"foo 1.0.0,2.0.0 " + rawFooMD5 + "\n")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info/foo":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(infoFoo)
		case "/api/v1/versions/foo.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(versionsFoo)
		case "/versions":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(rawVersions)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.rewrites = newRewriteCache(1 << 20)

	warm := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)
	cold := NewGemHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL)

	infoRec := httptest.NewRecorder()
	warm.Routes().ServeHTTP(infoRec, httptest.NewRequest(http.MethodGet, "/info/foo", nil))
	if infoRec.Code != http.StatusOK {
		t.Fatalf("/info/foo status = %d, want 200", infoRec.Code)
	}

	warmRec := httptest.NewRecorder()
	warm.Routes().ServeHTTP(warmRec, httptest.NewRequest(http.MethodGet, "/versions", nil))
	coldRec := httptest.NewRecorder()
	cold.Routes().ServeHTTP(coldRec, httptest.NewRequest(http.MethodGet, "/versions", nil))

	warmETag, coldETag := warmRec.Header().Get("ETag"), coldRec.Header().Get("ETag")
	if warmETag == "" || warmETag != coldETag {
		t.Fatalf("ETags differ between replicas: warm %q, cold %q", warmETag, coldETag)
	}
}
