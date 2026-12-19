// Package redact removes credentials from URLs in diagnostics.
package redact

import (
	"net/url"
	"regexp"
)

var urlInText = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)

// URLsIn strips credentials from every URL embedded in text, such as the
// one net/http quotes in a failed request's error.
func URLsIn(text string) string {
	return urlInText.ReplaceAllStringFunc(text, URL)
}

// URL drops the userinfo, query and fragment, which is where registry
// tokens and signed-URL signatures live.
func URL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable URL)"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}
