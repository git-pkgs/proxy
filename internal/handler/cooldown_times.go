package handler

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxTimedPublishEntries = 512
	maxTimedPublishBytes   = 16 << 20
	minPublishTimesBytes   = 128
	publishTimeEntryBytes  = 128
)

type timedPublishKey struct {
	ecosystem string
	upstream  string
	digest    [sha256.Size]byte
}

type timedPublishEntry struct {
	key       timedPublishKey
	published publishTimes
	bytes     int64
}

// timedPublishCache reuses immutable publishTimes maps across warm requests
// when both the upstream URL and SHA-256 digest of the times document match.
type timedPublishCache struct {
	mu      sync.Mutex
	entries map[timedPublishKey]*list.Element
	order   *list.List
	bytes   int64
}

func estimatePublishTimesBytes(m publishTimes) int64 {
	var total int64
	for version := range m {
		total += publishTimeEntryBytes + int64(len(version))
	}
	return max(minPublishTimesBytes, total)
}

func (c *timedPublishCache) get(key timedPublishKey) (publishTimes, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*timedPublishEntry).published, true
	}
	return nil, false
}

func (c *timedPublishCache) put(key timedPublishKey, parsed publishTimes) publishTimes {
	entryBytes := estimatePublishTimesBytes(parsed)
	if entryBytes > maxTimedPublishBytes {
		return parsed
	}
	// Copy into a map sized to the unique keys so parsers that hint make(map, len(input))
	// do not retain oversized hash buckets on duplicate-heavy documents.
	compact := make(publishTimes, len(parsed))
	maps.Copy(compact, parsed)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[timedPublishKey]*list.Element)
		c.order = list.New()
	}
	if elem, ok := c.entries[key]; ok {
		old := elem.Value.(*timedPublishEntry)
		c.bytes -= old.bytes
		old.published = compact
		old.bytes = entryBytes
		c.bytes += entryBytes
		c.order.MoveToFront(elem)
	} else {
		elem := c.order.PushFront(&timedPublishEntry{
			key:       key,
			published: compact,
			bytes:     entryBytes,
		})
		c.entries[key] = elem
		c.bytes += entryBytes
	}
	for len(c.entries) > maxTimedPublishEntries || c.bytes > maxTimedPublishBytes {
		back := c.order.Back()
		if back == nil {
			break
		}
		evicted := c.order.Remove(back).(*timedPublishEntry)
		delete(c.entries, evicted.key)
		c.bytes -= evicted.bytes
	}
	return compact
}

// publishTimes maps each version a times document lists to its publish
// time. A version whose time didn't parse maps to the zero time and is let
// through.
type publishTimes map[string]time.Time

// lookupPublishTime reads version's publish time for a download. A
// document clients read, cached within metadata_ttl or served stale, that
// doesn't list the version can predate it, so both documents are fetched
// again, as readListed does. One that lists it brought the times document up
// to date already (fetchTimedMetadata).
func (p *Proxy) lookupPublishTime(ctx context.Context, t timedMetadata, version string, listed func(metadataResult) ([]string, error)) (time.Time, bool, bool, error) {
	published, ok, withholdUnknown, docs, err := p.readPublishTime(ctx, t, version, listed, false)
	if err != nil || ok || withholdUnknown || slices.Contains(docs.versions, version) || !docs.doc.fromCache && !docs.doc.stale {
		return published, ok, withholdUnknown, err
	}
	published, ok, withholdUnknown, _, err = p.readPublishTime(ctx, t, version, listed, true)
	return published, ok, withholdUnknown, err
}

func (p *Proxy) readPublishTime(ctx context.Context, t timedMetadata, version string, listed func(metadataResult) ([]string, error), refetch bool) (time.Time, bool, bool, timedDocuments, error) {
	var versions []string
	docs, err := p.fetchTimedMetadataFor(ctx, t, func(doc metadataResult) ([]string, error) {
		var err error
		versions, err = listed(doc)
		return versions, err
	}, refetch)
	docs.versions = versions
	switch {
	case docs.doc.err != nil:
		return time.Time{}, false, false, docs, docs.doc.err
	case docs.times.err != nil:
		return time.Time{}, false, false, docs, docs.times.err
	case err != nil:
		return time.Time{}, false, false, docs, err
	}
	published, ok := docs.published[version]
	withholdUnknown := !ok && docs.withholdUnknown && slices.Contains(versions, version)
	return published, ok && !published.IsZero(), withholdUnknown, docs, nil
}

// timedMetadata describes metadata whose publish times live in a second
// document, as with the RubyGems compact index and the versions API, or a
// Hex package and the Hex HTTP API. Both are read through the metadata cache.
type timedMetadata struct {
	ecosystem string
	// docKey and docURL are the cache key and upstream URL of the document
	// clients read. They match the plain metadata path's, so both share one
	// cached copy.
	docKey, docURL string
	// timesKey and timesURL are those of the document with publish times.
	timesKey, timesURL string
	timesAccept        string
	parseTimes         func([]byte) (publishTimes, error)
}

// timedDocuments is what fetchTimedMetadata hands back. published is read
// from times and is nil when times.err is set.
type timedDocuments struct {
	doc       metadataResult
	times     metadataResult
	published publishTimes
	// withholdUnknown is set when doc lists versions the times document
	// doesn't, and that document is a stale copy: those versions are newer
	// than the copy, so they are left out rather than let through.
	withholdUnknown bool
	// versions are the versions doc lists, as readPublishTime read them.
	versions []string
}

// fetchTimedMetadata fetches both documents concurrently. The document
// clients read is fetched as the plain metadata path fetches it, with
// identity encoding and Accept */*.
//
// Each document has its own TTL, so a cached times document can be older
// than the document it is used to filter, and miss versions published in
// between. Those versions would be let through as having no publish time.
// listed returns the versions the document lists; when some are missing
// from a times document read from the cache, the times document is fetched
// again before filtering.
func (p *Proxy) fetchTimedMetadata(ctx context.Context, t timedMetadata, listed func(metadataResult) ([]string, error)) (timedDocuments, error) {
	return p.fetchTimedMetadataFor(ctx, t, listed, false)
}

// fetchTimedMetadataFor is fetchTimedMetadata, fetching both documents again
// from upstream when refetch is set (refetchLacking).
func (p *Proxy) fetchTimedMetadataFor(ctx context.Context, t timedMetadata, listed func(metadataResult) ([]string, error), refetch bool) (timedDocuments, error) {
	var res timedDocuments
	var published publishTimes
	validate := func(body []byte) error {
		parsed, err := p.parsePublishTimes(t, body)
		if err != nil {
			return err
		}
		published = parsed
		return nil
	}

	done := make(chan struct{})
	lookup := p.lookupMetadata
	if refetch {
		lookup = p.refetchLacking
	}
	go func() {
		defer close(done)
		res.times = lookup(ctx, t.ecosystem, t.timesKey, t.timesURL, t.timesAccept, "", validate)
	}()
	res.doc = lookup(ctx, t.ecosystem, t.docKey, t.docURL, "*/*", "identity", nil)
	<-done

	if res.doc.err != nil || res.times.err != nil {
		return res, nil
	}
	versions, err := listed(res.doc)
	if err != nil {
		return res, err
	}
	unknown := func() bool {
		for _, v := range versions {
			if _, ok := published[v]; !ok {
				return true
			}
		}
		return false
	}
	if unknown() && res.times.fromCache {
		p.Logger.Info("cooldown: publish times older than metadata, fetching them again",
			"ecosystem", t.ecosystem, "key", t.timesKey)
		res.times = p.refreshMetadata(ctx, t.ecosystem, t.timesKey, t.timesURL, t.timesAccept, "", validate)
		if res.times.err != nil {
			return res, nil
		}
	}
	res.published = published
	res.withholdUnknown = res.times.stale && unknown()
	return res, nil
}

// parsePublishTimes reads the publish times from body, t's times document,
// reusing the times parsed from the same bytes before.
func (p *Proxy) parsePublishTimes(t timedMetadata, body []byte) (publishTimes, error) {
	cache := &p.sharedProxy().timedPublish
	key := timedPublishKey{
		ecosystem: t.ecosystem,
		upstream:  t.timesURL,
		digest:    sha256.Sum256(body),
	}
	if cached, ok := cache.get(key); ok {
		return cached, nil
	}
	parsed, err := t.parseTimes(body)
	if err != nil {
		return nil, err
	}
	return cache.put(key, parsed), nil
}

// rewriteDigest identifies the inputs of a cooldown rewrite for the rewrite
// cache: both documents and whether unknown versions are withheld.
func (d timedDocuments) rewriteDigest() string {
	h := sha256.New()
	for _, res := range []metadataResult{d.doc, d.times} {
		digest := res.digest
		if digest == "" {
			sum := sha256.Sum256(res.body)
			digest = "sha256:" + hex.EncodeToString(sum[:])
		}
		_, _ = fmt.Fprintf(h, "%d:%s", len(digest), digest)
	}
	_, _ = fmt.Fprintf(h, "%t", d.withholdUnknown)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// decodedMetadataBody returns res's body without its Content-Encoding. The
// documents are fetched with identity encoding, so an upstream that sends
// gzip anyway is the only case to handle.
func (p *Proxy) decodedMetadataBody(res metadataResult) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(res.contentEncoding)) {
	case "", "identity":
		return res.body, nil
	}
	in, err := decodedMetadataReader(io.NopCloser(bytes.NewReader(res.body)), res.contentEncoding)
	if err != nil {
		return nil, err
	}
	defer func() { _ = in.Close() }()
	return p.ReadMetadata(in)
}

// decodedMetadataReader reads in without its Content-Encoding. Closing it
// closes in, which is closed already when it returns an error.
func decodedMetadataReader(in io.ReadCloser, contentEncoding string) (io.ReadCloser, error) {
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
		return in, nil
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(in)
		if err != nil {
			_ = in.Close()
			return nil, err
		}
		return &gunzipReader{Reader: zr, in: in}, nil
	default:
		_ = in.Close()
		return nil, fmt.Errorf("unsupported content encoding %q", contentEncoding)
	}
}

// gunzipReader reads the gzip stream in decompressed. At its end it reads
// in to the end as well, where a stored document's digest is checked.
type gunzipReader struct {
	*gzip.Reader
	in io.ReadCloser
}

func (g *gunzipReader) Read(b []byte) (int, error) {
	n, err := g.Reader.Read(b)
	if errors.Is(err, io.EOF) {
		if _, drainErr := io.Copy(io.Discard, g.in); drainErr != nil {
			return n, drainErr
		}
	}
	return n, err
}

func (g *gunzipReader) Close() error { return g.in.Close() }
