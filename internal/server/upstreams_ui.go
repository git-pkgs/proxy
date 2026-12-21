package server

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/proxy/internal/metrics/prom"
	"github.com/git-pkgs/proxy/internal/retention"
)

// UpstreamsData is the upstreams page: the upstreams each ecosystem's
// requests go to, as configured.
type UpstreamsData struct {
	Layout
	Ecosystems []UpstreamEcosystem
	Summary    StatusSummary
}

// UpstreamEcosystem is one ecosystem on the upstreams page.
type UpstreamEcosystem struct {
	Name      string
	Upstreams []UpstreamRow
	// Key is the ecosystem as the database, metrics and config name it.
	Key string
	// Status is the worst status of the ecosystem's upstreams.
	Status UpstreamStatus
	// Cache and Policy describe the ecosystem rather than one upstream.
	Cache  *EcosystemCache
	Policy EcosystemPolicy
}

// UpstreamRow is one configured upstream. It names where clients reach it
// and the config key that sets it, but not its URL or whether credentials
// apply: /ui has no auth of its own, so that would list internal hosts for
// anyone who can reach the proxy.
type UpstreamRow struct {
	// Setting is the config key that sets the upstream, such as
	// upstream.apk, and Name the entry's key in it for a map.
	Setting, Name string
	// Path is where clients reach the upstream through the proxy.
	Path string
	// Status is how the upstream's recent requests went.
	Status UpstreamStatus

	// host is the upstream's host, used to look up its status. It is not
	// rendered.
	host string
}

func (r UpstreamRow) namedRepository() bool {
	return strings.HasPrefix(r.Setting, "upstream.repositories.")
}

func (s *Server) handleUpstreams(w http.ResponseWriter, r *http.Request) {
	data := UpstreamsData{
		Layout:     s.layoutFor(r),
		Ecosystems: upstreamEcosystems(s.cfg.BaseURL, &s.cfg.Upstream),
	}
	upstreamStatuses(data.Ecosystems, s.activity, s.breakers.snapshot(), s.rateLimits.Holds(), time.Now())
	sortUpstreamsByActivity(data.Ecosystems)
	data.Summary = statusSummary(data.Ecosystems)

	// The 60-second snapshot the analytics page reads, so a page load costs
	// no query of its own. Without it the page still shows the statuses.
	stats, err := s.ecoStats.Get(s.db)
	if err != nil {
		s.logger.Error("failed to get ecosystem stats", "error", err)
	}
	snap, err := prom.Gather()
	if err != nil {
		s.logger.Error("failed to gather runtime metrics", "error", err)
	}
	ecosystemCaches(data.Ecosystems, stats, snap)
	ecosystemPolicies(data.Ecosystems, s.cooldown.current(), &s.cfg.Mirror, retention.Default, s.retentionRules())
	if err := s.templates.Render(w, "upstreams", data); err != nil {
		s.logger.Error("failed to render upstreams", "error", err)
	}
}

// sortUpstreamsByActivity puts non-idle ecosystems and rows first, even
// when a quiet or blocked upstream has no recent requests. An ecosystem's
// default upstreams stay before its named repositories'.
func sortUpstreamsByActivity(ecosystems []UpstreamEcosystem) {
	for _, eco := range ecosystems {
		rows := eco.Upstreams
		sort.SliceStable(rows, func(i, j int) bool {
			if a, b := rows[i].namedRepository(), rows[j].namedRepository(); a != b {
				return b
			}
			return rows[i].Status.Level != statusIdle && rows[j].Status.Level == statusIdle
		})
	}
	sort.SliceStable(ecosystems, func(i, j int) bool {
		return ecosystems[i].Status.Level != statusIdle && ecosystems[j].Status.Level == statusIdle
	})
}

// upstreamSetting is one config key on the upstreams page: a single URL
// or, with named set, a map of them. path is where it is served, with
// {name} for a map entry's key.
type upstreamSetting struct {
	key   string
	path  string
	url   string
	named map[string]string
	// count, when set, replaces the entries with one row naming how
	// many there are.
	count int
	// An entry that the repositories entry of its name sets with repoKey
	// is listed under that key.
	repoKey      string
	repositories map[string]config.RepositoryUpstreams
}

// upstreamEcosystems lists the upstreams u configures, per ecosystem.
// A map the proxy fills with a default when it is empty, such as
// upstream.apk, lists that default.
func upstreamEcosystems(baseURL string, u *config.UpstreamConfig) []UpstreamEcosystem {
	git := make(map[string]string, len(u.Git))
	for name, upstream := range u.Git {
		git[name] = upstream.URL
	}
	single := func(key, path, url string) upstreamSetting { return upstreamSetting{key: key, path: path, url: url} }
	repositories := func(key string) []upstreamSetting {
		eco := config.RepositoryEcosystems[slices.IndexFunc(config.RepositoryEcosystems, func(e config.RepositoryEcosystem) bool { return e.Key == key })]
		var settings []upstreamSetting
		for _, name := range slices.Sorted(maps.Keys(u.Repositories)) {
			repo := u.Repositories[name]
			if repo.URLs[eco.Key] == "" {
				continue
			}
			path := "/repo/" + name + "/" + key + "/"
			field := "upstream.repositories." + name + "."
			settings = append(settings, single(field+eco.Key, path, repo.URLs[eco.Key]), single(field+eco.DownloadKey, path, repo.URLs[eco.DownloadKey]))
		}
		return settings
	}
	named := func(key, path string, m map[string]string) upstreamSetting {
		return upstreamSetting{key: key, path: path, named: m}
	}
	// entries is a map that upstream.repositories entries can stand in for
	// with repoKey.
	entries := func(key, path, repoKey string, m map[string]string) upstreamSetting {
		return upstreamSetting{key: key, path: path, named: m, repoKey: repoKey, repositories: u.Repositories}
	}
	// The page has no auth, and Maven route prefixes name internal
	// packages: show only how many there are, like cooldown overrides.
	counted := func(key, path string, n int) upstreamSetting {
		return upstreamSetting{key: key, path: path, count: n}
	}
	groups := []struct {
		name, key string
		settings  []upstreamSetting
	}{
		{"npm", "npm", []upstreamSetting{single("upstream.npm", "/npm/", u.NPM), named("upstream.npm_routes", "/npm/", u.NPMRoutes)}},
		{"Cargo", "cargo", append([]upstreamSetting{single("upstream.cargo", "/cargo/", u.Cargo), single("upstream.cargo_download", "/cargo/", u.CargoDownload)}, repositories("cargo")...)},
		{"RubyGems", "gem", []upstreamSetting{single("upstream.gem", "/gem/", u.Gem)}},
		{"Go", "golang", []upstreamSetting{
			single("upstream.go", "/go/", u.Go),
			named("upstream.go_sumdbs", "/go/sumdb/{name}/", handler.GoSumDBs(u.GoSumDBs)),
			single("upstream.go_vulndb", "/go/vulndb/", u.GoVulnDB),
		}},
		{"Hex", "hex", []upstreamSetting{single("upstream.hex", "/hex/", u.Hex), single("upstream.hex_api", "/hex/", u.HexAPI)}},
		{"pub.dev", "pub", []upstreamSetting{single("upstream.pub", "/pub/", u.Pub)}},
		{"PyPI", "pypi", append([]upstreamSetting{single("upstream.pypi", "/pypi/", u.PyPI), single("upstream.pypi_download", "/pypi/", u.PyPIDownload)}, repositories("pypi")...)},
		{"Maven", "maven", []upstreamSetting{
			single("upstream.maven", "/maven/", u.Maven),
			entries("upstream.maven_repositories", "/maven/{name}/", "maven", u.MavenRepositories),
			counted("upstream.maven_routes", "/maven/", len(u.MavenRoutes)),
			single("upstream.gradle_plugin_portal", "/maven/", u.GradlePluginPortal),
		}},
		{"NuGet", "nuget", []upstreamSetting{single("upstream.nuget", "/nuget/", u.NuGet), single("upstream.nuget_search", "/nuget/", u.NuGetSearch)}},
		{"Composer", "composer", []upstreamSetting{
			single("upstream.composer", "/composer/", u.Composer),
			single("upstream.composer_repository", "/composer/", u.ComposerRepository),
			named("upstream.composer_routes", "/composer/", u.ComposerRoutes),
		}},
		{"Conan", "conan", []upstreamSetting{single("upstream.conan", "/conan/", u.Conan)}},
		{"Chef", "chef", []upstreamSetting{single("upstream.chef", "/chef/", u.Chef)}},
		{"Conda", "conda", []upstreamSetting{single("upstream.conda", "/conda/", u.Conda)}},
		{"CRAN", "cran", []upstreamSetting{single("upstream.cran", "/cran/", u.CRAN)}},
		{"Julia", "julia", []upstreamSetting{single("upstream.julia", "/julia/", u.Julia)}},
		{"Swift", "swift", []upstreamSetting{single("upstream.swift", "/swift/", u.Swift)}},
		{"Homebrew", "homebrew", []upstreamSetting{
			single("upstream.homebrew_api", "/homebrew/", u.HomebrewAPI),
			// Bottles are served by the container handler (see
			// handler.RegisterHomebrewArtifacts).
			single("upstream.homebrew_artifact", "/v2/homebrew/core/", u.HomebrewArtifact),
		}},
		{"OCI", "oci", []upstreamSetting{single("upstream.oci_default", "/v2/", u.OCIDefault), entries("upstream.oci", "/v2/upstream/{name}/", "oci", u.OCI)}},
		{"Helm", "helm", []upstreamSetting{entries("upstream.helm", "/helm/{name}/", "helm", u.Helm)}},
		{"Alpine", "alpine", []upstreamSetting{entries("upstream.apk", "/apk/{name}/", "apk", handler.APKRepositories(u.APK))}},
		{"Arch Linux", "arch", []upstreamSetting{entries("upstream.arch", "/arch/{name}/", "arch", handler.ArchRepositories(u.Arch))}},
		{"FreeBSD", "freebsd", []upstreamSetting{entries("upstream.freebsd", "/freebsd/{name}/", "freebsd", handler.FreeBSDRepositories(u.FreeBSD))}},
		{"Terraform", "terraform", []upstreamSetting{named("upstream.terraform", "/terraform/providers/{name}/", handler.TerraformRegistries(u.Terraform))}},
		{"Debian", "deb", []upstreamSetting{single("upstream.debian", "/debian/", u.Debian), entries("upstream.debian_repositories", "/debian/{name}/", "debian", u.DebianRepositories)}},
		{"RPM", "rpm", []upstreamSetting{single("upstream.rpm", "/rpm/", u.RPM)}},
		{"Generic", "generic", []upstreamSetting{entries("upstream.generic", "/generic/{name}/", "generic", u.Generic)}},
		{"Git", "git", []upstreamSetting{entries("upstream.git", "/git/{name}/", "git", git)}},
		{"OSV", "osv", []upstreamSetting{single("upstream.osv", "/osv/v1/", u.OSV)}},
	}
	base := strings.TrimSuffix(baseURL, "/")
	ecosystems := make([]UpstreamEcosystem, 0, len(groups))
	for _, group := range groups {
		var rows []UpstreamRow
		for _, setting := range group.settings {
			rows = append(rows, setting.rows(base)...)
		}
		if len(rows) > 0 {
			ecosystems = append(ecosystems, UpstreamEcosystem{Name: group.name, Key: group.key, Upstreams: rows})
		}
	}
	return ecosystems
}

// rows lists the setting's upstreams, map entries sorted by name, leaving
// out empty ones.
func (s upstreamSetting) rows(base string) []UpstreamRow {
	row := func(name string) UpstreamRow {
		rawURL := s.url
		if s.named != nil {
			rawURL = s.named[name]
		}
		setting, label := s.key, name
		if s.repositories[name].Has(s.repoKey) {
			setting, label = "upstream.repositories."+name+"."+s.repoKey, ""
		}
		return UpstreamRow{
			host:    urlHost(rawURL),
			Setting: setting,
			Name:    label,
			// Names are configured unescaped; clients send reserved
			// characters in them path-escaped.
			Path: base + strings.ReplaceAll(s.path, "{name}", url.PathEscape(name)),
		}
	}
	if s.count > 0 {
		if s.count == 1 {
			return []UpstreamRow{row("1 route")}
		}
		return []UpstreamRow{row(fmt.Sprintf("%d routes", s.count))}
	}
	if s.named == nil {
		if s.url == "" {
			return nil
		}
		return []UpstreamRow{row("")}
	}
	names := make([]string, 0, len(s.named))
	for name := range s.named {
		names = append(names, name)
	}
	sort.Strings(names)
	rows := make([]UpstreamRow, 0, len(names))
	for _, name := range names {
		rows = append(rows, row(name))
	}
	return rows
}

// urlHost returns the lower-cased host of rawURL, or "" when it has none.
func urlHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// upstreamHosts returns the hosts of every upstream the upstreams page
// lists, for UpstreamActivity to track.
func upstreamHosts(u *config.UpstreamConfig) []string {
	var hosts []string
	for _, eco := range upstreamEcosystems("", u) {
		for _, row := range eco.Upstreams {
			if row.host != "" {
				hosts = append(hosts, row.host)
			}
		}
	}
	return hosts
}
