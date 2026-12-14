package protocol

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Paths the middleware must not touch reach the next handler as they came.
func TestDecodeDoubleEscapedPath(t *testing.T) {
	seen := func(target string) (path, rawPath string) {
		next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			path, rawPath = r.URL.Path, r.URL.RawPath
		})
		DecodeDoubleEscapedPath(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
		return path, rawPath
	}
	for _, tt := range []struct{ twice, once string }{
		{"/rpm/a/gcc-c%252B%252B-1.rpm", "/rpm/a/gcc-c%2B%2B-1.rpm"},
		{"/npm/%2540types%252Fnode", "/npm/%40types%2Fnode"},
		{"/maven/com/example/x/1.0%252Bbuild/x-1.0%252Bbuild.jar", "/maven/com/example/x/1.0%2Bbuild/x-1.0%2Bbuild.jar"},
		{"/v2/library/alpine/manifests/3.1%2539", "/v2/library/alpine/manifests/3.1%39"},
		{"/cooldown/strict/gem/gems/rails-7.0.%2530.gem", "/cooldown/strict/gem/gems/rails-7.0.%30.gem"},
		{"/repo/corp/pypi/packages/ab/cd/demo-1.0%252Blocal.tar.gz", "/repo/corp/pypi/packages/ab/cd/demo-1.0%2Blocal.tar.gz"},
		{"/cooldown/strict/repo/corp/cargo/crates/demo/1.0.0%252Bb/download", "/cooldown/strict/repo/corp/cargo/crates/demo/1.0.0%2Bb/download"},
		{"/rpm/a%2520b.rpm", "/rpm/a%20b.rpm"},
	} {
		wantPath, wantRaw := seen(tt.once)
		gotPath, gotRaw := seen(tt.twice)
		if gotPath != wantPath || gotRaw != wantRaw {
			t.Errorf("%s: Path %q RawPath %q, want %q and %q", tt.twice, gotPath, gotRaw, wantPath, wantRaw)
		}
	}
}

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
		"/repo/corp/generic/files/a%252Bb",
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
		DecodeDoubleEscapedPath(next).ServeHTTP(httptest.NewRecorder(), request)
		if !reached {
			t.Errorf("%s: not passed on", target)
		}
	}
}
