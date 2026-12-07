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
