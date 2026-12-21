package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/mirror"
)

// pypiMirrorUpstream serves demo 1.0.0 as a PyPI index with the JSON API
// does, its wheel saying which upstream sent it, and counts the requests
// for each path.
func pypiMirrorUpstream(t *testing.T, source string) (*httptest.Server, func(string) int) {
	t.Helper()
	const wheel = "/files/packages/ab/cd/demo-1.0.0-py3-none-any.whl"
	body := source + " wheel demo-1.0.0"
	sum := sha256.Sum256([]byte(body))
	var mu sync.Mutex
	counts := make(map[string]int)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/pypi/pypi/demo/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"info":{"name":"demo","version":"1.0.0"},"releases":{"1.0.0":[{"filename":"demo-1.0.0-py3-none-any.whl","url":%q,"digests":{"sha256":%q},"upload_time_iso_8601":"2026-01-01T00:00:00Z"}]}}`,
				"http://"+r.Host+wheel, hex.EncodeToString(sum[:]))
		case "/pypi/simple/demo/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprintf(w, `<html><body><a href="http://%s%s#sha256=%s">demo-1.0.0-py3-none-any.whl</a></body></html>`,
				r.Host, wheel, hex.EncodeToString(sum[:]))
		case wheel:
			_, _ = io.WriteString(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream, func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return counts[path]
	}
}

// A mirror job for a named repository fetches from the repository's
// upstreams and caches files as its /repo/{name}/pypi/ routes serve them.
func TestMirrorAPIFromNamedRepository(t *testing.T) {
	const wheel = "/files/packages/ab/cd/demo-1.0.0-py3-none-any.whl"
	public, publicCounts := pypiMirrorUpstream(t, "public")
	corp, corpCounts := pypiMirrorUpstream(t, "corp")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	cfg := config.Default()
	cfg.BaseURL = "http://" + listener.Addr().String()
	cfg.Database.Path = filepath.Join(t.TempDir(), "cache.db")
	cfg.Storage.URL = "file://" + t.TempDir()
	cfg.MirrorAPI = true
	cfg.Upstream.AllowLoopback = true
	cfg.Upstream.PyPI = public.URL + "/pypi"
	cfg.Upstream.PyPIDownload = public.URL + "/files"
	cfg.Upstream.Repositories = map[string]config.RepositoryUpstreams{
		"corp":        {URLs: map[string]string{"pypi": corp.URL + "/pypi", "pypi_download": corp.URL + "/files"}},
		"crates-only": {URLs: map[string]string{"cargo": corp.URL + "/cargo", "cargo_download": corp.URL + "/crates"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Start(listener) }()
	client := &http.Client{Timeout: 5 * time.Second}
	defer func() {
		client.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()

	for _, repository := range []string{"other", "crates-only"} {
		if status, _ := startMirrorJob(t, client, cfg.BaseURL, repository); status != http.StatusBadRequest {
			t.Errorf("mirror job for repository %s: status %d, want 400", repository, status)
		}
	}
	status, id := startMirrorJob(t, client, cfg.BaseURL, "corp")
	if status != http.StatusAccepted {
		t.Fatalf("mirror job: status %d", status)
	}
	if job := waitForMirrorJob(t, client, cfg.BaseURL, id); job.State != mirror.JobStateComplete || job.Progress.Completed != 1 || job.Progress.Failed != 0 {
		t.Fatalf("mirror job = %+v, want one completed", job)
	}
	if corp, public := corpCounts(wheel), publicCounts(wheel); corp != 1 || public != 0 {
		t.Fatalf("mirror fetched corp's wheel %d and the public one %d times, want 1 and 0", corp, public)
	}

	get := func(path string) string {
		t.Helper()
		resp, err := client.Get(cfg.BaseURL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d, %v", path, resp.StatusCode, err)
		}
		return string(body)
	}
	if body := get("/repo/corp/pypi/packages/packages/ab/cd/demo-1.0.0-py3-none-any.whl"); body != "corp wheel demo-1.0.0" {
		t.Errorf("corp route served %q", body)
	}
	if n := corpCounts(wheel); n != 1 {
		t.Errorf("corp route fetched the mirrored wheel again: %d fetches", n)
	}
	if body := get("/pypi/packages/packages/ab/cd/demo-1.0.0-py3-none-any.whl"); body != "public wheel demo-1.0.0" {
		t.Errorf("default route served %q", body)
	}
}

func startMirrorJob(t *testing.T, client *http.Client, baseURL, repository string) (int, string) {
	t.Helper()
	body, err := json.Marshal(mirror.JobRequest{PURLs: []string{"pkg:pypi/demo"}, Repository: repository})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Post(baseURL+"/api/mirror", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var created struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	return resp.StatusCode, created.ID
}

func waitForMirrorJob(t *testing.T, client *http.Client, baseURL, id string) mirror.Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/api/mirror/" + id)
		if err != nil {
			t.Fatal(err)
		}
		var job mirror.Job
		err = json.NewDecoder(resp.Body).Decode(&job)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if job.State != mirror.JobStatePending && job.State != mirror.JobStateRunning {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("mirror job still %s", job.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
