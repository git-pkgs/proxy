package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// recordingTransport records the upstream URLs requested and fails them.
type recordingTransport struct {
	mu   sync.Mutex
	urls []string
}

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.urls = append(rt.urls, r.URL.String())
	return nil, errors.New("upstream contacted")
}

func (rt *recordingTransport) take() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	urls := rt.urls
	rt.urls = nil
	return urls
}

// A path escaped twice, as a repository manager in front of the proxy sends
// it, asks the upstream for the same URLs as the path escaped once.
func TestDoubleEscapedPathIsServedAsEscapedOnce(t *testing.T) {
	transport := &recordingTransport{}
	r := newProtocolRouter(t, &http.Client{Transport: transport}, nil)

	for _, tt := range []struct{ twice, once string }{
		{"/rpm/x86_64/RPMS.classic/gcc-c%252B%252B-10-alt1.x86_64.rpm", "/rpm/x86_64/RPMS.classic/gcc-c%2B%2B-10-alt1.x86_64.rpm"},
		{"/debian/pool/main/g/gcc/libstdc%252B%252B6_14.2.0-1_amd64.deb", "/debian/pool/main/g/gcc/libstdc%2B%2B6_14.2.0-1_amd64.deb"},
		{"/gem/gems/rails-7.0.%2530.gem", "/gem/gems/rails-7.0.%30.gem"},
		{"/npm/%2540types%252Fnode", "/npm/%40types%2Fnode"},
	} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, tt.once, nil))
		want := transport.take()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.twice, nil))
		got := transport.take()
		if len(want) == 0 {
			t.Fatalf("%s: the path escaped once did not reach the upstream", tt.once)
		}
		if len(got) != len(want) {
			t.Errorf("%s: status %d, upstream requests %v, want %v", tt.twice, w.Code, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: upstream request %q, want %q", tt.twice, got[i], want[i])
			}
		}
	}
}

// The request the handlers see for a path escaped twice is the one they see
// for the path escaped once.
func TestDecodeDoubleEscapedPath(t *testing.T) {
	seen := func(target string) (path, rawPath string) {
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			path, rawPath = r.URL.Path, r.URL.RawPath
		})
		decodeDoubleEscapedPath(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
		return path, rawPath
	}
	for _, tt := range []struct{ twice, once string }{
		{"/rpm/a/gcc-c%252B%252B-1.rpm", "/rpm/a/gcc-c%2B%2B-1.rpm"},
		{"/npm/%2540types%252Fnode", "/npm/%40types%2Fnode"},
		{"/maven/com/example/x/1.0%252Bbuild/x-1.0%252Bbuild.jar", "/maven/com/example/x/1.0%2Bbuild/x-1.0%2Bbuild.jar"},
		{"/v2/library/alpine/manifests/3.1%2539", "/v2/library/alpine/manifests/3.1%39"},
		{"/cooldown/strict/gem/gems/rails-7.0.%2530.gem", "/cooldown/strict/gem/gems/rails-7.0.%30.gem"},
		{"/rpm/a%2520b.rpm", "/rpm/a%20b.rpm"},
	} {
		wantPath, wantRaw := seen(tt.once)
		gotPath, gotRaw := seen(tt.twice)
		if gotPath != wantPath || gotRaw != wantRaw {
			t.Errorf("%s: Path %q RawPath %q, want %q and %q", tt.twice, gotPath, gotRaw, wantPath, wantRaw)
		}
	}
}

// Paths the middleware must not touch reach the next handler as they came.
func TestDecodeDoubleEscapedPathLeavesOthersAlone(t *testing.T) {
	for _, target := range []string{
		// Escaped once, or not at all.
		"/rpm/a/gcc-c%2B%2B-1.rpm",
		"/npm/%40types%2Fnode",
		"/gem/gems/x-100%25.gem",
		"/gem/gems/x-1%25zz.gem",
		// Escaped three times: still escaped after decoding, refused later.
		"/gem/gems/rails-7.0.%252530.gem",
		// An escaped '?' or '#' next to a double escape: refused later.
		"/apk/busybox.apk%3F/foo-9.9%2530-r0.apk",
		"/apk/busybox.apk%23/foo-9.9%2530-r0.apk",
		// Routes that forward or resolve the path themselves.
		"/generic/files/a%252Bb",
		"/git/up/team%252Frepo.git/info/refs",
		"/composer/files/acme/lib/dev-fix%252F42/abc123.zip",
		"/cooldown/strict/composer/files/acme/lib/dev-fix%252F42/abc123.zip",
		// Not package routes: a version may hold a literal "%2B".
		"/pkg/npm/example/1.0%252B",
		"/api/package/npm/example/1.0%252B",
		"/ui/package/npm/example/1.0%252B",
	} {
		request := httptest.NewRequest(http.MethodGet, target, nil)
		wantPath, wantRaw := request.URL.Path, request.URL.RawPath
		reached := false
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			reached = true
			if r.URL.Path != wantPath || r.URL.RawPath != wantRaw {
				t.Errorf("%s: Path %q RawPath %q, want %q and %q", target, r.URL.Path, r.URL.RawPath, wantPath, wantRaw)
			}
		})
		decodeDoubleEscapedPath(next).ServeHTTP(httptest.NewRecorder(), request)
		if !reached {
			t.Errorf("%s: not passed on", target)
		}
	}
}
