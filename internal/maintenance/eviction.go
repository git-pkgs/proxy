package maintenance

import (
	"context"
	"log/slog"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/metrics"
	"github.com/git-pkgs/proxy/internal/storage"
)

// DefaultEvictionBatch is how many of the least recently used entries the
// server reads at a time.
const DefaultEvictionBatch = 50

// EvictLRU removes the least recently used cached artifacts and metadata
// documents until what max_size counts falls to maxSize, reading them batch
// entries at a time.
func EvictLRU(ctx context.Context, db *database.DB, store storage.Storage, logger *slog.Logger, maxSize int64, batch int) {
	totalSize, err := db.GetEvictableCacheSize()
	if err != nil {
		logger.Warn("eviction: failed to get cache size", "error", err)
		return
	}

	if totalSize <= maxSize {
		return
	}

	logger.Info("eviction: cache size exceeds limit, evicting",
		"current_size", totalSize, "max_size", maxSize)

	evicted := 0
	freedBytes := int64(0)

	for totalSize-freedBytes > maxSize {
		if ctx.Err() != nil {
			break
		}

		entries, err := db.GetLeastRecentlyUsedCacheEntries(batch)
		if err != nil {
			logger.Warn("eviction: failed to get LRU entries", "error", err)
			break
		}
		if len(entries) == 0 {
			break
		}

		cleared, freed := evictBatch(ctx, db, store, logger, entries, maxSize, totalSize-freedBytes)
		evicted += cleared
		freedBytes += freed

		if ctx.Err() != nil {
			break
		}

		// A batch that clears nothing returns the same records next time, so
		// stop rather than retry them without end. The next pass retries.
		if cleared == 0 {
			logger.Warn("eviction: no entry in this batch could be evicted, ending the pass",
				"batch", len(entries))
			break
		}
	}

	if evicted > 0 {
		logger.Info("eviction: completed",
			"evicted", evicted, "freed_bytes", freedBytes)
	}
}

// evictBatch evicts from entries until the size still in use falls to
// maxSize, reporting how many records it cleared and how many bytes that
// freed. Progress is reported in records as well as bytes because a cached
// record can have no size recorded, and clearing one is still progress.
func evictBatch(ctx context.Context, db *database.DB, store storage.Storage, logger *slog.Logger,
	entries []database.CacheEntry, maxSize, inUse int64) (int, int64) {
	cleared := 0
	freed := int64(0)

	for _, entry := range entries {
		if inUse-freed <= maxSize {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if !entry.StoragePath.Valid {
			continue
		}

		path := entry.StoragePath.String

		// Clear before deleting: a record a newer fetch moved has left this
		// path queued, and a request may still open it within the grace period.
		// The clear queues the path too, so it is never left unrecorded.
		recordCleared, err := clearEntry(db, logger, entry)
		if err != nil {
			logger.Warn("eviction: failed to clear record",
				"kind", entry.Kind, "key", entry.Key, "name", entry.Name, "error", err)
			continue
		}
		if !recordCleared {
			continue
		}
		if path == "" {
			// Bodiless metadata, such as a HEAD tag resolution, has no
			// storage object to delete.
			cleared++
			continue
		}

		// Metadata goes now too: readers hold the whole document in memory,
		// and a row refetched meanwhile refetches again on a missing blob.
		if err := store.Delete(ctx, path); err != nil {
			logger.Warn("eviction: failed to delete from storage, leaving it queued", "path", path, "error", err)
		} else if err := db.RemovePendingDelete(path); err != nil {
			logger.Warn("eviction: failed to dequeue deleted object", "path", path, "error", err)
		}

		if entry.Size.Valid {
			freed += entry.Size.Int64
		}
		cleared++
	}

	return cleared, freed
}

// clearEntry drops the record of entry if it still points at the path read
// for it, and counts the eviction.
func clearEntry(db *database.DB, logger *slog.Logger, entry database.CacheEntry) (bool, error) {
	if entry.Kind == database.CacheEntryMetadata {
		cleared, err := db.EvictMetadataCache(entry.Key, entry.Name, entry.StoragePath.String, entry.LastAccessedAt)
		if cleared {
			metrics.RecordMetadataEvicted(entry.Key)
		}
		return cleared, err
	}
	cleared, err := db.ClearArtifactCache(entry.Key, entry.Name, entry.StoragePath.String)
	if cleared {
		recordLRUEviction(db, logger, entry.Key)
	}
	return cleared, err
}

// recordLRUEviction counts an artifact the size limit evicted under the
// ecosystem of its package record.
func recordLRUEviction(db *database.DB, logger *slog.Logger, versionPURL string) {
	ecosystem, err := db.GetArtifactEcosystem(versionPURL)
	if err != nil {
		logger.Debug("eviction: failed to look up ecosystem for metrics", "version_purl", versionPURL, "error", err)
	}
	metrics.RecordArtifactEvicted("lru", ecosystem)
}
