package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/registries/safehttp"
)

// newURLProxyForTest builds the /url/ proxy with opts for its dial gate, or
// with newURLProxy's when opts is nil.
func newURLProxyForTest(t *testing.T, upstream config.UpstreamConfig, opts *safehttp.Options) *handler.Proxy {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Server{cfg: &config.Config{Upstream: upstream}, logger: logger}
	base := handler.NewProxy(nil, nil, nil, nil, logger)
	p := s.newURLProxy(base)
	if opts != nil {
		p = s.newURLProxyWith(base, *opts)
	}
	t.Cleanup(func() {
		if c, ok := p.Fetcher.(io.Closer); ok {
			_ = c.Close()
		}
	})
	return p
}

func TestURLProxyRefusesLoopbackTargets(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = io.WriteString(w, "internal")
	}))
	defer srv.Close()

	// upstream.allow_loopback and allow_private_hosts are for configured
	// upstreams; they must not open internal hosts to /url/ clients.
	for _, upstream := range []config.UpstreamConfig{
		{},
		{AllowLoopback: true, AllowPrivateHosts: []string{"127.0.0.1"}},
	} {
		p := newURLProxyForTest(t, upstream, nil)
		_, err := p.Fetcher.Fetch(context.Background(), srv.URL+"/secret")
		if err == nil {
			t.Fatalf("fetching a loopback target succeeded with %+v", upstream)
		}
		t.Logf("refused: %v", err)
	}
	if hits != 0 {
		t.Errorf("loopback target received %d requests", hits)
	}
}

func TestURLProxySendsNoConfiguredCredentials(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	p := newURLProxyForTest(t, config.UpstreamConfig{
		Auth: map[string]config.AuthConfig{srv.URL: {Type: "bearer", Token: "s3cret"}},
	}, &safehttp.Options{AllowLoopback: true})
	artifact, err := p.Fetcher.Fetch(context.Background(), srv.URL+"/file")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	_ = artifact.Body.Close()
	if gotAuth != "" {
		t.Errorf("upstream received Authorization %q", gotAuth)
	}
}

func TestURLProxyRefusesRedirectOffHTTPS(t *testing.T) {
	var followed bool
	mux := http.NewServeMux()
	mux.HandleFunc("/other", func(w http.ResponseWriter, _ *http.Request) {
		followed = true
		_, _ = io.WriteString(w, "downgraded")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/file", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/other", http.StatusFound)
	})

	p := newURLProxyForTest(t, config.UpstreamConfig{}, &safehttp.Options{AllowLoopback: true})
	if _, err := p.Fetcher.Fetch(context.Background(), srv.URL+"/file"); err == nil {
		t.Fatal("followed a redirect to plain http")
	}
	if followed {
		t.Error("redirect target was requested")
	}
}

func TestCheckURLProxyRedirect(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://example.com/f":      true,
		"https://example.com:443/f":  true,
		"http://example.com/f":       false,
		"http://example.com:443/f":   false,
		"https://example.com:8443/f": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := checkURLProxyRedirect(u) == nil; got != ok {
			t.Errorf("%s: allowed = %v, want %v", raw, got, ok)
		}
	}
}
