package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/config"
)

// An upstream.repositories entry for an ecosystem with a named map is
// served where the map's entries are, and the upstreams page lists it
// under its key in the entry.
func TestRepositoryEntryServedAsNamedMapEntry(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "served "+r.URL.Path)
	}))
	t.Cleanup(upstream.Close)
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Upstream.Repositories = map[string]config.RepositoryUpstreams{
			"tools": {URLs: map[string]string{"generic": upstream.URL}, GenericPaths: []string{"releases/**"}},
		}
	})

	if status, body := request(t, http.MethodGet, cfg.BaseURL+"/generic/tools/releases/v1/notes.txt", "", nil); status != http.StatusOK || body != "served /releases/v1/notes.txt" {
		t.Errorf("listed path: status %d, body %q", status, body)
	}
	if status, _ := request(t, http.MethodGet, cfg.BaseURL+"/generic/tools/admin", "", nil); status != http.StatusNotFound {
		t.Errorf("path outside generic_paths: status %d, want 404", status)
	}
	status, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/upstreams", "", nil)
	if status != http.StatusOK || !strings.Contains(body, "upstream.repositories.tools.generic") || strings.Contains(body, "upstream.generic · tools") {
		t.Errorf("upstreams page doesn't list the entry under upstream.repositories.tools.generic: status %d", status)
	}
}

func TestUpstreamEcosystemsListRepositoryEntriesUnderTheirKey(t *testing.T) {
	u := config.Default().Upstream
	u.MavenRepositories = map[string]string{"legacy": "https://legacy.example.com/maven"}
	u.Repositories = map[string]config.RepositoryUpstreams{
		"grails": {URLs: map[string]string{"maven": "https://repo.grails.org/grails/restricted"}},
	}
	if err := u.Validate(); err != nil {
		t.Fatal(err)
	}
	var settings []string
	for _, e := range upstreamEcosystems("http://proxy.test", &u) {
		if e.Key != "maven" {
			continue
		}
		for _, row := range e.Upstreams {
			if strings.HasPrefix(row.Path, "http://proxy.test/maven/") && row.Path != "http://proxy.test/maven/" {
				settings = append(settings, row.Setting+" "+row.Name+" "+row.Path)
			}
		}
	}
	want := []string{
		"upstream.repositories.grails.maven  http://proxy.test/maven/grails/",
		"upstream.maven_repositories legacy http://proxy.test/maven/legacy/",
	}
	if strings.Join(settings, "\n") != strings.Join(want, "\n") {
		t.Errorf("maven rows:\n%s\nwant\n%s", strings.Join(settings, "\n"), strings.Join(want, "\n"))
	}
}
