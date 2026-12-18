package pypi

import (
	"strings"
	"testing"
)

func artifactoryOptions() Options {
	return Options{
		ProxyURL:    "http://proxy:8080",
		DownloadURL: "https://jfrog.example/artifactory/api/pypi/pypi-virtual",
		PageURL:     "https://jfrog.example/artifactory/api/pypi/pypi-virtual/simple/mdurl/",
	}
}

func TestArtifactPath(t *testing.T) {
	const wheel = "mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl"
	tests := []struct {
		name, ref, wantPath, wantFragment string
		ok                                bool
	}{
		{"relative", "../../" + wheel + "#sha256=abc", wheel, "sha256=abc", true},
		{"absolute", "https://jfrog.example/artifactory/api/pypi/pypi-virtual/" + wheel, wheel, "", true},
		{"root relative", "/artifactory/api/pypi/pypi-virtual/" + wheel, wheel, "", true},
		{"upper case host", "https://JFROG.example/artifactory/api/pypi/pypi-virtual/" + wheel, wheel, "", true},
		{"plus in version", "../../pkg/1.0+local/pkg-1.0+local.tar.gz", "pkg/1.0+local/pkg-1.0+local.tar.gz", "", true},

		{"other host", "https://evil.example/artifactory/api/pypi/pypi-virtual/" + wheel, "", "", false},
		{"other scheme", "http://jfrog.example/artifactory/api/pypi/pypi-virtual/" + wheel, "", "", false},
		{"other repository", "/artifactory/api/pypi/other-repo/" + wheel, "", "", false},
		{"repository name prefix", "/artifactory/api/pypi/pypi-virtual-evil/" + wheel, "", "", false},
		{"climbs out of base", "../../../../other-repo/" + wheel, "", "", false},
		{"encoded dot dot", "../../%2e%2e/%2e%2e/other-repo/x/y.whl", "", "", false},
		{"encoded slash", "../../mdurl%2f0.1.2/mdurl-0.1.2.whl", "", "", false},
		{"encoded backslash", "../../mdurl%5c0.1.2/mdurl-0.1.2.whl", "", "", false},
		{"backslash", `../../mdurl\0.1.2\mdurl-0.1.2.whl`, "", "", false},
		{"query", "../../" + wheel + "?token=1", "", "", false},
		{"empty query", "../../" + wheel + "?", "", "", false},
		{"user info", "https://u:p@jfrog.example/artifactory/api/pypi/pypi-virtual/" + wheel, "", "", false},
		{"too shallow", "../../mdurl-0.1.2.whl", "", "", false},
		{"empty segment", "../../mdurl//mdurl-0.1.2.whl", "", "", false},
		{"opaque", "mailto:x@example.com", "", "", false},
		{"control character", "../../mdurl/0.1.2/a%00b.whl", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, fragment, ok := artifactoryOptions().ArtifactPath(tt.ref)
			if ok != tt.ok || path != tt.wantPath || fragment != tt.wantFragment {
				t.Errorf("ArtifactPath(%q) = %q, %q, %v; want %q, %q, %v",
					tt.ref, path, fragment, ok, tt.wantPath, tt.wantFragment, tt.ok)
			}
		})
	}
}

func TestArtifactPathWithoutPageURLNeedsAbsoluteLinks(t *testing.T) {
	o := artifactoryOptions()
	o.PageURL = ""
	if _, _, ok := o.ArtifactPath("../../mdurl/0.1.2/mdurl-0.1.2.whl"); ok {
		t.Error("relative link resolved without a page URL")
	}
	if _, _, ok := o.ArtifactPath("https://jfrog.example/artifactory/api/pypi/pypi-virtual/mdurl/0.1.2/mdurl-0.1.2.whl"); !ok {
		t.Error("absolute link under the download base not resolved")
	}
}

func TestDownloadURL(t *testing.T) {
	base := "https://jfrog.example/artifactory/api/pypi/pypi-virtual/"
	for p, want := range map[string]bool{
		"mdurl/0.1.2/mdurl-0.1.2.whl": true,
		"packages/ab/cd/x-1.tar.gz":   true,
		"mdurl/../../other/x.whl":     false,
		"mdurl/./0.1.2/x.whl":         false,
		"mdurl//x.whl":                false,
		"x.whl":                       false,
		"mdurl/0.1.2/x.whl?token=1":   false,
		"mdurl/0.1.2/x.whl#frag":      false,
		`mdurl\0.1.2\x.whl`:           false,
		"mdurl/0.1.2/x.whl\x00":       false,
	} {
		got, ok := DownloadURL(base, p)
		if ok != want {
			t.Errorf("DownloadURL(%q) ok = %v, want %v (%q)", p, ok, want, got)
		}
		if ok && got != strings.TrimRight(base, "/")+"/"+p {
			t.Errorf("DownloadURL(%q) = %q", p, got)
		}
	}
}

func TestRewriteSimpleHTMLResolvesRelativeLinks(t *testing.T) {
	body := `<a href="../../mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl#sha256=abc" data-requires-python="&gt;=3.7" data-yanked="no" data-core-metadata="sha256=def">mdurl-0.1.2-py3-none-any.whl</a>
<a href="https://evil.example/mdurl-0.1.0.tar.gz">mdurl-0.1.0.tar.gz</a>
<a href="../../mdurl/0.0.9/mdurl-0.0.9.tar.gz?x=1">mdurl-0.0.9.tar.gz</a>`
	got := string(RewriteSimpleHTML([]byte(body), nil, artifactoryOptions()))
	for _, want := range []string{
		`href="http://proxy:8080/pypi/packages/mdurl/0.1.2/mdurl-0.1.2-py3-none-any.whl#sha256=abc" data-requires-python="&gt;=3.7" data-yanked="no" data-core-metadata="sha256=def"`,
		`href="https://evil.example/mdurl-0.1.0.tar.gz"`,
		`href="../../mdurl/0.0.9/mdurl-0.0.9.tar.gz?x=1"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s\n%s", want, got)
		}
	}
}

func TestRewriteSimpleHTMLPublicPyPIUnchanged(t *testing.T) {
	o := Options{ProxyURL: "http://proxy:8080", DownloadURL: "https://files.pythonhosted.org"}
	body := `<a href="https://files.pythonhosted.org/packages/ab/cd/ef/requests-2.0.tar.gz#sha256=aa">requests-2.0.tar.gz</a>
<a href="../../x/1/x-1.tar.gz">x-1.tar.gz</a>`
	want := string(RewriteSimpleHTML([]byte(body), nil, o))
	o.PageURL = "https://pypi.org/simple/requests/"
	got := string(RewriteSimpleHTML([]byte(body), nil, o))
	if got != want {
		t.Errorf("a page URL changed the public PyPI rewrite:\nwant %s\ngot  %s", want, got)
	}
	if !strings.Contains(got, `href="http://proxy:8080/pypi/packages/packages/ab/cd/ef/requests-2.0.tar.gz#sha256=aa"`) ||
		!strings.Contains(got, `href="../../x/1/x-1.tar.gz"`) {
		t.Errorf("unexpected public PyPI rewrite: %s", got)
	}
}

func TestRewriteSimpleJSONResolvesRelativeLinks(t *testing.T) {
	body := `{"name":"mdurl","files":[
	{"filename":"a.whl","url":"../../mdurl/0.1.2/a.whl","hashes":{"sha256":"abc"},"requires-python":">=3.7","yanked":false},
	{"filename":"b.whl","url":"https://evil.example/b.whl","hashes":{"sha256":"def"}}]}`
	out, err := RewriteSimpleJSON([]byte(body), nil, artifactoryOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"url":"http://proxy:8080/pypi/packages/mdurl/0.1.2/a.whl"`,
		`"url":"https://evil.example/b.whl"`,
		`=3.7"`,
		`"hashes":{"sha256":"abc"}`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %s\n%s", want, out)
		}
	}
}
