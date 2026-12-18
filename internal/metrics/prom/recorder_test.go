package prom

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/git-pkgs/proxy/internal/metrics"
)

// observed is the total a histogram series has observed so far.
func observed(t *testing.T, series prometheus.Observer) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := series.(prometheus.Metric).Write(m); err != nil {
		t.Fatalf("reading histogram: %v", err)
	}
	return m.GetHistogram().GetSampleSum()
}

// The handlers, the git cache and the scanners call internal/metrics. Each of
// those calls has to arrive at the series the function of this package with
// the same name writes, with its arguments in the same places.
func TestWhatIsRecordedThroughMetricsArrivesHere(t *testing.T) {
	isolateRecentFailures(t)

	counter := func(c prometheus.Counter) func() float64 {
		return func() float64 { return testutil.ToFloat64(c) }
	}
	histogram := func(o prometheus.Observer) func() float64 {
		return func() float64 { return observed(t, o) }
	}
	detail := metrics.FailureDetail{Path: "kept", Err: errors.New("why")}

	recordings := []struct {
		name   string
		call   func()
		series func() float64
		want   float64
		// failure names the counter whose detail store the call writes to.
		failure       string
		failureLabels map[string]string
	}{
		{name: "RecordArtifactCacheHit",
			call:   func() { metrics.RecordArtifactCacheHit("npm") },
			series: counter(CacheHits.WithLabelValues("npm", CacheKindArtifact)), want: 1},
		{name: "RecordArtifactCacheMiss",
			call:   func() { metrics.RecordArtifactCacheMiss("npm") },
			series: counter(CacheMisses.WithLabelValues("npm", CacheKindArtifact)), want: 1},
		{name: "RecordMetadataCacheHit",
			call:   func() { metrics.RecordMetadataCacheHit("npm", 128) },
			series: counter(MetadataServedBytes.WithLabelValues("npm")), want: 128},
		{name: "RecordMetadataCacheMiss",
			call:   func() { metrics.RecordMetadataCacheMiss("npm") },
			series: counter(CacheMisses.WithLabelValues("npm", CacheKindMetadata)), want: 1},
		{name: "RecordMetadataServedWhileRefreshing",
			call:   func() { metrics.RecordMetadataServedWhileRefreshing("npm") },
			series: counter(MetadataServedWhileRefreshing.WithLabelValues("npm")), want: 1},
		{name: "RecordFetchLeaseWait",
			call:   func() { metrics.RecordFetchLeaseWait("through-metrics") },
			series: counter(FetchLeaseWaits.WithLabelValues("through-metrics")), want: 1},
		{name: "RecordUpstreamFetch",
			call:   func() { metrics.RecordUpstreamFetch("through-metrics", 3*time.Second) },
			series: histogram(UpstreamFetchDuration.WithLabelValues("through-metrics")), want: 3},
		{name: "RecordUpstreamError",
			call:   func() { metrics.RecordUpstreamError("through-metrics", "refused", detail) },
			series: counter(UpstreamErrors.WithLabelValues("through-metrics", "refused")), want: 1,
			failure: "proxy_upstream_errors_total", failureLabels: map[string]string{"ecosystem": "through-metrics", "error_type": "refused"}},
		{name: "RecordStorageOperation",
			call:   func() { metrics.RecordStorageOperation("through-metrics", 5*time.Second) },
			series: histogram(StorageOperationDuration.WithLabelValues("through-metrics")), want: 5},
		{name: "RecordStorageError",
			call:   func() { metrics.RecordStorageError("through-metrics", detail) },
			series: counter(StorageErrors.WithLabelValues("through-metrics")), want: 1,
			failure: "proxy_storage_errors_total", failureLabels: map[string]string{"operation": "through-metrics"}},
		{name: "RecordIntegrityFailure",
			call:   func() { metrics.RecordIntegrityFailure("through-metrics", detail) },
			series: counter(IntegrityFailures.WithLabelValues("through-metrics")), want: 1,
			failure: "proxy_integrity_failures_total", failureLabels: map[string]string{"ecosystem": "through-metrics"}},
		{name: "RecordMissingObject",
			call:   func() { metrics.RecordMissingObject("through-metrics") },
			series: counter(MissingObjects.WithLabelValues("through-metrics")), want: 1},
		{name: "RecordArtifactServedUncached",
			call:   func() { metrics.RecordArtifactServedUncached("npm", detail) },
			series: counter(ArtifactsServedUncached.WithLabelValues("npm")), want: 1,
			failure: "proxy_artifacts_served_uncached_total", failureLabels: map[string]string{"ecosystem": "npm"}},
		{name: "RecordArtifactEvicted",
			call:   func() { metrics.RecordArtifactEvicted("through-metrics", "npm") },
			series: counter(ArtifactsEvicted.WithLabelValues("through-metrics", "npm")), want: 1},
		{name: "RecordMetadataEvicted",
			call:   func() { metrics.RecordMetadataEvicted("through-metrics") },
			series: counter(MetadataEvicted.WithLabelValues("through-metrics")), want: 1},
		{name: "RecordGitRefresh",
			call:   func() { metrics.RecordGitRefresh("through-metrics", "fetched", 4*time.Second) },
			series: histogram(GitRefreshDuration.WithLabelValues("through-metrics", "fetched")), want: 4},
		{name: "RecordGitServedCached",
			call:   func() { metrics.RecordGitServedCached("through-metrics") },
			series: counter(GitServedCached.WithLabelValues("through-metrics")), want: 1},
		{name: "RecordScanResult",
			call:   func() { metrics.RecordScanResult("npm", "through-metrics", false, 7*time.Second) },
			series: counter(ScanBlocked.WithLabelValues("npm", "through-metrics")), want: 1},
		{name: "RecordScanResult duration",
			call:   func() { metrics.RecordScanResult("npm", "through-metrics", true, 7*time.Second) },
			series: histogram(ScanDuration.WithLabelValues("npm", "through-metrics")), want: 7},
		{name: "RecordScanError",
			call:   func() { metrics.RecordScanError("npm", "through-metrics", "timeout", detail) },
			series: counter(ScanErrors.WithLabelValues("npm", "through-metrics", "timeout")), want: 1,
			failure: "proxy_scan_errors_total", failureLabels: map[string]string{"ecosystem": "npm", "scanner": "through-metrics", "error_type": "timeout"}},
	}

	covered := map[string]bool{}
	for _, r := range recordings {
		t.Run(r.name, func(t *testing.T) {
			before := r.series()
			r.call()
			if got := r.series() - before; got != r.want {
				t.Errorf("series moved by %v, want %v", got, r.want)
			}
			if r.failure == "" {
				return
			}
			kept := RecentFailures(r.failure, r.failureLabels)
			if len(kept) != 1 || kept[0].Path != "kept" || kept[0].Error != "why" {
				t.Errorf("failures = %+v, want the one detail passed in", kept)
			}
		})
		covered[r.name] = true
	}

	recorder := reflect.TypeFor[metrics.Recorder]()
	for i := range recorder.NumMethod() {
		if name := recorder.Method(i).Name; !covered[name] {
			t.Errorf("Recorder.%s is not tried here", name)
		}
	}
}
