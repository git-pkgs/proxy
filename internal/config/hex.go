package config

import (
	"fmt"
	"time"
)

// HexConfig configures Hex-specific features.
type HexConfig struct {
	// Signing makes the proxy sign the Hex registry with keys of its own,
	// so that Hex clients keep verifying it while cooldown filters it.
	// Clients are then configured with the proxy's root public keys.
	Signing HexSigningConfig `json:"signing" yaml:"signing"`
}

// HexSigningConfig holds the keys the proxy signs the Hex registry with, in
// the tiers of Hex's registry signing keys: root keys sign the intermediate
// key list, intermediate keys sign the signing key list, signing keys sign
// the registry files and freshness keys sign the x-hex-freshness header.
// Signing is off without root keys.
type HexSigningConfig struct {
	// RootKeys are the keys clients are configured with.
	RootKeys []HexKeyConfig `json:"root_keys" yaml:"root_keys"`
	// IntermediateKeys default to the root keys.
	IntermediateKeys []HexKeyConfig `json:"intermediate_keys" yaml:"intermediate_keys"`
	// SigningKeys default to the intermediate keys.
	SigningKeys []HexKeyConfig `json:"signing_keys" yaml:"signing_keys"`
	// FreshnessKeys default to the signing keys.
	FreshnessKeys []HexKeyConfig `json:"freshness_keys" yaml:"freshness_keys"`
	// DisableFreshness leaves the freshness keys out of the signing key
	// list, which turns the freshness check off in clients.
	DisableFreshness bool `json:"disable_freshness" yaml:"disable_freshness"`
	// Generation goes into the version of the key lists. Raise it whenever
	// the keys or their statuses change. Default: 0.
	Generation int `json:"generation" yaml:"generation"`

	// UpstreamRootKeys are PEM files with the root public keys of
	// upstream.hex, which the proxy verifies the registry with before
	// signing it. Default: the hex.pm root keys, for repo.hex.pm.
	UpstreamRootKeys []string `json:"upstream_root_keys" yaml:"upstream_root_keys"`
	// UpstreamRootThreshold is how many upstream root keys have to sign
	// its intermediate key list. Default: 2 for the hex.pm root keys, 1
	// otherwise.
	UpstreamRootThreshold int `json:"upstream_root_threshold" yaml:"upstream_root_threshold"`
}

// HexKeyConfig is one key of a tier.
type HexKeyConfig struct {
	// PrivateKeyFile is a PEM file with an ECDSA P-256 or P-384 private key,
	// in SEC 1 or PKCS #8 form. An active or retiring key needs it.
	PrivateKeyFile string `json:"private_key_file" yaml:"private_key_file"`
	// PublicKeyFile is a PEM file with the public key, for a revoked key
	// whose private key is gone.
	PublicKeyFile string `json:"public_key_file" yaml:"public_key_file"`
	// Status is active (default), retiring (root keys only) or revoked.
	Status string `json:"status" yaml:"status"`
	// RetiresAt is the date clients show in the warning they print for a
	// retiring root key (RFC 3339). It is advisory: the proxy signs with
	// the key until its status changes.
	RetiresAt string `json:"retires_at" yaml:"retires_at"`
	// RevokedAt is when a revoked key was revoked (RFC 3339). A revoked
	// intermediate key needs it: clients accept no signing key list older
	// than the one published then.
	RevokedAt string `json:"revoked_at" yaml:"revoked_at"`
}

// Enabled reports whether the proxy signs the Hex registry.
func (c HexSigningConfig) Enabled() bool { return len(c.RootKeys) > 0 }

// Validate checks the shape of the Hex signing configuration; the keys are
// read when the server starts.
func (c HexSigningConfig) Validate() error {
	if !c.Enabled() {
		if len(c.IntermediateKeys)+len(c.SigningKeys)+len(c.FreshnessKeys) > 0 {
			return fmt.Errorf("hex.signing needs root_keys")
		}
		return nil
	}
	if c.Generation < 0 || c.Generation > 0xffff {
		return fmt.Errorf("hex.signing.generation must be between 0 and 65535")
	}
	// Without upstream root keys of its own the proxy uses the three of
	// hex.pm.
	upstreamRoots := len(c.UpstreamRootKeys)
	if upstreamRoots == 0 {
		upstreamRoots = 3
	}
	if c.UpstreamRootThreshold < 0 || c.UpstreamRootThreshold > upstreamRoots {
		return fmt.Errorf("hex.signing.upstream_root_threshold must be between 1 and the number of upstream root keys")
	}
	for tier, keys := range map[string][]HexKeyConfig{
		"root_keys":         c.RootKeys,
		"intermediate_keys": c.IntermediateKeys,
		"signing_keys":      c.SigningKeys,
		"freshness_keys":    c.FreshnessKeys,
	} {
		for i, k := range keys {
			if err := k.validate(tier == "root_keys"); err != nil {
				return fmt.Errorf("hex.signing.%s[%d]: %w", tier, i, err)
			}
		}
	}
	return nil
}

func (k HexKeyConfig) validate(root bool) error {
	switch k.Status {
	case "", "active":
	case "retiring":
		if !root {
			return fmt.Errorf("only root keys can be retiring")
		}
	case "revoked":
		if k.PrivateKeyFile == "" && k.PublicKeyFile == "" {
			return fmt.Errorf("a revoked key needs private_key_file or public_key_file")
		}
		if k.RetiresAt != "" {
			return fmt.Errorf("retires_at is for retiring root keys")
		}
		if k.RevokedAt != "" {
			at, err := time.Parse(time.RFC3339, k.RevokedAt)
			if err != nil {
				return fmt.Errorf("revoked_at: %w", err)
			}
			if at.After(time.Now()) {
				return fmt.Errorf("revoked_at %s is in the future", k.RevokedAt)
			}
		}
		return nil
	default:
		return fmt.Errorf("status %q must be active, retiring or revoked", k.Status)
	}
	if k.PrivateKeyFile == "" {
		return fmt.Errorf("an active or retiring key needs private_key_file")
	}
	if k.RevokedAt != "" {
		return fmt.Errorf("revoked_at is for revoked keys")
	}
	if k.RetiresAt != "" {
		if k.Status != "retiring" {
			return fmt.Errorf("retires_at is for retiring root keys")
		}
		if _, err := time.Parse(time.RFC3339, k.RetiresAt); err != nil {
			return fmt.Errorf("retires_at: %w", err)
		}
	}
	return nil
}
