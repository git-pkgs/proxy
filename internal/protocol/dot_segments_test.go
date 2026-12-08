package protocol

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestDotSegmentGuardKeepsDottedNames keeps names that only contain dots,
// such as versions and file extensions, working.
func TestDotSegmentGuardKeepsDottedNames(t *testing.T) {
	for _, target := range []string{
		"/maven/com/example/x/1.0/x-1.0.jar",
		"/pypi/simple/zope.interface/",
		"/npm/.bin",
		"/generic/github/o/r/releases/download/v1/...tar.gz",
		"/maven/com/example/x/1..0/x-1..0.jar",
	} {
		var reached bool
		next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })
		w := httptest.NewRecorder()
		rejectDotSegments(next).ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if !reached {
			t.Errorf("%s: status = %d, want the request passed on", target, w.Code)
		}
	}
}
