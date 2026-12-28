package database

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"
)

const testTagRepo = "pkg:oci/pihole/pihole"

func recordTag(t *testing.T, db *DB, repo, tag, digest string, seen time.Time) {
	t.Helper()
	if err := db.RecordImageTag(repo, tag, digest, seen); err != nil {
		t.Fatalf("RecordImageTag(%s): %v", tag, err)
	}
}

// The tags of a repository are listed most recently seen first, each with
// the digest it pointed at when last seen.
func TestImageTagsListsTagsMostRecentlySeenFirst(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now().Truncate(time.Millisecond)
		recordTag(t, db, testTagRepo, "2026.10.0", "sha256:old", now.Add(-48*time.Hour))
		recordTag(t, db, testTagRepo, "latest", "sha256:old", now.Add(-time.Hour))
		recordTag(t, db, testTagRepo, "2026.11.0", "sha256:new", now.Add(-time.Minute))
		recordTag(t, db, "pkg:oci/library/alpine", "latest", "sha256:alpine", now)

		// latest moves to the new image.
		recordTag(t, db, testTagRepo, "latest", "sha256:new", now)
		// A sighting older than the stored one changes nothing.
		recordTag(t, db, testTagRepo, "2026.11.0", "sha256:other", now.Add(-time.Hour))

		tags, err := db.ImageTags(testTagRepo, 10)
		if err != nil {
			t.Fatalf("ImageTags: %v", err)
		}
		want := []ImageTag{
			{Tag: "latest", Digest: "sha256:new", SeenAt: now},
			{Tag: "2026.11.0", Digest: "sha256:new", SeenAt: now.Add(-time.Minute)},
			{Tag: "2026.10.0", Digest: "sha256:old", SeenAt: now.Add(-48 * time.Hour)},
		}
		if len(tags) != len(want) {
			t.Fatalf("ImageTags = %+v, want %+v", tags, want)
		}
		for i := range want {
			if tags[i].Tag != want[i].Tag || tags[i].Digest != want[i].Digest || !tags[i].SeenAt.Equal(want[i].SeenAt) {
				t.Errorf("tag %d = %+v, want %+v", i, tags[i], want[i])
			}
		}

		if tags, err := db.ImageTags(testTagRepo, 1); err != nil || len(tags) != 1 || tags[0].Tag != "latest" {
			t.Errorf("ImageTags(limit 1) = %+v, %v; want latest only", tags, err)
		}
	})
}

func TestMigrateAddsImageTags(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		if _, err := db.Exec("DROP TABLE image_tags"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("DELETE FROM migrations WHERE name = '026_add_image_tags'"); err != nil {
			t.Fatal(err)
		}
		if err := db.MigrateSchema(); err != nil {
			t.Fatalf("MigrateSchema: %v", err)
		}
		recordTag(t, db, testTagRepo, "latest", "sha256:a", time.Now())
		if tags, err := db.ImageTags(testTagRepo, 10); err != nil || len(tags) != 1 {
			t.Errorf("ImageTags after migration = %+v, %v; want one tag", tags, err)
		}
	})
}

func recordReferences(t *testing.T, db *DB, repo, manifest string, references ...string) {
	t.Helper()
	if err := db.RecordImageManifest(ImageManifest{PackagePURL: repo, Digest: manifest, Refs: references}); err != nil {
		t.Fatalf("RecordImageManifest(%s): %v", manifest, err)
	}
}

// The tags whose image contains a digest: the manifest a tag points at, the
// platform manifests of an index, and their configs and layers.
func TestImageTagsContaining(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		recordReferences(t, db, testTagRepo, "sha256:index", "sha256:amd64", "sha256:arm64")
		recordReferences(t, db, testTagRepo, "sha256:amd64", "sha256:amd64-config", "sha256:shared", "sha256:amd64-layer")
		recordReferences(t, db, testTagRepo, "sha256:single", "sha256:single-config", "sha256:shared")
		// The same digests in another repository say nothing about this one.
		recordReferences(t, db, "pkg:oci/library/alpine", "sha256:alpine", "sha256:single-config")
		recordReferences(t, db, "pkg:oci/library/alpine", "sha256:index", "sha256:alpine-layer")
		recordReferences(t, db, "pkg:oci/library/alpine", "sha256:single", "sha256:amd64")
		recordTag(t, db, "pkg:oci/library/alpine", "latest", "sha256:alpine", now)

		recordTag(t, db, testTagRepo, "multi", "sha256:index", now)
		recordTag(t, db, testTagRepo, "single", "sha256:single", now.Add(-time.Minute))
		recordTag(t, db, testTagRepo, "old", "sha256:index", now.Add(-time.Hour))

		for _, tt := range []struct {
			digest string
			want   []string
		}{
			{"sha256:index", []string{"multi", "old"}},
			{"sha256:amd64", []string{"multi", "old"}},
			{"sha256:arm64", []string{"multi", "old"}},
			{"sha256:amd64-layer", []string{"multi", "old"}},
			{"sha256:shared", []string{"multi", "single", "old"}},
			{"sha256:single-config", []string{"single"}},
			{"sha256:alpine-layer", nil},
			{"sha256:unknown", nil},
		} {
			got, err := db.ImageTagsContaining(testTagRepo, tt.digest, 10)
			if err != nil {
				t.Fatalf("ImageTagsContaining(%s): %v", tt.digest, err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("ImageTagsContaining(%s) = %v, want %v", tt.digest, got, tt.want)
			}
		}

		if got, _ := db.ImageTagsContaining(testTagRepo, "sha256:shared", 2); !slices.Equal(got, []string{"multi", "single"}) {
			t.Errorf("ImageTagsContaining(limit 2) = %v, want multi and single", got)
		}
	})
}

// The limit applies to the tags that match, so a match among older tags is
// found however many newer tags there are.
func TestImageTagsContainingLimitsTheMatches(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		recordReferences(t, db, testTagRepo, "sha256:old", "sha256:layer")
		recordTag(t, db, testTagRepo, "oldest", "sha256:old", now.Add(-time.Hour))
		for i := range 5 {
			recordTag(t, db, testTagRepo, fmt.Sprintf("v%d", i), "sha256:new", now)
		}
		if got, _ := db.ImageTagsContaining(testTagRepo, "sha256:layer", 2); !slices.Equal(got, []string{"oldest"}) {
			t.Errorf("ImageTagsContaining = %v, want oldest", got)
		}
	})
}

// An index can list another index, so the walk from a blob up to the tags
// goes as far as the references do, and a manifest that references itself
// does not stop it.
func TestImageTagsContainingFollowsNestedIndexes(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		recordReferences(t, db, testTagRepo, "sha256:outer", "sha256:inner")
		recordReferences(t, db, testTagRepo, "sha256:inner", "sha256:platform", "sha256:inner")
		recordReferences(t, db, testTagRepo, "sha256:platform", "sha256:layer")
		recordTag(t, db, testTagRepo, "nested", "sha256:outer", time.Now())
		got, err := db.ImageTagsContaining(testTagRepo, "sha256:layer", 10)
		if err != nil || !slices.Equal(got, []string{"nested"}) {
			t.Errorf("ImageTagsContaining = %v, %v; want nested", got, err)
		}
	})
}

// Pruning keeps what the tags of a repository point at, however many images
// retention keeps, so a blob's page still finds its tags.
func TestPruneImageManifestsKeepsWhatTagsPointAt(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		recordReferences(t, db, testTagRepo, "sha256:index", "sha256:platform")
		recordReferences(t, db, testTagRepo, "sha256:platform", "sha256:layer")
		recordReferences(t, db, testTagRepo, "sha256:moved", "sha256:moved-layer")
		recordReferences(t, db, testTagRepo, "sha256:pinned", "sha256:pinned-layer")
		recordTag(t, db, testTagRepo, "stable", "sha256:moved", now.Add(-time.Hour))
		recordTag(t, db, testTagRepo, "stable", "sha256:index", now)
		// A tag of another repository holds nothing here.
		recordTag(t, db, "pkg:oci/library/alpine", "latest", "sha256:pinned", now)

		// No image is among the newest none, whatever the count says.
		if err := db.PruneImageManifests(testTagRepo, -1, now.Add(time.Minute)); err != nil {
			t.Fatalf("PruneImageManifests: %v", err)
		}
		for digest, want := range map[string]bool{
			"sha256:index": true, "sha256:platform": true, "sha256:moved": false, "sha256:pinned": false,
		} {
			if _, ok, _, err := db.ImageManifestState(testTagRepo, digest); err != nil || ok != want {
				t.Errorf("%s recorded = %v, %v; want %v", digest, ok, err, want)
			}
		}
		if got, _ := db.ImageTagsContaining(testTagRepo, "sha256:layer", 10); !slices.Equal(got, []string{"stable"}) {
			t.Errorf("ImageTagsContaining after prune = %v, want stable", got)
		}
	})
}

// Tags the upstream has not confirmed since the given time are dropped, in
// every repository.
func TestPruneImageTags(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		recordTag(t, db, testTagRepo, "old", "sha256:a", now.Add(-100*24*time.Hour))
		recordTag(t, db, testTagRepo, "latest", "sha256:b", now)
		recordTag(t, db, "pkg:oci/library/alpine", "3.19", "sha256:c", now.Add(-100*24*time.Hour))

		if err := db.PruneImageTags(now.Add(-90 * 24 * time.Hour)); err != nil {
			t.Fatalf("PruneImageTags: %v", err)
		}
		if tags, _ := db.ImageTags(testTagRepo, 10); len(tags) != 1 || tags[0].Tag != "latest" {
			t.Errorf("tags = %+v, want latest only", tags)
		}
		if tags, _ := db.ImageTags("pkg:oci/library/alpine", 10); len(tags) != 0 {
			t.Errorf("alpine tags = %+v, want none", tags)
		}
	})
}

// A tag's stored digest and time are read back, and a missing tag says so.
func TestImageTag(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now().Truncate(time.Millisecond)
		recordTag(t, db, testTagRepo, "latest", "sha256:a", now)
		tag, ok, err := db.imageTag(testTagRepo, "latest")
		if err != nil || !ok || tag.Digest != "sha256:a" || !tag.SeenAt.Equal(now) {
			t.Errorf("ImageTag(latest) = %+v, %v, %v; want sha256:a at %v", tag, ok, err, now)
		}
		if _, ok, err := db.imageTag(testTagRepo, "missing"); err != nil || ok {
			t.Errorf("ImageTag(missing) ok = %v, %v; want false", ok, err)
		}
		if _, ok, err := db.imageTag("pkg:oci/library/alpine", "latest"); err != nil || ok {
			t.Errorf("ImageTag in another repository ok = %v, %v; want false", ok, err)
		}
	})
}

// TouchImageTag moves a tag's time forward and leaves its digest.
func TestTouchImageTag(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now().Truncate(time.Millisecond)
		recordTag(t, db, testTagRepo, "latest", "sha256:a", now.Add(-time.Hour))
		if err := db.touchImageTag(testTagRepo, "latest", now); err != nil {
			t.Fatal(err)
		}
		if err := db.touchImageTag(testTagRepo, "latest", now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		tag, _, err := db.imageTag(testTagRepo, "latest")
		if err != nil || tag.Digest != "sha256:a" || !tag.SeenAt.Equal(now) {
			t.Errorf("tag = %+v, %v; want sha256:a at %v", tag, err, now)
		}
	})
}

// The references a manifest records are read back; an unknown one has none.
func TestImageManifestRefs(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		recordReferences(t, db, testTagRepo, "sha256:index", "sha256:amd64", "sha256:arm64")
		if refs, err := db.imageManifestRefs(testTagRepo, "sha256:index"); err != nil || !slices.Equal(refs, []string{"sha256:amd64", "sha256:arm64"}) {
			t.Errorf("refs = %v, %v", refs, err)
		}
		if refs, err := db.imageManifestRefs(testTagRepo, "sha256:unknown"); err != nil || refs != nil {
			t.Errorf("unknown refs = %v, %v; want none", refs, err)
		}
		if refs, err := db.imageManifestRefs("pkg:oci/library/alpine", "sha256:index"); err != nil || refs != nil {
			t.Errorf("refs in another repository = %v, %v; want none", refs, err)
		}
	})
}

// The delete runs in batches, so a repository with more manifests to keep
// than a query can bind is pruned all the same.
func TestPruneImageManifestsInBatches(t *testing.T) {
	defer func(n int) { imagePruneBatch = n }(imagePruneBatch)
	imagePruneBatch = 2
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		for i := range 5 {
			kept := fmt.Sprintf("sha256:kept-%d", i)
			recordReferences(t, db, testTagRepo, kept, "sha256:layer")
			recordTag(t, db, testTagRepo, fmt.Sprintf("v%d", i), kept, now)
			recordReferences(t, db, testTagRepo, fmt.Sprintf("sha256:gone-%d", i), "sha256:layer")
		}
		if err := db.PruneImageManifests(testTagRepo, 0, now.Add(time.Minute)); err != nil {
			t.Fatalf("PruneImageManifests: %v", err)
		}
		for i := range 5 {
			for digest, want := range map[string]bool{fmt.Sprintf("sha256:kept-%d", i): true, fmt.Sprintf("sha256:gone-%d", i): false} {
				if _, ok, _, err := db.ImageManifestState(testTagRepo, digest); err != nil || ok != want {
					t.Errorf("%s recorded = %v, %v; want %v", digest, ok, err, want)
				}
			}
		}
	})
}

// NoteImageTag moves a tag to a new digest, keeps an index the new digest is
// a platform manifest of, and ignores a sighting no later than the stored
// one.
func TestNoteImageTag(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now().Truncate(time.Millisecond)
		note := func(digest string, seen time.Time) {
			t.Helper()
			if err := db.NoteImageTag(testTagRepo, "latest", digest, seen); err != nil {
				t.Fatalf("NoteImageTag(%s): %v", digest, err)
			}
		}
		want := func(digest string, seen time.Time) {
			t.Helper()
			tag, ok, err := db.imageTag(testTagRepo, "latest")
			if err != nil || !ok || tag.Digest != digest || !tag.SeenAt.Equal(seen) {
				t.Errorf("tag = %+v, %v, %v; want %s at %v", tag, ok, err, digest, seen)
			}
		}
		if err := db.RecordImageManifest(ImageManifest{PackagePURL: testTagRepo, Digest: "sha256:index",
			Refs: []string{"sha256:amd64", "sha256:arm64"}}); err != nil {
			t.Fatal(err)
		}

		note("sha256:index", now.Add(-time.Hour))
		want("sha256:index", now.Add(-time.Hour))

		// A platform manifest of the index the tag points at.
		note("sha256:amd64", now.Add(-time.Minute))
		want("sha256:index", now.Add(-time.Minute))

		// An older or equal sighting changes nothing.
		note("sha256:other", now.Add(-time.Minute))
		want("sha256:index", now.Add(-time.Minute))

		// Another image moves the tag.
		note("sha256:other", now)
		want("sha256:other", now)
	})
}

// The recently cached list has one row per image, carrying its latest tag
// and the size of all its blobs, among the per-artifact rows of other
// ecosystems.
func TestGetRecentlyCachedPackagesGroupsImageBlobs(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		now := time.Now()
		cache := func(pkgPURL, ecosystem, name, version string, at time.Time) {
			t.Helper()
			if err := db.UpsertPackage(&Package{PURL: pkgPURL, Ecosystem: ecosystem, Name: name}); err != nil {
				t.Fatalf("UpsertPackage: %v", err)
			}
			versionPURL := pkgPURL + "@" + version
			if err := db.UpsertVersion(&Version{PURL: versionPURL, PackagePURL: pkgPURL}); err != nil {
				t.Fatalf("UpsertVersion: %v", err)
			}
			if err := db.UpsertArtifact(&Artifact{
				VersionPURL: versionPURL, Filename: version, UpstreamURL: "https://example.com/" + version,
				StoragePath: sql.NullString{String: "/cache/" + name + "/" + version, Valid: true},
				Size:        sql.NullInt64{Int64: 100, Valid: true},
				FetchedAt:   sql.NullTime{Time: at, Valid: true},
			}); err != nil {
				t.Fatalf("UpsertArtifact: %v", err)
			}
		}

		cache("pkg:oci/old/image", "oci", "old/image", "sha256:aa", now.Add(-3*time.Hour))
		cache("pkg:npm/lodash", "npm", "lodash", "4.17.21", now.Add(-2*time.Hour))
		for i := range 5 {
			cache("pkg:oci/kafbat/kafka-ui", "oci", "kafbat/kafka-ui", fmt.Sprintf("sha256:%02d", i), now.Add(-time.Duration(i)*time.Minute))
		}
		for tag, seen := range map[string]time.Time{"v1.2.0": now.Add(-time.Hour), "v1.3.0": now} {
			if err := db.RecordImageTag("pkg:oci/kafbat/kafka-ui", tag, "sha256:00", seen); err != nil {
				t.Fatalf("RecordImageTag: %v", err)
			}
		}

		recent, err := db.GetRecentlyCachedPackages(10)
		if err != nil {
			t.Fatalf("GetRecentlyCachedPackages: %v", err)
		}
		type row struct {
			name, version string
			size          int64
		}
		var got []row
		for _, r := range recent {
			got = append(got, row{r.Name, r.Version, r.Size})
		}
		want := []row{{"kafbat/kafka-ui", "v1.3.0", 500}, {"lodash", "4.17.21", 100}, {"old/image", "", 100}}
		if !slices.Equal(got, want) {
			t.Errorf("recent = %+v, want %+v", got, want)
		}
		if len(recent) > 0 && now.Sub(recent[0].CachedAt).Abs() > time.Second {
			t.Errorf("image cached at %v, want its newest blob's %v", recent[0].CachedAt, now)
		}

		if recent, err = db.GetRecentlyCachedPackages(2); err != nil || len(recent) != 2 || recent[1].Name != "lodash" {
			t.Errorf("limit 2 gave %+v, %v", recent, err)
		}
	})
}
