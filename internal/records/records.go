// Package records holds what the proxy keeps about the files it caches, as
// the handlers read and write it through a Store: artifact and metadata
// records, version publish times, container image records and fetch leases.
// It has no storage of its own, so a Store implementation needs nothing but
// this package for its types.
//
// Fields that may be unknown hold their zero value then: "" for a string and
// the zero time.Time, except sizes, which are -1 as 0 is a valid size.
package records

import (
	"errors"
	"time"

	"github.com/git-pkgs/artifacts"
)

// Where an artifact came from.
const (
	SourceUpstream = "upstream"
	SourceLocal    = "local"
)

// ErrLocalArtifactExists is returned when an artifact would replace one that
// was pushed to the proxy. Pushed artifacts are only removed by deleting them.
var ErrLocalArtifactExists = errors.New("a pushed artifact already exists")

// Artifact is the record of a file cached from an upstream or pushed to the
// proxy, under its version PURL and filename.
type Artifact struct {
	VersionPURL string
	Filename    string
	// UpstreamURL is where the file was fetched from; "" for a pushed one.
	UpstreamURL string
	// StoragePath is where the file is stored, or "" while it isn't.
	StoragePath string
	// ContentHash is the hex sha256 of the stored file.
	ContentHash string
	Size        int64
	ContentType string
	// FetchedAt is when the stored file was fetched or pushed.
	FetchedAt time.Time
	// Source is SourceUpstream or SourceLocal.
	Source string
}

// FoundArtifact is what Store.FindArtifact found for a key.
type FoundArtifact struct {
	// Record is the artifact's record, or nil when it has none.
	Record *Artifact
	// Cached holds what serving the artifact from the cache takes. It is
	// nil unless Record points at a fetched object and its version belongs
	// to the package FindArtifact was asked about.
	Cached *CachedArtifact
}

// CachedArtifact is a cached artifact as serving it takes: the stored object
// and the digests it is checked against.
type CachedArtifact struct {
	Ecosystem   string
	StoragePath string
	Artifact    artifacts.Artifact
	// Integrity is the version's declared digest, or "".
	Integrity string
}

// FetchedArtifact is a file fetched from an upstream and stored, written by
// Store.RecordCachedArtifact as one record with what it needs of its package
// and version.
type FetchedArtifact struct {
	Ecosystem   string
	Name        string
	PackagePURL string
	VersionPURL string
	Filename    string
	UpstreamURL string
	StoragePath string
	ContentHash string
	Size        int64
	ContentType string
	// Integrity is the version's digest as the upstream declares it, or "".
	Integrity string
	FetchedAt time.Time
}

// PushedArtifact is a file pushed to the proxy, written by
// PushedArtifacts.RecordLocalArtifact as one record.
type PushedArtifact struct {
	Ecosystem   string
	Name        string
	PackagePURL string
	VersionPURL string
	Filename    string
	StoragePath string
	ContentHash string
	Size        int64
	ContentType string
	// Manifest is the package manifest read from the file, or nil.
	Manifest []byte
	PushedAt time.Time
	// OneFilePerVersion is set for ecosystems whose versions have a single
	// file. Any pushed file of the version then refuses another, and
	// Integrity becomes the version's.
	OneFilePerVersion bool
	Integrity         string
}

// LocalArtifact is a pushed file as listing a package's pushes returns it.
type LocalArtifact struct {
	Artifact
	// Manifest is the package manifest read from the file, or nil.
	Manifest []byte
	// Integrity is the version's digest, or "".
	Integrity string
}

// StoredContent is a stored copy of a file, found by its content.
type StoredContent struct {
	StoragePath string
	Size        int64
	ContentType string
}

// WithheldVersion is a version a cooldown held back, and when the upstream
// published it.
type WithheldVersion struct {
	Ecosystem   string
	Name        string
	PackagePURL string
	VersionPURL string
	PublishedAt time.Time
}

// MetadataEntry is the record of a cached metadata document: where it is
// stored and what serving and revalidating it takes.
type MetadataEntry struct {
	Ecosystem       string
	Name            string
	StoragePath     string
	ETag            string
	Link            string
	ContentType     string
	ContentEncoding string
	// ContentDigest is the stored document's digest, as "sha256:<hex>".
	ContentDigest string
	// UpstreamURL is where the document was fetched from. Records written
	// before it was recorded, and by writers that don't know it, have none.
	UpstreamURL  string
	Size         int64
	LastModified time.Time
	// FetchedAt is when the document was last fetched or confirmed; zero
	// once it expired.
	FetchedAt      time.Time
	LastAccessedAt time.Time
}

// MetadataSnapshot is a version of a cached metadata document kept after it
// was replaced.
type MetadataSnapshot struct {
	Ecosystem       string
	Name            string
	StoragePath     string
	ContentType     string
	ContentEncoding string
	ContentDigest   string
	Size            int64
	// ValidFrom is when the version became current, to the millisecond.
	ValidFrom time.Time
}

// ImageManifest is what one container image manifest of a repository
// references.
type ImageManifest struct {
	// PackagePURL is the repository as its blobs are cached.
	PackagePURL string
	Digest      string
	// Refs are the digests of the manifests or blobs it references.
	Refs []string
	// TaggedAt is when a tag was last found to point at the manifest, or
	// zero for one only asked for by digest.
	TaggedAt time.Time
}

// Lease is a fetch lease this instance holds, from FetchLeases.TryFetchLease.
type Lease interface {
	// Renew extends the lease by ttl from now, and reports whether it was
	// still held.
	Renew(ttl time.Duration) (bool, error)
	// Fail marks the lease failed, so instances waiting on it stop waiting.
	Fail() error
	// Release drops the lease.
	Release() error
}
