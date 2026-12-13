package server

import (
	"errors"
	"fmt"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/denylist"
)

// errNotServing is what ReloadDenylist returns before the server has
// configured its proxy.
var errNotServing = errors.New("the server is not serving yet")

// ReloadDenylist replaces the running proxy's denylist and cooldown
// exemptions with cfg's, as on SIGHUP. cfg is a newly loaded configuration
// that has passed Validate; only these two lists are applied. Swift source
// repositories are resolved as at startup, through the running
// configuration's Swift upstream. If an entry of either list is invalid or
// can't be resolved, both current lists stay in place and the error is
// returned.
//
// A response already being sent is not cut off. Rewritten metadata is cached
// per denylist and exemptions, so the next request for a package's metadata
// is filtered by the new ones.
func (s *Server) ReloadDenylist(cfg *config.Config) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	proxy := s.proxy.Load()
	if proxy == nil {
		return errNotServing
	}
	policy, err := resolveDenylist(s.cfg, proxy, cfg.Denylist.Entries(), denylist.New)
	if err != nil {
		return fmt.Errorf("reloading denylist: %w", err)
	}
	exempt, err := resolveDenylist(s.cfg, proxy, cfg.Cooldown.ExemptEntries(), denylist.NewExemptions)
	if err != nil {
		return fmt.Errorf("reloading cooldown.exempt: %w", err)
	}
	proxy.Denylist.Replace(policy)
	proxy.CooldownExempt.Replace(exempt)
	return nil
}
