package handler

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/git-pkgs/proxy/internal/records"
	"github.com/git-pkgs/proxy/internal/storage"
)

// metadataDocument names an upstream document that a handler decodes, to
// rewrite it or to look something up in it. It is streamed into storage and
// read back only when what the handler makes of it isn't cached: a 304 from
// upstream, or a repeat request, costs a database lookup instead of reading
// the document. metadata_max_size caps it, since decoding reads it into
// memory.
type metadataDocument struct {
	ecosystem, cacheKey, upstreamURL, accept string
}

// fetchDocument fetches d into storage, or finds it there within its TTL,
// and returns its cache row as the result's entry, without a body. Without
// the metadata or the rewrite cache, or when storage fails, it returns the
// body instead, as fetchMetadataDocument does. rewriteDocument and
// documentBody take either.
func (p *Proxy) fetchDocument(ctx context.Context, d metadataDocument) metadataResult {
	if p.rewrites != nil {
		if res := p.storeDocument(ctx, d, ""); !errors.Is(res.err, errMetadataNotStored) {
			return res
		}
	}
	return p.fetchMetadataDocument(ctx, d.ecosystem, d.cacheKey, d.upstreamURL, d.accept, nil)
}

// storeDocument is storedMetadata for d, describing the result by its row.
func (p *Proxy) storeDocument(ctx context.Context, d metadataDocument, gone string) metadataResult {
	maxSize := p.MetadataMaxSize
	if maxSize <= 0 {
		maxSize = defaultMetadataMaxSize
	}
	res := p.storedMetadata(ctx, d.ecosystem, d.cacheKey, d.upstreamURL, d.accept, "", nil, gone, maxSize)
	if res.entry == nil {
		return res
	}
	res.contentType = contentTypeJSON
	if res.entry.ContentType != "" {
		res.contentType = res.entry.ContentType
	}
	return res.describedBy(res.entry)
}

// readDocument runs read on the row of res, a result of fetchDocument. When
// the stored copy is gone or no longer has the digest its row records, d is
// fetched again into res and read once more. It reports false when res holds
// the body, or an error, instead of a row, and read has not succeeded.
func (p *Proxy) readDocument(ctx context.Context, d metadataDocument, res *metadataResult, read func(*records.MetadataEntry) error) (bool, error) {
	if res.entry == nil {
		return false, res.err
	}
	err := read(res.entry)
	if !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, errStoredMetadataChanged) {
		return true, err
	}
	p.Logger.Warn("stored metadata is missing or changed, fetching it again",
		"ecosystem", d.ecosystem, "url", d.upstreamURL, "error", err)
	*res = p.storeDocument(ctx, d, res.entry.ContentDigest)
	if errors.Is(res.err, errMetadataNotStored) {
		*res = p.fetchMetadataDocument(ctx, d.ecosystem, d.cacheKey, d.upstreamURL, d.accept, nil)
	}
	if res.entry == nil {
		return false, res.err
	}
	return true, read(res.entry)
}

// documentBody returns the body of res, a result of fetchDocument for d,
// reading it from storage when it was left there.
func (p *Proxy) documentBody(ctx context.Context, d metadataDocument, res *metadataResult) ([]byte, error) {
	var body []byte
	stored, err := p.readDocument(ctx, d, res, func(entry *records.MetadataEntry) error {
		return readStored(func() (io.ReadCloser, error) { return p.openStoredMetadata(ctx, entry) }, func(in io.Reader) (err error) {
			body, err = p.ReadMetadataSized(in, metadataEntrySize(entry))
			return err
		})
	})
	if !stored {
		return res.body, err
	}
	return body, err
}

// rewriteDocument rewrites res, a result of fetchDocument for d, through the
// rewrite cache. variant, which may be nil, is given the content type and
// returns what the rewrite depends on besides the document (see
// storedRewriteVariant). When the document had to be fetched again, res is
// replaced by what it is now; res.err is set when that failed.
func (p *Proxy) rewriteDocument(ctx context.Context, proxyURL string, d metadataDocument, res *metadataResult, variant func(contentType string) []string, rewrite keepingRewrite) (rewrittenMetadata, error) {
	parts := func() []string {
		if variant == nil {
			return nil
		}
		return variant(res.contentType)
	}
	var m rewrittenMetadata
	stored, err := p.readDocument(ctx, d, res, func(entry *records.MetadataEntry) (err error) {
		m, err = p.rewriteStored(ctx, d.ecosystem, proxyURL, d.cacheKey, entry, parts(), func(open func() (io.ReadCloser, error)) (out rewrittenMetadata, err error) {
			err = readStored(open, func(in io.Reader) error {
				body, err := p.ReadMetadataSized(in, metadataEntrySize(entry))
				if err != nil {
					return err
				}
				out, err = rewriteGzipped(body, func(b []byte) ([]byte, error) {
					rewritten, _, err := rewrite(b)
					return rewritten, err
				})
				return err
			})
			return out, err
		})
		return err
	})
	if stored || err != nil {
		return m, err
	}
	digest := res.digest
	if variant != nil {
		digest = variantDigest(digest, res.body, parts()...)
	}
	return p.cachedRewrite(ctx, d.ecosystem, proxyURL, d.cacheKey, res.body, digest, rewrite)
}

// serveUnrewritten sends res, a result of fetchDocument for d that could not
// be rewritten, as upstream sent it.
func (p *Proxy) serveUnrewritten(w http.ResponseWriter, r *http.Request, d metadataDocument, res *metadataResult, contentType string) {
	body, err := p.documentBody(r.Context(), d, res)
	if err != nil {
		p.writeMetadataFetchError(w, err)
		return
	}
	markStale(w, res.stale)
	w.Header().Set(headerContentType, contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
