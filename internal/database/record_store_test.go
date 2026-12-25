package database

import (
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/records"
)

// A metadata record goes through the database and back unchanged.
func TestRecordStoreMetadataRoundTrip(t *testing.T) {
	s := NewRecordStore(setupMetadataCacheDB(t))
	fetched := time.Now().UTC().Truncate(time.Second)
	full := &records.MetadataEntry{
		Ecosystem: "npm", Name: "full", StoragePath: "_metadata/npm/full",
		ETag: `"abc"`, Link: "<next>", ContentType: "application/json", ContentEncoding: "gzip",
		ContentDigest: "sha256:aaaa", UpstreamURL: "https://registry.example/full", Size: 42,
		LastModified: fetched.Add(-time.Hour), FetchedAt: fetched,
	}
	if err := s.UpsertMetadataCache(full); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetMetadataCache("npm", "full")
	if err != nil || got == nil {
		t.Fatalf("GetMetadataCache = %+v, %v", got, err)
	}
	if got.ETag != full.ETag || got.Link != full.Link || got.ContentType != full.ContentType ||
		got.ContentEncoding != full.ContentEncoding || got.ContentDigest != full.ContentDigest ||
		got.UpstreamURL != full.UpstreamURL || got.Size != full.Size ||
		!got.LastModified.Equal(full.LastModified) || !got.FetchedAt.Equal(full.FetchedAt) || got.LastAccessedAt.IsZero() {
		t.Errorf("read back %+v, want %+v marked accessed", got, full)
	}
	if missing, err := s.GetMetadataCache("npm", "missing"); missing != nil || err != nil {
		t.Errorf("GetMetadataCache of a missing name = %+v, %v; want nil, nil", missing, err)
	}
}

// The fields a metadata record leaves unknown are stored as NULL and read
// back as unknown: "", the zero time, and -1 for the size.
func TestRecordStoreMetadataUnknownFields(t *testing.T) {
	s := NewRecordStore(setupMetadataCacheDB(t))
	if err := s.UpsertMetadataCache(&records.MetadataEntry{Ecosystem: "npm", Name: "bare", StoragePath: "_metadata/npm/bare", Size: -1}); err != nil {
		t.Fatal(err)
	}
	row, err := s.DB().GetMetadataCache("npm", "bare")
	if err != nil || row == nil {
		t.Fatalf("row = %+v, %v", row, err)
	}
	if row.ETag.Valid || row.ContentDigest.Valid || row.Size.Valid || row.LastModified.Valid || row.FetchedAt.Valid {
		t.Errorf("unknown fields stored as %+v, want NULL", row)
	}
	bare, err := s.GetMetadataCache("npm", "bare")
	if err != nil || bare == nil {
		t.Fatalf("GetMetadataCache = %+v, %v", bare, err)
	}
	if bare.ETag != "" || bare.ContentDigest != "" || bare.Size != -1 || !bare.LastModified.IsZero() || !bare.FetchedAt.IsZero() {
		t.Errorf("read back %+v, want unknown fields unknown", bare)
	}
}

// A fetched artifact is written as its package, version and artifact rows,
// and found again as the record and what serving it takes.
func TestRecordStoreCachedArtifact(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		s := NewRecordStore(db)
		fetched := time.Now().UTC().Truncate(time.Second)
		err := s.RecordCachedArtifact(&records.FetchedArtifact{
			Ecosystem: "npm", Name: "left-pad", PackagePURL: "pkg:npm/left-pad", VersionPURL: "pkg:npm/left-pad@1.3.0",
			Filename: "left-pad-1.3.0.tgz", UpstreamURL: "https://registry.example/left-pad-1.3.0.tgz",
			StoragePath: "npm/left-pad/1.3.0/left-pad-1.3.0.tgz", ContentHash: "ab12", Size: 7,
			ContentType: "application/gzip", Integrity: "sha512-xyz", FetchedAt: fetched,
		})
		if err != nil {
			t.Fatal(err)
		}
		found, err := s.FindArtifact("pkg:npm/left-pad", "pkg:npm/left-pad@1.3.0", "left-pad-1.3.0.tgz")
		if err != nil || found.Record == nil || found.Cached == nil {
			t.Fatalf("FindArtifact = %+v, %v", found, err)
		}
		r := found.Record
		if r.UpstreamURL != "https://registry.example/left-pad-1.3.0.tgz" || r.StoragePath != "npm/left-pad/1.3.0/left-pad-1.3.0.tgz" ||
			r.ContentHash != "ab12" || r.Size != 7 || r.ContentType != "application/gzip" ||
			!r.FetchedAt.Equal(fetched) || r.Source != records.SourceUpstream {
			t.Errorf("record = %+v", r)
		}
		if c := found.Cached; c.Ecosystem != "npm" || c.Integrity != "sha512-xyz" || c.Artifact.Size != 7 {
			t.Errorf("cached = %+v", c)
		}
		pkg, err := db.GetPackageByPURL("pkg:npm/left-pad")
		if err != nil || pkg == nil || pkg.Name != "left-pad" || pkg.RegistryURL.String != "https://registry.example/left-pad-1.3.0.tgz" {
			t.Errorf("package row = %+v, %v", pkg, err)
		}

		moved, err := s.RekeyCachedArtifact(r, "npm", "Left-Pad", "pkg:npm/Left-Pad", "pkg:npm/Left-Pad@1.3.0")
		if err != nil || !moved {
			t.Fatalf("RekeyCachedArtifact = %v, %v", moved, err)
		}
		if again, err := s.RekeyCachedArtifact(r, "npm", "Left-Pad", "pkg:npm/Left-Pad", "pkg:npm/Left-Pad@1.3.0"); err != nil || again {
			t.Errorf("second RekeyCachedArtifact = %v, %v; want nothing moved", again, err)
		}
	})
}

// Caching an artifact records no lookup, and caching another one of the same
// version keeps the metadata a lookup stored in between.
func TestRecordStoreCachedArtifactKeepsEnrichment(t *testing.T) {
	runWithBothDatabases(t, func(t *testing.T, db *DB) {
		s := NewRecordStore(db)
		record := func(filename string) {
			t.Helper()
			if err := s.RecordCachedArtifact(&records.FetchedArtifact{
				Ecosystem: "pypi", Name: "requests", PackagePURL: "pkg:pypi/requests", VersionPURL: "pkg:pypi/requests@2.32.3",
				Filename: filename, UpstreamURL: "https://files.example/" + filename,
				StoragePath: "pypi/requests/2.32.3/" + filename, ContentHash: "ab12", Size: 7, FetchedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
		}
		record("requests-2.32.3.tar.gz")

		pkg, err := db.GetPackageByPURL("pkg:pypi/requests")
		if err != nil || pkg == nil || pkg.EnrichedAt.Valid {
			t.Fatalf("package after caching = %+v, %v; want no enriched_at", pkg, err)
		}
		ver, err := db.GetVersionByPURL("pkg:pypi/requests@2.32.3")
		if err != nil || ver == nil || ver.EnrichedAt.Valid {
			t.Fatalf("version after caching = %+v, %v; want no enriched_at", ver, err)
		}

		if err := db.StorePackageLookup(pkg.PURL, &PackageMetadata{License: "Apache-2.0"}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := db.StoreVersionLookup(ver.PURL, &VersionMetadata{License: "Apache-2.0", Yanked: true}, time.Now()); err != nil {
			t.Fatal(err)
		}

		record("requests-2.32.3-py3-none-any.whl")

		pkg, err = db.GetPackageByPURL("pkg:pypi/requests")
		if err != nil || pkg.License.String != "Apache-2.0" || !pkg.EnrichedAt.Valid {
			t.Errorf("package after second artifact = %+v, %v; want its license and enriched_at kept", pkg, err)
		}
		ver, err = db.GetVersionByPURL("pkg:pypi/requests@2.32.3")
		if err != nil || ver.License.String != "Apache-2.0" || !ver.Yanked || !ver.EnrichedAt.Valid {
			t.Errorf("version after second artifact = %+v, %v; want its license, yanked and enriched_at kept", ver, err)
		}
	})
}

// A lease held elsewhere comes back as a nil Lease, not a nil pointer in
// one, so callers can compare it with nil.
func TestRecordStoreTryFetchLeaseHeldElsewhere(t *testing.T) {
	db := createTestPostgresDB(t)
	if db == nil {
		t.Skip("PROXY_DATABASE_URL not set")
	}
	defer func() { _ = db.Close() }()
	s := NewRecordStore(db)

	first, err := s.TryFetchLease("artifact", "pkg:npm/left-pad@1.3.0", time.Minute)
	if err != nil || first == nil {
		t.Fatalf("TryFetchLease on a free key = %v, %v", first, err)
	}
	if second, err := s.TryFetchLease("artifact", "pkg:npm/left-pad@1.3.0", time.Minute); err != nil || second != nil {
		t.Fatalf("TryFetchLease on a held key = %#v, %v; want nil", second, err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
}
