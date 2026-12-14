package maintenance

import (
	"context"
	"log/slog"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

// MetadataPruneLimits bound one metadata prune.
type MetadataPruneLimits struct {
	// Window is how many version ids one query scans. A window of zero or
	// less scans with the default window.
	Window int64
	// MaxVersions caps how many versions one prune deletes, so the first
	// prune over a large, old database spreads its deletes over several
	// sweeps. Zero or less uses the default.
	MaxVersions int
}

const (
	defaultMetadataPruneWindow      = 5000
	defaultMetadataPruneMaxVersions = 10000
)

// DefaultMetadataPruneLimits are the limits the server prunes with.
func DefaultMetadataPruneLimits() MetadataPruneLimits {
	return MetadataPruneLimits{Window: defaultMetadataPruneWindow, MaxVersions: defaultMetadataPruneMaxVersions}
}

// PruneMetadata deletes the records of versions whose files have all been
// evicted and that nobody requested for maxAge as of now, together with
// their artifact rows, and then the packages left without versions. Versions
// with a pushed file, versions a project lists, and container image
// repositories are kept.
func PruneMetadata(ctx context.Context, db *database.DB, logger *slog.Logger,
	maxAge time.Duration, now time.Time, limits MetadataPruneLimits) {
	if maxAge <= 0 {
		return
	}
	if limits.Window <= 0 {
		limits.Window = defaultMetadataPruneWindow
	}
	if limits.MaxVersions <= 0 {
		limits.MaxVersions = defaultMetadataPruneMaxVersions
	}

	// A buffered hit not yet written would leave a version that is in use
	// looking unrequested, so skip this prune rather than delete it.
	if err := db.FlushHits(); err != nil {
		logger.Warn("metadata prune: failed to write buffered hits, skipping", "error", err)
		return
	}

	maxID, err := db.MaxVersionID()
	if err != nil {
		logger.Warn("metadata prune: failed to read version ids", "error", err)
		return
	}

	cutoff := now.Add(-maxAge)
	var versions, packages int
	var artifacts int64
	capped := false

	for from := int64(0); from < maxID && !capped; from += limits.Window {
		if ctx.Err() != nil {
			break
		}
		candidates, err := db.GetMetadataPruneCandidates(from, from+limits.Window, cutoff)
		if err != nil {
			logger.Warn("metadata prune: failed to scan versions", "from_id", from, "error", err)
			break
		}
		for _, c := range candidates {
			if ctx.Err() != nil {
				break
			}
			if versions >= limits.MaxVersions {
				capped = true
				break
			}
			res, err := db.PruneVersion(c, cutoff)
			if err != nil {
				logger.Warn("metadata prune: failed to delete version",
					"version_purl", c.PURL, "error", err)
				continue
			}
			if res.Version {
				versions++
			}
			if res.Package {
				packages++
			}
			artifacts += res.Artifacts
		}
	}

	if versions > 0 || packages > 0 {
		logger.Info("metadata prune: completed",
			"versions", versions, "artifacts", artifacts, "packages", packages,
			"max_age", maxAge, "capped", capped)
	}
}
