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

func TestSwiftCredentialReload(t *testing.T) {
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer replacement" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"identifiers":["apple.swift-nio"]}`)
	}))
	defer registry.Close()
	settings := func(token string) *config.Config {
		cfg := config.Default()
		cfg.Upstream.Swift = registry.URL
		cfg.Upstream.AllowLoopback = true
		cfg.Upstream.Auth = map[string]config.AuthConfig{registry.URL: {Type: "bearer", Token: token}}
		return cfg
	}
	s := &Server{cfg: settings("expired"), logger: discardLogger()}
	proxy := handler.NewProxy(nil, nil, nil, nil, s.logger)
	proxy.HTTPClient, _ = s.newUpstreamClients(serveAuthTimeout)
	if err := ConfigureDenylist(s.cfg, proxy); err != nil {
		t.Fatal(err)
	}
	s.proxy.Store(proxy)
	next := settings("replacement")
	next.Denylist.Packages = []config.DenylistEntry{{PURL: "pkg:swift/github.com/apple/swift-nio@2.62.0"}}
	if err := s.Reload(next); err != nil {
		t.Fatal(err)
	}
	bad := settings("invalid")
	bad.Cooldown.Exempt = next.Denylist.Packages
	if err := s.Reload(bad); err == nil {
		t.Fatal("accepted invalid credentials")
	}
	resp, err := proxy.HTTPClient.Get(registry.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || !proxy.Denylist.Denied("pkg:generic/swift-registry/apple.swift-nio@2.62.0") {
		t.Fatal("rejected reload changed credentials or policy")
	}
}
