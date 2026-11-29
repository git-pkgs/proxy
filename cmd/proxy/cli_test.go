package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/database"
)

const (
	cliHelperEnv     = "PROXY_TEST_CLI"
	cliHelperArgsEnv = "PROXY_TEST_CLI_ARGS"
)

// TestCLIHelperProcess is not a test: runCLI re-executes the test binary
// with cliHelperEnv set so main() runs with the arguments in cliHelperArgsEnv.
func TestCLIHelperProcess(*testing.T) {
	if os.Getenv(cliHelperEnv) != "1" {
		return
	}
	os.Args = []string{"proxy"}
	if args := os.Getenv(cliHelperArgsEnv); args != "" {
		os.Args = append(os.Args, strings.Split(args, "\n")...)
	}
	main()
	os.Exit(0)
}

type cliResult struct {
	stdout, stderr string
	code           int
}

func (r cliResult) output() string { return r.stdout + r.stderr }

// runCLI runs proxy with args in a helper process. PROXY_* variables of the
// test environment are dropped; env adds the ones the invocation needs.
func runCLI(t *testing.T, env []string, args ...string) cliResult {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCLIHelperProcess$")
	cmd.Dir = t.TempDir()
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PROXY_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	cmd.Env = append(cmd.Env, cliHelperEnv+"=1", cliHelperArgsEnv+"="+strings.Join(args, "\n"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	result := cliResult{}
	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("proxy %v: %v", args, err)
	}
	result.stdout, result.stderr = stdout.String(), stderr.String()
	return result
}

func emptyStatsDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proxy.db")
	db, err := database.OpenOrCreate(path)
	if err != nil {
		t.Fatalf("creating database: %v", err)
	}
	if err := db.MigrateSchema(); err != nil {
		t.Fatalf("migrating database: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("closing database: %v", err)
	}
	return path
}

func TestCLIInvocations(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	db := emptyStatsDatabase(t)
	srv, _ := hostedTestServer(t, http.StatusOK, `{"ecosystem":"npm","name":"request","artifacts":[]}`)
	mirrorStore := []string{"-storage-url", "file://" + filepath.Join(dir, "store"), "-database-path", filepath.Join(dir, "mirror.db")}

	tests := []struct {
		name string
		args []string
		env  []string
		code int
		// stdout and output are substrings wanted in stdout and in stdout
		// and stderr together.
		stdout string
		output []string
	}{
		{name: "version", args: []string{"-version"}, stdout: "proxy dev (unknown)\n"},
		{name: "version two dashes", args: []string{"--version"}, stdout: "proxy dev (unknown)\n"},
		{name: "serve version", args: []string{"serve", "-version"}, stdout: "proxy dev (unknown)\n"},
		{name: "serve version two dashes", args: []string{"serve", "--version"}, stdout: "proxy dev (unknown)\n"},

		{name: "help -h", args: []string{"-h"}, output: []string{"serve", "stats", "mirror", "hosted"}},
		{name: "help -help", args: []string{"-help"}, output: []string{"serve", "stats", "mirror", "hosted"}},
		{name: "help --help", args: []string{"--help"}, output: []string{"serve", "stats", "mirror", "hosted"}},
		{name: "serve help", args: []string{"serve", "-h"}, output: []string{"listen", "base-url", "PROXY_LISTEN"}},
		{name: "stats help", args: []string{"stats", "-help"}, output: []string{"popular", "recent", "json"}},
		{name: "mirror help", args: []string{"mirror", "--help"}, output: []string{"sbom", "dry-run", "concurrency"}},

		{name: "unknown flag", args: []string{"-nope"}, code: 2},
		{name: "serve unknown flag", args: []string{"serve", "-nope"}, code: 2},
		{name: "stats unknown flag", args: []string{"stats", "--nope"}, code: 2},
		{name: "mirror unknown flag", args: []string{"mirror", "-nope"}, code: 2},

		{name: "default serve config", args: []string{"-config", missing}, code: 1, output: []string{"error loading config"}},
		{name: "serve config equals", args: []string{"serve", "--config=" + missing}, code: 1, output: []string{"error loading config"}},
		{name: "default serve flag applied", args: []string{"-database-driver", "bogus"}, code: 1,
			output: []string{`invalid database.driver "bogus"`}},
		{name: "serve flag applied", args: []string{"serve", "-listen", ":0", "--database-driver=bogus"}, code: 1,
			output: []string{`invalid database.driver "bogus"`}},
		{name: "serve env applied", args: []string{"serve"}, env: []string{"PROXY_DATABASE_DRIVER=bogus"}, code: 1,
			output: []string{`invalid database.driver "bogus"`}},

		{name: "stats missing database", args: []string{"stats", "-database-path", missing}, code: 1,
			output: []string{"database not found: " + missing}},
		{name: "stats missing database equals", args: []string{"stats", "--database-path=" + missing}, code: 1,
			output: []string{"database not found: " + missing}},
		{name: "stats postgres without url", args: []string{"stats", "-database-driver", "postgres"}, code: 1,
			output: []string{"database-url is required"}},
		{name: "stats json", args: []string{"stats", "-json", "-database-path", db}, stdout: `"packages": 0`},
		{name: "stats text", args: []string{"stats", "-database-path", db, "-popular", "5", "--recent=3"}, stdout: "Cache Statistics"},
		{name: "stats database from env", args: []string{"stats", "--json"}, env: []string{"PROXY_DATABASE_PATH=" + db},
			stdout: `"packages": 0`},

		{name: "mirror without source", args: []string{"mirror"}, code: 1, output: []string{"provide PURLs or --sbom"}},
		{name: "mirror missing sbom", args: []string{"mirror", "-sbom", missing}, code: 1, output: []string{"error reading SBOM"}},
		{name: "mirror bad platform", args: []string{"mirror", "-platform", "bogus", "pkg:npm/lodash@4.17.21"}, code: 1,
			output: []string{"error:"}},
		{name: "mirror dry run", args: append([]string{"mirror", "-dry-run", "-concurrency", "2"}, append(mirrorStore, "pkg:npm/lodash@4.17.21")...),
			stdout: "Would mirror 1 package versions"},
		{name: "mirror dry run two dashes", args: append([]string{"mirror", "--dry-run", "--latest=false"}, append(mirrorStore, "pkg:npm/lodash@4.17.21")...),
			stdout: "Would mirror 1 package versions"},

		{name: "hosted without command", args: []string{"hosted"}, code: 1, output: []string{"usage: proxy hosted <push|list|delete>"}},
		{name: "hosted unknown command", args: []string{"hosted", "bogus"}, code: 1, output: []string{"usage: proxy hosted <push|list|delete>"}},
		{name: "hosted push too few", args: []string{"hosted", "push", "npm"}, code: 1, output: []string{"usage: proxy hosted push"}},
		{name: "hosted push unknown flag", args: []string{"hosted", "push", "-nope"}, code: 1},
		{name: "hosted push without token", args: []string{"hosted", "push", "npm", "request", "1.0.0", missing}, code: 1,
			output: []string{"PROXY_HOSTED_TOKEN must be set"}},
		{name: "hosted list", args: []string{"hosted", "list", "-url", srv.URL, "npm", "request"}, stdout: "VERSION"},
		{name: "hosted list url equals", args: []string{"hosted", "list", "--url=" + srv.URL, "npm", "request"}, stdout: "VERSION"},
		{name: "hosted list url from env", args: []string{"hosted", "list", "npm", "request"}, env: []string{"PROXY_URL=" + srv.URL},
			stdout: "VERSION"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runCLI(t, tt.env, tt.args...)
			if got.code != tt.code {
				t.Fatalf("proxy %v exited with status %d, want %d\nstdout:\n%s\nstderr:\n%s", tt.args, got.code, tt.code, got.stdout, got.stderr)
			}
			if !strings.Contains(got.stdout, tt.stdout) {
				t.Errorf("proxy %v stdout = %q, want it to contain %q", tt.args, got.stdout, tt.stdout)
			}
			for _, want := range tt.output {
				if !strings.Contains(got.output(), want) {
					t.Errorf("proxy %v output does not contain %q:\n%s", tt.args, want, got.output())
				}
			}
		})
	}
}
