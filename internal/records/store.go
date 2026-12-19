package records

import "time"

// Store is what the handlers keep about cached files: artifact and metadata
// records, version publish times and container image records. Each method
// reads or writes the record under one key, and coordination between
// replicas stays behind it, so a store without SQL, such as a key-value
// store, can implement it with a get, or a conditional put, per call.
//
// DiscardArtifact, DiscardMetadataCache and RecordCachedArtifact also queue
// the storage path the record stops pointing at, as QueuePendingDelete does.
// A store without transactions queues the path before it writes the record.
//
// Features that need more than that ask for one of the optional interfaces
// below and are off when the Store doesn't implement it.
type Store interface {
	// Artifacts, keyed by version PURL and filename.
	FindArtifact(packagePURL, versionPURL, filename string) (*FoundArtifact, error)
	RecordCachedArtifact(a *FetchedArtifact) error
	DiscardArtifact(versionPURL, filename, storagePath string) error
	QueuePendingDelete(path string) error
	MarkArtifactMirrored(versionPURL, filename string) error
	KeepMirroredArtifact(versionPURL, filename string) error

	// Cached metadata, keyed by ecosystem and name.
	GetMetadataCache(ecosystem, name string) (*MetadataEntry, error)
	UpsertMetadataCache(entry *MetadataEntry) error
	ConfirmMetadataCache(ecosystem, name, digest, upstreamURL string, fetchedAt time.Time) (*MetadataEntry, error)
	ExpireMetadataEntry(ecosystem, name string) error
	MoveMetadataCache(ecosystem, name, from, to, digest string) (bool, error)
	ForgetMetadataDocument(ecosystem, name, from, to string) error
	DiscardMetadataCache(ecosystem, name, storagePath, digest string) error
	ClaimMetadataDate(ecosystem, proxyURL, name, etag string, now, notBefore time.Time) (time.Time, error)

	// Version publish times, keyed by version PURL.
	VersionPublishedAt(versionPURL string) (time.Time, bool, error)
	SetVersionPublishedAt(versionPURL, packagePURL string, publishedAt time.Time) error
	AdvanceVersionPublishedAt(versionPURL, packagePURL string, publishedAt time.Time) (time.Time, error)
	RecordWithheldVersion(v *WithheldVersion) error
	RecordWithheldVersionNewest(v *WithheldVersion) error

	// Container image records, keyed by repository and tag or digest.
	NoteImageTag(packagePURL, tag, digest string, seenAt time.Time) error
	NoteImageManifest(m ImageManifest) error
}

// FetchLeases is a Store that coordinates cache misses between replicas:
// the replica that fetches holds a lease the others wait on. Without it, or
// while FetchLeasesSupported is false, every replica fetches its own misses.
type FetchLeases interface {
	FetchLeasesSupported() bool
	// TryFetchLease takes the lease on a miss of kind and key for ttl, and
	// returns nil when another holder has one that has neither expired nor
	// failed.
	TryFetchLease(kind, key string, ttl time.Duration) (Lease, error)
	// FetchLeaseHolder returns an opaque id for the holder of the lease on
	// kind and key and whether its fetch failed; ok is false when none
	// holds it.
	FetchLeaseHolder(kind, key string) (holder string, failed, ok bool, err error)
}

// LegacyKeys is a Store that may hold records written by proxy versions that
// keyed Go modules by their lowercased path. Without it, such records are
// never looked for, as a store that started out keeping module paths' case
// has none.
type LegacyKeys interface {
	// RekeyCachedArtifact moves old, an upstream record, to versionPURL in
	// packagePURL, unless that key has a record already or old changed.
	RekeyCachedArtifact(old *Artifact, ecosystem, name, packagePURL, versionPURL string) (bool, error)
}

// HitRecorder is a Store that counts cache hits. Each cached download and
// metadata read records one, so a store that can't take a write per hit
// leaves it out, and hits go uncounted.
type HitRecorder interface {
	RecordArtifactHit(versionPURL, filename string) error
	RecordMetadataHit(ecosystem, name string) error
}

// ArtifactIndex is a Store that finds cached artifacts by more than their
// key. Without it, a Git LFS object stored for another repository is
// downloaded again, and a Julia package tarball is only found once the
// registry maps its tree hash to a name.
type ArtifactIndex interface {
	// FindStoredContent returns a cached artifact with the sha256 hash, or
	// nil.
	FindStoredContent(hash string) (*StoredContent, error)
	// CachedArtifactNames returns the packages that have filename cached.
	CachedArtifactNames(ecosystem, filename string) ([]string, error)
}

// PushedArtifacts is a Store that keeps pushed packages. Their records are
// listed by package, which is how metadata learns of them. Without it,
// pushing is refused and nothing pushed is listed.
type PushedArtifacts interface {
	// GetLocalArtifacts returns the files pushed for a package, ordered by
	// version and filename.
	GetLocalArtifacts(packagePURL string) ([]LocalArtifact, error)
	// RecordLocalArtifact records a push, and returns ErrLocalArtifactExists
	// when the file, or with OneFilePerVersion any file of the version, was
	// pushed already.
	RecordLocalArtifact(a *PushedArtifact) error
	// DeleteLocalArtifacts removes the pushed files of a version, or the one
	// named filename when it is set, and returns how many it removed.
	DeleteLocalArtifacts(versionPURL, filename string) (int, error)
}

// MetadataSnapshots is a Store that keeps earlier versions of a cached
// metadata document, for the APK handler's snapshots. Without it, they are
// off.
type MetadataSnapshots interface {
	// AddMetadataSnapshot records snap unless the version current at its
	// ValidFrom has the same digest, and reports whether it did.
	AddMetadataSnapshot(snap *MetadataSnapshot) (bool, error)
	// MetadataSnapshotAt returns the version of ecosystem and name that was
	// current at at, or nil.
	MetadataSnapshotAt(ecosystem, name string, at time.Time) (*MetadataSnapshot, error)
}

// MetadataListing is a Store that lists cached metadata by name prefix.
// Without it, RubyGems /versions is served as upstream lists it.
type MetadataListing interface {
	// MetadataCacheWithPrefix returns the cached documents of ecosystem
	// whose names start with prefix, ordered by name.
	MetadataCacheWithPrefix(ecosystem, prefix string) ([]MetadataEntry, error)
}
