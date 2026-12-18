package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/denylist"
	"github.com/git-pkgs/registries/fetch"
)

func exemptions(t *testing.T, purls ...string) *denylist.Policy {
	t.Helper()
	entries := make([]denylist.Entry, len(purls))
	for i, p := range purls {
		entries[i] = denylist.Entry{PURL: p}
	}
	policy, err := denylist.NewExemptions(entries)
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

// TestCooldownExemptReplaceRefiltersCachedMetadata checks that replacing
// cooldown.exempt applies to metadata already cached and rewritten, through
// the proxy and through a cooldown view made of it before the replacement.
func TestCooldownExemptReplaceRefiltersCachedMetadata(t *testing.T) {
	recent := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	old := time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"demo","dist-tags":{"latest":"2.0.0"},"versions":{` +
			`"1.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-1.0.0.tgz"}},` +
			`"2.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-2.0.0.tgz"}}},` +
			`"time":{"1.0.0":"` + old + `","2.0.0":"` + recent + `"}}`))
	}))
	defer upstream.Close()

	proxy, _, _, _ := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.SetMetadataRewriteCacheSize(1 << 20)
	proxy.Cooldown = &cooldown.Config{Default: "7d"}
	proxy.CooldownExempt = new(denylist.Policy)
	view := proxy.WithCooldown(&cooldown.Config{Default: "3d"}, 72*time.Hour, func(string) time.Duration { return 72 * time.Hour })

	for name, p := range map[string]*Proxy{"proxy": proxy, "view": view} {
		t.Run(name, func(t *testing.T) {
			proxy.CooldownExempt.Replace(nil)
			handler := NewNPMHandler(p, "http://proxy.example", upstream.URL).Routes()
			get := func() string {
				t.Helper()
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/demo", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
				return rec.Body.String()
			}

			if before := get(); strings.Contains(before, "demo-2.0.0.tgz") {
				t.Fatalf("2.0.0 served inside cooldown: %s", before)
			}
			proxy.CooldownExempt.Replace(exemptions(t, "pkg:npm/demo@2.0.0"))
			if exempt := get(); !strings.Contains(exempt, "demo-2.0.0.tgz") || !strings.Contains(exempt, `"latest":"2.0.0"`) {
				t.Fatalf("exempt 2.0.0 not served: %s", exempt)
			}
			proxy.CooldownExempt.Replace(nil)
			if after := get(); strings.Contains(after, "demo-2.0.0.tgz") {
				t.Fatalf("2.0.0 still served after the exemption was dropped: %s", after)
			}
		})
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Errorf("upstream calls = %d, want 1: cached metadata should be filtered again, not fetched", got)
	}
}

// TestNPMDownloadOfExemptVersion checks that a tarball of an exempt version
// inside the cooldown window is served, without its publish time being read.
func TestNPMDownloadOfExemptVersion(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("metadata fetched for an exempt version")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstream.Close()

	proxy, db, store, _ := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	proxy.Cooldown = &cooldown.Config{Default: "7d"}
	proxy.CooldownExempt = exemptions(t, "pkg:npm/leftpad@2.0.0")
	seedPackage(t, db, store, "npm", "leftpad", "2.0.0", "leftpad-2.0.0.tgz", "tarball data")

	srv := httptest.NewServer(NewNPMHandler(proxy, "http://proxy.test", upstream.URL).Routes())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/leftpad/-/leftpad-2.0.0.tgz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func TestReleaseAllowedExempt(t *testing.T) {
	p := &Proxy{
		Cooldown:       &cooldown.Config{Default: "7d"},
		CooldownExempt: exemptions(t, "pkg:pypi/requests@2.32.4"),
		Denylist:       mustDenylist(t, "pkg:pypi/requests@2.32.4"),
	}
	fresh := time.Now().Add(-time.Hour)
	if p.ReleaseAllowed("pypi", "requests", "2.32.3", fresh) {
		t.Error("fresh 2.32.3 allowed")
	}
	if p.ReleaseAllowed("pypi", "requests", "2.32.4", fresh) {
		t.Error("exempt but denied 2.32.4 allowed: the denylist must win")
	}
	p.Denylist = nil
	if !p.ReleaseAllowed("pypi", "requests", "2.32.4", fresh) || !p.ReleaseAllowed("pypi", "requests", "2.32.4", time.Time{}) {
		t.Error("exempt 2.32.4 withheld")
	}
}

func mustDenylist(t *testing.T, purls ...string) *denylist.Policy {
	t.Helper()
	entries := make([]denylist.Entry, len(purls))
	for i, p := range purls {
		entries[i] = denylist.Entry{PURL: p}
	}
	policy, err := denylist.New(entries)
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

// Swift registry names have no canonical PURL. ReleaseAllowed finds their
// exemptions under the PURL the Swift handler checks, as downloads do.
func TestReleaseAllowedExemptSwift(t *testing.T) {
	p := &Proxy{
		Cooldown:       &cooldown.Config{Default: "7d"},
		CooldownExempt: exemptions(t, "pkg:swift/apple/swift-nio@2.65.0"),
	}
	fresh := time.Now().Add(-time.Hour)
	if !p.ReleaseAllowed("swift", "apple/swift-nio", "2.65.0", fresh) {
		t.Error("exempt apple/swift-nio 2.65.0 withheld")
	}
	if p.ReleaseAllowed("swift", "apple/swift-nio", "2.66.0", fresh) {
		t.Error("fresh apple/swift-nio 2.66.0 allowed")
	}
}

// An exemption lifts cooldown only. A version the denylist names stays
// withheld by cooldown too, also on paths that don't check the denylist,
// such as a Helm chart download or a Swift manifest.
func TestExemptionSkipsDenylistedVersions(t *testing.T) {
	p := &Proxy{
		Cooldown:       &cooldown.Config{Default: "7d"},
		CooldownExempt: exemptions(t, "pkg:helm/demo@2.0.0", "pkg:helm/demo@2.1.0", "pkg:swift/apple/swift-nio@2.65.0"),
		Denylist:       mustDenylist(t, "pkg:helm/demo@2.0.0", "pkg:swift/apple/swift-nio@2.65.0"),
	}
	if p.cooldownExempt(helmMetadataEcosystem, "demo", "2.0.0") {
		t.Error("denylisted demo 2.0.0 exempt")
	}
	if !p.cooldownExempt(helmMetadataEcosystem, "demo", "2.1.0") {
		t.Error("demo 2.1.0 not exempt")
	}
	if exempt := p.cooldownExemption(helmMetadataEcosystem); exempt("demo", "2.0.0") || !exempt("demo", "2.1.0") {
		t.Error("metadata filter's exemption ignores the denylist")
	}
	if p.cooldownExemptPURL(swiftPolicyPURL("apple", "swift-nio", "2.65.0")) {
		t.Error("denylisted swift-nio 2.65.0 exempt")
	}
	// A reload of the denylist alone takes effect.
	p.Denylist = new(denylist.Policy)
	if !p.cooldownExempt(helmMetadataEcosystem, "demo", "2.0.0") {
		t.Error("demo 2.0.0 not exempt once the denylist no longer names it")
	}
}

// An exempt NuGet download is served without reading its registration, as
// in the other ecosystems, so it doesn't fail when upstream metadata does.
func TestNuGetDownloadOfExemptVersion(t *testing.T) {
	p, _, _, fetcher := setupTestProxy(t)
	p.Cooldown = &cooldown.Config{Default: "14d"}
	p.CooldownExempt = exemptions(t, "pkg:nuget/TestPkg@2.0.0")
	fetcher.artifact = &fetch.Artifact{Body: io.NopCloser(strings.NewReader("package")), ContentType: "application/octet-stream"}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	h := NewNuGetHandlerWithUpstreams(p, "http://proxy.test", upstream.URL, upstream.URL)
	nugetGet(t, h.Routes(), "/v3-flatcontainer/testpkg/2.0.0/testpkg.2.0.0.nupkg", http.StatusOK)
	nugetGet(t, h.Routes(), "/v3-flatcontainer/testpkg/2.0.1/testpkg.2.0.1.nupkg", http.StatusBadGateway)
}

// A reload between two revalidations of a filtered repodata.json gets the
// client the copy filtered by the new entries, not 304 for the old one:
// first an exemption, then a denylist entry that takes it away again.
func TestCondaRepodataRevalidationFollowsReload(t *testing.T) {
	_, proxy, _, routes := condaCacheSetup(t)
	proxy.CooldownExempt = new(denylist.Policy)
	proxy.Denylist = new(denylist.Policy)
	assertCondaFiltered(t, getWith(t, routes, condaRepodataPath, nil))
	etag := getWith(t, routes, condaRepodataPath, nil).Header().Get("ETag")
	if w := getWith(t, routes, condaRepodataPath, http.Header{"If-None-Match": {etag}}); w.Code != http.StatusNotModified {
		t.Fatalf("revalidation before the reload: status %d, want 304", w.Code)
	}

	proxy.CooldownExempt.Replace(exemptions(t, "pkg:conda/new@2.0.0"))
	w := getWith(t, routes, condaRepodataPath, http.Header{"If-None-Match": {etag}})
	if got := condaPackages(t, w); !slices.Contains(got, "new-2.0.0-0.tar.bz2") {
		t.Fatalf("after the exemption: packages %v, want new-2.0.0-0.tar.bz2 included", got)
	}
	etag = getWith(t, routes, condaRepodataPath, nil).Header().Get("ETag")
	if w := getWith(t, routes, condaRepodataPath, http.Header{"If-None-Match": {etag}}); w.Code != http.StatusNotModified {
		t.Fatalf("revalidation after the exemption: status %d, want 304", w.Code)
	}

	proxy.Denylist.Replace(mustDenylist(t, "pkg:conda/new@2.0.0"))
	assertCondaFiltered(t, getWith(t, routes, condaRepodataPath, http.Header{"If-None-Match": {etag}}))
}
