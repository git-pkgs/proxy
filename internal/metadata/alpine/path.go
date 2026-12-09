package alpine

import (
	"regexp"
	"strings"
)

var packagePattern = regexp.MustCompile(`^(.+)-(\d[^-]*-r\d+)\.apk$`)

// PathIdentity reads the package name, version and architecture from a repository path.
// The parent directory supplies the architecture for APK files.
func PathIdentity(path string) (name, version, arch string) {
	segments := strings.Split(path, "/")
	filename := segments[len(segments)-1]
	if len(segments) > 1 {
		arch = segments[len(segments)-2]
	}
	matches := packagePattern.FindStringSubmatch(filename)
	if matches == nil {
		return "", "", ""
	}
	return matches[1], matches[2], arch
}
