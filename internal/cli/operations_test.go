//go:build !windows

package cli

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	cmd, addr := startControlledProxy(t, dir, path, env)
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
	write("{")
	if got := run("status"); !strings.Contains(got, addr) {
		t.Fatal(got)
	}
	log := filepath.Join(dir, "access.log")
	if err := os.Rename(log, log+".old"); err != nil {
		t.Fatal(err)
	}
	run("reopen")
	resp, err := http.Get("http://" + addr + "/after-rotation")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	run("quit")
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(data), "/after-rotation") {
		t.Fatalf("new log: %s %v", data, err)
	}
	if r := runCLI(t, env, "status"); r.code == 0 {
		t.Fatal("status succeeded after shutdown")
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
	if r := runCLI(t, env, "status"); r.code != 0 {
		t.Fatal(r.output())
	}
}

func TestQuitDrainsRequests(t *testing.T) {
	dir, path, env := operationDir(t)
	started, release := make(chan struct{}, 1), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		http.NotFound(w, r)
	}))
	defer registry.Close()
	defer resume()
	body := fmt.Sprintf(`{"upstream":{"allow_loopback":true,"npm":%q}}`, registry.URL)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	server, addr := startControlledProxy(t, dir, path, env)
	result := make(chan int, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/npm/held")
		if err != nil {
			result <- 0
			return
		}
		_ = resp.Body.Close()
		result <- resp.StatusCode
	}()
	select {
	case <-started:
	case <-time.After(serveStartTimeout):
		t.Fatal("upstream request never started")
	}
	quit := helperCommand(dir, env, []string{"quit"})
	if err := quit.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- quit.Wait() }()
	deadline := time.Now().Add(serveStartTimeout)
	for {
		if _, err := os.Stat(filepath.Join(dir, "control.sock")); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("shutdown never started")
		}
		time.Sleep(serveStartPoll)
	}
	select {
	case err := <-done:
		t.Fatalf("quit returned before pending request finished: %v", err)
	default:
	}
	resume()
	if status := <-result; status != http.StatusNotFound {
		t.Fatalf("pending request returned %d", status)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := server.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestExpiredReload(t *testing.T) {
	c := new(configControl)
	if reply := c.run("reload", time.Now().Add(-time.Second)); reply.Error != "control request expired" {
		t.Fatal(reply)
	}
}
