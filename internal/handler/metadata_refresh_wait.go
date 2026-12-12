package handler

import (
	"context"
	"fmt"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/metrics"
)

// linkedIndexEcosystems are the ecosystems whose metadata documents name each
// other by checksum, such as an APT InRelease and the indexes it lists. A
// copy of one past its TTL served beside a fresh copy of another would not
// verify, so their requests wait for upstream.
var linkedIndexEcosystems = map[string]bool{
	"alpine": true, "arch": true, "conda": true, "debian": true, "freebsd": true, "rpm": true,
}

// servesWhileRefreshing reports whether a request for the document entry
// describes, which is past its TTL, may be answered with it while upstream
// is asked in the background (metadata_refresh_wait). With
// MetadataStaleMaxAge at 0, the default, no copy is young enough.
func (p *Proxy) servesWhileRefreshing(ecosystem string, entry *database.MetadataCacheEntry) bool {
	return p.CacheMetadata && p.MetadataTTL > 0 && !linkedIndexEcosystems[ecosystem] &&
		entry != nil && entry.FetchedAt.Valid && time.Since(entry.FetchedAt.Time) < p.MetadataStaleMaxAge
}

// backgroundRefresh is one refresh of a document that outlives the requests
// waiting on it. res is written before done closes and read only after.
type backgroundRefresh struct {
	done chan struct{}
	res  metadataResult
}

// refreshInBackground runs fetch for key on a goroutine of its own, detached
// from ctx's cancellation, unless one is already running for key, and
// returns the refresh either way. It returns nil when
// maxDetachedMetadataFetches refreshes are running, and the caller waits for
// upstream itself.
func (p *Proxy) refreshInBackground(ctx context.Context, key string, fetch func(context.Context) metadataResult) *backgroundRefresh {
	shared := p.sharedProxy()
	shared.metaMu.Lock()
	defer shared.metaMu.Unlock()
	if b, running := shared.refreshing[key]; running {
		return b
	}
	if len(shared.refreshing) >= maxDetachedMetadataFetches {
		return nil
	}
	if shared.refreshing == nil {
		shared.refreshing = make(map[string]*backgroundRefresh)
	}
	b := &backgroundRefresh{done: make(chan struct{}), res: metadataResult{err: errSharedFetchAbandoned}}
	shared.refreshing[key] = b
	shared.refreshes.Add(1)
	go func() {
		defer shared.refreshes.Done()
		defer func() {
			if r := recover(); r != nil {
				p.Logger.Error("background metadata refresh panicked", "key", key, "panic", fmt.Sprint(r))
			}
			shared.metaMu.Lock()
			delete(shared.refreshing, key)
			shared.metaMu.Unlock()
			close(b.done)
		}()
		b.res = fetch(context.WithoutCancel(ctx))
	}()
	return b
}

// awaitRefresh waits up to metadata_refresh_wait for b and reports whether
// it finished, or the caller's context ended, in that time.
func (p *Proxy) awaitRefresh(ctx context.Context, b *backgroundRefresh) (metadataResult, bool) {
	if p.MetadataRefreshWait <= 0 {
		select {
		case <-b.done:
			return b.res, true
		default:
			return metadataResult{}, false
		}
	}
	timer := time.NewTimer(p.MetadataRefreshWait)
	defer timer.Stop()
	select {
	case <-b.done:
		return b.res, true
	case <-ctx.Done():
		return metadataResult{err: ctx.Err()}, true
	case <-timer.C:
		return metadataResult{}, false
	}
}

// WaitForMetadataRefreshes returns once the background refreshes that are
// running have finished.
func (p *Proxy) WaitForMetadataRefreshes() {
	p.sharedProxy().refreshes.Wait()
}

// goDetached runs fn on a goroutine that may outlive the request that
// started it, such as storing an artifact after its client has the last
// byte. WaitForDetached waits for it.
func (p *Proxy) goDetached(fn func()) {
	p.sharedProxy().detached.Go(fn)
}

// WaitForDetached returns once the background refreshes and the other work
// that outlived its request have finished, so the database and storage can
// be closed.
func (p *Proxy) WaitForDetached() {
	shared := p.sharedProxy()
	shared.refreshes.Wait()
	shared.detached.Wait()
}

// lookupWhileRefreshing answers a lookup of the document entry describes,
// which is past its TTL, by starting its refresh in the background and
// waiting metadata_refresh_wait for it. A refresh that takes longer leaves
// the request with the cached copy, reported as read from cache, and stores
// the document for the next one. ok is false when the request should wait
// for upstream as without the setting.
func (p *Proxy) lookupWhileRefreshing(ctx context.Context, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding string, entry *database.MetadataCacheEntry) (res metadataResult, ok bool) {
	key := metadataCoalesceKey(ecosystem, cacheKey, upstreamURL, accept, acceptEncoding, false) + "\x00background"
	b := p.refreshInBackground(ctx, key, func(fetchCtx context.Context) metadataResult {
		return p.coalescedMetadataMiss(fetchCtx, ecosystem, cacheKey, upstreamURL, accept, acceptEncoding, nil)
	})
	if b == nil {
		return metadataResult{}, false
	}
	if res, finished := p.awaitRefresh(ctx, b); finished {
		p.recordMetadataCacheMiss(ecosystem)
		return res, true
	}
	entry, data, ct, err := p.readCurrentMetadata(ctx, ecosystem, cacheKey, nil, entry)
	if err != nil {
		return metadataResult{}, false
	}
	metrics.RecordMetadataCacheHit(ecosystem, len(data))
	metrics.RecordMetadataServedWhileRefreshing(ecosystem)
	return metadataResult{body: data, contentType: ct, contentEncoding: entry.ContentEncoding.String, fromCache: true}.describedBy(entry), true
}

// storedWhileRefreshing is lookupWhileRefreshing for a document left in
// storage (see storedMetadata), which miss fetches.
func (p *Proxy) storedWhileRefreshing(ctx context.Context, ecosystem, key string, entry *database.MetadataCacheEntry, miss func(context.Context) metadataResult) (res metadataResult, ok bool) {
	b := p.refreshInBackground(ctx, key+"\x00background", miss)
	if b == nil {
		return metadataResult{}, false
	}
	if res, finished := p.awaitRefresh(ctx, b); finished {
		p.recordMetadataCacheMiss(ecosystem)
		return res, true
	}
	metrics.RecordMetadataCacheHit(ecosystem, int(entry.Size.Int64))
	metrics.RecordMetadataServedWhileRefreshing(ecosystem)
	p.recordMetadataRead(entry)
	return metadataResult{entry: entry, fromCache: true}, true
}
