package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchTimedMetadataReusesParsedPublishTimes(t *testing.T) {
	u := newCooldownCountingUpstream(t)
	otherUpstream := newCooldownCountingUpstream(t)
	proxy := cooldownCacheProxy(t, u)

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	v1JSON := fmt.Appendf(nil, `[{"number":"1.0.0","created_at":%q}]`, t1.Format(time.RFC3339))
	docV1 := []byte("---\n1.0.0 |checksum:aaa\n")
	u.set("/info/demo", docV1)
	u.set("/api/v1/versions/demo.json", v1JSON)
	otherUpstream.set("/info/demo", docV1)
	otherUpstream.set("/api/v1/versions/demo.json", v1JSON)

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
	otherMeta.docKey = "other/info/demo"
	otherMeta.docURL = otherUpstream.URL + "/info/demo"
	otherMeta.timesKey = "other/api/v1/versions/demo.json"
	otherMeta.timesURL = otherUpstream.URL + "/api/v1/versions/demo.json"
	docs, err = proxy.fetchTimedMetadata(context.Background(), otherMeta, listed)
	if err != nil || docs.doc.err != nil || docs.times.err != nil {
		t.Fatalf("different upstream fetch failed: err=%v doc=%v times=%v", err, docs.doc.err, docs.times.err)
	}
	if !docs.published["1.0.0"].Equal(t1) {
		t.Fatalf("other upstream 1.0.0 published = %v, want %v", docs.published["1.0.0"], t1)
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

	// Malformed changed bytes still fail validation through fetchTimedMetadata and are not cached.
	badBody := []byte("{bad")
	badKey := timedPublishKey{ecosystem: "gem", upstream: meta.timesURL, digest: sha256.Sum256(badBody)}
	if _, ok := proxy.timedPublish.get(badKey); ok {
		t.Fatal("malformed body present before parse")
	}
	u.set("/api/v1/versions/demo.json", badBody)
	docs, err = proxy.fetchTimedMetadata(context.Background(), meta, func(metadataResult) ([]string, error) {
		return []string{"1.0.0", "2.0.0", "3.0.0"}, nil
	})
	if err != nil {
		t.Fatalf("unexpected outer error on malformed refresh: %v", err)
	}
	requireStaleTimes(t, docs, "2.0.0", t2)
	if _, ok := proxy.timedPublish.get(badKey); ok {
		t.Fatal("malformed body should not be cached")
	}

	// Uncached malformed document on first fetch fails directly via fetchTimedMetadata.
	badMeta := meta
	badMeta.docKey = "info/bad"
	badMeta.docURL = u.URL + "/info/bad"
	badMeta.timesKey = "api/v1/versions/bad.json"
	badMeta.timesURL = u.URL + "/api/v1/versions/bad.json"
	u.set("/info/bad", docV1)
	u.set("/api/v1/versions/bad.json", badBody)
	badFirstKey := timedPublishKey{ecosystem: "gem", upstream: badMeta.timesURL, digest: sha256.Sum256(badBody)}
	docs, err = proxy.fetchTimedMetadata(context.Background(), badMeta, listed)
	if err != nil {
		t.Fatalf("unexpected outer error on uncached malformed fetch: %v", err)
	}
	if docs.times.err == nil {
		t.Fatal("expected malformed body to fail validation")
	}
	if _, ok := proxy.timedPublish.get(badFirstKey); ok {
		t.Fatal("malformed body should not be cached")
	}
}

func requireStaleTimes(t *testing.T, docs timedDocuments, version string, want time.Time) {
	t.Helper()
	if docs.times.err != nil || !docs.times.stale || !docs.withholdUnknown || !docs.published[version].Equal(want) {
		t.Fatalf("err=%v stale=%t withholdUnknown=%t %s=%v, want the stale copy with %s at %v",
			docs.times.err, docs.times.stale, docs.withholdUnknown, version, docs.published[version], version, want)
	}
}

func TestTimedPublishCacheCompactsDuplicateHeavyMap(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	const dupCount = 5000
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i := range dupCount {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, `{"number":"1.0.0","created_at":%q}`, t1.Format(time.RFC3339))
	}
	buf.WriteByte(']')

	parsed, err := parseGemVersions(buf.Bytes())
	if err != nil {
		t.Fatalf("parseGemVersions failed: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("len(parsed) = %d, want 1", len(parsed))
	}

	var c timedPublishCache
	key := timedPublishKey{
		ecosystem: "gem",
		upstream:  "https://rubygems.org/api/v1/versions/dup.json",
		digest:    sha256.Sum256(buf.Bytes()),
	}
	stored := c.put(key, parsed)
	if reflect.ValueOf(stored).Pointer() == reflect.ValueOf(parsed).Pointer() {
		t.Fatal("put stored the caller's over-allocated map instead of a compacted copy")
	}
	got, ok := c.get(key)
	if !ok {
		t.Fatal("expected compacted map in cache")
	}
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(stored).Pointer() {
		t.Fatal("get did not return the compacted map")
	}
	if !got["1.0.0"].Equal(t1) {
		t.Fatalf("got[1.0.0] = %v, want %v", got["1.0.0"], t1)
	}
	wantBytes := int64(publishTimeEntryBytes + len("1.0.0"))
	if c.bytes != wantBytes {
		t.Fatalf("c.bytes = %d, want %d", c.bytes, wantBytes)
	}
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

func makeBenchGemTimes(versions int) []byte {
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i := range versions {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf,
			`{"number":"1.0.%d","created_at":%q,"platform":"ruby","sha":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`,
			i, base.Add(time.Duration(i)*24*time.Hour).Format(time.RFC3339),
		)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

func makeBenchHexTimes(releases int) []byte {
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	buf.WriteString(`{"name":"demo","releases":[`)
	for i := range releases {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf,
			`{"version":"1.0.%d","inserted_at":%q,"url":"https://hex.pm/api/packages/demo/releases/1.0.%d"}`,
			i, base.Add(time.Duration(i)*24*time.Hour).Format(time.RFC3339), i,
		)
	}
	buf.WriteString(`]}`)
	return buf.Bytes()
}

type timedBenchItem struct {
	ecosystem string
	upstream  string
	body      []byte
	parse     func([]byte) (publishTimes, error)
}

func makeTimedBenchItems(pkgCount int, gemDocs, hexDocs [][]byte) []timedBenchItem {
	items := make([]timedBenchItem, pkgCount)
	for i := range pkgCount {
		if i%2 == 0 {
			items[i] = timedBenchItem{
				ecosystem: "gem",
				upstream:  fmt.Sprintf("https://rubygems.org/api/v1/versions/gem-%d.json", i),
				body:      gemDocs[i%len(gemDocs)],
				parse:     parseGemVersions,
			}
			continue
		}
		items[i] = timedBenchItem{
			ecosystem: "hex",
			upstream:  fmt.Sprintf("https://hex.pm/api/packages/hex-%d", i),
			body:      hexDocs[i%len(hexDocs)],
			parse:     parseHexReleases,
		}
	}
	return items
}

func benchCachedTimedItems(b *testing.B, items []timedBenchItem) {
	var cache timedPublishCache
	for _, it := range items {
		key := timedPublishKey{ecosystem: it.ecosystem, upstream: it.upstream, digest: sha256.Sum256(it.body)}
		parsed, err := it.parse(it.body)
		if err != nil {
			b.Fatal(err)
		}
		cache.put(key, parsed)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		it := items[i%len(items)]
		key := timedPublishKey{ecosystem: it.ecosystem, upstream: it.upstream, digest: sha256.Sum256(it.body)}
		if _, ok := cache.get(key); !ok {
			parsed, err := it.parse(it.body)
			if err != nil {
				b.Fatal(err)
			}
			cache.put(key, parsed)
		}
	}
}

func BenchmarkTimedPublishLookup(b *testing.B) {
	// Mix of small (20), medium (100), and large (600) version histories across gem and hex.
	gemDocs := [][]byte{makeBenchGemTimes(20), makeBenchGemTimes(100), makeBenchGemTimes(600)}
	hexDocs := [][]byte{makeBenchHexTimes(20), makeBenchHexTimes(100), makeBenchHexTimes(600)}

	for _, pkgCount := range []int{64, 256, 600} {
		items := makeTimedBenchItems(pkgCount, gemDocs, hexDocs)
		b.Run(fmt.Sprintf("cached/pkgs=%d", pkgCount), func(b *testing.B) {
			benchCachedTimedItems(b, items)
		})
		b.Run(fmt.Sprintf("uncached/pkgs=%d", pkgCount), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				it := items[i%len(items)]
				if _, err := it.parse(it.body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
