package database

import (
	"database/sql"
	"time"

	"github.com/git-pkgs/proxy/internal/records"
)

// RecordStore is the database as a records.Store, with every optional
// interface records defines. It turns the rows the database reads and writes
// into records and back.
type RecordStore struct {
	db *DB
}

// NewRecordStore returns db as a records.Store.
func NewRecordStore(db *DB) *RecordStore {
	return &RecordStore{db: db}
}

// Records returns db as a records.Store, or nil for a nil db. A nil
// *RecordStore held in the interface would not compare equal to nil, and the
// checks that skip recording without a database would miss it.
func (db *DB) Records() records.Store { //nolint:ireturn // nil for no database, as a typed nil would not be
	if db == nil {
		return nil
	}
	return NewRecordStore(db)
}

// DB returns the database behind the store.
func (s *RecordStore) DB() *DB {
	return s.db
}

var (
	_ records.Store             = (*RecordStore)(nil)
	_ records.FetchLeases       = (*RecordStore)(nil)
	_ records.LegacyKeys        = (*RecordStore)(nil)
	_ records.HitRecorder       = (*RecordStore)(nil)
	_ records.ArtifactIndex     = (*RecordStore)(nil)
	_ records.PushedArtifacts   = (*RecordStore)(nil)
	_ records.MetadataSnapshots = (*RecordStore)(nil)
	_ records.MetadataListing   = (*RecordStore)(nil)
)

// Artifacts.

func (s *RecordStore) FindArtifact(packagePURL, versionPURL, filename string) (*records.FoundArtifact, error) {
	found, err := s.db.FindArtifact(packagePURL, versionPURL, filename)
	if err != nil {
		return nil, err
	}
	result := &records.FoundArtifact{}
	if found.Record != nil {
		record := artifactRecord(found.Record)
		result.Record = &record
	}
	if found.Cached != nil {
		result.Cached = &records.CachedArtifact{
			Ecosystem:   found.Cached.Ecosystem,
			StoragePath: found.Cached.StoragePath,
			Artifact:    found.Cached.Artifact,
			Integrity:   found.Cached.Integrity.String,
		}
	}
	return result, nil
}

// RecordCachedArtifact writes the package, version and artifact rows of a
// in one transaction.
func (s *RecordStore) RecordCachedArtifact(a *records.FetchedArtifact) error {
	now := time.Now()
	return s.db.RecordCachedArtifact(
		&Package{
			PURL:        a.PackagePURL,
			Ecosystem:   a.Ecosystem,
			Name:        a.Name,
			RegistryURL: sql.NullString{String: a.UpstreamURL, Valid: true},
			EnrichedAt:  sql.NullTime{Time: now, Valid: true},
		},
		&Version{
			PURL:        a.VersionPURL,
			PackagePURL: a.PackagePURL,
			Integrity:   nullString(a.Integrity),
			EnrichedAt:  sql.NullTime{Time: now, Valid: true},
		},
		&Artifact{
			VersionPURL: a.VersionPURL,
			Filename:    a.Filename,
			UpstreamURL: a.UpstreamURL,
			StoragePath: sql.NullString{String: a.StoragePath, Valid: true},
			ContentHash: sql.NullString{String: a.ContentHash, Valid: true},
			Size:        sql.NullInt64{Int64: a.Size, Valid: true},
			ContentType: sql.NullString{String: a.ContentType, Valid: true},
			FetchedAt:   sql.NullTime{Time: a.FetchedAt, Valid: true},
		})
}

func (s *RecordStore) RekeyCachedArtifact(old *records.Artifact, ecosystem, name, packagePURL, versionPURL string) (bool, error) {
	return s.db.RekeyCachedArtifact(
		&Artifact{
			VersionPURL: old.VersionPURL,
			Filename:    old.Filename,
			UpstreamURL: old.UpstreamURL,
			StoragePath: nullString(old.StoragePath),
		},
		&Package{PURL: packagePURL, Ecosystem: ecosystem, Name: name},
		&Version{PURL: versionPURL, PackagePURL: packagePURL})
}

func (s *RecordStore) DiscardArtifact(versionPURL, filename, storagePath string) error {
	return s.db.DiscardArtifact(versionPURL, filename, storagePath)
}

func (s *RecordStore) QueuePendingDelete(path string) error {
	return s.db.QueuePendingDelete(path)
}

func (s *RecordStore) MarkArtifactMirrored(versionPURL, filename string) error {
	return s.db.MarkArtifactMirrored(versionPURL, filename)
}

func (s *RecordStore) KeepMirroredArtifact(versionPURL, filename string) error {
	return s.db.KeepMirroredArtifact(versionPURL, filename)
}

// Cached metadata.

func (s *RecordStore) GetMetadataCache(ecosystem, name string) (*records.MetadataEntry, error) {
	return metadataRecord(s.db.GetMetadataCache(ecosystem, name))
}

func (s *RecordStore) UpsertMetadataCache(entry *records.MetadataEntry) error {
	return s.db.UpsertMetadataCache(&MetadataCacheEntry{
		Ecosystem:       entry.Ecosystem,
		Name:            entry.Name,
		StoragePath:     entry.StoragePath,
		ETag:            nullString(entry.ETag),
		Link:            nullString(entry.Link),
		ContentType:     nullString(entry.ContentType),
		ContentEncoding: nullString(entry.ContentEncoding),
		ContentDigest:   nullString(entry.ContentDigest),
		UpstreamURL:     nullString(entry.UpstreamURL),
		Size:            nullSize(entry.Size),
		LastModified:    nullTime(entry.LastModified),
		FetchedAt:       nullTime(entry.FetchedAt),
		LastAccessedAt:  nullTime(entry.LastAccessedAt),
	})
}

func (s *RecordStore) MetadataCacheWithPrefix(ecosystem, prefix string) ([]records.MetadataEntry, error) {
	rows, err := s.db.MetadataCacheWithPrefix(ecosystem, prefix)
	if err != nil {
		return nil, err
	}
	entries := make([]records.MetadataEntry, len(rows))
	for i := range rows {
		entry, _ := metadataRecord(&rows[i], nil)
		entries[i] = *entry
	}
	return entries, nil
}

func (s *RecordStore) ConfirmMetadataCache(ecosystem, name, digest, upstreamURL string, fetchedAt time.Time) (*records.MetadataEntry, error) {
	return metadataRecord(s.db.ConfirmMetadataCache(ecosystem, name, digest, upstreamURL, fetchedAt))
}

func (s *RecordStore) ExpireMetadataEntry(ecosystem, name string) error {
	return s.db.ExpireMetadataEntry(ecosystem, name)
}

func (s *RecordStore) MoveMetadataCache(ecosystem, name, from, to, digest string) (bool, error) {
	return s.db.MoveMetadataCache(ecosystem, name, from, to, digest)
}

func (s *RecordStore) ForgetMetadataDocument(ecosystem, name, from, to string) error {
	return s.db.ForgetMetadataDocument(ecosystem, name, from, to)
}

func (s *RecordStore) DiscardMetadataCache(ecosystem, name, storagePath, digest string) error {
	return s.db.DiscardMetadataCache(ecosystem, name, storagePath, digest)
}

func (s *RecordStore) ClaimMetadataDate(ecosystem, proxyURL, name, etag string, now, notBefore time.Time) (time.Time, error) {
	return s.db.ClaimMetadataDate(ecosystem, proxyURL, name, etag, now, notBefore)
}

// Version publish times.

func (s *RecordStore) VersionPublishedAt(versionPURL string) (time.Time, bool, error) {
	return s.db.VersionPublishedAt(versionPURL)
}

func (s *RecordStore) SetVersionPublishedAt(versionPURL, packagePURL string, publishedAt time.Time) error {
	return s.db.SetVersionPublishedAt(versionPURL, packagePURL, publishedAt)
}

func (s *RecordStore) AdvanceVersionPublishedAt(versionPURL, packagePURL string, publishedAt time.Time) (time.Time, error) {
	return s.db.AdvanceVersionPublishedAt(versionPURL, packagePURL, publishedAt)
}

func (s *RecordStore) RecordWithheldVersion(v *records.WithheldVersion) error {
	return s.db.RecordWithheldVersion(withheldPackage(v), v.VersionPURL, v.PublishedAt)
}

func (s *RecordStore) RecordWithheldVersionNewest(v *records.WithheldVersion) error {
	return s.db.RecordWithheldVersionNewest(withheldPackage(v), v.VersionPURL, v.PublishedAt)
}

func withheldPackage(v *records.WithheldVersion) *Package {
	return &Package{PURL: v.PackagePURL, Ecosystem: v.Ecosystem, Name: v.Name}
}

// Container image records.

func (s *RecordStore) NoteImageTag(packagePURL, tag, digest string, seenAt time.Time) error {
	return s.db.NoteImageTag(packagePURL, tag, digest, seenAt)
}

func (s *RecordStore) NoteImageManifest(m records.ImageManifest) error {
	return s.db.NoteImageManifest(m)
}

// Fetch leases.

func (s *RecordStore) FetchLeasesSupported() bool {
	return s.db.FetchLeasesSupported()
}

// TryFetchLease returns nil, not a nil *FetchLease, when the lease is held
// elsewhere, so callers can compare the result with nil.
func (s *RecordStore) TryFetchLease(kind, key string, ttl time.Duration) (records.Lease, error) { //nolint:ireturn // records.FetchLeases hands out a lease of any store
	lease, err := s.db.TryFetchLease(kind, key, ttl)
	if lease == nil {
		return nil, err
	}
	return lease, err
}

func (s *RecordStore) FetchLeaseHolder(kind, key string) (holder string, failed, ok bool, err error) {
	return s.db.FetchLeaseHolder(kind, key)
}

// Hits.

func (s *RecordStore) RecordArtifactHit(versionPURL, filename string) error {
	return s.db.RecordArtifactHit(versionPURL, filename)
}

func (s *RecordStore) RecordMetadataHit(ecosystem, name string) error {
	return s.db.RecordMetadataHit(ecosystem, name)
}

// Lookups by content and filename.

func (s *RecordStore) FindStoredContent(hash string) (*records.StoredContent, error) {
	found, err := s.db.FindStoredContent(hash)
	if found == nil || err != nil {
		return nil, err
	}
	return &records.StoredContent{
		StoragePath: found.StoragePath,
		Size:        found.Size,
		ContentType: found.ContentType.String,
	}, nil
}

func (s *RecordStore) CachedArtifactNames(ecosystem, filename string) ([]string, error) {
	return s.db.CachedArtifactNames(ecosystem, filename)
}

// Pushed artifacts.

func (s *RecordStore) GetLocalArtifacts(packagePURL string) ([]records.LocalArtifact, error) {
	rows, err := s.db.GetLocalArtifacts(packagePURL)
	if err != nil {
		return nil, err
	}
	local := make([]records.LocalArtifact, 0, len(rows))
	for _, row := range rows {
		a := records.LocalArtifact{Artifact: artifactRecord(&row.Artifact), Integrity: row.Integrity.String}
		if row.Manifest.Valid {
			a.Manifest = []byte(row.Manifest.String)
		}
		local = append(local, a)
	}
	return local, nil
}

// RecordLocalArtifact writes the package, version and artifact rows of a in
// one transaction. An existing package row is kept as it is, since it may
// describe the upstream package.
func (s *RecordStore) RecordLocalArtifact(a *records.PushedArtifact) error {
	return s.db.RecordLocalArtifact(
		&Package{PURL: a.PackagePURL, Ecosystem: a.Ecosystem, Name: a.Name},
		&Version{
			PURL:        a.VersionPURL,
			PackagePURL: a.PackagePURL,
			Integrity:   sql.NullString{String: a.Integrity, Valid: a.OneFilePerVersion},
		},
		a.OneFilePerVersion,
		&Artifact{
			VersionPURL: a.VersionPURL,
			Filename:    a.Filename,
			StoragePath: sql.NullString{String: a.StoragePath, Valid: true},
			ContentHash: sql.NullString{String: a.ContentHash, Valid: true},
			Size:        sql.NullInt64{Int64: a.Size, Valid: true},
			ContentType: nullString(a.ContentType),
			FetchedAt:   sql.NullTime{Time: a.PushedAt, Valid: true},
			Manifest:    sql.NullString{String: string(a.Manifest), Valid: a.Manifest != nil},
		})
}

func (s *RecordStore) DeleteLocalArtifacts(versionPURL, filename string) (int, error) {
	return s.db.DeleteLocalArtifacts(versionPURL, filename)
}

// Metadata snapshots.

func (s *RecordStore) AddMetadataSnapshot(snap *records.MetadataSnapshot) (bool, error) {
	return s.db.AddMetadataSnapshot(&MetadataSnapshot{
		Ecosystem:       snap.Ecosystem,
		Name:            snap.Name,
		StoragePath:     snap.StoragePath,
		ContentType:     nullString(snap.ContentType),
		ContentEncoding: nullString(snap.ContentEncoding),
		ContentDigest:   snap.ContentDigest,
		Size:            snap.Size,
		ValidFromMS:     snap.ValidFrom.UnixMilli(),
	})
}

func (s *RecordStore) MetadataSnapshotAt(ecosystem, name string, at time.Time) (*records.MetadataSnapshot, error) {
	snap, err := s.db.MetadataSnapshotAt(ecosystem, name, at)
	if snap == nil || err != nil {
		return nil, err
	}
	return &records.MetadataSnapshot{
		Ecosystem:       snap.Ecosystem,
		Name:            snap.Name,
		StoragePath:     snap.StoragePath,
		ContentType:     snap.ContentType.String,
		ContentEncoding: snap.ContentEncoding.String,
		ContentDigest:   snap.ContentDigest,
		Size:            snap.Size,
		ValidFrom:       snap.ValidFrom(),
	}, nil
}

// artifactRecord is the record of an artifact row.
func artifactRecord(a *Artifact) records.Artifact {
	return records.Artifact{
		VersionPURL: a.VersionPURL,
		Filename:    a.Filename,
		UpstreamURL: a.UpstreamURL,
		StoragePath: a.StoragePath.String,
		ContentHash: a.ContentHash.String,
		Size:        sizeOf(a.Size),
		ContentType: a.ContentType.String,
		FetchedAt:   a.FetchedAt.Time,
		Source:      a.sourceOrUpstream(),
	}
}

// metadataRecord is the record of a metadata cache row read with err.
func metadataRecord(entry *MetadataCacheEntry, err error) (*records.MetadataEntry, error) {
	if entry == nil || err != nil {
		return nil, err
	}
	return &records.MetadataEntry{
		Ecosystem:       entry.Ecosystem,
		Name:            entry.Name,
		StoragePath:     entry.StoragePath,
		ETag:            entry.ETag.String,
		Link:            entry.Link.String,
		ContentType:     entry.ContentType.String,
		ContentEncoding: entry.ContentEncoding.String,
		ContentDigest:   entry.ContentDigest.String,
		UpstreamURL:     entry.UpstreamURL.String,
		Size:            sizeOf(entry.Size),
		LastModified:    entry.LastModified.Time,
		FetchedAt:       entry.FetchedAt.Time,
		LastAccessedAt:  entry.LastAccessedAt.Time,
	}, nil
}

// nullTime is t, or NULL for the zero time.
func nullTime(t time.Time) sql.NullTime {
	return sql.NullTime{Time: t, Valid: !t.IsZero()}
}

// nullSize is n, or NULL for a negative size, which records use for an
// unknown one.
func nullSize(n int64) sql.NullInt64 {
	return sql.NullInt64{Int64: n, Valid: n >= 0}
}

// sizeOf is n, or -1 for NULL.
func sizeOf(n sql.NullInt64) int64 {
	if !n.Valid {
		return -1
	}
	return n.Int64
}
