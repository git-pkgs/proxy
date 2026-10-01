// Package protocol mounts package registry handlers at the proxy's public paths.
package protocol

import (
	"net/http"
	"strings"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/go-chi/chi/v5"
)

type bindings struct {
	proxy   *handler.Proxy
	cfg     *config.Config
	baseURL string
	git     *handler.GitHandler
}

type registry struct {
	key, prefix string
	build       func(bindings) http.Handler
}

var registries = []registry{
	{"npm", "/npm", func(b bindings) http.Handler {
		return handler.NewNPMHandler(b.proxy, b.baseURL, b.cfg.Upstream.NPM).
			WithPackageRoutes(b.cfg.Upstream.NPMRoutes).Routes()
	}},
	{"cargo", "/cargo", func(b bindings) http.Handler {
		return handler.NewCargoHandler(
			b.proxy,
			b.baseURL,
			b.cfg.Upstream.Cargo,
			b.cfg.Upstream.CargoDownload,
		).Routes()
	}},
	{"gem", "/gem", func(b bindings) http.Handler {
		return handler.NewGemHandlerWithUpstream(b.proxy, b.baseURL, b.cfg.Upstream.Gem).Routes()
	}},
	{"golang", "/go", func(b bindings) http.Handler {
		goHandler := handler.NewGoHandlerWithUpstream(b.proxy, b.baseURL, b.cfg.Upstream.Go)
		goHandler.SetSumDBs(b.cfg.Upstream.GoSumDBs, b.cfg.Upstream.GoSumDBsOffline)
		goHandler.SetVulnDB(b.cfg.Upstream.GoVulnDB)
		return goHandler.Routes()
	}},
	{"hex", "/hex", func(b bindings) http.Handler {
		return handler.NewHexHandlerWithUpstreams(
			b.proxy,
			b.baseURL,
			b.cfg.Upstream.Hex,
			b.cfg.Upstream.HexAPI,
		).Routes()
	}},
	{"pub", "/pub", func(b bindings) http.Handler {
		return handler.NewPubHandlerWithUpstream(b.proxy, b.baseURL, b.cfg.Upstream.Pub).Routes()
	}},
	{"pypi", "/pypi", func(b bindings) http.Handler {
		return handler.NewPyPIHandlerWithUpstreams(
			b.proxy,
			b.baseURL,
			b.cfg.Upstream.PyPI,
			b.cfg.Upstream.PyPIDownload,
		).Routes()
	}},
	{"maven", "/maven", func(b bindings) http.Handler {
		return handler.NewMavenHandler(
			b.proxy,
			b.baseURL,
			b.cfg.Upstream.Maven,
			b.cfg.Upstream.GradlePluginPortal,
		).WithRepositories(b.cfg.Upstream.MavenRepositories).Routes()
	}},
	{"gradle", "/gradle", func(b bindings) http.Handler {
		return handler.NewGradleBuildCacheHandler(b.proxy).Routes()
	}},
	{"nuget", "/nuget", func(b bindings) http.Handler {
		return handler.NewNuGetHandlerWithUpstreams(
			b.proxy,
			b.baseURL,
			b.cfg.Upstream.NuGet,
			b.cfg.Upstream.NuGetSearch,
		).Routes()
	}},
	{"composer", "/composer", func(b bindings) http.Handler {
		return handler.NewComposerHandlerWithUpstreams(
			b.proxy,
			b.baseURL,
			b.cfg.Upstream.Composer,
			b.cfg.Upstream.ComposerRepository,
		).WithPackageRoutes(b.cfg.Upstream.ComposerRoutes).Routes()
	}},
	{"conan", "/conan", func(b bindings) http.Handler {
		return handler.NewConanHandlerWithUpstream(b.proxy, b.baseURL, b.cfg.Upstream.Conan).Routes()
	}},
	{"chef", "/chef", func(b bindings) http.Handler {
		return handler.NewChefHandler(b.proxy, b.baseURL, b.cfg.Upstream.Chef).Routes()
	}},
	{"conda", "/conda", func(b bindings) http.Handler {
		return handler.NewCondaHandlerWithUpstream(b.proxy, b.baseURL, b.cfg.Upstream.Conda).Routes()
	}},
	{"cran", "/cran", func(b bindings) http.Handler {
		return handler.NewCRANHandlerWithUpstream(b.proxy, b.baseURL, b.cfg.Upstream.CRAN).Routes()
	}},
	{"julia", "/julia", func(b bindings) http.Handler {
		return handler.NewJuliaHandlerWithUpstream(b.proxy, b.cfg.Upstream.Julia).Routes()
	}},
	{"swift", "/swift", func(b bindings) http.Handler {
		return handler.NewSwiftHandler(b.proxy, b.baseURL, b.cfg.Upstream.Swift).Routes()
	}},
	{"homebrew", "/homebrew", func(b bindings) http.Handler {
		return handler.NewHomebrewHandler(b.proxy, b.cfg.Upstream.HomebrewAPI).Routes()
	}},
	{"oci", "/v2", func(b bindings) http.Handler {
		return Container(b.proxy, b.cfg, b.baseURL).Routes()
	}},
	{"helm", "/helm", func(b bindings) http.Handler {
		return handler.NewHelmHandlerWithOCIRegistries(
			b.proxy, b.baseURL, b.cfg.Upstream.Helm, b.cfg.Upstream.OCIDefault, b.cfg.Upstream.OCI).Routes()
	}},
	{"alpine", "/apk", func(b bindings) http.Handler {
		return handler.NewAPKHandler(b.proxy, b.baseURL, b.cfg.Upstream.APK).
			WithSnapshots(b.cfg.ParseAPKSnapshots()).Routes()
	}},
	{"arch", "/arch", func(b bindings) http.Handler {
		return handler.NewArchHandler(b.proxy, b.baseURL, b.cfg.Upstream.Arch).Routes()
	}},
	{"freebsd", "/freebsd", func(b bindings) http.Handler {
		return handler.NewFreeBSDHandler(b.proxy, b.baseURL, b.cfg.Upstream.FreeBSD).Routes()
	}},
	{"terraform", "/terraform", func(b bindings) http.Handler {
		return handler.NewTerraformHandler(b.proxy, b.cfg.Upstream.Terraform).WithGit(b.git).Routes()
	}},
	{"deb", "/debian", func(b bindings) http.Handler {
		return handler.NewDebianHandler(
			b.proxy,
			b.baseURL,
			b.cfg.Upstream.Debian,
			b.cfg.Upstream.DebianRepositories,
		).Routes()
	}},
	{"rpm", "/rpm", func(b bindings) http.Handler {
		return handler.NewRPMHandlerWithUpstream(b.proxy, b.baseURL, b.cfg.Upstream.RPM).Routes()
	}},
}

// Mount installs registry routes, including their path checks and disabled responses.
func Mount(r chi.Router, proxy *handler.Proxy, cfg *config.Config, baseURL string, git *handler.GitHandler) {
	generic := handler.NewGenericHandler(proxy, cfg.Upstream.Generic, cfg.Upstream.GenericArtifacts).WithPaths(cfg.Upstream.GenericPaths)
	r.With(sandboxUpstreamContent, rejectDotSegments).Mount("/generic", http.StripPrefix("/generic", generic.Routes()))
	r = r.With(sandboxUpstreamContent, rejectQueryInPath, rejectDoubleEscapedPath, rejectDotSegments)
	b := bindings{proxy, cfg, baseURL, git}
	for _, reg := range registries {
		if cfg.EcosystemDisabled(reg.key) {
			r.Mount(reg.prefix, ecosystemTurnedOff(reg.key))
			continue
		}
		r.Mount(reg.prefix, http.StripPrefix(reg.prefix, reg.build(b)))
	}
	if git != nil {
		r.Mount("/git", http.StripPrefix("/git", git.Routes()))
	}
}

// URLPrefix is where MountURL serves the open /url/ cache.
const URLPrefix = "/url"

// MountURL serves the /url/ cache at URLPrefix. Like /generic/ it forwards
// the path as the client escaped it, so it gets /generic/'s path checks.
func MountURL(r chi.Router, h *handler.URLHandler) {
	r.With(sandboxUpstreamContent, rejectDotSegments).
		Mount(URLPrefix, http.StripPrefix(URLPrefix, h.Routes()))
}

// OSVPrefix is where MountOSV serves the OSV vulnerability API.
const OSVPrefix = "/osv/v1"

// MountOSV serves the OSV vulnerability API at OSVPrefix, with the path
// checks of the registry routes. It is not an ecosystem: it can't be turned
// off, and cooldown profiles and named repositories don't serve it again.
func MountOSV(r chi.Router, osv *handler.OSVHandler) {
	r.With(sandboxUpstreamContent, rejectQueryInPath, rejectDoubleEscapedPath, rejectDotSegments).
		Mount(OSVPrefix, http.StripPrefix(OSVPrefix, osv.Routes()))
}

// repositoryRegistries build the handlers a named repository of
// upstream.repositories serves, by ecosystem key. They cover
// config.RepositoryEcosystems.
var repositoryRegistries = map[string]func(proxy *handler.Proxy, baseURL, name string, repo config.RepositoryUpstreams) http.Handler{
	"cargo": func(proxy *handler.Proxy, baseURL, name string, repo config.RepositoryUpstreams) http.Handler {
		return handler.NewCargoHandler(proxy, baseURL, repo["cargo"], repo["cargo_download"]).
			ForRepository(name).Routes()
	},
	"pypi": func(proxy *handler.Proxy, baseURL, name string, repo config.RepositoryUpstreams) http.Handler {
		return handler.NewPyPIHandlerWithUpstreams(proxy, baseURL, repo["pypi"], repo["pypi_download"]).
			ForRepository(name).Routes()
	},
}

// MountRepository mounts repository name's ecosystems on r as Mount does;
// baseURL is where r is served, /repo/{name} included.
func MountRepository(r chi.Router, proxy *handler.Proxy, cfg *config.Config, name, baseURL string) {
	repo := cfg.Upstream.Repositories[name]
	r = r.With(sandboxUpstreamContent, rejectQueryInPath, rejectDoubleEscapedPath, rejectDotSegments)
	for _, reg := range registries {
		build, ok := repositoryRegistries[reg.key]
		if _, named := repo[reg.key]; !ok || !named {
			continue
		}
		if cfg.EcosystemDisabled(reg.key) {
			r.Mount(reg.prefix, ecosystemTurnedOff(reg.key))
			continue
		}
		r.Mount(reg.prefix, http.StripPrefix(reg.prefix, build(proxy, baseURL, name, repo)))
	}
}

// ecosystemTurnedOff answers every request with 404, so clients treat the
// ecosystem as absent rather than failing.
func ecosystemTurnedOff(key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, key+" is turned off on this proxy", http.StatusNotFound)
	})
}

// Container builds the configured OCI handler for serving and mirroring.
func Container(proxy *handler.Proxy, cfg *config.Config, baseURL string) *handler.ContainerHandler {
	containerHandler := handler.NewContainerHandlerWithRegistry(
		proxy,
		baseURL,
		cfg.Upstream.OCIDefault,
		cfg.Upstream.OCI,
	)
	containerHandler.SetMirroredRegistries(cfg.Upstream.OCIMirrors)
	handler.RegisterHomebrewArtifacts(containerHandler, cfg.Upstream.HomebrewArtifact)
	return containerHandler
}

// Ecosystem returns the existing traffic metric label for a package path.
func Ecosystem(path string) string {
	return routeEcosystem(packageRoute(path))
}

// packageRoute returns a package path below the prefixes that serve the
// package routes again: a cooldown profile's /cooldown/{profile}/, then a
// named repository's /repo/{name}/, which can follow it.
func packageRoute(path string) string {
	return cutNamedPrefix(cutNamedPrefix(path, "/cooldown/"), "/repo/")
}

// cutNamedPrefix removes prefix and the name segment after it from path.
func cutNamedPrefix(path, prefix string) string {
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return path
	}
	_, rest, _ = strings.Cut(rest, "/")
	return "/" + rest
}

// routeEcosystem is Ecosystem for a path packageRoute has cut.
func routeEcosystem(path string) string {
	segment, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if name, ok := metricNames[segment]; ok {
		return name
	}
	return "other"
}

var metricNames = func() map[string]string {
	names := map[string]string{"generic": "generic", "git": "git", "osv": "osv", "url": "url"}
	for _, reg := range registries {
		names[strings.TrimPrefix(reg.prefix, "/")] = reg.key
	}
	names["gem"] = "rubygems"
	names["composer"] = "packagist"
	names["debian"] = "debian"
	return names
}()
