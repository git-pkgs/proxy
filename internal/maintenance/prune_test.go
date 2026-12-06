package maintenance

import (
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

const day = 24 * time.Hour

func TestPruneProjectsRemovesProjectsOlderThanMaxAge(t *testing.T) {
	db, _ := setupEvictionTest(t)
	now := time.Now()
	for name, uploaded := range map[string]time.Time{"acme/old": now.Add(-31 * day), "acme/new": now.Add(-29 * day)} {
		if err := db.SaveProject(name, "", "", uploaded, nil); err != nil {
			t.Fatal(err)
		}
	}

	PruneProjects(db, discardLogger(), 30*day, now)

	if old, err := db.GetProject("acme/old"); err != nil || old != nil {
		t.Errorf("acme/old = %v, %v; want it pruned", old, err)
	}
	if kept, err := db.GetProject("acme/new"); err != nil || kept == nil {
		t.Errorf("acme/new = %v, %v; want it kept", kept, err)
	}
}

func TestPruneAPKSnapshotsRemovesSnapshotsReplacedBeforeKeep(t *testing.T) {
	db, _ := setupEvictionTest(t)
	now := time.Now()
	// a was current for 30 days and replaced 60 days ago; b was replaced 10
	// days ago; c is current.
	for digest, validFrom := range map[string]time.Time{"sha256:a": now.Add(-90 * day), "sha256:b": now.Add(-60 * day), "sha256:c": now.Add(-10 * day)} {
		if _, err := db.AddMetadataSnapshot(&database.MetadataSnapshot{
			Ecosystem: "alpine", Name: "idx", StoragePath: "_snapshots/alpine/idx/" + digest,
			ContentDigest: digest, Size: 1, ValidFromMS: validFrom.UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	digestAt := func(at time.Time) string {
		t.Helper()
		snap, err := db.MetadataSnapshotAt("alpine", "idx", at)
		if err != nil {
			t.Fatal(err)
		}
		if snap == nil {
			return ""
		}
		return snap.ContentDigest
	}

	PruneAPKSnapshots(db, discardLogger(), 30*day, now)

	if got := digestAt(now.Add(-80 * day)); got != "" {
		t.Errorf("snapshot 80 days ago = %q, want it pruned", got)
	}
	if got := digestAt(now.Add(-50 * day)); got != "sha256:b" {
		t.Errorf("snapshot 50 days ago = %q, want sha256:b kept: it was replaced within keep", got)
	}
	if got := queuedPaths(t, db); len(got) != 1 || got[0] != "_snapshots/alpine/idx/sha256:a" {
		t.Errorf("queued deletes = %v, want the pruned blob", got)
	}
}
