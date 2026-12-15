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

func TestDumpPreservesDistinctScopes(t *testing.T) {
	path := configFile(t, "config.json", `{"upstream":{"auth":{
        "https://registry.example/a?key=secret2":{"type":"basic","username":"name","password":"secret"},
        "https://registry.example/a?key=secret1":{"type":"bearer","token":"secret"}
    }}}`)
	var first string
	for range 3 {
		r := runCLI(t, nil, "config", "dump", "-c", path)
		if r.code != 0 || strings.Contains(r.stdout, "secret") {
			t.Fatalf("dump failed or exposed a secret: %s", r.stderr)
		}
		var got struct {
			Upstream struct {
				Auth map[string]struct{ Type string }
			}
		}
		if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
			t.Fatal(err)
		}
		auth := got.Upstream.Auth
		if len(auth) != 2 || auth["https://registry.example/a"].Type != "bearer" || auth["https://registry.example/a [2]"].Type != "basic" {
			t.Fatal("redaction lost or reordered scopes")
		}
		if first != "" && r.stdout != first {
			t.Fatal("inconsistent dump")
		}
		first = r.stdout
	}
}

func TestDumpPreservesQualifiedPackage(t *testing.T) {
	const purl = "pkg:maven/org.example/foo?repository_url=https://repo.example"
	path := configFile(t, "config.yaml", "cooldown:\n  packages:\n    '"+purl+"': 1d\n")
	r := runCLI(t, nil, "config", "dump", "-c", path)
	if r.code != 0 || !strings.Contains(r.stdout, purl) {
		t.Fatalf("lost repository qualifier: %s", r.output())
	}
}

func TestConfigKeyCase(t *testing.T) {
	path := configFile(t, "config.json", `{"Listen":":9000","Storage":{"PATH":"./store"},"Log":{"LEVEL":"debug"}}`)
	r := runCLI(t, nil, "config", "dump", "-c", path)
	if r.code != 0 || !strings.Contains(r.stdout, `"listen": ":9000"`) || !strings.Contains(r.stdout, `"level": "debug"`) || !strings.Contains(r.stderr, "deprecated") {
		t.Fatalf("unexpected JSON settings: %s", r.output())
	}
	path = configFile(t, "config.yaml", "Listen: ':9000'\n")
	if r := runCLI(t, nil, "config", "test", "-c", path); r.code != 1 || !strings.Contains(r.stderr, "unknown configuration key") {
		t.Fatalf("expected unknown YAML key: %s", r.output())
	}
}

func TestGroupedConfigFlags(t *testing.T) {
	path := configFile(t, "flags.yaml", "log: {level: invalid}")
	for _, args := range [][]string{{"-tc", path}, {"-tqc" + path}, {"config", "test", "-c" + path}, {"-t", "-config", path}} {
		if r := runCLI(t, nil, args...); r.code != 1 || !strings.Contains(r.stderr, "invalid log level") {
			t.Fatalf("%v: %+v", args, r)
		}
	}
}

func TestInvalidScannerURLRedacted(t *testing.T) {
	path := configFile(t, "scanner.yaml", `scanning:
  enabled: true
  signing_key: key
  scanners:
    - name: scanner
      url: https://user:private@scanner.example.org:invalid/check?token=private
`)
	r := runCLI(t, nil, "-T", "-c", path)
	if r.code != 1 || strings.Contains(r.output(), "private") || !strings.Contains(r.stderr, "absolute URL") {
		t.Fatal("expected a redacted validation error")
	}
}

func TestConfigDiagnosticCredentials(t *testing.T) {
	for _, body := range []string{
		`upstream: {auth: {"https://repo.example": DUMMY}}`,
		`upstream: {"https://user:DUMMY@repo.example": {type: bearer}}`,
	} {
		r := runCLI(t, nil, "-T", "-c", configFile(t, "config.yaml", body))
		if r.code != 1 || strings.Contains(r.output(), "DUMMY") {
			t.Fatal(r.output())
		}
	}
	path := configFile(t, "config.yaml", `cooldown:
  packages:
    "pkg:maven/org.example/foo?repository_url=https://user:DUMMY@repo.example&classifier=test": 1d
    "pkg:maven/org.example/bar?repository_url=https%3A%2F%2Fuser%3ADUMMY%40repo.example": 2d`)
	r := runCLI(t, nil, "config", "dump", "-c", path)
	if r.code != 0 || strings.Contains(r.output(), "DUMMY") || !strings.Contains(r.stdout, "classifier=test") {
		t.Fatal(r.output())
	}
}

func TestGroupedConfigNamedLikeCommand(t *testing.T) {
	path := configFile(t, "config", `{"listen":":9001","listen":":9002"}`)
	cmd := helperCommand(filepath.Dir(path), nil, []string{"-tc", "config"})
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "configuration is valid") {
		t.Fatalf("%v: %s", err, out)
	}
}
