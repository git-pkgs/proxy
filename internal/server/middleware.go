package server

import (
	"context"
	"log/slog"
	"net/http"

	"strings"
	"sync/atomic"
	"time"

	"github.com/git-pkgs/proxy/internal/accesslog"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/proxy/internal/metrics/prom"
	"github.com/git-pkgs/proxy/internal/protocol"
	"github.com/go-chi/chi/v5/middleware"
)

var requestCounter atomic.Uint64

// RequestIDMiddleware adds a sequential request ID to the context and response headers.
// IDs are formatted as [001], [002], etc. for easy log correlation.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = requestCounter.Add(1)
		requestID := middleware.GetReqID(r.Context())

		// Store formatted ID in context
		ctx := accesslog.WithRequestID(r.Context(), requestID)

		// Add to response header for client tracking
		w.Header().Set("X-Request-ID", requestID)

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// GetRequestID retrieves the request ID from context.
func GetRequestID(ctx context.Context) string {
	return accesslog.RequestID(ctx)
}

// markRequestContext marks each client request so upstream fetches it starts
// outlive a client that hangs up, and so a HEAD answered from the cache does
// not open the stored object.
func markRequestContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := handler.DetachUpstreamFetch(r.Context())
		switch {
		case r.Method == http.MethodHead:
			ctx = handler.ServingHead(ctx)
		case r.Method == http.MethodGet && r.Header.Get("Range") == "":
			ctx = handler.StreamCacheMiss(ctx)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// LoggerMiddleware logs HTTP requests with request ID correlation.
func (s *Server) LoggerMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		requestID := GetRequestID(r.Context())

		rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}

		// Deferred because a truncated upstream relay aborts the handler with
		// http.ErrAbortHandler, which would otherwise leave the request out of
		// the log, the metrics and the access log entirely.
		defer func() {
			duration := time.Since(start)
			userAgent := r.UserAgent()
			client := clientName(userAgent)
			addr := clientAddr(r, s.trustsForwardedFor())
			ecosystem := protocol.Ecosystem(r.URL.Path)

			level := slog.LevelInfo
			if rw.status >= http.StatusBadRequest {
				level = slog.LevelWarn
			}
			s.logger.Log(r.Context(), level, "request",
				"request_id", requestID,
				"method", r.Method,
				"path", r.URL.Path,
				"status", rw.status,
				"duration", duration,
				"bytes", rw.bytes,
				"client", client,
				"remote", r.RemoteAddr,
				"remote_ip", addr)

			if countsAsTraffic(r.URL.Path) {
				prom.RecordRequest(ecosystem, rw.status, duration)
				prom.RecordResponse(ecosystem, client, rw.bytes)
				s.sources.Record(addr, client, rw.bytes)
			}

			if s.accessLog != nil {
				if err := s.accessLog.Write(accesslog.Entry{
					Event:      accesslog.EventRequest,
					RequestID:  requestID,
					Method:     r.Method,
					Path:       r.URL.EscapedPath(),
					StatusCode: rw.status,
					DurationMS: duration.Milliseconds(),
					RemoteAddr: r.RemoteAddr,
					RemoteIP:   addr,
					UserAgent:  userAgent,
					Client:     client,
					Ecosystem:  ecosystem,
					Bytes:      rw.bytes,
				}); err != nil {
					s.logger.Error("failed to write access log", "error", err)
				}
			}
		}()

		next.ServeHTTP(rw, r)
	})
}

// The UI and /metrics scrapes are left out of the request and byte counters
// so that viewing the numbers does not change them.
func countsAsTraffic(path string) bool {
	return path != "/metrics" && path != "/ui" && !strings.HasPrefix(path, "/ui/")
}

// frameAncestorsNone stops other sites from framing the web UI, where a
// framed page could trick a signed-in user into clicking Delete.
const frameAncestorsNone = "frame-ancestors 'none'"

func denyFraming(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", frameAncestorsNone)
		next.ServeHTTP(w, r)
	})
}
