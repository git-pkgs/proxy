package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/enrichment"
	"github.com/git-pkgs/registries"
)

type stubEnricher struct {
	pkg *enrichment.PackageInfo
	ver *enrichment.VersionInfo
	err error
	// verErr, when set, is what version lookups alone fail with.
	verErr error
	// wait, when set, holds every lookup until it is closed or the lookup's
	// context is done.
	wait chan struct{}

	mu       sync.Mutex
	packages int
	versions int
}

func (e *stubEnricher) hold(ctx context.Context) {
	if e.wait == nil {
		return
	}
	select {
	case <-e.wait:
	case <-ctx.Done():
	}
}

func (e *stubEnricher) EnrichPackage(ctx context.Context, _, _ string) (*enrichment.PackageInfo, error) {
	e.mu.Lock()
	e.packages++
	e.mu.Unlock()
	e.hold(ctx)
	return e.pkg, e.err
}

func (e *stubEnricher) EnrichVersion(ctx context.Context, _, _, _ string) (*enrichment.VersionInfo, error) {
	e.mu.Lock()
	e.versions++
	e.mu.Unlock()
	e.hold(ctx)
	if e.verErr != nil {
		return nil, e.verErr
	}
	return e.ver, e.err
}

func (e *stubEnricher) counts() (packages, versions int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.packages, e.versions
}

// lookupServer is a test server holding left-pad 1.3.0 whose pages look
// packages up with stub.
func lookupServer(t *testing.T, stub *stubEnricher) *testServer {
	t.Helper()
	ts := newTestServer(t)
	t.Cleanup(func() {
		ts.server.background.Wait()
		ts.close()
	})
	if err := ts.db.UpsertPackage(&database.Package{PURL: "pkg:npm/left-pad", Ecosystem: "npm", Name: "left-pad"}); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	if err := ts.db.UpsertVersion(&database.Version{PURL: "pkg:npm/left-pad@1.3.0", PackagePURL: "pkg:npm/left-pad"}); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}
	ts.server.pageLookups = newPageLookups(context.Background(), stub)
	return ts
}

// view gets a page and waits for the lookups it started.
func view(t *testing.T, ts *testServer, path string) string {
	t.Helper()
	body := getPage(t, ts, path)
	ts.server.background.Wait()
	return body
}

func TestPackagePageStoresALookupForTheNextView(t *testing.T) {
	stub := &stubEnricher{pkg: &enrichment.PackageInfo{
		LatestVersion: "1.3.0", License: "WTFPL", Description: "String left pad",
		Homepage: "https://example.com/left-pad", Repository: "https://example.com/left-pad.git",
	}}
	ts := lookupServer(t, stub)

	view(t, ts, "/ui/package/npm/left-pad")
	stored, err := ts.db.GetPackageByPURL("pkg:npm/left-pad")
	if err != nil || stored.License.String != "WTFPL" || !stored.EnrichedAt.Valid {
		t.Fatalf("stored package = %+v, %v; want the looked up license and enriched_at", stored, err)
	}

	body := view(t, ts, "/ui/package/npm/left-pad")
	for _, want := range []string{"WTFPL", "String left pad", "https://example.com/left-pad.git", "Latest Version"} {
		if !strings.Contains(body, want) {
			t.Errorf("second view is missing %q", want)
		}
	}
	if packages, _ := stub.counts(); packages != 1 {
		t.Errorf("package looked up %d times over two views, want 1", packages)
	}
}

// A view renders what is stored while the registry has yet to answer, and a
// second view starts no second lookup of the same package.
func TestPackagePageDoesNotWaitForTheLookup(t *testing.T) {
	stub := &stubEnricher{pkg: &enrichment.PackageInfo{License: "WTFPL"}, wait: make(chan struct{})}
	ts := lookupServer(t, stub)

	if body := getPage(t, ts, "/ui/package/npm/left-pad"); strings.Contains(body, "WTFPL") {
		t.Error("first view shows a license the registry has not returned yet")
	}
	getPage(t, ts, "/ui/package/npm/left-pad")
	close(stub.wait)
	ts.server.background.Wait()

	if packages, _ := stub.counts(); packages != 1 {
		t.Errorf("package looked up %d times while the first lookup ran, want 1", packages)
	}
	if body := getPage(t, ts, "/ui/package/npm/left-pad"); !strings.Contains(body, "WTFPL") {
		t.Error("view after the lookup is missing the license")
	}
}

func TestVersionPageStoresALookupForTheNextView(t *testing.T) {
	stub := &stubEnricher{
		pkg: &enrichment.PackageInfo{LatestVersion: "1.4.0"},
		ver: &enrichment.VersionInfo{License: "WTFPL", Yanked: true},
	}
	ts := lookupServer(t, stub)

	view(t, ts, "/ui/package/npm/left-pad/1.3.0")
	body := view(t, ts, "/ui/package/npm/left-pad/1.3.0")
	for _, want := range []string{"WTFPL", "yanked"} {
		if !strings.Contains(body, want) {
			t.Errorf("second view is missing %q", want)
		}
	}
	if packages, versions := stub.counts(); packages != 1 || versions != 1 {
		t.Errorf("looked up package %d and version %d times over two views, want 1 each", packages, versions)
	}
}

// Cooldown reads the stored publish time, so the public registry's is not
// stored for a version that may have come from another upstream.
func TestVersionLookupStoresNoPublishTime(t *testing.T) {
	published := time.Date(2018, 4, 9, 12, 0, 0, 0, time.UTC)
	ts := lookupServer(t, &stubEnricher{ver: &enrichment.VersionInfo{License: "WTFPL", PublishedAt: published}})

	view(t, ts, "/ui/package/npm/left-pad/1.3.0")
	stored, err := ts.db.GetVersionByPURL("pkg:npm/left-pad@1.3.0")
	if err != nil || stored.PublishedAt.Valid || stored.License.String != "WTFPL" {
		t.Errorf("stored version = %+v, %v; want the license and no published_at", stored, err)
	}
}

func TestVersionTheRegistryLacksIsLookedUpOnce(t *testing.T) {
	stub := &stubEnricher{verErr: &registries.NotFoundError{Ecosystem: "npm", Name: "left-pad", Version: "1.3.0"}}
	ts := lookupServer(t, stub)

	view(t, ts, "/ui/package/npm/left-pad/1.3.0")
	view(t, ts, "/ui/package/npm/left-pad/1.3.0")
	stored, err := ts.db.GetVersionByPURL("pkg:npm/left-pad@1.3.0")
	if err != nil || !stored.EnrichedAt.Valid {
		t.Errorf("stored version = %+v, %v; want enriched_at set", stored, err)
	}
	if _, versions := stub.counts(); versions != 1 {
		t.Errorf("version looked up %d times over two views, want 1", versions)
	}
}

func TestPackageLookupKeepsRegistryURL(t *testing.T) {
	ts := lookupServer(t, &stubEnricher{pkg: &enrichment.PackageInfo{License: "WTFPL"}})
	if err := ts.db.UpsertPackage(&database.Package{
		PURL: "pkg:npm/left-pad", Ecosystem: "npm", Name: "left-pad",
		RegistryURL: sql.NullString{String: "https://registry.example/left-pad", Valid: true},
	}); err != nil {
		t.Fatal(err)
	}

	view(t, ts, "/ui/package/npm/left-pad")
	stored, err := ts.db.GetPackageByPURL("pkg:npm/left-pad")
	if err != nil || stored.RegistryURL.String != "https://registry.example/left-pad" || stored.License.String != "WTFPL" {
		t.Errorf("stored package = %+v, %v; want the registry URL kept beside the license", stored, err)
	}
}

func TestPackageTheRegistryLacksIsLookedUpOnce(t *testing.T) {
	stub := &stubEnricher{}
	ts := lookupServer(t, stub)

	view(t, ts, "/ui/package/npm/left-pad")
	view(t, ts, "/ui/package/npm/left-pad")
	if packages, _ := stub.counts(); packages != 1 {
		t.Errorf("looked up %d times over two views, want 1", packages)
	}
}

func TestFailedPackageLookupIsNotStoredOrRepeatedAtOnce(t *testing.T) {
	stub := &stubEnricher{err: errors.New("registry unreachable")}
	ts := lookupServer(t, stub)

	view(t, ts, "/ui/package/npm/left-pad")
	view(t, ts, "/ui/package/npm/left-pad")
	stored, err := ts.db.GetPackageByPURL("pkg:npm/left-pad")
	if err != nil || stored.EnrichedAt.Valid {
		t.Errorf("stored package = %+v, %v; want no enriched_at after a failed lookup", stored, err)
	}
	if packages, _ := stub.counts(); packages != 1 {
		t.Errorf("looked up %d times over two views, want 1 until the retry interval passes", packages)
	}

	ts.server.pageLookups.mu.Lock()
	ts.server.pageLookups.held["pkg:npm/left-pad"] = time.Now().Add(-time.Second)
	ts.server.pageLookups.mu.Unlock()
	view(t, ts, "/ui/package/npm/left-pad")
	if packages, _ := stub.counts(); packages != 2 {
		t.Errorf("looked up %d times once the retry interval passed, want 2", packages)
	}
}

// A lookup that ran out of time returns nothing and no error, which is not
// the registry having nothing.
func TestLookupCutShortIsNotStored(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ts := lookupServer(t, &stubEnricher{})
	ts.server.pageLookups.ctx = ctx

	view(t, ts, "/ui/package/npm/left-pad/1.3.0")
	pkg, err := ts.db.GetPackageByPURL("pkg:npm/left-pad")
	if err != nil || pkg.EnrichedAt.Valid {
		t.Errorf("stored package = %+v, %v; want no enriched_at", pkg, err)
	}
	ver, err := ts.db.GetVersionByPURL("pkg:npm/left-pad@1.3.0")
	if err != nil || ver.EnrichedAt.Valid {
		t.Errorf("stored version = %+v, %v; want no enriched_at", ver, err)
	}
}

func TestPackagePageRepeatsAnOldLookup(t *testing.T) {
	ts := lookupServer(t, &stubEnricher{pkg: &enrichment.PackageInfo{LatestVersion: "1.3.0"}})
	old := sql.NullTime{Time: time.Now().Add(-2 * pageLookupMaxAge), Valid: true}
	if err := ts.db.UpsertPackage(&database.Package{
		PURL: "pkg:npm/left-pad", Ecosystem: "npm", Name: "left-pad",
		LatestVersion: sql.NullString{String: "1.2.0", Valid: true}, EnrichedAt: old,
	}); err != nil {
		t.Fatal(err)
	}

	view(t, ts, "/ui/package/npm/left-pad")
	stored, err := ts.db.GetPackageByPURL("pkg:npm/left-pad")
	if err != nil || stored.LatestVersion.String != "1.3.0" {
		t.Errorf("stored package = %+v, %v; want the latest version looked up again", stored, err)
	}
}

// deb and rpm packages are described by repository indexes, so their pages
// ask no registry about them.
func TestOSPackagePagesStartNoRegistryLookup(t *testing.T) {
	stub := &stubEnricher{}
	ts := lookupServer(t, stub)
	for _, ecosystem := range []string{"deb", "rpm"} {
		purl := "pkg:" + ecosystem + "/bash"
		if err := ts.db.UpsertPackage(&database.Package{PURL: purl, Ecosystem: ecosystem, Name: "bash"}); err != nil {
			t.Fatal(err)
		}
		if err := ts.db.UpsertVersion(&database.Version{PURL: purl + "@5.3", PackagePURL: purl}); err != nil {
			t.Fatal(err)
		}
		view(t, ts, "/ui/package/"+ecosystem+"/bash")
		view(t, ts, "/ui/package/"+ecosystem+"/bash/5.3")
	}
	if packages, versions := stub.counts(); packages != 0 || versions != 0 {
		t.Errorf("registry asked for %d packages and %d versions, want none", packages, versions)
	}
}

func TestPageLookupsPastTheLimitStartNone(t *testing.T) {
	stub := &stubEnricher{wait: make(chan struct{})}
	ts := lookupServer(t, stub)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		if err := ts.db.UpsertPackage(&database.Package{PURL: "pkg:npm/" + name, Ecosystem: "npm", Name: name}); err != nil {
			t.Fatal(err)
		}
		getPage(t, ts, "/ui/package/npm/"+name)
	}
	close(stub.wait)
	ts.server.background.Wait()

	if packages, _ := stub.counts(); packages != pageLookupConcurrency {
		t.Errorf("%d lookups started for five packages viewed at once, want %d", packages, pageLookupConcurrency)
	}
}

func TestOutdatedBadgeOnlyOnVersionsBelowTheLatest(t *testing.T) {
	for _, tt := range []struct {
		name, latest string
		want         bool
	}{
		{"below", "1.4.0", true},
		{"equal", "1.3.0", false},
		{"above", "1.2.0", false},
		{"latest is a prerelease of it", "1.3.0-beta.1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts := lookupServer(t, &stubEnricher{pkg: &enrichment.PackageInfo{LatestVersion: tt.latest}})
			if err := ts.db.UpsertArtifact(&database.Artifact{
				VersionPURL: "pkg:npm/left-pad@1.3.0",
				Filename:    "left-pad-1.3.0.tgz",
				UpstreamURL: "https://registry.npmjs.org/left-pad/-/left-pad-1.3.0.tgz",
				StoragePath: sql.NullString{String: "npm/left-pad-1.3.0.tgz", Valid: true},
				FetchedAt:   sql.NullTime{Time: time.Now(), Valid: true},
			}); err != nil {
				t.Fatal(err)
			}
			view(t, ts, "/ui/package/npm/left-pad")

			for _, path := range []string{"/ui/package/npm/left-pad/1.3.0", "/ui/"} {
				body := view(t, ts, path)
				if !strings.Contains(body, "left-pad") {
					t.Fatalf("%s doesn't show left-pad", path)
				}
				if got := strings.Contains(body, ">outdated<"); got != tt.want {
					t.Errorf("%s with latest %s: outdated badge = %v, want %v", path, tt.latest, got, tt.want)
				}
			}
		})
	}
}
