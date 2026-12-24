package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/database"
)

const (
	pomDatePath = "/org/grails/grails-core/6.0.0/grails-core-6.0.0.pom"
	pomDate     = "Tue, 05 Mar 2024 10:11:12 GMT"
	pomPath7    = "/org/grails/grails-core/7.0.0/grails-core-7.0.0.pom"
)

// pomDateUpstream serves a .pom with the Last-Modified in *date, none
// when it is empty, and counts its requests.
func pomDateUpstream(t *testing.T, date *atomic.Value) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if d, _ := date.Load().(string); d != "" {
			w.Header().Set("Last-Modified", d)
		}
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func pomRequest(h http.Handler, method string) *httptest.ResponseRecorder {
	return pomAt(h, method, pomDatePath)
}

func pomAt(h http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

// pomHandlers returns a function building a handler, with nothing tried
// yet, that serves up as the default repository and at /repo/ as "repo".
func pomHandlers(t *testing.T, up *httptest.Server) (*database.DB, func() http.Handler) {
	t.Helper()
	proxy, db, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	return db, func() http.Handler {
		return NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).
			WithRepositories(map[string]string{"repo": up.URL + "/repo"}).Routes()
	}
}

// forgetTimes drops stored publish times, as a proxy that didn't keep them
// with cooldown off left them.
func forgetTimes(t *testing.T, db *database.DB) {
	t.Helper()
	if _, err := db.Exec("UPDATE versions SET published_at = NULL"); err != nil {
		t.Fatal(err)
	}
}

// With cooldown off, a .pom carries the version's publish time, on the
// miss and on hits.
func TestMavenPomCarriesPublishTime(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, requests := pomDateUpstream(t, &date)
	proxy, _, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	h := NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).Routes()

	for _, step := range []struct{ name, method string }{
		{"cold HEAD", http.MethodHead},
		{"cached GET", http.MethodGet},
		{"cached HEAD", http.MethodHead},
	} {
		w := pomRequest(h, step.method)
		if w.Code != http.StatusOK || w.Header().Get("Last-Modified") != pomDate {
			t.Errorf("%s: status %d, Last-Modified %q; want 200, %q", step.name, w.Code, w.Header().Get("Last-Modified"), pomDate)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("upstream requests = %d, want 1", n)
	}
}

// A .pom whose upstream sends no Last-Modified gets none, not the fetch
// time, while one that sends it gets it.
func TestMavenPomNoInventedDate(t *testing.T) {
	var date atomic.Value
	date.Store("")
	up, _ := pomDateUpstream(t, &date)
	db, handler := pomHandlers(t, up)
	h := handler()

	for _, method := range []string{http.MethodGet, http.MethodGet, http.MethodHead} {
		if w := pomRequest(h, method); w.Code != http.StatusOK || w.Header().Get("Last-Modified") != "" {
			t.Errorf("%s: status %d, Last-Modified %q; want 200 and none", method, w.Code, w.Header().Get("Last-Modified"))
		}
	}
	forgetTimes(t, db)
	if w := pomRequest(handler(), http.MethodHead); w.Header().Get("Last-Modified") != "" {
		t.Errorf("pre-upgrade HEAD: Last-Modified %q, want none", w.Header().Get("Last-Modified"))
	}
	date.Store(pomDate)
	if lm := pomAt(h, http.MethodGet, pomPath7).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf("dated .pom: Last-Modified %q, want %q", lm, pomDate)
	}
}

// Upstream is asked a version's missing time once, not on every HEAD.
func TestMavenPomNoDateAskedOnce(t *testing.T) {
	var date atomic.Value
	date.Store("")
	up, requests := pomDateUpstream(t, &date)
	db, handler := pomHandlers(t, up)

	h := handler()
	for range 5 {
		pomRequest(h, http.MethodHead)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("fetched .pom: upstream requests = %d, want 1", n)
	}
	forgetTimes(t, db)
	h = handler()
	for range 5 {
		pomRequest(h, http.MethodHead)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("pre-upgrade .pom: upstream requests = %d, want 2", n)
	}
}

// A .pom cached without its time, as before the upgrade, gets it on its
// first GET and on its first HEAD.
func TestMavenPomTimeBackfilled(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, requests := pomDateUpstream(t, &date)
	db, handler := pomHandlers(t, up)
	pomRequest(handler(), http.MethodGet)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		forgetTimes(t, db)
		before := requests.Load()
		h := handler()
		for i := range 2 {
			if lm := pomRequest(h, method).Header().Get("Last-Modified"); lm != pomDate {
				t.Errorf("%s %d: Last-Modified %q, want %q", method, i+1, lm, pomDate)
			}
		}
		if n := requests.Load() - before; n != 1 {
			t.Errorf("%s: upstream requests = %d, want 1", method, n)
		}
	}
}

// With upstream hanging, the first request on a pre-upgrade .pom waits
// pomTimeWait for its time and the next does not wait.
func TestMavenPomTimeHungUpstream(t *testing.T) {
	var hang atomic.Bool
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() && r.Method == http.MethodHead {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Last-Modified", pomDate)
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	defer func(w time.Duration) { pomTimeWait = w }(pomTimeWait)
	db, handler := pomHandlers(t, srv)
	pomRequest(handler(), http.MethodGet)
	forgetTimes(t, db)
	hang.Store(true)

	for _, method := range []string{http.MethodHead, http.MethodGet} {
		h := handler()
		// The second wait is long so that a slow runner can't pass for one.
		for i, wait := range []time.Duration{100 * time.Millisecond, 5 * time.Second} {
			pomTimeWait = wait
			start := time.Now()
			w := pomRequest(h, method)
			took := time.Since(start)
			if i == 0 && took < wait {
				t.Errorf("%s 1 took %v, want at least %v", method, took, wait)
			}
			if i == 1 && took >= wait {
				t.Errorf("%s 2 took %v, want it not to wait %v", method, took, wait)
			}
			if w.Code != http.StatusOK || w.Header().Get("Last-Modified") != "" {
				t.Errorf("%s %d: status %d, Last-Modified %q; want 200 and none", method, i+1, w.Code, w.Header().Get("Last-Modified"))
			}
		}
	}
}

// A jar and a SNAPSHOT .pom get no date. A .pom dated in the future gets
// the response time, so a client's cooldown holds it as the proxy's does.
func TestMavenPomDateScope(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, _ := pomDateUpstream(t, &date)
	_, handler := pomHandlers(t, up)
	h := handler()
	head := func(path string) string { return pomAt(h, http.MethodHead, path).Header().Get("Last-Modified") }

	pomRequest(h, http.MethodGet)
	if lm := head("/org/grails/grails-core/6.0.0/grails-core-6.0.0.jar"); lm != "" {
		t.Errorf("jar: Last-Modified %q, want none", lm)
	}
	if lm := head("/org/grails/grails-core/6.1.0-SNAPSHOT/grails-core-6.1.0-SNAPSHOT.pom"); lm != "" {
		t.Errorf("SNAPSHOT pom: Last-Modified %q, want none", lm)
	}
	date.Store("Fri, 01 Jan 2100 00:00:00 GMT")
	before := time.Now().Truncate(time.Second)
	lm, err := http.ParseTime(head(pomPath7))
	if err != nil || lm.Before(before) || lm.After(time.Now()) {
		t.Errorf("future date: Last-Modified %v (%v), want the response time", lm, err)
	}
}

// A named repository's pre-upgrade .pom gets the time from its own
// upstream, stored under its own key.
func TestMavenPomTimeRepository(t *testing.T) {
	const repoDate = "Wed, 06 Mar 2024 10:11:12 GMT"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", pomDate)
		if strings.HasPrefix(r.URL.Path, "/repo/") {
			w.Header().Set("Last-Modified", repoDate)
		}
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	db, handler := pomHandlers(t, srv)
	pomAt(handler(), http.MethodGet, "/repo"+pomDatePath)
	forgetTimes(t, db)

	h := handler()
	if lm := pomAt(h, http.MethodGet, "/repo"+pomDatePath).Header().Get("Last-Modified"); lm != repoDate {
		t.Errorf("repository GET: Last-Modified %q, want %q", lm, repoDate)
	}
	key := canonicalVersionPURL("maven", "org.grails:grails-core", "6.0.0") + "?repository_url=" + url.QueryEscape(srv.URL+"/repo")
	if ver, err := db.GetVersionByPURL(key); err != nil || ver == nil || !ver.PublishedAt.Valid {
		t.Fatalf("stored time under %s: %v, %v", key, ver, err)
	}
	if lm := pomRequest(h, http.MethodHead).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf("default HEAD: Last-Modified %q, want %q", lm, pomDate)
	}
}

// A pre-upgrade Gradle .module gets the version's time from its .pom.
func TestMavenModuleTime(t *testing.T) {
	const modulePath = "/org/grails/grails-core/6.0.0/grails-core-6.0.0.module"
	var date atomic.Value
	date.Store(pomDate)
	up, _ := pomDateUpstream(t, &date)
	db, handler := pomHandlers(t, up)
	pomAt(handler(), http.MethodGet, modulePath)
	forgetTimes(t, db)

	if lm := pomAt(handler(), http.MethodGet, modulePath).Header().Get("Last-Modified"); lm != pomDate {
		t.Errorf(".module GET: Last-Modified %q, want %q", lm, pomDate)
	}
}

// Requests for a version share the running lookup of its time.
func TestMavenPomTimeShared(t *testing.T) {
	var heads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads.Add(1)
			time.Sleep(300 * time.Millisecond)
		}
		w.Header().Set("Last-Modified", pomDate)
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	db, handler := pomHandlers(t, srv)
	pomRequest(handler(), http.MethodGet)
	forgetTimes(t, db)

	h := handler()
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			if lm := pomRequest(h, http.MethodGet).Header().Get("Last-Modified"); lm != pomDate {
				t.Errorf("GET %d: Last-Modified %q, want %q", i+1, lm, pomDate)
			}
		})
	}
	wg.Wait()
	if n := heads.Load(); n != 1 {
		t.Errorf("upstream HEADs = %d, want 1", n)
	}
}

// Once a wait for upstream times out, requests for other versions don't
// wait.
func TestMavenPomTimeBreaker(t *testing.T) {
	var hang atomic.Bool
	var heads atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() && r.Method == http.MethodHead {
			heads.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Last-Modified", pomDate)
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	defer func(w time.Duration) { pomTimeWait = w }(pomTimeWait)
	pomTimeWait = 100 * time.Millisecond
	db, handler := pomHandlers(t, srv)
	poms := []string{pomDatePath, pomPath7, "/org/grails/grails-core/8.0.0/grails-core-8.0.0.pom"}
	for _, p := range poms {
		pomAt(handler(), http.MethodGet, p)
	}
	forgetTimes(t, db)
	hang.Store(true)

	h := handler()
	for i, p := range poms {
		start := time.Now()
		pomAt(h, http.MethodGet, p)
		took := time.Since(start)
		if i == 0 {
			if took < pomTimeWait {
				t.Errorf("GET %s took %v, want at least %v", p, took, pomTimeWait)
			}
			// Long from here on so that a slow runner can't pass for a wait.
			pomTimeWait = 5 * time.Second
		} else if took >= pomTimeWait {
			t.Errorf("GET %s took %v, want it not to wait %v", p, took, pomTimeWait)
		}
	}
	// Let each lookup read the database before it is removed.
	for deadline := time.Now().Add(2 * time.Second); heads.Load() < int32(len(poms)) && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
}

// The background lookup gives up after pomTimeLookup.
func TestMavenPomTimeLookupTimeout(t *testing.T) {
	var cancelled atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			select {
			case <-release:
			case <-r.Context().Done():
				cancelled.Add(1)
			}
			return
		}
		w.Header().Set("Last-Modified", pomDate)
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	defer func(w, l time.Duration) { pomTimeWait, pomTimeLookup = w, l }(pomTimeWait, pomTimeLookup)
	pomTimeWait, pomTimeLookup = 50*time.Millisecond, 200*time.Millisecond
	db, handler := pomHandlers(t, srv)
	pomRequest(handler(), http.MethodGet)
	forgetTimes(t, db)

	pomRequest(handler(), http.MethodHead)
	deadline := time.Now().Add(time.Second)
	for cancelled.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if cancelled.Load() == 0 {
		t.Error("lookup still running after 1s")
	}
}

// With cooldown on, the cooldown check's lookup is the only one.
func TestMavenPomCooldownAsksOnce(t *testing.T) {
	var date atomic.Value
	date.Store("")
	up, requests := pomDateUpstream(t, &date)
	proxy, _, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	handler := func() http.Handler { return NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).Routes() }
	pomRequest(handler(), http.MethodGet)

	before := requests.Load()
	pomRequest(handler(), http.MethodHead)
	if n := requests.Load() - before; n != 1 {
		t.Errorf("upstream requests = %d, want 1", n)
	}
}

// When the lookups are full, finished ones past their retry time make
// room; running ones are kept, and no lookup starts while full.
func TestMavenPomTimeBounded(t *testing.T) {
	h := &MavenHandler{timeLookups: map[string]*timeLookup{}}
	for i := range maxTimeLookups {
		l := &timeLookup{done: make(chan struct{})}
		if i%2 == 0 {
			l.retry = time.Now().Add(-time.Second)
		}
		h.timeLookups[strconv.Itoa(i)] = l
	}
	if h.lookupTime(mavenSource{}, "", "", "new", false) == nil {
		t.Fatal("no lookup with expired entries to drop")
	}
	if n := len(h.timeLookups); n != maxTimeLookups/2+1 {
		t.Errorf("entries = %d, want %d", n, maxTimeLookups/2+1)
	}
	for i := range maxTimeLookups {
		h.timeLookups["running"+strconv.Itoa(i)] = &timeLookup{done: make(chan struct{})}
	}
	n := len(h.timeLookups)
	if h.lookupTime(mavenSource{}, "", "", "other", false) != nil || len(h.timeLookups) != n {
		t.Errorf("full of running lookups: entries %d -> %d, want a refusal", n, len(h.timeLookups))
	}
}

// With direct_serve, a HEAD on a .pom, marked as the server marks every
// HEAD, is still answered with the version's publish time.
func TestMavenPomDateDirectServe(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, _ := pomDateUpstream(t, &date)
	proxy, _, store, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	proxy.DirectServe = true
	store.signedURL = "https://bucket.example/signed"
	h := NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).Routes()
	head := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodHead, pomDatePath, nil)
		h.ServeHTTP(w, r.WithContext(ServingHead(r.Context())))
		return w
	}

	for _, name := range []string{"cold HEAD", "cached HEAD"} {
		if w := head(); w.Code != http.StatusOK || w.Header().Get("Last-Modified") != pomDate {
			t.Errorf("%s: status %d, Last-Modified %q; want 200, %q", name, w.Code, w.Header().Get("Last-Modified"), pomDate)
		}
	}
}

// At most maxRunningLookups lookups run at once; a request past that gets
// no time and starts none, and one starts again once a slot is free.
func TestMavenPomTimeRunningBounded(t *testing.T) {
	var hang atomic.Bool
	var heads atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() && r.Method == http.MethodHead {
			heads.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Last-Modified", pomDate)
		_, _ = io.WriteString(w, "<project/>")
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(free)
	defer func(w time.Duration) { pomTimeWait = w }(pomTimeWait)
	pomTimeWait = 10 * time.Millisecond
	db, handler := pomHandlers(t, srv)
	pom := func(i int) string {
		return "/org/grails/grails-core/" + strconv.Itoa(i) + ".0.0/grails-core-" + strconv.Itoa(i) + ".0.0.pom"
	}
	n := maxRunningLookups + 4
	for i := range n {
		pomAt(handler(), http.MethodGet, pom(i))
	}
	forgetTimes(t, db)
	hang.Store(true)

	h := handler()
	for i := range n {
		pomAt(h, http.MethodGet, pom(i))
	}
	waitFor := func(want int32) int32 {
		deadline := time.Now().Add(2 * time.Second)
		for heads.Load() < want && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		return heads.Load()
	}
	if got := waitFor(maxRunningLookups); got != maxRunningLookups {
		t.Fatalf("upstream HEADs = %d, want %d", got, maxRunningLookups)
	}
	hang.Store(false)
	free()
	// Requests don't wait after the timed-out waits above, so the lookup
	// one request starts gives its time to a later one.
	var lm string
	for deadline := time.Now().Add(2 * time.Second); lm != pomDate && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		lm = pomAt(h, http.MethodGet, pom(n-1)).Header().Get("Last-Modified")
	}
	if lm != pomDate {
		t.Errorf("after slots freed: Last-Modified %q, want %q", lm, pomDate)
	}
}

// A version exempt from cooldown, cached before its time was stored, gets
// its time: the cooldown check returns before reading it.
func TestMavenPomTimeExempt(t *testing.T) {
	var date atomic.Value
	date.Store(pomDate)
	up, _ := pomDateUpstream(t, &date)
	proxy, db, _, _ := setupTestProxy(t)
	useRealFetcher(t, proxy, up)
	proxy.Cooldown = &cooldown.Config{Default: "3d"}
	proxy.CooldownExempt = exemptions(t, "pkg:maven/org.grails/grails-core@6.0.0")
	handler := func() http.Handler { return NewMavenHandler(proxy, "http://localhost", up.URL, up.URL).Routes() }
	pomRequest(handler(), http.MethodGet)
	forgetTimes(t, db)

	h := handler()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if w := pomRequest(h, method); w.Code != http.StatusOK || w.Header().Get("Last-Modified") != pomDate {
			t.Errorf("%s: status %d, Last-Modified %q; want 200, %q", method, w.Code, w.Header().Get("Last-Modified"), pomDate)
		}
	}
}
