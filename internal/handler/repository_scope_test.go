package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestRepositoryScopeKeysDoNotCollideWithDefaultKeys checks that the default
// upstream can't store a document under a key a named repository reads: a
// package named like the repository's scope has a simple page whose key would
// otherwise be the repository's JSON API key for "simple".
func TestRepositoryScopeKeysDoNotCollideWithDefaultKeys(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.HTTPClient = &http.Client{Transport: pypiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Host, "corp.") {
			return pypiHTTPResponse(r, "application/json", `{"info":{"name":"simple"},"releases":{}}`), nil
		}
		return pypiHTTPResponse(r, pypiSimpleJSON, `{"meta":{"api-version":"1.4"},"name":"public","files":[]}`), nil
	})}
	public := NewPyPIHandlerWithUpstreams(proxy, "http://proxy.test", "https://public.test", "https://files.public.test")
	corp := NewPyPIHandlerWithUpstreams(proxy, "http://proxy.test/repo/corp", "https://corp.test", "https://files.corp.test").ForRepository("corp")

	// The default upstream's simple page of a package named like the scope.
	req := httptest.NewRequest(http.MethodGet, "/simple/"+string(corp.scope)+"/", nil)
	req.Header.Set("Accept", pypiSimpleJSON)
	w := httptest.NewRecorder()
	public.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("default simple page: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	corp.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/pypi/simple/json", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"info"`) {
		t.Fatalf("repository JSON API document = %d %s, want the repository's", w.Code, w.Body.String())
	}
}

// TestDefaultRoutesRejectEncodedSlashes checks that the default routes can't
// reach a named repository's cache: PathValue decodes %2F, so a name such as
// "_repo%2F{scope}%2Fdemo" would otherwise build the repository's key.
func TestDefaultRoutesRejectEncodedSlashes(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	var defaultRequests []string
	proxy.HTTPClient = &http.Client{Transport: pypiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(r.URL.Host, "corp.") {
			defaultRequests = append(defaultRequests, r.URL.String())
		}
		switch {
		case strings.Contains(r.URL.Path, "/simple/"):
			return pypiHTTPResponse(r, pypiSimpleJSON, `{"meta":{"api-version":"1.4"},"name":"demo","files":[]}`), nil
		case strings.HasPrefix(r.URL.Path, "/pypi/"):
			return pypiHTTPResponse(r, "application/json", `{"info":{"name":"demo","version":"1.0"},"releases":{}}`), nil
		default:
			return pypiHTTPResponse(r, "text/plain", `{"name":"demo","vers":"1.0.0","deps":[],"cksum":"00","features":{},"yanked":false}`+"\n"), nil
		}
	})}
	pypiCorp := NewPyPIHandlerWithUpstreams(proxy, "http://proxy.test/repo/corp", "https://corp.test", "https://files.corp.test").ForRepository("corp")
	cargoCorp := NewCargoHandler(proxy, "http://proxy.test/repo/corp", "https://corp.test/index", "https://corp.test/crates").ForRepository("corp")
	pypiDefault := NewPyPIHandlerWithUpstreams(proxy, "http://proxy.test", "https://public.test", "https://files.public.test")
	cargoDefault := NewCargoHandler(proxy, "http://proxy.test", "https://public.test/index", "https://public.test/crates")

	pypiPrefix := "_repo%2F" + string(pypiCorp.scope) + "%2F"
	cargoPrefix := "_repo%2F" + string(cargoCorp.scope) + "%2F"
	for _, tc := range []struct {
		name          string
		corp, dflt    http.Handler
		cached, probe string
		accept        string
	}{
		{"pypi simple", pypiCorp.Routes(), pypiDefault.Routes(), "/simple/demo/", "/simple/" + pypiPrefix + "demo/", pypiSimpleJSON},
		{"pypi json", pypiCorp.Routes(), pypiDefault.Routes(), "/pypi/demo/json", "/pypi/" + pypiPrefix + "demo/json", ""},
		{"pypi version json", pypiCorp.Routes(), pypiDefault.Routes(), "/pypi/demo/1.0/json", "/pypi/" + pypiPrefix + "demo/1.0/json", ""},
		{"cargo index", cargoCorp.Routes(), cargoDefault.Routes(), "/de/mo/demo", "/de/mo/" + cargoPrefix + "demo", ""},
		{"cargo download", nil, cargoDefault.Routes(), "", "/crates/" + cargoPrefix + "demo/1.0.0/download", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.corp != nil {
				req := httptest.NewRequest(http.MethodGet, tc.cached, nil)
				req.Header.Set("Accept", tc.accept)
				w := httptest.NewRecorder()
				tc.corp.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("caching the repository's document: %d %s", w.Code, w.Body.String())
				}
			}
			defaultRequests = nil
			req := httptest.NewRequest(http.MethodGet, tc.probe, nil)
			req.Header.Set("Accept", tc.accept)
			w := httptest.NewRecorder()
			tc.dflt.ServeHTTP(w, req)
			if w.Code < 400 || w.Code >= 500 {
				t.Errorf("default route %s = %d %s, want 4xx", tc.probe, w.Code, w.Body.String())
			}
			if len(defaultRequests) != 0 {
				t.Errorf("default route asked its upstream: %v", defaultRequests)
			}
		})
	}
}

func TestArtifactRepository(t *testing.T) {
	scope := newRepositoryScope("corp-eu", "https://cargo.corp.test", "https://crates.corp.test")
	for _, tt := range []struct {
		filename, repository, upstreamFilename string
	}{
		{"demo-1.0.0.crate", "", "demo-1.0.0.crate"},
		{scope.filename("demo-1.0.0.crate"), "corp-eu", "demo-1.0.0.crate"},
		{scope.filename("demo-1.0-py3-none-any.whl.metadata"), "corp-eu", "demo-1.0-py3-none-any.whl.metadata"},
		// Not a scope: no hash, a short one, or one that isn't hex.
		{"_repo/corp/demo-1.0.0.crate", "", "_repo/corp/demo-1.0.0.crate"},
		{"_repo/corp-0123/demo-1.0.0.crate", "", "_repo/corp-0123/demo-1.0.0.crate"},
		{"_repo/corp-0123456789abcdeg/demo-1.0.0.crate", "", "_repo/corp-0123456789abcdeg/demo-1.0.0.crate"},
		{"_repo/-0123456789abcdef/demo-1.0.0.crate", "", "_repo/-0123456789abcdef/demo-1.0.0.crate"},
		{"_repo/corp-0123456789abcdef", "", "_repo/corp-0123456789abcdef"},
	} {
		repository, upstreamFilename := ArtifactRepository(tt.filename)
		if repository != tt.repository || upstreamFilename != tt.upstreamFilename {
			t.Errorf("ArtifactRepository(%q) = %q, %q, want %q, %q", tt.filename, repository, upstreamFilename, tt.repository, tt.upstreamFilename)
		}
	}
}
