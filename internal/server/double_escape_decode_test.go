package server

import (
	"errors"
	"net/http"
	"sync"
)

// recordingTransport records the upstream URLs requested and fails them.
type recordingTransport struct {
	mu   sync.Mutex
	urls []string
}

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.urls = append(rt.urls, r.URL.String())
	return nil, errors.New("upstream contacted")
}

func (rt *recordingTransport) take() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	urls := rt.urls
	rt.urls = nil
	return urls
}
