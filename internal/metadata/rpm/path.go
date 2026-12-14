package rpm

import (
	"regexp"
	"strings"
)

var packagePattern = regexp.MustCompile(`^(.+)-([^-]+)-([^-]+)\.([^.]+)\.rpm$`)

// PathIdentity reads the package name, version and architecture from a repository path.
func PathIdentity(path string) (name, version, arch string) {
	filename := path[strings.LastIndexByte(path, '/')+1:]
	matches := packagePattern.FindStringSubmatch(filename)
	if matches == nil {
		return "", "", ""
	}
	return matches[1], matches[2] + "-" + matches[3], matches[4]
}
