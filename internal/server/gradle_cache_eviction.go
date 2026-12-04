package server

import (
	"context"
	"time"

	"github.com/git-pkgs/proxy/internal/maintenance"
)

func (s *Server) startGradleBuildCacheEviction(ctx context.Context) {
	maxAge := s.cfg.ParseGradleBuildCacheMaxAge()
	maxSize := s.cfg.ParseGradleBuildCacheMaxSize()
	if maxAge <= 0 && maxSize <= 0 {
		return
	}

	lister, ok := s.storage.(maintenance.GradleBuildCacheLister)
	if !ok {
		s.logger.Warn("gradle cache eviction is enabled, but storage backend cannot list objects")
		return
	}

	interval := s.cfg.ParseGradleBuildCacheSweepInterval()
	s.logger.Info("gradle cache eviction enabled",
		"max_age", maxAge,
		"max_size_bytes", maxSize,
		"interval", interval)

	sweepOnce := func() {
		deletedCount, freedBytes, err := maintenance.SweepGradleBuildCache(ctx, s.storage, lister, maxAge, maxSize, time.Now())
		if err != nil {
			s.logger.Warn("gradle cache eviction sweep failed", "error", err)
			return
		}
		if deletedCount > 0 {
			s.logger.Info("gradle cache eviction sweep completed",
				"deleted_entries", deletedCount,
				"freed_bytes", freedBytes)
		}
	}

	sweep := func() { s.runExclusive(ctx, "gradle-cache-eviction", sweepOnce) }
	sweep()

	s.background.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sweep()
			}
		}
	})
}
