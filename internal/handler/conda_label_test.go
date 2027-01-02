package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/registries/fetch"
)

const (
	condaLabelDir     = "/nvidia/label/cuda-12.1.0/linux-64/"
	condaLabelOldFile = "cuda-nvcc-12.1.105-0.tar.bz2"
	condaLabelNewFile = "cuda-nvcc-12.1.200-0.tar.bz2"
)

// condaLabelRoutes serves proxy's conda routes in front of an upstream that
// only has the channel nvidia/label/cuda-12.1.0, with a build from 2023 and
// one from an hour ago.
func condaLabelRoutes(t *testing.T, proxy *Proxy) http.Handler {
	t.Helper()
	files := map[string]string{
		condaLabelDir + "repodata.json": fmt.Sprintf(`{"packages":{%q:{"name":"cuda-nvcc","version":"12.1.105","timestamp":1680000000000},%q:{"name":"cuda-nvcc","version":"12.1.200","timestamp":%d}}}`,
			condaLabelOldFile, condaLabelNewFile, time.Now().Add(-time.Hour).UnixMilli()),
		condaLabelDir + "repodata.json.zst": "zst",
		condaLabelDir + condaLabelOldFile:   "old build",
		condaLabelDir + condaLabelNewFile:   "new build",
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(upstream.Close)
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(upstream.Client()), fetch.WithMaxRetries(0))
	t.Cleanup(func() { _ = fetcher.Close() })
	proxy.Fetcher = fetcher
	return NewCondaHandlerWithUpstream(proxy, "http://proxy.local", upstream.URL).Routes()
}

// A channel can carry a label, as in -c nvidia/label/cuda-12.1.0. Its files
// are cached under the channel, which retention rules name.
func TestCondaLabelledChannel(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	proxy.Cooldown = &cooldown.Config{}
	routes := condaLabelRoutes(t, proxy)

	for file, want := range map[string]string{
		"repodata.json":     condaLabelNewFile,
		"repodata.json.zst": "zst",
		condaLabelOldFile:   "old build",
	} {
		w := serveShardRequest(routes, condaLabelDir+file)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s = %d %q, want 200 with %q", file, w.Code, w.Body, want)
		}
	}
	cached, err := proxy.HasCachedArtifact(t.Context(), "conda", "nvidia/cuda-nvcc", "12.1.105", "linux-64/"+condaLabelOldFile)
	if err != nil || !cached {
		t.Errorf("package cached under nvidia/cuda-nvcc = %v, %v, want true", cached, err)
	}
}

func TestCondaLabelledChannelCooldown(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	routes := condaLabelRoutes(t, proxy)

	w := serveShardRequest(routes, condaLabelDir+"repodata.json")
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, condaLabelOldFile) || strings.Contains(body, condaLabelNewFile) {
		t.Errorf("repodata.json = %d %q, want only %s", w.Code, body, condaLabelOldFile)
	}
	if w := serveShardRequest(routes, condaLabelDir+condaLabelOldFile); w.Code != http.StatusOK {
		t.Errorf("build past its cooldown = %d, want 200", w.Code)
	}
	w = serveShardRequest(routes, condaLabelDir+condaLabelNewFile)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), ErrVersionNotFound.Error()) {
		t.Errorf("build in cooldown = %d %q, want it withheld", w.Code, w.Body)
	}
}

// An entry for the channel covers its labels, with the slashes escaped in
// the request or not.
func TestCondaLabelledChannelDenylist(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	proxy.Cooldown = &cooldown.Config{}
	setTestDenylist(t, proxy, "pkg:conda/cuda-nvcc@12.1.200?channel=nvidia")
	routes := condaLabelRoutes(t, proxy)

	for _, dir := range []string{condaLabelDir, "/nvidia%2Flabel%2Fcuda-12.1.0/linux-64/"} {
		if w := serveShardRequest(routes, dir+condaLabelNewFile); w.Code != http.StatusForbidden {
			t.Errorf("denied %s = %d, want 403", dir+condaLabelNewFile, w.Code)
		}
		if w := serveShardRequest(routes, dir+condaLabelOldFile); w.Code != http.StatusOK {
			t.Errorf("%s = %d, want 200", dir+condaLabelOldFile, w.Code)
		}
	}
}
