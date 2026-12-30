package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/protocol"

	"github.com/git-pkgs/proxy/internal/accesslog"
	"github.com/git-pkgs/proxy/internal/metrics/prom"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func TestRequestIDMiddleware(t *testing.T) {
	// Chain with chi's RequestID middleware first
	handler := middleware.RequestID(RequestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := GetRequestID(r.Context())
		if requestID == "" {
			t.Error("expected request ID in context, got empty string")
		}

		// Check response header
		if w.Header().Get("X-Request-ID") == "" {
			t.Error("expected X-Request-ID header to be set")
		}

		w.WriteHeader(http.StatusOK)
	})))

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}
}

func TestGetRequestID(t *testing.T) {
	tests := []struct {
		name     string
		ctx      context.Context
		expected string
	}{
		{
			name:     "with request ID",
			ctx:      accesslog.WithRequestID(context.Background(), "test-123"),
			expected: "test-123",
		},
		{
			name:     "without request ID",
			ctx:      context.Background(),
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetRequestID(tt.ctx)
			if got != tt.expected {
				t.Errorf("GetRequestID() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestLoggerMiddleware(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Server{logger: logger}

	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
	})

	handler := s.LoggerMiddleware(next)

	req := httptest.NewRequest(http.MethodGet, "/test-path", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if !called {
		t.Error("expected next handler to be called")
	}

	if rec.Code != http.StatusCreated {
		t.Errorf("expected status 201, got %d", rec.Code)
	}
}

func TestLoggerMiddlewareRequestLevel(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusOK:                 "level=INFO",
		http.StatusFound:              "level=INFO",
		http.StatusUnauthorized:       "level=WARN",
		http.StatusNotFound:           "level=WARN",
		http.StatusBadGateway:         "level=WARN",
		http.StatusServiceUnavailable: "level=WARN",
	} {
		var buf bytes.Buffer
		s := &Server{logger: slog.New(slog.NewTextHandler(&buf, nil))}
		handler := s.LoggerMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))

		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/npm/lodash", nil))

		line := buf.String()
		if !strings.Contains(line, want+" msg=request") {
			t.Errorf("status %d: want %s request line, got %q", status, want, line)
		}
	}
}

func TestLoggerMiddlewareRecordsRequestMetrics(t *testing.T) {
	before := testutil.ToFloat64(prom.RequestsTotal.WithLabelValues("rubygems", "404"))
	durationMetric := prom.RequestDuration.WithLabelValues("rubygems", "404")
	beforeDurationCount := histogramSampleCount(t, durationMetric)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Server{logger: logger}
	handler := s.LoggerMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))

	req := httptest.NewRequest(http.MethodGet, "/gem/downloads/missing.gem", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	after := testutil.ToFloat64(prom.RequestsTotal.WithLabelValues("rubygems", "404"))
	if got := after - before; got != 1 {
		t.Errorf("request counter delta = %.0f, want 1", got)
	}
	afterDurationCount := histogramSampleCount(t, durationMetric)
	if got := afterDurationCount - beforeDurationCount; got != 1 {
		t.Errorf("request duration sample delta = %d, want 1", got)
	}
}

// A relayed response that is truncated after its headers aborts the handler
// with http.ErrAbortHandler. The request still has to reach the metrics and the
// access log, or a truncated download is recorded nowhere at all.
func TestLoggerMiddlewareRecordsAbortedRequest(t *testing.T) {
	before := testutil.ToFloat64(prom.RequestsTotal.WithLabelValues("npm", "200"))

	path := filepath.Join(t.TempDir(), "access.jsonl")
	activityLog, err := accesslog.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Server{logger: logger, accessLog: activityLog}
	handler := s.LoggerMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic(http.ErrAbortHandler)
	}))

	req := httptest.NewRequest(http.MethodGet, "/npm/example/-/example-1.0.0.tgz", nil)
	rec := httptest.NewRecorder()
	func() {
		defer func() {
			if rvr := recover(); rvr != http.ErrAbortHandler {
				t.Errorf("recovered %v, want the abort to propagate", rvr)
			}
		}()
		handler.ServeHTTP(rec, req)
	}()

	if got := testutil.ToFloat64(prom.RequestsTotal.WithLabelValues("npm", "200")) - before; got != 1 {
		t.Errorf("request counter delta = %.0f, want 1", got)
	}

	if err := activityLog.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entry accesslog.Entry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("decoding access log: %v", err)
	}
	if entry.Path != "/npm/example/-/example-1.0.0.tgz" {
		t.Errorf("path = %q, want the aborted request logged", entry.Path)
	}
}

func histogramSampleCount(t *testing.T, observer prometheus.Observer) uint64 {
	t.Helper()

	metric, ok := observer.(prometheus.Metric)
	if !ok {
		t.Fatal("histogram observer does not implement prometheus.Metric")
	}

	var value dto.Metric
	if err := metric.Write(&value); err != nil {
		t.Fatalf("writing histogram metric: %v", err)
	}
	return value.GetHistogram().GetSampleCount()
}

func TestLoggerMiddlewareSkipsUncountedPaths(t *testing.T) {
	for _, path := range []string{"/metrics", "/ui", "/ui/analytics", "/ui/static/vendor/tailwind.js"} {
		t.Run(path, func(t *testing.T) {
			beforeRequests := testutil.ToFloat64(prom.RequestsTotal.WithLabelValues("other", "200"))
			beforeBytes := testutil.ToFloat64(prom.ResponseBytes.WithLabelValues("other"))

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			s := &Server{logger: logger}
			handler := s.LoggerMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("body"))
			}))

			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			afterRequests := testutil.ToFloat64(prom.RequestsTotal.WithLabelValues("other", "200"))
			if got := afterRequests - beforeRequests; got != 0 {
				t.Errorf("request counter delta = %.0f, want 0", got)
			}
			afterBytes := testutil.ToFloat64(prom.ResponseBytes.WithLabelValues("other"))
			if got := afterBytes - beforeBytes; got != 0 {
				t.Errorf("response bytes delta = %.0f, want 0", got)
			}
		})
	}
}

func TestCountsAsTraffic(t *testing.T) {
	tests := map[string]bool{
		"/metrics":                      false,
		"/ui":                           false,
		"/ui/":                          false,
		"/ui/static/vendor/tailwind.js": false,
		"/npm/lodash":                   true,
		"/uikit/x":                      true,
		"/health":                       true,
		"/":                             true,
	}
	for path, want := range tests {
		if got := countsAsTraffic(path); got != want {
			t.Errorf("countsAsTraffic(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestRequestEcosystem(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{path: "/npm/lodash", want: "npm"},
		{path: "/gem/downloads/rails.gem", want: "rubygems"},
		{path: "/go/example.com/module/@v/list", want: "golang"},
		{path: "/composer/vendor/package", want: "packagist"},
		{path: "/v2/library/alpine/manifests/latest", want: "oci"},
		{path: "/cooldown/3d/npm/lodash", want: "npm"},
		{path: "/repo/corp/cargo/de/mo/demo", want: "cargo"},
		{path: "/repo/corp/pypi/simple/demo/", want: "pypi"},
		{path: "/cooldown/3d/repo/corp/pypi/simple/demo/", want: "pypi"},
		{path: "/repo/corp", want: "other"},
		{path: "/ui/", want: "other"},
		{path: "/api/package/npm/lodash", want: "other"},
		{path: "/", want: "other"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := protocol.Ecosystem(tt.path); got != tt.want {
				t.Errorf("protocol.Ecosystem(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestLoggerMiddlewareWritesAccessLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.jsonl")
	activityLog, err := accesslog.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Server{logger: logger, accessLog: activityLog}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	handler := middleware.RequestID(RequestIDMiddleware(s.LoggerMiddleware(next)))

	req := httptest.NewRequest(http.MethodGet, "/packages/example?token=secret", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if err := activityLog.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var entry accesslog.Entry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("decoding access log: %v", err)
	}
	if entry.Event != accesslog.EventRequest {
		t.Errorf("event = %q, want %q", entry.Event, accesslog.EventRequest)
	}
	if entry.RequestID == "" {
		t.Error("request_id is empty")
	}
	if entry.Path != "/packages/example" {
		t.Errorf("path = %q, want query string omitted", entry.Path)
	}
	if entry.StatusCode != http.StatusNotFound {
		t.Errorf("status_code = %d, want %d", entry.StatusCode, http.StatusNotFound)
	}
}

func TestResponseWriter_WriteHeader(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{"ok", http.StatusOK},
		{"not found", http.StatusNotFound},
		{"internal error", http.StatusInternalServerError},
		{"created", http.StatusCreated},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			rw := &responseWriter{ResponseWriter: rec, status: http.StatusOK}
			rw.WriteHeader(tc.status)

			if rw.status != tc.status {
				t.Errorf("expected status %d, got %d", tc.status, rw.status)
			}
			if rec.Code != tc.status {
				t.Errorf("expected underlying recorder status %d, got %d", tc.status, rec.Code)
			}
		})
	}
}

// Every mounted package route must map to a named ecosystem. One that falls to
// "other" pools its traffic with UI, health and metrics traffic in
// proxy_requests_total and proxy_request_duration_seconds.
func TestRequestEcosystemCoversEveryMountedRoute(t *testing.T) {
	mounts := map[string]string{
		"/npm/x": "npm", "/cargo/x": "cargo", "/gem/x": "rubygems", "/go/x": "golang",
		"/hex/x": "hex", "/pub/x": "pub", "/pypi/x": "pypi", "/maven/x": "maven",
		"/gradle/x": "gradle", "/nuget/x": "nuget", "/composer/x": "packagist",
		"/conan/x": "conan", "/chef/x": "chef", "/conda/x": "conda", "/cran/x": "cran",
		"/julia/x": "julia", "/swift/x": "swift", "/v2/x": "oci",
		"/apk/x": "alpine", "/arch/x": "arch", "/freebsd/x": "freebsd", "/debian/x": "debian", "/rpm/x": "rpm",
		"/helm/x": "helm", "/homebrew/x": "homebrew", "/generic/x": "generic", "/git/x": "git", "/terraform/x": "terraform",
	}
	for path, want := range mounts {
		if got := protocol.Ecosystem(path); got != want {
			t.Errorf("protocol.Ecosystem(%q) = %q, want %q", path, got, want)
		}
	}

	for _, path := range []string{"/ui/", "/health", "/metrics", "/stats", "/"} {
		if got := protocol.Ecosystem(path); got != "other" {
			t.Errorf("protocol.Ecosystem(%q) = %q, want %q", path, got, "other")
		}
	}
}
