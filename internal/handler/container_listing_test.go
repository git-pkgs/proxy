package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
	for _, path := range []string{"/demo/tags/list", "/demo/referrers/" + testReferrersSubject} {
		t.Run(path, func(t *testing.T) {
			const clients = 5
			var count atomic.Int32
			gate := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				<-gate
				_, _ = io.WriteString(w, testReferrersIndex)
			}))
			defer upstream.Close()
			h, _ := newReferrersTestHandler(t, upstream)
			joined := make(chan struct{}, clients)
			var clientsDone sync.WaitGroup
			for range clients {
				clientsDone.Go(func() {
					ctx := &listingWaitContext{Context: t.Context(), joined: joined}
					req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
					w := httptest.NewRecorder()
					h.Routes().ServeHTTP(w, req)
					if w.Code != http.StatusOK || w.Body.String() != testReferrersIndex {
						t.Errorf("listing = %d %s", w.Code, w.Body.String())
					}
				})
			}
			for range clients {
				<-joined
			}
			close(gate)
			clientsDone.Wait()
			if n := count.Load(); n != 1 {
				t.Errorf("upstream GETs = %d, want 1", n)
			}
		})
	}
}
