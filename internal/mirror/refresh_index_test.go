package mirror

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/handler"
)

// indexServer serves repository index documents that a test can change.
type indexServer struct {
	*httptest.Server
	mu       sync.Mutex
	docs     map[string]indexDocument
	requests []string
}

type indexDocument struct {
	body     []byte
	encoding string
}

func newIndexServer(t *testing.T) *indexServer {
	t.Helper()
	s := &indexServer{docs: map[string]indexDocument{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		doc, ok := s.docs[r.URL.Path]
		etag := fmt.Sprintf("\"%x\"", sha256.Sum256(doc.body))
		s.requests = append(s.requests, r.URL.Path+" "+r.Header.Get("If-None-Match"))
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if doc.encoding != "" {
			w.Header().Set("Content-Encoding", doc.encoding)
		}
		_, _ = w.Write(doc.body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *indexServer) set(path string, body []byte) {
	s.setEncoded(path, body, "")
}

func (s *indexServer) setEncoded(path string, body []byte, encoding string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docs[path] = indexDocument{body: body, encoding: encoding}
}

func (s *indexServer) resetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

func (s *indexServer) checkRequests(t *testing.T, want ...string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Equal(s.requests, want) {
		t.Errorf("upstream requests %q, want %q", s.requests, want)
	}
}

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// setupIndexRefresh returns a mirror whose package files come from a
// servingFetcher and whose indexes come from an indexServer, which is
// configured as the upstream of each ecosystem.
func setupIndexRefresh(t *testing.T) (*Mirror, *servingFetcher, *indexServer) {
	t.Helper()
	m, fetcher := setupRefreshMirror(t, "package")
	idx := newIndexServer(t)
	m.APKRepositories = map[string]string{"edge": idx.URL + "/alpine"}
	m.DebianUpstream = idx.URL + "/debian"
	m.DebianRepositories = map[string]string{"security": idx.URL + "/debian-security"}
	m.RPMUpstream = idx.URL + "/fedora"
	m.proxy.HTTPClient = idx.Client()
	m.proxy.CacheMetadata = true
	return m, fetcher, idx
}

// clientFetchesCurl caches an index document and a curl package file the
// way the handlers do for a client.
func clientFetchesCurl(t *testing.T, m *Mirror, metaEcosystem, indexURL, ecosystem, version, cacheFilename, fileURL string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := m.proxy.FetchOrCacheMetadata(ctx, metaEcosystem, "key:"+indexURL, indexURL, "*/*"); err != nil {
		t.Fatalf("fetching %s: %v", indexURL, err)
	}
	result, err := m.proxy.StreamAcquire(ctx, handler.ArtifactRequest{
		Ecosystem: ecosystem, Name: "curl", Version: version, Filename: cacheFilename, DownloadURL: fileURL,
	})
	if err != nil {
		t.Fatalf("fetching %s: %v", fileURL, err)
	}
	_ = result.Reader.Close()
}

func refreshOnce(t *testing.T, m *Mirror) *Progress {
	t.Helper()
	progress, err := m.Refresh(context.Background(), Refresh{Top: 10, Since: time.Hour})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	return progress
}

func cachedNames(t *testing.T, m *Mirror, ecosystem, filename string) []string {
	t.Helper()
	names, err := m.db.CachedArtifactNames(ecosystem, filename)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestRefreshAlpineIndex(t *testing.T) {
	m, fetcher, idx := setupIndexRefresh(t)
	dir := "/alpine/v3.20/main/aarch64"
	idx.set(dir+"/APKINDEX.tar.gz", apkIndexArchive(t, "P:curl\nV:8.9.0-r0\nA:aarch64\n\nP:busybox\nV:1.36.1-r29\n\n"))
	clientFetchesCurl(t, m, "alpine", idx.URL+dir+"/APKINDEX.tar.gz",
		"alpine", "8.9.0-r0", "edge/v3.20/main/aarch64/curl-8.9.0-r0.apk", idx.URL+dir+"/curl-8.9.0-r0.apk")

	// A new release of curl; busybox was never downloaded and stays out.
	idx.set(dir+"/APKINDEX.tar.gz", apkIndexArchive(t, "P:curl\nV:8.9.1-r0\nA:aarch64\n\nP:busybox\nV:1.36.1-r30\n\n"))
	fetcher.reset()
	progress := refreshOnce(t, m)

	if want := []string{idx.URL + dir + "/curl-8.9.1-r0.apk"}; !slices.Equal(fetcher.fetched(), want) || progress.Completed != 1 {
		t.Fatalf("progress = %+v, fetched %v; want %v", progress, fetcher.fetched(), want)
	}
	// Cached where the APK handler looks for it.
	if names := cachedNames(t, m, "alpine", "edge/v3.20/main/aarch64/curl-8.9.1-r0.apk"); !slices.Equal(names, []string{"curl"}) {
		t.Errorf("cached names = %v, want [curl]", names)
	}

	fetcher.reset()
	if progress := refreshOnce(t, m); progress.Completed != 0 || len(fetcher.fetched()) != 0 {
		t.Errorf("second run: progress = %+v, fetched %v; want nothing", progress, fetcher.fetched())
	}
}

func TestRefreshIndexNeverDowngrades(t *testing.T) {
	m, fetcher, idx := setupIndexRefresh(t)
	dir := "/alpine/v3.20/main/aarch64"
	idx.set(dir+"/APKINDEX.tar.gz", apkIndexArchive(t, "P:curl\nV:8.9.1-r0\n\n"))
	clientFetchesCurl(t, m, "alpine", idx.URL+dir+"/APKINDEX.tar.gz",
		"alpine", "8.9.1-r0", "edge/v3.20/main/aarch64/curl-8.9.1-r0.apk", idx.URL+dir+"/curl-8.9.1-r0.apk")
	idx.set(dir+"/APKINDEX.tar.gz", apkIndexArchive(t, "P:curl\nV:8.9.0-r0\n\n"))
	fetcher.reset()

	if progress := refreshOnce(t, m); progress.Completed != 0 || len(fetcher.fetched()) != 0 {
		t.Errorf("progress = %+v, fetched %v; want nothing", progress, fetcher.fetched())
	}
}

func TestRefreshDebianIndex(t *testing.T) {
	m, fetcher, idx := setupIndexRefresh(t)
	release := []byte("Suite: stable\nSHA256:\n 0000 1 main/binary-amd64/Packages.gz\n 0000 1 main/binary-arm64/Packages.gz\n")
	packages := func(curl string) []byte {
		return gzipped(t, "Package: curl\nVersion: "+curl+"\nArchitecture: amd64\nFilename: pool/main/c/curl/curl_"+curl+"_amd64.deb\nSHA256: "+
			"bc4a71180870f7945155fbb02f4b0a2e3faa2a62d6d31b7039013055ed19869a\n\n"+
			"Package: zlib1g\nVersion: 1:1.2.13.dfsg-1\nArchitecture: amd64\nFilename: pool/main/z/zlib/zlib1g_1.2.13.dfsg-1_amd64.deb\n\n")
	}
	idx.set("/debian/dists/bookworm/InRelease", release)
	idx.set("/debian/dists/bookworm/main/binary-amd64/Packages.gz", packages("7.88.1-10"))
	clientFetchesCurl(t, m, "debian", idx.URL+"/debian/dists/bookworm/InRelease",
		"deb", "7.88.1-10", "pool/main/c/curl/curl_7.88.1-10_amd64.deb", idx.URL+"/debian/pool/main/c/curl/curl_7.88.1-10_amd64.deb")

	idx.set("/debian/dists/bookworm/main/binary-amd64/Packages.gz", packages("7.88.1-10+deb12u8"))
	fetcher.reset()
	progress := refreshOnce(t, m)

	// Only the amd64 index is read: nothing was downloaded for arm64. The
	// file is checked against the index's SHA-256 of "package".
	want := []string{idx.URL + "/debian/pool/main/c/curl/curl_7.88.1-10+deb12u8_amd64.deb"}
	if !slices.Equal(fetcher.fetched(), want) || progress.Completed != 1 || progress.Failed != 0 {
		t.Fatalf("progress = %+v, fetched %v; want %v", progress, fetcher.fetched(), want)
	}
	// Cached where the Debian handler looks for it.
	if names := cachedNames(t, m, "deb", "pool/main/c/curl/curl_7.88.1-10+deb12u8_amd64.deb"); !slices.Equal(names, []string{"curl"}) {
		t.Errorf("cached names = %v, want [curl]", names)
	}
}

// A file cached under any name but the handler's path key is fetched and
// stored a second time on the first client request.
func TestRefreshDebianIndexCachesWhereTheHandlerReads(t *testing.T) {
	const older, newer = "8.14.1-1", "8.14.1-2"
	for _, tt := range []struct {
		name, cached, repository, newDir string
	}{
		{"main archive", "pool/main/c/curl/curl_" + older + "_amd64.deb", "", "pool/main/c/curl"},
		{"named archive", "extra/pool/main/c/curl/curl_" + older + "_amd64.deb", "extra", "pool/main/c/curl"},
		{"moved to another directory", "extra/pool/main/c/curl/curl_" + older + "_amd64.deb", "extra", "pool/main/c/curl8"},
		{"cached by file name, main archive", "curl_" + older + "_amd64.deb", "", "pool/main/c/curl"},
		{"cached by file name, named archive", "extra/curl_" + older + "_amd64.deb", "extra", "pool/main/c/curl"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, fetcher, idx := setupIndexRefresh(t)
			packages := func(dir, version string) []byte {
				return []byte("Package: curl\nVersion: " + version + "\nArchitecture: amd64\nFilename: " + dir + "/curl_" + version + "_amd64.deb\n\n")
			}
			idx.set("/debian/dists/trixie/InRelease", []byte("SHA256:\n 0000 1 main/binary-amd64/Packages\n"))
			idx.set("/debian/dists/trixie/main/binary-amd64/Packages", packages("pool/main/c/curl", older))
			clientFetchesCurl(t, m, "debian", idx.URL+"/debian/dists/trixie/InRelease",
				"deb", older, tt.cached, idx.URL+"/debian/pool/main/c/curl/curl_"+older+"_amd64.deb")
			idx.set("/debian/dists/trixie/main/binary-amd64/Packages", packages(tt.newDir, newer))
			fetcher.reset()

			if progress := refreshOnce(t, m); progress.Completed != 1 || progress.Failed != 0 {
				t.Fatalf("progress = %+v, fetched %v; want one mirrored", progress, fetcher.fetched())
			}
			want := handler.DebianCacheFilename(tt.repository, tt.newDir+"/curl_"+newer+"_amd64.deb")
			if names := cachedNames(t, m, "deb", want); !slices.Equal(names, []string{"curl"}) {
				t.Errorf("cached names under %s = %v, want [curl]", want, names)
			}
		})
	}
}

func TestRefreshDebianIndexChecksDigest(t *testing.T) {
	m, fetcher, idx := setupIndexRefresh(t)
	idx.set("/debian/dists/bookworm/InRelease", []byte("SHA256:\n 0000 1 main/binary-amd64/Packages\n"))
	idx.set("/debian/dists/bookworm/main/binary-amd64/Packages", []byte("Package: curl\nFilename: pool/main/c/curl/curl_7.88.1-10_amd64.deb\n\n"))
	clientFetchesCurl(t, m, "debian", idx.URL+"/debian/dists/bookworm/InRelease",
		"deb", "7.88.1-10", "curl_7.88.1-10_amd64.deb", idx.URL+"/debian/pool/main/c/curl/curl_7.88.1-10_amd64.deb")
	idx.set("/debian/dists/bookworm/main/binary-amd64/Packages", []byte(
		"Package: curl\nFilename: pool/main/c/curl/curl_7.88.1-11_amd64.deb\nSHA256: 0000000000000000000000000000000000000000000000000000000000000000\n\n"))
	fetcher.reset()

	progress := refreshOnce(t, m)
	if progress.Failed != 1 || progress.Completed != 0 {
		t.Errorf("progress = %+v, want the file failing its digest", progress)
	}
	if names := cachedNames(t, m, "deb", "pool/main/c/curl/curl_7.88.1-11_amd64.deb"); len(names) != 0 {
		t.Errorf("a file failing its digest was cached as %v", names)
	}
}

func TestRefreshRPMIndex(t *testing.T) {
	m, fetcher, idx := setupIndexRefresh(t)
	base := "/fedora/updates/40/Everything/x86_64"
	primary := func(rel string) []byte {
		return gzipped(t, `<metadata xmlns="http://linux.duke.edu/metadata/common"><package type="rpm"><name>curl</name><arch>x86_64</arch>`+
			`<location href="Packages/c/curl-8.6.0-`+rel+`.fc40.x86_64.rpm"/></package></metadata>`)
	}
	repomdFor := func(href string) []byte {
		return []byte(`<repomd><data type="primary"><location href="` + href + `"/></data></repomd>`)
	}
	oldDoc := repomdFor("repodata/aaaa-primary.xml.gz")
	idx.set(base+"/repodata/repomd.xml", oldDoc)
	idx.set(base+"/repodata/aaaa-primary.xml.gz", primary("10"))
	clientFetchesCurl(t, m, "rpm", idx.URL+base+"/repodata/repomd.xml",
		"rpm", "8.6.0-10.fc40", "updates/40/Everything/x86_64/Packages/c/curl-8.6.0-10.fc40.x86_64.rpm", idx.URL+base+"/Packages/c/curl-8.6.0-10.fc40.x86_64.rpm")

	const primaryPath = "repodata/bbbb-primary.xml.gz"
	index := primary("11")
	doc := fmt.Sprintf(`<repomd><data type="primary"><checksum type="sha256">%x</checksum><location href="%s"/></data></repomd>`, sha256.Sum256(index), primaryPath)
	idx.setEncoded(base+"/repodata/repomd.xml", gzipped(t, doc), "gzip")
	idx.set(base+"/"+primaryPath, index)
	cacheIndex(t, m, "rpm", idx.URL+base+"/"+primaryPath)
	idx.resetRequests()
	fetcher.reset()
	progress := refreshOnce(t, m)

	idx.checkRequests(t, fmt.Sprintf("%s/repodata/repomd.xml \"%x\"", base, sha256.Sum256(oldDoc)))
	want := []string{idx.URL + base + "/Packages/c/curl-8.6.0-11.fc40.x86_64.rpm"}
	if !slices.Equal(fetcher.fetched(), want) || progress.Completed != 1 {
		t.Fatalf("progress = %+v, fetched %v; want %v", progress, fetcher.fetched(), want)
	}
	// Cached where the RPM handler looks for it.
	if names := cachedNames(t, m, "rpm", "updates/40/Everything/x86_64/Packages/c/curl-8.6.0-11.fc40.x86_64.rpm"); !slices.Equal(names, []string{"curl"}) {
		t.Errorf("cached names = %v, want [curl]", names)
	}
}

// The RPM handler reads a package by its path below upstream.rpm. A package
// cached before that, by its file name, is never read again, and neither is
// a newer one a refresh caches by file name.
func TestRefreshRPMIndexCachesWhereTheHandlerReads(t *testing.T) {
	const repo = "updates/40/Everything/x86_64"
	for _, tt := range []struct{ name, dir, cached string }{
		{"cached by path", "Packages/c/", repo + "/Packages/c/pkg-8.6.0-10.fc40.x86_64.rpm"},
		{"cached by file name", "Packages/c/", "pkg-8.6.0-10.fc40.x86_64.rpm"},
		// The file name is also the path below the repository here.
		{"cached by file name, files beside repodata", "", "pkg-8.6.0-10.fc40.x86_64.rpm"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, fetcher, idx := setupIndexRefresh(t)
			m.RPMUpstream = idx.URL + "/fedora"
			base := "/fedora/" + repo
			primary := func(rel string) []byte {
				return gzipped(t, `<metadata xmlns="http://linux.duke.edu/metadata/common"><package type="rpm"><name>pkg</name><arch>x86_64</arch>`+
					`<location href="`+tt.dir+`pkg-8.6.0-`+rel+`.fc40.x86_64.rpm"/></package></metadata>`)
			}
			idx.set(base+"/repodata/repomd.xml", []byte(`<repomd><data type="primary"><location href="repodata/primary.xml.gz"/></data></repomd>`))
			idx.set(base+"/repodata/primary.xml.gz", primary("10"))
			ctx := context.Background()
			indexURL := idx.URL + base + "/repodata/repomd.xml"
			if _, _, err := m.proxy.FetchOrCacheMetadata(ctx, "rpm", "key:"+indexURL, indexURL, "*/*"); err != nil {
				t.Fatal(err)
			}
			result, err := m.proxy.StreamAcquire(ctx, handler.ArtifactRequest{
				Ecosystem: "rpm", Name: "pkg", Version: "8.6.0-10.fc40", Filename: tt.cached,
				DownloadURL: idx.URL + base + "/" + tt.dir + "pkg-8.6.0-10.fc40.x86_64.rpm",
			})
			if err != nil {
				t.Fatal(err)
			}
			_ = result.Reader.Close()
			idx.set(base+"/repodata/primary.xml.gz", primary("11"))
			fetcher.reset()

			if progress := refreshOnce(t, m); progress.Completed != 1 || progress.Failed != 0 {
				t.Fatalf("progress = %+v, fetched %v; want one mirrored", progress, fetcher.fetched())
			}
			want := repo + "/" + tt.dir + "pkg-8.6.0-11.fc40.x86_64.rpm"
			if names := cachedNames(t, m, "rpm", want); !slices.Equal(names, []string{"pkg"}) {
				t.Errorf("cached names under %s = %v, want [pkg]", want, names)
			}
		})
	}
}

func TestRefreshIndexWithoutRecordedURLDoesNothing(t *testing.T) {
	m, fetcher, idx := setupIndexRefresh(t)
	result, err := m.proxy.StreamAcquire(context.Background(), handler.ArtifactRequest{
		Ecosystem: "alpine", Name: "curl", Version: "8.9.0-r0", Filename: "edge/v3.20/main/aarch64/curl-8.9.0-r0.apk",
		DownloadURL: idx.URL + "/alpine/v3.20/main/aarch64/curl-8.9.0-r0.apk",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Reader.Close()
	fetcher.reset()

	if progress := refreshOnce(t, m); progress.Completed != 0 || progress.Failed != 0 || len(fetcher.fetched()) != 0 {
		t.Errorf("progress = %+v, fetched %v; want nothing", progress, fetcher.fetched())
	}
}

func cacheIndex(t *testing.T, m *Mirror, ecosystem, url string) {
	t.Helper()
	if _, _, err := m.proxy.FetchOrCacheMetadata(t.Context(), ecosystem, "key:"+url, url, "*/*"); err != nil {
		t.Fatal(err)
	}
}

func debianCacheEntry(t *testing.T, m *Mirror, url string) *database.MetadataCacheEntry {
	t.Helper()
	entry, err := m.db.GetMetadataCache("debian", "key:"+url)
	if err != nil || entry == nil {
		t.Fatalf("cached %s = %v, %v", url, entry, err)
	}
	return entry
}

func TestRefreshUsesCachedDebianIndexes(t *testing.T) {
	for _, location := range []string{"canonical", "by-hash"} {
		t.Run(location, func(t *testing.T) {
			m, fetcher, idx := setupIndexRefresh(t)
			m.proxy.MetadataTTL = time.Hour
			const release = "/debian/dists/stable/InRelease"
			const packages = "/debian/dists/stable/main/binary-amd64/Packages.gz"
			const oldFile = "pool/main/c/curl/curl_1.0-1_amd64.deb"
			const newFile = "pool/main/c/curl/curl_1.0-2_amd64.deb"
			index := gzipped(t, "Package: curl\nFilename: "+newFile+"\n\n")
			digest := sha256.Sum256(index)
			doc := []byte(fmt.Sprintf("Suite: stable\nSHA256:\n %x %d main/binary-amd64/Packages.gz\n", digest, len(index)))
			idx.set(release, doc)
			idx.set(packages, index)
			cachedPath := packages
			if location == "by-hash" {
				cachedPath = fmt.Sprintf("%s/by-hash/SHA256/%x", path.Dir(packages), digest)
				idx.set(cachedPath, index)
			}
			clientFetchesCurl(t, m, "debian", idx.URL+release, "deb", "1.0-1", oldFile, idx.URL+"/debian/"+oldFile)
			cacheIndex(t, m, "debian", idx.URL+cachedPath)
			accessed := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
			if _, err := m.db.Exec(m.db.Rebind("UPDATE metadata_cache SET last_accessed_at = ? WHERE ecosystem = ? AND name IN (?, ?)"),
				accessed, "debian", "key:"+idx.URL+release, "key:"+idx.URL+cachedPath); err != nil {
				t.Fatal(err)
			}

			conditional := fmt.Sprintf("%s \"%x\"", release, sha256.Sum256(doc))
			idx.resetRequests()
			fetcher.reset()
			progress := refreshOnce(t, m)
			idx.checkRequests(t, conditional)
			if progress.Completed != 1 || progress.Failed != 0 || !slices.Equal(fetcher.fetched(), []string{idx.URL + "/debian/" + newFile}) {
				t.Fatalf("refresh = %+v, fetched %v", progress, fetcher.fetched())
			}
			for cached, wrongBody := range map[string][]byte{release: []byte("Suite: old\n"), cachedPath: gzipped(t, "Package: other\n")} {
				entry := debianCacheEntry(t, m, idx.URL+cached)
				if !entry.LastAccessedAt.Valid || !entry.LastAccessedAt.Time.Equal(accessed) {
					t.Errorf("%s last accessed = %v, want %v", cached, entry.LastAccessedAt, accessed)
				}
				if _, _, err := m.proxy.Storage.Store(t.Context(), entry.StoragePath, bytes.NewReader(wrongBody)); err != nil {
					t.Fatal(err)
				}
			}
			idx.resetRequests()
			progress = refreshOnce(t, m)
			idx.checkRequests(t, conditional, release+" ", packages+" ")
			if progress.Completed != 0 || progress.Failed != 0 {
				t.Errorf("refresh after corrupting cached indexes = %+v", progress)
			}
		})
	}
}
