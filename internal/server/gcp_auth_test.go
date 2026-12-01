package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/httpclient"
)

func testGCPTokens() *gcpTokens {
	return newGCPTokens(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func gcpToken(value string, lifetime time.Duration) *oauth2.Token {
	return &oauth2.Token{AccessToken: value, TokenType: "Bearer", Expiry: time.Now().Add(lifetime)}
}

func TestGCPTokensCachesUntilExpiry(t *testing.T) {
	g := testGCPTokens()
	calls := 0
	g.getToken = func(scopes []string) (*oauth2.Token, error) {
		calls++
		if !slices.Equal(scopes, []string{gcpDefaultScope}) {
			t.Errorf("scopes = %q, want [%s]", scopes, gcpDefaultScope)
		}
		return gcpToken("ya29.secret", time.Hour), nil
	}

	name, value := g.header("", nil)
	if name != "Authorization" || value != "Bearer ya29.secret" {
		t.Fatalf("header() = %q, %q", name, value)
	}

	g.header("", nil)
	g.header("", nil)
	if calls != 1 {
		t.Fatalf("getToken called %d times, want 1", calls)
	}
}

// A token that expires sooner than the skew would be due for refresh as
// soon as it is fetched. It is still kept for a few seconds rather than
// fetched again for every request.
func TestGCPTokensKeepAShortLivedTokenForAFewSeconds(t *testing.T) {
	g := testGCPTokens()
	calls := 0
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		calls++
		return gcpToken("ya29.short", time.Minute), nil
	}

	g.header("", nil)
	g.header("", nil)
	if calls != 1 {
		t.Fatalf("getToken called %d times, want 1", calls)
	}
	tok, _ := g.cached(gcpScopeKey([]string{gcpDefaultScope}))
	if until := time.Until(tok.refreshAt); until < 5*time.Second || until > gcpTokenMinRefresh {
		t.Errorf("refresh due in %v, want between 5s and %v", until, gcpTokenMinRefresh)
	}

	g.getToken = func(_ []string) (*oauth2.Token, error) {
		calls++
		return gcpToken("ya29.tiny", 4*time.Second), nil
	}
	g.mu.Lock()
	g.cache = map[string]gcpCachedToken{}
	g.mu.Unlock()
	g.header("", nil)
	tok, _ = g.cached(gcpScopeKey([]string{gcpDefaultScope}))
	if until := time.Until(tok.refreshAt); until <= time.Second || until > 2*time.Second {
		t.Errorf("refresh of a 4s token due in %v, want about half its lifetime", until)
	}
}

func TestGCPTokensTreatAnExpiredTokenAsAFailure(t *testing.T) {
	g := testGCPTokens()
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		return gcpToken("ya29.expired", -time.Second), nil
	}

	if name, value := g.header("", nil); name != "" || value != "" {
		t.Fatalf("header() = %q, %q; want empty for an expired token", name, value)
	}
	tok, ok := g.cached(gcpScopeKey([]string{gcpDefaultScope}))
	if !ok || tok.value != "" || time.Until(tok.refreshAt) > gcpTokenFailureBackoff {
		t.Fatalf("cached %+v, want a failure retried within the failure backoff", tok)
	}
}

// Once a token is due for refresh but has not expired, requests keep using
// it while one refresh runs in the background, rather than waiting for a
// slow metadata server.
func TestGCPTokensServeAValidTokenWhileRefreshing(t *testing.T) {
	g := testGCPTokens()
	key := gcpScopeKey([]string{gcpDefaultScope})
	g.store(key, gcpCachedToken{
		value:     "ya29.old",
		refreshAt: time.Now().Add(-time.Second),
		expiresAt: time.Now().Add(3 * time.Minute),
	})
	var calls atomic.Int32
	release := make(chan struct{})
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		calls.Add(1)
		<-release
		return gcpToken("ya29.new", time.Hour), nil
	}

	for range 3 {
		done := make(chan string, 1)
		go func() {
			_, value := g.header("", nil)
			done <- value
		}()
		select {
		case got := <-done:
			if got != "Bearer ya29.old" {
				t.Fatalf("header() = %q during the refresh, want the cached token", got)
			}
		case <-time.After(time.Second):
			t.Fatal("header() waited for the refresh with a valid token cached")
		}
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, value := g.header("", nil); value == "Bearer ya29.new" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refreshed token was never used")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("getToken called %d times, want 1", got)
	}
}

// A token that arrives after the request stopped waiting for it is kept, so
// the next request uses it rather than waiting out the failure backoff.
func TestGCPTokensKeepATokenThatArrivesAfterTheTimeout(t *testing.T) {
	g := testGCPTokens()
	g.timeout = 50 * time.Millisecond
	var calls atomic.Int32
	release := make(chan struct{})
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		calls.Add(1)
		<-release
		return gcpToken("ya29.late", time.Hour), nil
	}

	if name, value := g.header("", nil); name != "" || value != "" {
		t.Fatalf("header() = %q, %q; want empty after the timeout", name, value)
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, value := g.header("", nil); value == "Bearer ya29.late" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the late token was never used")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("getToken called %d times, want 1", got)
	}
}

// A late token does not replace one that a later refresh already stored and
// that lasts longer.
func TestGCPTokensKeepTheLongerLivedToken(t *testing.T) {
	g := testGCPTokens()
	key := gcpScopeKey([]string{gcpDefaultScope})
	newer := gcpCachedToken{value: "ya29.newer", refreshAt: time.Now().Add(50 * time.Minute), expiresAt: time.Now().Add(time.Hour)}
	g.store(key, newer)
	g.storeToken(key, gcpCachedToken{value: "ya29.older", refreshAt: time.Now().Add(20 * time.Minute), expiresAt: time.Now().Add(30 * time.Minute)})
	if tok, _ := g.cached(key); tok.value != "ya29.newer" {
		t.Fatalf("cached %q, want the longer-lived token kept", tok.value)
	}
}

func TestGCPTokensAssumeAnHourWithoutExpiry(t *testing.T) {
	g := testGCPTokens()
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		return &oauth2.Token{AccessToken: "ya29.noexpiry"}, nil
	}

	g.header("", nil)
	tok, ok := g.cached(gcpScopeKey([]string{gcpDefaultScope}))
	if !ok {
		t.Fatal("token was not cached")
	}
	if until := time.Until(tok.expiresAt); until <= 59*time.Minute || until > time.Hour {
		t.Errorf("expiresAt in %v, want about an hour", until)
	}
}

func TestGCPTokensBasicWithUsername(t *testing.T) {
	g := testGCPTokens()
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		return gcpToken("ya29.secret", time.Hour), nil
	}

	name, value := g.header("oauth2accesstoken", nil)
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2accesstoken:ya29.secret"))
	if name != "Authorization" || value != want {
		t.Fatalf("header() = %q, %q; want Authorization, %q", name, value, want)
	}
}

func TestGCPTokensUsesValidCachedTokenWhenRefreshFails(t *testing.T) {
	g := testGCPTokens()
	var calls atomic.Int32
	key := gcpScopeKey([]string{gcpDefaultScope})
	g.store(key, gcpCachedToken{
		value:     "ya29.cached",
		refreshAt: time.Now().Add(-time.Minute),
		expiresAt: time.Now().Add(time.Minute),
	})
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		calls.Add(1)
		return nil, errors.New("metadata server unavailable")
	}

	name, value := g.header("", nil)
	if name != "Authorization" || value != "Bearer ya29.cached" {
		t.Fatalf("header() = %q, %q; want cached token", name, value)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if tok, _ := g.cached(key); time.Now().Before(tok.refreshAt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed refresh was never recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, value := g.header("", nil); value != "Bearer ya29.cached" {
		t.Fatalf("header() = %q after the failed refresh, want cached token", value)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("getToken called %d times, want 1 during failure backoff", got)
	}
}

func TestGCPTokensRejectsExpiredCachedTokenWhenRefreshFails(t *testing.T) {
	g := testGCPTokens()
	calls := 0
	g.cache[gcpScopeKey([]string{gcpDefaultScope})] = gcpCachedToken{
		value:     "ya29.expired",
		refreshAt: time.Now().Add(-2 * time.Minute),
		expiresAt: time.Now().Add(-time.Minute),
	}
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		calls++
		return nil, errors.New("metadata server unavailable")
	}

	name, value := g.header("", nil)
	if name != "" || value != "" {
		t.Fatalf("header() = %q, %q; want empty for expired token", name, value)
	}
	g.header("", nil)
	if calls != 1 {
		t.Fatalf("getToken called %d times, want 1 during failure backoff", calls)
	}
}

func TestGCPTokensStopWaitingForATokenSourceThatIgnoresTheTimeout(t *testing.T) {
	g := testGCPTokens()
	g.timeout = 50 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		// The metadata server token source doesn't take a context.
		<-release
		return gcpToken("ya29.late", time.Hour), nil
	}

	done := make(chan [2]string, 1)
	go func() {
		name, value := g.header("", nil)
		done <- [2]string{name, value}
	}()
	select {
	case got := <-done:
		if got != [2]string{} {
			t.Fatalf("header() = %q, want empty after the timeout", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("header() is still waiting past the token timeout")
	}
}

func TestGCPTokensRejectsEmptyToken(t *testing.T) {
	g := testGCPTokens()
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		return &oauth2.Token{Expiry: time.Now().Add(time.Hour)}, nil
	}

	if name, value := g.header("", nil); name != "" || value != "" {
		t.Fatalf("header() = %q, %q; want empty for an empty token", name, value)
	}
	tok, ok := g.cached(gcpScopeKey([]string{gcpDefaultScope}))
	if !ok || time.Until(tok.refreshAt) > gcpTokenFailureBackoff {
		t.Fatalf("empty token cached until %v, want a retry within the failure backoff", tok.refreshAt)
	}
}

func TestGCPTokensPerScopes(t *testing.T) {
	g := testGCPTokens()
	seen := map[string]int{}
	g.getToken = func(scopes []string) (*oauth2.Token, error) {
		key := gcpScopeKey(scopes)
		seen[key]++
		return gcpToken(key, time.Hour), nil
	}

	readOnly := []string{"https://www.googleapis.com/auth/cloud-platform.read-only"}
	g.header("", nil)
	_, value := g.header("", readOnly)
	g.header("", []string{gcpDefaultScope})

	if value != "Bearer "+readOnly[0] {
		t.Errorf("read-only header = %q, want the read-only token", value)
	}
	if len(seen) != 2 || seen[gcpDefaultScope] != 1 || seen[readOnly[0]] != 1 {
		t.Fatalf("per-scope calls = %v, want one each", seen)
	}
}

func TestGCPScopeKeyIgnoresOrderAndDuplicates(t *testing.T) {
	a := gcpScopeKey([]string{"https://b.example/scope", "https://a.example/scope"})
	b := gcpScopeKey([]string{"https://a.example/scope", "https://b.example/scope", "https://a.example/scope"})
	if a != b {
		t.Errorf("gcpScopeKey = %q and %q, want the same key", a, b)
	}
}

func TestGCPTokensConcurrentMissesShareOneFetch(t *testing.T) {
	g := testGCPTokens()
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		calls.Add(1)
		startedOnce.Do(func() { close(started) })
		<-release
		return gcpToken("ya29.shared", time.Hour), nil
	}

	const n = 10
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			name, value := g.header("", nil)
			if name != "Authorization" || value != "Bearer ya29.shared" {
				t.Errorf("header() = %q, %q", name, value)
			}
		}()
	}

	<-started
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("getToken called %d times, want 1", got)
	}
}

func TestGCPTokensBacksOffAfterError(t *testing.T) {
	g := testGCPTokens()
	calls := 0
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		calls++
		return nil, errors.New("could not find default credentials")
	}

	name, value := g.header("", nil)
	if name != "" || value != "" {
		t.Fatalf("header() = %q, %q; want empty on error", name, value)
	}
	g.header("", nil)
	if calls != 1 {
		t.Fatalf("getToken called %d times, want 1 during failure backoff", calls)
	}

	key := gcpScopeKey([]string{gcpDefaultScope})
	tok, ok := g.cached(key)
	if !ok {
		t.Fatal("failure was not cached")
	}
	tok.refreshAt = time.Now().Add(-time.Second)
	tok.expiresAt = tok.refreshAt
	g.store(key, tok)
	g.header("", nil)
	if calls != 2 {
		t.Fatalf("getToken called %d times, want retry after failure backoff", calls)
	}
}

func TestGCPTokensLogsNoCredentialMaterialOnError(t *testing.T) {
	const secret = "eyJhbGciOiJSUzI1NiJ9.subject-token-secret"
	cases := []struct {
		name string
		err  error
		want []string
	}{
		{
			name: "executable response",
			err:  fmt.Errorf("oauth2/google/externalaccount: unable to parse response\nResponse: {\"id_token\": %q}", secret),
			want: []string{"error_kind=other"},
		},
		{
			name: "token endpoint",
			err: &oauth2.RetrieveError{
				Response:  &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request"},
				Body:      []byte(`{"error":"invalid_grant","subject_token":"` + secret + `"}`),
				ErrorCode: "invalid_grant",
			},
			want: []string{"error_kind=http", "http_status=400", "oauth_error=invalid_grant"},
		},
		{
			name: "timeout",
			err:  fmt.Errorf("%s: %w", secret, context.DeadlineExceeded),
			want: []string{"error_kind=timeout"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			g := newGCPTokens(slog.New(slog.NewTextHandler(&buf, nil)))
			g.getToken = func(_ []string) (*oauth2.Token, error) {
				return nil, tc.err
			}

			if name, value := g.header("", nil); name != "" || value != "" {
				t.Fatalf("header() = %q, %q; want empty on error", name, value)
			}
			out := buf.String()
			if strings.Contains(out, "subject-token-secret") {
				t.Fatalf("log contains credential material: %s", out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("log %q does not contain %q", out, want)
				}
			}
		})
	}
}

func TestFetchGCPTokenWithoutCredentials(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing.json"))

	_, err := newGCPCredentials().token([]string{gcpDefaultScope})
	if err == nil {
		t.Fatal("token() error = nil, want an error for a missing credentials file")
	}
	attrs := fmt.Sprint(gcpErrorAttrs(err))
	for _, want := range []string{"finding Application Default Credentials", "credentials_file_missing"} {
		if !strings.Contains(attrs, want) {
			t.Errorf("gcpErrorAttrs() = %s, want it to contain %q", attrs, want)
		}
	}
}

func TestGCPErrorAttrsNameCommonFailures(t *testing.T) {
	const secret = "metadata-body-secret"
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{
			name: "no credentials",
			err:  &gcpStageError{stage: "finding Application Default Credentials", err: errors.New("google: could not find default credentials. See https://cloud.google.com/docs/authentication/external/set-up-adc for more information")},
			want: []string{"error_kind=no_credentials"},
		},
		{
			name: "not on GCE",
			err:  errors.New("oauth2/google: can't get a token from the metadata service; not running on GCE"),
			want: []string{"error_kind=metadata_unavailable"},
		},
		{
			name: "metadata not defined",
			err:  metadata.NotDefinedError("instance/service-accounts/default/token"),
			want: []string{"error_kind=metadata_not_defined"},
		},
		{
			name: "metadata status",
			err:  &metadata.Error{Code: http.StatusServiceUnavailable, Message: secret},
			want: []string{"error_kind=metadata", "http_status=503"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attrs := fmt.Sprint(gcpErrorAttrsPairs(gcpErrorAttrs(tc.err)))
			for _, want := range tc.want {
				if !strings.Contains(attrs, want) {
					t.Errorf("gcpErrorAttrs() = %s, want it to contain %q", attrs, want)
				}
			}
			if strings.Contains(attrs, secret) {
				t.Errorf("gcpErrorAttrs() = %s leaks the error message", attrs)
			}
		})
	}
}

// gcpErrorAttrsPairs joins slog key-value pairs as key=value.
func gcpErrorAttrsPairs(attrs []any) []string {
	var pairs []string
	for i := 0; i+1 < len(attrs); i += 2 {
		pairs = append(pairs, fmt.Sprintf("%v=%v", attrs[i], attrs[i+1]))
	}
	return pairs
}

// Credentials are looked up once per set of scopes and their token source,
// which caches the token itself, is reused. A failed lookup is retried.
func TestGCPCredentialsReuseTheTokenSource(t *testing.T) {
	c := newGCPCredentials()
	finds := map[string]int{}
	fail := true
	c.find = func(ctx context.Context, scopes ...string) (*google.Credentials, error) {
		if ctx.Err() != nil {
			t.Error("credentials were found with a cancelled context, which their token source keeps")
		}
		key := gcpScopeKey(scopes)
		finds[key]++
		if fail {
			return nil, errors.New("google: could not find default credentials")
		}
		return &google.Credentials{TokenSource: oauth2.StaticTokenSource(gcpToken("ya29."+key, time.Hour))}, nil
	}

	if _, err := c.token([]string{gcpDefaultScope}); err == nil {
		t.Fatal("token() error = nil, want the lookup error")
	}
	fail = false
	for range 3 {
		tok, err := c.token([]string{gcpDefaultScope})
		if err != nil || tok.AccessToken != "ya29."+gcpDefaultScope {
			t.Fatalf("token() = %v, %v", tok, err)
		}
	}
	readOnly := "https://www.googleapis.com/auth/cloud-platform.read-only"
	if tok, err := c.token([]string{readOnly}); err != nil || tok.AccessToken != "ya29."+readOnly {
		t.Fatalf("read-only token() = %v, %v", tok, err)
	}
	if finds[gcpDefaultScope] != 2 || finds[readOnly] != 1 {
		t.Fatalf("lookups = %v, want two for the default scope (one failed) and one for read-only", finds)
	}
}

func TestAuthForURLRoutesGCPType(t *testing.T) {
	g := testGCPTokens()
	g.getToken = func(scopes []string) (*oauth2.Token, error) {
		if !slices.Equal(scopes, []string{"https://www.googleapis.com/auth/cloud-platform.read-only"}) {
			t.Errorf("scopes = %q, want the configured scope", scopes)
		}
		return gcpToken("ya29.secret", time.Hour), nil
	}

	s := &Server{
		gcp: g,
		cfg: &config.Config{Upstream: config.UpstreamConfig{
			Auth: map[string]config.AuthConfig{
				"https://europe-west3-npm.pkg.dev/my-project/npm-remote": {
					Type:   "gcp",
					Scopes: []string{"https://www.googleapis.com/auth/cloud-platform.read-only"},
				},
				"https://ghcr.io": {Type: "bearer", Token: "ghcr-token"},
			},
		}},
	}

	name, value := s.authForURL("https://europe-west3-npm.pkg.dev/my-project/npm-remote/leftpad")
	if name != "Authorization" || value != "Bearer ya29.secret" {
		t.Fatalf("gcp authForURL() = %q, %q", name, value)
	}

	name, value = s.authForURL("https://ghcr.io/v2/owner/repo/blobs/sha256:abc")
	if name != "Authorization" || value != "Bearer ghcr-token" {
		t.Fatalf("bearer authForURL() = %q, %q", name, value)
	}

	for _, other := range []string{
		"https://europe-west3-npm.pkg.dev/my-project/other-repo/leftpad",
		"https://europe-west3-npm.pkg.dev.evil.test/my-project/npm-remote/leftpad",
		"https://registry.npmjs.org/leftpad",
	} {
		if name, value := s.authForURL(other); name != "" || value != "" {
			t.Errorf("authForURL(%q) = %q, %q; want empty", other, name, value)
		}
	}
}

func TestAuthForURLExpandsGCPUsername(t *testing.T) {
	t.Setenv("GCP_AUTH_USER", "oauth2accesstoken")
	g := testGCPTokens()
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		return gcpToken("ya29.secret", time.Hour), nil
	}
	s := &Server{
		gcp: g,
		cfg: &config.Config{Upstream: config.UpstreamConfig{
			Auth: map[string]config.AuthConfig{
				"https://europe-west3-python.pkg.dev/my-project/env":   {Type: "gcp", Username: "${GCP_AUTH_USER}"},
				"https://europe-west3-python.pkg.dev/my-project/lit":   {Type: "gcp", Username: "literal"},
				"https://europe-west3-python.pkg.dev/my-project/unset": {Type: "gcp", Username: "${GCP_AUTH_UNSET_USER}"},
			},
		}},
	}

	for _, tc := range []struct{ url, want string }{
		{"https://europe-west3-python.pkg.dev/my-project/env/simple/", "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2accesstoken:ya29.secret"))},
		{"https://europe-west3-python.pkg.dev/my-project/lit/simple/", "Basic " + base64.StdEncoding.EncodeToString([]byte("literal:ya29.secret"))},
		{"https://europe-west3-python.pkg.dev/my-project/unset/simple/", "Bearer ya29.secret"},
	} {
		if name, value := s.authForURL(tc.url); name != "Authorization" || value != tc.want {
			t.Errorf("authForURL(%q) = %q, %q; want %q", tc.url, name, value, tc.want)
		}
	}
}

func TestGCPTokenIsNotSentToRedirectTarget(t *testing.T) {
	g := testGCPTokens()
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		return gcpToken("ya29.secret", time.Hour), nil
	}

	var atOther atomic.Value
	atOther.Store("unset")
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atOther.Store(r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "tarball")
	}))
	defer other.Close()

	var atRegistry atomic.Value
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atRegistry.Store(r.Header.Get("Authorization"))
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	defer registry.Close()

	s := &Server{
		gcp: g,
		cfg: &config.Config{Upstream: config.UpstreamConfig{
			Auth: map[string]config.AuthConfig{registry.URL: {Type: "gcp"}},
		}},
	}
	client := &http.Client{Transport: httpclient.NewTransport(http.DefaultTransport, s.authForURL)}

	resp, err := client.Get(registry.URL + "/leftpad/-/leftpad-1.0.0.tgz")
	if err != nil {
		t.Fatalf("GET registry: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got := atRegistry.Load(); got != "Bearer ya29.secret" {
		t.Errorf("registry Authorization = %q, want the access token", got)
	}
	if got := atOther.Load(); got != "" {
		t.Errorf("redirect target Authorization = %q, want none", got)
	}
}

func TestGCPAuthFailureReturnsUpstreamChallenge(t *testing.T) {
	g := testGCPTokens()
	var tokenRequests atomic.Int32
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		tokenRequests.Add(1)
		return nil, errors.New("could not find default credentials")
	}

	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("Authorization = %q, want empty", got)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="https://europe-west3-npm.pkg.dev"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()

	s := &Server{
		gcp: g,
		cfg: &config.Config{Upstream: config.UpstreamConfig{
			Auth: map[string]config.AuthConfig{upstream.URL: {Type: "gcp"}},
		}},
	}
	client := &http.Client{Transport: httpclient.NewTransport(http.DefaultTransport, s.authForURL)}

	resp, err := client.Get(upstream.URL + "/leftpad")
	if err != nil {
		t.Fatalf("GET upstream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
	if got := tokenRequests.Load(); got != 1 {
		t.Errorf("token requests = %d, want 1", got)
	}
	if got := upstreamRequests.Load(); got != 1 {
		t.Errorf("upstream requests = %d, want 1", got)
	}
}

// authIdentityForURL names which credentials a URL gets, not their value, so
// a gcp token refreshed between two lookups is still the same credentials.
func TestAuthIdentityForURLIgnoresTokenRotation(t *testing.T) {
	g := testGCPTokens()
	var n atomic.Int32
	g.getToken = func(_ []string) (*oauth2.Token, error) {
		return gcpToken(fmt.Sprintf("ya29.%d", n.Add(1)), time.Hour), nil
	}
	readOnly := "https://www.googleapis.com/auth/cloud-platform.read-only"
	s := &Server{
		gcp: g,
		cfg: &config.Config{Upstream: config.UpstreamConfig{
			Auth: map[string]config.AuthConfig{
				"https://europe-west3-npm.pkg.dev/my-project":    {Type: "gcp"},
				"https://europe-west3-docker.pkg.dev":            {Type: "gcp", Scopes: []string{gcpDefaultScope}},
				"https://europe-west3-python.pkg.dev/my-project": {Type: "gcp", Username: "oauth2accesstoken"},
				"https://europe-west3-go.pkg.dev/my-project":     {Type: "gcp", Scopes: []string{readOnly}},
				"https://ghcr.io":                                {Type: "bearer", Token: "ghcr-token"},
				"https://ghcr.example.com":                       {Type: "bearer", Token: "ghcr-token"},
			},
		}},
	}

	npm := s.authIdentityForURL("https://europe-west3-npm.pkg.dev/my-project/npm/leftpad")
	_, before := s.authForURL("https://europe-west3-npm.pkg.dev/my-project/npm/leftpad")
	g.mu.Lock()
	g.cache = map[string]gcpCachedToken{}
	g.mu.Unlock()
	_, after := s.authForURL("https://europe-west3-npm.pkg.dev/my-project/npm/leftpad")
	if before == after {
		t.Fatalf("token did not rotate: %q", before)
	}
	if got := s.authIdentityForURL("https://europe-west3-npm.pkg.dev/my-project/npm/leftpad"); got != npm || got == "" {
		t.Errorf("identity changed with the token: %q, then %q", npm, got)
	}
	if got := s.authIdentityForURL("https://europe-west3-docker.pkg.dev/v2/my-project/img/manifests/1"); got != npm {
		t.Errorf("entries with the same scopes and username: identities %q and %q, want the same", npm, got)
	}
	for _, other := range []string{
		"https://europe-west3-python.pkg.dev/my-project/pypi/simple/",
		"https://europe-west3-go.pkg.dev/my-project/go/mod",
		"https://ghcr.io/v2/owner/repo/blobs/sha256:abc",
		"https://registry.npmjs.org/leftpad",
	} {
		if got := s.authIdentityForURL(other); got == npm {
			t.Errorf("identity for %s = the npm entry's, want different credentials", other)
		}
	}
	if a, b := s.authIdentityForURL("https://ghcr.io/v2/x"), s.authIdentityForURL("https://ghcr.example.com/v2/x"); a != b || a == "" {
		t.Errorf("static entries with the same header: identities %q and %q, want the same", a, b)
	}
	if got := s.authIdentityForURL("https://registry.npmjs.org/leftpad"); got != "" {
		t.Errorf("identity without an entry = %q, want empty", got)
	}
}
