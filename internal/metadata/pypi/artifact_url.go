package pypi

import (
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

// minDownloadParts is the fewest path segments a download path has: PyPI.org's
// packages/{hash_prefix}/{hash}/{filename} and the {name}/{version}/{filename}
// of an Artifactory repository both have at least this many.
const minDownloadParts = 3

// hrefRe matches a double-quoted href attribute and captures its value.
var hrefRe = regexp.MustCompile(`href="([^"]*)"`)

// ValidDownloadPath reports whether p, a download path below the download
// base, is one the proxy serves: at least minDownloadParts segments, none
// empty, "." or "..", and no backslash or control character. The rewrite and
// the download route both apply it.
func ValidDownloadPath(p string) bool {
	if strings.ContainsAny(p, "\\") || strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return false
	}
	parts := strings.Split(p, "/")
	if len(parts) < minDownloadParts {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// DownloadURL returns the upstream URL for a download path, and true, only
// when it lies below the download base on the same origin. It is the check the
// download route makes before it fetches anything.
func DownloadURL(base, p string) (string, bool) {
	if !ValidDownloadPath(p) {
		return "", false
	}
	b, err := url.Parse(base)
	if err != nil || b.Host == "" {
		return "", false
	}
	full := strings.TrimRight(base, "/") + "/" + p
	u, err := url.Parse(full)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		!strings.EqualFold(u.Scheme, b.Scheme) || !strings.EqualFold(u.Host, b.Host) ||
		!strings.HasPrefix(u.Path, strings.TrimRight(b.Path, "/")+"/") {
		return "", false
	}
	return full, true
}

// ArtifactPath resolves a link from a simple page or JSON document to the path
// below the download base that the proxy serves, and the link's escaped
// fragment, which carries the hash pip checks.
//
// A relative link resolves against Options.PageURL, the URL of the document it
// came from. The result must be on the download base's origin, below its path,
// and pass ValidDownloadPath. Anything else is not ok, including a link with a
// query or user info, an encoded slash or backslash, and a path that climbs out
// of the base: the caller leaves such a link as it is, and the proxy never
// serves it.
func (o Options) ArtifactPath(ref string) (path, fragment string, ok bool) {
	base, err := url.Parse(o.DownloadURL)
	if err != nil || base.Host == "" {
		return "", "", false
	}
	u, err := url.Parse(ref)
	if err != nil {
		return "", "", false
	}
	if o.PageURL != "" {
		page, err := url.Parse(o.PageURL)
		if err != nil {
			return "", "", false
		}
		u = page.ResolveReference(u)
	}
	if !u.IsAbs() || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		!strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return "", "", false
	}
	if lower := strings.ToLower(u.EscapedPath()); strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return "", "", false
	}
	prefix := strings.TrimRight(base.Path, "/") + "/"
	if !strings.HasPrefix(u.Path, prefix) {
		return "", "", false
	}
	rel := u.Path[len(prefix):]
	if !ValidDownloadPath(rel) {
		return "", "", false
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/"), u.EscapedFragment(), true
}

// proxyArtifactURL is the proxy URL of a download path from ArtifactPath, with
// the fragment kept for pip's hash check.
func (o Options) proxyArtifactURL(path, fragment string) string {
	out := o.ProxyURL + "/pypi/packages/" + path
	if fragment != "" {
		out += "#" + fragment
	}
	return out
}

// rewriteResolvedHrefs points the links RewriteDownloadHrefs leaves, those
// relative to the page and those on the download base outside its /packages/
// directory, at the proxy. Links it can't resolve to a download path stay as
// they are. It does nothing without Options.PageURL, so a page rewritten as
// before is unchanged.
func rewriteResolvedHrefs(body []byte, o Options) []byte {
	if o.PageURL == "" {
		return body
	}
	proxyPrefix := o.ProxyURL + "/"
	return hrefRe.ReplaceAllFunc(body, func(match []byte) []byte {
		ref := html.UnescapeString(string(hrefRe.FindSubmatch(match)[1]))
		if strings.HasPrefix(ref, proxyPrefix) {
			return match
		}
		path, fragment, ok := o.ArtifactPath(ref)
		if !ok {
			return match
		}
		return []byte(`href="` + html.EscapeString(o.proxyArtifactURL(path, fragment)) + `"`)
	})
}
