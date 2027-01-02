package handler

import (
	"context"
	"crypto/md5"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// releaseArchive is an upstream repository whose release file and index
// change together, one generation at a time.
type releaseArchive struct {
	gen atomic.Int32
	// releasePath and indexPath are the request paths, release renders the
	// release file listing the checksum of index for a generation.
	releasePath, indexPath string
	release                func(index string) string
}

func blake2bHex(body []byte) string {
	return listedSum{kind: sumBLAKE2b}.of(body)
}

func indexBody(gen int32) string { return fmt.Sprintf("index generation %d\n", gen) }

func (a *releaseArchive) serve(w http.ResponseWriter, r *http.Request) {
	gen := a.gen.Load()
	index := indexBody(gen)
	switch r.URL.Path {
	case "/" + a.releasePath:
		_, _ = w.Write([]byte(a.release(index)))
	case "/" + a.indexPath:
		_, _ = w.Write([]byte(index))
	default:
		http.NotFound(w, r)
	}
}

type releaseIndexCase struct {
	name      string
	ecosystem string
	archive   *releaseArchive
	handler   func(p *Proxy, upstreamURL string) (http.Handler, func(path string) string)
}

func releaseIndexCases() []releaseIndexCase {
	return []releaseIndexCase{
		{
			name:      "debian InRelease",
			ecosystem: "debian",
			archive: &releaseArchive{
				releasePath: "dists/stable/InRelease",
				indexPath:   "dists/stable/main/binary-amd64/Packages",
				release: func(index string) string {
					return "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\nSuite: stable\nMD5Sum:\n 00000000000000000000000000000000 1 main/binary-amd64/Packages\nSHA256:\n" +
						fmt.Sprintf(" %s %d main/binary-amd64/Packages\n", sha256Hex(index), len(index)) +
						"-----BEGIN PGP SIGNATURE-----\n\nxx\n-----END PGP SIGNATURE-----\n"
				},
			},
			handler: func(p *Proxy, upstreamURL string) (http.Handler, func(string) string) {
				h := NewDebianHandler(p, "http://proxy.test", upstreamURL, nil)
				return h.Routes(), func(path string) string { return h.metadataCacheKeyFor("", h.upstreamURL, path) }
			},
		},
		{
			name:      "rpm repomd.xml",
			ecosystem: "rpm",
			archive: &releaseArchive{
				releasePath: "f/39/os/repodata/repomd.xml",
				indexPath:   "f/39/os/repodata/primary.xml.gz",
				release: func(index string) string {
					return `<?xml version="1.0" encoding="UTF-8"?>
<repomd xmlns="http://linux.duke.edu/metadata/repo"><revision>1</revision>
<data type="primary"><checksum type="sha256">` + sha256Hex(index) + `</checksum><location href="repodata/primary.xml.gz"/></data>
</repomd>`
				},
			},
			handler: func(p *Proxy, upstreamURL string) (http.Handler, func(string) string) {
				h := NewRPMHandlerWithUpstream(p, "http://proxy.test", upstreamURL)
				return h.Routes(), h.metadataCacheKey
			},
		},
		{
			name:      "alt base/release",
			ecosystem: "rpm",
			archive: &releaseArchive{
				releasePath: "c10f2/branch/x86_64/base/release",
				indexPath:   "c10f2/branch/x86_64/base/pkglist.classic.xz",
				release: func(index string) string {
					return "Origin: ALT Linux Team\nSuite: c10f2\nMD5Sum:\n 00000000000000000000000000000000 1 base/pkglist.classic.xz\nBLAKE2b:\n" +
						fmt.Sprintf(" %s %d base/pkglist.classic.xz\n", blake2bHex([]byte(index)), len(index)) +
						"\n-----BEGIN PGP SIGNATURE-----\n\nxx\n-----END PGP SIGNATURE-----\n"
				},
			},
			handler: func(p *Proxy, upstreamURL string) (http.Handler, func(string) string) {
				h := NewRPMHandlerWithUpstream(p, "http://proxy.test", upstreamURL)
				return h.Routes(), h.metadataCacheKey
			},
		},
		{
			name:      "alt base/release with md5 only",
			ecosystem: "rpm",
			archive: &releaseArchive{
				releasePath: "p9/branch/x86_64/base/release",
				indexPath:   "p9/branch/x86_64/base/pkglist.classic.xz",
				release: func(index string) string {
					return "Origin: ALT Linux Team\nSuite: p9\nMD5Sum:\n" +
						fmt.Sprintf(" %x %d base/pkglist.classic.xz\n", md5.Sum([]byte(index)), len(index)) +
						"\n-----BEGIN PGP SIGNATURE-----\n\nxx\n-----END PGP SIGNATURE-----\n"
				},
			},
			handler: func(p *Proxy, upstreamURL string) (http.Handler, func(string) string) {
				h := NewRPMHandlerWithUpstream(p, "http://proxy.test", upstreamURL)
				return h.Routes(), h.metadataCacheKey
			},
		},
	}
}

// TestListedIndexOverSizeLimit checks that an index the cached release file
// lists is still served when it is larger than the metadata size limit.
func TestListedIndexOverSizeLimit(t *testing.T) {
	const (
		release = "p10/branch/x86_64/base/release"
		index   = "p10/branch/x86_64/base/pkglist.classic.xz"
	)
	body := strings.Repeat("x", 4096)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path[1:] {
		case release:
			_, _ = fmt.Fprintf(w, "Suite: p10\nBLAKE2b:\n %s %d base/pkglist.classic.xz\n", blake2bHex([]byte(body)), len(body))
		case index:
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.MetadataMaxSize = 1024
	proxy.HTTPClient = upstream.Client()
	h := NewRPMHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL).Routes()

	getBody(t, h, release)
	if got := getBody(t, h, index); got != body {
		t.Errorf("index is %d bytes, want %d", len(got), len(body))
	}
}

func getBody(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, w.Code, w.Body)
	}
	return w.Body.String()
}

// TestIndexFollowsCachedRelease checks that the index files a release file
// lists are served as that release file lists them, whatever the index's own
// cache entry says.
func TestIndexFollowsCachedRelease(t *testing.T) {
	for _, tc := range releaseIndexCases() {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.archive
			upstream := httptest.NewServer(http.HandlerFunc(a.serve))
			t.Cleanup(upstream.Close)
			proxy, db, _, _ := setupTestProxy(t)
			proxy.CacheMetadata = true
			proxy.MetadataTTL = time.Hour
			proxy.HTTPClient = upstream.Client()
			h, key := tc.handler(proxy, upstream.URL)
			expire := func(path string) {
				t.Helper()
				if _, err := db.ExpireMetadataCache(tc.ecosystem, []string{key(path)}, time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
			}

			getBody(t, h, a.releasePath)
			if got := getBody(t, h, a.indexPath); got != indexBody(0) {
				t.Fatalf("index = %q", got)
			}

			// The index entry expires before the release file's while
			// upstream moves on: the cached release still lists generation 0.
			a.gen.Store(1)
			expire(a.indexPath)
			if got := getBody(t, h, a.indexPath); got != indexBody(0) {
				t.Errorf("index after its entry expired = %q, want the one the cached release lists", got)
			}

			// The release file is refetched while the index is still cached:
			// the index must follow it.
			expire(a.releasePath)
			getBody(t, h, a.releasePath)
			if got := getBody(t, h, a.indexPath); got != indexBody(1) {
				t.Errorf("index after release refetch = %q, want %q", got, indexBody(1))
			}
		})
	}
}

// TestIndexMismatchExpiresRelease checks that when upstream only has an
// index newer than the cached release file, the release file is refetched
// on its next request, so the next update gets a matching pair.
func TestIndexMismatchExpiresRelease(t *testing.T) {
	for _, tc := range releaseIndexCases() {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.archive
			upstream := httptest.NewServer(http.HandlerFunc(a.serve))
			t.Cleanup(upstream.Close)
			proxy, _, _, _ := setupTestProxy(t)
			proxy.CacheMetadata = true
			proxy.MetadataTTL = time.Hour
			proxy.HTTPClient = upstream.Client()
			h, _ := tc.handler(proxy, upstream.URL)

			first := getBody(t, h, a.releasePath)
			a.gen.Store(1)
			if got := getBody(t, h, a.indexPath); got != indexBody(1) {
				t.Fatalf("index = %q", got)
			}
			if got := getBody(t, h, a.releasePath); got == first {
				t.Errorf("release file still the cached one, which does not list the index served")
			}
		})
	}
}

// debianSuite serves an APT suite with both InRelease and Release, and the
// legacy per-component Release that lists no checksums.
func debianSuite(t *testing.T) (*atomic.Int32, http.Handler, func(path string)) {
	t.Helper()
	const index = "main/binary-amd64/Packages"
	var gen atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := indexBody(gen.Load())
		release := fmt.Sprintf("Suite: stable\nSHA256:\n %s %d %s\n", sha256Hex(body), len(body), index)
		switch r.URL.Path {
		case "/dists/stable/InRelease":
			_, _ = w.Write([]byte("-----BEGIN PGP SIGNED MESSAGE-----\n\n" + release + "-----BEGIN PGP SIGNATURE-----\n"))
		case "/dists/stable/Release":
			_, _ = w.Write([]byte(release))
		case "/dists/stable/main/binary-amd64/Release":
			_, _ = w.Write([]byte("Archive: stable\nComponent: main\nArchitecture: amd64\n"))
		case "/dists/stable/" + index:
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	proxy, db, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.HTTPClient = upstream.Client()
	h := NewDebianHandler(proxy, "http://proxy.test", upstream.URL, nil)
	expire := func(path string) {
		t.Helper()
		key := h.metadataCacheKeyFor("", h.upstreamURL, path)
		if _, err := db.ExpireMetadataCache("debian", []string{key}, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	return &gen, h.Routes(), expire
}

// TestDebianIndexFollowsLatestReleaseFile checks that with both InRelease
// and Release cached, the index follows the one fetched last, which is what
// the client asking for the index just read.
func TestDebianIndexFollowsLatestReleaseFile(t *testing.T) {
	const index = "dists/stable/main/binary-amd64/Packages"
	gen, h, expire := debianSuite(t)

	getBody(t, h, "dists/stable/InRelease")
	getBody(t, h, index)
	gen.Store(1)
	time.Sleep(time.Millisecond)
	getBody(t, h, "dists/stable/Release")
	if got := getBody(t, h, index); got != indexBody(1) {
		t.Errorf("index after a fresh Release = %q, want %q", got, indexBody(1))
	}

	// And back: a fresh InRelease wins over the older Release.
	gen.Store(2)
	expire("dists/stable/InRelease")
	time.Sleep(time.Millisecond)
	getBody(t, h, "dists/stable/InRelease")
	if got := getBody(t, h, index); got != indexBody(2) {
		t.Errorf("index after a fresh InRelease = %q, want %q", got, indexBody(2))
	}
}

// TestDebianIndexSkipsReleaseWithoutListing checks that a cached release
// file that lists nothing for the index, such as the legacy per-component
// Release, does not stop the lookup at the suite's release file.
func TestDebianIndexSkipsReleaseWithoutListing(t *testing.T) {
	const index = "dists/stable/main/binary-amd64/Packages"
	gen, h, expire := debianSuite(t)

	getBody(t, h, "dists/stable/InRelease")
	getBody(t, h, "dists/stable/main/binary-amd64/Release")
	getBody(t, h, index)
	gen.Store(1)
	expire("dists/stable/InRelease")
	getBody(t, h, "dists/stable/InRelease")
	if got := getBody(t, h, index); got != indexBody(1) {
		t.Errorf("index after InRelease refetch = %q, want %q", got, indexBody(1))
	}
}

// TestCachedReleaseChecksStoredBytes checks that a release file whose stored
// bytes no longer match its row, because another instance replaced them, is
// not used to decide which index to serve.
func TestCachedReleaseChecksStoredBytes(t *testing.T) {
	proxy, db, store, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	path := seedMetadataRow(t, db, store)
	if proxy.readCachedRelease(context.Background(), "test", "pkg") == nil {
		t.Fatal("matching release file not read")
	}
	store.mu.Lock()
	store.files[path] = []byte(`{"v":2}`)
	store.mu.Unlock()
	if release := proxy.readCachedRelease(context.Background(), "test", "pkg"); release != nil {
		t.Errorf("read a release file whose bytes don't match its row: %q", release.body)
	}
}

// TestALTIndexCheckedAgainstStoredBytes checks that an instance that didn't
// fetch an ALT index itself, and so has only the row's sha256 for it, serves
// the stored copy once it has matched it against the BLAKE2b the release
// file lists, and that files base/release doesn't list are not cached.
func TestALTIndexCheckedAgainstStoredBytes(t *testing.T) {
	const (
		release  = "c10f2/branch/x86_64/base/release"
		index    = "c10f2/branch/x86_64/base/pkglist.classic.xz"
		contents = "c10f2/branch/x86_64/base/contents_index"
	)
	hits := map[string]*atomic.Int32{index: {}, contents: {}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path[1:]
		if n := hits[path]; n != nil {
			n.Add(1)
		}
		switch path {
		case release:
			_, _ = fmt.Fprintf(w, "Suite: c10f2\nBLAKE2b:\n %s %d base/pkglist.classic.xz\n", blake2bHex([]byte(indexBody(0))), len(indexBody(0)))
		case index, contents:
			_, _ = w.Write([]byte(indexBody(0)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.HTTPClient = upstream.Client()
	h := NewRPMHandlerWithUpstream(proxy, "http://proxy.test", upstream.URL).Routes()

	getBody(t, h, release)
	getBody(t, h, index)
	proxy.indexSums.Clear()
	for range 2 {
		if got := getBody(t, h, index); got != indexBody(0) {
			t.Fatalf("index = %q", got)
		}
	}
	if n := hits[index].Load(); n != 1 {
		t.Errorf("index fetched from upstream %d times, want 1", n)
	}

	getBody(t, h, contents)
	getBody(t, h, contents)
	if n := hits[contents].Load(); n != 2 {
		t.Errorf("contents_index fetched from upstream %d times, want 2", n)
	}
}

// TestListedIndexOverMaxSizeIsCached checks that an index a release file
// lists is relayed through storage, so one over metadata_max_size, which
// bounds the release file read into memory, is cached like any other, and
// replaced once upstream publishes another.
func TestListedIndexOverMaxSizeIsCached(t *testing.T) {
	const (
		releasePath = "/dists/stable/InRelease"
		indexPath   = "/dists/stable/main/binary-amd64/Packages"
	)
	var index atomic.Value
	index.Store(strings.Repeat("v1", 4096))
	u := newCountingUpstream(t, func(path string) (string, bool) {
		body := index.Load().(string)
		switch path {
		case releasePath:
			return fmt.Sprintf("Suite: stable\nSHA256:\n %s %d main/binary-amd64/Packages\n", sha256Hex(body), len(body)), true
		case indexPath:
			return body, true
		}
		return "", false
	})
	proxy, db, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	proxy.MetadataMaxSize = 1024
	handler := NewDebianHandler(proxy, "http://proxy.test", u.server.URL, nil)
	h := handler.Routes()
	get := func(path, want string) {
		t.Helper()
		if w := goGet(h, path); w.Code != http.StatusOK || want != "" && w.Body.String() != want {
			t.Fatalf("GET %s = %d, %d bytes, want the %d-byte index", path, w.Code, w.Body.Len(), len(want))
		}
	}

	get(releasePath, "")
	for range 2 {
		get(indexPath, index.Load().(string))
	}
	if got := u.count(indexPath); got != 1 {
		t.Errorf("upstream requests for the index = %d, want 1", got)
	}

	index.Store(strings.Repeat("v2", 4096))
	if err := db.ExpireMetadataEntry("debian", handler.metadataCacheKeyFor("", handler.upstreamURL, strings.TrimPrefix(releasePath, "/"))); err != nil {
		t.Fatal(err)
	}
	get(releasePath, "")
	for range 2 {
		get(indexPath, index.Load().(string))
	}
	if got := u.count(indexPath); got != 2 {
		t.Errorf("upstream requests for the index after it changed = %d, want 2", got)
	}
}
