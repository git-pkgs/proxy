// Package prom holds the proxy's Prometheus metrics. Importing it registers
// it as the Recorder of internal/metrics, so what the handlers, the git cache
// and the scanners record there arrives here.
package prom

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/metrics"
	"github.com/git-pkgs/purl"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	// Request metrics
	RequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_requests_total",
			Help: "Total number of requests by ecosystem and status",
		},
		[]string{"ecosystem", "status"},
	)

	RequestDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "proxy_request_duration_seconds",
			Help:    "Request duration in seconds",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"ecosystem", "status"},
	)

	// Cache metrics
	CacheHits = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_cache_hits_total",
			Help: "Total number of cache hits by ecosystem and kind (artifact or metadata)",
		},
		[]string{"ecosystem", "kind"},
	)

	CacheMisses = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_cache_misses_total",
			Help: "Total number of cache misses by ecosystem and kind (artifact or metadata)",
		},
		[]string{"ecosystem", "kind"},
	)

	MetadataServedBytes = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_metadata_cache_served_bytes_total",
			Help: "Total metadata bytes served from the metadata cache, by ecosystem",
		},
		[]string{"ecosystem"},
	)

	CacheSize = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "proxy_cache_size_bytes",
			Help: "Total size of cached artifacts in bytes",
		},
	)

	CachedArtifacts = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "proxy_cached_artifacts_total",
			Help: "Total number of cached artifacts",
		},
	)

	ArtifactsEvicted = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_artifacts_evicted_total",
			Help: "Total number of cached artifacts evicted, by reason (lru or retention) and ecosystem",
		},
		[]string{"reason", "ecosystem"},
	)

	MetadataEvicted = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_metadata_evicted_total",
			Help: "Total number of cached metadata documents evicted by the size limit, by ecosystem",
		},
		[]string{"ecosystem"},
	)

	MetadataExpiredByChangeFeed = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_metadata_expired_by_change_feed_total",
			Help: "Cached metadata documents set to revalidate because an upstream change feed listed them, by ecosystem",
		},
		[]string{"ecosystem"},
	)

	MetadataServedWhileRefreshing = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_metadata_served_while_refreshing_total",
			Help: "Metadata requests answered with a cached copy past its TTL while upstream was asked in the background, by ecosystem",
		},
		[]string{"ecosystem"},
	)

	FetchLeaseWaits = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_fetch_lease_waits_total",
			Help: "Cache misses that waited for another instance's upstream fetch, by kind (artifact or metadata)",
		},
		[]string{"kind"},
	)

	// Upstream metrics
	UpstreamFetchDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "proxy_upstream_fetch_duration_seconds",
			Help:    "Upstream fetch duration in seconds",
			Buckets: []float64{.1, .25, .5, 1, 2.5, 5, 10, 30},
		},
		[]string{"ecosystem"},
	)

	UpstreamErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_upstream_errors_total",
			Help: "Total number of upstream fetch errors by type",
		},
		[]string{"ecosystem", "error_type"},
	)

	// Circuit breaker metrics
	CircuitBreakerState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_circuit_breaker_state",
			Help: "Circuit breaker state (0=closed, 1=half-open, 2=open)",
		},
		[]string{"registry"},
	)

	CircuitBreakerTrips = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_circuit_breaker_trips_total",
			Help: "Total number of circuit breaker trips",
		},
		[]string{"registry"},
	)

	UpstreamRateLimitHolds = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_upstream_rate_limit_holds_total",
			Help: "Holds placed on an upstream host after it rate limited the proxy",
		},
		[]string{"host"},
	)

	// Storage metrics
	StorageOperationDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "proxy_storage_operation_duration_seconds",
			Help:    "Storage operation duration in seconds",
			Buckets: []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1},
		},
		[]string{"operation"},
	)

	StorageErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_storage_errors_total",
			Help: "Total number of storage errors by operation",
		},
		[]string{"operation"},
	)

	// Active requests
	ActiveRequests = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "proxy_active_requests",
			Help: "Number of currently active requests",
		},
	)

	ArtifactsServedUncached = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_artifacts_served_uncached_total",
			Help: "Artifacts sent to the client on a cache miss that could not be cached, such as when storage is full",
		},
		[]string{"ecosystem"},
	)

	IntegrityFailures = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_integrity_failures_total",
			Help: "Cached artifacts that failed hash verification on read",
		},
		[]string{"ecosystem"},
	)

	MissingObjects = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_cache_missing_objects_total",
			Help: "Cache records whose stored object was gone, so the artifact was refetched",
		},
		[]string{"ecosystem"},
	)

	HealthProbeFailures = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_health_probe_failures_total",
			Help: "Total number of storage health probe failures, by step (write|size|read|verify|delete).",
		},
		[]string{"step"},
	)

	// Per-ecosystem gauges, derived from the database rather than incremented
	// in the request path, and refreshed on the same tick as the cache gauges
	// above.
	EcosystemDownloadedBytes = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_ecosystem_downloaded_bytes",
			Help: "Accumulated bytes served from cache per ecosystem (cache hits x artifact size)",
		},
		[]string{"ecosystem"},
	)

	EcosystemDownloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_ecosystem_artifact_downloads",
			Help: "Accumulated artifact downloads served from cache per ecosystem",
		},
		[]string{"ecosystem"},
	)

	EcosystemCacheSize = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_ecosystem_cache_size_bytes",
			Help: "Size of cached artifacts per ecosystem in bytes",
		},
		[]string{"ecosystem"},
	)

	EcosystemCachedArtifacts = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_ecosystem_cached_artifacts",
			Help: "Number of cached artifacts per ecosystem",
		},
		[]string{"ecosystem"},
	)

	EcosystemPackages = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_ecosystem_packages",
			Help: "Number of known packages per ecosystem",
		},
		[]string{"ecosystem"},
	)

	EcosystemVersions = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_ecosystem_versions",
			Help: "Number of known package versions per ecosystem",
		},
		[]string{"ecosystem"},
	)

	// Metadata cache gauges, derived from the metadata_cache table on the
	// same tick as the per-ecosystem gauges above.
	MetadataCacheSize = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_metadata_cache_size_bytes",
			Help: "Size of cached metadata documents per ecosystem in bytes",
		},
		[]string{"ecosystem"},
	)

	MetadataCacheEntries = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "proxy_metadata_cache_entries",
			Help: "Number of cached metadata documents per ecosystem",
		},
		[]string{"ecosystem"},
	)

	// Git cache gauges. Repositories are kept apart from the artifact
	// figures, which hold Git LFS objects under ecosystem git.
	GitCacheSize = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "proxy_git_cache_size_bytes",
			Help: "Size of the cached Git repositories in bytes",
		},
	)

	GitCachedRepositories = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "proxy_git_cached_repositories",
			Help: "Number of cached Git repositories",
		},
	)

	// GitRefreshDuration counts and times the refreshes of cached Git
	// repositories. Its buckets reach the git cache's hour-long fetch
	// timeout, since a clone of a large repository can take that long.
	GitRefreshDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "proxy_git_refresh_duration_seconds",
			Help:    "Refreshes of cached Git repositories in seconds, by what started them and how they ended",
			Buckets: []float64{.25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600},
		},
		[]string{"trigger", "result"},
	)

	GitServedCached = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_git_served_cached_total",
			Help: "Git requests served the cached copy without the refresh they started, by reason (slow or failed)",
		},
		[]string{"reason"},
	)

	ResponseBytes = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_response_bytes_total",
			Help: "Total response body bytes written to clients, by ecosystem",
		},
		[]string{"ecosystem"},
	)

	ClientRequests = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_client_requests_total",
			Help: "Total requests by client tool, as identified from the User-Agent",
		},
		[]string{"client"},
	)

	ClientResponseBytes = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_client_response_bytes_total",
			Help: "Total response body bytes written to clients, by client tool",
		},
		[]string{"client"},
	)

	// Scanning metrics
	ScanDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "proxy_scan_duration_seconds",
			Help:    "Pre-cache artifact scan duration in seconds, by ecosystem and scanner",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"ecosystem", "scanner"},
	)

	ScanBlocked = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_scan_blocked_total",
			Help: "Total number of artifacts blocked by a pre-cache scan, by ecosystem and scanner",
		},
		[]string{"ecosystem", "scanner"},
	)

	ScanErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "proxy_scan_errors_total",
			Help: "Total number of pre-cache scan errors, by ecosystem, scanner, and error type",
		},
		[]string{"ecosystem", "scanner", "error_type"},
	)
)

func init() {
	// Register all metrics with Prometheus
	prometheus.MustRegister(
		RequestsTotal,
		RequestDuration,
		CacheHits,
		CacheMisses,
		MetadataServedBytes,
		CacheSize,
		CachedArtifacts,
		ArtifactsEvicted,
		MetadataEvicted,
		MetadataExpiredByChangeFeed,
		MetadataServedWhileRefreshing,
		FetchLeaseWaits,
		UpstreamFetchDuration,
		UpstreamErrors,
		CircuitBreakerState,
		CircuitBreakerTrips,
		UpstreamRateLimitHolds,
		StorageOperationDuration,
		StorageErrors,
		ArtifactsServedUncached,
		ActiveRequests,
		IntegrityFailures,
		MissingObjects,
		HealthProbeFailures,
		EcosystemDownloadedBytes,
		EcosystemDownloads,
		EcosystemCacheSize,
		EcosystemCachedArtifacts,
		EcosystemPackages,
		EcosystemVersions,
		MetadataCacheSize,
		MetadataCacheEntries,
		GitCacheSize,
		GitCachedRepositories,
		GitRefreshDuration,
		GitServedCached,
		ResponseBytes,
		ClientRequests,
		ClientResponseBytes,
		ScanDuration,
		ScanBlocked,
		ScanErrors,
	)
}

// Handler returns an HTTP handler for the Prometheus /metrics endpoint.
func Handler() http.Handler {
	return promhttp.Handler()
}

// RecordRequest tracks request metrics with timing.
func RecordRequest(ecosystem string, status int, duration time.Duration) {
	statusStr := strconv.Itoa(status)
	RequestsTotal.WithLabelValues(ecosystem, statusStr).Inc()
	RequestDuration.WithLabelValues(ecosystem, statusStr).Observe(duration.Seconds())
}

// RecordResponse tracks what a client actually downloaded.
//
// Distinct from proxy_ecosystem_downloaded_bytes: that gauge is derived from
// the database and counts cache hits multiplied by artifact size, while this
// counts body bytes as they are written, including metadata responses and
// cache misses.
//
// client must come from a closed set -- a User-Agent is attacker-controlled, so
// passing it through raw would mint a time series per request.
func RecordResponse(ecosystem, client string, bytes int64) {
	ClientRequests.WithLabelValues(client).Inc()
	if bytes <= 0 {
		return
	}
	ResponseBytes.WithLabelValues(ecosystem).Add(float64(bytes))
	ClientResponseBytes.WithLabelValues(client).Add(float64(bytes))
}

// Values of the kind label on proxy_cache_hits_total and proxy_cache_misses_total.
const (
	CacheKindArtifact = metrics.CacheKindArtifact
	CacheKindMetadata = metrics.CacheKindMetadata
)

// RecordArtifactCacheHit counts an artifact served from storage.
func RecordArtifactCacheHit(ecosystem string) {
	CacheHits.WithLabelValues(purl.NormalizeEcosystem(ecosystem), CacheKindArtifact).Inc()
}

// RecordMetadataCacheHit counts a metadata document served from the metadata
// cache, along with the bytes it served.
func RecordMetadataCacheHit(ecosystem string, bytes int) {
	ecosystem = purl.NormalizeEcosystem(ecosystem)
	CacheHits.WithLabelValues(ecosystem, CacheKindMetadata).Inc()
	if bytes > 0 {
		MetadataServedBytes.WithLabelValues(ecosystem).Add(float64(bytes))
	}
}

// RecordArtifactEvicted counts one evicted artifact. ecosystem is the
// package record's value, normalized like the cache hit counter; an artifact
// without a package record counts as "other".
func RecordArtifactEvicted(reason, ecosystem string) {
	if ecosystem == "" {
		ecosystem = "other"
	}
	ArtifactsEvicted.WithLabelValues(reason, purl.NormalizeEcosystem(ecosystem)).Inc()
}

// RecordMetadataEvicted counts one metadata document evicted by the size
// limit. ecosystem is the metadata cache's, normalized like the cache hit
// counter.
func RecordMetadataEvicted(ecosystem string) {
	MetadataEvicted.WithLabelValues(purl.NormalizeEcosystem(ecosystem)).Inc()
}

// RecordMetadataExpiredByChangeFeed counts n metadata documents an upstream
// change feed listed as changed. ecosystem is the metadata cache's,
// normalized like the cache hit counter.
func RecordMetadataExpiredByChangeFeed(ecosystem string, n int) {
	MetadataExpiredByChangeFeed.WithLabelValues(purl.NormalizeEcosystem(ecosystem)).Add(float64(n))
}

// RecordMetadataServedWhileRefreshing normalizes ecosystem, the metadata
// cache's, like the cache hit counter.
func RecordMetadataServedWhileRefreshing(ecosystem string) {
	MetadataServedWhileRefreshing.WithLabelValues(purl.NormalizeEcosystem(ecosystem)).Inc()
}

// RecordGitRefresh tracks a refresh of a cached Git repository by what
// started it and how it ended.
func RecordGitRefresh(trigger, result string, duration time.Duration) {
	GitRefreshDuration.WithLabelValues(trigger, result).Observe(duration.Seconds())
}

// RecordGitServedCached counts a Git request served the cached copy without
// the refresh it started.
func RecordGitServedCached(reason string) {
	GitServedCached.WithLabelValues(reason).Inc()
}

// RecordFetchLeaseWait counts a cache miss that found another instance
// sharing the database already fetching it.
func RecordFetchLeaseWait(kind string) {
	FetchLeaseWaits.WithLabelValues(kind).Inc()
}

// RecordArtifactCacheMiss counts an artifact that had to be fetched upstream.
func RecordArtifactCacheMiss(ecosystem string) {
	CacheMisses.WithLabelValues(purl.NormalizeEcosystem(ecosystem), CacheKindArtifact).Inc()
}

// RecordMetadataCacheMiss counts a metadata lookup the cache could not serve.
func RecordMetadataCacheMiss(ecosystem string) {
	CacheMisses.WithLabelValues(purl.NormalizeEcosystem(ecosystem), CacheKindMetadata).Inc()
}

// RecordUpstreamFetch tracks upstream fetch duration.
func RecordUpstreamFetch(ecosystem string, duration time.Duration) {
	UpstreamFetchDuration.WithLabelValues(ecosystem).Observe(duration.Seconds())
}

// RecordUpstreamError increments upstream error counter and keeps the detail
// for /ui/analytics.
func RecordUpstreamError(ecosystem, errorType string, detail FailureDetail) {
	UpstreamErrors.WithLabelValues(ecosystem, errorType).Inc()
	recordFailure("proxy_upstream_errors_total",
		map[string]string{"ecosystem": ecosystem, "error_type": errorType}, detail)
}

// RecordStorageOperation tracks storage operation duration.
func RecordStorageOperation(operation string, duration time.Duration) {
	StorageOperationDuration.WithLabelValues(operation).Observe(duration.Seconds())
}

// RecordIntegrityFailure increments the integrity failure counter and keeps
// the detail for /ui/analytics.
func RecordIntegrityFailure(ecosystem string, detail FailureDetail) {
	IntegrityFailures.WithLabelValues(ecosystem).Inc()
	recordFailure("proxy_integrity_failures_total", map[string]string{"ecosystem": ecosystem}, detail)
}

// RecordMissingObject counts a cache record found without its stored object.
func RecordMissingObject(ecosystem string) {
	MissingObjects.WithLabelValues(ecosystem).Inc()
}

// RecordHealthProbeFailure increments the health probe failure counter and
// keeps the detail for /ui/analytics.
// step is one of: "write", "size", "read", "verify", "delete".
func RecordHealthProbeFailure(step string, detail FailureDetail) {
	HealthProbeFailures.WithLabelValues(step).Inc()
	recordFailure("proxy_health_probe_failures_total", map[string]string{"step": step}, detail)
}

// RecordStorageError increments storage error counter and keeps the detail
// for /ui/analytics.
func RecordStorageError(operation string, detail FailureDetail) {
	StorageErrors.WithLabelValues(operation).Inc()
	recordFailure("proxy_storage_errors_total", map[string]string{"operation": operation}, detail)
}

// RecordArtifactServedUncached counts an artifact a client got on a cache
// miss although storing it failed, and keeps the detail for /ui/analytics.
func RecordArtifactServedUncached(ecosystem string, detail FailureDetail) {
	ecosystem = purl.NormalizeEcosystem(ecosystem)
	ArtifactsServedUncached.WithLabelValues(ecosystem).Inc()
	recordFailure("proxy_artifacts_served_uncached_total", map[string]string{"ecosystem": ecosystem}, detail)
}

// RecordScanResult tracks a completed pre-cache scan call.
func RecordScanResult(ecosystem, scannerName string, allowed bool, duration time.Duration) {
	ecosystem = purl.NormalizeEcosystem(ecosystem)
	ScanDuration.WithLabelValues(ecosystem, scannerName).Observe(duration.Seconds())
	if !allowed {
		ScanBlocked.WithLabelValues(ecosystem, scannerName).Inc()
	}
}

// RecordScanError increments the scan error counter.
// errorType is one of: "error" (scanner call failed), "timeout", "cancelled".
// The detail is kept for /ui/analytics.
func RecordScanError(ecosystem, scannerName, errorType string, detail FailureDetail) {
	ecosystem = purl.NormalizeEcosystem(ecosystem)
	ScanErrors.WithLabelValues(ecosystem, scannerName, errorType).Inc()
	recordFailure("proxy_scan_errors_total",
		map[string]string{"ecosystem": ecosystem, "scanner": scannerName, "error_type": errorType}, detail)
}

// UpdateCacheStats updates cache size and artifact count gauges.
func UpdateCacheStats(sizeBytes, artifactCount int64) {
	CacheSize.Set(float64(sizeBytes))
	CachedArtifacts.Set(float64(artifactCount))
}

// UpdateGitCacheStats sets the git cache gauges.
func UpdateGitCacheStats(repositories int, sizeBytes int64) {
	GitCachedRepositories.Set(float64(repositories))
	GitCacheSize.Set(float64(sizeBytes))
}

// EcosystemStats is one ecosystem's row of the snapshot published as gauges.
type EcosystemStats struct {
	Ecosystem       string
	Packages        int64
	Versions        int64
	Artifacts       int64
	CacheSize       int64
	Downloads       int64
	DownloadedBytes int64
}

// publishedEcosystems tracks which labels the per-ecosystem gauges currently
// carry, so a label that disappears can be deleted individually.
var (
	publishedMu         sync.Mutex
	publishedEcosystems = map[string]bool{}
	// publishedMetadataEcosystems does the same for the metadata cache gauges.
	publishedMetadataEcosystems = map[string]bool{}
)

// UpdateEcosystemStats republishes the per-ecosystem gauges from a fresh snapshot.
//
// Rows are summed by label before anything is published, because normalizing
// collapses aliases: a database holding both "gem" and "rubygems" rows -- the
// proxy writes the former, git-pkgs the latter -- arrives as two rows belonging
// to one label, and publishing them one at a time would leave only the last.
//
// The vectors are not Reset() first. Reset followed by a repopulating loop
// leaves a window in which a scrape sees the families empty or half filled,
// which renders as a spurious gap on any panel built from them. Each series is
// Set instead, and only labels that have actually disappeared are deleted.
func UpdateEcosystemStats(stats []EcosystemStats) {
	totals := make(map[string]EcosystemStats, len(stats))
	for _, s := range stats {
		ecosystem := purl.NormalizeEcosystem(s.Ecosystem)
		t := totals[ecosystem]
		t.Packages += s.Packages
		t.Versions += s.Versions
		t.Artifacts += s.Artifacts
		t.CacheSize += s.CacheSize
		t.Downloads += s.Downloads
		t.DownloadedBytes += s.DownloadedBytes
		totals[ecosystem] = t
	}

	for ecosystem, t := range totals {
		EcosystemDownloadedBytes.WithLabelValues(ecosystem).Set(float64(t.DownloadedBytes))
		EcosystemDownloads.WithLabelValues(ecosystem).Set(float64(t.Downloads))
		EcosystemCacheSize.WithLabelValues(ecosystem).Set(float64(t.CacheSize))
		EcosystemCachedArtifacts.WithLabelValues(ecosystem).Set(float64(t.Artifacts))
		EcosystemPackages.WithLabelValues(ecosystem).Set(float64(t.Packages))
		EcosystemVersions.WithLabelValues(ecosystem).Set(float64(t.Versions))
	}

	publishedMu.Lock()
	defer publishedMu.Unlock()

	for ecosystem := range publishedEcosystems {
		if _, still := totals[ecosystem]; still {
			continue
		}
		EcosystemDownloadedBytes.DeleteLabelValues(ecosystem)
		EcosystemDownloads.DeleteLabelValues(ecosystem)
		EcosystemCacheSize.DeleteLabelValues(ecosystem)
		EcosystemCachedArtifacts.DeleteLabelValues(ecosystem)
		EcosystemPackages.DeleteLabelValues(ecosystem)
		EcosystemVersions.DeleteLabelValues(ecosystem)
	}

	publishedEcosystems = make(map[string]bool, len(totals))
	for ecosystem := range totals {
		publishedEcosystems[ecosystem] = true
	}
}

// MetadataCacheStats is one ecosystem's share of the metadata cache.
type MetadataCacheStats struct {
	Ecosystem string
	Entries   int64
	Size      int64
}

// UpdateMetadataCacheStats republishes the metadata cache gauges from a fresh
// snapshot. Like UpdateEcosystemStats it sums rows by normalized label, sets
// each series in place and deletes only labels that have disappeared.
func UpdateMetadataCacheStats(stats []MetadataCacheStats) {
	totals := make(map[string]MetadataCacheStats, len(stats))
	for _, s := range stats {
		ecosystem := purl.NormalizeEcosystem(s.Ecosystem)
		t := totals[ecosystem]
		t.Entries += s.Entries
		t.Size += s.Size
		totals[ecosystem] = t
	}

	for ecosystem, t := range totals {
		MetadataCacheEntries.WithLabelValues(ecosystem).Set(float64(t.Entries))
		MetadataCacheSize.WithLabelValues(ecosystem).Set(float64(t.Size))
	}

	publishedMu.Lock()
	defer publishedMu.Unlock()

	for ecosystem := range publishedMetadataEcosystems {
		if _, still := totals[ecosystem]; still {
			continue
		}
		MetadataCacheEntries.DeleteLabelValues(ecosystem)
		MetadataCacheSize.DeleteLabelValues(ecosystem)
	}

	publishedMetadataEcosystems = make(map[string]bool, len(totals))
	for ecosystem := range totals {
		publishedMetadataEcosystems[ecosystem] = true
	}
}

// UpdateCircuitBreakerState updates circuit breaker state gauge.
// state: 0=closed, 1=half-open, 2=open
func UpdateCircuitBreakerState(registry string, state int) {
	CircuitBreakerState.WithLabelValues(registry).Set(float64(state))
}

// RecordCircuitBreakerTrip increments circuit breaker trip counter.
func RecordCircuitBreakerTrip(registry string) {
	CircuitBreakerTrips.WithLabelValues(registry).Inc()
}

// RecordUpstreamRateLimitHold counts a hold placed on host.
func RecordUpstreamRateLimitHold(host string) {
	UpstreamRateLimitHolds.WithLabelValues(host).Inc()
}

// IncrementActiveRequests increments the active request counter.
func IncrementActiveRequests() {
	ActiveRequests.Inc()
}

// DecrementActiveRequests decrements the active request counter.
func DecrementActiveRequests() {
	ActiveRequests.Dec()
}
