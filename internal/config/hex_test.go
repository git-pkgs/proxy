package config

import (
	"strings"
	"testing"
)

func TestHexSigningValidate(t *testing.T) {
	root := []HexKeyConfig{{PrivateKeyFile: "root.pem"}}
	for _, tc := range []struct {
		name string
		cfg  HexSigningConfig
		want string
	}{
		{name: "off", cfg: HexSigningConfig{}},
		{name: "root key only", cfg: HexSigningConfig{RootKeys: root}},
		{name: "signing keys without root keys", cfg: HexSigningConfig{SigningKeys: root}, want: "needs root_keys"},
		{name: "unknown status", cfg: HexSigningConfig{RootKeys: []HexKeyConfig{{PrivateKeyFile: "a", Status: "paused"}}}, want: "status"},
		{name: "active key without private key", cfg: HexSigningConfig{RootKeys: []HexKeyConfig{{PublicKeyFile: "a.pub"}}}, want: "private_key_file"},
		{name: "revoked public key", cfg: HexSigningConfig{RootKeys: append([]HexKeyConfig{{PublicKeyFile: "old.pub", Status: "revoked"}}, root...)}},
		{name: "retiring signing key", cfg: HexSigningConfig{RootKeys: root, SigningKeys: []HexKeyConfig{{PrivateKeyFile: "s", Status: "retiring"}}}, want: "only root keys"},
		{name: "retires_at", cfg: HexSigningConfig{RootKeys: []HexKeyConfig{{PrivateKeyFile: "a", Status: "retiring", RetiresAt: "2027-06-01T00:00:00Z"}}}},
		{name: "bad retires_at", cfg: HexSigningConfig{RootKeys: []HexKeyConfig{{PrivateKeyFile: "a", Status: "retiring", RetiresAt: "June"}}}, want: "retires_at"},
		{name: "revoked_at", cfg: HexSigningConfig{RootKeys: root, IntermediateKeys: []HexKeyConfig{{PublicKeyFile: "i.pub", Status: "revoked", RevokedAt: "2026-12-01T00:00:00Z"}}}},
		{name: "bad revoked_at", cfg: HexSigningConfig{RootKeys: root, IntermediateKeys: []HexKeyConfig{{PublicKeyFile: "i.pub", Status: "revoked", RevokedAt: "December"}}}, want: "revoked_at"},
		{name: "revoked_at in the future", cfg: HexSigningConfig{RootKeys: root, IntermediateKeys: []HexKeyConfig{{PublicKeyFile: "i.pub", Status: "revoked", RevokedAt: "2999-01-01T00:00:00Z"}}}, want: "future"},
		{name: "revoked_at on an active key", cfg: HexSigningConfig{RootKeys: []HexKeyConfig{{PrivateKeyFile: "a", RevokedAt: "2026-12-01T00:00:00Z"}}}, want: "revoked_at"},
		{name: "retires_at on a revoked key", cfg: HexSigningConfig{RootKeys: append([]HexKeyConfig{{PublicKeyFile: "old.pub", Status: "revoked", RetiresAt: "2027-06-01T00:00:00Z"}}, root...)}, want: "retires_at"},
		{name: "generation too large", cfg: HexSigningConfig{RootKeys: root, Generation: 70000}, want: "generation"},
		{name: "hex.pm threshold", cfg: HexSigningConfig{RootKeys: root, UpstreamRootThreshold: 3}},
		{name: "threshold above upstream keys", cfg: HexSigningConfig{RootKeys: root, UpstreamRootKeys: []string{"u.pem"}, UpstreamRootThreshold: 2}, want: "upstream_root_threshold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("error = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}
