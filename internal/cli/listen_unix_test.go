//go:build !windows

package cli

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestServeOnUnixSocket checks that serve replaces a stale socket file,
// serves on the socket with the default mode, refuses a second server on
// the same path, reports the path in status and removes the socket on exit.
func TestServeOnUnixSocket(t *testing.T) {
	dir, path, env := operationDir(t)
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "proxy.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}

	args := []string{"serve", "-c", path, "--listen", "unix:" + socket, "--base-url", "https://proxy.example.com"}
	cmd := helperCommand(dir, env, args)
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
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}
	deadline := time.Now().Add(serveStartTimeout)
	for {
		resp, err := client.Get("http://proxy/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("health: %s", resp.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server failed to start: %v\n%s", err, output.String())
		}
		time.Sleep(serveStartPoll)
	}
	if !strings.Contains(output.String(), "listen="+socket) {
		t.Errorf("startup log does not name the socket:\n%s", output.String())
	}

	info, err := os.Stat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode = %v, want socket with 0660", info.Mode())
	}

	second := runCLI(t, nil, args...)
	if second.code != 1 || !strings.Contains(second.stderr, "listen socket") {
		t.Fatalf("second server: %s", second.output())
	}

	status := runCLI(t, env, "status")
	if status.code != 0 || !strings.Contains(status.stdout, "Listen: "+socket+"\n") {
		t.Fatalf("status: %s", status.output())
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("serve: %v\n%s", err, output.String())
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket left behind: %v", err)
	}
}

func TestServeOnUnixSocketNeedsBaseURL(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "proxy.sock")
	r := runCLI(t, nil, "serve", "--listen", "unix:"+socket)
	if r.code != 1 || !strings.Contains(r.stderr, "base_url is required") {
		t.Fatal(r.output())
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket created for an invalid configuration: %v", err)
	}
}
