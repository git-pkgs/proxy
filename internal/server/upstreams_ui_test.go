package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/httpclient"
)

func TestUpstreamsPage(t *testing.T) {
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Upstream.Debian = "https://deb.example.org/debian"
		cfg.Upstream.DebianRepositories = map[string]string{"security": "https://security.example.org/debian-security"}
		cfg.Upstream.Helm = map[string]string{"charts": "https://charts.example.org"}
		cfg.Upstream.Auth = map[string]config.AuthConfig{
			"https://charts.example.org": {Type: "bearer", Token: "chart-token-secret"},
		}
	})

	if _, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/", "", nil); !strings.Contains(body, `href="/ui/upstreams"`) {
		t.Error("navigation doesn't link the upstreams page")
	}
	status, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/upstreams", "", nil)
	if status != http.StatusOK {
		t.Fatalf("status %d\n%s", status, body)
	}
	for _, want := range []string{
		cfg.BaseURL + "/debian/",
		cfg.BaseURL + "/debian/security/",
		cfg.BaseURL + "/helm/charts/",
		cfg.BaseURL + "/npm/",
		// upstream.apk is empty, so the page lists the repository the proxy
		// serves by default.
		cfg.BaseURL + "/apk/alpine/",
		// So is the checksum database with upstream.go_sumdbs empty.
		cfg.BaseURL + "/go/sumdb/sum.golang.org/",
		cfg.BaseURL + "/v2/homebrew/core/",
		"upstream.debian_repositories · security",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page doesn't show %q", want)
		}
	}
	for _, hidden := range []string{"deb.example.org", "security.example.org", "charts.example.org", "registry.npmjs.org", "dl-cdn.alpinelinux.org", "chart-token-secret", "bearer"} {
		if strings.Contains(body, hidden) {
			t.Errorf("page shows %q", hidden)
		}
	}
}

func TestUpstreamEcosystems(t *testing.T) {
	u := config.Default().Upstream
	u.NPM = "https://user:url-password@npm.example.org/registry?token=query-secret#frag"
	u.Generic = map[string]string{
		"files":    "https://files.example.org/base",
		"my files": "https://morefiles.example.org/base",
	}
	u.Git = map[string]config.GitUpstream{"github": {URL: "https://github.com"}}
	u.GoSumDBs = map[string]string{"sum.example.org": "https://sum.example.org"}
	u.MavenRepositories = map[string]string{"internal": "https://maven.example.org/releases"}
	u.MavenRoutes = map[string]string{"com.example": "internal", "com.example.legacy": "deny"}
	u.Auth = map[string]config.AuthConfig{
		"https://npm.example.org":   {Type: "basic", Username: "basic-user", Password: "basic-secret"},
		"https://files.example.org": {Type: "header", HeaderName: "X-Api-Key", HeaderValue: "header-secret"},
	}
	ecosystems := upstreamEcosystems("http://proxy.test/", &u)

	rows := map[string]UpstreamRow{}
	for _, e := range ecosystems {
		for _, row := range e.Upstreams {
			rows[row.Setting+" "+row.Name] = row
		}
	}
	// host is what the status is looked up by: no userinfo, no path.
	for key, want := range map[string]UpstreamRow{
		"upstream.npm ":                            {Setting: "upstream.npm", Path: "http://proxy.test/npm/", host: "npm.example.org"},
		"upstream.generic files":                   {Setting: "upstream.generic", Name: "files", Path: "http://proxy.test/generic/files/", host: "files.example.org"},
		"upstream.generic my files":                {Setting: "upstream.generic", Name: "my files", Path: "http://proxy.test/generic/my%20files/", host: "morefiles.example.org"},
		"upstream.git github":                      {Setting: "upstream.git", Name: "github", Path: "http://proxy.test/git/github/", host: "github.com"},
		"upstream.go_sumdbs sum.example.org":       {Setting: "upstream.go_sumdbs", Name: "sum.example.org", Path: "http://proxy.test/go/sumdb/sum.example.org/", host: "sum.example.org"},
		"upstream.maven_routes 2 routes":           {Setting: "upstream.maven_routes", Name: "2 routes", Path: "http://proxy.test/maven/"},
		"upstream.arch archlinux":                  {Setting: "upstream.arch", Name: "archlinux", Path: "http://proxy.test/arch/archlinux/", host: "geo.mirror.pkgbuild.com"},
		"upstream.freebsd freebsd":                 {Setting: "upstream.freebsd", Name: "freebsd", Path: "http://proxy.test/freebsd/freebsd/", host: "pkg.freebsd.org"},
		"upstream.cargo_download ":                 {Setting: "upstream.cargo_download", Path: "http://proxy.test/cargo/", host: "static.crates.io"},
		"upstream.homebrew_api ":                   {Setting: "upstream.homebrew_api", Path: "http://proxy.test/homebrew/", host: "formulae.brew.sh"},
		"upstream.homebrew_artifact ":              {Setting: "upstream.homebrew_artifact", Path: "http://proxy.test/v2/homebrew/core/", host: "ghcr.io"},
		"upstream.terraform registry.opentofu.org": {Setting: "upstream.terraform", Name: "registry.opentofu.org", Path: "http://proxy.test/terraform/providers/registry.opentofu.org/", host: "registry.opentofu.org"},
	} {
		if got := rows[key]; got != want {
			t.Errorf("%s = %+v, want %+v", key, got, want)
		}
	}
	if _, ok := rows["upstream.go_sumdbs sum.golang.org"]; ok {
		t.Error("lists the default checksum database although upstream.go_sumdbs replaces it")
	}
	// The page has no auth; groupId prefixes name internal packages.
	if _, ok := rows["upstream.maven_routes com.example"]; ok {
		t.Error("lists a Maven route prefix")
	}
	if _, ok := rows["upstream.helm "]; ok {
		t.Error("lists an empty upstream.helm")
	}
	for _, e := range ecosystems {
		if len(e.Upstreams) == 0 {
			t.Errorf("lists %s without upstreams", e.Name)
		}
	}
}

func TestUpstreamEcosystemsSortNames(t *testing.T) {
	u := config.Default().Upstream
	u.Generic = map[string]string{}
	for _, name := range []string{"d", "b", "e", "a", "c", "f", "h", "g"} {
		u.Generic[name] = "https://" + name + ".example.org"
	}
	for _, e := range upstreamEcosystems("http://proxy.test", &u) {
		if e.Name != "Generic" {
			continue
		}
		var names []string
		for _, row := range e.Upstreams {
			names = append(names, row.Name)
		}
		if got := strings.Join(names, ""); got != "abcdefgh" {
			t.Errorf("generic upstreams in order %q", got)
		}
	}
}

func TestUpstreamsPageShowsNoSecrets(t *testing.T) {
	u := config.Default().Upstream
	u.NPM = "https://user:url-password@npm.example.org?token=query-secret#frag-secret"
	u.Generic = map[string]string{"files": "https://files.example.org"}
	u.Auth = map[string]config.AuthConfig{
		"https://npm.example.org":   {Type: "basic", Username: "basic-user", Password: "basic-secret"},
		"https://files.example.org": {Type: "header", HeaderName: "X-Api-Key", HeaderValue: "header-secret"},
		"https://pypi.org":          {Type: "bearer", Token: "bearer-secret"},
	}
	w := httptest.NewRecorder()
	if err := (&Templates{}).Render(w, "upstreams", UpstreamsData{Ecosystems: upstreamEcosystems("http://proxy.test", &u)}); err != nil {
		t.Fatal(err)
	}
	body := w.Body.String()
	for _, secret := range []string{"url-password", "user@", "query-secret", "frag-secret", "basic-user", "basic-secret", "X-Api-Key", "header-secret", "bearer-secret"} {
		if strings.Contains(body, secret) {
			t.Errorf("page shows %q", secret)
		}
	}
	// The hosts and which of them have credentials attached aren't shown
	// either: /ui has no auth of its own. ("header" is in the layout.)
	for _, hidden := range []string{"npm.example.org", "files.example.org", "pypi.org", "basic", "bearer", "auth:"} {
		if strings.Contains(body, hidden) {
			t.Errorf("page shows %q", hidden)
		}
	}
	if !strings.Contains(body, "http://proxy.test/generic/files/") {
		t.Error("page doesn't show the generic upstream's path")
	}
}

func TestUpstreamEcosystemsTerraformHostnames(t *testing.T) {
	u := config.Default().Upstream
	u.Terraform = map[string]string{"Registry.Example.ORG": "https://registry.example.org/"}
	var paths []string
	for _, e := range upstreamEcosystems("http://proxy.test", &u) {
		if e.Name != "Terraform" {
			continue
		}
		for _, row := range e.Upstreams {
			paths = append(paths, row.Path)
		}
	}
	if want := "http://proxy.test/terraform/providers/registry.example.org/"; len(paths) != 1 || paths[0] != want {
		t.Errorf("terraform paths %q, want [%q]", paths, want)
	}
}

// Requests through the proxy reach the page's lights: a failing upstream
// shows red, one never asked shows no traffic, and neither shows its host.
func TestUpstreamsPageShowsStatus(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Upstream.NPM = failing.URL
	})

	request(t, http.MethodGet, cfg.BaseURL+"/npm/left-pad", "", nil)
	status, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/upstreams", "", nil)
	if status != http.StatusOK {
		t.Fatalf("status %d\n%s", status, body)
	}
	npm := section(t, body, `id="ecosystem-npm"`)
	if !strings.Contains(npm, `data-status="error"`) || !strings.Contains(npm, "requests failed in the last 15 minutes") || !strings.Contains(npm, "HTTP 503") {
		t.Errorf("npm section doesn't show the failing upstream:\n%s", npm)
	}
	if cargo := section(t, body, `id="ecosystem-cargo"`); !strings.Contains(cargo, `data-status="idle"`) || strings.Contains(cargo, `data-status="error"`) {
		t.Errorf("cargo section isn't shown as without traffic:\n%s", cargo)
	}
	if summary := section(t, body, `id="upstream-summary"`); !strings.Contains(summary, `data-status="error"`) || !strings.Contains(summary, "Problems with 1 ecosystem") {
		t.Errorf("summary doesn't show the problem:\n%s", summary)
	}
	if host := strings.TrimPrefix(failing.URL, "http://"); strings.Contains(body, host) {
		t.Errorf("page shows the upstream host %s", host)
	}
}

func TestUpstreamsPageShowsRecentActivityFirst(t *testing.T) {
	files := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(files.Close)
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Upstream.Generic = map[string]string{
			"a-idle":   "https://a.example.org",
			"b-idle":   "https://b.example.org",
			"c-active": files.URL,
		}
	})

	request(t, http.MethodGet, cfg.BaseURL+"/generic/c-active/tool.tar.gz", "", nil)
	status, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/upstreams", "", nil)
	if status != http.StatusOK {
		t.Fatalf("status %d\n%s", status, body)
	}
	previous := -1
	for _, marker := range []string{
		`id="ecosystem-generic"`,
		"/generic/c-active/",
		"/generic/a-idle/",
		"/generic/b-idle/",
		`id="ecosystem-npm"`,
		`id="ecosystem-cargo"`,
	} {
		pos := strings.Index(body, marker)
		if pos <= previous {
			t.Fatalf("%q is missing or out of order", marker)
		}
		previous = pos
	}
}

func TestSortUpstreamsByActivityKeepsNonIdleFirst(t *testing.T) {
	now := time.Now()
	idle := upstreamStatus(upstreamSignals{}, now)
	open := upstreamStatus(upstreamSignals{breakerOpen: true}, now)
	quiet := upstreamStatus(upstreamSignals{activity: httpclient.HostActivity{LastSuccess: now.Add(-time.Hour)}}, now)
	recent := upstreamStatus(upstreamSignals{activity: httpclient.HostActivity{Requests: 1}}, now)
	ecosystems := []UpstreamEcosystem{
		{Key: "idle", Upstreams: []UpstreamRow{{Status: idle}}},
		{Key: "open", Upstreams: []UpstreamRow{{Name: "idle", Status: idle}, {Name: "open", Status: open}}},
		{Key: "quiet", Upstreams: []UpstreamRow{{Status: quiet}}},
		{Key: "recent", Upstreams: []UpstreamRow{{Status: recent}}},
	}
	for i := range ecosystems {
		ecosystems[i].Status = worstStatus(ecosystems[i].Upstreams)
	}

	sortUpstreamsByActivity(ecosystems)

	var keys []string
	for _, eco := range ecosystems {
		keys = append(keys, eco.Key)
		if eco.Key == "open" && eco.Upstreams[0].Name != "open" {
			t.Error("upstream with open breaker should precede the idle upstream")
		}
	}
	if want := []string{"open", "quiet", "recent", "idle"}; !slices.Equal(keys, want) {
		t.Errorf("ecosystems in order %v, want %v", keys, want)
	}
}

func TestSortUpstreamsByActivityKeepsDefaultUpstreamsFirst(t *testing.T) {
	now := time.Now()
	idle := upstreamStatus(upstreamSignals{}, now)
	recent := upstreamStatus(upstreamSignals{activity: httpclient.HostActivity{Requests: 1}}, now)
	rows := []UpstreamRow{
		{Setting: "upstream.cargo", Status: idle},
		{Setting: "upstream.cargo_download", Status: recent},
		{Setting: "upstream.repositories.corp.cargo", Status: idle},
		{Setting: "upstream.repositories.zeta.cargo", Status: recent},
	}
	ecosystems := []UpstreamEcosystem{{Key: "cargo", Upstreams: rows}}

	sortUpstreamsByActivity(ecosystems)

	var settings []string
	for _, row := range ecosystems[0].Upstreams {
		settings = append(settings, row.Setting)
	}
	want := []string{"upstream.cargo_download", "upstream.cargo", "upstream.repositories.zeta.cargo", "upstream.repositories.corp.cargo"}
	if !slices.Equal(settings, want) {
		t.Errorf("rows in order %v, want %v", settings, want)
	}
}

func TestUpstreamsPageListsActiveRepositoryAfterDefaults(t *testing.T) {
	corp := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(corp.Close)
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Upstream.Cargo = "https://index.cargo.invalid"
		cfg.Upstream.CargoDownload = "https://crates.cargo.invalid"
		cfg.Upstream.Repositories = map[string]config.RepositoryUpstreams{
			"corp": {URLs: map[string]string{"cargo": corp.URL + "/index", "cargo_download": corp.URL + "/crates"}},
		}
	})

	request(t, http.MethodGet, cfg.BaseURL+"/repo/corp/cargo/de/mo/demo", "", nil)
	status, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/upstreams", "", nil)
	if status != http.StatusOK {
		t.Fatalf("status %d\n%s", status, body)
	}
	cargo := section(t, body, `id="ecosystem-cargo"`)
	// The default upstreams are idle and corp's are not, so sorting by
	// activity alone would list corp first.
	if strings.Count(cargo, `data-status="idle"`) != 2 || strings.Count(cargo, `data-status="ok"`) != 3 {
		t.Fatalf("want two idle default upstreams and an active corp repository")
	}
	previous := -1
	for _, marker := range []string{"upstream.cargo<", "upstream.cargo_download<", "upstream.repositories.corp.cargo<"} {
		pos := strings.Index(cargo, marker)
		if pos <= previous {
			t.Fatalf("%q is missing or out of order", marker)
		}
		previous = pos
	}
}

// section returns body from marker to the next ecosystem card.
func section(t *testing.T, body, marker string) string {
	t.Helper()
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("page has no %s", marker)
	}
	rest := body[i+len(marker):]
	if j := strings.Index(rest, `id="ecosystem-`); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

func TestUpstreamEcosystemsListNamedRepositories(t *testing.T) {
	u := config.Default().Upstream
	u.Repositories = map[string]config.RepositoryUpstreams{
		"zeta": {URLs: map[string]string{"cargo": "https://cargo.zeta.example/index", "cargo_download": "https://crates.zeta.example"}},
		"corp": {URLs: map[string]string{
			"cargo": "https://cargo.corp.example/index", "cargo_download": "https://crates.corp.example",
			"pypi": "https://pypi.corp.example", "pypi_download": "https://files.corp.example",
		}},
	}
	var cargo, pypi []UpstreamRow
	for _, e := range upstreamEcosystems("http://proxy.test", &u) {
		switch e.Key {
		case "cargo":
			cargo = e.Upstreams
		case "pypi":
			pypi = e.Upstreams
		}
	}
	// The default upstreams first, then each repository's by name.
	want := []UpstreamRow{
		{Setting: "upstream.cargo", Path: "http://proxy.test/cargo/", host: "index.crates.io"},
		{Setting: "upstream.cargo_download", Path: "http://proxy.test/cargo/", host: "static.crates.io"},
		{Setting: "upstream.repositories.corp.cargo", Path: "http://proxy.test/repo/corp/cargo/", host: "cargo.corp.example"},
		{Setting: "upstream.repositories.corp.cargo_download", Path: "http://proxy.test/repo/corp/cargo/", host: "crates.corp.example"},
		{Setting: "upstream.repositories.zeta.cargo", Path: "http://proxy.test/repo/zeta/cargo/", host: "cargo.zeta.example"},
		{Setting: "upstream.repositories.zeta.cargo_download", Path: "http://proxy.test/repo/zeta/cargo/", host: "crates.zeta.example"},
	}
	if !slices.Equal(cargo, want) {
		t.Errorf("cargo rows = %+v\nwant %+v", cargo, want)
	}
	// zeta serves no PyPI index.
	var settings []string
	for _, row := range pypi {
		settings = append(settings, row.Setting)
	}
	if want := []string{"upstream.pypi", "upstream.pypi_download", "upstream.repositories.corp.pypi", "upstream.repositories.corp.pypi_download"}; !slices.Equal(settings, want) {
		t.Errorf("pypi rows = %v, want %v", settings, want)
	}
	if !slices.Contains(upstreamHosts(&u), "crates.zeta.example") {
		t.Error("a repository's upstream hosts aren't tracked for its status")
	}
}
