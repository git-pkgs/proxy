//go:build !windows

package cli

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// syncBuffer is a bytes.Buffer the helper process's output is copied into
// while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestServeReloadsDenylistOnSIGHUP checks that serve reloads its
// configuration file's denylist on SIGHUP, rejects one that fails
// validation, and keeps serving either way.
func TestServeReloadsDenylistOnSIGHUP(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("finding a free port: %v", err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "proxy.yaml")
	writeConfig := func(entries ...string) {
		t.Helper()
		config := "listen: " + addr + "\n" +
			"storage:\n  url: file://" + filepath.ToSlash(filepath.Join(dir, "store")) + "\n" +
			"database:\n  path: " + filepath.Join(dir, "proxy.db") + "\n" +
			"denylist:\n  packages:\n"
		for _, entry := range entries {
			config += "    - " + entry + "\n"
		}
		if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("pkg:npm/left-pad@1.3.0")

	cmd := helperCommand(dir, nil, []string{"serve", "-config", configPath})
	var output syncBuffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting proxy: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	healthy := func() bool {
		resp, err := http.Get("http://" + addr + "/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		deadline := time.Now().Add(serveStartTimeout)
		for !done() {
			if time.Now().After(deadline) {
				t.Fatalf("no %s within %s\n%s", what, serveStartTimeout, output.String())
			}
			time.Sleep(serveStartPoll)
		}
	}
	waitFor("/health", healthy)

	hangUp := func(want string) {
		t.Helper()
		before := strings.Count(output.String(), want)
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		waitFor(want, func() bool { return strings.Count(output.String(), want) > before })
		if !healthy() {
			t.Fatalf("proxy stopped serving after SIGHUP\n%s", output.String())
		}
	}

	if err := os.WriteFile(configPath, []byte(`upstream: {auth: {"https://registry.example": {type: bearer, tokne: DUMMY}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	hangUp("denylist reload rejected")
	if !strings.Contains(output.String(), "tokne") {
		t.Fatal(output.String())
	}
	writeConfig("pkg:npm/left-pad@1.3.0", "pkg:rubygems/rails@7.0.0")
	hangUp("denylist reload rejected")
	writeConfig("pkg:npm/left-pad@1.3.0", "pkg:npm/left-pad@1.3.1")
	hangUp("reloaded denylist")
	if !strings.Contains(output.String(), "entries=2") {
		t.Errorf("reload did not log the new entry count\n%s", output.String())
	}
}

func startControlledProxy(t *testing.T, dir, path string, env []string) (*exec.Cmd, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	cmd := helperCommand(dir, env, []string{"serve", "-c", path, "--listen", addr})
	var output syncBuffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	deadline := time.Now().Add(serveStartTimeout)
	for {
		resp, err := http.Get("http://" + addr + "/health")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server failed to start: %s", output.String())
		}
		time.Sleep(serveStartPoll)
	}
	return cmd, addr
}

func TestControlSocket(t *testing.T) {
	// Keep the path below the Unix socket length limit on macOS.
	dir, err := os.MkdirTemp("/tmp", "proxy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "control.sock")
	env := []string{"PROXY_CONTROL_SOCKET=" + socket}
	path := filepath.Join(dir, "proxy.yaml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("denylist: {packages: ['pkg:npm/left-pad@1.3.0']}\n")
	cmd, addr := startControlledProxy(t, dir, path, env)
	info, err := os.Stat(socket)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected socket: %v %v", info, err)
	}
	diff := func() string {
		t.Helper()
		r := runCLI(t, []string{"PROXY_LOG_LEVEL=debug"}, "config", "diff", "--control-socket", socket)
		if r.code != 0 {
			t.Fatal(r.output())
		}
		return r.stdout
	}
	if r := runCLI(t, env, "serve"); r.code != 1 || !strings.Contains(r.stderr, "control socket") {
		t.Fatalf("second server: %+v", r)
	}
	if got := diff(); !strings.Contains(got, "No configuration changes") {
		t.Fatal(got)
	}
	const changed = `listen: ":9000"
denylist: {packages: ['pkg:npm/left-pad@1.3.1']}
cooldown: {exempt: ['pkg:npm/example@1.0.0']}
hosted: {token: private-value}
`
	write(changed)
	before := diff()
	if before != `Reloadable:
  denylist.packages: entries changed
  cooldown.exempt: 0 -> 1
Restart required:
  hosted.token
` || before != diff() {
		t.Fatalf("unexpected diff: %s", before)
	}
	r := runCLI(t, env, "reload")
	if r.code != 0 || !strings.Contains(r.stdout, "Reloaded") || !strings.Contains(r.stdout, "Restart required") {
		t.Fatal(r.output())
	}
	pending := diff()
	if !strings.Contains(pending, "hosted.token") || strings.Contains(pending, "Reloadable") {
		t.Fatal(pending)
	}
	write("denylist: {packges: []}")
	if r := runCLI(t, env, "reload"); r.code != 1 || !strings.Contains(r.stderr, "packges") {
		t.Fatal(r.output())
	}
	resp, err := http.Get("http://" + addr + "/npm/left-pad/-/left-pad-1.3.1.tgz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatal(resp.Status)
	}
	write(changed + "log: {level: debug}\n")
	if got := diff(); strings.Contains(got, "Reloadable") || !strings.Contains(got, "log.level") {
		t.Fatal(got)
	}
	write("denylist: {packages: ['pkg:npm/left-pad@1.3.2']}\n")
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(serveStartTimeout)
	for strings.Contains(diff(), "Reloadable") {
		if time.Now().After(deadline) {
			t.Fatal("diff did not reflect SIGHUP")
		}
		time.Sleep(serveStartPoll)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatal("control socket left behind")
	}
}

func TestControlSocketRefusesSharedDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, nil, "serve", "--control-socket", filepath.Join(dir, "proxy.sock"))
	if r.code != 1 || !strings.Contains(r.stderr, "private directory") {
		t.Fatal(r.output())
	}
}

func TestReloadUpstreamCredentials(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "proxy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	headers := make(chan http.Header, 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	env := []string{"PROXY_CONTROL_SOCKET=" + filepath.Join(dir, "control.sock")}
	path := filepath.Join(dir, "proxy.yaml")
	write := func(auth, extra string) {
		t.Helper()
		body := fmt.Sprintf("upstream:\n  allow_loopback: true\n  npm: %s\n  auth:\n    '%s': {%s}\n%s", upstream.URL, upstream.URL, auth, extra)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("type: bearer, token: initial", "")
	cmd, addr := startControlledProxy(t, dir, path, env)
	check := func(name, token string) {
		t.Helper()
		resp, err := http.Get("http://" + addr + "/npm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		select {
		case h := <-headers:
			if h.Get("Authorization") != "Bearer "+token {
				t.Fatal("wrong upstream credentials")
			}
		case <-time.After(time.Second):
			t.Fatalf("no upstream request, proxy returned %s", resp.Status)
		}
	}
	check("one", "initial")
	const rotated = "type: bearer, token: replacement"
	write(rotated, "")
	diff := func() string {
		t.Helper()
		r := runCLI(t, env, "config", "diff")
		if r.code != 0 || strings.Contains(r.output(), "replacement") {
			t.Fatal("diff failed or exposed token")
		}
		return r.stdout
	}
	if got := diff(); got != "Reloadable:\n  upstream.auth: credentials changed\n" {
		t.Fatal(got)
	}
	check("two", "initial")
	if r := runCLI(t, env, "reload"); r.code != 0 || !strings.Contains(r.stdout, "Rotated upstream credentials") || strings.Contains(r.output(), "replacement") {
		t.Fatal("expected a redacted rotation confirmation")
	}
	check("three", "replacement")
	if got := diff(); got != "No configuration changes.\n" {
		t.Fatal(got)
	}
	write("type: bearer, token: rejected", "denylist: {packages: ['pkg:rubygems/rails@7.0.0']}")
	if r := runCLI(t, env, "reload"); r.code != 1 {
		t.Fatal("expected rejection")
	}
	check("four", "replacement")
	write("type: basic, username: changed, password: other", "")
	if r := runCLI(t, env, "reload"); r.code != 0 || !strings.Contains(r.stdout, "Restart required:\n  upstream.auth") {
		t.Fatal(r.output())
	}
	check("five", "replacement")
	write("type: bearer, token: final", "")
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(serveStartTimeout)
	for diff() != "No configuration changes.\n" {
		if time.Now().After(deadline) {
			t.Fatal("SIGHUP did not rotate credentials")
		}
		time.Sleep(serveStartPoll)
	}
	check("six", "final")
}
