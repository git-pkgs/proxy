package handler

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/metadata/gem"
	"golang.org/x/sync/errgroup"
)

// /versions is rewritten from the compact indexes and versions API documents
// in the metadata cache, not from the /info/{name} requests one process has
// served, so instances sharing a database and restarted ones rewrite it alike.

const (
	gemVersionsReadConcurrency = 8
	gemVersionsReadTimeout     = 30 * time.Second
	gemVersionsRetryAfter      = time.Minute
	// Instances date the rows they write by their own clocks, so a changed
	// row can leave MetadataCacheStamp as it was; the cache is listed again
	// after this long regardless.
	gemVersionsRelistAfter = 30 * time.Second
)

// Cache keys of the documents a gem's filtered compact index is made from,
// as GemHandler.timedIndex names them.
const (
	gemIndexKeyPrefix = "info/"
	gemTimesKeyPrefix = "api/v1/versions/"
	gemTimesKeySuffix = ".json"
)

// gemVersionsState holds the overrides /versions was last rewritten with and
// the rebuild running, if any. indexes is only used by the rebuild.
type gemVersionsState struct {
	mu       sync.Mutex
	built    *gemVersionsBuild
	building chan struct{}

	indexes map[string]gemIndexState
	last    string
}

// gemVersionsBuild is the result of a rebuild, valid while the gem rows of
// the metadata cache keep stamp and the policies stay the same, until
// expires if that is set.
type gemVersionsBuild struct {
	listedAt  time.Time
	stamp     string
	policies  gemPolicies
	expires   time.Time
	overrides map[string]gem.FilteredIndex
}

func (b *gemVersionsBuild) current(stamp string, policies gemPolicies, now time.Time) bool {
	return b != nil && b.stamp == stamp && b.policies == policies && now.Sub(b.listedAt) < gemVersionsRelistAfter &&
		(b.expires.IsZero() || now.Before(b.expires))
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
// metadata cache that cooldown filters, or nil when there are none or they
// can't be listed. When the cache changed since the last rebuild, it starts
// one unless one is running, and waits for it until ctx ends.
func (h *GemHandler) cachedFilteredIndexes(ctx context.Context) (map[string]gem.FilteredIndex, error) {
	p := h.proxy
	if !p.cooldownEnabled() || p.DB == nil || p.Storage == nil {
		return nil, nil
	}
	stamp, err := p.DB.MetadataCacheStamp("gem")
	if err != nil {
		p.Logger.Warn("failed to check cached gem metadata", "error", err)
		return nil, nil
	}
	policies := h.policies()

	s := &h.versions
	s.mu.Lock()
	if s.built.current(stamp, policies, p.clock()) {
		built := s.built
		s.mu.Unlock()
		return built.overrides, nil
	}
	done := s.building
	if done == nil {
		done = make(chan struct{})
		s.building = done
		p.goDetached(func() {
			built := h.rebuildVersions(stamp, policies)
			s.mu.Lock()
			s.built, s.building = built, nil
			s.mu.Unlock()
			close(done)
		})
	}
	s.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.built == nil {
		return nil, nil
	}
	return s.built.overrides, nil
}

// rebuildVersions lists the gem rows of the metadata cache and filters the
// documents of each gem whose documents or policies changed since the last
// rebuild. It returns nil when the cache can't be listed.
//
// A versions API document that is older than the compact index can miss its
// newest versions. /info/{name} then fetches it again, and lets through
// versions still missing; here they are let through too.
func (h *GemHandler) rebuildVersions(stamp string, policies gemPolicies) *gemVersionsBuild {
	p := h.proxy
	indexes, err := p.DB.MetadataCacheWithPrefix("gem", gemIndexKeyPrefix)
	if err != nil {
		p.Logger.Warn("failed to list cached gem compact indexes", "error", err)
		return nil
	}
	timesRows, err := p.DB.MetadataCacheWithPrefix("gem", gemTimesKeyPrefix)
	if err != nil {
		p.Logger.Warn("failed to list cached gem versions documents", "error", err)
		return nil
	}
	times := make(map[string]*database.MetadataCacheEntry, len(timesRows))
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
					indexDigest: docs.index.ContentDigest.String,
					timesDigest: docs.times.ContentDigest.String,
					policies:    policies,
					expires:     now.Add(gemVersionsRetryAfter),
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

	built := &gemVersionsBuild{listedAt: now, stamp: stamp, policies: policies, overrides: make(map[string]gem.FilteredIndex)}
	for name, state := range next {
		if state.index != nil {
			built.overrides[name] = *state.index
		}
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
	return built
}

type gemCachedDocuments struct {
	name         string
	index, times *database.MetadataCacheEntry
}

func (state gemIndexState) current(index, times *database.MetadataCacheEntry, policies gemPolicies, now time.Time) bool {
	return state.indexDigest == index.ContentDigest.String && state.timesDigest == times.ContentDigest.String &&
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
		indexDigest: docs.index.ContentDigest.String,
		timesDigest: docs.times.ContentDigest.String,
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

func (h *GemHandler) readCachedDocument(entry *database.MetadataCacheEntry) ([]byte, error) {
	p := h.proxy
	ctx, cancel := context.WithTimeout(context.Background(), gemVersionsReadTimeout)
	defer cancel()
	r, err := p.openMetadataEntry(ctx, "gem", entry.Name, entry)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	raw, err := p.ReadMetadataSized(r, entry.Size.Int64)
	if err != nil {
		return nil, err
	}
	return p.decodedMetadataBody(metadataResult{body: raw, contentEncoding: entry.ContentEncoding.String})
}
