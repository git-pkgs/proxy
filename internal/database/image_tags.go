package database

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ImageTag is a tag of a container image repository as the proxy last saw
// it upstream.
type ImageTag struct {
	Tag    string `db:"tag"`
	Digest string `db:"digest"`
	// SeenAt is when the upstream last said the tag points at Digest.
	SeenAt time.Time `db:"-"`
}

type imageTagRow struct {
	Tag    string `db:"tag"`
	Digest string `db:"digest"`
	SeenAt int64  `db:"seen_at"`
}

// NoteImageTag records that the upstream confirmed at seenAt that a tag of a
// repository points at digest. It writes only when seenAt is later than the
// stored sighting, so a fresh cache hit repeating it doesn't take the one
// writer SQLite has. A tag pointing at an index whose recorded references
// include digest keeps the index and only moves its time on: that is one
// platform's manifest of the index, served to a client that accepts no
// index, so the same image seen another way. Times are stored in
// milliseconds.
func (db *DB) NoteImageTag(packagePURL, tag, digest string, seenAt time.Time) error {
	stored, known, err := db.imageTag(packagePURL, tag)
	if err != nil {
		return fmt.Errorf("reading image tag: %w", err)
	}
	if known && seenAt.UnixMilli() <= stored.SeenAt.UnixMilli() {
		return nil
	}
	if known && stored.Digest != digest {
		// A failed read counts as not referenced, and the tag moves.
		if refs, err := db.imageManifestRefs(packagePURL, stored.Digest); err == nil && slices.Contains(refs, digest) {
			return db.touchImageTag(packagePURL, tag, seenAt)
		}
	}
	return db.RecordImageTag(packagePURL, tag, digest, seenAt)
}

// RecordImageTag stores that a tag of a repository pointed at digest at the
// given time. An older sighting than the stored one changes nothing.
func (db *DB) RecordImageTag(packagePURL, tag, digest string, seenAt time.Time) error {
	_, err := db.Exec(db.Rebind(`
		INSERT INTO image_tags (package_purl, tag, digest, seen_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (package_purl, tag) DO UPDATE SET digest = excluded.digest, seen_at = excluded.seen_at
		WHERE image_tags.seen_at < excluded.seen_at
	`), packagePURL, tag, digest, seenAt.UnixMilli())
	return err
}

// imageTag returns a tag of a repository as stored, and whether there is one.
func (db *DB) imageTag(packagePURL, tag string) (ImageTag, bool, error) {
	var row imageTagRow
	err := db.Get(&row, db.Rebind(`
		SELECT tag, digest, seen_at FROM image_tags WHERE package_purl = ? AND tag = ?
	`), packagePURL, tag)
	if errors.Is(err, sql.ErrNoRows) {
		return ImageTag{}, false, nil
	}
	if err != nil {
		return ImageTag{}, false, err
	}
	return ImageTag{Tag: row.Tag, Digest: row.Digest, SeenAt: time.UnixMilli(row.SeenAt)}, true, nil
}

// touchImageTag moves the time a tag was last seen forward and leaves its
// digest.
func (db *DB) touchImageTag(packagePURL, tag string, seenAt time.Time) error {
	_, err := db.Exec(db.Rebind(`
		UPDATE image_tags SET seen_at = ? WHERE package_purl = ? AND tag = ? AND seen_at < ?
	`), seenAt.UnixMilli(), packagePURL, tag, seenAt.UnixMilli())
	return err
}

// PruneImageTags removes the tags the upstream has not confirmed since the
// given time, in every repository.
func (db *DB) PruneImageTags(before time.Time) error {
	_, err := db.Exec(db.Rebind(`DELETE FROM image_tags WHERE seen_at < ?`), before.UnixMilli())
	return err
}

// ImageTags returns up to limit tags of a repository, the most recently seen
// first.
func (db *DB) ImageTags(packagePURL string, limit int) ([]ImageTag, error) {
	var rows []imageTagRow
	err := db.Select(&rows, db.Rebind(`
		SELECT tag, digest, seen_at FROM image_tags WHERE package_purl = ?
		ORDER BY seen_at DESC, tag LIMIT ?
	`), packagePURL, limit)
	if err != nil {
		return nil, err
	}
	tags := make([]ImageTag, len(rows))
	for i, row := range rows {
		tags[i] = ImageTag{Tag: row.Tag, Digest: row.Digest, SeenAt: time.UnixMilli(row.SeenAt)}
	}
	return tags, nil
}

// ImageTagsContaining returns up to limit tags of a repository whose image
// contains digest, the most recently seen first: tags pointing at digest,
// at a manifest that references it, or at an index listing such a manifest.
// It reads the references recorded in image_manifests.
func (db *DB) ImageTagsContaining(packagePURL, digest string, limit int) ([]string, error) {
	var manifests []imageManifestRow
	err := db.Select(&manifests, db.Rebind(`
		SELECT digest, refs FROM image_manifests WHERE package_purl = ?
	`), packagePURL)
	if err != nil {
		return nil, err
	}
	referencedBy := make(map[string][]string)
	for _, manifest := range manifests {
		for _, ref := range manifest.refs() {
			referencedBy[ref] = append(referencedBy[ref], manifest.Digest)
		}
	}
	containing := map[string]struct{}{digest: {}}
	for next := []string{digest}; len(next) > 0; {
		var parents []string
		for _, child := range next {
			for _, parent := range referencedBy[child] {
				if _, seen := containing[parent]; !seen {
					containing[parent] = struct{}{}
					parents = append(parents, parent)
				}
			}
		}
		next = parents
	}

	var rows []imageTagRow
	err = db.Select(&rows, db.Rebind(`
		SELECT tag, digest, seen_at FROM image_tags WHERE package_purl = ? ORDER BY seen_at DESC, tag
	`), packagePURL)
	if err != nil {
		return nil, err
	}
	var tags []string
	for _, row := range rows {
		if len(tags) == limit {
			break
		}
		if _, ok := containing[row.Digest]; ok {
			tags = append(tags, row.Tag)
		}
	}
	return tags, nil
}
