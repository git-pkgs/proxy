package config

import (
	"maps"
	"strings"
)

// RotatedAuth keeps the scopes and authentication methods used at startup.
// Git and generic upstreams use scope coverage to restrict access.
func (u *UpstreamConfig) RotatedAuth(next map[string]AuthConfig) (map[string]AuthConfig, bool) {
	active := u.Auth
	changed := false
	for scope, old := range u.Auth {
		candidate, ok := next[scope]
		if !ok || old == candidate || old.Type != candidate.Type {
			continue
		}
		updated := old
		switch strings.ToLower(old.Type) {
		case "basic":
			updated.Username, updated.Password = candidate.Username, candidate.Password
		case "bearer":
			updated.Token = candidate.Token
		case "header":
			if old.HeaderName != candidate.HeaderName {
				continue
			}
			updated.HeaderValue = candidate.HeaderValue
		}
		if updated == old {
			continue
		}
		if !changed {
			active = maps.Clone(u.Auth)
			changed = true
		}
		active[scope] = updated
	}
	return active, changed
}
