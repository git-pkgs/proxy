package prom

import (
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/metrics"
	"github.com/git-pkgs/proxy/internal/redact"
)

// recentFailuresPerSeries bounds how many failures are kept for each series of
// a failure counter. The series set is already bounded by the counter's
// labels, so this caps the whole store.
const recentFailuresPerSeries = 20

// FailureDetail is kept in the recent-failures store for /ui/analytics, never as a label.
type FailureDetail = metrics.FailureDetail

// Failure is one recorded failure, with credentials already stripped from the
// URL and the error text.
type Failure struct {
	At       time.Time
	PURL     string
	Filename string
	URL      string
	Path     string
	Error    string
}

// recentFailures holds the latest failures per counter series. It lives in
// process memory only, so like the counters themselves it starts empty when
// the proxy starts.
var recentFailures = struct {
	sync.Mutex
	series map[string][]Failure
}{series: make(map[string][]Failure)}

// RecentFailures returns the latest failures recorded for one series of a
// failure counter, newest first, or nil when the series has none.
func RecentFailures(name string, labels map[string]string) []Failure {
	recentFailures.Lock()
	defer recentFailures.Unlock()

	stored := recentFailures.series[failureKey(name, labels)]
	if len(stored) == 0 {
		return nil
	}
	return append([]Failure(nil), stored...)
}

func recordFailure(name string, labels map[string]string, detail FailureDetail) {
	failure := Failure{
		At:       time.Now(),
		PURL:     detail.PURL,
		Filename: detail.Filename,
		URL:      redact.URL(detail.URL),
		Path:     detail.Path,
	}
	if detail.Err != nil {
		failure.Error = redact.URLsIn(detail.Err.Error())
	}

	key := failureKey(name, labels)

	recentFailures.Lock()
	defer recentFailures.Unlock()

	stored := append([]Failure{failure}, recentFailures.series[key]...)
	if len(stored) > recentFailuresPerSeries {
		stored = stored[:recentFailuresPerSeries]
	}
	recentFailures.series[key] = stored
}

func failureKey(name string, labels map[string]string) string {
	return name + "{" + labelKey(labels) + "}"
}
