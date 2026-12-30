package handler

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/metadata/cargo"
	"github.com/git-pkgs/proxy/internal/retention"
)

const (
	cargoUpstream     = "https://index.crates.io"
	cargoDownloadBase = "https://static.crates.io/crates"
)

// Crates are stored under pkg:cargo/{name}, with the name cargo puts in the
// download URL, which is the name as published. purl keeps cargo names as
// they are, so package rules use the default key mapping and have to match
// that name exactly.
func init() {
	retention.Default.Register(retention.Spec{
		Key:              "cargo",
		CanonicalPackage: retention.DefaultCanonical("cargo"),
		CompareVersions:  retention.VersionOrder("cargo"),
	})
}

// CargoHandler handles cargo registry protocol requests.
type CargoHandler struct {
	proxy       *Proxy
	indexURL    string
	downloadURL string
	proxyURL    string
	scope       repositoryScope
}

// NewCargoHandler creates a new cargo protocol handler.
func NewCargoHandler(proxy *Proxy, proxyURL, indexURL, downloadURL string) *CargoHandler {
	if strings.TrimSpace(indexURL) == "" {
		indexURL = cargoUpstream
	}
	if strings.TrimSpace(downloadURL) == "" {
		downloadURL = cargoDownloadBase
	}

	return &CargoHandler{
		proxy:       proxy,
		indexURL:    strings.TrimSuffix(indexURL, "/"),
		downloadURL: strings.TrimSuffix(downloadURL, "/"),
		proxyURL:    strings.TrimSuffix(proxyURL, "/"),
	}
}

// ForRepository serves the handler's upstreams as the named repository name.
func (h *CargoHandler) ForRepository(name string) *CargoHandler {
	h.scope = newRepositoryScope(name, "cargo", h.indexURL, h.downloadURL)
	return h
}

// Routes returns the HTTP handler for cargo requests.
// Mount this at /cargo on your router.
func (h *CargoHandler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Config endpoint
	mux.HandleFunc("GET /config.json", h.handleConfig)

	// Sparse index endpoints
	// Crate names 1-2 chars: /1/{name} or /2/{name}
	// Crate names 3 chars: /3/{first_char}/{name}
	// Crate names 4+ chars: /{first_two}/{second_two}/{name}
	mux.HandleFunc("GET /1/{name}", h.handleIndex)
	mux.HandleFunc("GET /2/{name}", h.handleIndex)
	mux.HandleFunc("GET /3/{a}/{name}", h.handleIndex)
	mux.HandleFunc("GET /{a}/{b}/{name}", h.handleIndex)

	// Download endpoint
	mux.HandleFunc("GET /crates/{name}/{version}/download", h.handleDownload)

	return mux
}

// CargoConfig is the registry configuration returned by config.json.
type CargoConfig struct {
	DL  string `json:"dl"`
	API string `json:"api,omitempty"`
}

// handleConfig returns the registry configuration.
func (h *CargoHandler) handleConfig(w http.ResponseWriter, r *http.Request) {
	config := CargoConfig{
		DL: cargo.DownloadTemplate(h.proxyURL),
	}

	w.Header().Set(headerContentType, "application/json")
	_ = json.NewEncoder(w).Encode(config)
}

// handleIndex proxies the crate index from upstream.
func (h *CargoHandler) handleIndex(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !pathSegments(name) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	h.proxy.Logger.Debug("cargo index request", "crate", name)

	indexPath := h.buildIndexPath(name)
	upstreamURL := fmt.Sprintf("%s/%s", h.indexURL, indexPath)

	body, contentType, err := h.proxy.FetchOrCacheMetadata(r.Context(), "cargo", h.indexKey(name), upstreamURL, "text/plain")
	if err != nil {
		if errors.Is(err, ErrUpstreamNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if h.proxy.writeUpstreamRefusal(w, err) {
			return
		}
		h.proxy.Logger.Error("failed to fetch upstream index", "error", err)
		http.Error(w, "failed to fetch from upstream", http.StatusBadGateway)
		return
	}

	if contentType == "" {
		contentType = "text/plain; charset=utf-8"
	}

	w.Header().Set(headerContentType, contentType)
	w.WriteHeader(http.StatusOK)
	h.applyCooldownFiltering(w, body)
}

// applyCooldownFiltering writes the index body with the versions the
// denylist names and those cooldown holds back left out (cargo.Filter).
func (h *CargoHandler) applyCooldownFiltering(downstreamResponse http.ResponseWriter, body []byte) {
	out, err := cargo.Filter(body, h.filterOptions())
	_, _ = downstreamResponse.Write(out)
	if err != nil {
		h.proxy.Logger.Error("error reading index response", "error", err)
	}
}

// filterOptions are the policy the index filter applies. The callbacks log
// and record what it holds back.
func (h *CargoHandler) filterOptions() cargo.Options {
	o := cargo.Options{
		EvaluatedAt: time.Now(),
		Exempt:      h.proxy.cooldownExemption("cargo"),
		OnWithheld: func(name, version string, publishedAt time.Time) {
			h.proxy.Logger.Info("cooldown: filtering cargo version",
				"crate", name, "version", version,
				"published", publishedAt.Format(time.RFC3339))
			if h.scope.sharesVersions() {
				h.proxy.recordWithheld("cargo", name, version, publishedAt)
			}
		},
		OnInvalidEntry: func(err error) {
			h.proxy.Logger.Error("failed to parse json entry in index", "error", err)
		},
	}
	if policy := h.proxy.cooldown(); policy != nil {
		o.Cooldown = policy
	}
	if !h.proxy.Denylist.Empty() {
		o.Denied = func(name, version string) bool {
			return h.proxy.versionDenied("cargo", name, version)
		}
	}
	return o
}

// publishTime reads a crate version's pubtime from the sparse index, sharing
// the index cache with handleIndex. Entries published before crates.io
// recorded pubtime have none. A cached index that doesn't list the version
// is fetched again (readListed). seen is called with each index read, and
// with nil for a copy past its TTL.
func (h *CargoHandler) publishTime(r *http.Request, name, version string, seen func(index []byte)) (time.Time, bool, error) {
	upstreamURL := fmt.Sprintf("%s/%s", h.indexURL, h.buildIndexPath(name))
	listed, err := readListed(r.Context(), h.proxy, "cargo", h.indexKey(name), upstreamURL, "text/plain", "",
		func(res metadataResult) (listedTime, bool, error) {
			if res.stale || res.refreshing {
				seen(nil)
			} else {
				seen(res.body)
			}
			published, ok, listed, err := cargo.PublishTime(res.body, version)
			return listedTime{published, ok}, listed, err
		})
	return listed.published, listed.ok, err
}

// declaredDigest returns the SHA-256 the index lists for a crate, as a digest
// for ArtifactRequest. An empty one leaves the crate unchecked: the index
// doesn't list a usable one, or couldn't be read, or the metadata cache served
// a copy past its TTL, which another upstream may have sent.
// A cached crate is checked only against an index the metadata cache holds
// within its TTL.
func (h *CargoHandler) declaredDigest(r *http.Request, name, version, cacheFilename string) string {
	key := h.indexKey(name)
	if _, hit := h.proxy.cachedMetadataState(r.Context(), "cargo", key, nil); hit != nil {
		return cargoDigest(hit.body, version)
	}
	if cached, err := h.proxy.HasCachedArtifact(r.Context(), "cargo", name, version, cacheFilename); err != nil || cached {
		return ""
	}
	upstreamURL := fmt.Sprintf("%s/%s", h.indexURL, h.buildIndexPath(name))
	res := h.proxy.fetchMetadataDocument(r.Context(), "cargo", key, upstreamURL, "text/plain", nil)
	if res.err != nil || res.stale || res.refreshing {
		if err := cmp.Or(res.err, res.upstreamErr); err != nil && !errors.Is(err, ErrUpstreamNotFound) {
			h.proxy.Logger.Warn("cargo: could not read the index, serving the crate unchecked",
				"crate", name, "version", version, "error", err)
		}
		return ""
	}
	return cargoDigest(res.body, version)
}

// cargoDigest returns the SHA-256 an index lists for a version as a digest,
// or "" without one.
func cargoDigest(index []byte, version string) string {
	if sum := cargo.SHA256(index, version); sum != "" {
		return "sha256:" + sum
	}
	return ""
}

// indexKey is the metadata cache key of a crate's index. cargo asks for the
// index by the lowercased name, and for the crate by the name as published.
func (h *CargoHandler) indexKey(name string) string {
	return h.scope.key(strings.ToLower(name))
}

// buildIndexPath builds the sparse index path for a crate name.
func (h *CargoHandler) buildIndexPath(name string) string {
	return cargo.IndexPath(name)
}

// handleDownload serves a crate file, fetching and caching from upstream if needed.
func (h *CargoHandler) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	version := r.PathValue("version")

	if !pathSegments(name, version) {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	filename := fmt.Sprintf("%s-%s.crate", name, version)
	cacheFilename := h.scope.filename(filename)
	storedName := name
	if !h.scope.sharesVersions() {
		storedName = ""
	}

	h.proxy.Logger.Debug("cargo download request",
		"crate", name, "version", version, "filename", filename)

	var declared string
	var read bool
	if h.proxy.withholdInCooldown(w, r, downloadVersion{
		ecosystem: "cargo", policyName: name, storedName: storedName, version: version, cacheName: name, filename: cacheFilename,
		lookup: func() (time.Time, bool, bool, error) {
			published, ok, err := h.publishTime(r, name, version, func(index []byte) {
				declared, read = cargoDigest(index, version), true
			})
			return published, ok, false, err
		},
	}) {
		return
	}
	if !read {
		declared = h.declaredDigest(r, name, version, cacheFilename)
	}

	downloadURL := fmt.Sprintf(
		"%s/%s/%s",
		h.downloadURL,
		url.PathEscape(name),
		url.PathEscape(filename),
	)
	result, err := h.proxy.StreamAcquire(r.Context(), ArtifactRequest{
		Ecosystem: "cargo", Name: name, Version: version, Filename: cacheFilename, DownloadURL: downloadURL,
		Digest: declared,
	})
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to fetch crate")
		return
	}

	ServeArtifactRequest(w, r, result)
}
