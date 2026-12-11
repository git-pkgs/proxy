package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/git-pkgs/registries/fetch"
)

func TestGemHeadUsesHeadersBeforeDownloading(t *testing.T) {
	for _, probe := range []bool{true, false} {
		t.Run("probe="+strconv.FormatBool(probe), func(t *testing.T) {
			testGemHead(t, probe)
		})
	}
}

func testGemHead(t *testing.T, probe bool) {
	t.Helper()
	const size = 1 << 20
	var methods []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		w.Header().Set(headerContentLength, strconv.Itoa(size))
		w.Header().Set(headerContentType, "application/octet-stream")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, strings.Repeat("x", size))
		}
	}))
	defer upstream.Close()
	p, db, _, _ := setupTestProxy(t)
	f := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()))
	defer func() { _ = f.Close() }()
	p.Fetcher = f
	p.ProbeArtifactHeaders = probe
	routes := NewGemHandlerWithUpstream(p, "http://proxy", upstream.URL).Routes()
	request := func(method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/gems/demo-1.0.gem", nil)
		if method == http.MethodHead {
			req = req.WithContext(ServingHead(req.Context()))
		}
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, req)
		return w
	}
	w := request(http.MethodHead)
	if w.Code != http.StatusOK || w.Header().Get(headerContentLength) != strconv.Itoa(size) || w.Body.Len() != 0 {
		t.Fatalf("HEAD = %d, length %s, body %d", w.Code, w.Header().Get(headerContentLength), w.Body.Len())
	}
	record, err := db.GetArtifact("pkg:gem/demo@1.0", "demo-1.0.gem")
	if err != nil || (record == nil) != probe {
		t.Fatalf("cached archive = %v, err %v", record, err)
	}
	if w = request(http.MethodGet); w.Code != http.StatusOK || w.Body.Len() != size {
		t.Fatalf("GET = %d, bytes %d", w.Code, w.Body.Len())
	}
	if w = request(http.MethodHead); w.Code != http.StatusOK || w.Header().Get(headerETag) == "" {
		t.Fatalf("cached HEAD = %d %v", w.Code, w.Header())
	}
	want := []string{http.MethodGet}
	if probe {
		want = []string{http.MethodHead, http.MethodGet}
	}
	if !slices.Equal(methods, want) {
		t.Errorf("registry methods %v, want %v", methods, want)
	}
}

func TestGemHeadFallsBackWhenRegistryRefusesHead(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			const body = "gem bytes"
			var methods []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				methods = append(methods, r.Method)
				if r.Method == http.MethodHead {
					w.WriteHeader(code)
					return
				}
				_, _ = io.WriteString(w, body)
			}))
			defer upstream.Close()
			p, db, _, _ := setupTestProxy(t)
			f := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()))
			defer func() { _ = f.Close() }()
			p.Fetcher = f
			p.ProbeArtifactHeaders = true
			routes := NewGemHandlerWithUpstream(p, "http://proxy", upstream.URL).Routes()

			req := httptest.NewRequest(http.MethodHead, "/gems/demo-1.0.gem", nil)
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, req.WithContext(ServingHead(req.Context())))

			if w.Code != http.StatusOK || w.Header().Get(headerContentLength) != strconv.Itoa(len(body)) {
				t.Fatalf("HEAD = %d, length %s", w.Code, w.Header().Get(headerContentLength))
			}
			if want := []string{http.MethodHead, http.MethodGet}; !slices.Equal(methods, want) {
				t.Errorf("registry methods %v, want %v", methods, want)
			}
			if record, err := db.GetArtifact("pkg:gem/demo@1.0", "demo-1.0.gem"); err != nil || record == nil {
				t.Fatalf("cached archive = %v, err %v", record, err)
			}
		})
	}
}
