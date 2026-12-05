package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/registries/fetch"
)

// The tests in this file check cooldown.unknown_publish_time: by default a
// version whose publish time the upstream doesn't give is let through, and
// with hold it is treated as in cooldown, in the metadata and on download,
// unless the package is exempt.

// unknownTimeCase is a cooldown policy and whether versions without a time
// are held, with what the version without a time should get.
type unknownTimeCase struct {
	name   string
	policy CooldownPolicy
	hold   bool
	// listed is whether the metadata lists the version without a time.
	listed bool
	// status is what a download of it gets.
	status int
}

func unknownTimeCases(packagePURL string, refused int) []unknownTimeCase {
	exempt := &cooldown.Config{Default: "7d", Packages: map[string]string{packagePURL: "0"}}
	return []unknownTimeCase{
		{"default lets it through", &cooldown.Config{Default: "7d"}, false, true, http.StatusOK},
		{"hold refuses it", &cooldown.Config{Default: "7d"}, true, false, refused},
		{"hold leaves an exempt package alone", exempt, true, true, http.StatusOK},
	}
}

// newUnknownTimeNPMRegistry serves widget with 1.0.0, published long ago,
// and 1.1.0, which has no entry in the packument's time map. Without times,
// the packument has no time map at all.
func newUnknownTimeNPMRegistry(t *testing.T, times bool) *httptest.Server {
	t.Helper()
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry/widget":
			timeMap := ""
			if times {
				timeMap = fmt.Sprintf(`"time":{"created":%[1]q,"modified":%[1]q,"1.0.0":%[1]q},`, uploaded(30*24*time.Hour))
			}
			version := func(v string) string {
				return fmt.Sprintf(`%q:{"name":"widget","version":%[1]q,"dist":{"tarball":"%s/registry/widget/-/widget-%[1]s.tgz"}}`, v, upstream.URL)
			}
			w.Header().Set(headerContentType, contentTypeJSON)
			_, _ = fmt.Fprintf(w, `{"name":"widget","dist-tags":{"latest":"1.1.0"},%s"versions":{%s,%s}}`,
				timeMap, version("1.0.0"), version("1.1.0"))
		case "/registry/widget/-/widget-1.0.0.tgz", "/registry/widget/-/widget-1.1.0.tgz":
			_, _ = io.WriteString(w, "tarball bytes")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

func TestNPMUnknownPublishTime(t *testing.T) {
	for _, times := range []bool{true, false} {
		for _, tc := range unknownTimeCases("pkg:npm/widget", http.StatusNotFound) {
			t.Run(fmt.Sprintf("time map %t/%s", times, tc.name), func(t *testing.T) {
				upstream := newUnknownTimeNPMRegistry(t, times)
				p, db, _, _ := setupTestProxy(t)
				p.Cooldown = tc.policy
				p.HoldUnknownPublishTime = tc.hold
				p.HTTPClient = upstream.Client()
				fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
				p.Fetcher = fetcher
				t.Cleanup(func() { _ = fetcher.Close() })
				routes := http.StripPrefix("/npm", NewNPMHandler(p, "http://proxy.test", upstream.URL+"/registry").Routes())

				metadata := serveGet(t, routes, "/npm/widget")
				wantStatus(t, metadata, http.StatusOK, "")
				if got := npmVersionTarball(metadata.Body.Bytes(), "1.1.0") != ""; got != tc.listed {
					t.Errorf("packument lists 1.1.0: %t, want %t\n%s", got, tc.listed, metadata.Body)
				}
				// Only 1.0.0 has a time, so without a time map it is held too.
				if got, want := npmVersionTarball(metadata.Body.Bytes(), testVersion100) != "", times || tc.listed; got != want {
					t.Errorf("packument lists 1.0.0: %t, want %t\n%s", got, want, metadata.Body)
				}

				wantStatus(t, serveGet(t, routes, "/npm/widget/-/widget-1.1.0.tgz"), tc.status, "")
				wantNoStoredTime(t, db, "pkg:npm/widget@1.1.0")
			})
		}
	}
}

// newUnknownTimePyPIHandler serves newpkg's simple page with files of 1.0.0,
// uploaded long ago, 1.1.0, whose file has no upload time in the JSON API,
// and newpkg.bin, whose name gives no version. Without a JSON API, the upstream answers it with 404.
func newUnknownTimePyPIHandler(t *testing.T, tc unknownTimeCase, jsonAPI bool) http.Handler {
	t.Helper()
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/simple/newpkg/":
			w.Header().Set(headerContentType, "text/html")
			_, _ = fmt.Fprintf(w, `<html><body>
<a href="%[1]s/packages/ab/cd/ef/newpkg-1.0.0.tar.gz">newpkg-1.0.0.tar.gz</a>
<a href="%[1]s/packages/ab/cd/ef/newpkg-1.1.0.tar.gz">newpkg-1.1.0.tar.gz</a>
<a href="%[1]s/packages/ab/cd/ef/newpkg.bin">newpkg.bin</a>
</body></html>`, upstream.URL)
		case "/pypi/newpkg/json":
			if !jsonAPI {
				http.NotFound(w, r)
				return
			}
			w.Header().Set(headerContentType, contentTypeJSON)
			_, _ = fmt.Fprintf(w, `{"info":{"name":"newpkg"},"releases":{"1.0.0":[{"filename":"newpkg-1.0.0.tar.gz","upload_time_iso_8601":%q}],"1.1.0":[{"filename":"newpkg-1.1.0.tar.gz"}]}}`,
				uploaded(30*24*time.Hour))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	proxy, _, _, fetcher := setupTestProxy(t)
	proxy.HTTPClient = upstream.Client()
	proxy.Cooldown = tc.policy
	proxy.HoldUnknownPublishTime = tc.hold
	fetcher.artifact = &fetch.Artifact{Body: io.NopCloser(strings.NewReader("sdist")), ContentType: "application/octet-stream"}
	return (&PyPIHandler{proxy: proxy, upstreamURL: upstream.URL, downloadURL: upstream.URL, proxyURL: "http://localhost"}).Routes()
}

func TestPyPIUnknownPublishTime(t *testing.T) {
	for _, tc := range unknownTimeCases("pkg:pypi/newpkg", http.StatusNotFound) {
		t.Run(tc.name, func(t *testing.T) {
			h := newUnknownTimePyPIHandler(t, tc, true)

			page := serveGet(t, h, "/simple/newpkg/")
			wantStatus(t, page, http.StatusOK, "")
			if got := strings.Contains(page.Body.String(), "newpkg-1.1.0.tar.gz"); got != tc.listed {
				t.Errorf("simple page lists 1.1.0: %t, want %t\n%s", got, tc.listed, page.Body)
			}
			if !strings.Contains(page.Body.String(), "newpkg-1.0.0.tar.gz") {
				t.Errorf("simple page lost 1.0.0, which has a time:\n%s", page.Body)
			}
			// A file whose name gives no version has no time either.
			if got := strings.Contains(page.Body.String(), "newpkg.bin"); got != tc.listed {
				t.Errorf("simple page lists newpkg.bin: %t, want %t\n%s", got, tc.listed, page.Body)
			}
			doc := serveGet(t, h, "/pypi/newpkg/json")
			wantStatus(t, doc, http.StatusOK, "")
			if got := strings.Contains(doc.Body.String(), "newpkg-1.1.0.tar.gz"); got != tc.listed {
				t.Errorf("JSON API lists 1.1.0: %t, want %t\n%s", got, tc.listed, doc.Body)
			}

			wantStatus(t, serveGet(t, h, "/packages/packages/ab/cd/ef/newpkg-1.1.0.tar.gz"), tc.status, "")
			wantStatus(t, serveGet(t, h, "/packages/packages/ab/cd/ef/newpkg-1.0.0.tar.gz"), http.StatusOK, "")
		})
	}
}

// TestPyPIUnknownPublishTimeWithoutJSONAPI checks an upstream without the
// JSON API, which has no times for any version: by default the package is
// served unfiltered, and with hold none of its files is.
func TestPyPIUnknownPublishTimeWithoutJSONAPI(t *testing.T) {
	for _, tc := range unknownTimeCases("pkg:pypi/newpkg", http.StatusNotFound) {
		t.Run(tc.name, func(t *testing.T) {
			h := newUnknownTimePyPIHandler(t, tc, false)

			page := serveGet(t, h, "/simple/newpkg/")
			wantStatus(t, page, http.StatusOK, "")
			for _, file := range []string{"newpkg-1.0.0.tar.gz", "newpkg-1.1.0.tar.gz"} {
				if got := strings.Contains(page.Body.String(), file); got != tc.listed {
					t.Errorf("simple page lists %s: %t, want %t\n%s", file, got, tc.listed, page.Body)
				}
				wantStatus(t, serveGet(t, h, "/packages/packages/ab/cd/ef/"+file), tc.status, "")
			}
			if got := strings.Contains(page.Body.String(), "newpkg.bin"); got != tc.listed {
				t.Errorf("simple page lists newpkg.bin: %t, want %t\n%s", got, tc.listed, page.Body)
			}
		})
	}
}

func TestPyPIUnknownPublishTimeUnparsableFilename(t *testing.T) {
	for _, tc := range unknownTimeCases("pkg:pypi/newpkg", http.StatusNotFound)[:2] {
		t.Run(tc.name, func(t *testing.T) {
			h := newUnknownTimePyPIHandler(t, tc, true)
			// The name says neither package nor version, so no time can
			// be looked up for it.
			wantStatus(t, serveGet(t, h, "/packages/packages/ab/cd/ef/newpkg.bin"), tc.status, "")
		})
	}
}

func TestMavenUnknownPublishTime(t *testing.T) {
	for _, tc := range unknownTimeCases(mavenPackagePURL("com.example", "lib"), http.StatusForbidden) {
		t.Run(tc.name, func(t *testing.T) {
			u := newMavenCooldownUpstream(t)
			// 1.5's files have no Last-Modified. 2.1 is in cooldown, so
			// the metadata is filtered and 1.5 looked up.
			u.versions = []string{"1.0", "1.1", "1.5", "2.1"}
			u.latest, u.release = "2.1", "2.1"
			u.times["1.5"] = time.Now().Add(-20 * 24 * time.Hour)
			// 1.6 is only at the Gradle Plugin Portal fallback, without a
			// Last-Modified there either.
			u.times["1.6"] = u.times["1.5"]
			u.undated = map[string]bool{"1.5": true, "1.6": true}
			u.portalOnly = map[string]bool{"1.6": true}
			// 1.7 has files but no .pom, so no time either.
			u.times["1.7"] = u.times["1.5"]
			u.pomStatus["1.7"] = http.StatusNotFound
			u.undated["1.7"] = true
			h, proxy := newMavenCooldownHandler(t, u)
			proxy.Cooldown = tc.policy
			proxy.HoldUnknownPublishTime = tc.hold

			w := getMaven(h, mavenTestDir+"maven-metadata.xml")
			wantStatus(t, w, http.StatusOK, "")
			want := "1.0 1.1"
			switch {
			case tc.policy.For("maven", mavenPackagePURL("com.example", "lib")) == 0:
				want = "1.0 1.1 1.5 2.1"
			case tc.listed:
				want = "1.0 1.1 1.5"
			}
			if got := strings.Join(mavenMetadataVersions(t, w.Body.String()), " "); got != want {
				t.Errorf("versions = %s, want %s", got, want)
			}

			// The .pom is checked once downloaded, the .jar before, and
			// the .jar and Gradle .module of a version without a .pom
			// once downloaded.
			for _, file := range []string{"1.5/lib-1.5.pom", "1.5/lib-1.5.jar", "1.6/lib-1.6.jar", "1.7/lib-1.7.jar", "1.7/lib-1.7.module"} {
				wantStatus(t, getMaven(h, mavenTestDir+file), tc.status, "")
			}
			// A version the upstream doesn't have isn't one in cooldown:
			// it gets the upstream's 404, so a Gradle build moves on to
			// its next repository.
			wantStatus(t, getMaven(h, mavenTestDir+"9.9/lib-9.9.jar"), http.StatusNotFound, "")
		})
	}
}

// newUnknownTimeGoUpstream serves example.com/mod with v1.0.0, committed
// long ago, v1.1.0, whose .info has no Time, and v1.2.0, which isn't listed
// and whose .info is missing, though its .mod and .zip are there.
func newUnknownTimeGoUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	old := time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/example.com/mod/@v/list":
			_, _ = io.WriteString(w, "v1.0.0\nv1.1.0\n")
		case "/example.com/mod/@latest", "/example.com/mod/@v/v1.1.0.info":
			_, _ = io.WriteString(w, `{"Version":"v1.1.0"}`)
		case "/example.com/mod/@v/v1.0.0.info":
			_, _ = fmt.Fprintf(w, `{"Version":"v1.0.0","Time":%q}`, old)
		case "/example.com/mod/@v/v1.0.0.mod", "/example.com/mod/@v/v1.1.0.mod", "/example.com/mod/@v/v1.2.0.mod":
			_, _ = io.WriteString(w, "module example.com/mod\n")
		case "/example.com/mod/@v/v1.0.0.zip", "/example.com/mod/@v/v1.1.0.zip", "/example.com/mod/@v/v1.2.0.zip":
			_, _ = io.WriteString(w, "zip bytes")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

func TestGoUnknownPublishTime(t *testing.T) {
	for _, tc := range unknownTimeCases("pkg:golang/example.com/mod", http.StatusForbidden) {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newUnknownTimeGoUpstream(t)
			proxy := newUnknownTimeGoProxy(t, upstream)
			proxy.Cooldown = tc.policy
			proxy.HoldUnknownPublishTime = tc.hold
			h := NewGoHandlerWithUpstream(proxy, "http://localhost:8080", upstream.URL).Routes()

			list := goGet(h, "/example.com/mod/@v/list")
			wantStatus(t, list, http.StatusOK, "")
			want := "v1.0.0\n"
			if tc.listed {
				want = "v1.0.0\nv1.1.0\n"
			}
			if got := list.Body.String(); got != want {
				t.Errorf("list = %q, want %q", got, want)
			}

			latest := goGet(h, "/example.com/mod/@latest")
			wantStatus(t, latest, http.StatusOK, "")
			wantVersion := `"Version":"v1.0.0"`
			if tc.listed {
				wantVersion = `"Version":"v1.1.0"`
			}
			if !strings.Contains(latest.Body.String(), wantVersion) {
				t.Errorf("@latest = %s, want %s", latest.Body, wantVersion)
			}

			for _, p := range []string{"/example.com/mod/@v/v1.1.0.info", "/example.com/mod/@v/v1.1.0.mod", "/example.com/mod/@v/v1.1.0.zip"} {
				wantStatus(t, goGet(h, p), tc.status, "")
			}
			// The go command fetches the .mod and .zip of a version
			// go.sum pins without its .info, so a version whose .info is
			// missing is held once the upstream is found to have the file.
			for _, p := range []string{"/example.com/mod/@v/v1.2.0.mod", "/example.com/mod/@v/v1.2.0.zip"} {
				wantStatus(t, goGet(h, p), tc.status, "")
			}
			// A version the upstream doesn't know gets its 404, not 403.
			for _, p := range []string{"/example.com/mod/@v/v9.9.9.mod", "/example.com/mod/@v/v9.9.9.zip"} {
				wantStatus(t, goGet(h, p), http.StatusNotFound, "")
			}
			for _, v := range []string{"v1.1.0", "v1.2.0"} {
				wantNoStoredTime(t, proxy.DB, "pkg:golang/example.com/mod@"+v)
			}
		})
	}
}

// TestGoUnknownPublishTimeCached checks that hold refuses a version without
// a time whose zip was cached before hold was set.
func TestGoUnknownPublishTimeCached(t *testing.T) {
	upstream := newUnknownTimeGoUpstream(t)
	proxy := newUnknownTimeGoProxy(t, upstream)
	proxy.Cooldown = &cooldown.Config{Default: "7d"}
	h := NewGoHandlerWithUpstream(proxy, "http://localhost:8080", upstream.URL).Routes()
	for _, v := range []string{"v1.1.0", "v1.2.0"} {
		wantStatus(t, goGet(h, "/example.com/mod/@v/"+v+".zip"), http.StatusOK, "")
	}

	proxy.HoldUnknownPublishTime = true
	for _, v := range []string{"v1.1.0", "v1.2.0"} {
		wantStatus(t, goGet(h, "/example.com/mod/@v/"+v+".zip"), http.StatusForbidden, "")
	}
}

// newUnknownTimeGoProxy returns a test proxy that fetches zips from
// upstream.
func newUnknownTimeGoProxy(t *testing.T, upstream *httptest.Server) *Proxy {
	t.Helper()
	proxy, _, _, _ := setupTestProxy(t)
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })
	return proxy
}

// TestUnknownPublishTimeOnlyCoveredEcosystems checks that hold leaves the
// ecosystems whose handlers don't support it alone, so none of them holds a
// version in its downloads but not its metadata.
func TestUnknownPublishTimeOnlyCoveredEcosystems(t *testing.T) {
	p, _, _, _ := setupTestProxy(t)
	p.Cooldown = &cooldown.Config{Default: "7d"}
	p.HoldUnknownPublishTime = true
	policy := p.cooldown()
	for ecosystem, held := range map[string]bool{"npm": true, "pypi": true, "golang": true, "maven": true, "cargo": false, "gem": false, "nuget": false} {
		packagePURL := canonicalPackagePURL(ecosystem, "demo")
		if got := !policy.IsAllowed(ecosystem, packagePURL, time.Time{}); got != held {
			t.Errorf("%s: IsAllowed holds a version without a time: %t, want %t", ecosystem, got, held)
		}
		if got := !policy.Evaluate(ecosystem, packagePURL, time.Time{}, time.Now()).Allowed; got != held {
			t.Errorf("%s: Evaluate holds a version without a time: %t, want %t", ecosystem, got, held)
		}
	}
}

// wantNoStoredTime fails t when a publish time is stored for versionPURL: a
// version held for having no time must not get the zero time recorded, which
// later checks would read as a time.
func wantNoStoredTime(t *testing.T, db *database.DB, versionPURL string) {
	t.Helper()
	ver, err := db.GetVersionByPURL(versionPURL)
	if err != nil {
		t.Fatalf("reading %s: %v", versionPURL, err)
	}
	if ver != nil && ver.PublishedAt.Valid {
		t.Errorf("%s has publish time %v stored, want none", versionPURL, ver.PublishedAt.Time)
	}
}

// TestUnknownPublishTimeRewriteExpiry checks that a rewrite whose only held
// versions have no time is kept no longer than cooldownRewriteTTL, so a time
// the upstream starts giving is picked up.
func TestUnknownPublishTimeRewriteExpiry(t *testing.T) {
	p, _, _, _ := setupTestProxy(t)
	p.Cooldown = &cooldown.Config{Default: "7d"}
	p.HoldUnknownPublishTime = true
	p.ShortestCooldown = time.Hour
	start := time.Now()
	rec := p.watchCooldown()
	if p.cooldown().Evaluate("golang", "pkg:golang/example.com/mod", time.Time{}, start).Allowed {
		t.Fatal("a version without a time was let through under hold")
	}
	p.unwatchCooldown(rec)
	if got, want := p.cooldownExpiry(rec, start), start.Add(time.Hour); !got.Equal(want) {
		t.Errorf("rewrite expires at %v, want %v", got, want)
	}
}

// TestMavenUnknownPublishTimeRemembersNoTime checks that under hold a
// version found without a time isn't asked about again on every request, so
// clients can't make the proxy send a HEAD per untimed version each time.
func TestMavenUnknownPublishTimeRemembersNoTime(t *testing.T) {
	u := newMavenCooldownUpstream(t)
	u.versions = []string{"1.0", "1.5", "1.7"}
	u.latest, u.release = "1.7", "1.7"
	u.times["1.5"] = time.Now().Add(-20 * 24 * time.Hour)
	u.times["1.7"] = u.times["1.5"]
	u.undated = map[string]bool{"1.5": true, "1.7": true}
	u.pomStatus["1.7"] = http.StatusNotFound
	h, proxy := newMavenCooldownHandler(t, u)
	proxy.HoldUnknownPublishTime = true

	for range 2 {
		for _, file := range []string{"1.5/lib-1.5.jar", "1.7/lib-1.7.jar"} {
			wantStatus(t, getMaven(h, mavenTestDir+file), http.StatusForbidden, "")
		}
	}
	u.mu.Lock()
	heads := u.heads
	u.mu.Unlock()
	// One for 1.5's .pom, and two for 1.7's: at the upstream and the
	// Gradle Plugin Portal fallback.
	if heads != 3 {
		t.Errorf("HEAD requests = %d, want 3, one round per version", heads)
	}
}

// TestMavenUnknownPublishTimeRemembersPerRepository checks that what the
// default repository found about a version, with its Gradle Plugin Portal
// fallback, isn't used for a named repository on the same upstream, which
// has no fallback: a file the named repository doesn't have gets its 404.
func TestMavenUnknownPublishTimeRemembersPerRepository(t *testing.T) {
	u := newMavenCooldownUpstream(t)
	u.versions = []string{"1.5"}
	u.latest, u.release = "1.5", "1.5"
	u.times["1.5"] = time.Now().Add(-20 * 24 * time.Hour)
	u.undated = map[string]bool{"1.5": true}
	u.portalOnly = map[string]bool{"1.5": true}
	proxy, _, store, _ := setupTestProxy(t)
	store.seekable = true
	proxy.HTTPClient = u.server.Client()
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(u.server.Client()), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.HoldUnknownPublishTime = true
	h := NewMavenHandler(proxy, "http://localhost", u.server.URL, u.server.URL+"/portal").
		WithRepositories(map[string]string{"mirror": u.server.URL}).Routes()

	wantStatus(t, getMaven(h, mavenTestDir+"1.5/lib-1.5.jar"), http.StatusForbidden, "")
	wantStatus(t, getMaven(h, "/mirror"+mavenTestDir+"1.5/lib-1.5.jar"), http.StatusNotFound, "")
}

func TestUntimedVersionsExpire(t *testing.T) {
	var c untimedVersions
	now := time.Now()
	c.put("a", true, now)
	c.put("b", false, now)
	if found, ok := c.get("a", now.Add(mavenUntimedTTL-time.Second)); !ok || !found {
		t.Errorf("a = %t, %t; want found, remembered", found, ok)
	}
	if found, ok := c.get("b", now); !ok || found {
		t.Errorf("b = %t, %t; want not found, remembered", found, ok)
	}
	if _, ok := c.get("a", now.Add(mavenUntimedTTL)); ok {
		t.Error("a is remembered after the TTL")
	}
	for i := range mavenUntimedMax + 1 {
		c.put(fmt.Sprint(i), false, now)
	}
	if n := c.len(); n > mavenUntimedMax {
		t.Errorf("%d versions remembered, want at most %d", n, mavenUntimedMax)
	}
}
