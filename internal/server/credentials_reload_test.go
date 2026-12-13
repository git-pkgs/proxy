package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
)

func TestCredentialReloadIsolatesOCITokens(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, password, ok := r.BasicAuth()
			if !ok {
				http.Error(w, "missing credentials", http.StatusUnauthorized)
				return
			}
			if password == "pending" {
				close(started)
				<-release
			}
			_, _ = fmt.Fprintf(w, `{"token":"issued-%s","expires_in":3600}`, password)
			return
		}
		token := r.Header.Get("Authorization")
		if !strings.HasPrefix(token, "Bearer issued-") {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="registry.test",scope="repository:demo:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, token)
	}))
	defer registry.Close()
	defer unblock()
	settings := func(password string) *config.Config {
		cfg := config.Default()
		cfg.Upstream.AllowLoopback = true
		cfg.Upstream.Auth = map[string]config.AuthConfig{registry.URL: {Type: "basic", Username: "demo", Password: password}}
		return cfg
	}
	s := &Server{cfg: settings("old"), logger: discardLogger()}
	metadata, artifact := s.newUpstreamClients(serveAuthTimeout)
	proxy := &handler.Proxy{HTTPClient: metadata}
	if err := ConfigureDenylist(s.cfg, proxy); err != nil {
		t.Fatal(err)
	}
	s.proxy.Store(proxy)
	request := func(client *http.Client) string {
		resp, err := client.Get(registry.URL + "/v2/demo/manifests/latest")
		if err != nil {
			return err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return err.Error()
		}
		return string(data)
	}
	if got := request(metadata); got != "Bearer issued-old" {
		t.Fatal(got)
	}
	if err := s.Reload(settings("pending")); err != nil {
		t.Fatal(err)
	}
	result := make(chan string, 1)
	go func() { result <- request(artifact) }()
	select {
	case <-started:
	case got := <-result:
		t.Fatalf("expected fresh token, got %q", got)
	case <-time.After(serveAuthTimeout):
		t.Fatal("token request timed out")
	}
	if err := s.Reload(settings("new")); err != nil {
		t.Fatal(err)
	}
	if got := request(metadata); got != "Bearer issued-new" {
		t.Fatal(got)
	}
	unblock()
	if got := <-result; got != "Bearer issued-pending" {
		t.Fatal(got)
	}
	if got := request(artifact); got != "Bearer issued-new" {
		t.Fatal(got)
	}
}

const serveAuthTimeout = 5 * time.Second
