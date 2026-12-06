package mirror

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/registries"
)

func TestMirrorReusesReleaseList(t *testing.T) {
	m, _ := setupRefreshMirror(t, "dist")
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/demo/json" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		n.Add(1)
		var files []string
		for i := 1; i <= 3; i++ {
			files = append(files, fmt.Sprintf(`"%d.0":[{"url":"https://files.example/demo-%d.0.tar.gz","packagetype":"sdist"}]`, i, i))
		}
		_, _ = fmt.Fprintf(w, `{"releases":{%s}}`, strings.Join(files, ","))
	}))
	defer s.Close()
	m.Versions = RegistryVersions{Client: registries.NewClient(registries.WithHTTPClient(s.Client())), URL: func(string, string) (string, error) { return s.URL, nil }}
	src := &PURLSource{PURLs: []string{"pkg:pypi/demo"}, Versions: m.Versions}
	for range 2 {
		n.Store(0)
		p, err := m.Run(context.Background(), src)
		if err != nil || p.Failed != 0 {
			t.Fatalf("%+v, %v", p, err)
		}
		if n.Load() != 1 {
			t.Errorf("metadata GETs = %d, want 1", n.Load())
		}
	}
}

type countListings struct {
	stubReleases
	listed []string
}

func (l *countListings) ListReleases(ctx context.Context, eco, name string) ([]registries.Version, error) {
	l.listed = append(l.listed, name)
	return l.stubReleases.ListReleases(ctx, eco, name)
}

func TestRefreshStopsListingAtCap(t *testing.T) {
	m, _ := setupRefreshMirror(t, "artifact")
	releases := stubReleases{}
	for _, name := range []string{"aaa", "bbb", "ccc"} {
		cacheNPM(t, m, name, "1.0.0")
		releases["npm/"+name] = oldReleases("1.0.0")
	}
	cacheNPM(t, m, "aaa", "1.0.0")
	releases["npm/aaa"] = oldReleases("1.0.0", "1.0.1")
	l := &countListings{stubReleases: releases}
	m.Versions = l
	p, err := m.Refresh(context.Background(), Refresh{Top: 10, Since: time.Hour, MaxVersions: 1})
	if err != nil {
		t.Fatal(err)
	}
	if p.Completed != 1 || len(l.listed) != 1 {
		t.Fatalf("completed %d, metadata listings %v", p.Completed, l.listed)
	}
}
