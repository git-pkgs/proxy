package handler

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchTimedMetadataReusesParsedPublishTimes(t *testing.T) {
	u := newCooldownCountingUpstream(t)
	proxy := cooldownCacheProxy(t, u)

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	v1JSON := fmt.Appendf(nil, `[{"number":"1.0.0","created_at":%q}]`, t1.Format(time.RFC3339))
	u.set("/info/demo", []byte("---\n1.0.0 |checksum:aaa\n"))
	u.set("/api/v1/versions/demo.json", v1JSON)

	var parses atomic.Int32
	meta := timedMetadata{
		ecosystem:   "gem",
		docKey:      "info/demo",
		docURL:      u.URL + "/info/demo",
		timesKey:    "api/v1/versions/demo.json",
		timesURL:    u.URL + "/api/v1/versions/demo.json",
		timesAccept: contentTypeJSON,
		parseTimes: func(body []byte) (publishTimes, error) {
			parses.Add(1)
			return parseGemVersions(body)
		},
	}
	listed := func(metadataResult) ([]string, error) {
		return []string{"1.0.0"}, nil
	}

	// First request parses once.
	docs, err := proxy.fetchTimedMetadata(context.Background(), meta, listed)
	if err != nil || docs.doc.err != nil || docs.times.err != nil {
		t.Fatalf("first fetch failed: err=%v doc=%v times=%v", err, docs.doc.err, docs.times.err)
	}
	if !docs.published["1.0.0"].Equal(t1) {
		t.Fatalf("1.0.0 published = %v, want %v", docs.published["1.0.0"], t1)
	}
	if got := parses.Load(); got != 1 {
		t.Fatalf("first parses = %d, want 1", got)
	}

	// Warm requests within TTL with the same upstream and bytes reuse the parsed map.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			gotDocs, gotErr := proxy.fetchTimedMetadata(context.Background(), meta, listed)
			if gotErr != nil || gotDocs.doc.err != nil || gotDocs.times.err != nil {
				t.Errorf("warm fetch failed: err=%v doc=%v times=%v", gotErr, gotDocs.doc.err, gotDocs.times.err)
				return
			}
			if !gotDocs.published["1.0.0"].Equal(t1) {
				t.Errorf("warm published[1.0.0] = %v, want %v", gotDocs.published["1.0.0"], t1)
			}
		})
	}
	wg.Wait()
	if got := parses.Load(); got != 1 {
		t.Fatalf("parses after warm requests = %d, want 1", got)
	}

	// Same bytes from a different upstream URL must not reuse the cached parse.
	otherMeta := meta
	otherMeta.timesURL = "https://other-upstream.invalid/api/v1/versions/demo.json"
	if err := validateOrDirect(t, proxy, otherMeta, v1JSON); err != nil {
		t.Fatalf("different upstream validation failed: %v", err)
	}
	if got := parses.Load(); got != 2 {
		t.Fatalf("parses with different upstream = %d, want 2", got)
	}

	// Changed document contents invalidate the entry and still validate new bytes.
	v2JSON := fmt.Appendf(nil, `[{"number":"1.0.0","created_at":%q},{"number":"2.0.0","created_at":%q}]`,
		t1.Format(time.RFC3339), t2.Format(time.RFC3339))
	u.set("/api/v1/versions/demo.json", v2JSON)
	docs, err = proxy.fetchTimedMetadata(context.Background(), meta, func(metadataResult) ([]string, error) {
		return []string{"1.0.0", "2.0.0"}, nil
	})
	if err != nil || docs.doc.err != nil || docs.times.err != nil {
		t.Fatalf("missing version refresh failed: err=%v doc=%v times=%v", err, docs.doc.err, docs.times.err)
	}
	if !docs.published["2.0.0"].Equal(t2) {
		t.Fatalf("refreshed 2.0.0 published = %v, want %v", docs.published["2.0.0"], t2)
	}
	if got := parses.Load(); got != 3 {
		t.Fatalf("parses after refresh with new document = %d, want 3", got)
	}

	// Malformed changed bytes still fail validation and are not cached.
	badKey := timedPublishKey{ecosystem: "gem", upstream: meta.timesURL, digest: sha256.Sum256([]byte("{bad"))}
	if _, ok := proxy.timedPublish.get(badKey); ok {
		t.Fatal("malformed body present before parse")
	}
	if err := validateOrDirect(t, proxy, meta, []byte("{bad")); err == nil {
		t.Fatal("expected malformed bytes to fail validation")
	}
	if _, ok := proxy.timedPublish.get(badKey); ok {
		t.Fatal("malformed body should not be cached")
	}
}

func validateOrDirect(t *testing.T, p *Proxy, meta timedMetadata, body []byte) error {
	t.Helper()
	cache := &p.sharedProxy().timedPublish
	key := timedPublishKey{ecosystem: meta.ecosystem, upstream: meta.timesURL, digest: sha256.Sum256(body)}
	if _, ok := cache.get(key); ok {
		return nil
	}
	parsed, err := meta.parseTimes(body)
	if err != nil {
		return err
	}
	cache.put(key, parsed)
	return nil
}

func TestTimedPublishCacheEviction(t *testing.T) {
	var c timedPublishCache
	for i := range maxTimedPublishEntries + 10 {
		key := timedPublishKey{
			ecosystem: "gem",
			upstream:  fmt.Sprintf("https://rubygems.org/api/v1/versions/pkg-%d.json", i),
			digest:    sha256.Sum256(fmt.Appendf(nil, "doc-%d", i)),
		}
		c.put(key, publishTimes{"1.0.0": time.Unix(int64(i), 0).UTC()})
	}
	if got := len(c.entries); got != maxTimedPublishEntries {
		t.Fatalf("len(entries) = %d, want %d", got, maxTimedPublishEntries)
	}
	oldest := timedPublishKey{
		ecosystem: "gem",
		upstream:  "https://rubygems.org/api/v1/versions/pkg-0.json",
		digest:    sha256.Sum256([]byte("doc-0")),
	}
	if _, ok := c.get(oldest); ok {
		t.Fatal("expected oldest entry to be evicted")
	}

	// Giant map beyond byte budget is skipped cleanly without clearing valid entries.
	huge := make(publishTimes, maxTimedPublishBytes/publishTimeEntryBytes+10)
	for i := range maxTimedPublishBytes/publishTimeEntryBytes + 10 {
		huge[fmt.Sprintf("1.0.%d", i)] = time.Unix(int64(i), 0).UTC()
	}
	c.put(oldest, huge)
	if _, ok := c.get(oldest); ok {
		t.Fatal("oversized map should not be cached")
	}

	// Retained version strings count toward the byte budget for admission and eviction.
	var sized timedPublishCache
	oversizedKey := strings.Repeat("v", maxTimedPublishBytes)
	sized.put(oldest, publishTimes{oversizedKey: time.Unix(1, 0).UTC()})
	if _, ok := sized.get(oldest); ok {
		t.Fatal("entry with oversized version string should not be cached")
	}
	oneMiB := strings.Repeat("a", 1<<20)
	for i := range 20 {
		key := timedPublishKey{
			ecosystem: "gem",
			upstream:  fmt.Sprintf("https://rubygems.org/api/v1/versions/large-%d.json", i),
			digest:    sha256.Sum256(fmt.Appendf(nil, "large-%d", i)),
		}
		sized.put(key, publishTimes{fmt.Sprintf("%s-%d", oneMiB, i): time.Unix(int64(i), 0).UTC()})
	}
	if sized.bytes > maxTimedPublishBytes {
		t.Fatalf("sized.bytes = %d, exceeds budget %d", sized.bytes, maxTimedPublishBytes)
	}
	if got := len(sized.entries); got >= 16 {
		t.Fatalf("len(sized.entries) = %d, expected byte-budget eviction below 16", got)
	}
}
