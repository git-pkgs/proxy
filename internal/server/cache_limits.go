package server

import (
	"sort"
	"strings"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/retention"
)

// CacheLimits describes on the dashboard when cached files are evicted. The
// UI has no auth, so package rules are only counted, as for cooldown.
type CacheLimits struct {
	// MaxSize is storage.max_size and Used the share of it the cache
	// takes, both "" without a limit.
	MaxSize, Used string
	Retention     RetentionSummary
	// Git is nil without upstream.git.
	Git *GitLimits
}

// RetentionSummary is storage.retention as the sweep applies it. Without
// Enabled no file is evicted by age.
type RetentionSummary struct {
	Enabled bool
	// Default applies to the ecosystems Covered lists without a rule of
	// their own, except generic.
	Default          string
	Ecosystems       []RetentionOverride
	PackageOverrides int
	KeepLatest       int
	// Metadata is how long the records of an evicted version stay, "" when
	// they are kept.
	Metadata      string
	SweepInterval string
	// Covered lists the ecosystems retention supports.
	Covered string
}

// RetentionOverride is one ecosystem's retention.
type RetentionOverride struct {
	Ecosystem, Duration string
}

// GitLimits are the git cache's limits. Retention doesn't cover it.
type GitLimits struct {
	// MaxSize and MaxRepoSize are "" without a limit.
	MaxSize, MaxRepoSize string
}

// cacheLimits returns the dashboard's view of cfg's eviction settings, with
// totalSize the size of the cached files. rules is nil when
// storage.retention could not be resolved.
func cacheLimits(cfg *config.Config, reg *retention.Registry, rules *retention.Rules, totalSize int64) CacheLimits {
	var l CacheLimits
	if maxSize := cfg.ParseMaxSize(); maxSize > 0 {
		l.MaxSize = formatSize(maxSize)
		l.Used = formatPercent(totalSize, maxSize) + "%"
	}
	if rules != nil {
		l.Retention = retentionSummary(cfg, reg, *rules)
	}
	if len(cfg.Upstream.Git) > 0 {
		l.Git = gitLimits(&cfg.Git)
	}
	return l
}

func retentionSummary(cfg *config.Config, reg *retention.Registry, rules retention.Rules) RetentionSummary {
	s := RetentionSummary{
		Enabled:          rules.MinPositive() > 0 && len(reg.Keys()) > 0,
		PackageOverrides: len(cfg.Storage.Retention.Packages),
		KeepLatest:       rules.KeepLatest,
		Covered:          strings.Join(reg.Keys(), ", "),
	}
	if rules.Metadata > 0 {
		s.Metadata = formatCooldown(rules.Metadata)
	}
	if !s.Enabled {
		return s
	}
	s.Default = formatCooldown(rules.Default)
	s.SweepInterval = formatCooldown(cfg.ParseRetentionSweepInterval())
	for eco, d := range rules.Ecosystems {
		s.Ecosystems = append(s.Ecosystems, RetentionOverride{Ecosystem: eco, Duration: formatCooldown(d)})
	}
	sort.Slice(s.Ecosystems, func(i, j int) bool { return s.Ecosystems[i].Ecosystem < s.Ecosystems[j].Ecosystem })
	return s
}

func gitLimits(g *config.GitConfig) *GitLimits {
	l := &GitLimits{}
	if n := g.MaxSizeBytes(); n > 0 {
		l.MaxSize = formatSize(n)
	}
	if n := g.MaxRepoSizeBytes(); n > 0 {
		l.MaxRepoSize = formatSize(n)
	}
	return l
}

// cacheLimits returns the dashboard's cache limits, with totalSize the size
// of the cached files.
func (s *Server) cacheLimits(totalSize int64) CacheLimits {
	return cacheLimits(s.cfg, retention.Default, s.retentionRules(), totalSize)
}

// retentionRules resolves storage.retention for the UI, nil when it can't.
// Validate rejected an invalid configuration at startup already.
func (s *Server) retentionRules() *retention.Rules {
	rules, err := s.cfg.RetentionRules(retention.Default)
	if err != nil {
		s.logger.Error("failed to resolve retention rules", "error", err)
		return nil
	}
	return &rules
}
