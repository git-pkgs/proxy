package protocol

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/git-pkgs/proxy/internal/config"
)

// rejectQueryInPath refuses requests whose decoded path contains '?', '#'
// or ';'. Handlers build upstream URLs from the decoded path, where '?' or
// '#' would end the path: busybox.apk%3F/foo-9.9-r0.apk fetches busybox but
// is parsed and cached as foo, under the wrong PURL and past the denylist.
// Tomcat and Jetty drop ";params" from a path segment, so 1.0;x/evil-1.0.jar
// would be served as version 1.0 while the proxy checks 1.0;x. Composer
// archives are exempt: their upstream URL comes from the package metadata,
// and git branch versions such as dev-fix/#42 may contain '#' or ';'.
func rejectQueryInPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.ContainsAny(r.URL.Path, "?#;") && !strings.HasPrefix(r.URL.Path, "/composer/files/") {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// DecodeDoubleEscapedPath serves a package path that was percent-escaped
// twice as the path escaped once. A repository manager in front of the proxy
// may escape the client's path again, so gcc-c%2B%2B-10.rpm arrives as
// gcc-c%252B%252B-10.rpm. The request goes on as if it had come escaped once:
// the handlers check the name the upstream is asked for. It runs before
// routing, on the package routes rejectDoubleEscapedPath guards, and leaves
// alone what it can't decode to a path without escapes, which is refused there.
func DecodeDoubleEscapedPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if once, ok := escapedOnce(r.URL.Path); ok {
			u := *r.URL
			u.Path, u.RawPath = once.Path, once.RawPath
			r2 := new(http.Request)
			*r2 = *r
			r2.URL = &u
			r = r2
		}
		next.ServeHTTP(w, r)
	})
}

// escapedOnce parses a decoded package path that still holds percent-escapes
// as the escaped path it is, when decoding it leaves none.
func escapedOnce(path string) (*url.URL, bool) {
	if !hasPercentEscape(path) || strings.ContainsAny(path, "?#") {
		return nil, false
	}
	route := path
	if rest, ok := strings.CutPrefix(route, "/cooldown/"); ok {
		_, rest, _ = strings.Cut(rest, "/")
		route = "/" + rest
	}
	switch Ecosystem(route) {
	case "other", "generic", "git":
		return nil, false
	}
	if strings.HasPrefix(route, "/composer/files/") {
		return nil, false
	}
	once, err := url.ParseRequestURI(path)
	if err != nil || hasPercentEscape(once.Path) {
		return nil, false
	}
	return once, true
}

// rejectDoubleEscapedPath refuses requests whose decoded path still holds a
// percent-escape. Handlers parse and check the decoded path, where
// rails-7.0.%30.gem is version 7.0.%30, and append the same string to the
// upstream URL; the upstream decodes it once more and serves rails-7.0.0.gem,
// past the denylist and cooldown that looked at another version.
// DecodeDoubleEscapedPath has already decoded a path escaped twice (%2530),
// so this refuses what it left alone, such as a path escaped three times. A
// '%' that doesn't start an escape passes. Composer archives are exempt, as
// in rejectQueryInPath.
func rejectDoubleEscapedPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasPercentEscape(r.URL.Path) && !strings.HasPrefix(r.URL.Path, "/composer/files/") {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hasPercentEscape reports whether p contains '%' followed by two hex digits.
func hasPercentEscape(p string) bool {
	const escapeLen = 3
	for i := 0; i+escapeLen <= len(p); i++ {
		if p[i] == '%' && isHex(p[i+1]) && isHex(p[i+2]) {
			return true
		}
	}
	return false
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// rejectDotSegments refuses requests whose decoded path has a '.' or '..'
// segment. Routers clean literal dot segments, but encoded ones such as
// %2e%2e reach the handlers, and several of them append the path to the
// upstream URL, where the upstream resolves it outside the configured base
// path. Backslashes count as separators, and the path is decoded once more
// so double-encoded segments are refused too.
func rejectDotSegments(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if config.HasDotSegment(r.URL.Path) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sandboxUpstreamContent keeps package-route responses from running as pages
// on the proxy's origin, which also serves /ui. Their bodies, and usually
// their Content-Type, come from upstreams or from whoever pushed a hosted
// package, so an artifact served as text/html or image/svg+xml could otherwise
// run scripts with access to the UI. nosniff stops browsers from guessing a
// renderable type, and a sandbox policy runs anything that does render with
// scripts disabled and an opaque origin. Package managers ignore both
// headers. Archive files browsed from /ui get the same headers in browse.go.
func sandboxUpstreamContent(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		next.ServeHTTP(w, r)
	})
}
