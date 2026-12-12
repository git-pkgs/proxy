package hex

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// The periods of the key lists an Issuer signs. Each list is signed again
// at the start of every period, with a higher version, and stays valid for
// the given time after that start, as hex.pm does it.
const (
	intermediatePeriod   = 180 * 24 * time.Hour
	intermediateValidity = 365 * 24 * time.Hour
	signingPeriod        = 7 * 24 * time.Hour
	signingValidity      = 30 * 24 * time.Hour
	// freshnessValidity is how long a freshness entry is valid, from the
	// start of the hour it is signed in.
	freshnessValidity = 24 * time.Hour
)

// IssuerKey is a key of one tier of an Issuer: the public key with its
// status, and the signer when the issuer holds the private key.
type IssuerKey struct {
	Key    Key
	Signer *Signer
	// RevokedAt is when a revoked intermediate key was revoked. The
	// signing key list published then is the lowest one clients accept
	// from that on.
	RevokedAt time.Time
}

// IssuerConfig holds the keys of a repository the proxy signs itself.
type IssuerConfig struct {
	// RootKeys sign the intermediate key list. Clients are configured with
	// their public keys.
	RootKeys []IssuerKey
	// IntermediateKeys sign the signing key list.
	IntermediateKeys []IssuerKey
	// SigningKeys sign the registry files.
	SigningKeys []IssuerKey
	// FreshnessKeys sign the x-hex-freshness header. Without any, clients
	// skip the freshness check.
	FreshnessKeys []IssuerKey
	// Generation goes into the version of both key lists. It has to go up
	// whenever the keys change, so that clients never see two lists with
	// the same version and different contents.
	Generation uint16
}

// Issuer signs the key lists, registry files and freshness headers of a
// repository. Everything it signs is a function of its keys and the time,
// so replicas with the same keys serve the same bytes.
type Issuer struct {
	cfg              IssuerConfig
	rootSigners      []*Signer
	intermediateSign []*Signer
	signingSigners   []*Signer
	freshnessSigners []*Signer

	mu     sync.Mutex
	lists  KeyLists
	listAt [2]int64 // the periods lists was signed for
}

// NewIssuer checks that cfg has a private key for an active key of each
// tier it signs with, at most as many usable keys in a tier as a file can
// carry signatures, and a revocation time for each revoked intermediate key,
// and returns its Issuer.
func NewIssuer(cfg IssuerConfig) (*Issuer, error) {
	iss := &Issuer{cfg: cfg, listAt: [2]int64{-1, -1}}
	var err error
	if iss.rootSigners, err = signersOf("root", cfg.RootKeys, true, true); err != nil {
		return nil, err
	}
	if iss.intermediateSign, err = signersOf("intermediate", cfg.IntermediateKeys, false, true); err != nil {
		return nil, err
	}
	if iss.signingSigners, err = signersOf("signing", cfg.SigningKeys, false, true); err != nil {
		return nil, err
	}
	// Freshness keys may be left out, which turns the check off in
	// clients, but listed ones need a signer: clients reject every response
	// whose header no listed key signs.
	if iss.freshnessSigners, err = signersOf("freshness", cfg.FreshnessKeys, false, len(cfg.FreshnessKeys) > 0); err != nil {
		return nil, err
	}
	for _, k := range cfg.IntermediateKeys {
		if !k.Key.usable(false) && k.RevokedAt.IsZero() {
			return nil, errors.New("hex signing: a revoked intermediate key needs the time it was revoked")
		}
	}
	return iss, nil
}

// signersOf returns the signers of the usable keys of a tier, failing when
// a usable key has no private key, or required and there are none.
func signersOf(tier string, keys []IssuerKey, root, required bool) ([]*Signer, error) {
	var out []*Signer
	for _, k := range keys {
		if !k.Key.usable(root) {
			continue
		}
		if k.Signer == nil {
			return nil, errors.New("hex signing: an active " + tier + " key needs its private key")
		}
		out = append(out, k.Signer)
	}
	if required && len(out) == 0 {
		return nil, errors.New("hex signing: no active " + tier + " key")
	}
	if len(out) > maxSignatures {
		return nil, fmt.Errorf("hex signing: %d usable %s keys, more than the %d signatures clients read", len(out), tier, maxSignatures)
	}
	return out, nil
}

func periodIndex(now time.Time, period time.Duration) int64 {
	return now.Unix() / int64(period/time.Second)
}

func (iss *Issuer) version(period int64) uint64 {
	return uint64(period)<<16 | uint64(iss.cfg.Generation)
}

func publicKeys(keys []IssuerKey) []Key {
	out := make([]Key, len(keys))
	for i, k := range keys {
		out[i] = k.Key
	}
	return out
}

// KeyLists returns the gzipped keys/intermediate and keys/signing files
// current at now.
func (iss *Issuer) KeyLists(now time.Time) (KeyLists, error) {
	ip := periodIndex(now, intermediatePeriod)
	sp := periodIndex(now, signingPeriod)
	iss.mu.Lock()
	defer iss.mu.Unlock()
	if iss.listAt == [2]int64{ip, sp} {
		return iss.lists, nil
	}

	intermediate := IntermediateKeys{
		Version:          iss.version(ip),
		ExpiresAt:        ip*int64(intermediatePeriod/time.Second) + int64(intermediateValidity/time.Second),
		IntermediateKeys: publicKeys(iss.cfg.IntermediateKeys),
		RootKeys:         publicKeys(iss.cfg.RootKeys),
	}
	// A revoked intermediate key may have signed signing key lists of its
	// own. Clients accept none older than the one published when it was
	// revoked: the list of that period, of this generation, which the
	// revocation raised. The floor stays put as later lists are published.
	for _, k := range iss.cfg.IntermediateKeys {
		if !k.Key.usable(false) {
			floor := iss.version(min(periodIndex(k.RevokedAt, signingPeriod), sp))
			intermediate.MinSigningKeysVersion = max(intermediate.MinSigningKeysVersion, floor)
		}
	}
	signing := SigningKeys{
		Version:       iss.version(sp),
		ExpiresAt:     sp*int64(signingPeriod/time.Second) + int64(signingValidity/time.Second),
		SigningKeys:   publicKeys(iss.cfg.SigningKeys),
		FreshnessKeys: publicKeys(iss.cfg.FreshnessKeys),
	}

	var lists KeyLists
	var err error
	if lists.Intermediate, err = encodeSignedKeys(prefixIntermediateKeys, intermediate.Encode(), iss.rootSigners); err != nil {
		return KeyLists{}, err
	}
	if lists.Signing, err = encodeSignedKeys(prefixSigningKeys, signing.Encode(), iss.intermediateSign); err != nil {
		return KeyLists{}, err
	}
	iss.lists, iss.listAt = lists, [2]int64{ip, sp}
	return lists, nil
}

// SignFile returns a gzipped Signed message of resource with payload,
// signed by every active signing key.
func (iss *Issuer) SignFile(resource Resource, payload []byte) ([]byte, error) {
	signed, err := EncodeSigned(resource, payload, iss.signingSigners)
	if err != nil {
		return nil, err
	}
	return Gzip(signed)
}

// Freshness returns the x-hex-freshness header for a payload hash at now,
// empty without freshness keys. The entry expires 23 to 24 hours later.
func (iss *Issuer) Freshness(payloadHash [32]byte, now time.Time) (string, error) {
	if len(iss.freshnessSigners) == 0 {
		return "", nil
	}
	return BuildFreshness(payloadHash, now.Truncate(time.Hour).Add(freshnessValidity), iss.freshnessSigners)
}

// Trust returns what clients of the issuer are configured with: its root
// keys, with a threshold of 1.
func (iss *Issuer) Trust() Trust {
	return Trust{RootKeys: publicKeys(iss.cfg.RootKeys), Threshold: 1}
}
