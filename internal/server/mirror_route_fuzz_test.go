package server

import (
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
)

// FuzzMavenMirrorRouteAgrees fails when a mirror job and a client path pick
// different routes for the same artifact. Route keys reach at most the
// version; deeper keys match file names, which mirror jobs don't see.
func FuzzMavenMirrorRouteAgrees(f *testing.F) {
	f.Add("com.example", "foo", "1.0", "com.example.foo")
	f.Add("com.example", "foo", "1.0", "com")
	f.Add("org.example", "lib", "1", "org.example.lib")
	keep := func(s, extra string) string {
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune(extra, r) {
				return r
			}
			return -1
		}, s)
	}
	f.Fuzz(func(t *testing.T, group, artifact, version, key string) {
		group, artifact, version, key = keep(group, "."), keep(artifact, ".-_"), keep(version, ".-"), keep(key, ".")
		groupSegments := strings.FieldsFunc(group, func(r rune) bool { return r == '.' })
		dot := func(r rune) bool { return r == '.' }
		depth := len(groupSegments) + len(strings.FieldsFunc(artifact, dot)) + len(strings.FieldsFunc(version, dot))
		if len(groupSegments) == 0 || artifact == "" || version == "" || strings.Count(key, ".")+1 > depth {
			return
		}
		u := config.Default().Upstream
		u.MavenRepositories = map[string]string{"internal": "https://internal.example.com/maven"}
		u.MavenRoutes = map[string]string{key: "internal"}
		groupPath := strings.Join(groupSegments, "/")
		clientPath := groupPath + "/" + artifact + "/" + version + "/" + artifact + "-" + version + ".jar"
		mirrorTarget, mirrorOK := mavenRoute(u, strings.Join(groupSegments, ".")+":"+artifact, version)
		clientTarget, clientOK := handler.MavenRoute(u.MavenRoutes, clientPath)
		if mirrorOK != clientOK || mirrorTarget != clientTarget {
			t.Fatalf("route %q: mirror %s:%s -> %q %v, client /%s -> %q %v",
				key, group, artifact, mirrorTarget, mirrorOK, clientPath, clientTarget, clientOK)
		}
	})
}
