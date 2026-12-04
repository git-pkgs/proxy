package server

import (
	"context"
	"time"

	"github.com/git-pkgs/proxy/internal/maintenance"
)

const (
	reclaimInterval = 1 * time.Minute
	// reclaimMinGrace is the least time a queued object waits before it is
	// deleted; a longer direct-serve TTL extends it, so a signed URL stays
	// valid.
	reclaimMinGrace = 1 * time.Hour
)

// startReclaimLoop reclaims storage every reclaimInterval, whether or not a
// cache size limit is set.
func (s *Server) startReclaimLoop(ctx context.Context) {
	grace := max(reclaimMinGrace, s.cfg.ParseDirectServeTTL())

	ticker := time.NewTicker(reclaimInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runExclusive(ctx, "reclaim", func() {
				maintenance.Reclaim(ctx, s.db, s.storage, s.logger, time.Now().Add(-grace),
					maintenance.DefaultReclaimLimits(), time.Now)
				// Leases left by instances that stopped while fetching.
				if _, err := s.db.DeleteExpiredFetchLeases(reclaimMinGrace); err != nil {
					s.logger.Warn("reclaim: failed to delete expired fetch leases", "error", err)
				}
			})
		}
	}
}
