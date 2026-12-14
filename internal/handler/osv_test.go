package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testOSVQuery   = `{"package":{"name":"lodash","ecosystem":"npm"},"version":"4.17.20"}`
	testOSVAnswer  = `{"vulns":[{"id":"GHSA-35jh-r3h4-6jhm","modified":"2026-11-01T00:00:00Z"}]}`
	testOSVOther   = `{"package":{"name":"left-pad","ecosystem":"npm"},"version":"1.3.0"}`
	testOSVBatch   = `{"queries":[` + testOSVQuery + `]}`
	testOSVBatched = `{"results":[{"vulns":[{"id":"GHSA-35jh-r3h4-6jhm","modified":"2026-11-01T00:00:00Z"}]}]}`
	testOSVEntry   = `{"id":"GHSA-35jh-r3h4-6jhm","modified":"2026-11-01T00:00:00Z","summary":"Command injection in lodash"}`
)

// fakeOSV serves the OSV API under /v1: answers by endpoint and compacted
// request body, entries by path.
type fakeOSV struct {
	server *httptest.Server
	down   atomic.Bool

	mu       sync.Mutex
	answers  map[string]string // "query " + compact body -> answer
	entries  map[string]string // "/v1/vulns/{id}" -> entry
	requests []string          // method, path and body of each request
	status   int               // when set, every query is answered with it
}

func newFakeOSV(t *testing.T) *fakeOSV {
	t.Helper()
	f := &fakeOSV{
		answers: map[string]string{
			"query " + testOSVQuery:      testOSVAnswer,
			"query " + testOSVOther:      `{}`,
			"querybatch " + testOSVBatch: testOSVBatched,
		},
		entries: map[string]string{"/v1/vulns/GHSA-35jh-r3h4-6jhm": testOSVEntry},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeOSV) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.EscapedPath()+" "+string(body))
	status := f.status
	f.mu.Unlock()
	if f.down.Load() {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set(headerContentType, contentTypeJSON)
	if r.Method == http.MethodGet {
		f.mu.Lock()
		entry, ok := f.entries[r.URL.Path]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":5,"message":"Bug not found."}`)
			return
		}
		_, _ = io.WriteString(w, entry)
		return
	}
	if status != 0 {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"code":3,"message":"Invalid query."}`)
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	answer, ok := f.answers[strings.TrimPrefix(r.URL.Path, "/v1/")+" "+compact.String()]
	f.mu.Unlock()
	if !ok {
		answer = `{}`
	}
	_, _ = io.WriteString(w, answer)
}

func (f *fakeOSV) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeOSV) setStatus(status int) {
	f.mu.Lock()
	f.status = status
	f.mu.Unlock()
}

func newOSVTestHandler(t *testing.T, upstreamURL string, cacheMetadata bool, ttl time.Duration) http.Handler {
	t.Helper()
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = cacheMetadata
	proxy.MetadataTTL = ttl
	return NewOSVHandler(proxy, upstreamURL).Routes()
}

func serveOSV(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set(headerContentType, contentTypeJSON)
	}
	h.ServeHTTP(w, r)
	return w
}

func TestOSV_DefaultsToAPIOSVDev(t *testing.T) {
	if h := NewOSVHandler(nil, ""); h.upstreamURL != defaultOSVURL {
		t.Errorf("upstreamURL = %q, want %q", h.upstreamURL, defaultOSVURL)
	}
	if h := NewOSVHandler(nil, "https://osv.example/v1/"); h.upstreamURL != "https://osv.example/v1" {
		t.Errorf("upstreamURL = %q, want the trailing slash trimmed", h.upstreamURL)
	}
}

func TestOSV_AnswersQueries(t *testing.T) {
	for _, cacheMetadata := range []bool{true, false} {
		osv := newFakeOSV(t)
		h := newOSVTestHandler(t, osv.server.URL+"/v1", cacheMetadata, time.Hour)
		for _, tc := range []struct{ path, query, want string }{
			{"/query", testOSVQuery, testOSVAnswer},
			{"/query", testOSVOther, `{}`},
			{"/querybatch", testOSVBatch, testOSVBatched},
		} {
			w := serveOSV(h, http.MethodPost, tc.path, tc.query)
			if w.Code != http.StatusOK || w.Body.String() != tc.want {
				t.Errorf("cache_metadata=%v POST %s %s: status = %d, body = %q, want 200 with %q",
					cacheMetadata, tc.path, tc.query, w.Code, w.Body.String(), tc.want)
			}
			if ct := w.Header().Get(headerContentType); ct != contentTypeJSON {
				t.Errorf("cache_metadata=%v POST %s: Content-Type = %q, want %q", cacheMetadata, tc.path, ct, contentTypeJSON)
			}
		}
	}
}

func TestOSV_QueryCachedPerBody(t *testing.T) {
	osv := newFakeOSV(t)
	h := newOSVTestHandler(t, osv.server.URL+"/v1", true, time.Hour)

	spaced := "{\n  \"package\": {\"name\": \"lodash\", \"ecosystem\": \"npm\"},\n  \"version\": \"4.17.20\"\n}"
	for _, query := range []string{testOSVQuery, spaced, testOSVQuery} {
		if w := serveOSV(h, http.MethodPost, "/query", query); w.Code != http.StatusOK || w.Body.String() != testOSVAnswer {
			t.Fatalf("status = %d, body = %q, want 200 with %q", w.Code, w.Body.String(), testOSVAnswer)
		}
	}
	if n := osv.requestCount(); n != 1 {
		t.Errorf("upstream requests = %d, want 1 for one query however spaced", n)
	}

	// Another query, or the same body sent to querybatch, is asked for.
	serveOSV(h, http.MethodPost, "/query", testOSVOther)
	serveOSV(h, http.MethodPost, "/querybatch", testOSVQuery)
	if n := osv.requestCount(); n != 3 {
		t.Errorf("upstream requests = %d, want 3", n)
	}
	if got := osv.requests[0]; got != "POST /v1/query "+testOSVQuery {
		t.Errorf("upstream request = %q, want the compacted query", got)
	}
}

func TestOSV_QueryNotCachedWithoutCacheMetadata(t *testing.T) {
	osv := newFakeOSV(t)
	h := newOSVTestHandler(t, osv.server.URL+"/v1", false, time.Hour)
	for range 2 {
		serveOSV(h, http.MethodPost, "/query", testOSVQuery)
	}
	if n := osv.requestCount(); n != 2 {
		t.Errorf("upstream requests = %d, want 2", n)
	}
}

func TestOSV_RefreshedAfterTTL(t *testing.T) {
	osv := newFakeOSV(t)
	h := newOSVTestHandler(t, osv.server.URL+"/v1", true, time.Nanosecond)

	serveOSV(h, http.MethodPost, "/query", testOSVQuery)
	updated := `{"vulns":[]}`
	osv.mu.Lock()
	osv.answers["query "+testOSVQuery] = updated
	osv.mu.Unlock()
	time.Sleep(time.Millisecond)
	if w := serveOSV(h, http.MethodPost, "/query", testOSVQuery); w.Body.String() != updated {
		t.Errorf("body = %q, want the new answer %q", w.Body.String(), updated)
	}
}

func TestOSV_StaleFallbackWhenUnreachable(t *testing.T) {
	osv := newFakeOSV(t)
	h := newOSVTestHandler(t, osv.server.URL+"/v1", true, time.Nanosecond)

	serveOSV(h, http.MethodPost, "/query", testOSVQuery)
	serveOSV(h, http.MethodGet, "/vulns/GHSA-35jh-r3h4-6jhm", "")
	time.Sleep(time.Millisecond)

	osv.down.Store(true)
	for _, tc := range []struct{ method, path, body, want string }{
		{http.MethodPost, "/query", testOSVQuery, testOSVAnswer},
		{http.MethodGet, "/vulns/GHSA-35jh-r3h4-6jhm", "", testOSVEntry},
	} {
		w := serveOSV(h, tc.method, tc.path, tc.body)
		if w.Code != http.StatusOK || w.Body.String() != tc.want {
			t.Errorf("%s %s offline: status = %d, body = %q, want 200 with the cached copy", tc.method, tc.path, w.Code, w.Body.String())
		}
		if w.Header().Get("Warning") == "" {
			t.Errorf("%s %s offline: no Warning header, want the response marked stale", tc.method, tc.path)
		}
	}
	if w := serveOSV(h, http.MethodPost, "/query", testOSVOther); w.Code != http.StatusBadGateway {
		t.Errorf("uncached query offline: status = %d, want 502", w.Code)
	}
}

func TestOSV_RefusesNonJSONAnswer(t *testing.T) {
	osv := newFakeOSV(t)
	osv.mu.Lock()
	osv.answers["query "+testOSVQuery] = "<html>blocked by policy</html>"
	osv.mu.Unlock()
	h := newOSVTestHandler(t, osv.server.URL+"/v1", true, time.Hour)

	if w := serveOSV(h, http.MethodPost, "/query", testOSVQuery); w.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", w.Code)
	}

	// Nothing was cached: once upstream answers properly, the answer is used.
	osv.mu.Lock()
	osv.answers["query "+testOSVQuery] = testOSVAnswer
	osv.mu.Unlock()
	if w := serveOSV(h, http.MethodPost, "/query", testOSVQuery); w.Code != http.StatusOK || w.Body.String() != testOSVAnswer {
		t.Errorf("after fix: status = %d, body = %q, want 200 with %q", w.Code, w.Body.String(), testOSVAnswer)
	}
}

func TestOSV_PassesOnRefusedQuery(t *testing.T) {
	for _, cacheMetadata := range []bool{true, false} {
		osv := newFakeOSV(t)
		osv.setStatus(http.StatusBadRequest)
		h := newOSVTestHandler(t, osv.server.URL+"/v1", cacheMetadata, time.Hour)
		w := serveOSV(h, http.MethodPost, "/query", `{"version":"1.0"}`)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Invalid query") {
			t.Errorf("cache_metadata=%v: status = %d, body = %q, want upstream's 400", cacheMetadata, w.Code, w.Body.String())
		}
	}
}

func TestOSV_InvalidQueriesNeverReachUpstream(t *testing.T) {
	osv := newFakeOSV(t)
	h := newOSVTestHandler(t, osv.server.URL+"/v1", true, time.Hour)

	for _, tc := range []struct {
		body string
		want int
	}{
		{"", http.StatusBadRequest},
		{"not json", http.StatusBadRequest},
		{`[` + testOSVQuery + `]`, http.StatusBadRequest},
		{`"query"`, http.StatusBadRequest},
		{testOSVQuery + `{}`, http.StatusBadRequest},
		{`{"q":"` + strings.Repeat("a", osvMaxQueryBody) + `"}`, http.StatusRequestEntityTooLarge},
	} {
		if w := serveOSV(h, http.MethodPost, "/query", tc.body); w.Code != tc.want {
			t.Errorf("body %.40q: status = %d, want %d", tc.body, w.Code, tc.want)
		}
	}
	for _, target := range []string{"/query", "/querybatch"} {
		if w := serveOSV(h, http.MethodGet, target, ""); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: status = %d, want 405", target, w.Code)
		}
	}
	if n := osv.requestCount(); n != 0 {
		t.Errorf("upstream requests = %d, want 0", n)
	}
}

func TestOSV_Vulns(t *testing.T) {
	for _, cacheMetadata := range []bool{true, false} {
		osv := newFakeOSV(t)
		osv.mu.Lock()
		osv.entries["/v1/vulns/RHSA-2024:1234"] = `{"id":"RHSA-2024:1234"}`
		osv.mu.Unlock()
		h := newOSVTestHandler(t, osv.server.URL+"/v1", cacheMetadata, time.Hour)

		for range 2 {
			w := serveOSV(h, http.MethodGet, "/vulns/GHSA-35jh-r3h4-6jhm", "")
			if w.Code != http.StatusOK || w.Body.String() != testOSVEntry {
				t.Errorf("cache_metadata=%v: status = %d, body = %q, want 200 with the entry", cacheMetadata, w.Code, w.Body.String())
			}
		}
		if w := serveOSV(h, http.MethodGet, "/vulns/RHSA-2024:1234", ""); w.Code != http.StatusOK {
			t.Errorf("cache_metadata=%v: ID with a colon: status = %d, want 200", cacheMetadata, w.Code)
		}
		w := serveOSV(h, http.MethodGet, "/vulns/GHSA-0000-0000-0000", "")
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "Bug not found") {
			t.Errorf("cache_metadata=%v: unknown ID: status = %d, body = %q, want upstream's 404", cacheMetadata, w.Code, w.Body.String())
		}
		want := 4
		if cacheMetadata {
			want = 3
		}
		if n := osv.requestCount(); n != want {
			t.Errorf("cache_metadata=%v: upstream requests = %d, want %d", cacheMetadata, n, want)
		}
	}
}

func TestOSV_InvalidIDsNeverReachUpstream(t *testing.T) {
	osv := newFakeOSV(t)
	h := newOSVTestHandler(t, osv.server.URL+"/v1", true, time.Hour)

	for _, target := range []string{
		"/vulns/",
		"/vulns/.hidden",
		"/vulns/a/b",
		"/vulns/..%2Fquery",
		"/vulns/GHSA%3Fx",
		"/vulns/GHSA%20x",
		"/vulns/" + strings.Repeat("A", osvMaxIDLength+1),
		"/vulns",
		"/v1/vulns/GHSA-35jh-r3h4-6jhm",
	} {
		if w := serveOSV(h, http.MethodGet, target, ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", target, w.Code)
		}
	}
	// ServeMux redirects these to the cleaned path; on the proxy the route's
	// dot-segment check refuses them first.
	for _, target := range []string{"/vulns/.", "/vulns/.."} {
		if w := serveOSV(h, http.MethodGet, target, ""); w.Code == http.StatusOK {
			t.Errorf("%s: status = %d, want it refused", target, w.Code)
		}
	}
	if n := osv.requestCount(); n != 0 {
		t.Errorf("upstream requests = %d, want 0", n)
	}
}
