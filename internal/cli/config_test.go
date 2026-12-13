package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func configFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigCheck(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"typo.yaml", "cooldwon: {}", "did you mean \"cooldown\""},
		{"git.json", `{"upstream":{"git":{"internal":{"url":"https://git.example.org","repso":[]}}}}`, "upstream.git.internal.repso"},
		{"deny.yaml", "denylist:\n  packages:\n    - purl: pkg:npm/foo@1.0.0\n      resan: bad", "denylist.packages[0].resan"},
		{"bad.json", `{"database":{"driver":"unsupported"}}`, "invalid database.driver"},
		{"multiple.yml", "listen: ':8080'\n---\ncooldwon: {}", "single YAML document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := configFile(t, tc.name, tc.body)
			for _, args := range [][]string{{"config", "validate", "-config", path}, {"-T", "-q", "-c", path}} {
				r := runCLI(t, nil, args...)
				if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, tc.want) {
					t.Fatalf("%v: %+v", args, r)
				}
			}
		})
	}
}

func TestConfigWarnings(t *testing.T) {
	path := configFile(t, "config.yaml", "storage:\n  path: ./artifacts\n")
	env := []string{"PROXY_CACHE_METADATA=typo"}
	r := runCLI(t, env, "config", "test", "-c", path)
	if r.code != 0 || r.stdout != "" || !strings.Contains(r.stderr, "PROXY_CACHE_METADATA") || !strings.Contains(r.stderr, "deprecated") {
		t.Fatalf("%+v", r)
	}
	r = runCLI(t, env, "-tq", "-c", path)
	if r.code != 0 || r.output() != "" {
		t.Fatalf("%+v", r)
	}
}

func TestConfigDump(t *testing.T) {
	path := configFile(t, "config.yaml", `
listen: ":1234"
log: {level: warn}
upstream:
  npm: https://user:secret@example.org/npm?token=secret
  auth:
    https://example.org/:
      type: basic
      username: secret
      password: secret
scanning:
  enabled: true
  signing_key: secret
  scanners:
    - name: primary
      url: https://scanner.example.org/check?key=secret
      headers: {Authorization: secret}
`)
	env := []string{"PROXY_LISTEN=:4567", "PROXY_LOG_LEVEL=debug", "PROXY_HOSTED_TOKEN=secret", "PROXY_PROJECTS_TOKEN=secret", "PROXY_DATABASE_URL=host=db password=secret"}
	for _, args := range [][]string{{"config", "dump", "--config", path, "-listen", ":8081"}, {"-T", "-c", path, "--listen=:8081"}} {
		r := runCLI(t, env, args...)
		if r.code != 0 || strings.Contains(r.output(), "secret") || !strings.Contains(r.stdout, "[redacted]") {
			t.Fatalf("dump failed or exposed credentials, exit %d", r.code)
		}
		var cfg struct {
			Listen   string
			Log      struct{ Level string }
			Upstream struct{ NPM string }
			Database struct{ Driver string }
		}
		if err := json.Unmarshal([]byte(r.stdout), &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Listen != ":8081" || cfg.Log.Level != "debug" || cfg.Database.Driver != "sqlite" || cfg.Upstream.NPM != "https://example.org/npm" {
			t.Fatalf("unexpected settings: %+v", cfg)
		}
	}
}
