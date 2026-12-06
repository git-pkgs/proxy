package handler

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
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
	entry, _ := p.DB.GetMetadataCache("pypi", key)
	if entry != nil && entry.FetchedAt.Valid && time.Since(entry.FetchedAt.Time) < p.MetadataTTL {
		if resp, err := h.openSimpleRoot(ctx, key, entry); err == nil {
			p.recordMetadataRead(entry)
			return resp, nil
		}
	}
	resp, err := p.HTTPClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK || client.Method == http.MethodHead || !cacheableSimpleRoot(resp) {
		return resp, err
	}
	limit := p.MetadataStreamMaxSize
	if limit <= 0 {
		limit = defaultMetadataStreamMaxSize
	}
	if resp.ContentLength > limit {
		return resp, nil
	}
	var headers bytes.Buffer
	if err := resp.Header.Write(&headers); err != nil {
		return resp, nil
	}
	headers.WriteString("\r\n")
	if headers.Len() > http.DefaultMaxHeaderBytes {
		return resp, nil
	}
	resp.Body = h.cacheSimpleRoot(ctx, key, target, &headers, resp.Body, limit)
	return resp, nil
}

func (h *PyPIHandler) cacheSimpleRoot(ctx context.Context, key, target string, headers io.Reader, upstream io.ReadCloser, limit int64) io.ReadCloser {
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = r.Close() }()
		data := io.MultiReader(headers, &limitedBody{r: r, left: limit})
		_, _ = h.proxy.storeMetadataBlob(ctx, "pypi", key, metadataStoragePath("pypi", key), data, &upstreamMetadata{url: target})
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
