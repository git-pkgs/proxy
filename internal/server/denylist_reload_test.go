package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/registries/fetch"
)

// TestReloadDenylist checks that a reload replaces the denylist of the
// running proxy and of views made of it, resolves Swift source repositories
// as startup does, and keeps the current denylist when the new one is
// invalid or can't be resolved.
func TestReloadDenylist(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	identifiers := httptest.NewServer(swiftIdentifiers(&up, http.NotFoundHandler()))
	t.Cleanup(identifiers.Close)

	cfg := config.Default()
	cfg.BaseURL = "http://proxy.test"
	cfg.Upstream.Swift = identifiers.URL
	cfg.Denylist.Packages = []config.DenylistEntry{{PURL: "pkg:npm/left-pad@1.3.0"}}
	db, store := setupEvictionTest(t)
	proxy := handler.NewProxy(db, store, nil, fetch.NewResolver(), discardLogger())
	proxy.HTTPClient = identifiers.Client()
	s := &Server{cfg: cfg}

	reload := func(packages ...string) error {
		next := config.Default()
		for _, value := range packages {
			next.Denylist.Packages = append(next.Denylist.Packages, config.DenylistEntry{PURL: value})
		}
		return s.ReloadDenylist(next)
	}
	if err := reload("pkg:npm/left-pad@1.3.1"); !errors.Is(err, errNotServing) {
		t.Fatalf("reload before serving: %v, want %v", err, errNotServing)
	}

	if err := ConfigureDenylist(cfg, proxy); err != nil {
		t.Fatal(err)
	}
	s.proxy.Store(proxy)
	view := proxy.WithCooldown(&cooldown.Config{}, 0, func(string) time.Duration { return 0 })
	denies := func(want map[string]bool) {
		t.Helper()
		for purl, denied := range want {
			for name, p := range map[string]*handler.Proxy{"proxy": proxy, "view": view} {
				if got := p.Denylist.Denied(purl); got != denied {
					t.Errorf("%s: Denied(%s) = %t, want %t", name, purl, got, denied)
				}
			}
		}
	}
	denies(map[string]bool{"pkg:npm/left-pad@1.3.0": true})

	if err := reload("pkg:npm/left-pad@1.3.1", "pkg:swift/github.com/apple/swift-nio@2.62.0"); err != nil {
		t.Fatal(err)
	}
	denies(map[string]bool{
		"pkg:npm/left-pad@1.3.0":                            false,
		"pkg:npm/left-pad@1.3.1":                            true,
		"pkg:generic/swift-registry/apple.swift-nio@2.62.0": true,
	})

	kept := map[string]bool{"pkg:npm/left-pad@1.3.1": true, "pkg:npm/other@1.0.0": false}
	if err := reload("pkg:npm/other@1.0.0", "pkg:rubygems/rails@7.0.0"); err == nil {
		t.Error("reload accepted an entry startup refuses")
	}
	denies(kept)
	up.Store(false)
	if err := reload("pkg:npm/other@1.0.0", "pkg:swift/github.com/apple/swift-log@1.5.4"); err == nil {
		t.Error("reload accepted a source repository it couldn't resolve")
	}
	denies(kept)

	if err := reload(); err != nil {
		t.Fatal(err)
	}
	denies(map[string]bool{"pkg:npm/left-pad@1.3.1": false})
	if !proxy.Denylist.Empty() {
		t.Error("an empty list must clear the denylist")
	}
}

// TestReloadCooldownExempt checks that a reload replaces cooldown.exempt
// of the running proxy and of views made of it, and that an invalid list
// keeps both current lists.
func TestReloadCooldownExempt(t *testing.T) {
	cfg := config.Default()
	cfg.BaseURL = "http://proxy.test"
	cfg.Cooldown.Exempt = []config.DenylistEntry{{PURL: "pkg:npm/left-pad@1.3.0"}}
	db, store := setupEvictionTest(t)
	proxy := handler.NewProxy(db, store, nil, fetch.NewResolver(), discardLogger())
	s := &Server{cfg: cfg}
	if err := ConfigureDenylist(cfg, proxy); err != nil {
		t.Fatal(err)
	}
	s.proxy.Store(proxy)
	view := proxy.WithCooldown(&cooldown.Config{}, 0, func(string) time.Duration { return 0 })
	exempts := func(want map[string]bool) {
		t.Helper()
		for purl, exempt := range want {
			for name, p := range map[string]*handler.Proxy{"proxy": proxy, "view": view} {
				if got := p.CooldownExempt.Denied(purl); got != exempt {
					t.Errorf("%s: exempt(%s) = %t, want %t", name, purl, got, exempt)
				}
			}
		}
	}
	exempts(map[string]bool{"pkg:npm/left-pad@1.3.0": true})

	next := config.Default()
	next.Denylist.Packages = []config.DenylistEntry{{PURL: "pkg:npm/other@1.0.0"}}
	next.Cooldown.Exempt = []config.DenylistEntry{{PURL: "pkg:npm/left-pad@1.3.1"}}
	if err := s.ReloadDenylist(next); err != nil {
		t.Fatal(err)
	}
	exempts(map[string]bool{"pkg:npm/left-pad@1.3.0": false, "pkg:npm/left-pad@1.3.1": true})

	next = config.Default()
	next.Cooldown.Exempt = []config.DenylistEntry{{PURL: "pkg:npm/left-pad"}}
	if err := s.ReloadDenylist(next); err == nil {
		t.Error("reload accepted an unversioned exemption")
	}
	exempts(map[string]bool{"pkg:npm/left-pad@1.3.1": true})
	if !proxy.Denylist.Denied("pkg:npm/other@1.0.0") {
		t.Error("a rejected exemption list replaced the denylist")
	}
}
