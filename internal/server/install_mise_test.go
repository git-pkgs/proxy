package server

import (
	"html"
	"slices"
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/config"
)

func miseInstructions(t *testing.T, cfg *config.Config) (string, bool) {
	t.Helper()
	cfg.BaseURL = "https://proxy.example"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	regs := installRegistries(cfg)
	i := slices.IndexFunc(regs, func(r RegistryConfig) bool { return r.Name == "mise" })
	if i < 0 {
		return "", false
	}
	return html.UnescapeString(string(regs[i].Instructions)), true
}

func TestInstallPageHasNoMiseSectionWithoutGenericUpstreams(t *testing.T) {
	if got, ok := miseInstructions(t, config.Default()); ok {
		t.Errorf("mise section without upstream.generic: %s", got)
	}
}

func TestInstallPageMiseSnippetForTheDefaultUpstreams(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.GenericDefaults = true
	got, ok := miseInstructions(t, cfg)
	if !ok {
		t.Fatal("no mise section with upstream.generic_defaults")
	}
	for _, want := range []string{
		"[settings]\n" +
			`go.download_mirror = "https://proxy.example/generic/golang"` + "\n" +
			`node.mirror_url = "https://proxy.example/generic/nodejs/dist/"` + "\n",
		"[settings.url_replacements]\n" +
			`"https://archive.apache.org/" = "https://proxy.example/generic/apache/"` + "\n" +
			`"regex:^https://github\\.com/([^/]+)/([^/]+)/releases/download/(.+)" = "https://proxy.example/generic/github/$1/$2/releases/download/$3"` + "\n" +
			`"regex:^https://api\\.github\\.com/(.*)" = "https://proxy.example/generic/github-api/$1"` + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("mise snippet lacks\n%s\ngot\n%s", want, got)
		}
	}
}

// The snippet goes by what an upstream points at, not by its name, and lists
// only the configured ones.
func TestInstallPageMiseSnippetFollowsTheConfiguredUpstreams(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.Generic = map[string]string{
		"node":  "https://nodejs.org/",
		"tools": "https://downloads.example/files",
	}
	got, ok := miseInstructions(t, cfg)
	if !ok {
		t.Fatal("no mise section with upstream.generic")
	}
	for _, want := range []string{
		`node.mirror_url = "https://proxy.example/generic/node/dist/"`,
		`"https://downloads.example/files/" = "https://proxy.example/generic/tools/"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("mise snippet lacks %s, got\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"go.download_mirror", "github", "apache"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("mise snippet mentions %s, which is not configured:\n%s", unwanted, got)
		}
	}
}

func TestInstallPageMiseSnippetOmitsAnEmptySettingsTable(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.Generic = map[string]string{"tools": "https://downloads.example"}
	got, _ := miseInstructions(t, cfg)
	if strings.Contains(got, "[settings]\n") || !strings.Contains(got, "[settings.url_replacements]\n") {
		t.Errorf("want only the url_replacements table, got\n%s", got)
	}
}

func TestInstallPageMiseSnippetEscapesHTML(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.Generic = map[string]string{"tools": "https://downloads.example/a<b>"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	cfg.BaseURL = "https://proxy.example"
	regs := installRegistries(cfg)
	i := slices.IndexFunc(regs, func(r RegistryConfig) bool { return r.Name == "mise" })
	if i < 0 {
		t.Fatal("no mise section with upstream.generic")
	}
	if strings.Contains(string(regs[i].Instructions), "<b>") {
		t.Errorf("unescaped upstream URL in %s", regs[i].Instructions)
	}
}

func TestInstallPageMiseSnippetEscapesUpstreamNames(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.Generic = map[string]string{"my tools#1": "https://downloads.example"}
	got, ok := miseInstructions(t, cfg)
	if !ok {
		t.Fatal("no mise section with upstream.generic")
	}
	want := `"https://downloads.example/" = "https://proxy.example/generic/my%20tools%231/"`
	if !strings.Contains(got, want) {
		t.Errorf("mise snippet lacks %s, got\n%s", want, got)
	}
}

func TestInstallPageMiseSnippetNamesAnUpstreamURLOnce(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.Generic = map[string]string{
		"node":   "https://nodejs.org",
		"nodejs": "https://nodejs.org/",
		"gh":     "https://github.com",
		"github": "https://github.com",
		"a":      "https://example.com/tools",
		"b":      "https://example.com/tools",
	}
	got, ok := miseInstructions(t, cfg)
	if !ok {
		t.Fatal("no mise section")
	}
	for _, want := range []string{
		`node.mirror_url = "https://proxy.example/generic/node/dist/"`,
		`= "https://proxy.example/generic/gh/$1/$2/releases/download/$3"`,
		`"https://example.com/tools/" = "https://proxy.example/generic/a/"`,
	} {
		if n := strings.Count(got, want); n != 1 {
			t.Errorf("snippet has %q %d times, want once:\n%s", want, n, got)
		}
	}
	for _, name := range []string{"nodejs", "github", "b"} {
		if unwanted := "/generic/" + name + "/"; strings.Contains(got, unwanted) {
			t.Errorf("snippet has a second entry %q for an upstream URL:\n%s", unwanted, got)
		}
	}
}
