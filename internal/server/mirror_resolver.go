package server

import (
	"strings"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/registries/fetch"
)

// newMirrorResolver builds the resolver proxy mirror and mirror jobs find
// download URLs with, using the configured upstreams. Handlers serving
// clients don't use it; they take the URLs from upstream metadata.
func newMirrorResolver(u config.UpstreamConfig) *fetch.Resolver {
	return fetch.NewResolver(fetch.WithBaseURLs(map[string]string{
		"npm":    u.NPM,
		"cargo":  u.CargoDownload,
		"gem":    u.Gem,
		"golang": u.Go,
		"hex":    u.Hex,
		"pub":    u.Pub,
		"maven":  u.Maven,
		"nuget":  u.NuGet,
	}))
}

// configureMirrorResolvers points proxy's resolver at the configured
// upstreams, npm packages in upstream.npm_routes at their route and Maven
// groups in upstream.maven_routes at their repository, so a public package
// can't stand in for a routed one.
func configureMirrorResolvers(proxy *handler.Proxy, u config.UpstreamConfig) {
	proxy.Resolver = newMirrorResolver(u)
	if len(u.NPMRoutes) == 0 && len(u.MavenRoutes) == 0 {
		return
	}
	routed := make(map[string]*handler.ArtifactRoute, len(u.NPMRoutes))
	for _, routeURL := range u.NPMRoutes {
		routeUpstream := u
		routeUpstream.NPM = routeURL
		routed[routeURL] = &handler.ArtifactRoute{
			Resolver:       newMirrorResolver(routeUpstream),
			FilenamePrefix: handler.RoutedFilenamePrefix(routeURL),
		}
	}
	// A denied group, which is no repository, gets a route without a resolver.
	repositories := map[string]*handler.ArtifactRoute{}
	for _, name := range u.MavenRoutes {
		if repositoryURL, ok := u.MavenRepositories[name]; ok {
			routeUpstream := u
			routeUpstream.Maven = strings.TrimSuffix(repositoryURL, "/")
			repositories[name] = &handler.ArtifactRoute{
				Resolver:       newMirrorResolver(routeUpstream),
				FilenamePrefix: handler.MavenRepositoryPrefix(name, repositoryURL),
			}
		}
	}
	proxy.RouteFor = func(ecosystem, name, version string) *handler.ArtifactRoute {
		switch ecosystem {
		case "npm":
			if routeURL, ok := handler.RoutedPackageURL(u.NPMRoutes, name); ok {
				return routed[routeURL]
			}
		case "maven":
			if target, ok := mavenRoute(u, name, version); ok {
				if route, found := repositories[target]; found {
					return route
				}
				return &handler.ArtifactRoute{}
			}
		}
		return nil
	}
}

// mavenRoute returns the upstream.maven_routes target of a group:artifact
// package, or of one version of it, matched as a client's path to it is:
// "org.other:x", "../../com/example/y" is org/other/x/../../com/example/y,
// denied like that path. A second ':' is denied: the client would fetch
// group/artifact and drop the rest, "com:example:x" as com/example.
func mavenRoute(u config.UpstreamConfig, name, version string) (string, bool) {
	if len(u.MavenRoutes) > 0 && strings.Count(name, ":") > 1 {
		return "deny", true
	}
	p := strings.Replace(name, ":", "/", 1)
	if version != "" {
		p += "/" + version
	}
	return handler.MavenRoute(u.MavenRoutes, p)
}
