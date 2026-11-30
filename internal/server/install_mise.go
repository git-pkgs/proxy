package server

import (
	"html"
	"html/template"
	"net/url"
	"sort"
	"strings"
)

// miseRegistryConfig describes the mise settings that send its downloads
// through the configured generic upstreams. It goes by the URL an upstream
// points at, since the name is the operator's choice. ok is false without
// generic upstreams.
func miseRegistryConfig(baseURL string, generic map[string]string) (reg RegistryConfig, ok bool) {
	if len(generic) == 0 {
		return RegistryConfig{}, false
	}
	names := make([]string, 0, len(generic))
	for name := range generic {
		names = append(names, name)
	}
	sort.Strings(names)

	// Two names for one URL would give one TOML key twice, which mise
	// refuses to load; the first name in order gets it.
	seen := make(map[string]bool, len(names))
	var settings, replacements []string
	for _, name := range names {
		upstream := strings.TrimRight(generic[name], "/")
		if seen[upstream] {
			continue
		}
		seen[upstream] = true
		proxied := baseURL + "/generic/" + url.PathEscape(name)
		switch upstream {
		case "https://nodejs.org":
			settings = append(settings, tomlPair("node.mirror_url", proxied+"/dist/", false))
		case "https://dl.google.com/go":
			settings = append(settings, tomlPair("go.download_mirror", proxied, false))
		case "https://github.com":
			replacements = append(replacements, tomlPair(
				`regex:^https://github\.com/([^/]+)/([^/]+)/releases/download/(.+)`,
				proxied+"/$1/$2/releases/download/$3", true))
		case "https://api.github.com":
			replacements = append(replacements, tomlPair(`regex:^https://api\.github\.com/(.*)`, proxied+"/$1", true))
		default:
			replacements = append(replacements, tomlPair(upstream+"/", proxied+"/", true))
		}
	}

	var snippet []string
	if len(settings) > 0 {
		snippet = append(snippet, "[settings]\n"+strings.Join(settings, "\n"))
	}
	if len(replacements) > 0 {
		snippet = append(snippet, "[settings.url_replacements]\n"+strings.Join(replacements, "\n"))
	}

	return RegistryConfig{
		ID:       "generic",
		Name:     "mise",
		Language: "Dev tools",
		Endpoint: "/generic/",
		Instructions: template.HTML(`<p class="config-note">Send mise's downloads through the proxy (mise 2025.9.3 or later):</p>
<pre><code># In ~/.config/mise/config.toml
` + html.EscapeString(strings.Join(snippet, "\n\n")) + `
</code></pre>
<p class="config-note">Commit a <code>mise.lock</code> and install with <code>mise install --locked</code> so pinned installs need no API call.</p>`),
	}, true
}

// tomlPair is a TOML key/value line with a basic-string value, and a quoted
// key when quoteKey is set.
func tomlPair(key, value string, quoteKey bool) string {
	if quoteKey {
		key = tomlString(key)
	}
	return key + " = " + tomlString(value)
}

func tomlString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
