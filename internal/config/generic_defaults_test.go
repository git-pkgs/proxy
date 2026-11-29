package config

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func loadGenericDefaults(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg.LoadFromEnv()
	return cfg, cfg.Validate()
}

// TestGenericDefaultsAreOptIn checks that /generic serves nothing nobody
// configured unless generic_defaults is set.
func TestGenericDefaultsAreOptIn(t *testing.T) {
	cfg, err := loadGenericDefaults(t, "upstream:\n  generic:\n    tools: https://tools.example.com\n")
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if want := map[string]string{"tools": "https://tools.example.com"}; !maps.Equal(cfg.Upstream.Generic, want) {
		t.Errorf("generic = %v, want %v", cfg.Upstream.Generic, want)
	}

	cfg = Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(cfg.Upstream.Generic) != 0 {
		t.Errorf("default generic = %v, want none", cfg.Upstream.Generic)
	}
}

// TestGenericDefaultsAddTheDefaultUpstreams checks that generic_defaults adds
// the default upstreams next to the configured ones, and that a configured
// upstream keeps its URL under a default's name.
func TestGenericDefaultsAddTheDefaultUpstreams(t *testing.T) {
	cfg, err := loadGenericDefaults(t, `
upstream:
  generic_defaults: true
  generic:
    tools: https://tools.example.com
    golang: https://go.example.com/dl
`)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	want := map[string]string{
		"github":     "https://github.com",
		"github-api": "https://api.github.com",
		"apache":     "https://archive.apache.org",
		"nodejs":     "https://nodejs.org",
		"golang":     "https://go.example.com/dl",
		"tools":      "https://tools.example.com",
	}
	if !maps.Equal(cfg.Upstream.Generic, want) {
		t.Errorf("generic = %v, want %v", cfg.Upstream.Generic, want)
	}
	if got := DefaultGenericUpstreams["golang"]; got != "https://dl.google.com/go" {
		t.Errorf("default golang upstream = %q; a configured upstream must not change the defaults", got)
	}

	// Validating again changes nothing.
	if err := cfg.Validate(); err != nil {
		t.Fatalf("second Validate: %v", err)
	}
	if !maps.Equal(cfg.Upstream.Generic, want) {
		t.Errorf("generic after a second Validate = %v, want %v", cfg.Upstream.Generic, want)
	}
}

// TestGenericDefaultsFromEnv checks the environment variable, without any
// generic upstream in the file.
func TestGenericDefaultsFromEnv(t *testing.T) {
	t.Setenv("PROXY_UPSTREAM_GENERIC_DEFAULTS", "true")
	cfg, err := loadGenericDefaults(t, "listen: \":8080\"\n")
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !maps.Equal(cfg.Upstream.Generic, DefaultGenericUpstreams) {
		t.Errorf("generic = %v, want %v", cfg.Upstream.Generic, DefaultGenericUpstreams)
	}
}

// TestGenericDefaultsTakePathsAndPatterns checks that generic_paths and
// generic_artifacts may name a default upstream, and that credentials for a
// default upstream need generic_paths like any other.
func TestGenericDefaultsTakePathsAndPatterns(t *testing.T) {
	const auth = `
  auth:
    "https://api.github.com":
      type: bearer
      token: t
`
	if _, err := loadGenericDefaults(t, "upstream:\n  generic_defaults: true\n"+auth); err == nil {
		t.Error("credentials for a default upstream without generic_paths were accepted")
	}
	cfg, err := loadGenericDefaults(t, `
upstream:
  generic_defaults: true
  generic_paths:
    github-api: ["repos/*/*/releases/**"]
  generic_artifacts:
    apache: ['dist/(?P<name>ant)/(?P<version>[^/]+)/(?P<file>[^/]+)']
`+auth)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !GenericPathAllowed(cfg.Upstream.GenericPaths["github-api"], "repos/jqlang/jq/releases/latest") {
		t.Error("generic_paths for a default upstream was not applied")
	}

	// Without generic_defaults the same names are unknown.
	if _, err := loadGenericDefaults(t, "upstream:\n  generic_paths:\n    github-api: [\"repos/**\"]\n"); err == nil {
		t.Error("generic_paths for an upstream that isn't configured was accepted")
	}
}

// TestGenericDefaultsWithHostedPackages checks that the defaults don't claim
// the name hosted generic files are served under.
func TestGenericDefaultsWithHostedPackages(t *testing.T) {
	if _, taken := DefaultGenericUpstreams[HostedGenericRepository]; taken {
		t.Errorf("a default generic upstream is named %q", HostedGenericRepository)
	}
}
