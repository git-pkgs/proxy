package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

func mask(value string) string {
	if value == "" {
		return ""
	}
	return "[redacted]"
}

// WriteRedacted writes a diagnostic copy without credentials.
func (c Config) WriteRedacted(w io.Writer) error {
	// PostgreSQL accepts keyword/value connection strings as well as URLs.
	c.Database.URL = mask(c.Database.URL)
	c.Hosted.Token = mask(c.Hosted.Token)
	c.Projects.Token = mask(c.Projects.Token)
	c.Scanning.SigningKey = mask(c.Scanning.SigningKey)
	c.Scanning.Scanners = slices.Clone(c.Scanning.Scanners)
	for i, s := range c.Scanning.Scanners {
		headers := maps.Clone(s.Headers)
		for name, value := range headers {
			headers[name] = mask(value)
		}
		c.Scanning.Scanners[i].Headers = headers
	}
	c.Upstream.Auth = maps.Clone(c.Upstream.Auth)
	for key, a := range c.Upstream.Auth {
		a.Username = mask(a.Username)
		a.Password = mask(a.Password)
		a.HeaderValue = mask(a.HeaderValue)
		a.Token = mask(a.Token)
		c.Upstream.Auth[key] = a
	}

	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	var fields map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(redactURLs(fields))
}

// Upstream URLs can occur as map keys as well as values.
func redactURLs(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		// Several auth scopes can differ only in their credentials or query.
		counts := make(map[string]int)
		for _, key := range slices.Sorted(maps.Keys(v)) {
			base := redactURL(key)
			name := base
			for {
				counts[base]++
				if counts[base] > 1 {
					name = fmt.Sprintf("%s [%d]", base, counts[base])
				}
				if _, used := out[name]; !used {
					break
				}
			}
			out[name] = redactURLs(v[key])
		}
		return out
	case []any:
		for i, item := range v {
			v[i] = redactURLs(item)
		}
	case string:
		return redactURL(v)
	}
	return value
}

var urlPrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

func redactURL(s string) string {
	if base, query, ok := strings.Cut(s, "?"); ok && strings.HasPrefix(strings.ToLower(base), "pkg:") {
		query, fragment, hasFragment := strings.Cut(query, "#")
		parts := strings.Split(query, "&")
		for i, part := range parts {
			key, raw, found := strings.Cut(part, "=")
			if !found {
				continue
			}
			value, err := url.PathUnescape(raw)
			if err != nil {
				parts[i] = key + "=[redacted]"
			} else if urlPrefix.MatchString(value) && strings.ContainsAny(value, "@?#") {
				parts[i] = key + "=" + url.QueryEscape(authScopeName(value))
			}
		}
		out := base + "?" + strings.Join(parts, "&")
		if hasFragment {
			out += "#" + fragment
		}
		return out
	}
	if strings.ContainsAny(s, "@?#") && urlPrefix.MatchString(s) {
		return authScopeName(s)
	}
	return s
}
