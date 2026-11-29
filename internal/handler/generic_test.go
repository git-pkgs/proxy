package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	upstreamhttp "github.com/git-pkgs/proxy/internal/httpclient"
	"github.com/git-pkgs/proxy/internal/retention"
	"github.com/git-pkgs/registries/fetch"
)

const testReleaseAssetPath = "/jqlang/jq/releases/download/jq-1.7.1/jq-linux-amd64"

func TestGenericRetentionConfig(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.Retention.Ecosystems = map[string]string{"generic": "30d"}
	cfg.Storage.Retention.Packages = map[string]string{"pkg:generic/jqlang%2Fjq": "90d"}

	rules, err := cfg.RetentionRules(retention.Default)
	if err != nil {
		t.Fatalf("RetentionRules() error = %v", err)
	}
	if got := rules.For(genericEcosystem, "pkg:generic/jqlang%2Fjq"); got != 90*24*time.Hour {
		t.Errorf("jqlang/jq retention = %v, want 90d", got)
	}
	if got := rules.For(genericEcosystem, "pkg:generic/other%2Frepo"); got != 30*24*time.Hour {
		t.Errorf("generic ecosystem retention = %v, want 30d", got)
	}
}

func TestParseGitHubReleaseAsset(t *testing.T) {
	tests := []struct {
		path string
		want githubReleaseAsset
		ok   bool
	}{
		{
			"jqlang/jq/releases/download/jq-1.7.1/jq-linux-amd64",
			githubReleaseAsset{owner: "jqlang", repo: "jq", tag: "jq-1.7.1", filename: "jq-linux-amd64"},
			true,
		},
		{
			"cli/cli/releases/download/v2.63.2/gh_2.63.2_linux_amd64.tar.gz",
			githubReleaseAsset{owner: "cli", repo: "cli", tag: "v2.63.2", filename: "gh_2.63.2_linux_amd64.tar.gz"},
			true,
		},
		// Mutable: resolves to whatever is latest today.
		{"jqlang/jq/releases/latest/download/jq-linux-amd64", githubReleaseAsset{}, false},
		// API lookups and tag listings are not assets.
		{"repos/jqlang/jq/releases/tags/jq-1.7.1", githubReleaseAsset{}, false},
		{"jqlang/jq/releases/tag/jq-1.7.1", githubReleaseAsset{}, false},
		// Source archives are a different shape.
		{"jqlang/jq/archive/refs/tags/jq-1.7.1.tar.gz", githubReleaseAsset{}, false},
		// Extra or missing segments.
		{"jqlang/jq/releases/download/jq-1.7.1", githubReleaseAsset{}, false},
		{"jqlang/jq/releases/download/jq-1.7.1/dir/asset", githubReleaseAsset{}, false},
		{"", githubReleaseAsset{}, false},
	}

	for _, tt := range tests {
		got, ok := parseGitHubReleaseAsset(tt.path)
		if ok != tt.ok || got != tt.want {
			t.Errorf("parseGitHubReleaseAsset(%q) = (%+v, %v), want (%+v, %v)", tt.path, got, ok, tt.want, tt.ok)
		}
	}
}

const testMavenPattern = `dist/(?P<name>maven)/maven-3/(?P<version>[^/]+)/binaries/(?P<file>[^/]+)`

func TestMatchArtifactPattern(t *testing.T) {
	named, err := config.CompileGenericArtifactPattern(testMavenPattern)
	if err != nil {
		t.Fatal(err)
	}
	unnamed, err := config.CompileGenericArtifactPattern(`dist/v(?P<version>[^/]+)/(?P<file>.+)`)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		pattern *regexp.Regexp
		path    string
		want    genericArtifact
		ok      bool
	}{
		{
			"name group",
			named,
			"dist/maven/maven-3/3.9.9/binaries/apache-maven-3.9.9-bin.tar.gz",
			genericArtifact{name: "maven", version: "3.9.9", filename: "apache-maven-3.9.9-bin.tar.gz"},
			true,
		},
		{
			"name defaults to upstream",
			unnamed,
			"dist/v20.15.0/node-v20.15.0-linux-x64.tar.xz",
			genericArtifact{name: "apache", version: "20.15.0", filename: "node-v20.15.0-linux-x64.tar.xz"},
			true,
		},
		// Patterns match whole paths only.
		{"prefix only", named, "dist/maven/maven-3/3.9.9/binaries/apache-maven-3.9.9-bin.tar.gz/extra", genericArtifact{}, false},
		{"suffix only", named, "mirror/dist/maven/maven-3/3.9.9/binaries/apache-maven-3.9.9-bin.tar.gz", genericArtifact{}, false},
		{"directory listing", named, "dist/maven/maven-3/3.9.9/binaries/", genericArtifact{}, false},
		// A file group spanning segments would nest storage paths.
		{"file with slash", unnamed, "dist/v20.15.0/win-x64/node.exe", genericArtifact{}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := matchArtifactPattern(tt.pattern, "apache", tt.path)
			if ok != tt.ok || got != tt.want {
				t.Errorf("matchArtifactPattern(%q) = (%+v, %v), want (%+v, %v)", tt.path, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestGenericHandler_BuiltinArtifactPatterns(t *testing.T) {
	h := NewGenericHandler(testProxy(), map[string]string{
		"apache": "https://archive.apache.org/",
		"node":   "https://nodejs.org",
		"golang": "https://dl.google.com/go",
		"mirror": "https://mirror.example.com",
	}, map[string][]string{
		"apache": {`extra/(?P<version>[^/]+)/(?P<file>[^/]+)`, testMavenPattern},
	})

	tests := []struct {
		repository string
		path       string
		want       genericArtifact
		ok         bool
	}{
		// The configured testMavenPattern overlaps the built-in and takes precedence.
		{"apache", "dist/maven/maven-3/3.9.9/binaries/apache-maven-3.9.9-bin.tar.gz",
			genericArtifact{name: "maven", version: "3.9.9", filename: "apache-maven-3.9.9-bin.tar.gz"}, true},
		{"apache", "dist/maven/maven-3/3.9.9/binaries/apache-maven-3.9.9-bin.tar.gz.sha512",
			genericArtifact{name: "maven", version: "3.9.9", filename: "apache-maven-3.9.9-bin.tar.gz.sha512"}, true},
		{"apache", "dist/maven/maven-4/4.0.0/binaries/apache-maven-4.0.0-bin.tar.gz",
			genericArtifact{name: "maven/maven-4", version: "4.0.0", filename: "apache-maven-4.0.0-bin.tar.gz", noQuery: true}, true},
		{"apache", "dist/maven/mvnd/1.0.6/maven-mvnd-1.0.6-linux-amd64.tar.gz",
			genericArtifact{name: "maven/mvnd", version: "1.0.6", filename: "maven-mvnd-1.0.6-linux-amd64.tar.gz", noQuery: true}, true},
		{"apache", "dist/maven/maven-3/", genericArtifact{}, false},
		{"apache", "dist/maven/maven-3/3.9.9/source/apache-maven-3.9.9-src.tar.gz", genericArtifact{}, false},
		{"apache", "extra/1.0/file.txt", genericArtifact{name: "apache", version: "1.0", filename: "file.txt"}, true},
		{"node", "dist/v22.11.0/node-v22.11.0-linux-x64.tar.gz",
			genericArtifact{name: "node", version: "v22.11.0", filename: "node-v22.11.0-linux-x64.tar.gz", noQuery: true}, true},
		{"node", "dist/v22.11.0/SHASUMS256.txt",
			genericArtifact{name: "node", version: "v22.11.0", filename: "SHASUMS256.txt", noQuery: true}, true},
		{"node", "dist/index.json", genericArtifact{}, false},
		{"golang", "go1.23.2.linux-amd64.tar.gz",
			genericArtifact{name: "golang", version: "1.23.2", filename: "go1.23.2.linux-amd64.tar.gz", noQuery: true}, true},
		{"golang", "go1.23.2.darwin-arm64.tar.gz.sha256",
			genericArtifact{name: "golang", version: "1.23.2", filename: "go1.23.2.darwin-arm64.tar.gz.sha256", noQuery: true}, true},
		{"golang", "go1.24rc1.windows-amd64.zip",
			genericArtifact{name: "golang", version: "1.24rc1", filename: "go1.24rc1.windows-amd64.zip", noQuery: true}, true},
		{"mirror", "dist/maven/maven-3/3.9.9/binaries/apache-maven-3.9.9-bin.tar.gz", genericArtifact{}, false},
	}

	for _, tt := range tests {
		t.Run(tt.repository+"/"+tt.path, func(t *testing.T) {
			got, ok := h.parseArtifact(tt.repository, tt.path)
			if ok != tt.ok || got != tt.want {
				t.Errorf("parseArtifact(%q, %q) = (%+v, %v), want (%+v, %v)", tt.repository, tt.path, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestGenericHandler_ArtifactPatternIsCachedAndOtherPathsAreNot(t *testing.T) {
	const (
		artifactPath = "/dist/maven/maven-3/3.9.9/binaries/apache-maven-3.9.9-bin.tar.gz"
		listingPath  = "/dist/maven/maven-3/3.9.9/binaries/"
	)
	tarball := []byte("maven tarball bytes")
	var available atomic.Bool
	available.Store(true)
	var artifactRequests, listingRequests atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case artifactPath:
			artifactRequests.Add(1)
			_, _ = w.Write(tarball)
		case listingPath:
			listingRequests.Add(1)
			_, _ = w.Write([]byte("<html>listing</html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	proxy, db, store, _ := setupTestProxy(t)
	store.seekable = true
	proxy.HTTPClient = upstream.Client()
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	h := NewGenericHandler(proxy,
		map[string]string{"apache": upstream.URL},
		map[string][]string{"apache": {testMavenPattern}})

	w := serveGenericRequest(h, "/apache"+artifactPath)
	if w.Code != http.StatusOK || w.Body.String() != string(tarball) {
		t.Fatalf("status = %d, body = %q, want 200 %q", w.Code, w.Body.String(), tarball)
	}

	pkg, err := db.GetPackageByEcosystemName(genericEcosystem, "maven")
	if err != nil || pkg == nil {
		t.Fatalf("package generic/maven = %v, %v; want a cached package", pkg, err)
	}
	versions, err := db.GetVersionsByPackagePURL(pkg.PURL)
	if err != nil || len(versions) != 1 || !strings.HasSuffix(versions[0].PURL, "@3.9.9") {
		t.Fatalf("versions = %+v, %v; want one @3.9.9", versions, err)
	}

	available.Store(false)
	w = serveGenericRequest(h, "/apache"+artifactPath)
	if w.Code != http.StatusOK || w.Body.String() != string(tarball) {
		t.Fatalf("cached: status = %d, body = %q, want 200 %q", w.Code, w.Body.String(), tarball)
	}
	if got := artifactRequests.Load(); got != 1 {
		t.Errorf("artifact upstream requests = %d, want 1", got)
	}

	// Paths the pattern does not match keep going through the metadata route.
	available.Store(true)
	for range 2 {
		serveGenericRequest(h, "/apache"+listingPath)
	}
	if got := listingRequests.Load(); got != 2 {
		t.Errorf("listing upstream requests = %d, want 2 with metadata caching off", got)
	}
}

func TestGenericHandler_ConfiguredArtifactsKeepDistinctPathsAndQueries(t *testing.T) {
	for _, tt := range []struct {
		name    string
		targets []string
	}{
		{"platform paths", []string{
			"/releases/tool/1.0.0/linux/tool.tar.gz",
			"/releases/tool/1.0.0/darwin/tool.tar.gz",
		}},
		{"query parameters", []string{
			"/releases/tool/1.0.0/linux/tool.tar.gz?token=example&variant=a%2Bb",
			"/releases/tool/1.0.0/linux/tool.tar.gz?token=other&variant=a+b",
			"/releases/tool/1.0.0/linux/tool.tar.gz",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				// Echo the exact target so dropped or changed queries fail too.
				_, _ = w.Write([]byte(r.URL.RequestURI()))
			}))
			defer upstream.Close()

			proxy, _, store, _ := setupTestProxy(t)
			store.seekable = true
			fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
			proxy.Fetcher = fetcher
			t.Cleanup(func() { _ = fetcher.Close() })
			h := NewGenericHandler(proxy,
				map[string]string{"downloads": upstream.URL},
				map[string][]string{"downloads": {`releases/(?P<name>tool)/(?P<version>[^/]+)/(linux|darwin)/(?P<file>[^/]+)`}})

			for pass := range 2 {
				for _, target := range tt.targets {
					w := serveGenericRequest(h, "/downloads"+target)
					if w.Code != http.StatusOK || w.Body.String() != target {
						t.Fatalf("pass %d, target %q: status = %d, body = %q; want 200 %q",
							pass, target, w.Code, w.Body.String(), target)
					}
				}
				upstream.Close()
			}
			if got := requests.Load(); got != int32(len(tt.targets)) {
				t.Errorf("upstream requests = %d, want %d", got, len(tt.targets))
			}
		})
	}
}

func TestGenericHandler_RejectsUnknownUpstreamAndBadPaths(t *testing.T) {
	h := NewGenericHandler(testProxy(), map[string]string{"github": "https://github.com"})

	tests := []struct {
		name   string
		method string
		target string
		want   int
	}{
		{"unknown upstream", http.MethodGet, "/gitlab/owner/repo/releases/download/v1/asset", http.StatusNotFound},
		{"missing path", http.MethodGet, "/github", http.StatusNotFound},
		{"missing path with slash", http.MethodGet, "/github/", http.StatusNotFound},
		{"traversal", http.MethodGet, "/github/../etc/passwd", http.StatusBadRequest},
		{"encoded traversal", http.MethodGet, "/github/%2e%2e/etc/passwd", http.StatusBadRequest},
		{"post", http.MethodPost, "/github/owner/repo/releases/download/v1/asset", http.StatusMethodNotAllowed},
		{"hosted files with hosting off", http.MethodGet, "/hosted/tools/1.2.0/tool.tar.gz", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.Routes().ServeHTTP(w, httptest.NewRequest(tt.method, tt.target, nil))
			if w.Code != tt.want {
				t.Errorf("status = %d, want %d", w.Code, tt.want)
			}
		})
	}
}

func TestGenericHandler_ReleaseAssetIsCachedAndServedWhenUpstreamDown(t *testing.T) {
	asset := []byte("jq binary bytes")
	var available atomic.Bool
	available.Store(true)
	var upstreamRequests atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != testReleaseAssetPath {
			http.NotFound(w, r)
			return
		}
		upstreamRequests.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(asset)
	}))
	defer upstream.Close()

	proxy, db, store, _ := setupTestProxy(t)
	store.seekable = true
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	h := NewGenericHandler(proxy, map[string]string{"github": upstream.URL})

	w := serveGenericRequest(h, "/github"+testReleaseAssetPath)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != string(asset) {
		t.Errorf("body = %q, want %q", got, asset)
	}
	if got := upstreamRequests.Load(); got != 1 {
		t.Fatalf("upstream requests = %d, want 1", got)
	}
	pkg, err := db.GetPackageByEcosystemName(genericEcosystem, "jqlang/jq")
	if err != nil || pkg == nil {
		t.Fatalf("release package = %v, %v; want a cached package", pkg, err)
	}
	if pkg.PURL != "pkg:generic/jqlang%2Fjq" {
		t.Errorf("release package PURL = %q, want pkg:generic/jqlang%%2Fjq", pkg.PURL)
	}

	// Second request must be served from cache, even with the upstream down.
	available.Store(false)
	rangeRequest := httptest.NewRequest(http.MethodGet, "/github"+testReleaseAssetPath, nil)
	rangeRequest.Header.Set("Range", "bytes=0-2")
	rangeResponse := httptest.NewRecorder()
	h.Routes().ServeHTTP(rangeResponse, rangeRequest)
	if rangeResponse.Code != http.StatusPartialContent {
		t.Fatalf("range: status = %d, want 206: %s", rangeResponse.Code, rangeResponse.Body.String())
	}
	if got := rangeResponse.Body.String(); got != string(asset[:3]) {
		t.Errorf("range: body = %q, want %q", got, asset[:3])
	}
	if got := rangeResponse.Header().Get("Content-Range"); got != "bytes 0-2/15" {
		t.Errorf("range: Content-Range = %q, want %q", got, "bytes 0-2/15")
	}
	if got := upstreamRequests.Load(); got != 1 {
		t.Errorf("upstream requests after range cache hit = %d, want 1", got)
	}

	w = serveGenericRequest(h, "/github"+testReleaseAssetPath)
	if w.Code != http.StatusOK {
		t.Fatalf("cached: status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != string(asset) {
		t.Errorf("cached: body = %q, want %q", got, asset)
	}
	if got := upstreamRequests.Load(); got != 1 {
		t.Errorf("upstream requests after cache hit = %d, want 1", got)
	}

	// HEAD is answered from the same cache entry without a body.
	w = httptest.NewRecorder()
	h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/github"+testReleaseAssetPath, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("HEAD: status = %d, want 200", w.Code)
	}
	if w.Body.Len() != 0 {
		t.Errorf("HEAD: body length = %d, want 0", w.Body.Len())
	}
}

// A GitHub release asset never needs a query, and each distinct one would be
// fetched and stored again, so one with a query is refused before it reaches
// the upstream.
func TestGenericHandler_RefusesAQueryOnAReleaseAsset(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte("jq binary bytes"))
	}))
	defer upstream.Close()

	proxy, _, store, _ := setupTestProxy(t)
	store.seekable = true
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })
	h := NewGenericHandler(proxy, map[string]string{"github": upstream.URL})

	for _, query := range []string{"?a=1", "?a=2", "%3Fa=1", "%23a", "?"} {
		w := serveGenericRequest(h, "/github"+testReleaseAssetPath+query)
		if query == "?" {
			// An empty query is no query; it is served from the same entry.
			if w.Code != http.StatusOK {
				t.Errorf("%q: status = %d, want 200", query, w.Code)
			}
			continue
		}
		if w.Code != http.StatusBadRequest {
			t.Errorf("%q: status = %d, want 400", query, w.Code)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("upstream requests = %d, want 1", got)
	}
}

// The built-in hosts are static file hosts and take no query either. A
// configured pattern is tried first and keeps its query, also where it
// overlaps a built-in one.
func TestGenericHandler_RefusesAQueryOnABuiltInArtifact(t *testing.T) {
	const path = "/dist/v22.0.0/node-v22.0.0.tar.gz"
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte("node tarball bytes"))
	}))
	defer upstream.Close()
	builtinGenericArtifacts[upstream.URL] = builtinGenericArtifacts["https://nodejs.org"]
	t.Cleanup(func() { delete(builtinGenericArtifacts, upstream.URL) })

	newHandler := func(configured map[string][]string) *GenericHandler {
		proxy, _, store, _ := setupTestProxy(t)
		store.seekable = true
		fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
		proxy.Fetcher = fetcher
		t.Cleanup(func() { _ = fetcher.Close() })
		return NewGenericHandler(proxy, map[string]string{"node": upstream.URL}, configured)
	}

	h := newHandler(nil)
	for query, want := range map[string]int{"?a=1": http.StatusBadRequest, "?a=2": http.StatusBadRequest, "": http.StatusOK} {
		if w := serveGenericRequest(h, "/node"+path+query); w.Code != want {
			t.Errorf("built-in %q: status = %d, want %d", query, w.Code, want)
		}
	}
	// An escaped ? or # in the path would reach the upstream as a query or
	// a fragment, and be stored as a copy of its own.
	for _, suffix := range []string{"%3Fa=1", "%23a"} {
		if w := serveGenericRequest(h, "/node"+path+suffix); w.Code != http.StatusBadRequest {
			t.Errorf("built-in %q: status = %d, want 400", suffix, w.Code)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("upstream requests = %d, want 1", got)
	}

	h = newHandler(map[string][]string{"node": {`dist/(?P<version>v22[^/]*)/(?P<file>[^/]+)`}})
	if w := serveGenericRequest(h, "/node"+path+"?a=1"); w.Code != http.StatusOK {
		t.Errorf("configured overlap: status = %d, want 200", w.Code)
	}
	// A path only the built-in pattern matches is still refused.
	if w := serveGenericRequest(h, "/node/dist/v20.0.0/node-v20.0.0.tar.gz?a=1"); w.Code != http.StatusBadRequest {
		t.Errorf("built-in beside configured: status = %d, want 400", w.Code)
	}
}

func TestGenericHandler_ServesReleaseAssetCachedUnderUnhashedKey(t *testing.T) {
	asset := []byte("jq binary bytes")
	var available atomic.Bool
	available.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(asset)
	}))
	defer upstream.Close()

	proxy, _, store, _ := setupTestProxy(t)
	store.seekable = true
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	// Cache the asset the way releases before hashed keys did.
	result, err := proxy.StreamAcquire(context.Background(), ArtifactRequest{
		Ecosystem: genericEcosystem, Name: "jqlang/jq", Version: "jq-1.7.1", Filename: "github/jq-linux-amd64",
		DownloadURL: upstream.URL + testReleaseAssetPath,
	})
	if err != nil {
		t.Fatalf("priming legacy entry: %v", err)
	}
	if result.Reader != nil {
		_ = result.Reader.Close()
	}
	available.Store(false)

	h := NewGenericHandler(proxy, map[string]string{"github": upstream.URL})
	w := serveGenericRequest(h, "/github"+testReleaseAssetPath)
	if w.Code != http.StatusOK || w.Body.String() != string(asset) {
		t.Fatalf("legacy entry: status = %d, body = %q; want 200 %q", w.Code, w.Body.String(), asset)
	}

	repointed := NewGenericHandler(proxy, map[string]string{"github": upstream.URL + "/mirror"})
	w = serveGenericRequest(repointed, "/github"+testReleaseAssetPath)
	if w.Code != http.StatusBadGateway {
		t.Errorf("repointed upstream: status = %d, want 502", w.Code)
	}
}

// A configured artifact cached under the unhashed key before hashed keys is
// served only for the query it was fetched with, not for another one.
func TestGenericHandler_ServesConfiguredArtifactCachedUnderUnhashedKeyOnlyForItsQuery(t *testing.T) {
	asset := []byte("tool bytes")
	var available atomic.Bool
	available.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(asset)
	}))
	defer upstream.Close()

	proxy, _, store, _ := setupTestProxy(t)
	store.seekable = true
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	const path = "/releases/tool/1.0.0/linux/tool.tar.gz"
	result, err := proxy.StreamAcquire(context.Background(), ArtifactRequest{
		Ecosystem: genericEcosystem, Name: "tool", Version: "1.0.0", Filename: "downloads/tool.tar.gz",
		DownloadURL: upstream.URL + path + "?variant=a",
	})
	if err != nil {
		t.Fatalf("priming legacy entry: %v", err)
	}
	if result.Reader != nil {
		_ = result.Reader.Close()
	}
	available.Store(false)

	h := NewGenericHandler(proxy,
		map[string]string{"downloads": upstream.URL},
		map[string][]string{"downloads": {`releases/(?P<name>tool)/(?P<version>[^/]+)/linux/(?P<file>[^/]+)`}})
	w := serveGenericRequest(h, "/downloads"+path+"?variant=a")
	if w.Code != http.StatusOK || w.Body.String() != string(asset) {
		t.Fatalf("same query: status = %d, body = %q; want 200 %q", w.Code, w.Body.String(), asset)
	}
	for _, query := range []string{"?variant=b", ""} {
		if w := serveGenericRequest(h, "/downloads"+path+query); w.Code != http.StatusBadGateway {
			t.Errorf("query %q: status = %d, want 502", query, w.Code)
		}
	}
}

func TestGenericHandler_ReleaseAssetNotFoundIsNotCached(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	proxy, _, _, _ := setupTestProxy(t)
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	h := NewGenericHandler(proxy, map[string]string{"github": upstream.URL})
	w := serveGenericRequest(h, "/github"+testReleaseAssetPath)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", w.Code, w.Body.String())
	}
}

func TestGenericHandler_MetadataForwardsQueryAndServesStaleOnThrottle(t *testing.T) {
	const apiPath = "/repos/jqlang/jq/releases/tags/jq-1.7.1"
	body := `{"tag_name":"jq-1.7.1"}`
	var throttled atomic.Bool
	var gotQuery string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != apiPath {
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.RawQuery
		if throttled.Load() {
			w.Header().Set("Retry-After", "60")
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.github+json")
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()

	proxy, _, _, _ := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	proxy.CacheMetadata = true
	// A tiny TTL so the second request is past freshness and has to consult
	// the upstream, and the served copy is marked stale.
	proxy.MetadataTTL = time.Millisecond

	h := NewGenericHandler(proxy, map[string]string{"github-api": upstream.URL})

	req := httptest.NewRequest(http.MethodGet, "/github-api"+apiPath+"?per_page=1", nil)
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != body {
		t.Errorf("body = %q, want %q", got, body)
	}
	if gotQuery != "per_page=1" {
		t.Errorf("upstream query = %q, want %q", gotQuery, "per_page=1")
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/vnd.github+json" {
		t.Errorf("Content-Type = %q, want upstream's", ct)
	}

	// The upstream now throttles us: the cached body must be served stale
	// rather than the 429 being passed through.
	throttled.Store(true)
	time.Sleep(5 * time.Millisecond)
	w = httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("throttled: status = %d, want 200 stale: %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != body {
		t.Errorf("throttled: body = %q, want cached %q", got, body)
	}
	if warning := w.Header().Get("Warning"); !strings.Contains(warning, "110") {
		t.Errorf("throttled: Warning = %q, want a 110 stale warning", warning)
	}
}

func TestGenericHandler_DistinctUpstreamsDoNotShareCache(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("from first"))
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("from second"))
	}))
	defer second.Close()

	proxy, _, _, _ := setupTestProxy(t)
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(first.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	h := NewGenericHandler(proxy, map[string]string{"one": first.URL, "two": second.URL})

	w := serveGenericRequest(h, "/one"+testReleaseAssetPath)
	if got := w.Body.String(); got != "from first" {
		t.Fatalf("one: body = %q, want %q", got, "from first")
	}
	w = serveGenericRequest(h, "/two"+testReleaseAssetPath)
	if got := w.Body.String(); got != "from second" {
		t.Fatalf("two: body = %q, want %q (must not reuse the first upstream's cache entry)", got, "from second")
	}
}

func TestGenericHandler_UpstreamAuthIsScopedToTheConfiguredHost(t *testing.T) {
	asset := []byte("private asset")
	var storageAuth atomic.Value
	storageAuth.Store("unset")

	// The object store the release host redirects to must never see the
	// token configured for the release host.
	objectStore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageAuth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write(asset)
	}))
	defer objectStore.Close()

	var releaseAuth string
	releaseHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		releaseAuth = r.Header.Get("Authorization")
		if releaseAuth != "Bearer github-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, objectStore.URL+"/signed"+r.URL.Path, http.StatusFound)
	}))
	defer releaseHost.Close()

	proxy, _, _, _ := setupTestProxy(t)
	authClient := &http.Client{Transport: upstreamhttp.NewTransport(http.DefaultTransport,
		upstreamhttp.AuthFunc(func(url string) (string, string) {
			if strings.HasPrefix(url, releaseHost.URL) {
				return "Authorization", "Bearer github-token"
			}
			return "", ""
		}))}
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(authClient), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	h := NewGenericHandler(proxy, map[string]string{"github": releaseHost.URL})
	w := serveGenericRequest(h, "/github"+testReleaseAssetPath)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != string(asset) {
		t.Errorf("body = %q, want %q", got, asset)
	}
	if releaseAuth != "Bearer github-token" {
		t.Errorf("release host Authorization = %q, want the configured token", releaseAuth)
	}
	if got := storageAuth.Load(); got != "" {
		t.Errorf("object store Authorization = %q, want none after the cross-host redirect", got)
	}
}

func serveGenericRequest(h *GenericHandler, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w
}

func TestGenericHandler_UpstreamNamedHostedWhileHostingIsOff(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "from upstream "+r.URL.Path)
	}))
	t.Cleanup(upstream.Close)
	proxy, _, _, _ := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	h := NewGenericHandler(proxy, map[string]string{"hosted": upstream.URL})

	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/hosted/index.json", nil))
	if w.Code != http.StatusOK || w.Body.String() != "from upstream /index.json" {
		t.Errorf("status = %d, body %q, want the upstream response", w.Code, w.Body)
	}
}

func TestGenericHandler_ServesOnlyConfiguredPaths(t *testing.T) {
	var requested []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.URL.RequestURI())
		_, _ = io.WriteString(w, "from upstream "+r.URL.Path)
	}))
	t.Cleanup(upstream.Close)
	proxy, _, _, _ := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	h := NewGenericHandler(proxy, map[string]string{"github-api": upstream.URL, "open": upstream.URL}).
		WithPaths(map[string][]string{"github-api": {"repos/*/*/releases/**", "rate_limit"}})

	for _, target := range []string{
		"/github-api/repos/jqlang/jq/releases/tags/jq-1.7.1",
		"/github-api/rate_limit",
		"/open/user/repos",
		"/github-api/repos/acme/tool/releases/tags/My%20App%20%C3%A9",
	} {
		if w := serveGenericRequest(h, target); w.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200: %s", target, w.Code, w.Body.String())
		}
	}

	served := len(requested)
	for _, target := range []string{
		"/github-api/user/repos",
		"/github-api/repos/acme/private/contents/secret.txt",
		"/github-api/repos/jqlang/jq/releases",
		"/github-api/repos/jqlang/jq%3F/releases/x",
		"/github-api/repos/jqlang/jq/releases/%2575ser",
		// Matched unescaped, this would be repos/acme/x/releases/y.
		"/github-api/repos/acme%2Fx/releases/y",
		"/github-api/jqlang/jq/releases/download/jq-1.7.1/jq-linux-amd64",
	} {
		if w := serveGenericRequest(h, target); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want 404", target, w.Code)
		}
	}
	if want := "/repos/acme/tool/releases/tags/My%20App%20%C3%A9"; served != 4 || requested[3] != want {
		t.Errorf("upstream saw %v, want the allowed escaped path %q last", requested, want)
	}
	if len(requested) != served {
		t.Errorf("upstream saw %v for paths outside generic_paths", requested[served:])
	}
}

// The upstream must receive the path exactly as the client escaped it: an
// escaped slash, percent sign or reserved character is part of its segment,
// not a separator, a query or a fragment. Escaped and literal forms are
// different upstream resources and are cached apart.
func TestGenericHandler_ForwardsTheEscapedPath(t *testing.T) {
	var requested []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.RequestURI)
		_, _ = io.WriteString(w, "from upstream "+r.RequestURI)
	}))
	t.Cleanup(upstream.Close)
	proxy, _, store, _ := setupTestProxy(t)
	store.seekable = true
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	useRealFetcher(t, proxy, upstream)
	h := NewGenericHandler(proxy, map[string]string{"deps": upstream.URL})

	for _, path := range []string{
		"/v3alpha/systems/NPM/packages/%40types%2Fnode",
		"/v3alpha/systems/NPM/packages/@types/node",
		"/v3alpha/systems/NPM/packages/a%2Fb/versions/1.0.0",
		"/v3alpha/systems/NPM/packages/a/b/versions/1.0.0",
		"/files/100%25",
		"/files/%252F",
		"/files/x%3Fy=1",
		"/files/x%23y",
		"/files/%3B%2C%3D%26%2B%24%3A%40%5B%5D%21",
		// A release asset goes through the artifact cache.
		"/o/r/releases/download/v1.0%2Bbuild/tool%20100%25.tgz",
		// Unescaped, this is not a release asset either.
		"/o/r/releases/download/v1/dir%2Ftool.tgz",
	} {
		requested = nil
		// Twice: the second response comes from the cache entry for this
		// exact escaped path.
		for range 2 {
			w := serveGenericRequest(h, "/deps"+path)
			if want := "from upstream " + path; w.Code != http.StatusOK || w.Body.String() != want {
				t.Errorf("GET %s: status = %d, body = %q, want 200 %q", path, w.Code, w.Body.String(), want)
			}
		}
		if len(requested) != 1 || requested[0] != path {
			t.Errorf("GET %s: upstream saw %q, want one request for the same escaped path", path, requested)
		}
	}
}

// Whether a path is an artifact, and which one, is decided on the unescaped
// path, so another spelling of a denied release is denied too. A path that
// only unescapes to an artifact, or whose version could be cut short at a
// ';', is refused rather than served past the checks.
func TestGenericHandler_EscapedSpellingsOfAnArtifact(t *testing.T) {
	var requested []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.RequestURI)
		_, _ = io.WriteString(w, "tool bytes")
	}))
	t.Cleanup(upstream.Close)
	proxy, _, store, _ := setupTestProxy(t)
	store.seekable = true
	useRealFetcher(t, proxy, upstream)
	setTestDenylist(t, proxy, "pkg:generic/o%2Fr@v1")
	h := NewGenericHandler(proxy, map[string]string{"github": upstream.URL})

	for path, want := range map[string]int{
		"/o/r/releases/download/v1/tool.tgz":       http.StatusForbidden,
		"/o/r/%72eleases/download/v1/tool.tgz":     http.StatusForbidden,
		"/o/r/releases/download/%76%31/tool.tgz":   http.StatusForbidden,
		"/o%2Fr/releases/download/v1/tool.tgz":     http.StatusBadRequest,
		"/o/r/releases/download/v1%3Bx/tool.tgz":   http.StatusBadRequest,
		"/o/r/releases/download/v1/tool.tgz%3Fx=1": http.StatusBadRequest,
		"/o/r/releases/download/v1/tool.tgz;x":     http.StatusBadRequest,
	} {
		if w := serveGenericRequest(h, "/github"+path); w.Code != want {
			t.Errorf("GET %s: status = %d, want %d", path, w.Code, want)
		}
	}
	if len(requested) != 0 {
		t.Fatalf("upstream saw %q for denied or refused paths", requested)
	}

	// An upstream may tell an escaped character from a literal one, so each
	// spelling is fetched and cached as it was sent.
	spellings := []string{"/o/r/releases/download/v2/a%3Ab.tgz", "/o/r/releases/download/v2/a:b.tgz"}
	for range 2 {
		for _, path := range spellings {
			if w := serveGenericRequest(h, "/github"+path); w.Code != http.StatusOK {
				t.Errorf("GET %s: status = %d, want 200", path, w.Code)
			}
		}
	}
	if want := spellings; !slices.Equal(requested, want) {
		t.Errorf("upstream saw %q, want %q", requested, want)
	}
}

// When the client's escaping is not valid as sent, Go re-escapes the decoded
// path, which drops the escapes the client sent: an escaped slash would become
// a separator and %3A a ':'. A path that needs escaping but holds none loses
// nothing, and is sent escaped.
func TestGenericHandler_RefusesEscapingThatCannotBeForwarded(t *testing.T) {
	var requested []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.RequestURI)
	}))
	t.Cleanup(upstream.Close)
	proxy, _, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, upstream)
	h := NewGenericHandler(proxy, map[string]string{"deps": upstream.URL})

	for _, path := range []string{"/packages/%40types%2Fnode|x", "/files/%3A|x", "/files/%61|x"} {
		if w := serveGenericRequest(h, "/deps"+path); w.Code != http.StatusBadRequest {
			t.Errorf("GET %s: status = %d, want 400", path, w.Code)
		}
	}
	if w := serveGenericRequest(h, "/deps/files/a|x"); w.Code != http.StatusOK {
		t.Errorf("GET /files/a|x: status = %d, want 200", w.Code)
	}
	if want := []string{"/files/a%7Cx"}; !slices.Equal(requested, want) {
		t.Errorf("upstream saw %q, want %q", requested, want)
	}
}

// Upstream names are configured unescaped, and a client escapes the ones that
// need it.
func TestGenericHandler_UpstreamNamesAreUnescaped(t *testing.T) {
	var requested []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.RequestURI)
	}))
	t.Cleanup(upstream.Close)
	proxy, _, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, upstream)
	h := NewGenericHandler(proxy, map[string]string{"my files": upstream.URL, "münchen": upstream.URL})

	for _, target := range []string{"/my%20files/a%2Fb.txt", "/m%C3%BCnchen/a%2Fb.txt"} {
		if w := serveGenericRequest(h, target); w.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", target, w.Code)
		}
	}
	if want := []string{"/a%2Fb.txt", "/a%2Fb.txt"}; !slices.Equal(requested, want) {
		t.Errorf("upstream saw %q, want %q", requested, want)
	}
}

// TestBuiltinGenericArtifactsHaveADefaultUpstream checks that every host
// with built-in artifact patterns is one of the default generic upstreams,
// so upstream.generic_defaults caches their downloads without more config.
func TestBuiltinGenericArtifactsHaveADefaultUpstream(t *testing.T) {
	defaults := make(map[string]bool)
	for _, upstreamURL := range config.DefaultGenericUpstreams {
		defaults[upstreamURL] = true
	}
	for upstreamURL := range builtinGenericArtifacts {
		if !defaults[upstreamURL] {
			t.Errorf("%s has built-in artifact patterns but is no default generic upstream", upstreamURL)
		}
	}
}
