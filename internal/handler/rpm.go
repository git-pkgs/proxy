package handler

import (
	"fmt"
	"net/http"
	pathpkg "path"
	"regexp"
	"strings"

	"github.com/git-pkgs/proxy/internal/metadata/rpm"
	"github.com/git-pkgs/proxy/internal/retention"
	"github.com/git-pkgs/purl"
)

const defaultRPMUpstream = "https://dl.fedoraproject.org/pub/fedora/linux"

// Packages are stored as pkg:rpm/{name}, without a vendor and with the name's
// case kept. Package rules may name a vendor the way PURLs usually do,
// pkg:rpm/fedora/curl; it is dropped.
func init() {
	retention.Default.Register(retention.Spec{Key: "rpm", CanonicalPackage: rpmRetentionKey})
}

// rpmRetentionKey maps a package rule to the stored package PURL. A name with
// a slash, or a namespace with more than one segment, can never match a stored
// package and is refused.
func rpmRetentionKey(p *purl.PURL) (string, bool) {
	if p == nil || p.Type != "rpm" || strings.Contains(p.Namespace, "/") || strings.Contains(p.Name, "/") {
		return "", false
	}
	canonical := purl.MakePURLString("rpm", p.Name, "")
	return canonical, canonical != ""
}

// RPMHandler handles RPM/Yum repository protocol requests.
// It proxies requests to upstream RPM repositories and caches .rpm packages.
type RPMHandler struct {
	proxy       *Proxy
	upstreamURL string
	proxyURL    string
}

// NewRPMHandler creates a new RPM/Yum protocol handler.
func NewRPMHandler(proxy *Proxy, proxyURL string) *RPMHandler {
	return &RPMHandler{
		proxy:       proxy,
		upstreamURL: defaultRPMUpstream,
		proxyURL:    strings.TrimSuffix(proxyURL, "/"),
	}
}

// RPMUpstreamURL returns upstream.rpm, the default Fedora tree when none is
// configured. Package files are cached under their path below it.
func RPMUpstreamURL(configured string) string {
	return configuredUpstreamURL(configured, defaultRPMUpstream)
}

// NewRPMHandlerWithUpstream creates an RPM handler with a custom upstream.
func NewRPMHandlerWithUpstream(proxy *Proxy, proxyURL, upstreamURL string) *RPMHandler {
	h := NewRPMHandler(proxy, proxyURL)
	h.upstreamURL = RPMUpstreamURL(upstreamURL)
	return h
}

// Routes returns the HTTP handler for RPM requests.
// Mount this at /rpm on your router.
func (h *RPMHandler) Routes() http.Handler {
	return rejectQueryChars(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		path := strings.TrimPrefix(r.URL.Path, "/")

		if containsPathTraversal(path) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}

		// Route based on path type
		switch {
		case strings.HasSuffix(path, ".rpm"):
			// Package downloads - cache these
			h.handlePackageDownload(w, r, cleanRPMPath(path))
		case strings.Contains(path, "/repodata/"):
			// Repository metadata
			h.handleMetadata(w, r, path)
		case altIndex(path):
			h.handleALTIndex(w, r, path)
		default:
			// Other files - proxy directly
			h.proxyFile(w, r, path)
		}
	}))
}

// cleanRPMPath drops empty and "." segments from a relative path, so each
// package has one cache key. ".." segments are rejected before this.
func cleanRPMPath(p string) string {
	return strings.TrimPrefix(pathpkg.Clean("/"+p), "/")
}

// handlePackageDownload fetches and caches .rpm packages.
// Path format varies by repo structure, e.g.:
//   - releases/39/Everything/x86_64/os/Packages/n/nginx-1.24.0-1.fc39.x86_64.rpm
//   - updates/39/Everything/x86_64/Packages/n/nginx-1.24.0-2.fc39.x86_64.rpm
//
// The cache key is the full path, since repositories under one upstream
// (Rocky and Alma on one mirror, say) can ship different bytes under one
// filename.
func (h *RPMHandler) handlePackageDownload(w http.ResponseWriter, r *http.Request, path string) {
	name, version, arch := rpm.PathIdentity(path)
	if name == "" {
		// Can't parse, just proxy directly
		h.proxyFile(w, r, path)
		return
	}

	downloadURL := fmt.Sprintf("%s/%s", h.upstreamURL, path)

	h.proxy.Logger.Info("rpm package download",
		"name", name, "version", version, "arch", arch, "path", path)

	result, err := h.proxy.StreamAcquire(r.Context(), ArtifactRequest{
		Ecosystem: "rpm", Name: name, Version: version, Filename: path, DownloadURL: downloadURL,
	})
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to fetch package")
		return
	}

	w.Header().Set(headerContentType, "application/x-rpm")
	ServeArtifactRequest(w, r, result)
}

// handleMetadata proxies repository metadata files (repomd.xml,
// primary.xml.gz, etc.). repomd.xml changes with every repository update and
// follows the metadata TTL. The files it points at are usually named after
// their own checksum and so never change; those are kept for good. Plainly
// named ones follow the cached repomd.xml (see proxyListedIndex), and
// repomd.xml.asc follows repomd.xml (see proxyReleaseSignature).
func (h *RPMHandler) handleMetadata(w http.ResponseWriter, r *http.Request, path string) {
	upstreamURL := fmt.Sprintf("%s/%s", h.upstreamURL, path)
	if rpmContentAddressed(path) {
		h.proxy.proxyImmutable(w, r, upstreamURL, "rpm", h.metadataCacheKey(path), "*/*")
		return
	}
	i := strings.LastIndex(path, "/repodata/")
	repomdPath := path[:i] + "/repodata/repomd.xml"
	if path == repomdPath+".asc" {
		h.proxy.proxyReleaseSignature(w, r, upstreamURL, "rpm", h.metadataCacheKey(path), h.metadataCacheKey(repomdPath))
		return
	}
	if strings.HasPrefix(path[i:], "/repodata/repomd.xml") {
		h.proxy.ProxyCached(w, r, upstreamURL, "rpm", h.metadataCacheKey(path), "*/*")
		return
	}
	// Plainly named files (createrepo --simple-md-filenames) follow the
	// cached repomd.xml that lists them.
	repomd := h.proxy.readCachedRelease(r.Context(), "rpm", h.metadataCacheKey(repomdPath))
	var want string
	if repomd != nil {
		want = RepomdSHA256(repomd.body, path[i+1:])
	}
	h.proxy.proxyListedIndex(w, r, upstreamURL, "rpm", h.metadataCacheKey(path), repomd, listedSum{hex: want})
}

// altIndex reports whether path is an index of an ALT Linux apt-rpm
// repository: base/release, or one of the per-component files it lists.
// contents_index, which it doesn't list, is not one.
func altIndex(path string) bool {
	dir, name := pathpkg.Split(path)
	if pathpkg.Base(dir) != "base" {
		return false
	}
	return name == "release" || strings.HasPrefix(name, "release.") ||
		strings.HasPrefix(name, "pkglist.") || strings.HasPrefix(name, "srclist.")
}

// handleALTIndex proxies the indexes of an ALT Linux apt-rpm repository.
// base/release follows the metadata TTL, and pkglist.*, srclist.* and
// release.* follow the BLAKE2b the cached base/release lists for them (see
// proxyListedIndex). base/release carries its signature inline.
func (h *RPMHandler) handleALTIndex(w http.ResponseWriter, r *http.Request, path string) {
	upstreamURL := fmt.Sprintf("%s/%s", h.upstreamURL, path)
	if pathpkg.Base(path) == "release" {
		h.proxy.ProxyCached(w, r, upstreamURL, "rpm", h.metadataCacheKey(path), "*/*")
		return
	}
	releasePath := pathpkg.Dir(path) + "/release"
	release := h.proxy.readCachedRelease(r.Context(), "rpm", h.metadataCacheKey(releasePath))
	var want listedSum
	if release != nil {
		want = listedSum{hex: ALTReleaseBLAKE2b(release.body, "base/"+pathpkg.Base(path)), blake2b: true}
	}
	h.proxy.proxyListedIndex(w, r, upstreamURL, "rpm", h.metadataCacheKey(path), release, want)
}

// rpmChecksumPrefix matches a repodata filename that createrepo prefixed
// with the file's checksum: <hex>-primary.xml.gz. The hex lengths are those
// of the checksum types createrepo_c offers: SHA-1, SHA-224, SHA-256,
// SHA-384 and SHA-512. Repositories built with --simple-md-filenames use
// plain names, which can be replaced in place and follow the TTL.
var rpmChecksumPrefix = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{56}|[0-9a-f]{64}|[0-9a-f]{96}|[0-9a-f]{128})-[^/]+$`)

// rpmContentAddressed reports whether a repodata path names a file after
// its checksum, so its content never changes.
func rpmContentAddressed(path string) bool {
	return rpmChecksumPrefix.MatchString(path[strings.LastIndex(path, "/")+1:])
}

// metadataCacheKey is the metadata cache key of a repository path.
func (h *RPMHandler) metadataCacheKey(path string) string {
	return hashedCacheKey(h.upstreamURL, path)
}

// proxyFile proxies any file directly without caching.
func (h *RPMHandler) proxyFile(w http.ResponseWriter, r *http.Request, path string) {
	h.proxy.ProxyFile(w, r, fmt.Sprintf("%s/%s", h.upstreamURL, path))
}
