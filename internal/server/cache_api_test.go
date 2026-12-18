package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/go-chi/chi/v5"
)

const (
	cacheTestPackage = "pkg:maven/com.example/lib"
	cacheTestVersion = cacheTestPackage + "@1.0"
)

// seedCacheDeleteVersion caches lib-1.0.jar and its .sha1 for
// com.example:lib 1.0, plus a pushed lib-1.0-local.jar when pushed is set.
func seedCacheDeleteVersion(t *testing.T, db *database.DB, pushed bool) {
	t.Helper()
	if err := db.UpsertPackage(&database.Package{PURL: cacheTestPackage, Ecosystem: "maven", Name: "com.example:lib"}); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	if err := db.UpsertVersion(&database.Version{PURL: cacheTestVersion, PackagePURL: cacheTestPackage}); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}
	files := map[string]string{"lib-1.0.jar": database.SourceUpstream, "lib-1.0.jar.sha1": database.SourceUpstream}
	if pushed {
		files["lib-1.0-local.jar"] = database.SourceLocal
	}
	for filename, source := range files {
		if err := db.UpsertArtifact(&database.Artifact{
			VersionPURL: cacheTestVersion,
			Filename:    filename,
			UpstreamURL: "https://repo1.maven.org/maven2/com/example/lib/1.0/" + filename,
			StoragePath: sql.NullString{String: "objects/" + filename, Valid: true},
			FetchedAt:   sql.NullTime{Time: time.Now(), Valid: true},
			Source:      source,
		}); err != nil {
			t.Fatalf("UpsertArtifact %s: %v", filename, err)
		}
	}
}

func cacheDelete(ts *testServer, target string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Delete("/api/cache/{ecosystem}/*", ts.server.handleCacheDelete)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, target, nil))
	return w
}

func cachedFiles(t *testing.T, db *database.DB) []string {
	t.Helper()
	artifacts, err := db.GetArtifactsByVersionPURL(cacheTestVersion)
	if err != nil {
		t.Fatalf("GetArtifactsByVersionPURL: %v", err)
	}
	var cached []string
	for _, art := range artifacts {
		if art.StoragePath.Valid {
			cached = append(cached, art.Filename)
		}
	}
	slices.Sort(cached)
	return cached
}

func queuedDeletes(t *testing.T, db *database.DB) []string {
	t.Helper()
	paths, err := db.GetDuePendingDeletes(time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("GetDuePendingDeletes: %v", err)
	}
	slices.Sort(paths)
	return paths
}

func TestCacheDelete_OneFile(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	seedCacheDeleteVersion(t, ts.db, false)

	w := cacheDelete(ts, "/api/cache/maven/com.example:lib/1.0?filename=lib-1.0.jar")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp CacheDeleteResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.PURL != cacheTestVersion || !slices.Equal(resp.Deleted, []string{"lib-1.0.jar"}) {
		t.Errorf("response = %+v, want lib-1.0.jar deleted from %s", resp, cacheTestVersion)
	}
	if got := cachedFiles(t, ts.db); !slices.Equal(got, []string{"lib-1.0.jar.sha1"}) {
		t.Errorf("still cached = %v, want only the .sha1", got)
	}
	if got := queuedDeletes(t, ts.db); !slices.Equal(got, []string{"objects/lib-1.0.jar"}) {
		t.Errorf("queued for deletion = %v, want the jar's object", got)
	}
}

func TestCacheDelete_WholeVersionKeepsPushedFiles(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	seedCacheDeleteVersion(t, ts.db, true)

	w := cacheDelete(ts, "/api/cache/maven/com.example:lib/1.0")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if got := cachedFiles(t, ts.db); !slices.Equal(got, []string{"lib-1.0-local.jar"}) {
		t.Errorf("still cached = %v, want only the pushed jar", got)
	}
	if got := queuedDeletes(t, ts.db); !slices.Equal(got, []string{"objects/lib-1.0.jar", "objects/lib-1.0.jar.sha1"}) {
		t.Errorf("queued for deletion = %v, want both upstream objects", got)
	}
}

func TestCacheDelete_Refusals(t *testing.T) {
	tests := []struct {
		name   string
		target string
		want   int
	}{
		{"pushed file", "/api/cache/maven/com.example:lib/1.0?filename=lib-1.0-local.jar", http.StatusConflict},
		{"unknown file", "/api/cache/maven/com.example:lib/1.0?filename=other.jar", http.StatusNotFound},
		{"unknown version", "/api/cache/maven/com.example:lib/2.0", http.StatusNotFound},
		{"unknown package", "/api/cache/maven/com.example:other/1.0", http.StatusNotFound},
		{"no version", "/api/cache/maven/lib", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTestServer(t)
			defer ts.close()
			seedCacheDeleteVersion(t, ts.db, true)

			w := cacheDelete(ts, tt.target)
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d; body: %s", w.Code, tt.want, w.Body.String())
			}
			if got := cachedFiles(t, ts.db); len(got) != 3 {
				t.Errorf("still cached = %v, want all three files untouched", got)
			}
		})
	}
}

func TestVersionPage_CacheDeleteButtons(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		ts := newTestServer(t)
		seedCacheDeleteVersion(t, ts.db, true)
		ts.server.cfg.CacheDelete = enabled

		w := httptest.NewRecorder()
		ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/package/maven/com.example:lib/1.0", nil))
		ts.close()
		if w.Code != http.StatusOK {
			t.Fatalf("enabled=%v: status = %d, want 200", enabled, w.Code)
		}
		body := w.Body.String()
		// One button per upstream file plus the version-wide one; the pushed
		// jar gets none.
		wantButtons := 0
		if enabled {
			wantButtons = 3
		}
		if got := strings.Count(body, `class="cache-delete `); got != wantButtons {
			t.Errorf("enabled=%v: %d delete buttons, want %d", enabled, got, wantButtons)
		}
		if enabled && !strings.Contains(body, `data-cache-url="/ui/api/cache/maven/com.example:lib/1.0"`) {
			t.Errorf("page has no data-cache-url for the version")
		}
		if got := strings.Contains(body, `<script src="/ui/static/cache-delete.js"`); got != enabled {
			t.Errorf("enabled=%v: page loads cache-delete.js = %v", enabled, got)
		}
	}
}

// seedRepositoryArtifacts adds the named repository corp's copy of lib-1.0.jar
// to the version seedCacheDeleteVersion caches.
func seedRepositoryArtifacts(t *testing.T, db *database.DB) string {
	t.Helper()
	filename := "_repo/corp-0123456789abcdef/lib-1.0.jar"
	if err := db.UpsertArtifact(&database.Artifact{
		VersionPURL: cacheTestVersion,
		Filename:    filename,
		UpstreamURL: "https://maven.corp.example/com/example/lib/1.0/lib-1.0.jar",
		StoragePath: sql.NullString{String: "objects/corp/lib-1.0.jar", Valid: true},
		FetchedAt:   sql.NullTime{Time: time.Now(), Valid: true},
		Source:      database.SourceUpstream,
	}); err != nil {
		t.Fatalf("UpsertArtifact: %v", err)
	}
	return filename
}

func TestCacheDelete_NamedRepository(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	seedCacheDeleteVersion(t, ts.db, false)
	corpJar := seedRepositoryArtifacts(t, ts.db)

	if w := cacheDelete(ts, "/api/cache/maven/com.example:lib/1.0"); w.Code != http.StatusOK {
		t.Fatalf("default upstream: status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if got := cachedFiles(t, ts.db); !slices.Equal(got, []string{corpJar}) {
		t.Errorf("after deleting the default upstream's files, still cached = %v, want only the repository's", got)
	}
	if w := cacheDelete(ts, "/api/cache/maven/com.example:lib/1.0?repository=other"); w.Code != http.StatusNotFound {
		t.Errorf("unknown repository: status = %d, want 404", w.Code)
	}
	w := cacheDelete(ts, "/api/cache/maven/com.example:lib/1.0?repository=corp")
	if w.Code != http.StatusOK {
		t.Fatalf("repository: status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp CacheDeleteResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if !slices.Equal(resp.Deleted, []string{corpJar}) {
		t.Errorf("deleted = %v, want the repository's jar", resp.Deleted)
	}
	if got := cachedFiles(t, ts.db); len(got) != 0 {
		t.Errorf("still cached = %v, want nothing", got)
	}
}

func TestCacheDelete_RepositoryFileByName(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	seedCacheDeleteVersion(t, ts.db, false)
	corpJar := seedRepositoryArtifacts(t, ts.db)

	if w := cacheDelete(ts, "/api/cache/maven/com.example:lib/1.0?filename=lib-1.0.jar"); w.Code != http.StatusOK {
		t.Fatalf("default upstream: status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if got := cachedFiles(t, ts.db); !slices.Equal(got, []string{corpJar, "lib-1.0.jar.sha1"}) {
		t.Errorf("after deleting the default upstream's jar, still cached = %v, want corp's jar and the .sha1", got)
	}

	w := cacheDelete(ts, "/api/cache/maven/com.example:lib/1.0?filename=lib-1.0.jar&repository=corp")
	if w.Code != http.StatusOK {
		t.Fatalf("repository: status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var resp CacheDeleteResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if !slices.Equal(resp.Deleted, []string{corpJar}) {
		t.Errorf("deleted = %v, want corp's jar", resp.Deleted)
	}
	if got := cachedFiles(t, ts.db); !slices.Equal(got, []string{"lib-1.0.jar.sha1"}) {
		t.Errorf("still cached = %v, want only the default upstream's .sha1", got)
	}
}

func TestCacheDelete_RepositoryFileNeedsRepository(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	if err := ts.db.UpsertPackage(&database.Package{PURL: cacheTestPackage, Ecosystem: "maven", Name: "com.example:lib"}); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	if err := ts.db.UpsertVersion(&database.Version{PURL: cacheTestVersion, PackagePURL: cacheTestPackage}); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}
	corpJar := seedRepositoryArtifacts(t, ts.db)

	// Only corp has the jar: without its repository, neither its upstream
	// name nor the name it is cached under reaches it.

	for _, target := range []string{
		"/api/cache/maven/com.example:lib/1.0?filename=lib-1.0.jar",
		"/api/cache/maven/com.example:lib/1.0?filename=" + url.QueryEscape(corpJar),
		"/api/cache/maven/com.example:lib/1.0?filename=lib-1.0.jar&repository=other",
	} {
		if w := cacheDelete(ts, target); w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", target, w.Code)
		}
	}
	if got := cachedFiles(t, ts.db); !slices.Equal(got, []string{corpJar}) {
		t.Errorf("still cached = %v, want corp's jar", got)
	}
}

func TestVersionPage_GroupsNamedRepositoryFiles(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	seedCacheDeleteVersion(t, ts.db, false)
	corpJar := seedRepositoryArtifacts(t, ts.db)
	ts.server.cfg.CacheDelete = true

	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/package/maven/com.example:lib/1.0", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	defaultGroup := strings.Index(body, "Artifacts (2)")
	corpGroup := strings.Index(body, `Artifacts from repository <span class="font-mono">corp</span> (1)`)
	if defaultGroup < 0 || corpGroup < defaultGroup {
		t.Fatalf("page doesn't list the default upstream's files and then corp's in groups of their own")
	}
	if !strings.Contains(body, `data-repository="corp"`) || strings.Count(body, `data-label="Delete all cached files"`) != 2 {
		t.Errorf("each group needs its own delete-all button, corp's with its repository")
	}
	// Both jars are listed and deleted by their upstream name; the group's
	// data-repository tells them apart.
	if strings.Contains(body, corpJar) || strings.Count(body, `<div class="font-mono text-sm">lib-1.0.jar</div>`) != 2 ||
		strings.Count(body, `data-filename="lib-1.0.jar"`) != 2 {
		t.Errorf("repository file isn't listed and deleted by its upstream name")
	}
}

func TestArtifactGroups(t *testing.T) {
	cached := func(filename string) database.Artifact {
		return database.Artifact{Filename: filename, StoragePath: sql.NullString{String: "o/" + filename, Valid: true}, Source: database.SourceUpstream}
	}
	groups := artifactGroups([]database.Artifact{
		cached("_repo/zeta-0123456789abcdef/demo-1.0.0.crate"),
		cached("_repo/corp-0123456789abcdef/demo-1.0.0.crate"),
		// A file cached before corp was pointed at another upstream is
		// still corp's.
		cached("_repo/corp-fedcba9876543210/demo-1.0.0.crate"),
		{Filename: "demo-1.0.0.crate"},
		cached("demo-1.0.0.crate.metadata"),
	})
	var got []string
	for _, g := range groups {
		got = append(got, fmt.Sprintf("%q:%d browsable=%v deletable=%v", g.Repository, len(g.Artifacts), g.Browsable, g.Deletable))
	}
	want := []string{
		`"":2 browsable=false deletable=true`,
		`"corp":2 browsable=true deletable=true`,
		`"zeta":1 browsable=true deletable=true`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}
	if name := groups[1].Artifacts[0].UpstreamFilename; name != "demo-1.0.0.crate" {
		t.Errorf("upstream file name = %q, want demo-1.0.0.crate", name)
	}
}
