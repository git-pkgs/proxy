package handler

import (
	"time"

	"github.com/git-pkgs/registries/fetch"
)

// WithCooldown creates a policy view sharing storage, fetches and rewrite space.
// shortest is the shortest cooldown policy configures, and longest returns
// the longest that can apply to an ecosystem. Configure the original proxy before constructing its views.
func (p *Proxy) WithCooldown(policy CooldownPolicy, shortest time.Duration, longest func(ecosystem string) time.Duration) *Proxy {
	view := &Proxy{
		DB: p.DB, Storage: p.Storage, Fetcher: p.Fetcher, Resolver: p.Resolver,
		RouteFor: p.RouteFor, Logger: p.Logger,
		Cooldown: policy, ShortestCooldown: shortest, LongestCooldown: longest,
		Denylist: p.Denylist, CooldownExempt: p.CooldownExempt,
		retainMetadataDeadline: p.retainMetadataDeadline,
		CacheMetadata:          p.CacheMetadata, MetadataTTL: p.MetadataTTL,
		MetadataRefreshWait: p.MetadataRefreshWait, MetadataStaleMaxAge: p.MetadataStaleMaxAge,
		MetadataMaxSize: p.MetadataMaxSize, MetadataStreamMaxSize: p.MetadataStreamMaxSize,
		GradleReadOnly: p.GradleReadOnly, HostedEnabled: p.HostedEnabled,
		GradleMaxUploadSize: p.GradleMaxUploadSize, NPMFullMetadata: p.NPMFullMetadata,
		ProbeArtifactHeaders: p.ProbeArtifactHeaders,
		DirectServe:          p.DirectServe, DirectServeTTL: p.DirectServeTTL, DirectServePublicURL: p.DirectServePublicURL,
		HTTPClient: p.HTTPClient,
		RateLimits: p.RateLimits, HexSigning: p.HexSigning, HostedNPMScopes: p.HostedNPMScopes,
		HostedComposerVendors: p.HostedComposerVendors, StreamArtifacts: p.StreamArtifacts,
		Scanners: p.Scanners, ScanSigningKey: p.ScanSigningKey, ScanFetchBaseURL: p.ScanFetchBaseURL,
		rewrites: p.rewrites, now: p.now, started: p.started, shared: p.sharedProxy(),
	}
	if view.cooldownEnabled() {
		view.shared.viewCooldown.Store(true)
	}
	return view
}

// WithFetcher creates a view, as WithCooldown does with p's own cooldown,
// that fetches artifacts with fetcher instead of p's.
func (p *Proxy) WithFetcher(fetcher fetch.FetcherInterface) *Proxy {
	view := p.WithCooldown(p.Cooldown, p.ShortestCooldown, p.LongestCooldown)
	view.Fetcher = fetcher
	return view
}

func (p *Proxy) sharedProxy() *Proxy {
	if p.shared != nil {
		return p.shared
	}
	return p
}

// anyCooldownEnabled reports whether cooldown is on for this proxy, the one
// it is a view of, or another view of that one. What they keep in one cache
// row has to suit all of them.
func (p *Proxy) anyCooldownEnabled() bool {
	if live, ok := p.Cooldown.(interface{ AnyEnabled() bool }); ok {
		return live.AnyEnabled()
	}
	shared := p.sharedProxy()
	return p.cooldownEnabled() || shared.cooldownEnabled() || shared.viewCooldown.Load()
}
