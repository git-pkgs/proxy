package gitcache

import (
	"net/http"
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
	if logs := tc.logs.String(); !strings.Contains(logs, `msg="git cache: refresh failed"`) || strings.Contains(logs, "clone failed") {
		t.Errorf("a failed refresh of a cached repository was not logged as one:\n%s", logs)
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

// A repository the upstream refused is not served from the cache while the
// refusal stands, so a later check that fails or is slow counts no cached
// copy served.
func TestRefusedRepositoryCountsNoCachedCopyServed(t *testing.T) {
	for _, tt := range []struct {
		name string
		next func(*fakeUpstream) (release func())
	}{
		{name: "next check fails", next: func(u *fakeUpstream) func() {
			u.status.Store(int32(http.StatusInternalServerError))
			return func() {}
		}},
		{name: "next check is slow", next: func(u *fakeUpstream) func() {
			u.status.Store(0)
			return u.holdRequests()
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := newFakeUpstream(t)
			upstream.newRepo("repo")
			tc := newTestCache(t, upstream.server.URL, func(o *Options) { o.RefreshWait = 100 * time.Millisecond })
			tc.clone(t, "repo")

			upstream.status.Store(int32(http.StatusNotFound))
			// A 404 check slower than RefreshWait serves this request the
			// cached copy and logs it; the refusal stands once the check ends.
			_, _ = tryGit(t, "", "ls-remote", tc.url("repo"))
			waitIdle(t, tc.Cache)
			rec := recordGit(t)
			logged := len(tc.logs.String())

			release := tt.next(upstream)
			defer release()
			if out, err := tryGit(t, "", "ls-remote", tc.url("repo")); err == nil {
				t.Errorf("served the refused repository:\n%s", out)
			}
			release()
			waitIdle(t, tc.Cache)

			if _, servedCached := rec.recorded(); len(servedCached) != 0 {
				t.Errorf("served cached = %q, want none", servedCached)
			}
			if logs := tc.logs.String()[logged:]; strings.Contains(logs, "serving cached copy") {
				t.Errorf("logged serving the cached copy of a refused repository:\n%s", logs)
			}
		})
	}
}

// The end of a refresh is logged once, whether it ends before or after the
// request that stopped waiting for it is reported.
func TestRefreshEndIsLoggedOnceInEitherOrder(t *testing.T) {
	for _, endFirst := range []bool{true, false} {
		tc := newTestCache(t, "http://upstream.invalid", nil)
		rp := &repo{key: "up/repo.git"}
		call := newRefreshCall()
		served := &cachedServe{call: call, reason: servedCachedSlow}
		if endFirst {
			tc.endRefresh(rp, call, resultFetched, time.Second)
			tc.servedCached(rp, served)
		} else {
			tc.servedCached(rp, served)
			tc.endRefresh(rp, call, resultFetched, time.Second)
		}
		tc.servedCached(rp, served)
		if got := strings.Count(tc.logs.String(), "refresh finished after serving cached copy"); got != 1 {
			t.Errorf("end first %v: logged the end %d times, want once:\n%s", endFirst, got, tc.logs.String())
		}
	}
}
