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
