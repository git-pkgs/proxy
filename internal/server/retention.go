package server

import (
	"context"
	"slices"
	"time"

	"github.com/git-pkgs/proxy/internal/maintenance"
	"github.com/git-pkgs/proxy/internal/retention"
)

// startRetentionLoop sweeps once at startup and then every
// retention.sweep_interval, when a retention rule or a metadata period is
// set.
func (s *Server) startRetentionLoop(ctx context.Context, resolvers map[string]sourceResolver) {
	reg := retention.Default
	rules, err := s.cfg.RetentionRules(reg)
	if err != nil {
		// Validate already rejected an invalid config at startup.
		s.logger.Error("retention: invalid configuration, sweep disabled", "error", err)
		return
	}
	sweepFiles := rules.MinPositive() > 0 && s.logRetentionCoverage(reg, rules)
	if rules.Metadata > 0 {
		s.logger.Info("metadata pruning enabled",
			"metadata", rules.Metadata,
			"sweep_interval", s.cfg.ParseRetentionSweepInterval())
	}
	if !sweepFiles && rules.Metadata <= 0 {
		return
	}

	ticker := time.NewTicker(s.cfg.ParseRetentionSweepInterval())
	defer ticker.Stop()

	sweep := func() {
		if sweepFiles {
			resolveRetentionSources(ctx, s.logger, resolvers, rules)
		}
		s.sweepRetention(ctx, reg, rules, sweepFiles)
	}
	sweep()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}

// sweepRetention clears expired files when sweepFiles is set, and then,
// when a metadata period is set, deletes the records of versions whose files
// are all gone and that were not requested for that period.
func (s *Server) sweepRetention(ctx context.Context, reg *retention.Registry, rules retention.Rules, sweepFiles bool) {
	s.runExclusive(ctx, "retention", func() {
		now := time.Now()
		if sweepFiles {
			maintenance.SweepRetention(ctx, s.db, s.logger, reg, rules, now, maintenance.DefaultRetentionLimits())
		}
		maintenance.PruneMetadata(ctx, s.db, s.logger, rules.Metadata, now, maintenance.DefaultMetadataPruneLimits())
	})
}

// logRetentionCoverage logs which ecosystems the file retention rules reach,
// reporting whether any does.
func (s *Server) logRetentionCoverage(reg *retention.Registry, rules retention.Rules) bool {
	covered := reg.Keys()
	if len(covered) == 0 {
		// Only a default can be set without any registered ecosystem;
		// validation rejects every other rule.
		s.logger.Info("retention: no ecosystem supports retention in this version, sweep disabled",
			"default_not_applied", notCovered(covered))
		return false
	}
	attrs := []any{
		"covered", covered,
		"default_not_applied", notCovered(covered),
		"sweep_interval", s.cfg.ParseRetentionSweepInterval(),
	}
	if rules.KeepLatest > 0 {
		attrs = append(attrs, "keep_latest", rules.KeepLatest, "keep_latest_covered", reg.KeepLatestKeys())
	}
	s.logger.Info("retention enabled", attrs...)
	return true
}

// notCovered returns the known ecosystem keys the global default cannot reach.
func notCovered(covered []string) []string {
	var missing []string
	for _, key := range retention.KnownKeys {
		if key == "generic" || !slices.Contains(covered, key) {
			missing = append(missing, key)
		}
	}
	return missing
}
