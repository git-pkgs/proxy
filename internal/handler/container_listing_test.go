package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type listingWaitContext struct {
	context.Context
	joined chan<- struct{}
	once   sync.Once
}

func (c *listingWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { c.joined <- struct{}{} })
	return c.Context.Done()
}

func TestConcurrentContainerListings(t *testing.T) {
	const clients = 5
	for _, tc := range []struct {
		name   string
		status int
		body   string
		gets   int32
	}{
		{"listing", http.StatusOK, testReferrersIndex, 1},
		{"small-error", http.StatusNotFound, "repository missing", 1},
		{"large-error", http.StatusNotFound, strings.Repeat("repository missing", len(testReferrersIndex)), clients},
	} {
		for _, path := range []string{"/demo/tags/list", "/demo/referrers/" + testReferrersSubject} {
			t.Run(tc.name+path, func(t *testing.T) {
				var count atomic.Int32
				gate := make(chan struct{})
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					count.Add(1)
					<-gate
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer upstream.Close()
				h, proxy := newReferrersTestHandler(t, upstream)
				proxy.MetadataMaxSize = int64(len(testReferrersIndex))
				joined := make(chan struct{}, clients)
				var clientsDone sync.WaitGroup
				for range clients {
					clientsDone.Go(func() {
						ctx := &listingWaitContext{Context: t.Context(), joined: joined}
						req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
						w := httptest.NewRecorder()
						h.Routes().ServeHTTP(w, req)
						if w.Code != tc.status || w.Body.String() != tc.body {
							t.Errorf("listing = %d %s", w.Code, w.Body.String())
						}
					})
				}
				for range clients {
					<-joined
				}
				close(gate)
				clientsDone.Wait()
				if n := count.Load(); n != tc.gets {
					t.Errorf("upstream GETs = %d, want %d", n, tc.gets)
				}
			})
		}
	}
}

func TestContainerListingLargeError(t *testing.T) {
	const limit = 64
	body := strings.Repeat("registry error detail\n", 256)
	for _, framing := range []string{"content-length", "chunked"} {
		t.Run(framing, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="registry"`)
				if framing == "chunked" {
					w.Header().Set("Trailer", "X-Registry-Detail")
				} else {
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, body)
				if framing == "chunked" {
					w.Header().Set("X-Registry-Detail", "complete")
				}
			}))
			defer upstream.Close()
			h, proxy := newReferrersTestHandler(t, upstream)
			proxy.MetadataMaxSize = limit
			server := httptest.NewServer(h.Routes())
			defer server.Close()
			for _, path := range []string{"/demo/tags/list", "/demo/referrers/" + testReferrersSubject} {
				t.Run(path, func(t *testing.T) {
					checkRegistryError(t, server.Client(), server.URL+path, body, framing == "chunked")
				})
			}
		})
	}
}

func checkRegistryError(t *testing.T, client *http.Client, url, body string, chunked bool) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil || string(got) != body {
		t.Fatalf("received %d of %d bytes, read error %v", len(got), len(body), err)
	}
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != `Bearer realm="registry"` {
		t.Errorf("response = %d, headers %v", resp.StatusCode, resp.Header)
	}
	if chunked && resp.Trailer.Get("X-Registry-Detail") != "complete" {
		t.Errorf("trailers = %v", resp.Trailer)
	}
	if !chunked && resp.ContentLength != int64(len(body)) {
		t.Errorf("Content-Length = %d, want %d", resp.ContentLength, len(body))
	}
}
