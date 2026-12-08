package protocol

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestDoubleEscapeGuardKeepsSingleEscapes keeps paths escaped once working,
// and a '%' that doesn't start an escape.
func TestDoubleEscapeGuardKeepsSingleEscapes(t *testing.T) {
	for _, target := range []string{
		"/npm/%40types%2Fnode",
		"/debian/pool/main/g/gcc/libstdc%2B%2B6_14.2.0-1_amd64.deb",
		"/maven/com/example/x/1.0%2Bbuild/x-1.0%2Bbuild.jar",
		"/pypi/simple/zope.interface/",
		"/rpm/Packages/a%20b.rpm",
		"/gem/gems/x-100%25.gem",
		"/gem/gems/x-1%25zz.gem",
		// Composer archives are resolved from metadata, not from the path.
		"/composer/files/acme/lib/dev-fix%252F42/abc123.zip",
	} {
		var reached atomic.Bool
		next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) })
		w := httptest.NewRecorder()
		rejectDoubleEscapedPath(next).ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if !reached.Load() {
			t.Errorf("%s: status = %d, want the request passed on", target, w.Code)
		}
	}
}
