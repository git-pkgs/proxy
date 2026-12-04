// Package maintenance holds the proxy's background work: the retention
// sweep, eviction against the size limit, reclaiming storage, and pruning
// records nothing needs any more.
//
// Each function does one bounded pass and returns. It is handed the time it
// works at and the limits of the pass, and it starts no goroutine and no
// timer and takes no lock. When a pass runs, how often, and on which of the
// instances sharing a database is the caller's business: internal/server
// runs them on tickers, and another runtime can invoke them in small batches
// on its own schedule (#501).
package maintenance
