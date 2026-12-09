package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// repositoryScopeHashBytes is how much of the upstream hash a scope carries:
// enough to tell the upstreams a repository was pointed at apart.
const repositoryScopeHashBytes = 8

// repositoryScope keeps what a named repository (upstream.repositories)
// caches apart from what the default upstream and other repositories cache,
// the way named Debian repositories do: its name is in the metadata cache
// keys and in the artifact file names. The zero value is the default
// upstream, whose keys and file names stay as they are.
//
// The scope also carries a hash of the repository's upstream URLs, so
// repointing a repository at another registry stops serving what the old
// one sent.
type repositoryScope string

func newRepositoryScope(name string, upstreams ...string) repositoryScope {
	digest := sha256.Sum256([]byte(strings.Join(upstreams, "\x00")))
	return repositoryScope(name + "-" + hex.EncodeToString(digest[:repositoryScopeHashBytes]))
}

// key returns the metadata cache key the scope keeps key under.
func (s repositoryScope) key(key string) string {
	if s == "" {
		return key
	}
	return string(s) + "/" + key
}

// filename returns the file name the scope caches an artifact under.
func (s repositoryScope) filename(filename string) string {
	if s == "" {
		return filename
	}
	return string(s) + "/" + filename
}

// sharesVersions reports whether publish times may be read from and written
// to the versions rows, which are keyed by PURL alone. They are the default
// upstream's: a named repository can publish the same name and version at
// another time, so it reads them from its own metadata every time.
func (s repositoryScope) sharesVersions() bool {
	return s == ""
}
