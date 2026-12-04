package maintenance

import (
	"log/slog"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

// PruneProjects removes the projects that have not uploaded an SBOM for
// maxAge as of now.
func PruneProjects(db *database.DB, logger *slog.Logger, maxAge time.Duration, now time.Time) {
	pruned, err := db.PruneProjects(now.Add(-maxAge))
	if err != nil {
		logger.Warn("pruning projects failed", "error", err)
	}
	if pruned > 0 {
		logger.Info("pruned projects", "count", pruned, "max_age", maxAge)
	}
}

// PruneAPKSnapshots deletes the APK index snapshots that were replaced more
// than keep before now. Their blobs go through the pending-delete queue like
// evicted cache entries.
func PruneAPKSnapshots(db *database.DB, logger *slog.Logger, keep time.Duration, now time.Time) {
	n, err := db.PruneMetadataSnapshots("alpine", now.Add(-keep))
	if err != nil {
		logger.Warn("apk snapshots: prune failed", "error", err)
		return
	}
	if n > 0 {
		logger.Info("apk snapshots: pruned", "deleted", n)
	}
}
