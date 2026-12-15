package httpclient

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// redirectServers is a scoped server recording the Authorization it gets,
// and an origin. Both redirect a path containing /to/ to what follows it, on
// the scoped server.
type redirectServers struct {
	scoped, origin *httptest.Server
	mu             sync.Mutex
	got            []string
}

func newRedirectServers(t *testing.T) *redirectServers {
	t.Helper()
	s := &redirectServers{}
	s.scoped = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, target, ok := strings.Cut(r.URL.Path, "/to/"); ok {
			http.Redirect(w, r, s.scoped.URL+"/"+target, http.StatusFound)
			return
		}
		s.mu.Lock()
		s.got = append(s.got, r.Header.Get("Authorization"))
		s.mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(s.scoped.Close)
	s.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target, _ := strings.CutPrefix(r.URL.Path, "/to/")
		http.Redirect(w, r, s.scoped.URL+"/"+target, http.StatusFound)
	}))
	t.Cleanup(s.origin.Close)
	return s
}

func (s *redirectServers) get(t *testing.T, authForURL AuthFunc, rawURL string) string {
	t.Helper()
	s.mu.Lock()
	s.got = nil
	s.mu.Unlock()
	client := &http.Client{Transport: NewTransport(http.DefaultTransport, authForURL)}
	resp, err := client.Get(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.got) != 1 {
		t.Fatalf("scoped server got %d requests, want 1", len(s.got))
	}
	return s.got[0]
}

func TestTransportKeepsCredentialsOutOfARedirectIntoTheirScope(t *testing.T) {
	s := newRedirectServers(t)
	scopes := func(scopes map[string]string) AuthFunc {
		return func(rawURL string) (string, string) {
			best := ""
			for prefix := range scopes {
				if strings.HasPrefix(rawURL, prefix) && len(prefix) > len(best) {
					best = prefix
				}
			}
			if best == "" {
				return "", ""
			}
			return "Authorization", scopes[best]
		}
	}

	for name, tc := range map[string]struct {
		auth  map[string]string
		start string
		want  string
	}{
		"from outside the scope": {
			map[string]string{s.scoped.URL + "/private": "Bearer secret"}, s.origin.URL + "/to/private/x", "",
		},
		"from another scope": {
			map[string]string{s.scoped.URL + "/private": "Bearer secret", s.origin.URL: "Bearer other"}, s.origin.URL + "/to/private/x", "",
		},
		"through the scope's host from outside it": {
			map[string]string{s.scoped.URL + "/private": "Bearer secret"}, s.origin.URL + "/to/to/private/x", "",
		},
		"through the scope from outside it": {
			map[string]string{s.scoped.URL + "/private": "Bearer secret"}, s.origin.URL + "/to/private/to/private/x", "",
		},
		"within the scope": {
			map[string]string{s.scoped.URL + "/private": "Bearer secret"}, s.scoped.URL + "/private/to/private/y", "Bearer secret",
		},
		"to a scope with the same credentials": {
			map[string]string{s.scoped.URL + "/private": "Bearer secret", s.origin.URL: "Bearer secret"}, s.origin.URL + "/to/private/x", "Bearer secret",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := s.get(t, scopes(tc.auth), tc.start); got != tc.want {
				t.Errorf("scoped server got Authorization %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTransportKeepsCredentialedTokenOffARedirectFromAnotherUpstream(t *testing.T) {
	var registry *httptest.Server
	registry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.Header.Get("Authorization") != "Basic secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"token":"credentialed"}`)
		case r.Header.Get("Authorization") != "Bearer credentialed":
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+registry.URL+`/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		case strings.HasSuffix(r.URL.Path, "/manifests/moved"):
			http.Redirect(w, r, registry.URL+"/v2/org/private/manifests/latest", http.StatusFound)
		}
	}))
	defer registry.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, registry.URL+"/v2/org/private/manifests/latest", http.StatusFound)
	}))
	defer other.Close()
	authForURL := func(rawURL string) (string, string) {
		if strings.HasPrefix(rawURL, registry.URL+"/token") {
			return "Authorization", "Basic secret"
		}
		return "", ""
	}
	client := &http.Client{Transport: NewTransport(http.DefaultTransport, authForURL)}
	status := func(rawURL string) int {
		t.Helper()
		resp, err := client.Get(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if got := status(other.URL + "/start"); got != http.StatusUnauthorized {
		t.Errorf("redirect from another upstream: status = %d, want 401", got)
	}
	if got := status(registry.URL + "/v2/org/private/manifests/latest"); got != http.StatusOK {
		t.Fatalf("direct request: status = %d, want 200", got)
	}
	if got := status(other.URL + "/start"); got != http.StatusUnauthorized {
		t.Errorf("redirect from another upstream with the token cached: status = %d, want 401", got)
	}
	if got := status(registry.URL + "/v2/org/private/manifests/moved"); got != http.StatusOK {
		t.Errorf("redirect within the registry: status = %d, want 200", got)
	}
}

func TestTransportRedirectWithoutCredentialsStillGetsAToken(t *testing.T) {
	var registry *httptest.Server
	registry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"token":"anonymous"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer anonymous" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+registry.URL+`/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer registry.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, registry.URL+"/v2/x/y/manifests/latest", http.StatusFound)
	}))
	defer origin.Close()
	authForURL := func(rawURL string) (string, string) {
		if strings.HasPrefix(rawURL, origin.URL) {
			return "Authorization", "Bearer secret"
		}
		return "", ""
	}

	client := &http.Client{Transport: NewTransport(http.DefaultTransport, authForURL)}
	resp, err := client.Get(origin.URL + "/start")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200 with an anonymous token", resp.StatusCode)
	}
}

// A token from a cloud provider can be refreshed between the lookups that
// compare a redirect hop's credentials with those of the request it started
// from. With an identity function they still count as the same credentials.
func TestTransportKeepsCredentialsThroughARedirectWhenTheTokenRotates(t *testing.T) {
	s := newRedirectServers(t)
	var calls atomic.Int32
	auth := func(rawURL string) (string, string) {
		if !strings.HasPrefix(rawURL, s.scoped.URL+"/") {
			return "", ""
		}
		return "Authorization", fmt.Sprintf("Bearer token-%d", calls.Add(1))
	}
	identity := func(rawURL string) string {
		if strings.HasPrefix(rawURL, s.scoped.URL+"/") {
			return "scoped"
		}
		return ""
	}

	for _, tc := range []struct {
		name, url string
		want      bool
	}{
		{"within the scope", s.scoped.URL + "/to/file", true},
		{"into the scope", s.origin.URL + "/to/file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.mu.Lock()
			s.got = nil
			s.mu.Unlock()
			transport := NewTransport(http.DefaultTransport, auth).WithCredentialIdentity(identity)
			resp, err := (&http.Client{Transport: transport}).Get(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.got) != 1 {
				t.Fatalf("scoped server got %d requests, want 1", len(s.got))
			}
			if got := strings.HasPrefix(s.got[0], "Bearer token-"); got != tc.want {
				t.Errorf("redirect target Authorization = %q, want credentials: %v", s.got[0], tc.want)
			}
		})
	}
}
