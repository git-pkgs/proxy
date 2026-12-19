// Package mirror provides selective package mirroring for pre-populating the proxy cache.
package mirror

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/proxy/internal/storage"
	"github.com/git-pkgs/registries"
	"golang.org/x/sync/errgroup"
)

// Mirror pre-populates the proxy cache from various input sources.
type Mirror struct {
	proxy   *handler.Proxy
	db      *database.DB
	storage storage.Storage
	logger  *slog.Logger
	workers int

	// Images mirrors docker and oci items. Without it they fail like any
	// other unsupported ecosystem.
	Images ImageMirrorer

	// Charts mirrors helm charts. Without it they fail.
	Charts ChartMirrorer

	// Git mirrors pkg:git repositories into the upstream.git cache. Without
	// it they fail.
	Git GitMirrorer

	// Bottles resolves Homebrew formula versions to the images their
	// bottles are published under, which Images mirrors. Without it brew
	// PURLs fail.
	Bottles BottleResolver

	// Versions lists the versions of unversioned PURLs in mirror jobs and
	// schedules. Nil lists them from the public registries.
	Versions VersionLister

	// JuliaUpstream is the Pkg server Julia packages are fetched from. Empty
	// uses https://pkg.julialang.org.
	JuliaUpstream string

	// APKRepositories are the upstream.apk repositories by name. Nil uses
	// the official Alpine mirror as "alpine".
	APKRepositories map[string]string

	// RPMUpstream is upstream.rpm, and RPMRepositoryPaths are
	// upstream.rpm_repository_paths. Empty ones use Fedora's tree.
	RPMUpstream        string
	RPMRepositoryPaths []string

	// DebianUpstream and DebianRepositories are upstream.debian and
	// upstream.debian_repositories. An empty DebianUpstream uses
	// deb.debian.org.
	DebianUpstream     string
	DebianRepositories map[string]string

	// Disabled reports whether disabled_ecosystems turns off an item's
	// ecosystem, given as the PURL type. Such items fail without being
	// fetched. Nil turns none off.
	Disabled func(ecosystem string) bool

	// RefusePackages, when set, fails every item Images does not take with
	// this reason instead of fetching it, so nothing is cached.
	RefusePackages string

	// Repositories are the named repositories of upstream.repositories that
	// PyPI packages can be mirrored from, by name.
	Repositories map[string]Repository

	cran cranIndex
	apk  apkIndexes
	rpm  rpmIndexes
	deb  debIndexes
}

// Repository is a named repository that PyPI packages are mirrored from.
type Repository struct {
	// Versions lists and finds versions, with their files, in the
	// repository's pypi upstream.
	Versions VersionLister
	// Filename returns the file name the repository caches a file under.
	Filename func(filename string) string
}

// repositoryEcosystem is the ecosystem packages can be mirrored from a named
// repository in.
const repositoryEcosystem = "pypi"

// Lister returns the lister for unversioned PURLs mirrored from repository,
// or from the default upstreams when it is empty.
func (m *Mirror) Lister(repository string) (VersionLister, error) { //nolint:ireturn // any lister will do
	if repository == "" {
		return m.Versions, nil
	}
	repo, ok := m.Repositories[repository]
	if !ok {
		return nil, fmt.Errorf("unknown repository %q: no upstream.repositories entry with %s", repository, repositoryEcosystem)
	}
	return repo.Versions, nil
}

// New creates a new Mirror with the given dependencies.
func New(proxy *handler.Proxy, db *database.DB, store storage.Storage, logger *slog.Logger, workers int) *Mirror {
	if workers < 1 {
		workers = 1
	}
	return &Mirror{
		proxy:   proxy,
		db:      db,
		storage: store,
		logger:  logger,
		workers: workers,
	}
}

// Progress tracks the state of a mirror operation.
type Progress struct {
	Total     int64         `json:"total"`
	Completed int64         `json:"completed"`
	Skipped   int64         `json:"skipped"`
	Failed    int64         `json:"failed"`
	Bytes     int64         `json:"bytes"`
	Errors    []MirrorError `json:"errors,omitempty"`
	StartedAt time.Time     `json:"started_at"`
	Phase     string        `json:"phase"`
}

// MirrorError records a single failed mirror attempt.
type MirrorError struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
	Version   string `json:"version"`
	Error     string `json:"error"`
}

type progressTracker struct {
	total     atomic.Int64
	completed atomic.Int64
	skipped   atomic.Int64
	failed    atomic.Int64
	bytes     atomic.Int64
	mu        sync.Mutex
	errors    []MirrorError
	startedAt time.Time
	phase     atomic.Value // string
}

func newProgressTracker() *progressTracker {
	pt := &progressTracker{
		startedAt: time.Now(),
	}
	pt.phase.Store("resolving")
	return pt
}

const maxTrackedErrors = 1000
const progressReportInterval = 500 * time.Millisecond //nolint:mnd // progress update frequency

func (pt *progressTracker) addError(eco, name, version, err string) {
	pt.mu.Lock()
	if len(pt.errors) < maxTrackedErrors {
		pt.errors = append(pt.errors, MirrorError{
			Ecosystem: eco,
			Name:      name,
			Version:   version,
			Error:     err,
		})
	}
	pt.mu.Unlock()
}

func (pt *progressTracker) snapshot() Progress {
	pt.mu.Lock()
	errs := make([]MirrorError, len(pt.errors))
	copy(errs, pt.errors)
	pt.mu.Unlock()

	phase, _ := pt.phase.Load().(string)
	return Progress{
		Total:     pt.total.Load(),
		Completed: pt.completed.Load(),
		Skipped:   pt.skipped.Load(),
		Failed:    pt.failed.Load(),
		Bytes:     pt.bytes.Load(),
		Errors:    errs,
		StartedAt: pt.startedAt,
		Phase:     phase,
	}
}

// ProgressFunc is called periodically with a snapshot of the current progress.
type ProgressFunc func(Progress)

// Run mirrors all packages from the source using a bounded worker pool.
// It returns the final progress when complete. If onProgress is non-nil,
// it is called with progress snapshots as work proceeds.
func (m *Mirror) Run(ctx context.Context, source Source, onProgress ...ProgressFunc) (*Progress, error) {
	tracker := newProgressTracker()

	// Collect items from source
	var items []PackageVersion
	tracker.phase.Store("resolving")
	err := source.Enumerate(ctx, func(pv PackageVersion) error {
		items = append(items, pv)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("enumerating packages: %w", err)
	}

	tracker.total.Store(int64(len(items)))
	tracker.phase.Store("downloading")

	// Start periodic progress reporting if a callback was provided
	var progressFn ProgressFunc
	if len(onProgress) > 0 && onProgress[0] != nil {
		progressFn = onProgress[0]
	}
	progressDone := make(chan struct{})
	if progressFn != nil {
		progressFn(tracker.snapshot()) // initial snapshot with total set
		go func() {
			ticker := time.NewTicker(progressReportInterval)
			defer ticker.Stop()
			for {
				select {
				case <-progressDone:
					return
				case <-ticker.C:
					progressFn(tracker.snapshot())
				}
			}
		}()
	}

	// Process items with bounded concurrency
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(m.workers)

	for _, item := range items {
		g.Go(func() error {
			m.mirrorRecovered(gctx, item, tracker)
			return nil // never fail the group; errors are tracked
		})
	}

	_ = g.Wait()

	close(progressDone) // stop the progress reporter goroutine

	tracker.phase.Store("complete")
	p := tracker.snapshot()

	// Send final snapshot
	if progressFn != nil {
		progressFn(p)
	}

	return &p, nil
}

// RunDryRun enumerates what would be mirrored without downloading.
func (m *Mirror) RunDryRun(ctx context.Context, source Source) ([]PackageVersion, error) {
	var items []PackageVersion
	err := source.Enumerate(ctx, func(pv PackageVersion) error {
		items = append(items, pv)
		return nil
	})
	return items, err
}

// mirrorRecovered is mirrorOne, counting a panic as a failure.
func (m *Mirror) mirrorRecovered(ctx context.Context, item PackageVersion, tracker *progressTracker) {
	defer func() {
		if r := recover(); r != nil {
			m.logger.Error("panic in mirror worker", "recover", r,
				"ecosystem", item.Ecosystem, "name", item.Name, "version", item.Version)
			tracker.failed.Add(1)
			tracker.addError(item.Ecosystem, item.Name, item.Version, fmt.Sprintf("panic: %v", r))
		}
	}()
	m.mirrorOne(ctx, item, tracker)
}

func (m *Mirror) mirrorOne(ctx context.Context, pv PackageVersion, tracker *progressTracker) {
	if err := m.turnedOff(pv.Ecosystem); err != nil {
		m.recordFailure(tracker, pv, err)
		return
	}
	if pv.Repository != "" {
		m.mirrorFromRepository(ctx, pv, tracker)
		return
	}
	if isImageEcosystem(pv.Ecosystem) && m.Images != nil {
		m.mirrorImage(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "brew" {
		m.mirrorBrew(ctx, pv, tracker)
		return
	}
	if m.RefusePackages != "" {
		m.refuse(tracker, pv)
		return
	}
	if pv.fileURL != "" {
		result, err := m.proxy.Acquire(ctx, handler.ArtifactRequest{
			Ecosystem: pv.Ecosystem, Name: pv.Name, Version: pv.Version, Filename: pv.cacheFilename,
			DownloadURL: pv.fileURL, Digest: pv.digest,
		})
		if err != nil {
			m.recordFailure(tracker, pv, err)
			return
		}
		m.recordResult(tracker, pv, result)
		return
	}
	if eco, ok := fileEcosystems[pv.Ecosystem]; ok {
		m.mirrorFiles(ctx, pv, eco, fileSource{finder: m.versionFinder()}, tracker)
		return
	}
	if pv.Ecosystem == "composer" {
		m.mirrorComposer(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "helm" {
		m.mirrorHelm(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "julia" {
		m.mirrorJulia(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "swift" {
		m.mirrorSwift(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "cran" {
		m.mirrorCRAN(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "alpine" {
		m.mirrorAPK(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "rpm" {
		m.mirrorRPM(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "deb" {
		m.mirrorDeb(ctx, pv, tracker)
		return
	}
	if pv.Ecosystem == "git" {
		m.mirrorGit(ctx, pv, tracker)
		return
	}
	result, err := m.proxy.Acquire(ctx, handler.ArtifactRequest{
		Ecosystem: pv.Ecosystem, Name: pv.Name, Version: pv.Version,
	})
	if err != nil {
		m.recordFailure(tracker, pv, err)
		return
	}
	m.recordResult(tracker, pv, result)
}

// mirrorFromRepository mirrors the files of a PyPI version from the named
// repository pv names, cached as its /repo/{name}/pypi/ routes cache them.
func (m *Mirror) mirrorFromRepository(ctx context.Context, pv PackageVersion, tracker *progressTracker) {
	if m.RefusePackages != "" {
		m.refuse(tracker, pv)
		return
	}
	repo, ok := m.Repositories[pv.Repository]
	if !ok {
		m.recordFailure(tracker, pv, fmt.Errorf("unknown repository %q: no upstream.repositories entry with %s", pv.Repository, repositoryEcosystem))
		return
	}
	if pv.Ecosystem != repositoryEcosystem {
		m.recordFailure(tracker, pv, fmt.Errorf("only %s packages can be mirrored from a named repository", repositoryEcosystem))
		return
	}
	finder, ok := repo.Versions.(VersionFinder)
	if !ok {
		m.recordFailure(tracker, pv, fmt.Errorf("repository %s can't find versions", pv.Repository))
		return
	}
	m.mirrorFiles(ctx, pv, fileEcosystems[pv.Ecosystem], fileSource{finder: finder, filename: repo.Filename}, tracker)
}

// refuse fails pv with RefusePackages without fetching it.
func (m *Mirror) refuse(tracker *progressTracker, pv PackageVersion) {
	tracker.failed.Add(1)
	tracker.addError(pv.Ecosystem, pv.Name, pv.Version, m.RefusePackages)
	m.logger.Warn("mirror refused",
		"ecosystem", pv.Ecosystem, "name", pv.Name, "version", pv.Version, "reason", m.RefusePackages)
}

// turnedOff returns an error when disabled_ecosystems turns off ecosystem.
func (m *Mirror) turnedOff(ecosystem string) error {
	if m.Disabled != nil && m.Disabled(ecosystem) {
		return fmt.Errorf("%s is turned off on this proxy", ecosystem)
	}
	return nil
}

// recordFailure counts and logs a package that could not be mirrored.
func (m *Mirror) recordFailure(tracker *progressTracker, pv PackageVersion, err error) {
	tracker.failed.Add(1)
	tracker.addError(pv.Ecosystem, pv.Name, pv.Version, err.Error())
	m.logger.Warn("mirror failed",
		"ecosystem", pv.Ecosystem, "name", pv.Name, "version", pv.Version, "error", err)
}

// recordResult releases the fetched artifact and counts it as mirrored, or as
// skipped when it was already cached.
func (m *Mirror) recordResult(tracker *progressTracker, pv PackageVersion, result *handler.ApprovedArtifact) {
	result.Release()

	if result.Cached() {
		tracker.skipped.Add(1)
		m.logger.Debug("already cached",
			"ecosystem", pv.Ecosystem, "name", pv.Name, "version", pv.Version)
	} else {
		tracker.completed.Add(1)
		tracker.bytes.Add(result.Artifact.Size)
		m.logger.Info("mirrored",
			"ecosystem", pv.Ecosystem, "name", pv.Name, "version", pv.Version,
			"size", result.Artifact.Size)
	}
}

// mirrorComposer mirrors the archive of a tagged Composer release under the
// file name the Composer handler serves it as, checked against the listed
// shasum, and records the release's publish time, which the handler needs to
// serve the archive from the cache without the metadata.
func (m *Mirror) mirrorComposer(ctx context.Context, pv PackageVersion, tracker *progressTracker) {
	// Packagist names are lowercase, and so are the paths Composer requests.
	name := strings.ToLower(pv.Name)
	v, err := findRelease(ctx, m.versionFinder(), pv, name)
	if err != nil {
		m.recordFailure(tracker, pv, err)
		return
	}
	distURL, _ := v.Metadata["dist_url"].(string)
	distType, _ := v.Metadata["dist_type"].(string)
	filename, declared, err := handler.ComposerReleaseArchive(v.Number, distURL, distType, strings.TrimPrefix(v.Integrity, "sha1-"))
	if err != nil {
		m.recordFailure(tracker, pv, err)
		return
	}
	result, err := m.proxy.Acquire(ctx, handler.ArtifactRequest{
		Ecosystem: pv.Ecosystem, Name: name, Version: v.Number, Filename: filename,
		DownloadURL: distURL, Integrity: declared,
	})
	if err != nil {
		m.recordFailure(tracker, pv, err)
		return
	}
	if err := m.proxy.RecordComposerPublishTime(name, v.Number, v.PublishedAt); err != nil {
		m.logger.Warn("failed to store composer publish time",
			"name", name, "version", v.Number, "error", err)
	}
	m.recordResult(tracker, pv, result)
}

// fileSource is where mirrorFiles finds a version's files, and the file
// name it caches each one under; a nil filename keeps the upstream's.
type fileSource struct {
	finder   VersionFinder
	filename func(string) string
}

// mirrorFiles mirrors every file of a version, or those its qualifiers
// select. Each file is cached under the name and version the download
// handler reads from its filename, so clients are served it.
func (m *Mirror) mirrorFiles(ctx context.Context, pv PackageVersion, eco fileEcosystem, source fileSource, tracker *progressTracker) {
	fail := func(err error) { m.recordFailure(tracker, pv, err) }
	if eco.check != nil {
		if err := eco.check(pv); err != nil {
			fail(err)
			return
		}
	}
	// sel is pv with the selection its version carries moved into the
	// qualifiers; failures and logs keep pv as it was asked for.
	sel := pv
	if eco.split != nil {
		var err error
		if sel, err = eco.split(pv); err != nil {
			fail(err)
			return
		}
	}
	v, err := findRelease(ctx, source.finder, sel, sel.Name)
	if err != nil {
		fail(fmt.Errorf("listing files: %w", err))
		return
	}
	var matched, fetched int
	var size int64
	for _, file := range v.Artifacts {
		if !eco.selects(sel, file) {
			continue
		}
		name, version, filename, ok := eco.cacheKey(sel, file)
		if !ok {
			continue
		}
		matched++
		if source.filename != nil {
			filename = source.filename(filename)
		}
		result, err := m.proxy.Acquire(ctx, handler.ArtifactRequest{
			Ecosystem: pv.Ecosystem, Name: name, Version: version, Filename: filename,
			DownloadURL: file.URL, Digest: fileDigest(file.Integrity),
		})
		if err != nil {
			fail(fmt.Errorf("%s: %w", file.Filename, err))
			return
		}
		result.Release()
		if !result.Cached() {
			fetched++
			size += result.Artifact.Size
		}
	}
	switch selection := eco.selection(sel); {
	case matched == 0 && selection != "":
		fail(fmt.Errorf("no file matches %s", selection))
	case matched == 0:
		fail(errors.New("version has no files"))
	case fetched == 0:
		tracker.skipped.Add(1)
		m.logger.Debug("already cached",
			"ecosystem", pv.Ecosystem, "name", pv.Name, "version", pv.Version)
	default:
		tracker.completed.Add(1)
		tracker.bytes.Add(size)
		m.logger.Info("mirrored",
			"ecosystem", pv.Ecosystem, "name", pv.Name, "version", pv.Version,
			"files", fetched, "size", size)
	}
}

// fileDigest returns the SHA-256 of one file as a digest, which is checked
// against that file alone. An ArtifactRequest's Integrity is kept with the
// version instead, and the files of a version that share a name and version
// would overwrite each other's. Other checksums are not checked, as the
// download handlers don't check them either.
func fileDigest(integrity string) string {
	if sum, ok := strings.CutPrefix(integrity, "sha256-"); ok {
		return "sha256:" + sum
	}
	return ""
}

// findRelease returns the release pv was listed with, or finds it.
func findRelease(ctx context.Context, finder VersionFinder, pv PackageVersion, name string) (registries.Version, error) {
	if pv.release != nil && pv.release.Number == pv.Version {
		return *pv.release, nil
	}
	return finder.FindVersion(ctx, pv.Ecosystem, name, pv.Version)
}

// versionFinder finds versions where Versions lists them, so both come from
// the configured upstream.
func (m *Mirror) versionFinder() VersionFinder { //nolint:ireturn // any finder will do
	if finder, ok := m.Versions.(VersionFinder); ok {
		return finder
	}
	return RegistryVersions{}
}
