// Package storage defines the interface to the artifact storage behind the
// proxy cache and how artifact paths in it are built.
//
// It has no backend of its own and imports no storage driver, so packages
// that only read and write artifacts build without the cloud SDKs. The
// backends are in internal/storage/backend.
package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"
)

var (
	ErrNotFound = errors.New("artifact not found")

	// ErrSignedURLUnsupported is returned by SignedURL when the backend
	// cannot generate presigned URLs (e.g. local filesystem).
	ErrSignedURLUnsupported = errors.New("signed URLs not supported by storage backend")
)

// ObjectInfo contains metadata for a stored object.
type ObjectInfo struct {
	Path    string
	Size    int64
	ModTime time.Time
}

// Storage defines the interface for artifact storage backends.
type Storage interface {
	// Store writes content from r to the given path.
	// Returns the number of bytes written and the SHA256 hash of the content.
	Store(ctx context.Context, path string, r io.Reader) (size int64, hash string, err error)

	// Open returns a reader for the content at path.
	// The caller must close the reader when done.
	// The reader may also implement io.Seeker when seeking is efficient for the
	// storage backend. Backends must not expose io.Seeker when seeking requires
	// reading and discarding the bytes before the requested position.
	// Returns ErrNotFound if the path does not exist.
	Open(ctx context.Context, path string) (io.ReadCloser, error)

	// Exists returns true if content exists at path.
	Exists(ctx context.Context, path string) (bool, error)

	// Delete removes the content at path.
	// Returns nil if the path does not exist.
	Delete(ctx context.Context, path string) error

	// Size returns the size in bytes of content at path.
	// Returns ErrNotFound if the path does not exist.
	Size(ctx context.Context, path string) (int64, error)

	// SignedURL returns a presigned URL granting time-limited GET access to path.
	// Returns ErrSignedURLUnsupported if the backend cannot generate presigned URLs.
	SignedURL(ctx context.Context, path string, expiry time.Duration) (string, error)

	// UsedSpace returns the total bytes used by all stored content.
	UsedSpace(ctx context.Context) (int64, error)

	// URL returns the storage backend URL (e.g. "file:///path" or "s3://bucket").
	URL() string

	// Close releases any resources held by the storage backend.
	Close() error
}

// SeekableReads is implemented by backends whose Open always returns a
// reader that implements io.Seeker. It tells a caller that byte ranges can be
// served from an object without opening it first.
type SeekableReads interface {
	ReadsSeekable() bool
}

// FetchPath builds the storage path for one fetch of an artifact:
// {ecosystem}/{name}/{version}/{fetchID}/{filename}. Each fetch writes its own
// object, so no fetch overwrites or deletes another's.
func FetchPath(ecosystem, name, version, fetchID, filename string) string {
	return ecosystem + "/" + name + "/" + version + "/" + fetchID + "/" + filename
}

// fetchIDBytes sizes a fetch id: 16 hex characters keeps paths short, which
// matters on Windows, and a collision between fetches of one artifact version
// is out of reach.
const fetchIDBytes = 8

// NewFetchID returns a random id for FetchPath.
func NewFetchID() string {
	b := make([]byte, fetchIDBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// PublicObjectURL returns the address of storagePath under baseURL, a bucket
// location that serves objects anonymously, such as
// "http://rgw:7480/bucket/prefix". baseURL must include any key prefix the
// storage URL adds, since storage paths never carry it. Each path segment is
// escaped on its own so slashes keep separating keys.
func PublicObjectURL(baseURL, storagePath string) string {
	segments := strings.Split(storagePath, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.TrimSuffix(baseURL, "/") + "/" + strings.Join(segments, "/")
}
