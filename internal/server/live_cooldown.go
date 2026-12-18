package server

import (
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/config"
)

// The default policy and all mounted profiles change together.
type liveCooldown struct {
	root *cooldownView
	name string
}

func buildCooldown(cfg config.CooldownConfig) (*cooldownView, error) {
	policy, err := cfg.Policy()
	if err != nil {
		return nil, err
	}
	view, err := newCooldownView(cfg, policy)
	if err != nil {
		return nil, err
	}
	view.shortest = cfg.Shortest()
	view.anyEnabled = policy.Enabled()
	view.profiles = make(map[string]*cooldownView, len(cfg.Profiles))
	for name, profile := range cfg.Profiles {
		sub, err := buildCooldown(profile)
		if err != nil {
			return nil, err
		}
		view.profiles[name] = sub
		view.anyEnabled = view.anyEnabled || sub.anyEnabled
	}
	return view, nil
}

func (v *cooldownView) current() *cooldownView {
	if v != nil {
		if next := v.latest.Load(); next != nil {
			return next
		}
	}
	return v
}

func (l liveCooldown) view() *cooldownView {
	v := l.root.current()
	if l.name != "" {
		return v.profiles[l.name]
	}
	return v
}
func (l liveCooldown) Enabled() bool                      { return l.view().policy.Enabled() }
func (l liveCooldown) For(eco, purl string) time.Duration { return l.view().policy.For(eco, purl) }
func (l liveCooldown) IsAllowed(eco, purl string, at time.Time) bool {
	return l.view().policy.IsAllowed(eco, purl, at)
}
func (l liveCooldown) Evaluate(eco, purl string, published, at time.Time) cooldown.Decision {
	return l.view().policy.Evaluate(eco, purl, published, at)
}
func (l liveCooldown) Longest(eco string) time.Duration { return l.view().cfg.Longest(eco) }
func (l liveCooldown) Shortest() time.Duration          { return l.view().shortest }
func (l liveCooldown) Generation() uint64               { return l.root.current().generation }
func (l liveCooldown) AnyEnabled() bool                 { return l.root.current().anyEnabled }
