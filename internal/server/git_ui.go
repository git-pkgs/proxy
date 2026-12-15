package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/gitcache"
	"github.com/git-pkgs/proxy/internal/metrics/prom"
	"github.com/git-pkgs/proxy/internal/packageurl"
)

// GitRepositoriesData is the git page: the repositories in the git cache.
type GitRepositoriesData struct {
	Layout
	Rows []GitRepositoryRow
	// Summary counts the rows and their size.
	Summary string
	// Pending counts the rows whose branches and commits this view had no
	// time left to read, and is empty when it read them all.
	Pending string
	// Limits are git.max_size and git.max_repo_size.
	Limits *GitLimits
}

// GitRepositoryRow is one cached repository on the git page.
type GitRepositoryRow struct {
	Upstream, Repo, CloneURL string
	// DeleteURL is where the UI sends a delete of the repository.
	DeleteURL             string
	Size                  string
	Requests              string
	LastChecked, LastUsed string
	// Offline is set when the repository's upstream is offline, so it is
	// served as LastChecked left it.
	Offline bool
	// LastError names the kind of error the last refresh failed with.
	LastError, LastErrorAt string
	// Branch, Commit, Subject and CommitAge describe the newest commit of
	// the branch HEAD names, and Refs counts branches and tags.
	Branch, Commit, Subject, CommitAge string
	Refs                               string
	// Builds counts the builds of the repository pushed to the proxy as a
	// generic package with its name, and BuildsURL is that package's page.
	// NewestBuild is the commit of the newest one, shortened, and
	// NewestBuildURL its page. All are empty without a build.
	Builds, BuildsURL           string
	NewestBuild, NewestBuildURL string
}

// gitStateBudget is how long one view of the git page spends reading what
// the repositories hold. The cache keeps what a view read, so the next one
// goes on where this one stopped.
const gitStateBudget = 2 * time.Second

func (s *Server) handleGitRepositories(w http.ResponseWriter, r *http.Request) {
	repos := s.git.Repositories()
	ctx, cancel := context.WithTimeout(r.Context(), gitStateBudget)
	defer cancel()
	pending := 0
	state := func(key string) (gitcache.RepositoryState, bool) {
		st, err := s.git.RepositoryState(ctx, key)
		switch {
		case err == nil:
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			pending++
		default:
			s.logger.Warn("failed to read git repository state", "repository", key, "error", err)
		}
		return st, err == nil
	}
	rows, size := gitRepositoryRows(s.cfg.BaseURL, s.cfg.Upstream.Git, repos, state, s.gitBuilds)
	data := GitRepositoriesData{
		Layout:  s.layoutFor(r),
		Rows:    rows,
		Summary: plural(len(rows), "repository", "repositories") + " in the git cache, " + formatSize(size),
		Limits:  gitLimits(&s.cfg.Git),
	}
	if pending > 0 {
		data.Pending = plural(pending, "repository", "repositories")
	}
	if err := s.templates.Render(w, "git_repositories", data); err != nil {
		s.logger.Error("failed to render git repositories", "error", err)
	}
}

// gitRepositoryRows names each cached repository by its upstream and path,
// and gives the URL it is cloned from through the proxy. Repositories of an
// upstream no longer configured, or that its repos allowlist no longer
// allows, are left out, and a repository the upstream refused shows no
// cached state, as /git serves none of them. state reads what a repository
// holds, reporting false when it can't. builds, which may be nil, counts the
// builds of the repository named name and gives the newest one's commit. It
// also returns the rows' total size.
func gitRepositoryRows(baseURL string, upstreams map[string]config.GitUpstream, repos []gitcache.RepositoryStats,
	state func(key string) (gitcache.RepositoryState, bool), builds func(name string) (int, string)) ([]GitRepositoryRow, int64) {
	names := make(map[string]string, len(upstreams))
	for name, u := range upstreams {
		names[gitcache.UpstreamDir(name, u.URL)] = name
	}
	rows := make([]GitRepositoryRow, 0, len(repos))
	var size int64
	for _, repo := range repos {
		dir, path, _ := strings.Cut(repo.Key, "/")
		name, ok := names[dir]
		if !ok || !upstreams[name].AllowsRepo(strings.TrimSuffix(path, ".git")) {
			continue
		}
		row := GitRepositoryRow{
			Upstream:    name,
			Repo:        strings.TrimSuffix(path, ".git"),
			CloneURL:    strings.TrimSuffix(baseURL, "/") + "/git/" + escapePath(name+"/"+path),
			DeleteURL:   "/ui/api/git/" + escapePath(name+"/"+path),
			Size:        formatSize(repo.Size),
			Requests:    plural(int(repo.Requests), "request", "requests"),
			LastChecked: formatTimeAgo(repo.LastChecked),
			LastUsed:    formatTimeAgo(repo.LastUsed),
			LastError:   repo.LastError,
			LastErrorAt: formatTimeAgo(repo.LastErrorAt),
			Offline:     upstreams[name].Offline,
		}
		if st, ok := rowState(repo, state); ok {
			row.Branch, row.Subject, row.CommitAge = st.Branch, st.Subject, formatTimeAgo(st.CommitTime)
			row.Commit = st.Commit[:min(len(st.Commit), shortCommitLength)]
			row.Refs = plural(st.Branches, "branch", "branches") + ", " + plural(st.Tags, "tag", "tags")
		}
		if builds != nil {
			name := row.Repo[strings.LastIndex(row.Repo, "/")+1:]
			if n, newest := builds(name); n > 0 {
				row.Builds, row.BuildsURL = plural(n, "build", "builds"), "/ui/package/generic/"+url.PathEscape(name)
				row.NewestBuild, row.NewestBuildURL = newest[:shortCommitLength], row.BuildsURL+"/"+newest
			}
		}
		rows = append(rows, row)
		size += repo.Size
	}
	return rows, size
}

// commitIDPattern matches a full commit ID, SHA-1 or SHA-256.
var commitIDPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// gitBuilds counts the builds of the repository named name and returns the
// commit of the one pushed last. A build is a version pushed to the proxy
// for the generic package with that name whose version is a full commit ID,
// as one built from the commit is.
func (s *Server) gitBuilds(name string) (int, string) {
	purl := packageurl.MakeString("generic", name, "")
	if purl == "" || s.db == nil {
		return 0, ""
	}
	pushed, err := s.db.GetLocalArtifacts(purl)
	if err != nil {
		s.logger.Warn("failed to list the builds of a git repository", "purl", purl, "error", err)
		return 0, ""
	}
	// A version may have several files.
	commits := make(map[string]bool)
	var newest string
	var newestAt time.Time
	for i := range pushed {
		version := database.Version{PURL: pushed[i].VersionPURL}
		commit := version.Version()
		if !commitIDPattern.MatchString(commit) {
			continue
		}
		commits[commit] = true
		if at := pushed[i].FetchedAt.Time; newest == "" || at.After(newestAt) {
			newest, newestAt = commit, at
		}
	}
	return len(commits), newest
}

// rowState is what repo holds, unless the upstream refused it.
func rowState(repo gitcache.RepositoryStats, state func(key string) (gitcache.RepositoryState, bool)) (gitcache.RepositoryState, bool) {
	if repo.Refused {
		return gitcache.RepositoryState{}, false
	}
	return state(repo.Key)
}

// escapePath escapes each segment of a slash-separated path.
func escapePath(path string) string {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

// shortCommitLength is how much of a commit ID the git page shows.
const shortCommitLength = 7

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// gitCacheTotals returns how many repositories the git cache holds and their
// size. The sizes are kept in memory, so this reads no directories.
func (s *Server) gitCacheTotals() (repositories int, size int64) {
	repos := s.git.Repositories()
	for _, r := range repos {
		size += r.Size
	}
	return len(repos), size
}

// updateGitCacheStats publishes the git cache gauges.
func (s *Server) updateGitCacheStats() {
	prom.UpdateGitCacheStats(s.gitCacheTotals())
}

// gitCacheStats is the git cache for the dashboard and /stats, or nil
// without upstream.git.
func (s *Server) gitCacheStats() *GitCacheStats {
	if s.git == nil {
		return nil
	}
	repositories, size := s.gitCacheTotals()
	return &GitCacheStats{
		Repositories:      repositories,
		RepositoriesHuman: plural(repositories, "repository", "repositories"),
		SizeBytes:         size,
		Size:              formatSize(size),
	}
}
