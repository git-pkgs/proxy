package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFormatUptime(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "under a minute"},
		{59 * time.Second, "under a minute"},
		{time.Minute, "1m"},
		{59*time.Minute + 59*time.Second, "59m"},
		{time.Hour, "1h 0m"},
		{4*time.Hour + 12*time.Minute + 30*time.Second, "4h 12m"},
		{24 * time.Hour, "1d 0h"},
		{3*24*time.Hour + 4*time.Hour + 59*time.Minute, "3d 4h"},
	} {
		if got := formatUptime(tc.d); got != tc.want {
			t.Errorf("formatUptime(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestHealthEndpointReportsUptime(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	started := time.Now().Add(-90 * time.Minute)
	ts.server.started = started

	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))

	var resp HealthResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if want := started.UTC().Format(time.RFC3339); resp.StartedAt != want {
		t.Errorf("started_at = %q, want %q", resp.StartedAt, want)
	}
	if resp.UptimeSeconds == nil || *resp.UptimeSeconds < 90*60 || *resp.UptimeSeconds > 90*60+60 {
		t.Errorf("uptime_seconds = %v, want about %d", resp.UptimeSeconds, 90*60)
	}
}

func TestHealthEndpointOmitsUnknownUptime(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()

	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))

	if body := w.Body.String(); strings.Contains(body, "started_at") || strings.Contains(body, "uptime_seconds") {
		t.Errorf("body should omit the uptime of a server New didn't make: %s", body)
	}
}

func TestUIShowsUptime(t *testing.T) {
	ts := newTestServer(t)
	defer ts.close()
	ts.server.started = time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)

	// The footer alone satisfies the first two on every page; only the
	// Runtime card renders "since".
	for path, wants := range map[string][]string{
		"/ui/":          {"Running for ", "2026-12-15 08:00 UTC"},
		"/ui/analytics": {"Running for ", "2026-12-15 08:00 UTC", "since 2026-12-15 08:00 UTC"},
	} {
		w := httptest.NewRecorder()
		ts.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", path, w.Code)
		}
		body := w.Body.String()
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: page missing %q", path, want)
			}
		}
	}
}
