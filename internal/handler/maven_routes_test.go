package handler

import (
	"crypto/sha1"
	"fmt"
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

func TestMavenRoute(t *testing.T) {
	routes := map[string]string{
		"com.example":        "internal",
		"com.example.legacy": "deny",
		"androidx":           "google",
	}
	tests := []struct {
		path, target string
	}{
		{"com/example/foo/1.0/foo-1.0.jar", "internal"},
		{"com/example/maven-metadata.xml", "internal"},      // group level
		{"com/example", "internal"},                         // the prefix itself
		{"com/example/legacy/foo/1.0/foo-1.0.pom", "deny"},  // longest prefix
		{"com//example/foo/maven-metadata.xml", "internal"}, // empty segment
		{"com.example/foo/maven-metadata.xml", "internal"},  // dotted directory
		{"com/example.legacy/foo/maven-metadata.xml", "deny"},
		{"androidx/core/core/1.0/core-1.0.aar", "google"},
		{"com/examplex/foo/1.0/foo-1.0.jar", ""}, // segment boundary
		{"com/exampl/foo/1.0/foo-1.0.jar", ""},
		{"org/example/foo/1.0/foo-1.0.jar", ""},
		{"com", ""},
		{"org/other%2Fx/1.0/x-1.0.jar", "deny"}, // '%' with routes set
		{"org\\other/x/1.0/x-1.0.jar", "deny"},
		{"com;x=1/example/foo/1.0/foo-1.0.jar", "deny"},          // servlets drop ;x=1
		{"x/../com/example/foo/maven-metadata.xml.sha1", "deny"}, // path.Join drops x/..
		{"com\xc0\xafexample/foo/maven-metadata.xml", "deny"},    // overlong UTF-8 for '/'
		{"com\uff0fexample/foo/maven-metadata.xml", "deny"},      // fullwidth '/', NFKC
		{"org/other/x\t/1.0/x-1.0.jar", "deny"},
		{"org/x/lib/1..0/lib-1..0.jar", ""}, // ".." only counts as a segment
	}
	for _, tt := range tests {
		got, ok := MavenRoute(routes, tt.path)
		if got != tt.target || ok != (tt.target != "") {
			t.Errorf("MavenRoute(%q) = %q, %v, want %q", tt.path, got, ok, tt.target)
		}
	}
	if _, ok := MavenRoute(nil, "com/example/foo/1.0/foo-1.0.jar"); ok {
		t.Error("no routes matched a path")
	}
}

// routedPaths are the kinds of path a build asks for under com.example.
var routedPaths = []string{
	"/com/example/foo/1.0/foo-1.0.jar",
	"/com/example/foo/1.0/foo-1.0.pom",
	"/com/example/foo/1.0/foo-1.0.jar.sha1",
	"/com/example/foo/1.0/foo-1.0.pom.asc",
	"/com/example/foo/maven-metadata.xml",
	"/com/example/foo/maven-metadata.xml.sha1",
	"/com/example/maven-metadata.xml",
	"/com/example/foo/",
	"/com/example/foo/1.0-SNAPSHOT/foo-1.0-SNAPSHOT.jar",
}

// mavenRouteUpstreams are the default upstream, the plugin portal and the
// named repositories internal and google.
type mavenRouteUpstreams struct {
	central, portal, internal, google     *httptest.Server
	centralN, portalN, internalN, googleN *atomic.Int32
}

func newMavenRouteUpstreams(t *testing.T, known ...string) *mavenRouteUpstreams {
	t.Helper()
	u := &mavenRouteUpstreams{}
	u.central, u.centralN = mavenRepoUpstream(t, "central", known...)
	u.portal, u.portalN = mavenRepoUpstream(t, "portal", known...)
	u.internal, u.internalN = mavenRepoUpstream(t, "internal", known...)
	u.google, u.googleN = mavenRepoUpstream(t, "google", known...)
	return u
}

func (u *mavenRouteUpstreams) public() int32 { return u.centralN.Load() + u.portalN.Load() }

func newMavenRouteProxy(t testing.TB, client *http.Client) *Proxy {
	t.Helper()
	proxy, _, store, _ := setupTestProxy(t)
	store.seekable = true
	proxy.HTTPClient = client
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(client), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })
	return proxy
}

func (u *mavenRouteUpstreams) handler(proxy *Proxy, routes map[string]string) http.Handler {
	return NewMavenHandler(proxy, "http://localhost", u.central.URL, u.portal.URL).
		WithRepositories(map[string]string{"internal": u.internal.URL, "google": u.google.URL}).
		WithRoutes(routes).Routes()
}

var testMavenRoutes = map[string]string{"com.example": "internal", "com.example.legacy": "deny"}

func TestMavenRoutesServeFromTarget(t *testing.T) {
	u := newMavenRouteUpstreams(t, routedPaths...)
	h := u.handler(newMavenRouteProxy(t, u.central.Client()), testMavenRoutes)

	for _, p := range routedPaths {
		want := "internal "
		if file, ok := strings.CutSuffix(p, ".xml.sha1"); ok {
			// The proxy answers from the metadata it serves.
			want = fmt.Sprintf("%x", sha1.Sum([]byte("internal "+file+".xml")))
		}
		for _, prefix := range []string{"", "/internal"} {
			w := getMaven(h, prefix+p)
			if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), want) {
				t.Errorf("GET %s = %d %q, want internal's copy", prefix+p, w.Code, w.Body.String())
			}
		}
	}
	if n := u.public(); n != 0 {
		t.Errorf("%d requests to public upstreams", n)
	}
}

func TestMavenRoutesMissIsNotFound(t *testing.T) {
	u := newMavenRouteUpstreams(t) // knows nothing
	h := u.handler(newMavenRouteProxy(t, u.central.Client()), testMavenRoutes)

	for _, p := range routedPaths {
		if w := getMaven(h, p); w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, w.Code)
		}
	}
	if n := u.public(); n != 0 {
		t.Errorf("%d requests to public upstreams on a miss", n)
	}
}

func TestMavenRoutesUpstreamErrorIsBadGateway(t *testing.T) {
	u := newMavenRouteUpstreams(t, routedPaths...)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	u.internal = failing
	h := u.handler(newMavenRouteProxy(t, u.central.Client()), testMavenRoutes)

	for _, p := range routedPaths {
		if w := getMaven(h, p); w.Code < 500 {
			t.Errorf("GET %s = %d, want 5xx", p, w.Code)
		}
	}
	if n := u.public(); n != 0 {
		t.Errorf("%d requests to public upstreams on an upstream error", n)
	}
}

func TestMavenRoutesDeny(t *testing.T) {
	var denied []string
	for _, p := range routedPaths {
		denied = append(denied, strings.Replace(p, "/com/example/", "/com/example/legacy/", 1))
	}
	u := newMavenRouteUpstreams(t, denied...)
	h := u.handler(newMavenRouteProxy(t, u.central.Client()), testMavenRoutes)

	for _, p := range denied {
		for _, prefix := range []string{"", "/internal", "/google"} {
			if w := getMaven(h, prefix+p); w.Code != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404", prefix+p, w.Code)
			}
		}
	}
	if n := u.public() + u.internalN.Load() + u.googleN.Load(); n != 0 {
		t.Errorf("%d upstream requests for denied paths", n)
	}
}

func TestMavenRoutesGuardOtherRepositories(t *testing.T) {
	u := newMavenRouteUpstreams(t, routedPaths...)
	h := u.handler(newMavenRouteProxy(t, u.central.Client()), testMavenRoutes)

	for _, p := range routedPaths {
		if w := getMaven(h, "/google"+p); w.Code != http.StatusNotFound {
			t.Errorf("GET /google%s = %d, want 404", p, w.Code)
		}
	}
	if n := u.googleN.Load(); n != 0 {
		t.Errorf("google got %d requests for a group routed to internal", n)
	}

	// Unrouted groups are served as before.
	const other = "/org/other/bar/1.0/bar-1.0.jar"
	u2 := newMavenRouteUpstreams(t, other)
	h = u2.handler(newMavenRouteProxy(t, u2.central.Client()), testMavenRoutes)
	for prefix, want := range map[string]string{"": "central ", "/google": "google ", "/internal": "internal "} {
		if w := getMaven(h, prefix+other); w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), want) {
			t.Errorf("GET %s = %d %q, want %q", prefix+other, w.Code, w.Body.String(), want)
		}
	}
}

// TestMavenRoutesDoNotServeEarlierCache checks that a file cached before a
// route was added, or while it pointed elsewhere, is not served through it:
// a public com.example:foo cached earlier must not stand in for the
// internal one.
func TestMavenRoutesDoNotServeEarlierCache(t *testing.T) {
	cacheable := []string{
		"/com/example/foo/1.0/foo-1.0.jar",
		"/com/example/foo/1.0/foo-1.0.pom",
		"/com/example/foo/maven-metadata.xml",
	}
	u := newMavenRouteUpstreams(t, cacheable...)
	proxy := newMavenRouteProxy(t, u.central.Client())

	steps := []struct {
		routes map[string]string
		want   string
	}{
		{nil, "central "},
		{map[string]string{"com.example": "internal"}, "internal "},
		{map[string]string{"com.example": "google"}, "google "},
	}
	for _, step := range steps {
		h := u.handler(proxy, step.routes)
		for _, p := range cacheable {
			if w := getMaven(h, p); w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), step.want) {
				t.Errorf("routes %v: GET %s = %d %q, want %q", step.routes, p, w.Code, w.Body.String(), step.want)
			}
		}
	}
}

// TestMavenRoutesKeepPublicUpstreamsOut replays a mixed set of paths and
// checks that no request under a routed or denied group reaches the
// default upstream or the plugin portal.
func TestMavenRoutesKeepPublicUpstreamsOut(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	record := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.RequestURI)
		mu.Unlock()
		http.NotFound(w, r)
	}
	public := httptest.NewServer(http.HandlerFunc(record))
	t.Cleanup(public.Close)
	portal := httptest.NewServer(http.HandlerFunc(record))
	t.Cleanup(portal.Close)
	google := httptest.NewServer(http.HandlerFunc(record))
	t.Cleanup(google.Close)
	internal, _ := mavenRepoUpstream(t, "internal")

	proxy := newMavenRouteProxy(t, public.Client())
	h := NewMavenHandler(proxy, "http://localhost", public.URL, portal.URL).
		WithRepositories(map[string]string{"internal": internal.URL, "google": google.URL}).
		WithRoutes(testMavenRoutes).Routes()

	paths := append([]string{
		"/com/example", "/com/example/", "/com.example/foo/maven-metadata.xml",
		"/com/example.foo/maven-metadata.xml", "/com//example/foo/maven-metadata.xml",
		"/com/example/legacy/foo/1.0/foo-1.0.jar", "/com/example/foo/archetype-catalog.xml",
		"/com/example/foo/1.0/foo-1.0.jar.md5", "/com/example/foo/maven-metadata.xml.sha256",
		"/com%2Fexample/foo/maven-metadata.xml", "/com%252Fexample/foo/maven-metadata.xml",
		"/x/../com/example/foo/maven-metadata.xml", "/com%5Cexample/foo/maven-metadata.xml",
		"/com;x=1/example/foo/maven-metadata.xml", "/com/example;x=1/foo/1.0/foo-1.0.jar",
		"/portal/com/example/foo/1.0/foo-1.0.jar", "/google/com/example/foo/maven-metadata.xml",
		"/com%c0%afexample/foo/maven-metadata.xml", "/com%ef%bc%8fexample/foo/maven-metadata.xml",
		"/x/%2e%2e/com/example/foo/maven-metadata.xml.sha1", "/x/%2E%2E/com/example/foo/1.0/foo-1.0.jar.sha1",
	}, routedPaths...)
	for _, p := range paths {
		for _, prefix := range []string{"", "/google", "/internal"} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, prefix+p, nil))
			}
		}
	}
	// A control path shows the recorder works.
	getMaven(h, "/org/other/bar/1.0/bar-1.0.jar")
	if len(seen) == 0 {
		t.Fatal("public upstream saw no requests, not even the control path")
	}
	for _, p := range seen {
		if readsAsRouted(p) {
			t.Errorf("public upstream got %s", p)
		}
	}
}

func TestMavenRoutesCooldownUsesTargetTimes(t *testing.T) {
	young := newMavenCooldownUpstream(t)
	old := newMavenCooldownUpstream(t)
	for v := range old.times {
		old.times[v] = time.Now().Add(-365 * 24 * time.Hour)
	}
	proxy := newMavenRouteProxy(t, old.server.Client())
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	handler := func(routes map[string]string) http.Handler {
		return NewMavenHandler(proxy, "http://localhost", old.server.URL, old.server.URL+"/portal").
			WithRepositories(map[string]string{"internal": young.server.URL}).
			WithRoutes(routes).Routes()
	}

	// The default repository records old times for com.example:lib.
	if w := getMaven(handler(nil), mavenTestDir+"2.1/lib-2.1.jar"); w.Code != http.StatusOK {
		t.Fatalf("default jar status = %d, want 200", w.Code)
	}

	h := handler(map[string]string{"com.example": "internal"})
	if w := getMaven(h, mavenTestDir+"2.1/lib-2.1.jar"); w.Code != http.StatusForbidden {
		t.Errorf("routed jar status = %d, want 403", w.Code)
	}
	versions := mavenMetadataVersions(t, getMaven(h, mavenTestDir+"maven-metadata.xml").Body.String())
	if got := strings.Join(versions, " "); got != "1.0 1.1 3.0-SNAPSHOT" {
		t.Errorf("routed versions = %s, want 1.0 1.1 3.0-SNAPSHOT", got)
	}
}

// TestMavenRouteDeepPath checks that a long path costs as many lookups as
// the deepest route, not one per prefix of the path.
func TestMavenRouteDeepPath(t *testing.T) {
	deep := strings.Repeat("a/", 100_000) + "x.jar"
	start := time.Now()
	if _, ok := MavenRoute(testMavenRoutes, deep); ok {
		t.Error("deep path matched")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("MavenRoute took %v on a 100,000-segment path", d)
	}
}
