package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"path"
	"regexp"
	"strings"
)

const (
	urlEcosystem = "url"

	// urlVersionHexLen is how much of the sha256 of a request's path, query
	// and pinned digest identifies it within its host: 128 bits, far beyond
	// any collision risk.
	urlVersionHexLen = 32

	// urlDigestSegment introduces the optional expected digest, as in
	// /url/sha256/{hex}/{host}/{path}.
	urlDigestSegment = "sha256"

	// urlDefaultFilename names an artifact whose URL path has no usable
	// last segment.
	urlDefaultFilename = "download"

	contentTypeOctetStream = "application/octet-stream"
)

var (
	// urlHostPattern accepts lowercase DNS names. Ports, userinfo and IPv6
	// literals are rejected: the route only fetches https on port 443.
	urlHostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

	urlDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

	// urlFilenameUnsafe matches what is replaced in a cached filename, which
	// becomes a storage key segment and part of a public object URL.
	urlFilenameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._+-]`)
)

// URLHandler caches any public https URL as an immutable artifact. A request
// for /url/{host}/{path}?{query} fetches https://{host}/{path}?{query} once,
// stores it in the artifact cache, and serves every later request from there
// without revalidating. /url/sha256/{hex}/{host}/{path} also checks the bytes
// against that digest: a mismatching download is rejected rather than cached.
//
// The digest is part of the cache identity, so each pin of a URL is cached on
// its own, and apart from the unpinned URL. A client's digest comes from the
// client, not from upstream metadata, so it must not decide what other
// clients get: a wrong pin only costs its own failed fetch, and builds
// pinning different bytes for one URL (an upstream that regenerated an
// archive) each keep their copy.
//
// Unlike GenericHandler this is an open proxy for its clients; it should only
// be reachable by trusted networks. Its proxy's fetcher must refuse internal
// targets and must not carry configured upstream credentials.
//
// With directServe, GET requests are redirected to the stored object (see
// Proxy.directServeURL), so cache hits never stream through the proxy.
type URLHandler struct {
	proxy       *Proxy
	directServe bool

	// upstreamBase maps a host to the URL its paths are appended to.
	// Tests point it at an httptest server.
	upstreamBase func(host string) string
}

// NewURLHandler creates a /url/ handler. proxy.Fetcher is used for upstream
// downloads. The handler does its own redirects, so proxy.DirectServe is
// turned off: url_proxy.direct_serve, not storage.direct_serve, decides.
func NewURLHandler(proxy *Proxy, directServe bool) *URLHandler {
	proxy.DirectServe = false
	return &URLHandler{
		proxy:        proxy,
		directServe:  directServe,
		upstreamBase: func(host string) string { return "https://" + host },
	}
}

// urlRequest is one parsed /url/ request.
type urlRequest struct {
	host        string
	escapedPath string // with a leading slash, as received
	query       string
	digest      string // lowercase hex sha256, or empty
	version     string
	filename    string
}

// parseURLRequest splits a /url/ request path (prefix already stripped) into
// its target and cache identity.
func parseURLRequest(r *http.Request) (urlRequest, bool) {
	escaped := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	if containsPathTraversal(r.URL.Path) || strings.Contains(r.URL.Path, "\\") {
		return urlRequest{}, false
	}

	var req urlRequest
	first, rest, _ := strings.Cut(escaped, "/")
	if first == urlDigestSegment {
		digest, after, _ := strings.Cut(rest, "/")
		digest = strings.ToLower(digest)
		if !urlDigestPattern.MatchString(digest) {
			return urlRequest{}, false
		}
		req.digest = digest
		escaped = after
	}

	host, tail, ok := strings.Cut(escaped, "/")
	host = strings.ToLower(host)
	if !ok || tail == "" || !validURLHost(host) {
		return urlRequest{}, false
	}
	req.host = host
	req.escapedPath = "/" + tail
	req.query = r.URL.RawQuery
	req.version = urlVersion(req.escapedPath, req.query, req.digest)
	req.filename = urlFilename(r.URL.Path)
	return req, true
}

// urlVersion is the cache version of a URL within its host. A pinned digest
// is part of it, so a request can only ever reach copies verified against
// its own pin.
func urlVersion(escapedPath, query, digest string) string {
	key := escapedPath + "?" + query
	if digest != "" {
		key = urlDigestSegment + ":" + digest + "\x00" + key
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:urlVersionHexLen]
}

func validURLHost(host string) bool {
	if !urlHostPattern.MatchString(host) {
		return false
	}
	// A bare dotted quad also matches the DNS pattern; accept it only as a
	// well-formed IPv4 address. safehttp still refuses internal ones.
	if ip := net.ParseIP(host); ip != nil {
		return ip.To4() != nil
	}
	return strings.Contains(host, ".")
}

// urlFilename derives a storage-safe filename from the last path segment.
func urlFilename(decodedPath string) string {
	if strings.HasSuffix(decodedPath, "/") {
		return urlDefaultFilename
	}
	name := urlFilenameUnsafe.ReplaceAllString(path.Base(decodedPath), "_")
	if name == "" || name == "." || name == ".." || strings.Trim(name, "_") == "" {
		return urlDefaultFilename
	}
	return name
}

func (req urlRequest) upstreamURL(base string) string {
	u := base + req.escapedPath
	if req.query != "" {
		u += "?" + req.query
	}
	return u
}

func (h *URLHandler) artifactRequest(req urlRequest) ArtifactRequest {
	a := ArtifactRequest{
		Ecosystem:   urlEcosystem,
		Name:        req.host,
		Version:     req.version,
		Filename:    req.filename,
		DownloadURL: req.upstreamURL(h.upstreamBase(req.host)),
	}
	if req.digest != "" {
		a.Digest = urlDigestSegment + ":" + req.digest
	}
	return a
}

// Routes returns the HTTP handler for /url/ requests. Mount it at /url.
func (h *URLHandler) Routes() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		req, ok := parseURLRequest(r)
		if !ok {
			http.Error(w, "expected /url/[sha256/{hex}/]{host}/{path}", http.StatusBadRequest)
			return
		}
		// The query is left out: download hosts put tokens there, such as
		// the signature of a presigned URL.
		h.proxy.Logger.Debug("url download",
			"host", req.host, "path", req.escapedPath, "sha256", req.digest)

		if r.Method == http.MethodGet && h.directServe {
			h.serveRedirect(w, r, req)
			return
		}
		h.serveStreamed(w, r, req)
	})
}

// serveStreamed streams the artifact through the proxy, or for HEAD answers
// from the cache record. The shared pipeline refetches a record whose object
// is gone.
func (h *URLHandler) serveStreamed(w http.ResponseWriter, r *http.Request, req urlRequest) {
	result, err := h.proxy.StreamAcquire(r.Context(), h.artifactRequest(req))
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to fetch url")
		return
	}
	h.serve(w, r, result)
}

// serveRedirect redirects a GET to the stored object, fetching it first on
// a miss. Acquire confirms a cached object still exists before it is handed
// out, and fetches one that is gone (expired by a bucket lifecycle rule,
// say) again, so the redirect doesn't lead to a missing key.
func (h *URLHandler) serveRedirect(w http.ResponseWriter, r *http.Request, req urlRequest) {
	ctx := r.Context()
	p := h.proxy
	a, err := p.Acquire(ctx, h.artifactRequest(req))
	if err != nil {
		p.serveArtifactError(w, err, "failed to fetch url")
		return
	}
	// An object fetched but not recorded is deleted once released, so it
	// can't be redirected to; it is streamed, holding it until it is read.
	if a.release == nil {
		redirect, err := p.directServeURL(ctx, a.StoragePath)
		if err == nil {
			h.serve(w, r, &CacheResult{Artifact: a.Artifact, Cached: a.Cached(), RedirectURL: redirect})
			return
		}
		p.Logger.Warn("cannot redirect to stored url artifact, streaming it",
			"path", a.StoragePath, "error", err)
	}
	result, err := p.Open(ctx, a)
	if err == nil && result == nil {
		// A cached object that can't be served now; StreamAcquire fetches it again.
		h.serveStreamed(w, r, req)
		return
	}
	if err != nil {
		p.serveArtifactError(w, err, "failed to read cached url")
		return
	}
	h.serve(w, r, result)
}

func (h *URLHandler) serve(w http.ResponseWriter, r *http.Request, result *CacheResult) {
	if result.Artifact.MediaType == "" {
		result.Artifact.MediaType = contentTypeOctetStream
	}
	ServeArtifactRequest(w, r, result)
}
