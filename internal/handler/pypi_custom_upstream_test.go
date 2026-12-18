package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/git-pkgs/registries/fetch"
)

const (
	artifactoryRepo  = "/artifactory/api/pypi/pypi-virtual"
	artifactoryToken = "Bearer jf-token"
)

// artifactoryMock serves PyPI the way an Artifactory virtual repository does:
// Simple pages whose file links are relative to the page, no JSON API, a
// bearer token on every request, and other repositories beside this one.
type artifactoryMock struct {
	srv   *httptest.Server
	files map[string]string // path below artifactoryRepo -> content
	// listed overrides the checksum a page lists for a file.
	listed map[string]string
	mu     sync.Mutex
	hits   map[string]int
}

func sha(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func newArtifactoryMock(t *testing.T) *artifactoryMock {
	t.Helper()
	m := &artifactoryMock{
		files: map[string]string{
			"mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl":             "mdurl wheel",
			"mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl.metadata":    "Name: mdurl",
			"mdurl/0.1.2/mdurl-0.1.2-cp311-cp311-linux_x86_64.whl": "mdurl cp311 wheel",
			"mdurl/0.1.2/mdurl-0.1.2.tar.gz":                       "mdurl sdist",
			"private-pkg/1.0/private_pkg-1.0-py3-none-any.whl":     "private wheel",
			"absurl/1.0/absurl-1.0.tar.gz":                         "absurl sdist",
			"rootrel/1.0/rootrel-1.0.tar.gz":                       "rootrel sdist",
			"badhash/1.0/badhash-1.0.tar.gz":                       "tampered",
		},
		listed: map[string]string{"badhash/1.0/badhash-1.0.tar.gz": sha("original")},
		hits:   map[string]int{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *artifactoryMock) count(p string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hits[p]
}

func (m *artifactoryMock) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.hits[r.URL.Path]++
	m.mu.Unlock()

	if r.Header.Get("Authorization") != artifactoryToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/artifactory/api/pypi/other-repo/") {
		_, _ = fmt.Fprint(w, "secret from another repository")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, artifactoryRepo+"/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch {
	case strings.HasPrefix(rest, "forbidden/"):
		http.Error(w, "forbidden", http.StatusForbidden)
	case strings.HasPrefix(rest, "boom/"):
		http.Error(w, "boom", http.StatusInternalServerError)
	case strings.HasPrefix(rest, "simple/"):
		m.servePage(w, r, strings.Trim(strings.TrimPrefix(rest, "simple/"), "/"))
	default:
		if content, ok := m.files[rest]; ok {
			_, _ = fmt.Fprint(w, content)
			return
		}
		http.NotFound(w, r)
	}
}

type pageFile struct{ name, link, path string }

func (m *artifactoryMock) pageFiles(project string) []pageFile {
	rel := func(p string) string { return "../../" + p }
	switch strings.ReplaceAll(strings.ToLower(project), "_", "-") {
	case "mdurl":
		return []pageFile{
			{"mdurl-0.1.2-py3-none-any.whl", rel("mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl"), "mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl"},
			{"mdurl-0.1.2-cp311-cp311-linux_x86_64.whl", rel("mdurl/0.1.2/mdurl-0.1.2-cp311-cp311-linux_x86_64.whl"), "mdurl/0.1.2/mdurl-0.1.2-cp311-cp311-linux_x86_64.whl"},
			{"mdurl-0.1.2.tar.gz", rel("mdurl/0.1.2/mdurl-0.1.2.tar.gz"), "mdurl/0.1.2/mdurl-0.1.2.tar.gz"},
		}
	case "private-pkg":
		return []pageFile{{"private_pkg-1.0-py3-none-any.whl", rel("private-pkg/1.0/private_pkg-1.0-py3-none-any.whl"), "private-pkg/1.0/private_pkg-1.0-py3-none-any.whl"}}
	case "absurl":
		p := "absurl/1.0/absurl-1.0.tar.gz"
		return []pageFile{{"absurl-1.0.tar.gz", m.srv.URL + artifactoryRepo + "/" + p, p}}
	case "rootrel":
		p := "rootrel/1.0/rootrel-1.0.tar.gz"
		return []pageFile{{"rootrel-1.0.tar.gz", artifactoryRepo + "/" + p, p}}
	case "badhash":
		return []pageFile{{"badhash-1.0.tar.gz", rel("badhash/1.0/badhash-1.0.tar.gz"), "badhash/1.0/badhash-1.0.tar.gz"}}
	}
	return nil
}

func (m *artifactoryMock) checksum(f pageFile) string {
	if s, ok := m.listed[f.path]; ok {
		return s
	}
	return sha(m.files[f.path])
}

func (m *artifactoryMock) servePage(w http.ResponseWriter, r *http.Request, project string) {
	files := m.pageFiles(project)
	if files == nil {
		http.NotFound(w, r)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), pypiSimpleJSON) && !strings.Contains(r.Header.Get("Accept"), "text/html") {
		var entries []string
		for _, f := range files {
			entries = append(entries, fmt.Sprintf(`{"filename":%q,"url":%q,"hashes":{"sha256":%q},"requires-python":">=3.7"}`, f.name, f.link, m.checksum(f)))
		}
		w.Header().Set("Content-Type", pypiSimpleJSON)
		_, _ = fmt.Fprintf(w, `{"meta":{"api-version":"1.0"},"name":%q,"files":[%s]}`, project, strings.Join(entries, ","))
		return
	}
	w.Header().Set("Content-Type", "text/html")
	_, _ = fmt.Fprint(w, "<html><body>")
	for _, f := range files {
		_, _ = fmt.Fprintf(w, `<a href="%s#sha256=%s" data-requires-python="&gt;=3.7">%s</a><br/>`, f.link, m.checksum(f), f.name)
	}
	_, _ = fmt.Fprint(w, "</body></html>")
}

// setupArtifactoryHandler returns a PyPI handler whose metadata and file
// fetches go to the mock with its token, as upstream.auth would add it.
func setupArtifactoryHandler(t *testing.T, token string) (*PyPIHandler, *Proxy, *artifactoryMock) {
	t.Helper()
	m := newArtifactoryMock(t)
	proxy, _, _, _ := setupTestProxy(t)

	client := m.srv.Client()
	if token != "" {
		client.Transport = &authRoundTripper{base: client.Transport, header: "Authorization", value: token}
	}
	proxy.HTTPClient = client
	fetcher := fetch.NewFetcher(fetch.WithHTTPClient(client), fetch.WithMaxRetries(0))
	proxy.Fetcher = fetcher
	t.Cleanup(func() { _ = fetcher.Close() })

	h := NewPyPIHandlerWithUpstreams(proxy, "http://proxy.test", m.srv.URL+artifactoryRepo, m.srv.URL+artifactoryRepo)
	return h, proxy, m
}

func serveGET(h *PyPIHandler, path, accept string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	return w
}

func TestPyPICustomUpstreamHTMLEndToEnd(t *testing.T) {
	h, proxy, m := setupArtifactoryHandler(t, artifactoryToken)

	w := serveGET(h, "/simple/mdurl/", "")
	if w.Code != http.StatusOK {
		t.Fatalf("index status = %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		`href="http://proxy.test/pypi/packages/mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl#sha256=` + sha("mdurl wheel") + `"`,
		`href="http://proxy.test/pypi/packages/mdurl/0.1.2/mdurl-0.1.2-cp311-cp311-linux_x86_64.whl#sha256=`,
		`href="http://proxy.test/pypi/packages/mdurl/0.1.2/mdurl-0.1.2.tar.gz#sha256=` + sha("mdurl sdist") + `"`,
		`data-requires-python="&gt;=3.7"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("index lacks %s\n%s", want, body)
		}
	}
	if strings.Contains(body, "../../") || strings.Contains(body, m.srv.URL) {
		t.Errorf("index still links the upstream:\n%s", body)
	}

	// Each wheel variant is its own file; the second request is a cache hit.
	wheel := "/packages/mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl"
	cp := "/packages/mdurl/0.1.2/mdurl-0.1.2-cp311-cp311-linux_x86_64.whl"
	for i := 0; i < 2; i++ {
		if w := serveGET(h, wheel, ""); w.Code != http.StatusOK || w.Body.String() != "mdurl wheel" {
			t.Fatalf("wheel #%d: status %d body %q", i, w.Code, w.Body.String())
		}
	}
	if w := serveGET(h, cp, ""); w.Code != http.StatusOK || w.Body.String() != "mdurl cp311 wheel" {
		t.Fatalf("cp311 wheel: status %d body %q", w.Code, w.Body.String())
	}
	if n := m.count(artifactoryRepo + "/mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl"); n != 1 {
		t.Errorf("upstream wheel requests = %d, want 1 (second was a cache hit)", n)
	}
	cached, err := proxy.HasCachedArtifact(t.Context(), "pypi", "mdurl", "0.1.2", "mdurl-0.1.2-py3-none-any.whl")
	if err != nil || !cached {
		t.Errorf("wheel cached under pypi/mdurl@0.1.2 = %v, %v", cached, err)
	}

	// The PEP 658 sidecar pip derives from the file link is served the same way.
	if w := serveGET(h, wheel+".metadata", ""); w.Code != http.StatusOK || w.Body.String() != "Name: mdurl" {
		t.Errorf("sidecar: status %d body %q", w.Code, w.Body.String())
	}
}

func TestPyPICustomUpstreamJSONEndToEnd(t *testing.T) {
	h, _, _ := setupArtifactoryHandler(t, artifactoryToken)

	w := serveGET(h, "/simple/mdurl/", uvPyPIAccept)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	link := `"url":"http://proxy.test/pypi/packages/mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl"`
	if !strings.Contains(body, link) || !strings.Contains(body, `"sha256":"`+sha("mdurl wheel")+`"`) || !strings.Contains(body, `"requires-python"`) {
		t.Errorf("json index not rewritten with hashes kept:\n%s", body)
	}
	if w := serveGET(h, "/packages/mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl", ""); w.Code != http.StatusOK || w.Body.String() != "mdurl wheel" {
		t.Errorf("download: status %d body %q", w.Code, w.Body.String())
	}
}

func TestPyPICustomUpstreamAbsoluteRootRelativeAndNormalizedNames(t *testing.T) {
	h, _, _ := setupArtifactoryHandler(t, artifactoryToken)
	for project, want := range map[string]string{
		"absurl":      "absurl/1.0/absurl-1.0.tar.gz",
		"rootrel":     "rootrel/1.0/rootrel-1.0.tar.gz",
		"Private_Pkg": "private-pkg/1.0/private_pkg-1.0-py3-none-any.whl",
	} {
		w := serveGET(h, "/simple/"+project+"/", "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="http://proxy.test/pypi/packages/`+want+`#sha256=`) {
			t.Errorf("%s: status %d\n%s", project, w.Code, w.Body.String())
			continue
		}
		if w := serveGET(h, "/packages/"+want, ""); w.Code != http.StatusOK {
			t.Errorf("%s download: status %d", project, w.Code)
		}
	}
}

func TestPyPICustomUpstreamConcurrentDownloads(t *testing.T) {
	h, _, _ := setupArtifactoryHandler(t, artifactoryToken)
	var wg sync.WaitGroup
	var bad atomic.Int32
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := serveGET(h, "/packages/mdurl/0.1.2/mdurl-0.1.2.tar.gz", ""); w.Code != http.StatusOK || w.Body.String() != "mdurl sdist" {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Errorf("%d concurrent downloads failed", bad.Load())
	}
}

func TestPyPICustomUpstreamDigestFromSimplePage(t *testing.T) {
	h, _, _ := setupArtifactoryHandler(t, artifactoryToken)
	// pip reads the index first; the mock has no JSON API, so the checksum
	// must come from the HTML page's fragment. The page lists a checksum the
	// file doesn't have, so the download is refused.
	if w := serveGET(h, "/simple/badhash/", ""); w.Code != http.StatusOK {
		t.Fatalf("index status = %d", w.Code)
	}
	if w := serveGET(h, "/packages/badhash/1.0/badhash-1.0.tar.gz", ""); w.Code == http.StatusOK {
		t.Errorf("file that fails the listed checksum was served: %q", w.Body.String())
	}
	// A matching checksum is served.
	if w := serveGET(h, "/packages/mdurl/0.1.2/mdurl-0.1.2.tar.gz", ""); w.Code != http.StatusOK {
		t.Errorf("file with a matching checksum: status %d", w.Code)
	}
}

func TestPyPICustomUpstreamDenylistOnMissAndHit(t *testing.T) {
	h, proxy, _ := setupArtifactoryHandler(t, artifactoryToken)
	path := "/packages/mdurl/0.1.2/mdurl-0.1.2.tar.gz"

	setTestDenylist(t, proxy, "pkg:pypi/mdurl@0.1.2")
	if w := serveGET(h, path, ""); w.Code == http.StatusOK {
		t.Errorf("denied version served on a cache miss")
	}
	if body := serveGET(h, "/simple/mdurl/", "").Body.String(); strings.Contains(body, "mdurl-0.1.2.tar.gz") {
		t.Errorf("denied version still listed:\n%s", body)
	}

	setTestDenylist(t, proxy)
	if w := serveGET(h, path, ""); w.Code != http.StatusOK {
		t.Fatalf("allowed download: status %d", w.Code)
	}
	setTestDenylist(t, proxy, "pkg:pypi/mdurl@0.1.2")
	if w := serveGET(h, path, ""); w.Code == http.StatusOK {
		t.Errorf("denied version served on a cache hit")
	}
}

func TestPyPICustomUpstreamRejectsPathsOutsideTheRepository(t *testing.T) {
	h, _, m := setupArtifactoryHandler(t, artifactoryToken)
	for _, p := range []string{
		"/packages/../other-repo/x/y.whl",
		"/packages/mdurl/%2e%2e/%2e%2e/other-repo/x/y.whl",
		"/packages/mdurl/..%2fother-repo/1.0/y.whl",
		"/packages/mdurl/0.1.2%2fx/y.whl",
		"/packages/mdurl/0.1.2%5cx/y.whl",
		"/packages/mdurl//y.whl",
		"/packages/mdurl/./y.whl",
		"/packages/mdurl/0.1.2/y.whl?x=1",
		"/packages/mdurl/0.1.2/y.whl%3Fx=1",
		"/packages/y.whl",
	} {
		if w := serveGET(h, p, ""); w.Code == http.StatusOK {
			t.Errorf("%s: served (status %d, body %q)", p, w.Code, w.Body.String())
		}
	}
	for path := range m.hits {
		if strings.Contains(path, "other-repo") {
			t.Errorf("proxy requested %s from the upstream", path)
		}
	}
}

func TestPyPICustomUpstreamErrors(t *testing.T) {
	h, _, _ := setupArtifactoryHandler(t, artifactoryToken)
	if w := serveGET(h, "/packages/nothere/1.0/nothere-1.0.tar.gz", ""); w.Code != http.StatusNotFound {
		t.Errorf("missing file: status %d, want 404", w.Code)
	}
	for _, p := range []string{"/packages/forbidden/1.0/forbidden-1.0.tar.gz", "/packages/boom/1.0/boom-1.0.tar.gz"} {
		if w := serveGET(h, p, ""); w.Code == http.StatusOK {
			t.Errorf("%s: served despite the upstream refusing it", p)
		}
	}

	// Without the token the upstream answers 401 to the metadata and the file.
	anon, _, _ := setupArtifactoryHandler(t, "")
	if w := serveGET(anon, "/packages/mdurl/0.1.2/mdurl-0.1.2.tar.gz", ""); w.Code == http.StatusOK {
		t.Error("file served although the upstream answered 401")
	}
	if w := serveGET(anon, "/simple/mdurl/", ""); w.Code == http.StatusOK {
		t.Error("simple page served although the upstream answered 401")
	}
}

func TestPyPICustomUpstreamDefaultDownloadLeavesRelativeLinksAlone(t *testing.T) {
	// A custom upstream without pypi_download: its own links are not served.
	m := newArtifactoryMock(t)
	proxy, _, _, _ := setupTestProxy(t)
	client := m.srv.Client()
	client.Transport = &authRoundTripper{base: client.Transport, header: "Authorization", value: artifactoryToken}
	proxy.HTTPClient = client
	h := NewPyPIHandlerWithUpstreams(proxy, "http://proxy.test", m.srv.URL+artifactoryRepo, "")

	body := serveGET(h, "/simple/mdurl/", "").Body.String()
	if !strings.Contains(body, `href="../../mdurl/0.1.2/mdurl-0.1.2.tar.gz#sha256=`) {
		t.Errorf("relative link was rewritten without a configured download base:\n%s", body)
	}
}

func TestPyPIRewriteVariantIsVersioned(t *testing.T) {
	h := &PyPIHandler{proxy: &Proxy{Logger: slog.Default()}}
	if got := h.simpleRewriteVariant("mdurl", "text/html", nil); len(got) < 2 || got[1] != pypiRewriteVersion {
		t.Errorf("stored simple rewrites are not keyed by the rewrite version: %v", got)
	}
}
