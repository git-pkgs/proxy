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

// RubyGems /versions lists each gem with the MD5 of its compact index
// (/info/{name}), and Bundler fetches an index again when the two disagree.
// So /versions is rewritten for each gem whose compact index cooldown
// filters, with the versions held back left out and the MD5 of the filtered
// index.
//
// Which gems those are is read from the metadata cache, which every
// instance sharing the database reads, rather than from the /info/{name}
// requests one process has served: a gem whose compact index and versions
// API document are both cached is rewritten as cooldown filters those
// copies. Instances sharing a database therefore rewrite /versions alike,
// and serve it with the same ETag, and a restarted one picks up where it
// left off.

// gemVersionsReadConcurrency is how many gems' cached documents /versions
// reads at once.
const gemVersionsReadConcurrency = 8

// gemVersionsRetryAfter is how long /versions leaves a gem whose cached
// documents couldn't be read as upstream lists it, before reading them again.
const gemVersionsRetryAfter = time.Minute

// Cache keys of the documents a gem's filtered compact index is made from,
// as GemHandler.timedIndex names them.
const (
	gemIndexKeyPrefix = "info/"
	gemTimesKeyPrefix = "api/v1/versions/"
	gemTimesKeySuffix = ".json"
)

// gemVersionsState remembers, for each gem with a cached compact index and
// versions API document, what cooldown made of them, so /versions reads a
// gem's documents again only when they or the cooldown settings changed, or
// when a version it held back has since left cooldown.
type gemVersionsState struct {
	mu      sync.Mutex
	indexes map[string]gemIndexState
	// last is the set of gems /versions was last rewritten for, to log when
	// it changes.
	last string
}

// gemIndexState is what cooldown made of one gem's cached documents.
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
// metadata cache that cooldown filters. It returns nil without cooldown or
// without a metadata cache, and when the cache can't be listed.
//
// A versions API document that is older than the compact index can miss its
// newest versions. /info/{name} then fetches it again, and lets through
// versions still missing; here they are let through too.
func (h *GemHandler) cachedFilteredIndexes(ctx context.Context) map[string]gem.FilteredIndex {
	p := h.proxy
	if !p.cooldownEnabled() || p.DB == nil || p.Storage == nil {
		return nil
	}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	now := p.clock()
	policies := h.policies()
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

	// The documents of gems not seen before, after a restart all of them,
	// are read a few at a time, to the end even when the client gives up,
	// so the next request doesn't start over.
	readCtx := context.WithoutCancel(ctx)
	states := make([]gemIndexState, len(stale))
	g := new(errgroup.Group)
	g.SetLimit(gemVersionsReadConcurrency)
	for i, docs := range stale {
		g.Go(func() error {
			state, err := h.filterCachedIndex(readCtx, docs, now, policies)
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

	out := make(map[string]gem.FilteredIndex)
	for name, state := range next {
		if state.index != nil {
			out[name] = *state.index
		}
	}
	if key := strings.Join(versionsOverrideParts(out), " "); key != s.last {
		s.last = key
		p.Logger.Info("gem /versions rewrite changed", "gems", len(out))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// gemCachedDocuments are the cache rows of a gem's compact index and
// versions API document.
type gemCachedDocuments struct {
	name         string
	index, times *database.MetadataCacheEntry
}

// current reports whether state still describes the documents index and
// times record under policies at now.
func (state gemIndexState) current(index, times *database.MetadataCacheEntry, policies gemPolicies, now time.Time) bool {
	return state.indexDigest == index.ContentDigest.String && state.timesDigest == times.ContentDigest.String &&
		state.policies == policies && (state.expires.IsZero() || now.Before(state.expires))
}

// filterCachedIndex filters a gem's cached compact index by cooldown
// against its cached versions API document, as of now.
func (h *GemHandler) filterCachedIndex(ctx context.Context, docs gemCachedDocuments, now time.Time, policies gemPolicies) (gemIndexState, error) {
	p := h.proxy
	rec := p.watchCooldown()
	defer p.unwatchCooldown(rec)

	body, err := h.readCachedDocument(ctx, docs.index)
	if err != nil {
		return gemIndexState{}, err
	}
	timesBody, err := h.readCachedDocument(ctx, docs.times)
	if err != nil {
		return gemIndexState{}, err
	}
	published, err := p.parsePublishTimes(h.timedIndex(docs.name), timesBody)
	if err != nil {
		return gemIndexState{}, err
	}
	_, _, filtered := h.filterIndex(docs.name, body, published, false, now, nil)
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

// readCachedDocument reads the document entry records, without its
// Content-Encoding.
func (h *GemHandler) readCachedDocument(ctx context.Context, entry *database.MetadataCacheEntry) ([]byte, error) {
	p := h.proxy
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
