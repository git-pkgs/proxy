package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/git-pkgs/proxy/internal/metrics"
	"github.com/git-pkgs/registries/fetch"
)

const (
	// defaultOSVURL is the OSV API that OSV clients use by default.
	defaultOSVURL = "https://api.osv.dev/v1"

	// osvEcosystem labels the OSV API's cached responses and metrics.
	osvEcosystem = "osv"

	// osvMaxQueryBody bounds a query. A batch holds at most 1000 queries
	// of a package and version, or a commit, each.
	osvMaxQueryBody = 1 << 20

	// osvMaxIDLength bounds a vulnerability ID in a request path.
	osvMaxIDLength = 128
)

// OSVHandler serves the OSV vulnerability API from upstream.osv: the
// lookups of the package version and commit queries and of single entries.
type OSVHandler struct {
	proxy       *Proxy
	upstreamURL string
}

// NewOSVHandler creates a handler for the OSV API at upstreamURL. An empty
// URL means the default, api.osv.dev.
func NewOSVHandler(proxy *Proxy, upstreamURL string) *OSVHandler {
	return &OSVHandler{proxy: proxy, upstreamURL: configuredUpstreamURL(upstreamURL, defaultOSVURL)}
}

// Routes returns the API's routes, relative to the API's base URL (/osv/v1
// on the proxy).
func (h *OSVHandler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /query", h.handleQuery)
	mux.HandleFunc("POST /querybatch", h.handleQuery)
	mux.HandleFunc("GET /vulns/{id}", h.handleVuln)
	return mux
}

// handleQuery serves POST /query and /querybatch. A query is answered from
// what upstream sent for the same request body, which OSV does not mark as
// cacheable, so with cache_metadata the answer is kept for metadata_ttl and
// served however old when upstream cannot be reached. The body is compacted
// first, so queries that differ only in whitespace share an answer.
func (h *OSVHandler) handleQuery(w http.ResponseWriter, r *http.Request) {
	query, err := readOSVQuery(w, r)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			JSONError(w, http.StatusRequestEntityTooLarge, "query too large")
			return
		}
		JSONError(w, http.StatusBadRequest, "query is not a JSON object")
		return
	}
	endpoint := strings.TrimPrefix(r.URL.Path, "/")
	upstreamURL := h.upstreamURL + "/" + endpoint
	p := h.proxy
	if !p.CacheMetadata {
		h.relayQuery(w, r, upstreamURL, query)
		return
	}
	res := h.lookupQuery(r.Context(), hashedCacheKey(h.upstreamURL, endpoint, string(query)), upstreamURL, query)
	if res.err != nil {
		h.writeError(w, res.err)
		return
	}
	// Without validators: a POST is not answered with 304.
	writeMetadataBody(w, r, cachedMeta{stale: res.stale}, res.body, res.contentType, res.contentEncoding)
}

// readOSVQuery reads a query body and returns it compacted. It must be a
// JSON object.
func readOSVQuery(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, osvMaxQueryBody))
	if err != nil {
		return nil, err
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		return nil, err
	}
	if compact.Len() == 0 || compact.Bytes()[0] != '{' {
		return nil, errors.New("not a JSON object")
	}
	return compact.Bytes(), nil
}

// lookupQuery is lookupMetadata for a query, which is sent with POST.
// Concurrent identical queries share one upstream request. Unlike
// lookupMetadata it does not take a fetch lease shared with other instances:
// a query is cheap for upstream, and nothing to revalidate.
func (h *OSVHandler) lookupQuery(ctx context.Context, cacheKey, upstreamURL string, query []byte) metadataResult {
	p := h.proxy
	entry, hit := p.cachedMetadataState(ctx, osvEcosystem, cacheKey, osvResponseCheck)
	if hit != nil {
		metrics.RecordMetadataCacheHit(osvEcosystem, len(hit.body))
		return *hit
	}
	p.recordMetadataCacheMiss(osvEcosystem)
	key := metadataCoalesceKey(osvEcosystem, cacheKey, upstreamURL, http.MethodPost, "", true)
	res, _ := p.coalesceMetadata(ctx, key, func(fetchCtx context.Context) metadataResult {
		meta, err := h.postQuery(fetchCtx, upstreamURL, query)
		if err == nil {
			err = osvResponseCheck(meta.body)
		}
		if err != nil {
			return p.staleMetadata(fetchCtx, osvEcosystem, cacheKey, osvResponseCheck, entry, err)
		}
		digest := p.cacheMetadataBlob(fetchCtx, osvEcosystem, cacheKey, metadataStoragePath(osvEcosystem, cacheKey), meta)
		return fetchedResult(meta, digest)
	})
	return res
}

// postQuery sends query to upstreamURL and reads the answer.
func (h *OSVHandler) postQuery(ctx context.Context, upstreamURL string, query []byte) (*upstreamMetadata, error) {
	req, err := h.queryRequest(ctx, upstreamURL, query)
	if err != nil {
		return nil, err
	}
	resp, err := h.proxy.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying OSV: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := upstreamMetadataStatus(resp); err != nil {
		return nil, err
	}
	body, err := h.proxy.ReadMetadataSized(upstreamBodyReader{resp.Body}, resp.ContentLength)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	contentType := resp.Header.Get(headerContentType)
	if contentType == "" {
		contentType = contentTypeJSON
	}
	// Validators are left out: they would describe the answer to a POST,
	// which is never revalidated.
	return &upstreamMetadata{body: body, contentType: contentType, url: upstreamURL}, nil
}

// relayQuery forwards a query without caching, for a proxy without
// cache_metadata.
func (h *OSVHandler) relayQuery(w http.ResponseWriter, r *http.Request, upstreamURL string, query []byte) {
	req, err := h.queryRequest(r.Context(), upstreamURL, query)
	if err != nil {
		JSONError(w, http.StatusInternalServerError, "failed to create request")
		return
	}
	resp, err := h.proxy.HTTPClient.Do(req)
	if err != nil {
		if writeUpstreamHeld(w, err) {
			return
		}
		h.proxy.Logger.Error("OSV query failed", "url", upstreamURL, "error", err)
		JSONError(w, http.StatusBadGateway, "failed to reach upstream")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	h.proxy.relayResponse(w, r, resp, func(dst, src http.Header) {
		for _, header := range []string{headerContentType, headerContentLength, headerContentEncoding} {
			if v := src.Get(header); v != "" {
				dst.Set(header, v)
			}
		}
	})
}

func (h *OSVHandler) queryRequest(ctx context.Context, upstreamURL string, query []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(query))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set(headerContentType, contentTypeJSON)
	req.Header.Set(headerAccept, contentTypeJSON)
	return req, nil
}

// handleVuln serves GET /vulns/{id}, an entry by its ID, which follows the
// metadata TTL like the Go vulnerability database's entries: OSV updates an
// entry in place when its modified date changes.
func (h *OSVHandler) handleVuln(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validOSVID(id) {
		http.NotFound(w, r)
		return
	}
	upstreamURL := h.upstreamURL + "/vulns/" + url.PathEscape(id)
	p := h.proxy
	if !p.CacheMetadata {
		p.proxyMetadataStream(w, r, upstreamURL, "", contentTypeJSON)
		return
	}
	cacheKey := hashedCacheKey(h.upstreamURL, "vulns", id)
	res := p.lookupMetadata(r.Context(), osvEcosystem, cacheKey, upstreamURL, contentTypeJSON, "", osvResponseCheck)
	if res.err != nil {
		h.writeError(w, res.err)
		return
	}
	writeMetadataResult(w, r, res)
}

// validOSVID reports whether id can be an OSV ID. IDs are a prefix, a dash
// and an identifier made of letters, digits, '-', '_', '.' and ':' (as in
// RHSA-2024:1234), which keeps '/', '%' and the like out of the upstream URL.
func validOSVID(id string) bool {
	if id == "" || len(id) > osvMaxIDLength || id[0] == '.' {
		return false
	}
	for _, c := range id {
		if !isASCIILetterOrDigit(c) && !strings.ContainsRune("-_.:", c) {
			return false
		}
	}
	return true
}

// osvResponseCheck refuses an answer that is not a JSON object, such as an
// egress proxy's block page, so that it neither reaches the client as an
// answer nor replaces the copy kept for an outage.
func osvResponseCheck(body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return errors.New("OSV response is not a JSON object")
	}
	return nil
}

// writeError answers a failed lookup. A refusal of the request itself, such
// as 400 for a query OSV does not accept or 404 for an unknown ID, is passed
// on with upstream's status and body, as a direct request would have got it.
func (h *OSVHandler) writeError(w http.ResponseWriter, err error) {
	if writeUpstreamHeld(w, err) {
		return
	}
	var notFound *upstreamNotFoundError
	if errors.As(err, &notFound) && len(notFound.body) > 0 {
		err = &fetch.StatusError{Code: http.StatusNotFound, Body: string(notFound.body)}
	}
	var statusErr *fetch.StatusError
	if errors.As(err, &statusErr) && statusErr.Code >= http.StatusBadRequest && statusErr.Code < http.StatusInternalServerError {
		w.Header().Set(headerContentType, upstreamBlockContentType(statusErr))
		w.WriteHeader(statusErr.Code)
		_, _ = w.Write([]byte(statusErr.Body))
		return
	}
	h.proxy.writeMetadataFetchError(w, err)
}
