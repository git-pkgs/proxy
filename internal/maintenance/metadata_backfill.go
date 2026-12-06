package maintenance

import (
	"context"

	"github.com/git-pkgs/proxy/internal/database"
)

// DefaultMetadataBackfillBatch bounds each backfill transaction, so other
// writers get the database in between.
const DefaultMetadataBackfillBatch = 1000

// BackfillMetadataAccess gives metadata rows cached before last_accessed_at
// existed their write time, batch rows at a time, and reports how many rows
// it filled. It is resumable: after an error or a restart, another call
// picks up whatever rows are still empty.
func BackfillMetadataAccess(ctx context.Context, db *database.DB, batch int) (int, error) {
	total := 0
	for ctx.Err() == nil {
		n, err := db.BackfillMetadataLastAccessed(batch)
		if err != nil {
			return total, err
		}
		total += n
		if n < batch {
			break
		}
	}
	return total, nil
}
