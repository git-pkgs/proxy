package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/retention"
)

func TestCacheLimits(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.MaxSize = "10GB"
	cfg.Storage.Retention = config.RetentionConfig{
		Default:       "30d",
		Ecosystems:    map[string]string{"rpm": "1d", "npm": "7d"},
		Packages:      map[string]string{"pkg:npm/internal-secret-name": "90d"},
		SweepInterval: "1h",
		KeepLatest:    3,
		Metadata:      "90d",
	}
	cfg.Upstream.Git = map[string]config.GitUpstream{"up": {URL: "https://git.example.org"}}
	cfg.Git.MaxSize = "20GB"
	if err := cfg.Git.Validate(); err != nil {
		t.Fatal(err)
	}
	reg := testRetentionRegistry()
	rules, err := cfg.RetentionRules(reg)
	if err != nil {
		t.Fatal(err)
	}

	got := cacheLimits(cfg, reg, &rules, 1<<30)
	if got.MaxSize != "10.0 GB" || got.Used != "10.0%" {
		t.Errorf("max size = %q, used %q", got.MaxSize, got.Used)
	}
	r := got.Retention
	if !r.Enabled || r.Default != "30d" || r.SweepInterval != "1h" || r.KeepLatest != 3 || r.Metadata != "90d" || r.PackageOverrides != 1 {
		t.Errorf("retention = %+v", r)
	}
	if r.Covered != "generic, npm, oci, rpm" {
		t.Errorf("covered = %q", r.Covered)
	}
	want := []RetentionOverride{{"npm", "7d"}, {"rpm", "1d"}}
	if len(r.Ecosystems) != len(want) || r.Ecosystems[0] != want[0] || r.Ecosystems[1] != want[1] {
		t.Errorf("ecosystem overrides = %+v, want %+v", r.Ecosystems, want)
	}
	if got.Git == nil || got.Git.MaxSize != "20.0 GB" || got.Git.MaxRepoSize != "5.0 GB" {
		t.Errorf("git limits = %+v", got.Git)
	}
}

func TestCacheLimitsUnset(t *testing.T) {
	cfg := &config.Config{}
	reg := testRetentionRegistry()
	rules, err := cfg.RetentionRules(reg)
	if err != nil {
		t.Fatal(err)
	}
	got := cacheLimits(cfg, reg, &rules, 1<<30)
	if got.MaxSize != "" || got.Used != "" || got.Retention.Enabled || got.Retention.Default != "" || got.Git != nil {
		t.Errorf("limits without settings = %+v", got)
	}

	// Pruning the records of evicted versions evicts no file.
	rules.Metadata = 24 * time.Hour
	got = cacheLimits(cfg, reg, &rules, 0)
	if got.Retention.Enabled || got.Retention.Metadata != "1d" {
		t.Errorf("retention with only metadata = %+v", got.Retention)
	}

	// No ecosystem registered: the default reaches none.
	rules = retention.Rules{Default: time.Hour}
	if got := cacheLimits(cfg, retention.NewRegistry(), &rules, 0); got.Retention.Enabled {
		t.Errorf("retention without a registered ecosystem = %+v", got.Retention)
	}
}

func TestDashboardShowsCacheLimits(t *testing.T) {
	cfg, _ := startGitTestServer(t, func(cfg *config.Config) {
		cfg.Storage.MaxSize = "10GB"
		cfg.Storage.Retention.Ecosystems = map[string]string{"rpm": "1d"}
		cfg.Storage.Retention.Packages = map[string]string{"pkg:npm/internal-secret-name": "90d"}
	})
	status, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/", "", nil)
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	for _, want := range []string{`id="cache-limits"`, "Max size:", "10.0 GB", "rpm:", ">1d<", "Package overrides:", "Retention covers", "rpm"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard lacks %q", want)
		}
	}
	// The UI has no auth, so package rules are only counted.
	if strings.Contains(body, "internal-secret-name") {
		t.Error("dashboard names a package override")
	}

	status, body = request(t, http.MethodGet, cfg.BaseURL+"/ui/upstreams", "", nil)
	if status != http.StatusOK {
		t.Fatalf("upstreams status %d", status)
	}
	for _, want := range []string{"Retention 1d (ecosystem override)", "Retention off (default)"} {
		if !strings.Contains(body, want) {
			t.Errorf("upstreams page lacks %q", want)
		}
	}
}

func TestDashboardSaysNothingIsEvicted(t *testing.T) {
	cfg, _ := startGitTestServer(t, func(*config.Config) {})
	_, body := request(t, http.MethodGet, cfg.BaseURL+"/ui/", "", nil)
	if !strings.Contains(body, "Cached files are never evicted") {
		t.Error("dashboard doesn't say nothing is evicted")
	}
	_, body = request(t, http.MethodGet, cfg.BaseURL+"/ui/upstreams", "", nil)
	if strings.Contains(body, "Retention") {
		t.Error("upstreams page shows retention without any rule")
	}
}
