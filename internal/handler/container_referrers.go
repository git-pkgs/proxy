package handler

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

const (
	containerReferrersCacheEcosystem = "oci-referrers"
	containerReferrersMediaType      = "application/vnd.oci.image.index.v1+json"
	referrersMatchCount              = 3 // full match + name + digest
)

var (
	// referrersPathPattern matches referrers paths: {name}/referrers/{digest}
	referrersPathPattern   = regexp.MustCompile(`^(.+)/referrers/([^/]+)$`)
	referrersDigestPattern = regexp.MustCompile(`^(sha256:[a-f0-9]{64}|sha512:[a-f0-9]{128})$`)
)

// parseReferrersPath extracts repository name and subject digest from a
// referrers path.
func (h *ContainerHandler) parseReferrersPath(path string) (name, digest string) {
	matches := referrersPathPattern.FindStringSubmatch(path)
	if len(matches) != referrersMatchCount {
		return "", ""
	}
	return matches[1], matches[2]
}

// handleReferrers serves the OCI 1.1 referrers API.
// Path format: {name}/referrers/{digest}
func (h *ContainerHandler) handleReferrers(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	name, digest := h.parseReferrersPath(path)
	if name == "" || !referrersDigestPattern.MatchString(digest) {
		h.containerError(w, http.StatusBadRequest, "DIGEST_INVALID", "invalid referrers digest")
		return
	}

	registryURL, upstreamName, _, ok := h.registryForRequest(r, name)
	if !ok {
		h.containerError(w, http.StatusNotFound, "NAME_UNKNOWN", "unknown upstream registry")
		return
	}

	h.proxy.Logger.Debug("container referrers request", "name", upstreamName, "digest", digest)
	h.serveReferrers(w, r, registryURL, upstreamName, digest)
}

func (h *ContainerHandler) serveReferrers(w http.ResponseWriter, r *http.Request, registryURL, name, digest string) {
	// artifactType is never forwarded, so the upstream returns the full index
	// and one row serves every filter. Without OCI-Filters-Applied in the
	// response, clients filter the index themselves, as the spec requires.
	// ns only picks the registry, so it is neither forwarded nor part of the
	// cache identity.
	query := r.URL.Query()
	query.Del("artifactType")
	query.Del(namespaceQueryParam)
	// Same identity shape as manifests (registry, name, reference, variant);
	// the oci-referrers ecosystem keeps the rows apart.
	cacheKey := h.containerManifestCacheKey(registryURL, name, digest, query.Encode())
	upstreamURL := fmt.Sprintf("%s/v2/%s/referrers/%s", registryURL, name, digest)
	if encoded := query.Encode(); encoded != "" {
		upstreamURL += "?" + encoded
	}
	listing := containerListing{
		ecosystem: containerReferrersCacheEcosystem, key: cacheKey, url: upstreamURL, accept: containerReferrersMediaType,
		load: h.loadContainerReferrers, store: h.storeContainerReferrers,
	}
	res := h.getListing(r.Context(), listing)
	switch {
	case res.relay != nil:
		defer func() { _ = res.relay.Body.Close() }()
		h.proxy.relayResponse(w, r, res.relay, copyContainerReferrersHeaders)
	case res.err != nil:
		h.serveStaleReferrersOrError(w, r, registryURL, res.doc, res.err)
	default:
		h.writeContainerReferrers(w, r, registryURL, res.doc, false)
	}
}

// serveStaleReferrersOrError serves a cached index when the upstream cannot
// answer. Without one it returns 502 rather than 404, so clients do not take
// a failed fetch as a registry without the referrers API.
func (h *ContainerHandler) serveStaleReferrersOrError(w http.ResponseWriter, r *http.Request, registryURL string, cached *cachedContainerTags, err error) {
	if cached != nil {
		h.proxy.Logger.Warn("upstream referrers fetch failed, serving stale cache", "error", err)
		h.writeContainerReferrers(w, r, registryURL, cached, true)
		return
	}
	if writeUpstreamHeld(w, err) {
		return
	}
	h.proxy.Logger.Error("failed to fetch container referrers", "error", err)
	h.containerError(w, http.StatusBadGateway, "INTERNAL_ERROR", "failed to fetch from upstream")
}

// copyContainerReferrersHeaders also keeps Retry-After, since uncached 429
// and 5xx answers are relayed here instead of turning into a 502.
func copyContainerReferrersHeaders(destination, source http.Header) {
	copyContainerTagsHeaders(destination, source)
	if value := source.Get("Retry-After"); value != "" {
		destination.Set("Retry-After", value)
	}
}

func (h *ContainerHandler) loadContainerReferrers(ctx context.Context, cacheKey string) (*cachedContainerTags, error) {
	entry, body, err := h.loadContainerMetadata(ctx, containerReferrersCacheEcosystem, cacheKey)
	if err != nil || entry == nil {
		return nil, err
	}
	referrers := &cachedContainerTags{
		body:        body,
		contentType: cmp.Or(entry.ContentType.String, containerReferrersMediaType),
		etag:        entry.ETag.String,
		link:        entry.Link.String,
		size:        int64(len(body)),
		fetchedAt:   entry.FetchedAt.Time,
	}
	if entry.Size.Valid {
		referrers.size = entry.Size.Int64
	}
	return referrers, nil
}

func (h *ContainerHandler) storeContainerReferrers(ctx context.Context, cacheKey string, referrers *cachedContainerTags) error {
	size, err := h.storeContainerMetadata(ctx, containerReferrersCacheEcosystem, cacheKey, referrers.body,
		referrers.etag, referrers.link, referrers.contentType, "", time.Time{}, referrers.fetchedAt)
	if err != nil {
		return fmt.Errorf("storing referrers: %w", err)
	}
	referrers.size = size
	return nil
}

func (h *ContainerHandler) writeContainerReferrers(w http.ResponseWriter, r *http.Request, registryURL string, referrers *cachedContainerTags, stale bool) {
	w.Header().Set(headerContentType, referrers.contentType)
	w.Header().Set(headerContentLength, strconv.FormatInt(referrers.size, 10))
	if referrers.etag != "" {
		w.Header().Set(headerETag, referrers.etag)
	}
	if link := h.rewriteContainerTagsLink(referrers.link, registryURL, r.URL.Path, r.URL.Query().Get(namespaceQueryParam)); link != "" {
		w.Header().Set("Link", link)
	}
	if stale {
		w.Header().Set("Warning", containerStaleWarning)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(referrers.body)
}
