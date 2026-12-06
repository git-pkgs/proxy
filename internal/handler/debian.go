package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	pathpkg "path"
	"regexp"
	"sort"
	"strings"

	"github.com/git-pkgs/proxy/internal/retention"
	"github.com/git-pkgs/purl"
)

const (
	debianUpstream = "http://deb.debian.org/debian"
	debMatchCount  = 4 // full match + name + version + arch
)

// Packages are stored as pkg:deb/{name}, without a vendor and whichever
// configured archive they came from. Package rules may name a vendor the way
// PURLs usually do, pkg:deb/debian/curl or pkg:deb/ubuntu/curl; it is dropped,
// so the rule covers the package from every archive.
func init() {
	retention.Default.Register(retention.Spec{Key: "deb", CanonicalPackage: debRetentionKey})
}

// debRetentionKey maps a package rule to the stored package PURL. A name with
// a slash, or a namespace with more than one segment, can never match a stored
// package and is refused.
func debRetentionKey(p *purl.PURL) (string, bool) {
	if p == nil || p.Type != "deb" || strings.Contains(p.Namespace, "/") || strings.Contains(p.Name, "/") {
		return "", false
	}
	canonical := purl.MakePURLString("deb", p.Name, "")
	return canonical, canonical != ""
}

// DebianHandler handles APT/Debian repository protocol requests.
// It proxies requests to upstream Debian/Ubuntu repositories and caches .deb packages.
//
// The main archive is served at /debian/. Additional archives are mounted at
// /debian/{repository}/ and the remaining path mirrors the upstream layout.
type DebianHandler struct {
	proxy        *Proxy
	upstreamURL  string
	proxyURL     string
	repositories map[string]string
}

// NewDebianHandler creates a new Debian/APT protocol handler.
// When repositories is empty, only the main archive is reachable.
func NewDebianHandler(
	proxy *Proxy,
	proxyURL string,
	upstreamURL string,
	repositories map[string]string,
) *DebianHandler {
	h := &DebianHandler{
		proxy:        proxy,
		upstreamURL:  DebianUpstreamURL(upstreamURL),
		proxyURL:     strings.TrimSuffix(proxyURL, "/"),
		repositories: make(map[string]string, len(repositories)),
	}
	for name, repositoryURL := range repositories {
		h.repositories[name] = strings.TrimSuffix(repositoryURL, "/")
	}
	return h
}

// Routes returns the HTTP handler for Debian requests.
// Mount this at /debian on your router.
func (h *DebianHandler) Routes() http.Handler {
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

		// Unlike the APK handler, an unconfigured first segment is not a 404:
		// the main archive is unnamed and serves paths of its own at the root
		// (README, indices/, project/), so an unknown name stays a
		// main-archive path.
		upstreamURL, repository, rest := h.upstreamURL, "", path
		if !strings.HasPrefix(path, "pool/") && !strings.HasPrefix(path, "dists/") {
			if name, tail, ok := strings.Cut(path, "/"); ok && tail != "" {
				if named, found := h.repositories[name]; found {
					upstreamURL, repository, rest = named, name, tail
				} else if strings.HasPrefix(tail, "dists/") || strings.HasPrefix(tail, "pool/") {
					// The main archive has no {name}/dists/ or {name}/pool/ of
					// its own, so this is a misspelled repository rather than a
					// main-archive path. Answering here keeps a typo from
					// surfacing as the upstream's opaque HTML 404.
					h.repositoryNotFound(w, name)
					return
				}
			}
		}

		// Route by filename rather than path prefix because repositories such as
		// Docker's nest the pool under dists/<suite>/.
		switch {
		case isDebPackageFile(rest):
			h.handlePackageDownload(w, r, repository, upstreamURL, rest)
		case strings.HasPrefix(rest, "dists/"):
			// Repository metadata - served through the metadata cache
			h.handleMetadata(w, r, repository, upstreamURL, rest)
		default:
			// Other files (like README, etc.) - proxy directly
			h.proxyFile(w, r, upstreamURL, rest)
		}
	}))
}

func isDebPackageFile(path string) bool {
	return strings.HasSuffix(path, ".deb")
}

// repositoryNotFound answers a request addressed to a repository that is not
// configured, naming the ones that are so a misspelling is self-evident.
func (h *DebianHandler) repositoryNotFound(w http.ResponseWriter, name string) {
	if len(h.repositories) == 0 {
		http.Error(w,
			fmt.Sprintf("unknown debian repository %q: none are configured", name),
			http.StatusNotFound)
		return
	}

	configured := make([]string, 0, len(h.repositories))
	for repository := range h.repositories {
		configured = append(configured, repository)
	}
	sort.Strings(configured)

	http.Error(w,
		fmt.Sprintf("unknown debian repository %q: configured repositories are %s",
			name, strings.Join(configured, ", ")),
		http.StatusNotFound)
}

// handlePackageDownload fetches and caches .deb packages from the pool.
// Pool path format: pool/{component}/{prefix}/{name}/{filename}
// Example: pool/main/n/nginx/nginx_1.18.0-6_amd64.deb
func (h *DebianHandler) handlePackageDownload(
	w http.ResponseWriter,
	r *http.Request,
	repository, upstreamURL, path string,
) {
	// Parse the path to extract package info
	name, version, arch := h.parsePoolPath(path)
	if name == "" {
		// Can't parse, just proxy directly
		h.proxyFile(w, r, upstreamURL, path)
		return
	}

	filename := path[strings.LastIndex(path, "/")+1:]
	downloadURL := fmt.Sprintf("%s/%s", upstreamURL, path)

	cacheFilename, err := h.proxy.cacheFilenameKeepingLegacy("deb", name, version,
		h.artifactCacheFilename(repository, path), h.legacyArtifactCacheFilename(repository, filename), downloadURL)
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to fetch package")
		return
	}

	h.proxy.Logger.Info("debian package download",
		"repository", repository,
		"name", name, "version", version, "arch", arch, "filename", filename)

	result, err := h.proxy.StreamAcquire(r.Context(), ArtifactRequest{
		Ecosystem: "deb", Name: name, Version: version, Filename: cacheFilename, DownloadURL: downloadURL,
	})
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to fetch package")
		return
	}

	w.Header().Set(headerContentType, "application/vnd.debian.binary-package")
	ServeArtifactRequest(w, r, result)
}

// handleMetadata serves repository metadata files through the metadata cache,
// so they keep resolving while the upstream archive is unreachable.
// Index files the cached InRelease or Release lists follow that listing (see
// proxyListedIndex), and Release.gpg follows Release (see
// proxyReleaseSignature).
func (h *DebianHandler) handleMetadata(
	w http.ResponseWriter,
	r *http.Request,
	repository, upstreamURL, path string,
) {
	cacheKey := h.metadataCacheKeyFor(repository, upstreamURL, path)
	fileURL := fmt.Sprintf("%s/%s", upstreamURL, path)
	switch pathpkg.Base(path) {
	case "InRelease", "Release":
		h.proxy.ProxyCached(w, r, fileURL, "debian", cacheKey, "*/*")
		return
	case "Release.gpg":
		releaseKey := h.metadataCacheKeyFor(repository, upstreamURL, strings.TrimSuffix(path, ".gpg"))
		h.proxy.proxyReleaseSignature(w, r, fileURL, "debian", cacheKey, releaseKey)
		return
	}
	release, want := h.releaseListing(r, repository, upstreamURL, path)
	h.proxy.proxyListedIndex(w, r, fileURL, "debian", cacheKey, release, want)
}

// releaseListing finds the cached release file of the suite path belongs
// to and the sha256 it lists for path, nearest directory first, skipping
// release files that list nothing for path (such as the legacy
// per-component Release). Where both InRelease and Release list it, the one
// fetched last wins: apt reads InRelease and debootstrap Release, and a
// client asking for the index has most likely just fetched one of them.
func (h *DebianHandler) releaseListing(r *http.Request, repository, upstreamURL, path string) (*cachedRelease, string) {
	for dir := pathpkg.Dir(path); strings.HasPrefix(dir, "dists/"); dir = pathpkg.Dir(dir) {
		var found *cachedRelease
		var want string
		for _, name := range []string{"InRelease", "Release"} {
			release := h.proxy.readCachedRelease(r.Context(), "debian", h.metadataCacheKeyFor(repository, upstreamURL, dir+"/"+name))
			if release == nil {
				continue
			}
			sum := DebianReleaseSHA256(release.body, strings.TrimPrefix(path, dir+"/"))
			if sum != "" && (found == nil || release.fetchedAt.After(found.fetchedAt)) {
				found, want = release, sum
			}
		}
		if found != nil {
			return found, want
		}
	}
	return nil, ""
}

// DebianUpstreamURL returns the upstream.debian archive, the default one when
// none is configured.
func DebianUpstreamURL(configured string) string {
	if configured == "" {
		configured = debianUpstream
	}
	return strings.TrimSuffix(configured, "/")
}

// artifactCacheFilename names a package in the cache by its repository and
// its path in it, since the same file name can hold different bytes in
// different archives, and in different directories of one archive: Docker's
// repository has a pool under each suite.
func (h *DebianHandler) artifactCacheFilename(repository, path string) string {
	return DebianCacheFilename(repository, path)
}

// DebianCacheFilename is the name the Debian handler caches the package at
// path in the upstream.debian_repositories archive repository under, or in
// the upstream.debian archive when repository is empty.
func DebianCacheFilename(repository, path string) string {
	if repository == "" {
		return path
	}
	return repository + "/" + path
}

// legacyArtifactCacheFilename is the name packages were cached under before
// they were keyed by path: the file name, scoped by repository for a named
// one. It is still read for the URL an entry was fetched from.
func (h *DebianHandler) legacyArtifactCacheFilename(repository, filename string) string {
	if repository == "" {
		return filename
	}
	return repository + "/" + filename
}

// metadataCacheKeyFor returns the metadata cache key for a request. The main
// archive hashes its upstream URL and the path; a named repository hashes its
// identity as APKHandler.metadataCacheKey does.
func (h *DebianHandler) metadataCacheKeyFor(repository, upstreamURL, path string) string {
	if repository == "" {
		return hashedCacheKey(upstreamURL, path)
	}
	identity := repository + "\x00" + upstreamURL + "\x00" + path
	digest := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(digest[:])
}

// proxyFile proxies any file directly without caching.
func (h *DebianHandler) proxyFile(w http.ResponseWriter, r *http.Request, upstreamURL, path string) {
	h.proxy.ProxyFile(w, r, fmt.Sprintf("%s/%s", upstreamURL, path))
}

// debPackagePattern matches .deb filenames to extract name, version, and arch.
// Format: {name}_{version}_{arch}.deb
var debPackagePattern = regexp.MustCompile(`^(.+)_([^_]+)_([^_]+)\.deb$`)

// parsePoolPath extracts package info from a pool path.
// Example: pool/main/n/nginx/nginx_1.18.0-6_amd64.deb
func (h *DebianHandler) parsePoolPath(path string) (name, version, arch string) {
	filename := path[strings.LastIndex(path, "/")+1:]

	// Parse the filename
	matches := debPackagePattern.FindStringSubmatch(filename)
	if len(matches) != debMatchCount {
		return "", "", ""
	}

	return matches[1], matches[2], matches[3]
}
