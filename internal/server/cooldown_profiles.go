package server

import (
	"net/http"
	"strings"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/go-chi/chi/v5"
)

// configureCooldown gives proxy the global cooldown policy.
func configureCooldown(proxy *handler.Proxy, cfg *config.CooldownConfig, policy handler.CooldownPolicy) {
	proxy.Cooldown = policy
	proxy.HoldUnknownPublishTime = cfg.HoldsUnknownPublishTime()
	proxy.ShortestCooldown = cfg.Shortest()
	proxy.LongestCooldown = cfg.Longest
}

func (s *Server) mountCooldownProfiles(r chi.Router, proxy *handler.Proxy) error {
	if err := s.cfg.Cooldown.ValidateProfiles(); err != nil {
		return err
	}
	for name, cfg := range s.cfg.Cooldown.Profiles {
		policy, err := cfg.Policy()
		if err != nil {
			return err
		}
		prefix := "/cooldown/" + name
		profile := chi.NewRouter()
		view := proxy.WithCooldown(policy, cfg.Shortest(), cfg.Longest)
		view.HoldUnknownPublishTime = cfg.HoldsUnknownPublishTime()
		s.mountProtocolHandlersAt(profile, view, strings.TrimRight(s.cfg.BaseURL, "/")+prefix)
		r.Mount(prefix, http.StripPrefix(prefix, profile))
	}
	return nil
}
