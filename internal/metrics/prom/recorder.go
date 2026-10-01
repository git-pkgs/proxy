package prom

import (
	"time"

	"github.com/git-pkgs/proxy/internal/metrics"
)

func init() {
	metrics.Register(recorder{})
}

// recorder passes what the portable packages record through internal/metrics
// to the functions of this package.
type recorder struct{}

func (recorder) RecordArtifactCacheHit(ecosystem string)  { RecordArtifactCacheHit(ecosystem) }
func (recorder) RecordArtifactCacheMiss(ecosystem string) { RecordArtifactCacheMiss(ecosystem) }
func (recorder) RecordMetadataCacheHit(ecosystem string, bytes int) {
	RecordMetadataCacheHit(ecosystem, bytes)
}
func (recorder) RecordMetadataCacheMiss(ecosystem string) { RecordMetadataCacheMiss(ecosystem) }
func (recorder) RecordMetadataServedWhileRefreshing(ecosystem string) {
	RecordMetadataServedWhileRefreshing(ecosystem)
}
func (recorder) RecordFetchLeaseWait(kind string) { RecordFetchLeaseWait(kind) }
func (recorder) RecordUpstreamFetch(ecosystem string, duration time.Duration) {
	RecordUpstreamFetch(ecosystem, duration)
}
func (recorder) RecordUpstreamError(ecosystem, errorType string, detail FailureDetail) {
	RecordUpstreamError(ecosystem, errorType, detail)
}
func (recorder) RecordStorageOperation(operation string, duration time.Duration) {
	RecordStorageOperation(operation, duration)
}
func (recorder) RecordStorageError(operation string, detail FailureDetail) {
	RecordStorageError(operation, detail)
}
func (recorder) RecordIntegrityFailure(ecosystem string, detail FailureDetail) {
	RecordIntegrityFailure(ecosystem, detail)
}
func (recorder) RecordMissingObject(ecosystem string) {
	RecordMissingObject(ecosystem)
}
func (recorder) RecordArtifactServedUncached(ecosystem string, detail FailureDetail) {
	RecordArtifactServedUncached(ecosystem, detail)
}
func (recorder) RecordArtifactEvicted(reason, ecosystem string) {
	RecordArtifactEvicted(reason, ecosystem)
}
func (recorder) RecordMetadataEvicted(ecosystem string) {
	RecordMetadataEvicted(ecosystem)
}
func (recorder) RecordGitRefresh(trigger, result string, duration time.Duration) {
	RecordGitRefresh(trigger, result, duration)
}
func (recorder) RecordGitServedCached(reason string) { RecordGitServedCached(reason) }
func (recorder) RecordScanResult(ecosystem, scannerName string, allowed bool, duration time.Duration) {
	RecordScanResult(ecosystem, scannerName, allowed, duration)
}
func (recorder) RecordScanError(ecosystem, scannerName, errorType string, detail FailureDetail) {
	RecordScanError(ecosystem, scannerName, errorType, detail)
}
