package handler

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/metadata/hex"
	"github.com/git-pkgs/proxy/internal/retention"
)

const (
	hexUpstream = "https://repo.hex.pm"
)

// Tarballs are stored under pkg:hex/{name} with the name from the tarball
// filename, and purl keeps hex names as they are, so package rules use the
// default key mapping.
func init() {
	retention.Default.Register(retention.Spec{Key: "hex", CanonicalPackage: retention.DefaultCanonical("hex")})
}

// HexHandler handles Hex.pm registry protocol requests.
type HexHandler struct {
	proxy       *Proxy
	upstreamURL string
	apiURL      string
	proxyURL    string
	// signed is set when the proxy signs the registry itself.
	signed *hexSigned
}

// NewHexHandler creates a new Hex.pm protocol handler.
func NewHexHandler(proxy *Proxy, proxyURL string) *HexHandler {
	h := &HexHandler{
		proxy:       proxy,
		upstreamURL: hexUpstream,
		apiURL:      hexAPIURL,
		proxyURL:    strings.TrimSuffix(proxyURL, "/"),
	}
	if proxy != nil && proxy.HexSigning != nil {
		h.signed = &hexSigned{h: h, HexSigning: proxy.HexSigning}
	}
	return h
}

// NewHexHandlerWithUpstreams creates a Hex handler with custom repository and
// API upstreams.
func NewHexHandlerWithUpstreams(proxy *Proxy, proxyURL, upstreamURL, apiURL string) *HexHandler {
	h := NewHexHandler(proxy, proxyURL)
	h.upstreamURL = configuredUpstreamURL(upstreamURL, hexUpstream)
	h.apiURL = configuredUpstreamURL(apiURL, hexAPIURL)
	return h
}

// Routes returns the HTTP handler for Hex requests.
func (h *HexHandler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Package tarballs (cache these)
	mux.HandleFunc("GET /tarballs/{filename}", h.handleDownload)

	mux.HandleFunc("GET /packages/{name}", h.handlePackages)

	if s := h.signed; s != nil {
		// The proxy signs the registry with keys of its own, and serves
		// the key lists that name them.
		mux.HandleFunc("GET /names", func(w http.ResponseWriter, r *http.Request) {
			s.serveRegistryFile(w, r, hex.ResourceNames, s.filterNames)
		})
		mux.HandleFunc("GET /versions", func(w http.ResponseWriter, r *http.Request) {
			s.serveRegistryFile(w, r, hex.ResourceVersions, s.filterVersions)
		})
		mux.HandleFunc("GET /keys/intermediate", s.serveKeyList)
		mux.HandleFunc("GET /keys/signing", s.serveKeyList)
		mux.HandleFunc("GET /public_key", h.proxyUpstream)
		return mux
	}

	// Registry freshness signatures must accompany both 200 and 304 responses.
	mux.HandleFunc("GET /names", h.proxyUpstream)
	mux.HandleFunc("GET /versions", h.proxyUpstream)

	// Public keys
	mux.HandleFunc("GET /public_key", h.proxyUpstream)
	mux.HandleFunc("GET /keys/intermediate", h.proxyUpstream)
	mux.HandleFunc("GET /keys/signing", h.proxyUpstream)

	return mux
}

// handleDownload serves a package tarball, fetching and caching from upstream if needed.
func (h *HexHandler) handleDownload(w http.ResponseWriter, r *http.Request) {
	h.proxy.handleFilenameDownload(w, r, filenameDownload{
		ecosystem:   "hex",
		upstreamURL: h.upstreamURL,
		suffix:      ".tar",
		parseErr:    "could not parse tarball filename",
		fetchErr:    "failed to fetch package",
		parse:       h.parseTarballFilename,
		publishTime: h.publishTime,
	})
}

// parseTarballFilename extracts name and version from a hex tarball filename.
// e.g., "phoenix-1.7.10.tar" -> ("phoenix", "1.7.10")
// e.g., "amqp_client-4.1.5-1.tar" -> ("amqp_client", "4.1.5-1")
//
// Hex package names can't contain a hyphen, so the first one separates the
// name from a version that may carry hyphens of its own.
func (h *HexHandler) parseTarballFilename(filename string) (name, version string) {
	return hex.TarballIdentity(filename)
}

// hexAPIURL is the Hex HTTP API base URL for fetching package metadata with timestamps.
const hexAPIURL = "https://hex.pm"

// handlePackages proxies the /packages/{name} endpoint, applying cooldown filtering
// when enabled. Since the protobuf format has no timestamps, we fetch them from the
// Hex HTTP API concurrently.
//
// Both are read through the metadata cache, so within metadata_ttl a package
// costs no request to repo.hex.pm or to the rate limited Hex API, and after
// it both are revalidated with their ETags. The filtered package is kept in
// the rewrite cache and served with an ETag of its own.
func (h *HexHandler) handlePackages(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || !h.proxy.cooldownApplies("hex", name) {
		if h.signed != nil && name != "" {
			h.handleSignedPackage(w, r, name)
			return
		}
		h.proxyUpstream(w, r)
		return
	}

	h.proxy.Logger.Info("hex package request with cooldown", "name", name)

	docs, err := h.proxy.fetchTimedMetadata(r.Context(), h.timedPackage(name), h.packageVersions)
	switch {
	case docs.doc.err != nil:
		h.proxy.writeMetadataFetchError(w, docs.doc.err)
		return
	case docs.times.err != nil:
		h.proxy.writeCooldownLookupError(w, "hex", name, docs.times.err)
		return
	case err != nil:
		h.proxy.Logger.Error("failed to read hex package", "name", name, "error", err)
		http.Error(w, "failed to filter package metadata", http.StatusBadGateway)
		return
	}

	rewriteName, digest := "packages/"+name, docs.rewriteDigest()
	if h.signed != nil {
		if rewriteName, digest, err = h.signed.signedRewrite(r.Context(), rewriteName, digest, nil); err != nil {
			h.proxy.Logger.Error("failed to sign hex package", "name", name, "error", err)
			http.Error(w, "failed to verify or sign package", http.StatusBadGateway)
			return
		}
	}
	m, err := h.proxy.cachedRewrite(r.Context(), "hex", h.proxyURL, rewriteName, docs.doc.body, digest,
		func([]byte) ([]byte, []string, error) {
			body, err := h.proxy.decodedMetadataBody(docs.doc)
			if err != nil {
				return nil, nil, err
			}
			if h.signed != nil {
				return h.signed.signedPackage(r.Context(), name, body, &docs)
			}
			return h.filterPackage(name, body, docs)
		})
	if err != nil {
		h.proxy.Logger.Error("failed to filter hex package", "name", name, "error", err)
		http.Error(w, "failed to filter package metadata", http.StatusBadGateway)
		return
	}

	markStale(w, docs.doc.stale || docs.times.stale)
	if h.signed != nil {
		h.signed.serve(w, r, m)
		return
	}
	serveHexPackage(w, r, m)
}

// handleSignedPackage serves a package cooldown doesn't apply to, verified
// and signed by the proxy.
func (h *HexHandler) handleSignedPackage(w http.ResponseWriter, r *http.Request, name string) {
	doc := h.proxy.lookupMetadata(r.Context(), "hex", "packages/"+name, h.upstreamURL+"/packages/"+name, "*/*", "identity", nil)
	if doc.err != nil {
		h.proxy.writeMetadataFetchError(w, doc.err)
		return
	}
	rewriteName, digest, err := h.signed.signedRewrite(r.Context(), "packages/"+name, doc.digest, doc.body)
	if err != nil {
		h.proxy.Logger.Error("failed to sign hex package", "name", name, "error", err)
		http.Error(w, "failed to verify or sign package", http.StatusBadGateway)
		return
	}
	m, err := h.proxy.cachedRewrite(r.Context(), "hex", h.proxyURL, rewriteName, doc.body, digest,
		func(in []byte) ([]byte, []string, error) {
			body, err := h.proxy.decodedMetadataBody(metadataResult{body: in, contentEncoding: doc.contentEncoding})
			if err != nil {
				return nil, nil, err
			}
			return h.signed.signedPackage(r.Context(), name, body, nil)
		})
	if err != nil {
		h.proxy.Logger.Error("failed to sign hex package", "name", name, "error", err)
		http.Error(w, "failed to verify or sign package", http.StatusBadGateway)
		return
	}
	markStale(w, doc.stale)
	h.signed.serve(w, r, m)
}

// serveHexPackage writes a package with its validators, or 304 when they
// show the client's copy is current. The registry file is gzip itself and
// goes out as repo.hex.pm serves it, without a Content-Encoding: Hex since
// v2.8.0 decodes a body labelled gzip-encoded, and then finds no gzip data
// to verify.
func serveHexPackage(w http.ResponseWriter, r *http.Request, m rewrittenMetadata) {
	w.Header().Set(headerETag, m.etag)
	if !m.lastModified.IsZero() {
		w.Header().Set(headerLastModified, m.lastModified.UTC().Format(http.TimeFormat))
	}
	if notModified(r, m.etag, m.lastModified) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set(headerContentType, "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(m.content())
}

// timedPackage describes a package's registry file and the Hex API entry
// it takes publish times from.
func (h *HexHandler) timedPackage(name string) timedMetadata {
	return timedMetadata{
		ecosystem:   "hex",
		docKey:      "packages/" + name,
		docURL:      h.upstreamURL + "/packages/" + name,
		timesKey:    hashedCacheKey(h.apiURL, "api/packages/"+name),
		timesURL:    fmt.Sprintf("%s/api/packages/%s", h.apiURL, name),
		timesAccept: contentTypeJSON,
		parseTimes:  parseHexReleases,
	}
}

// packageVersions lists the releases in a gzipped Signed package.
func (h *HexHandler) packageVersions(doc metadataResult) ([]string, error) {
	body, err := h.proxy.decodedMetadataBody(doc)
	if err != nil {
		return nil, err
	}
	payload, err := h.signedPayload(body)
	if err != nil {
		return nil, err
	}
	return packageReleaseVersions(payload)
}

// hexPackageAPI and hexRelease are the Hex API package response.
type (
	hexPackageAPI = hex.APIPackage
	hexRelease    = hex.APIRelease
)

// parseHexReleases reads the publish times from a Hex API package response.
func parseHexReleases(body []byte) (publishTimes, error) {
	return hex.ReleaseTimes(body)
}

func (h *HexHandler) publishTime(r *http.Request, name, version string) (time.Time, bool, bool, error) {
	return h.proxy.lookupPublishTime(r.Context(), h.timedPackage(name), version, h.packageVersions)
}

// signedPayload decompresses a gzipped Signed message, with the metadata
// limit applied to the decompressed size, and returns its payload.
func (h *HexHandler) signedPayload(gzippedData []byte) ([]byte, error) {
	signed, err := h.decompressSigned(gzippedData)
	if err != nil {
		return nil, err
	}
	return hex.Payload(signed)
}

// decompressSigned gunzips a Signed message with the metadata limit
// applied to the decompressed size.
func (h *HexHandler) decompressSigned(gzippedData []byte) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(gzippedData))
	if err != nil {
		return nil, err
	}
	signed, err := h.proxy.ReadMetadata(gr)
	if err != nil {
		return nil, err
	}
	_ = gr.Close()
	return signed, nil
}

// packageReleaseVersions lists the versions of the releases in a Package
// message.
func packageReleaseVersions(payload []byte) ([]string, error) {
	return hex.ReleaseVersions(payload)
}

// filterPackage returns a gzipped Signed package without the releases
// cooldown holds back, by the publish times in docs, and the versions it
// kept; see hex.FilterPackage. With none held back it returns upstream's
// bytes, signature included.
func (h *HexHandler) filterPackage(name string, gzippedData []byte, docs timedDocuments) ([]byte, []string, error) {
	signed, err := h.decompressSigned(gzippedData)
	if err != nil {
		return nil, nil, err
	}
	out, kept, err := hex.FilterPackage(name, signed, h.cooldownOptions(docs))
	if err != nil {
		return nil, nil, err
	}
	if out == nil {
		return gzippedData, kept, nil
	}
	return out, kept, nil
}

// cooldownOptions are the options a package is filtered with, by the
// publish times in docs.
func (h *HexHandler) cooldownOptions(docs timedDocuments) hex.Options {
	return hex.Options{
		Cooldown:        h.proxy.cooldown(),
		EvaluatedAt:     h.proxy.clock(),
		Published:       docs.published,
		WithholdUnknown: docs.withholdUnknown,
		Exempt:          h.proxy.cooldownExemption("hex"),
		OnWithheld:      h.cooldownFiltered,
	}
}

// cooldownFiltered logs a release a package was served without and records
// it for the package page.
func (h *HexHandler) cooldownFiltered(name, version string, publishedAt time.Time) {
	h.proxy.Logger.Info("cooldown: filtering hex version", "package", name, "version", version)
	h.proxy.recordWithheld("hex", name, version, publishedAt)
}

// proxyUpstream forwards a request to hex.pm without caching.
func (h *HexHandler) proxyUpstream(w http.ResponseWriter, r *http.Request) {
	r = r.Clone(r.Context())
	r.Header.Set(headerAcceptEncoding, "identity")
	resp, err := h.proxy.upstreamRequest(r, h.upstreamURL+r.URL.Path, []string{
		"Accept", headerAcceptEncoding, "If-None-Match", "If-Modified-Since",
	})
	if err != nil {
		h.proxy.relayUpstream(w, r, resp, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	h.proxy.relayResponse(w, r, resp, copyHexRegistryHeaders)
}

func copyHexRegistryHeaders(dst, src http.Header) {
	for _, header := range []string{
		headerContentType, headerContentLength, headerContentEncoding, headerLastModified, headerETag,
		"X-Hex-Freshness", "Retry-After", "Location", "WWW-Authenticate",
	} {
		if values := src.Values(header); len(values) > 0 {
			dst[http.CanonicalHeaderKey(header)] = append([]string(nil), values...)
		}
	}
}
