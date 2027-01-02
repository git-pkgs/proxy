package handler

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/metadata/gem"
	"github.com/git-pkgs/proxy/internal/retention"
)

const (
	gemUpstream = "https://rubygems.org"
)

// Gems are stored under pkg:gem/{name} with the name from the gem filename,
// and purl keeps gem names as they are, so package rules use the default
// key mapping. The spec also claims the "rubygems" spelling git-pkgs writes
// into packages.ecosystem.
func init() {
	retention.Default.Register(retention.Spec{Key: "gem", CanonicalPackage: retention.DefaultCanonical("gem")})
}

// GemHandler handles RubyGems registry protocol requests.
type GemHandler struct {
	proxy       *Proxy
	upstreamURL string
	proxyURL    string

	// versions holds the compact indexes /versions is rewritten for.
	versions gemVersionsState
}

// NewGemHandler creates a new RubyGems protocol handler.
func NewGemHandler(proxy *Proxy, proxyURL string) *GemHandler {
	return &GemHandler{
		proxy:       proxy,
		upstreamURL: gemUpstream,
		proxyURL:    strings.TrimSuffix(proxyURL, "/"),
	}
}

// NewGemHandlerWithUpstream creates a RubyGems handler with a custom upstream.
func NewGemHandlerWithUpstream(proxy *Proxy, proxyURL, upstreamURL string) *GemHandler {
	h := NewGemHandler(proxy, proxyURL)
	h.upstreamURL = configuredUpstreamURL(upstreamURL, gemUpstream)
	return h
}

// Routes returns the HTTP handler for RubyGems requests.
func (h *GemHandler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Gem downloads
	mux.HandleFunc("GET /gems/{filename}", h.handleDownload)

	// Specs indexes (compressed Ruby Marshal format)
	mux.HandleFunc("GET /specs.4.8.gz", h.proxyCached)
	mux.HandleFunc("GET /latest_specs.4.8.gz", h.proxyCached)
	mux.HandleFunc("GET /prerelease_specs.4.8.gz", h.proxyCached)

	// Compact index (bundler 2.x+)
	mux.HandleFunc("GET /versions", h.handleVersions)
	mux.HandleFunc("GET /info/{name}", h.handleCompactIndex)

	// Quick index
	mux.HandleFunc("GET /quick/Marshal.4.8/{filename}", h.handleGemspec)

	// API endpoints - use catch-all since {name}.json pattern isn't allowed
	mux.HandleFunc("GET /api/v1/gems/", h.proxyUpstream)
	mux.HandleFunc("GET /api/v1/dependencies", h.proxyUpstream)

	return mux
}

// handleDownload serves a gem file, fetching and caching from upstream if needed.
func (h *GemHandler) handleDownload(w http.ResponseWriter, r *http.Request) {
	h.proxy.handleFilenameDownload(w, r, filenameDownload{
		ecosystem:   "gem",
		upstreamURL: h.upstreamURL,
		suffix:      ".gem",
		parseErr:    "could not parse gem filename",
		fetchErr:    "failed to fetch gem",
		parse:       GemFilenameIdentity,
		publishTime: h.publishTime,
	})
}

// GemFilenameIdentity returns the name and version a gem file is cached
// under, read from its filename (see gem.FilenameIdentity).
func GemFilenameIdentity(filename string) (name, version string) {
	return gem.FilenameIdentity(filename)
}

// handleCompactIndex serves the compact index for a gem, filtering versions
// based on cooldown when enabled.
//
// With cooldown the index and the versions API's publish times are read
// through the metadata cache, so a bundle install within metadata_ttl of the
// last one asks rubygems.org nothing, and one after it revalidates both with
// their ETags. The filtered index is kept in the rewrite cache and served
// with an ETag of its own.
func (h *GemHandler) handleCompactIndex(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		http.Error(w, "invalid gem name", http.StatusBadRequest)
		return
	}
	if !h.proxy.cooldownApplies("gem", name) {
		h.proxyCached(w, r)
		return
	}

	h.proxy.Logger.Info("gem compact index request with cooldown", "name", name)

	docs, err := h.proxy.fetchTimedMetadata(r.Context(), h.timedIndex(name), h.indexVersions)
	switch {
	case docs.doc.err != nil:
		h.proxy.writeMetadataFetchError(w, docs.doc.err)
		return
	case docs.times.err != nil:
		h.proxy.writeCooldownLookupError(w, "gem", name, docs.times.err)
		return
	case err != nil:
		h.proxy.Logger.Error("failed to read gem compact index", "gem", name, "error", err)
		http.Error(w, "failed to read upstream response", http.StatusBadGateway)
		return
	}

	m, err := h.proxy.cachedRewrite(r.Context(), "gem", h.proxyURL, "info/"+name, docs.doc.body, docs.rewriteDigest(),
		func([]byte) ([]byte, []string, error) {
			body, err := h.proxy.decodedMetadataBody(docs.doc)
			if err != nil {
				return nil, nil, err
			}
			out, kept := h.computeFilteredIndex(body, name, docs)
			return out, kept, nil
		})
	if err != nil {
		h.proxy.Logger.Error("failed to filter gem compact index", "gem", name, "error", err)
		http.Error(w, "failed to read upstream response", http.StatusBadGateway)
		return
	}

	// Served as identity, as upstream's index was: Bundler checks digest
	// headers against the bytes it receives, and asks for ranges of it.
	m = m.identity()
	contentType := docs.doc.contentType
	if contentType == "" || contentType == contentTypeJSON {
		contentType = "text/plain; charset=utf-8"
	}
	markStale(w, docs.doc.stale || docs.times.stale)
	serveRewrittenMetadataAs(w, r, m, contentType)
}

// timedIndex describes a gem's compact index and the versions API it takes
// publish times from.
func (h *GemHandler) timedIndex(name string) timedMetadata {
	return timedMetadata{
		ecosystem:   "gem",
		docKey:      "info/" + name,
		docURL:      h.upstreamURL + "/info/" + name,
		timesKey:    "api/v1/versions/" + name + ".json",
		timesURL:    fmt.Sprintf("%s/api/v1/versions/%s.json", h.upstreamURL, name),
		timesAccept: contentTypeJSON,
		parseTimes:  parseGemVersions,
	}
}

// indexVersions lists the versions in a compact index, as the versions API
// names them.
func (h *GemHandler) indexVersions(doc metadataResult) ([]string, error) {
	body, err := h.proxy.decodedMetadataBody(doc)
	if err != nil {
		return nil, err
	}
	return gem.IndexVersions(body), nil
}

// computeFilteredIndex filters body against docs's publish times and records the versions it holds back.
func (h *GemHandler) computeFilteredIndex(body []byte, name string, docs timedDocuments) ([]byte, []string) {
	out, kept, _ := h.filterIndex(name, body, docs.published, docs.withholdUnknown, h.proxy.clock(), h.cooldownFiltered)
	return out, kept
}

// filterIndex filters body, name's compact index, by cooldown against
// published as of evaluatedAt. index describes the result as /versions
// lists it, and is nil when no version was held back. onWithheld, which may
// be nil, is called for each version held back.
func (h *GemHandler) filterIndex(name string, body []byte, published publishTimes, withholdUnknown bool, evaluatedAt time.Time,
	onWithheld func(name, version string, publishedAt time.Time)) (out []byte, kept []string, index *gem.FilteredIndex) {
	withheld := make(map[string]struct{})
	out, kept = gem.FilterIndex(name, body, gem.Options{
		Cooldown:        h.proxy.cooldown(),
		EvaluatedAt:     evaluatedAt,
		Published:       published,
		WithholdUnknown: withholdUnknown,
		Exempt:          h.proxy.cooldownExemption("gem"),
		OnWithheld: func(gemName, version string, publishedAt time.Time) {
			withheld[version] = struct{}{}
			if onWithheld != nil {
				onWithheld(gemName, version, publishedAt)
			}
		},
	})
	if len(withheld) == 0 {
		return out, kept, nil
	}
	return out, kept, &gem.FilteredIndex{
		SourceMD5: gem.IndexMD5(body),
		MD5:       gem.IndexMD5(out),
		Withheld:  withheld,
	}
}

func versionsOverrideParts(overrides map[string]gem.FilteredIndex) []string {
	const partsPerOverride = 3
	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	slices.Sort(names)
	parts := make([]string, 0, len(names)*partsPerOverride)
	for _, name := range names {
		ov := overrides[name]
		parts = append(parts, name, ov.SourceMD5, ov.MD5)
	}
	return parts
}

func gemVersionsContentType(contentType string) string {
	if contentType == "" || contentType == contentTypeJSON {
		return "text/plain; charset=utf-8"
	}
	return contentType
}

func (h *GemHandler) rewriteVersionsBody(body []byte, overrides map[string]gem.FilteredIndex) []byte {
	out, skipped := gem.RewriteVersions(body, overrides)
	h.logSkippedVersions(skipped)
	return out
}

func (h *GemHandler) logSkippedVersions(skipped []string) {
	for _, gemName := range skipped {
		h.proxy.Logger.Debug("gem /versions checksum mismatch, serving gem unmodified", "gem", gemName)
	}
}

// handleVersions rewrites the lines of gems whose cached compact indexes cooldown filters.
func (h *GemHandler) handleVersions(w http.ResponseWriter, r *http.Request) {
	if !h.proxy.CacheMetadata {
		h.proxyCached(w, r)
		return
	}
	overrides, err := h.cachedFilteredIndexes(r.Context())
	if err != nil {
		return
	}
	if len(overrides) == 0 {
		h.proxyCached(w, r)
		return
	}

	parts := versionsOverrideParts(overrides)
	upstreamURL := h.upstreamURL + "/versions"
	if h.serveStreamedVersions(w, r, upstreamURL, parts, overrides) {
		return
	}

	res := h.proxy.lookupMetadata(r.Context(), "gem", "versions", upstreamURL, "*/*", "identity", nil)
	if res.err != nil {
		if errors.Is(res.err, ErrMetadataTooLarge) {
			h.proxy.Logger.Warn("gem /versions exceeds buffer limit, streaming unmodified", "error", res.err)
			h.proxy.proxyMetadataStream(w, r, upstreamURL, "identity", "*/*")
			return
		}
		h.proxy.writeMetadataFetchError(w, res.err)
		return
	}

	m, err := h.proxy.cachedRewrite(r.Context(), "gem", h.proxyURL, "versions", res.body, variantDigest(res.digest, res.body, parts...),
		func([]byte) ([]byte, []string, error) {
			body, err := h.proxy.decodedMetadataBody(res)
			if err != nil {
				return nil, nil, err
			}
			return h.rewriteVersionsBody(body, overrides), nil, nil
		})
	switch {
	case errors.Is(err, ErrMetadataTooLarge):
		h.proxy.Logger.Warn("gem /versions exceeds buffer limit, passing through unmodified", "error", err)
		writeMetadataResult(w, r, res)
		return
	case err != nil:
		h.proxy.Logger.Error("failed to decode gem /versions", "error", err)
		http.Error(w, "failed to read upstream response", http.StatusBadGateway)
		return
	}

	markStale(w, res.stale)
	serveRewrittenMetadataIdentityAs(w, r, m, gemVersionsContentType(res.contentType))
}

// serveStreamedVersions serves /versions rewritten from storage line by
// line. The document is streamed there from upstream first when needed, so
// neither it nor its rewrite is held in memory uncompressed, and
// metadata_max_size doesn't apply to it.
//
// It reports false when it leaves the request to the in-memory rewrite:
// without the metadata or the rewrite cache, and when the document can't be
// stored or read back.
func (h *GemHandler) serveStreamedVersions(w http.ResponseWriter, r *http.Request, upstreamURL string, parts []string, overrides map[string]gem.FilteredIndex) bool {
	if h.proxy.rewrites == nil {
		return false
	}
	res := h.proxy.storedMetadata(r.Context(), "gem", "versions", upstreamURL, "*/*", "identity", nil, "", 0)
	switch {
	case errors.Is(res.err, errMetadataNotStored):
		return false
	case errors.Is(res.err, ErrMetadataTooLarge):
		h.proxy.Logger.Warn("gem /versions exceeds metadata_stream_max_size, streaming unmodified", "error", res.err)
		h.proxy.proxyMetadataStream(w, r, upstreamURL, "identity", "*/*")
		return true
	case res.err != nil:
		h.proxy.writeMetadataFetchError(w, res.err)
		return true
	}
	entry := res.entry
	m, err := h.proxy.streamedRewrite(r.Context(), "gem", h.proxyURL, "versions", entry, parts,
		func(open func() (io.ReadCloser, error), out io.Writer) error {
			skipped, err := gem.RewriteVersionsStream(func() (io.ReadCloser, error) {
				in, err := open()
				if err != nil {
					return nil, err
				}
				return decodedMetadataReader(in, entry.ContentEncoding)
			}, out, overrides)
			h.logSkippedVersions(skipped)
			return err
		})
	if err != nil {
		if r.Context().Err() != nil {
			return true // the client left while waiting on a shared rewrite
		}
		h.proxy.Logger.Warn("failed to rewrite stored gem /versions, rewriting in memory", "error", err)
		return false
	}
	markStale(w, res.stale)
	serveRewrittenMetadataIdentityAs(w, r, m, gemVersionsContentType(entry.ContentType))
	return true
}

// cooldownFiltered logs a version a compact index was served without and
// records it for the package page.
func (h *GemHandler) cooldownFiltered(name, version string, publishedAt time.Time) {
	h.proxy.Logger.Info("cooldown: filtering gem version", "gem", name, "version", version)
	h.proxy.recordWithheld("gem", name, version, publishedAt)
}

// gemVersion is a version entry from the RubyGems versions API.
type gemVersion = gem.Version

// parseGemVersions reads the publish times from a versions API response,
// keyed by version as the compact index writes it.
func parseGemVersions(body []byte) (publishTimes, error) {
	return gem.PublishTimes(body)
}

func (h *GemHandler) publishTime(r *http.Request, name, version string) (time.Time, bool, bool, error) {
	return h.proxy.lookupPublishTime(r.Context(), h.timedIndex(name), version, h.indexVersions)
}

func (h *GemHandler) handleGemspec(w http.ResponseWriter, r *http.Request) {
	if !h.proxy.CacheMetadata || r.URL.RawQuery != "" || !strings.HasSuffix(r.PathValue("filename"), ".gemspec.rz") {
		h.proxyUpstream(w, r)
		return
	}
	target := h.upstreamURL + r.URL.Path
	h.proxy.ProxyCached(w, r, target, "gem", hashedCacheKey(target), "*/*")
}

// proxyCached forwards a metadata request with caching.
func (h *GemHandler) proxyCached(w http.ResponseWriter, r *http.Request) {
	upstreamURL := h.upstreamURL + r.URL.Path
	cacheKey := strings.TrimPrefix(r.URL.Path, "/")
	h.proxy.ProxyCached(w, r, upstreamURL, "gem", cacheKey, "*/*")
}

// proxyUpstream forwards a request to rubygems.org without caching.
func (h *GemHandler) proxyUpstream(w http.ResponseWriter, r *http.Request) {
	upstreamURL := h.upstreamURL + r.URL.Path
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}

	h.proxy.Logger.Debug("proxying to upstream", "url", upstreamURL)

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL, nil)
	if err != nil {
		http.Error(w, "failed to create request", http.StatusInternalServerError)
		return
	}

	// Copy relevant headers
	for _, h := range []string{"Accept", headerAcceptEncoding, "If-None-Match", "If-Modified-Since"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}

	resp, err := h.proxy.HTTPClient.Do(req)
	if err != nil {
		if writeUpstreamHeld(w, err) {
			return
		}
		h.proxy.Logger.Error("upstream request failed", "error", err)
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	h.proxy.relayResponse(w, r, resp, nil)
}

func init() {
	// Register gem URL pattern with a simple URL builder
	_ = fmt.Sprintf // silence import if unused
}
