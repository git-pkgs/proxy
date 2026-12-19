package handler

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/records"
	"github.com/git-pkgs/registries/fetch"
)

// coreStore is a Store with none of the optional interfaces, as a key-value
// store might be.
type coreStore struct{ records.Store }

// The features that need more than a Store turn off without its optional
// interfaces, and everything else keeps working.
func TestStoreWithoutOptionalInterfaces(t *testing.T) {
	proxy, db, _, fetcher := setupTestProxy(t)
	proxy.DB = coreStore{database.NewRecordStore(db)}
	proxy.HostedEnabled = true
	ctx := context.Background()

	target, err := HostedTargetFor("npm", "request", "2.88.3", "")
	if err != nil {
		t.Fatalf("HostedTargetFor: %v", err)
	}
	if _, err := proxy.PushLocalArtifact(ctx, "npm", target, strings.NewReader(pushedTarball), "application/gzip", ""); !errors.Is(err, errHostedNoStore) {
		t.Errorf("PushLocalArtifact error = %v, want %v", err, errHostedNoStore)
	}
	if _, err := proxy.LocalArtifacts("npm", "request"); !errors.Is(err, errHostedNoStore) {
		t.Errorf("LocalArtifacts error = %v, want %v", err, errHostedNoStore)
	}
	if versions, err := proxy.localVersions("npm", "request"); err != nil || versions != nil {
		t.Errorf("localVersions = %+v, %v, want nil", versions, err)
	}

	fetcher.artifact = &fetch.Artifact{Body: io.NopCloser(strings.NewReader("tarball")), ContentType: "application/gzip"}
	req := ArtifactRequest{
		Ecosystem: "npm", Name: "demo", Version: "1.0.0", Filename: "demo-1.0.0.tgz",
		DownloadURL: "https://registry.npmjs.org/demo/-/demo-1.0.0.tgz",
	}
	for range 2 {
		result, err := proxy.StreamAcquire(ctx, req)
		if err != nil {
			t.Fatalf("StreamAcquire: %v", err)
		}
		if got := readResult(result); got != "tarball" {
			t.Fatalf("served %q, want the tarball", got)
		}
	}
	art, err := db.GetArtifact("pkg:npm/demo@1.0.0", "demo-1.0.0.tgz")
	if err != nil || art == nil {
		t.Fatalf("GetArtifact = %+v, %v", art, err)
	}
	if art.HitCount != 0 || art.LastAccessedAt.Valid {
		t.Errorf("artifact hits = %d, last accessed %v; want none counted", art.HitCount, art.LastAccessedAt)
	}

	h := NewAPKHandler(proxy, "http://proxy.example", map[string]string{"alpine": "http://upstream.example"}).
		WithSnapshots(time.Hour)
	proxy.CacheMetadata = true
	if moved, err := proxy.rekeyLegacyGoArtifact("pkg:golang/example.com/Mod", "pkg:golang/example.com/Mod@v1.0.0", "Mod@v1.0.0~0123456789abcdef.zip"); moved || err != nil {
		t.Errorf("rekeyLegacyGoArtifact = %v, %v; want nothing looked for", moved, err)
	}
	if proxy.fetchLeasesEnabled() {
		t.Error("fetch leases are enabled without a Store that keeps them")
	}
	if h.snapshotsEnabled() {
		t.Error("APK snapshots are enabled without a Store that keeps them")
	}
}
