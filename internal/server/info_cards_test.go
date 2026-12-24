package server

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/database"
)

func getPage(t *testing.T, ts *testServer, path string) string {
	t.Helper()
	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d", path, w.Code)
	}
	body := w.Body.String()
	// A render error is only logged, leaving a 200 with a short body.
	if !strings.Contains(body, "</html>") {
		t.Fatalf("GET %s: page did not render fully", path)
	}
	return body
}

func TestInfoCardsHiddenWithoutMetadata(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()

	pkg := &database.Package{PURL: "pkg:deb/curl", Ecosystem: "deb", Name: "curl"}
	if err := ts.db.UpsertPackage(pkg); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	if err := ts.db.UpsertVersion(&database.Version{PURL: "pkg:deb/curl@7.64.0", PackagePURL: pkg.PURL}); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}

	if body := getPage(t, ts, "/ui/package/deb/curl"); strings.Contains(body, "Package Info") {
		t.Error("package page shows an empty Package Info card")
	}
	if body := getPage(t, ts, "/ui/package/deb/curl/7.64.0"); strings.Contains(body, "Version Info") {
		t.Error("version page shows an empty Version Info card")
	}
}

func TestInfoCardsShownWithMetadata(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()

	pkg := &database.Package{
		PURL: "pkg:npm/react-router", Ecosystem: "npm", Name: "react-router",
		License: sql.NullString{String: "MIT", Valid: true},
	}
	if err := ts.db.UpsertPackage(pkg); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	ver := &database.Version{
		PURL: "pkg:npm/react-router@7.18.3", PackagePURL: pkg.PURL,
		Integrity: sql.NullString{String: "sha512-abc", Valid: true},
	}
	if err := ts.db.UpsertVersion(ver); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}

	if body := getPage(t, ts, "/ui/package/npm/react-router"); !strings.Contains(body, "Package Info") || !strings.Contains(body, "MIT") {
		t.Error("package page is missing the Package Info card")
	}
	if body := getPage(t, ts, "/ui/package/npm/react-router/7.18.3"); !strings.Contains(body, "Version Info") || !strings.Contains(body, "sha512-abc") {
		t.Error("version page is missing the Version Info card")
	}
}
