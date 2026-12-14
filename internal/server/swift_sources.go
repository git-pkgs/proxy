package server

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/denylist"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/proxy/internal/retention"
	"github.com/git-pkgs/purl"
)

// A Swift package can be configured by its source repository, as SBOM tools
// and GHSA name it (pkg:swift/github.com/apple/swift-nio), as well as by its
// registry identity. The proxy stores and compares registry identities, so
// source repositories are resolved through the upstream's /identifiers: for
// the denylist at startup and on reload, which fail when one can't be, and for retention
// before each sweep, which leaves Swift unswept until all are.

// sourceResolveTimeout bounds resolving the denylist's source repositories at
// startup and on reload.
const sourceResolveTimeout = time.Minute

// sourceResolver resolves a package PURL that names a package by its source
// to the stored package PURLs retention compares.
type sourceResolver func(ctx context.Context, p *purl.PURL) ([]string, error)

// swiftRetentionResolver resolves Swift source repositories through h, to
// every identity the upstream lists.
func swiftRetentionResolver(h *handler.SwiftHandler, reg *retention.Registry) sourceResolver {
	return func(ctx context.Context, p *purl.PURL) ([]string, error) {
		resolved, err := h.ResolveSourcePURL(ctx, p)
		if err != nil {
			return nil, err
		}
		canonical := make([]string, 0, len(resolved))
		for _, r := range resolved {
			c, ok := reg.Canonical(r)
			if !ok {
				return nil, fmt.Errorf("%s resolved to %s, which names no stored package", p, r)
			}
			canonical = append(canonical, c)
		}
		return canonical, nil
	}
}

// retentionResolvers returns how the retention loop resolves package rules
// that name a package by its source, by ecosystem key.
func (s *Server) retentionResolvers(proxy *handler.Proxy) map[string]sourceResolver {
	return map[string]sourceResolver{
		"swift": swiftRetentionResolver(handler.NewSwiftHandler(proxy, s.cfg.BaseURL, s.cfg.Upstream.Swift), retention.Default),
	}
}

// resolveDenylistSources returns entries with each Swift source repository
// replaced by every registry identity the upstream lists for it, keeping the
// version or range and the reason. An entry that can't be resolved is an error: left
// out, it would let the version through.
func resolveDenylistSources(ctx context.Context, h *handler.SwiftHandler, entries []denylist.Entry) ([]denylist.Entry, error) {
	resolved := make([]denylist.Entry, 0, len(entries))
	for _, entry := range entries {
		p, err := purl.Parse(entry.PURL)
		if err != nil || handler.SwiftSourcePURL(p) == "" {
			resolved = append(resolved, entry)
			continue
		}
		identities, err := h.ResolveSourcePURL(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("resolving denylist package %q: %w", entry.PURL, err)
		}
		for _, identity := range identities {
			resolved = append(resolved, denylist.Entry{PURL: identity.String(), Vers: entry.Vers, Reason: entry.Reason})
		}
	}
	return resolved, nil
}

// resolveRetentionSources resolves the package rules in rules.Sources it can,
// moving them to rules.Packages. A rule that fails stays pending, so its
// ecosystem isn't swept, and is tried again before the next sweep.
func resolveRetentionSources(ctx context.Context, logger *slog.Logger, resolvers map[string]sourceResolver, rules retention.Rules) {
	for _, key := range slices.Sorted(maps.Keys(rules.Sources)) {
		resolve := resolvers[key]
		for _, source := range slices.Sorted(maps.Keys(rules.Sources[key])) {
			if resolve == nil {
				logger.Error("retention: no way to resolve package rule, not sweeping "+key, "package", source)
				continue
			}
			p, err := purl.Parse(source)
			if err != nil {
				continue // config validation refuses these
			}
			canonical, err := resolve(ctx, p)
			if err == nil {
				err = rules.Resolve(key, source, canonical)
			}
			if err != nil {
				logger.Warn("retention: could not resolve package rule, not sweeping "+key+" until it is",
					"package", source, "error", err)
				continue
			}
			logger.Info("retention: resolved package rule", "package", source, "stored", strings.Join(canonical, ", "))
		}
	}
}

// ConfigureDenylist sets proxy's denylist and cooldown exemptions from cfg,
// resolving Swift source repositories through the upstream first. serve and
// proxy mirror call it once proxy can fetch metadata. An entry that can't be
// resolved is an error, so neither starts with a denylist that lets its
// versions through. proxy keeps the *denylist.Policy values it is given here
// for good, so views of it made later share them and ReloadDenylist can
// replace their entries.
func ConfigureDenylist(cfg *config.Config, proxy *handler.Proxy) error {
	policy, err := resolveDenylist(cfg, proxy, cfg.Denylist.Entries(), denylist.New)
	if err != nil {
		return fmt.Errorf("configuring denylist: %w", err)
	}
	exempt, err := resolveDenylist(cfg, proxy, cfg.Cooldown.ExemptEntries(), denylist.NewExemptions)
	if err != nil {
		return fmt.Errorf("configuring cooldown.exempt: %w", err)
	}
	if proxy.Denylist == nil {
		proxy.Denylist = new(denylist.Policy)
	}
	if proxy.CooldownExempt == nil {
		proxy.CooldownExempt = new(denylist.Policy)
	}
	proxy.Denylist.Replace(policy)
	proxy.CooldownExempt.Replace(exempt)
	return nil
}

// configureDenylist is ConfigureDenylist for serve, which also shows the
// proxy's exemptions on the package pages.
func (s *Server) configureDenylist(proxy *handler.Proxy) error {
	if err := ConfigureDenylist(s.cfg, proxy); err != nil {
		return err
	}
	s.cooldown.exempt = proxy.CooldownExempt
	return nil
}

// resolveDenylist builds the policy newPolicy makes of entries, with Swift
// source repositories resolved through cfg's Swift upstream.
func resolveDenylist(cfg *config.Config, proxy *handler.Proxy, entries []denylist.Entry, newPolicy func([]denylist.Entry) (*denylist.Policy, error)) (*denylist.Policy, error) {
	// Report a malformed entry before asking the upstream about any.
	if _, err := newPolicy(entries); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), sourceResolveTimeout)
	defer cancel()
	entries, err := resolveDenylistSources(ctx, handler.NewSwiftHandler(proxy, cfg.BaseURL, cfg.Upstream.Swift), entries)
	if err != nil {
		return nil, err
	}
	return newPolicy(entries)
}
