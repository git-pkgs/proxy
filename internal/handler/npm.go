package handler

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/git-pkgs/integrity"
	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/jsonscan"
	"github.com/git-pkgs/proxy/internal/metadata/npm"
	"github.com/git-pkgs/proxy/internal/retention"
	"github.com/git-pkgs/proxy/internal/storage"
	"golang.org/x/sync/singleflight"
)

const (
	npmUpstream      = "https://registry.npmjs.org"
	npmAcceptDefault = "application/vnd.npm.install-v1+json;q=1.0, application/json;q=0.8"
	scopedParts      = 2 // scope + name in scoped packages

	// npmSecurityPrefix covers the audit endpoints: /-/npm/v1/security/audits,
	// .../audits/quick and .../advisories/bulk.
	npmSecurityPrefix = "/-/npm/v1/security/"

	// npmKeysPath serves the registry signing keys `npm audit signatures` reads.
	npmKeysPath = "/-/npm/v1/keys"

	// npmAttestationsPrefix serves a version's provenance and publish
	// attestations, as /-/npm/v1/attestations/{name}@{version}.
	npmAttestationsPrefix = "/-/npm/v1/attestations/"

	// npmSearchPath is what `npm search` queries, with the terms in the query
	// string. npmPingPath is what `npm ping` checks.
	npmSearchPath = "/-/v1/search"
	npmPingPath   = "/-/ping"

	// npmSecurityMaxBody caps the audit payload. Buffering it lets an oversized
	// body be refused before the upstream request starts.
	npmSecurityMaxBody = 16 << 20
)

// npm tarballs are stored under pkg:npm/{name} as purl builds it, so package
// rules use the default key mapping.
func init() {
	retention.Default.Register(retention.Spec{
		Key:              "npm",
		CanonicalPackage: retention.DefaultCanonical("npm"),
		CompareVersions:  retention.VersionOrder("npm"),
	})
}

// NPMHandler handles npm registry protocol requests.
type NPMHandler struct {
	proxy         *Proxy
	upstreamURL   string
	proxyURL      string // URL where this proxy is hosted
	routes        packageRoutes
	refreshFlight singleflight.Group
	refreshMu     sync.Mutex
	refreshAfter  map[string]time.Time
	refreshResult map[string]metadataResult
}

// NewNPMHandler creates a new npm protocol handler.
func NewNPMHandler(proxy *Proxy, proxyURL, upstreamURL string) *NPMHandler {
	if strings.TrimSpace(upstreamURL) == "" {
		upstreamURL = npmUpstream
	}

	return &NPMHandler{
		proxy:       proxy,
		upstreamURL: strings.TrimSuffix(upstreamURL, "/"),
		proxyURL:    strings.TrimSuffix(proxyURL, "/"),
	}
}

// WithPackageRoutes sends packages matching a pattern to a dedicated npm
// registry instead of the default one. See packageRoutes.
func (h *NPMHandler) WithPackageRoutes(routes map[string]string) *NPMHandler {
	h.routes = newPackageRoutes(routes)
	return h
}

// Routes returns the HTTP handler for npm requests.
// Mount this at /npm on your router.
func (h *NPMHandler) Routes() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The /-/npm/v1 endpoints share the /-/ prefix with tarball paths, so
		// they are routed before the tarball dispatch below. Audits are POSTs,
		// so they also precede the GET-only gate.
		if strings.HasPrefix(r.URL.Path, npmSecurityPrefix) {
			h.handleSecurity(w, r)
			return
		}

		// pnpm 12 checks packuments with HEAD before fetching them.
		// Artifactory and similar registry remotes also probe tarballs with
		// HEAD before downloading; answer those too. net/http leaves out the body.
		// Only .tgz under /-/ is treated as a tarball; other /-/ paths stay 405
		// (GET still reaches handleDownload and may 400 on a bad filename).
		if r.Method == http.MethodHead {
			if isPackumentPath(r.URL.Path) {
				h.handlePackageMetadata(w, r)
				return
			}
			path := strings.TrimPrefix(r.URL.Path, "/")
			if strings.Contains(path, "/-/") && strings.HasSuffix(path, ".tgz") {
				h.handleDownload(w, r)
				return
			}
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if strings.HasPrefix(r.URL.Path, npmAttestationsPrefix) {
			h.handleAttestations(w, r)
			return
		}

		switch r.URL.Path {
		case npmKeysPath:
			h.proxy.ProxyUpstream(w, r, h.upstreamURL+npmKeysPath,
				[]string{headerAccept, headerAcceptEncoding})
			return
		case npmSearchPath, npmPingPath:
			// Every query has its own answer, so these are relayed uncached
			// and keep their query string.
			upstreamURL := h.upstreamURL + r.URL.Path
			if r.URL.RawQuery != "" {
				upstreamURL += "?" + r.URL.RawQuery
			}
			h.proxy.ProxyUpstream(w, r, upstreamURL,
				[]string{headerAccept, headerAcceptEncoding})
			return
		}

		if strings.HasPrefix(r.URL.Path, npmPackagePrefix) && strings.HasSuffix(r.URL.Path, npmDistTagsSuffix) {
			h.handleDistTags(w, r)
			return
		}

		path := strings.TrimPrefix(r.URL.Path, "/")

		// Check if this is a tarball download (contains /-/)
		if strings.Contains(path, "/-/") {
			h.handleDownload(w, r)
			return
		}

		// Otherwise it's a metadata request
		h.handlePackageMetadata(w, r)
	})
}

// isPackumentPath reports whether a request path names package metadata
// rather than a tarball or a registry endpoint under /-/.
func isPackumentPath(urlPath string) bool {
	return !strings.HasPrefix(urlPath, "/-/") && !strings.Contains(strings.TrimPrefix(urlPath, "/"), "/-/")
}

// handleSecurity relays the npm audit endpoints to upstream. The request body
// is the dependency tree being audited, so no two requests share a cache key,
// and the response carries no tarball URLs to rewrite.
//
// Advisories come from upstream's database, not the proxy's own vulnerability
// data, and versions withheld by cooldown are not excluded from the report.
func (h *NPMHandler) handleSecurity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		JSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	if containsPathTraversal(r.URL.Path) {
		JSONError(w, http.StatusBadRequest, "invalid path")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, npmSecurityMaxBody))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			JSONError(w, http.StatusRequestEntityTooLarge, "audit request too large")
			return
		}
		// A client aborting mid-upload must not be told its payload was too big.
		h.proxy.Logger.Warn("npm audit request body unreadable", "path", r.URL.Path, "error", err)
		JSONError(w, http.StatusBadRequest, "could not read audit request")
		return
	}

	// EscapedPath keeps an encoded "?" or "#" from turning the rest of the path
	// into a query or fragment upstream.
	upstreamURL := h.upstreamURL + r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}

	h.proxy.Logger.Info("npm audit request", "path", r.URL.Path, "bytes", len(body))

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(body))
	if err != nil {
		JSONError(w, http.StatusInternalServerError, "failed to create request")
		return
	}

	// Clients may gzip the body, so the headers describing it travel with it.
	for _, header := range []string{headerContentType, headerContentEncoding, headerAccept, headerAcceptEncoding} {
		if v := r.Header.Get(header); v != "" {
			req.Header.Set(header, v)
		}
	}
	if req.Header.Get(headerContentType) == "" {
		req.Header.Set(headerContentType, contentTypeJSON)
	}

	resp, err := h.proxy.HTTPClient.Do(req)
	if err != nil {
		if writeUpstreamHeld(w, err) {
			return
		}
		h.proxy.Logger.Error("npm audit request failed", "path", r.URL.Path, "error", err)
		JSONError(w, http.StatusBadGateway, "failed to reach upstream registry")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	h.proxy.relayResponse(w, r, resp, nil)
}

// sourceFor returns the registry serving a package and the key its metadata is
// cached under.
func (h *NPMHandler) sourceFor(packageName string) (registryURL, cacheKey string) {
	if route, routed := h.routes.match(packageName); routed {
		return route.url, route.cacheKey(packageName)
	}
	return h.upstreamURL, packageName
}

// handlePackageMetadata proxies package metadata from upstream and rewrites tarball URLs.
func (h *NPMHandler) handlePackageMetadata(w http.ResponseWriter, r *http.Request) {
	h.servePackageMetadata(w, r, true)
}

var errCooldownChanged = errors.New("cooldown changed during npm metadata lookup")

func (h *NPMHandler) servePackageMetadata(w http.ResponseWriter, r *http.Request, retry bool) {
	// A reload can change which npm document format is safe to cache.
	generation := h.proxy.cooldownGeneration()
	packagePath := h.extractPackageName(r)
	if packagePath == "" || containsPathTraversal(packagePath) {
		JSONError(w, http.StatusBadRequest, "invalid package name")
		return
	}
	packageName, registryPath := npmMetadataPath(packagePath)
	if packageName == "" {
		JSONError(w, http.StatusBadRequest, "invalid package name")
		return
	}

	h.proxy.Logger.Debug("npm metadata request", "package", packageName, "path", packagePath)

	registryURL, cacheKey := h.sourceFor(packageName)
	// A version or dist-tag is its own path segment. Escaping the whole path
	// turns "lodash/4.17.21" into "lodash%2F4.17.21", which the registry
	// rejects with 405.
	upstreamURL := registryURL + "/" + registryPath
	metadataCacheKey := npmMetadataCacheKey(cacheKey, packagePath, packageName)

	accept := h.packumentAccept()

	specifier, versionLookup := npmVersionSpecifier(packagePath, packageName)
	if h.serveLocalMetadata(w, r, npmMetadataRequest{packageName, specifier, versionLookup, upstreamURL, accept, metadataCacheKey}) {
		return
	}

	if stored, ok := h.proxy.storedRewrite("npm", metadataCacheKey, h.proxyURL, metadataCacheKey); ok {
		serveRewrittenMetadata(w, r, stored)
		return
	}

	if versionLookup && h.npmVersionMetadataUsesFilteredPackument(packageName) {
		h.handleFilteredNPMVersionMetadata(w, r, packageName, specifier, accept, registryURL, cacheKey, metadataCacheKey, generation, retry)
		return
	}

	if !versionLookup && h.serveStreamedPackument(w, r, packageName, upstreamURL, accept, metadataCacheKey) {
		return
	}

	if generation != h.proxy.cooldownGeneration() {
		h.retryCooldownChange(w, r, errCooldownChanged, retry)
		return
	}
	var validate func([]byte) error
	if !versionLookup {
		validate = h.packumentValidator()
	}
	upstream := h.proxy.fetchMetadataDocument(r.Context(), "npm", metadataCacheKey, upstreamURL, accept, validate)
	if err := upstream.err; err != nil {
		if versionLookup && errors.Is(err, ErrUpstreamNotFound) {
			JSONError(w, http.StatusNotFound, ErrVersionNotFound.Error())
		} else {
			h.writeFetchError(w, err)
		}
		return
	}

	rewritten, err := h.proxy.cachedRewrite(r.Context(), "npm", h.proxyURL, metadataCacheKey, upstream.body, upstream.digest, func(b []byte) ([]byte, []string, error) {
		if generation != h.proxy.cooldownGeneration() {
			return nil, nil, errCooldownChanged
		}
		return h.rewriteMetadataKeeping(packageName, b)
	})
	if h.retryCooldownChange(w, r, err, retry) {
		return
	}
	if err != nil {
		if r.Context().Err() != nil {
			return // the client left while waiting on a shared rewrite
		}
		if errors.Is(err, ErrVersionDenied) {
			JSONError(w, http.StatusForbidden, err.Error())
			return
		}
		if errors.Is(err, ErrVersionNotFound) {
			JSONError(w, http.StatusNotFound, ErrVersionNotFound.Error())
			return
		}
		if h.proxy.mustFilterMetadata("npm", packageName) {
			h.proxy.Logger.Error("failed to filter npm metadata", "package", packageName, "error", err)
			JSONError(w, http.StatusBadGateway, "failed to filter package metadata")
			return
		}
		// If rewriting fails, just proxy the original
		h.proxy.Logger.Warn("failed to rewrite metadata, proxying original", "error", err)
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(upstream.body)
		return
	}

	serveRewrittenMetadata(w, r, rewritten)
}

// serveStreamedPackument serves a packument rewritten from storage: the
// document is streamed from upstream into storage, then read twice, once to
// collect the time map and version names cooldown and the denylist decide
// on, and once to copy each kept version. registry.npmjs.org writes
// dist-tags before versions and time after them, so one pass can't do it.
// Neither the packument nor its rewrite is held in memory uncompressed, and
// packuments larger than metadata_max_size can be served.
//
// It reports false when it leaves the request to the in-memory rewrite:
// without metadata or rewrite caching, for a document it can't stream, such
// as an abbreviated packument where the full one is required, and when the
// rewrite fails. The document is stored by then, so the in-memory path reads
// it from storage.
func (h *NPMHandler) serveStreamedPackument(w http.ResponseWriter, r *http.Request, packageName, upstreamURL, accept, metadataCacheKey string) bool {
	if h.proxy.rewrites == nil {
		return false
	}

	var rewritten rewrittenMetadata
	err, fetchErr := h.readStoredPackument(r.Context(), upstreamURL, accept, metadataCacheKey, func(entry *database.MetadataCacheEntry) (err error) {
		rewritten, err = h.proxy.streamedRewrite(r.Context(), "npm", h.proxyURL, metadataCacheKey, entry, func(open func() (io.ReadCloser, error), out io.Writer) error {
			var scan *npm.Scan
			err := readStored(open, func(in io.Reader) (err error) {
				scan, err = npm.ScanPackument(in)
				return err
			})
			if err != nil {
				return err
			}
			if scan.Abbreviated() && h.packumentValidator() != nil {
				return npm.ErrNotStreamable
			}
			// Read the denylist only now, after streamedRewrite has keyed
			// the cache entry by it.
			options := h.npmRewriteOptions(packageName, nil)
			return readStored(open, func(in io.Reader) error {
				_, err := npm.RewriteStream(packageName, scan, in, out, options)
				return err
			})
		})
		return err
	})
	switch {
	case errors.Is(fetchErr, errInMemory):
		return false
	case fetchErr != nil:
		h.writeFetchError(w, fetchErr)
		return true
	}
	if err != nil {
		if r.Context().Err() != nil {
			return true // the client left while waiting on a shared rewrite
		}
		if !errors.Is(err, npm.ErrNotStreamable) {
			h.proxy.Logger.Warn("failed to rewrite stored npm metadata, rewriting in memory",
				"package", packageName, "error", err)
		}
		return false
	}
	serveRewrittenMetadata(w, r, rewritten)
	return true
}

// npmFetchError is a failure to fetch a packument, answered as such rather
// than as a failure to filter it.
type npmFetchError struct{ err error }

func (e *npmFetchError) Error() string { return e.err.Error() }
func (e *npmFetchError) Unwrap() error { return e.err }

// writeFetchError answers a request whose packument could not be fetched.
func (h *NPMHandler) writeFetchError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUpstreamNotFound):
		JSONError(w, http.StatusNotFound, ErrPackageNotFound.Error())
	case h.proxy.writeUpstreamRefusal(w, err):
	default:
		h.proxy.Logger.Error("failed to fetch npm metadata", "error", err)
		JSONError(w, http.StatusBadGateway, "failed to fetch from upstream")
	}
}

// errInMemory is returned when a packument has to be read into memory to
// answer the request: metadata is not cached in storage, or the stored
// document can't be read as a stream.
var errInMemory = errors.New("npm packument needs the in-memory path")

// storedPackument returns the lookup of the packument stored for cacheKey,
// fetching it into storage first when needed. Its err is errInMemory when
// metadata isn't cached in storage, and ErrUpstreamNotFound and upstream
// errors as they come.
// With refresh, a stored copy within its TTL is fetched again rather than
// served.
func (h *NPMHandler) storedPackument(ctx context.Context, packumentURL, accept, cacheKey string, refresh bool) metadataResult {
	var gone string
	if refresh && h.proxy.DB != nil {
		if row, _ := h.proxy.DB.GetMetadataCache("npm", cacheKey); usableStoredMetadata(row) {
			gone = row.ContentDigest.String
		}
	}
	res := h.proxy.storedMetadata(ctx, "npm", cacheKey, packumentURL, accept, "", h.packumentStreamValidator(), gone)
	if errors.Is(res.err, errMetadataNotStored) {
		res.err = errInMemory
	}
	return res
}

// readStoredPackument reads the packument stored for cacheKey with read,
// fetching it into storage first when needed. When the stored copy is gone
// or no longer has the digest its row records, the packument is fetched
// again and read once more. fetchErr is what storedPackument returned when the packument
// couldn't be fetched, and err is what read returned.
func (h *NPMHandler) readStoredPackument(ctx context.Context, packumentURL, accept, cacheKey string, read func(*database.MetadataCacheEntry) error) (err, fetchErr error) {
	fetched, err := h.lookupStoredPackument(ctx, packumentURL, accept, cacheKey, false, read)
	return err, fetched.err
}

// lookupStoredPackument implements readStoredPackument. fetched is the
// lookup of the packument read, whose err is set when it couldn't be
// fetched.
func (h *NPMHandler) lookupStoredPackument(ctx context.Context, packumentURL, accept, cacheKey string, refresh bool, read func(*database.MetadataCacheEntry) error) (fetched metadataResult, err error) {
	fetched = h.storedPackument(ctx, packumentURL, accept, cacheKey, refresh)
	if fetched.err != nil {
		return fetched, nil
	}
	if err = read(fetched.entry); !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, errStoredMetadataChanged) {
		return fetched, err
	}
	h.proxy.Logger.Warn("stored npm metadata is missing or changed, fetching it again", "url", packumentURL, "error", err)
	fetched = h.proxy.storedMetadata(ctx, "npm", cacheKey, packumentURL, accept, "", h.packumentStreamValidator(), fetched.entry.ContentDigest.String)
	if errors.Is(fetched.err, errMetadataNotStored) {
		fetched.err = errInMemory
	}
	if fetched.err != nil {
		return fetched, nil
	}
	return fetched, read(fetched.entry)
}

// packumentStreamValidator is packumentValidator for a packument read from
// storage.
func (h *NPMHandler) packumentStreamValidator() func(io.Reader) error {
	if h.packumentValidator() == nil {
		return nil
	}
	return func(r io.Reader) error {
		entry, err := npm.LookupVersion(r, "")
		if err != nil {
			return malformedPackument(err)
		}
		if entry.Abbreviated {
			return errAbbreviatedPackument
		}
		return nil
	}
}

// streamedVersionMetadata resolves a version or dist-tag through the
// packument stored in storage, as rewriteNPMVersionFromPackument does in
// memory: one pass collects what cooldown and the denylist decide on, and a
// second finds the version entry. It returns errInMemory when the request
// has to take the in-memory path.
func (h *NPMHandler) streamedVersionMetadata(ctx context.Context, packageName, specifier, packumentURL, accept, cacheKey, metadataCacheKey string) (rewrittenMetadata, error) {
	if h.proxy.rewrites == nil {
		return rewrittenMetadata{}, errInMemory
	}

	var m rewrittenMetadata
	err, fetchErr := h.readStoredPackument(ctx, packumentURL, accept, cacheKey, func(entry *database.MetadataCacheEntry) (err error) {
		m, err = h.proxy.streamedRewrite(ctx, "npm", h.proxyURL, metadataCacheKey, entry, func(open func() (io.ReadCloser, error), out io.Writer) error {
			var scan *npm.Scan
			err := readStored(open, func(in io.Reader) (err error) {
				scan, err = npm.ScanPackument(in)
				return err
			})
			if err != nil {
				return err
			}
			if scan.Abbreviated() && h.packumentValidator() != nil {
				return npm.ErrNotStreamable
			}
			// Read the denylist only now, after streamedRewrite has keyed
			// the cache entry by it.
			options := h.npmRewriteOptions(packageName, nil)
			return readStored(open, func(in io.Reader) error {
				version, err := npm.VersionStream(packageName, specifier, scan, in, options)
				if err != nil {
					return h.npmRewriteError(packageName, specifier, err)
				}
				_, err = out.Write(version)
				return err
			})
		})
		return err
	})
	switch {
	case errors.Is(fetchErr, errInMemory):
		return rewrittenMetadata{}, fetchErr
	case fetchErr != nil:
		return rewrittenMetadata{}, &npmFetchError{fetchErr}
	}
	switch {
	case err == nil, ctx.Err() != nil, errors.Is(err, ErrVersionDenied), errors.Is(err, ErrVersionNotFound):
		return m, err
	case !errors.Is(err, npm.ErrNotStreamable):
		h.proxy.Logger.Warn("failed to read stored npm metadata, reading it in memory",
			"package", packageName, "error", err)
	}
	return rewrittenMetadata{}, errInMemory
}

// readStored opens a stored document and reads it with read.
func readStored(open func() (io.ReadCloser, error), read func(io.Reader) error) error {
	in, err := open()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	return read(in)
}

// packumentAccept returns the Accept header packuments are requested with.
// It prefers the smaller abbreviated packument format but includes
// application/json as a fallback so upstreams that reject the abbreviated type
// (e.g. JFrog Artifactory, which returns 406) can still respond with full
// metadata. When cooldown is enabled we must use full metadata exclusively
// because the abbreviated format omits the "time" map required for version age
// filtering. Operators can also force full metadata so clients that gate on
// publish age (for example Yarn's npmMinimalAgeGate) keep working through the
// proxy.
//
// Every request for a packument uses it, since they share one cache row: a
// request with another Accept would replace the document the others are
// served with one in the other format. Cooldown profiles share that row too,
// so cooldown in any of them asks for full metadata in all of them.
func (h *NPMHandler) packumentAccept() string {
	if h.proxy.NPMFullMetadata || h.proxy.anyCooldownEnabled() {
		return contentTypeJSON
	}
	return npmAcceptDefault
}

// errAbbreviatedPackument rejects an abbreviated packument where the full one
// is needed.
var errAbbreviatedPackument = errors.New("abbreviated packument where full metadata is required")

// packumentValidator returns the check a packument must pass to be served or
// cached, or nil when any document will do. Packuments share one cache row
// whatever format they were fetched in, so one cached in abbreviated form
// before cooldown or full metadata was turned on would otherwise still be
// served, and used for the cooldown tarball check, while it stayed fresh or
// as a stale copy when upstream failed. It has no "time" map, so cooldown
// would let every version through. Rejecting it makes the lookup fetch the
// full document instead.
func (h *NPMHandler) packumentValidator() func([]byte) error {
	if h.packumentAccept() != contentTypeJSON {
		return nil
	}
	return requireFullPackument
}

// requireFullPackument rejects an abbreviated packument (see
// npm.Abbreviated). A full document without a time map, as some registries
// serve, is let through as before, and so is anything that is not a JSON
// object, leaving it to the usual handling.
func requireFullPackument(body []byte) error {
	if !npm.Abbreviated(body) {
		return nil
	}
	// Abbreviated reads the member names alone.
	if !jsonscan.Valid(body) {
		return fmt.Errorf("%w: %w", errMalformedMetadata, jsonscan.ErrMalformed)
	}
	return errAbbreviatedPackument
}

// malformedPackument marks a syntax error from reading a stored packument
// with errMalformedMetadata. Failures to read the bytes are left as they are.
func malformedPackument(err error) error {
	var syntax *jsontext.SyntacticError
	if errors.As(err, &syntax) || errors.Is(err, npm.ErrTrailingData) {
		return fmt.Errorf("%w: %w", errMalformedMetadata, err)
	}
	return err
}

// handleFilteredNPMVersionMetadata serves /pkg/<version> and /pkg/<tag> from the
// filtered packument so cooldown and dist-tags match the root metadata response.
func (h *NPMHandler) handleFilteredNPMVersionMetadata(w http.ResponseWriter, r *http.Request, packageName, specifier, accept, registryURL, cacheKey, metadataCacheKey string, generation uint64, retry bool) {
	_, packumentPath := npmMetadataPath(packageName)
	packumentURL := registryURL + "/" + packumentPath
	rewritten, err := h.streamedVersionMetadata(r.Context(), packageName, specifier, packumentURL, accept, cacheKey, metadataCacheKey)
	var fetchErr *npmFetchError
	switch {
	case errors.As(err, &fetchErr):
		h.writeFetchError(w, fetchErr.err)
		return
	case !errors.Is(err, errInMemory):
		h.writeVersionMetadata(w, r, packageName, rewritten, err)
		return
	}

	if generation != h.proxy.cooldownGeneration() {
		h.retryCooldownChange(w, r, errCooldownChanged, retry)
		return
	}
	packument, _, err := h.proxy.fetchOrCacheMetadata(r.Context(), "npm", cacheKey, packumentURL, "", h.packumentValidator(), accept)
	if err != nil {
		if errors.Is(err, ErrUpstreamNotFound) {
			JSONError(w, http.StatusNotFound, ErrPackageNotFound.Error())
			return
		}
		if h.proxy.writeUpstreamRefusal(w, err) {
			return
		}
		h.proxy.Logger.Error("failed to fetch npm metadata", "error", err)
		JSONError(w, http.StatusBadGateway, "failed to fetch from upstream")
		return
	}

	rewritten, err = h.proxy.cachedRewrite(r.Context(), "npm", h.proxyURL, metadataCacheKey, packument, "", func(b []byte) ([]byte, []string, error) {
		if generation != h.proxy.cooldownGeneration() {
			return nil, nil, errCooldownChanged
		}
		out, err := h.rewriteNPMVersionFromPackument(packageName, specifier, b)
		return out, nil, err
	})
	if h.retryCooldownChange(w, r, err, retry) {
		return
	}
	h.writeVersionMetadata(w, r, packageName, rewritten, err)
}

func (h *NPMHandler) retryCooldownChange(w http.ResponseWriter, r *http.Request, err error, retry bool) bool {
	if !errors.Is(err, errCooldownChanged) {
		return false
	}
	if retry {
		h.servePackageMetadata(w, r, false)
	} else {
		JSONError(w, http.StatusServiceUnavailable, err.Error())
	}
	return true
}

// writeVersionMetadata answers a version metadata request with its rewrite
// or the error that kept it from being made.
func (h *NPMHandler) writeVersionMetadata(w http.ResponseWriter, r *http.Request, packageName string, rewritten rewrittenMetadata, err error) {
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(err, ErrVersionDenied) {
			JSONError(w, http.StatusForbidden, err.Error())
			return
		}
		if errors.Is(err, ErrVersionNotFound) {
			JSONError(w, http.StatusNotFound, ErrVersionNotFound.Error())
			return
		}
		if h.proxy.mustFilterMetadata("npm", packageName) {
			h.proxy.Logger.Error("failed to filter npm metadata", "package", packageName, "error", err)
			JSONError(w, http.StatusBadGateway, "failed to filter package metadata")
			return
		}
		h.proxy.Logger.Warn("failed to rewrite npm version metadata", "error", err)
		JSONError(w, http.StatusBadGateway, "failed to filter package metadata")
		return
	}

	w.Header().Set(headerContentType, contentTypeJSON)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(rewritten.content())
}

// npmMetadataCacheKey qualifies routed-package metadata cache entries with the
// requested version or dist-tag when the client asks for a single version.
func npmMetadataCacheKey(cacheKey, packagePath, packageName string) string {
	specifier, versionLookup := npmVersionSpecifier(packagePath, packageName)
	if !versionLookup {
		return cacheKey
	}
	return cacheKey + "/" + specifier
}

// npmVersionSpecifier returns the version or dist-tag segment after the package
// name in a metadata path, for example "4.17.21" or "latest".
func npmVersionSpecifier(packagePath, packageName string) (string, bool) {
	if packagePath == packageName {
		return "", false
	}
	specifier, ok := strings.CutPrefix(packagePath, packageName+"/")
	return specifier, ok
}

func (h *NPMHandler) npmVersionMetadataUsesFilteredPackument(packageName string) bool {
	if h.proxy.Cooldown != nil && h.proxy.Cooldown.Enabled() {
		return true
	}
	return h.proxy.Denylist.Covers(canonicalPackagePURL("npm", packageName))
}

// rewriteNPMVersionFromPackument picks one version entry out of an already
// filtered packument and rewrites its tarball URL.
func (h *NPMHandler) rewriteNPMVersionFromPackument(packageName, specifier string, packument []byte) ([]byte, error) {
	out, err := npm.Version(packageName, specifier, packument, h.npmRewriteOptions(packageName, nil))
	return out, h.npmRewriteError(packageName, specifier, err)
}

// rewriteMetadataKeeping rewrites tarball URLs in npm package metadata to
// point at this proxy, filters the versions cooldown and the denylist
// withhold, and reports the versions it kept. See npm.Rewrite.
func (h *NPMHandler) rewriteMetadataKeeping(packageName string, body []byte) ([]byte, []string, error) {
	return h.rewriteMetadataWithLocal(packageName, body, nil)
}

// rewriteMetadataWithLocal is rewriteMetadataKeeping that also lists the
// pushed versions in local, in place of any upstream entry with the same
// version. Cooldown and the denylist only filter upstream versions, and
// dist-tags stay as upstream has them.
func (h *NPMHandler) rewriteMetadataWithLocal(packageName string, body []byte, local []npmLocalEntry) ([]byte, []string, error) {
	out, kept, err := npm.Rewrite(packageName, body, h.npmRewriteOptions(packageName, local))
	if errors.Is(err, npm.ErrVersionDenied) {
		version, _, _ := jsonscan.LookupString(body, "version")
		return out, kept, h.npmRewriteError(packageName, version, err)
	}
	return out, kept, h.npmRewriteError(packageName, "", err)
}

// npmDenied returns the denylist check for packageName's versions, nil when
// the denylist names none of them.
func (h *NPMHandler) npmDenied(packageName string) func(version string) bool {
	if !h.proxy.Denylist.Covers(canonicalPackagePURL("npm", packageName)) {
		return nil
	}
	return func(version string) bool {
		return h.proxy.versionDenied("npm", packageName, version)
	}
}

// npmRewriteOptions gathers what a rewrite of packageName's metadata depends
// on from the proxy: its URL, the cooldown and denylist policy, the time
// cooldown is evaluated at, and the pushed versions to list. The callbacks
// log what the rewrite did.
func (h *NPMHandler) npmRewriteOptions(packageName string, local []npmLocalEntry) npm.Options {
	_, routed := h.routes.match(packageName)
	return npm.Options{
		ProxyURL:      h.proxyURL,
		Cooldown:      h.proxy.cooldown(),
		Denied:        h.npmDenied(packageName),
		Exempt:        h.proxy.packageExemption("npm", packageName),
		EvaluatedAt:   time.Now(),
		LocalVersions: local,
		// Logged once per document: a line per version flooded debug logs,
		// since packages such as eslint list hundreds of versions and with
		// cooldown on every request rewrites the document again.
		OnTarballsRewritten: func(count int) {
			h.proxy.Logger.Debug("rewrote tarball URLs", "package", packageName, "count", count)
		},
		OnCooldownFilter: func(version, publishedAt string) {
			h.proxy.Logger.Info("cooldown: filtering npm version", "package", packageName, "version", version,
				"published", publishedAt)
			// A routed package's times are the route's, and aren't stored
			// under the default registry's PURLs (see versionInCooldown).
			if at, err := time.Parse(time.RFC3339, publishedAt); err == nil && !routed {
				h.proxy.recordWithheld("npm", packageName, version, at)
			}
		},
	}
}

// npmRewriteError maps the rewrite's errors to the handler's, which the
// routes answer with 403 and 404.
func (h *NPMHandler) npmRewriteError(packageName, version string, err error) error {
	switch {
	case errors.Is(err, npm.ErrVersionDenied):
		if version != "" {
			if denied := h.proxy.versionDenial("npm", packageName, version); denied != nil {
				return denied
			}
		}
		return ErrVersionDenied
	case errors.Is(err, npm.ErrVersionNotFound):
		return ErrVersionNotFound
	default:
		return err
	}
}

func (h *NPMHandler) proxyTarballURL(packageName, version, tarball string) string {
	return npm.TarballURL(h.proxyURL, packageName, version, tarball)
}

// handleDownload serves a package tarball, fetching and caching from upstream if needed.
func (h *NPMHandler) handleDownload(w http.ResponseWriter, r *http.Request) {
	packageName, filename := h.parseDownloadPath(r.URL.Path)

	if packageName == "" || filename == "" {
		JSONError(w, http.StatusBadRequest, "invalid request")
		return
	}

	// Extract version from filename (e.g., "lodash-4.17.21.tgz" -> "4.17.21")
	version := h.extractVersionFromFilename(packageName, filename)
	if version == "" {
		JSONError(w, http.StatusBadRequest, "could not determine version from filename")
		return
	}

	h.proxy.Logger.Debug("npm download request",
		"package", packageName, "version", version, "filename", filename)

	if err := h.proxy.versionDenial("npm", packageName, version); err != nil {
		JSONError(w, http.StatusForbidden, err.Error())
		return
	}
	// Pushed versions are listed without cooldown, so they are served without
	// it too, even when the upstream published the same version recently.
	local, err := h.proxy.GetLocalArtifact(r.Context(), "npm", packageName, version, filename)
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to read pushed package")
		return
	}
	if local != nil {
		ServeArtifactRequest(w, r, local)
		return
	}
	if h.proxy.hostedOnly("npm", packageName) {
		JSONError(w, http.StatusNotFound, ErrVersionNotFound.Error())
		return
	}
	registryURL, cacheKey := h.sourceFor(packageName)
	metadata := sync.OnceValues(func() (npmVersionData, error) {
		return h.versionData(r.Context(), packageName, registryURL+"/"+url.PathEscape(packageName), cacheKey, version)
	})
	inCooldown, err := h.versionInCooldown(packageName, version, metadata)
	if err != nil {
		if h.proxy.serveCachedDespiteCooldownError(w, r, "npm", packageName, version, h.routes.cacheFilename(packageName, filename), err) {
			return
		}
		if h.proxy.writeUpstreamRefusal(w, err) {
			return
		}
		h.proxy.Logger.Warn("cooldown: could not read npm publish time",
			"package", packageName, "version", version, "error", err)
		JSONError(w, http.StatusBadGateway, "failed to check cooldown")
		return
	}
	if inCooldown {
		h.proxy.Logger.Info("cooldown: withholding npm tarball",
			"package", packageName, "version", version)
		JSONError(w, http.StatusNotFound, ErrVersionNotFound.Error())
		return
	}

	result, done, err := h.getTarball(w, r, registryURL, packageName, version, filename, metadata)
	if done {
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrUpstreamNotFound):
			JSONError(w, http.StatusNotFound, ErrPackageNotFound.Error())
		case errors.Is(err, ErrArtifactBlocked), errors.Is(err, ErrVersionDenied):
			JSONError(w, http.StatusForbidden, err.Error())
		default:
			if writeUpstreamHeld(w, err) {
				return
			}
			if h.proxy.serveUpstreamBlock(w, err) {
				return
			}
			h.proxy.Logger.Error("failed to get artifact", "error", err)
			JSONError(w, http.StatusBadGateway, "failed to fetch package")
		}
		return
	}

	ServeArtifactRequest(w, r, result)
}

func (h *NPMHandler) getTarball(w http.ResponseWriter, r *http.Request, registryURL, packageName, version, filename string, metadata func() (npmVersionData, error)) (*CacheResult, bool, error) {
	cacheFilename := h.routes.cacheFilename(packageName, filename)
	if cached, err := h.proxy.GetCachedArtifact(r.Context(), "npm", packageName, version, cacheFilename); err != nil || cached != nil {
		return cached, false, err
	}
	// The packument says where the tarball is and what it must hash to.
	// Without it the tarball could not be verified, and an unverified copy
	// would be cached and served to everyone, so the download fails instead.
	data, err := metadata()
	if err != nil {
		return nil, false, fmt.Errorf("fetching npm metadata to verify tarball: %w", err)
	}
	downloadURL := fmt.Sprintf("%s/%s/-/%s", registryURL, npm.EscapeTarballPackage(packageName), url.PathEscape(filename))
	if tarball := npmEntryTarball(data.entry); tarball != "" {
		downloadURL, err = validateTarballURL(tarball, registryURL)
		if err != nil {
			return nil, false, err
		}
	}
	sri := npmEntryIntegrity(data.entry)
	req := ArtifactRequest{
		Ecosystem: "npm", Name: packageName, Version: version, Filename: cacheFilename,
		DownloadURL: downloadURL, Integrity: sri,
	}
	if h.proxy.probeArtifactHead(w, r, req, "failed to fetch package") {
		return nil, true, nil
	}
	result, err := h.proxy.StreamAcquire(r.Context(), req)
	return result, false, err
}

// npmEntryIntegrity returns the integrity a version's packument entry
// declares for its tarball: dist.integrity when it is a Subresource Integrity string
// the proxy can verify, or else the SHA-1 in dist.shasum, which is all
// versions published before integrity existed carry, as "sha1-<hex>". It
// returns "" when neither is usable, and the tarball is fetched unverified as
// before.
func npmEntryIntegrity(entry []byte) string {
	sri, _, _ := jsonscan.LookupString(entry, "dist", "integrity")
	if sri != "" {
		if _, err := integrity.ParseSRI(sri); err == nil {
			return sri
		}
	}
	shasum, _, _ := jsonscan.LookupString(entry, "dist", "shasum")
	return sha1Checksum(shasum)
}

// npmEntryTarball reads dist.tarball from a version entry.
func npmEntryTarball(entry []byte) string {
	tarball, _, _ := jsonscan.LookupString(entry, "dist", "tarball")
	return tarball
}

// npmVersionData is what a tarball download reads from the packument: the
// version's entry, nil when it has none, and its publish time from the time
// map, "" when it has none.
type npmVersionData struct {
	entry     []byte
	published string
}

// versionData reads what a tarball download needs about version from the
// packument: from storage in one pass when metadata is cached there, and
// otherwise from the packument read into memory.
//
// A packument cached within its TTL can predate the version. Refresh it before
// choosing the tarball's URL, integrity or cooldown. Under cooldown a missing
// entry would let the version through with no publish time, so each
// non-concurrent missing-version request checks upstream again.
func (h *NPMHandler) versionData(ctx context.Context, packageName, packumentURL, cacheKey, version string) (npmVersionData, error) {
	data, fromCache, err := h.readVersionData(ctx, packumentURL, cacheKey, version)
	if err == nil && data.entry == nil && fromCache {
		h.proxy.Logger.Info("cached npm metadata lacks version, fetching it again",
			"package", packageName, "version", version)
		retain := !h.proxy.cooldownApplies("npm", packageName)
		res := h.refreshMissingPackument(ctx, packumentURL, cacheKey, retain)
		if res.err != nil && retain {
			// Without cooldown a readable cached packument still allows
			// the usual tarball URL when upstream is down.
			return data, nil
		}
		data, err = h.readRefreshedNPMVersion(ctx, res, packumentURL, cacheKey, version, retain)
	}
	return data, err
}

// readVersionData implements versionData. fromCache reports whether the
// packument was a cached copy, within its TTL or served stale.
func (h *NPMHandler) readVersionData(ctx context.Context, packumentURL, cacheKey, version string) (data npmVersionData, fromCache bool, err error) {
	accept := h.packumentAccept()
	var found npm.VersionEntry
	fetched, err := h.lookupStoredPackument(ctx, packumentURL, accept, cacheKey, false, func(entry *database.MetadataCacheEntry) error {
		return readStored(func() (io.ReadCloser, error) { return h.proxy.openStoredMetadata(ctx, entry) }, func(in io.Reader) (err error) {
			found, err = npm.LookupVersion(in, version)
			return err
		})
	})
	fetchErr := fetched.err
	switch {
	case fetchErr == nil && err == nil && (!found.Abbreviated || h.packumentValidator() == nil):
		return npmVersionData{entry: found.Entry, published: found.Published}, fetched.fromCache || fetched.stale, nil
	case fetchErr == nil && err != nil:
		h.proxy.Logger.Warn("failed to read stored npm metadata, reading it in memory", "url", packumentURL, "error", err)
	case fetchErr != nil && !errors.Is(fetchErr, errInMemory):
		return npmVersionData{}, false, fetchErr
	}

	res := h.proxy.fetchMetadataDocument(ctx, "npm", cacheKey, packumentURL, accept, h.packumentValidator())
	if res.err != nil {
		return npmVersionData{}, false, res.err
	}
	entry, _ := jsonscan.Lookup(res.body, "versions", version)
	published, _, err := jsonscan.LookupString(res.body, "time", version)
	if err != nil {
		return npmVersionData{}, false, fmt.Errorf("parsing npm metadata: %w: %w", errMalformedMetadata, err)
	}
	return npmVersionData{entry: entry, published: published}, res.fromCache || res.stale, nil
}

// errRefetchFailed is the error for a refetch that got only the stale copy
// back. That copy is what lacked the version, so it can't decide it.
func errRefetchFailed(res metadataResult) error {
	return fmt.Errorf("npm metadata could not be fetched again: %w", res.upstreamErr)
}

func validateTarballURL(raw, registryURL string) (string, error) {
	return validateRegistryURL("tarball", raw, registryURL)
}

// validateRegistryURL checks that a URL a packument lists for a version's
// file is on the package's registry, under its base path, and returns it.
// what names the file in errors.
func validateRegistryURL(what, raw, registryURL string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parsing npm %s URL: %w", what, err)
	}
	upstream, err := url.Parse(registryURL)
	if err != nil {
		return "", fmt.Errorf("parsing npm upstream URL: %w", err)
	}
	if parsed.User != nil || parsed.Fragment != "" ||
		parsed.Scheme != upstream.Scheme || !strings.EqualFold(parsed.Host, upstream.Host) {
		return "", fmt.Errorf("npm %s URL does not match upstream registry", what)
	}
	if containsPathTraversal(parsed.Path) || strings.Contains(parsed.Path, "\\") {
		return "", fmt.Errorf("npm %s URL contains path traversal", what)
	}
	basePath := strings.TrimRight(upstream.Path, "/")
	if basePath != "" && !strings.HasPrefix(parsed.Path, basePath+"/") {
		return "", fmt.Errorf("npm %s URL is outside upstream base path", what)
	}
	return parsed.String(), nil
}

// versionInCooldown reports whether a version is still inside the cooldown
// window. Filtering the packument is not enough on its own: tarball URLs are
// predictable and lockfiles record them directly, so `npm ci` reaches the
// download path without ever requesting metadata.
//
// A version's publish time is immutable, so the check reads the stored
// versions row first and only falls back to the packument for a version the
// proxy has never seen, persisting the parsed time so the packument is
// fetched and parsed at most once per version. A version with no usable
// publish time is allowed through, matching how applyCooldownFiltering
// treats it. A packument that can't be fetched or parsed is an error, so a
// failing upstream can't let a version through.
//
// The versions row is keyed by the plain version PURL, which does not say
// which registry the version came from, so routed packages leave it alone:
// their publish time always comes from the route's own metadata, cached under
// the route. Otherwise a time read from the default registry would be trusted
// for a private version of the same name, a private time would hold back the
// public version, and moving a route to another upstream would keep the old
// one's times.
func (h *NPMHandler) versionInCooldown(packageName, version string, metadata func() (npmVersionData, error)) (bool, error) {
	if !h.proxy.cooldownApplies("npm", packageName) || h.proxy.cooldownExempt("npm", packageName, version) {
		return false, nil
	}

	_, routed := h.routes.match(packageName)
	versionPURL := canonicalVersionPURL("npm", packageName, version)
	if !routed {
		if published, ok := h.proxy.storedPublishTime(versionPURL); ok {
			return !h.proxy.cooldown().IsAllowed("npm", canonicalPackagePURL("npm", packageName), published), nil
		}
	}

	data, err := metadata()
	if errors.Is(err, ErrUpstreamNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	published := data.published
	if published == "" {
		return false, nil
	}

	publishedAt, err := time.Parse(time.RFC3339, published)
	if err != nil {
		return false, nil
	}

	if !routed {
		if err := h.proxy.DB.SetVersionPublishedAt(versionPURL, canonicalPackagePURL("npm", packageName), publishedAt); err != nil {
			h.proxy.Logger.Warn("cooldown: could not store npm publish time",
				"package", packageName, "version", version, "error", err)
		}
	}

	return !h.proxy.cooldown().IsAllowed("npm", canonicalPackagePURL("npm", packageName), publishedAt), nil
}

// npmMetadataPath returns the package name and the encoded registry path.
// Examples: lodash → lodash; lodash/4.17.21 → lodash/4.17.21;
// @babel/core → @babel%2Fcore; @babel/core/7.23.0 → @babel%2Fcore/7.23.0.
func npmMetadataPath(packagePath string) (packageName, registryPath string) {
	// GET /npm/ has no package segment; handlePackageMetadata rejects that earlier.
	if packagePath == "" {
		return "", ""
	}
	if !strings.Contains(packagePath, "/") {
		return packagePath, url.PathEscape(packagePath)
	}
	if strings.HasPrefix(packagePath, "@") {
		scope, rest, _ := strings.Cut(packagePath, "/")
		name, version, ok := strings.Cut(rest, "/")
		packageName = scope + "/" + name
		registryPath = url.PathEscape(scope) + "%2F" + url.PathEscape(name)
		if ok {
			registryPath += "/" + url.PathEscape(version)
		}
		return packageName, registryPath
	}
	name, version, _ := strings.Cut(packagePath, "/")
	return name, url.PathEscape(name) + "/" + url.PathEscape(version)
}

// extractPackageName extracts the package name from the request path.
// Handles both scoped (@scope/name) and unscoped (name) packages.
func (h *NPMHandler) extractPackageName(r *http.Request) string {
	path := strings.TrimPrefix(r.URL.Path, "/")

	// Remove /-/filename suffix if present
	if idx := strings.Index(path, "/-/"); idx >= 0 {
		path = path[:idx]
	}

	// URL decode the path (handles %40 -> @, %2f -> /)
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return path
	}

	return decoded
}

// parseDownloadPath extracts package name and filename from a download path.
// Path format: /@scope/name/-/filename.tgz or /name/-/filename.tgz
func (h *NPMHandler) parseDownloadPath(path string) (packageName, filename string) {
	path = strings.TrimPrefix(path, "/")

	idx := strings.Index(path, "/-/")
	if idx < 0 {
		return "", ""
	}

	packageName = path[:idx]
	filename = path[idx+3:] // skip "/-/"

	// URL decode package name
	if decoded, err := url.PathUnescape(packageName); err == nil {
		packageName = decoded
	}

	return packageName, filename
}

func (h *NPMHandler) extractVersionFromFilename(packageName, filename string) string {
	return npm.VersionFromFilename(packageName, filename)
}
