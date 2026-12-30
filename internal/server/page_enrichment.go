package server

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/enrichment"
	"github.com/git-pkgs/proxy/internal/mirror"
	"github.com/git-pkgs/registries"
)

const (
	// pageLookupTimeout bounds one registry lookup a page view started.
	pageLookupTimeout = 30 * time.Second
	// pageLookupMaxAge is how long a stored lookup is shown before a page
	// view repeats it.
	pageLookupMaxAge = 24 * time.Hour
	// pageLookupRetry is how long a failed lookup is left before a page
	// view tries it again.
	pageLookupRetry = 10 * time.Minute
	// pageLookupConcurrency is how many lookups run at once. Views past it
	// start none.
	pageLookupConcurrency = 4
	// pageLookupHeldPrune is the number of held PURLs past which expired
	// ones are dropped.
	pageLookupHeldPrune = 1024
	// pageIndexTimeout bounds one read of an ecosystem's cached repository
	// indexes, and pageIndexInterval is the least time between two.
	pageIndexTimeout  = 5 * time.Minute
	pageIndexInterval = time.Minute
)

// pageEnricher is the part of enrichment.Service the package pages use.
type pageEnricher interface {
	EnrichPackage(ctx context.Context, ecosystem, name string) (*enrichment.PackageInfo, error)
	EnrichVersion(ctx context.Context, ecosystem, name, version string) (*enrichment.VersionInfo, error)
}

// pageLookups runs the registry lookups the package pages start. A page
// renders from the database without waiting for one; the result is stored
// for the next view.
type pageLookups struct {
	ctx      context.Context
	enricher pageEnricher
	slots    chan struct{}

	mu sync.Mutex
	// held maps a PURL to when a lookup of it may start again: after the
	// one running has timed out, or pageLookupRetry after one failed.
	held map[string]time.Time
}

// newPageLookups returns lookups that stop when ctx is done.
func newPageLookups(ctx context.Context, enricher pageEnricher) *pageLookups {
	return &pageLookups{
		ctx:      ctx,
		enricher: enricher,
		slots:    make(chan struct{}, pageLookupConcurrency),
		held:     map[string]time.Time{},
	}
}

func lookupDue(at sql.NullTime) bool {
	return !at.Valid || time.Since(at.Time) > pageLookupMaxAge
}

// begin reports whether a lookup of purl may start now, and holds purl and a
// slot for it if so, for the time the lookup is given.
func (l *pageLookups) begin(purl string, timeout time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Before(l.held[purl]) {
		return false
	}
	select {
	case l.slots <- struct{}{}:
	default:
		return false
	}
	if len(l.held) >= pageLookupHeldPrune {
		for held, until := range l.held {
			if !now.Before(until) {
				delete(l.held, held)
			}
		}
	}
	l.held[purl] = now.Add(timeout)
	return true
}

// end frees the slot of a lookup of purl and holds purl for wait longer.
func (l *pageLookups) end(purl string, wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	<-l.slots
	if wait > 0 {
		l.held[purl] = time.Now().Add(wait)
	} else {
		delete(l.held, purl)
	}
}

// pageLookup is one kind of background lookup: how long a run may take and
// how long its key is held after a run that worked.
type pageLookup struct {
	timeout time.Duration
	again   time.Duration
}

var (
	registryLookup = pageLookup{timeout: pageLookupTimeout}
	indexLookup    = pageLookup{timeout: pageIndexTimeout, again: pageIndexInterval}
)

// startPageLookup runs lookup for key in the background, unless one is
// running, one failed recently or pageLookupConcurrency are running already.
func (s *Server) startPageLookup(key string, kind pageLookup, lookup func(ctx context.Context) bool) {
	l := s.pageLookups
	if !l.begin(key, kind.timeout) {
		return
	}
	s.background.Go(func() {
		ctx, cancel := context.WithTimeout(l.ctx, kind.timeout)
		defer cancel()
		wait := pageLookupRetry
		if lookup(ctx) {
			wait = kind.again
		}
		l.end(key, wait)
	})
}

// lookUpIndexes starts a read of the cached repository indexes of a deb or
// rpm package's ecosystem, which stores what they say about every cached
// package of it that has no recent lookup.
func (s *Server) lookUpIndexes(ecosystem string) {
	proxy := s.proxy.Load()
	if proxy == nil {
		return
	}
	s.startPageLookup("index:"+ecosystem, indexLookup, func(ctx context.Context) bool {
		err := s.newMirror(proxy, 1).StoreIndexMetadata(ctx, ecosystem, time.Now().Add(-pageLookupMaxAge))
		if err != nil {
			s.logger.Debug("failed to read package metadata from indexes", "ecosystem", ecosystem, "error", err)
		}
		return err == nil
	})
}

// lookUpPackage starts a registry lookup of pkg when it has no recent one.
func (s *Server) lookUpPackage(pkg *database.Package) {
	if s.pageLookups == nil || !lookupDue(pkg.EnrichedAt) {
		return
	}
	if mirror.ReadsIndexMetadata(pkg.Ecosystem) {
		s.lookUpIndexes(pkg.Ecosystem)
		return
	}
	purl, ecosystem, name := pkg.PURL, pkg.Ecosystem, pkg.Name
	s.startPageLookup(purl, registryLookup, func(ctx context.Context) bool {
		info, err := s.pageLookups.enricher.EnrichPackage(ctx, ecosystem, name)
		if err == nil {
			// A lookup cut short can come back empty without an error.
			err = ctx.Err()
		}
		if err != nil {
			s.logger.Debug("failed to look up package", "ecosystem", ecosystem, "name", name, "error", err)
			return false
		}
		var found *database.PackageMetadata
		if info != nil {
			found = &database.PackageMetadata{
				LatestVersion: info.LatestVersion,
				License:       info.License,
				Description:   info.Description,
				Homepage:      info.Homepage,
				RepositoryURL: info.Repository,
			}
		}
		if err := s.db.StorePackageLookup(purl, found, time.Now()); err != nil {
			s.logger.Error("failed to store package lookup", "error", err, "purl", purl)
			return false
		}
		return true
	})
}

// lookUpVersion is lookUpPackage for one version of pkg.
func (s *Server) lookUpVersion(pkg *database.Package, ver *database.Version, version string) {
	if s.pageLookups == nil || !lookupDue(ver.EnrichedAt) {
		return
	}
	if mirror.ReadsIndexMetadata(pkg.Ecosystem) {
		s.lookUpIndexes(pkg.Ecosystem)
		return
	}
	purl, ecosystem, name := ver.PURL, pkg.Ecosystem, pkg.Name
	s.startPageLookup(purl, registryLookup, func(ctx context.Context) bool {
		info, err := s.pageLookups.enricher.EnrichVersion(ctx, ecosystem, name, version)
		if errors.Is(err, registries.ErrNotFound) {
			info, err = nil, nil
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			s.logger.Debug("failed to look up version", "ecosystem", ecosystem, "name", name, "version", version, "error", err)
			return false
		}
		var found *database.VersionMetadata
		if info != nil {
			// Cooldown trusts a stored publish time, and this one is the
			// public registry's, which may not be where the version came from.
			found = &database.VersionMetadata{License: info.License, Yanked: info.Yanked}
		}
		if err := s.db.StoreVersionLookup(purl, found, time.Now()); err != nil {
			s.logger.Error("failed to store version lookup", "error", err, "purl", purl)
			return false
		}
		return true
	})
}
