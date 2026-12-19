package cli

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

const (
	cliHelperEnv     = "PROXY_TEST_CLI"
	cliHelperArgsEnv = "PROXY_TEST_CLI_ARGS"

	serveStartTimeout = 30 * time.Second
	serveStartPoll    = 100 * time.Millisecond
)

// runMain runs the CLI with args as cmd/proxy does and exits with its status.
func runMain(args ...string) {
	os.Exit(Run(args, Build{Version: "dev", Commit: "unknown"}))
}

// TestCLIHelperProcess is not a test: runCLI re-executes the test binary
// with cliHelperEnv set so Run gets the arguments in cliHelperArgsEnv.
func TestCLIHelperProcess(*testing.T) {
	if os.Getenv(cliHelperEnv) != "1" {
		return
	}
	var args []string
	if joined := os.Getenv(cliHelperArgsEnv); joined != "" {
		args = strings.Split(joined, "\n")
	}
	runMain(args...)
}

type cliResult struct {
	stdout, stderr string
	code           int
}

func (r cliResult) output() string { return r.stdout + r.stderr }

// helperCommand builds the helper process that runs proxy with args in dir.
// PROXY_* variables of the test environment are dropped; env adds the ones
// the invocation needs.
func helperCommand(dir string, env, args []string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestCLIHelperProcess$")
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PROXY_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	cmd.Env = append(cmd.Env, cliHelperEnv+"=1", cliHelperArgsEnv+"="+strings.Join(args, "\n"))
	return cmd
}

// runCLI runs proxy with args in a helper process.
func runCLI(t *testing.T, env []string, args ...string) cliResult {
	t.Helper()
	cmd := helperCommand(t.TempDir(), env, args)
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
		{name: "unknown dotted flag", args: []string{"-test.v=true", "-version"}, code: 2},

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

		{name: "git cache-dir", args: []string{"git", "cache-dir", "github", "https://github.com/"}, stdout: "github-996e1f71\n"},
		{name: "git cache-dir invalid url", args: []string{"git", "cache-dir", "internal", "ssh://git.example"}, code: 1,
			output: []string{"only http and https are supported"}},
		{name: "git cache-dir invalid name", args: []string{"git", "cache-dir", "../up", "https://git.example"}, code: 1,
			output: []string{`invalid upstream.git name "../up"`}},
		{name: "git cache-dir missing url", args: []string{"git", "cache-dir", "github"}, code: 1, output: []string{"accepts 2 arg(s)"}},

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

func TestCLIAddedByCobra(t *testing.T) {
	dir := t.TempDir()
	srv, _ := hostedTestServer(t, http.StatusOK, `{"ecosystem":"npm","name":"request","artifacts":[]}`)
	mirrorStore := []string{"-storage-url", "file://" + filepath.Join(dir, "store"), "-database-path", filepath.Join(dir, "mirror.db")}

	tests := []struct {
		name   string
		args   []string
		code   int
		output []string
	}{
		{name: "help command", args: []string{"help"}, output: []string{"serve", "stats", "mirror", "hosted", "completion"}},
		{name: "help for a command", args: []string{"help", "mirror"}, output: []string{"--sbom", "--dry-run"}},
		{name: "help for a nested command", args: []string{"help", "hosted", "push"}, output: []string{"--url", "<ecosystem>"}},
		{name: "hosted help", args: []string{"hosted", "push", "-h"}, output: []string{"--url"}},
		{name: "completion", args: []string{"completion", "bash"}, output: []string{"bash completion"}},
		{name: "completion single-dash flag", args: []string{"completion", "bash", "-no-descriptions"}, output: []string{"bash completion"}},
		{name: "command after flags", args: append(slices.Clone(mirrorStore), "mirror", "-dry-run", "pkg:npm/lodash@4.17.21"),
			output: []string{"Would mirror 1 package versions"}},
		{name: "flags after arguments", args: append([]string{"mirror", "pkg:npm/lodash@4.17.21", "-dry-run"}, mirrorStore...),
			output: []string{"Would mirror 1 package versions"}},
		{name: "hosted flags after arguments", args: []string{"hosted", "list", "npm", "request", "-url", srv.URL},
			output: []string{"VERSION"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runCLI(t, nil, tt.args...)
			if got.code != tt.code {
				t.Fatalf("proxy %v exited with status %d, want %d\n%s", tt.args, got.code, tt.code, got.output())
			}
			for _, want := range tt.output {
				if !strings.Contains(got.output(), want) {
					t.Errorf("proxy %v output does not contain %q:\n%s", tt.args, want, got.output())
				}
			}
		})
	}
}

// proxy with flags and no command is how the Docker image and most service
// files start the server. A word that is not a command is ignored.
func TestCLIDefaultCommandServes(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("finding a free port: %v", err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	dir := t.TempDir()
	args := []string{"-listen", addr, "--storage-url=file://" + filepath.ToSlash(filepath.Join(dir, "store")),
		"-database-path", filepath.Join(dir, "proxy.db"), "server"}
	cmd := helperCommand(dir, nil, args)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting proxy: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	deadline := time.Now().Add(serveStartTimeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + "/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(serveStartPoll)
	}
	t.Fatalf("proxy %v did not serve /health within %s\n%s", args, serveStartTimeout, output.String())
}

func TestRootIncludesCompletion(t *testing.T) {
	if subcommand(Root(Build{}), "completion") == nil {
		t.Fatal("Root() has no completion command, so no man page is generated for it")
	}
}

func TestPrepareArgs(t *testing.T) {
	tests := []struct {
		args, want []string
	}{
		{nil, []string{}},
		{[]string{"-listen", ":3000"}, []string{"--listen", ":3000"}},
		{[]string{"--listen=:3000", "-version"}, []string{"--listen=:3000", "--version"}},
		{[]string{"serve", "-log-level=debug"}, []string{"serve", "--log-level=debug"}},
		{[]string{"stats", "-json", "-popular", "5"}, []string{"stats", "--json", "--popular", "5"}},
		{[]string{"hosted", "push", "-url", "-json", "npm"}, []string{"hosted", "push", "--url", "-json", "npm"}},
		{[]string{"mirror", "pkg:npm/a", "-dry-run", "--", "-latest"}, []string{"mirror", "pkg:npm/a", "--dry-run", "--", "-latest"}},
		{[]string{"stats", "-h", "-nope"}, []string{"stats", "-h", "--nope"}},
		{[]string{"-test.v=true"}, []string{"--test.v=true"}},
		{[]string{"-config", "x", "mirror", "-dry-run", "pkg:npm/a"}, []string{"--config", "x", "mirror", "--dry-run", "pkg:npm/a"}},
		{[]string{"-config", "stats", "-json"}, []string{"--config", "stats", "--json"}},
		{[]string{"server", "stats", "-popular", "5"}, []string{"server", "stats", "--popular", "5"}},
		{[]string{"completion", "bash", "-no-descriptions"}, []string{"completion", "bash", "--no-descriptions"}},
		{[]string{"-help"}, []string{"--help"}},
	}
	for _, tt := range tests {
		got := prepareArgs(Root(Build{}), tt.args)
		if got == nil || !slices.Equal(got, tt.want) {
			t.Errorf("prepareArgs(%q) = %q, want %q", tt.args, got, tt.want)
		}
	}
}
