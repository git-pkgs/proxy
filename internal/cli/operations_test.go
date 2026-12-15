//go:build !windows

package cli

import (
	"net"
	"os"
	"path/filepath"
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
