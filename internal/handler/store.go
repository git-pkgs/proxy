package handler

import (
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

// Store is what the handlers keep in the database: cached artifacts and
// metadata, version publish times, container image records, and the leases
// replicas share a fetch by. Each method is one operation on the records of
// one key, and coordination between replicas stays behind it, so a store
// without SQL, such as a key-value store, can implement it with a get and
// a conditional put per call. *database.DB implements it.
//
// Features that need more than that ask for one of the optional interfaces
// below and are off when the Store doesn't implement it.
type Store interface {
	// Artifacts.
	FindArtifact(packagePURL, versionPURL, filename string) (*database.FoundArtifact, error)
	RecordCachedArtifact(pkg *database.Package, v *database.Version, a *database.Artifact) error
	RekeyCachedArtifact(old *database.Artifact, pkg *database.Package, version *database.Version) (bool, error)
	DiscardArtifact(versionPURL, filename, storagePath string) error
	QueuePendingDelete(path string) error
	MarkArtifactMirrored(versionPURL, filename string) error
	KeepMirroredArtifact(versionPURL, filename string) error

	// Cached metadata.
	GetMetadataCache(ecosystem, name string) (*database.MetadataCacheEntry, error)
	UpsertMetadataCache(entry *database.MetadataCacheEntry) error
	ConfirmMetadataCache(ecosystem, name, digest, upstreamURL string, fetchedAt time.Time) (*database.MetadataCacheEntry, error)
	ExpireMetadataEntry(ecosystem, name string) error
	MoveMetadataCache(ecosystem, name, from, to, digest string) (bool, error)
	ForgetMetadataDocument(ecosystem, name, from, to string) error
	DiscardMetadataCache(ecosystem, name, storagePath, digest string) error
	ClaimMetadataDate(ecosystem, proxyURL, name, etag string, now, notBefore time.Time) (time.Time, error)

	// Version publish times.
	VersionPublishedAt(versionPURL string) (time.Time, bool, error)
	SetVersionPublishedAt(versionPURL, packagePURL string, publishedAt time.Time) error
	AdvanceVersionPublishedAt(versionPURL, packagePURL string, publishedAt time.Time) (time.Time, error)
	RecordWithheldVersion(pkg *database.Package, versionPURL string, publishedAt time.Time) error
	RecordWithheldVersionNewest(pkg *database.Package, versionPURL string, publishedAt time.Time) error

	// Container image records.
	NoteImageTag(packagePURL, tag, digest string, seenAt time.Time) error
	NoteImageManifest(m database.ImageManifest) error

	// Fetch leases between replicas.
	FetchLeasesSupported() bool
	TryFetchLease(kind, key string, ttl time.Duration) (*database.FetchLease, error)
	FetchLeaseHolder(kind, key string) (holder string, failed, ok bool, err error)
}

// HitRecorder is a Store that counts cache hits. Each cached download and
// metadata read records one, so a store that can't take a write per hit
// leaves it out, and hits go uncounted. *database.DB batches them.
type HitRecorder interface {
	RecordArtifactHit(versionPURL, filename string) error
	RecordMetadataHit(ecosystem, name string) error
}

// ArtifactIndex is a Store that finds cached artifacts by more than their
// key. Without it, a Git LFS object stored for another repository is
// downloaded again, and a Julia package tarball is only found once the
// registry maps its tree hash to a name.
type ArtifactIndex interface {
	// FindStoredContent returns a cached artifact with the sha256 hash.
	FindStoredContent(hash string) (*database.StoredContent, error)
	// CachedArtifactNames returns the packages that have filename cached.
	CachedArtifactNames(ecosystem, filename string) ([]string, error)
}

// PushedArtifacts is a Store that keeps pushed packages. Their records are
// kept by package, as listing a package's pushes is how metadata learns of
// them. Without it, pushing is refused and nothing pushed is served.
type PushedArtifacts interface {
	GetLocalArtifacts(packagePURL string) ([]database.LocalArtifact, error)
	RecordLocalArtifact(pkg *database.Package, v *database.Version, oneFilePerVersion bool, a *database.Artifact) error
	DeleteLocalArtifacts(versionPURL, filename string) (int, error)
}

// MetadataSnapshots is a Store that keeps earlier versions of a cached
// metadata document, for the APK handler's snapshots. Without it, they are
// off.
type MetadataSnapshots interface {
	AddMetadataSnapshot(snap *database.MetadataSnapshot) (bool, error)
	MetadataSnapshotAt(ecosystem, name string, at time.Time) (*database.MetadataSnapshot, error)
}

var (
	_ Store             = (*database.DB)(nil)
	_ HitRecorder       = (*database.DB)(nil)
	_ ArtifactIndex     = (*database.DB)(nil)
	_ PushedArtifacts   = (*database.DB)(nil)
	_ MetadataSnapshots = (*database.DB)(nil)
)
