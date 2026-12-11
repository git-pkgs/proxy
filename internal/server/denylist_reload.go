package server

import (
	"errors"
	"fmt"

	"github.com/git-pkgs/proxy/internal/config"
)

// errNotServing is what ReloadDenylist returns before the server has
// configured its proxy.
var errNotServing = errors.New("the server is not serving yet")

// ReloadDenylist replaces the running proxy's denylist with cfg's, as on
// SIGHUP. cfg is a newly loaded configuration that has passed Validate; only
// its denylist is applied. Swift source repositories are resolved as at
// startup, through the running configuration's Swift upstream. If an entry
// is invalid or can't be resolved, the current denylist stays in place and
// the error is returned.
//
// A response already being sent is not cut off. Rewritten metadata is cached per denylist, so the next request for a
// package's metadata is filtered by the new one.
func (s *Server) ReloadDenylist(cfg *config.Config) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	proxy := s.proxy.Load()
	if proxy == nil {
		return errNotServing
	}
	policy, err := resolveDenylist(s.cfg, proxy, cfg.Denylist.Entries())
	if err != nil {
		return fmt.Errorf("reloading denylist: %w", err)
	}
	proxy.Denylist.Replace(policy)
	return nil
}
