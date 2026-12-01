package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heldUpstream serves one document, which set replaces, counts its requests
// and, after hold, keeps each waiting until release.
type heldUpstream struct {
	*httptest.Server
	mu       sync.Mutex
	body     string
	status   int
	held     chan struct{}
	requests atomic.Int64
}

func newHeldUpstream(t *testing.T, body string) *heldUpstream {
	t.Helper()
	u := &heldUpstream{body: body}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		u.requests.Add(1)
		u.mu.Lock()
		held, body, status := u.held, u.body, u.status
		u.mu.Unlock()
		if held != nil {
			<-held
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", contentTypeJSON)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *heldUpstream) set(body string, status int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.body, u.status = body, status
}

func (u *heldUpstream) hold() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.held = make(chan struct{})
}

func (u *heldUpstream) release() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.held != nil {
		close(u.held)
		u.held = nil
	}
}

// refreshWaitProxy is a proxy with metadata_refresh_wait at wait whose cache
// holds the document "old" for ecosystem, past its TTL, while the upstream
// serves "new" and keeps every request waiting until release.
func refreshWaitProxy(t *testing.T, ecosystem string, wait time.Duration) (*Proxy, *heldUpstream) {
	t.Helper()
	u := newHeldUpstream(t, "old")
	proxy, _, _, _ := setupTestProxy(t)
	proxy.HTTPClient = u.Client()
	proxy.CacheMetadata, proxy.MetadataTTL = true, time.Hour
	proxy.MetadataRefreshWait, proxy.MetadataStaleMaxAge = wait, 24*time.Hour
	t.Cleanup(func() {
		u.release()
		proxy.WaitForMetadataRefreshes()
	})
	if got := lookupDoc(t, proxy, ecosystem, u); got != "old" {
		t.Fatalf("first lookup = %q", got)
	}
	expireCachedMetadata(t, proxy, ecosystem, "doc")
	u.set("new", 0)
	u.hold()
	return proxy, u
}

// lookupDoc looks the document up and fails the test when the lookup is
// still waiting for the upstream after ten seconds.
func lookupDoc(t *testing.T, proxy *Proxy, ecosystem string, u *heldUpstream) string {
	t.Helper()
	res := lookupDocResult(t, proxy, ecosystem, u, nil)
	if res.err != nil {
		t.Fatalf("lookup: %v", res.err)
	}
	return string(res.body)
}

func lookupDocResult(t *testing.T, proxy *Proxy, ecosystem string, u *heldUpstream, validate func([]byte) error) metadataResult {
	t.Helper()
	done := make(chan metadataResult, 1)
	go func() {
		done <- proxy.lookupMetadata(context.Background(), ecosystem, "doc", u.URL+"/doc", contentTypeJSON, "", validate)
	}()
	select {
	case res := <-done:
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("the lookup waited for the upstream")
		return metadataResult{}
	}
}

// releaseSoon lets the held upstream answer once a request has reached it.
func releaseSoon(t *testing.T, u *heldUpstream, requests int64) {
	t.Helper()
	go func() {
		for u.requests.Load() < requests {
			time.Sleep(time.Millisecond)
		}
		u.release()
	}()
}

func TestRefreshWaitServesTheCachedCopyAndRefreshesInTheBackground(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "npm", 0)

	res := lookupDocResult(t, proxy, "npm", u, nil)
	if res.err != nil || string(res.body) != "old" || !res.fromCache || res.stale {
		t.Fatalf("lookup past the TTL = %q (fromCache %v, stale %v), %v; want the cached copy, as read from cache",
			res.body, res.fromCache, res.stale, res.err)
	}

	u.release()
	proxy.WaitForMetadataRefreshes()
	u.hold()
	if got := lookupDoc(t, proxy, "npm", u); got != "new" {
		t.Errorf("lookup after the refresh = %q, want the document the refresh stored", got)
	}
	if got := u.requests.Load(); got != 2 {
		t.Errorf("upstream requests = %d, want 2: the first fetch and one refresh", got)
	}
}

func TestRefreshWaitServesTheFreshDocumentWhenUpstreamAnswersInTime(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "npm", time.Minute)
	releaseSoon(t, u, 2)
	if got := lookupDoc(t, proxy, "npm", u); got != "new" {
		t.Errorf("lookup = %q, want the document upstream answered with in time", got)
	}
}

func TestRefreshWaitServesTheCachedCopyAfterTheWait(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "npm", 20*time.Millisecond)
	start := time.Now()
	if got := lookupDoc(t, proxy, "npm", u); got != "old" {
		t.Errorf("lookup = %q, want the cached copy", got)
	}
	if waited := time.Since(start); waited < 20*time.Millisecond {
		t.Errorf("lookup returned after %v, before metadata_refresh_wait ran out", waited)
	}
}

// Requests that wait for upstream as without the setting.
func TestRefreshWaitDoesNotApply(t *testing.T) {
	check := func([]byte) error { return nil }
	for name, tc := range map[string]struct {
		ecosystem string
		validate  func([]byte) error
		configure func(*testing.T, *Proxy)
	}{
		"off by default": {ecosystem: "npm", configure: func(_ *testing.T, p *Proxy) { p.MetadataStaleMaxAge = 0 }},
		"copy older than metadata_stale_max_age": {ecosystem: "npm", configure: func(t *testing.T, p *Proxy) {
			p.MetadataStaleMaxAge = 90 * time.Minute // The copy was fetched two hours ago.
		}},
		"indexes that name each other": {ecosystem: "debian"},
		"a caller that validates":      {ecosystem: "npm", validate: check},
		"metadata_ttl of 0":            {ecosystem: "npm", configure: func(_ *testing.T, p *Proxy) { p.MetadataTTL = 0 }},
		"too many refreshes running": {ecosystem: "npm", configure: func(_ *testing.T, p *Proxy) {
			p.refreshing = make(map[string]*backgroundRefresh)
			for i := range maxDetachedMetadataFetches {
				p.refreshing[string(rune('a'+i))] = &backgroundRefresh{}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			proxy, u := refreshWaitProxy(t, tc.ecosystem, 0)
			if tc.configure != nil {
				tc.configure(t, proxy)
			}
			releaseSoon(t, u, 2)
			res := lookupDocResult(t, proxy, tc.ecosystem, u, tc.validate)
			if res.err != nil || string(res.body) != "new" {
				t.Errorf("lookup = %q, %v; want to wait for the upstream's document", res.body, res.err)
			}
		})
	}
}

func TestRefreshWaitSharesOneRefresh(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "npm", 0)
	const callers = 20
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res := proxy.lookupMetadata(context.Background(), "npm", "doc", u.URL+"/doc", contentTypeJSON, "", nil); res.err != nil || string(res.body) != "old" {
				t.Errorf("lookup = %q, %v", res.body, res.err)
			}
		}()
	}
	wg.Wait()
	u.release()
	proxy.WaitForMetadataRefreshes()
	if got := u.requests.Load(); got != 2 {
		t.Errorf("upstream requests = %d, want 2: the first fetch and one shared refresh", got)
	}
}

// A refresh that fails leaves the cached copy in place for later requests.
func TestRefreshWaitKeepsTheCachedCopyWhenTheRefreshFails(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "npm", 0)
	u.set("", http.StatusInternalServerError)
	if got := lookupDoc(t, proxy, "npm", u); got != "old" {
		t.Fatalf("lookup = %q", got)
	}
	u.release()
	proxy.WaitForMetadataRefreshes()
	if got := lookupDoc(t, proxy, "npm", u); got != "old" {
		t.Errorf("lookup after the failed refresh = %q, want the cached copy", got)
	}
}

// The refresh carries on when the request that started it has gone.
func TestRefreshWaitOutlivesItsRequest(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "npm", time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan metadataResult, 1)
	go func() {
		done <- proxy.lookupMetadata(ctx, "npm", "doc", u.URL+"/doc", contentTypeJSON, "", nil)
	}()
	for u.requests.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if res := <-done; !errors.Is(res.err, context.Canceled) {
		t.Fatalf("cancelled lookup = %q, %v", res.body, res.err)
	}
	u.release()
	proxy.WaitForMetadataRefreshes()
	u.hold()
	if got := lookupDoc(t, proxy, "npm", u); got != "new" {
		t.Errorf("lookup after the refresh = %q, want the document it stored", got)
	}
}

func storedDoc(t *testing.T, proxy *Proxy, u *heldUpstream, gone string) metadataResult {
	t.Helper()
	done := make(chan metadataResult, 1)
	go func() {
		done <- proxy.storedMetadata(context.Background(), "npm", "doc", u.URL+"/doc", contentTypeJSON, "", nil, gone)
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("storedMetadata: %v", res.err)
		}
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("the lookup waited for the upstream")
		return metadataResult{}
	}
}

func TestRefreshWaitServesAStoredDocument(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "npm", 0)
	old := storedDoc(t, proxy, u, "")
	if !old.fromCache || old.stale || old.entry == nil {
		t.Fatalf("stored lookup past the TTL = %+v, want the stored copy, as read from cache", old)
	}
	oldDigest := old.entry.ContentDigest.String

	u.release()
	proxy.WaitForMetadataRefreshes()
	u.hold()
	if res := storedDoc(t, proxy, u, ""); res.entry.ContentDigest.String == oldDigest {
		t.Error("stored lookup after the refresh still has the old document")
	}
	if got := u.requests.Load(); got != 2 {
		t.Errorf("upstream requests = %d, want 2", got)
	}
}

// A caller that names its copy as gone is asking for another one.
func TestRefreshWaitFetchesAStoredDocumentNamedAsGone(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "npm", 0)
	entry, err := proxy.DB.GetMetadataCache("npm", "doc")
	if err != nil || entry == nil {
		t.Fatalf("metadata entry: %v", err)
	}
	releaseSoon(t, u, 2)
	if res := storedDoc(t, proxy, u, entry.ContentDigest.String); res.entry.ContentDigest.String == entry.ContentDigest.String {
		t.Error("served the copy the caller named as gone")
	}
}

// A ProxyCached route streams the stored copy, which is past its TTL but not
// stale: the upstream has not failed.
func TestRefreshWaitStreamsAProxyCachedDocumentWithoutAWarning(t *testing.T) {
	proxy, u := refreshWaitProxy(t, "gem", 0)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		proxy.ProxyCached(w, httptest.NewRequest(http.MethodGet, "/doc", nil), u.URL+"/doc", "gem", "doc")
		done <- w
	}()
	select {
	case w := <-done:
		if w.Code != http.StatusOK || w.Body.String() != "old" {
			t.Fatalf("status %d, body %q, want the cached copy", w.Code, w.Body.String())
		}
		if warning := w.Header().Get("Warning"); warning != "" {
			t.Errorf("Warning = %q, want none: the upstream has not failed", warning)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the request waited for the upstream")
	}
}

// The npm packument route answers from the cached packument while the
// upstream is slow, and serves the new release once the refresh stored it.
func TestRefreshWaitServesAnNPMPackument(t *testing.T) {
	packument := func(version string) string {
		return `{"name":"demo","dist-tags":{"latest":"` + version + `"},"versions":{"` + version +
			`":{"name":"demo","version":"` + version + `","dist":{"tarball":"https://registry.example/demo/-/demo-` + version + `.tgz"}}}}`
	}
	u := newHeldUpstream(t, packument("1.0.0"))
	proxy, _, _, _ := setupTestProxy(t)
	proxy.HTTPClient = u.Client()
	proxy.CacheMetadata, proxy.MetadataTTL = true, time.Hour
	proxy.MetadataRefreshWait, proxy.MetadataStaleMaxAge = 0, 24*time.Hour
	t.Cleanup(func() {
		u.release()
		proxy.WaitForMetadataRefreshes()
	})
	h := NewNPMHandler(proxy, "http://proxy.test", u.URL)

	get := func() string {
		t.Helper()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- serveNPM(t, h, http.MethodGet, "/demo", nil, nil) }()
		select {
		case w := <-done:
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			if warning := w.Header().Get("Warning"); warning != "" {
				t.Errorf("Warning = %q, want none: the upstream has not failed", warning)
			}
			return w.Body.String()
		case <-time.After(10 * time.Second):
			t.Fatal("the request waited for the upstream")
			return ""
		}
	}
	has := func(body, version string) bool { return strings.Contains(body, `"`+version+`"`) }

	if body := get(); !has(body, "1.0.0") {
		t.Fatalf("first packument = %s", body)
	}
	expireCachedMetadata(t, proxy, "npm", "demo")
	u.set(packument("2.0.0"), 0)
	u.hold()

	if body := get(); !has(body, "1.0.0") || has(body, "2.0.0") {
		t.Errorf("packument past the TTL = %s, want the cached one", body)
	}
	u.release()
	proxy.WaitForMetadataRefreshes()
	u.hold()
	if body := get(); !has(body, "2.0.0") {
		t.Errorf("packument after the refresh = %s, want the new release", body)
	}
}

// One refresh runs for a key however many requests ask for it, on a context
// that the request that started it does not cancel.
func TestRefreshInBackgroundRunsOncePerKey(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var runs atomic.Int64
	release := make(chan struct{})
	fetch := func(fetchCtx context.Context) metadataResult {
		runs.Add(1)
		<-release
		return metadataResult{err: fetchCtx.Err()}
	}
	first := proxy.refreshInBackground(ctx, "key", fetch)
	second := proxy.refreshInBackground(ctx, "key", fetch)
	other := proxy.refreshInBackground(ctx, "other", fetch)
	if first == nil || second != first || other == first {
		t.Fatalf("refreshes = %p, %p, %p; want one for each key", first, second, other)
	}
	close(release)
	proxy.WaitForMetadataRefreshes()
	if got := runs.Load(); got != 2 {
		t.Errorf("fetch ran %d times, want once for each key", got)
	}
	if first.res.err != nil {
		t.Errorf("the refresh saw its request's cancellation: %v", first.res.err)
	}
	if again := proxy.refreshInBackground(context.Background(), "key", func(context.Context) metadataResult { return metadataResult{} }); again == first {
		t.Error("a finished refresh was handed out again")
	}
	proxy.WaitForMetadataRefreshes()
}
