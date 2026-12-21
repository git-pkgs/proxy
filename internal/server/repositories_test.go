package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
)

// A named repository serves its own registry next to the default one, and
// what the two send for the same name and version stays apart in the cache.
// It runs on SQLite, and on Postgres when PROXY_DATABASE_URL is set.
func TestNamedRepositoriesThroughServerStart(t *testing.T) {
	driver := os.Getenv("PROXY_TEST_REPOSITORIES")
	if driver == "" {
		for _, driver := range []string{"sqlite", "postgres"} {
			t.Run(driver, func(t *testing.T) {
				if driver == "postgres" && os.Getenv("PROXY_DATABASE_URL") == "" {
					t.Skip("PROXY_DATABASE_URL not set")
				}
				cmd := exec.Command(os.Args[0], "-test.run=^TestNamedRepositoriesThroughServerStart$")
				cmd.Env = append(os.Environ(), "PROXY_TEST_REPOSITORIES="+driver)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("repository server: %v\n%s", err, output)
				}
			})
		}
		return
	}
	runNamedRepositories(t, driver)
}

func runNamedRepositories(t *testing.T, driver string) {
	public, publicCounts := repositoryTestUpstream(t, "public", 5*24*time.Hour)
	corp, corpCounts := repositoryTestUpstream(t, "corp", 24*time.Hour)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	cfg := config.Default()
	cfg.BaseURL = "http://" + listener.Addr().String()
	if driver == "postgres" {
		cfg.Database.Driver = "postgres"
		cfg.Database.URL = freshPostgresDatabase(t, os.Getenv("PROXY_DATABASE_URL"))
	} else {
		cfg.Database.Path = filepath.Join(t.TempDir(), "cache.db")
	}
	cfg.Storage.URL = "file://" + t.TempDir()
	cfg.CacheMetadata = true
	cfg.MetadataTTL = "1h"
	cfg.Upstream.AllowLoopback = true
	cfg.Upstream.Cargo = public.URL + "/cargo"
	cfg.Upstream.CargoDownload = public.URL + "/crates"
	cfg.Upstream.PyPI = public.URL + "/pypi"
	cfg.Upstream.PyPIDownload = public.URL + "/files"
	cfg.Upstream.Repositories = map[string]config.RepositoryUpstreams{
		"corp": {URLs: map[string]string{
			"cargo": corp.URL + "/cargo", "cargo_download": corp.URL + "/crates",
			"pypi": corp.URL + "/pypi", "pypi_download": corp.URL + "/files",
		}},
		"crates-only": {URLs: map[string]string{"cargo": corp.URL + "/cargo", "cargo_download": corp.URL + "/crates"}},
	}
	cfg.Cooldown = config.CooldownConfig{Profiles: map[string]config.CooldownConfig{"3d": {Default: "3d"}}}
	cfg.CacheDelete = true
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Start(listener) }()
	client := &http.Client{Timeout: 5 * time.Second}
	defer func() {
		client.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	// getter returns a GET helper that fails t, the subtest it runs in.
	getter := func(t *testing.T) func(path string) (int, string) {
		return func(path string) (int, string) {
			t.Helper()
			resp, err := client.Get(cfg.BaseURL + path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			return resp.StatusCode, string(body)
		}
	}

	t.Run("metadata", func(t *testing.T) {
		assertRepositoryMetadata(t, cfg.BaseURL, getter(t))
	})
	t.Run("artifacts", func(t *testing.T) {
		assertRepositoryArtifacts(t, getter(t), publicCounts, corpCounts)
	})
	t.Run("cooldown profile", func(t *testing.T) {
		assertRepositoryCooldownProfile(t, cfg.BaseURL, getter(t))
	})
	t.Run("routing", func(t *testing.T) {
		assertRepositoryRouting(t, getter(t))
	})
	t.Run("web UI and cache API", func(t *testing.T) {
		del := func(path string) int {
			t.Helper()
			req, err := http.NewRequest(http.MethodDelete, cfg.BaseURL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		// A miss is stored after its client has the last byte.
		stored := func() { s.proxy.Load().WaitForDetached() }
		assertRepositoryUI(t, getter(t), del, stored, publicCounts, corpCounts)
	})
}

// assertRepositoryUI checks that the web UI and the cache API tell the
// default upstream's files of a version apart from a named repository's. It
// runs after assertRepositoryArtifacts cached demo 1.0.0 from both.
func assertRepositoryUI(t *testing.T, get func(string) (int, string), del func(string) int, stored func(), publicCounts, corpCounts func(string) int) {
	t.Helper()
	status, body := get("/ui/upstreams")
	if status != http.StatusOK || !strings.Contains(body, "/repo/corp/cargo/") || !strings.Contains(body, "upstream.repositories.corp.pypi_download") {
		t.Errorf("upstreams page doesn't list the corp repository: status %d", status)
	}
	status, body = get("/ui/package/cargo/demo/1.0.0")
	if status != http.StatusOK || !strings.Contains(body, `Artifacts from repository <span class="font-mono">corp</span> (1)`) ||
		!strings.Contains(body, "/1.0.0/browse?repository=corp") {
		t.Errorf("version page doesn't show corp's crate in a group of its own: status %d", status)
	}

	const crate = "/crates/demo/demo-1.0.0.crate"
	stored()
	if status := del("/api/cache/cargo/demo/1.0.0"); status != http.StatusOK {
		t.Fatalf("deleting the default upstream's crate: status %d", status)
	}
	for _, path := range []string{"/cargo/crates/demo/1.0.0/download", "/repo/corp/cargo/crates/demo/1.0.0/download"} {
		if status, _ := get(path); status != http.StatusOK {
			t.Fatalf("%s: status %d", path, status)
		}
	}
	if public, corp := publicCounts(crate), corpCounts(crate); public != 2 || corp != 1 {
		t.Errorf("after deleting the default upstream's crate, fetched public %d and corp %d times, want 2 and 1", public, corp)
	}
	stored()
	if status := del("/api/cache/cargo/demo/1.0.0?repository=corp"); status != http.StatusOK {
		t.Fatalf("deleting corp's crate: status %d", status)
	}
	if status, _ := get("/repo/corp/cargo/crates/demo/1.0.0/download"); status != http.StatusOK {
		t.Fatalf("corp crate: status %d", status)
	}
	if public, corp := publicCounts(crate), corpCounts(crate); public != 2 || corp != 2 {
		t.Errorf("after deleting corp's crate, fetched public %d and corp %d times, want 2 and 2", public, corp)
	}
	// The version page lists the crate by the name corp serves it under.
	stored()
	if status := del("/api/cache/cargo/demo/1.0.0?filename=demo-1.0.0.crate&repository=corp"); status != http.StatusOK {
		t.Fatalf("deleting corp's crate by name: status %d", status)
	}
	for _, path := range []string{"/cargo/crates/demo/1.0.0/download", "/repo/corp/cargo/crates/demo/1.0.0/download"} {
		if status, _ := get(path); status != http.StatusOK {
			t.Fatalf("%s: status %d", path, status)
		}
	}
	if public, corp := publicCounts(crate), corpCounts(crate); public != 2 || corp != 3 {
		t.Errorf("after deleting corp's crate by name, fetched public %d and corp %d times, want 2 and 3", public, corp)
	}
}

// assertRepositoryCooldownProfile checks /cooldown/{profile}/repo/{name}/:
// the profile's policy applies to the repository's registry.
func assertRepositoryCooldownProfile(t *testing.T, baseURL string, get func(string) (int, string)) {
	t.Helper()
	status, body := get("/cooldown/3d/repo/corp/cargo/de/mo/demo")
	if status != http.StatusOK || !strings.Contains(body, `"vers":"1.0.0"`) || strings.Contains(body, `"vers":"2.0.0"`) ||
		!strings.Contains(body, `"source":"corp"`) {
		t.Fatalf("cooldown profile over a repository: status %d, body %s", status, body)
	}
	status, body = get("/cooldown/3d/repo/corp/cargo/config.json")
	if status != http.StatusOK || !strings.Contains(body, baseURL+"/cooldown/3d/repo/corp/cargo/crates/") {
		t.Fatalf("profile repository download URL: %s", body)
	}
	// The public 2.0.0 is older than the profile's cooldown, the corp
	// one isn't: the publish time stored for the first must not let the
	// second through.
	if status, body := get("/cooldown/3d/cargo/crates/demo/2.0.0/download"); status != http.StatusOK || body != "public crate demo-2.0.0" {
		t.Fatalf("public download outside the cooldown: status %d, body %q", status, body)
	}
	if status, _ := get("/cooldown/3d/repo/corp/cargo/crates/demo/2.0.0/download"); status != http.StatusNotFound {
		t.Fatalf("corp download inside the profile's cooldown: status %d", status)
	}
}

func assertRepositoryRouting(t *testing.T, get func(string) (int, string)) {
	t.Helper()
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/repo/crates-only/cargo/config.json", http.StatusOK},
		{"/repo/crates-only/pypi/simple/demo/", http.StatusNotFound},
		{"/repo/corp/npm/demo", http.StatusNotFound},
		{"/repo/unknown/cargo/config.json", http.StatusNotFound},
		{"/repo/corp/ui/", http.StatusNotFound},
	} {
		if status, _ := get(tc.path); status != tc.status {
			t.Errorf("%s: status %d, want %d", tc.path, status, tc.status)
		}
	}
}

func assertRepositoryMetadata(t *testing.T, baseURL string, get func(string) (int, string)) {
	t.Helper()
	for _, tc := range []struct{ path, source string }{
		{"/cargo/de/mo/demo", "public"},
		{"/repo/corp/cargo/de/mo/demo", "corp"},
		{"/cargo/de/mo/demo", "public"},
		{"/repo/corp/cargo/de/mo/demo", "corp"},
	} {
		status, body := get(tc.path)
		if status != http.StatusOK || !strings.Contains(body, `"source":"`+tc.source+`"`) {
			t.Fatalf("%s: status %d, body %s", tc.path, status, body)
		}
	}
	_, body := get("/repo/corp/cargo/config.json")
	if !strings.Contains(body, baseURL+"/repo/corp/cargo/crates/") {
		t.Fatalf("Cargo download URL lost the repository: %s", body)
	}
	for _, tc := range []struct{ path, source, link string }{
		{"/pypi/simple/demo/", "public", baseURL + "/pypi/packages/packages/ab/cd/"},
		{"/repo/corp/pypi/simple/demo/", "corp", baseURL + "/repo/corp/pypi/packages/packages/ab/cd/"},
		{"/pypi/simple/demo/", "public", baseURL + "/pypi/packages/packages/ab/cd/"},
	} {
		status, body := get(tc.path)
		if status != http.StatusOK || !strings.Contains(body, "data-source=\""+tc.source+"\"") || !strings.Contains(body, tc.link) {
			t.Fatalf("%s: status %d, body %s", tc.path, status, body)
		}
	}
}

func assertRepositoryArtifacts(t *testing.T, get func(string) (int, string), publicCounts, corpCounts func(string) int) {
	t.Helper()
	// The simple page links files.example/packages/ab/... as
	// {proxy}/pypi/packages/packages/ab/..., fetched from pypi_download.
	const wheel = "packages/ab/cd/demo-1.0.0-py3-none-any.whl"
	for range 2 {
		for _, tc := range []struct{ path, want string }{
			{"/cargo/crates/demo/1.0.0/download", "public crate demo-1.0.0"},
			{"/repo/corp/cargo/crates/demo/1.0.0/download", "corp crate demo-1.0.0"},
			{"/pypi/packages/" + wheel, "public wheel demo-1.0.0"},
			{"/repo/corp/pypi/packages/" + wheel, "corp wheel demo-1.0.0"},
		} {
			if status, body := get(tc.path); status != http.StatusOK || body != tc.want {
				t.Fatalf("%s: status %d, body %q, want %q", tc.path, status, body, tc.want)
			}
		}
	}
	for name, count := range map[string]int{
		"public crate": publicCounts("/crates/demo/demo-1.0.0.crate"),
		"corp crate":   corpCounts("/crates/demo/demo-1.0.0.crate"),
		"public wheel": publicCounts("/files/" + wheel),
		"corp wheel":   corpCounts("/files/" + wheel),
		"corp index":   corpCounts("/cargo/de/mo/demo"),
	} {
		if count != 1 {
			t.Errorf("%s fetched %d times, want 1", name, count)
		}
	}
}

// repositoryTestUpstream serves a Cargo sparse index and a PyPI index whose
// metadata and files name source, so a test can tell which registry an
// answer came from. 1.0.0 was published ten days ago, 2.0.0 age ago.
func repositoryTestUpstream(t *testing.T, source string, age time.Duration) (*httptest.Server, func(string) int) {
	t.Helper()
	var mu sync.Mutex
	counts := make(map[string]int)
	published := map[string]time.Time{
		"1.0.0": time.Now().Add(-10 * 24 * time.Hour).UTC(),
		"2.0.0": time.Now().Add(-age).UTC(),
	}
	wheel := "/files/packages/ab/cd/demo-1.0.0-py3-none-any.whl"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/cargo/de/mo/demo":
			for _, version := range []string{"1.0.0", "2.0.0"} {
				_, _ = fmt.Fprintf(w, "{\"name\":\"demo\",\"vers\":%q,\"deps\":[],\"features\":{},\"yanked\":false,\"pubtime\":%q,\"source\":%q}\n",
					version, published[version].Format(time.RFC3339), source)
			}
		case "/crates/demo/demo-1.0.0.crate", "/crates/demo/demo-2.0.0.crate":
			_, _ = io.WriteString(w, source+" crate "+strings.TrimSuffix(pathBase(r.URL.Path), ".crate"))
		case "/pypi/simple/demo/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprintf(w, "<html><body><a data-source=%q href=\"%s%s\">demo-1.0.0-py3-none-any.whl</a></body></html>",
				source, "http://"+r.Host, wheel)
		case "/pypi/pypi/demo/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"info":{"name":"demo"},"releases":{"1.0.0":[{"filename":"demo-1.0.0-py3-none-any.whl","upload_time_iso_8601":%q}]}}`,
				published["1.0.0"].Format(time.RFC3339))
		case wheel:
			_, _ = io.WriteString(w, source+" wheel demo-1.0.0")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream, func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return counts[path]
	}
}

func pathBase(p string) string {
	return p[strings.LastIndex(p, "/")+1:]
}

// freshPostgresDatabase creates an empty database next to the one serverURL
// names and returns its URL, so the test doesn't see rows other tests left
// in the shared one. It is dropped when the test ends.
func freshPostgresDatabase(t *testing.T, serverURL string) string {
	t.Helper()
	admin, err := sql.Open("postgres", serverURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := fmt.Sprintf("proxy_repositories_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatalf("CREATE DATABASE: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("DROP DATABASE: %v", err)
		}
	})
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}
