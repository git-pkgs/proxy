package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDenylistConfig(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"yaml", "denylist:\n  packages:\n    - 'pkg:pypi/requests@2.31.0'\n"},
		{"json", `{"denylist":{"packages":["pkg:pypi/requests@2.31.0"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadDenylistConfig(t, tc.name, tc.body)
			if !slices.Equal(cfg.Denylist.Packages, []DenylistEntry{{PURL: "pkg:pypi/requests@2.31.0"}}) {
				t.Fatalf("denylist = %+v", cfg.Denylist)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
			cfg.Denylist.Packages = []DenylistEntry{{PURL: "pkg:pypi/requests"}}
			if err := cfg.Validate(); err == nil {
				t.Fatal("unversioned denylist entry accepted")
			}
		})
	}
}

// TestDenylistConfigReasons checks that a list mixes plain PURLs with
// entries that give a reason.
func TestDenylistConfigReasons(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"yaml", `denylist:
  packages:
    - "pkg:pypi/requests@2.31.0"
    - purl: "pkg:npm/left-pad@1.3.0"
      reason: "GHSA-xxxx-xxxx-xxxx, see https://example.com/advisory"
    - purl: "pkg:cargo/serde@1.0.0"
`},
		{"json", `{"denylist":{"packages":[
			"pkg:pypi/requests@2.31.0",
			{"purl":"pkg:npm/left-pad@1.3.0","reason":"GHSA-xxxx-xxxx-xxxx, see https://example.com/advisory"},
			{"purl":"pkg:cargo/serde@1.0.0"}
		]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadDenylistConfig(t, tc.name, tc.body)
			want := []DenylistEntry{
				{PURL: "pkg:pypi/requests@2.31.0"},
				{PURL: "pkg:npm/left-pad@1.3.0", Reason: "GHSA-xxxx-xxxx-xxxx, see https://example.com/advisory"},
				{PURL: "pkg:cargo/serde@1.0.0"},
			}
			if !slices.Equal(cfg.Denylist.Packages, want) {
				t.Fatalf("denylist = %+v, want %+v", cfg.Denylist.Packages, want)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestDenylistConfigRanges checks that an entry takes a VERS range of a
// package's versions.
func TestDenylistConfigRanges(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"yaml", `denylist:
  packages:
    - purl: "pkg:npm/example"
      vers: "vers:npm/>=1.2.0|<1.4.0"
      reason: "maintainer account compromised"
`},
		{"json", `{"denylist":{"packages":[{"purl":"pkg:npm/example","vers":"vers:npm/>=1.2.0|<1.4.0","reason":"maintainer account compromised"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadDenylistConfig(t, tc.name, tc.body)
			want := []DenylistEntry{{PURL: "pkg:npm/example", Vers: "vers:npm/>=1.2.0|<1.4.0", Reason: "maintainer account compromised"}}
			if !slices.Equal(cfg.Denylist.Packages, want) {
				t.Fatalf("denylist = %+v, want %+v", cfg.Denylist.Packages, want)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
			cfg.Denylist.Packages[0].Vers = "vers:pypi/>=1.2"
			if err := cfg.Validate(); err == nil {
				t.Fatal("range of another scheme accepted")
			}
		})
	}
}

func TestDenylistConfigRefusesMultilineReason(t *testing.T) {
	cfg := loadDenylistConfig(t, "yaml", "denylist:\n  packages:\n    - purl: 'pkg:npm/left-pad@1.3.0'\n      reason: |\n        first\n        second\n")
	if err := cfg.Validate(); err == nil {
		t.Fatal("reason with a line break accepted")
	}
}

func loadDenylistConfig(t *testing.T, format, body string) *Config {
	t.Helper()
	file := filepath.Join(t.TempDir(), "config."+format)
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
