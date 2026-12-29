package server

import (
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/denylist"
	"github.com/git-pkgs/proxy/internal/handler"
)

// CooldownSummary describes the cooldown configuration on the dashboard. The
// UI has no auth, so package overrides and patterns are only counted: their
// names often list internal packages.
type CooldownSummary struct {
	Enabled          bool
	Default          string
	Ecosystems       []CooldownOverride
	PackageOverrides int
	PackagePatterns  int
}

// CooldownOverride is one ecosystem's cooldown. Unsupported marks an
// ecosystem the proxy applies no cooldown to, so the setting has no effect.
type CooldownOverride struct {
	Ecosystem   string
	Duration    string
	Unsupported bool
}

// PackageVersion is a version on the package page.
type PackageVersion struct {
	database.Version
	// AvailableAt is when the version leaves cooldown, zero when it is not
	// held back.
	AvailableAt time.Time
}

// PackageCooldown is the cooldown that applies to one package, and the kind
// of rule it comes from.
type PackageCooldown struct {
	Duration string
	Rule     string
}

// cooldownView answers the UI's cooldown questions from the configuration.
type cooldownView struct {
	latest     atomic.Pointer[cooldownView]
	generation uint64
	profiles   map[string]*cooldownView
	anyEnabled bool
	shortest   time.Duration
	cfg        config.CooldownConfig
	policy     *cooldown.Policy
	packages   map[string]string
	// patterns sets every package pattern to the same non-zero duration over
	// a zero default, so a non-zero result means a pattern matched, with the
	// policy's own matching.
	patterns *cooldown.Policy
	// exempt is the proxy's cooldown.exempt, shared with it so a reload
	// shows here too. Nil exempts none.
	exempt *denylist.Policy
}

func newCooldownView(cfg config.CooldownConfig, policy *cooldown.Policy) (*cooldownView, error) {
	folded, err := cfg.NormalizedPackagePatterns()
	if err != nil {
		return nil, fmt.Errorf("configuring cooldown package patterns: %w", err)
	}
	probe := make(map[string]string, len(folded))
	for glob := range folded {
		probe[glob] = "1h"
	}
	patterns, err := cooldown.NewPolicy(nil, probe)
	if err != nil {
		return nil, fmt.Errorf("configuring cooldown package patterns: %w", err)
	}
	return &cooldownView{cfg: cfg, policy: policy, packages: cfg.NormalizedPackages(), patterns: patterns}, nil
}

func (v *cooldownView) enabled() bool {
	return v != nil && v.policy != nil && v.policy.Enabled()
}

// summary returns the dashboard's view of the configuration.
func (v *cooldownView) summary() CooldownSummary {
	if !v.enabled() {
		return CooldownSummary{}
	}
	s := CooldownSummary{
		Enabled:          true,
		Default:          formatConfigDuration(v.cfg.Default),
		PackageOverrides: len(v.cfg.Packages),
		PackagePatterns:  len(v.cfg.PackagePatterns),
	}
	for eco, d := range v.cfg.Ecosystems {
		s.Ecosystems = append(s.Ecosystems, CooldownOverride{
			Ecosystem:   eco,
			Duration:    formatConfigDuration(d),
			Unsupported: !handler.CooldownSupported(eco),
		})
	}
	sort.Slice(s.Ecosystems, func(i, j int) bool { return s.Ecosystems[i].Ecosystem < s.Ecosystems[j].Ecosystem })
	return s
}

// forPackage returns the cooldown for a package, or nil with cooldown off or
// for an ecosystem the proxy applies no cooldown to.
func (v *cooldownView) forPackage(ecosystem, name string) *PackageCooldown {
	if !v.enabled() || !handler.CooldownSupported(ecosystem) {
		return nil
	}
	purl := handler.CooldownPackagePURL(ecosystem, name)
	rule := "default"
	if _, ok := v.packages[purl]; ok {
		rule = "package override"
	} else if v.patterns.For(ecosystem, purl) != 0 {
		rule = "package pattern"
	} else if _, ok := v.cfg.Ecosystems[ecosystem]; ok {
		rule = "ecosystem override"
	}
	return &PackageCooldown{Duration: formatCooldown(v.policy.For(ecosystem, purl)), Rule: rule}
}

// availableAt returns when the version versionPURL names, published at
// publishedAt, leaves cooldown, or zero when it is not held back at now.
func (v *cooldownView) availableAt(ecosystem, name, versionPURL string, publishedAt, now time.Time) time.Time {
	if !v.enabled() || !handler.CooldownSupported(ecosystem) || publishedAt.IsZero() {
		return time.Time{}
	}
	d := v.policy.Evaluate(ecosystem, handler.CooldownPackagePURL(ecosystem, name), publishedAt, now)
	if d.Allowed || !v.exempt.Empty() && v.exempt.Denied(versionPURL) {
		return time.Time{}
	}
	return d.AvailableAt
}

// packageVersions returns the versions to list on a package page. A version
// without an artifact row was only seen in metadata, by a cooldown filter or
// a download check, and is listed only while it is held back.
func (v *cooldownView) packageVersions(pkg *database.Package, versions []database.Version, fetched map[string]bool, now time.Time) []PackageVersion {
	rows := make([]PackageVersion, 0, len(versions))
	for _, ver := range versions {
		var at time.Time
		if ver.PublishedAt.Valid {
			at = v.availableAt(pkg.Ecosystem, pkg.Name, ver.PURL, ver.PublishedAt.Time, now)
		}
		if at.IsZero() && !fetched[ver.PURL] {
			continue
		}
		rows = append(rows, PackageVersion{Version: ver, AvailableAt: at})
	}
	return rows
}

func formatConfigDuration(s string) string {
	d, err := cooldown.ParseDuration(s)
	if err != nil {
		return s
	}
	return formatCooldown(d)
}

// cooldownOff is how formatCooldown writes a zero cooldown.
const cooldownOff = "off"

// formatCooldown writes d as the configuration does: "3d", "12h", "30m",
// and "off" for zero.
func formatCooldown(d time.Duration) string {
	const day = 24 * time.Hour
	switch {
	case d <= 0:
		return cooldownOff
	case d%day == 0:
		return fmt.Sprintf("%dd", d/day)
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
