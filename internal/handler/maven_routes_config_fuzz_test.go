package handler

import (
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/config"
)

// FuzzMavenRoutesValidationHidesNoRoute builds a configuration from a
// repository name and a route key, and fails when it validates although
// /maven/{name}/{rest} would be routed to the route's repository without
// the repository in front: the name hides the route.
func FuzzMavenRoutesValidationHidesNoRoute(f *testing.F) {
	f.Add("com..example", "com.example", "foo/1.0/foo-1.0.jar")
	f.Add("acme", "acme.tools", "tools/x/1/x-1.jar")
	f.Add("com.example.app", "com.example", "x/1/x-1.jar")
	keep := func(s, extra string) string {
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune(extra, r) {
				return r
			}
			return -1
		}, s)
	}
	f.Fuzz(func(t *testing.T, name, key, rest string) {
		name, key, rest = keep(name, "._-"), keep(key, "._-"), keep(rest, "._-/")
		cfg := config.Default()
		cfg.Upstream.MavenRepositories = map[string]string{"internal": "https://internal.example.com/maven", name: "https://other.example.com/maven"}
		cfg.Upstream.MavenRoutes = map[string]string{key: "internal"}
		if name == "internal" || cfg.Validate() != nil {
			return
		}
		if target, ok := MavenRoute(cfg.Upstream.MavenRoutes, name+"/"+rest); ok && target == "internal" {
			t.Fatalf("repository %q validates beside route %q but hides /maven/%s/%s", name, key, name, rest)
		}
	})
}
