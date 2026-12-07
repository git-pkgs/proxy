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
