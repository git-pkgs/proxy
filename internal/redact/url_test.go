package redact

import "testing"

func TestURLsIn(t *testing.T) {
	const disk = "open file:///var/cache/proxy/npm/demo.tgz: no space left on device"
	const windows = `open "C:/data/cache/demo.tgz": The system cannot find the path specified.`
	for _, tc := range []struct{ text, want string }{
		{disk, disk},
		{windows, windows},
		{`Get "https://user:pass@example.org/pkg?signature=abc#private" via https://mirror.org/file?token=xyz failed`,
			`Get "https://example.org/pkg" via https://mirror.org/file failed`},
		{"fetch https://example.org/%zz?token=xyz failed", "fetch (unparseable URL) failed"},
	} {
		if got := URLsIn(tc.text); got != tc.want {
			t.Errorf("URLsIn(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}
