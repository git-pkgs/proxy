//go:build !windows

package cli

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func operationDir(t *testing.T) (string, string, []string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "proxy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir, filepath.Join(dir, "config.json"), []string{"PROXY_CONTROL_SOCKET=" + filepath.Join(dir, "control.sock")}
}

func TestControlOperations(t *testing.T) {
	dir, path, env := operationDir(t)
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"access_log":{"path":"access.log"}}`)
	startControlledProxy(t, dir, path, env)
	run := func(args ...string) string {
		t.Helper()
		r := runCLI(t, env, args...)
		if r.code != 0 {
			t.Fatal(r.output())
		}
		return r.stdout
	}
	write(`{"access_log":{"path":"access.log"},"disabled_ecosystems":[]}`)
	if got := run("config", "diff"); !strings.Contains(got, "No configuration changes") {
		t.Fatal(got)
	}
	write(`{"access_log":{"path":"access.log"},"cooldown":{"default":"3d","profiles":{"added":{"default":"1d"}}}}`)
	if got := run("config", "diff"); !strings.Contains(got, "policies changed") || !strings.Contains(got, "Restart required:\n  cooldown.profiles") {
		t.Fatal(got)
	}
	run("reload")
	if got := run("config", "diff"); strings.Contains(got, "Reloadable") || !strings.Contains(got, "cooldown.profiles") {
		t.Fatal(got)
	}
}

func TestStaleControlSocket(t *testing.T) {
	dir, path, env := operationDir(t)
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "control.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	startControlledProxy(t, dir, path, env)
	if r := runCLI(t, env, "config", "diff"); r.code != 0 {
		t.Fatal(r.output())
	}
}

func TestExpiredReload(t *testing.T) {
	c := new(configControl)
	if reply := c.run("reload", time.Now().Add(-time.Second)); reply.Error != "control request expired" {
		t.Fatal(reply)
	}
}
