package backend

import (
	"bytes"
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
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssigv4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"gocloud.dev/blob"

	"github.com/git-pkgs/proxy/internal/storage"
)

func TestOpenBucket(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	b, err := OpenBucket(ctx, fileURLFromPath(dir))
	if err != nil {
		t.Fatalf("OpenBucket failed: %v", err)
	}
	defer func() { _ = b.Close() }()

	if b.URL() == "" {
		t.Error("URL() should not be empty")
	}
}

func TestBlobStore(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()
	content := "test content for blob storage"

	size, hash, err := b.Store(ctx, "npm/lodash/4.17.21/lodash.tgz", strings.NewReader(content))
	if err != nil {
		t.Fatalf("Store failed: %v", err)
	}

	if size != int64(len(content)) {
		t.Errorf("size = %d, want %d", size, len(content))
	}

	h := sha256.Sum256([]byte(content))
	wantHash := hex.EncodeToString(h[:])
	if hash != wantHash {
		t.Errorf("hash = %s, want %s", hash, wantHash)
	}
}

func TestBlobOpen(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()
	content := "readable content"

	_, _, _ = b.Store(ctx, "test/read.txt", strings.NewReader(content))

	r, err := b.Open(ctx, "test/read.txt")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = r.Close() }()
	seeker, ok := r.(io.Seeker)
	if !ok {
		t.Fatal("local file reader does not implement io.Seeker")
	}
	if _, err := seeker.Seek(9, io.SeekStart); err != nil {
		t.Fatalf("Seek failed: %v", err)
	}

	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if string(data) != "content" {
		t.Errorf("content after seek = %q, want %q", string(data), "content")
	}
}

// Blob.ReadsSeekable promises seekable readers for every bucket: file://
// objects open as *os.File (checked in TestBlobOpen) and remote ones as
// *blob.Reader.
var (
	_ io.Seeker             = (*blob.Reader)(nil)
	_ storage.SeekableReads = (*Blob)(nil)
)

func TestBlobOpenNotFound(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()

	_, err := b.Open(ctx, "does/not/exist.txt")
	if !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Open non-existent = %v, want ErrNotFound", err)
	}
}

func TestBlobExists(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()

	exists, err := b.Exists(ctx, "test/exists.txt")
	if err != nil {
		t.Fatalf("Exists failed: %v", err)
	}
	if exists {
		t.Error("Exists returned true for non-existent file")
	}

	_, _, _ = b.Store(ctx, "test/exists.txt", strings.NewReader("content"))

	exists, err = b.Exists(ctx, "test/exists.txt")
	if err != nil {
		t.Fatalf("Exists after store failed: %v", err)
	}
	if !exists {
		t.Error("Exists returned false for existing file")
	}
}

func TestBlobDelete(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()

	_, _, _ = b.Store(ctx, "test/delete/nested/file.txt", strings.NewReader("content"))

	err := b.Delete(ctx, "test/delete/nested/file.txt")
	if err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	exists, _ := b.Exists(ctx, "test/delete/nested/file.txt")
	if exists {
		t.Error("file still exists after delete")
	}
}

// Delete removes the directories it leaves empty above an object, up to the
// bucket root, rather than leave a package and version directory behind for
// every evicted package. Directories that still hold anything stay.
func TestBlobDeleteRemovesEmptyDirectories(t *testing.T) {
	dir := t.TempDir()
	b := openFileBlob(t, dir)
	ctx := context.Background()
	const (
		emptied = "npm/pkg/1.0.0/0123456789abcdef/pkg.tgz"
		shared  = "npm/pkg/1.0.0/fedcba9876543210/pkg.tgz"
		kept    = "npm/pkg/1.0.0/fedcba9876543210/other.tgz"
		legacy  = "npm/pkg/2.0.0/pkg.tgz"
		gone    = "rpm/zlib/1.3/0123456789abcdef/zlib.rpm"
	)
	for _, key := range []string{emptied, shared, kept, legacy, gone} {
		if _, _, err := b.Store(ctx, key, strings.NewReader("content")); err != nil {
			t.Fatalf("Store(%q): %v", key, err)
		}
	}

	for _, key := range []string{emptied, shared, legacy, gone} {
		if err := b.Delete(ctx, key); err != nil {
			t.Fatalf("Delete(%q): %v", key, err)
		}
	}

	for _, d := range []string{
		"npm/pkg/1.0.0/0123456789abcdef",
		"npm/pkg/2.0.0",
		"rpm",
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(d))); !os.IsNotExist(err) {
			t.Errorf("empty directory %s left behind (stat err %v)", d, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "npm", "pkg", "1.0.0", "fedcba9876543210")); err != nil {
		t.Errorf("directory still holding an object removed: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("bucket root removed: %v", err)
	}
	assertReadsBack(t, b, kept, "content")
}

// A bucket at a filesystem root has a fileRoot ending in a separator, as
// "/" does for file:///. The walk still starts there and stops at the root.
func TestRemoveEmptyParentsUnderRootEndingInSeparator(t *testing.T) {
	root := t.TempDir()
	b := &Blob{fileRoot: root + string(filepath.Separator)}
	leaf := filepath.Join(root, "npm", "pkg", "1.0.0")
	if err := os.MkdirAll(leaf, dirPermissions); err != nil {
		t.Fatal(err)
	}

	b.removeEmptyParents(leaf)

	if _, err := os.Stat(filepath.Join(root, "npm")); !os.IsNotExist(err) {
		t.Errorf("empty directories left behind (stat err %v)", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Errorf("bucket root removed: %v", err)
	}
}

// A fetch storing an object while a concurrent Delete clears the empty
// directories above another one still stores its object.
func TestBlobStoreSurvivesConcurrentDelete(t *testing.T) {
	dir := t.TempDir()
	b := openFileBlob(t, dir)
	storeDuringDeletes(t, b, b)
}

// MkdirAll reports "file exists" when another process removes the empty
// directory between its mkdir and its stat, which is how a second instance on
// a shared mount shows up. Retrying it is as safe as retrying a vanished
// directory.
func TestDirVanishedCountsMkdirFileExists(t *testing.T) {
	mkdirErr := fmt.Errorf("blob (code=Unknown): %w", &fs.PathError{Op: "mkdir", Path: "/data/.healthcheck", Err: syscall.EEXIST})
	if !dirVanished(mkdirErr) {
		t.Errorf("dirVanished(%v) = false, want true", mkdirErr)
	}
	if dirVanished(&fs.PathError{Op: "open", Path: "/data/x", Err: syscall.EIO}) {
		t.Error("dirVanished(EIO) = true, want false")
	}
}

// The same holds for a Delete by another process sharing the directory, which
// the lock in this one does not hold back.
func TestBlobStoreSurvivesDeleteByAnotherProcess(t *testing.T) {
	dir := t.TempDir()
	storeDuringDeletes(t, openFileBlob(t, dir), openFileBlob(t, dir))
}

// storeDuringDeletes has deleter delete objects while store stores siblings
// in the same version directory, so each delete may clear directories the
// store is creating.
func storeDuringDeletes(t *testing.T, store, deleter *Blob) {
	t.Helper()
	ctx := context.Background()

	const rounds = 300
	var wg sync.WaitGroup
	errs := make(chan error, 2*rounds)
	for i := range rounds {
		victim := fmt.Sprintf("npm/pkg/1.0.0/%016x/pkg.tgz", 2*i)
		fetched := fmt.Sprintf("npm/pkg/1.0.0/%016x/pkg.tgz", 2*i+1)
		if _, _, err := store.Store(ctx, victim, strings.NewReader("content")); err != nil {
			t.Fatalf("Store(%q): %v", victim, err)
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := deleter.Delete(ctx, victim); err != nil {
				errs <- fmt.Errorf("Delete(%q): %w", victim, err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, _, err := store.Store(ctx, fetched, strings.NewReader("content")); err != nil {
				errs <- fmt.Errorf("Store(%q): %w", fetched, err)
			}
		}()
		wg.Wait()
		if err := store.Delete(ctx, fetched); err != nil {
			t.Fatalf("Delete(%q): %v", fetched, err)
		}
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestBlobDeleteNotFound(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()

	// Delete non-existent file should not error
	err := b.Delete(ctx, "does/not/exist.txt")
	if err != nil {
		t.Errorf("Delete non-existent = %v, want nil", err)
	}
}

func TestBlobSize(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()
	content := "size test content"

	_, _, _ = b.Store(ctx, "test/size.txt", strings.NewReader(content))

	size, err := b.Size(ctx, "test/size.txt")
	if err != nil {
		t.Fatalf("Size failed: %v", err)
	}
	if size != int64(len(content)) {
		t.Errorf("Size = %d, want %d", size, len(content))
	}
}

func TestBlobSizeNotFound(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()

	_, err := b.Size(ctx, "does/not/exist.txt")
	if !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Size non-existent = %v, want ErrNotFound", err)
	}
}

func TestBlobUsedSpace(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()

	// Empty storage
	used, err := b.UsedSpace(ctx)
	if err != nil {
		t.Fatalf("UsedSpace failed: %v", err)
	}
	if used != 0 {
		t.Errorf("UsedSpace empty = %d, want 0", used)
	}

	// Add some files
	_, _, _ = b.Store(ctx, "a.txt", strings.NewReader("aaaa"))    // 4 bytes
	_, _, _ = b.Store(ctx, "b.txt", strings.NewReader("bbbbbb"))  // 6 bytes
	_, _, _ = b.Store(ctx, "c/d.txt", strings.NewReader("ccccc")) // 5 bytes

	used, err = b.UsedSpace(ctx)
	if err != nil {
		t.Fatalf("UsedSpace failed: %v", err)
	}
	if used != 15 {
		t.Errorf("UsedSpace = %d, want 15", used)
	}
}

func TestBlobLargeFile(t *testing.T) {
	assertLargeFileRoundTrip(t, createTestBlob(t))
}

func TestBlobSignedURLUnsupported(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()

	// fileblob has no URL signer configured, so this must surface as
	// ErrSignedURLUnsupported rather than a generic error.
	_, err := b.SignedURL(ctx, "test/file.txt", time.Minute)
	if !errors.Is(err, storage.ErrSignedURLUnsupported) {
		t.Errorf("SignedURL on fileblob = %v, want ErrSignedURLUnsupported", err)
	}
}

func TestBlobSignedURLSignEndpoint(t *testing.T) {
	awsDir := t.TempDir()
	awsConfigFile := filepath.Join(awsDir, "config")
	awsCredsFile := filepath.Join(awsDir, "credentials")
	if err := os.WriteFile(awsConfigFile, nil, 0o600); err != nil {
		t.Fatalf("writing empty AWS config file: %v", err)
	}
	if err := os.WriteFile(awsCredsFile, nil, 0o600); err != nil {
		t.Fatalf("writing empty AWS credentials file: %v", err)
	}
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", awsConfigFile)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", awsCredsFile)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

	const (
		pathStyleURL = "s3://bucket?region=us-1&endpoint=http://127.0.0.1:9000&use_path_style=true"
		vhostURL     = "s3://bucket?region=us-1&endpoint=http://127.0.0.1:9000"
		signEndpoint = "https://cdn.example.com"
		artifactPath = "npm/lodash/4.17.21/lodash-4.17.21.tgz"
	)

	tests := []struct {
		name       string
		storageURL string
		opts       []Option
		host       string
		path       string
	}{
		{
			"storage endpoint without a sign endpoint",
			pathStyleURL,
			nil,
			"127.0.0.1:9000",
			"/bucket/" + artifactPath,
		},
		{
			"configured sign endpoint, reached over another host",
			pathStyleURL,
			[]Option{WithSignEndpoint(signEndpoint)},
			"cdn.example.com",
			"/bucket/" + artifactPath,
		},
		{
			"configured sign endpoint with virtual-hosted storage URL",
			vhostURL,
			[]Option{WithSignEndpoint(signEndpoint)},
			"cdn.example.com",
			"/" + artifactPath,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			b, err := OpenBucket(ctx, tt.storageURL, tt.opts...)
			if err != nil {
				t.Fatalf("OpenBucket failed: %v", err)
			}
			defer func() { _ = b.Close() }()

			signed, err := b.SignedURL(ctx, artifactPath, time.Minute)
			if err != nil {
				t.Fatalf("SignedURL failed: %v", err)
			}

			u, err := url.Parse(signed)
			if err != nil {
				t.Fatalf("parsing signed URL %q: %v", signed, err)
			}
			if u.Host != tt.host {
				t.Errorf("signed URL %q host = %q, want %q", signed, u.Host, tt.host)
			}
			// The bucket and key stay where the storage URL puts them, so the
			// request the client makes still names the object.
			if u.Path != tt.path {
				t.Errorf("signed URL path = %q, want %q", u.Path, tt.path)
			}
			assertSigV4Signature(t, u, "us-1", aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"})
		})
	}
}

// assertSigV4Signature recomputes the SigV4 presigned signature for u and
// verifies it matches u's X-Amz-Signature query parameter.
func assertSigV4Signature(t *testing.T, u *url.URL, region string, creds aws.Credentials) {
	t.Helper()

	q := u.Query()
	signTime, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if err != nil {
		t.Fatalf("parsing X-Amz-Date from %q: %v", u, err)
	}
	q.Del("X-Amz-Signature")
	unsigned := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, unsigned.String(), nil)
	if err != nil {
		t.Fatalf("creating request: %v", err)
	}
	wantSigned, _, err := awssigv4.NewSigner(func(o *awssigv4.SignerOptions) {
		o.DisableURIPathEscaping = true
	}).PresignHTTP(context.Background(), creds, req, "UNSIGNED-PAYLOAD", "s3", region, signTime)
	if err != nil {
		t.Fatalf("PresignHTTP failed: %v", err)
	}
	wantURL, err := url.Parse(wantSigned)
	if err != nil {
		t.Fatalf("parsing expected signed URL %q: %v", wantSigned, err)
	}
	if gotSig, wantSig := u.Query().Get("X-Amz-Signature"), wantURL.Query().Get("X-Amz-Signature"); gotSig != wantSig {
		t.Errorf("X-Amz-Signature = %q, want %q (for host %q)", gotSig, wantSig, u.Host)
	}
}

func TestAzureSignedURLSignEndpoint(t *testing.T) {
	t.Setenv("AZURE_STORAGE_SAS_TOKEN", "")
	t.Setenv("AZURE_STORAGE_ACCOUNT", "devstoreaccount1")
	t.Setenv("AZURE_STORAGE_KEY", "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==")
	t.Setenv("AZURE_STORAGE_PROTOCOL", "http")
	t.Setenv("AZURE_STORAGE_IS_LOCAL_EMULATOR", "true")

	ctx := context.Background()
	b, err := OpenBucket(ctx, "azblob://bucket?domain=127.0.0.1:10000", WithSignEndpoint("https://cdn.example.com"))
	if err != nil {
		t.Fatalf("OpenBucket failed: %v", err)
	}
	defer func() { _ = b.Close() }()

	signed, err := b.SignedURL(ctx, "npm/lodash/4.17.21/lodash-4.17.21.tgz", time.Minute)
	if err != nil {
		t.Fatalf("SignedURL failed: %v", err)
	}

	u, err := url.Parse(signed)
	if err != nil {
		t.Fatalf("parsing signed URL %q: %v", signed, err)
	}
	if u.Scheme != "https" || u.Host != "cdn.example.com" {
		t.Errorf("signed URL = %q, want https://cdn.example.com", signed)
	}
	if u.Query().Get("sig") == "" {
		t.Errorf("signed URL %q carries no SAS signature", signed)
	}
}

func TestRewriteSignedURLHost(t *testing.T) {
	tests := []struct {
		name    string
		signed  string
		baseURL string
		want    string
	}{
		{
			"empty base url is no-op",
			"http://127.0.0.1:9000/bucket/key?sig=abc",
			"",
			"http://127.0.0.1:9000/bucket/key?sig=abc",
		},
		{
			"replaces scheme and host",
			"http://127.0.0.1:9000/bucket/key?sig=abc",
			"https://cdn.example.com",
			"https://cdn.example.com/bucket/key?sig=abc",
		},
		{
			"preserves path and query",
			"http://minio:9000/bucket/npm/lodash/4.17.21/lodash.tgz?X-Amz-Signature=abc&X-Amz-Date=20260101",
			"https://files.example.com",
			"https://files.example.com/bucket/npm/lodash/4.17.21/lodash.tgz?X-Amz-Signature=abc&X-Amz-Date=20260101",
		},
		{
			"ignores base url path",
			"http://127.0.0.1:9000/bucket/key?sig=abc",
			"https://cdn.example.com/ignored",
			"https://cdn.example.com/bucket/key?sig=abc",
		},
		{
			"invalid base url is no-op",
			"http://127.0.0.1:9000/bucket/key?sig=abc",
			"://bad",
			"http://127.0.0.1:9000/bucket/key?sig=abc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rewriteSignedURLHost(tt.signed, tt.baseURL)
			if got != tt.want {
				t.Errorf("rewriteSignedURLHost(%q, %q) = %q, want %q", tt.signed, tt.baseURL, got, tt.want)
			}
		})
	}
}

func TestBlobOverwrite(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()

	// Store initial content
	_, _, err := b.Store(ctx, "test/file.txt", strings.NewReader("initial"))
	if err != nil {
		t.Fatalf("initial Store failed: %v", err)
	}

	// Overwrite with new content
	_, _, err = b.Store(ctx, "test/file.txt", strings.NewReader("updated"))
	if err != nil {
		t.Fatalf("update Store failed: %v", err)
	}

	// Verify updated content
	r, err := b.Open(ctx, "test/file.txt")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = r.Close() }()

	data, _ := io.ReadAll(r)
	if string(data) != "updated" {
		t.Errorf("content = %q, want %q", string(data), "updated")
	}
}

func TestOpenBucketSetsNoTmpDir(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	b, err := OpenBucket(ctx, fileURLFromPath(dir))
	if err != nil {
		t.Fatalf("OpenBucket failed: %v", err)
	}
	defer func() { _ = b.Close() }()

	// fileblob uses os.TempDir() by default for temp files, then os.Rename to
	// the final path. This fails with "invalid cross-device link" when the bucket
	// dir and os.TempDir() are on different filesystems (e.g. Docker volumes).
	// OpenBucket must set no_tmp_dir=true so temp files are created next to the
	// final path instead.
	if !strings.Contains(b.URL(), "no_tmp_dir=true") {
		t.Errorf("URL should contain no_tmp_dir=true to avoid cross-device rename errors, got %q", b.URL())
	}

	// Verify Store still works with the parameter set
	content := "cross-device test"
	_, _, err = b.Store(ctx, "test/cross-device.txt", strings.NewReader(content))
	if err != nil {
		t.Fatalf("Store failed with no_tmp_dir=true: %v", err)
	}

	r, err := b.Open(ctx, "test/cross-device.txt")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = r.Close() }()

	data, _ := io.ReadAll(r)
	if string(data) != content {
		t.Errorf("content = %q, want %q", string(data), content)
	}
}

func createTestBlob(t *testing.T) *Blob {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()

	b, err := OpenBucket(ctx, fileURLFromPath(dir))
	if err != nil {
		t.Fatalf("OpenBucket failed: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	blob, ok := b.(*Blob)
	if !ok {
		t.Fatalf("OpenBucket returned %T, want *Blob", b)
	}
	return blob
}

func fileURLFromPath(path string) string {
	if runtime.GOOS == osWindows {
		// Windows paths need file:///C:/path format
		path = filepath.ToSlash(path)
		return "file:///" + path
	}
	return "file://" + path
}

func TestOpenBucketWritesNoAttrsSidecar(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	b, err := OpenBucket(ctx, fileURLFromPath(dir))
	if err != nil {
		t.Fatalf("OpenBucket failed: %v", err)
	}
	defer func() { _ = b.Close() }()

	if _, _, err := b.Store(ctx, "pkg/thing-1.0.0.tgz", strings.NewReader("content")); err != nil {
		t.Fatalf("Store failed: %v", err)
	}

	sidecars, err := filepath.Glob(filepath.Join(dir, "*", "*.attrs"))
	if err != nil {
		t.Fatalf("Glob failed: %v", err)
	}
	if len(sidecars) != 0 {
		t.Errorf("got sidecar files %v, want none: a truncated sidecar fails reads that overlap a write", sidecars)
	}
}

// A read overlapping a write to the same key must not fail. fileblob rewrote
// its ".attrs" sidecar in place, so a reader decoding it mid-write saw a
// partial file, which the proxy served as a 502 on an artifact it held.
func TestConcurrentReadsSurviveWritesToSameKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Go opens files without FILE_SHARE_DELETE, so a writer cannot replace
		// a file a reader holds open: its rename fails with access denied
		// instead of contending. The other platforms exercise this race.
		t.Skip("Windows refuses to replace a file readers hold open")
	}
	const (
		key          = "pkg/thing-1.0.0.tgz"
		readers      = 4
		readsPerRead = 500
	)
	dir := t.TempDir()
	ctx := context.Background()

	b, err := OpenBucket(ctx, fileURLFromPath(dir))
	if err != nil {
		t.Fatalf("OpenBucket failed: %v", err)
	}
	defer func() { _ = b.Close() }()

	payload := strings.Repeat("x", 4096)
	if _, _, err := b.Store(ctx, key, strings.NewReader(payload)); err != nil {
		t.Fatalf("seeding Store failed: %v", err)
	}

	// The writer reports how it ended: a Store failure would otherwise stop
	// the writes silently and let zero read failures pass for a test that
	// never contended anything.
	done := make(chan struct{})
	var writers sync.WaitGroup
	var writes int
	var writeErr error
	writers.Add(1)
	go func() {
		defer writers.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			if _, _, err := b.Store(ctx, key, strings.NewReader(payload)); err != nil {
				writeErr = err
				return
			}
			writes++
		}
	}()

	var failures atomic.Int64
	var reading sync.WaitGroup
	for range readers {
		reading.Add(1)
		go func() {
			defer reading.Done()
			for range readsPerRead {
				r, err := b.Open(ctx, key)
				if err != nil {
					failures.Add(1)
					continue
				}
				if _, err := io.Copy(io.Discard, r); err != nil {
					failures.Add(1)
				}
				_ = r.Close()
			}
		}()
	}
	reading.Wait()
	close(done)
	writers.Wait()

	if writeErr != nil {
		t.Fatalf("writer stopped early: %v", writeErr)
	}
	if writes == 0 {
		t.Fatal("no write completed, so the reads were never contended")
	}
	if got := failures.Load(); got != 0 {
		t.Errorf("%d of %d reads failed while one writer rewrote the same key, want 0", got, readers*readsPerRead)
	}
}

// seedLegacySidecar stores key through a bucket that still writes sidecars, as
// an earlier version did, and returns the path fileblob actually used. It is
// discovered rather than assumed, so callers test the real mapping.
func seedLegacySidecar(t *testing.T, dir, key, payload string) string {
	t.Helper()
	ctx := context.Background()

	legacy, err := blob.OpenBucket(ctx, fileURLFromPath(dir)+"?no_tmp_dir=true")
	if err != nil {
		t.Fatalf("opening legacy bucket: %v", err)
	}
	if err := legacy.WriteAll(ctx, key, []byte(payload), nil); err != nil {
		t.Fatalf("legacy WriteAll: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("closing legacy bucket: %v", err)
	}

	var found []string
	walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".attrs") {
			found = append(found, path)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walking %s: %v", dir, walkErr)
	}
	if len(found) != 1 {
		t.Fatalf("got sidecars %v, want exactly one", found)
	}
	return found[0]
}

// An interrupted setAttrs leaves a partial sidecar that fails every read of the
// key, and nothing rewrites one now, so a store has to clear it.
//
// One key per storage path the proxy builds: legacy artifact keys across ecosystems,
// metadata blobs, and the Gradle build cache. Scoped npm names, Go's "!" case
// escaping and the ":" in OCI digests and Debian epochs are the characters
// most likely to part fileblob's mapping from a plain path join.
func TestStoreClearsLegacyAttrsSidecar(t *testing.T) {
	keys := []string{
		"npm/@babel/core/7.24.0/core-7.24.0.tgz",
		"maven/org.apache.commons/commons-lang3/3.14.0/commons-lang3-3.14.0.jar",
		"golang/github.com/!burnt!sushi/toml/v1.3.2/v1.3.2.zip",
		"oci/library/nginx/sha256:abc123def456/manifest",
		"debian/tzdata/1:2024a-1/tzdata_2024a-1_all.deb",
		"pypi/requests/2.31.0/requests-2.31.0-py3-none-any.whl",
		"cargo/serde/1.0.197/serde-1.0.197.crate",
		"julia/Example/a1b2c3/a1b2c3.tar.gz",
		"conda/numpy/1.26.4/numpy-1.26.4-py311.conda",
		"_metadata/npm/@babel/core/metadata",
		"_gradle/http-build-cache/0a1b2c3d4e5f",
		// Keys fileblob escapes on every platform.
		"npm/pkg//1.0.0/x.tgz",
		"npm/pkg/../1.0.0/x.tgz",
	}

	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			assertStoreClearsSidecar(t, key)
		})
	}
}

func assertStoreClearsSidecar(t *testing.T, key string) {
	t.Helper()
	const payload = "payload"
	ctx := context.Background()
	dir := t.TempDir()

	sidecar := seedLegacySidecar(t, dir, key, payload)
	if err := os.WriteFile(sidecar, []byte(`{"user.content_type":"appl`), 0o600); err != nil {
		t.Fatalf("corrupting sidecar: %v", err)
	}

	b := openFileBlob(t, dir)
	reader, err := b.bucket.NewReader(ctx, key, nil)
	if err == nil {
		_ = reader.Close()
		t.Fatal("corrupt sidecar did not fail the read, so it is not the file fileblob reads for this key")
	}

	derived := b.legacySidecarPath(key)
	if _, _, err := b.Store(ctx, key, strings.NewReader(payload)); err != nil {
		t.Fatalf("Store failed: %v", err)
	}

	if derived == "" {
		t.Fatalf("legacySidecarPath declined %q, but fileblob wrote %q", key, sidecar)
	}
	if derived != sidecar {
		t.Fatalf("derived %q, but fileblob wrote %q", derived, sidecar)
	}
	if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
		t.Errorf("sidecar still present after Store, stat err = %v", err)
	}
	assertReadsBack(t, b, key, payload)
}

func assertReadsBack(t *testing.T, b *Blob, key, want string) {
	t.Helper()
	r, err := b.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("read still failing after Store cleared the sidecar: %v", err)
	}
	defer func() { _ = r.Close() }()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if string(got) != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func openFileBlob(t *testing.T, dir string) *Blob {
	t.Helper()
	s, err := OpenBucket(context.Background(), fileURLFromPath(dir))
	if err != nil {
		t.Fatalf("OpenBucket failed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	b, ok := s.(*Blob)
	if !ok {
		t.Fatalf("got %T, want *Blob", s)
	}
	return b
}

// fileblob escapes a non-local key in a way this cannot reproduce, and one
// holding ".." resolves outside the cache directory. Removal declines both
// rather than delete the wrong file.
func TestLegacySidecarPathEscapesLikeFileblob(t *testing.T) {
	root := filepath.FromSlash("/var/cache/proxy")
	b := &Blob{fileRoot: root}
	windows := runtime.GOOS == osWindows

	for _, tc := range []struct{ key, unix, windows string }{
		{"npm/pkg/1.0.0/x.tgz", "npm/pkg/1.0.0/x.tgz", "npm/pkg/1.0.0/x.tgz"},
		{"npm/pkg//1.0.0/x.tgz", "npm/pkg/__0x2f__1.0.0/x.tgz", "npm/pkg/__0x2f__1.0.0/x.tgz"},
		{"npm/pkg/../../etc/passwd", "npm/pkg/..__0x2f__..__0x2f__etc/passwd", "npm/pkg/..__0x2f__..__0x2f__etc/passwd"},
		{"npm/pkg/1.0.0/", "npm/pkg/1.0.0__0x2f__", "npm/pkg/1.0.0__0x2f__"},
		{"npm/a\x01b", "npm/a__0x1__b", "npm/a__0x1__b"},
		{"oci/nginx/sha256:abc/manifest", "oci/nginx/sha256:abc/manifest", "oci/nginx/sha256__0x3a__abc/manifest"},
		{"debian/tzdata/1:2024a-1/x.deb", "debian/tzdata/1:2024a-1/x.deb", "debian/tzdata/1__0x3a__2024a-1/x.deb"},
		{`npm/a\b`, `npm/a\b`, "npm/a__0x5c__b"},
	} {
		want := tc.unix
		if windows {
			want = tc.windows
		}
		want = filepath.Join(root, filepath.FromSlash(want)) + attrsExt
		if got := b.legacySidecarPath(tc.key); got != want {
			t.Errorf("legacySidecarPath(%q) = %q, want %q", tc.key, got, want)
		}
	}
}

func TestLegacySidecarPathDeclinesNonLocalKeys(t *testing.T) {
	b := &Blob{fileRoot: filepath.FromSlash("/var/cache/proxy")}

	for _, key := range []string{"", ".", "..", "/etc/passwd"} {
		if got := b.legacySidecarPath(key); got != "" {
			t.Errorf("legacySidecarPath(%q) = %q, want \"\"", key, got)
		}
	}
}

// Cloud backends have no local directory, so nothing is removed for them.
func TestLegacySidecarPathEmptyForCloudBackends(t *testing.T) {
	b := &Blob{}
	if got := b.legacySidecarPath("npm/pkg/1.0.0/x.tgz"); got != "" {
		t.Errorf("legacySidecarPath = %q, want \"\" when there is no file root", got)
	}
}

// Cleanup that cannot complete must not fail the write. A non-empty directory
// at the sidecar path makes os.Remove fail with something other than not-exist
// on every platform, which is what a Windows sharing violation would look like
// here.
func TestStoreSucceedsWhenSidecarCannotBeRemoved(t *testing.T) {
	const key = "npm/pkg/1.0.0/pkg-1.0.0.tgz"
	const payload = "payload"
	dir := t.TempDir()
	ctx := context.Background()

	b := openFileBlob(t, dir)

	sidecar := filepath.Join(dir, filepath.FromSlash(key)) + ".attrs"
	if err := os.MkdirAll(filepath.Join(sidecar, "blocker"), 0o750); err != nil {
		t.Fatalf("seeding an unremovable sidecar: %v", err)
	}
	if err := os.Remove(sidecar); err == nil {
		t.Fatal("sidecar path was removable, so the test proves nothing")
	}

	if _, _, err := b.Store(ctx, key, strings.NewReader(payload)); err != nil {
		t.Errorf("Store failed because cleanup could not complete: %v", err)
	}
}

type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// A download that breaks off midway must not leave its first half behind as
// an object, or every failed fetch adds an orphan nothing ever deletes.
func TestBlobStoreFailedCopyLeavesNoObject(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()
	readErr := errors.New("connection reset")

	_, _, err := b.Store(ctx, "npm/lodash/4.17.21/lodash.tgz", &failingReader{
		data: []byte(strings.Repeat("partial", 1024)),
		err:  readErr,
	})
	if !errors.Is(err, readErr) {
		t.Fatalf("Store error = %v, want %v", err, readErr)
	}

	exists, err := b.Exists(ctx, "npm/lodash/4.17.21/lodash.tgz")
	if err != nil {
		t.Fatalf("Exists failed: %v", err)
	}
	if exists {
		t.Error("failed Store left a partial object behind")
	}
}

// A Store that fails leaves none of the directories it created behind on a
// file:// bucket.
func TestBlobStoreFailedCopyLeavesNoDirectories(t *testing.T) {
	dir := t.TempDir()
	b := openFileBlob(t, dir)
	readErr := errors.New("connection reset")

	_, _, err := b.Store(context.Background(), "npm/lodash/4.17.21/0123456789abcdef/lodash.tgz", &failingReader{
		data: []byte(strings.Repeat("partial", 1024)),
		err:  readErr,
	})
	if !errors.Is(err, readErr) {
		t.Fatalf("Store error = %v, want %v", err, readErr)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("failed Store left %d entries in the bucket root, first %q", len(entries), entries[0].Name())
	}
}

// A Store that fails because its parent is an object leaves that object in
// place: the cleanup removes only directories.
func TestBlobStoreFailedUnderObjectKeepsObject(t *testing.T) {
	dir := t.TempDir()
	b := openFileBlob(t, dir)
	ctx := context.Background()
	const parent = "npm/pkg/1.0.0/pkg.tgz"
	if _, _, err := b.Store(ctx, parent, strings.NewReader("content")); err != nil {
		t.Fatalf("Store(%q): %v", parent, err)
	}

	if _, _, err := b.Store(ctx, parent+"/child", strings.NewReader("child")); err == nil {
		t.Fatal("Store under an object succeeded")
	}

	assertReadsBack(t, b, parent, "content")
}

// Storing a small object must not allocate a large copy buffer: a Go version
// list under cooldown stores one small .info file per version.
func TestBlobStoreSmallObjectAllocatesLittle(t *testing.T) {
	b := createTestBlob(t)
	ctx := context.Background()
	content := []byte(`{"Version":"v1.0.0","Time":"2024-01-01T00:00:00Z"}`)

	const stores = 32
	const maxBytesPerStore = 128 << 10

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range stores {
		path := fmt.Sprintf("_metadata/golang/example.com/mod/v1.0.%d.info", i)
		if _, _, err := b.Store(ctx, path, bytes.NewReader(content)); err != nil {
			t.Fatalf("Store failed: %v", err)
		}
	}
	runtime.ReadMemStats(&after)

	perStore := (after.TotalAlloc - before.TotalAlloc) / stores
	if perStore > maxBytesPerStore {
		t.Errorf("Store allocated %d bytes per small object, want at most %d", perStore, maxBytesPerStore)
	}
}
