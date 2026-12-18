// Package packageurl builds package URLs from ecosystem-native package names.
package packageurl

import (
	"net/url"
	"strings"

	"github.com/git-pkgs/purl"
)

// Make constructs a package URL from an ecosystem-native package name.
func Make(ecosystem, name, version string) *purl.PURL {
	return purl.MakePURL(ecosystem, name, version)
}

// MakeString constructs a package URL string. It returns an empty string when
// the package identity cannot be represented as a PURL.
func MakeString(ecosystem, name, version string) string {
	return purl.MakePURLString(ecosystem, name, version)
}

// PolicyPackageKey maps a canonical versionless PURL to its policy key.
// Go policies match module names case-insensitively for compatibility, and
// Swift policies match registry identities case-insensitively, as the
// registry compares them.
func PolicyPackageKey(packagePURL string) string {
	if strings.HasPrefix(packagePURL, "pkg:golang/") || strings.HasPrefix(packagePURL, "pkg:swift/") {
		return strings.ToLower(packagePURL)
	}
	return packagePURL
}

// WithVersionString returns a package PURL with its version replaced. It
// returns an empty string when packagePURL is invalid.
func WithVersionString(packagePURL, version string) string {
	pkg, err := purl.Parse(packagePURL)
	if err != nil {
		return ""
	}
	return pkg.WithVersion(version).String()
}

// MakeCacheStrings returns package and version PURLs suitable for artifact
// cache records. Swift registry identities keep their generic storage PURLs.
// Cache keys are independent of the configured upstream.
func MakeCacheStrings(ecosystem, name, version string) (packagePURL, versionPURL string) {
	if purl.NormalizeEcosystem(ecosystem) == "swift" {
		if identity, ok := swiftRegistryIdentity(name); ok {
			pkg := purl.New("generic", "swift-registry", identity, "", nil)
			return pkg.String(), pkg.WithVersion(version).String()
		}
	}
	if pkg := Make(ecosystem, name, ""); pkg != nil {
		return pkg.String(), pkg.WithVersion(version).String()
	}
	return "", ""
}

func swiftRegistryIdentity(name string) (string, bool) {
	scope, packageName, found := strings.Cut(name, "/")
	if !found {
		scope, packageName, found = strings.Cut(name, ".")
	}
	if !found || scope == "" || packageName == "" || strings.ContainsAny(packageName, "/.") {
		return "", false
	}
	return strings.ToLower(scope) + "." + strings.ToLower(packageName), true
}

// VersionFromPURL extracts the decoded version string from a PURL.
//
// PURL percent-encodes characters that are not safe in a path component, so a
// Debian version like "7.91+dfsg1-2ubuntu0.1" is stored as
// "pkg:deb/nmap@7.91%2Bdfsg1-2ubuntu0.1". The raw substring after "@" is
// therefore not the version: it must be percent-decoded before being displayed
// or used to build a URL, otherwise "%2B" leaks into the UI and round-tripping
// the value back into a PURL double-encodes it.
//
// e.g., "pkg:npm/lodash@4.17.21" -> "4.17.21"
func VersionFromPURL(p string) string {
	// Qualifiers ("?key=value") and subpath ("#path") follow the version.
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	idx := strings.LastIndex(p, "@")
	if idx < 0 {
		return ""
	}
	return DecodeComponent(p[idx+1:])
}

// DecodeComponent percent-decodes a single PURL path component, returning the
// input unchanged if it is not valid percent-encoding.
func DecodeComponent(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	decoded, err := url.PathUnescape(s)
	if err != nil {
		return s
	}
	return decoded
}
