package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// repositoryScopeHashBytes is how much of the upstream hash a scope carries:
// enough to tell the upstreams a repository was pointed at apart.
const repositoryScopeHashBytes = 8

// repositoryScope is a named repository's name and upstream hash, kept in its
// cache keys and file names; the zero value is the default upstream.
type repositoryScope string

// repositoryScopePrefix starts every scoped key and file name. No PyPI or
// Cargo package name starts with "_", so a default key can't equal one.
const repositoryScopePrefix = "_repo/"

// pathSegments reports whether every value is one non-empty path segment.
// PathValue decodes %2F, so a name with a slash could reach a scoped key.
func pathSegments(values ...string) bool {
	for _, v := range values {
		if v == "" || strings.Contains(v, "/") {
			return false
		}
	}
	return true
}

func newRepositoryScope(name string, upstreams ...string) repositoryScope {
	digest := sha256.Sum256([]byte(strings.Join(upstreams, "\x00")))
	return repositoryScope(name + "-" + hex.EncodeToString(digest[:repositoryScopeHashBytes]))
}

// key returns the metadata cache key the scope keeps key under.
func (s repositoryScope) key(key string) string {
	if s == "" {
		return key
	}
	return repositoryScopePrefix + string(s) + "/" + key
}

// filename returns the file name the scope caches an artifact under.
func (s repositoryScope) filename(filename string) string {
	if s == "" {
		return filename
	}
	return repositoryScopePrefix + string(s) + "/" + filename
}

// sharesVersions reports whether publish times may be read from and written
// to the versions rows, which are keyed by PURL alone. They are the default
// upstream's: a named repository can publish the same name and version at
// another time, so it reads them from its own metadata every time.
func (s repositoryScope) sharesVersions() bool {
	return s == ""
}
