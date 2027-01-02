package handler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"time"

	"github.com/git-pkgs/proxy/internal/metrics"
	"github.com/git-pkgs/proxy/internal/records"
)

// A metadata document can be rewritten from storage instead of from memory:
// storedMetadata streams it from upstream into storage, and the
// rewrite reads it back as often as it needs. Nothing holds the whole
// document, so its size is not limited by metadata_max_size or by memory.

// errMetadataNotStored is returned when metadata is not cached in storage, so
// a document has to be read into memory.
var errMetadataNotStored = errors.New("metadata is not cached in storage")

// errStoredMetadataChanged is returned when a stored document no longer has
// the digest its cache row records: a fetch replaced it while it was read.
var errStoredMetadataChanged = errors.New("stored metadata changed while it was read")

// storedMetadata streams a document into storage and returns its cache row.
// A failed refresh can serve a stale row. A validator checks a fetched
// document before it replaces the stored copy. If gone matches the stored
// digest, fetch a fresh copy even within its TTL.
//
// acceptEncoding is sent to upstream as for fetchUpstreamMetadata. With it
// set, the document is stored as upstream sent it, with its
// Content-Encoding, to be relayed rather than read; with it empty, Go
// decompresses it and it is stored uncompressed.
//
// maxSize caps the document: one over it isn't stored, and a stale row is
// served instead. 0 stands for metadata_stream_max_size.
func (p *Proxy) storedMetadata(ctx context.Context, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding string, validate func(io.Reader) error, gone string, maxSize int64) metadataResult {
	if !p.CacheMetadata || p.DB == nil || p.Storage == nil || p.MetadataTTL <= 0 {
		return metadataResult{err: errMetadataNotStored}
	}
	if containsPathTraversal(cacheKey) {
		return metadataResult{err: fmt.Errorf("invalid cache key: %q", cacheKey)}
	}
	entry, fresh := p.storedMetadataEntryState(ctx, ecosystem, cacheKey, acceptEncoding, gone)
	if fresh {
		metrics.RecordMetadataCacheHit(ecosystem, metadataHitBytes(entry))
		p.recordMetadataRead(entry)
		return metadataResult{entry: entry, fromCache: true}
	}
	key := storedMetadataKey(ecosystem, cacheKey, upstreamURL, accept, acceptEncoding)
	miss := func(ctx context.Context) metadataResult {
		return p.storedMetadataMiss(ctx, key, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding, validate, gone, maxSize, nil)
	}
	// A copy the caller named as gone is not usable, so it waits.
	if usableStoredMetadataFor(entry, acceptEncoding) && p.servesWhileRefreshing(ecosystem, entry) {
		if res, ok := p.storedWhileRefreshing(ctx, ecosystem, key, entry, miss); ok {
			return res
		}
	}
	p.recordMetadataCacheMiss(ecosystem)
	return miss(ctx)
}

func storedMetadataKey(ecosystem, cacheKey, upstreamURL, accept, acceptEncoding string) string {
	return metadataCoalesceKey(ecosystem, cacheKey, upstreamURL, accept, acceptEncoding, false) + "\x00stored"
}

// storedMetadataMiss fetches a document storedMetadata found no fresh copy
// of, sharing the fetch among concurrent callers with the same key. A forced
// refresh waits for the cached row to change, including a 304 that only
// advances fetched_at.
func (p *Proxy) storedMetadataMiss(ctx context.Context, key, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding string, validate func(io.Reader) error, gone string, maxSize int64, revalidate *records.MetadataEntry) metadataResult {
	state := func(ctx context.Context) (*records.MetadataEntry, bool) {
		entry, fresh := p.storedMetadataEntryState(ctx, ecosystem, cacheKey, acceptEncoding, gone)
		if fresh && revalidate != nil && entry.ContentDigest == revalidate.ContentDigest && entry.FetchedAt.Equal(revalidate.FetchedAt) {
			return entry, false
		}
		return entry, fresh
	}
	res, _ := p.coalesceMetadata(ctx, key, func(fetchCtx context.Context) metadataResult {
		entry, fresh := state(fetchCtx)
		if fresh {
			return metadataResult{entry: entry}
		}
		release, outcome, err := p.awaitFetchLease(fetchCtx, metrics.CacheKindMetadata, key, func() bool {
			entry, fresh = state(fetchCtx)
			return fresh
		})
		if err != nil {
			return metadataResult{err: err}
		}
		switch outcome {
		case leaseStored:
			return metadataResult{entry: entry}
		case leaseFailed:
			// Serve the stored copy, as the holder did, rather than trying
			// the failing upstream again.
			p.reloadUpstreamHolds()
			if usableStoredMetadataFor(entry, acceptEncoding) {
				return p.staleStoredMetadata(ecosystem, cacheKey, acceptEncoding, entry, errFetchFailedElsewhere)
			}
		case leaseFetch:
		}
		res := metadataResult{err: errSharedFetchAbandoned}
		defer func() { release(res.err != nil || res.stale) }()
		res = p.fetchStoredMetadata(fetchCtx, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding, validate, maxSize, entry)
		return res
	})
	return res
}

// storedMetadataEntryState reads the cache row of a document and reports
// whether it is within its TTL and usable by storedMetadata. A row
// with the digest gone is returned as nil.
func (p *Proxy) storedMetadataEntryState(ctx context.Context, ecosystem, cacheKey, acceptEncoding, gone string) (*records.MetadataEntry, bool) {
	entry, _ := p.DB.GetMetadataCache(ecosystem, cacheKey)
	entry = p.migrateLegacyMetadataEntry(ctx, ecosystem, cacheKey, entry)
	if gone != "" && entry != nil && entry.ContentDigest == gone {
		return nil, false
	}
	fresh := usableStoredMetadataFor(entry, acceptEncoding) && !entry.FetchedAt.IsZero() && time.Since(entry.FetchedAt) < p.MetadataTTL
	return entry, fresh
}

// usableStoredMetadata reports whether entry describes a document stored
// uncompressed with its digest, which a rewrite can read back and check.
func usableStoredMetadata(entry *records.MetadataEntry) bool {
	return usableStoredMetadataFor(entry, "")
}

// usableStoredMetadataFor is usableStoredMetadata for a document fetched
// with acceptEncoding: one fetched with it set is relayed as stored, so any
// Content-Encoding will do.
func usableStoredMetadataFor(entry *records.MetadataEntry, acceptEncoding string) bool {
	return entry != nil && entry.ContentDigest != "" && (acceptEncoding != "" || entry.ContentEncoding == "")
}

// fetchStoredMetadata fetches a document from upstream into storage,
// revalidating entry when there is one, and falls back to entry when
// upstream fails or validate rejects what it sent. A failure to store is
// returned as it is, for the caller to read the document into memory.
func (p *Proxy) fetchStoredMetadata(ctx context.Context, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding string, validate func(io.Reader) error, maxSize int64, entry *records.MetadataEntry) metadataResult {
	revalidate := entry
	if !usableStoredMetadataFor(entry, acceptEncoding) {
		revalidate = nil
	}
	stored, err := p.storeUpstreamMetadata(ctx, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding, validate, maxSize, revalidate)
	if errors.Is(err, errStale304) {
		stored, err = p.storeUpstreamMetadata(ctx, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding, validate, maxSize, nil)
	}
	if err == nil {
		return metadataResult{entry: stored}
	}
	// As in fetchMetadataFromUpstream, any upstream failure, a 404 included,
	// falls back to the stored copy.
	if !usableStoredMetadataFor(entry, acceptEncoding) || errors.Is(err, errMetadataNotStored) {
		return metadataResult{err: err}
	}
	return p.staleStoredMetadata(ecosystem, cacheKey, acceptEncoding, entry, err)
}

// staleStoredMetadata falls back to the stored document entry describes after
// the upstream fetch failed with err.
func (p *Proxy) staleStoredMetadata(ecosystem, cacheKey, acceptEncoding string, entry *records.MetadataEntry, err error) metadataResult {
	p.Logger.Warn("upstream metadata fetch failed, serving cached copy",
		"ecosystem", ecosystem, "key", cacheKey, "error", err)
	entry = p.currentMetadataEntry(ecosystem, cacheKey, entry)
	if !usableStoredMetadataFor(entry, acceptEncoding) {
		return metadataResult{err: fmt.Errorf("upstream failed and no usable cached metadata: %w", err)}
	}
	return metadataResult{entry: entry, stale: true, upstreamErr: err}
}

// storeUpstreamMetadata fetches a document and streams it into storage, and
// returns its new cache row. On a 304 for entry it only moves the row's
// fetched_at on; errStale304 means the stored copy is gone or the row was
// replaced meanwhile, and the caller should fetch without validators.
//
// With validate, the document is staged under a path of its own and checked
// there first, so one validate rejects never replaces the stored copy.
func (p *Proxy) storeUpstreamMetadata(ctx context.Context, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding string, validate func(io.Reader) error, maxSize int64, entry *records.MetadataEntry) (*records.MetadataEntry, error) {
	resp, err := p.requestUpstreamMetadata(ctx, upstreamURL, entry, accept, acceptEncoding)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified && entry != nil {
		if !p.storedCopyConfirmed(ctx, entry, acceptEncoding != "") {
			return nil, errStale304
		}
		confirmed, err := p.DB.ConfirmMetadataCache(ecosystem, cacheKey, entry.ContentDigest, upstreamURL, time.Now())
		if err != nil || confirmed == nil {
			return nil, errStale304
		}
		return confirmed, nil
	}
	if err := upstreamMetadataStatus(resp); err != nil {
		return nil, err
	}

	meta := &upstreamMetadata{
		contentType: resp.Header.Get(headerContentType),
		etag:        resp.Header.Get(headerETag),
		url:         upstreamURL,
	}
	if acceptEncoding != "" {
		// Go leaves the body as upstream encoded it.
		meta.contentEncoding = resp.Header.Get(headerContentEncoding)
	}
	if meta.contentType == "" {
		meta.contentType = contentTypeJSON
	}
	if lm := resp.Header.Get(headerLastModified); lm != "" {
		meta.lastModified, _ = http.ParseTime(lm)
	}
	limit := maxSize
	if limit <= 0 {
		limit = p.MetadataStreamMaxSize
	}
	if limit <= 0 {
		limit = defaultMetadataStreamMaxSize
	}
	// Without acceptEncoding, Go decompresses the body, so it is stored
	// uncompressed.
	var body io.Reader = &limitedBody{r: upstreamBodyReader{resp.Body}, left: limit}
	if validate != nil {
		staged, err := p.stageMetadata(ctx, ecosystem, cacheKey, body, validate)
		if err != nil {
			return nil, err
		}
		defer func() { _ = staged.Close() }()
		body = staged
	}
	if _, err := p.storeMetadataBlob(ctx, ecosystem, cacheKey, metadataStoragePath(ecosystem, cacheKey), body, meta); err != nil {
		return nil, notStored("", err)
	}
	stored, err := p.DB.GetMetadataCache(ecosystem, cacheKey)
	if err != nil || !usableStoredMetadataFor(stored, acceptEncoding) {
		return nil, fmt.Errorf("reading the stored metadata row: %w", errors.Join(err, errMetadataNotStored))
	}
	return stored, nil
}

// storedCopyConfirmed reports whether the stored copy entry describes is
// there to serve after upstream confirmed it with 304. A document that is
// relayed is checked against entry's digest first, by streaming it rather
// than reading it into memory, since another instance may have replaced it
// and it is sent before a mismatch could show. One that is rewritten is
// checked as the rewrite reads it (see openStoredMetadata).
func (p *Proxy) storedCopyConfirmed(ctx context.Context, entry *records.MetadataEntry, relayed bool) bool {
	if !relayed {
		ok, err := p.Storage.Exists(ctx, entry.StoragePath)
		return err == nil && ok
	}
	return readStored(func() (io.ReadCloser, error) { return p.openStoredMetadata(ctx, entry) }, func(r io.Reader) error {
		_, err := io.Copy(io.Discard, r)
		return err
	}) == nil
}

// stageMetadata stores body under a staging path of its own, checks it with
// validate, and returns it opened for reading, to be stored in place of the
// cached copy. The staged copy is deleted when the reader is closed. A
// failure to store it is returned as errMetadataNotStored.
func (p *Proxy) stageMetadata(ctx context.Context, ecosystem, cacheKey string, body io.Reader, validate func(io.Reader) error) (io.ReadCloser, error) {
	path := metadataStoragePath(ecosystem, cacheKey) + ".staged-" + rand.Text()
	discard := func() {
		if err := p.Storage.Delete(context.WithoutCancel(ctx), path); err != nil {
			p.Logger.Warn("failed to delete staged metadata", "ecosystem", ecosystem, "key", cacheKey, "error", err)
		}
	}
	if _, _, err := p.Storage.Store(ctx, path, body); err != nil {
		discard()
		return nil, notStored("staging: ", err)
	}
	if err := readStored(func() (io.ReadCloser, error) { return p.Storage.Open(ctx, path) }, validate); err != nil {
		discard()
		return nil, err
	}
	staged, err := p.Storage.Open(ctx, path)
	if err != nil {
		discard()
		return nil, fmt.Errorf("%w: reading staged copy: %w", errMetadataNotStored, err)
	}
	return &stagedReader{ReadCloser: staged, discard: discard}, nil
}

// limitedBody fails with ErrMetadataTooLarge, as an upstream failure, once
// r has sent more than left bytes.
type limitedBody struct {
	r    io.Reader
	left int64
}

func (l *limitedBody) Read(b []byte) (int, error) {
	n, err := l.r.Read(b)
	if l.left -= int64(n); l.left < 0 {
		return 0, &upstreamBodyError{ErrMetadataTooLarge}
	}
	return n, err
}

// notStored returns a failure to store a document as errMetadataNotStored,
// unless reading it from upstream failed.
func notStored(what string, err error) error {
	if body := (*upstreamBodyError)(nil); errors.As(err, &body) {
		return body
	}
	return fmt.Errorf("%w: %s%w", errMetadataNotStored, what, err)
}

// stagedReader deletes the staged copy it reads when closed.
type stagedReader struct {
	io.ReadCloser
	discard func()
}

func (s *stagedReader) Close() error {
	err := s.ReadCloser.Close()
	s.discard()
	return err
}

// openStoredMetadata opens the document entry describes. Reading it to the
// end fails with errStoredMetadataChanged when its bytes don't have the
// digest entry records.
func (p *Proxy) openStoredMetadata(ctx context.Context, entry *records.MetadataEntry) (io.ReadCloser, error) {
	r, err := p.Storage.Open(ctx, entry.StoragePath)
	if err != nil {
		return nil, err
	}
	return &digestReader{r: r, h: sha256.New(), want: entry.ContentDigest}, nil
}

// digestReader checks at the end of its reader that what it read has the
// digest want, in the form the metadata cache records it.
type digestReader struct {
	r    io.ReadCloser
	h    hash.Hash
	want string
}

func (d *digestReader) Read(b []byte) (int, error) {
	n, err := d.r.Read(b)
	d.h.Write(b[:n])
	if errors.Is(err, io.EOF) && "sha256:"+hex.EncodeToString(d.h.Sum(nil)) != d.want {
		return n, errStoredMetadataChanged
	}
	return n, err
}

func (d *digestReader) Close() error { return d.r.Close() }
