package maintenance

import (
	"context"
	"log/slog"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/storage"
)

// ReclaimLimits bound one reclaim pass.
type ReclaimLimits struct {
	// Batch is how many queued objects are read and deleted at a time. A
	// batch of zero or less deletes with the default batch.
	Batch int
	// Budget bounds how long one pass keeps deleting batches, so a long
	// queue, such as one left by a retention sweep, drains faster than one
	// batch per pass without one pass running on indefinitely.
	Budget time.Duration
}

const (
	defaultReclaimBatch  = 100
	defaultReclaimBudget = 30 * time.Second
)

// DefaultReclaimLimits are the limits the server reclaims with.
func DefaultReclaimLimits() ReclaimLimits {
	return ReclaimLimits{Batch: defaultReclaimBatch, Budget: defaultReclaimBudget}
}

// Reclaim deletes the objects no record points at any more that were queued
// before cutoff. Such an object waits in the pending_deletes queue for a
// grace period, so a request that read the record before it changed can
// still open the object, and a signed URL to it stays valid.
//
// It deletes batch after batch until one comes back short, a delete fails
// or the budget has passed on the clock now. Stopping on a failed delete
// keeps a storage outage to one batch of attempts per pass.
func Reclaim(ctx context.Context, db *database.DB, store storage.Storage, logger *slog.Logger,
	cutoff time.Time, limits ReclaimLimits, now func() time.Time) {
	if limits.Batch <= 0 {
		limits.Batch = defaultReclaimBatch
	}
	start := now()
	for ctx.Err() == nil && now().Sub(start) < limits.Budget {
		listed, failed := reclaimStorage(ctx, db, store, logger, cutoff, limits.Batch)
		if listed < limits.Batch || failed > 0 {
			return
		}
	}
}

// reclaimStorage deletes up to one batch of objects queued before cutoff and
// reports how many it listed and how many deletes failed. A delete that
// fails is queued again, behind the rest, so objects the backend keeps
// refusing cannot fill every batch.
func reclaimStorage(ctx context.Context, db *database.DB, store storage.Storage, logger *slog.Logger,
	cutoff time.Time, batch int) (listed, failed int) {
	paths, err := db.GetDuePendingDeletes(cutoff, batch)
	if err != nil {
		logger.Warn("reclaim: failed to list pending deletes", "error", err)
		return 0, 0
	}

	for _, path := range paths {
		if ctx.Err() != nil {
			return len(paths), failed
		}
		if err := store.Delete(ctx, path); err != nil {
			if ctx.Err() != nil {
				return len(paths), failed
			}
			failed++
			logger.Warn("reclaim: failed to delete object, will retry", "path", path, "error", err)
			if err := db.QueuePendingDelete(path); err != nil {
				logger.Warn("reclaim: failed to requeue object", "path", path, "error", err)
			}
			continue
		}
		if err := db.RemovePendingDelete(path); err != nil {
			logger.Warn("reclaim: failed to dequeue deleted object", "path", path, "error", err)
		}
	}
	return len(paths), failed
}
