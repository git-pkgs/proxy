package pypi

import (
	"strings"
	"testing"
)

func TestFileSHA256(t *testing.T) {
	sdist, wheel, latest := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	body := []byte(`{
		"releases": {
			"1.0.0": [
				{"filename": "demo-1.0.0.tar.gz", "digests": {"md5": "x", "sha256": "` + sdist + `"}},
				{"filename": "demo-1.0.0-py3-none-any.whl", "digests": {"sha256": "` + strings.ToUpper(wheel) + `"}}
			],
			"1.1.0": [
				{"filename": "demo-1.1.0.tar.gz", "digests": {"sha256": "abcd"}},
				{"filename": "demo-1.1.0.tar.bz2", "digests": {"sha256": "` + strings.Repeat("z", 64) + `"}},
				{"filename": "demo-1.1.0.zip", "digests": {"sha256": 7}},
				{"filename": "demo-1.1.0-py3-none-any.whl"}
			]
		},
		"urls": [{"filename": "demo-2.0.0.tar.gz", "digests": {"sha256": "` + latest + `"}}]
	}`)

	for filename, want := range map[string]string{
		"demo-1.0.0.tar.gz":           sdist,
		"demo-1.0.0-py3-none-any.whl": wheel,
		"demo-2.0.0.tar.gz":           latest,
		"demo-1.1.0.tar.gz":           "",
		"demo-1.1.0.tar.bz2":          "",
		"demo-1.1.0.zip":              "",
		"demo-1.1.0-py3-none-any.whl": "",
		"demo-9.9.9.tar.gz":           "",
	} {
		if got := FileSHA256(body, filename); got != want {
			t.Errorf("FileSHA256(%q) = %q, want %q", filename, got, want)
		}
	}

	for _, body := range []string{``, `not json`, `[]`, `{"releases": 3}`} {
		if got := FileSHA256([]byte(body), "demo-1.0.0.tar.gz"); got != "" {
			t.Errorf("FileSHA256 of %q = %q, want none", body, got)
		}
	}
}

func TestSimpleFileSHA256MatchesEscapedURL(t *testing.T) {
	const name = "demo-1.0+local-py3-none-any.whl"
	wheel, sidecar := strings.Repeat("a", 64), strings.Repeat("b", 64)
	body := []byte(`{"files":[{"filename":"` + name + `","url":"https://files.test/packages/ab/demo-1.0%2Blocal-py3-none-any.whl#sha256=` + wheel + `","hashes":{"sha256":"` + wheel + `"},"core-metadata":{"sha256":"` + sidecar + `"}}]}`)
	target := "https://files.test/packages/ab/" + name
	for _, tt := range []struct{ filename, target, want string }{
		{name, target, wheel},
		{name + MetadataSuffix, target + MetadataSuffix, sidecar},
		{name, "https://other.test/packages/ab/" + name, ""},
		{name, "https://files.test/packages/cd/" + name, ""},
	} {
		if got := SimpleFileSHA256(body, tt.filename, tt.target, "https://pypi.test/simple/demo/"); got != tt.want {
			t.Errorf("SimpleFileSHA256(%q, %q) = %q, want %q", tt.filename, tt.target, got, tt.want)
		}
	}
}
