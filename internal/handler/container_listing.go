package handler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type containerListing struct {
	ecosystem, key, url, accept string
	load                        func(context.Context, string) (*cachedContainerTags, error)
	store                       func(context.Context, string, *cachedContainerTags) error
}

type listingResult struct {
	doc   *cachedContainerTags
	relay *capturedResponse
	err   error
}

func (h *ContainerHandler) getListing(ctx context.Context, listing containerListing) listingResult {
	results := h.manifestFlight.DoChan(listing.ecosystem+"\x00"+listing.key, func() (any, error) {
		if h.proxy.acquireMetadataDetachSlot() {
			defer h.proxy.releaseMetadataDetachSlot()
			return h.fetchListing(context.WithoutCancel(ctx), listing), nil
		}
		return h.fetchListing(ctx, listing), nil
	})
	select {
	case <-ctx.Done():
		return listingResult{err: ctx.Err()}
	case result := <-results:
		return result.Val.(listingResult)
	}
}

func (h *ContainerHandler) fetchListing(ctx context.Context, listing containerListing) listingResult {
	cached, err := listing.load(ctx, listing.key)
	if err != nil {
		h.proxy.Logger.Warn("failed to load registry listing", "error", err)
	}
	if cached != nil && h.containerTagsFresh(cached) {
		return listingResult{doc: cached}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, listing.url, nil)
	if err != nil {
		return listingResult{doc: cached, err: err}
	}
	req.Header.Set("Accept", listing.accept)
	if cached != nil && cached.etag != "" {
		req.Header.Set("If-None-Match", cached.etag)
	}
	resp, err := h.proxy.HTTPClient.Do(req)
	if err != nil {
		return listingResult{doc: cached, err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	var doc *cachedContainerTags
	switch {
	case resp.StatusCode == http.StatusNotModified && cached != nil:
		doc = cached
	case resp.StatusCode == http.StatusOK:
		body, err := h.proxy.ReadMetadata(resp.Body)
		if err != nil {
			return listingResult{doc: cached, err: err}
		}
		if listing.ecosystem == containerReferrersCacheEcosystem && !json.Valid(body) {
			return listingResult{doc: cached, err: errors.New("upstream referrers response is not JSON")}
		}
		doc = &cachedContainerTags{body: body, size: int64(len(body)), contentType: cmp.Or(resp.Header.Get(headerContentType), listing.accept), etag: resp.Header.Get(headerETag), link: strings.Join(resp.Header.Values("Link"), ", ")}
	case cached != nil && shouldServeStaleManifest(resp.StatusCode):
		return listingResult{doc: cached, err: fmt.Errorf("upstream returned status %d", resp.StatusCode)}
	default:
		return listingResult{relay: h.captureResponse(resp)}
	}
	doc.fetchedAt = time.Now()
	if err := listing.store(ctx, listing.key, doc); err != nil {
		h.proxy.Logger.Warn("failed to cache registry listing", "error", err)
	}
	return listingResult{doc: doc}
}
