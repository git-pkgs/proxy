package handler

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/git-pkgs/proxy/internal/retention"
)

const (
	cranUpstream = "https://cloud.r-project.org"
)

// Source and binary packages are stored under pkg:cran/{name}, the name from
// the filename with its case kept, whether they came from src/contrib, its
// Archive or a binary tree. purl keeps cran names as they are, so package
// rules use the default key mapping.
func init() {
	retention.Default.Register(retention.Spec{Key: "cran", CanonicalPackage: retention.DefaultCanonical("cran")})
}

// CRANHandler handles CRAN (R) registry protocol requests.
type CRANHandler struct {
	proxy       *Proxy
	upstreamURL string
	proxyURL    string
}

// NewCRANHandler creates a new CRAN protocol handler.
func NewCRANHandler(proxy *Proxy, proxyURL string) *CRANHandler {
	return &CRANHandler{
		proxy:       proxy,
		upstreamURL: cranUpstream,
		proxyURL:    strings.TrimSuffix(proxyURL, "/"),
	}
}

// NewCRANHandlerWithUpstream creates a CRAN handler with a custom upstream.
func NewCRANHandlerWithUpstream(proxy *Proxy, proxyURL, upstreamURL string) *CRANHandler {
	h := NewCRANHandler(proxy, proxyURL)
	h.upstreamURL = configuredUpstreamURL(upstreamURL, cranUpstream)
	return h
}

// Routes returns the HTTP handler for CRAN requests.
func (h *CRANHandler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Package indexes
	mux.HandleFunc("GET /src/contrib/PACKAGES", h.proxyCached)
	mux.HandleFunc("GET /src/contrib/PACKAGES.gz", h.proxyCached)
	mux.HandleFunc("GET /src/contrib/PACKAGES.rds", h.proxyCached)

	// Repository metadata such as archive.rds and current.rds, used by
	// remotes::install_version and pak to find archived versions.
	mux.HandleFunc("GET /src/contrib/Meta/{filename}", h.handleMeta)

	// Binary package indexes
	mux.HandleFunc("GET /bin/{platform}/contrib/{rversion}/PACKAGES", h.proxyCached)
	mux.HandleFunc("GET /bin/{platform}/contrib/{rversion}/PACKAGES.gz", h.proxyCached)
	mux.HandleFunc("GET /bin/{platform}/contrib/{rversion}/PACKAGES.rds", h.proxyCached)

	// macOS binaries for R >= 4.3 use two platform segments, e.g.
	// bin/macosx/big-sur-arm64/contrib/4.4/.
	mux.HandleFunc("GET /bin/{platform}/{arch}/contrib/{rversion}/PACKAGES", h.proxyCached)
	mux.HandleFunc("GET /bin/{platform}/{arch}/contrib/{rversion}/PACKAGES.gz", h.proxyCached)
	mux.HandleFunc("GET /bin/{platform}/{arch}/contrib/{rversion}/PACKAGES.rds", h.proxyCached)

	// Source package downloads
	mux.HandleFunc("GET /src/contrib/{filename}", h.handleSourceDownload)
	mux.HandleFunc("GET /src/contrib/Archive/{name}/{filename}", h.handleSourceDownload)

	// Binary package downloads
	mux.HandleFunc("GET /bin/{platform}/contrib/{rversion}/{filename}", h.handleBinaryDownload)
	mux.HandleFunc("GET /bin/{platform}/{arch}/contrib/{rversion}/{filename}", h.handleBinaryDownload)

	return rejectQueryChars(mux)
}

// handleMeta serves the .rds files under src/contrib/Meta as cached metadata.
func (h *CRANHandler) handleMeta(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.PathValue("filename"), ".rds") {
		http.NotFound(w, r)
		return
	}
	h.proxyCached(w, r)
}

// handleSourceDownload serves a source package, fetching and caching from upstream.
func (h *CRANHandler) handleSourceDownload(w http.ResponseWriter, r *http.Request) {
	filename := r.PathValue("filename")
	archiveName := r.PathValue("name") // empty for current packages

	if !strings.HasSuffix(filename, ".tar.gz") {
		h.proxyUpstream(w, r)
		return
	}

	name, version := h.parseSourceFilename(filename)
	if name == "" {
		h.proxyUpstream(w, r)
		return
	}

	h.proxy.Logger.Info("cran source download",
		"name", name, "version", version, "archive", archiveName)

	upstreamURL := h.upstreamURL + r.URL.Path

	result, err := h.proxy.StreamAcquire(r.Context(), ArtifactRequest{
		Ecosystem: "cran", Name: name, Version: version, Filename: filename, DownloadURL: upstreamURL,
	})
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to fetch package")
		return
	}

	ServeArtifactRequest(w, r, result)
}

// handleBinaryDownload serves a binary package, fetching and caching from upstream.
func (h *CRANHandler) handleBinaryDownload(w http.ResponseWriter, r *http.Request) {
	platform := r.PathValue("platform")
	if arch := r.PathValue("arch"); arch != "" {
		platform += "-" + arch
	}
	rversion := r.PathValue("rversion")
	filename := r.PathValue("filename")

	if !h.isBinaryPackage(filename) {
		h.proxyUpstream(w, r)
		return
	}

	name, version := h.parseBinaryFilename(filename)
	if name == "" {
		h.proxyUpstream(w, r)
		return
	}

	// The stored version includes platform and R version, so the version
	// itself is checked against the denylist here.
	if h.proxy.versionDenied("cran", name, version) {
		h.proxy.serveArtifactError(w, fmt.Errorf("%w: %s", ErrVersionDenied, canonicalVersionPURL("cran", name, version)), "failed to fetch package")
		return
	}
	storageVersion := version + "_" + platform + "_" + rversion

	h.proxy.Logger.Info("cran binary download",
		"name", name, "version", version, "platform", platform, "rversion", rversion)

	upstreamURL := h.upstreamURL + r.URL.Path

	result, err := h.proxy.StreamAcquire(r.Context(), ArtifactRequest{
		Ecosystem: "cran", Name: name, Version: storageVersion, Filename: filename, DownloadURL: upstreamURL,
	})
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to fetch package")
		return
	}

	ServeArtifactRequest(w, r, result)
}

// parseSourceFilename extracts name and version from a CRAN source filename.
// Format: {name}_{version}.tar.gz
func (h *CRANHandler) parseSourceFilename(filename string) (name, version string) {
	base := strings.TrimSuffix(filename, ".tar.gz")
	idx := strings.LastIndex(base, "_")
	if idx < 0 {
		return "", ""
	}
	return base[:idx], base[idx+1:]
}

// parseBinaryFilename extracts name and version from a CRAN binary filename.
// Windows: {name}_{version}.zip
// macOS: {name}_{version}.tgz
func (h *CRANHandler) parseBinaryFilename(filename string) (name, version string) {
	base := filename
	for _, ext := range []string{".zip", ".tgz"} {
		if strings.HasSuffix(base, ext) {
			base = strings.TrimSuffix(base, ext)
			break
		}
	}

	idx := strings.LastIndex(base, "_")
	if idx < 0 {
		return "", ""
	}
	return base[:idx], base[idx+1:]
}

// isBinaryPackage returns true if the filename is a CRAN binary package.
func (h *CRANHandler) isBinaryPackage(filename string) bool {
	return strings.HasSuffix(filename, ".zip") || strings.HasSuffix(filename, ".tgz")
}

// metadataCacheKey is the metadata cache key of a request path.
func (h *CRANHandler) metadataCacheKey(urlPath string) string {
	return hashedCacheKey(h.upstreamURL, urlPath)
}

// proxyCached forwards a metadata request with caching.
func (h *CRANHandler) proxyCached(w http.ResponseWriter, r *http.Request) {
	h.proxy.ProxyCached(w, r, h.upstreamURL+r.URL.Path, "cran", h.metadataCacheKey(r.URL.Path), "*/*")
}

// proxyUpstream forwards a request to CRAN without caching.
func (h *CRANHandler) proxyUpstream(w http.ResponseWriter, r *http.Request) {
	h.proxy.ProxyUpstream(w, r, h.upstreamURL+r.URL.Path, []string{headerAcceptEncoding})
}
