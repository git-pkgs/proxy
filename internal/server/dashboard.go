package server

import (
	"html/template"
	"slices"
	"sort"
	"strings"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/database"
)

// DashboardData contains data for rendering the dashboard.
type DashboardData struct {
	Layout
	Stats           DashboardStats
	EnrichmentStats EnrichmentStatsView
	Cooldown        CooldownSummary
	Limits          CacheLimits
	// GitCache is nil without upstream.git. Its repositories are not
	// artifacts, so the other figures leave them out.
	GitCache        *GitCacheStats
	RecentPackages  []PackageInfo
	PopularPackages []PackageInfo
}

// DashboardStats contains cache statistics for the dashboard.
type DashboardStats struct {
	CachedArtifacts int64
	TotalSize       string
	TotalPackages   int64
	TotalVersions   int64
}

// EnrichmentStatsView contains enrichment statistics for display.
type EnrichmentStatsView struct {
	EnrichedPackages     int64
	VulnSyncedPackages   int64
	TotalVulnerabilities int64
	CriticalVulns        int64
	HighVulns            int64
	MediumVulns          int64
	LowVulns             int64
	HasVulns             bool
}

// PackageInfo contains information about a cached package.
type PackageInfo struct {
	Ecosystem       string
	Name            string
	Version         string
	Size            string
	Hits            int64
	CachedAt        string
	License         string
	LicenseCategory string
	VulnCount       int64
	LatestVersion   string
	IsOutdated      bool
}

// RegistryConfig contains configuration instructions for a package registry.
type RegistryConfig struct {
	ID           string
	Name         string
	Language     string
	Endpoint     string
	Instructions template.HTML
}

// PackageShowData contains data for rendering the package show page.
type PackageShowData struct {
	Layout
	Package         *database.Package
	Versions        []PackageVersion
	Vulnerabilities []database.Vulnerability
	LicenseCategory string
	// UsedBy lists the projects using each version, when the project
	// inventory is enabled.
	UsedBy []VersionUsage
	// Cooldown is nil with cooldown off.
	Cooldown *PackageCooldown
	// Tags lists a container image's tags, the most recently seen first.
	Tags []database.ImageTag
}

// VersionShowData contains data for rendering the version show page.
type VersionShowData struct {
	Layout
	Package         *database.Package
	Version         *database.Version
	Vulnerabilities []database.Vulnerability
	IsOutdated      bool
	LicenseCategory string
	// Artifacts are the version's files, the default upstream's first, then
	// each named repository's.
	Artifacts []ArtifactGroup
	// ImageTags names the tags whose cached image contains a container
	// image's blob.
	ImageTags []string
}

// ArtifactGroup is a version's files from one upstream: the default one, or
// a named repository of upstream.repositories, which records its files under
// the same version PURL.
type ArtifactGroup struct {
	// Repository is the named repository, "" for the default upstream.
	Repository string
	Artifacts  []VersionArtifact
	// Browsable is true when a cached file can be opened as an archive.
	Browsable bool
	// Deletable is true when a stored file was fetched from the upstream
	// rather than pushed.
	Deletable bool
}

// VersionArtifact is a cached file and the name its upstream serves it
// under, without a named repository's prefix.
type VersionArtifact struct {
	database.Artifact
	UpstreamFilename string
}

// SearchPageData contains data for rendering the search results page.
type SearchPageData struct {
	Layout
	Query      string
	Ecosystem  string
	Results    []SearchResultItem
	Count      int
	Page       int
	PerPage    int
	TotalPages int
}

// SearchResultItem represents a single search result for display.
type SearchResultItem struct {
	Ecosystem       string
	Name            string
	LatestVersion   string
	License         string
	LicenseCategory string
	Hits            int64
	Size            int64
	SizeFormatted   string
	CachedAt        string
	VulnCount       int64
}

// PackagesListPageData contains data for rendering the packages list page.
type PackagesListPageData struct {
	Layout
	Ecosystem        string
	SortBy           string
	Results          []SearchResultItem
	Count            int
	TotalPackages    int64
	EcosystemFilters []EcosystemFilter
	Page             int
	PerPage          int
	TotalPages       int
}

// EcosystemFilter represents an ecosystem filter pill with a package count.
type EcosystemFilter struct {
	Ecosystem string
	Count     int64
}

func supportedEcosystems() []string {
	// this list should be kept sorted in lexicographic order so
	// that the ecosystem filter pills in the UI will be in the
	// expected order
	return []string{
		"alpine",
		"arch",
		"cargo",
		"chef",
		"composer",
		"conan",
		"conda",
		"cran",
		"deb",
		"freebsd",
		"gem",
		"golang",
		"hex",
		"julia",
		"maven",
		"npm",
		"nuget",
		"oci",
		"pub",
		"pypi",
		"rpm",
		"swift",
		"terraform",
	}
}

func ecosystemBadgeLabel(ecosystem string) string {
	switch ecosystem {
	case "oci":
		return "container"
	case "deb":
		return "debian"
	default:
		return ecosystem
	}
}

func ecosystemColorClasses(ecosystem string) string {
	switch ecosystem {
	case "npm", "maven":
		return "bg-red-100 text-red-700 dark:bg-red-900/50 dark:text-red-300"
	case "cargo":
		return "bg-orange-100 text-orange-700 dark:bg-orange-900/50 dark:text-orange-300"
	case "gem":
		return "bg-pink-100 text-pink-700 dark:bg-pink-900/50 dark:text-pink-300"
	case "go", "golang":
		return "bg-cyan-100 text-cyan-700 dark:bg-cyan-900/50 dark:text-cyan-300"
	case "hex":
		return "bg-purple-100 text-purple-700 dark:bg-purple-900/50 dark:text-purple-300"
	case "pub":
		return "bg-blue-100 text-blue-700 dark:bg-blue-900/50 dark:text-blue-300"
	case "pypi":
		return "bg-yellow-100 text-yellow-700 dark:bg-yellow-900/50 dark:text-yellow-300"
	case "nuget":
		return "bg-indigo-100 text-indigo-700 dark:bg-indigo-900/50 dark:text-indigo-300"
	case "composer":
		return "bg-violet-100 text-violet-700 dark:bg-violet-900/50 dark:text-violet-300"
	case "conan":
		return "bg-teal-100 text-teal-700 dark:bg-teal-900/50 dark:text-teal-300"
	case "chef":
		return "bg-rose-100 text-rose-700 dark:bg-rose-900/50 dark:text-rose-300"
	case "conda":
		return "bg-green-100 text-green-700 dark:bg-green-900/50 dark:text-green-300"
	case "cran":
		return "bg-slate-100 text-slate-700 dark:bg-slate-800 dark:text-slate-300"
	case "julia":
		return "bg-emerald-100 text-emerald-700 dark:bg-emerald-900/50 dark:text-emerald-300"
	case "swift":
		return "bg-orange-100 text-orange-700 dark:bg-orange-900/50 dark:text-orange-300"
	case "oci":
		return "bg-sky-100 text-sky-700 dark:bg-sky-900/50 dark:text-sky-300"
	case "deb":
		return "bg-red-100 text-red-800 dark:bg-red-900/50 dark:text-red-300"
	case "rpm":
		return "bg-amber-100 text-amber-800 dark:bg-amber-900/50 dark:text-amber-300"
	case "alpine":
		return "bg-lime-100 text-lime-800 dark:bg-lime-900/50 dark:text-lime-300"
	case "arch":
		return "bg-blue-100 text-blue-800 dark:bg-blue-900/50 dark:text-blue-300"
	case "freebsd":
		return "bg-red-200 text-red-900 dark:bg-red-950/60 dark:text-red-200"
	case "terraform":
		return "bg-violet-200 text-violet-900 dark:bg-violet-950/60 dark:text-violet-200"
	default:
		return "bg-gray-100 text-gray-700 dark:bg-gray-800 dark:text-gray-300"
	}
}

func ecosystemBadgeClasses(ecosystem string) string {
	return "inline-flex items-center px-2 py-0.5 rounded text-xs font-medium " + ecosystemColorClasses(ecosystem)
}

func ecosystemPillClasses(ecosystem string) string {
	return "inline-flex items-center gap-1.5 px-3 py-1.5 rounded-full text-xs font-medium hover:opacity-90 " + ecosystemColorClasses(ecosystem)
}

func buildEcosystemFilters(counts map[string]int64) []EcosystemFilter {
	var filters []EcosystemFilter
	seen := make(map[string]bool, len(counts))

	for _, eco := range supportedEcosystems() {
		count := counts[eco]
		if count > 0 {
			filters = append(filters, EcosystemFilter{Ecosystem: eco, Count: count})
			seen[eco] = true
		}
	}

	var extra []string
	for eco, count := range counts {
		if count > 0 && !seen[eco] {
			extra = append(extra, eco)
		}
	}
	sort.Strings(extra)

	for _, eco := range extra {
		filters = append(filters, EcosystemFilter{Ecosystem: eco, Count: counts[eco]})
	}

	return filters
}

// installRegistries is getRegistryConfigs without the ecosystems
// disabled_ecosystems turns off, and with mise when upstream.generic
// configures upstreams for it.
func installRegistries(cfg *config.Config) []RegistryConfig {
	regs := slices.DeleteFunc(getRegistryConfigs(cfg.BaseURL), func(r RegistryConfig) bool {
		return cfg.EcosystemDisabled(r.ID)
	})
	if mise, ok := miseRegistryConfig(cfg.BaseURL, cfg.Upstream.Generic); ok {
		regs = append(regs, mise)
	}
	return regs
}

func getRegistryConfigs(baseURL string) []RegistryConfig {
	swiftInsecureFlag := ""
	if strings.HasPrefix(strings.ToLower(baseURL), "http://") {
		swiftInsecureFlag = "--allow-insecure-http "
	}
	dockerHost := strings.TrimPrefix(strings.TrimPrefix(baseURL, "https://"), "http://")

	return []RegistryConfig{
		{
			ID:       "npm",
			Name:     "npm",
			Language: "JavaScript",
			Endpoint: "/npm/",
			Instructions: template.HTML(`<p class="config-note">Configure npm to use the proxy:</p>
<pre><code># In ~/.npmrc or project .npmrc
registry=` + baseURL + `/npm/

# Or via environment variable
npm_config_registry=` + baseURL + `/npm/ npm install</code></pre>`),
		},
		{
			ID:       "cargo",
			Name:     "Cargo",
			Language: "Rust",
			Endpoint: "/cargo/",
			Instructions: template.HTML(`<p class="config-note">Configure Cargo to use the proxy (sparse index protocol):</p>
<pre><code># In ~/.cargo/config.toml or project .cargo/config.toml
[source.crates-io]
replace-with = "proxy"

[source.proxy]
registry = "sparse+` + baseURL + `/cargo/"</code></pre>`),
		},
		{
			ID:       "gem",
			Name:     "RubyGems",
			Language: "Ruby",
			Endpoint: "/gem/",
			Instructions: template.HTML(`<p class="config-note">Configure Bundler/RubyGems to use the proxy:</p>
<pre><code># In Gemfile
source "` + baseURL + `/gem"

# Or configure globally
gem sources --add ` + baseURL + `/gem/
bundle config mirror.https://rubygems.org ` + baseURL + `/gem</code></pre>`),
		},
		{
			ID:       "go",
			Name:     "Go Modules",
			Language: "Go",
			Endpoint: "/go/",
			Instructions: template.HTML(`<p class="config-note">Set the GOPROXY environment variable:</p>
<pre><code>export GOPROXY=` + baseURL + `/go,direct

# Add to your shell profile for persistence</code></pre>`),
		},
		{
			ID:       "hex",
			Name:     "Hex",
			Language: "Elixir",
			Endpoint: "/hex/",
			Instructions: template.HTML(`<p class="config-note">Configure Hex to use the proxy:</p>
<pre><code>mix hex.config mirror_url ` + baseURL + `/hex

# Or via environment variable
export HEX_MIRROR=` + baseURL + `/hex</code></pre>
<p class="config-note">When the proxy applies a cooldown, also set <code>HEX_UNSAFE_REGISTRY=1</code> to disable registry signature verification. Origin verification can stay enabled.</p>`),
		},
		{
			ID:       "pub",
			Name:     "pub.dev",
			Language: "Dart/Flutter",
			Endpoint: "/pub/",
			Instructions: template.HTML(`<p class="config-note">Set the PUB_HOSTED_URL environment variable:</p>
<pre><code>export PUB_HOSTED_URL=` + baseURL + `/pub</code></pre>`),
		},
		{
			ID:       "pypi",
			Name:     "PyPI",
			Language: "Python",
			Endpoint: "/pypi/",
			Instructions: template.HTML(`<p class="config-note">Configure pip to use the proxy:</p>
<pre><code># Via command line
pip install --index-url ` + baseURL + `/pypi/simple/ package_name

# In ~/.pip/pip.conf
[global]
index-url = ` + baseURL + `/pypi/simple/</code></pre>`),
		},
		{
			ID:       "maven",
			Name:     "Maven",
			Language: "Java",
			Endpoint: "/maven/",
			Instructions: template.HTML(`<p class="config-note">Configure Maven to use the proxy:</p>
<pre><code>&lt;!-- In ~/.m2/settings.xml --&gt;
&lt;settings&gt;
  &lt;mirrors&gt;
    &lt;mirror&gt;
      &lt;id&gt;proxy&lt;/id&gt;
      &lt;mirrorOf&gt;central&lt;/mirrorOf&gt;
      &lt;url&gt;` + baseURL + `/maven/&lt;/url&gt;
    &lt;/mirror&gt;
  &lt;/mirrors&gt;
&lt;/settings&gt;</code></pre>`),
		},
		{
			ID:       "gradle",
			Name:     "Gradle Build Cache",
			Language: "Java/Kotlin",
			Endpoint: "/gradle/",
			Instructions: template.HTML(`<p class="config-note">Configure Gradle to use the proxy for HttpBuildCache:</p>
<pre><code>// In settings.gradle.kts
buildCache {
  remote&lt;HttpBuildCache&gt; {
    url = uri("` + baseURL + `/gradle/")
  }
}</code></pre>
<p class="config-note">Enable build caching with <code>org.gradle.caching=true</code> in <code>gradle.properties</code>, or pass <code>--build-cache</code> when running Gradle. The local cache stays enabled and remote uploads are disabled by default.</p>
<p class="config-note">To upload from CI, set <code>gradle.build_cache.read_only: false</code> on the proxy and add <code>isPush = System.getenv("CI") != null</code> inside the client's <code>remote&lt;HttpBuildCache&gt;</code> block.</p>`),
		},
		{
			ID:       "nuget",
			Name:     "NuGet",
			Language: ".NET",
			Endpoint: "/nuget/",
			Instructions: template.HTML(`<p class="config-note">Configure NuGet to use the proxy:</p>
<pre><code>&lt;!-- In nuget.config --&gt;
&lt;configuration&gt;
  &lt;packageSources&gt;
    &lt;clear /&gt;
    &lt;add key="proxy" value="` + baseURL + `/nuget/v3/index.json" /&gt;
  &lt;/packageSources&gt;
&lt;/configuration&gt;

# Or via CLI
dotnet nuget add source ` + baseURL + `/nuget/v3/index.json -n proxy</code></pre>`),
		},
		{
			ID:       "composer",
			Name:     "Composer",
			Language: "PHP",
			Endpoint: "/composer/",
			Instructions: template.HTML(`<p class="config-note">Configure Composer to use the proxy:</p>
<pre><code>// In composer.json
{
    "repositories": [
        {
            "type": "composer",
            "url": "` + baseURL + `/composer"
        }
    ]
}

# Or globally
composer config -g repositories.proxy composer ` + baseURL + `/composer</code></pre>`),
		},
		{
			ID:       "conan",
			Name:     "Conan",
			Language: "C/C++",
			Endpoint: "/conan/",
			Instructions: template.HTML(`<p class="config-note">Configure Conan to use the proxy:</p>
<pre><code>conan remote add proxy ` + baseURL + `/conan
conan remote disable conancenter</code></pre>`),
		},
		{
			ID:       "chef",
			Name:     "Chef Supermarket",
			Language: "Chef",
			Endpoint: "/chef/",
			Instructions: template.HTML(`<p class="config-note">Point Berkshelf at the proxy in your <code>Berksfile</code>:</p>
<pre><code>source "` + baseURL + `/chef"</code></pre>
<p class="config-note">Or in a Policyfile:</p>
<pre><code>default_source :supermarket, "` + baseURL + `/chef"</code></pre>`),
		},
		{
			ID:       "conda",
			Name:     "Conda",
			Language: "Python/R",
			Endpoint: "/conda/",
			Instructions: template.HTML(`<p class="config-note">Configure Conda to use the proxy:</p>
<pre><code># In ~/.condarc
channels:
  - ` + baseURL + `/conda/main
  - ` + baseURL + `/conda/conda-forge
default_channels:
  - ` + baseURL + `/conda/main

# Or via command
conda config --add channels ` + baseURL + `/conda/main
conda config --add default_channels ` + baseURL + `/conda/main</code></pre>
<p class="config-note"><code>default_channels</code> also routes requests for <code>defaults</code> through the proxy, including <code>-c defaults</code> and <code>environment.yml</code> files that name it.</p>`),
		},
		{
			ID:       "cran",
			Name:     "CRAN",
			Language: "R",
			Endpoint: "/cran/",
			Instructions: template.HTML(`<p class="config-note">Configure R to use the proxy:</p>
<pre><code># In R session
options(repos = c(CRAN = "` + baseURL + `/cran"))

# In ~/.Rprofile for persistence
local({
  r &lt;- getOption("repos")
  r["CRAN"] &lt;- "` + baseURL + `/cran"
  options(repos = r)
})</code></pre>`),
		},
		{
			ID:       "julia",
			Name:     "Julia",
			Language: "Julia",
			Endpoint: "/julia/",
			Instructions: template.HTML(`<p class="config-note">Set the Pkg server before starting Julia:</p>
<pre><code>export JULIA_PKG_SERVER=` + baseURL + `/julia</code></pre>
<p class="config-note">Or inside a running session:</p>
<pre><code>ENV["JULIA_PKG_SERVER"] = "` + baseURL + `/julia"
using Pkg; Pkg.update()</code></pre>`),
		},
		{
			ID:       "swift",
			Name:     "Swift Package Registry",
			Language: "Swift",
			Endpoint: "/swift/",
			Instructions: template.HTML(`<p class="config-note">Configure SwiftPM to use the proxy for this project:</p>
<pre><code>swift package-registry set ` + swiftInsecureFlag + baseURL + `/swift</code></pre>
<p class="config-note">Use scoped package identifiers in Package.swift, for example <code>apple.swift-argument-parser</code>.</p>`),
		},
		{
			ID:       "oci",
			Name:     "Container Registry",
			Language: "Docker/OCI",
			Endpoint: "/v2/",
			Instructions: template.HTML(`<p class="config-note">Configure Docker to use the proxy as a mirror:</p>
<pre><code># In /etc/docker/daemon.json
{
  "registry-mirrors": ["` + baseURL + `"]
}

# Then restart Docker
sudo systemctl restart docker

# Or pull directly
docker pull ` + dockerHost + `/library/nginx:latest</code></pre>`),
		},
		{
			ID:       "deb",
			Name:     "Debian/APT",
			Language: "Debian/Ubuntu",
			Endpoint: "/debian/",
			Instructions: template.HTML(`<p class="config-note">Configure APT to use the proxy:</p>
<pre><code># In /etc/apt/sources.list or /etc/apt/sources.list.d/proxy.list
deb ` + baseURL + `/debian stable main contrib

# Replace your existing sources.list entries with the proxy URL
# Then run:
sudo apt update</code></pre>`),
		},
		rpmRegistryConfig(baseURL),
		{
			ID:       "apk",
			Name:     "Alpine APK",
			Language: "Alpine Linux",
			Endpoint: "/apk/",
			Instructions: template.HTML(`<p class="config-note">Configure apk to use the proxy:</p>
<pre><code># In /etc/apk/repositories
` + baseURL + `/apk/alpine/v3.22/main
` + baseURL + `/apk/alpine/v3.22/community

# Then run:
apk update</code></pre>`),
		},
		{
			ID:       "arch",
			Name:     "Arch Linux pacman",
			Language: "Arch Linux",
			Endpoint: "/arch/",
			Instructions: template.HTML(`<p class="config-note">Configure pacman to use the proxy:</p>
<pre><code># In /etc/pacman.d/mirrorlist, above any other Server line
Server = ` + baseURL + `/arch/archlinux/$repo/os/$arch

# Then run:
pacman -Syu</code></pre>`),
		},
		freebsdRegistryConfig(baseURL),
		terraformRegistryConfig(baseURL),
	}
}

func rpmRegistryConfig(baseURL string) RegistryConfig {
	return RegistryConfig{
		ID:       "rpm",
		Name:     "RPM/Yum",
		Language: "Fedora",
		Endpoint: "/rpm/",
		Instructions: template.HTML(`<p class="config-note">In the <code>[fedora]</code> section of your existing repository file under <code>/etc/yum.repos.d/</code>, replace the <code>metalink</code> or <code>mirrorlist</code> entry with:</p>
<pre><code>baseurl=` + baseURL + `/rpm/releases/$releasever/Everything/$basearch/os/</code></pre>
<p class="config-note">In the <code>[updates]</code> section of <code>fedora-updates.repo</code>, replace its <code>metalink</code> or <code>mirrorlist</code> entry with:</p>
<pre><code>baseurl=` + baseURL + `/rpm/updates/$releasever/Everything/$basearch/</code></pre>
<p class="config-note">Keep the existing <code>gpgkey</code> and signature settings, including <code>gpgcheck=1</code>. The proxy serves RPM packages unchanged.</p>
<pre><code># Then run:
sudo dnf clean all
sudo dnf update</code></pre>`),
	}
}

// freebsdRegistryConfig describes the FreeBSD pkg endpoint for the dashboard.
func freebsdRegistryConfig(baseURL string) RegistryConfig {
	return RegistryConfig{
		ID:       "freebsd",
		Name:     "FreeBSD pkg",
		Language: "FreeBSD",
		Endpoint: "/freebsd/",
		Instructions: template.HTML(`<p class="config-note">Configure pkg to use the proxy. On FreeBSD 15, do the same for FreeBSD-ports-kmods and FreeBSD-base, keeping their paths; FreeBSD 14 calls the ports repository FreeBSD.</p>
<pre><code># /usr/local/etc/pkg/repos/FreeBSD.conf
FreeBSD-ports: {
  url: "` + baseURL + `/freebsd/freebsd/${ABI}/quarterly",
  mirror_type: "none"
}

# Then run:
pkg update</code></pre>`),
	}
}

// terraformRegistryConfig describes the provider network mirror for the
// dashboard.
func terraformRegistryConfig(baseURL string) RegistryConfig {
	return RegistryConfig{
		ID:       "terraform",
		Name:     "Terraform/OpenTofu providers",
		Language: "Terraform",
		Endpoint: "/terraform/providers/",
		Instructions: template.HTML(`<p class="config-note">Add a network mirror to the CLI configuration (<code>~/.terraformrc</code>, or <code>~/.tofurc</code> for OpenTofu):</p>
<pre><code>provider_installation {
  network_mirror {
    url = "` + baseURL + `/terraform/providers/"
  }
}</code></pre>
<p class="config-note">Terraform and OpenTofu only accept an <code>https:</code> mirror URL, so the proxy has to be served over TLS.</p>`),
	}
}
