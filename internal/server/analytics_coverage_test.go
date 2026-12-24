package server

import (
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/metrics/prom"
	"github.com/prometheus/client_golang/prometheus"
)

// metricSurface records where each registered metric is shown on /ui/analytics.
//
// This is a standing obligation, not a snapshot: registering a new metric
// anywhere in internal/metrics fails the build here until it has both a tile on
// the page and an entry below. That is the point -- the page is meant to be a
// complete view of /metrics -- but it is a cost paid by every future metric, so
// it is written down rather than discovered.
var metricSurface = map[string]string{
	// Database-derived, shown in the donut, the KPI row and the breakdown table.
	"proxy_ecosystem_downloaded_bytes":   "donut + breakdown table",
	"proxy_ecosystem_artifact_downloads": "Downloads tile + breakdown table",
	"proxy_ecosystem_cache_size_bytes":   "cache donut + breakdown table",
	"proxy_ecosystem_cached_artifacts":   "breakdown table",
	"proxy_ecosystem_packages":           "breakdown table",
	"proxy_ecosystem_versions":           "breakdown table",
	"proxy_cache_size_bytes":             "Cache size tile + cache donut",
	"proxy_cached_artifacts_total":       "Cached artifacts tile",
	"proxy_metadata_cache_size_bytes":    "Metadata cache card",
	"proxy_metadata_cache_entries":       "Metadata cache card",
	// Not on /ui/analytics: the git page's summary shows these figures for
	// the repositories it lists.
	"proxy_git_cache_size_bytes":    "/ui/git summary",
	"proxy_git_cached_repositories": "/ui/git summary",

	// Request-path counters.
	"proxy_response_bytes_total":        "Runtime: Served",
	"proxy_client_requests_total":       "Runtime: Request sources -- By client",
	"proxy_client_response_bytes_total": "Runtime: Request sources -- By client",

	// Registry-derived, shown in the Runtime card.
	"proxy_requests_total":                         "Runtime: Requests + Responses by status",
	"proxy_request_duration_seconds":               "Runtime: Mean latency",
	"proxy_active_requests":                        "Runtime: In flight",
	"proxy_cache_hits_total":                       "Runtime: Artifact and metadata cache lookups + artifact hit rate",
	"proxy_cache_misses_total":                     "Runtime: Artifact and metadata cache lookups + artifact hit rate",
	"proxy_metadata_cache_served_bytes_total":      "Runtime: Metadata cache lookups -- served from cache",
	"proxy_upstream_fetch_duration_seconds":        "Runtime: Upstream fetches + mean fetch",
	"proxy_upstream_errors_total":                  "Runtime: Upstream errors",
	"proxy_storage_operation_duration_seconds":     "Runtime: Storage operations",
	"proxy_storage_errors_total":                   "Runtime: Storage errors",
	"proxy_integrity_failures_total":               "Runtime: Integrity failures",
	"proxy_health_probe_failures_total":            "Runtime: Health probe failures",
	"proxy_circuit_breaker_state":                  "Runtime: Circuit breakers",
	"proxy_circuit_breaker_trips_total":            "Runtime: Circuit breaker trips",
	"proxy_artifacts_evicted_total":                "Runtime: Evicted artifacts",
	"proxy_metadata_evicted_total":                 "Runtime: Evicted metadata",
	"proxy_metadata_expired_by_change_feed_total":  "Runtime: Metadata changed upstream",
	"proxy_metadata_served_while_refreshing_total": "Runtime: Metadata served while refreshing",
	"proxy_git_refresh_duration_seconds":           "Runtime: Git refreshes",
	"proxy_git_served_cached_total":                "Runtime: Git served from cache while refreshing",
	"proxy_scan_duration_seconds":                  "Runtime: Pre-cache scanning -- Scans",
	"proxy_scan_blocked_total":                     "Runtime: Pre-cache scanning -- Artifacts blocked",
	"proxy_scan_errors_total":                      "Runtime: Pre-cache scanning -- Scan errors",
}

// TestEveryMetricIsSurfaced fails when a metric is registered but has no home
// on the analytics page. The page is meant to be a complete view of what
// /metrics exposes, so a silently unsurfaced metric is a gap, not a detail.
func TestEveryMetricIsSurfaced(t *testing.T) {
	// Touch every metric family so it is present in the registry output, since
	// a vector with no observed label values gathers as nothing at all.
	prom.RecordRequest("npm", 200, 0)
	prom.RecordResponse("npm", "npm", 1)
	prom.RecordArtifactCacheHit("npm")
	prom.RecordArtifactCacheMiss("npm")
	prom.RecordMetadataCacheHit("npm", 1)
	prom.RecordMetadataCacheMiss("npm")
	prom.RecordUpstreamFetch("npm", 0)
	prom.RecordUpstreamError("npm", "fetch_failed", prom.FailureDetail{})
	prom.RecordStorageOperation("get", 0)
	prom.RecordStorageError("get", prom.FailureDetail{})
	prom.RecordIntegrityFailure("npm", prom.FailureDetail{})
	prom.RecordHealthProbeFailure("write", prom.FailureDetail{})
	prom.UpdateCircuitBreakerState("example.test", 0)
	prom.RecordCircuitBreakerTrip("example.test")
	prom.RecordScanResult("npm", "clamav", false, 0)
	prom.RecordScanError("npm", "clamav", "timeout", prom.FailureDetail{})
	prom.UpdateCacheStats(1, 1)
	prom.RecordArtifactEvicted("retention", "npm")
	prom.RecordMetadataEvicted("npm")
	prom.RecordMetadataExpiredByChangeFeed("npm", 1)
	prom.RecordMetadataServedWhileRefreshing("npm")
	prom.RecordGitRefresh("request", "unchanged", 0)
	prom.RecordGitServedCached("slow")
	prom.UpdateEcosystemStats([]prom.EcosystemStats{{Ecosystem: "npm", DownloadedBytes: 1}})
	prom.UpdateMetadataCacheStats([]prom.MetadataCacheStats{{Ecosystem: "npm", Entries: 1, Size: 1}})

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	var registered []string
	for _, family := range families {
		name := family.GetName()
		if strings.HasPrefix(name, "proxy_") {
			registered = append(registered, name)
		}
	}
	if len(registered) == 0 {
		t.Fatal("no proxy_ metrics in the registry; the probe above is not working")
	}

	for _, name := range registered {
		if _, ok := metricSurface[name]; !ok {
			t.Errorf("%s is registered but has no home on /ui/analytics; "+
				"surface it and add it to metricSurface", name)
		}
	}

	for name := range metricSurface {
		found := false
		for _, r := range registered {
			if r == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("metricSurface lists %s, but it is not registered any more; drop the entry", name)
		}
	}
}
