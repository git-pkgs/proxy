package handler

import (
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

// Store is what the handlers keep in the database: cached artifacts and
// metadata, version publish times, container image records, and the leases
// replicas share a fetch by. Each method is one operation, and coordination
// between replicas stays behind it. *database.DB implements it; another
// implementation, such as one reached over the network, only has to
// implement these.
type Store interface {
	// Artifacts.
	FindArtifact(packagePURL, versionPURL, filename string) (*database.FoundArtifact, error)
	FindStoredContent(hash string) (*database.StoredContent, error)
	CachedArtifactNames(ecosystem, filename string) ([]string, error)
	RecordCachedArtifact(pkg *database.Package, v *database.Version, a *database.Artifact) error
	RekeyCachedArtifact(old *database.Artifact, pkg *database.Package, version *database.Version) (bool, error)
	DiscardArtifact(versionPURL, filename, storagePath string) error
	QueuePendingDelete(path string) error
	RecordArtifactHit(versionPURL, filename string) error
	MarkArtifactMirrored(versionPURL, filename string) error
	KeepMirroredArtifact(versionPURL, filename string) error

	// Pushed artifacts.
	GetArtifactsByVersionPURL(versionPURL string) ([]database.Artifact, error)
	GetLocalArtifacts(packagePURL string) ([]database.LocalArtifact, error)
	RecordLocalArtifact(pkg *database.Package, v *database.Version, oneFilePerVersion bool, a *database.Artifact) error
	DeleteLocalArtifacts(versionPURL, filename string) (int, error)

	// Cached metadata.
	GetMetadataCache(ecosystem, name string) (*database.MetadataCacheEntry, error)
	UpsertMetadataCache(entry *database.MetadataCacheEntry) error
	ConfirmMetadataCache(ecosystem, name, digest, upstreamURL string, fetchedAt time.Time) (*database.MetadataCacheEntry, error)
	ExpireMetadataCache(ecosystem string, names []string, cutoff time.Time) ([]string, error)
	MoveMetadataCache(ecosystem, name, from, to, digest string) (bool, error)
	ForgetMetadataDocument(ecosystem, name, from, to string) error
	DiscardMetadataCache(ecosystem, name, storagePath, digest string) error
	RecordMetadataHit(ecosystem, name string) error
	AddMetadataSnapshot(snap *database.MetadataSnapshot) (bool, error)
	MetadataSnapshotAt(ecosystem, name string, at time.Time) (*database.MetadataSnapshot, error)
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

var _ Store = (*database.DB)(nil)
