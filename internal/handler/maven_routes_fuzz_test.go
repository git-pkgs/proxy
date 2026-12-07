package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
)

// readsAsRouted reports whether an upstream that unescapes, takes '\' for
// '/', drops ;parameters and cleans dot segments, as servlet containers
// and many object stores do, would read the request URI as a path under
// com.example.
func readsAsRouted(requestURI string) bool {
	p := requestURI
	for range 3 {
		u, err := url.PathUnescape(p)
		if err != nil {
			break
		}
		p = u
	}
	// Overlong UTF-8 and look-alike characters that some servers and
	// normalisers read as '/' or '.'.
	p = strings.NewReplacer("\\", "/", "\xc0\xaf", "/", "\xc0\xae", ".", "\uff0f", "/", "\u2215", "/", "\uff0e", ".", "\u2024", ".").Replace(p)
	segments := strings.Split(p, "/")
	for i, s := range segments {
		segments[i], _, _ = strings.Cut(s, ";")
	}
	p = path.Clean("/" + strings.Join(segments, "/"))
	fields := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '.' })
	return len(fields) >= 2 && fields[0] == "com" && fields[1] == "example"
}

// FuzzMavenRoutesKeepPublicUpstreamsOut sends arbitrary paths through a
// handler with com.example routed to a private repository, and fails when
// a public upstream gets a request it could read as under com.example.
func FuzzMavenRoutesKeepPublicUpstreamsOut(f *testing.F) {
	for _, p := range append([]string{
		"/com/example/foo/maven-metadata.xml.sha1",
		"/google/com/example/foo/1.0/foo-1.0.jar",
		"/portal/com/example/foo/1.0/foo-1.0.jar",
		"/x/com/example/foo/maven-metadata.xml",
		"/com.example/foo/maven-metadata.xml",
		"/org/other/bar/1.0/bar-1.0.jar",
		"/com%c0%afexample/foo/maven-metadata.xml",
		"/com%ef%bc%8fexample/foo/maven-metadata.xml",
		"/com%e2%80%a4example/foo/maven-metadata.xml",
	}, routedPaths...) {
		f.Add(p)
	}

	var mu sync.Mutex
	var leaked []string
	// Central, the plugin portal and google are separate servers, as
	// config validation requires: none lies under another.
	public := func() *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if readsAsRouted(r.RequestURI) {
				mu.Lock()
				leaked = append(leaked, r.RequestURI)
				mu.Unlock()
			}
			http.NotFound(w, r)
		}))
		f.Cleanup(srv.Close)
		return srv
	}
	central, portal, google := public(), public(), public()
	private, _ := mavenRepoUpstream(f, "internal")
	proxy := newMavenRouteProxy(f, central.Client())
	h := NewMavenHandler(proxy, "http://localhost", central.URL, portal.URL).
		WithRepositories(map[string]string{"internal": private.URL, "google": google.URL}).
		WithRoutes(map[string]string{"com.example": "internal"}).Routes()

	f.Fuzz(func(t *testing.T, target string) {
		u, err := url.ParseRequestURI(target)
		if err != nil || u.Host != "" || u.Scheme != "" {
			return
		}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.URL, r.RequestURI = u, target
		h.ServeHTTP(httptest.NewRecorder(), r)

		mu.Lock()
		got := leaked
		leaked = nil
		mu.Unlock()
		if len(got) > 0 {
			t.Fatalf("GET %q reached a public upstream as %q", target, got)
		}
	})
}
