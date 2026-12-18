package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFaviconHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	faviconHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/svg+xml" {
		t.Errorf("Content-Type = %q, want image/svg+xml", ct)
	}
	if !strings.Contains(rec.Body.String(), "<svg") {
		t.Errorf("body does not look like an SVG icon: %q", rec.Body.String())
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("ETag header missing")
	}
	for _, ifNoneMatch := range []string{
		etag,
		"W/" + etag,
		`"other", ` + etag,
		`"a,b", W/` + etag,
		"*",
	} {
		req := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
		req.Header.Set("If-None-Match", ifNoneMatch)
		rec = httptest.NewRecorder()
		faviconHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Errorf("If-None-Match %q: status = %d, want 304", ifNoneMatch, rec.Code)
		}
	}
	// A matching tag in a second header line counts too, and a
	// non-matching validator still gets the icon.
	req := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	req.Header.Add("If-None-Match", `"other"`)
	req.Header.Add("If-None-Match", etag)
	rec = httptest.NewRecorder()
	faviconHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Errorf("second header line: status = %d, want 304", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	req.Header.Set("If-None-Match", `"other"`)
	rec = httptest.NewRecorder()
	faviconHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("non-matching validator: status = %d, want 200", rec.Code)
	}
}
