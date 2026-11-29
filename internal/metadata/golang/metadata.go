// Package golang holds the Go module proxy metadata transformations the
// proxy applies, with their inputs passed explicitly so the package builds
// without the proxy's handler, storage or database.
package golang

import (
	"encoding/json"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// Info is the JSON a module proxy serves for a version's .info and for
// @latest. Time is the commit time of the revision the version points at,
// not when the version was tagged or first fetched.
type Info struct {
	Version string    `json:"Version"`
	Time    time.Time `json:"Time"`
}

// ParseInfo reads a .info or @latest document.
func ParseInfo(body []byte) (Info, error) {
	var info Info
	err := json.Unmarshal(body, &info)
	return info, err
}

// ListVersions returns the versions of an @v/list document, one a line, in
// its order.
func ListVersions(list []byte) []string {
	var versions []string
	for line := range strings.SplitSeq(string(list), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			versions = append(versions, v)
		}
	}
	return versions
}

// FormatList returns versions as an @v/list document. It is empty when
// there are none.
func FormatList(versions []string) []byte {
	if len(versions) == 0 {
		return nil
	}
	return []byte(strings.Join(versions, "\n") + "\n")
}

// Newest returns the highest release in versions, or the highest
// pre-release when there is no release, which is how the go command picks
// from a list. Entries that aren't semantic versions are skipped.
func Newest(versions []string) string {
	var release, prerelease string
	for _, v := range versions {
		if !semver.IsValid(v) {
			continue
		}
		if semver.Prerelease(v) == "" {
			if release == "" || semver.Compare(v, release) > 0 {
				release = v
			}
		} else if prerelease == "" || semver.Compare(v, prerelease) > 0 {
			prerelease = v
		}
	}
	if release != "" {
		return release
	}
	return prerelease
}
