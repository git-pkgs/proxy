package maintenance

import (
	"context"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/retention"
)

func versionExists(t *testing.T, db *database.DB, versionPURL string) bool {
	t.Helper()
	v, err := db.GetVersionByPURL(versionPURL)
	if err != nil {
		t.Fatalf("GetVersionByPURL: %v", err)
	}
	return v != nil
}

func packageExists(t *testing.T, db *database.DB, packagePURL string) bool {
	t.Helper()
	p, err := db.GetPackageByPURL(packagePURL)
	if err != nil {
		t.Fatalf("GetPackageByPURL: %v", err)
	}
	return p != nil
}

func TestPruneMetadataAfterRetentionEvicts(t *testing.T) {
	db, store := setupEvictionTest(t)
	now := time.Now()
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * retentionDay) }

	// Requested 100 days ago: its file expires now and its records are
	// older than the metadata period.
	seedAgedArtifact(t, db, store, "npm", "npm", "stale", ago(120), ago(100))
	// Never requested: once evicted, its records count from the eviction.
	seedAgedArtifact(t, db, store, "npm", "npm", "never-served", ago(120), time.Time{})
	// Still cached.
	seedAgedArtifact(t, db, store, "npm", "npm", "fresh", ago(120), ago(1))

	rules := retention.Rules{Default: 30 * retentionDay, Metadata: 90 * retentionDay}
	SweepRetention(context.Background(), db, discardLogger(), retentionRegistry(), rules, now, DefaultRetentionLimits())
	PruneMetadata(context.Background(), db, discardLogger(), rules.Metadata, now, DefaultMetadataPruneLimits())

	if versionExists(t, db, "pkg:npm/stale@1.0.0") || packageExists(t, db, "pkg:npm/stale") {
		t.Error("stale version or package kept")
	}
	if !versionExists(t, db, "pkg:npm/never-served@1.0.0") {
		t.Error("version evicted just now was pruned")
	}
	if !versionExists(t, db, "pkg:npm/fresh@1.0.0") {
		t.Error("cached version was pruned")
	}

	// Once the period has passed since the eviction, it goes too.
	later := now.Add(91 * retentionDay)
	PruneMetadata(context.Background(), db, discardLogger(), rules.Metadata, later, DefaultMetadataPruneLimits())
	if versionExists(t, db, "pkg:npm/never-served@1.0.0") || packageExists(t, db, "pkg:npm/never-served") {
		t.Error("never-served version kept after the period")
	}
}

func TestPruneMetadataDisabled(t *testing.T) {
	db, store := setupEvictionTest(t)
	now := time.Now()
	old := now.Add(-400 * retentionDay)
	seedAgedArtifact(t, db, store, "npm", "npm", "stale", old, old)
	SweepRetention(context.Background(), db, discardLogger(), retentionRegistry(),
		retention.Rules{Default: 30 * retentionDay}, now, DefaultRetentionLimits())

	PruneMetadata(context.Background(), db, discardLogger(), 0, now, DefaultMetadataPruneLimits())
	if !versionExists(t, db, "pkg:npm/stale@1.0.0") {
		t.Error("version pruned with metadata pruning off")
	}
}

func TestPruneMetadataCapsVersionsPerRun(t *testing.T) {
	db, store := setupEvictionTest(t)
	now := time.Now()
	old := now.Add(-100 * retentionDay)
	names := []string{"a", "b", "c"}
	for _, name := range names {
		seedAgedArtifact(t, db, store, "npm", "npm", name, old, old)
	}
	SweepRetention(context.Background(), db, discardLogger(), retentionRegistry(),
		retention.Rules{Default: 30 * retentionDay}, now, DefaultRetentionLimits())

	limits := MetadataPruneLimits{Window: 1, MaxVersions: 2}
	PruneMetadata(context.Background(), db, discardLogger(), 90*retentionDay, now, limits)

	left := 0
	for _, name := range names {
		if versionExists(t, db, "pkg:npm/"+name+"@1.0.0") {
			left++
		}
	}
	if left != 1 {
		t.Errorf("%d versions left after a capped run, want 1", left)
	}

	PruneMetadata(context.Background(), db, discardLogger(), 90*retentionDay, now, limits)
	for _, name := range names {
		if versionExists(t, db, "pkg:npm/"+name+"@1.0.0") {
			t.Errorf("%s kept after the second run", name)
		}
	}
}
