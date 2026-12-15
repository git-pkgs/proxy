package server

import (
	"errors"
	"fmt"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/denylist"
	upstreamhttp "github.com/git-pkgs/proxy/internal/httpclient"
)

// errNotServing is what Reload returns before the server has
// configured its proxy.
var errNotServing = errors.New("the server is not serving yet")

// Reload applies the lists and credentials after both lists have resolved
// against the running Swift upstream. Other settings require a restart.
func (s *Server) Reload(cfg *config.Config) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	proxy := s.proxy.Load()
	if proxy == nil {
		return errNotServing
	}
	auth, changed := s.activeAuth.RotatedAuth(cfg.Upstream.Auth)
	client := proxy.HTTPClient
	if changed {
		candidate := *client
		candidate.Transport = upstreamhttp.NewTransport(s.rateLimits, s.authFunc(auth))
		client = &candidate
	}
	resolver := proxy.ForSourceResolution(client)
	policy, err := resolveDenylist(s.cfg, resolver, cfg.Denylist.Entries(), denylist.New)
	if err != nil {
		return fmt.Errorf("reloading denylist: %w", err)
	}
	exempt, err := resolveDenylist(s.cfg, resolver, cfg.Cooldown.ExemptEntries(), denylist.NewExemptions)
	if err != nil {
		return fmt.Errorf("reloading cooldown.exempt: %w", err)
	}
	if s.cooldown != nil {
		current := s.cooldown.current()
		next := current.cfg.Reload(cfg.Cooldown)
		if !current.cfg.SamePolicy(next) {
			view, err := buildCooldown(next)
			if err != nil {
				return fmt.Errorf("reloading cooldown: %w", err)
			}
			view.exempt = proxy.CooldownExempt
			view.generation = current.generation + 1
			s.cooldown.latest.Store(view)
		}
	}
	if changed {
		s.setCredentials(auth)
	}
	proxy.Denylist.Replace(policy)
	proxy.CooldownExempt.Replace(exempt)
	return nil
}
