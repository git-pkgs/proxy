package handler

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/metrics"
)

// The root index can exceed the metadata buffer. Keep its response headers
// with the stored body, including the serial number used by index mirrors.
func (h *PyPIHandler) simpleRootResponse(client *http.Request, target, accept string) (*http.Response, error) {
	ctx := client.Context()
	p := h.proxy
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	if !p.CacheMetadata || p.MetadataTTL <= 0 || p.Storage == nil || p.DB == nil {
		return p.HTTPClient.Do(req)
	}
	key := hashedCacheKey("simple-root", target, accept)
	if cached, _ := h.freshSimpleRoot(ctx, key); cached != nil {
		return cached, nil
	}
	// Only configured upstreams and negotiated root representations have gates.
	gates := &p.sharedProxy().simpleRootFills
	value, _ := gates.LoadOrStore(key, make(chan struct{}, 1))
	gate := value.(chan struct{})
	wait, cancel := context.WithTimeout(ctx, simpleRootFillWait)
	defer cancel()
	select {
	case gate <- struct{}{}:
	case <-wait.Done():
		return h.unsharedSimpleRoot(req)
	}
	return h.fillSimpleRoot(wait, req, key, client.Method == http.MethodHead, func() { <-gate })
}

// A fill is stored at the pace of the client reading it, so a request waits
// this long for one before it asks the registry itself.
var simpleRootFillWait = 5 * time.Second

func (h *PyPIHandler) unsharedSimpleRoot(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	h.proxy.recordMetadataCacheMiss("pypi")
	return h.proxy.HTTPClient.Do(req)
}

func (h *PyPIHandler) freshSimpleRoot(ctx context.Context, key string) (*http.Response, *database.MetadataCacheEntry) {
	entry, _ := h.proxy.DB.GetMetadataCache("pypi", key)
	if entry == nil || !entry.FetchedAt.Valid || time.Since(entry.FetchedAt.Time) >= h.proxy.MetadataTTL {
		return nil, entry
	}
	cached, err := h.openSimpleRoot(ctx, key, entry)
	if err != nil {
		return nil, entry
	}
	h.proxy.recordStreamedMetadataHit("pypi", entry)
	return cached, entry
}

func (h *PyPIHandler) fillSimpleRoot(wait context.Context, req *http.Request, key string, head bool, unlockLocal func()) (*http.Response, error) {
	ctx := req.Context()
	p := h.proxy
	cached, entry := h.freshSimpleRoot(ctx, key)
	if cached != nil {
		unlockLocal()
		return cached, nil
	}

	fresh := func() bool {
		cached, entry = h.freshSimpleRoot(ctx, key)
		return cached != nil
	}
	unlockLease, outcome, err := p.awaitFetchLease(wait, metrics.CacheKindMetadata, key, fresh)
	if err != nil {
		unlockLocal()
		return h.unsharedSimpleRoot(req)
	}
	release := func(failed bool) {
		unlockLease(failed)
		unlockLocal()
	}
	if outcome == leaseStored || (p.fetchLeasesEnabled() && fresh()) {
		release(false)
		return cached, nil
	}
	p.recordMetadataCacheMiss("pypi")
	if entry != nil {
		cached, _ = h.openSimpleRoot(ctx, key, entry)
	}
	resp, stale, err := h.revalidateSimpleRoot(req, key, entry, cached, outcome == leaseFailed)
	if resp == cached || err != nil || resp.StatusCode != http.StatusOK || head || outcome == leaseFailed {
		release(stale || err != nil || (resp != nil && shouldServeStaleManifest(resp.StatusCode)))
		return resp, err
	}
	h.storeSimpleRoot(req, key, resp, release)
	return resp, nil
}

func (h *PyPIHandler) storeSimpleRoot(req *http.Request, key string, resp *http.Response, release func(bool)) {
	limit := h.proxy.MetadataStreamMaxSize
	if limit <= 0 {
		limit = defaultMetadataStreamMaxSize
	}
	if resp.ContentLength > limit || !cacheableSimpleRoot(resp) {
		release(false)
		return
	}
	var headers bytes.Buffer
	if err := resp.Header.Write(&headers); err != nil {
		release(false)
		return
	}
	headers.WriteString("\r\n")
	if headers.Len() > http.DefaultMaxHeaderBytes {
		release(false)
		return
	}
	resp.Body = h.cacheSimpleRoot(req.Context(), key, req.URL.String(), &headers, resp.Body, limit, release)
}

// confirmSimpleRoot records that upstream confirmed the stored root page
// entry describes with 304, and reports whether the row still describes it.
// Confirming the row also marks it served.
func (h *PyPIHandler) confirmSimpleRoot(key string, entry *database.MetadataCacheEntry) bool {
	row, err := h.proxy.DB.ConfirmMetadataCache("pypi", key, entry.ContentDigest.String, "", time.Now())
	if err != nil || row == nil {
		return false
	}
	metrics.RecordMetadataCacheHit("pypi", int(entry.Size.Int64))
	return true
}

// Read validators from the stored headers so existing root entries can be revalidated.
func (h *PyPIHandler) revalidateSimpleRoot(req *http.Request, key string, entry *database.MetadataCacheEntry, cached *http.Response, failedElsewhere bool) (*http.Response, bool, error) {
	p := h.proxy
	ctx := req.Context()
	if cached == nil {
		resp, err := p.HTTPClient.Do(req)
		return resp, false, err
	}
	if etag := cached.Header.Get(headerETag); etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if modified := cached.Header.Get(headerLastModified); modified != "" {
		req.Header.Set("If-Modified-Since", modified)
	}

	var resp *http.Response
	var err error
	if !failedElsewhere {
		resp, err = p.HTTPClient.Do(req)
	}
	stale := failedElsewhere || err != nil || shouldServeStaleManifest(resp.StatusCode)
	confirmed := resp != nil && resp.StatusCode == http.StatusNotModified && unchangedSimpleRootHeaders(cached, resp)
	if (confirmed || stale && allowsStaleSimpleRoot(cached.Header)) && ctx.Err() == nil && p.storedCopyConfirmed(ctx, entry, true) {
		if stale {
			cached.Header.Add("Warning", staleWarning)
			p.recordStreamedMetadataHit("pypi", entry)
		} else {
			confirmed = h.confirmSimpleRoot(key, entry)
		}
		if stale || confirmed {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return cached, stale, nil
		}
	}
	_ = cached.Body.Close()
	if resp != nil && resp.StatusCode == http.StatusNotModified {
		if !cacheableSimpleRoot(resp) {
			h.discardSimpleRoot(key, entry)
		}
		_ = resp.Body.Close()
	}
	if failedElsewhere || (resp != nil && resp.StatusCode == http.StatusNotModified) {
		req.Header.Del("If-None-Match")
		req.Header.Del("If-Modified-Since")
		resp, err = p.HTTPClient.Do(req)
	}
	if resp != nil && supersedesSimpleRoot(resp) {
		h.discardSimpleRoot(key, entry)
	}
	return resp, false, err
}

// The stored headers travel with the body. Fetch a new copy if the 304 changes them.
func unchangedSimpleRootHeaders(cached, confirmation *http.Response) bool {
	if !cacheableSimpleRoot(confirmation) {
		return false
	}
	for _, name := range []string{headerETag, headerLastModified, "X-PyPI-Last-Serial", headerContentType, headerContentEncoding, "Vary", "Cache-Control"} {
		if values := confirmation.Header.Values(name); len(values) > 0 && !slices.Equal(values, cached.Header.Values(name)) {
			return false
		}
	}
	return true
}

func allowsStaleSimpleRoot(headers http.Header) bool {
	for _, directive := range strings.Split(strings.Join(headers.Values("Cache-Control"), ","), ",") {
		name, _, _ := strings.Cut(directive, "=")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "must-revalidate", "proxy-revalidate", "s-maxage":
			return false
		}
	}
	return true
}

func supersedesSimpleRoot(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusOK:
		return !cacheableSimpleRoot(resp)
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	default:
		return false
	}
}

// A denial or a private replacement rules out serving the previous public listing on a later outage.
func (h *PyPIHandler) discardSimpleRoot(key string, entry *database.MetadataCacheEntry) {
	if err := h.proxy.DB.DiscardMetadataCache("pypi", key, entry.StoragePath, entry.ContentDigest.String); err != nil {
		h.proxy.Logger.Warn("failed to discard PyPI root index", "key", key, "error", err)
	}
}

func (h *PyPIHandler) cacheSimpleRoot(ctx context.Context, key, target string, headers io.Reader, upstream io.ReadCloser, limit int64, release func(bool)) io.ReadCloser {
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = r.Close() }()
		data := io.MultiReader(headers, &limitedBody{r: r, left: limit})
		_, err := h.proxy.storeMetadataBlob(ctx, "pypi", key, metadataStoragePath("pypi", key), data, &upstreamMetadata{url: target})
		release(err != nil)
	}()
	return &simpleRootBody{ReadCloser: upstream, cache: w, done: done}
}

type simpleRootBody struct {
	io.ReadCloser
	cache *io.PipeWriter
	done  chan struct{}
}

func (b *simpleRootBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if b.cache != nil {
		if _, writeErr := b.cache.Write(buf[:n]); writeErr != nil {
			_ = b.cache.CloseWithError(writeErr)
			b.cache = nil
		}
	}
	if b.cache != nil && err != nil {
		if errors.Is(err, io.EOF) {
			_ = b.cache.Close()
		} else {
			_ = b.cache.CloseWithError(err)
		}
		b.cache = nil
	}
	return n, err
}

func (b *simpleRootBody) Close() error {
	if b.cache != nil {
		_ = b.cache.CloseWithError(io.ErrUnexpectedEOF)
	}
	err := b.ReadCloser.Close()
	<-b.done
	return err
}

func cacheableSimpleRoot(resp *http.Response) bool {
	control := strings.ToLower(strings.Join(resp.Header.Values("Cache-Control"), ","))
	if strings.Contains(control, "no-store") || strings.Contains(control, "private") || strings.Contains(control, "no-cache") || len(resp.Header.Values("Set-Cookie")) != 0 || len(resp.Trailer) != 0 {
		return false
	}
	for _, vary := range strings.Split(strings.Join(resp.Header.Values("Vary"), ","), ",") {
		switch strings.ToLower(strings.TrimSpace(vary)) {
		case "", "accept", "accept-encoding":
		default:
			return false
		}
	}
	return true
}

func (h *PyPIHandler) openSimpleRoot(ctx context.Context, key string, entry *database.MetadataCacheEntry) (*http.Response, error) {
	body, err := h.proxy.openMetadataEntry(ctx, "pypi", key, entry)
	if err != nil {
		return nil, err
	}
	limit := &io.LimitedReader{R: body, N: http.DefaultMaxHeaderBytes}
	reader := bufio.NewReader(limit)
	headers, err := textproto.NewReader(reader).ReadMIMEHeader()
	if err != nil {
		_ = body.Close()
		return nil, err
	}
	n := int64(http.DefaultMaxHeaderBytes) - limit.N - int64(reader.Buffered())
	if n > entry.Size.Int64 {
		_ = body.Close()
		return nil, errors.New("invalid cached Simple index headers")
	}
	// reader may already hold the beginning of the body.
	limit.N = 0
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header(headers), ContentLength: entry.Size.Int64 - n,
		Body: struct {
			io.Reader
			io.Closer
		}{io.MultiReader(reader, body), body}}, nil
}
