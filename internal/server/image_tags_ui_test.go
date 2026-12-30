package server

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

// The page of a container image lists its tags, most recently seen first,
// with the digest each one points at.
func TestPackageShowPageListsImageTags(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()

	pkg := &database.Package{PURL: "pkg:oci/pihole/pihole", Ecosystem: "oci", Name: "pihole/pihole"}
	if err := ts.db.UpsertPackage(pkg); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	const layer = "sha256:7373c5bccb12b43ec422ccd65b3cc9b55ee6e86ad3cee28189322c6419a72b02"
	if err := ts.db.UpsertVersion(&database.Version{PURL: pkg.PURL + "@" + layer, PackagePURL: pkg.PURL}); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}
	const newDigest = "sha256:66c798d79a95c2691f280329c3611dba1746117c61c9f331907ca35a06a52778"
	const oldDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	now := time.Now()
	for tag, at := range map[string]struct {
		digest string
		seen   time.Time
	}{
		"2026.10.0": {oldDigest, now.Add(-48 * time.Hour)},
		"2026.11.0": {newDigest, now.Add(-time.Minute)},
		"latest":    {newDigest, now},
	} {
		if err := ts.db.RecordImageTag(pkg.PURL, tag, at.digest, at.seen); err != nil {
			t.Fatalf("RecordImageTag: %v", err)
		}
	}

	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/package/oci/pihole/pihole", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, ">Tags<") {
		t.Error("page has no Tags section")
	}
	latest, current, older := strings.Index(body, ">latest<"), strings.Index(body, ">2026.11.0<"), strings.Index(body, ">2026.10.0<")
	if latest < 0 || current < 0 || older < 0 || latest > current || current > older {
		t.Errorf("tags at %d, %d, %d; want latest, 2026.11.0, 2026.10.0 in that order", latest, current, older)
	}
	if !strings.Contains(body, newDigest) || !strings.Contains(body, oldDigest) {
		t.Error("page does not show the digests the tags point at")
	}
}

// Packages of other ecosystems have no tags section.
func TestPackageShowPageHasNoTagsOutsideOCI(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	pkg := &database.Package{PURL: "pkg:npm/no-tags", Ecosystem: "npm", Name: "no-tags"}
	if err := ts.db.UpsertPackage(pkg); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/package/npm/no-tags", nil))
	if strings.Contains(w.Body.String(), "Tags (") {
		t.Error("npm package page has a Tags section")
	}
}

// The page of an image's blob names the tags whose image contains it.
func TestVersionShowPageListsImageTagsContainingTheBlob(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()

	pkg := &database.Package{PURL: "pkg:oci/pihole/pihole", Ecosystem: "oci", Name: "pihole/pihole"}
	if err := ts.db.UpsertPackage(pkg); err != nil {
		t.Fatalf("UpsertPackage: %v", err)
	}
	const layer = "sha256:7373c5bccb12b43ec422ccd65b3cc9b55ee6e86ad3cee28189322c6419a72b02"
	if err := ts.db.UpsertVersion(&database.Version{PURL: pkg.PURL + "@" + layer, PackagePURL: pkg.PURL}); err != nil {
		t.Fatalf("UpsertVersion: %v", err)
	}
	const image = "sha256:66c798d79a95c2691f280329c3611dba1746117c61c9f331907ca35a06a52778"
	if err := ts.db.RecordImageManifest(database.ImageManifest{PackagePURL: pkg.PURL, Digest: image, Refs: []string{layer}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for tag, digest := range map[string]string{"latest": image, "2026.11.0": image, "2026.10.0": "sha256:other"} {
		if err := ts.db.RecordImageTag(pkg.PURL, tag, digest, now); err != nil {
			t.Fatal(err)
		}
	}

	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/package/oci/pihole/pihole/"+layer, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "Tags:") || !strings.Contains(body, ">latest<") || !strings.Contains(body, ">2026.11.0<") {
		t.Error("version page does not name the tags containing the blob")
	}
	if strings.Contains(body, ">2026.10.0<") {
		t.Error("version page names a tag whose image lacks the blob")
	}
}

// The tags searched for a blob are not cut to the ones the image's page
// lists, so a blob of an old tag still names it.
func TestVersionShowPageSearchesPastTheListedTags(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()

	pkg := &database.Package{PURL: "pkg:oci/team/app", Ecosystem: "oci", Name: "team/app"}
	if err := ts.db.UpsertPackage(pkg); err != nil {
		t.Fatal(err)
	}
	const layer = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	if err := ts.db.UpsertVersion(&database.Version{PURL: pkg.PURL + "@" + layer, PackagePURL: pkg.PURL}); err != nil {
		t.Fatal(err)
	}
	if err := ts.db.RecordImageManifest(database.ImageManifest{PackagePURL: pkg.PURL, Digest: "sha256:old", Refs: []string{layer}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := ts.db.RecordImageTag(pkg.PURL, "oldest", "sha256:old", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i := range maxImageTagsShown + 1 {
		if err := ts.db.RecordImageTag(pkg.PURL, fmt.Sprintf("v%d", i), "sha256:new", now); err != nil {
			t.Fatal(err)
		}
	}

	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/package/oci/team/app/"+layer, nil))
	if !strings.Contains(w.Body.String(), ">oldest<") {
		t.Errorf("status %d: version page does not name the oldest tag", w.Code)
	}
}

// A pulled image is one row of the dashboard's recently cached list, shown
// by its tag with the size of all its blobs, and other packages keep a row
// per version.
func TestDashboardRecentlyCachedCollapsesImageBlobs(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()

	now := time.Now()
	cache := func(pkg *database.Package, version string, size int64, at time.Time) {
		t.Helper()
		if err := ts.db.UpsertPackage(pkg); err != nil {
			t.Fatalf("UpsertPackage: %v", err)
		}
		versionPURL := pkg.PURL + "@" + version
		if err := ts.db.UpsertVersion(&database.Version{PURL: versionPURL, PackagePURL: pkg.PURL}); err != nil {
			t.Fatalf("UpsertVersion: %v", err)
		}
		if err := ts.db.UpsertArtifact(&database.Artifact{
			VersionPURL: versionPURL, Filename: version, UpstreamURL: "https://example.com/" + version,
			StoragePath: sql.NullString{String: "/cache/" + version, Valid: true},
			Size:        sql.NullInt64{Int64: size, Valid: true},
			FetchedAt:   sql.NullTime{Time: at, Valid: true},
		}); err != nil {
			t.Fatalf("UpsertArtifact: %v", err)
		}
	}

	image := &database.Package{PURL: "pkg:oci/kafbat/kafka-ui", Ecosystem: "oci", Name: "kafbat/kafka-ui"}
	for i := range 12 {
		digest := fmt.Sprintf("sha256:%064d", i)
		cache(image, digest, 1024*1024, now.Add(-time.Duration(i)*time.Second))
	}
	if err := ts.db.RecordImageTag(image.PURL, "v1.3.0", fmt.Sprintf("sha256:%064d", 0), now); err != nil {
		t.Fatalf("RecordImageTag: %v", err)
	}
	untagged := &database.Package{PURL: "pkg:oci/by/digest", Ecosystem: "oci", Name: "by/digest"}
	cache(untagged, fmt.Sprintf("sha256:%064d", 99), 10, now.Add(-time.Hour))
	rpm := &database.Package{PURL: "pkg:rpm/libcurl", Ecosystem: "rpm", Name: "libcurl"}
	cache(rpm, "8.0.1", 10, now.Add(-2*time.Hour))
	cache(rpm, "8.0.2", 10, now.Add(-3*time.Hour))

	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	_, recent, found := strings.Cut(w.Body.String(), "Recently Cached")
	if !found {
		t.Fatal("dashboard has no Recently Cached panel")
	}
	if n := strings.Count(recent, ">kafbat/kafka-ui<"); n != 1 {
		t.Errorf("image listed %d times, want once", n)
	}
	for _, want := range []string{">:v1.3.0<", ">12.0 MiB<", ">by/digest<", ">@8.0.1<", ">@8.0.2<"} {
		if !strings.Contains(recent, want) {
			t.Errorf("recently cached panel lacks %q", want)
		}
	}
	if strings.Contains(recent, "sha256:") {
		t.Error("recently cached panel shows a blob digest")
	}
	image1, digestOnly, rpm1 := strings.Index(recent, ">kafbat/kafka-ui<"), strings.Index(recent, ">by/digest<"), strings.Index(recent, ">@8.0.1<")
	if image1 > digestOnly || digestOnly > rpm1 {
		t.Errorf("rows at %d, %d, %d; want newest first", image1, digestOnly, rpm1)
	}
}
