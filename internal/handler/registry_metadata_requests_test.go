package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRegistryMetadataCacheHits(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		routes           func(*Proxy, string) http.Handler
	}{
		{"gem", "/quick/Marshal.4.8/demo-1.0.gemspec.rz", "compressed gemspec", func(p *Proxy, url string) http.Handler {
			return NewGemHandlerWithUpstream(p, "http://proxy", url).Routes()
		}},
		{"nuget versions", "/v3-flatcontainer/demo/index.json", `{"versions":["1.0"]}`, func(p *Proxy, url string) http.Handler {
			return NewNuGetHandlerWithUpstreams(p, "http://proxy", url, url).Routes()
		}},
		{"nuget registration", nugetRegistrationPath + "demo/index.json", `{"items":[]}`, func(p *Proxy, url string) http.Handler {
			return NewNuGetHandlerWithUpstreams(p, "http://proxy", url, url).Routes()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("ETag", `"index"`)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer s.Close()
			p, _, _, _ := setupTestProxy(t)
			p.CacheMetadata = true
			p.MetadataTTL = time.Hour
			h := tc.routes(p, s.URL)
			for range 2 {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
				if w.Code != http.StatusOK || w.Body.String() != tc.body || w.Header().Get("ETag") != `"index"` {
					t.Fatalf("status %d body %q headers %v", w.Code, w.Body.String(), w.Header())
				}
			}
			if calls.Load() != 1 {
				t.Errorf("registry requests = %d, want 1", calls.Load())
			}
		})
	}
}

func TestBottleImageUsesCachedFormula(t *testing.T) {
	var calls atomic.Int32
	formula := gzipPayload(t, []byte(`{"versions":{"stable":"1.0"},"revision":2,"bottle":{"stable":{"files":{"arch":{}}}}}`))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(formula)
	}))
	defer s.Close()
	p, _, _, _ := setupTestProxy(t)
	p.CacheMetadata = true
	p.MetadataTTL = time.Hour
	h := NewHomebrewHandler(p, s.URL)
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/formula/demo.json", nil))
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	ref, err := h.BottleImage(context.Background(), "demo", "1.0")
	if err != nil || len(ref.References) != 1 || ref.References[0] != "1.0_2" || calls.Load() != 1 {
		t.Fatalf("image %+v, err %v, registry requests %d", ref, err, calls.Load())
	}
}
