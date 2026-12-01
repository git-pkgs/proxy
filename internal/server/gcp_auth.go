package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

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
	getToken func(ctx context.Context, scopes []string) (*oauth2.Token, error)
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
		getToken: fetchGCPToken,
	}
}

// header returns an Authorization header carrying an access token for scopes
// (the cloud-platform scope when empty), as Bearer or, when username is set,
// as Basic with the token as the password. Concurrent refreshes for the same
// scopes share a single fetch. If a refresh fails, a cached token remains
// available until its actual expiry and another refresh is delayed briefly.
func (g *gcpTokens) header(username string, scopes []string) (name, value string) {
	if len(scopes) == 0 {
		scopes = []string{gcpDefaultScope}
	}
	key := gcpScopeKey(scopes)

	tok, ok := g.fresh(key)
	if !ok {
		v, _, _ := g.sf.Do(key, func() (any, error) {
			if tok, ok := g.fresh(key); ok {
				return tok, nil
			}
			return g.refresh(key, scopes), nil
		})
		tok = v.(gcpCachedToken)
	}

	if tok.value == "" {
		return "", ""
	}
	if username != "" {
		return "Authorization", "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+tok.value))
	}
	return "Authorization", "Bearer " + tok.value
}

func (g *gcpTokens) refresh(key string, scopes []string) gcpCachedToken {
	t, err := g.fetch(scopes)
	if err != nil {
		g.logger.Error("fetching Google access token", append([]any{"scopes", key}, gcpErrorAttrs(err)...)...)
		return g.cacheFailure(key)
	}
	if t == nil || t.AccessToken == "" {
		g.logger.Error("Google access token was empty", "scopes", key)
		return g.cacheFailure(key)
	}

	expiresAt := t.Expiry
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(gcpDefaultTokenLifetime)
	}
	tok := gcpCachedToken{
		value:     t.AccessToken,
		refreshAt: expiresAt.Add(-gcpTokenSkew),
		expiresAt: expiresAt,
	}
	g.store(key, tok)
	return tok
}

// fetch gets a token, giving up after the timeout. The metadata server token
// source on GCE and GKE doesn't take a context and retries on its own for up
// to about 15 seconds, so the fetch runs in its own goroutine, which is left
// to finish on its own if it is still going when the timeout expires.
func (g *gcpTokens) fetch(scopes []string) (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(context.Background(), g.timeout)
	defer cancel()

	type result struct {
		token *oauth2.Token
		err   error
	}
	done := make(chan result, 1)
	go func() {
		t, err := g.getToken(ctx, scopes)
		done <- result{t, err}
	}()
	select {
	case r := <-done:
		return r.token, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("no token after %v: %w", g.timeout, ctx.Err())
	}
}

func (g *gcpTokens) fresh(key string) (gcpCachedToken, bool) {
	tok, ok := g.cached(key)
	return tok, ok && time.Now().Before(tok.refreshAt)
}

func (g *gcpTokens) cacheFailure(key string) gcpCachedToken {
	now := time.Now()
	retryAt := now.Add(gcpTokenFailureBackoff)
	tok, ok := g.cached(key)
	if ok && now.Before(tok.expiresAt) {
		if retryAt.After(tok.expiresAt) {
			retryAt = tok.expiresAt
		}
		tok.refreshAt = retryAt
	} else {
		tok = gcpCachedToken{refreshAt: retryAt, expiresAt: retryAt}
	}
	g.store(key, tok)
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

// gcpErrorAttrs describes a token fetch failure without its message. The
// error text can carry credential material: external account credentials
// sourced from an executable put the executable's whole response, which can
// hold the subject token, into the error when it doesn't parse, and a failed
// token exchange quotes the response body. So only the kind of failure, the
// stage it happened at, and an HTTP status and OAuth2 error code are logged.
func gcpErrorAttrs(err error) []any {
	var attrs []any
	var stage *gcpStageError
	if errors.As(err, &stage) {
		attrs = append(attrs, "stage", stage.stage)
	}

	var retrieve *oauth2.RetrieveError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		attrs = append(attrs, "error_kind", "timeout")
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

func fetchGCPToken(ctx context.Context, scopes []string) (*oauth2.Token, error) {
	creds, err := google.FindDefaultCredentials(ctx, scopes...)
	if err != nil {
		return nil, &gcpStageError{stage: "finding Application Default Credentials", err: err}
	}
	t, err := creds.TokenSource.Token()
	if err != nil {
		return nil, &gcpStageError{stage: "getting a token from the credentials", err: err}
	}
	return t, nil
}
