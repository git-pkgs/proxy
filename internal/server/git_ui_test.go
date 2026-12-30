package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/gitcache"
	"github.com/git-pkgs/proxy/internal/metrics/prom"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestGitRepositoriesPage(t *testing.T) {
	root := t.TempDir()
	newGitTestRepo(t, root, "team/repo")
	upstream := httptest.NewServer(gitBackend(t, root))
	defer upstream.Close()
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Upstream.Git = map[string]config.GitUpstream{"up": {URL: upstream.URL}}
	})

	if status, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/git", "", nil); status != http.StatusOK || !strings.Contains(body, "No repository is cached yet") {
		t.Errorf("empty page: status %d\n%s", status, body)
	}
	gitCommand(t, "", "clone", "--quiet", cfg.BaseURL+"/git/up/team/repo.git", filepath.Join(t.TempDir(), "clone"))

	if _, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/", "", nil); !strings.Contains(body, `href="/ui/git"`) {
		t.Error("navigation doesn't link the git page")
	}
	var status int
	body := viewUntilRead(t, func() string {
		var body string
		status, body = request(t, http.MethodGet, cfg.BaseURL+"/ui/git", "", nil)
		return body
	})
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	for _, want := range []string{"1 repository in the git cache", ">up<", "team/repo", cfg.BaseURL + "/git/up/team/repo.git", "1 request", "main", "1 branch, 0 tags",
		"No size limit", "A repository may take up to 5.0 GiB.", "Retention doesn't apply to the git cache."} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q:\n%s", want, body)
		}
	}
}

// viewUntilRead returns the git page view returns once it shows every
// repository read. A view runs out of gitStateBudget on a slow runner, and
// the next one goes on where it stopped.
func viewUntilRead(t *testing.T, view func() string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		body := view()
		if !strings.Contains(body, "not read yet") || time.Now().After(deadline) {
			return body
		}
	}
}

// TestGitRepositoriesPageSaysWhatIsNotReadYet checks a view that is out of
// time for reading commits lists the repositories without them and says so.
func TestGitRepositoriesPageSaysWhatIsNotReadYet(t *testing.T) {
	cacheDir := t.TempDir()
	upstreams := map[string]config.GitUpstream{"up": {URL: "https://example.com"}}
	upstreamDir := gitcache.UpstreamDir("up", "https://example.com")
	for _, name := range []string{"one", "two"} {
		gitCommand(t, "", "init", "--quiet", "--bare", "--initial-branch=main", filepath.Join(cacheDir, upstreamDir, "team", name+".git"))
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache, err := gitcache.New(gitcache.Options{
		CacheDir: cacheDir, RefreshWait: time.Second, StaleMaxAge: time.Hour,
		Client: &http.Client{}, Logger: logger, Upstreams: map[string]string{"up": upstreamDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	s := &Server{cfg: &config.Config{BaseURL: "http://proxy.example"}, git: cache, logger: logger, templates: &Templates{}}
	s.cfg.Upstream.Git = upstreams

	view := func(ctx context.Context) string {
		w := httptest.NewRecorder()
		s.handleGitRepositories(w, httptest.NewRequest(http.MethodGet, "/ui/git", nil).WithContext(ctx))
		return w.Body.String()
	}
	done, stop := context.WithCancel(context.Background())
	stop()
	body := view(done)
	for _, want := range []string{"2 repositories in the git cache", "team/one", "team/two", "not read yet for 2 repositories"} {
		if !strings.Contains(body, want) {
			t.Errorf("page out of time lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "0 branches") {
		t.Errorf("page out of time shows a state:\n%s", body)
	}
	body = view(context.Background())
	if !strings.Contains(body, "0 branches, 0 tags") || strings.Contains(body, "not read yet") {
		t.Errorf("page with time shows no state, or says one is missing:\n%s", body)
	}
}

// TestGitRepositoriesPageLogsAStateItCannotRead checks a repository git
// fails to read is still listed, and the log says why it shows no commit.
func TestGitRepositoriesPageLogsAStateItCannotRead(t *testing.T) {
	cacheDir := t.TempDir()
	upstreamDir := gitcache.UpstreamDir("up", "https://example.com")
	repoDir := filepath.Join(cacheDir, upstreamDir, "team", "broken.git")
	gitCommand(t, "", "init", "--quiet", "--bare", "--initial-branch=main", repoDir)
	// A branch naming a commit the repository doesn't have.
	if err := os.WriteFile(filepath.Join(repoDir, "refs", "heads", "main"), []byte(strings.Repeat("1", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	cache, err := gitcache.New(gitcache.Options{
		CacheDir: cacheDir, RefreshWait: time.Second, StaleMaxAge: time.Hour,
		Client: &http.Client{}, Logger: logger, Upstreams: map[string]string{"up": upstreamDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	s := &Server{cfg: &config.Config{BaseURL: "http://proxy.example"}, git: cache, logger: logger, templates: &Templates{}}
	s.cfg.Upstream.Git = map[string]config.GitUpstream{"up": {URL: "https://example.com"}}

	body := viewUntilRead(t, func() string {
		w := httptest.NewRecorder()
		s.handleGitRepositories(w, httptest.NewRequest(http.MethodGet, "/ui/git", nil))
		return w.Body.String()
	})
	if !strings.Contains(body, "team/broken") || strings.Contains(body, "not read yet") {
		t.Errorf("page doesn't list the repository, or says it has yet to read it:\n%s", body)
	}
	for _, want := range []string{"level=WARN", "repository=" + upstreamDir + "/team/broken.git", "error="} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs.String())
		}
	}
}

// TestGitRepositoryRowsKeepCase checks an upstream, a repos pattern and a
// repository with uppercase letters are listed as they are spelled. Where
// cache_dir ignores case, as on macOS and Windows, the cache tracks them
// under a lowercased key.
func TestGitRepositoryRowsKeepCase(t *testing.T) {
	cacheDir := t.TempDir()
	upstreams := map[string]config.GitUpstream{"Up": {URL: "https://example.com", Repos: []string{"Team/*"}}}
	upstreamDir := gitcache.UpstreamDir("Up", "https://example.com")
	gitCommand(t, "", "init", "--quiet", "--bare", filepath.Join(cacheDir, upstreamDir, "Team", "Repo.git"))
	cache, err := gitcache.New(gitcache.Options{
		CacheDir: cacheDir, RefreshWait: time.Second, StaleMaxAge: time.Hour,
		Client: &http.Client{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Upstreams: map[string]string{"Up": upstreamDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })

	rows, _ := gitRows("http://proxy.example", upstreams, cache.Repositories(), func(key string) (gitcache.RepositoryState, bool) {
		st, err := cache.RepositoryState(context.Background(), key)
		return st, err == nil
	})
	if len(rows) != 1 || rows[0].Upstream != "Up" || rows[0].Repo != "Team/Repo" ||
		rows[0].CloneURL != "http://proxy.example/git/Up/Team/Repo.git" || rows[0].Refs == "" {
		t.Errorf("rows %+v, want Up / Team/Repo with its clone URL and state", rows)
	}
}

// gitRows lists repos as the git page does and returns the rows of all of
// them with their total size.
func gitRows(baseURL string, upstreams map[string]config.GitUpstream, repos []gitcache.RepositoryStats,
	state func(key string) (gitcache.RepositoryState, bool)) ([]GitRepositoryRow, int64) {
	listed, size := listedGitRepositories(upstreams, repos)
	return gitRepositoryRows(baseURL, upstreams, listed, state, nil), size
}

// TestGitRepositoriesPageSearchSortAndPages checks q keeps the repositories
// it matches in any case, sort orders them, and a page lists 50 and reads
// the state of those only.
func TestGitRepositoriesPageSearchSortAndPages(t *testing.T) {
	cacheDir := t.TempDir()
	upstreamDir := gitcache.UpstreamDir("up", "https://example.com")
	const repos = gitPageSize + 2
	for i := range repos {
		gitCommand(t, "", "init", "--quiet", "--bare", "--initial-branch=main", filepath.Join(cacheDir, upstreamDir, "team", fmt.Sprintf("repo%02d.git", i)))
	}
	// The only repository with objects on disk beyond the empty ones.
	if err := os.WriteFile(filepath.Join(cacheDir, upstreamDir, "team", "repo35.git", "objects", "padding"), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache, err := gitcache.New(gitcache.Options{
		CacheDir: cacheDir, RefreshWait: time.Second, StaleMaxAge: time.Hour,
		Client: &http.Client{}, Logger: logger, Upstreams: map[string]string{"up": upstreamDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	s := &Server{cfg: &config.Config{BaseURL: "http://proxy.example"}, git: cache, logger: logger, templates: &Templates{}}
	s.cfg.Upstream.Git = map[string]config.GitUpstream{"up": {URL: "https://example.com"}}
	view := func(ctx context.Context, query string) string {
		w := httptest.NewRecorder()
		s.handleGitRepositories(w, httptest.NewRequest(http.MethodGet, "/ui/git"+query, nil).WithContext(ctx))
		return w.Body.String()
	}
	listed := func(body string) []string {
		var names []string
		for _, m := range regexp.MustCompile(`</span> / team/(repo\d+)</div>`).FindAllStringSubmatch(body, -1) {
			names = append(names, m[1])
		}
		return names
	}
	total := fmt.Sprintf("%d repositories in the git cache", repos)

	done, stop := context.WithCancel(context.Background())
	stop()
	body := view(done, "")
	if got := listed(body); len(got) != gitPageSize || got[0] != "repo00" || got[gitPageSize-1] != "repo49" {
		t.Errorf("first page lists %v, want repo00 to repo49", got)
	}
	for _, want := range []string{total, "Page 1 of 2", `href="/ui/git?page=2"`, fmt.Sprintf("not read yet for %d repositories", gitPageSize)} {
		if !strings.Contains(body, want) {
			t.Errorf("first page lacks %q", want)
		}
	}
	body = view(context.Background(), "?page=2&sort=name")
	if got := listed(body); len(got) != 2 || got[0] != "repo50" || got[1] != "repo51" {
		t.Errorf("second page lists %v, want repo50 and repo51", got)
	}
	if !strings.Contains(body, `href="/ui/git?page=1"`) || strings.Contains(body, ">Next<") {
		t.Errorf("second page lacks a link to the first, or links a third:\n%s", body)
	}
	if got := listed(view(context.Background(), "?page=9")); len(got) != 2 {
		t.Errorf("a page past the last lists %v, want the last page", got)
	}

	body = view(context.Background(), "?q=UP%2Fteam%2FREPO3&sort=size")
	if got := listed(body); len(got) != 10 || got[0] != "repo35" || got[1] != "repo30" {
		t.Errorf("search sorted by size lists %v, want repo30 to repo39 with repo35 first", got)
	}
	for _, want := range []string{total, "10 repositories match", `value="UP/team/REPO3"`, `<option value="size" selected>`} {
		if !strings.Contains(body, want) {
			t.Errorf("search lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Page 1 of") {
		t.Error("a search with one page of results shows page links")
	}
	if body := view(context.Background(), "?q=repo&sort=size&page=1"); !strings.Contains(body, `href="/ui/git?page=2&amp;q=repo&amp;sort=size"`) {
		t.Errorf("next page link drops the search or the sort:\n%s", body)
	}
	if body := view(context.Background(), "?q=nothing"); !strings.Contains(body, "No repository matches") || !strings.Contains(body, "0 repositories match") {
		t.Errorf("search without a match:\n%s", body)
	}
}

// TestSortGitRepositories checks each order puts the largest or most recent
// first, and an unknown one keeps the order by name.
func TestSortGitRepositories(t *testing.T) {
	now := time.Now()
	repos := func() []gitListedRepository {
		return []gitListedRepository{
			{Path: "a.git", RepositoryStats: gitcache.RepositoryStats{Size: 2, Requests: 1, LastChecked: now}},
			{Path: "b.git", RepositoryStats: gitcache.RepositoryStats{Size: 3, Requests: 9}},
			{Path: "c.git", RepositoryStats: gitcache.RepositoryStats{Size: 1, Requests: 5, LastUsed: now, LastChecked: now.Add(time.Minute)}},
		}
	}
	for sortBy, want := range map[string]string{
		"": "a b c name", "bogus": "a b c name", "name": "a b c name", "size": "b a c size",
		"requests": "b c a requests", "used": "c a b used", "checked": "c a b checked",
	} {
		list := repos()
		used := sortGitRepositories(list, sortBy)
		var got []string
		for _, r := range list {
			got = append(got, strings.TrimSuffix(r.Path, ".git"))
		}
		if order := strings.Join(got, " ") + " " + used; order != want {
			t.Errorf("sort %q: %s, want %s", sortBy, order, want)
		}
	}
}

func TestGitRepositoriesPageNeedsUpstreamGit(t *testing.T) {
	cfg, _ := startGitTestServer(t, func(*config.Config) {})
	if status, _ := request(t, http.MethodGet, cfg.BaseURL+"/ui/git", "", nil); status != http.StatusNotFound {
		t.Errorf("status %d, want 404 without upstream.git", status)
	}
	if _, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/", "", nil); strings.Contains(body, `href="/ui/git"`) {
		t.Error("navigation links the git page without upstream.git")
	}
}

func TestGitRepositoryRows(t *testing.T) {
	upstreams := map[string]config.GitUpstream{"github": {URL: "https://github.com"}}
	dir := gitcache.UpstreamDir("github", "https://github.com")
	failed := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	state := func(key string) (gitcache.RepositoryState, bool) {
		return gitcache.RepositoryState{
			Branch: "main", Commit: "0123456789abcdef0123456789abcdef01234567", Subject: "Fix the build",
			CommitTime: time.Now().Add(-3 * time.Hour), Branches: 2, Tags: 1,
		}, key == dir+"/acme/widgets.git"
	}
	rows, size := gitRows("http://proxy.example", upstreams, []gitcache.RepositoryStats{
		{Key: dir + "/acme/widgets.git", Size: 3 << 20, Requests: 1, LastError: "fetch_failed", LastErrorAt: failed},
		{Key: "gone-12345678/x.git"},
	}, state)
	if len(rows) != 1 || size != 3<<20 {
		t.Fatalf("rows %+v, size %d; want the configured upstream's one and its size", rows, size)
	}
	r := rows[0]
	if r.Upstream != "github" || r.Repo != "acme/widgets" || r.CloneURL != "http://proxy.example/git/github/acme/widgets.git" ||
		r.Size != "3.0 MiB" || r.Requests != "1 request" || r.LastError != "fetch_failed" ||
		r.Branch != "main" || r.Commit != "0123456" || r.Subject != "Fix the build" || r.CommitAge != "3 hours ago" || r.Refs != "2 branches, 1 tag" {
		t.Errorf("row %+v", r)
	}
}

// TestGitRepositoryRowsHideWhatGitRefuses checks the page leaves out
// repositories the repos allowlist no longer allows, and shows no cached
// commit of one the upstream refused, as /git serves neither.
func TestGitRepositoryRowsHideWhatGitRefuses(t *testing.T) {
	upstreams := map[string]config.GitUpstream{"github": {URL: "https://github.com", Repos: []string{"acme/*"}}}
	dir := gitcache.UpstreamDir("github", "https://github.com")
	state := func(string) (gitcache.RepositoryState, bool) {
		return gitcache.RepositoryState{Branch: "main", Commit: "0123456789", Subject: "Secret plans", Branches: 1}, true
	}
	rows, size := gitRows("http://proxy.example", upstreams, []gitcache.RepositoryStats{
		{Key: dir + "/acme/widgets.git", Size: 1, Refused: true, LastError: "refused"},
		{Key: dir + "/acme/gadgets.git", Size: 2, LastError: "fetch_failed"},
		{Key: dir + "/other/secret.git", Size: 4},
	}, state)
	if len(rows) != 2 || size != 3 {
		t.Fatalf("rows %+v, size %d; want the two allowed repositories", rows, size)
	}
	if r := rows[0]; r.Repo != "acme/widgets" || r.Commit != "" || r.Subject != "" || r.Branch != "" || r.Refs != "" || r.LastError != "refused" {
		t.Errorf("refused row %+v, want no cached state but the error", r)
	}
	if r := rows[1]; r.Repo != "acme/gadgets" || r.Subject != "Secret plans" {
		t.Errorf("row after a failed fetch %+v, want its cached state", r)
	}
}

// TestGitRepositoryRowsEscapeCloneURL checks path segments such as Azure
// DevOps project names, which may hold spaces, '#' or '%', are escaped.
func TestGitRepositoryRowsEscapeCloneURL(t *testing.T) {
	upstreams := map[string]config.GitUpstream{"azure": {URL: "https://dev.azure.com"}}
	dir := gitcache.UpstreamDir("azure", "https://dev.azure.com")
	none := func(string) (gitcache.RepositoryState, bool) { return gitcache.RepositoryState{}, false }
	rows, _ := gitRows("http://proxy.example/", upstreams, []gitcache.RepositoryStats{
		{Key: dir + "/org/My Project/_git/My Repo#1?x%.git"},
	}, none)
	want := "http://proxy.example/git/azure/org/My%20Project/_git/My%20Repo%231%3Fx%25.git"
	if len(rows) != 1 || rows[0].CloneURL != want {
		t.Errorf("rows %+v, want clone URL %s", rows, want)
	}
}

// TestGitCacheGauges checks the git cache has gauges of its own, published
// even when the database can't be read.
func TestGitCacheGauges(t *testing.T) {
	cacheDir := t.TempDir()
	upstreamDir := gitcache.UpstreamDir("up", "https://example.com")
	gitCommand(t, "", "init", "--quiet", "--bare", filepath.Join(cacheDir, upstreamDir, "team", "repo.git"))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache, err := gitcache.New(gitcache.Options{
		CacheDir: cacheDir, RefreshWait: time.Second, StaleMaxAge: time.Hour,
		Client: &http.Client{}, Logger: logger, Upstreams: map[string]string{"up": upstreamDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	db, err := database.Create(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	prom.UpdateGitCacheStats(0, 0)
	s := &Server{db: db, git: cache, logger: logger}
	s.updateGauges()
	if got := testutil.ToFloat64(prom.GitCachedRepositories); got != 1 {
		t.Errorf("proxy_git_cached_repositories = %v, want 1", got)
	}
	if got := testutil.ToFloat64(prom.GitCacheSize); got <= 0 {
		t.Errorf("proxy_git_cache_size_bytes = %v, want the repository's size", got)
	}
}

// TestGitRepositoryRowsMarkOfflineUpstreams checks the page says which
// repositories are served without contacting their upstream.
func TestGitRepositoryRowsMarkOfflineUpstreams(t *testing.T) {
	upstreams := map[string]config.GitUpstream{
		"github":   {URL: "https://github.com"},
		"internal": {URL: "https://git.example", Offline: true},
	}
	rows, _ := gitRows("http://proxy.example", upstreams, []gitcache.RepositoryStats{
		{Key: gitcache.UpstreamDir("github", "https://github.com") + "/acme/widgets.git"},
		{Key: gitcache.UpstreamDir("internal", "https://git.example") + "/team/tools.git"},
	}, func(string) (gitcache.RepositoryState, bool) { return gitcache.RepositoryState{}, false })
	offline := map[string]bool{}
	for _, row := range rows {
		offline[row.Upstream] = row.Offline
	}
	if len(rows) != 2 || offline["github"] || !offline["internal"] {
		t.Fatalf("rows %+v, want internal's marked offline", rows)
	}

	w := httptest.NewRecorder()
	if err := (&Templates{}).Render(w, "git_repositories", GitRepositoriesData{Rows: rows}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(w.Body.String(), ">offline<"); got != 1 {
		t.Errorf("page marks %d repositories offline, want 1:\n%s", got, w.Body)
	}
}

// The git cache is kept apart from the artifact figures, so the dashboard
// and /stats show it on its own rather than leaving it out.
func TestDashboardAndStatsShowGitCache(t *testing.T) {
	root := t.TempDir()
	newGitTestRepo(t, root, "team/repo")
	newGitTestRepo(t, root, "team/other")
	upstream := httptest.NewServer(gitBackend(t, root))
	defer upstream.Close()
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Upstream.Git = map[string]config.GitUpstream{"up": {URL: upstream.URL}}
	})
	gitStats := func() GitCacheStats {
		t.Helper()
		status, body := request(t, http.MethodGet, cfg.BaseURL+"/stats", "", nil)
		if status != http.StatusOK {
			t.Fatalf("stats status %d", status)
		}
		var stats StatsResponse
		if err := json.Unmarshal([]byte(body), &stats); err != nil {
			t.Fatal(err)
		}
		if stats.GitCache == nil {
			t.Fatalf("stats lack git_cache: %s", body)
		}
		return *stats.GitCache
	}

	gitCommand(t, "", "clone", "--quiet", cfg.BaseURL+"/git/up/team/repo.git", filepath.Join(t.TempDir(), "clone"))
	one := gitStats()
	if one.Repositories != 1 || one.SizeBytes <= 0 || one.Size == "" {
		t.Errorf("git_cache = %+v, want one repository with its size", one)
	}
	_, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/", "", nil)
	if !strings.Contains(body, "Git Cache") || !strings.Contains(body, "1 repository") || !strings.Contains(body, `href="/ui/git"`) {
		t.Errorf("dashboard doesn't show the git cache:\n%s", body)
	}

	gitCommand(t, "", "clone", "--quiet", cfg.BaseURL+"/git/up/team/other.git", filepath.Join(t.TempDir(), "other"))
	if two := gitStats(); two.Repositories != 2 || two.SizeBytes <= one.SizeBytes {
		t.Errorf("git_cache = %+v after a second clone, want two repositories and more than %d bytes", two, one.SizeBytes)
	}
}

func TestDashboardAndStatsWithoutGit(t *testing.T) {
	cfg, _ := startGitTestServer(t, func(*config.Config) {})
	if status, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/", "", nil); status != http.StatusOK || strings.Contains(body, "Git Cache") {
		t.Errorf("dashboard without upstream.git: status %d, shows a git cache: %v", status, strings.Contains(body, "Git Cache"))
	}
	if status, body := request(t, http.MethodGet, cfg.BaseURL+"/stats", "", nil); status != http.StatusOK || strings.Contains(body, "git_cache") {
		t.Errorf("stats without upstream.git: status %d, body %s", status, body)
	}
}

// TestGitRepositoriesPageLinksBuilds pushes builds of a repository as a
// generic package named after it, each with a full commit ID as its version:
// the page counts them, links the package and links the newest one. A
// version that isn't a commit ID is no build.
func TestGitRepositoriesPageLinksBuilds(t *testing.T) {
	root := t.TempDir()
	head := newGitTestRepo(t, root, "team/repo")
	upstream := httptest.NewServer(gitBackend(t, root))
	defer upstream.Close()
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Upstream.Git = map[string]config.GitUpstream{"up": {URL: upstream.URL}}
		cfg.Hosted.Enabled = true
		cfg.Hosted.Token = "push-token"
	})
	gitCommand(t, "", "clone", "--quiet", cfg.BaseURL+"/git/up/team/repo.git", filepath.Join(t.TempDir(), "clone"))

	push := func(version string) {
		t.Helper()
		url := cfg.BaseURL + "/api/hosted/generic/repo/" + version + "/repo.tar.gz"
		if status, body := request(t, http.MethodPut, url, "push-token", []byte("build")); status != http.StatusCreated {
			t.Fatalf("PUT %s: status %d\n%s", url, status, body)
		}
	}
	page := func() string {
		_, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/git", "", nil)
		return body
	}
	push("1.0.0")
	if body := page(); strings.Contains(body, "/ui/package/generic/repo") {
		t.Errorf("the page links a package without a build:\n%s", body)
	}
	older := strings.Repeat("0", len(head))
	push(older)
	const pkg = `href="/ui/package/generic/repo"`
	if body := page(); !strings.Contains(body, pkg) || !strings.Contains(body, ">1 build</a>") ||
		!strings.Contains(body, `href="/ui/package/generic/repo/`+older+`"`) || !strings.Contains(body, ">0000000</a>") {
		t.Errorf("the page doesn't link the one build:\n%s", body)
	}
	push(head)
	if body := page(); !strings.Contains(body, pkg) || !strings.Contains(body, ">2 builds</a>") ||
		!strings.Contains(body, `href="/ui/package/generic/repo/`+head+`"`) || !strings.Contains(body, ">"+head[:7]+"</a>") ||
		strings.Contains(body, older) {
		t.Errorf("the page doesn't link two builds and the newest, %s:\n%s", head, body)
	}
	// A build deleted again no longer counts.
	if status, body := request(t, http.MethodDelete, cfg.BaseURL+"/api/hosted/generic/repo/"+head, "push-token", nil); status >= http.StatusBadRequest {
		t.Fatalf("DELETE the build of %s: status %d\n%s", head, status, body)
	}
	if body := page(); !strings.Contains(body, ">1 build</a>") || !strings.Contains(body, ">0000000</a>") {
		t.Errorf("the page still counts a deleted build:\n%s", body)
	}
}
