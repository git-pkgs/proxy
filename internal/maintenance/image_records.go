package maintenance

import (
	"log/slog"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

const (
	// ImageTagMaxAge is how long a tag the upstream has not confirmed is
	// kept, and with it what its image references.
	ImageTagMaxAge = 90 * 24 * time.Hour
	// ImageRecordGrace is how long a manifest record is safe from pruning,
	// so one written while a sweep runs, or shortly before the tag that
	// leads to it is recorded, is not lost.
	ImageRecordGrace = time.Hour
)

// PruneImageRecords drops the container tags the upstream has not confirmed
// for ImageTagMaxAge, then the manifest records that neither the keep newest
// images of their repository nor the images its tags point at reference.
func PruneImageRecords(db *database.DB, logger *slog.Logger, keep int, now time.Time) {
	if err := db.PruneImageTags(now.Add(-ImageTagMaxAge)); err != nil {
		logger.Warn("image records: failed to prune image tags", "error", err)
	}
	repositories, err := db.ImageManifestRepositories()
	if err != nil {
		logger.Warn("image records: failed to list image manifest records", "error", err)
		return
	}
	for _, packagePURL := range repositories {
		if err := db.PruneImageManifests(packagePURL, keep, now.Add(-ImageRecordGrace)); err != nil {
			logger.Warn("image records: failed to prune image manifest records", "package_purl", packagePURL, "error", err)
		}
	}
}
