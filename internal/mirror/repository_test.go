package mirror

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/git-pkgs/registries"
)

func pypiRelease(host, number string) registries.Version {
	file := "demo-" + number + "-py3-none-any.whl"
	return registries.Version{Number: number, Artifacts: []registries.Artifact{{
		URL:      "https://" + host + "/packages/ab/cd/" + file,
		Filename: file,
	}}}
}

// setupRepositoryMirror returns a mirror whose default upstream and corp
// repository both publish demo 1.0.0.
func setupRepositoryMirror(t *testing.T) (*Mirror, *servingFetcher) {
	t.Helper()
	m, fetcher := setupRefreshMirror(t, "wheel")
	m.Versions = stubReleases{"pypi/demo": {pypiRelease("files.public.example", "1.0.0")}}
	m.Repositories = map[string]Repository{"corp": {
		Versions: stubReleases{"pypi/demo": {pypiRelease("files.corp.example", "1.0.0")}},
		Filename: func(filename string) string { return "_repo/corp-0123456789abcdef/" + filename },
	}}
	return m, fetcher
}

func TestMirrorFromRepository(t *testing.T) {
	m, fetcher := setupRepositoryMirror(t)
	versions, err := m.Lister("corp")
	if err != nil {
		t.Fatal(err)
	}
	progress, err := m.Run(context.Background(), &PURLSource{PURLs: []string{"pkg:pypi/demo"}, Versions: versions, Repository: "corp"})
	if err != nil {
		t.Fatal(err)
	}
	if progress.Completed != 1 || progress.Failed != 0 {
		t.Fatalf("progress = %+v, want one completed", progress)
	}
	if got := fetcher.fetched(); len(got) != 1 || !strings.HasPrefix(got[0], "https://files.corp.example/") {
		t.Errorf("fetched %v, want corp's wheel only", got)
	}
	const wheel = "demo-1.0.0-py3-none-any.whl"
	if record, err := m.db.GetArtifact("pkg:pypi/demo@1.0.0", "_repo/corp-0123456789abcdef/"+wheel); err != nil || record == nil {
		t.Errorf("corp's wheel isn't cached under the repository's file name: %+v, %v", record, err)
	}
	if record, err := m.db.GetArtifact("pkg:pypi/demo@1.0.0", wheel); err != nil || record != nil {
		t.Errorf("corp's wheel is cached as the default upstream's: %+v, %v", record, err)
	}
}

func TestMirrorFromRepositoryRefusesOtherItems(t *testing.T) {
	m, fetcher := setupRepositoryMirror(t)
	tests := []struct {
		item PackageVersion
		want string
	}{
		{PackageVersion{Ecosystem: "npm", Name: "left-pad", Version: "1.3.0", Repository: "corp"}, "only pypi packages"},
		{PackageVersion{Ecosystem: "pypi", Name: "demo", Version: "1.0.0", Repository: "other"}, `unknown repository "other"`},
	}
	for _, tt := range tests {
		tracker := newProgressTracker()
		m.mirrorOne(context.Background(), tt.item, tracker)
		p := tracker.snapshot()
		if p.Failed != 1 || len(p.Errors) != 1 || !strings.Contains(p.Errors[0].Error, tt.want) {
			t.Errorf("%s: progress = %+v, want a failure saying %q", tt.item, p, tt.want)
		}
	}
	if got := fetcher.fetched(); len(got) != 0 {
		t.Errorf("fetched %v, want nothing", got)
	}
}

func TestPURLSourceListsOnlyPyPIFromARepository(t *testing.T) {
	versions := &fakeVersions{versions: []string{"1.0.0"}}
	source := &PURLSource{PURLs: []string{"pkg:pypi/demo", "pkg:npm/left-pad", "pkg:npm/is-odd@3.0.1"}, Versions: versions, Repository: "corp"}

	got := enumerate(t, source)

	want := []PackageVersion{
		{Ecosystem: "pypi", Name: "demo", Version: "1.0.0", Repository: "corp"},
		{Ecosystem: "npm", Name: "left-pad", Repository: "corp"},
		{Ecosystem: "npm", Name: "is-odd", Version: "3.0.1", Repository: "corp"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("items = %+v\nwant %+v", got, want)
	}
	if !reflect.DeepEqual(versions.asked, []string{"pypi/demo"}) {
		t.Errorf("listed versions of %v, want only pypi/demo", versions.asked)
	}
}

func TestJobStoreRejectsUnknownRepository(t *testing.T) {
	js := newTestJobStore(t)
	if _, err := js.Create(JobRequest{PURLs: []string{"pkg:pypi/demo@1.0.0"}, Repository: "corp"}); err == nil || !strings.Contains(err.Error(), `unknown repository "corp"`) {
		t.Errorf("Create() error = %v, want unknown repository", err)
	}
}
