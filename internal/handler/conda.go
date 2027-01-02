package handler

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/metadata/conda"
	"github.com/git-pkgs/proxy/internal/retention"
	"github.com/git-pkgs/purl"
)

const condaUpstream = "https://conda.anaconda.org"

// Packages are stored under the name {channel}/{name}, which purl writes as
// pkg:conda/{channel}%2F{name}. Package rules name the channel as the
// namespace, pkg:conda/conda-forge/numpy, and are mapped to that form.
func init() {
	retention.Default.Register(retention.Spec{Key: "conda", CanonicalPackage: condaRetentionKey})
}

// condaRetentionKey maps a package rule to the stored package PURL. It
// takes the channel from the namespace, or from the name in the stored
// form. Downloads are routed as /{channel}/{arch}/{filename} and stored
// without the channel's label, so the channel is always one path segment; a
// key without a channel, with more segments or with an empty one is refused,
// since no stored package looks like that.
// The package name is lowercased the way conda treats it; the channel stays
// as the URL had it.
func condaRetentionKey(p *purl.PURL) (string, bool) {
	if p == nil {
		return "", false
	}
	full := p.Name
	if p.Namespace != "" {
		full = p.Namespace + "/" + p.Name
	}
	segments := strings.Split(full, "/")
	if len(segments) != 2 || slices.Contains(segments, "") {
		return "", false
	}
	channel, name := segments[0], strings.ToLower(segments[1])
	return retention.DefaultCanonical("conda")(purl.New(p.Type, "", channel+"/"+name, "", nil))
}

// CondaHandler handles Conda/Anaconda registry protocol requests.
type CondaHandler struct {
	proxy       *Proxy
	upstreamURL string
	proxyURL    string

	// repodataStates holds, per metadata cache key, what is known of the
	// last filtered copy of a repodata document. Guarded by repodataMu.
	repodataMu     sync.Mutex
	repodataStates map[string]repodataState
}

// NewCondaHandler creates a new Conda protocol handler.
func NewCondaHandler(proxy *Proxy, proxyURL string) *CondaHandler {
	return &CondaHandler{
		proxy:       proxy,
		upstreamURL: condaUpstream,
		proxyURL:    strings.TrimSuffix(proxyURL, "/"),
	}
}

// NewCondaHandlerWithUpstream creates a Conda handler with a custom upstream.
func NewCondaHandlerWithUpstream(proxy *Proxy, proxyURL, upstreamURL string) *CondaHandler {
	h := NewCondaHandler(proxy, proxyURL)
	h.upstreamURL = configuredUpstreamURL(upstreamURL, condaUpstream)
	return h
}

// Routes returns the HTTP handler for Conda requests.
func (h *CondaHandler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Channel index (repodata)
	mux.HandleFunc("GET /{channel}/{arch}/repodata.json", h.handleRepodata)
	mux.HandleFunc("GET /{channel}/{arch}/repodata.json.bz2", h.handleRepodataVariant)
	mux.HandleFunc("GET /{channel}/{arch}/repodata.json.zst", h.handleRepodataVariant)
	mux.HandleFunc("GET /{channel}/{arch}/current_repodata.json.zst", h.handleRepodataVariant)
	mux.HandleFunc("GET /{channel}/{arch}/current_repodata.json", h.handleRepodata)
	mux.HandleFunc("GET /{channel}/{arch}/repodata_from_packages.json", h.handleRepodata)

	// Sharded repodata (CEP 16)
	mux.HandleFunc("GET /{channel}/{arch}/"+condaShardIndexFile, h.handleShardIndex)
	mux.HandleFunc("GET /{channel}/{arch}/shards/{filename}", h.handleShard)
	mux.HandleFunc("GET /{channel}/{arch}/"+condaCooldownShardDir+"/{bucket}/{rest...}", h.handleCooldownShard)

	// Package downloads (cache these)
	mux.HandleFunc("GET /{channel}/{arch}/{filename}", h.handleDownload)

	return joinCondaLabel(mux)
}

// joinCondaLabel makes a channel with a label, such as
// nvidia/label/cuda-12.1.0, match {channel}. Routes are matched on the
// escaped path, so it escapes the slashes inside the channel there. Path,
// which upstream URLs and metadata cache keys are built from, stays as sent.
func joinCondaLabel(next http.Handler) http.Handler {
	const parts = 5 // "", channel, "label", label, rest
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.SplitN(r.URL.EscapedPath(), "/", parts)
		if len(p) == parts && p[2] == "label" {
			r = r.Clone(r.Context())
			r.URL.RawPath = "/" + strings.Join(p[1:parts-1], "%2F") + "/" + p[parts-1]
		}
		next.ServeHTTP(w, r)
	})
}

// handleDownload serves a package file, fetching and caching from upstream if needed.
func (h *CondaHandler) handleDownload(w http.ResponseWriter, r *http.Request) {
	channel := r.PathValue("channel")
	arch := r.PathValue("arch")
	filename := r.PathValue("filename")

	if strings.HasSuffix(filename, condaShardSuffix) {
		h.handleShard(w, r)
		return
	}

	// Only cache actual package files
	if !h.isPackageFile(filename) {
		if isCondaRepodataVariant(filename) && h.cooldownEnabled() {
			refuseUnfilteredRepodata(w)
			return
		}
		h.proxyUpstream(w, r)
		return
	}

	name, version := conda.FilenameIdentity(filename)
	if name == "" {
		h.proxyUpstream(w, r)
		return
	}

	// Include channel in package name. A label only selects some of the
	// channel's files, so it is left out: denylist entries and retention
	// rules for the channel cover them, and the cached copy is shared.
	baseChannel, _, _ := strings.Cut(channel, "/label/")
	packageName := baseChannel + "/" + name

	h.proxy.Logger.Debug("conda download request",
		"channel", channel, "arch", arch, "name", name, "version", version)

	// Builds and subdirs of one version each have their own timestamp, so
	// the check is per file and keeps no time in the shared versions row.
	// Subdirs distinguish cached files with the same filename.
	cacheFilename := arch + "/" + filename
	if h.proxy.withholdInCooldown(w, r, downloadVersion{
		ecosystem: "conda", policyName: name, version: version, cacheName: packageName, filename: cacheFilename,
		lookup: func() (time.Time, bool, bool, error) {
			published, ok, err := h.publishTime(r, channel, arch, filename)
			return published, ok, false, err
		},
	}) {
		return
	}

	upstreamURL := h.upstreamURL + r.URL.Path
	result, err := h.proxy.StreamAcquire(r.Context(), ArtifactRequest{
		Ecosystem: "conda", Name: packageName, Version: version, Filename: cacheFilename, DownloadURL: upstreamURL,
	})
	if err != nil {
		h.proxy.serveArtifactError(w, err, "failed to fetch package")
		return
	}

	ServeArtifactRequest(w, r, result)
}

// isPackageFile returns true if the filename is a Conda package.
func (h *CondaHandler) isPackageFile(filename string) bool {
	return strings.HasSuffix(filename, ".tar.bz2") || strings.HasSuffix(filename, ".conda")
}

// isCondaRepodataVariant reports whether filename is a form of a subdir's
// repodata other than the plain JSON documents the proxy filters, such as
// repodata.json.zst, repodata.json.bz2 or repodata.jlap patches. Package
// files are told apart by the caller.
func isCondaRepodataVariant(filename string) bool {
	return strings.HasPrefix(filename, "repodata") || strings.HasPrefix(filename, "current_repodata")
}

// handleRepodataVariant serves compressed repodata from the metadata cache,
// unless cooldown is on: the proxy filters only the JSON, so a compressed
// copy would list versions still in cooldown.
func (h *CondaHandler) handleRepodataVariant(w http.ResponseWriter, r *http.Request) {
	if h.cooldownEnabled() {
		refuseUnfilteredRepodata(w)
		return
	}
	h.proxyCached(w, r)
}

// refuseUnfilteredRepodata answers 404 for a repodata variant the proxy
// can't filter. conda and mamba then fall back to repodata.json.
func refuseUnfilteredRepodata(w http.ResponseWriter) {
	http.Error(w, "only repodata.json is served while cooldown is enabled", http.StatusNotFound)
}

// handleRepodata filters repodata as a stream. A stored index can be
// revalidated by ETag without buffering the decompressed document.
func (h *CondaHandler) handleRepodata(w http.ResponseWriter, r *http.Request) {
	if !h.cooldownEnabled() {
		h.proxyCached(w, r)
		return
	}

	upstreamURL := h.upstreamURL + r.URL.Path
	p := h.proxy
	if !p.CacheMetadata || p.DB == nil || p.Storage == nil {
		h.streamRepodata(w, r, upstreamURL)
		return
	}

	cacheKey := h.metadataCacheKey(r.URL.Path)
	now := time.Now()
	// Read before filtering: a reload while filtering leaves the copy
	// remembered with the generations it may predate.
	policies := h.repodataPolicies()
	res := h.repodata(r.Context(), cacheKey, upstreamURL, false)
	body, encoding, err := h.openRepodata(r.Context(), cacheKey, upstreamURL, &res)
	if streamRepodataDirectly(err) {
		h.streamRepodata(w, r, upstreamURL)
		return
	}
	if err != nil {
		p.writeMetadataFetchError(w, err)
		return
	}
	defer func() { _ = body.Close() }()
	markStale(w, res.stale)
	if !h.repodataNotModified(w, r, cacheKey, res.digest, now, policies) {
		h.writeFilteredRepodata(w, upstreamURL, cacheKey, res.digest, body, encoding, now, policies)
	}
}

func streamRepodataDirectly(err error) bool {
	return errors.Is(err, errMetadataNotStored) || errors.Is(err, ErrMetadataTooLarge)
}

func (h *CondaHandler) repodata(ctx context.Context, key, url string, refresh bool) metadataResult {
	p := h.proxy
	if !p.CacheMetadata || p.DB == nil || p.Storage == nil {
		return metadataResult{err: errMetadataNotStored}
	}
	if p.MetadataTTL <= 0 {
		if refresh {
			return p.refetchLacking(ctx, "conda", key, url, "*/*", "gzip", nil)
		}
		return p.lookupMetadata(ctx, "conda", key, url, "*/*", "gzip", nil)
	}
	var res metadataResult
	if refresh {
		p.Logger.Info("cooldown: cached metadata lacks the version, fetching it again", "ecosystem", "conda", "url", url)
		entry, _ := p.storedMetadataEntryState(ctx, "conda", key, "gzip", "")
		flightKey := storedMetadataKey("conda", key, url, "*/*", "gzip")
		res = p.storedMetadataMiss(ctx, flightKey, "conda", key, url, "*/*", "gzip", nil, "", entry)
		if res.stale {
			res.err = res.upstreamErr
		}
	} else {
		res = p.storedMetadata(ctx, "conda", key, url, "*/*", "gzip", nil, "")
	}
	if res.entry != nil {
		res.digest = res.entry.ContentDigest
	}
	return res
}

func (h *CondaHandler) openRepodata(ctx context.Context, key, url string, res *metadataResult) (io.ReadCloser, string, error) {
	if res.err != nil {
		return nil, "", res.err
	}
	if res.entry == nil {
		return io.NopCloser(bytes.NewReader(res.body)), res.contentEncoding, nil
	}
	p := h.proxy
	body, err := p.openMetadataEntry(ctx, "conda", key, res.entry)
	if err != nil {
		*res = p.storedMetadata(ctx, "conda", key, url, "*/*", "gzip", nil, res.entry.ContentDigest)
		if res.err != nil {
			return nil, "", res.err
		}
		res.digest = res.entry.ContentDigest
		body, err = p.openMetadataEntry(ctx, "conda", key, res.entry)
		if err != nil {
			return nil, "", notStored("opening repodata: ", err)
		}
	}
	return body, res.entry.ContentEncoding, nil
}

// streamRepodata filters repodata.json as it streams from upstream, without
// the metadata cache.
func (h *CondaHandler) streamRepodata(w http.ResponseWriter, r *http.Request, upstreamURL string) {
	h.proxy.Logger.Debug("fetching repodata for cooldown filtering", "url", upstreamURL)

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL, nil)
	if err != nil {
		http.Error(w, "failed to create request", http.StatusInternalServerError)
		return
	}
	req.Header.Set(headerAcceptEncoding, "gzip")

	resp, err := h.proxy.HTTPClient.Do(req)
	if err != nil {
		if writeUpstreamHeld(w, err) {
			return
		}
		h.proxy.Logger.Error("upstream request failed", "error", err)
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		h.proxy.relayResponse(w, r, resp, nil)
		return
	}

	// Explicitly requesting gzip disables the transport's automatic decoding,
	// so writeFilteredRepodata decodes it.
	h.writeFilteredRepodata(w, upstreamURL, "", "", resp.Body, resp.Header.Get(headerContentEncoding), time.Now(), repodataPolicies{})
}

// writeFilteredRepodata writes repodata.json from src, decoded by
// contentEncoding, without the entries in cooldown at now. digest identifies
// the document in the metadata cache under cacheKey, and is empty when it
// isn't cached; when known, the ETag of the filtered copy is remembered for
// the next request.
func (h *CondaHandler) writeFilteredRepodata(w http.ResponseWriter, upstreamURL, cacheKey, digest string, src io.Reader, contentEncoding string, now time.Time, policies repodataPolicies) {
	// Cooldown needs JSON, so decode here and bound the decompressed size too.
	reader := src
	if strings.EqualFold(strings.TrimSpace(contentEncoding), "gzip") {
		decoded, err := gzip.NewReader(src)
		if err != nil {
			http.Error(w, "failed to decode response", http.StatusBadGateway)
			return
		}
		defer func() { _ = decoded.Close() }()
		reader = decoded
	}
	// conda-forge's linux-64 repodata.json is several hundred MB, so it is
	// filtered as it streams rather than read through ReadMetadata. Once
	// output has started, an error aborts the response so the client never
	// takes a truncated or unfiltered index as complete.
	out := &countingWriter{w: w}
	buffered := bufio.NewWriterSize(out, repodataWriteBuffer)
	w.Header().Set(headerContentType, "application/json")
	filter := h.newRepodataFilter(now)
	err := h.filterRepodataWith(io.LimitReader(reader, maxRepodataSize), buffered, filter)
	if err == nil {
		err = buffered.Flush()
	}
	if err != nil {
		h.proxy.Logger.Error("failed to filter conda repodata", "url", upstreamURL, "error", err)
		if out.n == 0 {
			http.Error(w, "failed to read response", http.StatusBadGateway)
			return
		}
		panic(http.ErrAbortHandler)
	}
	if digest != "" {
		h.rememberRepodata(cacheKey, digest, filter, policies)
	}
}

// repodataState is what the proxy remembers of the last filtered copy of a
// cached repodata document: which document it was made from, its ETag, and
// until when filtering that document again gives the same copy.
type repodataState struct {
	digest string
	etag   string
	// until is when the first entry left out leaves cooldown, or zero when
	// none was left out.
	until time.Time
	// policies are the generations of the policies the copy was filtered
	// with.
	policies repodataPolicies
}

// repodataPolicies are the generations of cooldown.exempt and the denylist,
// which decides whether an exemption applies. A reload raises them, and a
// copy filtered before it may leave out a version that is now exempt.
type repodataPolicies struct {
	exempt, denylist uint64
}

func (h *CondaHandler) repodataPolicies() repodataPolicies {
	return repodataPolicies{
		exempt:   h.proxy.CooldownExempt.Snapshot().Generation,
		denylist: h.proxy.Denylist.Snapshot().Generation,
	}
}

// repodataNotModified sets the ETag of the filtered copy of the document
// identified by digest when the proxy knows it, and answers a conditional
// request it matches with 304, reporting whether it did. The ETag is known
// once the document has been filtered, until an entry it left out leaves
// cooldown or a reload changes policies. Filtering a large document costs
// seconds, and sending it hundreds of MB, so this is what makes revalidating
// clients cheap.
func (h *CondaHandler) repodataNotModified(w http.ResponseWriter, r *http.Request, cacheKey, digest string, now time.Time, policies repodataPolicies) bool {
	if digest == "" {
		return false
	}
	h.repodataMu.Lock()
	state, ok := h.repodataStates[cacheKey]
	h.repodataMu.Unlock()
	if !ok || state.digest != digest || state.policies != policies || (!state.until.IsZero() && !now.Before(state.until)) {
		return false
	}
	w.Header().Set(headerETag, state.etag)
	if ifNoneMatchHits(r.Header.Get("If-None-Match"), state.etag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return false
}

// rememberRepodata records the ETag of a filtered copy of the document
// identified by digest. The copy depends only on the document, the startup
// configuration, the policies a reload replaces and which entries were left
// out, and those stay left out until the first of them leaves cooldown.
func (h *CondaHandler) rememberRepodata(cacheKey, digest string, filter *conda.Filter, policies repodataPolicies) {
	until, known := filter.Until()
	if !known {
		return
	}
	etag := keptVersionsETag(digest, "", cacheKey, []string{hex.EncodeToString(filter.Withheld())})
	h.repodataMu.Lock()
	defer h.repodataMu.Unlock()
	if h.repodataStates == nil {
		h.repodataStates = make(map[string]repodataState)
	}
	h.repodataStates[cacheKey] = repodataState{digest: digest, etag: etag, until: until, policies: policies}
}

// countingWriter counts the bytes written through it, such as whether
// anything has reached the response yet.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

const (
	repodataWriteBuffer = 64 << 10
	// maxRepodataSize stops a runaway upstream body. It is well above the
	// largest conda-forge index, which is under 500 MB.
	maxRepodataSize = 4 << 30
)

func (h *CondaHandler) filterRepodataWith(r io.Reader, w io.Writer, filter *conda.Filter) error {
	return filter.Copy(r, w)
}

// newRepodataFilter returns a filter deciding which repodata entries
// cooldown leaves out as of now (see conda.Filter).
func (h *CondaHandler) newRepodataFilter(now time.Time) *conda.Filter {
	return conda.NewFilter(h.cooldownOptions(now))
}

// cooldownOptions is how repodata and shards are filtered as of now.
func (h *CondaHandler) cooldownOptions(now time.Time) conda.Options {
	return conda.Options{
		Cooldown:         h.proxy.cooldown(),
		EvaluatedAt:      now,
		Exempt:           h.proxy.cooldownExemption("conda"),
		OnCooldownFilter: h.cooldownFiltered,
	}
}

// cooldownFiltered logs a package file cooldown leaves out.
func (h *CondaHandler) cooldownFiltered(filename, name, version string) {
	h.proxy.Logger.Info("cooldown: filtering conda package",
		"name", name, "version", version, "filename", filename)
}

// metadataCacheKey is the metadata cache key of a request path.
func (h *CondaHandler) metadataCacheKey(urlPath string) string {
	return hashedCacheKey(h.upstreamURL, urlPath)
}

// publishTime streams compressed repodata when it exceeds metadata_max_size.
// Repodata that doesn't list the file can predate it, so it is fetched
// again and the file looked up in what upstream lists now (readListed).
func (h *CondaHandler) publishTime(r *http.Request, channel, arch, filename string) (time.Time, bool, error) {
	repodataPath := "/" + channel + "/" + arch + "/repodata.json"
	cacheKey := h.metadataCacheKey(repodataPath)
	upstreamURL := h.upstreamURL + repodataPath
	// The index is built once for the downloads joining it, so a client
	// that hangs up doesn't fail the others.
	ctx := context.WithoutCancel(r.Context())
	build := func(res *metadataResult) (map[string]time.Time, error) {
		body, encoding, err := h.openRepodata(ctx, cacheKey, upstreamURL, res)
		if streamRepodataDirectly(err) {
			res.digest = "" // The stream can differ from the stored copy.
			return h.streamRepodataIndex(ctx, upstreamURL)
		}
		if err != nil {
			return nil, err
		}
		defer func() { _ = body.Close() }()
		return indexRepodata(body, encoding)
	}
	index, err := listingPublishIndex(h.proxy, "conda\x00"+cacheKey, func() metadataResult {
		return h.repodata(ctx, cacheKey, upstreamURL, false)
	}, func() metadataResult {
		return h.repodata(ctx, cacheKey, upstreamURL, true)
	}, build, func(index map[string]time.Time) bool {
		_, listed := index[filename]
		return listed
	})
	if err != nil {
		return time.Time{}, false, err
	}
	published := index[filename]
	return published, !published.IsZero(), nil
}

// indexRepodata indexes a cached repodata.json body.
func indexRepodata(reader io.Reader, encoding string) (map[string]time.Time, error) {
	if strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
		decoded, err := gzip.NewReader(reader)
		if err != nil {
			return nil, err
		}
		reader = decoded
	}
	return readRepodataIndex(reader)
}

// streamRepodataIndex indexes repodata.json as it streams from upstream.
func (h *CondaHandler) streamRepodataIndex(ctx context.Context, upstreamURL string) (map[string]time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(headerAcceptEncoding, "gzip")
	resp, err := h.proxy.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("repodata returned %d", resp.StatusCode)
	}
	return indexRepodata(resp.Body, resp.Header.Get(headerContentEncoding))
}

// readRepodataIndex maps each package file in a repodata.json to its
// timestamp, or the zero time for a file without one (see conda.ReadIndex).
// It reads the document as it streams, under the same bound as
// filterRepodata, so the decompressed size is not limited by
// metadata_max_size.
func readRepodataIndex(r io.Reader) (map[string]time.Time, error) {
	return conda.ReadIndex(io.LimitReader(r, maxRepodataSize))
}

// proxyCached forwards a metadata request with caching.
func (h *CondaHandler) proxyCached(w http.ResponseWriter, r *http.Request) {
	cacheKey := h.metadataCacheKey(r.URL.Path)
	// Large JSON indexes can exceed the metadata limit uncompressed. Conda
	// clients decode Content-Encoding, so cache and relay gzip verbatim. The
	// already-compressed .bz2 and .zst routes must stay on identity.
	acceptEncoding := "identity"
	if strings.HasSuffix(r.URL.Path, ".json") {
		acceptEncoding = "gzip"
	}
	h.proxy.proxyCachedWithEncoding(w, r, h.upstreamURL+r.URL.Path, "conda", cacheKey, acceptEncoding, nil, "*/*")
}

// proxyUpstream forwards a request to Anaconda without caching.
func (h *CondaHandler) proxyUpstream(w http.ResponseWriter, r *http.Request) {
	h.proxy.ProxyUpstream(w, r, h.upstreamURL+r.URL.Path, []string{headerAcceptEncoding})
}
