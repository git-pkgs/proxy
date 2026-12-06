package server

import (
	"context"
	"time"

	"github.com/git-pkgs/proxy/internal/maintenance"
)

const evictionInterval = 1 * time.Minute

func (s *Server) startEvictionLoop(ctx context.Context) {
	maxSize := s.cfg.ParseMaxSize()
	if maxSize <= 0 {
		return
	}

	s.logger.Info("cache eviction enabled", "max_size", s.cfg.Storage.MaxSize)

	ticker := time.NewTicker(evictionInterval)
	defer ticker.Stop()

	s.runEviction(ctx, maxSize)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runEviction(ctx, maxSize)
		}
	}
}

func (s *Server) runEviction(ctx context.Context, maxSize int64) {
	s.runExclusive(ctx, "eviction", func() {
		maintenance.EvictLRU(ctx, s.db, s.storage, s.logger, maxSize, maintenance.DefaultEvictionBatch)
	})
}
