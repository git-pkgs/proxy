package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/registries/fetch"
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
	if counts[pypiLegacyHTML] != 1 || counts[pypiSimpleJSON] != 1 {
		t.Errorf("registry GETs by Accept = %v", counts)
	}
}

func TestSimplePageSuppliesDownloadHashes(t *testing.T) {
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
