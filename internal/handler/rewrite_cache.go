package handler

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/metrics"
	"github.com/git-pkgs/proxy/internal/records"
)

// rewriteCache keeps metadata documents after a handler has rewritten them.
// Rewriting means decoding the whole document into generic maps, changing its
// download URLs and encoding it again, which for a large npm packument or an
// expanded Composer document costs milliseconds to hundreds of milliseconds
// and megabytes of allocations. It ran on every request, cached metadata
// included. The cache keeps one rewrite per distinct upstream document, and
// concurrent requests for a document that is not cached yet share a single
// rewrite.
//
// Entries are keyed by a hash of the raw document, so new bytes from upstream
// are rewritten again rather than served stale. Everything else a rewrite
// depends on is part of the key or fixed for the life of the process: the
// proxy URL, the denylist and the cooldown exemptions, which can be
// reloaded, are in the key (see
// Proxy.rewriteKey). The exception is cooldown, which depends on the time of
// the request: with cooldown on, entries expire when the first version they
// held back leaves cooldown (see cooldown_expiry.go).
//
// Each entry keeps the ETag of its output, so clients can revalidate their
// copy without the output being hashed again on every request. Dates are not
// the cache's to give: they must agree across replicas, so the database holds
// them (see metadataDate).
//
// Each entry also keeps its output gzip-compressed, when that is smaller, so
// clients accepting gzip get it without the document being compressed again
// on every request, by the proxy or by a reverse proxy in front of it.
type rewriteCache struct {
	maxBytes int64
	// now reads the time entries expire by; nil means time.Now.
	now func() time.Time

	mu       sync.Mutex
	size     int64
	order    *list.List // most recently used at the front
	entries  map[string]*list.Element
	inFlight map[string]*inflightRewrite
}

type rewriteEntry struct {
	key string
	rewrittenMetadata
	// expires is when the entry stops being served, or zero for never.
	expires time.Time
}

// size is how much of the cache's room the entry takes.
func (e *rewriteEntry) size() int64 {
	return int64(len(e.plain) + len(e.gzipped))
}

// inflightRewrite is one rewrite that concurrent callers share. m and err are
// written before done closes and read only after, so the close is the
// handoff.
type inflightRewrite struct {
	done chan struct{}
	m    rewrittenMetadata
	err  error
}

// metadataValidators are what a client revalidates its copy of rewritten
// metadata with. lastModified is zero when there is none to give.
type metadataValidators struct {
	etag         string
	lastModified time.Time
}

// rewrittenMetadata is a rewritten metadata document with its validators.
// gzipped is the document gzip-compressed, or nil when there is no
// compressed copy to serve. The cache keeps only gzipped when there is one,
// so plain is nil then; content returns the document either way.
type rewrittenMetadata struct {
	plain []byte
	metadataValidators
	gzipped []byte
	// size is the length of the uncompressed document.
	size int
}

// content returns the document uncompressed. A cached document is kept
// only gzip-compressed, and is decompressed for each caller that needs the
// plain bytes: clients not accepting gzip, and handlers reading the document.
// The compressed copy was made in memory by gzipIfSmaller, so reading it back
// fails only on a bug; content returns nil then.
func (m rewrittenMetadata) content() []byte {
	if m.plain != nil || m.gzipped == nil {
		return m.plain
	}
	zr, err := gzip.NewReader(bytes.NewReader(m.gzipped))
	if err != nil {
		return nil
	}
	out := bytes.NewBuffer(make([]byte, 0, m.size))
	if _, err := io.Copy(out, zr); err != nil {
		return nil
	}
	return out.Bytes()
}

// identity returns m to be served without its gzip copy.
func (m rewrittenMetadata) identity() rewrittenMetadata {
	m.plain = m.content()
	m.gzipped = nil
	return m
}

// compact returns m as the cache keeps it: only the gzip copy when there is
// one.
func (m rewrittenMetadata) compact() rewrittenMetadata {
	if m.gzipped != nil {
		m.plain = nil
	}
	return m
}

// metadataETag returns the strong ETag of a rewritten document.
func metadataETag(out []byte) string {
	sum := sha256.Sum256(out)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// rewriteConfigNonce stands for the configuration a rewrite reads at startup,
// such as the cooldown rules, in ETags derived from a rewrite's inputs. A
// reloaded denylist needs no part in them: what it changes, the versions
// kept, is already one of the inputs. It changes on every start, so no ETag outlives the configuration it
// was derived under.
var rewriteConfigNonce = rand.Text()

// keptVersionsETag returns the strong ETag of a rewrite from what fixes its
// output: the upstream document's digest, the proxy URL and package name its
// download URLs carry, the versions cooldown and the denylist kept, and the
// startup configuration. Hashing these costs far less than hashing the
// rewritten document. Each field is length-prefixed, so different inputs never
// hash the same bytes.
func keptVersionsETag(digest, proxyURL, name string, kept []string) string {
	h := sha256.New()
	var length []byte
	for _, field := range append([]string{rewriteConfigNonce, digest, proxyURL, name}, slices.Sorted(slices.Values(kept))...) {
		length = binary.AppendUvarint(length[:0], uint64(len(field)))
		_, _ = h.Write(length)
		_, _ = io.WriteString(h, field)
	}
	return `"` + hex.EncodeToString(h.Sum(nil)) + `"`
}

// keepingRewrite rewrites a metadata document and reports the versions it
// kept. Together with the document they fix the rewrite's output.
type keepingRewrite func([]byte) ([]byte, []string, error)

// errSharedRewriteAbandoned is what waiters see if the caller running a
// shared rewrite panicked out of it.
var errSharedRewriteAbandoned = errors.New("shared metadata rewrite did not complete")

// newRewriteCache returns a cache holding up to maxBytes of rewritten output.
// A size of zero or less disables it.
func newRewriteCache(maxBytes int64) *rewriteCache {
	if maxBytes <= 0 {
		return nil
	}
	return &rewriteCache{
		maxBytes: maxBytes,
		order:    list.New(),
		entries:  make(map[string]*list.Element),
		inFlight: make(map[string]*inflightRewrite),
	}
}

// rewriteCacheKey identifies one rewrite: the ecosystem and proxy URL the
// handler rewrites for, the package, and the exact upstream bytes.
func rewriteCacheKey(ecosystem, proxyURL, name string, in []byte) string {
	sum := sha256.Sum256(in)
	return rewriteCacheKeyForDigest(ecosystem, proxyURL, name, "sha256:"+hex.EncodeToString(sum[:]))
}

// rewriteCacheKeyForDigest is rewriteCacheKey for upstream bytes known only by
// their digest, in the form the metadata cache records it.
func rewriteCacheKeyForDigest(ecosystem, proxyURL, name, digest string) string {
	return strings.Join([]string{ecosystem, proxyURL, name, digest}, "\x00")
}

// rewriteKey is the rewrite cache's key for the document with the given
// digest, or for in when the digest isn't known, as rewritten under the
// proxy's current denylist and cooldown exemptions. Entries rewritten under
// lists that have since been replaced are never found again and age out of
// the cache. Without either list the key is rewriteCacheKey's.
//
// current reports whether both lists are still the ones the key was made
// under. A rewrite that reads the denylist only after rewriteKey, and is
// cached only while current holds, was filtered by the denylist its key
// names: a reload in between leaves its output uncached.
func (p *Proxy) rewriteKey(ecosystem, proxyURL, name, digest string, in []byte) (key string, current func() bool) {
	// The fingerprint keyed by and the generation checked come from one
	// snapshot, so they name the same entries.
	generation := p.cooldownGeneration()
	snapshot := p.Denylist.Snapshot()
	exempt := p.CooldownExempt.Snapshot()
	current = func() bool {
		return p.cooldownGeneration() == generation && p.Denylist.Snapshot().Generation == snapshot.Generation &&
			p.CooldownExempt.Snapshot().Generation == exempt.Generation
	}
	if digest != "" {
		key = rewriteCacheKeyForDigest(ecosystem, proxyURL, name, digest)
	} else {
		key = rewriteCacheKey(ecosystem, proxyURL, name, in)
	}
	if generation != 0 {
		key += "\x00cooldown:" + strconv.FormatUint(generation, 10)
	}
	if snapshot.Fingerprint != "" {
		key += "\x00denylist:" + snapshot.Fingerprint
	}
	if exempt.Fingerprint != "" {
		key += "\x00exempt:" + exempt.Fingerprint
	}
	return key, current
}

// get returns the cached rewrite for key, if there is one.
func (c *rewriteCache) get(key string) (rewrittenMetadata, bool) {
	if c == nil {
		return rewrittenMetadata{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.lookup(key, c.clock())
	if !ok {
		return rewrittenMetadata{}, false
	}
	return e.rewrittenMetadata, true
}

// lookup returns the live entry for key and marks it recently used. An
// expired entry is dropped. Called with mu held.
func (c *rewriteCache) lookup(key string, now time.Time) (*rewriteEntry, bool) {
	el, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*rewriteEntry)
	if !e.expires.IsZero() && !now.Before(e.expires) {
		c.remove(el)
		return nil, false
	}
	c.order.MoveToFront(el)
	return e, true
}

func (c *rewriteCache) clock() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now()
}

// remove drops an entry. Called with mu held.
func (c *rewriteCache) remove(el *list.Element) {
	e := el.Value.(*rewriteEntry)
	c.order.Remove(el)
	delete(c.entries, e.key)
	c.size -= e.size()
}

// rewrite returns rewrite(in) with its ETag and gzip copy, from the cache
// when it can. A ttl above zero makes the result expire after that long.
// Callers must treat the returned bytes as read-only: a cached result is
// shared. A caller waiting on another's rewrite leaves when ctx ends; the
// rewrite itself always runs to completion, so the result is cached for the
// next request.
func (c *rewriteCache) rewrite(ctx context.Context, key string, in []byte, expiry func(start time.Time) time.Time, rewrite func([]byte) ([]byte, error)) (rewrittenMetadata, error) {
	return c.rewriteKeeping(ctx, key, in, expiry, nil, rewrite)
}

// rewriteKeeping is rewrite that caches the result only if keep, when given,
// reports true once the rewrite is done (see produce).
func (c *rewriteCache) rewriteKeeping(ctx context.Context, key string, in []byte, expiry func(start time.Time) time.Time, keep func() bool, rewrite func([]byte) ([]byte, error)) (rewrittenMetadata, error) {
	if c == nil {
		return rewriteWithETag(in, rewrite)
	}
	return c.produce(ctx, key, expiry, keep, func() (rewrittenMetadata, error) {
		return rewriteGzipped(in, rewrite)
	})
}

// produce is rewrite for a document that build makes with its validators
// and gzip copy. It caches the result only if keep, when given, reports true
// once build has returned; callers sharing the rewrite get the result either
// way.
func (c *rewriteCache) produce(ctx context.Context, key string, expiry func(start time.Time) time.Time, keep func() bool, build func() (rewrittenMetadata, error)) (rewrittenMetadata, error) {

	c.mu.Lock()
	if e, ok := c.lookup(key, c.clock()); ok {
		c.mu.Unlock()
		return e.rewrittenMetadata, nil
	}
	if f, ok := c.inFlight[key]; ok {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return rewrittenMetadata{}, ctx.Err()
		case <-f.done:
			return f.m, f.err
		}
	}
	f := &inflightRewrite{done: make(chan struct{}), err: errSharedRewriteAbandoned}
	c.inFlight[key] = f
	c.mu.Unlock()

	// expiry is given the time from before the rewrite, so an entry never
	// outlives the time its cooldown decisions were made at.
	start := c.clock()
	defer func() {
		c.mu.Lock()
		delete(c.inFlight, key)
		if f.err == nil && (keep == nil || keep()) {
			var expires time.Time
			if expiry != nil {
				expires = expiry(start)
			}
			c.add(&rewriteEntry{key: key, rewrittenMetadata: f.m.compact(), expires: expires})
		}
		c.mu.Unlock()
		close(f.done)
	}()
	f.m, f.err = build()
	return f.m, f.err
}

// rewriteWithETag runs rewrite and computes the ETag of what it returns.
func rewriteWithETag(in []byte, rewrite func([]byte) ([]byte, error)) (rewrittenMetadata, error) {
	out, err := rewrite(in)
	if err != nil {
		return rewrittenMetadata{}, err
	}
	return rewrittenMetadata{plain: out, metadataValidators: metadataValidators{etag: metadataETag(out)}, size: len(out)}, nil
}

// rewriteGzipped is rewriteWithETag with a gzip copy of the output.
func rewriteGzipped(in []byte, rewrite func([]byte) ([]byte, error)) (rewrittenMetadata, error) {
	m, err := rewriteWithETag(in, rewrite)
	if err == nil {
		m.gzipped = gzipIfSmaller(m.plain)
	}
	return m, err
}

// gzipIfSmaller returns body gzip-compressed, or nil when compressing does
// not make it smaller.
func gzipIfSmaller(body []byte) []byte {
	buf := getGzipBuffer()
	defer putGzipBuffer(buf)
	return gzipInto(buf, body)
}

// gzipInto is gzipIfSmaller compressing into buf, which the result doesn't
// share.
func gzipInto(buf *bytes.Buffer, body []byte) []byte {
	zw := getGzipWriter(buf)
	defer putGzipWriter(zw)
	if _, err := zw.Write(body); err != nil {
		return nil
	}
	if err := zw.Close(); err != nil || buf.Len() >= len(body) {
		return nil
	}
	return exactCopy(buf.Bytes())
}

// exactCopy copies b into a slice with no spare capacity, so a cache that
// counts entries by length holds what it counts. bytes.Clone may round the
// capacity up.
func exactCopy(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// gzipWriters holds gzip writers for reuse: each new one allocates about a
// megabyte of compressor state.
var gzipWriters sync.Pool

// gzipLevel is the compression the rewrite cache uses. Metadata documents
// come out about 8% larger than at the default level in about half the time,
// and each is compressed again whenever it changes upstream.
const gzipLevel = gzip.BestSpeed

func getGzipWriter(w io.Writer) *gzip.Writer {
	if zw, ok := gzipWriters.Get().(*gzip.Writer); ok {
		zw.Reset(w)
		return zw
	}
	zw, err := gzip.NewWriterLevel(w, gzipLevel)
	if err != nil {
		panic(err) // gzipLevel is a valid level
	}
	return zw
}

// gzipBuffers holds the buffers gzip output is assembled in before it is
// copied out at its exact size. Only buffers up to maxPooledGzipBuffer go
// back, so the pool doesn't keep the room a rare large document needed.
var gzipBuffers sync.Pool

const maxPooledGzipBuffer = 1 << 20

func getGzipBuffer() *bytes.Buffer {
	if buf, ok := gzipBuffers.Get().(*bytes.Buffer); ok {
		buf.Reset()
		return buf
	}
	return new(bytes.Buffer)
}

func putGzipBuffer(buf *bytes.Buffer) {
	if buf.Cap() <= maxPooledGzipBuffer {
		gzipBuffers.Put(buf)
	}
}

// putGzipWriter returns zw to the pool, detached from the buffer it wrote to
// so the pool does not keep that alive.
func putGzipWriter(zw *gzip.Writer) {
	zw.Reset(io.Discard)
	gzipWriters.Put(zw)
}

// add stores e and evicts least recently used entries until the cache is
// back under its limit. An entry larger than the whole cache is not stored.
// Called with mu held.
func (c *rewriteCache) add(e *rewriteEntry) {
	n := e.size()
	if n > c.maxBytes {
		return
	}
	if old, ok := c.entries[e.key]; ok {
		c.remove(old)
	}
	c.entries[e.key] = c.order.PushFront(e)
	c.size += n
	for c.size > c.maxBytes {
		c.remove(c.order.Back())
	}
}

// cachedRewrite rewrites a metadata document through the proxy's rewrite
// cache and returns it with its validators. digest identifies in when the
// metadata cache stored it, and is empty otherwise; when known it keys the
// cache, so the document isn't hashed again. rewrite reads the denylist when
// it runs; denied versions a caller read before belong in digest, as
// variantDigest puts them (see Proxy.rewriteKey).
//
// With cooldown on, the cached rewrite expires when the first version it
// held back leaves cooldown, and after p.cooldownRewriteTTL at the latest. Its
// ETag is the hash of its output, and it is dated like any other, so clients
// revalidate with either validator and get the gzip copy.
//
// Without the rewrite cache, cooldown rewrites run on every request and go
// undated: when digest is known their ETag comes from their inputs rather
// than from hashing each output again, and that ETag changes with every
// restart, so replicas would never agree on a date for it.
func (p *Proxy) cachedRewrite(ctx context.Context, ecosystem, proxyURL, name string, in []byte, digest string, rewrite keepingRewrite) (rewrittenMetadata, error) {
	rewriteOnly := func(b []byte) ([]byte, error) {
		out, _, err := rewrite(b)
		return out, err
	}
	if p.rewrites != nil {
		key, current := p.rewriteKey(ecosystem, proxyURL, name, digest, in)
		var expiry func(time.Time) time.Time
		if p.cooldownEnabled() {
			// Recording runs from before the rewrite until after it, so it
			// hears of every version the rewrite holds back.
			rec := p.watchCooldown()
			defer p.unwatchCooldown(rec)
			expiry = func(start time.Time) time.Time { return p.cooldownExpiry(rec, start) }
		}
		m, err := p.rewrites.rewriteKeeping(ctx, key, in, expiry, current, rewriteOnly)
		if err == nil {
			m.lastModified = p.metadataDate(ecosystem, proxyURL, name, m.etag)
		}
		return m, err
	}

	cooldown := p.cooldownEnabled()
	if cooldown && digest != "" {
		out, kept, err := rewrite(in)
		if err != nil {
			return rewrittenMetadata{}, err
		}
		return rewrittenMetadata{plain: out, metadataValidators: metadataValidators{etag: keptVersionsETag(digest, proxyURL, name, kept)}, size: len(out)}, nil
	}
	m, err := rewriteWithETag(in, rewriteOnly)
	if err == nil && !cooldown {
		m.lastModified = p.metadataDate(ecosystem, proxyURL, name, m.etag)
	}
	return m, err
}

// streamedRewrite rewrites a document stored in storage, through the
// proxy's rewrite cache, without holding the document or its rewrite in
// memory uncompressed. rewrite is given a way to open the stored document,
// as often as it needs to read it, and writes the rewritten document to w.
// The result is cached under the same key cachedRewrite uses for the
// document, and expires the same way with cooldown on. rewrite must read
// the denylist itself, not be given what the caller read before: only then
// does the result match the denylist its key was made under (see
// Proxy.rewriteKey).
//
// It returns errMetadataNotStored without the rewrite cache, which the
// result has to be kept in.
func (p *Proxy) streamedRewrite(ctx context.Context, ecosystem, proxyURL, name string, entry *records.MetadataEntry, variant []string, rewrite func(open func() (io.ReadCloser, error), w io.Writer) error) (rewrittenMetadata, error) {
	return p.rewriteStored(ctx, ecosystem, proxyURL, name, entry, variant, func(open func() (io.ReadCloser, error)) (rewrittenMetadata, error) {
		return gzipRewrite(func(w io.Writer) error { return rewrite(open, w) })
	})
}

// rewriteStored is streamedRewrite for a rewrite that build makes with its
// validators and gzip copy. build runs only when the rewrite isn't cached,
// so the stored document isn't read otherwise.
func (p *Proxy) rewriteStored(ctx context.Context, ecosystem, proxyURL, name string, entry *records.MetadataEntry, variant []string, build func(open func() (io.ReadCloser, error)) (rewrittenMetadata, error)) (rewrittenMetadata, error) {
	if p.rewrites == nil {
		return rewrittenMetadata{}, errMetadataNotStored
	}
	digest := entry.ContentDigest
	if len(variant) > 0 {
		digest = variantDigest(digest, nil, variant...)
	}
	key, current := p.rewriteKey(ecosystem, proxyURL, name, digest, nil)
	var expiry func(time.Time) time.Time
	if p.cooldownEnabled() {
		rec := p.watchCooldown()
		defer p.unwatchCooldown(rec)
		expiry = func(start time.Time) time.Time { return p.cooldownExpiry(rec, start) }
	}

	m, err := p.rewrites.produce(ctx, key, expiry, current, func() (rewrittenMetadata, error) {
		// The rewrite runs to completion for the cache even when the
		// caller leaves.
		readCtx := context.WithoutCancel(ctx)
		return build(func() (io.ReadCloser, error) { return p.openStoredMetadata(readCtx, entry) })
	})
	if err == nil {
		m.lastModified = p.metadataDate(ecosystem, proxyURL, name, m.etag)
	}
	return m, err
}

// gzipRewrite runs write and keeps what it writes gzip-compressed only, with
// the ETag and length of the uncompressed output.
func gzipRewrite(write func(w io.Writer) error) (rewrittenMetadata, error) {
	buf := getGzipBuffer()
	defer putGzipBuffer(buf)
	zw := getGzipWriter(buf)
	defer putGzipWriter(zw)
	sum := sha256.New()
	n := &countingWriter{w: io.Discard}
	if err := write(io.MultiWriter(zw, sum, n)); err != nil {
		return rewrittenMetadata{}, err
	}
	if err := zw.Close(); err != nil {
		return rewrittenMetadata{}, err
	}
	return rewrittenMetadata{
		metadataValidators: metadataValidators{etag: `"` + hex.EncodeToString(sum.Sum(nil)) + `"`},
		gzipped:            exactCopy(buf.Bytes()),
		size:               int(n.n),
	}, nil
}

// uncachedRewrite gives a rewrite made outside the cache its validators: an
// ETag of the output itself and, as cachedRewrite does, a date that replicas
// agree on.
func (p *Proxy) uncachedRewrite(ecosystem, proxyURL, name string, out []byte) rewrittenMetadata {
	v := metadataValidators{etag: metadataETag(out)}
	if !p.cooldownEnabled() {
		v.lastModified = p.metadataDate(ecosystem, proxyURL, name, v.etag)
	}
	return rewrittenMetadata{plain: out, metadataValidators: v, size: len(out)}
}

func (p *Proxy) cooldownEnabled() bool {
	return p.Cooldown != nil && p.Cooldown.Enabled()
}

// storedRewrite returns the cached rewrite of the metadata stored for
// ecosystem and cacheKey, when that metadata is still within its TTL and a
// rewrite of it is cached and has not expired. It reads only the cache row,
// never the stored document, so a repeated request for a large packument
// costs a database lookup instead of reading and hashing the whole document
// again. When it reports false the caller takes the usual fetch and rewrite
// path.
func (p *Proxy) storedRewrite(ecosystem, cacheKey, proxyURL, name string) (rewrittenMetadata, bool) {
	m, _, ok := p.storedRewriteVariant(ecosystem, cacheKey, proxyURL, name, nil)
	return m, ok
}

// storedRewriteVariant is storedRewrite for a rewrite whose output depends on
// more than the stored document. variant is given the stored content type
// and returns the rest of what the rewrite depends on, as passed to
// variantDigest; nil means nothing else. It also returns the stored content
// type, as a fetch of the document would.
func (p *Proxy) storedRewriteVariant(ecosystem, cacheKey, proxyURL, name string, variant func(contentType string) []string) (rewrittenMetadata, string, bool) {
	if p.rewrites == nil {
		return rewrittenMetadata{}, "", false
	}
	if !p.CacheMetadata || p.DB == nil || p.MetadataTTL <= 0 {
		return rewrittenMetadata{}, "", false
	}
	entry, err := p.DB.GetMetadataCache(ecosystem, cacheKey)
	if err != nil || entry == nil || entry.ContentDigest == "" || entry.ContentEncoding != "" {
		return rewrittenMetadata{}, "", false
	}
	if entry.FetchedAt.IsZero() || time.Since(entry.FetchedAt) >= p.MetadataTTL {
		return rewrittenMetadata{}, "", false
	}
	contentType := contentTypeJSON
	if entry.ContentType != "" {
		contentType = entry.ContentType
	}
	digest := entry.ContentDigest
	if variant != nil {
		digest = variantDigest(digest, nil, variant(contentType)...)
	}
	key, _ := p.rewriteKey(ecosystem, proxyURL, name, digest, nil)
	m, ok := p.rewrites.get(key)
	if !ok {
		return rewrittenMetadata{}, "", false
	}
	m.lastModified = p.metadataDate(ecosystem, proxyURL, name, m.etag)
	metrics.RecordMetadataCacheHit(ecosystem, m.size)
	p.recordMetadataRead(entry)
	return m, contentType, true
}

// variantDigest returns a digest for a rewrite of in that also depends on
// parts, such as the content type or the versions a filter removes, so that
// rewrites differing in them are cached apart. digest is in's digest as the
// metadata cache records it, or empty to hash in. Passed to cachedRewrite in
// place of the document's digest, it keeps the metadata date keyed by the
// package alone.
func variantDigest(digest string, in []byte, parts ...string) string {
	if digest == "" {
		sum := sha256.Sum256(in)
		digest = "sha256:" + hex.EncodeToString(sum[:])
	}
	h := sha256.New()
	var length []byte
	for _, part := range parts {
		length = binary.AppendUvarint(length[:0], uint64(len(part)))
		_, _ = h.Write(length)
		_, _ = io.WriteString(h, part)
	}
	return digest + "+" + hex.EncodeToString(h.Sum(nil))
}

// serveRewrittenMetadata writes rewritten metadata with its validators, or
// 304 Not Modified when they show the client's copy is current. A client
// accepting gzip gets the compressed copy when there is one. Being another
// representation, it has an ETag of its own.
func serveRewrittenMetadata(w http.ResponseWriter, r *http.Request, m rewrittenMetadata) {
	serveRewrittenMetadataAs(w, r, m, contentTypeJSON)
}

// serveRewrittenMetadataAs is serveRewrittenMetadata for a document of
// another content type.
func serveRewrittenMetadataAs(w http.ResponseWriter, r *http.Request, m rewrittenMetadata, contentType string) {
	serveRewrittenMetadataEncoded(w, r, m, contentType, true)
}

// serveRewrittenMetadataIdentityAs is serveRewrittenMetadataAs without the gzip copy.
func serveRewrittenMetadataIdentityAs(w http.ResponseWriter, r *http.Request, m rewrittenMetadata, contentType string) {
	serveRewrittenMetadataEncoded(w, r, m, contentType, false)
}

func serveRewrittenMetadataEncoded(w http.ResponseWriter, r *http.Request, m rewrittenMetadata, contentType string, allowGzip bool) {
	etag := m.etag
	compressed := allowGzip && m.gzipped != nil && acceptsGzip(r)
	if compressed {
		etag = gzipETag(m.etag)
	}
	if allowGzip {
		ensureVary(w.Header(), headerAcceptEncoding)
	}
	w.Header().Set(headerETag, etag)
	if !m.lastModified.IsZero() {
		w.Header().Set(headerLastModified, m.lastModified.UTC().Format(http.TimeFormat))
	}
	if notModified(r, etag, m.lastModified) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set(headerContentType, contentType)
	if compressed {
		w.Header().Set(headerContentEncoding, "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(m.gzipped)
		return
	}
	if m.plain == nil && m.gzipped != nil {
		// Decompressed as it is sent, rather than into a copy of the
		// whole document.
		zr, err := gzip.NewReader(bytes.NewReader(m.gzipped))
		if err != nil {
			http.Error(w, "failed to read cached metadata", http.StatusInternalServerError)
			return
		}
		w.Header().Set(headerContentLength, strconv.Itoa(m.size))
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, zr)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(m.plain)
}

// ensureVary adds field to the Vary header unless it is listed already.
func ensureVary(header http.Header, field string) {
	for _, value := range header.Values("Vary") {
		for listed := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(listed), field) {
				return
			}
		}
	}
	header.Add("Vary", field)
}

// gzipETag returns the ETag of the gzip representation of the document
// whose ETag is etag.
func gzipETag(etag string) string {
	return strings.TrimSuffix(etag, `"`) + `-gzip"`
}

// acceptsGzip reports whether the request's Accept-Encoding allows a gzip
// response: gzip or x-gzip, or else "*", with a quality above zero.
func acceptsGzip(r *http.Request) bool {
	wildcard := false
	for _, value := range r.Header.Values(headerAcceptEncoding) {
		for coding := range strings.SplitSeq(value, ",") {
			name, params, _ := strings.Cut(coding, ";")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "gzip", "x-gzip":
				return codingQualityPositive(params)
			case "*":
				wildcard = codingQualityPositive(params)
			}
		}
	}
	return wildcard
}

// codingQualityPositive reports whether an Accept-Encoding entry's
// parameters give it a quality above zero. No q parameter means 1.
func codingQualityPositive(params string) bool {
	for param := range strings.SplitSeq(params, ";") {
		key, value, _ := strings.Cut(param, "=")
		if strings.TrimSpace(key) != "q" {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		return err == nil && q > 0
	}
	return true
}

// notModified reports whether a conditional request's validators match.
// If-Modified-Since only counts when the request has no If-None-Match.
func notModified(r *http.Request, etag string, lastModified time.Time) bool {
	if header := r.Header.Get("If-None-Match"); header != "" {
		return ifNoneMatchHits(header, etag)
	}
	if lastModified.IsZero() {
		return false
	}
	since, err := http.ParseTime(r.Header.Get("If-Modified-Since"))
	return err == nil && !lastModified.Truncate(time.Second).After(since)
}

// SetMetadataRewriteCacheSize enables the cache of rewritten metadata with
// room for maxBytes of output. Zero or less disables it.
func (p *Proxy) SetMetadataRewriteCacheSize(maxBytes int64) {
	p.rewrites = newRewriteCache(maxBytes)
	if p.rewrites != nil {
		p.rewrites.now = p.clock
	}
}

func (p *Proxy) cooldownGeneration() uint64 {
	if live, ok := p.Cooldown.(interface{ Generation() uint64 }); ok {
		return live.Generation()
	}
	return 0
}
