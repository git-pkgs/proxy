package metrics

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// calls is a Recorder that keeps each call as text.
type calls struct{ got []string }

func (c *calls) add(name string, args ...any) {
	c.got = append(c.got, fmt.Sprintf("%s%v", name, args))
}

func (c *calls) RecordArtifactCacheHit(e string)        { c.add("ArtifactCacheHit", e) }
func (c *calls) RecordArtifactCacheMiss(e string)       { c.add("ArtifactCacheMiss", e) }
func (c *calls) RecordMetadataCacheHit(e string, n int) { c.add("MetadataCacheHit", e, n) }
func (c *calls) RecordMetadataCacheMiss(e string)       { c.add("MetadataCacheMiss", e) }
func (c *calls) RecordMetadataServedWhileRefreshing(e string) {
	c.add("MetadataServedWhileRefreshing", e)
}
func (c *calls) RecordFetchLeaseWait(kind string) { c.add("FetchLeaseWait", kind) }
func (c *calls) RecordUpstreamFetch(e string, d time.Duration) {
	c.add("UpstreamFetch", e, d)
}
func (c *calls) RecordUpstreamError(e, errorType string, d FailureDetail) {
	c.add("UpstreamError", e, errorType, d.URL)
}
func (c *calls) RecordStorageOperation(op string, d time.Duration) {
	c.add("StorageOperation", op, d)
}
func (c *calls) RecordStorageError(op string, d FailureDetail) {
	c.add("StorageError", op, d.Path)
}
func (c *calls) RecordIntegrityFailure(e string, d FailureDetail) {
	c.add("IntegrityFailure", e, d.PURL)
}
func (c *calls) RecordMissingObject(e string) { c.add("MissingObject", e) }
func (c *calls) RecordArtifactServedUncached(e string, d FailureDetail) {
	c.add("ArtifactServedUncached", e, d.Filename)
}
func (c *calls) RecordArtifactEvicted(reason, e string) { c.add("ArtifactEvicted", reason, e) }
func (c *calls) RecordMetadataEvicted(e string)         { c.add("MetadataEvicted", e) }
func (c *calls) RecordGitRefresh(trigger, result string, d time.Duration) {
	c.add("GitRefresh", trigger, result, d)
}
func (c *calls) RecordGitServedCached(reason string) { c.add("GitServedCached", reason) }
func (c *calls) RecordScanResult(e, scanner string, allowed bool, d time.Duration) {
	c.add("ScanResult", e, scanner, allowed, d)
}
func (c *calls) RecordScanError(e, scanner, errorType string, d FailureDetail) {
	c.add("ScanError", e, scanner, errorType, d.Err)
}

// recordings calls every function a Recorder stands behind, with arguments
// that tell the functions and their parameters apart.
var recordings = []struct {
	call func()
	want string
}{
	{func() { RecordArtifactCacheHit("npm") }, "ArtifactCacheHit[npm]"},
	{func() { RecordArtifactCacheMiss("pypi") }, "ArtifactCacheMiss[pypi]"},
	{func() { RecordMetadataCacheHit("gem", 128) }, "MetadataCacheHit[gem 128]"},
	{func() { RecordMetadataCacheMiss("cargo") }, "MetadataCacheMiss[cargo]"},
	{func() { RecordMetadataServedWhileRefreshing("hex") }, "MetadataServedWhileRefreshing[hex]"},
	{func() { RecordFetchLeaseWait(CacheKindMetadata) }, "FetchLeaseWait[metadata]"},
	{func() { RecordUpstreamFetch("npm", time.Second) }, "UpstreamFetch[npm 1s]"},
	{func() { RecordUpstreamError("npm", "timeout", FailureDetail{URL: "u"}) }, "UpstreamError[npm timeout u]"},
	{func() { RecordStorageOperation("read", time.Minute) }, "StorageOperation[read 1m0s]"},
	{func() { RecordStorageError("write", FailureDetail{Path: "p"}) }, "StorageError[write p]"},
	{func() { RecordIntegrityFailure("npm", FailureDetail{PURL: "pkg:npm/a"}) }, "IntegrityFailure[npm pkg:npm/a]"},
	{func() { RecordMissingObject("url") }, "MissingObject[url]"},
	{func() { RecordArtifactServedUncached("npm", FailureDetail{Filename: "a.tgz"}) }, "ArtifactServedUncached[npm a.tgz]"},
	{func() { RecordArtifactEvicted("lru", "git") }, "ArtifactEvicted[lru git]"},
	{func() { RecordMetadataEvicted("npm") }, "MetadataEvicted[npm]"},
	{func() { RecordGitRefresh("background", "fetched", time.Second) }, "GitRefresh[background fetched 1s]"},
	{func() { RecordGitServedCached("slow") }, "GitServedCached[slow]"},
	{func() { RecordScanResult("npm", "osv", true, time.Hour) }, "ScanResult[npm osv true 1h0m0s]"},
	{func() { RecordScanError("npm", "osv", "timeout", FailureDetail{Err: errors.New("slow")}) }, "ScanError[npm osv timeout slow]"},
}

func TestEveryFunctionCallsTheRegisteredRecorder(t *testing.T) {
	rec := &calls{}
	Register(rec)
	t.Cleanup(func() { Register(nil) })

	for _, r := range recordings {
		rec.got = nil
		r.call()
		if len(rec.got) != 1 || rec.got[0] != r.want {
			t.Errorf("recorder got %q, want [%q]", rec.got, r.want)
		}
	}

	if methods := reflect.TypeFor[Recorder]().NumMethod(); methods != len(recordings) {
		t.Errorf("Recorder has %d methods, this test calls %d", methods, len(recordings))
	}
}

func TestWithoutARecorderTheCallsGoNowhere(t *testing.T) {
	for _, r := range recordings {
		r.call()
	}
}

func TestRegisterNilDropsTheRecorder(t *testing.T) {
	rec := &calls{}
	Register(rec)
	Register(nil)

	RecordArtifactCacheHit("npm")

	if len(rec.got) != 0 {
		t.Errorf("dropped recorder still got %q", rec.got)
	}
}

func TestRegisterReplacesTheRecorder(t *testing.T) {
	first, second := &calls{}, &calls{}
	Register(first)
	Register(second)
	t.Cleanup(func() { Register(nil) })

	RecordArtifactCacheHit("npm")

	if len(first.got) != 0 || len(second.got) != 1 {
		t.Errorf("first got %q, second got %q; want only the second called", first.got, second.got)
	}
}
