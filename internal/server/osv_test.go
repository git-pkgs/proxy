package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/go-chi/chi/v5"
)

// osvUpstream is an OSV API at /v1 that answers every query with answer and
// records the paths it was asked for.
func osvUpstream(t *testing.T, answer string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(upstream.Close)
	return upstream, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

func TestOSVRouteReachesUpstreamOSV(t *testing.T) {
	const answer = `{"vulns":[]}`
	upstream, paths := osvUpstream(t, answer)

	cfg := config.Default()
	cfg.BaseURL = "https://proxy.example"
	cfg.Upstream.OSV = upstream.URL + "/v1"
	p := &handler.Proxy{HTTPClient: upstream.Client(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s := &Server{cfg: cfg}
	r := chi.NewRouter()
	s.mountProtocolHandlers(r, p)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/osv/v1/query", strings.NewReader(`{"commit":"6879efc2c1596d11a6a6ad296f80063b558d5e0f"}`)))
	if w.Code != http.StatusOK || w.Body.String() != answer {
		t.Errorf("status = %d, body = %q; want the answer from upstream.osv", w.Code, w.Body.String())
	}
	if got := paths(); len(got) != 1 || got[0] != "POST /v1/query" {
		t.Errorf("upstream requests = %q, want POST /v1/query", got)
	}

	// The route checks paths as the registry routes do.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/osv/v1/vulns/..%2Fquery", nil))
	if w.Code == http.StatusOK {
		t.Errorf("encoded dot segment: status = %d, want it refused", w.Code)
	}
}

func TestEnrichmentVulnerabilitiesGoThroughUpstreamOSV(t *testing.T) {
	upstream, paths := osvUpstream(t, `{"vulns":[{"id":"GHSA-35jh-r3h4-6jhm","summary":"Command injection in lodash"}]}`)

	cfg := config.Default()
	cfg.Upstream.OSV = upstream.URL + "/v1"
	p := &handler.Proxy{HTTPClient: upstream.Client(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s := &Server{cfg: cfg, logger: p.Logger}
	r := chi.NewRouter()
	s.mountEnrichmentAPI(r, p)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/vulns/npm/lodash", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "GHSA-35jh-r3h4-6jhm") {
		t.Errorf("status = %d, body = %q; want the vulnerability from upstream.osv", w.Code, w.Body.String())
	}
	if got := paths(); len(got) != 1 || got[0] != "POST /v1/query" {
		t.Errorf("upstream requests = %q, want POST /v1/query", got)
	}
}
