package protocol

import (
	"slices"
	"testing"

	"github.com/git-pkgs/proxy/internal/config"
)

// Every mounted ecosystem can be turned off: a route added without a key
// disabled_ecosystems accepts fails here.
func TestEcosystemRoutesCanBeTurnedOff(t *testing.T) {
	if len(registries) == 0 {
		t.Fatal("no ecosystem routes")
	}
	for _, mount := range registries {
		if !slices.Contains(config.DisableableEcosystems, mount.key) {
			t.Errorf("route %s has key %q, which disabled_ecosystems doesn't accept", mount.prefix, mount.key)
		}
	}
}

// Every ecosystem a named repository can be configured with has a handler,
// and a route to mount it at.
func TestRepositoryRoutesCoverConfig(t *testing.T) {
	for _, eco := range config.RepositoryEcosystems {
		if _, ok := repositoryRegistries[eco.Key]; !ok {
			t.Errorf("upstream.repositories accepts %s, which has no repository handler", eco.Key)
		}
		if !slices.ContainsFunc(registries, func(reg registry) bool { return reg.key == eco.Key }) {
			t.Errorf("upstream.repositories accepts %s, which has no route", eco.Key)
		}
	}
	if len(repositoryRegistries) != len(config.RepositoryEcosystems) {
		t.Errorf("%d repository handlers for %d configurable ecosystems", len(repositoryRegistries), len(config.RepositoryEcosystems))
	}
}
