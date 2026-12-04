package database

import (
	"testing"
	"time"
)

func build(id, version string, requested time.Time) Build {
	return Build{
		ID: id, Builder: "mac", Name: "ffmpeg", Version: version, Filename: "ffmpeg.tar.xz", Params: `{"platform":"linux/arm64"}`,
		Status: BuildRequested, RequestedAtMS: requested.UnixMilli(), ExpiresAtMS: requested.Add(time.Hour).UnixMilli(),
	}
}

func mustInsertBuild(t *testing.T, db *DB, b Build) {
	t.Helper()
	if err := db.InsertBuild(b); err != nil {
		t.Fatalf("InsertBuild: %v", err)
	}
}

func mustGetBuild(t *testing.T, db *DB, id string) Build {
	t.Helper()
	b, err := db.GetBuild(id)
	if err != nil || b == nil {
		t.Fatalf("GetBuild(%s) = %v, %v", id, b, err)
	}
	return *b
}

func TestBuildIsReadBackAsInserted(t *testing.T) {
	db := newTestDB(t)
	want := build("b1", "1", time.UnixMilli(1_000_000))
	mustInsertBuild(t, db, want)

	if got := mustGetBuild(t, db, "b1"); got != want {
		t.Errorf("GetBuild = %+v, want %+v", got, want)
	}
	if missing, err := db.GetBuild("nope"); err != nil || missing != nil {
		t.Errorf("GetBuild(nope) = %v, %v; want nil, nil", missing, err)
	}
}

func TestBuildEndsOnce(t *testing.T) {
	db := newTestDB(t)
	mustInsertBuild(t, db, build("b1", "1", time.Now()))
	if err := db.MarkBuildBuilding("b1"); err != nil {
		t.Fatal(err)
	}
	at := time.UnixMilli(2_000_000)

	first, err := db.FinishBuild("b1", BuildDone, "", "abc", 42, at)
	if err != nil || !first {
		t.Fatalf("first FinishBuild = %v, %v; want true", first, err)
	}
	second, err := db.FinishBuild("b1", BuildFailed, "too late", "", 0, at.Add(time.Second))
	if err != nil || second {
		t.Fatalf("second FinishBuild = %v, %v; want false", second, err)
	}
	if err := db.MarkBuildBuilding("b1"); err != nil {
		t.Fatal(err)
	}

	got := mustGetBuild(t, db, "b1")
	if got.Status != BuildDone || got.SHA256 != "abc" || got.Size != 42 || got.Error != "" || got.FinishedAtMS != at.UnixMilli() {
		t.Errorf("build = %+v, want it as the first finish left it", got)
	}
}

func TestMarkBuildBuildingOnlyMovesARequestedBuild(t *testing.T) {
	db := newTestDB(t)
	mustInsertBuild(t, db, build("b1", "1", time.Now()))
	mustInsertBuild(t, db, build("b2", "2", time.Now()))

	if err := db.MarkBuildBuilding("b1"); err != nil {
		t.Fatal(err)
	}

	if got := mustGetBuild(t, db, "b1").Status; got != BuildBuilding {
		t.Errorf("b1 = %s, want building", got)
	}
	if got := mustGetBuild(t, db, "b2").Status; got != BuildRequested {
		t.Errorf("b2 = %s, want it untouched", got)
	}
}

func TestOpenBuildFindsOnlyAnOpenBuildOfTheFile(t *testing.T) {
	db := newTestDB(t)
	now := time.Now()
	mustInsertBuild(t, db, build("done", "1", now))
	if _, err := db.FinishBuild("done", BuildDone, "", "abc", 1, now); err != nil {
		t.Fatal(err)
	}
	if open, err := db.OpenBuild("ffmpeg", "1", "ffmpeg.tar.xz"); err != nil || open != nil {
		t.Fatalf("OpenBuild with only a done build = %v, %v; want nil", open, err)
	}

	mustInsertBuild(t, db, build("open", "1", now.Add(time.Second)))

	open, err := db.OpenBuild("ffmpeg", "1", "ffmpeg.tar.xz")
	if err != nil || open == nil || open.ID != "open" {
		t.Fatalf("OpenBuild = %v, %v; want the open build", open, err)
	}
	for _, other := range [][3]string{{"other", "1", "ffmpeg.tar.xz"}, {"ffmpeg", "2", "ffmpeg.tar.xz"}, {"ffmpeg", "1", "other.tar.xz"}} {
		if b, err := db.OpenBuild(other[0], other[1], other[2]); err != nil || b != nil {
			t.Errorf("OpenBuild(%v) = %v, %v; want nil", other, b, err)
		}
	}
}

func TestFailExpiredBuildsFailsOnlyOpenBuildsPastTheirTime(t *testing.T) {
	db := newTestDB(t)
	start := time.UnixMilli(10_000_000)
	mustInsertBuild(t, db, build("expired", "1", start))
	mustInsertBuild(t, db, build("in-time", "2", start.Add(30*time.Minute)))
	mustInsertBuild(t, db, build("done", "3", start))
	if _, err := db.FinishBuild("done", BuildDone, "", "abc", 1, start); err != nil {
		t.Fatal(err)
	}
	now := start.Add(time.Hour)

	if err := db.FailExpiredBuilds(now, "no upload in time"); err != nil {
		t.Fatal(err)
	}

	if got := mustGetBuild(t, db, "expired"); got.Status != BuildFailed || got.Error != "no upload in time" || got.FinishedAtMS != now.UnixMilli() {
		t.Errorf("expired build = %+v, want failed with the reason", got)
	}
	if got := mustGetBuild(t, db, "in-time").Status; got != BuildRequested {
		t.Errorf("build with time left = %s, want it open", got)
	}
	if got := mustGetBuild(t, db, "done"); got.Status != BuildDone || got.Error != "" {
		t.Errorf("done build = %+v, want it untouched", got)
	}
}

func TestPackageBuildsListsTheLatestBuildOfEachFileUnlessDone(t *testing.T) {
	db := newTestDB(t)
	t0 := time.UnixMilli(1_000_000)
	finish := func(id, status string) {
		t.Helper()
		if _, err := db.FinishBuild(id, status, "", "", 0, t0); err != nil {
			t.Fatal(err)
		}
	}
	// Version 1: failed, then asked again and open.
	mustInsertBuild(t, db, build("v1-failed", "1", t0))
	finish("v1-failed", BuildFailed)
	mustInsertBuild(t, db, build("v1-open", "1", t0.Add(time.Second)))
	// Version 2: failed, then built.
	mustInsertBuild(t, db, build("v2-failed", "2", t0.Add(2*time.Second)))
	finish("v2-failed", BuildFailed)
	mustInsertBuild(t, db, build("v2-done", "2", t0.Add(3*time.Second)))
	finish("v2-done", BuildDone)
	// Version 3: failed.
	mustInsertBuild(t, db, build("v3-failed", "3", t0.Add(4*time.Second)))
	finish("v3-failed", BuildFailed)
	// Another package.
	other := build("other", "1", t0.Add(5*time.Second))
	other.Name = "x264"
	mustInsertBuild(t, db, other)

	got, err := db.PackageBuilds("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}

	var ids []string
	for _, b := range got {
		ids = append(ids, b.ID)
	}
	if len(ids) != 2 || ids[0] != "v3-failed" || ids[1] != "v1-open" {
		t.Errorf("PackageBuilds = %v, want [v3-failed v1-open]", ids)
	}
}

func TestDeleteBuildsFinishedBeforeKeepsOpenAndRecentBuilds(t *testing.T) {
	db := newTestDB(t)
	old := time.UnixMilli(1_000_000)
	cutoff := old.Add(time.Hour)
	mustInsertBuild(t, db, build("old-done", "1", old))
	mustInsertBuild(t, db, build("old-open", "2", old))
	mustInsertBuild(t, db, build("recent-failed", "3", old))
	if _, err := db.FinishBuild("old-done", BuildDone, "", "", 0, old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishBuild("recent-failed", BuildFailed, "x", "", 0, cutoff.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := db.DeleteBuildsFinishedBefore(cutoff); err != nil {
		t.Fatal(err)
	}

	if gone, _ := db.GetBuild("old-done"); gone != nil {
		t.Error("old finished build was kept")
	}
	for _, id := range []string{"old-open", "recent-failed"} {
		if kept, _ := db.GetBuild(id); kept == nil {
			t.Errorf("%s was deleted", id)
		}
	}
}
