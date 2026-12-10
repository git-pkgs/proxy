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
