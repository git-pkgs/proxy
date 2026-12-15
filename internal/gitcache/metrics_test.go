package gitcache

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/metrics"
)

// gitRecorder keeps the git cache's refreshes and cached copies served, as
// "trigger result" and reason.
type gitRecorder struct {
	metrics.Recorder
	mu           sync.Mutex
	refreshes    []string
	servedCached []string
}

func (r *gitRecorder) RecordGitRefresh(trigger, result string, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshes = append(r.refreshes, trigger+" "+result)
}

func (r *gitRecorder) RecordGitServedCached(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.servedCached = append(r.servedCached, reason)
}

func (r *gitRecorder) recorded() (refreshes, servedCached []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.refreshes...), append([]string(nil), r.servedCached...)
}

// recordGit registers a gitRecorder for the rest of the test.
func recordGit(t *testing.T) *gitRecorder {
	t.Helper()
	r := &gitRecorder{Recorder: metrics.Discard}
	metrics.Register(r)
	t.Cleanup(func() { metrics.Register(nil) })
	return r
}

func TestRefreshesAreRecordedByWhatTheyDid(t *testing.T) {
	upstream := newFakeUpstream(t)
	work := upstream.newRepo("repo")
	tc := newTestCache(t, upstream.server.URL, nil)
	rec := recordGit(t)

	tc.clone(t, "repo")
	tc.clone(t, "repo")
	upstream.commit(work, "second")
	runGit(t, work, "push", "--quiet", "origin", "main")
	tc.clone(t, "repo")
	waitIdle(t, tc.Cache)

	refreshes, servedCached := rec.recorded()
	want := []string{"request cloned", "request unchanged", "request fetched"}
	if strings.Join(refreshes, ",") != strings.Join(want, ",") {
		t.Errorf("refreshes = %q, want %q", refreshes, want)
	}
	if len(servedCached) != 0 {
		t.Errorf("served cached = %q, want none", servedCached)
	}
	if logs := tc.logs.String(); !strings.Contains(logs, "cloned repository") || !strings.Contains(logs, "duration=") {
		t.Errorf("clone logged without its duration:\n%s", logs)
	}
}

func TestFailedRefreshIsRecordedAndServedCached(t *testing.T) {
	upstream := newFakeUpstream(t)
	upstream.newRepo("repo")
	tc := newTestCache(t, upstream.server.URL, nil)
	tc.clone(t, "repo")
	rec := recordGit(t)

	upstream.status.Store(int32(500))
	tc.clone(t, "repo")
	waitIdle(t, tc.Cache)

	refreshes, servedCached := rec.recorded()
	if strings.Join(refreshes, ",") != "request failed" {
		t.Errorf("refreshes = %q, want [request failed]", refreshes)
	}
	if strings.Join(servedCached, ",") != servedCachedFailed {
		t.Errorf("served cached = %q, want [failed]", servedCached)
	}
}

func TestSlowCheckIsRecordedAndItsEndLogged(t *testing.T) {
	upstream := newFakeUpstream(t)
	upstream.newRepo("repo")
	tc := newTestCache(t, upstream.server.URL, func(o *Options) { o.RefreshWait = 100 * time.Millisecond })
	tc.clone(t, "repo")
	rec := recordGit(t)

	release := upstream.holdRequests()
	defer release()
	tc.clone(t, "repo")
	release()
	waitIdle(t, tc.Cache)

	refreshes, servedCached := rec.recorded()
	if strings.Join(refreshes, ",") != "request unchanged" {
		t.Errorf("refreshes = %q, want [request unchanged]", refreshes)
	}
	if strings.Join(servedCached, ",") != servedCachedSlow {
		t.Errorf("served cached = %q, want [slow]", servedCached)
	}
	if logs := tc.logs.String(); !strings.Contains(logs, "refresh finished after serving cached copy") ||
		!strings.Contains(logs, "result=unchanged") {
		t.Errorf("the end of the slow refresh was not logged:\n%s", logs)
	}
}
