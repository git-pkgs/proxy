package handler

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/metadata/gem"
	"github.com/git-pkgs/proxy/internal/records"
	"golang.org/x/sync/errgroup"
)

// /versions is rewritten from the compact indexes and versions API documents
// in the metadata cache, not from the /info/{name} requests one process has
// served, so instances sharing a database and restarted ones rewrite it alike.

const (
	gemVersionsReadConcurrency = 8
	gemVersionsReadTimeout     = 30 * time.Second
	gemVersionsRetryAfter      = time.Minute
	gemVersionsRelistAfter     = 5 * time.Second
)

// Cache keys of the documents a gem's filtered compact index is made from,
// as GemHandler.timedIndex names them.
const (
	gemIndexKeyPrefix = "info/"
	gemTimesKeyPrefix = "api/v1/versions/"
	gemTimesKeySuffix = ".json"
)

// gemVersionsState holds the overrides /versions was last rewritten with,
// when the last rebuild started and for which policies, and the rebuild
// running, if any. indexes is only used by the rebuild.
type gemVersionsState struct {
	mu                sync.Mutex
	built             *gemVersionsBuild
	attempted         time.Time
	attemptedPolicies gemPolicies
	building          chan struct{}

	indexes map[string]gemIndexState
	last    string
}

type gemVersionsBuild struct {
	policies  gemPolicies
	expires   time.Time
	overrides map[string]gem.FilteredIndex
}

func (b *gemVersionsBuild) usable(policies gemPolicies, now time.Time) bool {
	return b != nil && b.policies == policies && (b.expires.IsZero() || now.Before(b.expires))
}

// rebuildDue reports whether the overrides should be rebuilt: the last
// rebuild started more than gemVersionsRelistAfter ago, or for other
// policies, or before the last build expired.
func (s *gemVersionsState) rebuildDue(policies gemPolicies, now time.Time) bool {
	if s.building != nil {
		return false
	}
	if s.attempted.IsZero() || now.Sub(s.attempted) >= gemVersionsRelistAfter || s.attemptedPolicies != policies {
		return true
	}
	b := s.built
	return b != nil && !b.expires.IsZero() && !now.Before(b.expires) && s.attempted.Before(b.expires)
}

type gemIndexState struct {
	indexDigest, timesDigest string
	policies                 gemPolicies
	// index is nil when cooldown held nothing back.
	index *gem.FilteredIndex
	// expires is when a version held back becomes available, or when to
	// read documents that couldn't be read again. It is zero otherwise.
	expires time.Time
}

// gemPolicies are the generations of the settings a filtered compact index
// depends on besides its documents.
type gemPolicies struct {
	cooldown, exempt uint64
}

func (h *GemHandler) policies() gemPolicies {
	return gemPolicies{
		cooldown: h.proxy.cooldownGeneration(),
		exempt:   h.proxy.CooldownExempt.Snapshot().Generation,
	}
}

// cachedFilteredIndexes returns, by gem name, the compact indexes in the
// metadata cache that cooldown filters. It rebuilds them in the background
// every gemVersionsRelistAfter, and serves the last build meanwhile unless
// the policies changed or a version it held back has become available since;
// then it waits for the rebuild until ctx ends.
func (h *GemHandler) cachedFilteredIndexes(ctx context.Context) (map[string]gem.FilteredIndex, error) {
	p := h.proxy
	if _, ok := p.DB.(records.MetadataListing); !ok || !p.cooldownEnabled() || p.Storage == nil {
		return nil, nil
	}
	s := &h.versions
	for {
		policies, now := h.policies(), p.clock()
		s.mu.Lock()
		if s.rebuildDue(policies, now) {
			h.startVersionsRebuild(policies, now)
		}
		built, done := s.built, s.building
		s.mu.Unlock()

		switch {
		case built.usable(policies, now):
			return built.overrides, nil
		case done == nil:
			return nil, nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// startVersionsRebuild runs rebuildVersions on a goroutine of its own. A
// listing that fails leaves the last build in place. s.mu is held.
func (h *GemHandler) startVersionsRebuild(policies gemPolicies, now time.Time) {
	s := &h.versions
	done := make(chan struct{})
	s.building, s.attempted, s.attemptedPolicies = done, now, policies
	h.proxy.goDetached(func() {
		built, err := h.rebuildVersions(policies)
		failedAt := h.proxy.clock()
		s.mu.Lock()
		if err == nil {
			s.built = built
		} else {
			// A listing that took the window to fail would otherwise be
			// retried by its own waiters instead of serving upstream.
			s.attempted = failedAt
		}
		s.building = nil
		s.mu.Unlock()
		close(done)
	})
}

// rebuildVersions lists the gem rows of the metadata cache and filters the
// documents of each gem whose documents or policies changed since the last
// rebuild.
//
// A versions API document that is older than the compact index can miss its
// newest versions. /info/{name} then fetches it again, and lets through
// versions still missing; here they are let through too.
func (h *GemHandler) rebuildVersions(policies gemPolicies) (*gemVersionsBuild, error) {
	p := h.proxy
	listing, _ := p.DB.(records.MetadataListing)
	indexes, err := listing.MetadataCacheWithPrefix("gem", gemIndexKeyPrefix)
	if err != nil {
		p.Logger.Warn("failed to list cached gem compact indexes", "error", err)
		return nil, err
	}
	timesRows, err := listing.MetadataCacheWithPrefix("gem", gemTimesKeyPrefix)
	if err != nil {
		p.Logger.Warn("failed to list cached gem versions documents", "error", err)
		return nil, err
	}
	times := make(map[string]*records.MetadataEntry, len(timesRows))
	for i := range timesRows {
		name, ok := strings.CutSuffix(strings.TrimPrefix(timesRows[i].Name, gemTimesKeyPrefix), gemTimesKeySuffix)
		if ok && p.streamableMetadata(&timesRows[i]) {
			times[name] = &timesRows[i]
		}
	}

	s := &h.versions
	now := p.clock()
	next := make(map[string]gemIndexState, len(s.indexes))
	var stale []gemCachedDocuments
	for i := range indexes {
		index := &indexes[i]
		name := strings.TrimPrefix(index.Name, gemIndexKeyPrefix)
		timesEntry := times[name]
		if timesEntry == nil || !p.streamableMetadata(index) || !p.cooldownApplies("gem", name) {
			continue
		}
		if state, ok := s.indexes[name]; ok && state.current(index, timesEntry, policies, now) {
			next[name] = state
			continue
		}
		stale = append(stale, gemCachedDocuments{name: name, index: index, times: timesEntry})
	}

	states := make([]gemIndexState, len(stale))
	g := new(errgroup.Group)
	g.SetLimit(gemVersionsReadConcurrency)
	for i, docs := range stale {
		g.Go(func() error {
			state, err := h.filterCachedIndex(docs, now, policies)
			if err != nil {
				p.Logger.Debug("cached gem compact index not used for /versions", "gem", docs.name, "error", err)
				state = gemIndexState{
					indexDigest: docs.index.ContentDigest,
					timesDigest: docs.times.ContentDigest,
					policies:    policies,
					expires:     p.clock().Add(gemVersionsRetryAfter),
				}
			}
			states[i] = state
			return nil
		})
	}
	_ = g.Wait()
	for i, docs := range stale {
		next[docs.name] = states[i]
	}
	s.indexes = next

	built := &gemVersionsBuild{policies: policies, overrides: make(map[string]gem.FilteredIndex)}
	for name, state := range next {
		if state.index == nil {
			continue
		}
		built.overrides[name] = *state.index
		if !state.expires.IsZero() && (built.expires.IsZero() || state.expires.Before(built.expires)) {
			built.expires = state.expires
		}
	}
	if key := strings.Join(versionsOverrideParts(built.overrides), " "); key != s.last {
		s.last = key
		p.Logger.Info("gem /versions rewrite changed", "gems", len(built.overrides))
	}
	if len(built.overrides) == 0 {
		built.overrides = nil
	}
	return built, nil
}

type gemCachedDocuments struct {
	name         string
	index, times *records.MetadataEntry
}

func (state gemIndexState) current(index, times *records.MetadataEntry, policies gemPolicies, now time.Time) bool {
	return state.indexDigest == index.ContentDigest && state.timesDigest == times.ContentDigest &&
		state.policies == policies && (state.expires.IsZero() || now.Before(state.expires))
}

func (h *GemHandler) filterCachedIndex(docs gemCachedDocuments, now time.Time, policies gemPolicies) (gemIndexState, error) {
	p := h.proxy
	rec := p.watchCooldown()
	defer p.unwatchCooldown(rec)

	body, err := h.readCachedDocument(docs.index)
	if err != nil {
		return gemIndexState{}, err
	}
	timesBody, err := h.readCachedDocument(docs.times)
	if err != nil {
		return gemIndexState{}, err
	}
	published, err := p.parsePublishTimes(h.timedIndex(docs.name), timesBody)
	if err != nil {
		return gemIndexState{}, err
	}
	_, _, filtered := h.filterIndex(docs.name, body, published, false, now, func(name, version string, publishedAt time.Time) {
		p.recordWithheld("gem", name, version, publishedAt)
	})
	state := gemIndexState{
		indexDigest: docs.index.ContentDigest,
		timesDigest: docs.times.ContentDigest,
		policies:    policies,
		index:       filtered,
	}
	// Versions cooldown lets through stay allowed as time passes, so an
	// index it held nothing back from stays as it is until its documents or
	// the policies change. One it filtered changes when the first version it
	// held back becomes available.
	if filtered != nil {
		state.expires = p.cooldownExpiry(rec, now)
	}
	return state, nil
}

func (h *GemHandler) readCachedDocument(entry *records.MetadataEntry) ([]byte, error) {
	p := h.proxy
	ctx, cancel := context.WithTimeout(context.Background(), gemVersionsReadTimeout)
	defer cancel()
	r, err := p.openMetadataEntry(ctx, "gem", entry.Name, entry)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	raw, err := p.ReadMetadataSized(r, entry.Size)
	if err != nil {
		return nil, err
	}
	return p.decodedMetadataBody(metadataResult{body: raw, contentEncoding: entry.ContentEncoding})
}
