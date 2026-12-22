package handler

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/git-pkgs/registries/fetch"
)

func sha256Hex(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func sha256SRI(data string) string {
	sum := sha256.Sum256([]byte(data))
	return "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
}

func sha384SRI(data string) string {
	sum := sha512.Sum384([]byte(data))
	return "sha384-" + base64.StdEncoding.EncodeToString(sum[:])
}

func sha512SRI(data string) string {
	sum := sha512.Sum512([]byte(data))
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

func wrapIntegrityReader(t *testing.T, source io.ReadCloser, contentHash, native string, onMismatch func(string)) io.ReadCloser {
	t.Helper()
	checks, err := newIntegrityChecks(contentHash, native)
	if err != nil {
		t.Fatalf("newIntegrityChecks: %v", err)
	}
	reader, err := checks.newVerifyingReader(source, onMismatch, false)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	return reader
}

func TestNewIntegrityChecksCollectsAlgorithms(t *testing.T) {
	checks, err := newIntegrityChecks(
		sha256Hex("hello"),
		strings.Join([]string{sha256SRI("first"), sha512SRI("second"), sha384SRI("third"), sha512SRI("alternative")}, " "),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(checks.algorithms) != 5 {
		t.Fatalf("algorithms = %v, want 5 entries", checks.algorithms)
	}
	if len(checks.native) != 4 {
		t.Errorf("native digests = %d, want 4", len(checks.native))
	}
}

func TestNewIntegrityChecksRejectsMalformedMetadata(t *testing.T) {
	tests := []struct {
		name        string
		contentHash string
		native      string
	}{
		{name: "short content hash", contentHash: "abc123"},
		{name: "non-hex content hash", contentHash: strings.Repeat("z", sha256.Size*2)},
		{name: "missing SRI separator", native: "sha512"},
		{name: "malformed SRI base64", native: "sha512-not!base64"},
		{name: "wrong SRI length", native: "sha512-" + base64.StdEncoding.EncodeToString([]byte("short"))},
		{name: "unsupported SRI algorithm", native: "md5-1B2M2Y8AsgTpgAmY7PhCfg=="},
		{name: "invalid SRI alternative", native: sha512SRI("valid") + " sha384-nope"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := newIntegrityChecks(test.contentHash, test.native); err == nil {
				t.Fatal("newIntegrityChecks returned nil error")
			}
		})
	}
}

// TestIntegrityChecksVerifyRegistryChecksum checks native metadata given as
// an algorithm-prefixed hex checksum, the form recorded for a registry's SHA-1
// shasum, which is not SRI.
func TestIntegrityChecksVerifyRegistryChecksum(t *testing.T) {
	const data = "hello world"
	checksum := "sha1-" + sha1Hex(data)
	checks, err := newIntegrityChecks(sha256Hex(data), checksum)
	if err != nil {
		t.Fatalf("newIntegrityChecks(%q): %v", checksum, err)
	}
	for _, tt := range []struct {
		name, body   string
		wantMismatch bool
	}{
		{"matching", data, false},
		{"mismatched", "other bytes", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var reasons []string
			reader, err := checks.wrapFailOnMismatch(io.NopCloser(strings.NewReader(tt.body)), func(reason string) { reasons = append(reasons, reason) })
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadAll(reader)
			gotNative := slices.ContainsFunc(reasons, func(r string) bool { return strings.HasPrefix(r, "integrity: ") })
			if gotNative != tt.wantMismatch {
				t.Errorf("checksum mismatch reported = %v, want %v (reasons %q)", gotNative, tt.wantMismatch, reasons)
			}
		})
	}
}

func TestVerifyingReader(t *testing.T) {
	const data = "hello world"
	goodSHA := sha256Hex(data)
	goodSRI := sha512SRI(data)

	tests := []struct {
		name      string
		hash      string
		sri       string
		wantCalls int
	}{
		{name: "both match", hash: goodSHA, sri: goodSRI},
		{name: "SHA-256 only match", hash: goodSHA},
		{name: "SRI only match", sri: goodSRI},
		{name: "SHA-256 mismatch", hash: sha256Hex("other"), wantCalls: 1},
		{name: "SRI mismatch", sri: sha512SRI("other"), wantCalls: 1},
		{name: "both mismatch", hash: sha256Hex("other"), sri: sha512SRI("other"), wantCalls: 2},
		{name: "no checks"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			reader := wrapIntegrityReader(t, io.NopCloser(strings.NewReader(data)), test.hash, test.sri,
				func(reason string) { calls = append(calls, reason) })

			got, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if string(got) != data {
				t.Errorf("data corrupted: got %q", got)
			}
			if err := reader.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if len(calls) != test.wantCalls {
				t.Errorf("onMismatch called %d times, want %d: %v", len(calls), test.wantCalls, calls)
			}
		})
	}
}

func TestVerifyingReaderPreservesSeekCapability(t *testing.T) {
	const data = "hello world"
	checks, err := newIntegrityChecks(sha256Hex("different"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("ordinary reads stay verified", func(t *testing.T) {
		source := &seekableCloseTrackingReader{Reader: bytes.NewReader([]byte(data))}
		var calls int
		reader, err := checks.wrapFailOnMismatch(source, func(string) { calls++ })
		if err != nil {
			t.Fatal(err)
		}

		got, err := io.ReadAll(reader)
		if !errors.Is(err, ErrArtifactDigestMismatch) || len(got) != 0 {
			t.Errorf("ReadAll = %q, %v; want no bytes and a digest mismatch", got, err)
		}
		if calls != 1 {
			t.Errorf("onMismatch called %d times, want 1", calls)
		}
		if err := reader.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if source.closeCount != 1 {
			t.Errorf("source closed %d times, want 1", source.closeCount)
		}
	})

	t.Run("seek bypasses whole-object verification", func(t *testing.T) {
		source := &seekableCloseTrackingReader{Reader: bytes.NewReader([]byte(data))}
		var calls int
		reader, err := checks.wrapFailOnMismatch(source, func(string) { calls++ })
		if err != nil {
			t.Fatal(err)
		}
		seeker, ok := reader.(io.Seeker)
		if !ok {
			t.Fatal("seekable source did not retain io.Seeker")
		}
		if _, err := seeker.Seek(6, io.SeekStart); err != nil {
			t.Fatalf("Seek: %v", err)
		}

		got, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(got) != "world" {
			t.Errorf("data after seek = %q, want %q", got, "world")
		}
		if calls != 0 {
			t.Errorf("onMismatch called %d times for a partial read, want 0", calls)
		}
		if err := reader.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if source.closeCount != 1 {
			t.Errorf("source closed %d times, want 1", source.closeCount)
		}
	})
}

type seekableCloseTrackingReader struct {
	*bytes.Reader
	closeCount int
}

func (r *seekableCloseTrackingReader) Close() error {
	r.closeCount++
	return nil
}

func TestVerifyingReaderUsesStrongestNativeAlgorithm(t *testing.T) {
	const data = "artifact"
	tests := []struct {
		name      string
		native    string
		wantCalls int
	}{
		{
			name:      "weaker match does not override stronger mismatch",
			native:    sha256SRI(data) + " " + sha512SRI("other"),
			wantCalls: 1,
		},
		{
			name:   "stronger match ignores weaker mismatch",
			native: sha256SRI("other") + " " + sha512SRI(data),
		},
		{
			name:   "same algorithm alternative matches",
			native: sha512SRI("other") + " " + sha512SRI(data),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls int
			reader := wrapIntegrityReader(t, io.NopCloser(strings.NewReader(data)), "", test.native, func(string) { calls++ })
			if _, err := io.Copy(io.Discard, reader); err != nil {
				t.Fatal(err)
			}
			if calls != test.wantCalls {
				t.Errorf("onMismatch called %d times, want %d", calls, test.wantCalls)
			}
		})
	}
}

func TestVerifyingReaderMismatchMessages(t *testing.T) {
	const data = "actual"
	wantHash := sha256Hex("expected")
	wantSRI := sha512SRI("expected")
	var reasons []string
	reader := wrapIntegrityReader(t, io.NopCloser(strings.NewReader(data)), wantHash, wantSRI,
		func(reason string) { reasons = append(reasons, reason) })
	if _, err := io.Copy(io.Discard, reader); err != nil {
		t.Fatal(err)
	}
	if len(reasons) != 2 {
		t.Fatalf("reasons = %v, want two", reasons)
	}
	wantContentReason := "content_hash: integrity mismatch: expected " + sha256SRI("expected") + ", calculated " + sha256SRI(data)
	if reasons[0] != wantContentReason {
		t.Errorf("content reason = %q, want %q", reasons[0], wantContentReason)
	}
	wantNativeReason := "integrity: integrity mismatch: expected " + wantSRI + ", calculated " + sha512SRI(data)
	if reasons[1] != wantNativeReason {
		t.Errorf("native reason = %q, want %q", reasons[1], wantNativeReason)
	}
}

func TestVerifyingReaderPassthrough(t *testing.T) {
	source := io.NopCloser(strings.NewReader("x"))
	reader := wrapIntegrityReader(t, source, "", "", func(string) { t.Fatal("should not be called") })
	if reader != source {
		t.Error("expected passthrough when no hashes were provided")
	}
}

type closeTrackingReader struct {
	io.Reader
	closed bool
}

func (r *closeTrackingReader) Close() error {
	r.closed = true
	return nil
}

func TestVerifyingReaderPartialRead(t *testing.T) {
	source := &closeTrackingReader{Reader: strings.NewReader("hello world")}
	var calls int
	reader := wrapIntegrityReader(t, source, sha256Hex("other"), "", func(string) { calls++ })

	buffer := make([]byte, 5)
	_, _ = reader.Read(buffer)
	_ = reader.Close()

	if calls != 0 {
		t.Errorf("onMismatch called %d times for partial read, want 0", calls)
	}
	if !source.closed {
		t.Error("Close was not forwarded to the source")
	}
}

func TestVerifyingReaderNonEOFError(t *testing.T) {
	var calls int
	reader := wrapIntegrityReader(t, io.NopCloser(errorFixtureReader{}), sha256Hex("data"), "", func(string) { calls++ })
	if _, err := io.ReadAll(reader); !errors.Is(err, errIntegrityReadFixture) {
		t.Fatalf("ReadAll error = %v", err)
	}
	if calls != 0 {
		t.Errorf("onMismatch called %d times after non-EOF error", calls)
	}
}

var errIntegrityReadFixture = errors.New("integrity read fixture")

type errorFixtureReader struct{}

func (errorFixtureReader) Read(p []byte) (int, error) {
	return copy(p, "data"), errIntegrityReadFixture
}

func TestVerifyingReaderVerifyOnce(t *testing.T) {
	var calls int
	reader := wrapIntegrityReader(t, io.NopCloser(strings.NewReader("x")), sha256Hex("y"), "", func(string) { calls++ })
	_, _ = io.ReadAll(reader)
	_ = reader.Close()
	_ = reader.Close()
	if calls != 1 {
		t.Errorf("onMismatch called %d times, want 1", calls)
	}
}

// TestCorruptCachedArtifactAbortsResponse serves a cached artifact whose
// stored bytes no longer match its digest through a real server and client.
// The client must see a failed, short body rather than a complete response.
func TestCorruptCachedArtifactAbortsResponse(t *testing.T) {
	proxy, db, store, _ := setupTestProxy(t)
	content := strings.Repeat("cached content ", 10000)
	seedPackage(t, db, store, "npm", "corrupt", "1.0.0", "corrupt-1.0.0.tgz", content)
	seeded, err := db.GetArtifact("pkg:npm/corrupt@1.0.0", "corrupt-1.0.0.tgz")
	if err != nil || seeded == nil || !seeded.StoragePath.Valid {
		t.Fatalf("seeded record = %+v (err %v), want a storage path", seeded, err)
	}
	tampered := []byte(content)
	tampered[len(tampered)-1] = '!'
	store.files[seeded.StoragePath.String] = tampered

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, err := proxy.GetCachedArtifact(r.Context(), "npm", "corrupt", "1.0.0", "corrupt-1.0.0.tgz")
		if err != nil || result == nil {
			http.Error(w, "not cached", http.StatusInternalServerError)
			return
		}
		ServeArtifactRequest(w, r, result)
	}))
	t.Cleanup(server.Close)

	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if resp.ContentLength != int64(len(content)) {
		t.Fatalf("Content-Length = %d, want %d", resp.ContentLength, len(content))
	}
	body, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Error("reading a corrupted cached artifact succeeded, want an error")
	}
	if int64(len(body)) >= resp.ContentLength {
		t.Errorf("read %d bytes, want fewer than Content-Length %d", len(body), resp.ContentLength)
	}
	if !bytes.HasPrefix(tampered, body) {
		t.Error("body is not a prefix of the stored bytes")
	}

	artifact, err := db.GetArtifact("pkg:npm/corrupt@1.0.0", "corrupt-1.0.0.tgz")
	if err != nil || artifact == nil || artifact.StoragePath.Valid {
		t.Errorf("record = %+v (err %v), want it cleared", artifact, err)
	}
}

func TestFailOnMismatchHoldsBackFinalChunk(t *testing.T) {
	data := strings.Repeat("0123456789", 1000)
	for _, tt := range []struct {
		name   string
		source func(string) io.Reader
	}{
		{"single reads", func(s string) io.Reader { return strings.NewReader(s) }},
		{"one byte reads", func(s string) io.Reader { return iotest.OneByteReader(strings.NewReader(s)) }},
		{"data with EOF", func(s string) io.Reader { return iotest.DataErrReader(strings.NewReader(s)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checks, err := newIntegrityChecks(sha256Hex(data), "")
			if err != nil {
				t.Fatal(err)
			}

			reader, err := checks.wrapFailOnMismatch(io.NopCloser(tt.source(data)), func(string) {
				t.Error("onMismatch called for matching bytes")
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(reader)
			if err != nil || string(got) != data {
				t.Errorf("matching read = %d bytes, %v; want %d bytes, nil", len(got), err, len(data))
			}

			var calls int
			tampered := data[:len(data)-1] + "!"
			reader, err = checks.wrapFailOnMismatch(io.NopCloser(tt.source(tampered)), func(string) { calls++ })
			if err != nil {
				t.Fatal(err)
			}
			got, err = io.ReadAll(reader)
			if !errors.Is(err, ErrArtifactDigestMismatch) {
				t.Errorf("mismatched read error = %v, want ErrArtifactDigestMismatch", err)
			}
			if len(got) >= len(tampered) || !strings.HasPrefix(tampered, string(got)) {
				t.Errorf("mismatched read returned %d of %d bytes, want a strict prefix", len(got), len(tampered))
			}
			if calls != 1 {
				t.Errorf("onMismatch called %d times, want 1", calls)
			}
		})
	}
}

// TestFetchWithDigestVerifiesEveryAlgorithm checks that a sha512 digest is
// verified before the artifact is cached, like a sha256 one, and that a digest
// whose algorithm can't be verified is refused without fetching.
func TestFetchWithDigestVerifiesEveryAlgorithm(t *testing.T) {
	const content = "blob content"
	sum512 := sha512.Sum512([]byte(content))
	tests := []struct {
		name, digest string
		wantErr      error
	}{
		{"sha256", "sha256:" + sha256Hex(content), nil},
		{"sha512", "sha512:" + hex.EncodeToString(sum512[:]), nil},
		{"mismatched sha256", "sha256:" + sha256Hex("other"), ErrArtifactDigestMismatch},
		{"mismatched sha512", "sha512:" + strings.Repeat("a", 128), ErrArtifactDigestMismatch},
		{"unsupported algorithm", "sha1:" + strings.Repeat("a", 40), ErrUnsupportedDigest},
		{"malformed sha512", "sha512:abc", ErrUnsupportedDigest},
	}
	for _, stream := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
				checkFetchWithDigest(t, stream, content, tt.digest, tt.wantErr)
			})
		}
	}
}

func checkFetchWithDigest(t *testing.T, stream bool, content, digest string, wantErr error) {
	t.Helper()
	proxy, _, _, fetcher := setupTestProxy(t)
	proxy.StreamArtifacts = stream
	fetcher.artifact = &fetch.Artifact{Body: io.NopCloser(strings.NewReader(content))}

	result, err := proxy.StreamAcquire(t.Context(), ArtifactRequest{
		Ecosystem: "oci", Name: "library/demo", Version: digest, Filename: digest,
		DownloadURL: "https://registry.example/v2/library/demo/blobs/" + digest, Digest: digest,
	})
	if err == nil {
		var body []byte
		body, err = io.ReadAll(result.Reader)
		_ = result.Reader.Close()
		if err == nil && string(body) != content {
			t.Errorf("body = %q, want %q", body, content)
		}
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want %v", err, wantErr)
	}
	if errors.Is(wantErr, ErrUnsupportedDigest) && fetcher.fetchCalled {
		t.Error("fetched an artifact whose digest can't be verified")
	}
	cached, err := proxy.GetCachedArtifact(t.Context(), "oci", "library/demo", digest, digest)
	if err != nil {
		t.Fatal(err)
	}
	if cached != nil {
		_ = cached.Reader.Close()
	}
	if wantCached := wantErr == nil && !stream; (cached != nil) != wantCached {
		t.Errorf("cached = %v, want %v", cached != nil, wantCached)
	}
}

// BenchmarkStoredObjectVerification compares verifying a cache hit with
// every recorded digest (SHA-256 content hash plus npm's SHA-512) against
// the content hash alone.
func BenchmarkStoredObjectVerification(b *testing.B) {
	data := strings.Repeat("x", 8<<20)
	checks, err := newIntegrityChecks(sha256Hex(data), sha512SRI(data))
	if err != nil {
		b.Fatal(err)
	}
	for _, bench := range []struct {
		name   string
		checks integrityChecks
	}{
		{"all digests", checks},
		{"content hash", checks.forStoredObject()},
	} {
		b.Run(bench.name, func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			buf := make([]byte, 32<<10)
			for b.Loop() {
				reader, err := bench.checks.wrapFailOnMismatch(io.NopCloser(strings.NewReader(data)), func(reason string) {
					b.Fatal(reason)
				})
				if err != nil {
					b.Fatal(err)
				}
				if _, err := io.CopyBuffer(io.Discard, reader, buf); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestFailOnMismatchPooledHoldBuffer reads bodies the way an artifact
// response does, with read sizes that move the held chunk between pooled and
// larger buffers, from several readers at once so a buffer shared between
// them shows up as wrong bytes.
func TestFailOnMismatchPooledHoldBuffer(t *testing.T) {
	sizes := []int{artifactCopyBufferSize, 7, holdBufferSize + 1, artifactCopyBufferSize, 1}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			data := bytes.Repeat([]byte{byte('a' + i)}, 5*holdBufferSize+i)
			checks, err := newIntegrityChecks(sha256Hex(string(data)), "")
			if err != nil {
				t.Error(err)
				return
			}
			reader, err := checks.wrapFailOnMismatch(io.NopCloser(bytes.NewReader(data)), func(string) {
				t.Error("onMismatch called for matching bytes")
			})
			if err != nil {
				t.Error(err)
				return
			}
			var got bytes.Buffer
			for n := 0; ; n++ {
				p := make([]byte, sizes[n%len(sizes)])
				k, err := reader.Read(p)
				got.Write(p[:k])
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
			if !bytes.Equal(got.Bytes(), data) {
				t.Errorf("reader %d read %d bytes, want %d of its own", i, got.Len(), len(data))
			}
			if v := reader.(*verifyingReader); v.pooled != nil || v.held != nil {
				t.Errorf("reader %d still holds its buffer after EOF", i)
			}
		})
	}
	wg.Wait()
}

// TestFailOnMismatchReturnsPooledHoldBuffer reads a body only in copy-buffer
// sized reads, as an artifact response does, so the held chunk stays in a
// pooled buffer until EOF, which gives it back.
func TestFailOnMismatchReturnsPooledHoldBuffer(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 3*holdBufferSize/10)
	checks, err := newIntegrityChecks(sha256Hex(string(data)), "")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := checks.wrapFailOnMismatch(io.NopCloser(bytes.NewReader(data)), func(string) {
		t.Error("onMismatch called for matching bytes")
	})
	if err != nil {
		t.Fatal(err)
	}
	v := reader.(*verifyingReader)
	var got bytes.Buffer
	p := make([]byte, artifactCopyBufferSize)
	for {
		n, err := reader.Read(p)
		got.Write(p[:n])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if v.pooled == nil {
			t.Fatalf("no pooled buffer after reading %d bytes", got.Len())
		}
	}
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("read %d bytes, want %d", got.Len(), len(data))
	}
	if v.pooled != nil || v.held != nil {
		t.Error("buffer still held after EOF")
	}
}
