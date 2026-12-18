// Package metrics is what the handlers, the git cache and the scanners call
// to count what they do. It imports no metrics library: the calls go to the
// Recorder a program registers, and to nothing when it registers none.
//
// internal/metrics/prom holds the Prometheus metrics and registers itself
// when imported, which internal/server does.
package metrics

import (
	"sync/atomic"
	"time"
)

// Values of the kind label on the cache hit and miss counters. Artifacts and
// metadata are separate caches with very different costs, so a hit on one
// says nothing about the other.
const (
	CacheKindArtifact = "artifact"
	CacheKindMetadata = "metadata"
)

// FailureDetail is what a failure counter's call site knows beyond the
// counter's labels: which artifact failed, where it came from or was going,
// and why. Every field is optional.
//
// None of it becomes a metric label. Package names and URLs are unbounded, so
// a Recorder keeps them apart from the counters.
type FailureDetail struct {
	PURL     string
	Filename string
	URL      string
	Path     string
	Err      error
}

// Recorder receives the calls of the functions below. An implementation is
// called from many goroutines at once.
type Recorder interface {
	RecordArtifactCacheHit(ecosystem string)
	RecordArtifactCacheMiss(ecosystem string)
	RecordMetadataCacheHit(ecosystem string, bytes int)
	RecordMetadataCacheMiss(ecosystem string)
	RecordMetadataServedWhileRefreshing(ecosystem string)
	RecordFetchLeaseWait(kind string)
	RecordUpstreamFetch(ecosystem string, duration time.Duration)
	RecordUpstreamError(ecosystem, errorType string, detail FailureDetail)
	RecordStorageOperation(operation string, duration time.Duration)
	RecordStorageError(operation string, detail FailureDetail)
	RecordIntegrityFailure(ecosystem string, detail FailureDetail)
	RecordMissingObject(ecosystem string)
	RecordArtifactServedUncached(ecosystem string, detail FailureDetail)
	RecordArtifactEvicted(reason, ecosystem string)
	RecordMetadataEvicted(ecosystem string)
	RecordGitRefresh(trigger, result string, duration time.Duration)
	RecordGitServedCached(reason string)
	RecordScanResult(ecosystem, scannerName string, allowed bool, duration time.Duration)
	RecordScanError(ecosystem, scannerName, errorType string, detail FailureDetail)
}

// holder lets an atomic.Pointer keep a Recorder of any type.
type holder struct{ Recorder }

var (
	registered atomic.Pointer[holder]
	none       = &holder{discard{}}
)

// Register makes r the Recorder the functions below call. It replaces the
// one registered before; nil drops it, and the calls go nowhere again.
func Register(r Recorder) {
	if r == nil {
		registered.Store(nil)
		return
	}
	registered.Store(&holder{r})
}

func current() *holder {
	if h := registered.Load(); h != nil {
		return h
	}
	return none
}

// RecordArtifactCacheHit counts an artifact served from storage.
func RecordArtifactCacheHit(ecosystem string) {
	current().RecordArtifactCacheHit(ecosystem)
}

// RecordArtifactCacheMiss counts an artifact that had to be fetched upstream.
func RecordArtifactCacheMiss(ecosystem string) {
	current().RecordArtifactCacheMiss(ecosystem)
}

// RecordMetadataCacheHit counts a metadata document served from the metadata
// cache, along with the bytes it served.
func RecordMetadataCacheHit(ecosystem string, bytes int) {
	current().RecordMetadataCacheHit(ecosystem, bytes)
}

// RecordMetadataCacheMiss counts a metadata lookup the cache could not serve.
func RecordMetadataCacheMiss(ecosystem string) {
	current().RecordMetadataCacheMiss(ecosystem)
}

// RecordMetadataServedWhileRefreshing counts a metadata request answered with
// a cached copy past its TTL while upstream was asked in the background.
func RecordMetadataServedWhileRefreshing(ecosystem string) {
	current().RecordMetadataServedWhileRefreshing(ecosystem)
}

// RecordFetchLeaseWait counts a cache miss that found another instance
// sharing the database already fetching it.
func RecordFetchLeaseWait(kind string) {
	current().RecordFetchLeaseWait(kind)
}

// RecordUpstreamFetch tracks upstream fetch duration.
func RecordUpstreamFetch(ecosystem string, duration time.Duration) {
	current().RecordUpstreamFetch(ecosystem, duration)
}

// RecordUpstreamError counts an upstream fetch error.
func RecordUpstreamError(ecosystem, errorType string, detail FailureDetail) {
	current().RecordUpstreamError(ecosystem, errorType, detail)
}

// RecordStorageOperation tracks storage operation duration.
func RecordStorageOperation(operation string, duration time.Duration) {
	current().RecordStorageOperation(operation, duration)
}

// RecordStorageError counts a storage error.
func RecordStorageError(operation string, detail FailureDetail) {
	current().RecordStorageError(operation, detail)
}

// RecordIntegrityFailure counts a cached artifact that failed hash
// verification on read.
func RecordIntegrityFailure(ecosystem string, detail FailureDetail) {
	current().RecordIntegrityFailure(ecosystem, detail)
}

// RecordMissingObject counts a cache record found without its stored object
// (removed behind the proxy's back, e.g. by a bucket lifecycle rule), so the
// artifact is fetched again.
func RecordMissingObject(ecosystem string) {
	current().RecordMissingObject(ecosystem)
}

// RecordArtifactServedUncached counts an artifact a client got on a cache
// miss although storing it failed.
func RecordArtifactServedUncached(ecosystem string, detail FailureDetail) {
	current().RecordArtifactServedUncached(ecosystem, detail)
}

// RecordArtifactEvicted counts one evicted artifact, by reason (lru or
// retention).
func RecordArtifactEvicted(reason, ecosystem string) {
	current().RecordArtifactEvicted(reason, ecosystem)
}

// RecordMetadataEvicted counts one metadata document evicted by the size
// limit.
func RecordMetadataEvicted(ecosystem string) {
	current().RecordMetadataEvicted(ecosystem)
}

// RecordGitRefresh tracks a refresh of a cached Git repository: what
// started it (request or background), how it ended (unchanged, fetched,
// cloned or failed) and how long it took.
func RecordGitRefresh(trigger, result string, duration time.Duration) {
	current().RecordGitRefresh(trigger, result, duration)
}

// RecordGitServedCached counts a Git request served the cached copy without
// the refresh it started, by reason (slow or failed).
func RecordGitServedCached(reason string) {
	current().RecordGitServedCached(reason)
}

// RecordScanResult tracks a completed pre-cache scan call.
func RecordScanResult(ecosystem, scannerName string, allowed bool, duration time.Duration) {
	current().RecordScanResult(ecosystem, scannerName, allowed, duration)
}

// RecordScanError counts a failed pre-cache scan call. errorType is one of:
// "error" (scanner call failed), "timeout", "cancelled".
func RecordScanError(ecosystem, scannerName, errorType string, detail FailureDetail) {
	current().RecordScanError(ecosystem, scannerName, errorType, detail)
}

// Discard drops every call. A test that watches some calls can embed it in
// its Recorder for the others.
var Discard Recorder = discard{}

// discard is the Recorder while none is registered.
type discard struct{}

func (discard) RecordArtifactCacheHit(string)                         {}
func (discard) RecordArtifactCacheMiss(string)                        {}
func (discard) RecordMetadataCacheHit(string, int)                    {}
func (discard) RecordMetadataCacheMiss(string)                        {}
func (discard) RecordMetadataServedWhileRefreshing(string)            {}
func (discard) RecordFetchLeaseWait(string)                           {}
func (discard) RecordUpstreamFetch(string, time.Duration)             {}
func (discard) RecordUpstreamError(string, string, FailureDetail)     {}
func (discard) RecordStorageOperation(string, time.Duration)          {}
func (discard) RecordStorageError(string, FailureDetail)              {}
func (discard) RecordIntegrityFailure(string, FailureDetail)          {}
func (discard) RecordMissingObject(string)                            {}
func (discard) RecordArtifactServedUncached(string, FailureDetail)    {}
func (discard) RecordArtifactEvicted(string, string)                  {}
func (discard) RecordMetadataEvicted(string)                          {}
func (discard) RecordGitRefresh(string, string, time.Duration)        {}
func (discard) RecordGitServedCached(string)                          {}
func (discard) RecordScanResult(string, string, bool, time.Duration)  {}
func (discard) RecordScanError(string, string, string, FailureDetail) {}
