package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/sync/singleflight"
)

const (
	gcpDefaultScope         = "https://www.googleapis.com/auth/cloud-platform"
	gcpTokenTimeout         = 10 * time.Second
	gcpTokenFailureBackoff  = 30 * time.Second
	gcpDefaultTokenLifetime = time.Hour

	// gcpTokenSkew is the early refresh Google's own auth libraries use. The
	// metadata server keeps handing out a cached token until as little as four
	// minutes before it expires, so a longer skew could ask it again on every
	// request in that window and get the same token back.
	gcpTokenSkew = 225 * time.Second

	// gcpTokenMinRefresh is the longest a token that expires sooner than the
	// skew is kept before it is refreshed, so such a token isn't fetched
	// again for every request.
	gcpTokenMinRefresh = 10 * time.Second

	// gcpTokenMinRefreshShare is the share of a short-lived token's
	// remaining lifetime it is kept for at least, as a divisor: a half.
	gcpTokenMinRefreshShare = 2
)

var (
	errGCPEmptyToken   = errors.New("empty access token")
	errGCPExpiredToken = errors.New("access token already expired")
)

// gcpTokens caches Google OAuth2 access tokens per set of scopes and refreshes
// them on demand when they expire. Tokens come from Application Default
// Credentials, so GKE Workload Identity, an attached service account on GCE or
// Cloud Run, GOOGLE_APPLICATION_CREDENTIALS and gcloud user credentials all
// work without extra configuration.
type gcpTokens struct {
	logger *slog.Logger

	mu    sync.Mutex
	cache map[string]gcpCachedToken
	sf    singleflight.Group

	// timeout bounds how long a request waits for a token. Overridable in
	// tests.
	timeout time.Duration

	// getToken fetches a fresh access token for the given scopes. Overridable
	// in tests.
	getToken func(scopes []string) (*oauth2.Token, error)
}

type gcpCachedToken struct {
	value     string
	refreshAt time.Time
	expiresAt time.Time
}

func newGCPTokens(logger *slog.Logger) *gcpTokens {
	return &gcpTokens{
		logger:   logger,
		cache:    make(map[string]gcpCachedToken),
		timeout:  gcpTokenTimeout,
		getToken: newGCPCredentials().token,
	}
}

// header returns an Authorization header carrying an access token for scopes
// (the cloud-platform scope when empty), as Bearer or, when username is set,
// as Basic with the token as the password.
func (g *gcpTokens) header(username string, scopes []string) (name, value string) {
	if len(scopes) == 0 {
		scopes = []string{gcpDefaultScope}
	}
	tok := g.token(gcpScopeKey(scopes), scopes)
	if tok.value == "" {
		return "", ""
	}
	if username != "" {
		return "Authorization", "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+tok.value))
	}
	return "Authorization", "Bearer " + tok.value
}

// token returns the cached token for key, refreshing it when it is due.
// Concurrent refreshes for the same scopes share a single fetch. A token that
// is due for refresh but has not expired is returned at once while the
// refresh runs in the background, so a request only waits for a fetch when
// there is no token it can use. If a refresh fails, another is delayed
// briefly.
func (g *gcpTokens) token(key string, scopes []string) gcpCachedToken {
	now := time.Now()
	tok, ok := g.cached(key)
	if ok && now.Before(tok.refreshAt) {
		return tok
	}
	// DoChan's channel is buffered, so a caller that doesn't wait for it
	// leaves nothing blocked.
	ch := g.sf.DoChan(key, func() (any, error) {
		if tok, ok := g.fresh(key); ok {
			return tok, nil
		}
		return g.refresh(key, scopes), nil
	})
	if ok && tok.value != "" && now.Before(tok.expiresAt) {
		return tok
	}
	return (<-ch).Val.(gcpCachedToken)
}

func (g *gcpTokens) refresh(key string, scopes []string) gcpCachedToken {
	tok, err := g.fetch(key, scopes)
	if err != nil {
		g.logger.Error("fetching Google access token", append([]any{"scopes", key}, gcpErrorAttrs(err)...)...)
		return g.cacheFailure(key)
	}
	return tok
}

// fetch gets a token and caches it, giving up waiting after the timeout. The
// metadata server token source on GCE and GKE doesn't take a context and
// retries on its own for up to about 15 seconds, so the fetch runs in its own
// goroutine, which is left to finish if it is still going when the timeout
// expires. It caches a token that arrives late, so the next request uses it
// rather than waiting out the failure backoff.
func (g *gcpTokens) fetch(key string, scopes []string) (gcpCachedToken, error) {
	timer := time.NewTimer(g.timeout)
	defer timer.Stop()

	type result struct {
		token gcpCachedToken
		err   error
	}
	done := make(chan result, 1)
	go func() {
		t, err := g.getToken(scopes)
		var tok gcpCachedToken
		if err == nil {
			tok, err = newGCPCachedToken(t, time.Now())
		}
		if err == nil {
			g.storeToken(key, tok)
		}
		done <- result{tok, err}
	}()
	select {
	case r := <-done:
		return r.token, r.err
	case <-timer.C:
		return gcpCachedToken{}, fmt.Errorf("no token after %v: %w", g.timeout, context.DeadlineExceeded)
	}
}

// newGCPCachedToken checks a fetched token and works out when to refresh it:
// the skew before it expires, but not sooner than half its remaining
// lifetime or gcpTokenMinRefresh, whichever is shorter.
func newGCPCachedToken(t *oauth2.Token, now time.Time) (gcpCachedToken, error) {
	if t == nil || t.AccessToken == "" {
		return gcpCachedToken{}, errGCPEmptyToken
	}
	expiresAt := t.Expiry
	if expiresAt.IsZero() {
		expiresAt = now.Add(gcpDefaultTokenLifetime)
	}
	if !now.Before(expiresAt) {
		return gcpCachedToken{}, errGCPExpiredToken
	}
	refreshAt := expiresAt.Add(-gcpTokenSkew)
	if floor := now.Add(min(expiresAt.Sub(now)/gcpTokenMinRefreshShare, gcpTokenMinRefresh)); refreshAt.Before(floor) {
		refreshAt = floor
	}
	return gcpCachedToken{value: t.AccessToken, refreshAt: refreshAt, expiresAt: expiresAt}, nil
}

func (g *gcpTokens) fresh(key string) (gcpCachedToken, bool) {
	tok, ok := g.cached(key)
	return tok, ok && time.Now().Before(tok.refreshAt)
}

// cacheFailure delays the next refresh after a failed one. A cached token
// that hasn't expired stays in use until it does.
func (g *gcpTokens) cacheFailure(key string) gcpCachedToken {
	now := time.Now()
	retryAt := now.Add(gcpTokenFailureBackoff)
	g.mu.Lock()
	defer g.mu.Unlock()
	tok, ok := g.cache[key]
	if ok && tok.value != "" && now.Before(tok.expiresAt) {
		if retryAt.After(tok.expiresAt) {
			retryAt = tok.expiresAt
		}
		// A token that arrived since the refresh started is not due yet.
		if tok.refreshAt.Before(retryAt) {
			tok.refreshAt = retryAt
		}
	} else {
		tok = gcpCachedToken{refreshAt: retryAt, expiresAt: retryAt}
	}
	g.cache[key] = tok
	return tok
}

func (g *gcpTokens) cached(key string) (gcpCachedToken, bool) {
	g.mu.Lock()
	tok, ok := g.cache[key]
	g.mu.Unlock()
	return tok, ok
}

func (g *gcpTokens) store(key string, tok gcpCachedToken) {
	g.mu.Lock()
	g.cache[key] = tok
	g.mu.Unlock()
}

// storeToken caches a fetched token unless the cache holds one that lasts
// longer, which a fetch that finished late must not replace.
func (g *gcpTokens) storeToken(key string, tok gcpCachedToken) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if cur, ok := g.cache[key]; ok && cur.value != "" && tok.expiresAt.Before(cur.expiresAt) {
		return
	}
	g.cache[key] = tok
}

// gcpErrorAttrs describes a token fetch failure without its message. The
// error text can carry credential material: external account credentials
// sourced from an executable put the executable's whole response, which can
// hold the subject token, into the error when it doesn't parse, and a failed
// token exchange quotes the response body. So only the kind of failure, the
// stage it happened at, and an HTTP status and OAuth2 error code are logged.
// The kinds that tell common setup problems apart are recognised by type or by
// messages the Google libraries return as fixed text.
func gcpErrorAttrs(err error) []any {
	var attrs []any
	var stage *gcpStageError
	if errors.As(err, &stage) {
		attrs = append(attrs, "stage", stage.stage)
	}

	var retrieve *oauth2.RetrieveError
	var netErr net.Error
	var notDefined metadata.NotDefinedError
	var metadataErr *metadata.Error
	switch {
	case errors.Is(err, errGCPEmptyToken):
		attrs = append(attrs, "error_kind", "empty_token")
	case errors.Is(err, errGCPExpiredToken):
		attrs = append(attrs, "error_kind", "expired_token")
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		attrs = append(attrs, "error_kind", "timeout")
	case errors.Is(err, fs.ErrNotExist):
		attrs = append(attrs, "error_kind", "credentials_file_missing")
	case strings.Contains(err.Error(), "google: could not find default credentials"):
		attrs = append(attrs, "error_kind", "no_credentials")
	case strings.Contains(err.Error(), "can't get a token from the metadata service; not running on GCE"):
		attrs = append(attrs, "error_kind", "metadata_unavailable")
	case errors.As(err, &notDefined):
		attrs = append(attrs, "error_kind", "metadata_not_defined")
	case errors.As(err, &metadataErr):
		attrs = append(attrs, "error_kind", "metadata", "http_status", metadataErr.Code)
	case errors.As(err, &retrieve):
		attrs = append(attrs, "error_kind", "http")
		if retrieve.Response != nil {
			attrs = append(attrs, "http_status", retrieve.Response.StatusCode)
		}
		if retrieve.ErrorCode != "" {
			attrs = append(attrs, "oauth_error", retrieve.ErrorCode)
		}
	case errors.As(err, &netErr):
		attrs = append(attrs, "error_kind", "network")
	default:
		attrs = append(attrs, "error_kind", "other")
	}
	return attrs
}

// gcpStageError records which step of getting a token failed.
type gcpStageError struct {
	stage string
	err   error
}

func (e *gcpStageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *gcpStageError) Unwrap() error { return e.err }

// gcpScopeKey identifies a set of scopes regardless of order and repeats.
func gcpScopeKey(scopes []string) string {
	sorted := slices.Clone(scopes)
	slices.Sort(sorted)
	return strings.Join(slices.Compact(sorted), " ")
}

// gcpCredentials looks up Application Default Credentials once per set of
// scopes and reuses their token source, which caches its token and refreshes
// it when it expires. A failed lookup is not kept, so the next fetch tries
// again.
type gcpCredentials struct {
	mu    sync.Mutex
	found map[string]*google.Credentials

	// find looks up the credentials. Overridable in tests.
	find func(ctx context.Context, scopes ...string) (*google.Credentials, error)
}

func newGCPCredentials() *gcpCredentials {
	return &gcpCredentials{found: make(map[string]*google.Credentials), find: google.FindDefaultCredentials}
}

func (c *gcpCredentials) token(scopes []string) (*oauth2.Token, error) {
	creds, err := c.credentials(scopes)
	if err != nil {
		return nil, &gcpStageError{stage: "finding Application Default Credentials", err: err}
	}
	t, err := creds.TokenSource.Token()
	if err != nil {
		return nil, &gcpStageError{stage: "getting a token from the credentials", err: err}
	}
	return t, nil
}

func (c *gcpCredentials) credentials(scopes []string) (*google.Credentials, error) {
	key := gcpScopeKey(scopes)
	c.mu.Lock()
	cached := c.found[key]
	c.mu.Unlock()
	if cached != nil {
		return cached, nil
	}

	// The lookup reports a missing GOOGLE_APPLICATION_CREDENTIALS file
	// without wrapping the error, so it is checked here to log it as such.
	if name := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"); name != "" {
		if _, err := os.Stat(name); errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("GOOGLE_APPLICATION_CREDENTIALS names a file that does not exist: %w", err)
		}
	}
	// The token source keeps this context for every later fetch, so it must
	// not be one that gets cancelled.
	creds, err := c.find(context.Background(), scopes...)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing := c.found[key]; existing != nil {
		return existing, nil
	}
	c.found[key] = creds
	return creds, nil
}
