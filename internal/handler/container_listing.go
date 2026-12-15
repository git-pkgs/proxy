package handler

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	relay *http.Response
	err   error
}

func (h *ContainerHandler) getListing(ctx context.Context, listing containerListing) listingResult {
	stream := make(chan listingResult)
	// Unlike manifests, listings take no fetch lease: each replica fetches a
	// cold listing once.
	results := h.manifestFlight.DoChan(listing.ecosystem+"\x00"+listing.key, func() (any, error) {
		fetchCtx := ctx
		if h.proxy.acquireMetadataDetachSlot() {
			defer h.proxy.releaseMetadataDetachSlot()
			fetchCtx = context.WithoutCancel(ctx)
		}
		fetchCtx, cancel := context.WithCancel(fetchCtx)
		res := h.fetchListing(fetchCtx, listing)
		if res.relay == nil {
			cancel()
			return res, nil
		}
		if captured := h.captureListingError(res.relay); captured != nil {
			_ = res.relay.Body.Close()
			cancel()
			return captured, nil
		}

		// Only the caller that started the fetch can take its live body.
		stop := context.AfterFunc(ctx, cancel)
		res.relay.Body = &listingStreamBody{ReadCloser: res.relay.Body, finish: func() {
			stop()
			cancel()
		}}
		select {
		case stream <- res:
		case <-ctx.Done():
			_ = res.relay.Body.Close()
		}
		return nil, nil
	})
	select {
	case <-ctx.Done():
		return listingResult{err: ctx.Err()}
	case res := <-stream:
		return res
	case result := <-results:
		switch res := result.Val.(type) {
		case listingResult:
			return res
		case *capturedResponse:
			return listingResult{relay: res.response()}
		default:
			// The original response is streaming to another caller.
			return h.fetchListing(ctx, listing)
		}
	}
}

type listingStreamBody struct {
	io.ReadCloser
	finish func()
}

func (b *listingStreamBody) Close() error {
	b.finish()
	return b.ReadCloser.Close()
}

func (h *ContainerHandler) captureListingError(resp *http.Response) *capturedResponse {
	limit := h.proxy.MetadataMaxSize
	if limit <= 0 {
		limit = defaultMetadataMaxSize
	}
	if resp.ContentLength > limit {
		return nil
	}
	captured := readResponsePrefix(resp, limit)
	if int64(len(captured.body)) <= limit || captured.readErr != nil {
		return captured
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(captured.body), resp.Body), resp.Body}
	return nil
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
	var doc *cachedContainerTags
	switch {
	case resp.StatusCode == http.StatusNotModified && cached != nil:
		_ = resp.Body.Close()
		doc = cached
	case resp.StatusCode == http.StatusOK:
		defer func() { _ = resp.Body.Close() }()
		body, err := h.proxy.ReadMetadata(resp.Body)
		if err != nil {
			return listingResult{doc: cached, err: fmt.Errorf("reading %s: %w", listing.ecosystem, err)}
		}
		if listing.ecosystem == containerReferrersCacheEcosystem && !json.Valid(body) {
			return listingResult{doc: cached, err: errors.New("upstream referrers response is not JSON")}
		}
		doc = &cachedContainerTags{body: body, size: int64(len(body)), contentType: cmp.Or(resp.Header.Get(headerContentType), listing.accept), etag: resp.Header.Get(headerETag), link: strings.Join(resp.Header.Values("Link"), ", ")}
	case cached != nil && shouldServeStaleManifest(resp.StatusCode):
		_ = resp.Body.Close()
		return listingResult{doc: cached, err: fmt.Errorf("upstream returned status %d", resp.StatusCode)}
	default:
		return listingResult{relay: resp}
	}
	doc.fetchedAt = time.Now()
	if err := listing.store(ctx, listing.key, doc); err != nil {
		h.proxy.Logger.Warn("failed to cache registry listing", "error", err)
	}
	return listingResult{doc: doc}
}
