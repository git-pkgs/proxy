package handler

import (
	"context"
	"time"

	"github.com/git-pkgs/proxy/internal/metrics"
	"github.com/git-pkgs/proxy/internal/records"
)

// Instances sharing a Postgres database coalesce cache misses through fetch
// leases, as coalesceFetch and coalesceMetadata do within one instance. The
// instance that runs the fetch holds the lease for the miss and renews it
// while it downloads. Another instance missing the same key waits for the
// stored result and serves that, or takes the lease over if the holder
// releases it without storing anything or stops renewing it.
var (
	fetchLeaseTTL   = 30 * time.Second
	fetchLeaseRenew = 10 * time.Second
	// The wait for another instance's fetch polls the cache, starting
	// quickly for small files and backing off for large ones.
	fetchLeasePollMin = 50 * time.Millisecond
	fetchLeasePollMax = 2 * time.Second
)

// fetchLeasesEnabled reports whether misses are coalesced across instances.
func (p *Proxy) fetchLeasesEnabled() bool {
	leases, ok := p.DB.(records.FetchLeases)
	return ok && leases.FetchLeasesSupported()
}

// fetchLeases returns the Store as what keeps fetch leases. Only call it once
// fetchLeasesEnabled has said it does.
func (p *Proxy) fetchLeases() records.FetchLeases { //nolint:ireturn // the Store as one of its optional interfaces
	return p.DB.(records.FetchLeases)
}

// leaseOutcome says how a caller goes on after awaitFetchLease.
type leaseOutcome int

const (
	// leaseFetch: this instance fetches, and calls release afterwards.
	leaseFetch leaseOutcome = iota
	// leaseStored: ready found the result another instance stored.
	leaseStored
	// leaseFailed: the fetch this caller waited on failed. It fetches
	// without the lease, as every instance that waited does at the same
	// time, or serves a stale copy, rather than queueing behind the others.
	leaseFailed
)

// awaitFetchLease takes the lease on key before this instance fetches it from
// upstream. While another instance holds the lease, it polls ready, which
// reports whether that instance's result is now stored and, if so, keeps it
// for the caller. release is to be called with whether the fetch failed once
// it is done; err is set when ctx ended while waiting.
//
// A failing lease query is logged and the fetch goes ahead without a lease,
// so a database hiccup costs a duplicate fetch rather than the request.
func (p *Proxy) awaitFetchLease(ctx context.Context, kind, key string, ready func() bool) (release func(failed bool), outcome leaseOutcome, err error) {
	noop := func(bool) {}
	if !p.fetchLeasesEnabled() {
		return noop, leaseFetch, nil
	}
	delay := fetchLeasePollMin
	waited := false
	for {
		lease, err := p.fetchLeases().TryFetchLease(kind, key, fetchLeaseTTL)
		if err != nil {
			p.Logger.Warn("fetch lease unavailable, fetching without it", "kind", kind, "error", err)
			return noop, leaseFetch, nil
		}
		if lease != nil {
			// The holder may have stored the result and released the lease
			// between this caller's last poll and taking it.
			if waited && ready() {
				p.releaseFetchLease(lease)
				return noop, leaseStored, nil
			}
			return p.holdFetchLease(lease), leaseFetch, nil
		}
		if !waited {
			metrics.RecordFetchLeaseWait(kind)
			waited = true
		}
		outcome, done, err := p.waitForLeaseHolder(ctx, kind, key, ready, &delay)
		if done || err != nil {
			return noop, outcome, err
		}
	}
}

// waitForLeaseHolder polls ready while another instance holds the lease on
// key. It is done when ready found the result, when the fetch it waited
// on failed, or when the lease can't be read; otherwise it returns once the
// lease is free to take.
func (p *Proxy) waitForLeaseHolder(ctx context.Context, kind, key string, ready func() bool, delay *time.Duration) (outcome leaseOutcome, done bool, err error) {
	holder := ""
	for {
		current, failed, held, err := p.fetchLeases().FetchLeaseHolder(kind, key)
		if err != nil {
			p.Logger.Warn("fetch lease unavailable, fetching without it", "kind", kind, "error", err)
			return leaseFetch, true, nil
		}
		if failed && current == holder {
			return leaseFailed, true, nil
		}
		if !held || failed {
			// Released, expired, or failed before this caller waited on
			// it: free to take.
			return leaseFetch, false, nil
		}
		holder = current
		timer := time.NewTimer(*delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return leaseFetch, true, ctx.Err()
		case <-timer.C:
		}
		if ready() {
			return leaseStored, true, nil
		}
		*delay = min(*delay+*delay, fetchLeasePollMax)
	}
}

// holdFetchLease renews lease until the returned release is called. release
// drops the lease, or marks it failed so instances waiting on it stop
// waiting.
func (p *Proxy) holdFetchLease(lease records.Lease) func(failed bool) {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(fetchLeaseRenew)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				// A lease that lapsed, say after a long pause, lets another
				// instance fetch too. That costs a duplicate fetch, nothing
				// else, so the fetch here carries on either way.
				if held, err := lease.Renew(fetchLeaseTTL); err != nil || !held {
					p.Logger.Debug("fetch lease lapsed", "error", err)
				}
			}
		}
	}()
	return func(failed bool) {
		close(stop)
		<-done
		if !failed {
			p.releaseFetchLease(lease)
			return
		}
		if err := lease.Fail(); err != nil {
			// Waiting instances take the lease once it expires.
			p.Logger.Warn("failed to mark fetch lease failed", "error", err)
		}
	}
}

func (p *Proxy) releaseFetchLease(lease records.Lease) {
	if err := lease.Release(); err != nil {
		// The lease expires on its own; until then other instances wait
		// on it and then fetch.
		p.Logger.Warn("failed to release fetch lease", "error", err)
	}
}
