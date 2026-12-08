// Package backend holds the artifact storage backends. OpenBucket opens one
// from a URL: Blob, on gocloud.dev/blob, or GCS for gs:// URLs.
//
//   - file:///path/to/dir - Local filesystem storage
//   - s3://bucket-name - Amazon S3
//   - s3://bucket?endpoint=http://localhost:9000 - S3-compatible (MinIO)
//   - gs://bucket-name - Google Cloud Storage (supports GKE Workload Identity
//     via Application Default Credentials)
//   - azblob://container-name - Azure Blob Storage
//
// Use OpenBucket to create a storage backend from a URL.
package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"gocloud.dev/blob"
	_ "gocloud.dev/blob/azureblob"
	_ "gocloud.dev/blob/fileblob"
	_ "gocloud.dev/blob/s3blob"
	"gocloud.dev/gcerrors"

	"github.com/git-pkgs/proxy/internal/storage"
)

const dirPermissions = 0755

const osWindows = "windows"

// Upload buffering for cloud backends. The S3 driver otherwise allocates
// (5+1) x 8 MiB part buffers up front for every object over 16 MiB, and the
// Azure driver uses 5 x 8 MiB blocks; with several large artifacts being
// cached at once that adds up to hundreds of MiB. 5 MiB is the smallest part
// S3 accepts. The file backend ignores both.
const (
	uploadBufferSize  = 5 << 20
	uploadConcurrency = 2
)

// storeCopyBufferSize is the size of the buffers Store copies with, the size
// io.Copy uses itself.
const storeCopyBufferSize = 32 << 10

var storeCopyBuffers = sync.Pool{ //nolint:gochecknoglobals // shared across stores
	New: func() any {
		buffer := make([]byte, storeCopyBufferSize)
		return &buffer
	},
}

// attrsExt is fileblob's sidecar suffix, kept only to clear sidecars an
// earlier version wrote.
const attrsExt = ".attrs"

// Blob implements Storage using gocloud.dev/blob.
// Supports local filesystem (file://) and S3 (s3://) URLs.
type Blob struct {
	bucket *blob.Bucket
	url    string

	// postSignRewriteEndpoint, when set, replaces the scheme and host of
	// presigned URLs after signing for backends that do not include the host
	// in their signature (e.g. Azure). S3 rewrites the host before signing via
	// configureS3SignEndpoint so the SigV4 Host signature matches.
	postSignRewriteEndpoint string

	// fileRoot is the directory backing a file:// bucket, empty for cloud
	// backends. Used only to clear sidecars an earlier version wrote.
	fileRoot string

	// dirs keeps Delete from removing empty directories while Store is
	// creating its object's directories and temporary file in them. Store
	// holds it shared, Delete exclusively, and only on a file:// bucket.
	dirs sync.RWMutex
}

// Option configures OpenBucket.
type Option func(*options)

type options struct {
	signEndpoint string
}

// WithSignEndpoint configures presigned URLs to use the scheme and host of
// signEndpoint (e.g. "https://storage.example.com") instead of the storage
// endpoint. For S3, the URL is signed directly against signEndpoint so the
// SigV4 Host signature matches; for other backends, the signed URL's scheme
// and host are rewritten.
func WithSignEndpoint(signEndpoint string) Option {
	return func(o *options) { o.signEndpoint = signEndpoint }
}

// OpenBucket opens a blob bucket from a URL.
//
// Supported URL schemes:
//   - file:///path/to/dir - Local filesystem storage
//   - s3://bucket-name - Amazon S3 (uses AWS_* environment variables)
//   - s3://bucket-name?region=us-east-1&endpoint=http://localhost:9000 - S3-compatible (MinIO, etc.)
//   - gs://bucket-name - Google Cloud Storage (uses Application Default Credentials;
//     supports Workload Identity on GKE/GCE without any extra configuration)
//   - azblob://container-name - Azure Blob Storage
//
// For local filesystem, the directory is created if it doesn't exist.
//
//nolint:ireturn // The URL scheme selects the storage implementation.
func OpenBucket(ctx context.Context, urlStr string, opts ...Option) (storage.Storage, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	if strings.HasPrefix(urlStr, "gs://") {
		g, err := OpenGCS(ctx, urlStr)
		if err != nil {
			return nil, err
		}
		g.postSignRewriteEndpoint = o.signEndpoint
		return g, nil
	}

	var fileRoot string

	// Handle file:// URLs specially to create the directory
	if strings.HasPrefix(urlStr, "file://") {
		path := strings.TrimPrefix(urlStr, "file://")

		// Handle file:/// (three slashes) for absolute paths
		if strings.HasPrefix(path, "/") && runtime.GOOS != osWindows {
			// Unix: file:///path -> /path
			// path is already correct
		} else if strings.HasPrefix(path, "/") && runtime.GOOS == osWindows {
			// Windows: file:///C:/path -> C:/path
			path = strings.TrimPrefix(path, "/")
		}

		// Convert forward slashes to native path separators for filesystem operations
		nativePath := filepath.FromSlash(path)

		// Ensure directory exists
		if err := os.MkdirAll(nativePath, dirPermissions); err != nil {
			return nil, fmt.Errorf("creating directory: %w", err)
		}

		// fileblob requires an absolute path with forward slashes
		absPath, err := filepath.Abs(nativePath)
		if err != nil {
			return nil, fmt.Errorf("resolving path: %w", err)
		}

		fileRoot = absPath

		// Convert back to URL format with forward slashes
		urlPath := filepath.ToSlash(absPath)
		if runtime.GOOS == osWindows {
			// Windows needs file:///C:/path format
			urlStr = "file:///" + urlPath
		} else {
			urlStr = "file://" + urlPath
		}

		// Create temp files next to the final path instead of in os.TempDir.
		// This avoids "invalid cross-device link" errors from os.Rename when
		// the bucket directory and os.TempDir are on different filesystems
		// (e.g. Docker volume mounts).
		//
		// Do not write fileblob's ".attrs" sidecar. It is rewritten with
		// os.Create, truncating in place outside the atomic rename that
		// protects the blob, so a read overlapping a write can decode a
		// partial file; a missing one defaults cleanly, a truncated one does
		// not. Nothing in the proxy needs it: Store sets no ContentType, and
		// Size reads os.Stat via Attributes.
		urlStr += "?no_tmp_dir=true&metadata=skip"
	}

	bucket, err := blob.OpenBucket(ctx, urlStr)
	if err != nil {
		return nil, fmt.Errorf("opening bucket: %w", err)
	}

	b := &Blob{bucket: bucket, url: urlStr, fileRoot: fileRoot}

	if o.signEndpoint != "" {
		var s3Client *s3.Client
		if bucket.As(&s3Client) {
			if err := configureS3SignEndpoint(s3Client, o.signEndpoint); err != nil {
				_ = bucket.Close()
				return nil, err
			}
		} else {
			b.postSignRewriteEndpoint = o.signEndpoint
		}
	}

	return b, nil
}

// configureS3SignEndpoint registers a middleware on s3Client that rewrites
// presigned request URLs to the scheme and host of signEndpoint before SigV4
// signing, while leaving regular S3 operations and object paths unchanged.
func configureS3SignEndpoint(s3Client *s3.Client, signEndpoint string) error {
	sign, err := url.Parse(signEndpoint)
	if err != nil || sign.Scheme == "" || sign.Host == "" {
		return fmt.Errorf("invalid sign endpoint %q: must be an absolute URL", signEndpoint)
	}

	*s3Client = *s3.New(s3Client.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			if _, ok := stack.Finalize.Get("PresignHTTPRequest"); !ok {
				return nil
			}
			return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc(
				"signEndpointHost",
				func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (
					middleware.FinalizeOutput, middleware.Metadata, error,
				) {
					if req, ok := in.Request.(*smithyhttp.Request); ok {
						req.URL.Scheme = sign.Scheme
						req.URL.Host = sign.Host
						req.Host = sign.Host
					}
					return next.HandleFinalize(ctx, in)
				},
			), "PresignHTTPRequest", middleware.Before)
		})
	})
	return nil
}

// legacySidecarPath gives the ".attrs" path an earlier version wrote for key,
// or "" when that path would not be a file inside fileRoot.
func (b *Blob) legacySidecarPath(key string) string {
	if p := b.localPath(key); p != "" {
		return p + attrsExt
	}
	return ""
}

// localPath gives the file fileblob keeps key in, or "" when that would not
// be a file inside fileRoot.
//
// The key is escaped the way fileblob escapes it on the way to disk.
// filepath.Localize then validates the escaped form: it rejects an empty,
// absolute or ".." path, and "." would name fileRoot itself. What it declines
// are keys the proxy never produces.
func (b *Blob) localPath(key string) string {
	if b.fileRoot == "" {
		return ""
	}
	rel, err := filepath.Localize(escapeKey(key))
	if err != nil || rel == "." {
		return ""
	}
	return filepath.Join(b.fileRoot, rel)
}

// escapeKey mirrors fileblob's unexported escapeKey, which hex-escapes a rune
// as "__0x<hex>__". Slashes stay as "/" for filepath.Localize to convert.
func escapeKey(key string) string {
	runes := []rune(key)
	var out strings.Builder
	for i, r := range runes {
		if escapeRune(runes, i) {
			fmt.Fprintf(&out, "__%#x__", r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// escapeRune is fileblob's rule for which runes of a key to escape: control
// characters, a raw path separator, a slash that would form "../", "//" or
// end the key, and on Windows the characters its filesystem reserves.
func escapeRune(r []rune, i int) bool {
	c := r[i]
	switch {
	case c < ' ':
		return true
	case os.PathSeparator != '/' && c == os.PathSeparator:
		return true
	case i > 1 && c == '/' && r[i-1] == '.' && r[i-2] == '.':
		return true
	case i > 0 && c == '/' && r[i-1] == '/':
		return true
	case c == '/' && i == len(r)-1:
		return true
	case os.PathSeparator == '\\' && strings.ContainsRune(`<>:"|?*`, c):
		return true
	}
	return false
}

// clearLegacySidecar removes the ".attrs" file an earlier version wrote for
// key. Nothing rewrites one now, so a sidecar left partial by an interrupted
// write would fail every read of that key for good. Removing is atomic where
// the rewrite was not, so a concurrent reader gets the whole old file or
// nothing.
//
// Failure is deliberately not fatal. Usually the key never had a sidecar and
// os.Remove reports not-exist. A real failure leaves exactly the state this
// change inherited, while failing the write would turn a cleanup miss into a
// failed request. Windows makes that concrete: Go opens files without
// FILE_SHARE_DELETE, so a reader holding the sidecar open blocks deletion, and
// that reader is the very workload this change protects. The next store of the
// key retries.
func (b *Blob) clearLegacySidecar(key string) {
	if sidecar := b.legacySidecarPath(key); sidecar != "" {
		_ = os.Remove(sidecar)
	}
}

func (b *Blob) Store(ctx context.Context, path string, r io.Reader) (int64, string, error) {
	b.clearLegacySidecar(path)

	// Compute hash while writing
	h := sha256.New()
	tee := io.TeeReader(r, h)

	// gocloud commits whatever was written when the writer closes, unless
	// its context is cancelled first, so a failed copy cancels it to abort.
	writeCtx, abort := context.WithCancel(ctx)
	defer abort()

	opts := &blob.WriterOptions{
		BufferSize:     uploadBufferSize,
		MaxConcurrency: uploadConcurrency,
	}
	w, err := b.newWriter(writeCtx, path, opts)
	if err != nil {
		return 0, "", fmt.Errorf("creating writer: %w", err)
	}

	// Hide the writer's ReadFrom, which allocates a 1 MiB buffer on every
	// call, however small the object, so the copy uses a pooled buffer.
	buffer := storeCopyBuffers.Get().(*[]byte)
	defer storeCopyBuffers.Put(buffer)
	size, err := io.CopyBuffer(struct{ io.Writer }{w}, tee, *buffer)
	if err != nil {
		abort()
		_ = w.Close()
		return 0, "", fmt.Errorf("writing content: %w", err)
	}

	if err := w.Close(); err != nil {
		return 0, "", fmt.Errorf("closing writer: %w", err)
	}

	hash := hex.EncodeToString(h.Sum(nil))
	return size, hash, nil
}

// newWriterAttempts bounds how often newWriter retries a writer whose
// directory another process's Delete removed.
const newWriterAttempts = 3

// newWriter opens a writer for path. On a file:// bucket, fileblob creates
// the object's directories and then its temporary file in them, which keeps
// them from being removed from then on. A Delete clearing the empty
// directories above another object must not remove one of them in between:
// dirs keeps that from happening in this process, and for another process
// sharing the directory newWriter opens again when a directory vanished.
// The writer opens the file eagerly there, so that this happens here rather
// than on the first write, once the reader can no longer be replayed;
// fileblob stores no content type anyway.
func (b *Blob) newWriter(ctx context.Context, path string, opts *blob.WriterOptions) (*blob.Writer, error) {
	if b.fileRoot == "" {
		return b.bucket.NewWriter(ctx, path, opts)
	}
	eager := *opts
	eager.DisableContentTypeDetection = true
	b.dirs.RLock()
	defer b.dirs.RUnlock()
	for attempt := 1; ; attempt++ {
		w, err := b.bucket.NewWriter(ctx, path, &eager)
		if err == nil || attempt == newWriterAttempts || !dirVanished(err) {
			return w, err
		}
		time.Sleep(time.Duration(attempt) * newWriterBackoff)
	}
}

// newWriterBackoff is how long newWriter waits before its first retry, and
// it waits that much longer before each further one, so that a directory
// another process is removing is gone by then.
const newWriterBackoff = 10 * time.Millisecond

// dirVanished reports whether creating a directory or file failed because a
// directory on its path was removed meanwhile. Linux reports ENOENT. Darwin
// reports EINVAL when mkdir runs in a directory being removed, and Windows
// ERROR_ACCESS_DENIED while the directory is pending deletion. A real
// permission error reports that too, and is retried as well, at the cost of
// the backoff.
func dirVanished(err error) bool {
	if runtime.GOOS == osWindows && errors.Is(err, fs.ErrPermission) {
		return true
	}
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EINVAL)
}

func (b *Blob) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	if localPath := b.localPath(path); localPath != "" {
		r, err := os.Open(localPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, storage.ErrNotFound
			}
			return nil, fmt.Errorf("opening local reader: %w", err)
		}
		return r, nil
	}

	r, err := b.bucket.NewReader(ctx, path, nil)
	if err != nil {
		if isNotExist(err) {
			return nil, storage.ErrNotFound
		}
		return nil, fmt.Errorf("opening reader: %w", err)
	}
	return r, nil
}

// ReadsSeekable reports that Open returns seekable readers: an *os.File for
// file:// buckets and a *blob.Reader, which seeks with a ranged read,
// otherwise.
func (b *Blob) ReadsSeekable() bool { return true }

func (b *Blob) Exists(ctx context.Context, path string) (bool, error) {
	exists, err := b.bucket.Exists(ctx, path)
	if err != nil {
		return false, fmt.Errorf("checking existence: %w", err)
	}
	return exists, nil
}

// Delete removes the object at path. On a file:// bucket it also removes the
// directories above the object that it leaves empty, up to the bucket root,
// since fileblob leaves directories behind. Without that every evicted
// package would keep its package and version directories for good. See
// newWriter for a Store creating its directories in one of them meanwhile.
func (b *Blob) Delete(ctx context.Context, path string) error {
	err := b.bucket.Delete(ctx, path)
	if err != nil && !isNotExist(err) {
		return fmt.Errorf("deleting object: %w", err)
	}
	if p := b.localPath(path); p != "" {
		b.dirs.Lock()
		b.removeEmptyParents(filepath.Dir(p))
		b.dirs.Unlock()
	}
	return nil
}

// removeEmptyParents removes dir and then each directory above it while
// they are empty, stopping below fileRoot. os.Remove fails, harmlessly, on a
// directory that holds anything, which ends the walk.
func (b *Blob) removeEmptyParents(dir string) {
	// A bucket at a filesystem root, such as file:///, has a fileRoot that
	// already ends in a separator.
	below := b.fileRoot
	if !strings.HasSuffix(below, string(filepath.Separator)) {
		below += string(filepath.Separator)
	}
	for dir != b.fileRoot && strings.HasPrefix(dir, below) {
		if os.Remove(dir) != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

func (b *Blob) SignedURL(ctx context.Context, path string, expiry time.Duration) (string, error) {
	signed, err := b.bucket.SignedURL(ctx, path, &blob.SignedURLOptions{
		Method: http.MethodGet,
		Expiry: expiry,
	})
	if err != nil {
		if gcerrors.Code(err) == gcerrors.Unimplemented {
			return "", storage.ErrSignedURLUnsupported
		}
		return "", fmt.Errorf("signing URL: %w", err)
	}
	if b.postSignRewriteEndpoint != "" {
		signed = rewriteSignedURLHost(signed, b.postSignRewriteEndpoint)
	}
	return signed, nil
}

// rewriteSignedURLHost replaces the scheme and host of a signed URL with those
// from baseURL, preserving the path and query (which carry the signature).
// Returns signed unchanged if baseURL is empty or either URL fails to parse.
func rewriteSignedURLHost(signed, baseURL string) string {
	if baseURL == "" {
		return signed
	}
	s, err := url.Parse(signed)
	if err != nil {
		return signed
	}
	b, err := url.Parse(baseURL)
	if err != nil || b.Scheme == "" || b.Host == "" {
		return signed
	}
	s.Scheme = b.Scheme
	s.Host = b.Host
	return s.String()
}

func (b *Blob) Size(ctx context.Context, path string) (int64, error) {
	attrs, err := b.bucket.Attributes(ctx, path)
	if err != nil {
		if isNotExist(err) {
			return 0, storage.ErrNotFound
		}
		return 0, fmt.Errorf("getting attributes: %w", err)
	}
	return attrs.Size, nil
}

func (b *Blob) UsedSpace(ctx context.Context) (int64, error) {
	var total int64

	iter := b.bucket.List(nil)
	for {
		obj, err := iter.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("listing objects: %w", err)
		}
		total += obj.Size
	}

	return total, nil
}

// ListPrefix returns object metadata for keys under a prefix.
func (b *Blob) ListPrefix(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	iter := b.bucket.List(&blob.ListOptions{Prefix: prefix})
	objects := make([]storage.ObjectInfo, 0)

	for {
		obj, err := iter.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing objects: %w", err)
		}
		if obj.IsDir {
			continue
		}

		info := storage.ObjectInfo{
			Path:    obj.Key,
			Size:    obj.Size,
			ModTime: obj.ModTime,
		}

		objects = append(objects, info)
	}

	return objects, nil
}

func (b *Blob) Close() error {
	return b.bucket.Close()
}

func (b *Blob) URL() string {
	return b.url
}

func isNotExist(err error) bool {
	return gcerrors.Code(err) == gcerrors.NotFound
}
