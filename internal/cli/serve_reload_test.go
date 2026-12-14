//go:build !windows

package cli

import (
	"bytes"
	"net"
	"net/http"
	"os"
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

	writeConfig("pkg:npm/left-pad@1.3.0", "pkg:rubygems/rails@7.0.0")
	hangUp("denylist reload rejected")
	writeConfig("pkg:npm/left-pad@1.3.0", "pkg:npm/left-pad@1.3.1")
	hangUp("reloaded denylist")
	if !strings.Contains(output.String(), "entries=2") {
		t.Errorf("reload did not log the new entry count\n%s", output.String())
	}
}
