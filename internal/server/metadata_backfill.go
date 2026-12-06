package server

import (
	"context"
	"time"

	"github.com/git-pkgs/proxy/internal/maintenance"
)

// metadataBackfillRetry is how long a failed backfill waits before it goes on.
const metadataBackfillRetry = time.Minute

// backfillMetadataAccess runs the metadata backfill at startup until no row
// is left, going on after metadataBackfillRetry when it fails.
func (s *Server) backfillMetadataAccess(ctx context.Context) {
	total := 0
	for ctx.Err() == nil {
		n, err := maintenance.BackfillMetadataAccess(ctx, s.db, maintenance.DefaultMetadataBackfillBatch)
		total += n
		if err == nil {
			break
		}
		s.logger.Warn("metadata backfill failed, retrying", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(metadataBackfillRetry):
		}
	}
	if total > 0 {
		s.logger.Info("metadata backfill: completed", "rows", total)
	}
}
