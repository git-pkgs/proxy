package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/metrics/prom"
	"github.com/git-pkgs/registries/fetch"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestSimpleRootCachesEachRepresentation(t *testing.T) {
	counts := map[string]int{}
	h, p := setupPyPIHandler(t, func(r *http.Request) (*http.Response, error) {
		accept := r.Header.Get("Accept")
		counts[accept]++
		body := "{\"projects\":[]}"
		if accept == pypiLegacyHTML {
			body = `<a href="/simple/demo/">demo</a>`
		}
		resp := pypiHTTPResponse(r, accept, body)
		resp.Header.Set("X-PyPI-Last-Serial", "42")
		return resp, nil
	})
	p.CacheMetadata = true
	p.MetadataTTL = time.Hour
	p.MetadataMaxSize = 4
	hits := prom.CacheHits.WithLabelValues("pypi", prom.CacheKindMetadata)
	before := testutil.ToFloat64(hits)
	for range 2 {
		for _, accept := range []string{pypiLegacyHTML, pypiSimpleJSON} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/simple/", nil)
			req.Header.Set("Accept", accept)
			h.Routes().ServeHTTP(w, req)
			want := "{\"projects\":[]}"
			if accept == pypiLegacyHTML {
				want = `<a href="http://proxy.test/pypi/simple/demo/">demo</a>`
			}
			if w.Code != http.StatusOK || w.Body.String() != want || w.Header().Get("X-PyPI-Last-Serial") != "42" || w.Header().Get("Vary") != "Accept" {
				t.Fatalf("root %s = %d %q %v", accept, w.Code, w.Body.String(), w.Header())
			}
		}
	}
	if got := testutil.ToFloat64(hits) - before; got != 2 {
		t.Errorf("metadata hits = %v, want 2", got)
	}
	if counts[pypiLegacyHTML] != 1 || counts[pypiSimpleJSON] != 1 {
		t.Errorf("registry GETs by Accept = %v", counts)
	}
}

func TestSimplePageSuppliesDownloadHashes(t *testing.T) {
	t.Run("default", func(t *testing.T) { testSimplePageSuppliesDownloadHashes(t, "") })
	t.Run("named repository", func(t *testing.T) {
		testSimplePageSuppliesDownloadHashes(t, newRepositoryScope("corp", "pypi"))
	})
}

func testSimplePageSuppliesDownloadHashes(t *testing.T, scope repositoryScope) {
	const name = "my_demo-1.0-py3-none-any.whl"
	target := "https://files.pythonhosted.org/packages/ab/cd/" + name
	gets := 0
	h, p := setupPyPIHandler(t, func(r *http.Request) (*http.Response, error) {
		gets++
		if r.URL.Path != "/simple/my-demo/" {
			t.Errorf("unexpected metadata GET %s", r.URL.Path)
		}
		doc := fmt.Sprintf(`{"files":[{"filename":%q,"url":%q,"hashes":{"sha256":%q},"core-metadata":{"sha256":%q}}]}`, name, target, sha256Hex("wheel"), sha256Hex("metadata"))
		return pypiHTTPResponse(r, pypiSimpleJSON, doc), nil
	})
	h.scope = scope
	p.CacheMetadata = true
	p.MetadataTTL = time.Hour
	routes := h.Routes()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/simple/my-demo/", nil)
	req.Header.Set("Accept", pypiSimpleJSON)
	routes.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	fetcher := p.Fetcher.(*mockFetcher)
	get := func(suffix, body string) *httptest.ResponseRecorder {
		fetcher.artifact = &fetch.Artifact{Body: io.NopCloser(strings.NewReader(body)), Size: int64(len(body))}
		return serveGet(t, routes, "/packages/packages/ab/cd/"+name+suffix)
	}
	if w := get(".metadata", "wheel"); w.Code == http.StatusOK {
		t.Fatal("served wheel bytes as a metadata sidecar")
	}
	wantPyPIFile(t, get(".metadata", "metadata"), "metadata")
	wantPyPIFile(t, get("", "wheel"), "wheel")
	if gets != 1 {
		t.Errorf("metadata GETs = %d, want 1", gets)
	}
}

func TestSimpleRootServesIndexBeyondStorageLimit(t *testing.T) {
	body := strings.Repeat("project", 1024)
	count := 0
	h, p := setupPyPIHandler(t, func(r *http.Request) (*http.Response, error) {
		count++
		resp := pypiHTTPResponse(r, pypiLegacyHTML, body)
		resp.ContentLength = -1
		return resp, nil
	})
	p.CacheMetadata = true
	p.MetadataTTL = time.Hour
	p.MetadataStreamMaxSize = 512
	for i := 1; i <= 2; i++ {
		w := serveGet(t, h.Routes(), "/simple/")
		if w.Code != http.StatusOK || w.Body.String() != body || count != i {
			t.Fatalf("request %d: status %d, bytes %d, registry GETs %d", i, w.Code, w.Body.Len(), count)
		}
	}
}

func simpleRootRequest(routes http.Handler, accept string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/simple/", nil)
	req.Header.Set("Accept", accept)
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, req)
	return w
}

func TestSimpleRootRevalidation(t *testing.T) {
	for _, accept := range []string{pypiLegacyHTML, pypiSimpleJSON} {
		t.Run(accept, func(t *testing.T) { testSimpleRootRevalidation(t, accept) })
	}
}

func testSimpleRootRevalidation(t *testing.T, accept string) {
	t.Helper()
	const modified = "Mon, 01 Dec 2025 12:00:00 GMT"
	body := `{"projects":[{"name":"demo"}]}`
	if accept == pypiLegacyHTML {
		body = `<a href="/simple/demo/">demo</a>`
	}
	state := http.StatusOK
	calls := 0
	h, p := setupPyPIHandler(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 && state != http.StatusBadGateway {
			if accept == pypiSimpleJSON && r.Header.Get("If-None-Match") != `"v1"` {
				t.Errorf("conditional headers = %v", r.Header)
			}
			if accept == pypiLegacyHTML && r.Header.Get("If-Modified-Since") != modified {
				t.Errorf("conditional headers = %v", r.Header)
			}
		}
		if state == 0 {
			return nil, errors.New("registry offline")
		}
		resp := pypiHTTPResponse(r, accept, body)
		resp.StatusCode = state
		if accept == pypiSimpleJSON {
			resp.Header.Set(headerETag, `"v1"`)
		} else {
			resp.Header.Set(headerLastModified, modified)
		}
		resp.Header.Set("X-PyPI-Last-Serial", "42")
		return resp, nil
	})
	p.CacheMetadata = true
	p.MetadataTTL = time.Hour
	routes := h.Routes()
	first := simpleRootRequest(routes, accept)
	key := hashedCacheKey("simple-root", h.upstreamURL+"/simple/", accept)
	check := func(w *httptest.ResponseRecorder, stale bool) {
		t.Helper()
		if w.Code != http.StatusOK || w.Body.String() != first.Body.String() || w.Header().Get("X-PyPI-Last-Serial") != "42" || (w.Header().Get("Warning") == staleWarning) != stale {
			t.Fatalf("response = %d %q %v, want original listing (stale=%v)", w.Code, w.Body.String(), w.Header(), stale)
		}
	}
	expireMetadata(t, dbOf(p), "pypi", key)
	state = http.StatusNotModified
	check(simpleRootRequest(routes, accept), false)
	check(simpleRootRequest(routes, accept), false)
	if calls != 2 {
		t.Fatalf("GETs after revalidation and fresh hit = %d, want 2", calls)
	}
	expireMetadata(t, dbOf(p), "pypi", key)
	state = http.StatusServiceUnavailable
	check(simpleRootRequest(routes, accept), true)
	state = 0
	check(simpleRootRequest(routes, accept), true)
	state = http.StatusForbidden
	if w := simpleRootRequest(routes, accept); w.Code != state {
		t.Errorf("registry denial = %d, want %d", w.Code, state)
	}
	state = http.StatusBadGateway
	if w := simpleRootRequest(routes, accept); w.Code != state {
		t.Errorf("after denial: status = %d, want %d", w.Code, state)
	}

}

func TestSimpleRootConcurrentFill(t *testing.T) {
	for _, across := range []bool{false, true} {
		t.Run(fmt.Sprintf("replicas=%t", across), func(t *testing.T) {
			testSimpleRootConcurrentFill(t, across)
		})
	}
}

func testSimpleRootConcurrentFill(t *testing.T, across bool) {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		w.Header().Set(headerContentType, pypiSimpleJSON)
		w.Header().Set("X-PyPI-Last-Serial", "43")
		_, _ = io.WriteString(w, `{"projects":[`)
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, `{"name":"demo"}]}`)
	}))
	t.Cleanup(upstream.Close)
	var first, second *Proxy
	if across {
		first, second, _ = sharedInstances(t)
	} else {
		first, _, _, _ = setupTestProxy(t)
		second = first
	}
	for _, p := range []*Proxy{first, second} {
		p.MetadataTTL = time.Hour
		p.CacheMetadata = true
		p.HTTPClient = upstream.Client()
	}
	start := func(p *Proxy, ctx context.Context) <-chan *httptest.ResponseRecorder {
		ch := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/simple/", nil)
			req.Header.Set("Accept", pypiSimpleJSON)
			NewPyPIHandlerWithUpstreams(p, "http://proxy.test", upstream.URL, "").Routes().ServeHTTP(w, req)
			ch <- w
		}()
		return ch
	}
	a := start(first, t.Context())
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("registry GET did not start")
	}
	waits := testutil.ToFloat64(prom.FetchLeaseWaits.WithLabelValues(prom.CacheKindMetadata))
	b := start(second, t.Context())
	if across {
		waitForLeaseWaits(t, prom.CacheKindMetadata, waits)
	} else {
		// A canceled waiter must leave while the upstream body is still streaming.
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if got := <-start(second, ctx); got.Code == http.StatusOK {
			t.Fatal("canceled waiter got a listing")
		}
	}
	unblock()
	for _, ch := range []<-chan *httptest.ResponseRecorder{a, b} {
		w := <-ch
		if w.Code != http.StatusOK || w.Body.String() != `{"projects":[{"name":"demo"}]}` || w.Header().Get("X-PyPI-Last-Serial") != "43" {
			t.Fatalf("listing = %d %q %v", w.Code, w.Body.String(), w.Header())
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("registry GETs = %d, want 1", got)
	}
}

func TestSimpleRootRetries304WithCorruptCache(t *testing.T) {
	var validators []string
	var corrupt func()
	h, p := setupPyPIHandler(t, func(r *http.Request) (*http.Response, error) {
		tag := r.Header.Get("If-None-Match")
		validators = append(validators, tag)
		resp := pypiHTTPResponse(r, pypiSimpleJSON, `{"projects":[]}`)
		resp.Header.Set(headerETag, `"v1"`)
		if tag != "" {
			corrupt()
			resp.StatusCode = http.StatusNotModified
		}
		return resp, nil
	})
	p.CacheMetadata = true
	p.MetadataTTL = time.Hour
	routes := h.Routes()
	first := simpleRootRequest(routes, pypiSimpleJSON)
	key := hashedCacheKey("simple-root", h.upstreamURL+"/simple/", pypiSimpleJSON)
	expireMetadata(t, dbOf(p), "pypi", key)
	entry, err := p.DB.GetMetadataCache("pypi", key)
	if err != nil || entry == nil {
		t.Fatalf("root cache entry = %v, %v", entry, err)
	}
	corrupt = func() {
		if _, _, err := p.Storage.Store(t.Context(), entry.StoragePath, strings.NewReader("ETag: \"v1\"\r\n\r\nwrong body")); err != nil {
			t.Fatal(err)
		}
	}
	recovered := simpleRootRequest(routes, pypiSimpleJSON)
	if recovered.Code != http.StatusOK || recovered.Body.String() != first.Body.String() || !slices.Equal(validators, []string{"", `"v1"`, ""}) {
		t.Fatalf("recovery = %d %q, validators %q", recovered.Code, recovered.Body, validators)
	}
}

func TestSimpleRootUpdatesHeadersOnRevalidation(t *testing.T) {
	const accept = pypiSimpleJSON
	var calls int
	h, p := setupPyPIHandler(t, func(r *http.Request) (*http.Response, error) {
		calls++
		resp := pypiHTTPResponse(r, accept, `{"projects":[]}`)
		resp.Header.Set(headerETag, `"index"`)
		resp.Header.Set("X-PyPI-Last-Serial", "45")
		switch calls {
		case 1:
			resp.Header.Set("X-PyPI-Last-Serial", "44")
		case 2:
			if r.Header.Get("If-None-Match") != `"index"` {
				t.Error("missing validator")
			}
			resp.StatusCode = http.StatusNotModified
		case 3:
			if r.Header.Get("If-None-Match") != "" {
				t.Error("retry was conditional")
			}
			resp.Header.Set("Cache-Control", "public, must-revalidate")
		default:
			return nil, errors.New("registry offline")
		}
		return resp, nil
	})
	p.CacheMetadata = true
	p.MetadataTTL = time.Hour
	routes := h.Routes()
	simpleRootRequest(routes, accept)
	key := hashedCacheKey("simple-root", h.upstreamURL+"/simple/", accept)
	expireMetadata(t, dbOf(p), "pypi", key)
	for range 2 {
		w := simpleRootRequest(routes, accept)
		if w.Code != http.StatusOK || w.Header().Get("X-PyPI-Last-Serial") != "45" || calls != 3 {
			t.Fatalf("response = %d %v, GETs = %d", w.Code, w.Header(), calls)
		}
	}
	expireMetadata(t, dbOf(p), "pypi", key)
	if w := simpleRootRequest(routes, accept); w.Code != http.StatusBadGateway {
		t.Errorf("offline with must-revalidate = %d", w.Code)
	}
}

type stalledRecorder struct {
	*httptest.ResponseRecorder
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *stalledRecorder) Write(b []byte) (int, error) {
	s.once.Do(func() { close(s.started) })
	<-s.release
	return s.ResponseRecorder.Write(b)
}

func TestSimpleRootDoesNotWaitOnSlowReader(t *testing.T) {
	for _, across := range []bool{false, true} {
		t.Run(fmt.Sprintf("replicas=%t", across), func(t *testing.T) {
			testSimpleRootDoesNotWaitOnSlowReader(t, across)
		})
	}
}

func testSimpleRootDoesNotWaitOnSlowReader(t *testing.T, across bool) {
	t.Helper()
	wait := simpleRootFillWait
	simpleRootFillWait = 100 * time.Millisecond
	t.Cleanup(func() { simpleRootFillWait = wait })

	const listing = `{"projects":[{"name":"demo"}]}`
	var calls atomic.Int32
	var first, second *Proxy
	if across {
		first, second, _ = sharedInstances(t)
	} else {
		first, _, _, _ = setupTestProxy(t)
		second = first
	}
	for _, p := range []*Proxy{first, second} {
		p.CacheMetadata = true
		p.MetadataTTL = time.Hour
		p.HTTPClient = &http.Client{Transport: pypiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return pypiHTTPResponse(r, pypiSimpleJSON, listing), nil
		})}
	}
	get := func(p *Proxy, w http.ResponseWriter) {
		req := httptest.NewRequest(http.MethodGet, "/simple/", nil)
		req.Header.Set("Accept", pypiSimpleJSON)
		NewPyPIHandlerWithUpstreams(p, "http://proxy.test", "https://pypi.test", "").Routes().ServeHTTP(w, req)
	}

	slow := &stalledRecorder{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		get(first, slow)
	}()
	select {
	case <-slow.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first reader did not start")
	}

	w := httptest.NewRecorder()
	get(second, w)
	if w.Code != http.StatusOK || w.Body.String() != listing {
		t.Fatalf("listing behind a slow reader = %d %q", w.Code, w.Body.String())
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("registry GETs with a fill in progress = %d, want 2", got)
	}

	close(slow.release)
	<-done
	if slow.Code != http.StatusOK || slow.Body.String() != listing {
		t.Fatalf("slow reader's listing = %d %q", slow.Code, slow.Body.String())
	}
	w = httptest.NewRecorder()
	get(second, w)
	if w.Code != http.StatusOK || w.Body.String() != listing || calls.Load() != 2 {
		t.Fatalf("listing after the fill = %d %q, registry GETs = %d, want 2", w.Code, w.Body.String(), calls.Load())
	}
}
