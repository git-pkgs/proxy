// Package config provides configuration loading and validation for the proxy server.
//
// Configuration can be provided via:
//   - Command line flags (highest priority)
//   - Environment variables (PROXY_ prefix)
//   - Configuration file (YAML or JSON)
//
// Storage Configuration:
//
// The proxy supports multiple storage backends via gocloud.dev/blob:
//
// Local filesystem (default):
//
//	storage:
//	  url: "file:///var/cache/proxy"
//
// Amazon S3:
//
//	storage:
//	  url: "s3://bucket-name"
//
// S3-compatible (MinIO, etc.):
//
//	storage:
//	  url: "s3://bucket?endpoint=http://localhost:9000"
//
// Google Cloud Storage:
//
//	storage:
//	  url: "gs://bucket-name"
//
// For S3, configure credentials via AWS environment variables:
//
//	AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_REGION
//
// For GCS, authentication uses Application Default Credentials. This supports
// GKE Workload Identity, attached service accounts on GCE and Cloud Run, and
// local credentials created by `gcloud auth application-default login`.
// When direct_serve is enabled without a private key, the GCS backend uses the
// IAM Credentials signBlob API. The service account must hold
// roles/iam.serviceAccountTokenCreator on itself.
//
// Database Configuration:
//
// The proxy supports two database backends:
//
// SQLite (default):
//
//	database:
//	  driver: "sqlite"
//	  path: "/var/lib/proxy/cache.db"
//
// PostgreSQL:
//
//	database:
//	  driver: "postgres"
//	  url: "postgres://user:password@localhost:5432/proxy?sslmode=disable"
//
// See config.example.yaml in the repository root for a complete example.
package config

import (
	"cmp"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/denylist"
	"github.com/git-pkgs/proxy/internal/packageurl"
	"github.com/git-pkgs/proxy/internal/retention"
	"github.com/git-pkgs/purl"
	"gopkg.in/yaml.v3"
)

// DefaultSwiftUpstream is the Swift Package Registry used when none is configured.
const DefaultSwiftUpstream = "https://tuist.dev/api/registry/swift"

// DefaultChefUpstream is the Chef Supermarket used when none is configured.
const DefaultChefUpstream = "https://supermarket.chef.io"

// Config holds all configuration for the proxy server.
type Config struct {
	// Listen is the address to listen on (e.g., ":8080", "127.0.0.1:8080"),
	// or a Unix socket written as "unix:/path/to/proxy.sock".
	Listen string `json:"listen" yaml:"listen"`

	// ListenMode is the octal permissions of the Unix socket named by Listen.
	// Defaults to "0660".
	ListenMode string `json:"listen_mode,omitempty" yaml:"listen_mode,omitempty"`

	// BaseURL is the public URL where package endpoints are reachable.
	// Used for rewriting package metadata URLs and shown to humans on the
	// install guide so they know what to point their package manager at.
	// Example: "https://proxy.example.com" or "http://localhost:8080"
	BaseURL string `json:"base_url" yaml:"base_url"`

	// UIBaseURL is the public URL where the web UI is reachable. Defaults to
	// BaseURL when unset. Set this separately when the UI is served on a
	// different hostname than the package endpoints — for example, the UI on a
	// public domain behind auth while build machines hit a Docker network alias
	// for the package endpoints.
	// Example: "https://proxy.example.com/ui"
	UIBaseURL string `json:"ui_base_url" yaml:"ui_base_url"`

	// TrustForwardedFor attributes requests to the leftmost X-Forwarded-For
	// entry instead of the TCP peer address, in the structured log, the access
	// log and the request-source table on /ui/analytics.
	//
	// Enable this only when the proxy sits behind a load balancer or ingress
	// that sets the header, because any client can send it: behind one it is
	// the only way to see past the hop, in front of one it lets a caller choose
	// what address it is attributed to.
	TrustForwardedFor bool `json:"trust_forwarded_for" yaml:"trust_forwarded_for"`

	// UIRequestSources shows the request-source table on /ui/analytics, which
	// reports caller addresses, the tool each ran and how much each pulled.
	//
	// Off by default. The proxy has no authentication of its own, so until this
	// is enabled /ui exposes what is cached rather than who called.
	UIRequestSources bool `json:"ui_request_sources" yaml:"ui_request_sources"`

	// UIFailureDetails lists the latest failures behind each failure counter on
	// /ui/analytics: the package, its upstream URL or storage path, and the
	// error. URLs are shown without credentials or query strings.
	//
	// Off by default, for the same reason as UIRequestSources: package names and
	// upstream hosts say what the proxy's users depend on.
	UIFailureDetails bool `json:"ui_failure_details" yaml:"ui_failure_details"`

	// Storage configures artifact storage.
	Storage StorageConfig `json:"storage" yaml:"storage"`

	// Database configures the cache database.
	Database DatabaseConfig `json:"database" yaml:"database"`

	// Log configures logging.
	Log LogConfig `json:"log" yaml:"log"`

	// AccessLog configures the JSONL activity log.
	AccessLog AccessLogConfig `json:"access_log" yaml:"access_log"`

	// Upstream configures upstream registry URLs (optional overrides).
	Upstream UpstreamConfig `json:"upstream" yaml:"upstream"`

	// DisabledEcosystems turns ecosystems off by key (npm, pypi, oci, ...):
	// their routes answer 404, they are left off the install page, and
	// mirroring refuses their packages. What is cached for them stays.
	DisabledEcosystems []string `json:"disabled_ecosystems" yaml:"disabled_ecosystems"`

	// Cooldown configures version age filtering to mitigate supply chain attacks.
	Cooldown CooldownConfig `json:"cooldown" yaml:"cooldown"`

	// Denylist blocks explicitly configured package versions.
	Denylist DenylistConfig `json:"denylist" yaml:"denylist"`

	// Scanning configures pre-cache artifact scanning (trivy, ClamAV, Wiz,
	// or a custom service) to mitigate supply chain attacks.
	Scanning ScanningConfig `json:"scanning" yaml:"scanning"`

	// CacheMetadata enables caching of upstream metadata responses for offline fallback.
	// When enabled, metadata is stored in the database and storage backend.
	// The mirror command always enables this regardless of this setting.
	CacheMetadata bool `json:"cache_metadata" yaml:"cache_metadata"`

	// MetadataTTL is how long cached metadata is considered fresh before
	// revalidating with upstream. Uses Go duration syntax (e.g. "5m", "1h").
	// Default: "5m". Set to "0" to always revalidate.
	MetadataTTL string `json:"metadata_ttl" yaml:"metadata_ttl"`

	// MetadataRefreshWait is how long a request for cached metadata past
	// metadata_ttl waits for upstream before it is answered with the cached
	// copy, while upstream is asked in the background (e.g. "0s", "200ms").
	// Requires cache_metadata. Default: "" (always wait for upstream).
	MetadataRefreshWait string `json:"metadata_refresh_wait" yaml:"metadata_refresh_wait"`

	// MetadataStaleMaxAge is how long after its last fetch a cached copy may
	// be served under metadata_refresh_wait; an older one waits for upstream.
	// Default: "24h".
	MetadataStaleMaxAge string `json:"metadata_stale_max_age" yaml:"metadata_stale_max_age"`

	// MetadataMaxSize is the maximum size of an upstream metadata response
	// the proxy will buffer (e.g. "100MB", "250MB"). Responses over this
	// size return ErrMetadataTooLarge. Default: "100MB".
	MetadataMaxSize string `json:"metadata_max_size" yaml:"metadata_max_size"`

	// MetadataStreamMaxSize is the largest metadata document the proxy
	// streams from upstream into storage instead of buffering it, which
	// metadata_max_size doesn't cover (e.g. "1GB"). Default: "1GB".
	MetadataStreamMaxSize string `json:"metadata_stream_max_size" yaml:"metadata_stream_max_size"`

	// ArtifactMaxSize is the largest upstream artifact the proxy will fetch
	// (e.g. "2GB"). Larger artifacts are refused and not cached. Default: ""
	// (unlimited). "0" is also unlimited.
	ArtifactMaxSize string `json:"artifact_max_size" yaml:"artifact_max_size"`

	// MetadataRewriteCacheSize is how much rewritten npm and Composer
	// metadata to keep in memory, so a document is rewritten once rather than
	// on every request (e.g. "256MB", "1GB"). Default: "256MB". Set to "0" to
	// rewrite on every request.
	MetadataRewriteCacheSize string `json:"metadata_rewrite_cache_size" yaml:"metadata_rewrite_cache_size"`

	// HTTPTimeout is the timeout for individual upstream HTTP requests made
	// by protocol handlers (metadata fetches, pass-through file requests).
	// Uses Go duration syntax (e.g. "30s", "2m"). Default: "30s".
	// Set to "0" to disable the timeout entirely. Independently of this
	// setting, the shared transport gives up on an upstream that has not sent
	// response headers within 60 seconds.
	HTTPTimeout string `json:"http_timeout" yaml:"http_timeout"`

	// WriteTimeout bounds response writes, including time spent downloading and
	// scanning before the response starts. Default: "5m"; "0" disables it.
	WriteTimeout string `json:"write_timeout" yaml:"write_timeout"`

	// ArtifactTimeout bounds each upstream artifact download while serving
	// requests, excluding scanning. Default: "5m"; "0" disables it.
	// The mirror command keeps its unlimited artifact download timeout.
	ArtifactTimeout string `json:"artifact_timeout" yaml:"artifact_timeout"`

	// MirrorAPI enables the /api/mirror endpoints for starting mirror jobs via HTTP.
	// Disabled by default to prevent unauthenticated users from triggering downloads.
	MirrorAPI bool `json:"mirror_api" yaml:"mirror_api"`

	// Mirror configures scheduled mirroring.
	Mirror MirrorConfig `json:"mirror" yaml:"mirror"`

	// CacheDelete enables DELETE /api/cache and DELETE /api/git for removing
	// cached artifacts and git repositories, and the delete buttons on the
	// UI's version and git pages. It has no authentication of its own, so
	// restrict /api/cache, /api/git and /ui at the ingress when enabling it.
	CacheDelete bool `json:"cache_delete" yaml:"cache_delete"`

	// Hosted configures pushing packages to the proxy (/api/hosted).
	Hosted HostedConfig `json:"hosted" yaml:"hosted"`

	// Projects configures the project inventory (/api/projects).
	Projects ProjectsConfig `json:"projects" yaml:"projects"`

	// Gradle configures Gradle HttpBuildCache behavior.
	Gradle GradleConfig `json:"gradle" yaml:"gradle"`

	// Hex configures Hex-specific features.
	Hex HexConfig `json:"hex" yaml:"hex"`

	// Health configures the /health endpoint behavior.
	Health HealthConfig `json:"health" yaml:"health"`

	// Git configures the Git repository cache served at /git/{name}/.
	Git GitConfig `json:"git" yaml:"git"`

	// envWarnings collects environment values LoadFromEnv ignored.
	envWarnings    []string
	storagePathSet bool
}

// CooldownConfig configures version cooldown periods.
// Versions published more recently than the cooldown are hidden from metadata responses.
type CooldownConfig struct {
	// Profiles are independent policies exposed at /cooldown/{name}/.
	Profiles map[string]CooldownConfig `json:"profiles,omitempty" yaml:"profiles,omitempty"`

	// Default is the global default cooldown (e.g., "3d", "48h", "0" to disable).
	Default string `json:"default" yaml:"default"`

	// Ecosystems overrides the default for specific ecosystems.
	Ecosystems map[string]string `json:"ecosystems" yaml:"ecosystems"`

	// Packages overrides the cooldown for specific packages (keyed by PURL).
	// Valid PURL keys are normalized to canonical form before use.
	Packages map[string]string `json:"packages" yaml:"packages"`

	// PackagePatterns overrides the cooldown for packages whose PURLs match a glob.
	// Exact package overrides take precedence over matching patterns.
	PackagePatterns map[string]string `json:"package_patterns" yaml:"package_patterns"`

	// Exempt lists exact versions, as versioned PURLs, that cooldown lets
	// through whatever their age, such as a release that fixes a
	// vulnerability. It is set at the top level only and applies to every
	// profile too.
	Exempt []DenylistEntry `json:"exempt,omitempty" yaml:"exempt,omitempty"`
}

// ExemptEntries returns cooldown.exempt in the denylist package's form.
func (c *CooldownConfig) ExemptEntries() []denylist.Entry {
	if c == nil {
		return nil
	}
	return DenylistConfig{Packages: c.Exempt}.Entries()
}

// NormalizedPackages returns a copy of the package overrides with valid PURL
// keys in canonical form. An explicitly canonical key wins over an equivalent
// noncanonical key, and invalid keys are preserved unchanged.
func (c *CooldownConfig) NormalizedPackages() map[string]string {
	if c == nil || c.Packages == nil {
		return nil
	}

	keys := make([]string, 0, len(c.Packages))
	for key := range c.Packages {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	normalized := make(map[string]string, len(c.Packages))
	for _, key := range keys {
		canonical := key
		if parsed, err := purl.Parse(key); err == nil {
			canonical = packageurl.PolicyPackageKey(parsed.String())
		}
		if _, exists := normalized[canonical]; exists && key != canonical {
			continue
		}
		normalized[canonical] = c.Packages[key]
	}
	return normalized
}

var pypiSeparatorRun = regexp.MustCompile(`[-_.]+`)

// NormalizedPackagePatterns returns the package patterns with the name of each
// pkg:pypi/ pattern folded the way the PyPI PURL keys are: a run of "-", "_"
// and "." becomes one "-". Two patterns that fold to the same text but have
// different durations are an error.
func (c *CooldownConfig) NormalizedPackagePatterns() (map[string]string, error) {
	if c == nil || c.PackagePatterns == nil {
		return nil, nil
	}
	const pypiPrefix = "pkg:pypi/"
	folded := make(map[string]string, len(c.PackagePatterns))
	source := make(map[string]string, len(c.PackagePatterns))
	for _, glob := range slices.Sorted(maps.Keys(c.PackagePatterns)) {
		key := glob
		if name, ok := strings.CutPrefix(glob, pypiPrefix); ok {
			key = pypiPrefix + pypiSeparatorRun.ReplaceAllString(name, "-")
		}
		if prev, dup := source[key]; dup && !sameCooldownDuration(c.PackagePatterns[prev], c.PackagePatterns[glob]) {
			return nil, fmt.Errorf("package_patterns %q and %q are the same pattern with different durations", prev, glob)
		}
		source[key] = glob
		folded[key] = c.PackagePatterns[glob]
	}
	return folded, nil
}

// sameCooldownDuration reports whether two duration strings mean the same
// duration, so "1d" and "24h" are equal. Strings that don't parse compare as text.
func sameCooldownDuration(a, b string) bool {
	da, errA := cooldown.ParseDuration(a)
	db, errB := cooldown.ParseDuration(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return da == db
}

// Shortest returns the shortest cooldown configured anywhere, by default,
// ecosystem, package or package pattern, or 0 when none is. Unparsable
// durations are left out; Validate reports them.
func (c *CooldownConfig) Shortest() time.Duration {
	var shortest time.Duration
	c.eachDuration(func(d time.Duration) {
		if shortest == 0 || d < shortest {
			shortest = d
		}
	})
	return shortest
}

// Longest returns the longest cooldown that can apply to a package of
// ecosystem, or 0 when none can: the ecosystem's cooldown, or the default
// without one, and those of the packages and package patterns that name the
// ecosystem. No version of it published longer ago than that can be in
// cooldown. Unparsable durations are left out; Validate reports them.
func (c *CooldownConfig) Longest(ecosystem string) time.Duration {
	if c == nil {
		return 0
	}
	parse := func(s string) time.Duration {
		d, err := cooldown.ParseDuration(s)
		if err != nil {
			return 0
		}
		return d
	}
	longest := parse(c.Default)
	if s, ok := c.Ecosystems[ecosystem]; ok {
		if d, err := cooldown.ParseDuration(s); err == nil {
			longest = d
		}
	}
	prefix := "pkg:" + purl.EcosystemToPURLType(ecosystem) + "/"
	for key, s := range c.NormalizedPackages() {
		if strings.HasPrefix(key, prefix) {
			longest = max(longest, parse(s))
		}
	}
	patterns, _ := c.NormalizedPackagePatterns()
	for glob, s := range patterns {
		if globMatchesPrefix(glob, prefix) {
			longest = max(longest, parse(s))
		}
	}
	return longest
}

// globMatchesPrefix reports whether a package pattern can match a string
// that starts with prefix. As in path.Match, '*' and '?' don't match '/'.
func globMatchesPrefix(glob, prefix string) bool {
	if prefix == "" {
		return true
	}
	if glob == "" {
		return false
	}
	switch glob[0] {
	case '*':
		return globMatchesPrefix(glob[1:], prefix) || (prefix[0] != '/' && globMatchesPrefix(glob, prefix[1:]))
	case '?':
		return prefix[0] != '/' && globMatchesPrefix(glob[1:], prefix[1:])
	default:
		return glob[0] == prefix[0] && globMatchesPrefix(glob[1:], prefix[1:])
	}
}

// eachDuration calls fn with every positive duration configured.
func (c *CooldownConfig) eachDuration(fn func(time.Duration)) {
	if c == nil {
		return
	}
	consider := func(s string) {
		if d, err := cooldown.ParseDuration(s); err == nil && d > 0 {
			fn(d)
		}
	}
	consider(c.Default)
	for _, m := range []map[string]string{c.Ecosystems, c.Packages, c.PackagePatterns} {
		for _, v := range m {
			consider(v)
		}
	}
}

// ScanningConfig configures pre-cache artifact scanning (e.g. trivy,
// ClamAV, Wiz, or a custom service) to mitigate supply chain attacks.
// Unlike Cooldown, which only looks at a version's publish timestamp,
// scanning inspects the actual artifact bytes before they become
// servable from cache.
type ScanningConfig struct {
	// Enabled turns on the scan gate. When false (default), artifacts are
	// cached exactly as if scanning didn't exist.
	Enabled bool `json:"enabled" yaml:"enabled"`

	// FailOpen treats scanner errors and timeouts as an allow verdict
	// instead of a block. Default is fail-closed, since the default
	// posture for a security gate should block on infrastructure failure.
	FailOpen bool `json:"fail_open" yaml:"fail_open"`

	// Timeout bounds each scan call. Uses Go duration syntax (e.g. "30s").
	// Default: "30s".
	Timeout string `json:"timeout" yaml:"timeout"`

	// SigningKey authenticates pull requests to the internal scan-fetch
	// route used by every storage backend. Required whenever Enabled is
	// true. Supports ${VAR_NAME} expansion like AuthConfig fields.
	SigningKey string `json:"signing_key" yaml:"signing_key"`

	// FetchBaseURL is the address scanners use to reach this proxy to pull
	// staged artifacts. Defaults to BaseURL. Set this separately when
	// scanners reach the proxy over an internal address different from the
	// public-facing BaseURL (mirrors DirectServeBaseURL/UIBaseURL).
	FetchBaseURL string `json:"fetch_base_url" yaml:"fetch_base_url"`

	// Scanners is the list of external scanning services to call.
	Scanners []ScannerConfig `json:"scanners" yaml:"scanners"`
}

// ScannerConfig configures a single external scanning service.
type ScannerConfig struct {
	// Name identifies this scanner in logs and metrics.
	Name string `json:"name" yaml:"name"`

	// URL is the endpoint the proxy POSTs scan notifications to.
	URL string `json:"url" yaml:"url"`

	// Mode is "block" (default) or "monitor". A "block" scanner's verdict
	// can prevent caching; a "monitor" scanner's findings are logged but
	// never gate caching.
	Mode string `json:"mode" yaml:"mode"`

	// Ecosystems restricts this scanner to specific ecosystems (e.g.
	// "npm", "pypi"). Empty means all ecosystems.
	Ecosystems []string `json:"ecosystems" yaml:"ecosystems"`

	// Headers are additional HTTP headers sent with every scan request
	// (e.g. for authenticating to the scanner service). Values support
	// ${VAR_NAME} expansion like AuthConfig fields.
	Headers map[string]string `json:"headers" yaml:"headers"`
}

// SigningKeyExpanded returns SigningKey with ${VAR_NAME} references expanded.
func (s *ScanningConfig) SigningKeyExpanded() string {
	return expandEnv(s.SigningKey)
}

// HeadersExpanded returns Headers with ${VAR_NAME} references expanded in
// each value.
func (s *ScannerConfig) HeadersExpanded() map[string]string {
	if len(s.Headers) == 0 {
		return nil
	}
	expanded := make(map[string]string, len(s.Headers))
	for k, v := range s.Headers {
		expanded[k] = expandEnv(v)
	}
	return expanded
}

// Validate checks the scanning configuration for errors, applying the
// default timeout if unset.
func (s *ScanningConfig) Validate() error {
	if !s.Enabled {
		return nil
	}

	if s.SigningKeyExpanded() == "" {
		return fmt.Errorf("scanning.signing_key is required when scanning.enabled is true")
	}

	if len(s.Scanners) == 0 {
		return fmt.Errorf("scanning.scanners must not be empty when scanning.enabled is true")
	}

	if s.FetchBaseURL != "" {
		if err := validateAbsoluteURL("scanning.fetch_base_url", s.FetchBaseURL); err != nil {
			return err
		}
	}

	if s.Timeout == "" {
		s.Timeout = defaultScanningTimeoutStr
	}
	if d, err := time.ParseDuration(s.Timeout); err != nil {
		return fmt.Errorf("invalid scanning.timeout %q: %w", s.Timeout, err)
	} else if d <= 0 {
		return fmt.Errorf("invalid scanning.timeout %q: must be > 0", s.Timeout)
	}

	for i := range s.Scanners {
		if err := s.Scanners[i].Validate(); err != nil {
			return fmt.Errorf("scanning.scanners[%d]: %w", i, err)
		}
	}

	return nil
}

// Validate checks a single scanner's configuration, applying the default
// mode ("block") if unset.
func (s *ScannerConfig) Validate() error {
	if s.Name == "" {
		return fmt.Errorf("name is required")
	}
	if err := validateAbsoluteURL("url", s.URL); err != nil {
		return err
	}
	if s.Mode == "" {
		s.Mode = "block"
	}
	switch s.Mode {
	case "block", "monitor":
	default:
		return fmt.Errorf("invalid mode %q (must be block or monitor)", s.Mode)
	}
	for i, eco := range s.Ecosystems {
		key, err := ScannerEcosystemKey(eco)
		if err != nil {
			return err
		}
		s.Ecosystems[i] = key
	}
	return nil
}

// scannerEcosystems are the ecosystem keys handlers pass to scanners: the
// retention keys plus the handlers retention does not cover, and git for
// Git LFS objects.
var scannerEcosystems = func() []string {
	keys := append(slices.Clone(retention.KnownKeys), "arch", "chef", "git", "terraform")
	slices.Sort(keys)
	return keys
}()

// scannerEcosystemAliases maps common ecosystem names to handler keys.
var scannerEcosystemAliases = map[string]string{
	"apk":       "alpine",
	"debian":    "deb",
	"docker":    "oci",
	"go":        "golang",
	"packagist": "composer",
	"rubygems":  "gem",
}

// NormalizeScannerEcosystem returns the handler key for a
// scanning.scanners[].ecosystems entry, resolving case and common aliases.
func NormalizeScannerEcosystem(eco string) string {
	eco = strings.ToLower(strings.TrimSpace(eco))
	if key, ok := scannerEcosystemAliases[eco]; ok {
		return key
	}
	return eco
}

// ScannerEcosystemKey is NormalizeScannerEcosystem that also rejects
// names no handler uses.
func ScannerEcosystemKey(eco string) (string, error) {
	key := NormalizeScannerEcosystem(eco)
	if !slices.Contains(scannerEcosystems, key) {
		return "", fmt.Errorf("unknown ecosystem %q (valid: %s)", eco, strings.Join(scannerEcosystems, ", "))
	}
	return key, nil
}

// StorageConfig configures artifact storage.
type StorageConfig struct {
	// URL is the storage backend URL.
	// Supported schemes:
	//   - file:///path/to/dir - Local filesystem (default)
	//   - s3://bucket-name - Amazon S3
	//   - s3://bucket?endpoint=http://localhost:9000 - S3-compatible (MinIO)
	//   - gs://bucket-name - Google Cloud Storage (Workload Identity supported)
	//   - azblob://container-name - Azure Blob Storage
	// If empty, defaults to file:// with the Path value.
	URL string `json:"url" yaml:"url"`

	// Path is the directory where cached artifacts are stored.
	// If URL is empty, this is used as file://{Path}.
	//
	// Deprecated: Use URL with file:// scheme instead.
	Path string `json:"path" yaml:"path"`

	// MaxSize is the maximum cache size (e.g., "10GB", "500MB").
	// When exceeded, least recently used artifacts are evicted.
	// Empty or "0" means unlimited.
	MaxSize string `json:"max_size" yaml:"max_size"`

	// DirectServe enables redirecting cached artifact downloads to presigned
	// storage URLs (HTTP 302) instead of streaming bytes through the proxy.
	// Only effective for backends that support URL signing (S3, GCS, Azure).
	DirectServe bool `json:"direct_serve" yaml:"direct_serve"`

	// DirectServeTTL is how long presigned URLs remain valid.
	// Uses Go duration syntax (e.g. "5m", "1h"). Default: "15m".
	DirectServeTTL string `json:"direct_serve_ttl" yaml:"direct_serve_ttl"`

	// DirectServeBaseURL sets the scheme and host of presigned URLs. Useful
	// when the proxy reaches storage at an internal address (e.g. 127.0.0.1
	// or a Docker hostname) but clients must use a public one. S3 URLs are
	// signed for this host; GCS and Azure URLs have it replaced after signing.
	DirectServeBaseURL string `json:"direct_serve_base_url" yaml:"direct_serve_base_url"`

	// CacheArtifacts stores fetched artifacts so later downloads are served
	// from storage. When false, every download streams from upstream and
	// nothing is stored; metadata is still cached, and cooldown and the
	// denylist still apply. Useful when another caching layer sits in front
	// of the proxy. False is incompatible with scanning, direct_serve and
	// mirror_api, which all depend on stored artifacts. Default: true.
	CacheArtifacts bool `json:"cache_artifacts" yaml:"cache_artifacts"`

	// Retention evicts cached artifacts that have not been accessed for a
	// configured time, per ecosystem and per package.
	Retention RetentionConfig `json:"retention" yaml:"retention"`
}

// RetentionConfig configures age-based eviction of cached artifacts. An
// artifact's age is the time since it was last served, or since it was
// fetched when it has not been served since. Durations accept a "d" suffix
// for days; "0" or empty means never evict by age.
type RetentionConfig struct {
	// Default applies to every ecosystem that supports retention and has no
	// rule of its own, except generic, which requires an explicit rule.
	Default string `json:"default" yaml:"default"`

	// Ecosystems overrides the default per ecosystem key (e.g. "npm", "oci").
	// Configuring an ecosystem whose retention is not supported yet is an
	// error.
	Ecosystems map[string]string `json:"ecosystems" yaml:"ecosystems"`

	// Packages overrides the ecosystem rule for single packages, keyed by
	// package PURL.
	Packages map[string]string `json:"packages" yaml:"packages"`

	// SweepInterval is how often expired artifacts are looked for, at least
	// one minute. Default: "10m".
	SweepInterval string `json:"sweep_interval" yaml:"sweep_interval"`

	// KeepLatest is how many of the highest cached versions of each package
	// are never evicted by age, in the ecosystems that support it. Default: 0.
	KeepLatest int `json:"keep_latest" yaml:"keep_latest"`

	// Metadata deletes the records of versions whose files have all been
	// evicted and that were not requested for this long, and then packages
	// left without versions. Empty or "0" keeps them. Default: off.
	Metadata string `json:"metadata" yaml:"metadata"`
}

// GradleConfig configures Gradle-specific features.
type GradleConfig struct {
	// BuildCache configures the /gradle HttpBuildCache endpoint.
	BuildCache GradleBuildCacheConfig `json:"build_cache" yaml:"build_cache"`
}

// GradleBuildCacheConfig configures Gradle HttpBuildCache safeguards.
type GradleBuildCacheConfig struct {
	// ReadOnly disables PUT uploads and keeps cache reads (GET/HEAD) enabled.
	// Default: true; set false on the instance that CI uploads to.
	ReadOnly bool `json:"read_only" yaml:"read_only"`

	// MaxUploadSize caps a single PUT body size (e.g., "100MB"). Must be > 0.
	// Default: "100MB".
	MaxUploadSize string `json:"max_upload_size" yaml:"max_upload_size"`

	// MaxAge evicts entries older than this duration (e.g., "24h", "7d").
	// Empty or "0" disables age-based eviction.
	MaxAge string `json:"max_age" yaml:"max_age"`

	// MaxSize evicts oldest entries until total Gradle cache size is <= MaxSize.
	// Empty or "0" disables size-based eviction.
	MaxSize string `json:"max_size" yaml:"max_size"`

	// SweepInterval controls periodic eviction frequency.
	// Default: "10m".
	SweepInterval string `json:"sweep_interval" yaml:"sweep_interval"`
}

// HealthConfig configures the /health endpoint.
type HealthConfig struct {
	// StorageProbeInterval is the minimum time between storage backend probes.
	// Uses Go duration syntax (e.g. "30s", "1m"). Default: "30s".
	// Set to "0" to probe on every /health request (useful for low-traffic deployments).
	StorageProbeInterval string `json:"storage_probe_interval" yaml:"storage_probe_interval"`
}

// DatabaseConfig configures the cache database.
type DatabaseConfig struct {
	// Driver is the database driver: "sqlite" or "postgres".
	Driver string `json:"driver" yaml:"driver"`

	// Path is the path to the SQLite database file.
	Path string `json:"path" yaml:"path"`

	// URL is the PostgreSQL connection string.
	URL string `json:"url" yaml:"url"`

	// HitFlushInterval is how often cache hit counts and last-access times
	// are written, batched in one transaction. Uses Go duration syntax
	// (e.g. "1s", "10s"). Default: "1s". Set to "0" to write each hit as it
	// happens.
	HitFlushInterval string `json:"hit_flush_interval" yaml:"hit_flush_interval"`
}

// String returns a human-readable description of the configured database
// suitable for logging. For postgres the password in the connection URL is
// redacted; if the URL cannot be parsed only the driver name is returned to
// avoid leaking credentials.
func (d DatabaseConfig) String() string {
	if d.Driver == "postgres" {
		u, err := url.Parse(d.URL)
		if err != nil || u.Host == "" {
			return "postgres"
		}
		return u.Redacted()
	}
	return d.Path
}

// LogConfig configures logging.
type LogConfig struct {
	// Level is the minimum log level: "debug", "info", "warn", "error".
	Level string `json:"level" yaml:"level"`

	// Format is the log format: "text" or "json".
	Format string `json:"format" yaml:"format"`
}

// AccessLogConfig configures the JSONL activity log.
type AccessLogConfig struct {
	// Path is the file to append activity records to. Empty disables the access log.
	Path string `json:"path" yaml:"path"`
}

// UpstreamConfig configures upstream URLs for built-in routes and authentication.
// Leave empty to use defaults.
type UpstreamConfig struct {
	// AllowPrivateHosts permits listed upstream hosts to resolve to private addresses.
	AllowPrivateHosts []string `json:"allow_private_hosts" yaml:"allow_private_hosts"`

	// AllowLoopback permits upstream requests and redirects to loopback addresses.
	AllowLoopback bool `json:"allow_loopback" yaml:"allow_loopback"`

	// NPM is the upstream npm registry URL.
	// Default: https://registry.npmjs.org
	NPM string `json:"npm" yaml:"npm"`

	// NPMFullMetadata always requests the full packument (application/json)
	// from the npm upstream, so served metadata carries the "time" map even
	// when cooldown is disabled. Clients that gate on publish age (for
	// example Yarn's npmMinimalAgeGate) need this.
	// Default: false (the abbreviated format is preferred).
	NPMFullMetadata bool `json:"npm_full_metadata" yaml:"npm_full_metadata"`

	// NPMRoutes maps package name patterns to npm registry URLs. A package
	// whose name matches a pattern is fetched only from that registry, never
	// from upstream.npm, so a public package cannot stand in for it. Patterns
	// use path.Match syntax, e.g. "@example/*"; the longest matching pattern
	// wins.
	NPMRoutes map[string]string `json:"npm_routes" yaml:"npm_routes"`

	// NPMChangeFeed follows the public npm registry's change feed and
	// revalidates cached packuments of packages listed in it on their next
	// request, rather than serving them until metadata_ttl runs out.
	// Requires cache_metadata. Default: false.
	NPMChangeFeed bool `json:"npm_change_feed" yaml:"npm_change_feed"`

	// Cargo is the upstream cargo index URL.
	// Default: https://index.crates.io
	Cargo string `json:"cargo" yaml:"cargo"`

	// CargoDownload is the upstream cargo download URL.
	// Default: https://static.crates.io/crates
	CargoDownload string `json:"cargo_download" yaml:"cargo_download"`

	// Gem is the upstream RubyGems registry URL.
	// Default: https://rubygems.org
	Gem string `json:"gem" yaml:"gem"`

	// Go is the upstream Go module proxy URL.
	// Default: https://proxy.golang.org
	Go string `json:"go" yaml:"go"`

	// GoSumDBs maps Go checksum database names to their base URLs, served at
	// /go/sumdb/{name}/ so the go command reaches the database through
	// GOPROXY. Unknown names get 404, which makes the go command contact the
	// database directly.
	// Default when empty: {"sum.golang.org": "https://sum.golang.org"}.
	GoSumDBs map[string]string `json:"go_sumdbs" yaml:"go_sumdbs"`

	// GoSumDBsOffline keeps answering for a checksum database from its
	// cached signed tree, however old, when the database cannot be reached.
	// Set this when clients have no route to the database of their own;
	// otherwise the proxy stops answering once the cached tree is older than
	// metadata_ttl, and the go command contacts the database directly.
	// Requires cache_metadata. Default: false.
	GoSumDBsOffline bool `json:"go_sumdbs_offline" yaml:"go_sumdbs_offline"`

	// GoVulnDB is the Go vulnerability database served at /go/vulndb, for
	// govulncheck -db pointing at the proxy.
	// Default: https://vuln.go.dev
	GoVulnDB string `json:"go_vulndb" yaml:"go_vulndb"`

	// OSV is the OSV vulnerability API served at /osv/v1, for OSV clients
	// and the enrichment API's vulnerability lookups.
	// Default: https://api.osv.dev/v1
	OSV string `json:"osv" yaml:"osv"`

	// Hex is the upstream Hex repository URL.
	// Default: https://repo.hex.pm
	Hex string `json:"hex" yaml:"hex"`

	// HexAPI is the upstream Hex API URL used for package timestamps.
	// Default: https://hex.pm
	HexAPI string `json:"hex_api" yaml:"hex_api"`

	// Pub is the upstream pub registry URL.
	// Default: https://pub.dev
	Pub string `json:"pub" yaml:"pub"`

	// PyPI is the upstream PyPI index and API URL.
	// Default: https://pypi.org
	PyPI string `json:"pypi" yaml:"pypi"`

	// PyPIDownload is the upstream PyPI package download URL.
	// Default: https://files.pythonhosted.org
	PyPIDownload string `json:"pypi_download" yaml:"pypi_download"`

	// Maven is the upstream Maven repository URL.
	// Default: https://repo1.maven.org/maven2
	Maven string `json:"maven" yaml:"maven"`

	// MavenRepositories maps repository names to additional Maven repository
	// base URLs, served at /maven/{name}/. upstream.maven stays the default
	// at /maven/. A name must not be the first segment of a group ID, such
	// as "org" or "tools", since it would hide those groups in the default
	// repository; see validateMavenRepositoryName.
	// Example: {"grails": "https://repo.grails.org/grails/restricted"}.
	MavenRepositories map[string]string `json:"maven_repositories" yaml:"maven_repositories"`

	// MavenRoutes maps groupId prefixes to a name in MavenRepositories, or
	// "deny". A group under a prefix is served by that repository alone,
	// whichever repository URL asked, and never falls back; "deny"
	// answers 404. The longest prefix wins.
	// Example: {"com.example": "internal", "com.example.legacy": "deny"}.
	MavenRoutes map[string]string `json:"maven_routes" yaml:"maven_routes"`

	// GradlePluginPortal is the upstream Gradle Plugin Portal Maven URL.
	// Used to resolve Gradle plugin marker artifacts.
	// Default: https://plugins.gradle.org/m2
	GradlePluginPortal string `json:"gradle_plugin_portal" yaml:"gradle_plugin_portal"`

	// NuGet is the upstream NuGet API URL.
	// Default: https://api.nuget.org
	NuGet string `json:"nuget" yaml:"nuget"`

	// NuGetSearch is the upstream NuGet search API URL.
	// Default: https://azuresearch-usnc.nuget.org
	NuGetSearch string `json:"nuget_search" yaml:"nuget_search"`

	// Composer is the upstream Packagist API URL.
	// Default: https://packagist.org
	Composer string `json:"composer" yaml:"composer"`

	// ComposerRepository is the upstream Packagist repository URL.
	// Default: https://repo.packagist.org
	ComposerRepository string `json:"composer_repository" yaml:"composer_repository"`

	// ComposerRoutes maps package name patterns to Composer repository URLs
	// (the base that serves /p2/{vendor}/{package}.json). A package whose
	// name matches a pattern is fetched only from that repository, never
	// from upstream.composer_repository, so a public package cannot stand in
	// for it. Patterns use path.Match syntax, e.g. "example/*"; the longest
	// matching pattern wins.
	ComposerRoutes map[string]string `json:"composer_routes" yaml:"composer_routes"`

	// ComposerChangeFeed follows the metadata change feed of
	// upstream.composer and revalidates cached metadata of packages listed
	// in it on their next request, rather than serving it until
	// metadata_ttl runs out. Requires cache_metadata. Default: false.
	ComposerChangeFeed bool `json:"composer_change_feed" yaml:"composer_change_feed"`

	// Conan is the upstream Conan registry URL.
	// Default: https://center.conan.io
	Conan string `json:"conan" yaml:"conan"`

	// Chef is the upstream Chef Supermarket URL, served at /chef/. Point it
	// at a private Supermarket to proxy that instead of the public one.
	// Default: https://supermarket.chef.io
	Chef string `json:"chef" yaml:"chef"`

	// Conda is the upstream Conda channel base URL.
	// Default: https://conda.anaconda.org
	Conda string `json:"conda" yaml:"conda"`

	// CRAN is the upstream CRAN mirror URL.
	// Default: https://cloud.r-project.org
	CRAN string `json:"cran" yaml:"cran"`

	// Julia is the upstream Julia package server URL.
	// Default: https://pkg.julialang.org
	Julia string `json:"julia" yaml:"julia"`

	// OCIDefault is the default upstream OCI registry URL.
	// Default: https://registry-1.docker.io
	OCIDefault string `json:"oci_default" yaml:"oci_default"`

	// Swift is the upstream Swift Package Registry URL.
	// Default: https://tuist.dev/api/registry/swift
	Swift string `json:"swift" yaml:"swift"`

	// Debian is the upstream APT repository base URL, served at /debian/.
	// Example: http://archive.ubuntu.com/ubuntu would get Ubuntu.
	// Default: http://deb.debian.org/debian
	Debian string `json:"debian" yaml:"debian"`

	// DebianRepositories maps repository names to additional APT repository
	// base URLs, served at /debian/{name}/.
	// Example: {"security": "https://security.debian.org/debian-security"}.
	DebianRepositories map[string]string `json:"debian_repositories" yaml:"debian_repositories"`

	// Repositories are named repositories. An entry takes the keys of
	// upstream itself for the ecosystems served at /repo/{name}/, and stands
	// in for its entries in the named maps of the others; see
	// RepositoryUpstreams.
	Repositories map[string]RepositoryUpstreams `json:"repositories" yaml:"repositories"`

	// RPM is the upstream RPM repository base URL.
	// Default: https://dl.fedoraproject.org/pub/fedora/linux
	RPM string `json:"rpm" yaml:"rpm"`

	// RPMRepositoryPaths are the repository directories below upstream.rpm
	// that proxy mirror looks an RPM package up in, in order, with
	// {release}, {major} and {arch} taken from the package's distro and
	// arch qualifiers. Default: Fedora's updates/{release}/Everything/{arch}
	// and releases/{release}/Everything/{arch}/os.
	RPMRepositoryPaths []string `json:"rpm_repository_paths" yaml:"rpm_repository_paths"`

	// HomebrewAPI is the upstream Homebrew JSON API URL.
	// Default: https://formulae.brew.sh/api
	HomebrewAPI string `json:"homebrew_api" yaml:"homebrew_api"`

	// HomebrewArtifact is the upstream registry URL for Homebrew artifacts.
	// Default: https://ghcr.io
	HomebrewArtifact string `json:"homebrew_artifact" yaml:"homebrew_artifact"`

	// Helm maps repository names to HTTP Helm chart repository URLs.
	// Requests use /helm/{name}/index.yaml and chart URLs in the index are
	// rewritten to the same named proxy endpoint.
	Helm map[string]string `json:"helm" yaml:"helm"`

	// APK maps repository names to Alpine APK repository base URLs, served
	// at /apk/{name}/. The remaining request path mirrors the upstream
	// layout, e.g. /apk/alpine/v3.22/main/x86_64/APKINDEX.tar.gz.
	// Default when empty: {"alpine": "https://dl-cdn.alpinelinux.org/alpine"}.
	APK map[string]string `json:"apk" yaml:"apk"`

	// APKSnapshots keeps earlier versions of Alpine APK indexes for this
	// long after upstream replaced them, and serves them at
	// /apk/{name}@{YYYY-MM-DD}/. Accepts a "d" suffix, e.g. "90d".
	// Empty or "0" disables snapshots.
	APKSnapshots string `json:"apk_snapshots" yaml:"apk_snapshots"`

	// Arch maps repository names to Arch Linux pacman mirror base URLs,
	// served at /arch/{name}/. The remaining request path mirrors the
	// upstream layout, e.g. /arch/archlinux/core/os/x86_64/core.db.
	// Default when empty: {"archlinux": "https://geo.mirror.pkgbuild.com"}.
	Arch map[string]string `json:"arch" yaml:"arch"`

	// FreeBSD maps repository names to FreeBSD pkg mirror base URLs, served
	// at /freebsd/{name}/. The remaining request path mirrors the upstream
	// layout, e.g. /freebsd/freebsd/FreeBSD:14:amd64/latest/packagesite.pkg.
	// Default when empty: {"freebsd": "https://pkg.freebsd.org"}.
	FreeBSD map[string]string `json:"freebsd" yaml:"freebsd"`

	// Terraform maps provider registry hostnames to registry base URLs,
	// served as a provider network mirror at /terraform/providers/. Only
	// providers of a listed hostname are mirrored.
	// Default when empty: registry.terraform.io and registry.opentofu.org.
	Terraform map[string]string `json:"terraform" yaml:"terraform"`

	// OCI maps names to OCI registry URLs. Requests to a named registry use
	// the repository prefix upstream/{name}/, for example
	// oci://proxy.example.com/upstream/ghcr/owner/chart.
	OCI map[string]string `json:"oci" yaml:"oci"`

	// OCIMirrors lists, per upstream.oci name, the registry hosts that
	// upstream mirrors, for example {"ghcr": ["ghcr.io"]} for an Artifactory
	// remote of ghcr.io. containerd requests whose ns query parameter names
	// one of these hosts are served by that upstream.
	OCIMirrors map[string][]string `json:"oci_mirrors" yaml:"oci_mirrors"`

	// Generic maps names to plain HTTP upstream base URLs, served at
	// /generic/{name}/. The remaining request path and query string are
	// appended to the upstream URL. GitHub release asset paths
	// ({owner}/{repo}/releases/download/{tag}/{asset}) and paths matching
	// GenericArtifacts are cached in the artifact cache; everything else
	// goes through the metadata cache.
	// Example: {"github": "https://github.com", "github-api": "https://api.github.com"}.
	Generic map[string]string `json:"generic" yaml:"generic"`

	// GenericDefaults adds DefaultGenericUpstreams to Generic. An upstream
	// configured in Generic under one of their names keeps its URL.
	GenericDefaults bool `json:"generic_defaults" yaml:"generic_defaults"`

	// GenericArtifacts maps a Generic upstream name to regular expressions for
	// its version-pinned download paths. A request path after
	// /generic/{name}/ that one of them matches in full is cached in the
	// artifact cache like a GitHub release asset. Each pattern needs `version`
	// and `file` named groups; an optional `name` group names the package,
	// which otherwise is the upstream name.
	// Example: {"apache": ["dist/(?P<name>maven)/maven-3/(?P<version>[^/]+)/binaries/(?P<file>[^/]+)"]}.
	GenericArtifacts map[string][]string `json:"generic_artifacts" yaml:"generic_artifacts"`

	// GenericPaths maps a Generic upstream name to the paths it may serve,
	// as patterns for the request path after /generic/{name}/ with the same
	// syntax as GitUpstream.Repos: path.Match, where a pattern ending in
	// "/**" also matches every path nested below its prefix. Other paths
	// answer 404. Empty serves every path. Required when upstream.auth has
	// credentials for the upstream, since everyone who can reach the proxy
	// can use them for any path otherwise.
	// Example: {"github-api": ["repos/*/*/releases/**"]}.
	GenericPaths map[string][]string `json:"generic_paths" yaml:"generic_paths"`

	// Git maps names to Git servers, served read-only at /git/{name}/{repo}
	// from a local cache of bare repositories. See GitUpstream.
	// Example: {"github": {"url": "https://github.com"}}.
	Git map[string]GitUpstream `json:"git" yaml:"git"`

	// Auth configures authentication for upstream registries.
	// Keys are absolute URL scopes matched by scheme, host, effective port,
	// and path-segment prefix.
	// Example: "https://npm.pkg.github.com" matches all requests to that host.
	Auth map[string]AuthConfig `json:"auth" yaml:"auth"`
}

// AuthForURL returns the auth config that matches the given URL.
// The longest matching URL scope wins.
func (u *UpstreamConfig) AuthForURL(url string) *AuthConfig {
	if u.Auth == nil {
		return nil
	}
	target, err := parseAuthURL(url)
	if err != nil {
		return nil
	}

	var bestMatch *AuthConfig
	var bestLen int

	for pattern, auth := range u.Auth {
		configured, err := parseAuthURL(pattern)
		if err == nil && authURLMatches(configured, target) && len(pattern) > bestLen {
			a := auth // copy to avoid loop variable capture
			bestMatch = &a
			bestLen = len(pattern)
		}
	}

	return bestMatch
}

// Validate checks upstream authentication URL scopes.
func (u *UpstreamConfig) Validate() error {
	if err := u.validateRepositories(); err != nil {
		return err
	}
	if err := u.applyRepositories(); err != nil {
		return err
	}
	u.addGenericDefaults()
	if err := u.validateAuth(); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.helm", u.Helm); err != nil {
		return err
	}
	if err := validatePackageRoutes("upstream.composer_routes", u.ComposerRoutes); err != nil {
		return err
	}
	if err := validatePackageRoutes("upstream.npm_routes", u.NPMRoutes); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.apk", u.APK); err != nil {
		return err
	}
	if u.APKSnapshots != "" {
		if _, err := parseRetentionDuration("upstream.apk_snapshots", u.APKSnapshots); err != nil {
			return err
		}
	}
	if err := validateNamedUpstreams("upstream.arch", u.Arch); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.freebsd", u.FreeBSD); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.terraform", u.Terraform); err != nil {
		return err
	}
	if err := validateTerraformHostnames(u.Terraform); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.go_sumdbs", u.GoSumDBs); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.oci", u.OCI); err != nil {
		return err
	}
	if err := validateOCIMirrors(u.OCIMirrors, u.OCI); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.generic", u.Generic); err != nil {
		return err
	}
	if err := u.validateGenericArtifacts(); err != nil {
		return err
	}
	if err := u.validateGenericPaths(); err != nil {
		return err
	}
	if err := u.validateGitUpstreams(); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.maven_repositories", u.MavenRepositories); err != nil {
		return err
	}
	for name := range u.MavenRepositories {
		if err := validateMavenRepositoryName(name); err != nil {
			return err
		}
	}
	if err := u.validateMavenRoutes(); err != nil {
		return err
	}
	if err := validateNamedUpstreams("upstream.debian_repositories", u.DebianRepositories); err != nil {
		return err
	}
	for _, name := range debianReservedRepositoryNames {
		if _, found := u.DebianRepositories[name]; found {
			return fmt.Errorf(
				"invalid upstream.debian_repositories name %q: reserved for the upstream.debian archive",
				name,
			)
		}
	}
	return validateRPMRepositoryPaths(u.RPMRepositoryPaths)
}

func validateRPMRepositoryPaths(paths []string) error {
	for _, p := range paths {
		if err := validateRPMRepositoryPath(p); err != nil {
			return fmt.Errorf("invalid upstream.rpm_repository_paths entry %q: %w", p, err)
		}
	}
	return nil
}

// rpmPathPlaceholder matches the placeholders of an RPM repository path.
var rpmPathPlaceholder = regexp.MustCompile(`\{(release|major|arch)\}`)

// validateRPMRepositoryPath checks a path below upstream.rpm: relative,
// without dot segments or a query, and with no placeholders but {release},
// {major} and {arch}.
func validateRPMRepositoryPath(p string) error {
	rest := rpmPathPlaceholder.ReplaceAllString(p, "x")
	switch {
	case p == "":
		return errors.New("empty")
	case strings.HasPrefix(p, "/") || strings.Contains(p, "://"):
		return errors.New("not a path relative to upstream.rpm")
	case strings.ContainsAny(rest, "{}?#\\"):
		return errors.New("only {release}, {major} and {arch} can be replaced, and it can't have a query")
	}
	for _, segment := range strings.Split(p, "/") {
		if segment == "." || segment == ".." {
			return errors.New("dot segments aren't allowed")
		}
	}
	return nil
}

func (u *UpstreamConfig) validateGenericArtifacts() error {
	for name, patterns := range u.GenericArtifacts {
		if _, found := u.Generic[name]; !found {
			return fmt.Errorf("invalid upstream.generic_artifacts name %q: no upstream.generic entry", name)
		}
		for _, pattern := range patterns {
			if _, err := CompileGenericArtifactPattern(pattern); err != nil {
				return fmt.Errorf("invalid upstream.generic_artifacts.%s pattern %q: %w", name, pattern, err)
			}
		}
	}
	return nil
}

// DefaultGenericUpstreams are the generic upstreams upstream.generic_defaults
// adds: GitHub, for release assets and the API calls that find them, and the
// download hosts whose version-pinned paths the generic handler knows.
// Clients write these names into their own configuration, so they stay.
var DefaultGenericUpstreams = map[string]string{
	"github":     "https://github.com",
	"github-api": "https://api.github.com",
	"apache":     "https://archive.apache.org",
	"nodejs":     "https://nodejs.org",
	"golang":     "https://dl.google.com/go",
}

// addGenericDefaults adds the default generic upstreams to Generic when
// GenericDefaults is set, leaving the names that are already configured.
func (u *UpstreamConfig) addGenericDefaults() {
	if !u.GenericDefaults {
		return
	}
	if u.Generic == nil {
		u.Generic = make(map[string]string, len(DefaultGenericUpstreams))
	}
	for name, upstreamURL := range DefaultGenericUpstreams {
		if _, configured := u.Generic[name]; !configured {
			u.Generic[name] = upstreamURL
		}
	}
}

// validateGenericPaths checks upstream.generic_paths patterns. An upstream that
// upstream.auth has credentials for must list its paths, so configuring a
// token does not let everyone who can reach the proxy send any request with
// it, mirroring the repos rule for upstream.git.
func (u *UpstreamConfig) validateGenericPaths() error {
	for name, patterns := range u.GenericPaths {
		if _, found := u.Generic[name]; !found {
			return fmt.Errorf("invalid upstream.generic_paths name %q: no upstream.generic entry", name)
		}
		for _, pattern := range patterns {
			if _, err := path.Match(strings.TrimSuffix(pattern, "/**"), ""); pattern == "" || err != nil {
				return fmt.Errorf("invalid upstream.generic_paths.%s pattern %q", name, pattern)
			}
		}
	}
	for name, upstreamURL := range u.Generic {
		if len(u.GenericPaths[name]) == 0 && u.HasAuthWithin(upstreamURL) {
			return fmt.Errorf("upstream.generic.%s needs upstream.generic_paths.%s: upstream.auth has credentials for %s, "+
				"and everyone who can reach the proxy could send any request with them", name, name, authScopeName(upstreamURL))
		}
	}
	return nil
}

// GenericPathAllowed reports whether p, a request path after
// /generic/{name}/, matches one of an upstream's upstream.generic_paths
// patterns. No patterns allow every path. With patterns, a path holding a
// character the upstream could read as the end of the path or as a different
// path ('%', '?', '#' or a backslash) is refused, so the path that matched is
// the one the upstream sees.
func GenericPathAllowed(patterns []string, p string) bool {
	if len(patterns) == 0 {
		return true
	}
	if strings.ContainsAny(p, `%?#\`) {
		return false
	}
	for _, pattern := range patterns {
		if matchRepoPattern(pattern, p) {
			return true
		}
	}
	return false
}

// applyGitOffline sets Offline on every git upstream when git.offline is
// set, in upstream.git and in upstream.repositories.
func (c *Config) applyGitOffline() {
	if !c.Git.Offline {
		return
	}
	for name, git := range c.Upstream.Git {
		git.Offline = true
		c.Upstream.Git[name] = git
	}
	for _, repo := range c.Upstream.Repositories {
		if repo.Git != nil {
			repo.Git.Offline = true
		}
	}
}

// validateUpstream checks the upstream block, including the one setting in
// it that depends on a top-level option.
func (c *Config) validateUpstream() error {
	// Before the git entries of upstream.repositories are compared with
	// upstream.git, so both sides carry git.offline.
	c.applyGitOffline()
	if err := c.Upstream.Validate(); err != nil {
		return err
	}
	if c.Upstream.GoSumDBsOffline && !c.CacheMetadata {
		return fmt.Errorf("upstream.go_sumdbs_offline requires cache_metadata")
	}
	if c.Upstream.NPMChangeFeed && !c.CacheMetadata {
		return fmt.Errorf("upstream.npm_change_feed requires cache_metadata")
	}
	if c.Upstream.ComposerChangeFeed && !c.CacheMetadata {
		return fmt.Errorf("upstream.composer_change_feed requires cache_metadata")
	}
	return nil
}

// HostedGenericRepository is the /generic/{name}/ path that serves files
// pushed through /api/hosted/generic. While hosted packages are enabled, no
// upstream.generic entry may use it.
const HostedGenericRepository = "hosted"

// CompileGenericArtifactPattern compiles an upstream.generic_artifacts pattern
// so that it only matches a whole path, and checks it has the `version` and
// `file` groups.
func CompileGenericArtifactPattern(pattern string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(`^(?:` + pattern + `)$`)
	if err != nil {
		return nil, err
	}
	for _, group := range []string{"version", "file"} {
		if re.SubexpIndex(group) < 0 {
			return nil, fmt.Errorf("missing (?P<%s>...) group", group)
		}
	}
	return re, nil
}

// mavenGroupRootList lists the first path segments of group IDs on Maven
// Central and Google's Maven repository, one per line.
//
//go:embed maven_group_roots.txt
var mavenGroupRootList string

// mavenGroupRoots are the first segments of group IDs a repository name
// must not take: those in mavenGroupRootList, and generic top-level domains
// group IDs are commonly reversed from.
var mavenGroupRoots = func() map[string]bool {
	roots := map[string]bool{}
	for _, tld := range []string{"app", "biz", "cloud", "com", "dev", "edu", "gov", "info", "int",
		"io", "mil", "name", "net", "org", "pro", "tech", "xyz"} {
		roots[tld] = true
	}
	for line := range strings.Lines(mavenGroupRootList) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			roots[line] = true
		}
	}
	return roots
}()

// mavenRepositoryNamePattern is what a repository name may look like: the
// characters of a group ID segment, which clients send unescaped.
var mavenRepositoryNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// countryCodeLength is the length of a country-code top-level domain.
const countryCodeLength = 2

// validateMavenRepositoryName refuses names that are likely the first
// segment of a group ID. /maven/{name}/ is matched before the default
// repository, so such a name would hide every group under it there:
// a repository named "tools" would take /maven/tools/jackson/... away from
// Maven Central. Names are limited to characters that reach the handler
// unescaped. Paths are case-sensitive, so names are compared as they
// are. Names of two characters or less are refused as country codes. The
// list can't be complete, since group IDs are free-form, so the
// documentation also asks for names that can't be a group root.
func validateMavenRepositoryName(name string) error {
	if !mavenRepositoryNamePattern.MatchString(name) {
		return fmt.Errorf("invalid upstream.maven_repositories name %q: use letters, digits, '.', '_' and '-', "+
			"starting with a letter or digit, so the name works as a URL path segment", name)
	}
	if len(name) <= countryCodeLength {
		return fmt.Errorf("invalid upstream.maven_repositories name %q: names of two characters or less "+
			"could hide country-code group IDs in the default repository", name)
	}
	if mavenGroupRoots[name] {
		return fmt.Errorf("invalid upstream.maven_repositories name %q: it would hide group IDs starting with %q "+
			"in the default repository; use a name such as \"%s-repo\"", name, name, name)
	}
	return nil
}

// mavenRouteDeny is the upstream.maven_routes target that refuses a group.
const mavenRouteDeny = "deny"

// mavenRoutePattern is a groupId prefix: dot-separated segments.
var mavenRoutePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// validateMavenRoutes checks that each route is a groupId prefix mapped to
// "deny" or a named repository, and that no repository name hides a
// routed group: /maven/acme/ and /maven/acme.tools.x/ are repositories,
// never under route acme.tools.
func (u *UpstreamConfig) validateMavenRoutes() error {
	if len(u.MavenRoutes) == 0 {
		return nil
	}
	if err := u.validateMavenUpstreamNesting(); err != nil {
		return err
	}
	if _, ok := u.MavenRepositories[mavenRouteDeny]; ok {
		return fmt.Errorf("invalid upstream.maven_repositories name %q: reserved by upstream.maven_routes", mavenRouteDeny)
	}
	for prefix, target := range u.MavenRoutes {
		if !mavenRoutePattern.MatchString(prefix) {
			return fmt.Errorf("invalid upstream.maven_routes prefix %q: use a groupId prefix such as \"com.example\"", prefix)
		}
		if _, ok := u.MavenRepositories[target]; !ok && target != mavenRouteDeny {
			return fmt.Errorf("invalid upstream.maven_routes.%s: %q is not in upstream.maven_repositories or \"deny\"", prefix, target)
		}
		for name := range u.MavenRepositories {
			// The handler splits on '.' and drops empty segments:
			// repository com..example is read as com.example.
			segments := strings.Join(strings.FieldsFunc(name, func(r rune) bool { return r == '.' }), ".")
			if segmentPrefix(segments, prefix) || segmentPrefix(prefix, segments) {
				return fmt.Errorf("invalid upstream.maven_routes prefix %q: upstream.maven_repositories name %q hides it", prefix, name)
			}
		}
	}
	return nil
}

// validateMavenUpstreamNesting refuses a Maven upstream that lies under
// another: through https://nexus/repository, /maven/releases/com/example/...
// fetches .../repository/releases/com/example/... without matching the
// route for com.example.
func (u *UpstreamConfig) validateMavenUpstreamNesting() error {
	// Empty means the default, as in the handler.
	defaults := Default().Upstream
	upstreams := map[string]string{
		"upstream.maven":                cmp.Or(strings.TrimSpace(u.Maven), defaults.Maven),
		"upstream.gradle_plugin_portal": cmp.Or(strings.TrimSpace(u.GradlePluginPortal), defaults.GradlePluginPortal),
	}
	for name, repositoryURL := range u.MavenRepositories {
		upstreams["upstream.maven_repositories."+name] = repositoryURL
	}
	for field, upstreamURL := range upstreams {
		if _, ok := canonicalURL(upstreamURL); !ok {
			return fmt.Errorf("invalid %s %q: must be an absolute URL when upstream.maven_routes is set", field, upstreamURL)
		}
	}
	for outerField, outer := range upstreams {
		for innerField, inner := range upstreams {
			if outerField != innerField && urlUnder(inner, outer) {
				return fmt.Errorf("invalid %s: it lies under %s, so upstream.maven_routes could be bypassed through it", innerField, outerField)
			}
		}
	}
	return nil
}

// urlUnder reports whether inner lies below outer once both are reduced
// to scheme, host, port and clean path:
// https://nexus.example.com./x/../repository/releases
// lies under https://nexus.example.com:443/repository. The same URL twice
// does not, since it reaches nothing outside itself.
func urlUnder(inner, outer string) bool {
	i, iok := canonicalURL(inner)
	o, ook := canonicalURL(outer)
	if !iok || !ook || i.host != o.host {
		return false
	}
	return i.path != o.path && strings.HasPrefix(i.path, strings.TrimSuffix(o.path, "/")+"/")
}

type canonical struct{ host, path string }

// canonicalURL reduces a URL to "scheme://host:port" and a clean path.
// e.g. "HTTPS://Nexus.example.com./a//b/" -> {"https://nexus.example.com:443", "/a/b"}
func canonicalURL(raw string) (canonical, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return canonical{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	return canonical{scheme + "://" + net.JoinHostPort(host, port), path.Clean("/" + u.Path)}, true
}

// segmentPrefix reports whether a's dot-separated segments start b's:
// "com" and "com.example" start "com.example.app", "com.ex" does not.
func segmentPrefix(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+".")
}

// debianReservedRepositoryNames are the upstream.debian archive's own root
// paths, which a repository of the same name would shadow.
var debianReservedRepositoryNames = []string{"pool", "dists"}

// validateOCIMirrors checks that every upstream.oci_mirrors entry belongs to
// an upstream.oci name and lists bare registry hosts, the form containerd
// sends in the ns query parameter. A host may belong to one upstream only;
// otherwise both prefixes would take it while unprefixed requests silently
// went to one of them.
func validateOCIMirrors(mirrors map[string][]string, upstreams map[string]string) error {
	names := make([]string, 0, len(mirrors))
	for name := range mirrors {
		names = append(names, name)
	}
	sort.Strings(names)
	owners := make(map[string]string)
	for _, name := range names {
		if _, ok := upstreams[name]; !ok {
			return fmt.Errorf("invalid upstream.oci_mirrors name %q: no upstream.oci entry of that name", name)
		}
		for _, host := range mirrors[name] {
			parsed, err := url.Parse("https://" + host)
			if host == "" || err != nil || parsed.Host != host {
				return fmt.Errorf("invalid upstream.oci_mirrors.%s host %q: must be a registry host such as ghcr.io or registry.example:5000", name, host)
			}
			key := ociMirrorHostKey(host)
			if owner, taken := owners[key]; taken && owner != name {
				return fmt.Errorf("invalid upstream.oci_mirrors.%s host %q: already listed for %s", name, host, owner)
			}
			owners[key] = name
		}
	}
	return nil
}

// ociMirrorHostKey normalizes an upstream.oci_mirrors host the way the
// container handler builds its ns lookup keys: lowercase, IPv6 literals in
// brackets, an empty or default https port dropped. Two entries with the same
// key would select the same route.
func ociMirrorHostKey(host string) string {
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		name, port = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), ""
	}
	name = strings.ToLower(name)
	if strings.Contains(name, ":") {
		name = "[" + name + "]"
	}
	if port == "" || port == "443" {
		return name
	}
	return name + ":" + port
}

func validateNamedUpstreams(field string, upstreams map[string]string) error {
	for name, upstreamURL := range upstreams {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
			return fmt.Errorf("invalid %s name %q", field, name)
		}
		if err := validateAbsoluteURL(field+"."+name, upstreamURL); err != nil {
			return err
		}
	}
	return nil
}

// validateTerraformHostnames rejects two registries whose hostnames differ
// only in case, as hostnames are matched case-insensitively and only one of
// them could be served.
func validateTerraformHostnames(registries map[string]string) error {
	seen := make(map[string]string, len(registries))
	for _, hostname := range slices.Sorted(maps.Keys(registries)) {
		key := strings.ToLower(hostname)
		if other, ok := seen[key]; ok {
			return fmt.Errorf("upstream.terraform names %q and %q, the same hostname", other, hostname)
		}
		seen[key] = hostname
	}
	return nil
}

func validatePackageRoutes(field string, routes map[string]string) error {
	for pattern, upstreamURL := range routes {
		if _, err := path.Match(pattern, ""); pattern == "" || err != nil {
			return fmt.Errorf("invalid %s pattern %q", field, pattern)
		}
		if err := validateAbsoluteURL(field+"."+pattern, upstreamURL); err != nil {
			return err
		}
	}
	return nil
}

func parseAuthURL(value string) (*url.URL, error) {
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() || parsed.Hostname() == "" || parsed.Opaque != "" {
		return nil, fmt.Errorf("invalid authentication URL")
	}
	return parsed, nil
}

func authURLMatches(configured, target *url.URL) bool {
	// An upstream resolves dot segments, so /scope/../other would leave the
	// configured path while still matching it by prefix. Real package URLs
	// never contain them, so they get no credentials at all.
	if HasDotSegment(target.Path) {
		return false
	}
	if !strings.EqualFold(configured.Scheme, target.Scheme) ||
		!strings.EqualFold(configured.Hostname(), target.Hostname()) ||
		authURLPort(configured) != authURLPort(target) {
		return false
	}
	if configured.RawQuery != "" && configured.RawQuery != target.RawQuery {
		return false
	}

	configuredPath := strings.TrimSuffix(configured.EscapedPath(), "/")
	if configuredPath == "" {
		return true
	}
	targetPath := strings.TrimSuffix(target.EscapedPath(), "/")
	return targetPath == configuredPath || strings.HasPrefix(targetPath, configuredPath+"/")
}

// HasDotSegment reports whether the URL path p, or p decoded once more, has a
// '.' or '..' segment. Backslashes count as separators, and ";params" are
// ignored, since some upstream servers (Tomcat, Jetty) treat them that way.
func HasDotSegment(p string) bool {
	candidates := []string{p}
	if decoded, err := url.PathUnescape(p); err == nil {
		candidates = append(candidates, decoded)
	}
	for _, candidate := range candidates {
		for segment := range strings.SplitSeq(strings.ReplaceAll(candidate, `\`, "/"), "/") {
			segment, _, _ = strings.Cut(segment, ";")
			if segment == "." || segment == ".." {
				return true
			}
		}
	}
	return false
}

func authURLPort(value *url.URL) string {
	if port := value.Port(); port != "" {
		return port
	}
	if strings.EqualFold(value.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(value.Scheme, "http") {
		return "80"
	}
	return ""
}

// AuthConfig configures authentication for an upstream registry.
type AuthConfig struct {
	// Type is the authentication type: "bearer", "basic", "header", or "ecr".
	Type string `json:"type" yaml:"type"`

	// Token is used for bearer authentication.
	// Can reference environment variables with ${VAR_NAME} syntax.
	Token string `json:"token" yaml:"token"`

	// Username is used for basic authentication.
	Username string `json:"username" yaml:"username"`

	// Password is used for basic authentication.
	// Can reference environment variables with ${VAR_NAME} syntax.
	Password string `json:"password" yaml:"password"`

	// HeaderName is the custom header name (for type "header").
	HeaderName string `json:"header_name" yaml:"header_name"`

	// HeaderValue is the custom header value (for type "header").
	// Can reference environment variables with ${VAR_NAME} syntax.
	HeaderValue string `json:"header_value" yaml:"header_value"`

	// Region is the AWS region for ECR authentication (for type "ecr").
	// If empty, the region is inferred from private ECR registry URLs before
	// falling back to the AWS SDK default region chain.
	Region string `json:"region" yaml:"region"`
}

// Default returns a Config with sensible defaults.
func Default() *Config {
	return &Config{
		Listen:  ":8080",
		BaseURL: DefaultBaseURL,
		Storage: StorageConfig{
			Path:           "./cache/artifacts",
			MaxSize:        "",
			CacheArtifacts: true,
			Retention: RetentionConfig{
				SweepInterval: defaultRetentionSweepIntervalStr,
			},
		},
		Database: DatabaseConfig{
			Driver: "sqlite",
			Path:   "./cache/proxy.db",
		},
		Log: LogConfig{
			Level:  "info",
			Format: "text",
		},
		Upstream: UpstreamConfig{
			NPM:                "https://registry.npmjs.org",
			Cargo:              "https://index.crates.io",
			CargoDownload:      "https://static.crates.io/crates",
			Gem:                "https://rubygems.org",
			Go:                 "https://proxy.golang.org",
			GoVulnDB:           "https://vuln.go.dev",
			OSV:                "https://api.osv.dev/v1",
			Hex:                "https://repo.hex.pm",
			HexAPI:             "https://hex.pm",
			Pub:                "https://pub.dev",
			PyPI:               "https://pypi.org",
			PyPIDownload:       "https://files.pythonhosted.org",
			Maven:              "https://repo1.maven.org/maven2",
			GradlePluginPortal: "https://plugins.gradle.org/m2",
			NuGet:              "https://api.nuget.org",
			NuGetSearch:        "https://azuresearch-usnc.nuget.org",
			Composer:           "https://packagist.org",
			ComposerRepository: "https://repo.packagist.org",
			Conan:              "https://center.conan.io",
			Chef:               DefaultChefUpstream,
			Conda:              "https://conda.anaconda.org",
			CRAN:               "https://cloud.r-project.org",
			Julia:              "https://pkg.julialang.org",
			Swift:              DefaultSwiftUpstream,
			OCIDefault:         "https://registry-1.docker.io",
			Debian:             "http://deb.debian.org/debian",
			RPM:                "https://dl.fedoraproject.org/pub/fedora/linux",
			HomebrewAPI:        "https://formulae.brew.sh/api",
			HomebrewArtifact:   "https://ghcr.io",
		},
		Gradle: GradleConfig{
			BuildCache: GradleBuildCacheConfig{
				ReadOnly:      true,
				MaxUploadSize: defaultGradleMaxUploadSizeStr,
				MaxAge:        "168h",
				MaxSize:       "",
				SweepInterval: defaultGradleSweepIntervalStr,
			},
		},
	}
}

// Load reads configuration from a file (YAML or JSON).
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	cfg, _, err := decodeConfig(path, data)
	return cfg, err
}

func decodeConfig(path string, data []byte) (*Config, string, error) {
	cfg := Default()
	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".json" {
		err := yaml.Unmarshal(data, cfg)
		if err == nil {
			return cfg, "yaml", nil
		}
		if ext == ".yaml" || ext == ".yml" {
			return nil, "", fmt.Errorf("parsing YAML config: %w", safeYAMLError(err))
		}
		cfg = Default()
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		if ext != ".json" {
			return nil, "", fmt.Errorf("parsing config (tried YAML and JSON): %w", err)
		}
		return nil, "", fmt.Errorf("parsing JSON config: %w", err)
	}
	return cfg, "json", nil
}

// setEnvString sets *dst from the named environment variable, leaving it
// untouched if the variable is unset or empty.
func setEnvString(dst *string, key string) {
	if v := os.Getenv(key); v != "" {
		*dst = v
	}
}

// parseEnvBool accepts what strconv.ParseBool does plus yes/no/on/off,
// ignoring case and surrounding space.
func parseEnvBool(v string) (bool, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "yes", "on":
		return true, true
	case "no", "off":
		return false, true
	}
	b, err := strconv.ParseBool(v)
	return b, err == nil
}

// setEnvBool is setEnvString for boolean fields, parsed via parseEnvBool.
// Any other value leaves *dst unchanged and is reported via EnvWarnings.
func (c *Config) setEnvBool(dst *bool, key string) {
	v := os.Getenv(key)
	if v == "" {
		return
	}
	b, ok := parseEnvBool(v)
	if !ok {
		c.envWarnings = append(c.envWarnings, fmt.Sprintf("ignoring %s=%q: not a boolean, keeping %t", key, v, *dst))
		return
	}
	*dst = b
}

// setGradleReadOnlyFromEnv parses strictly: an unrecognised value keeps
// uploads off instead of opening them, and is reported via EnvWarnings.
func (c *Config) setGradleReadOnlyFromEnv() {
	const key = "PROXY_GRADLE_BUILD_CACHE_READ_ONLY"
	v := os.Getenv(key)
	if v == "" {
		return
	}
	readOnly, ok := parseEnvBool(v)
	if !ok {
		c.Gradle.BuildCache.ReadOnly = true
		c.envWarnings = append(c.envWarnings, fmt.Sprintf("ignoring %s=%q: not a boolean, keeping the Gradle build cache read-only", key, v))
		return
	}
	c.Gradle.BuildCache.ReadOnly = readOnly
}

// EnvWarnings returns the environment values LoadFromEnv ignored.
func (c *Config) EnvWarnings() []string {
	return c.envWarnings
}

func setEnvStringSlice(dst *[]string, key string) {
	value := os.Getenv(key)
	if value == "" {
		return
	}
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	if len(items) > 0 {
		*dst = items
	}
}

// LoadFromEnv applies environment variable overrides to a Config.
// Environment variables use the PROXY_ prefix:
//   - PROXY_LISTEN
//   - PROXY_LISTEN_MODE
//   - PROXY_BASE_URL
//   - PROXY_UI_URL
//   - PROXY_STORAGE_PATH
//   - PROXY_STORAGE_MAX_SIZE
//   - PROXY_DATABASE_PATH
//   - PROXY_LOG_LEVEL
//   - PROXY_LOG_FORMAT
//   - PROXY_ACCESS_LOG_PATH
//   - PROXY_TRUST_FORWARDED_FOR
//   - PROXY_UI_REQUEST_SOURCES
//   - PROXY_UPSTREAM_SWIFT
//   - PROXY_HEALTH_STORAGE_PROBE_INTERVAL
func (c *Config) LoadFromEnv() {
	setEnvString(&c.Listen, "PROXY_LISTEN")
	setEnvString(&c.ListenMode, "PROXY_LISTEN_MODE")
	setEnvString(&c.BaseURL, "PROXY_BASE_URL")
	setEnvString(&c.UIBaseURL, "PROXY_UI_URL")
	c.setEnvBool(&c.TrustForwardedFor, "PROXY_TRUST_FORWARDED_FOR")
	c.setEnvBool(&c.UIRequestSources, "PROXY_UI_REQUEST_SOURCES")
	c.setEnvBool(&c.UIFailureDetails, "PROXY_UI_FAILURE_DETAILS")
	setEnvString(&c.Storage.URL, "PROXY_STORAGE_URL")
	setEnvString(&c.Storage.Path, "PROXY_STORAGE_PATH")
	setEnvString(&c.Storage.MaxSize, "PROXY_STORAGE_MAX_SIZE")
	c.setEnvBool(&c.Storage.DirectServe, "PROXY_STORAGE_DIRECT_SERVE")
	setEnvString(&c.Storage.DirectServeTTL, "PROXY_STORAGE_DIRECT_SERVE_TTL")
	setEnvString(&c.Storage.DirectServeBaseURL, "PROXY_STORAGE_DIRECT_SERVE_BASE_URL")
	c.setEnvBool(&c.Storage.CacheArtifacts, "PROXY_STORAGE_CACHE_ARTIFACTS")
	setEnvString(&c.Storage.Retention.Default, "PROXY_STORAGE_RETENTION_DEFAULT")
	setEnvString(&c.Storage.Retention.SweepInterval, "PROXY_STORAGE_RETENTION_SWEEP_INTERVAL")
	setEnvString(&c.Storage.Retention.Metadata, "PROXY_STORAGE_RETENTION_METADATA")
	setEnvString(&c.Database.Driver, "PROXY_DATABASE_DRIVER")
	setEnvString(&c.Database.Path, "PROXY_DATABASE_PATH")
	setEnvString(&c.Database.URL, "PROXY_DATABASE_URL")
	setEnvString(&c.Database.HitFlushInterval, "PROXY_DATABASE_HIT_FLUSH_INTERVAL")
	setEnvString(&c.Log.Level, "PROXY_LOG_LEVEL")
	setEnvString(&c.Log.Format, "PROXY_LOG_FORMAT")
	setEnvString(&c.AccessLog.Path, "PROXY_ACCESS_LOG_PATH")
	setEnvStringSlice(&c.DisabledEcosystems, "PROXY_DISABLED_ECOSYSTEMS")
	setEnvStringSlice(&c.Upstream.AllowPrivateHosts, "PROXY_UPSTREAM_ALLOW_PRIVATE_HOSTS")
	c.setEnvBool(&c.Upstream.AllowLoopback, "PROXY_UPSTREAM_ALLOW_LOOPBACK")
	setEnvString(&c.Upstream.NPM, "PROXY_UPSTREAM_NPM")
	c.setEnvBool(&c.Upstream.NPMFullMetadata, "PROXY_UPSTREAM_NPM_FULL_METADATA")
	c.setEnvBool(&c.Upstream.NPMChangeFeed, "PROXY_UPSTREAM_NPM_CHANGE_FEED")
	c.setEnvBool(&c.Upstream.GoSumDBsOffline, "PROXY_UPSTREAM_GO_SUMDBS_OFFLINE")
	c.setEnvBool(&c.Upstream.GenericDefaults, "PROXY_UPSTREAM_GENERIC_DEFAULTS")
	setEnvString(&c.Upstream.Cargo, "PROXY_UPSTREAM_CARGO")
	setEnvString(&c.Upstream.CargoDownload, "PROXY_UPSTREAM_CARGO_DOWNLOAD")
	setEnvString(&c.Upstream.Gem, "PROXY_UPSTREAM_GEM")
	setEnvString(&c.Upstream.Go, "PROXY_UPSTREAM_GO")
	setEnvString(&c.Upstream.GoVulnDB, "PROXY_UPSTREAM_GO_VULNDB")
	setEnvString(&c.Upstream.OSV, "PROXY_UPSTREAM_OSV")
	setEnvString(&c.Upstream.Hex, "PROXY_UPSTREAM_HEX")
	setEnvString(&c.Upstream.HexAPI, "PROXY_UPSTREAM_HEX_API")
	setEnvString(&c.Upstream.Pub, "PROXY_UPSTREAM_PUB")
	setEnvString(&c.Upstream.PyPI, "PROXY_UPSTREAM_PYPI")
	setEnvString(&c.Upstream.PyPIDownload, "PROXY_UPSTREAM_PYPI_DOWNLOAD")
	setEnvString(&c.Upstream.Maven, "PROXY_UPSTREAM_MAVEN")
	setEnvString(&c.Upstream.GradlePluginPortal, "PROXY_UPSTREAM_GRADLE_PLUGIN_PORTAL")
	setEnvString(&c.Upstream.NuGet, "PROXY_UPSTREAM_NUGET")
	setEnvString(&c.Upstream.NuGetSearch, "PROXY_UPSTREAM_NUGET_SEARCH")
	setEnvString(&c.Upstream.Composer, "PROXY_UPSTREAM_COMPOSER")
	setEnvString(&c.Upstream.ComposerRepository, "PROXY_UPSTREAM_COMPOSER_REPOSITORY")
	c.setEnvBool(&c.Upstream.ComposerChangeFeed, "PROXY_UPSTREAM_COMPOSER_CHANGE_FEED")
	setEnvString(&c.Upstream.Conan, "PROXY_UPSTREAM_CONAN")
	setEnvString(&c.Upstream.Chef, "PROXY_UPSTREAM_CHEF")
	setEnvString(&c.Upstream.Conda, "PROXY_UPSTREAM_CONDA")
	setEnvString(&c.Upstream.CRAN, "PROXY_UPSTREAM_CRAN")
	setEnvString(&c.Upstream.Julia, "PROXY_UPSTREAM_JULIA")
	setEnvString(&c.Upstream.Swift, "PROXY_UPSTREAM_SWIFT")
	setEnvString(&c.Upstream.OCIDefault, "PROXY_UPSTREAM_OCI_DEFAULT")
	setEnvString(&c.Upstream.Debian, "PROXY_UPSTREAM_DEBIAN")
	setEnvString(&c.Upstream.APKSnapshots, "PROXY_UPSTREAM_APK_SNAPSHOTS")
	setEnvString(&c.Upstream.RPM, "PROXY_UPSTREAM_RPM")
	setEnvString(&c.Upstream.HomebrewAPI, "PROXY_UPSTREAM_HOMEBREW_API")
	setEnvString(&c.Upstream.HomebrewArtifact, "PROXY_UPSTREAM_HOMEBREW_ARTIFACT")
	setEnvString(&c.Cooldown.Default, "PROXY_COOLDOWN_DEFAULT")
	c.setEnvBool(&c.Scanning.Enabled, "PROXY_SCANNING_ENABLED")
	c.setEnvBool(&c.Scanning.FailOpen, "PROXY_SCANNING_FAIL_OPEN")
	setEnvString(&c.Scanning.Timeout, "PROXY_SCANNING_TIMEOUT")
	setEnvString(&c.Scanning.SigningKey, "PROXY_SCANNING_SIGNING_KEY")
	setEnvString(&c.Scanning.FetchBaseURL, "PROXY_SCANNING_FETCH_BASE_URL")
	c.setEnvBool(&c.CacheMetadata, "PROXY_CACHE_METADATA")
	c.setEnvBool(&c.MirrorAPI, "PROXY_MIRROR_API")
	c.setEnvBool(&c.CacheDelete, "PROXY_CACHE_DELETE")
	c.setEnvBool(&c.Hosted.Enabled, "PROXY_HOSTED_ENABLED")
	setEnvString(&c.Hosted.Token, "PROXY_HOSTED_TOKEN")
	setEnvString(&c.Hosted.MaxUploadSize, "PROXY_HOSTED_MAX_UPLOAD_SIZE")
	setEnvStringSlice(&c.Hosted.NPMScopes, "PROXY_HOSTED_NPM_SCOPES")
	setEnvStringSlice(&c.Hosted.ComposerVendors, "PROXY_HOSTED_COMPOSER_VENDORS")
	c.setEnvBool(&c.Projects.Enabled, "PROXY_PROJECTS_ENABLED")
	setEnvString(&c.Projects.Token, "PROXY_PROJECTS_TOKEN")
	setEnvString(&c.Projects.MaxAge, "PROXY_PROJECTS_MAX_AGE")
	setEnvString(&c.MetadataTTL, "PROXY_METADATA_TTL")
	setEnvString(&c.MetadataRefreshWait, "PROXY_METADATA_REFRESH_WAIT")
	setEnvString(&c.MetadataStaleMaxAge, "PROXY_METADATA_STALE_MAX_AGE")
	setEnvString(&c.MetadataMaxSize, "PROXY_METADATA_MAX_SIZE")
	setEnvString(&c.MetadataStreamMaxSize, "PROXY_METADATA_STREAM_MAX_SIZE")
	setEnvString(&c.ArtifactMaxSize, "PROXY_ARTIFACT_MAX_SIZE")
	setEnvString(&c.MetadataRewriteCacheSize, "PROXY_METADATA_REWRITE_CACHE_SIZE")
	setEnvString(&c.HTTPTimeout, "PROXY_HTTP_TIMEOUT")
	setEnvString(&c.WriteTimeout, "PROXY_WRITE_TIMEOUT")
	setEnvString(&c.ArtifactTimeout, "PROXY_ARTIFACT_TIMEOUT")
	c.setGradleReadOnlyFromEnv()
	setEnvString(&c.Gradle.BuildCache.MaxUploadSize, "PROXY_GRADLE_BUILD_CACHE_MAX_UPLOAD_SIZE")
	setEnvString(&c.Gradle.BuildCache.MaxAge, "PROXY_GRADLE_BUILD_CACHE_MAX_AGE")
	setEnvString(&c.Gradle.BuildCache.MaxSize, "PROXY_GRADLE_BUILD_CACHE_MAX_SIZE")
	setEnvString(&c.Gradle.BuildCache.SweepInterval, "PROXY_GRADLE_BUILD_CACHE_SWEEP_INTERVAL")
	setEnvString(&c.Health.StorageProbeInterval, "PROXY_HEALTH_STORAGE_PROBE_INTERVAL")
	setEnvString(&c.Git.CacheDir, "PROXY_GIT_CACHE_DIR")
	setEnvString(&c.Git.MaxSize, "PROXY_GIT_MAX_SIZE")
	setEnvString(&c.Git.MaxRepoSize, "PROXY_GIT_MAX_REPO_SIZE")
	setEnvString(&c.Git.RefreshWait, "PROXY_GIT_REFRESH_WAIT")
	setEnvString(&c.Git.StaleMaxAge, "PROXY_GIT_STALE_MAX_AGE")
	setEnvString(&c.Git.WarmMaxIdle, "PROXY_GIT_WARM_MAX_IDLE")
	c.setEnvBool(&c.Git.Offline, "PROXY_GIT_OFFLINE")
}

// validateAbsoluteURL returns an error if value is not a parseable URL with
// both a scheme and host. fieldName is used in the error message.
func validateAbsoluteURL(fieldName, value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid %s: must be an absolute URL", fieldName)
	}
	return nil
}

// Validate checks the configuration for errors.
func (c *Config) Validate() error {
	if err := c.validateListen(); err != nil {
		return err
	}
	if c.BaseURL == "" {
		return fmt.Errorf("base_url is required")
	}
	if c.UIBaseURL == "" {
		c.UIBaseURL = c.BaseURL
	} else if err := validateAbsoluteURL("ui_base_url", c.UIBaseURL); err != nil {
		return err
	}
	if c.Storage.URL == "" && c.Storage.Path == "" {
		return fmt.Errorf("storage.url or storage.path is required")
	}
	switch c.Database.Driver {
	case "sqlite":
		if c.Database.Path == "" {
			return fmt.Errorf("database.path is required for sqlite driver")
		}
	case "postgres":
		if c.Database.URL == "" {
			return fmt.Errorf("database.url is required for postgres driver")
		}
	default:
		return fmt.Errorf("invalid database.driver %q (must be sqlite or postgres)", c.Database.Driver)
	}

	// Validate log level
	switch strings.ToLower(c.Log.Level) {
	case "debug", "info", "warn", "error":
		// OK
	default:
		return fmt.Errorf("invalid log level %q (must be debug, info, warn, or error)", c.Log.Level)
	}

	// Validate log format
	switch strings.ToLower(c.Log.Format) {
	case "text", "json":
		// OK
	default:
		return fmt.Errorf("invalid log format %q (must be text or json)", c.Log.Format)
	}

	// Validate max size if specified
	if c.Storage.MaxSize != "" {
		if _, err := ParseSize(c.Storage.MaxSize); err != nil {
			return fmt.Errorf("invalid storage.max_size: %w", err)
		}
	}

	// Validate direct serve TTL if specified
	if c.Storage.DirectServeTTL != "" {
		if _, err := parseNonNegativeDuration("storage.direct_serve_ttl", c.Storage.DirectServeTTL); err != nil {
			return err
		}
	}

	// Validate direct serve base URL if specified
	if c.Storage.DirectServeBaseURL != "" {
		if err := validateAbsoluteURL("storage.direct_serve_base_url", c.Storage.DirectServeBaseURL); err != nil {
			return err
		}
	}

	if err := c.validateCacheArtifacts(); err != nil {
		return err
	}

	if err := c.validateMetadataTimes(); err != nil {
		return err
	}

	if err := c.validateDownloadSizeLimits(); err != nil {
		return err
	}

	if err := c.validateRequestTimeouts(); err != nil {
		return err
	}

	if err := validateHitFlushInterval(c.Database.HitFlushInterval); err != nil {
		return err
	}

	return c.validateComponents()
}

func (c *Config) validateCacheArtifacts() error {
	if c.Storage.CacheArtifacts {
		return nil
	}
	switch {
	case c.Scanning.Enabled:
		return fmt.Errorf("storage.cache_artifacts: false cannot be combined with scanning.enabled: scanning needs stored artifacts")
	case c.Storage.DirectServe:
		return fmt.Errorf("storage.cache_artifacts: false cannot be combined with storage.direct_serve: no artifacts are stored to redirect to")
	case c.MirrorAPI:
		return fmt.Errorf("storage.cache_artifacts: false cannot be combined with mirror_api: mirrored artifacts would never be served")
	case len(c.Mirror.Schedules) > 0:
		return fmt.Errorf("storage.cache_artifacts: false cannot be combined with mirror.schedules: mirrored artifacts would never be served")
	case c.Mirror.Refresh != nil:
		return fmt.Errorf("storage.cache_artifacts: false cannot be combined with mirror.refresh: mirrored artifacts would never be served")
	case c.Hosted.Enabled:
		return fmt.Errorf("storage.cache_artifacts: false cannot be combined with hosted.enabled: pushed packages would never be served")
	}
	return nil
}

func (c *Config) validateComponents() error {
	if err := c.Cooldown.validateTopLevelDurations(); err != nil {
		return err
	}
	if err := c.Cooldown.ValidateProfiles(); err != nil {
		return err
	}

	if err := validateMetadataRewriteCacheSize(c.MetadataRewriteCacheSize); err != nil {
		return err
	}

	if _, err := c.RetentionRules(retention.Default); err != nil {
		return err
	}

	if _, err := denylist.New(c.Denylist.Entries()); err != nil {
		return err
	}
	if _, err := denylist.NewExemptions(c.Cooldown.ExemptEntries()); err != nil {
		return fmt.Errorf("cooldown.exempt: %w", err)
	}

	if err := c.validateUpstream(); err != nil {
		return err
	}

	if err := c.validateDisabledEcosystems(); err != nil {
		return err
	}

	if err := c.Health.Validate(); err != nil {
		return err
	}

	if err := c.Scanning.Validate(); err != nil {
		return err
	}

	if err := c.Hosted.Validate(); err != nil {
		return err
	}
	if _, reserved := c.Upstream.Generic[HostedGenericRepository]; reserved && c.Hosted.Enabled {
		return fmt.Errorf("invalid upstream.generic name %q: reserved for pushed files at /generic/%s/ when hosted.enabled is set",
			HostedGenericRepository, HostedGenericRepository)
	}

	if err := c.Projects.Validate(); err != nil {
		return err
	}

	if err := c.Mirror.Validate(); err != nil {
		return err
	}

	if err := c.Git.Validate(); err != nil {
		return err
	}

	if err := c.Hex.Signing.Validate(); err != nil {
		return err
	}
	return c.Gradle.BuildCache.Validate()
}

// Validate checks the /health configuration. An unset interval is allowed
// (the cache uses its default); explicit values must parse and be non-negative.
func (h *HealthConfig) Validate() error {
	if h.StorageProbeInterval == "" || h.StorageProbeInterval == "0" {
		return nil
	}
	d, err := time.ParseDuration(h.StorageProbeInterval)
	if err != nil {
		return fmt.Errorf("invalid health.storage_probe_interval %q: %w", h.StorageProbeInterval, err)
	}
	if d < 0 {
		return fmt.Errorf("invalid health.storage_probe_interval %q: must be non-negative", h.StorageProbeInterval)
	}
	return nil
}

// Validate checks Gradle build cache settings, applying the default upload
// size if unset.
func (g *GradleBuildCacheConfig) Validate() error {
	if g.MaxUploadSize == "" {
		g.MaxUploadSize = defaultGradleMaxUploadSizeStr
	}
	uploadSize, err := ParseSize(g.MaxUploadSize)
	if err != nil {
		return fmt.Errorf("invalid gradle.build_cache.max_upload_size: %w", err)
	}
	if uploadSize <= 0 {
		return fmt.Errorf("invalid gradle.build_cache.max_upload_size %q: must be > 0", g.MaxUploadSize)
	}

	if g.MaxAge != "" && g.MaxAge != "0" {
		if _, err := parseRetentionDuration("gradle.build_cache.max_age", g.MaxAge); err != nil {
			return err
		}
	}

	if g.MaxSize != "" {
		if _, err := ParseSize(g.MaxSize); err != nil {
			return fmt.Errorf("invalid gradle.build_cache.max_size: %w", err)
		}
	}

	if g.SweepInterval != "" {
		d, err := time.ParseDuration(g.SweepInterval)
		if err != nil {
			return fmt.Errorf("invalid gradle.build_cache.sweep_interval %q: %w", g.SweepInterval, err)
		}
		if d <= 0 {
			return fmt.Errorf("invalid gradle.build_cache.sweep_interval %q: must be > 0", g.SweepInterval)
		}
	}

	return nil
}

const (
	defaultMetadataTTL                   = 5 * time.Minute  //nolint:mnd // sensible default
	defaultMetadataStaleMaxAge           = 24 * time.Hour   //nolint:mnd // sensible default
	defaultDirectServeTTL                = 15 * time.Minute //nolint:mnd // sensible default
	defaultWriteTimeout                  = 5 * time.Minute
	defaultArtifactTimeout               = 5 * time.Minute
	defaultHTTPTimeout                   = 30 * time.Second //nolint:mnd // sensible default
	defaultHitFlushInterval              = time.Second
	defaultMetadataMaxSize               = 100 << 20
	defaultMetadataStreamMaxSize         = 1 << 30
	defaultMetadataRewriteCacheSize      = 256 << 20
	defaultGradleBuildCacheMaxUploadSize = 100 << 20
	defaultGradleBuildCacheSweepInterval = 10 * time.Minute
	defaultGradleMaxUploadSizeStr        = "100MB"
	defaultGradleSweepIntervalStr        = "10m"
	defaultRetentionSweepInterval        = 10 * time.Minute
	defaultRetentionSweepIntervalStr     = "10m"
	minRetentionSweepInterval            = time.Minute
	maxDurationDays                      = 36500
	defaultScanningTimeoutStr            = "30s"
)

// ParseMaxSize returns the maximum cache size in bytes.
// Returns 0 if unset or explicitly disabled (meaning unlimited).
func (c *Config) ParseMaxSize() int64 {
	if c.Storage.MaxSize == "" || c.Storage.MaxSize == "0" {
		return 0
	}
	size, err := ParseSize(c.Storage.MaxSize)
	if err != nil {
		return 0
	}
	return size
}

func (c *Config) validateRequestTimeouts() error {
	for _, timeout := range []struct{ field, value string }{
		{"http_timeout", c.HTTPTimeout},
		{"write_timeout", c.WriteTimeout},
		{"artifact_timeout", c.ArtifactTimeout},
	} {
		if err := validateRequestTimeout(timeout.field, timeout.value); err != nil {
			return err
		}
	}

	return nil
}

func validateRequestTimeout(field, s string) error {
	if s == "" || s == "0" {
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid %s %q: %w", field, s, err)
	}
	if d < 0 {
		return fmt.Errorf("invalid %s %q: must be non-negative", field, s)
	}
	return nil
}

func validateMetadataMaxSize(name, s string) error {
	if s == "" {
		return nil
	}
	size, err := ParseSize(s)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", name, err)
	}
	if size <= 0 {
		return fmt.Errorf("invalid %s %q: must be positive", name, s)
	}
	return nil
}

func (c *Config) validateDownloadSizeLimits() error {
	if err := validateMetadataMaxSize("metadata_max_size", c.MetadataMaxSize); err != nil {
		return err
	}
	if err := validateMetadataMaxSize("metadata_stream_max_size", c.MetadataStreamMaxSize); err != nil {
		return err
	}
	return validateArtifactMaxSize(c.ArtifactMaxSize)
}

func validateArtifactMaxSize(s string) error {
	if s == "" {
		return nil
	}
	size, err := ParseSize(s)
	if err != nil {
		return fmt.Errorf("invalid artifact_max_size: %w", err)
	}
	if size < 0 {
		return fmt.Errorf("invalid artifact_max_size %q: must not be negative", s)
	}
	return nil
}

func validateMetadataRewriteCacheSize(s string) error {
	if s == "" || s == "0" {
		return nil
	}
	size, err := ParseSize(s)
	if err != nil {
		return fmt.Errorf("invalid metadata_rewrite_cache_size: %w", err)
	}
	if size < 0 {
		return fmt.Errorf("invalid metadata_rewrite_cache_size %q: must not be negative", s)
	}
	return nil
}

// ParseMetadataRewriteCacheSize returns how many bytes of rewritten metadata
// to keep in memory. Returns 256MB if unset or invalid, 0 if disabled.
func (c *Config) ParseMetadataRewriteCacheSize() int64 {
	if c.MetadataRewriteCacheSize == "" {
		return defaultMetadataRewriteCacheSize
	}
	if c.MetadataRewriteCacheSize == "0" {
		return 0
	}
	size, err := ParseSize(c.MetadataRewriteCacheSize)
	if err != nil || size < 0 {
		return defaultMetadataRewriteCacheSize
	}
	return size
}

// ParseMetadataMaxSize returns the maximum metadata response size in bytes.
// Returns 100MB if unset or invalid.
func (c *Config) ParseMetadataMaxSize() int64 {
	if c.MetadataMaxSize == "" {
		return defaultMetadataMaxSize
	}
	size, err := ParseSize(c.MetadataMaxSize)
	if err != nil || size <= 0 {
		return defaultMetadataMaxSize
	}
	return size
}

// ParseMetadataStreamMaxSize returns the size limit for metadata streamed
// into storage in bytes. Returns 1GB if unset or invalid.
func (c *Config) ParseMetadataStreamMaxSize() int64 {
	if c.MetadataStreamMaxSize == "" {
		return defaultMetadataStreamMaxSize
	}
	size, err := ParseSize(c.MetadataStreamMaxSize)
	if err != nil || size <= 0 {
		return defaultMetadataStreamMaxSize
	}
	return size
}

// ParseArtifactMaxSize returns the artifact size limit in bytes, or 0 for
// no limit.
func (c *Config) ParseArtifactMaxSize() int64 {
	if c.ArtifactMaxSize == "" {
		return 0
	}
	size, err := ParseSize(c.ArtifactMaxSize)
	if err != nil || size < 0 {
		return 0
	}
	return size
}

// ParseHTTPTimeout returns the upstream HTTP client timeout.
// Returns 30s if unset, 0 (no timeout) if explicitly set to "0".
func (c *Config) ParseHTTPTimeout() time.Duration {
	return parseRequestTimeout(c.HTTPTimeout, defaultHTTPTimeout)
}

// ParseWriteTimeout returns the response write timeout, defaulting to 5m.
// An explicit zero disables the timeout.
func (c *Config) ParseWriteTimeout() time.Duration {
	return parseRequestTimeout(c.WriteTimeout, defaultWriteTimeout)
}

// ParseArtifactTimeout returns the upstream artifact download timeout for
// serving requests, defaulting to 5m. An explicit zero disables the timeout.
func (c *Config) ParseArtifactTimeout() time.Duration {
	return parseRequestTimeout(c.ArtifactTimeout, defaultArtifactTimeout)
}

func parseRequestTimeout(value string, fallback time.Duration) time.Duration {
	if value == "" {
		return fallback
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return fallback
	}
	return d
}

func validateHitFlushInterval(s string) error {
	if s == "" || s == "0" {
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid database.hit_flush_interval %q: %w", s, err)
	}
	if d < 0 {
		return fmt.Errorf("invalid database.hit_flush_interval %q: must be non-negative", s)
	}
	return nil
}

// ParseHitFlushInterval returns how often batched cache hits are written.
// Returns 1 second if unset or invalid, 0 if explicitly disabled.
func (c *Config) ParseHitFlushInterval() time.Duration {
	if c.Database.HitFlushInterval == "" {
		return defaultHitFlushInterval
	}
	if c.Database.HitFlushInterval == "0" {
		return 0
	}
	d, err := time.ParseDuration(c.Database.HitFlushInterval)
	if err != nil || d < 0 {
		return defaultHitFlushInterval
	}
	return d
}

func (c *Config) validateMetadataTimes() error {
	if c.MetadataTTL != "" && c.MetadataTTL != "0" {
		if _, err := parseNonNegativeDuration("metadata_ttl", c.MetadataTTL); err != nil {
			return err
		}
	}
	if c.MetadataStaleMaxAge != "" {
		if _, err := parseNonNegativeDuration("metadata_stale_max_age", c.MetadataStaleMaxAge); err != nil {
			return err
		}
	}
	if c.MetadataRefreshWait == "" {
		return nil
	}
	if _, err := parseNonNegativeDuration("metadata_refresh_wait", c.MetadataRefreshWait); err != nil {
		return err
	}
	if !c.CacheMetadata {
		return fmt.Errorf("metadata_refresh_wait requires cache_metadata")
	}
	return nil
}

// ParseMetadataRefreshWait returns how long a request for cached metadata
// past its TTL waits for upstream, and how old a copy may be served after
// that. maxAge is 0 when metadata_refresh_wait is unset, and every such
// request waits for upstream. Validate must run first.
func (c *Config) ParseMetadataRefreshWait() (wait, maxAge time.Duration) {
	if c.MetadataRefreshWait == "" {
		return 0, 0
	}
	wait, _ = time.ParseDuration(c.MetadataRefreshWait)
	maxAge = defaultMetadataStaleMaxAge
	if c.MetadataStaleMaxAge != "" {
		maxAge, _ = time.ParseDuration(c.MetadataStaleMaxAge)
	}
	return wait, maxAge
}

// ParseMetadataTTL returns the metadata TTL duration.
// Returns 5 minutes if unset, 0 if explicitly disabled.
func (c *Config) ParseMetadataTTL() time.Duration {
	if c.MetadataTTL == "" {
		return defaultMetadataTTL
	}
	if c.MetadataTTL == "0" {
		return 0
	}
	d, err := time.ParseDuration(c.MetadataTTL)
	if err != nil {
		return defaultMetadataTTL
	}
	return d
}

// ParseGradleBuildCacheMaxUploadSize returns the max accepted PUT body size.
// Defaults to 100MB if unset or invalid.
func (c *Config) ParseGradleBuildCacheMaxUploadSize() int64 {
	if c.Gradle.BuildCache.MaxUploadSize == "" {
		return defaultGradleBuildCacheMaxUploadSize
	}
	size, err := ParseSize(c.Gradle.BuildCache.MaxUploadSize)
	if err != nil || size <= 0 {
		return defaultGradleBuildCacheMaxUploadSize
	}
	return size
}

// ParseAPKSnapshots returns how long earlier Alpine APK indexes are kept
// after upstream replaced them. Returns 0 when snapshots are disabled or the
// value is invalid.
func (c *Config) ParseAPKSnapshots() time.Duration {
	if c.Upstream.APKSnapshots == "" {
		return 0
	}
	d, err := parseDayDuration(c.Upstream.APKSnapshots)
	if err != nil || d < 0 {
		return 0
	}
	return d
}

// ParseGradleBuildCacheMaxAge returns age-based eviction threshold.
// Returns 0 when disabled or invalid.
func (c *Config) ParseGradleBuildCacheMaxAge() time.Duration {
	if c.Gradle.BuildCache.MaxAge == "" || c.Gradle.BuildCache.MaxAge == "0" {
		return 0
	}
	d, err := parseDayDuration(c.Gradle.BuildCache.MaxAge)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// ParseGradleBuildCacheMaxSize returns total-size cap in bytes.
// Returns 0 when disabled or invalid.
func (c *Config) ParseGradleBuildCacheMaxSize() int64 {
	if c.Gradle.BuildCache.MaxSize == "" || c.Gradle.BuildCache.MaxSize == "0" {
		return 0
	}
	size, err := ParseSize(c.Gradle.BuildCache.MaxSize)
	if err != nil || size <= 0 {
		return 0
	}
	return size
}

// ParseGradleBuildCacheSweepInterval returns eviction sweep cadence.
// Defaults to 10m if unset or invalid.
func (c *Config) ParseGradleBuildCacheSweepInterval() time.Duration {
	if c.Gradle.BuildCache.SweepInterval == "" {
		return defaultGradleBuildCacheSweepInterval
	}
	d, err := time.ParseDuration(c.Gradle.BuildCache.SweepInterval)
	if err != nil || d <= 0 {
		return defaultGradleBuildCacheSweepInterval
	}
	return d
}

// ParseDirectServeTTL returns the presigned URL expiry duration.
// Returns 15 minutes if unset.
func (c *Config) ParseDirectServeTTL() time.Duration {
	if c.Storage.DirectServeTTL == "" {
		return defaultDirectServeTTL
	}
	d, err := time.ParseDuration(c.Storage.DirectServeTTL)
	if err != nil {
		return defaultDirectServeTTL
	}
	return d
}

// ParseSize parses a human-readable size string (e.g., "10GB", "500MiB").
// KB, MB, GB and TB are powers of 1024, the same as KiB, MiB, GiB and TiB.
// Returns the size in bytes.
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" || s == "0" {
		return 0, nil
	}

	// Check suffixes in order of length (longest first) to avoid partial matches
	suffixes := []struct {
		suffix string
		mult   int64
	}{
		{"TIB", 1024 * 1024 * 1024 * 1024},
		{"GIB", 1024 * 1024 * 1024},
		{"MIB", 1024 * 1024},
		{"KIB", 1024},
		{"TB", 1024 * 1024 * 1024 * 1024},
		{"GB", 1024 * 1024 * 1024},
		{"MB", 1024 * 1024},
		{"KB", 1024},
		{"T", 1024 * 1024 * 1024 * 1024},
		{"G", 1024 * 1024 * 1024},
		{"M", 1024 * 1024},
		{"K", 1024},
		{"B", 1},
	}

	for _, s2 := range suffixes {
		if numStr, ok := strings.CutSuffix(s, s2.suffix); ok {
			num, err := strconv.ParseFloat(numStr, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid number %q", numStr)
			}
			// The comparisons also reject NaN.
			size := num * float64(s2.mult)
			if !(size >= 0 && size < math.MaxInt64) {
				return 0, fmt.Errorf("invalid size %q: must be between 0 and %d bytes", s, int64(math.MaxInt64))
			}
			// max_size 0 means unlimited, so don't let a tiny size become 0.
			if num != 0 && int64(size) == 0 {
				return 0, fmt.Errorf("invalid size %q: less than one byte", s)
			}
			return int64(size), nil
		}
	}

	// Try parsing as plain number (bytes)
	num, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	if num < 0 {
		return 0, fmt.Errorf("invalid size %q: must not be negative", s)
	}
	return num, nil
}

// Header returns the HTTP header name and value for this auth config.
// Returns empty strings if the config is invalid or incomplete.
func (a *AuthConfig) Header() (name, value string) {
	switch strings.ToLower(a.Type) {
	case "bearer":
		token := expandEnv(a.Token)
		if token == "" {
			return "", ""
		}
		return "Authorization", "Bearer " + token

	case "basic":
		username := expandEnv(a.Username)
		password := expandEnv(a.Password)
		if username == "" {
			return "", ""
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		return "Authorization", "Basic " + encoded

	case "header":
		name := a.HeaderName
		value := expandEnv(a.HeaderValue)
		if name == "" {
			return "", ""
		}
		return name, value

	default:
		return "", ""
	}
}

func (u *UpstreamConfig) validateAuth() error {
	for pattern, auth := range u.Auth {
		if _, err := parseAuthURL(pattern); err != nil {
			return fmt.Errorf("invalid upstream.auth URL %q: %w", authScopeName(pattern), err)
		}
		switch strings.ToLower(auth.Type) {
		case "bearer", "basic", "header", "ecr":
		default:
			return fmt.Errorf("invalid upstream.auth %q: unknown type %q, must be bearer, basic, header or ecr", authScopeName(pattern), auth.Type)
		}
	}
	return nil
}

// authScopeName returns an upstream.auth scope for a message, without the
// user information and query a scope can carry credentials in.
func authScopeName(pattern string) string {
	parsed, err := url.Parse(pattern)
	if err != nil {
		return "(invalid URL)"
	}
	return (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path, RawPath: parsed.RawPath}).String()
}

// An ECR entry gets its credentials from AWS.
func (u *UpstreamConfig) authWithoutCredentials() []string {
	var scopes []string
	for pattern, auth := range u.Auth {
		if strings.EqualFold(auth.Type, "ecr") {
			continue
		}
		if name, value := auth.Header(); name == "" || value == "" {
			scopes = append(scopes, authScopeName(pattern))
		}
	}
	slices.Sort(scopes)
	return scopes
}

// expandEnv expands ${VAR_NAME} references in a string.
func expandEnv(s string) string {
	return os.Expand(s, os.Getenv)
}
