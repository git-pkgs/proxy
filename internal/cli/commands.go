package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/database"
	_ "github.com/git-pkgs/proxy/internal/database/drivers"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/proxy/internal/memlimit"
	"github.com/git-pkgs/proxy/internal/mirror"
	"github.com/git-pkgs/proxy/internal/server"
	"github.com/git-pkgs/proxy/internal/storage"
	"github.com/git-pkgs/proxy/internal/storage/backend"
)

const (
	defaultTopN              = 10
	defaultMirrorConcurrency = 4
)

const serveEnvHelp = `Environment Variables:
  PROXY_LISTEN           Listen address, or unix:/path for a Unix socket
  PROXY_LISTEN_MODE      Permissions of the Unix socket (default 0660)
  PROXY_BASE_URL         Public URL
  PROXY_STORAGE_URL      Storage URL (file:// or s3://)
  PROXY_STORAGE_PATH     Storage directory (deprecated)
  PROXY_DATABASE_DRIVER  Database driver (sqlite or postgres)
  PROXY_DATABASE_PATH    SQLite database file
  PROXY_DATABASE_URL     PostgreSQL connection URL
  PROXY_LOG_LEVEL        Log level
  PROXY_LOG_FORMAT       Log format
  PROXY_ACCESS_LOG_PATH  JSONL access log path
  PROXY_UPSTREAM_ALLOW_PRIVATE_HOSTS  Comma-separated private upstream hosts
  PROXY_UPSTREAM_ALLOW_LOOPBACK       Permit loopback upstreams and redirects
  PROXY_UPSTREAM_NPM                  npm registry upstream URL
  PROXY_UPSTREAM_CARGO                Cargo index upstream URL
  PROXY_UPSTREAM_CARGO_DOWNLOAD       Cargo download upstream URL
  PROXY_UPSTREAM_GEM                  RubyGems upstream URL
  PROXY_UPSTREAM_GO                   Go module proxy upstream URL
  PROXY_UPSTREAM_GO_VULNDB            Go vulnerability database URL
  PROXY_UPSTREAM_OSV                  OSV vulnerability API URL
  PROXY_UPSTREAM_HEX                  Hex repository upstream URL
  PROXY_UPSTREAM_HEX_API              Hex API upstream URL
  PROXY_UPSTREAM_PUB                  pub registry upstream URL
  PROXY_UPSTREAM_PYPI                 PyPI index and API upstream URL
  PROXY_UPSTREAM_PYPI_DOWNLOAD        PyPI download upstream URL
  PROXY_UPSTREAM_MAVEN                Maven repository upstream URL
  PROXY_UPSTREAM_GRADLE_PLUGIN_PORTAL Gradle Plugin Portal upstream URL
  PROXY_UPSTREAM_NUGET                NuGet API upstream URL
  PROXY_UPSTREAM_NUGET_SEARCH         NuGet search upstream URL
  PROXY_UPSTREAM_COMPOSER             Packagist API upstream URL
  PROXY_UPSTREAM_COMPOSER_REPOSITORY  Packagist repository upstream URL
  PROXY_UPSTREAM_CONAN                Conan registry upstream URL
  PROXY_UPSTREAM_CHEF                 Chef Supermarket upstream URL
  PROXY_UPSTREAM_CONDA                Conda channel upstream URL
  PROXY_UPSTREAM_CRAN                 CRAN mirror upstream URL
  PROXY_UPSTREAM_JULIA                Julia package server upstream URL
  PROXY_UPSTREAM_SWIFT                Swift Package Registry upstream URL
  PROXY_UPSTREAM_OCI_DEFAULT          Default OCI registry upstream URL
  PROXY_UPSTREAM_DEBIAN               Debian repository upstream URL
  PROXY_UPSTREAM_RPM                  RPM repository upstream URL
  PROXY_GRADLE_BUILD_CACHE_READ_ONLY       Set false to allow Gradle PUT uploads (default true)
  PROXY_GRADLE_BUILD_CACHE_MAX_UPLOAD_SIZE Max Gradle PUT request body size
  PROXY_GRADLE_BUILD_CACHE_MAX_AGE         Gradle cache max age eviction
  PROXY_GRADLE_BUILD_CACHE_MAX_SIZE        Gradle cache max total size
  PROXY_GRADLE_BUILD_CACHE_SWEEP_INTERVAL  Gradle cache eviction sweep interval
  PROXY_HEALTH_STORAGE_PROBE_INTERVAL      Storage health probe cache interval
`

type serveOptions struct {
	configPath, listen, baseURL, storageURL, storagePath string
	databaseDriver, databasePath, databaseURL            string
	logLevel, logFormat, accessLogPath                   string
	controlSocket                                        string
	version, test, dump, quiet                           bool
}

func newServeCmd(build Build) *cobra.Command {
	opts := &serveOptions{}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the proxy server",
		Long:  "Start the proxy server.\n\n" + serveEnvHelp,
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.test || opts.dump {
				if err := cobra.NoArgs(cmd, args); err != nil {
					return err
				}
				return inspectConfig(opts)
			}
			if opts.quiet {
				return fmt.Errorf("--quiet requires --test or --dump")
			}
			return runServe(opts, build)
		},
	}
	opts.addFlags(cmd)
	controlFlag(cmd, &opts.controlSocket)
	fs := cmd.Flags()
	fs.BoolVarP(&opts.test, "test", "t", false, "Check configuration and exit")
	fs.BoolVarP(&opts.dump, "dump", "T", false, "Check and print redacted configuration and exit")
	fs.BoolVar(&opts.version, "version", false, "Print version and exit")
	return cmd
}

func (opts *serveOptions) addFlags(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVarP(&opts.quiet, "quiet", "q", false, "Suppress non-error diagnostics during configuration checks")
	fs.StringVarP(&opts.configPath, "config", "c", "", "Path to configuration file (YAML or JSON)")
	fs.StringVar(&opts.listen, "listen", "", "Address to listen on, or unix:/path for a Unix socket")
	fs.StringVar(&opts.baseURL, "base-url", "", "Public URL of this proxy")
	fs.StringVar(&opts.storageURL, "storage-url", "", "Storage URL (file:// or s3://)")
	fs.StringVar(&opts.storagePath, "storage-path", "", "Path to artifact storage directory (deprecated, use --storage-url)")
	fs.StringVar(&opts.databaseDriver, "database-driver", "", "Database driver: sqlite or postgres")
	fs.StringVar(&opts.databasePath, "database-path", "", "Path to SQLite database file")
	fs.StringVar(&opts.databaseURL, "database-url", "", "PostgreSQL connection URL")
	fs.StringVar(&opts.logLevel, "log-level", "", "Log level: debug, info, warn, error")
	fs.StringVar(&opts.logFormat, "log-format", "", "Log format: text, json")
	fs.StringVar(&opts.accessLogPath, "access-log", "", "Path to the JSONL access log")
}

func runServe(opts *serveOptions, build Build) error {
	if opts.version {
		fmt.Printf("proxy %s (%s)\n", build.Version, build.Commit)
		return nil
	}

	cfg, err := loadServeConfig(opts, false)
	if err != nil {
		return err
	}

	// Setup logger
	logger := setupLogger(cfg.Log.Level, cfg.Log.Format)
	memlimit.Apply(logger)

	var listener net.Listener
	if opts.controlSocket != "" {
		listener, err = listenControl(opts.controlSocket)
		if err != nil {
			return fmt.Errorf("control socket: %w", err)
		}
		defer func() { _ = listener.Close() }()
	}

	// The server binds a TCP address itself; a Unix socket is bound here.
	var serveListeners []net.Listener
	if path, ok := cfg.UnixSocket(); ok {
		ln, err := listenUnix(path, cfg.SocketMode())
		if err != nil {
			return fmt.Errorf("listen socket: %w", err)
		}
		defer func() { _ = ln.Close() }()
		serveListeners = append(serveListeners, ln)
	}

	// Create and start server
	srv, err := server.New(cfg, logger, server.BuildInfo{
		Version: build.Version,
		Commit:  build.Commit,
	})
	if err != nil {
		return fmt.Errorf("failed to create server: %w", err)
	}

	control := &configControl{
		opts: opts, active: *cfg, srv: srv, logger: logger,
		quit: make(chan net.Conn), stopped: make(chan struct{}),
	}
	if listener != nil {
		go control.serve(listener)
	}
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	defer signal.Stop(hupCh)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hupCh:
				logger.Info("received SIGHUP, reloading configuration", "config", opts.configPath)
				control.run("sighup", time.Time{})
			}
		}
	}()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(serveListeners...) }()
	var quit net.Conn
	select {
	case <-ctx.Done():
		logger.Info("received shutdown signal")
	case quit = <-control.quit:
		logger.Info("received quit command")
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("server error: %w", err)
		}
		return nil
	}
	close(control.stopped)
	if listener != nil {
		_ = listener.Close()
	}
	control.mu.Lock()
	defer control.mu.Unlock()
	err = srv.Shutdown(context.Background())
	if quit != nil {
		reply := controlReply{Message: "Proxy shut down.\n"}
		if err != nil {
			reply = controlReply{Error: err.Error()}
		}
		control.reply(quit, reply)
	}
	return err
}

// loadServeConfig loads serve's configuration: the file, then environment
// variables, then command line flags, which take priority. The result has
// passed Validate.
func loadServeConfig(opts *serveOptions, strict bool) (*config.Config, error) {
	var cfg *config.Config
	var err error
	if strict && opts.configPath != "" {
		cfg, err = config.LoadStrict(opts.configPath)
	} else {
		cfg, err = loadConfig(opts.configPath)
	}
	if err != nil {
		return nil, fmt.Errorf("error loading config: %w", err)
	}

	// Apply environment variables
	cfg.LoadFromEnv()

	// Apply command line flags (highest priority)
	if opts.listen != "" {
		cfg.Listen = opts.listen
	}
	if opts.baseURL != "" {
		cfg.BaseURL = opts.baseURL
	}
	if opts.storageURL != "" {
		cfg.Storage.URL = opts.storageURL
	}
	if opts.storagePath != "" {
		cfg.Storage.Path = opts.storagePath //nolint:staticcheck // backwards compat
	}
	if opts.databaseDriver != "" {
		cfg.Database.Driver = opts.databaseDriver
	}
	if opts.databasePath != "" {
		cfg.Database.Path = opts.databasePath
	}
	if opts.databaseURL != "" {
		cfg.Database.URL = opts.databaseURL
	}
	if opts.logLevel != "" {
		cfg.Log.Level = opts.logLevel
	}
	if opts.logFormat != "" {
		cfg.Log.Format = opts.logFormat
	}
	if opts.accessLogPath != "" {
		cfg.AccessLog.Path = opts.accessLogPath
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

type statsOptions struct {
	databaseDriver, databasePath, databaseURL string
	asJSON                                    bool
	popular, recent                           int
}

func newStatsCmd() *cobra.Command {
	opts := &statsOptions{}
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Show cache statistics",
		Args:  cobra.ArbitraryArgs,
		Run:   func(*cobra.Command, []string) { runStats(opts) },
	}
	fs := cmd.Flags()
	fs.StringVar(&opts.databaseDriver, "database-driver", "sqlite", "Database driver: sqlite or postgres")
	fs.StringVar(&opts.databasePath, "database-path", "./cache/proxy.db", "Path to SQLite database file")
	fs.StringVar(&opts.databaseURL, "database-url", "", "PostgreSQL connection URL")
	fs.BoolVar(&opts.asJSON, "json", false, "Output as JSON")
	fs.IntVar(&opts.popular, "popular", defaultTopN, "Show top N most popular packages")
	fs.IntVar(&opts.recent, "recent", defaultTopN, "Show N recently cached packages")
	return cmd
}

func runStats(opts *statsOptions) {
	// Apply environment overrides
	if v := os.Getenv("PROXY_DATABASE_DRIVER"); v != "" {
		opts.databaseDriver = v
	}
	if v := os.Getenv("PROXY_DATABASE_PATH"); v != "" {
		opts.databasePath = v
	}
	if v := os.Getenv("PROXY_DATABASE_URL"); v != "" {
		opts.databaseURL = v
	}

	// Open database
	var db *database.DB
	var err error

	switch opts.databaseDriver {
	case "postgres":
		if opts.databaseURL == "" {
			fmt.Fprintf(os.Stderr, "database-url is required for postgres driver\n")
			os.Exit(1)
		}
		db, err = database.OpenPostgres(opts.databaseURL)
	default:
		if _, statErr := os.Stat(opts.databasePath); os.IsNotExist(statErr) {
			fmt.Fprintf(os.Stderr, "database not found: %s\n", opts.databasePath)
			fmt.Fprintf(os.Stderr, "run 'proxy serve' first to create the database\n")
			os.Exit(1)
		}
		db, err = database.Open(opts.databasePath)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error opening database: %v\n", err)
		os.Exit(1)
	}

	if err := printStats(db, opts.popular, opts.recent, opts.asJSON); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

type mirrorOptions struct {
	configPath, storageURL                    string
	databaseDriver, databasePath, databaseURL string
	sbomPath, platforms, repository           string
	concurrency                               int
	dryRun, latest                            bool
}

func newMirrorCmd() *cobra.Command {
	opts := &mirrorOptions{}
	cmd := &cobra.Command{
		Use:   "mirror [purl...]",
		Short: "Pre-populate cache from PURLs, SBOMs, or registries",
		Example: `  proxy mirror pkg:npm/lodash@4.17.21
  proxy mirror --sbom sbom.cdx.json
  proxy mirror pkg:npm/lodash  # all versions
  proxy mirror --latest pkg:npm/lodash  # newest version
  proxy mirror --platform linux/amd64 pkg:docker/library/alpine@3.20
  proxy mirror --repository corp pkg:pypi/demo@1.0.0`,
		Run: func(cmd *cobra.Command, purls []string) { runMirror(cmd, opts, purls) },
	}
	fs := cmd.Flags()
	fs.StringVar(&opts.configPath, "config", "", "Path to configuration file")
	fs.StringVar(&opts.storageURL, "storage-url", "", "Storage URL (file:// or s3://)")
	fs.StringVar(&opts.databaseDriver, "database-driver", "", "Database driver: sqlite or postgres")
	fs.StringVar(&opts.databasePath, "database-path", "", "Path to SQLite database file")
	fs.StringVar(&opts.databaseURL, "database-url", "", "PostgreSQL connection URL")
	fs.StringVar(&opts.sbomPath, "sbom", "", "Path to CycloneDX or SPDX SBOM file")
	fs.IntVar(&opts.concurrency, "concurrency", defaultMirrorConcurrency, "Number of parallel downloads")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "Show what would be mirrored without downloading")
	fs.StringVar(&opts.platforms, "platform", "", "Comma-separated os/arch[/variant] list limiting which platforms of container images are mirrored")
	fs.BoolVar(&opts.latest, "latest", false, "Mirror only the newest version of PURLs without a version")
	fs.StringVar(&opts.repository, "repository", "", "Mirror PyPI packages from this upstream.repositories entry")
	return cmd
}

func runMirror(cmd *cobra.Command, opts *mirrorOptions, purls []string) {
	var platformList []string
	if opts.platforms != "" {
		platformList = []string{opts.platforms}
	}
	if _, err := mirror.ParsePlatforms(platformList); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	// Determine source
	var source mirror.Source
	switch {
	case opts.sbomPath != "":
		data, err := os.ReadFile(opts.sbomPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error reading SBOM %s: %v\n", opts.sbomPath, err)
			os.Exit(1)
		}
		source = &mirror.SBOMSource{Data: data, Name: opts.sbomPath, Latest: opts.latest, Platforms: platformList, Repository: opts.repository}
	case len(purls) > 0:
		source = &mirror.PURLSource{PURLs: purls, Latest: opts.latest, Platforms: platformList, Repository: opts.repository}
	default:
		fmt.Fprintf(os.Stderr, "error: provide PURLs or --sbom\n")
		fmt.Fprint(os.Stderr, cmd.UsageString())
		os.Exit(1)
	}

	// Load config
	cfg, err := loadConfig(opts.configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error loading config: %v\n", err)
		os.Exit(1)
	}
	cfg.LoadFromEnv()
	printEnvWarnings(cfg)

	if opts.storageURL != "" {
		cfg.Storage.URL = opts.storageURL
	}
	if opts.databaseDriver != "" {
		cfg.Database.Driver = opts.databaseDriver
	}
	if opts.databasePath != "" {
		cfg.Database.Path = opts.databasePath
	}
	if opts.databaseURL != "" {
		cfg.Database.URL = opts.databaseURL
	}

	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "invalid configuration: %v\n", err)
		os.Exit(1)
	}
	if !cfg.Storage.CacheArtifacts {
		fmt.Fprintf(os.Stderr, "error: mirror is not available with storage.cache_artifacts: false: mirrored artifacts would never be served\n")
		os.Exit(1)
	}

	logger := setupLogger("info", "text")

	// Open database
	var db *database.DB
	switch cfg.Database.Driver {
	case "postgres":
		db, err = database.OpenPostgresOrCreate(cfg.Database.URL)
	default:
		db, err = database.OpenOrCreate(cfg.Database.Path)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error opening database: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = db.Close() }()

	if err := db.MigrateSchema(); err != nil {
		_ = db.Close()
		fmt.Fprintf(os.Stderr, "error migrating schema: %v\n", err)
		os.Exit(1) //nolint:gocritic // db closed above
	}

	// Open storage
	sURL := cfg.Storage.URL
	if sURL == "" {
		sURL = "file://" + cfg.Storage.Path //nolint:staticcheck // backwards compat
	}
	store, err := backend.OpenBucket(context.Background(), sURL)
	if err != nil {
		_ = db.Close()
		fmt.Fprintf(os.Stderr, "error opening storage: %v\n", err)
		os.Exit(1) //nolint:gocritic // db closed above
	}

	// Build proxy with the same upstream clients and authentication as serve
	proxy, images := server.NewMirrorProxy(cfg, db, store, logger)
	proxy.CacheMetadata = true // mirror always caches metadata
	proxy.MetadataTTL = cfg.ParseMetadataTTL()
	proxy.MetadataMaxSize = cfg.ParseMetadataMaxSize()
	proxy.MetadataStreamMaxSize = cfg.ParseMetadataStreamMaxSize()
	// As serve does, resolve Swift source repositories in the denylist through
	// the upstream, and refuse to run when one can't be.
	if err := server.ConfigureDenylist(cfg, proxy); err != nil {
		_ = db.Close()
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1) //nolint:gocritic // db closed above
	}

	m := newCommandMirror(cfg, proxy, images, db, store, logger, opts.concurrency)
	if err := useMirrorListing(source, m, opts.repository); err != nil {
		_ = db.Close()
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1) //nolint:gocritic // db closed above
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		cancel()
	}()

	if opts.dryRun {
		items, err := m.RunDryRun(ctx, source)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Would mirror %d package versions:\n", len(items))
		for _, item := range items {
			fmt.Printf("  %s\n", item)
		}
		return
	}

	closeGit := useCommandGit(cfg, proxy, m, logger)
	progress, err := m.Run(ctx, source)
	closeGit()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Mirror complete: %d downloaded, %d skipped (cached), %d failed, %s total\n",
		progress.Completed, progress.Skipped, progress.Failed, formatSize(progress.Bytes))

	if len(progress.Errors) > 0 {
		fmt.Fprintf(os.Stderr, "\nErrors:\n")
		for _, e := range progress.Errors {
			fmt.Fprintf(os.Stderr, "  %s/%s@%s: %s\n", e.Ecosystem, e.Name, e.Version, e.Error)
		}
	}

	// A partial mirror has to be visible in the exit status, or a CI step
	// that prewarms the cache passes even when every download failed.
	if code := mirrorExitCode(progress); code != 0 {
		_ = db.Close()
		os.Exit(code) //nolint:gocritic // db closed above
	}
}

// newCommandMirror builds the mirror proxy mirror runs, which fetches and
// lists versions from the configured upstreams.
func newCommandMirror(cfg *config.Config, proxy *handler.Proxy, images *handler.ContainerHandler,
	db *database.DB, store storage.Storage, logger *slog.Logger, workers int) *mirror.Mirror {
	m := mirror.New(proxy, db, store, logger, workers)
	m.Images = images
	m.Bottles = handler.NewHomebrewHandler(proxy, cfg.Upstream.HomebrewAPI)
	m.Charts = handler.NewHelmHandler(proxy, cfg.BaseURL, cfg.Upstream.Helm)
	server.UseMirrorUpstreams(m, cfg.Upstream, proxy.HTTPClient)
	m.Disabled = cfg.EcosystemDisabled
	if cfg.Scanning.Enabled {
		refuseUnscannedMirroring(m)
	}
	return m
}

// useMirrorListing has source list versions with m's lister for
// repository and leave out the ecosystems m turns off, which are known only
// once the config is loaded.
func useMirrorListing(source mirror.Source, m *mirror.Mirror, repository string) error {
	versions, err := m.Lister(repository)
	if err != nil {
		return err
	}
	switch s := source.(type) {
	case *mirror.PURLSource:
		s.Versions, s.Disabled = versions, m.Disabled
	case *mirror.SBOMSource:
		s.Versions, s.Disabled = versions, m.Disabled
	}
	return nil
}

// useCommandGit opens the git cache for the pkg:git items of proxy mirror,
// when upstream.git is configured, and returns the function that closes it.
// Where it can't be opened, such as while the running server holds
// git.cache_dir, those items fail with the reason and the rest are mirrored.
func useCommandGit(cfg *config.Config, proxy *handler.Proxy, m *mirror.Mirror, logger *slog.Logger) func() {
	git, closeGit, err := server.NewMirrorGit(cfg, proxy, logger)
	if err != nil {
		m.Git = mirror.UnavailableGit{Reason: fmt.Sprintf("this command can't open the git cache (%v); while the server runs, use its mirror API", err)}
		return func() {}
	}
	if git == nil {
		return func() {}
	}
	m.Git = git
	return func() {
		if err := closeGit(); err != nil {
			logger.Warn("closing the git cache", "error", err)
		}
	}
}

// mirrorExitCode returns the exit status for a finished mirror run: 1 when any
// package version failed to mirror, 0 otherwise.
func mirrorExitCode(progress *mirror.Progress) int {
	if progress != nil && progress.Failed > 0 {
		return 1
	}
	return 0
}

// Reasons the mirror command gives for refusing items while scanning is
// enabled.
const (
	mirrorScanningImagesReason   = "container images cannot be mirrored by this command while scanning is enabled; use the mirror API of the running server"
	mirrorScanningPackagesReason = "packages cannot be mirrored by this command while scanning is enabled; use the mirror API of the running server"
)

// refuseUnscannedMirroring makes m fail every item instead of caching it.
// Scanners fetch the staged bytes from the running server, which this command
// does not start, so anything it cached would skip the pre-cache scan and
// later be served from the cache unscanned. The mirror API's jobs run inside
// the server with its scanners and are unaffected.
func refuseUnscannedMirroring(m *mirror.Mirror) {
	m.Images = mirror.UnavailableImages{Reason: mirrorScanningImagesReason}
	m.RefusePackages = mirrorScanningPackagesReason
}

func printStats(db *database.DB, popular, recent int, asJSON bool) error {
	defer func() { _ = db.Close() }()

	stats, err := db.GetCacheStats()
	if err != nil {
		return fmt.Errorf("error getting stats: %w", err)
	}

	popularPkgs, err := db.GetMostPopularPackages(popular)
	if err != nil {
		return fmt.Errorf("error getting popular packages: %w", err)
	}

	recentPkgs, err := db.GetRecentlyCachedPackages(recent)
	if err != nil {
		return fmt.Errorf("error getting recent packages: %w", err)
	}

	if asJSON {
		outputJSON(stats, popularPkgs, recentPkgs)
	} else {
		outputText(stats, popularPkgs, recentPkgs)
	}
	return nil
}

type jsonOutput struct {
	Packages   int64            `json:"packages"`
	Versions   int64            `json:"versions"`
	Artifacts  int64            `json:"artifacts"`
	TotalSize  int64            `json:"total_size_bytes"`
	TotalHits  int64            `json:"total_hits"`
	Ecosystems map[string]int64 `json:"ecosystems"`
	Popular    []jsonPopular    `json:"popular"`
	Recent     []jsonRecent     `json:"recent"`
}

type jsonPopular struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
	Hits      int64  `json:"hits"`
	Size      int64  `json:"size_bytes"`
}

type jsonRecent struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
	Version   string `json:"version"`
	CachedAt  string `json:"cached_at"`
	Size      int64  `json:"size_bytes"`
}

func outputJSON(stats *database.CacheStats, popular []database.PopularPackage, recent []database.RecentPackage) {
	out := jsonOutput{
		Packages:   stats.TotalPackages,
		Versions:   stats.TotalVersions,
		Artifacts:  stats.TotalArtifacts,
		TotalSize:  stats.TotalSize,
		TotalHits:  stats.TotalHits,
		Ecosystems: stats.EcosystemCounts,
		Popular:    make([]jsonPopular, len(popular)),
		Recent:     make([]jsonRecent, len(recent)),
	}

	for i, p := range popular {
		out.Popular[i] = jsonPopular{
			Ecosystem: p.Ecosystem,
			Name:      p.Name,
			Hits:      p.Hits,
			Size:      p.Size,
		}
	}

	for i, r := range recent {
		out.Recent[i] = jsonRecent{
			Ecosystem: r.Ecosystem,
			Name:      r.Name,
			Version:   r.Version,
			CachedAt:  r.CachedAt.Format("2006-01-02 15:04:05"),
			Size:      r.Size,
		}
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

func outputText(stats *database.CacheStats, popular []database.PopularPackage, recent []database.RecentPackage) {
	fmt.Printf("Cache Statistics\n")
	fmt.Printf("================\n\n")

	fmt.Printf("Packages:   %d\n", stats.TotalPackages)
	fmt.Printf("Versions:   %d\n", stats.TotalVersions)
	fmt.Printf("Artifacts:  %d\n", stats.TotalArtifacts)
	fmt.Printf("Total size: %s\n", formatSize(stats.TotalSize))
	fmt.Printf("Total hits: %d\n", stats.TotalHits)

	if len(stats.EcosystemCounts) > 0 {
		fmt.Printf("\nPackages by ecosystem:\n")
		for eco, count := range stats.EcosystemCounts {
			fmt.Printf("  %-10s %d\n", eco, count)
		}
	}

	if len(popular) > 0 {
		fmt.Printf("\nMost popular packages:\n")
		for i, p := range popular {
			fmt.Printf("  %2d. %s/%s (%d hits, %s)\n", i+1, p.Ecosystem, p.Name, p.Hits, formatSize(p.Size))
		}
	}

	if len(recent) > 0 {
		fmt.Printf("\nRecently cached:\n")
		for _, r := range recent {
			version := ""
			switch {
			case r.Version == "":
			case r.Ecosystem == "oci":
				version = ":" + r.Version
			default:
				version = "@" + r.Version
			}
			fmt.Printf("  %s/%s%s (%s, %s)\n", r.Ecosystem, r.Name, version, r.CachedAt.Format("2006-01-02 15:04"), formatSize(r.Size))
		}
	}
}

// formatSize formats bytes in binary units, the base config.ParseSize reads.
func formatSize(bytes int64) string {
	const (
		KiB = 1024
		MiB = KiB * 1024
		GiB = MiB * 1024
		TiB = GiB * 1024
	)

	switch {
	case bytes >= TiB:
		return fmt.Sprintf("%.1f TiB", float64(bytes)/TiB)
	case bytes >= GiB:
		return fmt.Sprintf("%.1f GiB", float64(bytes)/GiB)
	case bytes >= MiB:
		return fmt.Sprintf("%.1f MiB", float64(bytes)/MiB)
	case bytes >= KiB:
		return fmt.Sprintf("%.1f KiB", float64(bytes)/KiB)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// printEnvWarnings reports environment values LoadFromEnv ignored. serve
// logs them from server.Start; mirror never gets there.
func printEnvWarnings(cfg *config.Config) {
	for _, warning := range cfg.EnvWarnings() {
		fmt.Fprintf(os.Stderr, "warning: %s\n", warning)
	}
}

func loadConfig(path string) (*config.Config, error) {
	if path != "" {
		return config.Load(path)
	}
	return config.Default(), nil
}

func setupLogger(level, format string) *slog.Logger {
	return newLogger(os.Stderr, level, format, isJournalStream(os.Stderr, os.Getenv("JOURNAL_STREAM")))
}

func newLogger(w io.Writer, level, format string, journal bool) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level: parseLogLevel(level),
	}

	newHandler := func(w io.Writer) slog.Handler {
		if strings.EqualFold(format, "json") {
			return slog.NewJSONHandler(w, opts)
		}
		return slog.NewTextHandler(w, opts)
	}

	if journal {
		return slog.New(newJournalHandler(w, newHandler))
	}
	return slog.New(newHandler(w))
}

func parseLogLevel(level string) slog.Level {
	switch strings.ToLower(level) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
