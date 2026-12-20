package mirror

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/registries"
	"github.com/git-pkgs/registries/fetch"
)

// servingFetcher answers every fetch with body and records the URLs. It
// fails the URLs that contain fail, when set.
type servingFetcher struct {
	body string
	mu   sync.Mutex
	urls []string
	fail string
}

func (f *servingFetcher) Fetch(ctx context.Context, url string) (*fetch.Artifact, error) {
	return f.FetchWithHeaders(ctx, url, nil)
}

func (f *servingFetcher) FetchWithHeaders(_ context.Context, url string, _ http.Header) (*fetch.Artifact, error) {
	f.mu.Lock()
	f.urls = append(f.urls, url)
	fail := f.fail != "" && strings.Contains(url, f.fail)
	f.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("fetching %s: timeout", url)
	}
	return &fetch.Artifact{Body: io.NopCloser(strings.NewReader(f.body)), Size: int64(len(f.body)), ContentType: "application/octet-stream"}, nil
}

func (f *servingFetcher) Head(context.Context, string) (int64, string, error) {
	return int64(len(f.body)), "application/octet-stream", nil
}

func (f *servingFetcher) HeadWithHeaders(ctx context.Context, url string, _ http.Header) (int64, string, error) {
	return f.Head(ctx, url)
}

func (f *servingFetcher) fetched() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.urls...)
}

func (f *servingFetcher) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.urls = nil
}

func (f *servingFetcher) failing(part string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = part
}

// stubReleases lists releases by "ecosystem/name".
type stubReleases map[string][]registries.Version

func (s stubReleases) ListReleases(_ context.Context, ecosystem, name string) ([]registries.Version, error) {
	r, ok := s[ecosystem+"/"+name]
	if !ok {
		return nil, fmt.Errorf("%w: %s/%s", registries.ErrNotFound, ecosystem, name)
	}
	return r, nil
}

func (s stubReleases) ListVersions(ctx context.Context, ecosystem, name string) ([]string, error) {
	r, err := s.ListReleases(ctx, ecosystem, name)
	numbers := make([]string, len(r))
	for i, v := range r {
		numbers[i] = v.Number
	}
	return numbers, err
}

func (s stubReleases) FindVersion(ctx context.Context, ecosystem, name, version string) (registries.Version, error) {
	r, err := s.ListReleases(ctx, ecosystem, name)
	if err != nil {
		return registries.Version{}, err
	}
	for _, v := range r {
		if v.Number == version {
			return v, nil
		}
	}
	return registries.Version{}, registries.ErrNotFound
}

func oldReleases(numbers ...string) []registries.Version {
	r := releases(numbers...)
	for i := range r {
		r[i].PublishedAt = time.Now().Add(-time.Duration(len(r)-i) * 30 * 24 * time.Hour)
	}
	return r
}

func setupRefreshMirror(t *testing.T, body string) (*Mirror, *servingFetcher) {
	t.Helper()
	m := setupTestMirror(t, 1)
	fetcher := &servingFetcher{body: body}
	m.proxy.Fetcher = fetcher
	return m, fetcher
}

// cacheNPM downloads a version the way a client would, so it counts as used.
func cacheNPM(t *testing.T, m *Mirror, name, version string) {
	t.Helper()
	result, err := m.proxy.StreamAcquire(context.Background(), handler.ArtifactRequest{
		Ecosystem: "npm", Name: name, Version: version,
	})
	if err != nil {
		t.Fatalf("caching %s@%s: %v", name, version, err)
	}
	_ = result.Reader.Close()
}

func fetchedMatching(urls []string, part string) []string {
	var out []string
	for _, u := range urls {
		if strings.Contains(u, part) {
			out = append(out, u)
		}
	}
	return out
}

func TestRefreshMirrorsNewerVersionOnCachedLine(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "tarball")
	cacheNPM(t, m, "lodash", "4.17.20")
	m.Versions = stubReleases{"npm/lodash": oldReleases("4.17.20", "4.17.21", "5.0.0")}
	fetcher.reset()

	progress, err := m.Refresh(context.Background(), Refresh{Top: 10, Since: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if progress.Completed != 1 || progress.Failed != 0 {
		t.Errorf("progress = %+v, want one mirrored", progress)
	}
	urls := fetcher.fetched()
	if len(fetchedMatching(urls, "lodash-4.17.21.tgz")) != 1 || len(fetchedMatching(urls, "5.0.0")) != 0 {
		t.Errorf("fetched %v, want lodash 4.17.21 only", urls)
	}

	// The new version is cached now, so the next run has nothing to do.
	progress, err = m.Refresh(context.Background(), Refresh{Top: 10, Since: 24 * time.Hour})
	if err != nil {
		t.Fatalf("second Refresh: %v", err)
	}
	if progress.Completed != 0 || progress.Failed != 0 {
		t.Errorf("second run progress = %+v, want nothing to do", progress)
	}
}

func TestRefreshKeepsCooldown(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "tarball")
	cacheNPM(t, m, "lodash", "4.17.20")
	r := oldReleases("4.17.20", "4.17.21")
	r[1].PublishedAt = time.Now().Add(-time.Hour)
	m.Versions = stubReleases{"npm/lodash": r}
	m.proxy.Cooldown = &cooldown.Config{Default: "3d"}
	fetcher.reset()

	progress, err := m.Refresh(context.Background(), Refresh{Top: 10, Since: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if progress.Completed != 0 || len(fetcher.fetched()) != 0 {
		t.Errorf("progress = %+v, fetched %v; want a version within cooldown left alone", progress, fetcher.fetched())
	}
}

func TestRefreshOnlyTopPackagesRecentlyUsed(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "tarball")
	cacheNPM(t, m, "lodash", "4.17.20")
	cacheNPM(t, m, "react", "18.3.0")
	cacheNPM(t, m, "react", "18.3.0") // a second download: react is used most
	m.Versions = stubReleases{
		"npm/lodash": oldReleases("4.17.20", "4.17.21"),
		"npm/react":  oldReleases("18.3.0", "18.3.1"),
	}
	if err := m.db.RecordArtifactHit("pkg:npm/react@18.3.0", "react-18.3.0.tgz"); err != nil {
		t.Fatal(err)
	}
	fetcher.reset()

	progress, err := m.Refresh(context.Background(), Refresh{Top: 1, Since: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	urls := fetcher.fetched()
	if progress.Completed != 1 || len(fetchedMatching(urls, "react-18.3.1.tgz")) != 1 || len(fetchedMatching(urls, "lodash")) != 0 {
		t.Errorf("progress = %+v, fetched %v; want only react refreshed", progress, urls)
	}
}

func TestRefreshStopsAtMaxVersions(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "tarball")
	cacheNPM(t, m, "lodash", "4.17.20")
	cacheNPM(t, m, "react", "18.3.0")
	m.Versions = stubReleases{
		"npm/lodash": oldReleases("4.17.20", "4.17.21"),
		"npm/react":  oldReleases("18.3.0", "18.3.1"),
	}
	fetcher.reset()

	progress, err := m.Refresh(context.Background(), Refresh{Top: 10, Since: 24 * time.Hour, MaxVersions: 1})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if progress.Completed != 1 || len(fetcher.fetched()) != 1 {
		t.Errorf("progress = %+v, fetched %v; want one version", progress, fetcher.fetched())
	}
}

func TestRefreshStopsAtMaxBytes(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "0123456789")
	cacheNPM(t, m, "lodash", "4.17.20")
	cacheNPM(t, m, "react", "18.3.0")
	m.Versions = stubReleases{
		"npm/lodash": oldReleases("4.17.20", "4.17.21"),
		"npm/react":  oldReleases("18.3.0", "18.3.1"),
	}
	fetcher.reset()

	// The cap is checked before each download, so the first one goes over it.
	progress, err := m.Refresh(context.Background(), Refresh{Top: 10, Since: 24 * time.Hour, MaxBytes: 5})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if progress.Completed != 1 || progress.Bytes != 10 {
		t.Errorf("progress = %+v, want one version of 10 bytes", progress)
	}
}

func TestRefreshCountsListingFailure(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "tarball")
	cacheNPM(t, m, "lodash", "4.17.20")
	m.Versions = stubReleases{}
	fetcher.reset()

	progress, err := m.Refresh(context.Background(), Refresh{Top: 10, Since: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if progress.Failed != 1 || len(progress.Errors) != 1 || progress.Errors[0].Name != "lodash" {
		t.Errorf("progress = %+v, want lodash failed", progress)
	}
}

func TestRefreshMirrorsTheFileVariantsClientsFetched(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "wheel")
	ctx := context.Background()
	for _, f := range []string{"demo-1.0.0-py3-none-any.whl", "demo-1.0.0-cp312-cp312-manylinux_2_17_x86_64.whl"} {
		result, err := m.proxy.StreamAcquire(ctx, handler.ArtifactRequest{
			Ecosystem: "pypi", Name: "demo", Version: "1.0.0", Filename: f,
			DownloadURL: "https://files.example/" + f, Digest: "",
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = result.Reader.Close()
	}
	files := func(version string, names ...string) registries.Version {
		v := registries.Version{Number: version, PublishedAt: time.Now().Add(-30 * 24 * time.Hour)}
		for _, n := range names {
			v.Artifacts = append(v.Artifacts, registries.Artifact{Filename: n, URL: "https://files.example/" + n})
		}
		return v
	}
	m.Versions = stubReleases{"pypi/demo": {
		files("1.0.0", "demo-1.0.0-py3-none-any.whl", "demo-1.0.0-cp312-cp312-manylinux_2_17_x86_64.whl"),
		files("1.1.0",
			"demo-1.1.0.tar.gz",
			"demo-1.1.0-py3-none-any.whl",
			"demo-1.1.0-cp312-cp312-manylinux_2_17_x86_64.whl",
			"demo-1.1.0-cp313-cp313-manylinux_2_17_x86_64.whl",
			"demo-1.1.0-cp312-cp312-win_amd64.whl"),
	}}
	fetcher.reset()

	progress, err := m.Refresh(ctx, Refresh{Top: 10, Since: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	got := fetcher.fetched()
	slices.Sort(got)
	want := []string{
		"https://files.example/demo-1.1.0-cp312-cp312-manylinux_2_17_x86_64.whl",
		"https://files.example/demo-1.1.0-py3-none-any.whl",
	}
	if progress.Completed != 1 || !slices.Equal(got, want) {
		t.Errorf("progress = %+v, fetched %v; want %v", progress, got, want)
	}
}

func TestRefreshSelectsVariantsOnlyFromFilesClientsFetched(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "wheel")
	ctx := context.Background()
	result, err := m.proxy.StreamAcquire(ctx, handler.ArtifactRequest{
		Ecosystem: "pypi", Name: "demo", Version: "1.0.0", Filename: "demo-1.0.0-py3-none-any.whl",
		DownloadURL: "https://files.example/demo-1.0.0-py3-none-any.whl", Digest: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Reader.Close()
	files := func(version string, names ...string) registries.Version {
		v := registries.Version{Number: version, PublishedAt: time.Now().Add(-30 * 24 * time.Hour)}
		for _, n := range names {
			v.Artifacts = append(v.Artifacts, registries.Artifact{Filename: n, URL: "https://files.example/" + n})
		}
		return v
	}
	releases := []registries.Version{
		files("1.0.0", "demo-1.0.0-py3-none-any.whl"),
		files("1.1.0", "demo-1.1.0-py2.py3-none-any.whl"),
	}
	m.Versions = stubReleases{"pypi/demo": releases}
	if _, err := m.Refresh(ctx, Refresh{Top: 10, Since: 24 * time.Hour}); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := fetchedMatching(fetcher.fetched(), "1.1.0"); len(got) != 1 {
		t.Fatalf("first refresh fetched %v, want the 1.1.0 wheel", got)
	}

	// The mirrored py2.py3 wheel adds py2-none-any to its variants, but no
	// client fetched that kind.
	m.Versions = stubReleases{"pypi/demo": append(releases,
		files("1.2.0", "demo-1.2.0-py3-none-any.whl", "demo-1.2.0-py2-none-any.whl"))}
	fetcher.reset()
	if _, err := m.Refresh(ctx, Refresh{Top: 10, Since: 24 * time.Hour}); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got, want := fetcher.fetched(), []string{"https://files.example/demo-1.2.0-py3-none-any.whl"}; !slices.Equal(got, want) {
		t.Errorf("second refresh fetched %v, want %v", got, want)
	}
}

func TestRefreshRetryDoesNotCountCachedFilesAsDownloaded(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "wheel")
	ctx := context.Background()
	result, err := m.proxy.StreamAcquire(ctx, handler.ArtifactRequest{
		Ecosystem: "pypi", Name: "demo", Version: "1.0.0", Filename: "demo-1.0.0-py3-none-any.whl",
		DownloadURL: "https://files.example/demo-1.0.0-py3-none-any.whl", Digest: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Reader.Close()
	files := func(version string, names ...string) registries.Version {
		v := registries.Version{Number: version, PublishedAt: time.Now().Add(-30 * 24 * time.Hour)}
		for _, n := range names {
			v.Artifacts = append(v.Artifacts, registries.Artifact{Filename: n, URL: "https://files.example/" + n})
		}
		return v
	}
	releases := []registries.Version{
		files("1.0.0", "demo-1.0.0-py3-none-any.whl"),
		files("1.1.0", "demo-1.1.0-py2.py3-none-any.whl", "demo-1.1.0-1-py3-none-any.whl"),
	}
	m.Versions = stubReleases{"pypi/demo": releases}
	refresh := func() {
		t.Helper()
		if _, err := m.Refresh(ctx, Refresh{Top: 10, Since: 24 * time.Hour}); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
	}
	// The first refresh caches the py2.py3 wheel and fails on the other,
	// so the second reads the py2.py3 wheel from the cache again.
	fetcher.failing("1.1.0-1-py3")
	refresh()
	old := time.Now().Add(-48 * time.Hour).UTC()
	if _, err := m.db.Exec(m.db.Rebind("UPDATE artifacts SET fetched_at = ?, mirrored_at = ? WHERE filename = ?"),
		old, old, "demo-1.1.0-py2.py3-none-any.whl"); err != nil {
		t.Fatal(err)
	}
	fetcher.failing("")
	fetcher.reset()
	refresh()
	if got, want := fetcher.fetched(), []string{"https://files.example/demo-1.1.0-1-py3-none-any.whl"}; !slices.Equal(got, want) {
		t.Fatalf("retry fetched %v, want %v", got, want)
	}
	// The retry read the py2.py3 wheel, which keeps it from retention.
	maxID, err := m.db.MaxArtifactID()
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := m.db.GetRetentionCandidates(0, maxID, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range candidates {
		if c.Filename == "demo-1.1.0-py2.py3-none-any.whl" {
			t.Errorf("the wheel the retry read is a retention candidate: %+v", c)
		}
	}

	m.Versions = stubReleases{"pypi/demo": append(releases,
		files("1.2.0", "demo-1.2.0-py3-none-any.whl", "demo-1.2.0-py2-none-any.whl"))}
	fetcher.reset()
	refresh()
	if got, want := fetcher.fetched(), []string{"https://files.example/demo-1.2.0-py3-none-any.whl"}; !slices.Equal(got, want) {
		t.Errorf("refresh after the retry fetched %v, want %v", got, want)
	}
}

func TestRefreshSeesBufferedDownloads(t *testing.T) {
	m, fetcher := setupRefreshMirror(t, "tarball")
	m.db.BatchHits(time.Hour, nil)
	result, err := m.proxy.StreamAcquire(handler.MirrorFetch(context.Background()), handler.ArtifactRequest{
		Ecosystem: "npm", Name: "lodash", Version: "4.17.20",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Reader.Close()
	// A client downloads the mirrored version; the hit is still buffered.
	cacheNPM(t, m, "lodash", "4.17.20")
	m.Versions = stubReleases{"npm/lodash": oldReleases("4.17.20", "4.17.21")}
	fetcher.reset()

	if _, err := m.Refresh(context.Background(), Refresh{Top: 10, Since: 24 * time.Hour}); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got := fetchedMatching(fetcher.fetched(), "lodash-4.17.21.tgz"); len(got) != 1 {
		t.Errorf("fetched %v, want lodash 4.17.21", fetcher.fetched())
	}
}

func TestRefreshSkipsAPackageWithNoDownloadedFileKinds(t *testing.T) {
	m, _ := setupRefreshMirror(t, "wheel")
	// Listing the releases would fail, but there is nothing to list them
	// for: eviction removed the file a client downloaded after the ranking
	// query ran, leaving only one a refresh mirrored.
	m.Versions = stubReleases{}
	items, err := m.refreshItems(context.Background(), database.UsedPackage{
		Ecosystem: "pypi", Name: "demo", PURL: "pkg:pypi/demo",
		Files: []database.UsedFile{{Version: "1.0.0", Filename: "demo-1.0.0-py3-none-any.whl"}},
	})
	if err != nil || len(items) != 0 {
		t.Errorf("refreshItems = %+v, %v; want none", items, err)
	}
}

// Files cached through /repo/{name}/ belong to the named repository, whose
// package can differ from the default upstream's of the same name. A
// refresh picks major lines and file kinds only from the default upstream's
// files, and doesn't list a package that has none.
func TestRefreshLeavesOutRepositoryFiles(t *testing.T) {
	const scope = "_repo/corp-0123456789abcdef/"
	pypiFiles := func(version string) registries.Version {
		v := registries.Version{Number: version, PublishedAt: time.Now().Add(-30 * 24 * time.Hour)}
		for _, tags := range []string{"py3-none-any", "cp312-cp312-manylinux_2_17_x86_64"} {
			n := "demo-" + version + "-" + tags + ".whl"
			v.Artifacts = append(v.Artifacts, registries.Artifact{Filename: n, URL: "https://files.example/" + n})
		}
		return v
	}
	type cachedFile struct{ version, filename string }
	tests := []struct {
		name, ecosystem string
		cached          []cachedFile
		releases        []registries.Version
		listed          bool
		want            []string
	}{
		{
			name: "pypi repository only", ecosystem: "pypi",
			cached:   []cachedFile{{"1.0.0", scope + "demo-1.0.0-py3-none-any.whl"}},
			releases: []registries.Version{pypiFiles("1.0.0"), pypiFiles("1.1.0")},
		},
		{
			name: "cargo repository only", ecosystem: "cargo",
			cached:   []cachedFile{{"1.0.0", scope + "demo-1.0.0.crate"}},
			releases: oldReleases("1.0.0", "1.1.0"),
		},
		{
			name: "pypi default and repository", ecosystem: "pypi",
			cached: []cachedFile{
				{"1.0.0", "demo-1.0.0-py3-none-any.whl"},
				{"2.0.0", scope + "demo-2.0.0-cp312-cp312-manylinux_2_17_x86_64.whl"},
			},
			releases: []registries.Version{pypiFiles("1.0.0"), pypiFiles("1.1.0"), pypiFiles("2.0.0"), pypiFiles("2.1.0")},
			listed:   true,
			want:     []string{"https://files.example/demo-1.1.0-py3-none-any.whl"},
		},
		{
			name: "cargo default and repository", ecosystem: "cargo",
			cached: []cachedFile{
				{"1.0.0", "demo-1.0.0.crate"},
				{"2.0.0", scope + "demo-2.0.0.crate"},
			},
			releases: oldReleases("1.0.0", "1.1.0", "2.0.0", "2.1.0"),
			listed:   true,
			want:     []string{"demo-1.1.0.crate"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, fetcher := setupRefreshMirror(t, "file")
			ctx := context.Background()
			for _, c := range tt.cached {
				_, upstreamFilename := handler.ArtifactRepository(c.filename)
				result, err := m.proxy.StreamAcquire(ctx, handler.ArtifactRequest{
					Ecosystem: tt.ecosystem, Name: "demo", Version: c.version, Filename: c.filename,
					DownloadURL: "https://files.example/" + upstreamFilename,
				})
				if err != nil {
					t.Fatal(err)
				}
				_ = result.Reader.Close()
			}
			lister := &countingReleases{stubReleases: stubReleases{tt.ecosystem + "/demo": tt.releases}}
			m.Versions = lister
			fetcher.reset()

			progress, err := m.Refresh(ctx, Refresh{Top: 10, Since: 24 * time.Hour})
			if err != nil {
				t.Fatalf("Refresh: %v", err)
			}
			if listed := lister.calls.Load() != 0; listed != tt.listed {
				t.Errorf("listed releases = %v, want %v", listed, tt.listed)
			}
			got := fetcher.fetched()
			if progress.Failed != 0 || len(got) != len(tt.want) {
				t.Fatalf("progress = %+v, fetched %v; want %v", progress, got, tt.want)
			}
			for i, want := range tt.want {
				if !strings.HasSuffix(got[i], want) {
					t.Errorf("fetched %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestFileVariants(t *testing.T) {
	tests := []struct {
		ecosystem, cacheFilename, want string
	}{
		{"pypi", "demo-1.0.0-py3-none-any.whl", "py3-none-any"},
		{"pypi", "demo-1.0.0-1-cp312-cp312-manylinux_2_17_x86_64.manylinux2014_x86_64.whl", "cp312-cp312-manylinux_x86_64"},
		{"pypi", "demo-1.0.0-cp312-cp312-manylinux_2_17_x86_64.manylinux_2_17_aarch64.whl", "cp312-cp312-manylinux_x86_64 cp312-cp312-manylinux_aarch64"},
		{"pypi", "demo-1.0.0-py2.py3-none-any.whl", "py2-none-any py3-none-any"},
		{"pypi", "demo-1.0.0-cp312-cp312-musllinux_1_2_x86_64.whl", "cp312-cp312-musllinux_x86_64"},
		{"pypi", "demo-1.0.0-cp312-cp312-macosx_10_13_universal2.whl", "cp312-cp312-macosx_universal2"},
		{"pypi", "demo-1.0.0-cp312-cp312-win_amd64.whl", "cp312-cp312-win_amd64"},
		{"pypi", "demo-1.0.0-cp39-abi3-manylinux_2_28_x86_64.whl", "cp-abi3-manylinux_x86_64"},
		{"pypi", "demo-1.0.0.tar.gz", "sdist"},
		{"pypi", "demo-1.0.0.zip", "sdist"},
		{"conda", "linux-64/numpy-1.26.4-py312h8753938_0.conda", "linux-64/py312/conda"},
		{"conda", "noarch/requests-2.32.3-pyhd8ed1ab_0.conda", "noarch/py/conda"},
		{"conda", "osx-arm64/zlib-1.3.1-h8359307_2.tar.bz2", "osx-arm64//tar.bz2"},
		{"conda", "linux-64/python-3.12.16-h5f976f7_0_cpython.conda", "linux-64/_cpython/conda"},
		{"conda", "linux-64/python-3.12.16-h5f976f7_0_debug_cpython.conda", "linux-64/_debug_cpython/conda"},
	}
	for _, tt := range tests {
		if got := strings.Join(fileEcosystems[tt.ecosystem].cachedVariants(tt.cacheFilename), " "); got != tt.want {
			t.Errorf("%s variant of %q = %q, want %q", tt.ecosystem, tt.cacheFilename, got, tt.want)
		}
	}
}

func TestRefreshable(t *testing.T) {
	for ecosystem, want := range map[string]bool{
		"npm": true, "pypi": true, "conda": true, "composer": true,
		// Their registries need the configured upstream URL.
		"swift": true, "helm": true,
		// Julia files are cached by tree hash, not by version.
		"julia": false,
		// Images follow mirror.schedules; OS packages their indexes.
		"docker": false, "oci": false, "deb": false, "alpine": false, "rpm": false,
		"generic": false,
	} {
		if got := refreshable(ecosystem); got != want {
			t.Errorf("refreshable(%s) = %v, want %v", ecosystem, got, want)
		}
	}
}

func TestRefreshes(t *testing.T) {
	for ecosystem, want := range map[string]bool{
		"npm": true, "golang": true, "helm": true,
		// Through their repository indexes.
		"deb": true, "alpine": true, "rpm": true,
		"julia": false, "oci": false, "generic": false, "git": false,
	} {
		if got := Refreshes(ecosystem); got != want {
			t.Errorf("Refreshes(%s) = %v, want %v", ecosystem, got, want)
		}
	}
}

// refreshFetches caches files of an old version of name the way a client
// would, lists newFiles for newVersion and returns what a refresh fetched.
func refreshFetches(t *testing.T, ecosystem, name, oldVersion string, cached []string, newVersion string, newFiles []registries.Artifact) []string {
	t.Helper()
	m, fetcher := setupRefreshMirror(t, "file")
	ctx := context.Background()
	old := registries.Version{Number: oldVersion, PublishedAt: time.Now().Add(-60 * 24 * time.Hour)}
	for _, f := range cached {
		result, err := m.proxy.StreamAcquire(ctx, handler.ArtifactRequest{
			Ecosystem: ecosystem, Name: name, Version: oldVersion, Filename: f,
			DownloadURL: "https://files.example/" + f, Digest: "",
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = result.Reader.Close()
	}
	for i := range newFiles {
		newFiles[i].URL = "https://files.example/" + newFiles[i].Filename
	}
	m.Versions = stubReleases{ecosystem + "/" + name: {
		old,
		{Number: newVersion, PublishedAt: time.Now().Add(-30 * 24 * time.Hour), Artifacts: newFiles},
	}}
	fetcher.reset()

	progress, err := m.Refresh(ctx, Refresh{Top: 10, Since: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if progress.Failed != 0 {
		t.Errorf("progress = %+v, want no failures", progress)
	}
	got := fetcher.fetched()
	slices.Sort(got)
	return got
}

func wheels(names ...string) []registries.Artifact {
	files := make([]registries.Artifact, 0, len(names))
	for _, n := range names {
		files = append(files, registries.Artifact{Filename: n})
	}
	return files
}

// A new wheel built for a newer glibc or macOS still replaces the cached
// one: platform tags match on OS and architecture.
func TestRefreshMatchesWheelsAcrossPlatformMinimums(t *testing.T) {
	got := refreshFetches(t, "pypi", "numpy", "2.2.6",
		[]string{"numpy-2.2.6-cp312-cp312-manylinux_2_17_x86_64.manylinux2014_x86_64.whl", "numpy-2.2.6-cp312-cp312-macosx_10_13_x86_64.whl"},
		"2.3.0", wheels(
			"numpy-2.3.0-cp312-cp312-manylinux_2_28_x86_64.whl",
			"numpy-2.3.0-cp312-cp312-manylinux_2_28_aarch64.whl",
			"numpy-2.3.0-cp312-cp312-musllinux_1_2_x86_64.whl",
			"numpy-2.3.0-cp313-cp313-manylinux_2_28_x86_64.whl",
			"numpy-2.3.0-cp312-cp312-macosx_11_0_x86_64.whl",
			"numpy-2.3.0-cp312-cp312-macosx_11_0_arm64.whl",
			"numpy-2.3.0-cp312-cp312-win_amd64.whl",
		))
	want := []string{
		"https://files.example/numpy-2.3.0-cp312-cp312-macosx_11_0_x86_64.whl",
		"https://files.example/numpy-2.3.0-cp312-cp312-manylinux_2_28_x86_64.whl",
	}
	if !slices.Equal(got, want) {
		t.Errorf("fetched %v, want %v", got, want)
	}
}

// conda-forge's python builds carry the hash before a suffix; the suffix
// stays part of the kind.
func TestRefreshMatchesCondaBuildsWithHashInside(t *testing.T) {
	conda := func(subdir, filename, build string) registries.Artifact {
		return registries.Artifact{Filename: filename, Metadata: map[string]any{"subdir": subdir, "build": build}}
	}
	got := refreshFetches(t, "conda", "conda-forge/python", "3.12.15",
		[]string{"linux-64/python-3.12.15-h5f976f7_0_cpython.conda"},
		"3.12.16", []registries.Artifact{
			conda("linux-64", "python-3.12.16-hab00c5b_1_cpython.conda", "hab00c5b_1_cpython"),
			conda("linux-64", "python-3.12.16-hd12c33a_1_debug_cpython.conda", "hd12c33a_1_debug_cpython"),
			conda("osx-arm64", "python-3.12.16-h99e199e_1_cpython.conda", "h99e199e_1_cpython"),
		})
	want := []string{"https://files.example/python-3.12.16-hab00c5b_1_cpython.conda"}
	if !slices.Equal(got, want) {
		t.Errorf("fetched %v, want %v", got, want)
	}
}

// The dot-separated tags of a wheel are alternatives: a wheel matches a
// cached one when any of its tags does.
func TestRefreshMatchesWheelsOnAnyAlternativeTag(t *testing.T) {
	got := refreshFetches(t, "pypi", "demo", "1.0.0",
		[]string{"demo-1.0.0-cp312-cp312-manylinux_2_17_x86_64.whl", "demo-1.0.0-py2.py3-none-macosx_11_0_arm64.macosx_11_0_x86_64.whl"},
		"1.1.0", wheels(
			"demo-1.1.0-cp312-cp312-manylinux_2_17_x86_64.linux_x86_64.whl",
			"demo-1.1.0-py3-none-macosx_11_0_x86_64.whl",
			"demo-1.1.0-cp312-cp312-win_amd64.whl",
		))
	want := []string{
		"https://files.example/demo-1.1.0-cp312-cp312-manylinux_2_17_x86_64.linux_x86_64.whl",
		"https://files.example/demo-1.1.0-py3-none-macosx_11_0_x86_64.whl",
	}
	if !slices.Equal(got, want) {
		t.Errorf("fetched %v, want %v", got, want)
	}
}

// In an abi3 wheel the python tag is a minimum: cryptography 44.0.0 ships
// cp37-abi3 and cp39-abi3 wheels, 46.0.0 cp38-abi3 and cp311-abi3 ones. A
// refresh stays on the cached major line, so the newer tags are on 44.1.0
// here.
func TestRefreshMatchesAbi3WheelsAcrossPythonMinimums(t *testing.T) {
	got := refreshFetches(t, "pypi", "cryptography", "44.0.0",
		[]string{"cryptography-44.0.0-cp39-abi3-manylinux_2_28_x86_64.whl"},
		"44.1.0", wheels(
			"cryptography-44.1.0-cp38-abi3-manylinux_2_28_x86_64.whl",
			"cryptography-44.1.0-cp311-abi3-manylinux_2_28_x86_64.whl",
			"cryptography-44.1.0-cp311-abi3-manylinux_2_28_aarch64.whl",
			"cryptography-44.1.0-cp311-abi3-macosx_10_9_universal2.whl",
			"cryptography-44.1.0-cp311-abi3-win_amd64.whl",
			"cryptography-44.1.0-cp314-cp314t-manylinux_2_28_x86_64.whl",
		))
	want := []string{
		"https://files.example/cryptography-44.1.0-cp311-abi3-manylinux_2_28_x86_64.whl",
		"https://files.example/cryptography-44.1.0-cp38-abi3-manylinux_2_28_x86_64.whl",
	}
	if !slices.Equal(got, want) {
		t.Errorf("fetched %v, want %v", got, want)
	}
}
